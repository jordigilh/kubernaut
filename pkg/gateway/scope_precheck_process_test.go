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

package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	gatewaypkg "github.com/jordigilh/kubernaut/pkg/gateway"
	"github.com/jordigilh/kubernaut/pkg/gateway/adapters"
	"github.com/jordigilh/kubernaut/pkg/gateway/config"
	"github.com/jordigilh/kubernaut/pkg/gateway/metrics"
	"github.com/jordigilh/kubernaut/pkg/gateway/types"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	"github.com/prometheus/client_golang/prometheus"
	"os"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ========================================
// Issue #2863: scope precheck marker consumed by ProcessSignal
// ========================================
//
// The Prometheus adapter skips owner-chain resolution for signals its scope
// prefilter proved unmanaged (BR-SCOPE-002). ProcessSignal re-runs the full
// scope check (defense in depth); when the two disagree — the full check
// authorizes a signal whose owner resolution was skipped — the signal must
// fail closed so no RemediationRequest is ever created from a fallback
// (target-level) fingerprint where the owner-chain fingerprint was owed
// (BR-GATEWAY-004).
//
// Business Requirements:
// - BR-SCOPE-002: Gateway Signal Filtering (AC-4 rejection contract)
// - BR-GATEWAY-004: Owner-chain fingerprint integrity
// - #2649: fail-closed owner resolution for managed signals
//

var _ = Describe("BR-SCOPE-002/#2863: precheck marker handling in ProcessSignal", func() {
	var (
		ctx        context.Context
		k8sClient  client.Client
		metricsIns *metrics.Metrics
	)

	BeforeEach(func() {
		ctx = context.Background()
		k8sClient = newTestK8sClient("test-scope-precheck")
		metricsIns = metrics.NewMetricsWithRegistry(prometheus.NewRegistry())
	})

	// Test IDs UT-SC-2863-001..008 live in the adapters package
	// (scope_prefilter_test.go); UT-GW-2863-009 is intentionally unused
	// (numbering gap, #2863 review pass 2).
	It("UT-GW-2863-010 [BR-GATEWAY-004]: precheck-unmanaged signal that the full check authorizes fails closed (no RR)", func() {
		mockScope := &mockScopeChecker{managed: true}
		gwServer, err := newTestGatewayServer(k8sClient, metricsIns, mockScope)
		Expect(err).ToNot(HaveOccurred())

		signal, err := parsePrometheusSignal(ctx, "test-scope-precheck", "HighCPU", "payment-api-789")
		Expect(err).ToNot(HaveOccurred())
		signal.ScopePrecheckUnmanaged = true

		_, err = gwServer.ProcessSignal(ctx, signal)
		Expect(err).To(HaveOccurred(),
			"a managed verdict on a precheck-skipped signal must fail closed: the fingerprint is target-level, not owner-chain")
		Expect(err.Error()).To(ContainSubstring("owner resolution"))

		Expect(getMetricValue(metricsIns.SignalsRejectedTotal, gatewaypkg.RejectionReasonScopePrecheckDisagreement)).To(Equal(float64(1)),
			"the disagreement must be observable on SignalsRejectedTotal (#2863 review finding 2)")

		var rrList remediationv1alpha1.RemediationRequestList
		Expect(k8sClient.List(ctx, &rrList)).To(Succeed())
		Expect(rrList.Items).To(BeEmpty(),
			"no RemediationRequest may be created from a fallback fingerprint when the owner-chain fingerprint was owed")
	})

	// Accepted #2863 semantics (review finding 1): the whitelist is the
	// target-or-namespace label, NOT the resolved owner's — a labeled owner no
	// longer rescues an unlabeled target in an unlabeled namespace; such
	// signals get the actionable rejection with instructions to label the
	// target or its namespace (see prefilterUnmanaged's doc comment).
	It("UT-GW-2863-011 [BR-SCOPE-002/AC-4]: precheck-unmanaged signal confirmed unmanaged gets the actionable rejection", func() {
		mockScope := &mockScopeChecker{managed: false}
		gwServer, err := newTestGatewayServer(k8sClient, metricsIns, mockScope)
		Expect(err).ToNot(HaveOccurred())

		signal, err := parsePrometheusSignal(ctx, "test-scope-precheck", "HighCPU", "kubernaut-agent-abc")
		Expect(err).ToNot(HaveOccurred())
		signal.ScopePrecheckUnmanaged = true

		response, err := gwServer.ProcessSignal(ctx, signal)
		Expect(err).ToNot(HaveOccurred())
		Expect(response.Status).To(Equal(gatewaypkg.StatusRejected))
		Expect(response.Rejection).ToNot(BeNil())
		Expect(response.Rejection.Reason).To(Equal(gatewaypkg.RejectionReasonUnmanagedResource))
		Expect(response.Rejection.Action).To(ContainSubstring("kubectl label"),
			"BR-SCOPE-002/AC-4: the rejection carries actionable label instructions")
		Expect(response.Rejection.Action).To(ContainSubstring("resolved owner"),
			"CodeRabbit round-4: the precheck rejection explains the two-gate policy — labeling the target clears the rejection, but the owner must also pass scope")

		var rrList remediationv1alpha1.RemediationRequestList
		Expect(k8sClient.List(ctx, &rrList)).To(Succeed())
		Expect(rrList.Items).To(BeEmpty())
	})

	It("UT-GW-2863-012 [BR-INTEGRATION-065/CodeRabbit A3]: a fleet signal's rejection names the verified cluster in the kubectl instructions", func() {
		mockScope := &mockScopeChecker{managed: false}
		gwServer, err := newTestGatewayServer(k8sClient, metricsIns, mockScope)
		Expect(err).ToNot(HaveOccurred())

		signal, err := parsePrometheusSignal(ctx, "test-scope-precheck", "HighCPU", "kubernaut-agent-abc")
		Expect(err).ToNot(HaveOccurred())
		signal.ClusterID = "fleet-cluster-1"
		signal.ScopePrecheckUnmanaged = true

		response, err := gwServer.ProcessSignal(ctx, signal)
		Expect(err).ToNot(HaveOccurred())
		Expect(response.Status).To(Equal(gatewaypkg.StatusRejected))
		Expect(response.Rejection.Action).To(ContainSubstring("--context fleet-cluster-1"),
			"a mixed-cluster batch must not let the operator apply the label from the wrong context")
		Expect(response.Rejection.Resource).To(HavePrefix("fleet-cluster-1:"),
			"the resource reference identifies the verified source cluster")
	})

	It("UT-GW-2863-013 [BR-SCOPE-002/CodeRabbit round-3]: a grouped kind's rejection uses the fully-qualified resource in the kubectl advice", func() {
		mockScope := &mockScopeChecker{managed: false}
		gwServer, err := newTestGatewayServer(k8sClient, metricsIns, mockScope)
		Expect(err).ToNot(HaveOccurred())

		// An unqualified "deployment" in the corrective command could resolve
		// to another API group with an identically named object; the verified
		// group (apps) must qualify it.
		signal := &types.NormalizedSignal{
			Fingerprint: "test-fingerprint-group-qualify",
			SignalName:  "HighCPU",
			Severity:    "warning",
			Namespace:   "production",
			Resource: types.ResourceIdentifier{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       "api",
			},
		}

		response, err := gwServer.ProcessSignal(ctx, signal)
		Expect(err).ToNot(HaveOccurred())
		Expect(response.Status).To(Equal(gatewaypkg.StatusRejected))
		Expect(response.Rejection.Action).To(ContainSubstring("deployment.apps api "),
			"the corrective command must target the verified API group, not an arbitrary kind match")
	})
})

