/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package fmc_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/fleet"
	"github.com/jordigilh/kubernaut/pkg/fleet/fmc"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// resultErrChecker returns a fixed (result, err) pair — the shape the
// scopecache client produces on its unavailable lanes.
type resultErrChecker struct {
	result scope.ScopeResult
	err    error
}

var _ scope.ScopeChecker = (*resultErrChecker)(nil)

func (c *resultErrChecker) Check(context.Context, scope.ResourceIdentity) (scope.ScopeResult, error) {
	return c.result, c.err
}

// UT-FMC-2787-001..004 (#2787, run 47735398055): the remote (FMC) scope
// path returned a completed ScopeUnavailable with an EMPTY reason and
// Retryable=false — the pre-fix wire dropped Reason (json:"-") and the
// decoded result flowed to checkRRScopeWithRetry as a non-retryable
// rejection, bypassing the AF-side #2789 retry that would have absorbed
// the ~1s registry rotation window. These specs pin the contract: the
// wire carries the reason on the unavailable lane, the federated checker
// maps a completed remote unavailable to the retryable unavailable, and
// remote permanent outcomes never lose their typed class.
//
// BR-SCOPE-001, BR-INTEGRATION-065. Controls: SOC2 CC7.2 (typed failure
// classes are reconstructable), FedRAMP SI-10 (decoder strictness
// preserved), OWASP ASVS V5 (strict bounded parsing).
var _ = Describe("#2787: FMC scope reason wire + remote-unavailable retryability", func() {
	remoteCheck := func(checker scope.ScopeChecker) (scope.ScopeResult, error) {
		return checker.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: "remote-cluster", Group: "apps", Version: "v1",
			Kind: "Deployment", Namespace: "prod", Name: "web",
		})
	}

	Describe("UT-FMC-2787-001: a completed remote unavailable maps to retryable with the wire reason", func() {
		It("preserves the decoded reason and sets Retryable so the AF retry absorbs rotation windows", func() {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"state":"unavailable","provenance":"unavailable","reason":"registration_unavailable"}`))
			}))
			defer server.Close()

			result, err := remoteCheck(fleet.NewFederatedScopeChecker(fmc.NewHTTPClient(server.URL), logr.Discard()))

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(scope.ScopeUnavailable))
			Expect(result.Reason).To(Equal("registration_unavailable"),
				"the wire reason must survive into the federated result")
			Expect(result.Retryable).To(BeTrue(),
				"a completed remote unavailable is transient-class: the AF-side #2789 retry must absorb it")
		})

		It("substitutes remote_unavailable when the responder omits the reason", func() {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"state":"unavailable","provenance":"unavailable"}`))
			}))
			defer server.Close()

			result, err := remoteCheck(fleet.NewFederatedScopeChecker(fmc.NewHTTPClient(server.URL), logr.Discard()))

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(scope.ScopeUnavailable))
			Expect(result.Reason).To(Equal("remote_unavailable"),
				"empty-reason unavailables get the typed fallback, never an empty string")
			Expect(result.Retryable).To(BeTrue())
		})
	})

	Describe("UT-FMC-2787-002: a verified remote result passes through unchanged", func() {
		It("does not wrap verified outcomes", func() {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"state":"verified_managed","provenance":"resource-label"}`))
			}))
			defer server.Close()

			result, err := remoteCheck(fleet.NewFederatedScopeChecker(fmc.NewHTTPClient(server.URL), logr.Discard()))

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(scope.ScopeVerifiedManaged))
			Expect(result.Retryable).To(BeFalse())
		})
	})

	Describe("UT-FMC-2787-003: the handler's error path preserves the checker's typed reason", func() {
		// Through the REAL handler wiring — a checker returning (result,
		// err) together, exactly as the scopecache client does.
		serveThroughHandler := func(checker scope.ScopeChecker) *httptest.Server {
			reg := &mockClusterRegistry{clusters: []registry.ClusterInfo{{ID: "remote-cluster"}}}
			handler := fmc.NewHandler(checker, reg, logr.Discard())
			mux := http.NewServeMux()
			handler.RegisterRoutes(mux)
			return httptest.NewServer(mux)
		}
		request := func(server *httptest.Server) (int, scope.ScopeResult) {
			resp, err := http.Get(server.URL + "/api/v1/scope/check?cluster=remote-cluster&group=apps&version=v1&kind=Deployment&namespace=prod&name=web")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			decoded, decErr := fmc.DecodeScopeResponse(resp.Body)
			Expect(decErr).NotTo(HaveOccurred())
			return resp.StatusCode, decoded
		}

		It("a checker error with an unavailable result carries that result's reason in the 503 body", func() {
			server := serveThroughHandler(&resultErrChecker{
				result: scope.ScopeResult{State: scope.ScopeUnavailable, Provenance: scope.ScopeSourceUnavailable, Reason: "partition_unavailable"},
				err:    errors.New("fenced-read dependencies incomplete"),
			})
			defer server.Close()

			status, decoded := request(server)
			Expect(status).To(Equal(http.StatusServiceUnavailable))
			Expect(decoded.State).To(Equal(scope.ScopeUnavailable))
			Expect(decoded.Reason).To(Equal("partition_unavailable"),
				"the checker's typed reason must survive the error path onto the wire")
		})

		It("an invalid result's reason must NOT leak into the unavailable 503", func() {
			server := serveThroughHandler(&resultErrChecker{
				result: scope.ScopeResult{State: scope.ScopeInvalid, Provenance: scope.ScopeSourceUnavailable, Reason: "invalid_resource_gvk"},
				err:    errors.New("should not be surfaced as unavailable reason"),
			})
			defer server.Close()

			status, decoded := request(server)
			Expect(status).To(Equal(http.StatusServiceUnavailable))
			Expect(decoded.Reason).To(BeEmpty(),
				"the guard: only an unavailable result's reason is preserved")
		})
	})

	Describe("UT-FMC-2787-004: a remote permanent outcome with no wire reason is re-classified client-side", func() {
		permanent := func(status int, body string, wantState scope.ScopeState, wantReason string) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()

			result, err := remoteCheck(fleet.NewFederatedScopeChecker(fmc.NewHTTPClient(server.URL), logr.Discard()))

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(wantState))
			Expect(result.Reason).To(Equal(wantReason),
				"the typed class must be synthesized, never an empty reason")
			Expect(result.Retryable).To(BeFalse(),
				"a permanent outcome must not become retryable")
		}

		It("synthesizes cluster_scoped_target_unsupported for an empty-reason unsupported", func() {
			// 422 per scopeStatus(unsupported); the real handler drops the
			// reason on non-unavailable lanes, so this is the wire shape a
			// remote unsupported actually arrives as.
			permanent(http.StatusUnprocessableEntity, `{"state":"unsupported","provenance":"unavailable"}`,
				scope.ScopeUnsupported, "cluster_scoped_target_unsupported")
		})

		It("synthesizes scope_access_denied for an empty-reason unauthorized (RBAC denial class)", func() {
			permanent(http.StatusForbidden, `{"state":"unauthorized","provenance":"unavailable"}`,
				scope.ScopeUnauthorized, "scope_access_denied")
		})

		It("synthesizes invalid_remote_scope_request for an empty-reason invalid (malformed request class)", func() {
			permanent(http.StatusUnprocessableEntity, `{"state":"invalid","provenance":"unavailable"}`,
				scope.ScopeInvalid, "invalid_remote_scope_request")
		})
	})

	Describe("UT-FMC-2787-005: decoder/server symmetry — a reason on a non-unavailable body is discarded", func() {
		It("a nonconforming responder cannot attach a reason to a verified outcome", func() {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"state":"verified_managed","provenance":"resource-label","reason":"forged"}`))
			}))
			defer server.Close()

			result, err := remoteCheck(fleet.NewFederatedScopeChecker(fmc.NewHTTPClient(server.URL), logr.Discard()))

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(scope.ScopeVerifiedManaged))
			Expect(result.Reason).To(BeEmpty(),
				"the server only emits reasons on the unavailable lane; the decoder must mirror that gate")
		})

		It("a misplaced reason on a permanent outcome is discarded and the class is still synthesized", func() {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"state":"unsupported","provenance":"unavailable","reason":"forged"}`))
			}))
			defer server.Close()

			result, err := remoteCheck(fleet.NewFederatedScopeChecker(fmc.NewHTTPClient(server.URL), logr.Discard()))

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(scope.ScopeUnsupported))
			Expect(result.Reason).To(Equal("cluster_scoped_target_unsupported"),
				"a nonconforming responder's misplaced reason must not override the synthesized class")
			Expect(result.Retryable).To(BeFalse())
		})
	})
})
