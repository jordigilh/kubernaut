package tools_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	prom "github.com/jordigilh/kubernaut/pkg/apifrontend/prometheus"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/severity"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	gwtypes "github.com/jordigilh/kubernaut/pkg/gateway/types"
	"github.com/jordigilh/kubernaut/pkg/shared/cancellation"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	"github.com/jordigilh/kubernaut/test/shared/mocks"
)

// goconst dedup: test-fixture literals deduplicated below.
const (
	kubernautSystem = "kubernaut-system"
	production      = "production"
	hubClusterID    = "hub"
)

// stubClusterLister is a one-method tools.ClusterLister fake for #2362 specs.
type stubClusterLister struct{ ids []string }

func (s stubClusterLister) List() []registry.ClusterInfo {
	infos := make([]registry.ClusterInfo, 0, len(s.ids))
	for _, id := range s.ids {
		infos = append(infos, registry.ClusterInfo{ID: id})
	}
	return infos
}

type noopPromClient struct{}

func (n *noopPromClient) GetAlerts(_ context.Context) ([]prom.Alert, error) {
	return nil, nil
}
func (n *noopPromClient) GetRules(_ context.Context) ([]prom.RuleGroup, error) {
	return nil, nil
}
func (n *noopPromClient) InstantQuery(_ context.Context, _ string) (*prom.QueryResult, error) {
	return &prom.QueryResult{}, nil
}

type alertOverridePromClient struct {
	alerts      []prom.Alert
	ruleGroups  []prom.RuleGroup
	queryResult *prom.QueryResult
}

func (a *alertOverridePromClient) GetAlerts(_ context.Context) ([]prom.Alert, error) {
	return a.alerts, nil
}
func (a *alertOverridePromClient) GetRules(_ context.Context) ([]prom.RuleGroup, error) {
	return a.ruleGroups, nil
}
func (a *alertOverridePromClient) InstantQuery(_ context.Context, _ string) (*prom.QueryResult, error) {
	if a.queryResult != nil {
		return a.queryResult, nil
	}
	return &prom.QueryResult{}, nil
}

// alwaysFiringPromClient returns a single cluster-scoped firing alert with no
// namespace/kind/name labels, so it label-matches (at the cluster level, see
// triage.go bestOverallMatch) any target resource regardless of test fixture
// identity, but carries no verified relationship to it.
//
// DD-AF-012/#2027/#2028: because it has no verified relationship, a Triager
// built on this fixture now resolves as *ambiguous* (Triage returns
// *severity.AmbiguousSeverityError), not a confident success. Used
// deliberately by ambiguity tests (e.g. UT-AF-2027-004) that want exactly
// that "only a cluster-scoped candidate exists" scenario -- callers that
// just want a Triager to succeed should use defaultTestTriager instead.
type alwaysFiringPromClient struct{}

func (a *alwaysFiringPromClient) GetAlerts(_ context.Context) ([]prom.Alert, error) {
	return []prom.Alert{{State: "firing", Labels: map[string]string{"alertname": "TestDefaultAlert", "severity": "warning", "cluster": hubClusterID}}}, nil
}
func (a *alwaysFiringPromClient) GetRules(_ context.Context) ([]prom.RuleGroup, error) {
	return nil, nil
}
func (a *alwaysFiringPromClient) InstantQuery(_ context.Context, _ string) (*prom.QueryResult, error) {
	return &prom.QueryResult{}, nil
}

// ambiguousTestTriager returns a Triager whose only correlating evidence is
// a cluster-scoped alert with no verified relationship to any target -- the
// DD-AF-012/#2027/#2028 "ambiguous" scenario. See alwaysFiringPromClient.
func ambiguousTestTriager() *severity.Triager {
	return severity.NewTriager(&alwaysFiringPromClient{}, severity.NewNoopLLMTriager(logr.Discard()), severity.DefaultConfig(), logr.Discard(), withNoCrossGroupSiblings())
}

// defaultTestTriager returns a Triager that resolves "warning" via a
// resource-scoped alert with a verified relationship to the given
// namespace/kind/name (namespace may be "" for cluster-scoped targets, e.g.
// Node). It defaults to the test hub cluster; an optional cluster ID selects a
// fleet target. Tests that don't care about the
// specific severity value but need HandleCreateRR/HandleRemediate to succeed
// (e.g. to exercise dedup, audit, cluster-ID plumbing) use this to get a
// confident, non-ambiguous result -- DD-AF-012/#2027/#2028's ambiguity gate is
// reserved for alerts with no such relationship (see ambiguousTestTriager).
func defaultTestTriager(namespace, kind, name string, clusterID ...string) *severity.Triager {
	alertClusterID := hubClusterID
	if len(clusterID) > 0 {
		alertClusterID = clusterID[0]
	}
	labels := map[string]string{
		"alertname": "TestDefaultAlert", "namespace": namespace, "kind": kind, "name": name, "severity": "warning", "cluster": alertClusterID,
	}
	mockProm := &alertOverridePromClient{
		alerts: []prom.Alert{
			{State: "firing", Labels: labels},
		},
	}
	return severity.NewTriager(mockProm, severity.NewNoopLLMTriager(logr.Discard()), severity.DefaultConfig(), logr.Discard(), withNoCrossGroupSiblings())
}

// unnamedAlertTestTriager returns a Triager that resolves a severity from a
// resource-matching firing alert carrying no "alertname" label, so
// signalNameFromTriage() falls through to "" -- for tests proving the
// signalName K8s-events/"unknown" fallback still triggers even though
// severity triage itself succeeds (as opposed to failing closed).
func unnamedAlertTestTriager(namespace, kind, name string) *severity.Triager {
	mockProm := &alertOverridePromClient{
		alerts: []prom.Alert{
			{State: "firing", Labels: map[string]string{
				"namespace": namespace, "kind": kind, "name": name, "severity": "warning", "cluster": hubClusterID,
			}},
		},
	}
	return severity.NewTriager(mockProm, severity.NewNoopLLMTriager(logr.Discard()), severity.DefaultConfig(), logr.Discard(), withNoCrossGroupSiblings())
}

func extractRRName(rrid string) string {
	parts := strings.SplitN(rrid, "/", 2)
	if len(parts) == 2 {
		return parts[1]
	}
	return rrid
}

func newDynEventClient(objects ...runtime.Object) dynamic.Interface {
	scheme := runtime.NewScheme()
	eventsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "events"}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{
			eventsGVR: "EventList",
		},
		objects...)
}

// newTypedFakeClientWithUIDAssignment wraps a fake client's Create so it
// assigns a UID like a real API server would (the fake client's own
// ObjectTracker leaves UID empty, unlike a real cluster -- see #1300's
// existing rr.SetUID(...) convention in session/deferred_crd_test.go for the
// same underlying limitation).
func newTypedFakeClientWithUIDAssignment() crclient.Client {
	return fake.NewClientBuilder().
		WithScheme(rrTestScheme()).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID(uuid.NewUUID())
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
}

func verifyTypedRR(tc crclient.Client, ns, name string) *remediationv1.RemediationRequest {
	var rr remediationv1.RemediationRequest
	err := tc.Get(context.Background(), crclient.ObjectKey{Namespace: ns, Name: name}, &rr)
	Expect(err).NotTo(HaveOccurred())
	return &rr
}

