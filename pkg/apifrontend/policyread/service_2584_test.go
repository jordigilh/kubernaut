package policyread_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	spv1 "github.com/jordigilh/kubernaut/api/signalprocessing/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	fmcclient "github.com/jordigilh/kubernaut/pkg/fleet/fmc"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	metadatafake "k8s.io/client-go/metadata/fake"
)

var policyReadTestResourceID = inventory.CanonicalResourceID(scope.ResourceIdentity{ClusterID: "", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "payments", Name: "checkout"})

type policyReadAuditRecorder struct {
	events []*audit.Event
}

func (r *policyReadAuditRecorder) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

func TestPolicyRead(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Policy Read Suite")
}

var _ = Describe("BR-AI-085 / BR-AI-088: policy scope projection", func() {
	It("UT-AF-2593-PUBLIC-METADATA-001 [BR-API-001]: accepts an empty result without evaluating a freshness marker", func() {
		page := inventory.Page{State: inventory.StateEmpty, Completeness: inventory.CompletenessComplete, Freshness: inventory.Freshness{State: inventory.FreshnessStale}}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{LocalInventory: &inventoryStub{page: page}, Authorizer: allowAuthorizer{}})
		Expect(err).NotTo(HaveOccurred())

		result, err := svc.ListInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(inventory.StateEmpty))
		Expect(result.Items).To(BeEmpty())
	})
	It("UT-AF-2584-POLICY-EMPTY-001 [BR-AI-085]: fails closed when policy metadata is unavailable for an empty inventory", func() {
		page := inventory.Page{State: inventory.StateEmpty, Completeness: inventory.CompletenessComplete}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{LocalInventory: &inventoryStub{page: page}, Authorizer: allowAuthorizer{}})
		Expect(err).NotTo(HaveOccurred())

		result, err := svc.ListPolicyScope(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""})
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(result.State).To(Equal(inventory.StateUnavailable))
	})
	It("IT-AF-2592-EMPTY-001 [BR-SECURITY-016]: reports unavailable when the production ACM scope check cannot verify an exact target", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if _, err := io.WriteString(w, `{"data":{"searchResult":[{"count":0,"items":[]}]}}`); err != nil {
				GinkgoWriter.Printf("write Search response: %v\n", err)
			}
		}))
		DeferCleanup(server.Close)
		checker, err := fleet.NewScopeChecker(&recordingScopeChecker{}, fleet.FleetConfig{Enabled: true, Backend: fleet.BackendACM, Endpoint: server.URL}, logr.Discard())
		Expect(err).NotTo(HaveOccurred())
		resource := inventory.Resource{ID: "opaque-id", ClusterID: "prod-east", Version: "v1", Kind: "ConfigMap", Namespace: "payments", Name: "checkout", Scope: inventory.Scope{Included: true}}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{RemoteInventory: &inventoryStub{resource: resource}, Authorizer: allowAuthorizer{}, ScopeChecker: checker})
		Expect(err).NotTo(HaveOccurred())

		result, err := svc.GetInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: "prod-east"}, "opaque-id")
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(result).To(Equal(inventory.Resource{}))
	})
	It("IT-AF-2584-REMOTE-LIST-003 [BR-SCOPE-001]: dispatches remote inventory listing to the FMC client, never ACM Search", func() {
		// TP-2661 phase c re-scope: the wired reader is the FMC client — the
		// stub receives the request on the FMC inventory route — and the
		// never-ACM half is proven by the wire shape (a Search envelope would
		// fail to decode here), not by asserting zero dispatch. The audit
		// assertion is re-expressed to the dispatched outcome.
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			requests.Add(1)
			Expect(r.URL.Path).To(Equal(fmcclient.InventoryPath), "the dispatch must target the FMC inventory route, not ACM Search")
			Expect(r.URL.Query().Get("cluster_id")).To(Equal("prod-east"))
			w.Header().Set("Content-Type", "application/json")
			Expect(json.NewEncoder(w).Encode(inventory.Page{
				State:        inventory.StateSuccess,
				ObservedAt:   time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC),
				Freshness:    inventory.Freshness{State: inventory.FreshnessFresh, AsOf: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)},
				Completeness: inventory.CompletenessComplete,
				Items: []inventory.Resource{{
					ID: inventory.CanonicalResourceID(scope.ResourceIdentity{
						ClusterID: "prod-east", Group: "apps", Version: "v1", Kind: "Deployment",
						Namespace: "payments", Name: "checkout",
					}),
					ClusterID: "prod-east",
					Group:     "apps", Version: "v1", Kind: "Deployment",
					Namespace: "payments", Name: "checkout", Scope: inventory.Scope{Included: true},
				}},
			})).To(Succeed())
		}))
		DeferCleanup(server.Close)
		local := &inventoryStub{page: inventory.Page{State: inventory.StateSuccess, Completeness: inventory.CompletenessComplete}}
		auditor := &policyReadAuditRecorder{}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			LocalInventory:  local,
			RemoteInventory: fmcclient.NewHTTPClient(server.URL),
			Authorizer:      allowAuthorizer{},
			Auditor:         auditor,
		})
		Expect(err).NotTo(HaveOccurred())
		page, err := svc.ListInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: "prod-east"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateSuccess))
		Expect(page.Items).To(HaveLen(1))
		Expect(page.Items[0].ClusterID).To(Equal("prod-east"))
		Expect(local.listCalls).To(BeZero())
		Expect(requests.Load()).To(Equal(int32(1)), "the dispatch reaches the FMC fixture exactly once")
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleManagedResourceListRead))
		Expect(auditor.events[0].UserID).To(Equal("alice"))
		Expect(auditor.events[0].ClusterID).To(Equal("prod-east"))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("success"))
		Expect(auditor.events[0].Detail).NotTo(HaveKey("name"))
	})
	It("IT-AF-2584-008: scopes FMC exact reads to the requested cluster and checks managed scope", func() {
		// TP-2661 phase c re-scope: the wired reader is the FMC client. The
		// cluster-scoping assertion moved from the ACM GraphQL request body to
		// the stub's received path/query; the managed-scope check half is kept
		// unchanged. The old expectation is replaced, not weakened: AF
		// contacting ACM Search for inventory is a fail criterion of TP-2661
		// (objective 4, R4).
		resourceID := inventory.CanonicalResourceID(scope.ResourceIdentity{
			ClusterID: "prod-east", Group: "apps", Version: "v1", Kind: "Deployment",
			Namespace: "payments", Name: "checkout",
		})
		var requestPath, requestQuery string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			requestPath = r.URL.Path
			requestQuery = r.URL.Query().Get("cluster_id")
			w.Header().Set("Content-Type", "application/json")
			Expect(json.NewEncoder(w).Encode(inventory.Resource{
				ID: resourceID, ClusterID: "prod-east", Group: "apps", Version: "v1", Kind: "Deployment",
				Namespace: "payments", Name: "checkout",
				Scope:      inventory.Scope{Included: true, Source: inventory.ScopeSourceResourceLabel, ResourceLabel: inventory.LabelTrue},
				ObservedAt: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC),
			})).To(Succeed())
		}))
		DeferCleanup(server.Close)
		checker := &recordingScopeChecker{}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			RemoteInventory: fmcclient.NewHTTPClient(server.URL), Authorizer: allowAuthorizer{}, ScopeChecker: checker,
		})
		Expect(err).NotTo(HaveOccurred())
		resource, err := svc.GetInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: "prod-east"}, resourceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(resource.ClusterID).To(Equal("prod-east"))
		Expect(requestPath).To(Equal(fmcclient.InventoryPath+"/"+resourceID), "the exact read targets the FMC inventory route with the opaque ID")
		Expect(requestQuery).To(Equal("prod-east"), "the FMC request is scoped to the requested cluster")
		Expect(checker.identity).To(Equal(resource.Identity()))
	})

	It("UT-AF-2584-SCOPE-001 [BR-SECURITY-016]: maps a remote scope failure to unavailable", func() {
		resource := inventory.Resource{ID: "opaque-id", ClusterID: "prod-east", Version: "v1", Kind: "ConfigMap", Namespace: "payments", Name: "checkout", Scope: inventory.Scope{Included: true}}
		checker := &recordingScopeChecker{err: errors.New("scope backend unavailable")}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{RemoteInventory: &inventoryStub{resource: resource}, Authorizer: allowAuthorizer{}, ScopeChecker: checker})
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.GetInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: "prod-east"}, "opaque-id")
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
	})
	It("IT-AF-2584-003 [BR-SCOPE-001, FedRAMP AC-4, AC-6, SI-10]: joins current policy metadata with bounded historical evaluation", func() {
		observedAt := time.Date(2026, 11, 1, 20, 0, 0, 0, time.UTC)
		resource := inventory.Resource{
			ID:         policyReadTestResourceID,
			ClusterID:  "",
			Group:      "apps",
			Version:    "v1",
			Kind:       "Deployment",
			Namespace:  "payments",
			Name:       "checkout",
			Scope:      inventory.Scope{Included: true, Source: inventory.ScopeSourceResourceLabel, ResourceLabel: inventory.LabelTrue, NamespaceLabel: inventory.LabelTrue},
			ObservedAt: observedAt,
		}
		page := inventory.Page{
			State:        inventory.StateSuccess,
			ObservedAt:   observedAt,
			Freshness:    inventory.Freshness{State: inventory.FreshnessFresh, AsOf: observedAt},
			Completeness: inventory.CompletenessComplete,
			Items:        []inventory.Resource{resource},
		}
		ai := aianalysisv1.AIAnalysis{
			ObjectMeta: metav1.ObjectMeta{Name: "ai-checkout", CreationTimestamp: metav1.Time{Time: observedAt.Add(-time.Minute)}},
			Spec: aianalysisv1.AIAnalysisSpec{
				ClusterID: "",
				AnalysisRequest: aianalysisv1.AnalysisRequest{SignalContext: aianalysisv1.SignalContextInput{
					TargetResource: aianalysisv1.TargetResource{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "payments", Name: "checkout"},
				}},
			},
			Status: aianalysisv1.AIAnalysisStatus{
				CompletedAt: &metav1.Time{Time: observedAt.Add(-30 * time.Second)},
				Approval: &aianalysisv1.ApprovalStatus{
					ApprovalRequired: true,
					ApprovalContext: &aianalysisv1.ApprovalContext{PolicyEvaluation: &aianalysisv1.PolicyEvaluation{
						PolicyName:   "approval-policy",
						MatchedRules: []string{"production_requires_review"},
						Decision:     aianalysisv1.PolicyDecisionManualReviewRequired,
						PolicyHash:   strings.Repeat("ab", 32),
					}},
				},
				RCAResult: &aianalysisv1.RCAResult{},
			},
		}
		ai.Status.RCAResult.SelectionAssessment = nil
		ai.Spec.AnalysisRequest.SignalContext.TargetResource = aianalysisv1.TargetResource{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "payments", Name: "checkout"}
		missingGVK := *ai.DeepCopy()
		missingGVK.Spec.AnalysisRequest.SignalContext.TargetResource.APIVersion = ""
		invalidGVK := *ai.DeepCopy()
		invalidGVK.Spec.AnalysisRequest.SignalContext.TargetResource.APIVersion = "apps/"
		otherGroup := *ai.DeepCopy()
		otherGroup.Spec.AnalysisRequest.SignalContext.TargetResource.APIVersion = "other.example/v1"
		// PolicyEvaluation is persisted in the RCA result's investigation data in
		// production; this fixture uses the public status shape and checks that
		// absent fields remain absent rather than being inferred.

		svc, err := policyread.NewService(policyread.Config{
			Namespace: "kubernaut-system",
			BasePath:  "/api/v1/console",
		}, policyread.Dependencies{
			LocalInventory: &inventoryStub{page: page},
			CurrentPolicies: &currentPolicyStub{policies: []policyread.PolicyMetadata{
				{Type: "aiAnalysis", ConfigMapName: "aianalysis-policy", ConfigMapKey: "approval.rego", Revision: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Threshold: &policyread.Threshold{Value: 0.85, Source: "runtime-config", Kind: "rego-approval"}},
				{Type: "signalProcessing", ConfigMapName: "signalprocessing-policy", ConfigMapKey: "policy.rego", Revision: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			}},
			History:    &historyStub{ai: []aianalysisv1.AIAnalysis{ai, missingGVK, invalidGVK, otherGroup}},
			Authorizer: allowAuthorizer{},
		})
		Expect(err).NotTo(HaveOccurred())

		result, err := svc.ListPolicyScope(context.Background(), &auth.UserIdentity{Username: "alice", Groups: []string{"sre"}}, inventory.Filters{ClusterID: ""})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(inventory.StateSuccess))
		Expect(result.Items).To(HaveLen(1))
		Expect(result.Items[0].CurrentPolicies).To(HaveLen(2))
		Expect(result.Items[0].CurrentPolicies[0].Threshold.Value).To(Equal(0.85))
		Expect(result.Items[0].CurrentPolicies[0].Threshold.Source).To(Equal("runtime-config"))
		Expect(result.Items[0].CurrentPolicies[0].Revision).To(Equal("sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
		Expect(result.Items[0].HistoricalEvaluations).To(HaveLen(1))
		Expect(result.Items[0].HistoricalEvaluations[0].Source).To(Equal("AIAnalysis"))
		Expect(result.Items[0].HistoricalEvaluations[0].MatchedRules).To(ConsistOf("production_requires_review"))
		Expect(result.Items[0].HistoricalEvaluations[0].PolicyHash).To(Equal("sha256:"+strings.Repeat("ab", 32)), "UT-AF-2584-013: the shared evaluation hash uses the same normalized form as the policy-context read")
		Expect(result.Items[0].InventoryLink).To(ContainSubstring("/inventory/managed-resources/" + resource.ID))

		encoded, err := json.Marshal(result)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring("package approval"))
		Expect(string(encoded)).NotTo(ContainSubstring("package signal"))
		Expect(string(encoded)).NotTo(ContainSubstring("secret"))
		Expect(string(encoded)).NotTo(ContainSubstring("total"))
	})

	It("does not fetch SignalProcessing history when projecting policy scope [BR-SAFETY-001, #2651]", func() {
		observedAt := time.Date(2026, 11, 1, 20, 0, 0, 0, time.UTC)
		resource := inventory.Resource{
			ID:         policyReadTestResourceID,
			ClusterID:  "",
			Group:      "apps",
			Version:    "v1",
			Kind:       "Deployment",
			Namespace:  "payments",
			Name:       "checkout",
			Scope:      inventory.Scope{Included: true},
			ObservedAt: observedAt,
		}
		page := inventory.Page{
			State:        inventory.StateSuccess,
			ObservedAt:   observedAt,
			Freshness:    inventory.Freshness{State: inventory.FreshnessFresh, AsOf: observedAt},
			Completeness: inventory.CompletenessComplete,
			Items:        []inventory.Resource{resource},
		}
		ai := aianalysisv1.AIAnalysis{
			ObjectMeta: metav1.ObjectMeta{Name: "ai-checkout", CreationTimestamp: metav1.Time{Time: observedAt.Add(-time.Minute)}},
			Spec: aianalysisv1.AIAnalysisSpec{
				AnalysisRequest: aianalysisv1.AnalysisRequest{SignalContext: aianalysisv1.SignalContextInput{
					TargetResource: aianalysisv1.TargetResource{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "payments", Name: "checkout"},
				}},
			},
		}
		history := &historyStub{ai: []aianalysisv1.AIAnalysis{ai}}
		svc, err := policyread.NewService(policyread.Config{Namespace: "kubernaut-system"}, policyread.Dependencies{
			LocalInventory: &inventoryStub{page: page},
			CurrentPolicies: &currentPolicyStub{policies: []policyread.PolicyMetadata{
				{Type: "aiAnalysis", ConfigMapName: "aianalysis-policy", ConfigMapKey: "approval.rego", Revision: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			}},
			History:    history,
			Authorizer: allowAuthorizer{},
		})
		Expect(err).NotTo(HaveOccurred())

		result, err := svc.ListPolicyScope(context.Background(), &auth.UserIdentity{Username: "alice"}, inventory.Filters{ClusterID: ""})

		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(inventory.StateSuccess))
		Expect(result.Items).To(HaveLen(1))
		Expect(result.Items[0].HistoricalEvaluations).To(HaveLen(1))
		// UT-AF-2651-002 [BR-SAFETY-001, #2651]: SP history is never fetched; its
		// records cannot be safely matched (see #2592) so the dead reads are gone.
		Expect(history.spCalls).To(BeZero())
	})

	It("UT-AF-2584-008 [BR-API-001]: returns a state-only stale result without records", func() {
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			LocalInventory: &inventoryStub{page: inventory.Page{State: inventory.StateStale, Completeness: inventory.CompletenessPartial}},
			Authorizer:     allowAuthorizer{},
		})
		Expect(err).NotTo(HaveOccurred())

		result, err := svc.ListPolicyScope(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""})
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateStale))
		Expect(result.State).To(Equal(inventory.StateStale))
		Expect(result.Items).To(BeEmpty())
	})

	DescribeTable("UT-AF-2584-010 [BR-SECURITY-016]: rejects non-interactive callers before inventory reads", func(identity *auth.UserIdentity) {
		reader := &inventoryStub{page: inventory.Page{State: inventory.StateSuccess, Completeness: inventory.CompletenessComplete}}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{LocalInventory: reader, Authorizer: allowAuthorizer{}})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.ListInventory(context.Background(), identity, inventory.Filters{ClusterID: ""})
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateForbidden))
		Expect(reader.listCalls).To(Equal(0))
	},
		Entry("missing identity", nil),
		Entry("service account", user("system:serviceaccount:kubernaut-system:af", true)),
	)

	It("UT-AF-2584-008 [BR-API-001]: keeps exact backend failures distinct from not-found", func() {
		resourceID := policyReadTestResourceID
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			LocalInventory: &inventoryStub{getErr: inventory.ErrUnavailable},
			Authorizer:     allowAuthorizer{},
		})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.GetInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""}, resourceID)
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
	})

	It("UT-AF-2584-010 [BR-SECURITY-016]: maps exact local target authorizer failures to unavailable", func() {
		resourceID := policyReadTestResourceID
		authorizer := &targetAuthorizer{err: errors.New("subject access review unavailable")}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			LocalInventory: &inventoryStub{resource: inventory.Resource{
				ID: resourceID, ClusterID: "", Group: "apps", Version: "v1", Kind: "Deployment",
				Namespace: "payments", Name: "checkout", Scope: inventory.Scope{Included: true},
			}},
			Authorizer: authorizer,
		})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.GetInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""}, resourceID)
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(authorizer.target.Resource).To(Equal("deployments"))
	})

	It("UT-AF-2584-010 [BR-SECURITY-016]: maps exact local target denials to not-found", func() {
		resourceID := policyReadTestResourceID
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			LocalInventory: &inventoryStub{resource: inventory.Resource{
				ID: resourceID, ClusterID: "", Group: "apps", Version: "v1", Kind: "Deployment",
				Namespace: "payments", Name: "checkout", Scope: inventory.Scope{Included: true},
			}},
			Authorizer: &targetAuthorizer{},
		})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.GetInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""}, resourceID)
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2584-010 [BR-SECURITY-016]: fails closed when an exact local resource kind is not allowlisted", func() {
		resourceID := policyReadTestResourceID
		authorizer := &targetAuthorizer{allowed: true}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			LocalInventory: &inventoryStub{resource: inventory.Resource{
				ID: resourceID, ClusterID: "", Version: "v1", Kind: "ConfigMap",
				Namespace: "payments", Name: "checkout", Scope: inventory.Scope{Included: true},
			}},
			Authorizer: authorizer,
		})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.GetInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""}, resourceID)
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(authorizer.calls).To(BeZero())
	})

	It("IT-AF-2584-006 [BR-AI-085, FedRAMP SI-10]: returns a state-only failure when runtime policy metadata is unavailable", func() {
		resource := inventory.Resource{
			ID:        policyReadTestResourceID,
			ClusterID: "", Group: "apps", Version: "v1", Kind: "Deployment",
			Namespace: "payments", Name: "checkout",
			Scope: inventory.Scope{Included: true},
		}
		page := inventory.Page{
			State:        inventory.StateSuccess,
			Completeness: inventory.CompletenessComplete,
			Items:        []inventory.Resource{resource},
		}
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			LocalInventory:  &inventoryStub{page: page},
			CurrentPolicies: &currentPolicyStub{err: errors.New("configmaps \"aianalysis-config\" is forbidden")},
			Authorizer:      allowAuthorizer{},
		})
		Expect(err).NotTo(HaveOccurred())

		result, err := svc.ListPolicyScope(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""})
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(result.State).To(Equal(inventory.StateUnavailable))
		Expect(result.Items).To(BeEmpty())
		Expect(result.NextCursor).To(BeEmpty())

		encoded, err := json.Marshal(result)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring(`"items"`))
	})

	It("IT-AF-2584-007 [BR-SCOPE-001]: cursor pages are deterministic and links preserve exact scope", func() {
		scheme := runtime.NewScheme()
		Expect(metav1.AddMetaToScheme(scheme)).To(Succeed())
		client := metadatafake.NewSimpleMetadataClient(scheme, metadataDeployment("alpha"), metadataDeployment("beta"))
		reader, err := policyread.NewLocalInventoryReader(policyread.LocalInventoryConfig{
			MetadataClient: client,
			ScopeResolver:  &localScopeStub{},
			Now:            func() time.Time { return time.Date(2026, 11, 1, 20, 0, 0, 0, time.UTC) },
			Kinds: []policyread.LocalResourceKind{{
				Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment", Namespaced: true,
			}},
		})
		Expect(err).NotTo(HaveOccurred())
		svc, err := policyread.NewService(policyread.Config{BasePath: "/api/v1/console"}, policyread.Dependencies{
			LocalInventory:  reader,
			CurrentPolicies: &currentPolicyStub{},
			History:         &historyStub{},
			Authorizer:      allowAuthorizer{},
		})
		Expect(err).NotTo(HaveOccurred())

		filters := inventory.Filters{ClusterID: "", Limit: 1}
		first, err := svc.ListPolicyScope(context.Background(), user("alice", false), filters)
		Expect(err).NotTo(HaveOccurred())
		Expect(first.Items).To(HaveLen(1))
		Expect(first.NextCursor).To(Equal(first.Items[0].ID))

		repeated, err := svc.ListPolicyScope(context.Background(), user("alice", false), filters)
		Expect(err).NotTo(HaveOccurred())
		Expect(repeated.Items).To(HaveLen(1))
		Expect(repeated.Items[0].ID).To(Equal(first.Items[0].ID))

		second, err := svc.ListPolicyScope(context.Background(), user("alice", false), inventory.Filters{ClusterID: "", Limit: 1, Cursor: first.NextCursor})
		Expect(err).NotTo(HaveOccurred())
		Expect(second.Items).To(HaveLen(1))
		Expect(second.Items[0].ID).NotTo(Equal(first.Items[0].ID))
		Expect(second.NextCursor).To(BeEmpty())

		// #2825 ratified contract (D2): hub-local links carry no cluster_id
		// parameter — the server-issued link must be followable under the
		// strict parser (omit-for-hub, never supplied-but-empty).
		Expect(first.Items[0].InventoryLink).To(Equal(
			"/api/v1/console/inventory/managed-resources/" + first.Items[0].ID))
	})

	It("UT-AF-2584-009 [BR-SECURITY-016, FedRAMP SI-10]: the policy-scope projection exposes only allowlisted fields", func() {
		observedAt := time.Date(2026, 11, 1, 20, 0, 0, 0, time.UTC)
		resource := inventory.Resource{
			ID: policyReadTestResourceID, ClusterID: "", Group: "apps", Version: "v1",
			Kind: "Deployment", Namespace: "payments", Name: "checkout",
			Scope: inventory.Scope{Included: true},
		}
		page := inventory.Page{
			State: inventory.StateSuccess, ObservedAt: observedAt,
			Completeness: inventory.CompletenessComplete,
			Items:        []inventory.Resource{resource},
		}
		svc, err := policyread.NewService(policyread.Config{Namespace: "kubernaut-system", BasePath: "/api/v1/console"}, policyread.Dependencies{
			LocalInventory: &inventoryStub{page: page},
			CurrentPolicies: &currentPolicyStub{policies: []policyread.PolicyMetadata{{
				Type: "aiAnalysis", ConfigMapName: "aianalysis-policy", ConfigMapKey: "approval.rego",
				Revision:  "sha256:" + strings.Repeat("a", 64),
				Threshold: &policyread.Threshold{Value: 0.85, Source: "runtime-config", Kind: "rego-approval"},
			}}},
			History:    &historyStub{},
			Authorizer: allowAuthorizer{},
		})
		Expect(err).NotTo(HaveOccurred())

		result, err := svc.ListPolicyScope(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""})
		Expect(err).NotTo(HaveOccurred())

		encoded, err := json.Marshal(result)
		Expect(err).NotTo(HaveOccurred())
		var document map[string]any
		Expect(json.Unmarshal(encoded, &document)).To(Succeed())

		// The projection is an allowlist, not a filter: any field added to the
		// response types without updating this contract fails here.
		Expect(keysOf(document)).To(ConsistOf("apiVersion", "kind", "state", "observedAt", "freshness", "completeness", "items"))
		items, ok := document["items"].([]any)
		Expect(ok).To(BeTrue())
		Expect(items).To(HaveLen(1))
		item, ok := items[0].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(keysOf(item)).To(ConsistOf("id", "resource", "currentPolicies", "inventoryLink"))
		policies, ok := item["currentPolicies"].([]any)
		Expect(ok).To(BeTrue())
		Expect(policies).To(HaveLen(1))
		policy, ok := policies[0].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(keysOf(policy)).To(ConsistOf("type", "configMapName", "configMapKey", "revision", "threshold"))

		// Policy source text, tokens and arbitrary payloads never appear.
		Expect(string(encoded)).NotTo(ContainSubstring("package approval"))
		Expect(string(encoded)).NotTo(ContainSubstring("secret"))
	})

	It("UT-AF-2584-008 [BR-API-001]: maps malformed exact backend identity to unavailable", func() {
		resourceID := policyReadTestResourceID
		svc, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			LocalInventory: &inventoryStub{resource: inventory.Resource{ID: resourceID, ClusterID: "other-cluster", Kind: "Deployment", Version: "v1", Name: "checkout"}},
			Authorizer:     allowAuthorizer{},
		})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.GetInventory(context.Background(), user("alice", false), inventory.Filters{ClusterID: ""}, resourceID)
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
	})
})

