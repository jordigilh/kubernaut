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

package executionread_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// ─── #2833 history test doubles ──────────────────────────────────────────────

// stubExecutionHistorySource is the DS reconstruction seam double. pages
// models a paged DS backend: each element is one page; a page's cursor is
// returned as next_cursor and the next element is served for it. An empty
// next cursor on a page ends the listing.
// dsCursorFixture mirrors the DS executionHistoryCursor wire shape
// (pkg/datastorage/server executionHistoryCursor json tags — z is omitted
// exactly like the encoder's omitempty; s/u carry the C5-L6 window bounds).
// Typed, not map[string]any: the anti-pattern checklist forbids any.
type dsCursorFixture struct {
	T  string `json:"t"`
	CL string `json:"cl"`
	N  string `json:"n"`
	E  string `json:"e"`
	C  string `json:"c"`
	S  string `json:"s"`
	U  string `json:"u"`
}

type stubExecutionHistorySource struct {
	pages   []ds.ExecutionHistoryPage
	err     error
	queries []ds.ExecutionHistoryQuery
}

func (s *stubExecutionHistorySource) ListExecutionHistory(_ context.Context, opts ds.ExecutionHistoryQuery) (ds.ExecutionHistoryPage, error) {
	s.queries = append(s.queries, opts)
	if s.err != nil {
		return ds.ExecutionHistoryPage{}, s.err
	}
	// Page i is served when the supplied cursor is the cursor page i-1
	// issued ("" for the first page).
	expected := ""
	for i := range s.pages {
		if opts.Cursor == expected {
			return s.pages[i], nil
		}
		if s.pages[i].NextCursor == "" {
			break
		}
		expected = s.pages[i].NextCursor
	}
	return ds.ExecutionHistoryPage{Rows: []ds.ExecutionHistoryRow{}}, nil
}

// endlessCursorHistorySource never resolves: every page carries a fresh
// next cursor, modeling a backend that pushes the scan past its budget.
type endlessCursorHistorySource struct{ calls int }

func (s *endlessCursorHistorySource) ListExecutionHistory(_ context.Context, opts ds.ExecutionHistoryQuery) (ds.ExecutionHistoryPage, error) {
	s.calls++
	return ds.ExecutionHistoryPage{
		Rows:       []ds.ExecutionHistoryRow{},
		NextCursor: opts.Cursor + "x",
		Window:     ds.ExecutionHistoryWindow{Tier1Window: "24h", Tier2Window: "2160h", EffectiveWindow: "2160h", Applied: true},
	}, nil
}

// historyRowFixture builds one complete DS reconstruction row.
func historyRowFixture(name string) ds.ExecutionHistoryRow {
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	wasExecutionFailure := true
	hashMatch := true
	alertResolved := false
	activeCount := int32(0)
	healthScore := 0.9
	alertScore := 0.0
	return ds.ExecutionHistoryRow{
		Source:          "audit-reconstruction",
		ObservedAt:      now,
		CorrelationID:   "rr-" + name,
		ExecutionName:   name,
		Namespace:       testNamespace,
		ClusterID:       "cluster-a",
		WorkflowID:      "e68cd334-be72-507b-bb81-4ac21dd7bc01",
		WorkflowVersion: "1.0.7",
		WorkflowName:    "restart-unhealthy-pods",
		TargetResource:  "default/apps/v1/Deployment/web",
		LatestPhase:     "Completed",
		PhaseHistory: []ds.ExecutionHistoryPhaseStep{{
			Phase: "Pending", Timestamp: now,
		}, {
			Phase: "Completed", PreviousPhase: "Running", Timestamp: now.Add(5 * time.Minute),
		}},
		CreatedAt:   &now,
		StartedAt:   ptrTime(now.Add(time.Minute)),
		CompletedAt: ptrTime(now.Add(5 * time.Minute)),
		Duration:    "4m0s",
		Failure: &ds.ExecutionHistoryFailureRecord{
			Reason:              "TaskFailed",
			FailedTask:          "restart",
			FailedStep:          "patch",
			WasExecutionFailure: &wasExecutionFailure,
		},
		Verification: &ds.ExecutionHistoryVerification{
			EaPhase:               "Completed",
			AssessmentReason:      "Full",
			AssessmentCompletedAt: ptrTime(now.Add(10 * time.Minute)),
			ComponentAssessments: []ds.ExecutionHistoryComponentPair{
				{Component: "health", Assessed: ptrBool(true), Score: &healthScore},
				{Component: "alert", Assessed: ptrBool(true), Score: &alertScore},
			},
			Hash: &ds.ExecutionHistoryHashEvidence{
				PreRemediationSpecHash:  "sha256:pre",
				PostRemediationSpecHash: "sha256:post",
				HashMatch:               &hashMatch,
			},
			RRApplication: &ds.ExecutionHistoryRRApplication{OverallPhase: "Completed", CrdOutcome: "Remediated"},
			Signal:        &ds.ExecutionHistorySignalEvidence{Name: "HighCPU", AlertResolved: &alertResolved, ActiveCount: &activeCount},
		},
		MissingFields: []ds.ExecutionHistoryMissingDimension{
			{Dimension: "current_spec_hash", Reason: "requires live assessment"},
			{Dimension: "signal_target", Reason: "no audit event carries it"},
		},
		Completeness: "partial",
	}
}

func ptrTime(value time.Time) *time.Time { return &value }

func ptrBool(value bool) *bool { return &value }

// errorsJoinInvalidHistoryQuery models the ds layer's F2 sentinel wrap (the
// exact error chain OgenClient.ListExecutionHistory returns for a DS 400).
func errorsJoinInvalidHistoryQuery() error {
	return fmt.Errorf("%w: ds 400", ds.ErrInvalidExecutionHistoryQuery)
}

func historyWindowFixture() ds.ExecutionHistoryWindow {
	return ds.ExecutionHistoryWindow{
		Tier1Window:     "24h",
		Tier2Window:     "2160h",
		EffectiveWindow: "2160h",
		Applied:         true,
		EventsTruncated: false,
		Since:           ptrTime(time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)),
		Until:           ptrTime(time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)),
	}
}

func newHistoryService(history executionread.ExecutionHistorySource, effectiveness executionread.EffectivenessSource, authorizer executionread.Authorizer, auditor audit.Emitter) (*executionread.Service, error) {
	return executionread.NewService(executionread.Dependencies{
		ExecutionHistory: history,
		Effectiveness:    effectiveness,
		Authorizer:       authorizer,
		Auditor:          auditor,
		Logger:           logr.Discard(),
		Namespace:        testNamespace,
	})
}

func historyUser() *auth.UserIdentity { return &auth.UserIdentity{Username: "alice"} }

// ─── UT-AF-2833: Console execution-history reconstruction service ───────────

