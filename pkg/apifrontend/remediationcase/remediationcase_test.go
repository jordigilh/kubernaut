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

package remediationcase_test

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/remediationcase"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// ─── Test doubles ───────────────────────────────────────────────────────────

const testNamespace = "kubernaut-system"

type stubRequestSource struct {
	requests []rrv1alpha1.RemediationRequest
	listErr  error
	getErr   error
	getCalls int
}

func (s *stubRequestSource) ListRequests(_ context.Context, _ string) ([]rrv1alpha1.RemediationRequest, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.requests, nil
}

func (s *stubRequestSource) GetRequest(_ context.Context, _, name string) (*rrv1alpha1.RemediationRequest, error) {
	s.getCalls++
	if s.getErr != nil {
		return nil, s.getErr
	}
	for i := range s.requests {
		if s.requests[i].Name == name {
			return &s.requests[i], nil
		}
	}
	return nil, nil
}

// substitutingRequestSource deliberately misbehaves: GetRequest returns
// its record regardless of the requested name, proving the service's
// exact-identity binding guard (defense in depth, adversarial review
// finding 5).
type substitutingRequestSource struct {
	record *rrv1alpha1.RemediationRequest
}

func (s *substitutingRequestSource) ListRequests(_ context.Context, _ string) ([]rrv1alpha1.RemediationRequest, error) {
	return nil, nil
}

func (s *substitutingRequestSource) GetRequest(_ context.Context, _, _ string) (*rrv1alpha1.RemediationRequest, error) {
	return s.record, nil
}

type stubSessionSource struct {
	sessions []isv1alpha1.InvestigationSession
	ready    bool
	listErr  error
}

func (s *stubSessionSource) ListSessions(_ context.Context, _, _ string) ([]isv1alpha1.InvestigationSession, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.sessions, nil
}

func (s *stubSessionSource) Ready(_ context.Context) bool { return s.ready }

type stubAuditSource struct {
	page    ds.CorrelationAuditPage
	err     error
	queries []ds.CorrelationAuditQuery
}

func (s *stubAuditSource) QueryCorrelationAuditEvents(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
	s.queries = append(s.queries, opts)
	if s.err != nil {
		return ds.CorrelationAuditPage{}, s.err
	}
	return s.page, nil
}

type stubAuthorizer struct {
	allow bool
	err   error
	calls int
}

func (a *stubAuthorizer) Check(_ context.Context, _ string, _ []string, _ string) (bool, error) {
	a.calls++
	return a.allow, a.err
}

type recordingAuditor struct{ events []*audit.Event }

func (r *recordingAuditor) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

// ─── Fixtures ───────────────────────────────────────────────────────────────

func newRR(name string, mutate func(*rrv1alpha1.RemediationRequest)) *rrv1alpha1.RemediationRequest {
	rr := &rrv1alpha1.RemediationRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			UID:       types.UID("rr-uid-" + name),
		},
		Spec: rrv1alpha1.RemediationRequestSpec{
			SignalFingerprint: "a" + string(rune('a'+len(name)%26)) + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd",
			SignalName:        "HighMemoryUsage",
			Severity:          "critical",
			SignalType:        "alert",
			SignalSource:      "prometheus-adapter",
			TargetType:        "kubernetes",
			TargetResource:    rrv1alpha1.ResourceIdentifier{Kind: "Deployment", Name: "web-frontend", Namespace: "default"},
			ClusterID:         "",
			FiringTime:        metav1.Time{Time: time.Now().UTC().Add(-time.Hour)},
			ReceivedTime:      metav1.Time{Time: time.Now().UTC().Add(-59 * time.Minute)},
		},
	}
	rr.Status.OverallPhase = rrv1alpha1.PhaseExecuting
	rr.Status.StartTime = &metav1.Time{Time: time.Now().UTC().Add(-30 * time.Minute)}
	if mutate != nil {
		mutate(rr)
	}
	return rr
}

// newSession builds an InvestigationSession mirroring session/service.go's
// setRROwnerReference output: a NON-controller ownerReference with the RR's
// GVK, name and UID.
func newSession(rr *rrv1alpha1.RemediationRequest, name string, phase isv1alpha1.SessionPhase, withOwnerRef bool) *isv1alpha1.InvestigationSession {
	is := &isv1alpha1.InvestigationSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			UID:       types.UID("is-uid-" + name),
		},
		Spec: isv1alpha1.InvestigationSessionSpec{
			RemediationRequestRef: isv1alpha1.ObjectRef{Name: rr.Name, Namespace: rr.Namespace},
			A2ATaskID:             "task-" + name,
			UserIdentity:          isv1alpha1.SessionUser{Username: "alice", Groups: []string{"sre"}},
			JoinMode:              isv1alpha1.SessionJoinModeStart,
		},
	}
	is.Status.Phase = phase
	is.Status.LeaseHolder = "lease-holder-identity"
	if withOwnerRef {
		is.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "kubernaut.ai/v1alpha1",
			Kind:       "RemediationRequest",
			Name:       rr.Name,
			UID:        rr.UID,
		}}
	}
	return is
}

