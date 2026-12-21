package audit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// UT-KA-2897 (CodeRabbit PR #2897, Major finding): the ogen v1.27.0
// generated client drains the response body to EOF before returning an
// already-determined decode error (ogen#1670 / ogen PR #1688). With a
// timeout-less http.Client and a stalled upstream, the caller never
// receives the rejection. Kubernaut never constructs that client
// timeout-less: every constructor enforces a non-zero default. These
// specs pin that mitigation behaviorally so it cannot silently regress.
//
// The probes call StoreBatch with context.Background() — no context
// deadline — so the ONLY bound on the stalled-body drain is the
// constructor's http.Client timeout. A single synchronous call is made
// per spec (no Eventually retry), the elapsed time is asserted in a
// tight window around the expected bound, and the returned error is
// asserted to be the DECODE rejection (wrong Content-Type), not a
// generic transport failure.
//
// Business Requirement: BR-STORAGE-033 / BR-AUDIT-005. Controls: FedRAMP
// AU-3, SOC2 CC7.2.

// stallingServer returns 200 with a Content-Type the ogen decoders reject
// (text/html) and then stalls mid-body until the client disconnects — the
// exact precondition of the CodeRabbit finding.
func stallingServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
}

func probeEvent() *ogenclient.AuditEventRequest {
	return &ogenclient.AuditEventRequest{
		EventID:        ogenclient.NewOptNilUUID(uuid.New()),
		Version:        "1.0",
		EventType:      "ut.2897.drain_guard",
		EventTimestamp: time.Now(),
		EventData:      ogenclient.AuditEventRequestEventData{},
	}
}

func newDrainGuardClient(url string, timeout time.Duration) (audit.DataStorageClient, error) {
	// Plain transport: skip the ServiceAccount token injection so the probe
	// exercises the network path locally.
	return audit.NewOpenAPIClientAdapterWithTransport(url, timeout, http.DefaultTransport)
}

var _ = Describe("OpenAPIClientAdapter drain guard (#2897)", func() {
	// UT-KA-2897-001: with an explicit 150ms timeout, a stalled upstream
	// with a rejected Content-Type surfaces the decode error at ~150ms —
	// the client timeout kills the drain and the already-determined decode
	// rejection is delivered. A fast client-side failure (<100ms) or a
	// different bound (>1s) would fail the elapsed window; a non-decode
	// error would fail the error assertion.
	It("UT-KA-2897-001: decode error on stalled body returns at the explicit timeout bound", func() {
		srv := stallingServer()
		defer srv.Close()

		client, err := newDrainGuardClient(srv.URL, 150*time.Millisecond)
		Expect(err).NotTo(HaveOccurred())

		start := time.Now()
		err = client.StoreBatch(context.Background(), []*ogenclient.AuditEventRequest{probeEvent()})
		elapsed := time.Since(start)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unexpected Content-Type: text/html"),
			"the error must be the decode rejection, not a generic failure")
		Expect(elapsed).To(BeNumerically(">=", 100*time.Millisecond),
			"an earlier return means a client-side failure, not the timeout-bounded drain")
		Expect(elapsed).To(BeNumerically("<", 1*time.Second),
			"a later return means something other than the 150ms client timeout bounded the drain")
	})

	// UT-KA-2897-002: with a zero timeout, the constructor's 5s default
	// applies — the call returns at ~5s with the same decode error, proving
	// the default bound (not a fast failure, not another deadline) governed
	// the drain.
	It("UT-KA-2897-002: zero timeout falls back to the constructor default and stays bounded", func() {
		srv := stallingServer()
		defer srv.Close()

		client, err := newDrainGuardClient(srv.URL, 0)
		Expect(err).NotTo(HaveOccurred())

		start := time.Now()
		err = client.StoreBatch(context.Background(), []*ogenclient.AuditEventRequest{probeEvent()})
		elapsed := time.Since(start)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unexpected Content-Type: text/html"))
		Expect(elapsed).To(BeNumerically(">=", 4*time.Second),
			"an earlier return means the 5s constructor default was not applied")
		Expect(elapsed).To(BeNumerically("<", 7*time.Second),
			"a later return means something other than the 5s default bounded the drain")
	})
})
