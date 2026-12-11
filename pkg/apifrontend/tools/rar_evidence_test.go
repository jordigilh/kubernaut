package tools_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// ────────────────────────────────────────────────────────────────────────────
// #2761 — kubernaut_list_approval_request_evidence (contract docs/tests/2761/
// CONTRACT.md v1.0). RED-phase suite: every test exercises the frozen contract
// through HandleListApprovalRequestEvidence.
// ────────────────────────────────────────────────────────────────────────────

// rarEvidenceEvent builds one typed DS source event. Fields mirror the ds layer
// projection (ground-truth pinned by the #2749 suites); nothing here invents a
// wire field.
func rarEvidenceEvent(id string, actorType string) ds.CorrelationAuditEvent {
	retention := 2555
	return ds.CorrelationAuditEvent{
		EventID:       id,
		Version:       "1",
		Timestamp:     time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC),
		EventType:     "remediation.request.created",
		Category:      "compliance",
		Action:        "create",
		Outcome:       "success",
		ActorType:     actorType,
		ActorID:       "af-controller",
		ResourceKind:  "Deployment",
		ResourceName:  "payments-api",
		CorrelationID: "rr-oom-1",
		Namespace:     "payments",
		ClusterID:     "cluster-a",
		Severity:      "warning",
		RetentionDays: &retention,
		LegalHold:     false,
		Attribution: ds.AuditAttribution{
			ActingUser: "reviewer@corp.com",
			Initiator:  "sre@corp.com",
			Reviewer:   "approver@corp.com",
			Reason:     "confidence below threshold",
		},
	}
}

// rarEvidencePage is the standard one-event success page.
func rarEvidencePage(events ...ds.CorrelationAuditEvent) ds.CorrelationAuditPage {
	return ds.CorrelationAuditPage{
		Events:          events,
		Total:           len(events),
		Limit:           len(events),
		Offset:          0,
		HasMore:         false,
		PaginationKnown: true,
	}
}

// rarEvidenceMockDS returns a MockClient answering the served query with
// page and the whole-correlation case scan (limit 200 from offset 0) with a
// no-more-pages view of the same data, so has_more fixtures don't trip the
// scan-bound exhaustion path.
func rarEvidenceMockDS(page ds.CorrelationAuditPage, err error) *ds.MockClient {
	return &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
		Expect(opts.CorrelationID).To(Equal("rr-oom-1"), "the correlation must be derived from the RAR, never client-supplied")
		if err != nil {
			return ds.CorrelationAuditPage{}, err
		}
		if opts.Limit == auditlifecycle.MaxPageLimit {
			scanView := page
			scanView.HasMore = false
			return scanView, nil
		}
		return page, nil
	}}
}