var _ = Describe("BR-API-021/BR-AUDIT-005: Console audit-reconstructed execution history (Issue #2833 Milestone C)", func() {
	var authorizer *stubAuthorizer
	var auditor *recordingAuditor

	BeforeEach(func() {
		authorizer = &stubAuthorizer{allow: true}
		auditor = &recordingAuditor{}
	})

	Describe("ListExecutionHistory", func() {
		It("UT-AF-2833-001 [BR-AUDIT-005, CC7.2]: serves reconstructed rows with reconstruction provenance and the echoed effective window", func() {
			row := historyRowFixture("we-hist")
			page := ds.ExecutionHistoryPage{Rows: []ds.ExecutionHistoryRow{row}, Window: historyWindowFixture(), NextCursor: "Y3Vyc29y"}
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{page}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			result, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(inventory.StateSuccess))
			Expect(result.Source).To(Equal("workflow-execution-history"), "the history envelope must never carry the live source const")
			Expect(result.ObservedAt).To(Equal(row.ObservedAt), "observed_at is the time of reconstruction, not the serve time")
			Expect(result.Completeness).To(Equal(inventory.CompletenessPartial), "a row with missing recordable dimensions degrades the page")
			Expect(result.Executions).To(HaveLen(1))
			Expect(result.Executions[0].ID).To(Equal("we-hist"))
			Expect(result.Executions[0].CorrelationID).To(Equal("rr-we-hist"))
			Expect(result.Executions[0].MissingFields).To(ContainElement("current_spec_hash: requires live assessment"))
			Expect(result.Executions[0].MissingFields).To(ContainElement("signal_target: no audit event carries it"))
			Expect(result.Executions[0].MissingFields).To(ContainElement("workflow.action_type: no audit event carries it"), "the reused workflow-ref vocabulary must not fabricate an action type")
			By("Window echo (AU-11)")
			Expect(result.Window.Applied).To(BeTrue())
			Expect(result.Window.EffectiveWindow).To(Equal("2160h"))
			Expect(result.Window.EventsTruncated).To(BeFalse(), "the DS retrieval-cap signal is propagated verbatim")
			Expect(result.Window.Since).NotTo(BeNil())
			By("Paging echo")
			Expect(result.Paging.Limit).To(Equal(50), "the DS default page size is echoed, not the requested omission")
			Expect(result.Paging.NextCursor).To(Equal("Y3Vyc29y"))
			Expect(result.Paging.HasMore).To(BeTrue())
		})

		It("UT-AF-2833-002 [BR-AUDIT-005]: correlation mode forwards the join key and reports a confirmed-empty first page", func() {
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{},
				Window: ds.ExecutionHistoryWindow{Tier1Window: "24h", Tier2Window: "2160h", EffectiveWindow: "2160h", Applied: false},
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			result, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{CorrelationID: "rr-alpha"})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(inventory.StateEmpty), "a correlation-scoped empty first page is a confirmed empty reconstruction")
			Expect(result.Window.Applied).To(BeFalse(), "no window is applied in correlation mode")
			Expect(source.queries[0].CorrelationID).To(Equal("rr-alpha"))
		})

		It("UT-AF-2833-003 [AC-6, ASVS V4.1]: the list route authorizes the distinct history capability, never the live one", func() {
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{}}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			_, err = service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).NotTo(HaveOccurred())
			Expect(authorizer.lastCaps).To(ConsistOf("kubernaut_list_workflow_execution_history"))
			Expect(authorizer.lastCaps).NotTo(ContainElement("kubernaut_list_workflow_executions"), "a live capability must never be consulted on the history route")
		})

		It("UT-AF-2833-004 [AC-6]: a denied caller is forbidden before any backend access (no existence oracle via DS)", func() {
			source := &stubExecutionHistorySource{}
			denying := &stubAuthorizer{allow: false}
			service, err := newHistoryService(source, nil, denying, auditor)
			Expect(err).NotTo(HaveOccurred())

			result, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).To(HaveOccurred())
			Expect(executionread.StateOf(err)).To(Equal(inventory.StateForbidden))
			Expect(result.State).To(Equal(inventory.StateForbidden))
			Expect(source.queries).To(BeEmpty(), "authorization must run before the DS reconstruction query")
		})

		It("UT-AF-2833-005 [BR-AUDIT-005]: a nil-DS deployment fails every history read closed unavailable, never a local fallback", func() {
			service, err := newHistoryService(nil, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			result, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).To(HaveOccurred())
			Expect(result.State).To(Equal(inventory.StateUnavailable))
		})

		It("UT-AF-2833-006 [BR-AUDIT-005]: a DS runtime failure fails closed unavailable", func() {
			source := &stubExecutionHistorySource{err: errors.New("ds down")}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			result, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).To(HaveOccurred())
			Expect(result.State).To(Equal(inventory.StateUnavailable))
		})

		It("UT-AF-2833-025 [SI-10, CR-F2]: a DS caller-input rejection maps to ErrInvalidHistoryQuery (handler 400); a runtime failure stays unavailable", func() {
			By("A DS 400 caller-input rejection (bad cursor syntax behind a validation drift)")
			rejected := &stubExecutionHistorySource{
				err: errorsJoinInvalidHistoryQuery(),
			}
			service, err := newHistoryService(rejected, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			result, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{Cursor: "ds-would-reject"})
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, executionread.ErrInvalidHistoryQuery)).To(BeTrue(),
				"the handler maps this sentinel to RFC 7807 400")
			Expect(result.State).To(Equal(inventory.StateUnavailable))

			By("A transport/server failure keeps the unavailable classification (regression guard)")
			runtime := &stubExecutionHistorySource{err: errors.New("connection refused")}
			service, err = newHistoryService(runtime, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			_, err = service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, executionread.ErrInvalidHistoryQuery)).To(BeFalse())
		})

		It("UT-AF-2833-007 [BR-AUDIT-005]: an unidentifiable row (no reconstructable execution name) degrades the page to partial instead of shrinking it", func() {
			nameless := historyRowFixture("we-hist")
			nameless.ExecutionName = ""
			// N5 (C7): the named row is a COMPLETE control — no recordable
			// gaps — so the page-level completeness flip is attributable to
			// the skipped row alone.
			identified := historyRowFixture("we-named")
			identified.Completeness = "complete"
			identified.MissingFields = []ds.ExecutionHistoryMissingDimension{
				{Dimension: "current_spec_hash", Reason: "requires live assessment"},
				{Dimension: "signal_target", Reason: "no audit event carries it"},
			}
			byItself := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{identified},
				Window: historyWindowFixture(),
			}}}
			service, err := newHistoryService(byItself, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			complete, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).NotTo(HaveOccurred())
			Expect(complete.Executions).To(HaveLen(1))
			Expect(complete.Completeness).To(Equal(inventory.CompletenessComplete),
				"control: the complete named row alone yields a complete page")

			withSkipped := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{nameless, identified},
				Window: historyWindowFixture(),
			}}}
			service, err = newHistoryService(withSkipped, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			result, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Executions).To(HaveLen(1))
			Expect(result.Executions[0].ID).To(Equal("we-named"))
			Expect(result.Completeness).To(Equal(inventory.CompletenessPartial),
				"the skipped unidentifiable row alone degrades the page to partial")
		})

		DescribeTable("UT-AF-2833-008 [SI-10]: malformed filters are rejected before any backend call",
			func(filters executionread.HistoryFilters, expectedErr error) {
				service, err := newHistoryService(&stubExecutionHistorySource{}, nil, authorizer, auditor)
				Expect(err).NotTo(HaveOccurred())
				result, err := service.ListExecutionHistory(context.Background(), historyUser(), filters)
				Expect(err).To(MatchError(expectedErr))
				Expect(result.State).To(Equal(inventory.StateUnavailable))
			},
			Entry("uppercase correlation id", executionread.HistoryFilters{CorrelationID: "RR-Upper"}, executionread.ErrInvalidHistoryQuery),
			Entry("over-long correlation id", executionread.HistoryFilters{CorrelationID: "rr-" + strings.Repeat("a", 300)}, executionread.ErrInvalidHistoryQuery),
			Entry("tier1 not below effective tier2", executionread.HistoryFilters{Tier1Window: 3000 * time.Hour}, executionread.ErrInvalidHistoryQuery),
			Entry("negative window", executionread.HistoryFilters{Tier2Window: -time.Hour}, executionread.ErrInvalidHistoryQuery),
			Entry("over-max limit", executionread.HistoryFilters{Limit: 201}, executionread.ErrInvalidHistoryQuery),
			Entry("negative limit", executionread.HistoryFilters{Limit: -1}, executionread.ErrInvalidHistoryQuery),
			Entry("invalid cursor charset", executionread.HistoryFilters{Cursor: "!!not-base64!!"}, executionread.ErrInvalidHistoryQuery),
			Entry("invalid cluster id charset", executionread.HistoryFilters{ClusterID: "Cluster!A"}, executionread.ErrInvalidHistoryQuery),
		)

		It("UT-AF-2833-009 [AU-11]: the DS events_truncated retrieval-cap signal is propagated verbatim in the window echo", func() {
			// a truncated audit-event query: the page was built from the
			// newest retained events and must not be read as the complete
			// in-window population (#2833 review round 1).
			window := historyWindowFixture()
			window.EventsTruncated = true
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-hist")},
				Window: window,
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			result, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Window.EventsTruncated).To(BeTrue(), "the retrieval-cap signal rides the echoed window block")
			Expect(result.State).To(Equal(inventory.StateSuccess))
		})

		It("UT-AF-2833-010 [AU-2/AU-3]: the list read emits the distinct history audit event, cluster-qualified for a clusterId-filtered read", func() {
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-hist")},
				Window: historyWindowFixture(),
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			_, err = service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{ClusterID: "cluster-a"})
			Expect(err).NotTo(HaveOccurred())
			Expect(auditor.events).To(HaveLen(1))
			Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleExecutionHistoryListRead))
			Expect(auditor.events[0].Detail["cluster_id"]).To(Equal("cluster-a"))
			Expect(auditor.events[0].Detail["filter_fingerprint"]).NotTo(BeEmpty())
		})

		It("UT-AF-2833-023 [AU-2, CR-F1]: a rejected read's audit event omits the invalid cluster_id — the event stays admissible", func() {
			oversize := "cluster-" + strings.Repeat("a", 300)
			service, err := newHistoryService(&stubExecutionHistorySource{}, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			_, err = service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{ClusterID: oversize})
			Expect(err).To(MatchError(executionread.ErrInvalidHistoryQuery))

			Expect(auditor.events).To(HaveLen(1), "AU-2: the rejected read is still audited")
			event := auditor.events[0]
			Expect(event.Type).To(Equal(audit.EventConsoleExecutionHistoryListRead))
			Expect(event.Detail).NotTo(HaveKey("cluster_id"),
				"the deferred audit must omit the unvalidated cluster identity (the typed payload would reject the event)")
			Expect(event.Detail["filter_fingerprint"]).NotTo(BeEmpty(), "the filter fingerprint survives")
			Expect(event.Detail["result_state"]).To(Equal("unavailable"))

			By("The same guard on the handler-audit boundary: EmitHistoryReadAudit drops an invalid cluster_id")
			service.EmitHistoryReadAudit(context.Background(), historyUser(), audit.EventConsoleExecutionHistoryListRead, executionread.HistoryFilters{ClusterID: oversize}, "", inventory.StateUnavailable)
			Expect(auditor.events).To(HaveLen(2))
			Expect(auditor.events[1].Detail).NotTo(HaveKey("cluster_id"))
			Expect(auditor.events[1].Detail["result_state"]).To(Equal("unavailable"))

			By("A valid cluster identity still audits cluster-qualified on both paths (regression guard)")
			_, err = service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{ClusterID: "cluster-a"})
			Expect(err).NotTo(HaveOccurred())
			Expect(auditor.events[2].Detail["cluster_id"]).To(Equal("cluster-a"))
			service.EmitHistoryReadAudit(context.Background(), historyUser(), audit.EventConsoleExecutionHistoryListRead, executionread.HistoryFilters{ClusterID: "cluster-b"}, "", inventory.StateSuccess)
			Expect(auditor.events[3].Detail["cluster_id"]).To(Equal("cluster-b"))
		})
	})

	Describe("GetExecutionHistory", func() {
		It("UT-AF-2833-011 [BR-AUDIT-005, CC7.2]: resolves the exact id via the keyed DS query and serves detail plus the verification dimensions on one reconstruction row", func() {
			match := historyRowFixture("we-hist")
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:       []ds.ExecutionHistoryRow{historyRowFixture("we-other"), match},
				Window:     historyWindowFixture(),
				NextCursor: "Y3Vyc29y",
			}, {
				Rows:   []ds.ExecutionHistoryRow{},
				Window: historyWindowFixture(),
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.Source).To(Equal("workflow-execution-history"))
			Expect(detail.ObservedAt).To(Equal(match.ObservedAt))
			Expect(detail.ExecutionID).To(Equal("we-hist"))
			Expect(detail.Execution.ID).To(Equal("we-hist"))
			Expect(detail.Execution.Verification).NotTo(BeNil())
			Expect(detail.Execution.Verification.Lifecycle.Phase).To(Equal("Completed"))
			Expect(detail.Execution.Verification.Application.Outcome).To(Equal("Remediated"), "crd_outcome is carried verbatim onto the outcome dimension")
			Expect(detail.Execution.Verification.Assessment.Components.Health).To(Equal(&executionread.ComponentScoreRead{Assessed: true, Score: match.Verification.ComponentAssessments[0].Score}))
			Expect(detail.Execution.Verification.Signal.Name).To(Equal("HighCPU"))
			Expect(detail.Execution.Failure.WasExecutionFailure).NotTo(BeNil())
			Expect(detail.State).To(Equal(inventory.StatePartial), "a row with recordable missing dimensions degrades the exact read")
			Expect(detail.Execution.Error).To(BeNil())
		})

		It("UT-AF-2842-005 [BR-AUDIT-005, CC7.2]: the exact read resolves via ONE keyed DS query — executionId on the wire, no windowed scan", func() {
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-hist")},
				Window: historyWindowFixture(),
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.ExecutionID).To(Equal("we-hist"))
			Expect(source.queries).To(HaveLen(1), "the keyed query resolves the id in one DS call — no bounded page scan")
			Expect(source.queries[0].ExecutionID).To(Equal("we-hist"))
			Expect(source.queries[0].Limit).To(Equal(ds.ExecutionHistoryMaxLimit))
		})

		It("UT-AF-2842-006 [BR-AUDIT-005, AC-4]: the qualified row address composes into the keyed DS query", func() {
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-hist")},
				Window: historyWindowFixture(),
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			_, err = service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{
				CorrelationID: "rr-we-hist",
				ClusterID:     "cluster-a",
				Namespace:     testNamespace,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(source.queries).To(HaveLen(1))
			Expect(source.queries[0].ExecutionID).To(Equal("we-hist"))
			Expect(source.queries[0].CorrelationID).To(Equal("rr-we-hist"))
			Expect(source.queries[0].ClusterID).To(Equal("cluster-a"))
		})

		It("UT-AF-2833-012 [AC-6, ASVS V4.1]: the exact read authorizes the distinct history get capability", func() {
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{historyRowFixture("we-hist")}, Window: historyWindowFixture()}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			_, err = service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(authorizer.lastCaps).To(ConsistOf("kubernaut_get_workflow_execution_history"))
			Expect(authorizer.lastCaps).NotTo(ContainElement("kubernaut_get_workflow_execution"))
		})

		It("UT-AF-2833-013 [BR-AUDIT-005]: an id absent from the effective reconstruction window fails closed not_found, never a substitution", func() {
			other := historyRowFixture("we-other")
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{other},
				Window: historyWindowFixture(),
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-gone", executionread.HistoryDetailScope{})
			Expect(err).To(HaveOccurred())
			Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
			Expect(detail.State).To(Equal(inventory.StateNotFound))
		})

		It("UT-AF-2833-014 [SI-10]: a malformed id is rejected before any DS call", func() {
			source := &stubExecutionHistorySource{}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			_, err = service.GetExecutionHistory(context.Background(), historyUser(), "../escape", executionread.HistoryDetailScope{})
			Expect(err).To(MatchError(executionread.ErrInvalidExecutionID))
			Expect(source.queries).To(BeEmpty())
		})

		It("UT-AF-2833-015 [BR-AUDIT-005]: an exhausted scan budget fails closed unavailable, never a fabricated not_found", func() {
			source := &endlessCursorHistorySource{}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).To(HaveOccurred())
			Expect(detail.State).To(Equal(inventory.StateUnavailable))
			Expect(source.calls).To(Equal(25), "the bounded scan stops at the page budget")
		})

		It("UT-AF-2833-016 [BR-AUDIT-005]: a contradictory-chain row is carried verbatim and degrades the read to partial, never back-filled", func() {
			row := historyRowFixture("we-hist")
			row.ErrorCode = "contradictory-events"
			row.ErrorDetail = "workflow.completed and workflow.failed both recorded"
			row.WorkflowID = ""
			row.WorkflowName = ""
			row.WorkflowVersion = ""
			row.TargetResource = ""
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{row}, Window: historyWindowFixture()}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.State).To(Equal(inventory.StatePartial))
			Expect(detail.Execution.Error.Code).To(Equal("contradictory-events"))
			Expect(detail.Execution.Workflow).To(BeNil(), "the withheld dimensions are never back-filled")
			Expect(detail.Execution.Target).To(BeNil())
		})

		It("UT-AF-2842-007 [BR-AUDIT-005, #2842]: a row-qualified score attaches verbatim — no marker, no DS score call; withheld/absent scores keep their per-case markers", func() {
			By("A DS row carrying verification.effectiveness attaches the score; the wired per-correlation source is never consulted")
			score := 0.815
			computedAt := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
			row := historyRowFixture("we-hist")
			row.Verification.Effectiveness = &ds.ExecutionHistoryEffectiveness{
				Score:            &score,
				AssessmentStatus: "Full",
				ComputedAt:       computedAt,
			}
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{row}, Window: historyWindowFixture()}}}
			effectiveness := &stubEffectivenessSource{report: &ds.CorrelationEffectiveness{AssessmentStatus: "Full"}}
			service, err := newHistoryService(source, effectiveness, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(effectiveness.calls).To(BeEmpty(), "the per-correlation score route is never queried on a reconstruction — the row-qualified score rides the DS row")
			Expect(detail.Execution.Verification).NotTo(BeNil())
			Expect(detail.Execution.Verification.Effectiveness).NotTo(BeNil())
			Expect(detail.Execution.Verification.Effectiveness.Score).To(Equal(&score))
			Expect(detail.Execution.Verification.Effectiveness.AssessmentStatus).To(Equal("Full"))
			Expect(detail.Execution.Verification.Effectiveness.ComputedAt).To(Equal(&computedAt))
			Expect(detail.MissingFields).NotTo(ContainElement(ContainSubstring("effectiveness:")),
				"an attached score never coexists with an effectiveness marker")

			By("The list projection attaches the row-qualified score too")
			list, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).NotTo(HaveOccurred())
			Expect(list.Executions).To(HaveLen(1))
			Expect(list.Executions[0].Verification.Effectiveness).NotTo(BeNil())
			Expect(list.Executions[0].Verification.Effectiveness.Score).To(Equal(&score))
			Expect(list.Executions[0].MissingFields).NotTo(ContainElement(ContainSubstring("effectiveness:")))

			By("A row without the score and without a DS marker gets the AF defense-in-depth fallback marker")
			bare := historyRowFixture("we-bare")
			bareSource := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{bare}, Window: historyWindowFixture()}}}
			bareService, err := newHistoryService(bareSource, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			bareDetail, err := bareService.GetExecutionHistory(context.Background(), historyUser(), "we-bare", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(bareDetail.Execution.Verification.Effectiveness).To(BeNil())
			Expect(bareDetail.MissingFields).To(ContainElement("effectiveness: no cluster-qualified effectiveness score was reconstructed from the audit events present"))

			By("A DS-side absence marker carries verbatim — never double-marked by the AF fallback")
			marked := historyRowFixture("we-marked")
			marked.MissingFields = append(marked.MissingFields, ds.ExecutionHistoryMissingDimension{
				Dimension: "effectiveness",
				Reason:    "the effectiveness score is withheld: part of the component evidence derives from a legacy event without recorded cluster/namespace provenance — another cluster's same-name execution cannot be excluded",
			})
			markedSource := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{marked}, Window: historyWindowFixture()}}}
			markedService, err := newHistoryService(markedSource, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			markedDetail, err := markedService.GetExecutionHistory(context.Background(), historyUser(), "we-marked", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			effectivenessMarkers := 0
			for _, mf := range markedDetail.Execution.MissingFields {
				if strings.HasPrefix(mf, "effectiveness:") {
					effectivenessMarkers++
					Expect(mf).To(ContainSubstring("withheld"), "the DS per-case reason carries verbatim")
				}
			}
			for _, mf := range markedDetail.MissingFields {
				if strings.HasPrefix(mf, "effectiveness:") {
					effectivenessMarkers++
				}
			}
			Expect(effectivenessMarkers).To(Equal(2), "exactly one row marker and one detail marker — the DS reason, never the AF fallback")
		})

		It("UT-AF-2833-018 [BR-AUDIT-005, #2842]: no per-correlation effectiveness call happens, so no DS score failure can degrade the exact read", func() {
			row := historyRowFixture("we-hist")
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{row}, Window: historyWindowFixture()}}}
			// A FAILING per-correlation source is wired: the row-qualified
			// score rides the reconstruction row, so this seam is never
			// called and its failure cannot leak into the reconstruction.
			effectiveness := &stubEffectivenessSource{err: errors.New("ds down")}
			service, err := newHistoryService(source, effectiveness, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(effectiveness.calls).To(BeEmpty(), "no per-correlation score call is made on the history lane")
			Expect(detail.Execution.Verification.Effectiveness).To(BeNil())
			Expect(detail.MissingFields).To(ContainElement("effectiveness: no cluster-qualified effectiveness score was reconstructed from the audit events present"))
			Expect(detail.Completeness).To(Equal(inventory.CompletenessPartial), "partial from the row's own recordable missing dimensions — not from a score-seam failure")
			Expect(detail.State).To(Equal(inventory.StatePartial))
		})

		It("UT-AF-2833-026 [BR-AUDIT-005, CR-F5]: component results are created only from component-event presence; a recorded assessed:false retains its value", func() {
			By("EaPhase + AssessmentReason alone (no component events) project NO assessment components")
			lifecycleOnly := historyRowFixture("we-hist")
			lifecycleOnly.Verification.ComponentAssessments = nil
			lifecycleOnly.Verification.Hash = nil
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{lifecycleOnly}, Window: historyWindowFixture()}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.Execution.Verification.Lifecycle.Phase).To(Equal("Completed"), "the lifecycle dimension stands on its own evidence")
			Expect(detail.Execution.Verification.Assessment).To(BeNil(),
				"EA phase/reason alone is lifecycle evidence — never a component result (hash evidence cleared in this variant too)")

			By("A recorded assessed:false component retains its recorded value, never upgraded or fabricated")
			healthScore := 0.9
			recorded := historyRowFixture("we-hist")
			recorded.Verification.ComponentAssessments = []ds.ExecutionHistoryComponentPair{
				{Component: "health", Assessed: ptrBool(true), Score: &healthScore},
				{Component: "alert", Assessed: ptrBool(false)},
			}
			source2 := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{recorded}, Window: historyWindowFixture()}}}
			service2, err := newHistoryService(source2, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			detail2, err := service2.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			assessment := detail2.Execution.Verification.Assessment
			Expect(assessment).NotTo(BeNil())
			Expect(assessment.Components.Alert).To(Equal(&executionread.ComponentScoreRead{Assessed: false}),
				"a recorded not-assessed outcome is carried as recorded")
			// C5-L3 (#4908387191): an UNRECORDED component is omitted
			// entirely — never a fabricated zero {assessed:false}.
			Expect(assessment.Components.Metrics).To(BeNil(),
				"an unrecorded component is absent from the wire, never fabricated")
			Expect(assessment.Components.Health.Score).NotTo(BeNil())

			By("The signal dimension too: presence of the alert evidence alone carries the alert pair")
			signalOnly := historyRowFixture("we-hist")
			signalOnly.Verification.ComponentAssessments = []ds.ExecutionHistoryComponentPair{
				{Component: "alert", Assessed: ptrBool(false)},
			}
			signalOnly.Verification.Signal = nil
			source3 := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{signalOnly}, Window: historyWindowFixture()}}}
			service3, err := newHistoryService(source3, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			detail3, err := service3.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail3.Execution.Verification.Signal).NotTo(BeNil())
			Expect(detail3.Execution.Verification.Signal.Assessed).To(BeFalse())
		})

		It("UT-AF-2833-027 [BR-AUDIT-005, CR-F6]: recovery is presence-based on health evidence — recorded false stays a fact, absent evidence stays unknown", func() {
			By("A recorded health pair with assessed=false yields recovery:{assessed:false} (a recorded fact)")
			recordedFalse := historyRowFixture("we-hist")
			recordedFalse.Verification.ComponentAssessments = []ds.ExecutionHistoryComponentPair{
				{Component: "health", Assessed: ptrBool(false)},
			}
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{recordedFalse}, Window: historyWindowFixture()}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.Execution.Verification.Recovery).NotTo(BeNil(),
				"a recorded health assessment IS recovery evidence, whatever the outcome")
			Expect(detail.Execution.Verification.Recovery.Assessed).To(BeFalse())

			By("Absent health evidence yields unknown: the recovery dimension stays omitted")
			noHealth := historyRowFixture("we-hist")
			noHealth.Verification.ComponentAssessments = []ds.ExecutionHistoryComponentPair{
				{Component: "alert", Assessed: ptrBool(true)},
			}
			source2 := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{noHealth}, Window: historyWindowFixture()}}}
			service2, err := newHistoryService(source2, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			detail2, err := service2.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail2.Execution.Verification.Recovery).To(BeNil(), "no health evidence means recovery is unknown, not false")
		})

		It("UT-AF-2833-031 [BR-AUDIT-005, CC7.2, CR-4908387197/4908387205]: the exact read accepts a qualified row address — correlation scope unbounds the scan, every supplied field must match", func() {
			By("A correlation scope switches the scan to correlation mode (the unbounded population the correlation-scoped list served)")
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{historyRowFixture("we-hist")}, Window: historyWindowFixture()}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{CorrelationID: "rr-we-hist"})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.Execution.ID).To(Equal("we-hist"))
			Expect(source.queries[0].CorrelationID).To(Equal("rr-we-hist"),
				"the scan runs in correlation mode — a retained row older than the default 90-day window is resolvable")
			Expect(source.queries[0].ClusterID).To(BeEmpty(), "an unclustered scope does not filter DS-side")

			By("A scope mismatch is a clean not_found, never a substitution")
			detail2, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{CorrelationID: "rr-other"})
			Expect(err).To(HaveOccurred())
			Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
			Expect(detail2.State).To(Equal(inventory.StateNotFound))

			By("A cluster scope addresses one fleet cluster's same-name row; the unscoped read keeps newest-wins")
			rowB := historyRowFixture("we-hist")
			rowB.ClusterID = "cluster-b"
			rowB.CorrelationID = "rr-b"
			rowA := historyRowFixture("we-hist")
			rowA.ClusterID = "cluster-a"
			rowA.CorrelationID = "rr-a"
			// DS newest-first order: cluster B's row is newer and wins unscoped.
			fleet := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{rowB, rowA}, Window: historyWindowFixture()}}}
			serviceFleet, err := newHistoryService(fleet, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			unscoped, err := serviceFleet.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(unscoped.Execution.ClusterID).To(Equal("cluster-b"), "unscoped keeps the documented name-only newest-wins rule")

			scoped, err := serviceFleet.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{ClusterID: "cluster-a"})
			Expect(err).NotTo(HaveOccurred())
			Expect(scoped.Execution.ClusterID).To(Equal("cluster-a"), "the qualified address resolves cluster A's row, not the newest same-name row")
			Expect(fleet.queries[len(fleet.queries)-1].ClusterID).To(Equal("cluster-a"), "the cluster scope narrows the DS query fleet-side")

			By("A namespace scope narrows the match; a supplied namespace never matches an unset-namespace row")
			namespaced := historyRowFixture("we-hist")
			namespaced.Namespace = "team-x"
			nsSource := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{namespaced}, Window: historyWindowFixture()}}}
			serviceNS, err := newHistoryService(nsSource, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			_, err = serviceNS.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{Namespace: "team-x"})
			Expect(err).NotTo(HaveOccurred())
			_, err = serviceNS.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{Namespace: "other-ns"})
			Expect(err).To(HaveOccurred())
			Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))

			By("An invalid scope is a permanent caller defect audited WITHOUT the scope (F1 mirror)")
			oversize := "cluster-" + strings.Repeat("a", 300)
			serviceInvalid, err := newHistoryService(&stubExecutionHistorySource{}, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			eventsBefore := len(auditor.events)
			_, err = serviceInvalid.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{ClusterID: oversize})
			Expect(err).To(MatchError(executionread.ErrInvalidHistoryQuery))
			Expect(auditor.events).To(HaveLen(eventsBefore+1), "the rejected read is still audited")
			Expect(auditor.events[eventsBefore].Detail).NotTo(HaveKey("cluster_id"), "the unvalidated scope never rides the audit payload")
			// The scoped fingerprint differs from the bare one: the validated
			// scope names the qualified address in the CC7.2 trail.
			Expect(auditor.events[eventsBefore].Detail["resource_fingerprint"]).NotTo(BeEmpty())
		})

		It("UT-AF-2833-032 [BR-AUDIT-005, AU-3, CR-4908387191]: absent component evidence is omitted from the wire, never fabricated — including inside the signal dimension", func() {
			healthOnly := historyRowFixture("we-hist")
			healthScore := 0.9
			healthOnly.Verification.ComponentAssessments = []ds.ExecutionHistoryComponentPair{
				{Component: "health", Assessed: ptrBool(true), Score: &healthScore},
			}
			// Signal evidence WITHOUT an alert-assessed pair (independent event
			// classes: assessment.completed carries signal_name,
			// execution_projection.go:1219-1230; alert.assessed carries the pair).
			healthOnly.Verification.Signal = &ds.ExecutionHistorySignalEvidence{Name: "HighCPU"}
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{healthOnly}, Window: historyWindowFixture()}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			assessment := detail.Execution.Verification.Assessment
			Expect(assessment).NotTo(BeNil())
			Expect(assessment.Components.Health).NotTo(BeNil())
			Expect(assessment.Components.Alert).To(BeNil(), "no alert.assessed event → no alert pair, never a zero {assessed:false}")
			Expect(assessment.Components.Metrics).To(BeNil())

			By("The wire shape: absent pairs serialize absent")
			encoded, err := json.Marshal(detail.Execution.Verification)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).NotTo(ContainSubstring(`"alert"`))
			Expect(string(encoded)).NotTo(ContainSubstring(`"metrics"`))

			By("Signal without an alert pair carries the recorded signal evidence and no fabricated assessed")
			signal := detail.Execution.Verification.Signal
			Expect(signal).NotTo(BeNil())
			Expect(signal.Name).To(Equal("HighCPU"))
			Expect(signal.ComponentScoreRead).To(BeNil(), "no alert pair → no embedded assessed/score on the signal dimension")
			encodedSignal, err := json.Marshal(signal)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encodedSignal)).NotTo(ContainSubstring("assessed"))
		})

		It("UT-AF-2833-030 [SI-10, CR-4908387186]: the cursor bound derives from the maximum token Data Storage can mint — a >512 server-shaped token round-trips", func() {
			By("A 600-char base64url token (valid charset) is accepted")
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{Cursor: strings.Repeat("A", 600)})).To(Succeed())

			By("A genuine max-identity DS-minted token round-trips the Console validation")
			long := strings.Repeat("e", 253)
			raw, err := json.Marshal(dsCursorFixture{
				T:  "2026-12-14T04:21:24.8748197Z",
				CL: strings.Repeat("c", 253),
				N:  strings.Repeat("n", 63),
				E:  long,
				C:  long,
				S:  "2026-12-13T04:21:24Z",
				U:  "2026-12-14T04:21:24Z",
			})
			Expect(err).NotTo(HaveOccurred())
			token := base64.RawURLEncoding.EncodeToString(raw)
			Expect(len(token)).To(BeNumerically(">", 512), "the worst-case DS token exceeds the old bound")
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{Cursor: token})).To(Succeed(),
				"the Console accepts every token DS can return")

			By("Round-5 #4916187529: the max-everything token with ESCAPED stored values exceeds the old 2048 bound and still validates")
			// CodeRabbit's exact shape: a 253-char cluster_id of HTML-escapable
			// bytes plus 200-char execution and correlation ids. encoding/json
			// escapes every < as \u003c (6 bytes), so the minted token is far
			// longer than the unescaped arithmetic suggests — the round-4 bound
			// of 2048 400'd this token on replay.
			escRaw, err := json.Marshal(dsCursorFixture{
				T:  "2026-12-14T23:59:59.999999999Z",
				CL: strings.Repeat("<", 253),
				N:  strings.Repeat("n", 63),
				E:  strings.Repeat("e", 200),
				C:  strings.Repeat("c", 200),
				S:  "2026-12-13T23:59:59.999999999Z",
				U:  "2026-12-14T23:59:59.999999999Z",
			})
			Expect(err).NotTo(HaveOccurred())
			escToken := base64.RawURLEncoding.EncodeToString(escRaw)
			Expect(len(escToken)).To(BeNumerically(">", 2048),
				"the escaped max-identity token exceeds the rejected round-4 bound")
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{Cursor: escToken})).To(Succeed(),
				"the Console accepts every token DS can return, escaped bytes included")

			By("A first page's returned next_cursor replays through the Console validation unchanged and retrieves page two")
			// #4916597812: the replay must be proven to ADVANCE — a dropped
			// cursor silently serves page one again, an unknown one yields an
			// empty page; both regressions must fail here. Page two carries a
			// distinct row and the stub records the query it was served for.
			escSource := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{
				{Rows: []ds.ExecutionHistoryRow{historyRowFixture("we-esc-cursor")}, NextCursor: escToken, Window: historyWindowFixture()},
				{Rows: []ds.ExecutionHistoryRow{historyRowFixture("we-page-two")}, Window: historyWindowFixture()},
			}}
			escService, err := newHistoryService(escSource, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			firstPage, err := escService.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).NotTo(HaveOccurred())
			Expect(firstPage.Paging.NextCursor).To(Equal(escToken))
			Expect(firstPage.Executions).To(HaveLen(1))
			secondPage, err := escService.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{Cursor: firstPage.Paging.NextCursor})
			Expect(err).NotTo(HaveOccurred(),
				"replaying the DS-issued next_cursor through the Console must not 400 (C5 round-5)")
			Expect(secondPage.Executions).To(HaveLen(1), "the replay advanced to page two")
			Expect(secondPage.Executions[0].ID).To(Equal("we-page-two"),
				"page two's distinct row is served — a dropped or unknown cursor regression fails here")
			Expect(escSource.queries).To(HaveLen(2))
			Expect(escSource.queries[0].Cursor).To(BeEmpty(), "the first page is cursor-less")
			Expect(escSource.queries[1].Cursor).To(Equal(escToken),
				"the second DS query receives the token unchanged")

			By("The raised bound stays a bounded check (SI-10)")
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{Cursor: strings.Repeat("A", 16385)})).
				To(MatchError(executionread.ErrInvalidHistoryQuery))
		})

		It("UT-AF-2833-033 [SI-10, CR-4908387191-thread]: the correlation id validator enforces the full DS pattern — alphanumeric first and last characters", func() {
			By("Leading/trailing hyphens are rejected (the DS regexp and the OAS pattern reject them; real RR names are DNS-1123 subdomains)")
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{CorrelationID: "-rr-edge"})).To(MatchError(executionread.ErrInvalidHistoryQuery))
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{CorrelationID: "rr-edge-"})).To(MatchError(executionread.ErrInvalidHistoryQuery))
			Expect(executionread.ValidateHistoryDetailScope(executionread.HistoryDetailScope{CorrelationID: "-rr-edge"})).To(MatchError(executionread.ErrInvalidHistoryQuery))

			By("Valid ids still pass, and an omitted scope stays valid")
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{CorrelationID: "rr-wired"})).To(Succeed())
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{CorrelationID: "rr-with-internal-hyphens-2"})).To(Succeed())
			Expect(executionread.ValidateHistoryDetailScope(executionread.HistoryDetailScope{})).To(Succeed())
		})

		It("UT-AF-2833-034 [BR-AUDIT-005, AU-3, CR-4908387191-thread]: a pair without a recorded assessed flag is an absent component result (score dropped), and the hash sub-block appears only for recorded hash evidence", func() {
			By("Unset-assessed pair (even with a recorded score) serializes absent — never a fabricated {assessed:false, score:x}")
			unsetOnly := historyRowFixture("we-hist")
			score := 0.9
			unsetOnly.Verification.ComponentAssessments = []ds.ExecutionHistoryComponentPair{
				{Component: "health", Assessed: nil, Score: &score},
			}
			unsetOnly.Verification.Hash = nil
			unsetOnly.Verification.Signal = nil
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{unsetOnly}, Window: historyWindowFixture()}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			verification := detail.Execution.Verification
			Expect(verification.Assessment).To(BeNil(),
				"a pair with no recorded assessed flag is not a component result — no block is built from it")
			encoded, err := json.Marshal(verification)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).NotTo(ContainSubstring("assessed"))
			Expect(string(encoded)).NotTo(ContainSubstring("score"))
			Expect(string(encoded)).NotTo(ContainSubstring(`"hash"`),
				"no hash evidence → no hash key at all, never an empty object")

			By("Recorded hash evidence still carries verbatim — including hash_match:false")
			withHash := historyRowFixture("we-hist")
			hashMatch := false
			withHash.Verification.Hash = &ds.ExecutionHistoryHashEvidence{
				PreRemediationSpecHash:  "sha256:pre",
				PostRemediationSpecHash: "sha256:post",
				HashMatch:               &hashMatch,
			}
			hashSource := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{withHash}, Window: historyWindowFixture()}}}
			service2, err := newHistoryService(hashSource, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			detail2, err := service2.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail2.Execution.Verification.Assessment.Components.Hash).NotTo(BeNil())
			Expect(*detail2.Execution.Verification.Assessment.Components.Hash.HashMatch).To(BeFalse(),
				"a recorded hash_match:false travels verbatim, never treated as absent")
		})

		It("UT-AF-2833-019 [AU-2/AU-3]: the exact read emits the distinct history audit event with the resource fingerprint", func() {
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{Rows: []ds.ExecutionHistoryRow{historyRowFixture("we-hist")}, Window: historyWindowFixture()}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			_, err = service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(auditor.events).To(HaveLen(1))
			Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleExecutionHistoryGetRead))
			Expect(auditor.events[0].Detail["resource_fingerprint"]).NotTo(BeEmpty())
			Expect(auditor.events[0].Detail).NotTo(HaveKey("cluster_id"), "the exact reconstruction read is dimension-less")
		})

		It("UT-AF-2833-020 [BR-AUDIT-005]: a denied caller is forbidden before the id is classified or the DS is queried", func() {
			source := &stubExecutionHistorySource{}
			denying := &stubAuthorizer{allow: false}
			service, err := newHistoryService(source, nil, denying, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).To(HaveOccurred())
			Expect(detail.State).To(Equal(inventory.StateForbidden))
			Expect(source.queries).To(BeEmpty())
		})

		It("UT-AF-2833-021 [BR-AUDIT-005, AU-11]: a truncated retrieval never claims a confirmed-empty page even with zero rows", func() {
			// #2833 review round 1 (MAJOR): window.events_truncated=true
			// means the page was built from the newest retained events only
			// — zero rows in the retained slice does NOT prove the window
			// was empty. The page must state success, never empty.
			window := historyWindowFixture()
			window.EventsTruncated = true
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{},
				Window: window,
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			result, err := service.ListExecutionHistory(context.Background(), historyUser(), executionread.HistoryFilters{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.State).To(Equal(inventory.StateSuccess), "a truncated retrieval cannot confirm an empty population")
		})

		It("UT-AF-2833-028 [BR-AUDIT-005, AU-11, CR-F7]: an exhaustive scan with any truncated page fails closed unavailable, never a fabricated not_found", func() {
			// The cap signal hits on the FIRST page (the reconstruction
			// window was cut); the second page ends the scan with no match.
			truncatedWindow := historyWindowFixture()
			truncatedWindow.EventsTruncated = true
			lastWindow := historyWindowFixture()
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:       []ds.ExecutionHistoryRow{historyRowFixture("we-other")},
				Window:     truncatedWindow,
				NextCursor: "Y3Vyc29y",
			}, {
				Rows:   []ds.ExecutionHistoryRow{},
				Window: lastWindow,
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-gone", executionread.HistoryDetailScope{})
			Expect(err).To(HaveOccurred())
			Expect(executionread.StateOf(err)).To(Equal(inventory.StateUnavailable),
				"the unread older events may carry the requested execution — a truncated scan cannot prove absence")
			Expect(detail.State).To(Equal(inventory.StateUnavailable))

			By("Regression guard: a non-truncated clean miss keeps the exact-identity not_found (UT-013 discipline)")
			clean := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-other")},
				Window: historyWindowFixture(),
			}}}
			service2, err := newHistoryService(clean, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			detail2, err2 := service2.GetExecutionHistory(context.Background(), historyUser(), "we-gone", executionread.HistoryDetailScope{})
			Expect(executionread.StateOf(err2)).To(Equal(inventory.StateNotFound))
			Expect(detail2.State).To(Equal(inventory.StateNotFound))
		})

		It("UT-AF-2833-029 [BR-AUDIT-005, CR-F7]: a matched row is served even when the scanned pages were truncated", func() {
			truncatedWindow := historyWindowFixture()
			truncatedWindow.EventsTruncated = true
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-hist")},
				Window: truncatedWindow,
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred(), "truncation only poisons absence claims — a found row is served")
			Expect(detail.ExecutionID).To(Equal("we-hist"))
			Expect(detail.State).To(Equal(inventory.StatePartial))
		})

		It("UT-AF-2833-022 [BR-AUDIT-005]: cross-namespace namesakes resolve to the newest reconstruction with its namespace surfaced", func() {
			// #2833 review round 1 (MINOR 3): the bounded-scan resolution
			// owns newest-wins — DS serves rows newest-first, so the first
			// exact-name match is the newest reconstruction, and its
			// namespace is surfaced so the Console can qualify the record.
			newest := historyRowFixture("we-hist")
			newest.Namespace = "kubernaut-newest"
			older := historyRowFixture("we-hist")
			older.Namespace = "kubernaut-older"
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{newest, older},
				Window: historyWindowFixture(),
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.ExecutionID).To(Equal("we-hist"))
			Expect(detail.Execution.Namespace).To(Equal("kubernaut-newest"), "the newest namesake wins and its namespace is surfaced")
		})

		It("UT-AF-2833-035 [BR-AUDIT-005, AU-3, C7-4911065715+#4913101248]: a truncated unqualified match discloses the newest-wins limitation; a fully-qualified match does not", func() {
			truncatedWindow := historyWindowFixture()
			truncatedWindow.EventsTruncated = true
			row := historyRowFixture("we-hist")
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{row},
				Window: truncatedWindow,
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			By("Unscoped read: the newest-match claim cannot be upheld — the limitation is disclosed")
			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.ExecutionID).To(Equal("we-hist"), "the row is served, not withheld")
			Expect(detail.MissingFields).To(ContainElement(ContainSubstring("selection: the newest matching execution cannot be confirmed")),
				"the truncated scan's limitation rides the missing_fields block")
			Expect(detail.Completeness).To(Equal(inventory.CompletenessPartial))

			By("Cluster-only qualification still allows same-name namesakes elsewhere — disclosure stands")
			clusterScoped, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{ClusterID: "cluster-a"})
			Expect(err).NotTo(HaveOccurred())
			Expect(clusterScoped.MissingFields).To(ContainElement(ContainSubstring("selection:")))

			By("Cluster AND namespace (no correlation): a same-name reconstruction under a different correlation is still a legal namesake — disclosure stands (#4913101248)")
			clusterNs, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{ClusterID: "cluster-a", Namespace: testNamespace})
			Expect(err).NotTo(HaveOccurred())
			Expect(clusterNs.MissingFields).To(ContainElement(ContainSubstring("selection:")))

			By("Fully-qualified read (correlation AND cluster AND namespace): the row identity is pinned — no disclosure")
			qualified, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{CorrelationID: "rr-we-hist", ClusterID: "cluster-a", Namespace: testNamespace})
			Expect(err).NotTo(HaveOccurred())
			for _, marker := range qualified.MissingFields {
				Expect(marker).NotTo(ContainSubstring("selection:"), "a fully qualified read makes no newest-wins claim")
			}

			By("An untruncated unqualified match makes no disclosure (regression guard)")
			clean := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-hist")},
				Window: historyWindowFixture(),
			}}}
			service2, err := newHistoryService(clean, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			detail2, err := service2.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			for _, marker := range detail2.MissingFields {
				Expect(marker).NotTo(ContainSubstring("selection:"))
			}
		})

		It("UT-AF-2833-036 [BR-AUDIT-005, CC7.2, C7-4911065731+#4913101229/#4913101263]: identity-evidence loss fails a miss closed unavailable, never 404, and discloses on a match", func() {
			// The DS query-level signal: any in-scope chain skipped WFE-family
			// events whose payload could not be accepted — the unread events may
			// carry the requested execution. A marker's page position or a
			// readable sibling row cannot hide it (#4913101229/#4913101263).
			lossWindow := historyWindowFixture()
			lossWindow.IdentityLoss = true
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-other")},
				Window: lossWindow,
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			By("A miss over an identity-loss population fails closed unavailable")
			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-gone", executionread.HistoryDetailScope{})
			Expect(err).To(HaveOccurred())
			Expect(executionread.StateOf(err)).To(Equal(inventory.StateUnavailable),
				"the unread events may BE the requested execution — absence cannot be proven")
			Expect(detail.State).To(Equal(inventory.StateUnavailable))

			By("A matched read is still served, with the newest-match disclosure")
			detail, err = service.GetExecutionHistory(context.Background(), historyUser(), "we-other", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.ExecutionID).To(Equal("we-other"))
			Expect(detail.MissingFields).To(ContainElement(ContainSubstring("identity evidence that could not be decoded")))

			By("A fully-qualified match needs no disclosure even under identity loss")
			qualified, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-other", executionread.HistoryDetailScope{CorrelationID: "rr-we-other", ClusterID: "cluster-a", Namespace: testNamespace})
			Expect(err).NotTo(HaveOccurred())
			for _, marker := range qualified.MissingFields {
				Expect(marker).NotTo(ContainSubstring("selection:"))
			}

			By("A clean population with a plain marker row keeps the clean-miss 404 (regression guard)")
			markerOnly := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-marker")},
				Window: historyWindowFixture(),
			}}}
			service2, err := newHistoryService(markerOnly, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			detail2, err2 := service2.GetExecutionHistory(context.Background(), historyUser(), "we-gone", executionread.HistoryDetailScope{})
			Expect(executionread.StateOf(err2)).To(Equal(inventory.StateNotFound),
				"a decodable population cannot hide the requested execution")
			Expect(detail2.State).To(Equal(inventory.StateNotFound))
		})

		It("UT-AF-2833-037 [BR-AUDIT-005, AU-3, C7-4911065744]: a lifecycle block with a missing EA phase keeps the recorded reason, completion time and deadline", func() {
			row := historyRowFixture("we-hist")
			row.Verification.EaPhase = ""
			reason := "Full"
			row.Verification.AssessmentReason = reason
			row.Verification.ValidityDeadline = ptrTime(row.ObservedAt.Add(time.Hour))
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{row},
				Window: historyWindowFixture(),
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			lifecycle := detail.Execution.Verification.Lifecycle
			Expect(lifecycle).NotTo(BeNil(),
				"the lifecycle block is included when ANY lifecycle field was recorded — the phase alone must not gate it")
			Expect(lifecycle.Phase).To(BeEmpty(), "no phase is inferred")
			Expect(lifecycle.AssessmentReason).To(Equal(reason), "the recorded reason survives next to the missing phase")
			Expect(lifecycle.CompletedAt).NotTo(BeNil())
			Expect(lifecycle.ValidityDeadline).NotTo(BeNil())
			encoded, err := json.Marshal(lifecycle)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).To(ContainSubstring("assessment_reason"))
			Expect(string(encoded)).NotTo(ContainSubstring(`"phase":"`), "the missing phase is omitted, never fabricated")
		})

		It("UT-AF-2833-038 [SI-10, C7-history.go:1070]: the effective tier-1 window is validated when tier1Window is omitted", func() {
			By("Omitted tier1 + narrow tier2: the DS 24h default would exceed it — rejected locally")
			err := executionread.ValidateHistoryFilters(executionread.HistoryFilters{Tier2Window: time.Hour})
			Expect(err).To(MatchError(executionread.ErrInvalidHistoryQuery))

			By("tier1=30m + tier2=1h stays valid")
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{Tier1Window: 30 * time.Minute, Tier2Window: time.Hour})).To(Succeed())

			By("Both omitted stays valid (defaults)")
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{})).To(Succeed())
		})

		It("UT-AF-2833-039 [SI-10, C7-openapi_spec_data-1361]: dotted DNS-1123 subdomain correlation ids are accepted; malformed dot shapes are rejected", func() {
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{CorrelationID: "rr.prod"})).To(Succeed(),
				"Kubernetes accepts dotted RemediationRequest names and the producer records them verbatim as correlation_id")
			Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{CorrelationID: "rr.prod.example-1"})).To(Succeed())
			Expect(executionread.ValidateHistoryDetailScope(executionread.HistoryDetailScope{CorrelationID: "rr.prod"})).To(Succeed())

			for _, malformed := range []string{".rr", "rr.", "rr..prod", "rr.-prod", "rr-.prod"} {
				Expect(executionread.ValidateHistoryFilters(executionread.HistoryFilters{CorrelationID: malformed})).To(MatchError(executionread.ErrInvalidHistoryQuery),
					"dotted shape %q must be rejected", malformed)
			}
		})

		It("UT-AF-2833-040 [BR-AUDIT-005, AU-3, C7-apifrontend-3332]: a recorded action type carries verbatim; absence keeps the marker", func() {
			recorded := historyRowFixture("we-hist")
			recorded.WorkflowActionType = "ScaleReplicas"
			source := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{recorded},
				Window: historyWindowFixture(),
			}}}
			service, err := newHistoryService(source, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())

			detail, err := service.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.Execution.Workflow.ActionType).To(Equal("ScaleReplicas"),
				"the producer records WorkflowRef.ActionType (manager.go:511-512) — it carries verbatim")
			for _, marker := range detail.Execution.MissingFields {
				Expect(marker).NotTo(ContainSubstring("workflow.action_type"), "a recorded action type carries no absence marker")
			}

			By("Absence keeps the marker (regression guard, UT-001's pin)")
			absent := &stubExecutionHistorySource{pages: []ds.ExecutionHistoryPage{{
				Rows:   []ds.ExecutionHistoryRow{historyRowFixture("we-hist")},
				Window: historyWindowFixture(),
			}}}
			service2, err := newHistoryService(absent, nil, authorizer, auditor)
			Expect(err).NotTo(HaveOccurred())
			detail2, err := service2.GetExecutionHistory(context.Background(), historyUser(), "we-hist", executionread.HistoryDetailScope{})
			Expect(err).NotTo(HaveOccurred())
			Expect(detail2.Execution.MissingFields).To(ContainElement("workflow.action_type: no audit event carries it"))
		})
	})
})