var _ = Describe("HandleCreateRR (#1282 refactor)", func() {
	Describe("CreateRRArgs minimization (F-MIN)", func() {
		It("UT-AF-1282-MIN-001: creates RR with only Kind, Name, Description", func() {
			tc := newTypedFakeClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace:   "prod",
				Kind:        "Deployment",
				Name:        "web",
				Description: "Pod CrashLoopBackOff detected",
				APIVersion:  "apps/v1",
			}, "sre-user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).NotTo(BeEmpty())
			Expect(result.AlreadyExists).To(BeFalse())
			Expect(result.Message).To(ContainSubstring("created"))

			created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
			Expect(created.Finalizers).To(ContainElement(cancellation.RemediationRequestFinalizer),
				"the API frontend must install the cancellation finalizer before RR creation")
		})

		It("UT-AF-1282-MIN-002: empty kind rejected", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "", Name: "web", Description: "x", APIVersion: "apps/v1",
			}, "user")
			Expect(err).To(MatchError(ContainSubstring("invalid input")))
		})

		It("UT-AF-1282-MIN-003: empty name rejected", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "", Description: "x", APIVersion: "apps/v1",
			}, "user")
			Expect(err).To(MatchError(ContainSubstring("invalid input")))
		})

		It("UT-AF-2592-GVK-001 [BR-SCOPE-001, AC-4, SI-10]: empty api_version rejected at input validation", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "x", APIVersion: "",
			}, "user")
			Expect(err).To(MatchError(ContainSubstring("invalid input")))
			Expect(err).To(MatchError(ContainSubstring("api_version")),
				"#2592: RO cannot scope-check a Kind-only identity, so AF must reject it at the source")
		})

		// UT-AF-2592-GVK-002 is the CHECKPOINT-W wiring proof for the pre-check
		// identity fix (B1): it runs the REAL scope.Manager (not a stub) through
		// HandleCreateRR, proving the validated apiVersion is applied before the
		// pre-check and that a real checker resolves the exact GVK.
		It("UT-AF-2592-GVK-002 [BR-SCOPE-001, AC-4, SI-10]: pre-check passes the validated apiVersion to a real scope.Manager", func() {
			scheme := runtime.NewScheme()
			Expect(appsv1.AddToScheme(scheme)).To(Succeed())
			realChecker := scope.NewManager(fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(
					&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
						Namespace: "prod", Name: "web",
						Labels: map[string]string{"kubernaut.ai/managed": "true"},
					}},
					// Present with an explicit opt-out label: a verified
					// unmanaged target under the union's presence-first Check
					// lane (a merely absent target is observation_missing).
					&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
						Namespace: "prod", Name: "unmanaged-web",
						Labels: map[string]string{"kubernaut.ai/managed": "false"},
					}},
				).
				Build())
			tc := newTypedFakeClient()

			// Managed target with an explicit valid GVK: the real Manager must
			// resolve apps/v1/Deployment prod/web as managed and let the flow
			// proceed. It then fails at severity triage (nil Triager, fail-closed
			// DD-AF-010) — that failure is the proof the scope gate PASSED.
			// ClusterID is empty: the local Manager rejects non-empty cluster IDs.
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client: tc, ControllerNS: "prod", Triager: nil, ScopeChecker: realChecker,
			}, &tools.CreateRRArgs{
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "x", APIVersion: "apps/v1",
			}, "user")
			Expect(err).To(MatchError(ContainSubstring("severity triage")),
				"a real Manager must accept the explicit-GVK managed target; failing at triage proves the gate passed")

			// Unmanaged target with the same valid GVK: rejected by the real
			// Manager at the pre-check, before any triage or RR creation.
			_, err = tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client: tc, ControllerNS: "prod", Triager: nil, ScopeChecker: realChecker,
			}, &tools.CreateRRArgs{
				Namespace: "prod", Kind: "Deployment", Name: "unmanaged-web", Description: "x", APIVersion: "apps/v1",
			}, "user")
			Expect(errors.Is(err, tools.ErrResourceNotManaged)).To(BeTrue(),
				"a real Manager must reject the unmanaged target at the pre-check (B1 wiring proof)")
			Expect(err).To(MatchError(ContainSubstring("not managed by Kubernaut")))
		})

		It("UT-AF-1282-MIN-004: long description truncated not rejected", func() {
			tc := newTypedFakeClient()
			longDesc := make([]byte, 4096)
			for i := range longDesc {
				longDesc[i] = 'a'
			}

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: string(longDesc), APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).NotTo(BeEmpty())
		})

		It("UT-AF-1282-MIN-005: concurrent calls with same fingerprint are deduplicated", func() {
			tc := newTypedFakeClient()

			var wg sync.WaitGroup
			results := make([]tools.CreateRRResult, 5)
			errs := make([]error, 5)

			for i := 0; i < 5; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					results[idx], errs[idx] = tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "dedup-target"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
						Namespace: "prod", Kind: "Deployment", Name: "dedup-target", Description: "concurrent test", APIVersion: "apps/v1",
					}, "user")
				}(i)
			}
			wg.Wait()

			for _, err := range errs {
				Expect(err).NotTo(HaveOccurred())
			}

			firstRRID := results[0].RRID
			for _, r := range results[1:] {
				Expect(r.RRID).To(Equal(firstRRID))
			}
		})

		It("UT-AF-1282-MIN-006: severity resolved by Triager when available", func() {
			tc := newTypedFakeClient()
			noopLLM := severity.NewNoopLLMTriager(logr.Discard())
			cfg := severity.DefaultConfig()
			mockProm := &alertOverridePromClient{
				alerts: []prom.Alert{
					{State: "firing", Labels: map[string]string{
						"alertname": "TestAlert", "namespace": "prod", "kind": "Deployment", "name": "web", "severity": "critical", "cluster": hubClusterID,
					}},
				},
			}
			triager := severity.NewTriager(mockProm, noopLLM, cfg, logr.Discard(), withNoCrossGroupSiblings())

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: triager, ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "test triage", APIVersion: "apps/v1",
			}, "alice")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).NotTo(BeEmpty())

			created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
			Expect(created.Spec.Severity).To(Equal("critical"), "severity must come from the real Prometheus alert, not a default")
		})

		It("UT-AF-1839-001: HandleCreateRR fails closed (no RR created) when severity cannot be grounded in a real alert or rule", func() {
			tc := newTypedFakeClient()
			noopLLM := severity.NewNoopLLMTriager(logr.Discard())
			cfg := severity.DefaultConfig()
			triager := severity.NewTriager(&noopPromClient{}, noopLLM, cfg, logr.Discard(), withNoCrossGroupSiblings())

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: triager, ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "no alert or rule exists for this resource", APIVersion: "apps/v1",
			}, "alice")
			Expect(err).To(MatchError(ContainSubstring("cannot determine severity")),
				"#1839: must fail closed instead of fabricating a severity when there is no grounding evidence")
			Expect(result.RRID).To(BeEmpty())

			var rrList remediationv1.RemediationRequestList
			Expect(tc.List(context.Background(), &rrList, crclient.InNamespace("prod"))).To(Succeed())
			Expect(rrList.Items).To(BeEmpty(), "no RemediationRequest should be created when severity cannot be determined")
		})

		// DD-AF-012 (#2027/#2028): a cluster-scoped-only match is ambiguous,
		// not a confident fact -- HandleCreateRR must translate it into a
		// typed CreateRRResult{Ambiguous: true} with no RR created, mirroring
		// #2022's Managed: false shape, rather than a generic Go error.
		It("UT-AF-2028-004: HandleCreateRR translates *AmbiguousSeverityError into CreateRRResult{Ambiguous: true} with no Go error and no RR created", func() {
			tc := newTypedFakeClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: ambiguousTestTriager(), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "only a cluster alert exists", APIVersion: "apps/v1",
			}, "alice")
			Expect(err).NotTo(HaveOccurred(),
				"DD-AF-012/#2027/#2028: ambiguity is a typed result, not a Go error, mirroring #2022's Managed: false shape")
			Expect(result.Ambiguous).To(BeTrue())
			Expect(result.CandidateSignalName).To(Equal("TestDefaultAlert"))
			Expect(result.CandidateSeverity).To(Equal("warning"))
			Expect(result.RRID).To(BeEmpty())

			var rrList remediationv1.RemediationRequestList
			Expect(tc.List(context.Background(), &rrList, crclient.InNamespace("prod"))).To(Succeed())
			Expect(rrList.Items).To(BeEmpty(), "no RemediationRequest should be created for an ambiguous, unconfirmed candidate")
		})

		It("UT-AF-2028-004b: a matching ConfirmedAmbiguousSignalName proceeds to RR creation", func() {
			tc := newTypedFakeClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: ambiguousTestTriager(), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "confirmed by user",
				APIVersion:                   "apps/v1",
				ConfirmedAmbiguousSignalName: "TestDefaultAlert",
			}, "alice")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Ambiguous).To(BeFalse())
			Expect(result.RRID).NotTo(BeEmpty())
			Expect(result.Severity).To(Equal("warning"))
		})

		It("UT-AF-1282-MIN-007 / UT-AF-1839-010: nil Triager (severityTriage.enabled=false) fails closed instead of fabricating a severity", func() {
			tc := newTypedFakeClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "no triager", APIVersion: "apps/v1",
			}, "user")
			Expect(errors.Is(err, severity.ErrSeverityUndetermined)).To(BeTrue(),
				"#1839/DD-AF-010: a nil Triager (no Prometheus wired) must fail closed like 'no evidence found', not silently default to warning")
			Expect(result.RRID).To(BeEmpty())

			var rrList remediationv1.RemediationRequestList
			Expect(tc.List(context.Background(), &rrList, crclient.InNamespace("prod"))).To(Succeed())
			Expect(rrList.Items).To(BeEmpty(), "no RemediationRequest should be created when severity triage is not configured")
		})
	})

	Describe("Namespace resolution (F-NS)", func() {
		It("UT-AF-1282-NS-005: namespace comes from AF, not LLM args", func() {
			tc := newTypedFakeClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: kubernautSystem, Triager: defaultTestTriager("kubernaut-system", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: kubernautSystem, Kind: "Deployment", Name: "web", Description: "ns from AF", APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).To(HavePrefix("rr-"))
		})

		It("UT-AF-1282-NS-006: empty namespace from AF is rejected", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: ""}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "x", APIVersion: "apps/v1",
			}, "user")
			Expect(err).To(MatchError(ContainSubstring("invalid input")))
		})

		It("UT-AF-1282-NS-007: invalid namespace from AF (path traversal) rejected", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "../../etc"}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "x", APIVersion: "apps/v1",
			}, "user")
			Expect(err).To(MatchError(ContainSubstring("invalid input")))
		})
	})

	Describe("Signal source (F-SRC)", func() {
		It("UT-AF-1282-SRC-001: created RR has signalSource=a2a-agent", func() {
			tc := newTypedFakeClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "check source", APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())

			created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
			Expect(created.Spec.SignalSource).To(Equal("a2a-agent"))
		})

		It("UT-AF-1282-SRC-002: dedup does not create new RR (signalSource not applicable)", func() {
			rr := newTypedRRWithFingerprint("rr-deploy-web-existing", "Executing")
			rr.Spec.ClusterID = hubClusterID
			rr.Spec.SignalFingerprint = gwtypes.CalculateClusterAwareFingerprint(hubClusterID, gwtypes.ResourceIdentifier{
				Namespace: "prod", Kind: "Deployment", Name: "web", APIVersion: "apps/v1",
			})
			tc := newTypedFakeClient(rr)

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "dup", APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.AlreadyExists).To(BeTrue())
		})
	})

	Describe("Signal name grounding (F-SIG)", func() {
		It("UT-AF-1282-SIG-006: signalName falls back to unknown when no events exist", func() {
			tc := newTypedFakeClient()
			dc := newDynEventClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, DynClient: dc, ControllerNS: "prod", Triager: unnamedAlertTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "check signal name", APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())

			created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
			Expect(created.Spec.SignalName).To(Equal("unknown"))
		})

		It("UT-AF-1282-SIG-009: cluster-attributed request does not use hub-local events as signalName", func() {
			ev := newUnstructuredEventWithType("prod", "ev-oom", "OOMKilling", "killed", "Deployment", "web", "Warning")
			dc := newDynEventClient(ev)
			tc := newTypedFakeClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, DynClient: dc, ControllerNS: "prod", Triager: unnamedAlertTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker(), ClusterLister: stubClusterLister{ids: []string{hubClusterID, "remote-cluster"}}}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "OOM detected", APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())

			created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
			Expect(created.Spec.SignalName).To(Equal("unknown"))
		})

		It("UT-AF-1282-SIG-010: no events and an unnamed triage result → unknown fallback", func() {
			tc := newTypedFakeClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: unnamedAlertTestTriager("prod", "StatefulSet", "db"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "StatefulSet", Name: "db", Description: "no events", APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())

			created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
			Expect(created.Spec.SignalName).To(Equal("unknown"))
		})

		It("UT-AF-1282-SIG-011: triager AlertName takes precedence over K8s events", func() {
			ev := newUnstructuredEventWithType("prod", "ev-bo", "BackOff", "crash", "Deployment", "web", "Warning")
			dc := newDynEventClient(ev)
			tc := newTypedFakeClient()
			noopLLM := severity.NewNoopLLMTriager(logr.Discard())
			cfg := severity.DefaultConfig()

			mockProm := &alertOverridePromClient{
				alerts: []prom.Alert{
					{State: "firing", Labels: map[string]string{
						"alertname": "HighErrorRate",
						"namespace": "prod",
						"kind":      "Deployment",
						"name":      "web",
						"severity":  "critical",
						"cluster":   hubClusterID,
					}},
				},
			}
			triager := severity.NewTriager(mockProm, noopLLM, cfg, logr.Discard(), withNoCrossGroupSiblings())

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, DynClient: dc, ControllerNS: "prod", Triager: triager, ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "alert-based", APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())

			created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
			Expect(created.Spec.SignalName).To(Equal("HighErrorRate"))
		})
	})

	It("UT-AF-1282-SIG-012: triager RuleName used when AlertName is empty", func() {
		ev := newUnstructuredEventWithType("prod", "ev-bo", "BackOff", "crash", "Deployment", "api", "Warning")
		dc := newDynEventClient(ev)
		tc := newTypedFakeClient()
		noopLLM := severity.NewNoopLLMTriager(logr.Discard())
		cfg := severity.DefaultConfig()

		mockProm := &alertOverridePromClient{
			alerts: []prom.Alert{},
			ruleGroups: []prom.RuleGroup{
				{Name: "test-rules", Rules: []prom.Rule{
					{Name: "HighMemoryUsage", State: "inactive",
						Query:  `container_memory_usage_bytes{namespace="prod"}`,
						Labels: map[string]string{"severity": "warning", "cluster": hubClusterID}, Type: "alerting"},
				}},
			},
			queryResult: &prom.QueryResult{
				Samples: []prom.Sample{
					{Value: 85, Metric: map[string]string{"namespace": "prod"}},
				},
			},
		}
		triager := severity.NewTriager(mockProm, noopLLM, cfg, logr.Discard(), withNoCrossGroupSiblings())

		result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, DynClient: dc, ControllerNS: "prod", Triager: triager, ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
			Namespace: "prod", Kind: "Deployment", Name: "api", Description: "rule-based", APIVersion: "apps/v1",
		}, "user")
		Expect(err).NotTo(HaveOccurred())

		created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
		Expect(created.Spec.SignalName).To(Equal("HighMemoryUsage"),
			"RuleName should take precedence over K8s events when AlertName is empty")
	})

	It("UT-AF-1282-SIG-013: fleet-attributed Deployment avoids hub-local Pod BackOff cascade", func() {
		deployEv := newUnstructuredEventWithType("prod", "ev-deploy", "ScalingReplicaSet", "Scaled up", "Deployment", "web", "Normal")
		podEv := newUnstructuredEventWithType("prod", "ev-pod-bo", "BackOff", "Back-off restarting", "Pod", "web-abc123-xyz", "Warning")
		dc := newDynEventClient(deployEv, podEv)
		tc := newTypedFakeClient()

		result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, DynClient: dc, ControllerNS: "prod", Triager: unnamedAlertTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker(), ClusterLister: stubClusterLister{ids: []string{hubClusterID, "remote-cluster"}}}, &tools.CreateRRArgs{ClusterID: hubClusterID,
			Namespace: "prod", Kind: "Deployment", Name: "web", Description: "pod crash", APIVersion: "apps/v1",
		}, "user")
		Expect(err).NotTo(HaveOccurred())

		created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
		Expect(created.Spec.SignalName).To(Equal("unknown"),
			"cluster-attributed requests must not use the hub-local dynamic client for event fallback")
	})

	It("UT-AF-1282-SIG-014: Pod cascade skipped when target Kind is already Pod", func() {
		podEv := newUnstructuredEventWithType("prod", "ev-pod", "Pulled", "image pulled", "Pod", "worker-1", "Normal")
		dc := newDynEventClient(podEv)
		tc := newTypedFakeClient()

		result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, DynClient: dc, ControllerNS: "prod", Triager: unnamedAlertTestTriager("prod", "Pod", "worker-1"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
			Namespace: "prod", Kind: "Pod", Name: "worker-1", Description: "pod check", APIVersion: "apps/v1",
		}, "user")
		Expect(err).NotTo(HaveOccurred())

		created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
		Expect(created.Spec.SignalName).To(Equal("unknown"),
			"Pod target with only lifecycle events should fall to unknown, not re-query Pod")
	})

	It("UT-AF-1282-SIG-015: Pod cascade filters unrelated pods by name prefix", func() {
		deployEv := newUnstructuredEventWithType("prod", "ev-deploy", "ScalingReplicaSet", "Scaled up", "Deployment", "web", "Normal")
		unrelatedPodEv := newUnstructuredEventWithType("prod", "ev-other", "OOMKilling", "killed", "Pod", "database-abc123", "Warning")
		dc := newDynEventClient(deployEv, unrelatedPodEv)
		tc := newTypedFakeClient()

		result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, DynClient: dc, ControllerNS: "prod", Triager: unnamedAlertTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
			Namespace: "prod", Kind: "Deployment", Name: "web", Description: "check filter", APIVersion: "apps/v1",
		}, "user")
		Expect(err).NotTo(HaveOccurred())

		created := verifyTypedRR(tc, "prod", extractRRName(result.RRID))
		Expect(created.Spec.SignalName).To(Equal("unknown"),
			"OOMKilling on unrelated pod 'database-abc123' should not match Deployment 'web'")
	})

	It("UT-AF-1282-NS-008: triage matches firing alert when signal source is in different namespace", func() {
		tc := newTypedFakeClient()
		noopLLM := severity.NewNoopLLMTriager(logr.Discard())
		cfg := severity.DefaultConfig()

		mockProm := &alertOverridePromClient{
			alerts: []prom.Alert{
				{State: "firing", Labels: map[string]string{
					"alertname": "HighCPU",
					"namespace": production,
					"kind":      "Deployment",
					"name":      "web-server",
					"severity":  "critical",
					"cluster":   hubClusterID,
				}},
			},
		}
		triager := severity.NewTriager(mockProm, noopLLM, cfg, logr.Discard(), withNoCrossGroupSiblings())

		result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: kubernautSystem, Triager: triager, ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
			Namespace: production, Kind: "Deployment", Name: "web-server", Description: "cross-ns triage", APIVersion: "apps/v1",
		}, "user")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Severity).To(Equal("critical"),
			"triager should match alert by kind+name even when AF namespace differs from signal source namespace")
		Expect(result.SeveritySource).To(Equal("firing_alert"))
	})

	Describe("ADR-057 namespace split (F-NS-SPLIT)", func() {
		It("UT-AF-1292-NS-001: cross-namespace — CRD in controllerNS, targetResource in workloadNS (BR-PLATFORM-057)", func() {
			tc := newTypedFakeClient()
			controllerNS := kubernautSystem
			workloadNS := production

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: controllerNS, Triager: defaultTestTriager("production", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace:   workloadNS,
				Kind:        "Deployment",
				Name:        "web",
				Description: "cross-namespace RR creation",
				APIVersion:  "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).To(HavePrefix("rr-"))

			created := verifyTypedRR(tc, controllerNS, extractRRName(result.RRID))
			Expect(created.Namespace).To(Equal(controllerNS), "CRD metadata.namespace must be controllerNS")
			Expect(created.Spec.TargetResource.Namespace).To(Equal(workloadNS),
				"spec.targetResource.namespace must be workloadNS, not controllerNS")
		})

		It("UT-AF-1292-NS-002: dedup fingerprint includes cluster ID and workload NS (BR-SAFETY-001)", func() {
			controllerNS := kubernautSystem
			workloadNS := production
			existingRR := &remediationv1.RemediationRequest{
				ObjectMeta: objMeta(controllerNS, "rr-deploy-web-existing"),
				Spec: remediationv1.RemediationRequestSpec{
					SignalFingerprint: gwtypes.CalculateClusterAwareFingerprint(hubClusterID, gwtypes.ResourceIdentifier{
						Namespace: workloadNS, Kind: "Deployment", Name: "web", APIVersion: "apps/v1",
					}),
					ClusterID: hubClusterID,
					TargetResource: remediationv1.ResourceIdentifier{
						Kind:      "Deployment",
						Name:      "web",
						Namespace: workloadNS,
					},
				},
				Status: remediationv1.RemediationRequestStatus{
					OverallPhase: "Executing",
				},
			}
			tc := newTypedFakeClient(existingRR)

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: controllerNS, Triager: defaultTestTriager("production", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace:   workloadNS,
				Kind:        "Deployment",
				Name:        "web",
				Description: "should dedup on workload NS fingerprint",
				APIVersion:  "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.AlreadyExists).To(BeTrue(),
				"fingerprint(production/apps/v1/Deployment/web) should match the pre-seeded RR")
		})

		It("UT-AF-1292-NS-003: fleet triage does not query hub-local events for signalName (BR-AI-056)", func() {
			controllerNS := kubernautSystem
			workloadNS := production
			ev := newUnstructuredEventWithType(workloadNS, "ev-oom", "OOMKilling", "killed", "Deployment", "web", "Warning")
			dc := newDynEventClient(ev)
			tc := newTypedFakeClient()

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, DynClient: dc, ControllerNS: controllerNS, Triager: unnamedAlertTestTriager(workloadNS, "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker(), ClusterLister: stubClusterLister{ids: []string{hubClusterID, "remote-cluster"}}}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace:   workloadNS,
				Kind:        "Deployment",
				Name:        "web",
				Description: "events in workload NS",
				APIVersion:  "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())

			created := verifyTypedRR(tc, controllerNS, extractRRName(result.RRID))
			Expect(created.Spec.SignalName).To(Equal("unknown"),
				"cluster-attributed requests must not use the hub-local dynamic client for event fallback")
		})

		It("UT-AF-1292-NS-004: empty workload namespace rejected (BR-SAFETY-002)", func() {
			tc := newTypedFakeClient()

			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: kubernautSystem, Triager: defaultTestTriager("", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace:   "",
				Kind:        "Deployment",
				Name:        "web",
				Description: "empty workload NS",
				APIVersion:  "apps/v1",
			}, "user")
			Expect(err).To(MatchError(ContainSubstring("invalid input")),
				"empty workload namespace must be rejected")
		})

		It("UT-AF-1292-NS-005: triage labels use workloadNS for rule matching (BR-AI-056)", func() {
			controllerNS := kubernautSystem
			workloadNS := production
			tc := newTypedFakeClient()
			noopLLM := severity.NewNoopLLMTriager(logr.Discard())
			cfg := severity.DefaultConfig()

			mockProm := &alertOverridePromClient{
				alerts: []prom.Alert{},
				ruleGroups: []prom.RuleGroup{
					{Name: "test-rules", Rules: []prom.Rule{
						{Name: "HighMemoryUsage", State: "inactive",
							Query:  `container_memory_usage_bytes{namespace="production"}`,
							Labels: map[string]string{"severity": "warning", "cluster": hubClusterID}, Type: "alerting"},
					}},
				},
				queryResult: &prom.QueryResult{
					Samples: []prom.Sample{
						{Value: 85, Metric: map[string]string{"namespace": workloadNS}},
					},
				},
			}
			triager := severity.NewTriager(mockProm, noopLLM, cfg, logr.Discard(), withNoCrossGroupSiblings())

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: controllerNS, Triager: triager, ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace:   workloadNS,
				Kind:        "Deployment",
				Name:        "web",
				Description: "triage with workload NS labels",
				APIVersion:  "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.SeveritySource).To(Equal("rule_evaluation"),
				"Tier 2 must match because TriageInput.Labels['namespace'] = workloadNS matches the rule query")
			Expect(result.Severity).To(Equal("warning"),
				"severity from the matched rule, not LLM fallback medium")
		})
	})

	It("UT-AF-1282-K8S: nil client returns ErrK8sUnavailable", func() {
		_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: nil, ControllerNS: "prod"}, &tools.CreateRRArgs{ClusterID: hubClusterID,
			Namespace: "prod", Kind: "Deployment", Name: "web", Description: "x", APIVersion: "apps/v1",
		}, "user")
		Expect(err).To(MatchError(tools.ErrK8sUnavailable))
	})

	It("UT-AF-1282-DEDUP: returns existing RR when non-terminal match found", func() {
		rr := newTypedRRWithFingerprint("rr-deploy-web-existing", "Executing")
		rr.Spec.ClusterID = hubClusterID
		rr.Spec.SignalFingerprint = gwtypes.CalculateClusterAwareFingerprint(hubClusterID, gwtypes.ResourceIdentifier{
			Namespace: "prod", Kind: "Deployment", Name: "web", APIVersion: "apps/v1",
		})
		tc := newTypedFakeClient(rr)

		result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
			Namespace: "prod", Kind: "Deployment", Name: "web", Description: "duplicate", APIVersion: "apps/v1",
		}, "sre-user")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.AlreadyExists).To(BeTrue())
		Expect(result.RRID).To(Equal("rr-deploy-web-existing"))
	})

	Describe("APIVersion and ClusterScoped (#1372)", func() {
		It("UT-AF-1372-060: RR created with targetResource.apiVersion populated", func() {
			tc := newTypedFakeClient()
			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: kubernautSystem, Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace:  "prod",
				Kind:       "Deployment",
				Name:       "web",
				APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).NotTo(BeEmpty())

			created := verifyTypedRR(tc, kubernautSystem, extractRRName(result.RRID))
			Expect(created.Spec.TargetResource.APIVersion).To(Equal("apps/v1"))
		})

		It("UT-AF-1372-061: cluster-scoped RR (Node) with empty namespace creates successfully", func() {
			tc := newTypedFakeClient()
			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: kubernautSystem, Triager: defaultTestTriager("", "Node", "worker-03"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Kind:          "Node",
				Name:          "worker-03",
				APIVersion:    "v1",
				ClusterScoped: true,
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).NotTo(BeEmpty())
		})

		It("UT-AF-1372-062: namespaced RR with empty namespace rejects", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: kubernautSystem, Triager: defaultTestTriager("", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Kind:          "Deployment",
				Name:          "web",
				APIVersion:    "apps/v1",
				ClusterScoped: false,
			}, "user")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("namespace"))
		})
	})

	Describe("Multi-Cluster ClusterID propagation (ADR-065, BR-INTEGRATION-065)", func() {
		// Issue #1651: ClusterName was removed from CreateRRArgs — it is
		// non-unique and unsafe for cluster disambiguation. ClusterID only.
		It("UT-AF-1651-001: ClusterName field has been removed from CreateRRArgs", func() {
			_, found := reflect.TypeOf(tools.CreateRRArgs{}).FieldByName("ClusterName")
			Expect(found).To(BeFalse(), "CreateRRArgs.ClusterName must not exist (issue #1651: non-unique, unsafe for disambiguation)")
		})

		It("UT-AF-065-001: populates ClusterID on created RR", func() {
			tc := newTypedFakeClient()
			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "nginx", "prod-east-1"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{
				Namespace:   "prod",
				Kind:        "Deployment",
				Name:        "nginx",
				Description: "test",
				APIVersion:  "apps/v1",
				ClusterID:   "prod-east-1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.AlreadyExists).To(BeFalse())

			created := verifyTypedRR(tc, kubernautSystem, extractRRName(result.RRID))
			Expect(created.Spec.ClusterID).To(Equal("prod-east-1"))
		})

		It("UT-AF-065-002: local remediation ignores ClusterID and retains local triage", func() {
			tc := newTypedFakeClient()
			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "redis"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{
				Namespace:   "prod",
				Kind:        "Deployment",
				Name:        "redis",
				Description: "local test",
				APIVersion:  "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			created := verifyTypedRR(tc, kubernautSystem, extractRRName(result.RRID))
			Expect(created.Spec.ClusterID).To(BeEmpty(), "single-cluster local RRs do not need a Gateway registration ID")
			Expect(created.Spec.Severity).To(Equal("warning"), "local alert labels remain usable without cluster identity")
		})

		It("UT-AF-065-003: different clusters produce different fingerprints (no cross-cluster dedup)", func() {
			tc := newTypedFakeClient()

			result1, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web", "cluster-east"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "east", APIVersion: "apps/v1", ClusterID: "cluster-east",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result1.AlreadyExists).To(BeFalse())

			result2, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web", "cluster-west"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "west", APIVersion: "apps/v1", ClusterID: "cluster-west",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result2.AlreadyExists).To(BeFalse(),
				"same resource on different clusters should NOT deduplicate")
			Expect(result2.RRID).NotTo(Equal(result1.RRID))
		})
	})

	Describe("CreateRRResult.ClusterID provenance (#1409, AU-3: audit-visible cluster attribution)", func() {
		It("UT-AF-1409-003: create branch attributes CreateRRResult.ClusterID to the caller-specified cluster", func() {
			tc := newTypedFakeClient()
			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: "kubernaut-system",
				Triager:      defaultTestTriager("prod", "Deployment", "nginx", "cluster-east-1"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{
				Namespace: "prod", Kind: "Deployment", Name: "nginx",
				Description: "test", APIVersion: "apps/v1", ClusterID: "cluster-east-1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.AlreadyExists).To(BeFalse())
			Expect(result.ClusterID).To(Equal("cluster-east-1"),
				"AU-3: CreateRRResult must attribute the newly created RR's cluster identity so callers can populate RRContext")
		})

		It("UT-AF-1409-004: dedup branch attributes ClusterID from the actual existing RR, not the caller's args", func() {
			existing := newTypedRRWithFingerprint("rr-deploy-web-existing", "Executing")
			existing.Spec.ClusterID = "cluster-original"
			existing.Spec.SignalFingerprint = gwtypes.CalculateClusterAwareFingerprint("cluster-original", gwtypes.ResourceIdentifier{
				Namespace: "prod", Kind: "Deployment", Name: "web", APIVersion: "apps/v1",
			})
			tc := newTypedFakeClient(existing)

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: "prod",
				Triager:      defaultTestTriager("prod", "Deployment", "web", "cluster-original"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "race", APIVersion: "apps/v1", ClusterID: "cluster-original",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.AlreadyExists).To(BeTrue())
			Expect(result.ClusterID).To(Equal("cluster-original"),
				"AU-3: dedup branch must attribute cluster identity from the actual existing RR object to prevent a race from misattributing audit provenance")
		})
	})

	Describe("Audit trail (CHAR-AF-1532)", func() {
		It("emits EventRRCreated with severity detail on first creation", func() {
			tc := newTypedFakeClient()
			rec := &auditRecorder{}

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Auditor:      rec,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "audit created", APIVersion: "apps/v1",
			}, "alice")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.AlreadyExists).To(BeFalse())

			Expect(rec.events).To(HaveLen(1))
			ev := rec.events[0]
			Expect(ev.Type).To(Equal(audit.EventRRCreated))
			Expect(ev.UserID).To(Equal("alice"))
			// Issue #2043: CorrelationID must be the RR's own name so DataStorage's
			// reconstruction endpoint can look up this event by correlation_id --
			// previously unset, silently falling back to a random UUID
			// (store_adapter.go's correlationID() helper), making every AF-created
			// RR's genesis event permanently unqueryable by its own RR name.
			Expect(ev.CorrelationID).To(Equal(extractRRName(result.RRID)))
			// Issue #2043: Detail keys renamed to match the already-schema-aligned
			// ApifrontendRRCreatedPayload contract (rr_name/target_kind/target_name)
			// that buildRRCreatedPayload has always read -- af_create_rr.go was
			// supplying the wrong key names (rr_id/kind/name), so every field except
			// severity/cluster_id/session_id silently persisted as "" in event_data.
			Expect(ev.Detail["rr_name"]).To(Equal(extractRRName(result.RRID)))
			Expect(ev.Detail["severity"]).To(Equal("warning"))
			Expect(ev.Detail["target_kind"]).To(Equal("Deployment"))
			Expect(ev.Detail["target_name"]).To(Equal("web"))
			Expect(ev.Detail["rr_namespace"]).To(Equal(kubernautSystem))
			Expect(ev.Detail["fingerprint"]).ToNot(BeEmpty(),
				"BR-AUDIT-005: fingerprint is required in ApifrontendRRCreatedPayload for dedup identity")
			Expect(ev.Detail["signal_name"]).To(Equal(result.SignalName),
				"Issue #2043: signal_name must be audited so DataStorage can reconstruct RemediationRequestSpec.SignalName for AF-genesis RRs")
		})

		It("emits EventRRDeduplicated with existing_rr_name detail when a non-terminal RR already exists", func() {
			rr := newTypedRRWithFingerprint("rr-deploy-web-existing", "Executing")
			rr.Spec.ClusterID = hubClusterID
			rr.Spec.SignalFingerprint = gwtypes.CalculateClusterAwareFingerprint(hubClusterID, gwtypes.ResourceIdentifier{
				Namespace: "prod", Kind: "Deployment", Name: "web", APIVersion: "apps/v1",
			})
			tc := newTypedFakeClient(rr)
			rec := &auditRecorder{}

			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: "prod",
				Auditor:      rec,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "audit dedup", APIVersion: "apps/v1",
			}, "bob")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.AlreadyExists).To(BeTrue())

			Expect(rec.events).To(HaveLen(1))
			ev := rec.events[0]
			Expect(ev.Type).To(Equal(audit.EventRRDeduplicated))
			Expect(ev.UserID).To(Equal("bob"))
			Expect(ev.Detail["existing_rr_name"]).To(Equal(result.RRID))
		})

		It("UT-AF-1409-010: EventRRCreated Detail map includes cluster_id for fleet-originated RRs", func() {
			tc := newTypedFakeClient()
			rec := &auditRecorder{}

			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: "kubernaut-system",
				Auditor:      rec,
				Triager:      defaultTestTriager("prod", "Deployment", "web", "cluster-east-1"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "fleet audit", APIVersion: "apps/v1", ClusterID: "cluster-east-1",
			}, "alice")
			Expect(err).NotTo(HaveOccurred())

			Expect(rec.events).To(HaveLen(1))
			Expect(rec.events[0].Detail["cluster_id"]).To(Equal("cluster-east-1"),
				"AU-3: AF-originated fleet RRs must be cluster-attributable in the audit trail, matching Gateway-originated ones")
		})

		It("UT-AF-1409-010b: EventRRDeduplicated Detail map includes cluster_id for fleet-originated RRs", func() {
			existing := newTypedRRWithFingerprint("rr-deploy-web-existing", "Executing")
			existing.Spec.ClusterID = "cluster-east-1"
			existing.Spec.SignalFingerprint = gwtypes.CalculateClusterAwareFingerprint("cluster-east-1", gwtypes.ResourceIdentifier{
				Namespace: "prod", Kind: "Deployment", Name: "web", APIVersion: "apps/v1",
			})
			tc := newTypedFakeClient(existing)
			rec := &auditRecorder{}

			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: "prod",
				Auditor:      rec,
				Triager:      defaultTestTriager("prod", "Deployment", "web", "cluster-east-1"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "fleet audit dedup", APIVersion: "apps/v1", ClusterID: "cluster-east-1",
			}, "bob")
			Expect(err).NotTo(HaveOccurred())

			Expect(rec.events).To(HaveLen(1))
			Expect(rec.events[0].Detail["cluster_id"]).To(Equal("cluster-east-1"),
				"AU-3: dedup audit event must also attribute cluster_id")
		})

		It("does not panic and creates the RR when no Auditor is configured", func() {
			tc := newTypedFakeClient()
			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "no auditor", APIVersion: "apps/v1",
			}, "carol")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).To(HavePrefix("rr-"))
		})
	})

	// #2025 (main-tracking clone of #2022): reject out-of-scope resources
	// before the Triager call/RR create that follow, instead of only being
	// caught downstream by RO's CheckUnmanagedResource after the waste
	// #2022 reported (ADR-053 Addendum "Point 3").
	Describe("ScopeChecker pre-check (#2025)", func() {
		It("UT-AF-2025-001: rejects RR creation for an unmanaged resource and returns ErrResourceNotManaged", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker: &mocks.NeverManagedScopeChecker{},
			}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "unmanaged", APIVersion: "apps/v1",
			}, "carol")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, tools.ErrResourceNotManaged)).To(BeTrue())
		})

		It("UT-AF-2025-002: does not create an RR for an unmanaged resource", func() {
			tc := newTypedFakeClient()
			_, _ = tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker: &mocks.NeverManagedScopeChecker{},
			}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "unmanaged", APIVersion: "apps/v1",
			}, "carol")

			var list remediationv1.RemediationRequestList
			Expect(tc.List(context.Background(), &list, crclient.InNamespace(kubernautSystem))).To(Succeed())
			Expect(list.Items).To(BeEmpty(), "no RR must be created for an out-of-scope resource")
		})

		It("UT-AF-2025-003: allows RR creation for a managed resource", func() {
			tc := newTypedFakeClient()
			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker: &mocks.AlwaysManagedScopeChecker{},
			}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "managed", APIVersion: "apps/v1",
			}, "carol")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).To(HavePrefix("rr-"))
		})

		It("UT-AF-2025-004: fails closed (rejects) when the scope checker itself errors", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker: &mocks.ErrorScopeChecker{Err: errors.New("scope backend unreachable")},
			}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "scope infra error", APIVersion: "apps/v1",
			}, "carol")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, tools.ErrScopeUnavailable)).To(BeTrue(),
				"a scope-infrastructure error must fail closed, not silently allow RR creation")
		})

		It("UT-AF-2025-005: rejects RR creation when ScopeChecker is unavailable", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker: nil,
			}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "no scope checker configured", APIVersion: "apps/v1",
			}, "carol")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, tools.ErrScopeUnavailable)).To(BeTrue())

			var list remediationv1.RemediationRequestList
			Expect(tc.List(context.Background(), &list, crclient.InNamespace(kubernautSystem))).To(Succeed())
			Expect(list.Items).To(BeEmpty(), "scope validation must fail closed when unavailable")
		})

		It("UT-AF-2025-006: emits EventRRScopeRejected audit event on rejection (AU-3/AU-12)", func() {
			tc := newTypedFakeClient()
			rec := &auditRecorder{}
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				Auditor:      rec,
				ScopeChecker: &mocks.NeverManagedScopeChecker{},
			}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "unmanaged with auditor", APIVersion: "apps/v1",
			}, "carol")
			Expect(err).To(HaveOccurred())
			Expect(rec.events).To(HaveLen(1))
			Expect(rec.events[0].Type).To(Equal(audit.EventRRScopeRejected))
			Expect(rec.events[0].Detail["namespace"]).To(Equal("prod"))
			Expect(rec.events[0].Detail["kind"]).To(Equal("Deployment"))
			Expect(rec.events[0].Detail["name"]).To(Equal("web"))
		})
	})

	// Issue #2362: fleet-enabled + unattributed scope checks must refuse with
	// cluster attribution guidance (AC-3 fail-closed) instead of assuming
	// local and misreporting the resource as unmanaged.
	Describe("ScopeChecker fleet-attribution refusal (#2362)", func() {
		It("UT-AF-2362-001: missing cluster attribution rejects while naming known Gateway clusters", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:        tc,
				ControllerNS:  kubernautSystem,
				Triager:       defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker:  &mocks.NeverManagedScopeChecker{},
				ClusterLister: stubClusterLister{ids: []string{"remote-cluster"}},
			}, &tools.CreateRRArgs{
				Namespace: "demo-checkout", Kind: "Pod", Name: "worker-1",
				Description: "unattributed spoke resource", APIVersion: "v1",
			}, "carol")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, tools.ErrResourceNotManaged)).To(BeTrue(),
				"AC-3: an unattributed scope miss must still fail closed")
			Expect(err.Error()).To(ContainSubstring("remote-cluster"))
			Expect(err.Error()).To(ContainSubstring("cluster_id"))
			Expect(err.Error()).NotTo(ContainSubstring("Add label kubernaut.ai/managed=true"),
				"the label lecture misleads when the label may already exist on a spoke")
		})

		It("UT-AF-2362-002: nil lister keeps the local message byte-for-byte (hub label updated by #2792)", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:       tc,
				ControllerNS: kubernautSystem,
				Triager:      defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker: &mocks.NeverManagedScopeChecker{},
			}, &tools.CreateRRArgs{
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "unmanaged, no fleet", APIVersion: "apps/v1",
			}, "carol")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, tools.ErrResourceNotManaged)).To(BeTrue())
			// #2792: an empty cluster identity is the hub, labeled explicitly
			// instead of fabricating the hub-local sentinel as a fleet identity.
			Expect(err.Error()).To(ContainSubstring("(cluster=hub (empty cluster id))"))
			Expect(err.Error()).To(ContainSubstring("Add label kubernaut.ai/managed=true"))
		})

		It("UT-AF-2362-003: explicit cluster_id keeps the cluster-scoped message unchanged", func() {
			tc := newTypedFakeClient()
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:        tc,
				ControllerNS:  kubernautSystem,
				Triager:       defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker:  &mocks.NeverManagedScopeChecker{},
				ClusterLister: stubClusterLister{ids: []string{"remote-cluster"}},
			}, &tools.CreateRRArgs{
				Namespace: "demo-checkout", Kind: "Pod", Name: "worker-1",
				Description: "explicit remote miss", APIVersion: "v1", ClusterID: "remote-cluster",
			}, "carol")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, tools.ErrResourceNotManaged)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("(cluster=remote-cluster)"))
		})

		It("UT-AF-2362-004: the attribution refusal still emits EventRRScopeRejected (AU-2/AU-12)", func() {
			tc := newTypedFakeClient()
			rec := &auditRecorder{}
			_, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:        tc,
				ControllerNS:  kubernautSystem,
				Triager:       defaultTestTriager("prod", "Deployment", "web"),
				Auditor:       rec,
				ScopeChecker:  &mocks.NeverManagedScopeChecker{},
				ClusterLister: stubClusterLister{ids: []string{"remote-cluster"}},
			}, &tools.CreateRRArgs{
				Namespace: "demo-checkout", Kind: "Pod", Name: "worker-1",
				Description: "unattributed with auditor", APIVersion: "v1",
			}, "carol")
			Expect(err).To(HaveOccurred())
			Expect(rec.events).To(HaveLen(1))
			Expect(rec.events[0].Type).To(Equal(audit.EventRRScopeRejected))
		})

		It("UT-AF-2362-005: hub cluster ID proceeds when registered in the Gateway", func() {
			tc := newTypedFakeClient()
			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
				Client:        tc,
				ControllerNS:  kubernautSystem,
				Triager:       defaultTestTriager("prod", "Deployment", "web"),
				ScopeChecker:  &mocks.AlwaysManagedScopeChecker{},
				ClusterLister: stubClusterLister{ids: []string{hubClusterID, "remote-cluster"}},
			}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web",
				Description: "managed locally", APIVersion: "apps/v1",
			}, "carol")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).To(HavePrefix("rr-"))
		})
	})

	// #2265 / DD-AF-013: BeforeCreate/AfterCreate hooks let a caller
	// interleave InvestigationSession CRD creation strictly between "the
	// new RR's name is known" and "the RR becomes visible to any other
	// component" -- closing the race where RO/AA/KA can process a
	// freshly-created RR before AF's own later, separate InvestigationSession
	// Create call lands (see ka_investigate_mcp.go/af_investigate_alert.go
	// for the actual reordering that consumes these hooks).
	Describe("CreateRRHooks / HandleCreateRRWithHooks (#2265)", func() {
		It("UT-AF-2265-001: BeforeCreate fires with the about-to-be-created RR's name strictly before the RR is visible to any reader", func() {
			tc := newTypedFakeClient()
			var hookRRName string
			var rrVisibleAtHookTime bool
			hooks := tools.CreateRRHooks{
				BeforeCreate: func(ctx context.Context, rrName string) error {
					hookRRName = rrName
					var probe remediationv1.RemediationRequest
					err := tc.Get(ctx, crclient.ObjectKey{Namespace: "prod", Name: rrName}, &probe)
					rrVisibleAtHookTime = err == nil
					return nil
				},
			}

			result, err := tools.HandleCreateRRWithHooks(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "hook order test", APIVersion: "apps/v1",
			}, "sre-user", hooks)
			Expect(err).NotTo(HaveOccurred())

			Expect(hookRRName).To(Equal(result.RRID), "BeforeCreate must fire with exactly the name the RR is ultimately created under")
			Expect(rrVisibleAtHookTime).To(BeFalse(),
				"#2265: BeforeCreate must fire before the RR becomes visible to any reader, so a caller creating an InvestigationSession from this hook can never lose the race")
			verifyTypedRR(tc, "prod", result.RRID)
		})

		It("UT-AF-2265-002: BeforeCreate is never invoked on the dedup (AlreadyExists) branch", func() {
			tc := newTypedFakeClient()
			triager := defaultTestTriager("prod", "Deployment", "dedup-hooks")
			deps := &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: triager, ScopeChecker: testAlwaysManagedScopeChecker()}
			args := &tools.CreateRRArgs{ClusterID: hubClusterID, Namespace: "prod", Kind: "Deployment", Name: "dedup-hooks", Description: "first", APIVersion: "apps/v1"}

			first, err := tools.HandleCreateRR(context.Background(), deps, args, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(first.AlreadyExists).To(BeFalse())

			hookCalled := false
			second, err := tools.HandleCreateRRWithHooks(context.Background(), deps, args, "user", tools.CreateRRHooks{
				BeforeCreate: func(ctx context.Context, rrName string) error {
					hookCalled = true
					return nil
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(second.AlreadyExists).To(BeTrue(), "the second call with identical fingerprint-producing args must hit the dedup branch")
			Expect(second.RRID).To(Equal(first.RRID))
			Expect(hookCalled).To(BeFalse(), "BeforeCreate must only fire for a genuinely new RR -- the dedup branch's RR predates this call, so no race exists for it")
		})

		It("UT-AF-2265-003: a BeforeCreate error aborts RR creation entirely", func() {
			tc := newTypedFakeClient()
			boom := errors.New("simulated InvestigationSession creation failure")

			_, err := tools.HandleCreateRRWithHooks(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "abort-test"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "abort-test", Description: "abort test", APIVersion: "apps/v1",
			}, "user", tools.CreateRRHooks{
				BeforeCreate: func(ctx context.Context, rrName string) error { return boom },
			})
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, boom)).To(BeTrue())

			var list remediationv1.RemediationRequestList
			Expect(tc.List(context.Background(), &list, crclient.InNamespace("prod"))).To(Succeed())
			Expect(list.Items).To(BeEmpty(), "an aborted BeforeCreate hook must prevent the RR from ever being created")
		})

		It("UT-AF-2265-004: AfterCreate fires with the persisted RR, real UID included, after Create succeeds", func() {
			tc := newTypedFakeClientWithUIDAssignment()
			var afterCreateRR *remediationv1.RemediationRequest

			result, err := tools.HandleCreateRRWithHooks(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "backfill-test"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "backfill-test", Description: "backfill test", APIVersion: "apps/v1",
			}, "user", tools.CreateRRHooks{
				AfterCreate: func(ctx context.Context, rr *remediationv1.RemediationRequest) { afterCreateRR = rr },
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(afterCreateRR).NotTo(BeNil())
			Expect(afterCreateRR.Name).To(Equal(result.RRID))
			Expect(afterCreateRR.UID).NotTo(BeEmpty(), "#1300: AfterCreate must see the real, persisted RR so its UID can back-fill the InvestigationSession's OwnerReference")
		})

		It("UT-AF-2265-005: AfterCreate is never invoked on the dedup (AlreadyExists) branch", func() {
			tc := newTypedFakeClient()
			triager := defaultTestTriager("prod", "Deployment", "dedup-after")
			deps := &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: triager, ScopeChecker: testAlwaysManagedScopeChecker()}
			args := &tools.CreateRRArgs{ClusterID: hubClusterID, Namespace: "prod", Kind: "Deployment", Name: "dedup-after", Description: "first", APIVersion: "apps/v1"}

			_, err := tools.HandleCreateRR(context.Background(), deps, args, "user")
			Expect(err).NotTo(HaveOccurred())

			afterCreateCalled := false
			second, err := tools.HandleCreateRRWithHooks(context.Background(), deps, args, "user", tools.CreateRRHooks{
				AfterCreate: func(ctx context.Context, rr *remediationv1.RemediationRequest) { afterCreateCalled = true },
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(second.AlreadyExists).To(BeTrue())
			Expect(afterCreateCalled).To(BeFalse(), "AfterCreate must only fire for a genuinely new RR")
		})

		It("UT-AF-2265-006: HandleCreateRR (no hooks) behaves identically to HandleCreateRRWithHooks with an empty CreateRRHooks{}", func() {
			tc := newTypedFakeClient()
			result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{Client: tc, ControllerNS: "prod", Triager: defaultTestTriager("prod", "Deployment", "web"), ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
				Namespace: "prod", Kind: "Deployment", Name: "web", Description: "backward compat", APIVersion: "apps/v1",
			}, "user")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).NotTo(BeEmpty())
			Expect(result.AlreadyExists).To(BeFalse())
		})
	})
})