var _ = Describe("kubernaut_list_approval_request_evidence — TP-2761", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	// ── UT-AF-2761-001: SI-10 argument validation ────────────────────────────
	DescribeTable("UT-AF-2761-001: SI-10 rejects invalid arguments",
		func(args tools.ListApprovalRequestEvidenceArgs, wantErr string) {
			rar := newTypedDetailedRAR("payments", "rar-oom-1")
			_, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(rarEvidencePage(rarEvidenceEvent("e-1", "user")), nil), args)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(wantErr))
		},
		Entry("missing name and rar_id", tools.ListApprovalRequestEvidenceArgs{Namespace: "payments"}, "name is required"),
		Entry("cursor with plus sign", tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1", Cursor: "+5"}, "cursor"),
		Entry("cursor with letters", tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1", Cursor: "abc"}, "cursor"),
		Entry("limit above 50", tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1", Limit: 51}, "limit"),
		Entry("negative limit", tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1", Limit: -1}, "limit"),
		Entry("invalid resource name", tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "bad_name!"}, "invalid"),
	)

	It("UT-AF-2761-001b: limit 0 defaults to 25", func() {
		var seen []ds.CorrelationAuditQuery
		mock := &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
			seen = append(seen, opts)
			return rarEvidencePage(rarEvidenceEvent("e-1", "user")), nil
		}}
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), mock, tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(seen).NotTo(BeEmpty())
		Expect(seen[0].Limit).To(Equal(25), "the served query uses the default limit")
		Expect(result.Paging.Limit).To(Equal(25))
	})

	// ── UT-AF-2761-002: rar_id wins, disagreeing name ignored ────────────────
	It("UT-AF-2761-002: rar_id wins and a disagreeing name is ignored (dead, not inferred)", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(rarEvidencePage(rarEvidenceEvent("e-1", "user")), nil), tools.ListApprovalRequestEvidenceArgs{
			Namespace: "payments",
			RARID:     "rar-oom-1",
			Name:      "rar-something-else",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RARName).To(Equal("rar-oom-1"))
	})

	// ── UT-AF-2761-003: state row 1 — RAR not found ──────────────────────────
	It("UT-AF-2761-003: RAR not found returns not_found, never another record's events", func() {
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(), rarEvidenceMockDS(rarEvidencePage(rarEvidenceEvent("e-1", "user")), nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "nonexistent"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateNotFound)))
		Expect(result.Events).To(BeEmpty())
	})

	// ── UT-AF-2761-004: state row 2 — empty RemediationRequestRef ────────────
	It("UT-AF-2761-004: RAR with empty RemediationRequestRef returns not_found (no cross-record fallback)", func() {
		rar := newTypedDetailedRAR("payments", "rar-no-ref")
		rar.Spec.RemediationRequestRef.Name = ""
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(rarEvidencePage(rarEvidenceEvent("e-1", "user")), nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-no-ref"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateNotFound)))
	})

	// ── UT-AF-2761-005: state rows 3-4, 8 — zero events / PaginationKnown ────
	It("UT-AF-2761-005a: zero events returns not_found", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(rarEvidencePage(), nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateNotFound)))
	})

	It("UT-AF-2761-005b: PaginationKnown=false without events returns not_found", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		page := rarEvidencePage()
		page.PaginationKnown = false
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(page, nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateNotFound)))
	})

	It("UT-AF-2761-005c: PaginationKnown=false with events returns unavailable (state row 8)", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		page := rarEvidencePage(rarEvidenceEvent("e-1", "user"), rarEvidenceEvent("e-2", "user"))
		page.PaginationKnown = false
		page.Total = 2
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(page, nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateUnavailable)))
		// Pin the extraction's intentional delta (adversarial review finding
		// 4): this branch now carries the served page's Total on the error
		// path (the pre-extraction Console route emitted 0). More honest for
		// CC7.2; do not "fix" it back to zero.
		Expect(result.Paging.Total).To(Equal(2))
	})

	// ── UT-AF-2761-006: state row 5 — correlation spans cases ────────────────
	It("UT-AF-2761-006: correlation spanning multiple remediation cases returns not_found", func() {
		// Two distinct foreign case refs on the correlation: the whole-
		// correlation uniqueness scan must fail the read closed.
		foreignA := rarEvidenceEvent("e-1", "user")
		foreignA.Attribution.CaseRef = "rr-case-a"
		foreignB := rarEvidenceEvent("e-2", "user")
		foreignB.Attribution.CaseRef = "rr-case-b"
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(rarEvidencePage(foreignA, foreignB), nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateNotFound)))
	})

	// ── UT-AF-2761-007: state row 6 — initial served-page DS query error ────
	It("UT-AF-2761-007: served-page DS query error returns unavailable", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(ds.CorrelationAuditPage{}, fmt.Errorf("datastorage down")), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateUnavailable)))
	})

	// ── UT-AF-2761-008: state row 7 — case-scan failure / bound exhaustion ──
	It("UT-AF-2761-008: case-scan DS error mid-scan returns unavailable", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		calls := 0
		mock := &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
			calls++
			if calls == 1 {
				page := rarEvidencePage(rarEvidenceEvent("e-1", "user"))
				page.HasMore = true
				return page, nil
			}
			return ds.CorrelationAuditPage{}, fmt.Errorf("scan blew up")
		}}
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), mock, tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateUnavailable)))
	})

	// ── UT-AF-2761-009: state row 9 — DS client nil ──────────────────────────
	It("UT-AF-2761-009: DS client not configured returns unavailable", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), nil, tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateUnavailable)))
	})

	// ── UT-AF-2761-010: state rows 10-11 — has_more / byte-trim ──────────────
	It("UT-AF-2761-010a: has_more returns partial with compensated cursor", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		page := rarEvidencePage(rarEvidenceEvent("e-1", "user"), rarEvidenceEvent("e-2", "user"))
		page.Total = 2
		page.Limit = 2
		page.HasMore = true
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(page, nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1", Limit: 2})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StatePartial)))
		Expect(result.Truncated).To(BeFalse())
		Expect(result.Paging.NextCursor).To(Equal("2"), "next_cursor = offset + len(events_served)")
	})

	It("UT-AF-2761-010b: >16KB page byte-trims from the tail with a >=1-event floor, compensated cursor, and no data loss across pages", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		// 30 events whose serialized size far exceeds maxToolOutputBytes; the
		// trim must drop the OLDEST (tail) and later pages must serve them.
		var events []ds.CorrelationAuditEvent
		for i := 0; i < 30; i++ {
			event := rarEvidenceEvent(fmt.Sprintf("e-%02d", i), "user")
			event.Attribution.Reason = strings.Repeat("r", 400)
			events = append(events, event)
		}
		mock := &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
			if opts.Offset >= len(events) {
				return ds.CorrelationAuditPage{Total: 30, Limit: opts.Limit, Offset: opts.Offset, HasMore: false, PaginationKnown: true}, nil
			}
			return ds.CorrelationAuditPage{Events: events[opts.Offset:], Total: 30, Limit: opts.Limit, Offset: opts.Offset, HasMore: false, PaginationKnown: true}, nil
		}}
		client := newTypedFakeClient(rar)

		seen := map[string]bool{}
		cursor := ""
		pages := 0
		for {
			args := tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1", Limit: 30}
			if cursor != "" {
				args.Cursor = cursor
			}
			result, err := tools.HandleListApprovalRequestEvidence(ctx, client, mock, args)
			Expect(err).NotTo(HaveOccurred())
			// The FINAL wire shape — including next_cursor and the partial
			// state flags — must fit the tool-output cap (adversarial review
			// finding 2: measuring before adding the cursor ships past it).
			encoded, err := json.Marshal(result)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(encoded)).To(BeNumerically("<=", 16384), "page %d ships %d bytes", pages, len(encoded))
			if len(result.Events) == 0 {
				// The only event-less page allowed is the past-the-end page.
				Expect(result.State).To(Equal(string(inventory.StateEmpty)))
			} else if result.Paging.NextCursor != "" {
				// Any page that still carries a cursor and was trimmed is
				// explicitly partial and truncated — including the FIRST page
				// (30 oversized events always trim).
				Expect(result.Truncated).To(BeTrue())
				Expect(result.State).To(Equal(string(inventory.StatePartial)))
				Expect(result.Completeness).To(Equal(string(inventory.CompletenessPartial)))
			}
			for _, event := range result.Events {
				Expect(seen).NotTo(HaveKey(event.ID), "event %s served twice", event.ID)
				seen[event.ID] = true
			}
			pages++
			if result.Paging.NextCursor == "" {
				break
			}
			cursor = result.Paging.NextCursor
			Expect(pages).To(BeNumerically("<", 60), "paging must terminate")
		}
		Expect(pages).To(BeNumerically(">", 1), "the fixture must actually exercise the trim")
		Expect(seen).To(HaveLen(30), "every event must be served exactly once across pages — no skip, no loss")
	})

	It("UT-AF-2761-010c: a single oversized event is served by the >=1-event floor with truncated + compensated cursor", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		// One event whose unbounded passthrough fields alone exceed the cap.
		huge := rarEvidenceEvent("e-big", "user")
		huge.ActorID = strings.Repeat("a", 20000)
		huge.ResourceName = strings.Repeat("r", 20000)
		mock := &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
			if opts.Offset > 0 {
				return ds.CorrelationAuditPage{Total: 1, Limit: opts.Limit, Offset: opts.Offset, HasMore: false, PaginationKnown: true}, nil
			}
			return ds.CorrelationAuditPage{Events: []ds.CorrelationAuditEvent{huge}, Total: 1, Limit: opts.Limit, Offset: 0, HasMore: false, PaginationKnown: true}, nil
		}}

		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), mock, tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1), "the floor keeps the single event, never an empty trimmed page")
		Expect(result.Truncated).To(BeTrue())
		Expect(result.State).To(Equal(string(inventory.StatePartial)))
		Expect(result.Paging.NextCursor).To(Equal("1"), "cursor advances past the oversized event")

		// Paging terminates: the next page is the past-the-end empty page.
		second, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), mock, tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1", Cursor: "1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(second.State).To(Equal(string(inventory.StateEmpty)))
		Expect(second.Paging.NextCursor).To(BeEmpty())
	})

	// ── UT-AF-2761-011: short-page cursor rule ───────────────────────────────
	It("UT-AF-2761-011: DS short page (fewer than limit, HasMore=true) gets next_cursor = offset + len(served)", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		page := rarEvidencePage(rarEvidenceEvent("e-1", "user"))
		page.Total = 5
		page.Limit = 3
		page.HasMore = true
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(page, nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1", Limit: 3})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Paging.NextCursor).To(Equal("1"), "1 served event => cursor 1, not offset+limit=3")
	})

	// ── UT-AF-2761-012: state row 12 — offset past end ───────────────────────
	It("UT-AF-2761-012: offset past end of a resolvable correlation returns empty", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		// The correlation is resolvable (Total=1) but this offset is past the
		// end: DS serves no events and reports no more pages.
		page := rarEvidencePage()
		page.Total = 1
		page.Offset = 10
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(page, nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1", Cursor: "10"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateEmpty)))
	})

	// ── UT-AF-2761-013: state row 13 — success projection shape ──────────────
	It("UT-AF-2761-013: success page carries the full projection, rar_name, and no envelope-only fields", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(rarEvidencePage(rarEvidenceEvent("e-1", "user")), nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.State).To(Equal(string(inventory.StateSuccess)))
		Expect(result.RARName).To(Equal("rar-oom-1"))
		Expect(result.CorrelationID).To(Equal("rr-oom-1"))
		Expect(result.Events).To(HaveLen(1))
		event := result.Events[0]
		Expect(event.ID).To(Equal("e-1"))
		Expect(event.Actor.Kind).To(Equal(auditlifecycle.ActorKindHuman))
		Expect(event.RetentionDays).To(HaveValue(Equal(2555)))
		Expect(event.LegalHold).To(BeFalse())

		encoded, err := json.Marshal(result)
		Expect(err).NotTo(HaveOccurred())
		var fields map[string]json.RawMessage
		Expect(json.Unmarshal(encoded, &fields)).To(Succeed())
		Expect(fields).To(HaveKey("rar_name"))
		Expect(fields).To(HaveKey("state"))
		Expect(fields).To(HaveKey("truncated"))
		Expect(fields).To(HaveKey("paging"))
		Expect(fields).NotTo(HaveKey("apiVersion"), "tool result is not a K8s-typed envelope")
		Expect(fields).NotTo(HaveKey("kind"))
		Expect(fields).NotTo(HaveKey("retention"), "page-level Retention is dropped; per-event fields remain")
	})

	// ── UT-AF-2761-014: redaction envelope ───────────────────────────────────
	It("UT-AF-2761-014a: no raw event_data, actor IP, error message or chain hash crosses the wire", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(rarEvidencePage(rarEvidenceEvent("e-1", "user")), nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		encoded, err := json.Marshal(result)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring("event_data"))
		Expect(string(encoded)).NotTo(ContainSubstring("actor_ip"))
		Expect(string(encoded)).NotTo(ContainSubstring("error_message"))
		Expect(string(encoded)).NotTo(ContainSubstring("chain_hash"))
	})

	It("UT-AF-2761-014b: reason is sanitized at 512 runes with a truncation marker on a rune boundary", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		event := rarEvidenceEvent("e-1", "user")
		event.Attribution.Reason = strings.Repeat("é", 600)
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(rarEvidencePage(event), nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1))
		reason := result.Events[0].Reason
		Expect(strings.HasSuffix(reason, "…[truncated]")).To(BeTrue())
		Expect(len([]rune(reason))).To(BeNumerically("<=", 512+len("…[truncated]")))
	})

	// ── UT-AF-2761-015: actor lossy mapping + attribution passthrough ───────
	DescribeTable("UT-AF-2761-015: actor.kind is lossy; attribution passes through as recorded (AU-3)",
		func(actorType, wantKind string) {
			rar := newTypedDetailedRAR("payments", "rar-oom-1")
			result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), rarEvidenceMockDS(rarEvidencePage(rarEvidenceEvent("e-1", actorType)), nil), tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Events[0].Actor.Kind).To(Equal(wantKind))
			Expect(result.Events[0].ActingUser).To(Equal("reviewer@corp.com"))
			Expect(result.Events[0].Initiator).To(Equal("sre@corp.com"))
			Expect(result.Events[0].Reviewer).To(Equal("approver@corp.com"))
		},
		Entry("user maps to human", "user", auditlifecycle.ActorKindHuman),
		Entry("service maps to service", "service", auditlifecycle.ActorKindService),
		Entry("unknown value collapses to service, raw dropped", "scheduler", auditlifecycle.ActorKindService),
	)

	// ── UT-AF-2761-016: AuditableInput fields ────────────────────────────────
	It("UT-AF-2761-016: AuditFields carries the requested RAR identity fingerprint, never a raw correlation", func() {
		args := tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"}
		fields := args.AuditFields()
		Expect(fields["resource_name"]).To(Equal("rar-oom-1"))
		Expect(fields).To(HaveKey("correlation_fingerprint"))
		// AuditFields runs pre-resolution (enrichAuditFromArgs lifts it from the
		// raw args), so the fingerprint covers the requested RAR identity.
		sum := sha256.Sum256([]byte("rar-evidence:rar-oom-1"))
		Expect(fields["correlation_fingerprint"]).To(Equal("sha256:" + hex.EncodeToString(sum[:])))
	})

	// ── UT-AF-2761-017: correlation is server-derived only ───────────────────
	It("UT-AF-2761-017: the correlation is derived from RemediationRequestRef, and the args type carries no correlation input", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		rar.Spec.RemediationRequestRef.Name = "rr-completely-different"
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
			Expect(opts.CorrelationID).To(Equal("rr-completely-different"))
			return rarEvidencePage(), nil
		}}, tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.CorrelationID).To(Equal("rr-completely-different"))
		// The wire contract has no correlation-shaped input at all.
		argsJSON, err := json.Marshal(tools.ListApprovalRequestEvidenceArgs{RARID: "rar-oom-1", Limit: 25, Cursor: "0"})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(argsJSON)).NotTo(ContainSubstring("correlation"))
	})

	// ── UT-AF-2808-003: resolved-correlation seam (post-resolution audit) ────
	It("UT-AF-2808-003: the result exposes the server-resolved correlation for post-resolution audit enrichment, empty when unresolved", func() {
		// The MCP bridge enrichment seam (#2808) lifts the resolved
		// correlation through ResolvedCorrelationResult; it must mirror the
		// wire result's correlation and stay empty for terminal states that
		// resolved nothing (not_found/unavailable).
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		rar.Spec.RemediationRequestRef.Name = "rr-retargeted"
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar), &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
			Expect(opts.CorrelationID).To(Equal("rr-retargeted"))
			return rarEvidencePage(), nil
		}}, tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		rc, ok := interface{}(result).(tools.ResolvedCorrelationResult)
		Expect(ok).To(BeTrue(), "the evidence result must implement the resolved-correlation seam")
		Expect(rc.ResolvedCorrelation()).To(Equal("rr-retargeted"))

		// Unresolvable terminal state: RemediationRequestRef empty.
		noRef := newTypedDetailedRAR("payments", "rar-oom-1")
		noRef.Spec.RemediationRequestRef.Name = ""
		unresolved, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(noRef), &ds.MockClient{}, tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(unresolved.ResolvedCorrelation()).To(BeEmpty())
	})

	// ── UT-AF-2761-018: extraction pin — ReadPage preserves error-path totals ─
	It("UT-AF-2761-018: auditlifecycle.ReadPage returns the served page Total even on error (Console-route pin, UT-AF-2749-021)", func() {
		// Mid-scan failure: first (served) query succeeds with Total=2 and
		// HasMore=true, the scan query fails. ReadPage must surface the served
		// page's Total alongside the error so the Console route's read-audit
		// keeps emitting total_events=2.
		calls := 0
		source := &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
			calls++
			if calls == 1 {
				page := rarEvidencePage(rarEvidenceEvent("e-1", "user"), rarEvidenceEvent("e-2", "user"))
				page.Total = 2
				page.Limit = 2
				page.HasMore = true
				return page, nil
			}
			return ds.CorrelationAuditPage{}, fmt.Errorf("scan failed")
		}}
		page, err := auditlifecycle.ReadPage(ctx, source, "rr-oom-1", 0, 2)
		Expect(err).To(HaveOccurred())
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(page.Paging.Total).To(Equal(2), "the served page's Total must survive the error")
	})
})
