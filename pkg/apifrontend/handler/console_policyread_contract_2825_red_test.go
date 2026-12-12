package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// BR-API-021 / SI-10 / AU-3: the Unified Console Read Contract ratified in
// issue #2825 (console-team sign-off). These specs pin the closed-query
// semantics that every Console read family must honor:
//
//   - D1: a malformed raw query encoding (e.g. %ZZ) is a 400 on every read,
//     never silently decoded into an accepted request (CodeRabbit #2752,
//     back-ported to the policy/inventory family here).
//   - D2: a supplied-but-empty filter value is a 400; only a genuinely
//     absent key keeps its default; limit must be an integer in 1..100
//     (ConsoleLimit maxima, #2763 round-3 finding 9 / re-review finding 4).
//   - D3: every fail-safe 503 fallback body carries the request id so the
//     Console client can correlate the failure to its request.
var _ = Describe("BR-API-021: Unified Console read contract (#2825)", func() {
	DescribeTable("UT-AF-2825-D1 [BR-API-021, SI-10]: malformed query encodings are rejected, not silently decoded",
		func(path, resourceID string) {
			readHandler := newConsoleReadHandler(&consoleAuthorizer{allow: true}, &consoleInventoryStub{page: successfulPage()})
			req := httptest.NewRequest(http.MethodGet, path, http.NoBody)
			if resourceID != "" {
				req.SetPathValue("resourceID", resourceID)
			}
			req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
			recorder := httptest.NewRecorder()

			readHandler.ServeHTTP(recorder, req)

			Expect(recorder.Code).To(Equal(http.StatusBadRequest), "path %q", path)
			Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		},
		Entry("inventory list with undecodable kind", "/api/v1/console/inventory/managed-resources?kind=%ZZ", ""),
		Entry("policy scope with undecodable namespace", "/api/v1/console/policies/scope?namespace=%ZZ", ""),
		Entry("exact managed-resource read with undecodable cluster id", "/api/v1/console/inventory/managed-resources/r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef?cluster_id=%ZZ", "r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
	)

	DescribeTable("UT-AF-2825-D2 [BR-API-021, SI-10]: supplied-but-empty and out-of-range filters are malformed requests",
		func(path, resourceID string) {
			readHandler := newConsoleReadHandler(&consoleAuthorizer{allow: true}, &consoleInventoryStub{page: successfulPage()})
			req := httptest.NewRequest(http.MethodGet, path, http.NoBody)
			if resourceID != "" {
				req.SetPathValue("resourceID", resourceID)
			}
			req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
			recorder := httptest.NewRecorder()

			readHandler.ServeHTTP(recorder, req)

			Expect(recorder.Code).To(Equal(http.StatusBadRequest), "path %q", path)
		},
		Entry("empty cluster_id on inventory list", "/api/v1/console/inventory/managed-resources?cluster_id=", ""),
		Entry("empty namespace on inventory list", "/api/v1/console/inventory/managed-resources?namespace=", ""),
		Entry("empty cursor on inventory list", "/api/v1/console/inventory/managed-resources?cursor=", ""),
		Entry("empty limit on inventory list", "/api/v1/console/inventory/managed-resources?limit=", ""),
		Entry("zero limit on inventory list", "/api/v1/console/inventory/managed-resources?limit=0", ""),
		Entry("limit above the ConsoleLimit maximum of 100", "/api/v1/console/inventory/managed-resources?limit=101", ""),
		Entry("empty cluster_id on policy scope", "/api/v1/console/policies/scope?cluster_id=", ""),
		Entry("empty cluster_id on an exact managed-resource read", "/api/v1/console/inventory/managed-resources/r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef?cluster_id=", "r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
	)

	It("UT-AF-2825-D2-BOUNDARY [BR-API-021]: a limit of exactly 100 is the documented maximum and is accepted", func() {
		readHandler := newConsoleReadHandler(&consoleAuthorizer{allow: true}, &consoleInventoryStub{page: successfulPage()})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/console/inventory/managed-resources?limit=100", http.NoBody)
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
		recorder := httptest.NewRecorder()

		readHandler.ServeHTTP(recorder, req)

		Expect(recorder.Code).To(Equal(http.StatusOK))
	})

	It("UT-AF-2825-D3 [BR-API-021, AU-3]: the budget-rejection fallback body carries the request id for correlation", func() {
		// The oversized projection reaches the budget path with a projection
		// that PASSES service validation: identity fields are re-anchored by
		// recomputing the canonical ID over the oversized Kind (kindPattern
		// has no length cap, unlike Name's DNS-1123 253-char bound), so
		// page.Validate() and validateResource accept the item and the
		// serialized body exceeds the budget guard inside
		// writeConsoleProjectionJSON. The fallback is the shared fail-safe
		// 503 envelope: state, request_id and message (AU-3 correlation).
		const oversizedKindBytes = 3 << 20
		oversizedKind := "K" + strings.Repeat("k", oversizedKindBytes)
		identity := scope.ResourceIdentity{
			Group: "apps", Version: "v1", Kind: oversizedKind, Namespace: "payments", Name: "checkout",
		}
		oversizedID, err := inventory.CanonicalResourceIDChecked(identity)
		Expect(err).NotTo(HaveOccurred())
		oversizedResource := inventory.Resource{
			ClusterID: "", Group: identity.Group, Version: identity.Version, Kind: identity.Kind,
			Namespace: identity.Namespace, Name: identity.Name, Scope: inventory.Scope{Included: true},
		}
		oversizedResource.ID = oversizedID
		Expect(oversizedResource.Validate()).To(Succeed(), "the fixture must pass canonical identity validation so the 503 comes from the budget guard, not a service rejection")
		page := successfulPage()
		page.Items[0] = oversizedResource
		Expect(page.Validate()).To(Succeed(), "the fixture must pass page validation so the 503 comes from the budget guard, not a service rejection")
		service, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			LocalInventory:  &consoleInventoryStub{page: page},
			CurrentPolicies: &consoleCurrentPolicyStub{},
			Authorizer:      &consoleAuthorizer{allow: true},
		})
		Expect(err).NotTo(HaveOccurred())

		const requestID = "req-2825-d3-correlation"
		restHandler := requestid.Middleware(handler.NewConsolePolicyReadHandler(service, logr.Discard()))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/console/inventory/managed-resources", http.NoBody)
		req.Header.Set("X-Request-ID", requestID)
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
		recorder := httptest.NewRecorder()

		restHandler.ServeHTTP(recorder, req)

		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(recorder.Body.String()).NotTo(ContainSubstring("checkout"), "a rejected oversized projection leaks no rows")
		Expect(recorder.Body.String()).To(ContainSubstring(`"state":"unavailable"`))
		Expect(recorder.Body.String()).To(ContainSubstring(`"request_id":"`+requestID+`"`), "the fallback body must let the Console client correlate the 503 to its request (AU-3)")
		Expect(recorder.Body.String()).To(ContainSubstring(`"message":"Console projection unavailable"`))
	})

	It("IT-AF-2825-LINK-001 [BR-API-021, BR-SCOPE-001]: a server-issued hub-local inventory link is followable under the ratified contract", func() {
		// Producer-and-consumer guard: the link the policy-scope projection
		// emits must survive the strict exact-read parser. The History
		// dependency is mandatory (readHistory errors on nil); the exact-read
		// handler reads r.PathValue("resourceID"), which only the real mux
		// sets — hence SetPathValue.
		resource := successfulPage().Items[0]
		service, err := policyread.NewService(policyread.Config{BasePath: "/api/v1/console"}, policyread.Dependencies{
			LocalInventory:  &consoleInventoryStub{page: successfulPage(), resource: resource},
			CurrentPolicies: &consoleCurrentPolicyStub{},
			Authorizer:      &consoleAuthorizer{allow: true},
			History:         &consoleOpenAPIHistoryStub{},
		})
		Expect(err).NotTo(HaveOccurred())

		scopePage, err := service.ListPolicyScope(context.Background(), &auth.UserIdentity{Username: "alice"}, inventory.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(scopePage.Items).NotTo(BeEmpty())
		link := scopePage.Items[0].InventoryLink
		Expect(link).To(HavePrefix("/api/v1/console/inventory/managed-resources/"), "the link targets the exact-read route")

		resourceID := strings.TrimPrefix(link, "/api/v1/console/inventory/managed-resources/")
		restHandler := handler.NewConsolePolicyReadHandler(service, logr.Discard())
		req := httptest.NewRequest(http.MethodGet, link, http.NoBody)
		req.SetPathValue("resourceID", resourceID)
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
		recorder := httptest.NewRecorder()

		restHandler.ServeHTTP(recorder, req)

		Expect(recorder.Code).To(Equal(http.StatusOK), "the server-issued hub-local link must be followable against the strict parser")
		Expect(recorder.Body.String()).To(ContainSubstring(resource.ID))
	})
})
