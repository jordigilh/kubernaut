package policyread_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// recordedPolicyHash is the evaluator's on-disk form: bare 64-char hex, no
// "sha256:" prefix (BR-AI-030 / pkg/shared/hotreload file watcher).
var recordedPolicyHash = strings.Repeat("ab", 32)

type policyContextStub struct {
	configs []policyread.PolicyConfig
	err     error
	calls   int
}

func (s *policyContextStub) ReadPolicyContext(context.Context, string) ([]policyread.PolicyConfig, error) {
	s.calls++
	return s.configs, s.err
}

type policyContextAuthorizer struct {
	allowed    bool
	err        error
	calls      int
	capability string
}

func (a *policyContextAuthorizer) Check(_ context.Context, _ string, _ []string, capability string) (bool, error) {
	a.calls++
	a.capability = capability
	return a.allowed, a.err
}

func (a *policyContextAuthorizer) CheckTarget(context.Context, string, []string, auth.TargetAccess) (bool, error) {
	return a.allowed, a.err
}

type policyContextHistory struct {
	records []aianalysisv1.AIAnalysis
	err     error
	calls   int
}

func (h *policyContextHistory) ListAIAnalysis(context.Context) ([]aianalysisv1.AIAnalysis, error) {
	h.calls++
	return h.records, h.err
}

func updatedAt(t time.Time) *time.Time {
	utc := t.UTC()
	return &utc
}

func aiConfig(content string) policyread.PolicyConfig {
	return policyread.PolicyConfig{
		Type:            policyread.PolicyEngineAIAnalysis,
		ConfigMapName:   "aianalysis-policy",
		ConfigMapKey:    "approval.rego",
		Content:         []byte(content),
		UpdatedAt:       updatedAt(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)),
		UpdatedAtSource: "managedFields",
		Threshold:       &policyread.Threshold{Value: 0.8, Source: "runtime-config", Kind: "rego-approval"},
	}
}

func spConfig() policyread.PolicyConfig {
	return policyread.PolicyConfig{
		Type:            policyread.PolicyEngineSignalProcessing,
		ConfigMapName:   "signalpolicy",
		ConfigMapKey:    "policy.rego",
		Content:         []byte("package signal"),
		UpdatedAt:       updatedAt(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)),
		UpdatedAtSource: "creationTimestamp",
	}
}

func policyContextService(t interface {
	Helper()
	Fatalf(string, ...any)
}, configs []policyread.PolicyConfig, records []aianalysisv1.AIAnalysis, authorizer *policyContextAuthorizer, auditor *policyReadAuditRecorder) *policyread.Service {
	t.Helper()
	deps := policyread.Dependencies{
		PolicyContext: &policyContextStub{configs: configs},
		History:       &policyContextHistory{records: records},
		Authorizer:    authorizer,
		Auditor:       auditor,
	}
	service, err := policyread.NewService(policyread.Config{}, deps)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}
	return service
}

func aiEvaluationRecord(name, correlationID string, at time.Time, degraded bool, decision aianalysisv1.PolicyDecision, matched []string) aianalysisv1.AIAnalysis {
	completed := metav1.NewTime(at)
	record := aianalysisv1.AIAnalysis{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: completed},
		Spec: aianalysisv1.AIAnalysisSpec{
			RemediationRequestRef: corev1.ObjectReference{Name: correlationID},
		},
		Status: aianalysisv1.AIAnalysisStatus{CompletedAt: &completed},
	}
	// ApprovalRequired=true is the only writer branch that also persists an
	// ApprovalContext.PolicyEvaluation (pkg/aianalysis/handlers/analyzing.go).
	// MatchedRules is a CRD field with no in-repo writer today; it is retained
	// here to prove the pass-through and bounds.
	record.Status.Approval = &aianalysisv1.ApprovalStatus{
		ApprovalRequired: true,
		ApprovalContext: &aianalysisv1.ApprovalContext{
			PolicyEvaluation: &aianalysisv1.PolicyEvaluation{
				PolicyName:   "aianalysis.approval",
				PolicyHash:   recordedPolicyHash,
				MatchedRules: matched,
				Decision:     decision,
			},
		},
	}
	record.Status.InvestigationMetadata = &aianalysisv1.InvestigationMetadata{DegradedMode: degraded}
	return record
}