// perResourceScopeChecker routes unmanaged/managed verdicts by resource name so
// a mixed HTTP-level batch can exercise both outcomes in one request.
type perResourceScopeChecker struct {
	mockScopeChecker
	managedNames map[string]bool
}

func (p *perResourceScopeChecker) Check(ctx context.Context, resource scope.ResourceIdentity) (scope.ScopeResult, error) {
	p.callCount++
	if managed, ok := p.managedNames[resource.Name]; ok {
		p.managed = managed
	} else {
		p.managed = false
	}
	return p.mockScopeChecker.Check(ctx, resource)
}

var _ scope.ScopeChecker = (*perResourceScopeChecker)(nil)

// laneFailingOwnerResolver reproduces the #2863 lane behavior: owner-chain
// resolution fails (and would block ~10s) for platform pods whose chains
// terminate at the Kubernaut CR, and succeeds for workload-fixture targets.
// It counts calls so tests can prove the prefilter skipped the traversal.
type laneFailingOwnerResolver struct {
	calls int
}

func (s *laneFailingOwnerResolver) ResolveTopLevelOwnerIdentity(_ context.Context, resource sharedtypes.OwnerChainEntry) (sharedtypes.OwnerChainEntry, error) {
	s.calls++
	if resource.Namespace == "kubernaut-system" {
		return sharedtypes.OwnerChainEntry{}, errors.New("Timeout: failed waiting for *v1.PartialObjectMetadata Informer to sync")
	}
	return sharedtypes.OwnerChainEntry{Namespace: resource.Namespace, Kind: "Deployment", Name: "console-e2e-app", APIVersion: resource.APIVersion}, nil
}