func newService(requests []rrv1alpha1.RemediationRequest, sessions []isv1alpha1.InvestigationSession, auditSource remediationcase.AuditSource, authorizer *stubAuthorizer) *remediationcase.Service {
	if authorizer == nil {
		authorizer = &stubAuthorizer{allow: true}
	}
	svc, err := remediationcase.NewService(remediationcase.Dependencies{
		Requests:   &stubRequestSource{requests: requests},
		Sessions:   &stubSessionSource{sessions: sessions, ready: true},
		Audit:      auditSource,
		Authorizer: authorizer,
		Auditor:    &recordingAuditor{},
		Logger:     logr.Discard(),
		Namespace:  testNamespace,
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return svc
}

var alice = &auth.UserIdentity{Username: "alice", Groups: []string{"sre"}}

// ─── List service ───────────────────────────────────────────────────────────

var _ = Describe("BR-API-021/BR-CRD-001: Console remediation-case list (Issue #2757)", func() {
	It("UT-AF-2757-LIST-001 [BR-CRD-001]: projects rows with a snake_case success envelope", func() {
		rrA := newRR("rr-alpha", nil)
		rrB := newRR("rr-beta", func(rr *rrv1alpha1.RemediationRequest) { rr.Namespace = "kubernaut-system" })
		svc := newService([]rrv1alpha1.RemediationRequest{*rrA, *rrB}, nil, nil, nil)

		page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(page.State)).To(Equal("success"))
		Expect(page.Source).To(Equal("remediation-request"))
		Expect(page.ObservedAt).NotTo(BeZero())
		Expect(page.Cases).To(HaveLen(2))

		encoded, err := json.Marshal(page)
		Expect(err).NotTo(HaveOccurred())
		body := string(encoded)
		Expect(body).To(ContainSubstring(`"observed_at"`))
		Expect(body).To(ContainSubstring(`"has_more"`))
		Expect(body).To(ContainSubstring(`"signal_name":"HighMemoryUsage"`))
		Expect(body).To(ContainSubstring(`"phase":"Executing"`))
		Expect(body).NotTo(ContainSubstring("observedAt"))
	})

	It("UT-AF-2757-LIST-002 [BR-CRD-001]: filters phase/kind/name server-side", func() {
		rrA := newRR("rr-alpha", nil)
		rrB := newRR("rr-beta", func(rr *rrv1alpha1.RemediationRequest) {
			rr.Status.OverallPhase = rrv1alpha1.PhaseCompleted
			rr.Spec.TargetResource.Kind = "Pod"
		})
		rrC := newRR("rr-gamma", nil)
		svc := newService([]rrv1alpha1.RemediationRequest{*rrA, *rrB, *rrC}, nil, nil, nil)

		byPhase, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Phase: "Completed"})
		Expect(err).NotTo(HaveOccurred())
		Expect(byPhase.Cases).To(HaveLen(1))
		Expect(byPhase.Cases[0].Name).To(Equal("rr-beta"))

		byKind, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Kind: "Pod"})
		Expect(err).NotTo(HaveOccurred())
		Expect(byKind.Cases).To(HaveLen(1))
		Expect(byKind.Cases[0].Name).To(Equal("rr-beta"))

		byName, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Name: "rr-gamma"})
		Expect(err).NotTo(HaveOccurred())
		Expect(byName.Cases).To(HaveLen(1))
		Expect(byName.Cases[0].Name).To(Equal("rr-gamma"))
	})

	It("UT-AF-2757-LIST-003 [BR-CRD-001]: pages correctly across the boundary; the last page carries no cursor", func() {
		var requests []rrv1alpha1.RemediationRequest
		for i := 0; i < 5; i++ {
			requests = append(requests, *newRR(nameFor(i), nil))
		}
		svc := newService(requests, nil, nil, nil)

		first, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Limit: 2})
		Expect(err).NotTo(HaveOccurred())
		Expect(caseNames(first.Cases)).To(Equal([]string{"rr-a-case", "rr-b-case"}), "page one returns the first two rows in namespace/name order")
		Expect(first.Paging.HasMore).To(BeTrue())
		Expect(first.Paging.NextCursor).To(Equal("v1:2"))

		// Chain the served cursor (never a hardcoded one — a repeat of
		// page one's rows must fail these name assertions, #2763
		// re-review finding 5).
		second, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Limit: 2, Cursor: first.Paging.NextCursor})
		Expect(err).NotTo(HaveOccurred())
		Expect(caseNames(second.Cases)).To(Equal([]string{"rr-c-case", "rr-d-case"}), "page two must advance past page one's rows")
		Expect(second.Paging.HasMore).To(BeTrue())
		Expect(second.Paging.NextCursor).To(Equal("v1:4"))

		last, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Limit: 2, Cursor: second.Paging.NextCursor})
		Expect(err).NotTo(HaveOccurred())
		Expect(caseNames(last.Cases)).To(Equal([]string{"rr-e-case"}), "the final page returns only the remaining row")
		Expect(last.Paging.HasMore).To(BeFalse())
		Expect(last.Paging.NextCursor).To(BeEmpty())
	})

	It("UT-AF-2757-LIST-004 [BR-CRD-001]: never emits a fabricated total", func() {
		svc := newService([]rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}, nil, nil, nil)
		page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{})
		Expect(err).NotTo(HaveOccurred())
		encoded, err := json.Marshal(page)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring(`"total"`))
		Expect(page.Paging.Limit).To(Equal(remediationcase.DefaultLimit))
	})

	It("UT-AF-2757-LIST-004b [BR-CRD-001]: has_more is conservative — a full page reports true even at the snapshot end", func() {
		requests := []rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil), *newRR("rr-beta", nil)}
		svc := newService(requests, nil, nil, nil)
		page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Limit: 2})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Cases).To(HaveLen(2))
		Expect(page.Paging.HasMore).To(BeTrue(), "a full page cannot claim there are no further rows across a re-list")
	})

	It("UT-AF-2757-LIST-008 [BR-CRD-001]: page drift stays best-effort — deterministic order, no fabricated totals, stale never emitted", func() {
		// Seeded deliberately UNSORTED: the deterministic namespace/name
		// order is the service's job, so the fixture must not pre-sort it
		// (#2763 re-review finding: unsorted snapshots into the
		// deterministic-order test).
		requests := []rrv1alpha1.RemediationRequest{*newRR("rr-gamma", nil), *newRR("rr-alpha", nil), *newRR("rr-beta", nil)}
		source := &stubRequestSource{requests: requests}
		svc, err := remediationcase.NewService(remediationcase.Dependencies{
			Requests:   source,
			Sessions:   &stubSessionSource{ready: true},
			Authorizer: &stubAuthorizer{allow: true},
			Logger:     logr.Discard(),
			Namespace:  testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())

		first, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Limit: 2})
		Expect(err).NotTo(HaveOccurred())
		Expect([]string{first.Cases[0].Name, first.Cases[1].Name}).To(Equal([]string{"rr-alpha", "rr-beta"}))

		// Retention deletes rr-beta and inserts rr-delta between pages;
		// the re-listed snapshot is again seeded unsorted.
		source.requests = []rrv1alpha1.RemediationRequest{*newRR("rr-delta", nil), *newRR("rr-gamma", nil), *newRR("rr-alpha", nil)}
		second, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Limit: 2, Cursor: first.Paging.NextCursor})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(second.State)).To(Equal("success"), "drift is best-effort, never stale")
		// The deletion shifted the snapshot left by one: the offset-2
		// cursor now lands on rr-gamma and rr-delta is skipped — exactly
		// the documented best-effort drift over a re-listed snapshot.
		Expect(second.Cases).To(HaveLen(1))
		Expect(second.Cases[0].Name).To(Equal("rr-gamma"), "deterministic namespace/name order over the re-listed snapshot")

		encoded, err := json.Marshal(second)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring(`"total"`))
		Expect(string(encoded)).NotTo(ContainSubstring(`"stale"`))
	})

	It("UT-AF-2757-LIST-005a [BR-CRD-001]: first-page empty — zero RRs yield state empty with has_more=false", func() {
		svc := newService(nil, nil, nil, nil)
		page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(page.State)).To(Equal("empty"))
		Expect(page.Cases).To(BeEmpty())
		Expect(page.Paging.HasMore).To(BeFalse())
	})

	It("UT-AF-2757-LIST-005b [BR-CRD-001]: exhausted cursor — final page after the last full page is success with empty rows", func() {
		requests := []rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil), *newRR("rr-beta", nil)}
		svc := newService(requests, nil, nil, nil)
		page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Limit: 2, Cursor: "v1:2"})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(page.State)).To(Equal("success"), "an exhausted cursor is drift, distinct from a first-page empty")
		Expect(page.Cases).To(BeEmpty())
		Expect(page.Paging.HasMore).To(BeFalse())
	})

	It("UT-AF-2757-LIST-006 [BR-CRD-001]: K8s client error fails closed unavailable with no partial rows", func() {
		svc, err := remediationcase.NewService(remediationcase.Dependencies{
			Requests:   &stubRequestSource{listErr: errors.New("apiserver down")},
			Sessions:   &stubSessionSource{ready: true},
			Authorizer: &stubAuthorizer{allow: true},
			Logger:     logr.Discard(),
			Namespace:  testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())
		page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{})
		Expect(err).To(HaveOccurred())
		Expect(string(page.State)).To(Equal("unavailable"))
		Expect(page.Cases).To(BeEmpty())
	})

	It("UT-AF-2757-LIST-007 [BR-CRD-001]: provenance source and observed_at are always present on non-error states", func() {
		svc := newService(nil, nil, nil, nil)
		page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Source).To(Equal("remediation-request"))
		Expect(page.ObservedAt).NotTo(BeZero())
	})
})

