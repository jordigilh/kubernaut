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
	// UT-KA-2897-001: with an explicit timeout, a stalled upstream with a
	// rejected Content-Type still surfaces the decode error promptly — the
	// drain cannot outlive the http.Client timeout.
	It("UT-KA-2897-001: decode error on stalled body returns within the explicit timeout", func() {
		srv := stallingServer()
		defer srv.Close()

		client, err := newDrainGuardClient(srv.URL, 150*time.Millisecond)
		Expect(err).NotTo(HaveOccurred())

		start := time.Now()
		Eventually(func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			return client.StoreBatch(ctx, []*ogenclient.AuditEventRequest{probeEvent()})
		}, 2*time.Second, 50*time.Millisecond).Should(HaveOccurred())
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second))
	})

	// UT-KA-2897-002: with a zero timeout, the constructor's 5s default
	// must apply — the call returns after ~5s, proving the default bound
	// (not a fast failure) governed the drain.
	It("UT-KA-2897-002: zero timeout falls back to the constructor default and stays bounded", func() {
		srv := stallingServer()
		defer srv.Close()

		client, err := newDrainGuardClient(srv.URL, 0)
		Expect(err).NotTo(HaveOccurred())

		start := time.Now()
		Eventually(func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return client.StoreBatch(ctx, []*ogenclient.AuditEventRequest{probeEvent()})
		}, 10*time.Second, 100*time.Millisecond).Should(HaveOccurred())
		elapsed := time.Since(start)
		Expect(elapsed).To(BeNumerically(">=", 4*time.Second), "the 5s constructor default must have been applied")
		Expect(elapsed).To(BeNumerically("<", 10*time.Second))
	})
})