var _ types.OwnerResolver = (*laneFailingOwnerResolver)(nil)

var _ = Describe("IT-GW-2863-002 [#1036/#2863]: mixed AlertManager batch through the HTTP handler", func() {
	It("rejects the unmanaged platform alert cheaply and still creates the RR for the managed fixture alert", func() {
		ctx := context.Background()
		k8sClient := newTestK8sClient("test-scope-precheck-http")
		metricsInstance := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())

		checker := &perResourceScopeChecker{managedNames: map[string]bool{
			// Both keys: the prefilter checks the alert's target (the pod)
			// before owner resolution, while the authoritative scope check
			// runs after resolution, when signal.Resource is the owner.
			"console-e2e-worker": true,
			"console-e2e-app":    true,
		}}
		gwServer, err := newTestGatewayServer(k8sClient, metricsInstance, checker)
		Expect(err).ToNot(HaveOccurred())

		// The owner resolver fails (and would block ~10s in the lane) for the
		// unmanaged platform pod — before the fix its failed resolution
		// poisoned the whole batch (#2863) — and succeeds for the fixture pod.
		resolver := &laneFailingOwnerResolver{}
		adapter := adapters.NewPrometheusAdapter(resolver, adapters.NewTestAPIResourceRegistry(), logr.Discard())
		adapter.SetScopePrefilter(checker)
		Expect(gwServer.RegisterAdapter(adapter)).To(Succeed())

		payload := `{
			"status": "firing",
			"commonLabels": {},
			"alerts": [
				{
					"status": "firing",
					"labels": {
						"alertname": "KubePodCrashLooping",
						"severity": "critical",
						"namespace": "kubernaut-system",
						"pod": "kubernaut-agent-abc"
					},
					"startsAt": "` + time.Now().Format(time.RFC3339) + `"
				},
				{
					"status": "firing",
					"labels": {
						"alertname": "HighMemoryUsage",
						"severity": "warning",
						"namespace": "console-e2e-ns",
						"pod": "console-e2e-worker"
					},
					"startsAt": "` + time.Now().Format(time.RFC3339) + `"
				}
			]
		}`

		req := httptest.NewRequest(http.MethodPost, "/api/v1/signals/prometheus", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gwServer.Handler().ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusMultiStatus),
			"the multi-alert batch must answer 207 with per-alert results (#1036)")

		var batchResp gatewaypkg.BatchProcessingResponse
		Expect(json.Unmarshal(rec.Body.Bytes(), &batchResp)).To(Succeed())
		Expect(batchResp.Summary.Total).To(Equal(2))
		Expect(batchResp.Summary.Created).To(Equal(1),
			"the managed fixture alert must still create its RemediationRequest")
		Expect(batchResp.Summary.Rejected).To(Equal(1),
			"the unmanaged platform alert must surface as a rejection, not vanish")

		statuses := map[string]int{}
		var rejectionAction string
		for _, r := range batchResp.Results {
			statuses[r.Status]++
			if r.Rejection != nil {
				rejectionAction = r.Rejection.Action
			}
		}
		Expect(statuses).To(Equal(map[string]int{"rejected": 1, "created": 1}))
		Expect(rejectionAction).To(ContainSubstring("kubectl label"),
			"BR-SCOPE-002/AC-4: the 207 per-alert result must carry the actionable opt-in instructions (CodeRabbit F5)")

		var rrList remediationv1alpha1.RemediationRequestList
		Expect(k8sClient.List(ctx, &rrList)).To(Succeed())
		Expect(rrList.Items).To(HaveLen(1),
			"exactly one RR — for the managed fixture alert")

		Expect(resolver.calls).To(Equal(1),
			"only the managed alert traversed the owner chain; the unmanaged alert never paid for it")
	})
})

