package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
)

// BR-AUDIT-005 (#2994 Slice 1): the jwt.delegation Detail map must use the
// key audit.buildJWTDelegationPayload reads (target_service), or the REQUIRED
// payload field persists empty (SOC2 CC7.2 reconstruction, FedRAMP AU-2/AU-3,
// ASVS v5.0.0 V16.2.1/V16.2.4/V16.5.3).
var _ = Describe("jwt.delegation detail keys (#2994)", func() {
	It("UT-AF-2994-001: writes target_service as scheme://host so the builder's REQUIRED field persists", func() {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer backend.Close()

		spy := &auditSpy{}
		transport := &auth.AuditingJWTDelegationTransport{
			Base:    http.DefaultTransport,
			Auditor: spy,
		}

		req, err := http.NewRequestWithContext(auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
			Username: "sre-alice",
			RawToken: "test-jwt-token",
		}), http.MethodGet, backend.URL+"/api/v1/test", nil)
		Expect(err).NotTo(HaveOccurred())
		resp, err := transport.RoundTrip(req)
		Expect(err).NotTo(HaveOccurred())
		resp.Body.Close()

		events := spy.eventsByType(audit.EventJWTDelegation)
		Expect(events).To(HaveLen(1), "expected exactly one jwt.delegation event")
		Expect(events[0].Detail).To(HaveKeyWithValue("target_service", backend.URL),
			"BR-AUDIT-005/AU-3: target_service (scheme://host) must reach the emitter Detail; buildJWTDelegationPayload reads only this key")
	})
})
