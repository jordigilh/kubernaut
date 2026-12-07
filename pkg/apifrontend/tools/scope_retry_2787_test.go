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

package tools_test

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// scriptedScopeChecker serves a configurable sequence of scope results so
// specs can drive the #2787 retry policy (Retryable cluster_unknown during
// a fleet-registry rotation window) and the instant-fail branches
// (missing_cluster_attribution) deterministically.
type scriptedScopeChecker struct {
	results []scope.ScopeResult
	errs    []error
	calls   atomic.Int32
}

func (c *scriptedScopeChecker) Check(_ context.Context, _ scope.ResourceIdentity) (scope.ScopeResult, error) {
	idx := int(c.calls.Add(1)) - 1
	if idx < len(c.errs) && c.errs[idx] != nil {
		return c.results[idx], c.errs[idx]
	}
	if idx < len(c.results) {
		return c.results[idx], nil
	}
	return c.results[len(c.results)-1], nil
}

func (c *scriptedScopeChecker) callCount() int { return int(c.calls.Load()) }

func unavailableResult(reason string, retryable bool) scope.ScopeResult {
	return scope.ScopeResult{
		State:      scope.ScopeUnavailable,
		Provenance: scope.ScopeSourceUnavailable,
		Reason:     reason,
		Retryable:  retryable,
	}
}

// UT-AF-2787-001..004 (#2787, AU-3): the fleet scope checker's
// instant-fail branches previously produced a fail-closed RR rejection
// with NO log line and a generic audit reason — three weeks of this
// failure family were judged flake partly because the discriminator
// (missing_cluster_attribution vs cluster_unknown vs remote failure) was
// invisible in artifacts. These specs pin the #2787 hardening: the typed
// reason surfaces in the rejection detail, Retryable results retry with
// a bounded backoff before failing closed, and non-retryable request
// defects fail fast without retry noise.
var _ = Describe("#2787: scope fail-closed hardening (typed reason + bounded retry)", func() {
	Describe("UT-AF-2787-001: a Retryable cluster_unknown result retries and succeeds within the window", func() {
		It("converts a transient registry-rotation miss into a verified scope", func() {
			checker := &scriptedScopeChecker{results: []scope.ScopeResult{
				unavailableResult("cluster_unknown", true),
				unavailableResult("cluster_unknown", true),
				{State: scope.ScopeVerifiedManaged, Provenance: scope.ScopeSourceResourceLabel},
			}}

			result, err := tools.CheckRRScopeForTest(context.Background(), checker, scope.ResourceIdentity{
				ClusterID: "spoke-1", Namespace: "prod", Kind: "Deployment", Name: "web",
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(scope.ScopeVerifiedManaged))
			Expect(checker.callCount()).To(Equal(3),
				"the two Retryable misses must each be retried before the verified result")
		})
	})

	Describe("UT-AF-2787-002: a persistently Retryable result fails closed after the bounded attempts", func() {
		It("returns the final result with its typed reason for the fail-closed path", func() {
			checker := &scriptedScopeChecker{results: []scope.ScopeResult{
				unavailableResult("cluster_unknown", true),
			}}

			result, err := tools.CheckRRScopeForTest(context.Background(), checker, scope.ResourceIdentity{
				ClusterID: "spoke-1", Namespace: "prod", Kind: "Deployment", Name: "web",
			})

			Expect(err).NotTo(HaveOccurred(), "the retry policy returns the result; the caller's fail-closed path decides")
			Expect(result.State).To(Equal(scope.ScopeUnavailable))
			Expect(result.Reason).To(Equal("cluster_unknown"))
			Expect(checker.callCount()).To(Equal(3),
				"exactly the bounded attempt count — no unbounded retry loop")
		})
	})

	Describe("UT-AF-2787-003: a non-retryable result fails fast without retries", func() {
		It("missing_cluster_attribution is a request defect — one call, no backoff", func() {
			checker := &scriptedScopeChecker{results: []scope.ScopeResult{
				{State: scope.ScopeInvalid, Provenance: scope.ScopeSourceUnavailable, Reason: "missing_cluster_attribution"},
			}}

			result, err := tools.CheckRRScopeForTest(context.Background(), checker, scope.ResourceIdentity{
				ClusterID: "", Namespace: "prod", Kind: "Deployment", Name: "web",
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(scope.ScopeInvalid))
			Expect(result.Reason).To(Equal("missing_cluster_attribution"))
			Expect(checker.callCount()).To(Equal(1),
				"a request defect must fail loudly and immediately, not be retried into noise")
		})
	})

	Describe("UT-AF-2787-004: a hard checker error returns immediately", func() {
		It("transport errors are not retried by the scope policy", func() {
			checker := &scriptedScopeChecker{
				results: []scope.ScopeResult{unavailableResult("remote_scope_failed", false)},
				errs:    []error{errors.New("scope backend unreachable")},
			}

			_, err := tools.CheckRRScopeForTest(context.Background(), checker, scope.ResourceIdentity{
				ClusterID: "spoke-1", Namespace: "prod", Kind: "Deployment", Name: "web",
			})

			Expect(err).To(HaveOccurred())
			Expect(checker.callCount()).To(Equal(1))
		})
	})

	Describe("UT-AF-2787-005: context cancellation during the retry backoff aborts promptly", func() {
		It("honors the caller's deadline instead of sleeping through it", func() {
			checker := &scriptedScopeChecker{results: []scope.ScopeResult{
				unavailableResult("cluster_unknown", true),
			}}
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				time.Sleep(50 * time.Millisecond)
				cancel()
			}()

			start := time.Now()
			_, err := tools.CheckRRScopeForTest(ctx, checker, scope.ResourceIdentity{
				ClusterID: "spoke-1", Namespace: "prod", Kind: "Deployment", Name: "web",
			})

			Expect(err).To(MatchError(context.Canceled))
			Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second),
				"cancellation must interrupt the backoff, not wait out the full retry budget")
		})
	})

	Describe("UT-AF-2787-006: scopeRejectedReason surfaces the typed discriminator", func() {
		It("the audit reason carries the checker's Reason, not the generic fallback", func() {
			invalid := scope.ScopeResult{State: scope.ScopeInvalid, Reason: "missing_cluster_attribution"}
			empty := scope.ScopeResult{}
			Expect(tools.ScopeRejectedReasonForTest(
				unavailableResult("cluster_unknown", true), nil)).To(Equal("cluster_unknown"))
			Expect(tools.ScopeRejectedReasonForTest(invalid, nil)).To(Equal("missing_cluster_attribution"))
			Expect(tools.ScopeRejectedReasonForTest(empty, errors.New("boom"))).To(Equal("remote_scope_failed"))
			Expect(tools.ScopeRejectedReasonForTest(empty, nil)).To(Equal("scope validation unavailable"))
		})
	})
})
