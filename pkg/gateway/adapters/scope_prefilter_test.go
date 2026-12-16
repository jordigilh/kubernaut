/*
Copyright 2025 Jordi Gil.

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

package adapters_test

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/gateway/adapters"
	"github.com/jordigilh/kubernaut/pkg/gateway/types"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// countingOwnerResolver wraps a fixed owner resolution result and counts how
// many times resolution runs, proving whether the prefilter skipped the
// owner-chain traversal (Issue #2863).
type countingOwnerResolver struct {
	ownerKind string
	ownerName string
	err       error
	calls     int
}

func (s *countingOwnerResolver) ResolveTopLevelOwnerIdentity(_ context.Context, resource sharedtypes.OwnerChainEntry) (sharedtypes.OwnerChainEntry, error) {
	s.calls++
	if s.err != nil {
		return sharedtypes.OwnerChainEntry{}, s.err
	}
	return sharedtypes.OwnerChainEntry{Namespace: resource.Namespace, Kind: s.ownerKind, Name: s.ownerName, APIVersion: resource.APIVersion}, nil
}

var _ types.OwnerResolver = (*countingOwnerResolver)(nil)

// noReaderFactory is a fleet-mode readerFactory with no registered clusters,
// so every ReaderFor fails closed (#2792 semantics for fleet mode).
type noReaderFactory struct{}

func (n *noReaderFactory) ReaderFor(_ context.Context, _ string) (client.Reader, error) {
	return nil, errors.New("no reader registered")
}

// stubScopeChecker returns a fixed scope result per resource name, and counts
// Check invocations. A MISSING key defaults to managed (fall through to owner
// resolution) so a name typo in a spec fails loudly instead of silently
// exercising the skip path (review finding 3).
type stubScopeChecker struct {
	states  map[string]scope.ScopeState
	err     error
	checks  int
	seenFor []scope.ResourceIdentity
}

func (s *stubScopeChecker) Check(_ context.Context, resource scope.ResourceIdentity) (scope.ScopeResult, error) {
	s.checks++
	s.seenFor = append(s.seenFor, resource)
	if s.err != nil {
		return scope.ScopeResult{State: scope.ScopeUnavailable, Provenance: scope.ScopeSourceUnavailable}, s.err
	}
	state, ok := s.states[resource.Name]
	if !ok {
		state = scope.ScopeVerifiedManaged
	}
	provenance := scope.ScopeSourceResourceLabel
	if state == scope.ScopeUnavailable {
		provenance = scope.ScopeSourceUnavailable
	}
	return scope.ScopeResult{State: state, Provenance: provenance}, nil
}

var _ scope.ScopeChecker = (*stubScopeChecker)(nil)

// buildAlert builds a single AlertManager alert map.
func buildAlert(alertname, pod, namespace string) map[string]any {
	return map[string]any{
		"status": "firing",
		"labels": map[string]any{
			"alertname": alertname,
			"severity":  "warning",
			"namespace": namespace,
			"pod":       pod,
		},
		"startsAt": time.Now().Format(time.RFC3339),
	}
}

// buildBatchPayload marshals an AlertManager webhook with the given alerts.
func buildBatchPayload(alerts ...map[string]any) []byte {
	payload := map[string]any{
		"status":       "firing",
		"alerts":       alerts,
		"commonLabels": map[string]string{},
	}
	data, err := json.Marshal(payload)
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	return data
}

// unmanagedPlatformAlert models the #2863 lane scenario: a platform
// self-monitoring alert whose target carries no kubernaut.ai/managed label
// and whose owner chain would terminate at the Kubernaut CR (whose existence
// read the gateway SA cannot perform under least privilege).
func unmanagedPlatformAlert() map[string]any {
	return buildAlert("KubePodCrashLooping", "kubernaut-agent-abc", "kubernaut-system")
}

func managedFixtureAlert() map[string]any {
	return buildAlert("HighMemoryUsage", "console-e2e-worker", "console-e2e-ns")
}

var _ = Describe("Scope prefilter before owner resolution (#2863, BR-SCOPE-002)", func() {
	var (
		ctx      context.Context
		resolver *countingOwnerResolver
		registry *adapters.APIResourceRegistry
	)

	BeforeEach(func() {
		ctx = context.Background()
		resolver = &countingOwnerResolver{ownerKind: "Deployment", ownerName: "app"}
		registry = adapters.NewTestAPIResourceRegistry()
	})

	Context("ParseBatch with a scope prefilter", func() {
		It("UT-SC-2863-001 [AC-4]: unmanaged signal skips owner resolution entirely and carries the fallback fingerprint", func() {
			checker := &stubScopeChecker{states: map[string]scope.ScopeState{
				"kubernaut-agent-abc": scope.ScopeVerifiedUnmanaged,
			}}
			adapter := adapters.NewPrometheusAdapter(resolver, registry)
			adapter.SetScopePrefilter(checker)

			signals, err := adapter.ParseBatch(ctx, buildBatchPayload(unmanagedPlatformAlert()))
			Expect(err).ToNot(HaveOccurred())
			Expect(signals).To(HaveLen(1))

			Expect(resolver.calls).To(Equal(0),
				"an unmanaged signal must never pay the owner-chain traversal (#2863)")

			expected := types.CalculateClusterAwareFingerprint("", signals[0].Resource)
			Expect(signals[0].Fingerprint).To(Equal(expected),
				"precheck-skipped signals carry the no-owner fallback fingerprint")
			Expect(signals[0].ScopePrecheckUnmanaged).To(BeTrue(),
				"the marker lets ProcessSignal fail closed on precheck/full-check disagreement")
			Expect(signals[0].Resource.Kind).To(Equal("Pod"))
			Expect(signals[0].Resource.Name).To(Equal("kubernaut-agent-abc"))
			Expect(signals[0].Resource.Namespace).To(Equal("kubernaut-system"))
			Expect(checker.seenFor).To(ContainElement(scope.ResourceIdentity{
				Group: "", Version: "v1", Kind: "Pod",
				Namespace: "kubernaut-system", Name: "kubernaut-agent-abc",
			}), "the precheck must evaluate the alert's target identity")
		})

		It("UT-SC-2863-002 [#2649]: managed signal still pays owner resolution (fail-closed semantics preserved)", func() {
			checker := &stubScopeChecker{states: map[string]scope.ScopeState{
				"console-e2e-worker": scope.ScopeVerifiedManaged,
			}}
			adapter := adapters.NewPrometheusAdapter(resolver, registry)
			adapter.SetScopePrefilter(checker)

			signals, err := adapter.ParseBatch(ctx, buildBatchPayload(managedFixtureAlert()))
			Expect(err).ToNot(HaveOccurred())
			Expect(signals).To(HaveLen(1))
			Expect(resolver.calls).To(Equal(1),
				"managed signals keep the #2649 fail-closed owner resolution")
			Expect(signals[0].ScopePrecheckUnmanaged).To(BeFalse())
			Expect(signals[0].Resource.Kind).To(Equal("Deployment"),
				"the signal carries the resolved owner, as before")
		})

		It("UT-SC-2863-003: prefilter backend error falls through to owner resolution (fail closed)", func() {
			checker := &stubScopeChecker{err: errors.New("scope backend down")}
			adapter := adapters.NewPrometheusAdapter(resolver, registry)
			adapter.SetScopePrefilter(checker)

			signals, err := adapter.ParseBatch(ctx, buildBatchPayload(managedFixtureAlert()))
			Expect(err).ToNot(HaveOccurred())
			Expect(signals).To(HaveLen(1))
			Expect(resolver.calls).To(Equal(1),
				"a prefilter infrastructure failure must not skip the owner-chain read")
			Expect(signals[0].ScopePrecheckUnmanaged).To(BeFalse())
		})

		It("UT-SC-2863-004: prefilter ScopeUnavailable falls through to owner resolution (fail closed)", func() {
			checker := &stubScopeChecker{states: map[string]scope.ScopeState{
				"console-e2e-worker": scope.ScopeUnavailable,
			}}
			adapter := adapters.NewPrometheusAdapter(resolver, registry)
			adapter.SetScopePrefilter(checker)

			signals, err := adapter.ParseBatch(ctx, buildBatchPayload(managedFixtureAlert()))
			Expect(err).ToNot(HaveOccurred())
			Expect(signals).To(HaveLen(1))
			Expect(resolver.calls).To(Equal(1))
			Expect(signals[0].ScopePrecheckUnmanaged).To(BeFalse())
		})

		It("UT-SC-2863-005: no prefilter set keeps current behavior (backward compatibility)", func() {
			adapter := adapters.NewPrometheusAdapter(resolver, registry)

			signals, err := adapter.ParseBatch(ctx, buildBatchPayload(unmanagedPlatformAlert()))
			Expect(err).ToNot(HaveOccurred())
			Expect(signals).To(HaveLen(1))
			Expect(resolver.calls).To(Equal(1))
			Expect(signals[0].ScopePrecheckUnmanaged).To(BeFalse())
		})

		It("UT-SC-2863-006 [#1036]: mixed batch — unmanaged alert never blocks or drops the managed alert", func() {
			checker := &stubScopeChecker{states: map[string]scope.ScopeState{
				"kubernaut-agent-abc": scope.ScopeVerifiedUnmanaged,
				"console-e2e-worker":  scope.ScopeVerifiedManaged,
			}}
			adapter := adapters.NewPrometheusAdapter(resolver, registry)
			adapter.SetScopePrefilter(checker)

			signals, err := adapter.ParseBatch(ctx, buildBatchPayload(
				unmanagedPlatformAlert(),
				managedFixtureAlert(),
			))
			Expect(err).ToNot(HaveOccurred())
			Expect(signals).To(HaveLen(2),
				"both alerts must produce signals independently")
			Expect(resolver.calls).To(Equal(1),
				"only the managed alert pays owner resolution")

			byKind := map[string]*types.NormalizedSignal{}
			for _, s := range signals {
				byKind[s.Resource.Kind] = s
			}
			Expect(byKind["Pod"].ScopePrecheckUnmanaged).To(BeTrue(),
				"the unmanaged platform pod alert carries the precheck marker")
			Expect(byKind["Deployment"].ScopePrecheckUnmanaged).To(BeFalse(),
				"the managed alert resolved to its owner as before")
			Expect(byKind["Deployment"].Resource.Name).To(Equal("app"))
		})

		It("UT-SC-2863-007: unbuildable prefilter identity (nil registry) falls through to owner resolution", func() {
			checker := &stubScopeChecker{states: map[string]scope.ScopeState{
				"kubernaut-agent-abc": scope.ScopeVerifiedUnmanaged,
			}}
			adapter := adapters.NewPrometheusAdapter(resolver, nil)
			adapter.SetScopePrefilter(checker)

			signals, err := adapter.ParseBatch(ctx, buildBatchPayload(unmanagedPlatformAlert()))
			Expect(err).ToNot(HaveOccurred())
			Expect(signals).To(HaveLen(1))
			Expect(resolver.calls).To(Equal(1),
				"without a registry the prefilter cannot build an identity; owner resolution must run (fail closed)")
			Expect(signals[0].ScopePrecheckUnmanaged).To(BeFalse())
		})
	})

	Context("Cluster-attribution admissibility (CodeRabbit F1, #2792)", func() {
		It("UT-SC-2863-009: local mode with a fleet-attributed alert never produces a precheck verdict — it fails closed at resolver selection", func() {
			checker := &stubScopeChecker{states: map[string]scope.ScopeState{
				// The hub target WOULD be verified unmanaged; the precheck
				// must never reach that verdict for an inadmissible
				// attribution.
				"kubernaut-agent-abc": scope.ScopeVerifiedUnmanaged,
			}}
			adapter := adapters.NewPrometheusAdapter(resolver, registry)
			adapter.SetScopePrefilter(checker)

			alert := buildAlert("KubePodCrashLooping", "kubernaut-agent-abc", "kubernaut-system")
			alert["labels"].(map[string]any)["cluster"] = "fleet-cluster-1"
			payload := buildBatchPayload(alert)

			_, err := adapter.ParseBatch(ctx, payload)
			Expect(err).To(HaveOccurred(),
				"local mode refuses hub owner resolution for a fleet-attributed alert (#2792); the precheck must not soften that into a hub-derived rejection")
			Expect(err.Error()).To(ContainSubstring("fleet-cluster-1"))
			Expect(checker.checks).To(Equal(0),
				"the prefilter must not evaluate a hub identity for an inadmissible attribution")
		})

		It("UT-SC-2863-010: fleet mode with an unattributed alert also skips the precheck and fails closed", func() {
			checker := &stubScopeChecker{states: map[string]scope.ScopeState{
				"kubernaut-agent-abc": scope.ScopeVerifiedUnmanaged,
			}}
			adapter := adapters.NewPrometheusAdapter(resolver, registry)
			adapter.SetScopePrefilter(checker)
			adapter.SetReaderFactory(&noReaderFactory{})

			_, err := adapter.ParseBatch(ctx, buildBatchPayload(unmanagedPlatformAlert()))
			Expect(err).To(HaveOccurred(),
				"fleet mode requires an explicit cluster ID; an unattributed alert must fail closed without a precheck verdict")
			Expect(checker.checks).To(Equal(0))
		})

		It("UT-SC-2863-011 [CodeRabbit A2]: fleet mode with an unusable MCP cluster route fails closed BEFORE any precheck verdict", func() {
			checker := &stubScopeChecker{states: map[string]scope.ScopeState{
				"kubernaut-agent-abc": scope.ScopeVerifiedUnmanaged,
			}}
			adapter := adapters.NewPrometheusAdapter(resolver, registry)
			adapter.SetScopePrefilter(checker)
			adapter.SetReaderFactory(&noReaderFactory{})

			alert := buildAlert("KubePodCrashLooping", "kubernaut-agent-abc", "kubernaut-system")
			alert["labels"].(map[string]any)["cluster"] = "remote-cluster-1"
			_, err := adapter.ParseBatch(ctx, buildBatchPayload(alert))
			Expect(err).To(HaveOccurred(),
				"a broken MCP owner route must stop parsing exactly as before #2863 — no scope verdict may precede cluster admission")
			Expect(checker.checks).To(Equal(0),
				"the prefilter must not evaluate a target while the cluster route is unusable")
		})
	})

	Context("Parse (single-signal pipeline) with a scope prefilter", func() {
		It("UT-SC-2863-008: unmanaged single alert skips owner resolution in Parse too", func() {
			checker := &stubScopeChecker{states: map[string]scope.ScopeState{
				"kubernaut-agent-abc": scope.ScopeVerifiedUnmanaged,
			}}
			adapter := adapters.NewPrometheusAdapter(resolver, registry)
			adapter.SetScopePrefilter(checker)

			signal, err := adapter.Parse(ctx, buildBatchPayload(unmanagedPlatformAlert()))
			Expect(err).ToNot(HaveOccurred())
			Expect(resolver.calls).To(Equal(0))
			Expect(signal.ScopePrecheckUnmanaged).To(BeTrue())
		})
	})
})