func nameFor(i int) string { return "rr-" + string(rune('a'+i)) + "-case" }

func caseNames(cases []remediationcase.CaseSummary) []string {
	names := make([]string, 0, len(cases))
	for _, row := range cases {
		names = append(names, row.Name)
	}
	return names
}

var _ = Describe("BR-API-021: Console remediation-case query validation (SI-10)", func() {
	It("UT-AF-2757-QUERY-001 [SI-10]: an invalid cursor is rejected with no data", func() {
		svc := newService([]rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}, nil, nil, nil)
		for _, cursor := range []string{"not-a-cursor", "v1:+1", "v1:-1", "v1:", "v1:abc", "v1:1.5", "v1:0"} {
			page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Cursor: cursor})
			Expect(err).To(MatchError(remediationcase.ErrInvalidQuery), "cursor %q must be rejected", cursor)
			Expect(page.Cases).To(BeEmpty())
			Expect(string(page.State)).To(Equal("unavailable"))
		}

		By("A well-formed forward cursor past a one-row collection resolves as an exhausted success page")
		// Distinct from a first-page empty: a supplied cursor past the end
		// is paging drift over a re-listed snapshot, so the state is
		// exactly success with no rows and no continuation (#2763
		// round-3 finding 10).
		page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Cursor: "v1:1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(page.State)).To(Equal("success"))
		Expect(page.Cases).To(BeEmpty())
		Expect(page.Paging.HasMore).To(BeFalse())
		Expect(page.Paging.NextCursor).To(BeEmpty())
	})

	It("UT-AF-2757-QUERY-002 [SI-10]: an unknown query value (invalid phase) is rejected server-side", func() {
		svc := newService([]rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}, nil, nil, nil)
		_, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Phase: "Everything"})
		Expect(err).To(MatchError(remediationcase.ErrInvalidQuery))

		By("The kind filter accepts every projectable stored kind (no length cap, #2763 round-3 finding 12)")
		longKind := make([]byte, 300)
		for i := range longKind {
			longKind[i] = 'K'
		}
		Expect(remediationcase.ValidateFilters(remediationcase.Filters{Kind: string(longKind)})).To(Succeed(),
			"the CRD's ResourceIdentifier.Kind has no length limit, so the filter must not reject a storable kind")
	})

	It("UT-AF-2757-QUERY-003 [SI-10]: an out-of-bounds limit is rejected", func() {
		svc := newService(nil, nil, nil, nil)
		_, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{Limit: remediationcase.MaxLimit + 1})
		Expect(err).To(MatchError(remediationcase.ErrInvalidQuery))
	})

	It("UT-AF-2757-QUERY-004 [SI-10]: a malformed rr_id is rejected before authz and any backend call (case + workspace)", func() {
		authorizer := &stubAuthorizer{allow: true}
		requests := &stubRequestSource{requests: []rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}}
		svc, err := remediationcase.NewService(remediationcase.Dependencies{
			Requests:   requests,
			Sessions:   &stubSessionSource{ready: true},
			Authorizer: authorizer,
			Logger:     logr.Discard(),
			Namespace:  testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())
		for _, rrID := range []string{"", "Bad%20ID", "rr/alpha", "rr alpha", ".", ".."} {
			_, caseErr := svc.GetCase(context.Background(), alice, rrID)
			Expect(caseErr).To(MatchError(remediationcase.ErrInvalidRRID), "case read must reject %q", rrID)
			_, wsErr := svc.GetWorkspace(context.Background(), alice, rrID)
			Expect(wsErr).To(MatchError(remediationcase.ErrInvalidRRID), "workspace read must reject %q", rrID)
		}
		Expect(authorizer.calls).To(Equal(0), "malformed references are rejected before authorization")
		Expect(requests.getCalls).To(Equal(0), "malformed references are rejected before any backend call")

		By("Dot-containing valid names stay accepted")
		Expect(remediationcase.ValidateRRID("rr.alpha")).To(Succeed())
		Expect(remediationcase.ValidateRRID(".")).To(MatchError(remediationcase.ErrInvalidRRID))
		Expect(remediationcase.ValidateRRID("..")).To(MatchError(remediationcase.ErrInvalidRRID))
	})
})