// newTestGatewayServerWithK8sTimeout mirrors newTestGatewayServer but sets
// the per-handler K8s request timeout, so the #2863 budget-sharing contract
// (CodeRabbit F4) can be exercised through the HTTP handler.
func newTestGatewayServerWithK8sTimeout(k8sClient client.Client, metricsInstance *metrics.Metrics, scopeChecker scope.ScopeChecker, timeout time.Duration) (*gatewaypkg.Server, error) {
	Expect(os.Setenv("KUBERNAUT_CONTROLLER_NAMESPACE", "kubernaut-system")).To(Succeed())
	cfg := &config.ServerConfig{
		Server: config.ServerSettings{
			ListenAddr:   "127.0.0.1:0",
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 30 * time.Second,
			IdleTimeout:  120 * time.Second,
		},
		Processing: config.ProcessingSettings{
			Deduplication: config.DeduplicationSettings{CooldownPeriod: 300 * time.Second},
			CRD:           config.CRDSettings{},
			Retry:         config.RetrySettings{MaxAttempts: 3, InitialBackoff: 100 * time.Millisecond, MaxBackoff: 1 * time.Second},
		},
	}
	cfg.Server.K8sRequestTimeout = timeout
	cfg.Server.TLS.CertDir = gatewayTestCertDir()
	return gatewaypkg.NewServerForTesting(gatewaypkg.ServerTestDeps{
		Config: cfg, Logger: logr.Discard(), MetricsInstance: metricsInstance,
		CtrlClient: k8sClient, ScopeChecker: scopeChecker,
	})
}

// slowScopeChecker stalls every Check past the K8sRequestTimeout budget.
type slowScopeChecker struct{}

func (s *slowScopeChecker) Check(ctx context.Context, _ scope.ResourceIdentity) (scope.ScopeResult, error) {
	select {
	case <-time.After(5 * time.Second):
		return scope.ScopeResult{State: scope.ScopeVerifiedManaged, Provenance: scope.ScopeSourceResourceLabel}, nil
	case <-ctx.Done():
		return scope.ScopeResult{}, ctx.Err()
	}
}

// sleepyScopeChecker delays every Check by a fixed amount (under the phase
// budget) and respects ctx cancellation: two sequential checks (precheck +
// authoritative) exceed ONE shared budget but fit two phase budgets — and on
// a shared budget the second check returns ctx.Err() so the handler 504s
// (CodeRabbit round-3: the helper must discriminate the two designs).
type sleepyScopeChecker struct{}

func (s *sleepyScopeChecker) Check(ctx context.Context, _ scope.ResourceIdentity) (scope.ScopeResult, error) {
	select {
	case <-time.After(60 * time.Millisecond):
		return scope.ScopeResult{State: scope.ScopeVerifiedUnmanaged, Provenance: scope.ScopeSourceNone}, nil
	case <-ctx.Done():
		return scope.ScopeResult{}, ctx.Err()
	}
}

var _ scope.ScopeChecker = (*sleepyScopeChecker)(nil)

var _ = Describe("IT-GW-2863-004 [#2863/CodeRabbit A1]: processing keeps a fresh budget after a slow parse", func() {
	It("processes the signal instead of deadline-failing when parse consumed most of its own phase budget", func() {
		k8sClient := newTestK8sClient("test-scope-precheck-fresh-budget")
		metricsInstance := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())

		// Precheck (parse phase) and authoritative check (processing phase)
		// each take 60ms of a 100ms budget: two phases fit, one shared
		// budget would deadline at 100ms.
		gwServer, err := newTestGatewayServerWithK8sTimeout(k8sClient, metricsInstance, &sleepyScopeChecker{}, 100*time.Millisecond)
		Expect(err).ToNot(HaveOccurred())

		resolver := &laneFailingOwnerResolver{}
		adapter := adapters.NewPrometheusAdapter(resolver, adapters.NewTestAPIResourceRegistry(), logr.Discard())
		adapter.SetScopePrefilter(&sleepyScopeChecker{})
		Expect(gwServer.RegisterAdapter(adapter)).To(Succeed())

		now := time.Now().UTC().Format(time.RFC3339)
		payload := fmt.Sprintf(`{
			"status": "firing",
			"commonLabels": {},
			"alerts": [
				{
					"status": "firing",
					"labels": {
						"alertname": "KubePodCrashLooping",
						"severity": "critical",
						"namespace": "kubernaut-system",
						"pod": "kubernaut-agent-abc"
					},
					"startsAt": "%s"
				}
			]
		}`, now)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/signals/prometheus", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gwServer.Handler().ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusOK),
			"a slow-but-in-budget parse must not starve the processing phase: the signal reaches the rejection (200), not a 504")
		Expect(rec.Body.String()).To(ContainSubstring("not managed by Kubernaut"))
	})
})