var _ = Describe("BR-AI-014 / BR-AI-030 / BR-API-001: policy-context projection (#2772)", func() {
	It("UT-AF-2772-CONTEXT-001 [BR-AI-085/088]: projects both engines and omits the SignalProcessing threshold", func() {
		authorizer := &policyContextAuthorizer{allowed: true}
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, nil, authorizer, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateSuccess))
		Expect(page.Source).To(Equal(policyread.PolicyContextSourceName))
		Expect(page.Freshness.State).To(Equal(inventory.FreshnessFresh))
		Expect(page.Completeness).To(Equal(inventory.CompletenessComplete))
		Expect(page.Engines).To(HaveLen(2))

		ai := page.Engines[0]
		Expect(ai.Type).To(Equal(policyread.PolicyEngineAIAnalysis))
		Expect(ai.Threshold).NotTo(BeNil())
		Expect(ai.Threshold.Value).To(Equal(0.8))
		sp := page.Engines[1]
		Expect(sp.Type).To(Equal(policyread.PolicyEngineSignalProcessing))
		Expect(sp.Threshold).To(BeNil())
	})

	It("UT-AF-2772-CONTEXT-002 [BR-AI-030, AU-3]: pins the revision to the ConfigMap content and publishes the source", func() {
		authorizer := &policyContextAuthorizer{allowed: true}
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, nil, authorizer, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].Revision).To(MatchRegexp(`^sha256:[0-9a-f]{64}$`))
		Expect(page.Engines[0].RevisionSource).To(Equal(policyread.RevisionSourceConfigMapContent))
		Expect(page.Engines[0].Source).To(Equal("package approval"))
		Expect(page.Engines[1].Source).To(Equal("package signal"))
		Expect(page.Engines[0].UpdatedAtSource).To(Equal("managedFields"))
		Expect(page.Engines[1].UpdatedAtSource).To(Equal("creationTimestamp"))
	})

	It("UT-AF-2772-CONTEXT-003 [ASVS V8]: caps the Rego disclosure and marks truncation", func() {
		authorizer := &policyContextAuthorizer{allowed: true}
		large := strings.Repeat("a", int(policyread.DefaultPolicySourceBytes)+1024)
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig(large), spConfig()}, nil, authorizer, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].SourceTruncated).To(BeTrue())
		Expect(int64(len(page.Engines[0].Source))).To(Equal(policyread.DefaultPolicySourceBytes))
	})

	It("UT-AF-2772-CONTEXT-004 [BR-AI-014]: the newest degraded analysis marks the engine degraded", func() {
		older := aiEvaluationRecord("ai-old", "rr-old", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionApproved, nil)
		newest := aiEvaluationRecord("ai-new", "rr-new", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), true, aianalysisv1.PolicyDecisionDegradedMode, nil)
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{older, newest}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].Health.Status).To(Equal(policyread.PolicyHealthDegraded))
		Expect(page.Engines[0].Health.Source).To(Equal(policyread.AIAnalysisHealthSource))
		Expect(page.Engines[0].Health.ObservedAt).NotTo(BeNil())
		Expect(page.Engines[1].Health.Status).To(Equal(policyread.PolicyHealthUnknown))
		Expect(page.Engines[1].Health.Source).To(Equal(policyread.SPHealthSource))
	})

	It("UT-AF-2772-CONTEXT-005 [BR-AI-014]: the newest healthy analysis marks the engine healthy", func() {
		older := aiEvaluationRecord("ai-old", "rr-old", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), true, aianalysisv1.PolicyDecisionDegradedMode, nil)
		newest := aiEvaluationRecord("ai-new", "rr-new", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionApproved, nil)
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{older, newest}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].Health.Status).To(Equal(policyread.PolicyHealthHealthy))
	})

	It("UT-AF-2772-CONTEXT-006 [BR-AI-014]: no AIAnalysis records keeps both engines explicitly unknown", func() {
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, nil, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].Health.Status).To(Equal(policyread.PolicyHealthUnknown))
		Expect(page.Engines[0].Health.ObservedAt).To(BeNil())
		Expect(page.Engines[1].Health.Status).To(Equal(policyread.PolicyHealthUnknown))
	})

	It("UT-AF-2772-CONTEXT-007 [CC7.2]: orders evaluations newest-first and bounds them", func() {
		records := make([]aianalysisv1.AIAnalysis, 0, 25)
		for i := 0; i < 25; i++ {
			at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Hour)
			records = append(records, aiEvaluationRecord("ai-"+string(rune('a'+i)), "rr-"+string(rune('a'+i)), at, false, aianalysisv1.PolicyDecisionApproved, []string{"rule"}))
		}
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, records, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].RecentEvaluations).To(HaveLen(policyread.DefaultHistoryLimit))
		for i := 1; i < len(page.Engines[0].RecentEvaluations); i++ {
			Expect(page.Engines[0].RecentEvaluations[i-1].ObservedAt).NotTo(BeTemporally("<", page.Engines[0].RecentEvaluations[i].ObservedAt))
		}
	})

	It("UT-AF-2772-CONTEXT-008 [AU-2, CC7.2]: issues the case id and server-issued case link per evaluation", func() {
		record := aiEvaluationRecord("ai-1", "rr-42", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionManualReviewRequired, []string{"production_requires_review"})
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{record}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].RecentEvaluations).To(HaveLen(1))
		evaluation := page.Engines[0].RecentEvaluations[0]
		Expect(evaluation.CaseID).To(Equal("rr-42"))
		Expect(evaluation.CaseLink).To(Equal("/api/v1/console/audit/lifecycle?correlation_id=rr-42"))
		Expect(evaluation.Decision).To(Equal("ManualReviewRequired"))
		Expect(evaluation.MatchedRules).To(ConsistOf("production_requires_review"))
	})

	It("UT-AF-2772-CONTEXT-009 [honesty]: SignalProcessing exposes an explicit empty evaluation list", func() {
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, nil, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[1].RecentEvaluations).NotTo(BeNil())
		Expect(page.Engines[1].RecentEvaluations).To(BeEmpty())
	})

	It("UT-AF-2772-CONTEXT-010 [ASVS V7]: fails closed when the policy source or history is unavailable", func() {
		service := policyContextService(GinkgoT(), nil, nil, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})
		_, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))

		badSource := policyread.Dependencies{
			PolicyContext: &policyContextStub{err: errors.New("configmap read failed")},
			History:       &policyContextHistory{},
			Authorizer:    &policyContextAuthorizer{allowed: true},
		}
		sourceService, sourceErr := policyread.NewService(policyread.Config{}, badSource)
		Expect(sourceErr).NotTo(HaveOccurred())
		_, err = sourceService.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))

		badHistory := policyread.Dependencies{
			PolicyContext: &policyContextStub{configs: []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}},
			History:       &policyContextHistory{err: errors.New("list failed")},
			Authorizer:    &policyContextAuthorizer{allowed: true},
		}
		svc, svcErr := policyread.NewService(policyread.Config{}, badHistory)
		Expect(svcErr).NotTo(HaveOccurred())
		_, err = svc.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).To(HaveOccurred())
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
	})

	It("UT-AF-2772-AUTH-001 [AC-6]: rejects a missing identity", func() {
		source := &policyContextStub{configs: []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}}
		history := &policyContextHistory{}
		service, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{PolicyContext: source, History: history, Authorizer: &policyContextAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		_, err = service.ListPolicyContext(context.Background(), nil)
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateForbidden))
		Expect(source.calls).To(BeZero())
		Expect(history.calls).To(BeZero())
	})

	It("UT-AF-2772-AUTH-002 [AC-6]: rejects service accounts", func() {
		source := &policyContextStub{configs: []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}}
		history := &policyContextHistory{}
		service, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{PolicyContext: source, History: history, Authorizer: &policyContextAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		_, err = service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "bot", IsServiceAccount: true})
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateForbidden))
		Expect(source.calls).To(BeZero())
		Expect(history.calls).To(BeZero())
	})

	It("UT-AF-2772-AUTH-003 [AC-6]: a missing authorizer fails closed unavailable", func() {
		source := &policyContextStub{configs: []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}}
		history := &policyContextHistory{}
		service, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{PolicyContext: source, History: history})
		Expect(err).NotTo(HaveOccurred())

		_, err = service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(source.calls).To(BeZero())
		Expect(history.calls).To(BeZero())
	})

	It("UT-AF-2772-AUTH-004 [AC-6]: a SAR error fails closed before reading", func() {
		source := &policyContextStub{configs: []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}}
		history := &policyContextHistory{}
		service, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{PolicyContext: source, History: history, Authorizer: &policyContextAuthorizer{err: errors.New("sar failed")}})
		Expect(err).NotTo(HaveOccurred())

		_, err = service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(source.calls).To(BeZero())
		Expect(history.calls).To(BeZero())
	})

	It("UT-AF-2772-AUTH-005 [AC-6]: a denied capability is forbidden before reading", func() {
		source := &policyContextStub{configs: []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}}
		history := &policyContextHistory{}
		authorizer := &policyContextAuthorizer{allowed: false}
		service, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{PolicyContext: source, History: history, Authorizer: authorizer})
		Expect(err).NotTo(HaveOccurred())

		_, err = service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateForbidden))
		Expect(authorizer.capability).To(Equal("kubernaut_read_policy_context"))
		Expect(source.calls).To(BeZero(), "authorization must precede any policy source read")
		Expect(history.calls).To(BeZero(), "authorization must precede any history read")
	})

	It("UT-AF-2772-CONTEXT-011 [ASVS V7]: a missing source, missing history or incomplete engine set fails closed", func() {
		noSource, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{History: &policyContextHistory{}, Authorizer: &policyContextAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())
		_, err = noSource.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))

		noHistory, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
			PolicyContext: &policyContextStub{configs: []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}},
			Authorizer:    &policyContextAuthorizer{allowed: true},
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = noHistory.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))

		incomplete := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval")}, nil, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})
		_, err = incomplete.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))

		duplicate := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), aiConfig("package approval"), spConfig()}, nil, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})
		_, err = duplicate.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))

		unknown := aiConfig("package approval")
		unknown.Type = "scopePolicy"
		unknownEngine := policyContextService(GinkgoT(), []policyread.PolicyConfig{unknown, spConfig()}, nil, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})
		_, err = unknownEngine.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable))
	})

	It("UT-AF-2772-CONTEXT-012 [AU-2]: falls back to the deprecated RemediationID for the case identity", func() {
		record := aiEvaluationRecord("ai-1", "", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionApproved, nil)
		record.Spec.RemediationID = "rr-legacy"
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{record}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].RecentEvaluations).To(HaveLen(1))
		Expect(page.Engines[0].RecentEvaluations[0].CaseID).To(Equal("rr-legacy"))
		Expect(page.Engines[0].RecentEvaluations[0].CaseLink).To(ContainSubstring("correlation_id=rr-legacy"))

		// No recorded correlation at all: the evaluation is still honest and
		// omits both case fields rather than fabricating an identity/link.
		uncorrelated := aiEvaluationRecord("ai-2", "", time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionApproved, nil)
		uncorrelatedService := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{uncorrelated}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})
		page, err = uncorrelatedService.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].RecentEvaluations[0].CaseID).To(BeEmpty())
		Expect(page.Engines[0].RecentEvaluations[0].CaseLink).To(BeEmpty())
	})

	It("UT-AF-2772-CONTEXT-013 [ASVS V8]: truncation never splits a UTF-8 sequence", func() {
		// Three bytes per rune; 65536 % 3 == 1, so the byte cap lands mid-rune
		// and the boundary trim must drop exactly one byte.
		large := strings.Repeat("€", int(policyread.DefaultPolicySourceBytes))
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig(large), spConfig()}, nil, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].SourceTruncated).To(BeTrue())
		Expect(utf8.ValidString(page.Engines[0].Source)).To(BeTrue())
		Expect(int64(len(page.Engines[0].Source))).To(Equal(policyread.DefaultPolicySourceBytes - 1))
	})

	It("UT-AF-2772-CONTEXT-014 [BR-AI-014]: health ignores records that never ran a policy evaluation", func() {
		// A newer in-flight analysis (no PolicyEvaluation) must not mask the
		// last real engine observation and must never imply healthy.
		inFlight := aianalysisv1.AIAnalysis{
			ObjectMeta: metav1.ObjectMeta{Name: "ai-inflight", CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC))},
		}
		evaluated := aiEvaluationRecord("ai-evaluated", "rr-1", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), true, aianalysisv1.PolicyDecisionDegradedMode, nil)
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{inFlight, evaluated}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].Health.Status).To(Equal(policyread.PolicyHealthDegraded))
		Expect(page.Engines[0].Health.ObservedAt).NotTo(BeNil())
		Expect(page.Engines[0].RecentEvaluations).To(HaveLen(1))
	})

	It("UT-AF-2772-CONTEXT-015 [BR-AI-014]: absent InvestigationMetadata is unknown, never healthy", func() {
		record := aiEvaluationRecord("ai-1", "rr-1", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionApproved, nil)
		record.Status.InvestigationMetadata = nil
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{record}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].Health.Status).To(Equal(policyread.PolicyHealthUnknown))
		Expect(page.Engines[0].Health.Source).To(Equal(policyread.HealthSourceNotRecorded))
		Expect(page.Engines[0].Health.ObservedAt).To(BeNil())
	})

	It("UT-AF-2772-CONTEXT-016 [CC7.2]: timestamp ties resolve deterministically by namespaced name", func() {
		at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
		healthy := aiEvaluationRecord("ai-a", "rr-a", at, false, aianalysisv1.PolicyDecisionApproved, nil)
		degraded := aiEvaluationRecord("ai-z", "rr-z", at, true, aianalysisv1.PolicyDecisionDegradedMode, nil)

		for _, records := range [][]aianalysisv1.AIAnalysis{{healthy, degraded}, {degraded, healthy}} {
			service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, records, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})
			page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
			Expect(err).NotTo(HaveOccurred())
			// "ai-a" sorts first, so its healthy observation wins both orders.
			Expect(page.Engines[0].Health.Status).To(Equal(policyread.PolicyHealthHealthy))
		}
	})

	It("UT-AF-2772-CONTEXT-017 [BR-AI-014]: an auto-approved evaluation still reports recorded health", func() {
		// A normal healthy evaluation is auto-approved: Approval exists but
		// ApprovalContext/PolicyEvaluation do not. DegradedMode is still
		// recorded on every successful evaluation, so health must use it.
		at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
		autoApproved := func(name string, degraded bool) aianalysisv1.AIAnalysis {
			completed := metav1.NewTime(at)
			record := aianalysisv1.AIAnalysis{
				ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: completed},
				Spec:       aianalysisv1.AIAnalysisSpec{RemediationRequestRef: corev1.ObjectReference{Name: "rr-" + name}},
				Status:     aianalysisv1.AIAnalysisStatus{CompletedAt: &completed},
			}
			record.Status.Approval = &aianalysisv1.ApprovalStatus{ApprovalRequired: false}
			record.Status.InvestigationMetadata = &aianalysisv1.InvestigationMetadata{DegradedMode: degraded}
			return record
		}

		healthyService := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{autoApproved("ai-healthy", false)}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})
		page, err := healthyService.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].Health.Status).To(Equal(policyread.PolicyHealthHealthy))
		Expect(page.Engines[0].Health.ObservedAt).NotTo(BeNil())
		Expect(page.Engines[0].RecentEvaluations).To(BeEmpty(), "auto-approved evaluations persist no PolicyEvaluation")

		degradedService := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{autoApproved("ai-degraded", true)}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})
		page, err = degradedService.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].Health.Status).To(Equal(policyread.PolicyHealthDegraded))
	})

	It("UT-AF-2772-CONTEXT-018 [BR-AI-030]: normalizes the persisted bare hash so it equals the engine revision", func() {
		const content = "package approval"
		digest := sha256.Sum256([]byte(content))
		bare := hex.EncodeToString(digest[:])
		record := aiEvaluationRecord("ai-1", "rr-1", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionApproved, nil)
		record.Status.Approval.ApprovalContext.PolicyEvaluation.PolicyHash = bare

		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig(content), spConfig()}, []aianalysisv1.AIAnalysis{record}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})
		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].Revision).To(Equal("sha256:" + bare))
		Expect(page.Engines[0].RecentEvaluations).To(HaveLen(1))
		Expect(page.Engines[0].RecentEvaluations[0].PolicyHash).To(Equal(page.Engines[0].Revision))
	})

	It("UT-AF-2772-CONTEXT-019 [SI-10]: omits an unfollowable case identity and keeps the page schema-valid", func() {
		for _, correlationID := range []string{strings.Repeat("r", 300), "rr:123"} {
			record := aiEvaluationRecord("ai-1", correlationID, time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionApproved, nil)
			service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{record}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

			page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Engines[0].RecentEvaluations).To(HaveLen(1))
			Expect(page.Engines[0].RecentEvaluations[0].CaseID).To(BeEmpty(), correlationID)
			Expect(page.Engines[0].RecentEvaluations[0].CaseLink).To(BeEmpty(), correlationID)
		}
	})

	It("UT-AF-2772-CONTEXT-020 [AU-3]: omits the link but keeps the case id when the audit route is not wired", func() {
		record := aiEvaluationRecord("ai-1", "rr-42", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionApproved, nil)
		service, err := policyread.NewService(policyread.Config{DisableCaseLinks: true}, policyread.Dependencies{
			PolicyContext: &policyContextStub{configs: []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}},
			History:       &policyContextHistory{records: []aianalysisv1.AIAnalysis{record}},
			Authorizer:    &policyContextAuthorizer{allowed: true},
			Auditor:       &policyReadAuditRecorder{},
		})
		Expect(err).NotTo(HaveOccurred())

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].RecentEvaluations).To(HaveLen(1))
		Expect(page.Engines[0].RecentEvaluations[0].CaseID).To(Equal("rr-42"))
		Expect(page.Engines[0].RecentEvaluations[0].CaseLink).To(BeEmpty())
	})

	It("UT-AF-2772-CONTEXT-021 [ASVS V8]: matched-rule bounds never split a UTF-8 sequence", func() {
		// 3-byte rune: 128 % 3 == 2, so a byte cut lands mid-rune.
		rule := strings.Repeat("€", 200)
		record := aiEvaluationRecord("ai-1", "rr-1", time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), false, aianalysisv1.PolicyDecisionApproved, []string{rule})
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, []aianalysisv1.AIAnalysis{record}, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

		page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Engines[0].RecentEvaluations).To(HaveLen(1))
		Expect(page.Engines[0].RecentEvaluations[0].MatchedRules).To(HaveLen(1))
		Expect(page.Engines[0].RecentEvaluations[0].MatchedRules[0]).To(HaveLen(126))
		Expect(utf8.ValidString(page.Engines[0].RecentEvaluations[0].MatchedRules[0])).To(BeTrue())
	})

	It("UT-AF-2772-CONTEXT-022 [ASVS V7]: rejects contract-invalid engine metadata before reading history", func() {
		noThreshold := aiConfig("package approval")
		noThreshold.Threshold = nil
		spThreshold := spConfig()
		spThreshold.Threshold = &policyread.Threshold{Value: 0.5}
		unpaired := aiConfig("package approval")
		unpaired.UpdatedAtSource = ""

		for name, configs := range map[string][]policyread.PolicyConfig{
			"missing AI threshold":        {noThreshold, spConfig()},
			"SP threshold":                {aiConfig("package approval"), spThreshold},
			"unpaired updatedAt metadata": {unpaired, spConfig()},
		} {
			history := &policyContextHistory{}
			service, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
				PolicyContext: &policyContextStub{configs: configs},
				History:       history,
				Authorizer:    &policyContextAuthorizer{allowed: true},
			})
			Expect(err).NotTo(HaveOccurred())

			_, err = service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
			Expect(policyread.StateOf(err)).To(Equal(inventory.StateUnavailable), name)
			Expect(history.calls).To(BeZero(), "%s must fail before the history scan", name)
		}
	})

	It("UT-AF-2772-CONTEXT-023 [CC7.2]: matched-rule ties never collide when joined by a delimiter", func() {
		// CodeRabbit finding: ["a\x00b"] and ["a","b"] compare equal under a
		// delimiter join. With 19 newer records, the 20-item bound retains
		// exactly one of the tied pair; element-wise comparison must retain the
		// same one regardless of source traversal order.
		base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		newer := make([]aianalysisv1.AIAnalysis, 0, 19)
		for i := 0; i < 19; i++ {
			newer = append(newer, aiEvaluationRecord(
				"ai-newer-"+strconv.Itoa(i),
				"rr-newer-"+strconv.Itoa(i),
				base.Add(time.Duration(i+1)*time.Hour),
				false,
				aianalysisv1.PolicyDecisionApproved,
				nil,
			))
		}
		tieDelimited := aiEvaluationRecord("ai-tie-a", "rr-tie", base, false, aianalysisv1.PolicyDecisionApproved, []string{"a\x00b"})
		tieSplit := aiEvaluationRecord("ai-tie-b", "rr-tie", base, false, aianalysisv1.PolicyDecisionApproved, []string{"a", "b"})

		for _, ties := range [][]aianalysisv1.AIAnalysis{{tieDelimited, tieSplit}, {tieSplit, tieDelimited}} {
			records := append(append([]aianalysisv1.AIAnalysis{}, newer...), ties...)
			service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, records, &policyContextAuthorizer{allowed: true}, &policyReadAuditRecorder{})

			page, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Engines[0].RecentEvaluations).To(HaveLen(policyread.DefaultHistoryLimit))
			var retained []string
			for _, evaluation := range page.Engines[0].RecentEvaluations {
				if evaluation.CaseID == "rr-tie" {
					retained = evaluation.MatchedRules
				}
			}
			Expect(retained).To(Equal([]string{"a", "b"}), "the element-wise order is traversal-independent")
		}
	})

	It("UT-AF-2772-AUDIT-002 [AU-2/AU-3]: the handler-boundary emitter records the final state", func() {
		auditor := &policyReadAuditRecorder{}
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, nil, &policyContextAuthorizer{allowed: true}, auditor)

		service.EmitPolicyContextAudit(context.Background(), &auth.UserIdentity{Username: "alice"}, inventory.StateForbidden)
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsolePolicyContextRead))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("forbidden"))
		// #2793: the policy-context read has no cluster dimension, so the
		// audit event must not fabricate a cluster identity (AU-3).
		Expect(auditor.events[0].ClusterID).To(BeEmpty())
		Expect(auditor.events[0].Detail).NotTo(HaveKey("cluster_id"))
	})

	It("UT-AF-2772-AUDIT-001 [AU-2/AU-3]: deferred service audit records the read outcome without policy text", func() {
		auditor := &policyReadAuditRecorder{}
		service := policyContextService(GinkgoT(), []policyread.PolicyConfig{aiConfig("package approval"), spConfig()}, nil, &policyContextAuthorizer{allowed: true}, auditor)

		_, err := service.ListPolicyContext(context.Background(), &auth.UserIdentity{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsolePolicyContextRead))
		Expect(auditor.events[0].UserID).To(Equal("alice"))
		// #2793: the policy-context read has no cluster dimension, so the
		// audit event must not fabricate a cluster identity (AU-3).
		Expect(auditor.events[0].ClusterID).To(BeEmpty())
		Expect(auditor.events[0].Detail).NotTo(HaveKey("cluster_id"))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("success"))
		Expect(auditor.events[0].Detail).NotTo(HaveKey("policy_source"))
	})
})