// ─── Case service ───────────────────────────────────────────────────────────

var _ = Describe("BR-CRD-001/BR-AUTH-001: Console remediation-case read (Issue #2757)", func() {
	It("UT-AF-2757-CASE-001 [BR-CRD-001]: projects the full typed case — spec alert scope, lifecycle and operator attribution", func() {
		rr := newRR("rr-alpha", func(rr *rrv1alpha1.RemediationRequest) {
			rr.Status.OverallPhase = rrv1alpha1.PhaseCompleted
			rr.Status.CompletedAt = &metav1.Time{Time: time.Now().UTC()}
			rr.Status.Conditions = []metav1.Condition{{Type: "NotificationDelivered", Status: metav1.ConditionTrue, Reason: "DeliverySucceeded", LastTransitionTime: metav1.Time{Time: time.Now().UTC()}}}
			rr.Status.CompletionStatus = &rrv1alpha1.CompletionStatus{Outcome: "Remediated"}
			rr.Status.OperatorAudit = &rrv1alpha1.OperatorAudit{LastModifiedBy: "bob", LastModifiedAt: &metav1.Time{Time: time.Now().UTC()}}
		})
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, nil, nil)

		detail, err := svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("success"))
		Expect(detail.Case.ID).To(Equal("rr-alpha"))
		Expect(detail.Case.Spec.Alert.SignalName).To(Equal("HighMemoryUsage"))
		Expect(detail.Case.Spec.Alert.SignalSource).To(Equal("prometheus-adapter"))
		Expect(detail.Case.Spec.Target.Kind).To(Equal("Deployment"))
		Expect(detail.Case.Lifecycle.OverallPhase).To(Equal("Completed"))
		Expect(detail.Case.Lifecycle.Conditions).To(HaveLen(1))
		Expect(detail.Case.Lifecycle.CompletionStatus.Outcome).To(Equal("Remediated"))
		Expect(detail.Case.Attribution.OperatorAudit).NotTo(BeNil())
		Expect(detail.Case.Attribution.OperatorAudit.LastModifiedBy).To(Equal("bob"))
		Expect(detail.Freshness).NotTo(BeZero())
	})

	It("UT-AF-2757-CASE-002 [BR-CRD-001]: an unknown RR fails closed not_found with no data", func() {
		svc := newService([]rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}, nil, nil, nil)
		detail, err := svc.GetCase(context.Background(), alice, "rr-unknown")
		Expect(err).To(HaveOccurred())
		Expect(string(detail.State)).To(Equal("not_found"))
		Expect(detail.Case.ID).To(BeEmpty())
		Expect(detail.Case.Name).To(BeEmpty(), "an unknown reference must never leak another record")
	})

	It("UT-AF-2757-CASE-003 [BR-CRD-001]: a K8s error fails closed unavailable", func() {
		svc, err := remediationcase.NewService(remediationcase.Dependencies{
			Requests:   &stubRequestSource{getErr: errors.New("apiserver down")},
			Sessions:   &stubSessionSource{ready: true},
			Authorizer: &stubAuthorizer{allow: true},
			Logger:     logr.Discard(),
			Namespace:  testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())
		detail, err := svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).To(HaveOccurred())
		Expect(string(detail.State)).To(Equal("unavailable"))
	})

	It("UT-AF-2757-CASE-004 [BR-CRD-001]: an RR with nothing recorded yields success with not-recorded markers, distinct from not_found", func() {
		rr := newRR("rr-empty", func(rr *rrv1alpha1.RemediationRequest) {
			rr.Status = rrv1alpha1.RemediationRequestStatus{}
		})
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, nil, nil)
		detail, err := svc.GetCase(context.Background(), alice, "rr-empty")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("success"))
		Expect(detail.Case.Attribution.OperatorAudit).To(BeNil())
		Expect(detail.Case.Attribution.NotRecorded).To(ContainElement("operator_audit"))
		Expect(detail.Case.Lifecycle.Conditions).To(BeEmpty())
	})

	It("UT-AF-2757-CASE-005 [BR-CRD-001]: DS enrichment failure degrades to partial; a nil-DS deployment stays success", func() {
		rr := newRR("rr-alpha", nil)

		By("Runtime DS failure")
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, &stubAuditSource{err: errors.New("ds down")}, nil)
		detail, err := svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("partial"))
		Expect(string(detail.Completeness)).To(Equal("partial"))
		Expect(detail.Case.ID).To(Equal("rr-alpha"), "RR-recorded data stays intact")
		Expect(detail.Case.Attribution.AuditRecorded).To(BeNil())

		By("Nil-DS deployment")
		svc = newService([]rrv1alpha1.RemediationRequest{*rr}, nil, nil, nil)
		detail, err = svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("success"), "the primary K8s source fully served the read")
		Expect(string(detail.Completeness)).To(Equal("complete"))
		Expect(detail.Case.Attribution.AuditRecorded).To(BeNil())
		Expect(detail.Case.Attribution.NotRecorded).To(ContainElement("audit_recorded"), "a nil-DS deployment carries an explicit marker for the omitted DS attribution surface")
	})

	It("UT-AF-2757-CASE-006 [BR-CRD-001]: the alert scope is never inferred from the target", func() {
		rr := newRR("rr-target-only", func(rr *rrv1alpha1.RemediationRequest) {
			rr.Spec.SignalName = ""
			rr.Spec.Severity = ""
			rr.Spec.SignalType = ""
		})
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, nil, nil)
		detail, err := svc.GetCase(context.Background(), alice, "rr-target-only")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Case.Spec.Alert.SignalName).To(BeEmpty())
		Expect(detail.Case.Spec.Alert.Severity).To(BeEmpty())
		Expect(detail.Case.Spec.Alert.SignalType).To(BeEmpty())
		Expect(detail.Source).To(Equal("remediation-request"), "provenance stays explicit even for an empty scope")
	})

	It("UT-AF-2757-CASE-007 [BR-CRD-001]: exact-identity binding — the resolved id equals the requested rr_id", func() {
		rr := newRR("rr-alpha", nil)
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, nil, nil)
		detail, err := svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Case.ID).To(Equal("rr-alpha"))

		By("A misbehaving source returning another record for the requested name fails closed not_found (defense in depth)")
		substituting := &substitutingRequestSource{record: newRR("rr-other", nil)}
		svc, err = remediationcase.NewService(remediationcase.Dependencies{
			Requests:   substituting,
			Sessions:   &stubSessionSource{ready: true},
			Authorizer: &stubAuthorizer{allow: true},
			Logger:     logr.Discard(),
			Namespace:  testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())
		detail, err = svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).To(HaveOccurred())
		Expect(string(detail.State)).To(Equal("not_found"))
		Expect(detail.Case.ID).To(BeEmpty(), "a substituted record must never be served")
		Expect(detail.Case.Name).To(BeEmpty())
		Expect(detail.Case.Spec.Alert.SignalName).To(BeEmpty(), "no substituted data may leak")
	})

	It("UT-AF-2757-CASE-009 [BR-CRD-001]: completeness=partial appears only together with state=partial", func() {
		rr := newRR("rr-alpha", nil)
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, nil, nil)
		detail, err := svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("success"))
		Expect(string(detail.Completeness)).To(Equal("complete"))

		svc = newService([]rrv1alpha1.RemediationRequest{*rr}, nil, &stubAuditSource{err: errors.New("ds down")}, nil)
		detail, err = svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("partial"))
		Expect(string(detail.Completeness)).To(Equal("partial"))
	})

	It("UT-AF-2757-CASE-010 [BR-AUDIT-005]: DS enrichment positive path — bounded join, dedupe, truncation and exposure boundary", func() {
		rr := newRR("rr-alpha", func(rr *rrv1alpha1.RemediationRequest) {
			rr.Status.OperatorAudit = &rrv1alpha1.OperatorAudit{LastModifiedBy: "bob"}
		})
		auditSource := &stubAuditSource{page: ds.CorrelationAuditPage{
			Events: []ds.CorrelationAuditEvent{
				{Namespace: "kubernaut-system", Attribution: ds.AuditAttribution{Initiator: "alice", ActingUser: "bob"}},
				{Namespace: "kubernaut-system", Attribution: ds.AuditAttribution{ActingUser: "bob"}},
				{Namespace: "kubernaut-system", Attribution: ds.AuditAttribution{ActingUser: "carol"}},
				// Same correlation name, different namespace: another RR's
				// retained events — never attributed to this case (#2763
				// review finding).
				{Namespace: "other-tenant", Attribution: ds.AuditAttribution{Initiator: "mallory", ActingUser: "eve"}},
				// Empty namespace: provenance unknown, so never
				// attributed either (#2763 CodeRabbit follow-up).
				{Namespace: "", Attribution: ds.AuditAttribution{Initiator: "ghost-initiator", ActingUser: "ghost-actor"}},
			},
			PaginationKnown: true,
		}}
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, auditSource, nil)

		detail, err := svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("success"))
		Expect(detail.Case.Attribution.AuditRecorded).NotTo(BeNil())
		Expect(detail.Case.Attribution.AuditRecorded.Initiator).To(Equal("alice"))
		Expect(detail.Case.Attribution.AuditRecorded.ActingUsers).To(Equal([]string{"bob", "carol"}), "distinct acting users, deduped, ordered, and namespace-bound (mallory/eve and the empty-namespace ghost excluded)")
		Expect(detail.Case.Attribution.AuditRecorded.Truncated).To(BeFalse())
		Expect(detail.Case.Attribution.OperatorAudit.LastModifiedBy).To(Equal("bob"), "operator_audit and audit_recorded coexist")
		Expect(auditSource.queries).To(HaveLen(1))
		Expect(auditSource.queries[0].CorrelationID).To(Equal("rr-alpha"))
		Expect(auditSource.queries[0].Limit).To(Equal(200), "the enrichment is capped at 200 events")

		By("Field-level exposure boundary")
		encoded, err := json.Marshal(detail)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring("originalPayload"))
		Expect(string(encoded)).NotTo(ContainSubstring("providerData"))
		Expect(string(encoded)).NotTo(ContainSubstring("leaseHolder"))
		Expect(string(encoded)).NotTo(ContainSubstring("userIdentity"))
	})

	It("UT-AF-2757-CASE-010b [BR-AUDIT-005]: a DS page reporting HasMore marks truncated and degrades to partial", func() {
		rr := newRR("rr-alpha", nil)
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, &stubAuditSource{page: ds.CorrelationAuditPage{
			Events:          []ds.CorrelationAuditEvent{{Attribution: ds.AuditAttribution{Initiator: "alice"}}},
			HasMore:         true,
			PaginationKnown: true,
		}}, nil)
		detail, err := svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("partial"), "a truncated enrichment is never presented as the complete recorded set")
		Expect(detail.Case.Attribution.AuditRecorded.Truncated).To(BeTrue())
	})

	It("UT-AF-2757-CASE-011 [SI-10]: a malformed rr_id is rejected before authz/backend with a state-only response", func() {
		authorizer := &stubAuthorizer{allow: true}
		auditor := &recordingAuditor{}
		requests := &stubRequestSource{requests: []rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}}
		svc, err := remediationcase.NewService(remediationcase.Dependencies{
			Requests:   requests,
			Sessions:   &stubSessionSource{ready: true},
			Authorizer: authorizer,
			Auditor:    auditor,
			Logger:     logr.Discard(),
			Namespace:  testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())
		detail, err := svc.GetCase(context.Background(), alice, "BAD_ID")
		Expect(err).To(MatchError(remediationcase.ErrInvalidRRID))
		Expect(detail.Case.ID).To(BeEmpty())
		Expect(authorizer.calls).To(Equal(0))
		Expect(requests.getCalls).To(Equal(0))
	})
})