var _ = Describe("IT-GW-2863-003 [#2863/CodeRabbit F4]: the scope prefilter shares the K8sRequestTimeout budget", func() {
	It("returns 504, not 400, when the precheck exceeds the per-handler timeout during batch parse", func() {
		k8sClient := newTestK8sClient("test-scope-precheck-timeout")
		metricsInstance := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())

		gwServer, err := newTestGatewayServerWithK8sTimeout(k8sClient, metricsInstance, &slowScopeChecker{}, 100*time.Millisecond)
		Expect(err).ToNot(HaveOccurred())

		resolver := &laneFailingOwnerResolver{}
		adapter := adapters.NewPrometheusAdapter(resolver, adapters.NewTestAPIResourceRegistry(), logr.Discard())
		adapter.SetScopePrefilter(&slowScopeChecker{})
		Expect(gwServer.RegisterAdapter(adapter)).To(Succeed())

		now := time.Now().UTC().Format(time.RFC3339)
		payload := fmt.Sprintf(`{
			"status": "firing",
			"commonLabels": {},
			"alerts": [
				{
					"status": "firing",
					"labels": {
						"alertname": "KubePodCrashLooping",
						"severity": "critical",
						"namespace": "kubernaut-system",
						"pod": "kubernaut-agent-abc"
					},
					"startsAt": "%s"
				},
				{
					"status": "firing",
					"labels": {
						"alertname": "HighMemoryUsage",
						"severity": "warning",
						"namespace": "console-e2e-ns",
						"pod": "console-e2e-worker"
					},
					"startsAt": "%s"
				}
			]
		}`, now, now)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/signals/prometheus", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gwServer.Handler().ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusGatewayTimeout),
			"a precheck that exceeds the K8sRequestTimeout during batch parse must surface as 504, not a 400 parse error")
	})

	// CodeRabbit r4952370953: the earlier alert must parse successfully and
	// the later precheck stall must still yield 504 — never a partial 207.
	It("returns 504 when the FIRST alert parses and a LATER precheck stalls past the budget", func() {
		k8sClient := newTestK8sClient("test-scope-precheck-timeout-partial")
		metricsInstance := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())

		// Fast unmanaged verdict for the platform pod, stall for the fixture pod.
		stallAfterFirst := &stallOnSecondScopeChecker{}
		gwServer, err := newTestGatewayServerWithK8sTimeout(k8sClient, metricsInstance, stallAfterFirst, 100*time.Millisecond)
		Expect(err).ToNot(HaveOccurred())

		resolver := &laneFailingOwnerResolver{}
		adapter := adapters.NewPrometheusAdapter(resolver, adapters.NewTestAPIResourceRegistry(), logr.Discard())
		adapter.SetScopePrefilter(stallAfterFirst)
		Expect(gwServer.RegisterAdapter(adapter)).To(Succeed())

		now := time.Now().UTC().Format(time.RFC3339)
		payload := fmt.Sprintf(`{
			"status": "firing",
			"commonLabels": {},
			"alerts": [
				{
					"status": "firing",
					"labels": {
						"alertname": "KubePodCrashLooping",
						"severity": "critical",
						"namespace": "kubernaut-system",
						"pod": "kubernaut-agent-abc"
					},
					"startsAt": "%s"
				},
				{
					"status": "firing",
					"labels": {
						"alertname": "HighMemoryUsage",
						"severity": "warning",
						"namespace": "console-e2e-ns",
						"pod": "console-e2e-worker"
					},
					"startsAt": "%s"
				}
			]
		}`, now, now)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/signals/prometheus", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gwServer.Handler().ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusGatewayTimeout),
			"a delivery whose budget expired mid-parse must be a retryable 504 even when earlier alerts already parsed — a partial 207 would be acknowledged by AlertManager as delivered")
		var rrList remediationv1alpha1.RemediationRequestList
		Expect(k8sClient.List(context.Background(), &rrList)).To(Succeed())
		Expect(rrList.Items).To(BeEmpty(),
			"no RR may be created from a delivery that hit its deadline")
	})
})

// stallOnSecondScopeChecker answers the platform pod instantly (unmanaged)
// and stalls every subsequent Check past the K8sRequestTimeout budget
// (CodeRabbit r4952370953: "earlier alerts parse before a later prefilter
// stalls").
type stallOnSecondScopeChecker struct {
	stalled bool
}

func (s *stallOnSecondScopeChecker) Check(ctx context.Context, resource scope.ResourceIdentity) (scope.ScopeResult, error) {
	if !s.stalled && resource.Name == "kubernaut-agent-abc" {
		s.stalled = true
		return scope.ScopeResult{State: scope.ScopeVerifiedUnmanaged, Provenance: scope.ScopeSourceNone}, nil
	}
	select {
	case <-time.After(5 * time.Second):
		return scope.ScopeResult{State: scope.ScopeVerifiedManaged, Provenance: scope.ScopeSourceResourceLabel}, nil
	case <-ctx.Done():
		return scope.ScopeResult{}, ctx.Err()
	}
}

var _ scope.ScopeChecker = (*stallOnSecondScopeChecker)(nil)