func user(name string, serviceAccount bool) *auth.UserIdentity {
	return &auth.UserIdentity{Username: name, IsServiceAccount: serviceAccount}
}

// keysOf reports the exact field set of a decoded JSON object, so allowlist
// assertions fail when a new field is added to a response type.
func keysOf(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

type inventoryStub struct {
	page      inventory.Page
	resource  inventory.Resource
	getErr    error
	listCalls int
}

type recordingScopeChecker struct {
	identity scope.ResourceIdentity
	err      error
}

func (s *recordingScopeChecker) Check(_ context.Context, identity scope.ResourceIdentity) (scope.ScopeResult, error) {
	s.identity = identity
	if s.err != nil {
		return scope.ScopeResult{State: scope.ScopeUnavailable, Provenance: scope.ScopeSourceUnavailable}, s.err
	}
	return scope.ScopeResult{State: scope.ScopeVerifiedManaged, Provenance: scope.ScopeSourceResourceLabel}, nil
}

func (s *inventoryStub) List(context.Context, inventory.Filters) (inventory.Page, error) {
	s.listCalls++
	return withFixtureFreshness(s.page), nil
}

// withFixtureFreshness keeps these stubs contract-valid after DD-FLEET-017 D3
// made freshness part of every page that claims inventory (Page.Validate
// rejects a missing state or a zero as_of). The assertion each spec makes is
// unchanged; only the fixture carries the now-required envelope.
func withFixtureFreshness(page inventory.Page) inventory.Page {
	if page.Freshness.State != "" && !page.Freshness.AsOf.IsZero() {
		return page
	}
	if page.Freshness.State == "" {
		page.Freshness.State = inventory.FreshnessFresh
	}
	if page.Freshness.AsOf.IsZero() {
		page.Freshness.AsOf = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	}
	return page
}

func (s *inventoryStub) Get(context.Context, string, string) (inventory.Resource, error) {
	if s.getErr != nil {
		return inventory.Resource{}, s.getErr
	}
	if s.resource.ID == "" {
		return inventory.Resource{}, inventory.ErrNotFound
	}
	return s.resource, nil
}

type currentPolicyStub struct {
	policies []policyread.PolicyMetadata
	err      error
}

func (s *currentPolicyStub) ReadCurrentPolicies(context.Context, string) ([]policyread.PolicyMetadata, error) {
	return s.policies, s.err
}

type historyStub struct {
	ai      []aianalysisv1.AIAnalysis
	spCalls int
}

func (s *historyStub) ListAIAnalysis(context.Context) ([]aianalysisv1.AIAnalysis, error) {
	return s.ai, nil
}

func (s *historyStub) ListSignalProcessing(context.Context) ([]spv1.SignalProcessing, error) {
	s.spCalls++
	return nil, nil
}

type allowAuthorizer struct{}

func (allowAuthorizer) Check(context.Context, string, []string, string) (bool, error) {
	return true, nil
}

func (allowAuthorizer) CheckTarget(context.Context, string, []string, auth.TargetAccess) (bool, error) {
	return true, nil
}

type targetAuthorizer struct {
	allowed bool
	err     error
	target  auth.TargetAccess
	calls   int
}

func (a *targetAuthorizer) Check(context.Context, string, []string, string) (bool, error) {
	return true, nil
}

func (a *targetAuthorizer) CheckTarget(_ context.Context, _ string, _ []string, target auth.TargetAccess) (bool, error) {
	a.calls++
	a.target = target
	return a.allowed, a.err
}

var _ policyread.InventoryReader = (*inventoryStub)(nil)
var _ policyread.CurrentPolicySource = (*currentPolicyStub)(nil)
var _ policyread.HistorySource = (*historyStub)(nil)
var _ policyread.Authorizer = allowAuthorizer{}