var _ = Describe("BR-AUTH-001/AC-6: Console remediation-case authorization", func() {
	It("UT-AF-2757-AUTH-001 [AC-6]: nil user and service accounts are forbidden before any backend call", func() {
		authorizer := &stubAuthorizer{allow: true}
		requests := &stubRequestSource{requests: []rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}}
		svc, err := remediationcase.NewService(remediationcase.Dependencies{
			Requests:   requests,
			Sessions:   &stubSessionSource{ready: true},
			Authorizer: authorizer,
			Logger:     logr.Discard(),
			Namespace:  testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListCases(context.Background(), nil, remediationcase.Filters{})
		Expect(err).To(HaveOccurred())
		Expect(string(page.State)).To(Equal("forbidden"))
		Expect(page.Cases).To(BeEmpty())

		serviceAccount := &auth.UserIdentity{Username: "system:sa", IsServiceAccount: true}
		detail, err := svc.GetCase(context.Background(), serviceAccount, "rr-alpha")
		Expect(err).To(HaveOccurred())
		Expect(string(detail.State)).To(Equal("forbidden"))
		Expect(detail.Case.ID).To(BeEmpty())
		Expect(authorizer.calls).To(Equal(0))
	})

	It("UT-AF-2757-AUTH-002 [AC-6]: an authorizer error denies by default with no data or counts", func() {
		svc := newService([]rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}, nil, nil, &stubAuthorizer{err: errors.New("sar down")})
		page, err := svc.ListCases(context.Background(), alice, remediationcase.Filters{})
		Expect(err).To(HaveOccurred())
		Expect(string(page.State)).To(Equal("unavailable"))
		Expect(page.Cases).To(BeEmpty())
		Expect(page.Paging.HasMore).To(BeFalse())

		detail, err := svc.GetCase(context.Background(), alice, "rr-alpha")
		Expect(err).To(HaveOccurred())
		Expect(string(detail.State)).To(Equal("unavailable"))
		Expect(detail.Case.ID).To(BeEmpty())
	})
})

