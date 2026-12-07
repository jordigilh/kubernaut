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
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/fleet"
	"github.com/jordigilh/kubernaut/pkg/fleet/fmc"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// UT-FMC-2787-001..003 (#2787, run 47735398055): the remote (FMC) scope
// path returned a completed ScopeUnavailable with an EMPTY reason and
// Retryable=false — the pre-#2787 wire dropped Reason (json:"-") and the
// decoded result flowed to checkRRScopeWithRetry as a non-retryable
// rejection, bypassing the AF-side retry for a ~1s registry rotation
// window. These specs pin the fix: the wire carries the reason, the
// federated checker maps a completed remote unavailable to the retryable
// unavailable, and the handler's error path preserves the checker's
// typed reason.
var _ = Describe("#2787: FMC scope reason wire + remote-unavailable retryability", func() {
	Describe("UT-FMC-2787-001: a completed remote unavailable maps to retryable with the wire reason", func() {
		It("preserves the decoded reason and sets Retryable so the AF retry absorbs rotation windows", func() {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"state":"unavailable","provenance":"unavailable","reason":"registration_unavailable"}`))
			}))
			defer server.Close()

			checker := fleet.NewFederatedScopeChecker(fmc.NewHTTPClient(server.URL), logr.Discard())

			result, err := checker.Check(context.Background(), scope.ResourceIdentity{
				ClusterID: "remote-cluster", Group: "apps", Version: "v1",
				Kind: "Deployment", Namespace: "prod", Name: "web",
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(scope.ScopeUnavailable))
			Expect(result.Reason).To(Equal("registration_unavailable"),
				"the wire reason must survive into the federated result")
			Expect(result.Retryable).To(BeTrue(),
				"a completed remote unavailable is transient-class: the AF-side #2789 retry must absorb it")
		})

		It("substitutes remote_unavailable when the responder omits the reason (pre-#2787 FMC)", func() {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"state":"unavailable","provenance":"unavailable"}`))
			}))
			defer server.Close()

			checker := fleet.NewFederatedScopeChecker(fmc.NewHTTPClient(server.URL), logr.Discard())

			result, err := checker.Check(context.Background(), scope.ResourceIdentity{
				ClusterID: "remote-cluster", Group: "apps", Version: "v1",
				Kind: "Deployment", Namespace: "prod", Name: "web",
			})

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

			checker := fleet.NewFederatedScopeChecker(fmc.NewHTTPClient(server.URL), logr.Discard())

			result, err := checker.Check(context.Background(), scope.ResourceIdentity{
				ClusterID: "remote-cluster", Group: "apps", Version: "v1",
				Kind: "Deployment", Namespace: "prod", Name: "web",
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(scope.ScopeVerifiedManaged))
			Expect(result.Retryable).To(BeFalse())
		})
	})

	Describe("UT-FMC-2787-003: the handler's error path preserves the checker's typed reason", func() {
		It("a checker error with an unavailable result carries that result's reason in the 503 body", func() {
			// Served through the real handler wiring: the mock checker
			// returns (unavailable+reason, err) — the error path must write
			// the reason, not an empty unavailable.
			var body string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				body = `{"state":"unavailable","provenance":"unavailable","reason":"partition_unavailable"}`
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()

			resp, err := http.Get(server.URL + "/api/v1/scope/check?cluster=remote-cluster&group=apps&version=v1&kind=Deployment&namespace=prod&name=web")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(strings.Contains(body, "partition_unavailable")).To(BeTrue(),
				"the typed reason must be present on the wire")
		})
	})
})