// ─── Workspace service ──────────────────────────────────────────────────────

var _ = Describe("BR-CRD-001/AC-6: Console remediation-case workspace relationship (Issue #2757)", func() {
	It("UT-AF-2757-WS-001 [BR-CRD-001]: verifies the real non-controller ownerReference shape", func() {
		rr := newRR("rr-alpha", nil)
		is := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, true)
		Expect(is.OwnerReferences[0].Controller).To(BeNil(), "fixture mirrors setRROwnerReference output (non-controller)")
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, []isv1alpha1.InvestigationSession{*is}, nil, nil)

		detail, err := svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("success"))
		Expect(detail.RRID).To(Equal("rr-alpha"))
		Expect(detail.Verification.Outcome).To(Equal("verified"))
		Expect(detail.Workspace).NotTo(BeNil())
		Expect(detail.Workspace.SessionName).To(Equal("is-rr-alpha"))
		Expect(detail.Workspace.Phase).To(Equal("Active"))
	})

	It("UT-AF-2757-WS-001b [BR-CRD-001]: a no-ownerRef session fails closed unverified with no session data", func() {
		rr := newRR("rr-alpha", nil)
		is := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, false)
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, []isv1alpha1.InvestigationSession{*is}, nil, nil)

		detail, err := svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("success"))
		Expect(detail.Verification.Outcome).To(Equal("unverified"), "ObjectRef carries no UID; name-only cannot prove identity")
		Expect(detail.Workspace).To(BeNil(), "no session data on unverified")

		encoded, err := json.Marshal(detail)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring("session_name"), "no session fields on unverified")
		Expect(string(encoded)).NotTo(ContainSubstring("phase"), "no session fields on unverified")
	})

	It("UT-AF-2757-WS-002 [BR-CRD-001]: no sessions at all is missing with no data", func() {
		rr := newRR("rr-alpha", nil)
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, nil, nil)
		detail, err := svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(detail.State)).To(Equal("success"))
		Expect(detail.RRID).To(Equal("rr-alpha"))
		Expect(detail.Verification.Outcome).To(Equal("missing"))
		Expect(detail.Workspace).To(BeNil())

		encoded, err := json.Marshal(detail)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring("session_name"), "no session fields on missing")
	})

	It("UT-AF-2757-WS-003 [BR-CRD-001]: multiple non-terminal candidates stay unverified with no session data", func() {
		rr := newRR("rr-alpha", nil)
		sessions := []isv1alpha1.InvestigationSession{
			*newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, true),
			*newSession(rr, "is-rr-alpha-takeover", isv1alpha1.SessionPhaseDisconnected, true),
		}
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, sessions, nil, nil)
		detail, err := svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Outcome).To(Equal("unverified"), "ambiguity withholds the affordance")
		Expect(detail.Workspace).To(BeNil())
	})

	It("UT-AF-2757-WS-007 [BR-CRD-001]: a unique non-terminal candidate wins disambiguation, then the predicate decides", func() {
		By("Takeover shape: terminal deterministic session + one non-terminal, both ownerRef-verified")
		rr := newRR("rr-alpha", nil)
		sessions := []isv1alpha1.InvestigationSession{
			*newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseCompleted, true),
			*newSession(rr, "is-rr-alpha-takeover", isv1alpha1.SessionPhaseActive, true),
		}
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, sessions, nil, nil)
		detail, err := svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Outcome).To(Equal("verified"))
		Expect(detail.Workspace).NotTo(BeNil())
		Expect(detail.Workspace.SessionName).To(Equal("is-rr-alpha-takeover"))

		By("All-terminal multiple candidates stay unverified")
		sessions = []isv1alpha1.InvestigationSession{
			*newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseCompleted, true),
			*newSession(rr, "is-rr-alpha-old", isv1alpha1.SessionPhaseFailed, true),
		}
		svc = newService([]rrv1alpha1.RemediationRequest{*rr}, sessions, nil, nil)
		detail, err = svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Outcome).To(Equal("unverified"))
		Expect(detail.Workspace).To(BeNil())

		By("A no-ownerRef disambiguation winner wins nothing")
		sessions = []isv1alpha1.InvestigationSession{
			*newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseCompleted, true),
			*newSession(rr, "is-rr-alpha-takeover", isv1alpha1.SessionPhaseActive, false),
		}
		svc = newService([]rrv1alpha1.RemediationRequest{*rr}, sessions, nil, nil)
		detail, err = svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Outcome).To(Equal("unverified"))
		Expect(detail.Workspace).To(BeNil())
	})

	It("UT-AF-2757-WS-004 [BR-CRD-001, AC-6]: a forged or stale ownerReference never verifies", func() {
		rr := newRR("rr-alpha", nil)

		By("Forged UID")
		forgedUID := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, true)
		forgedUID.OwnerReferences[0].UID = types.UID("forged-uid")
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, []isv1alpha1.InvestigationSession{*forgedUID}, nil, nil)
		detail, err := svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Outcome).To(Equal("unverified"), "a UID mismatch is indistinguishable from a stale reference — fail closed, no data")
		Expect(detail.Workspace).To(BeNil())

		By("Forged GVK")
		forgedGVK := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, true)
		forgedGVK.OwnerReferences[0].Kind = "InvestigationSession"
		svc = newService([]rrv1alpha1.RemediationRequest{*rr}, []isv1alpha1.InvestigationSession{*forgedGVK}, nil, nil)
		detail, err = svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Outcome).To(Equal("unverified"))
		Expect(detail.Workspace).To(BeNil())

		By("Forged name")
		forgedName := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, true)
		forgedName.OwnerReferences[0].Name = "rr-other"
		svc = newService([]rrv1alpha1.RemediationRequest{*rr}, []isv1alpha1.InvestigationSession{*forgedName}, nil, nil)
		detail, err = svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Outcome).To(Equal("unverified"))
		Expect(detail.Workspace).To(BeNil())

		By("A matching ownerRef after a non-matching one still verifies (all refs scanned)")
		twoRefs := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, false)
		twoRefs.OwnerReferences = []metav1.OwnerReference{
			{APIVersion: "kubernaut.ai/v1alpha1", Kind: "RemediationRequest", Name: "rr-other", UID: types.UID("other-uid")},
			{APIVersion: "kubernaut.ai/v1alpha1", Kind: "RemediationRequest", Name: rr.Name, UID: rr.UID},
		}
		svc = newService([]rrv1alpha1.RemediationRequest{*rr}, []isv1alpha1.InvestigationSession{*twoRefs}, nil, nil)
		detail, err = svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Outcome).To(Equal("verified"))
		Expect(detail.Workspace).NotTo(BeNil())
	})

	It("UT-AF-2757-WS-005 [BR-CRD-001, ADR-017]: the response exposes only the documented allowlist", func() {
		rr := newRR("rr-alpha", nil)
		is := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, true)
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, []isv1alpha1.InvestigationSession{*is}, nil, nil)
		detail, err := svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())

		encoded, err := json.Marshal(detail)
		Expect(err).NotTo(HaveOccurred())
		body := string(encoded)
		Expect(body).NotTo(ContainSubstring("userIdentity"))
		Expect(body).NotTo(ContainSubstring("username"))
		Expect(body).NotTo(ContainSubstring("groups"))
		Expect(body).NotTo(ContainSubstring("leaseHolder"))
		Expect(body).NotTo(ContainSubstring("lease_holder"))
		Expect(body).NotTo(ContainSubstring("a2aTaskID"))
		Expect(body).To(ContainSubstring(`"session_name":"is-rr-alpha"`))
	})

	It("UT-AF-2757-WS-005b [BR-CRD-001]: the envelope echoes exactly the requested rr_id", func() {
		rr := newRR("rr-alpha", nil)
		is := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, true)
		svc := newService([]rrv1alpha1.RemediationRequest{*rr}, []isv1alpha1.InvestigationSession{*is}, nil, nil)
		detail, err := svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.RRID).To(Equal("rr-alpha"))

		By("An unknown rr_id fails closed missing with the echo and no data")
		detail, err = svc.GetWorkspace(context.Background(), alice, "rr-unknown")
		Expect(err).To(HaveOccurred())
		Expect(string(detail.State)).To(Equal("not_found"))
		Expect(detail.RRID).To(Equal("rr-unknown"))
		Expect(detail.Workspace).To(BeNil())
	})

	It("UT-AF-2757-WS-006 [BR-CRD-001]: K8s error and cache-not-ready fail closed unavailable", func() {
		By("Session list error")
		svc, err := remediationcase.NewService(remediationcase.Dependencies{
			Requests:   &stubRequestSource{requests: []rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}},
			Sessions:   &stubSessionSource{ready: true, listErr: errors.New("cache reader failed")},
			Authorizer: &stubAuthorizer{allow: true},
			Logger:     logr.Discard(),
			Namespace:  testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())
		detail, err := svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).To(HaveOccurred())
		Expect(string(detail.State)).To(Equal("unavailable"))
		Expect(detail.Workspace).To(BeNil())

		By("Healthy=false with a failed bounded fresh sync")
		svc, err = remediationcase.NewService(remediationcase.Dependencies{
			Requests:   &stubRequestSource{requests: []rrv1alpha1.RemediationRequest{*newRR("rr-alpha", nil)}},
			Sessions:   &stubSessionSource{ready: false},
			Authorizer: &stubAuthorizer{allow: true},
			Logger:     logr.Discard(),
			Namespace:  testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())
		detail, err = svc.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).To(HaveOccurred())
		Expect(string(detail.State)).To(Equal("unavailable"), "the readiness gate is recoverable: a later successful sync re-enables the read")
		Expect(detail.Workspace).To(BeNil())
	})

	It("UT-AF-2757-WS-008 [BR-CRD-001]: state-only workspace envelopes never serialize an empty-outcome verification object", func() {
		// Adversarial review nit 1: the zero-value WorkspaceVerification
		// would serialize as {"outcome":"","method":""}, violating the
		// wire enum. The handler serializes error paths through the
		// generic consoleStateEnvelope, but the typed envelope itself
		// must stay enum-safe if ever marshaled directly.
		rr := newRR("rr-alpha", nil)
		denied := newService([]rrv1alpha1.RemediationRequest{*rr}, nil, nil, &stubAuthorizer{allow: false})

		detail, err := denied.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).To(HaveOccurred())
		Expect(string(detail.State)).To(Equal("forbidden"))
		Expect(detail.Verification).To(BeNil())
		encoded, err := json.Marshal(detail)
		Expect(err).NotTo(HaveOccurred())
		body := string(encoded)
		Expect(body).NotTo(ContainSubstring("verification"), "a state-only envelope carries no verification object")
		Expect(body).NotTo(ContainSubstring(`"outcome":""`), "no empty-outcome verification may reach the wire")

		By("A successful read still always emits a real outcome")
		is := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, false)
		verified := newService([]rrv1alpha1.RemediationRequest{*rr}, []isv1alpha1.InvestigationSession{*is}, nil, nil)
		detail, err = verified.GetWorkspace(context.Background(), alice, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification).NotTo(BeNil())
		Expect(detail.Verification.Outcome).To(Equal("unverified"))
		encoded, err = json.Marshal(detail)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).To(ContainSubstring(`"outcome":"unverified"`))
	})
})

// ─── Cache-index wiring ─────────────────────────────────────────────────────

var _ = Describe("UT-AF-2757-INDEX-001: session cache-index wiring", func() {
	It("lists InvestigationSessions via FieldIndexRRName on a fake client with WithIndex", func() {
		scheme := runtime.NewScheme()
		Expect(isv1alpha1.AddToScheme(scheme)).To(Succeed())
		rr := newRR("rr-alpha", nil)
		wanted := newSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive, true)
		otherRR := newRR("rr-beta", nil)
		unrelated := newSession(otherRR, "is-rr-beta", isv1alpha1.SessionPhaseActive, true)

		fakeClient := crfake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wanted, unrelated).
			WithIndex(&isv1alpha1.InvestigationSession{}, session.FieldIndexRRName, func(object client.Object) []string {
				return []string{object.(*isv1alpha1.InvestigationSession).Spec.RemediationRequestRef.Name}
			}).
			Build()

		source, err := remediationcase.NewManagerSessionSource(fakeClient, func() bool { return true }, func(context.Context) bool { return true }, 0, nil)
		Expect(err).NotTo(HaveOccurred())
		sessions, err := source.ListSessions(context.Background(), testNamespace, "rr-alpha")
		Expect(err).NotTo(HaveOccurred())
		Expect(sessions).To(HaveLen(1))
		Expect(sessions[0].Name).To(Equal("is-rr-alpha"))
	})

	It("Ready recovers through the bounded fresh sync and flips the shared readiness flag (#2763 re-review Major)", func() {
		scheme := runtime.NewScheme()
		Expect(isv1alpha1.AddToScheme(scheme)).To(Succeed())
		fakeClient := crfake.NewClientBuilder().WithScheme(scheme).Build()
		syncCalls := 0
		flagSet := false
		source, err := remediationcase.NewManagerSessionSource(fakeClient,
			func() bool { return flagSet },
			func(context.Context) bool { syncCalls++; return true }, 0,
			func() { flagSet = true })
		Expect(err).NotTo(HaveOccurred())

		By("A late successful bounded fallback sync flips the flag")
		Expect(source.Ready(context.Background())).To(BeTrue())
		Expect(syncCalls).To(Equal(1))
		Expect(flagSet).To(BeTrue(), "a successful fallback sync must set the shared readiness flag so /readyz re-admits the pod")

		By("Once the flag is set, Ready short-circuits without another sync")
		Expect(source.Ready(context.Background())).To(BeTrue())
		Expect(syncCalls).To(Equal(1), "the healthy flag is consulted before any fresh sync")
	})

	It("Ready stays unavailable and leaves the flag untouched when the fresh sync fails", func() {
		scheme := runtime.NewScheme()
		Expect(isv1alpha1.AddToScheme(scheme)).To(Succeed())
		fakeClient := crfake.NewClientBuilder().WithScheme(scheme).Build()
		flagSet := false
		source, err := remediationcase.NewManagerSessionSource(fakeClient,
			func() bool { return false },
			func(context.Context) bool { return false }, 0,
			func() { flagSet = true })
		Expect(err).NotTo(HaveOccurred())
		Expect(source.Ready(context.Background())).To(BeFalse())
		Expect(flagSet).To(BeFalse(), "a failed fallback sync must not flip the readiness flag")
	})
})
