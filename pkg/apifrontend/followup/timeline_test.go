package followup_test

// timeline_test.go proves the shared follow-up timeline adapter's business
// contracts (#2884 CodeRabbit round-2 plan: I1 grace window, A2 bounded
// paging/dedup/fail-closed, A8 case-isolation — docs/tests/2884/
// CODERABBIT_ROUND2_PLAN.md coverage rows I1/A2/A8).

import (
	"context"
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/followup"
)

// fakeTimelineDS is a scripted ds.Client serving paged correlation events.
type fakeTimelineDS struct {
	pages     []ds.CorrelationAuditPage
	queryErr  error
	calls     []ds.CorrelationAuditQuery
	pageLimit int
}

func (f *fakeTimelineDS) GetRemediationHistory(context.Context, ds.HistoryOpts) ([]ds.HistoricalRemediation, error) {
	return nil, nil
}

func (f *fakeTimelineDS) GetEffectiveness(context.Context, ds.EffectivenessOpts) (*ds.EffectivenessReport, error) {
	return nil, nil
}

func (f *fakeTimelineDS) GetAuditTrail(context.Context, ds.AuditTrailOpts) ([]ds.AuditEvent, error) {
	return nil, nil
}

func (f *fakeTimelineDS) QueryCorrelationAuditEvents(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
	f.calls = append(f.calls, opts)
	if f.queryErr != nil {
		return ds.CorrelationAuditPage{}, f.queryErr
	}
	idx := opts.Offset / f.pageLimit
	if idx >= len(f.pages) {
		return ds.CorrelationAuditPage{PaginationKnown: true}, nil
	}
	return f.pages[idx], nil
}

func ev(id string, ts time.Time, caseRef string) ds.CorrelationAuditEvent {
	return ds.CorrelationAuditEvent{
		EventID:     id,
		Timestamp:   ts,
		EventType:   "workflow.executed",
		Action:      "execute",
		Outcome:     "success",
		Attribution: ds.AuditAttribution{CaseRef: caseRef},
	}
}

// tev pins the persisted event_type wire strings of the RO's terminal-emission
// family (fixture ground-truth: pkg/remediationorchestrator/audit/manager.go
// constants — the timeline's terminal-transition allowlist keys on these).
func tev(id string, ts time.Time, eventType string) ds.CorrelationAuditEvent {
	e := ev(id, ts, "case-1")
	e.EventType = eventType
	return e
}

var _ = Describe("shared follow-up timeline adapter (#2884)", func() {
	var (
		terminal time.Time
		adapter  *followup.CorrelationFollowupTimeline
	)

	BeforeEach(func() {
		terminal = time.Date(2026, 12, 19, 10, 14, 2, 0, time.UTC)
	})

	Describe("I1: the terminal-transition grace window", func() {
		It("admits only the terminal transition's own events in-window and excludes unrelated in-window and later events", func() {
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{{
				Events: []ds.CorrelationAuditEvent{
					tev("e-completed", terminal.Add(30*time.Second), "orchestrator.lifecycle.completed"),             // terminal family, post-CompletedAt
					tev("e-verify", terminal.Add(45*time.Second), "orchestrator.lifecycle.verification_completed"),   // terminal family, post-CompletedAt
					tev("e-timedout", terminal.Add(50*time.Second), "orchestrator.lifecycle.verification_timed_out"), // terminal family, post-CompletedAt
					ev("e-exact", terminal, "case-1"), // exactly at CompletedAt: admitted regardless of type
					tev("e-grace-edge", terminal.Add(followup.FollowupTerminalGraceWindow), "orchestrator.lifecycle.completed"), // terminal family, exactly at the window edge
					ev("e-unrelated-window", terminal.Add(1*time.Minute), "case-1"),                                             // unrelated in-window: excluded (CodeRabbit 4990552625)
					tev("e-transitioned-window", terminal.Add(1*time.Minute), "orchestrator.lifecycle.transitioned"),            // shared transition type: excluded in-window (round-3 residual pin)
					ev("e-late", terminal.Add(6*time.Hour), "case-1"),                                                           // unrelated later event
				},
				Total: 8, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true,
			}}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(5), "three terminal-family events + both boundary instants in; unrelated in-window, transitioned in-window, and +6h out")
			got := []string{}
			for _, e := range events {
				got = append(got, e.EventType)
			}
			Expect(got).To(ConsistOf(
				"orchestrator.lifecycle.completed",
				"orchestrator.lifecycle.verification_completed",
				"orchestrator.lifecycle.verification_timed_out",
				"orchestrator.lifecycle.completed",
				"workflow.executed",
			))
		})

		It("excludes an unrelated event exactly at the window edge while terminal-family events at the edge are admitted", func() {
			edge := terminal.Add(followup.FollowupTerminalGraceWindow)
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{{
				Events: []ds.CorrelationAuditEvent{
					tev("t-edge", edge, "orchestrator.lifecycle.completed"),
					ev("u-edge", edge, "case-1"),
					ev("u-before", terminal.Add(-time.Minute), "case-1"),
				},
				Total: 3, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true,
			}}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(2), "terminal family at the edge in, unrelated at the edge out, pre-terminal in")
		})

		It("admits everything when no terminal timestamp is known (zero notAfter)", func() {
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{{
				Events: []ds.CorrelationAuditEvent{
					ev("late", terminal.Add(72*time.Hour), "case-1"),
					ev("early", terminal.Add(-time.Hour), "case-1"),
				},
				Total: 2, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true,
			}}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", time.Time{})
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(2), "without a terminal timestamp there is no cutoff and no terminal association")
		})

		It("labels an empty timeline without error (the as-of label comes from the RR, not the events)", func() {
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{{
				Events: []ds.CorrelationAuditEvent{}, Total: 0, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true,
			}}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)
			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(BeEmpty())
		})
	})

	Describe("A2: bounded, deterministic, deduplicated paging", func() {
		// R4-2 (CodeRabbit 4991002356): the stop rule trusts row counts, not
		// HasMore/Total — every non-terminal fixture page is FULL so the
		// cells exercise the paging they claim to.
		fullPage := func(ids []string, offset int) ds.CorrelationAuditPage {
			events := make([]ds.CorrelationAuditEvent, 0, len(ids))
			for i, id := range ids {
				events = append(events, ev(id, terminal.Add(-time.Duration(offset*followup.FollowupTimelinePageLimit+i+1)*time.Minute), "case-1"))
			}
			return ds.CorrelationAuditPage{Events: events, Total: 0, Limit: followup.FollowupTimelinePageLimit, Offset: offset * followup.FollowupTimelinePageLimit, HasMore: true, PaginationKnown: true}
		}
		pageIDs := func(n int, prefix string, start int) []string {
			ids := make([]string, 0, n)
			for i := 0; i < n; i++ {
				ids = append(ids, fmt.Sprintf("%s-%d", prefix, start+i))
			}
			return ids
		}

		It("accumulates multi-page correlations fully", func() {
			p0 := fullPage(append([]string{"new-post"}, pageIDs(199, "old", 0)...), 0)
			p0.Events[0].Timestamp = terminal.Add(time.Hour) // post-terminal, excluded from accumulation
			p1 := fullPage(pageIDs(1, "old", 199), 1)
			p1.HasMore = false
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{p0, p1}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(200), "the 200 in-window older events; the post-terminal one is excluded")
		})

		It("continues past a full page whose stale HasMore says false (concurrent insert between DS count and select)", func() {
			// The bot's exact scenario: DS counted Total before a newer
			// insert, so page 0 holds limit rows with HasMore=false while
			// the oldest event lives on page 1.
			p0 := fullPage(pageIDs(followup.FollowupTimelinePageLimit, "hist", 0), 0)
			p0.HasMore = false
			p1 := fullPage([]string{"oldest"}, 1)
			p1.HasMore = false
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{p0, p1}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(followup.FollowupTimelinePageLimit+1), "the full page plus the oldest event on page 1")
		})

		It("fetches one confirming empty page for an exact-page-multiple correlation", func() {
			p0 := fullPage(pageIDs(followup.FollowupTimelinePageLimit, "m", 0), 0)
			p0.HasMore = false
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{p0}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(followup.FollowupTimelinePageLimit))
			Expect(fake.calls).To(HaveLen(2), "page 0 (full) plus the confirming empty page")
		})

		It("skips already-seen EventIDs (prepend-shift duplicates)", func() {
			dup := ev("dup-1", terminal.Add(-time.Minute), "case-1")
			p0 := fullPage(pageIDs(followup.FollowupTimelinePageLimit-2, "f", 0), 0)
			p0.Events = append([]ds.CorrelationAuditEvent{ev("a", terminal.Add(-2*time.Minute), "case-1"), dup}, p0.Events...)
			p1 := fullPage(pageIDs(followup.FollowupTimelinePageLimit-2, "g", 0), 1)
			p1.Events = append([]ds.CorrelationAuditEvent{dup, ev("b", terminal.Add(-3*time.Minute), "case-1")}, p1.Events...)
			p1.HasMore = false
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{p0, p1}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(2*followup.FollowupTimelinePageLimit-1), "both full pages minus the page-2 duplicate")
		})

		It("assembles a correlation of exactly the scan bound (confirming page is empty)", func() {
			pages := []ds.CorrelationAuditPage{}
			for p := 0; p < followup.FollowupTimelineMaxPages; p++ {
				pages = append(pages, fullPage(pageIDs(followup.FollowupTimelinePageLimit, fmt.Sprintf("b%d", p), 0), p))
			}
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: pages}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(followup.FollowupTimelineMaxPages * followup.FollowupTimelinePageLimit))
		})

		It("fails closed when the scan bound is exceeded (the confirming page carries rows)", func() {
			page := ds.CorrelationAuditPage{HasMore: true, PaginationKnown: true, Limit: followup.FollowupTimelinePageLimit}
			for i := 0; i < followup.FollowupTimelinePageLimit; i++ {
				page.Events = append(page.Events, ev(fmt.Sprintf("e-%d", i), terminal.Add(-time.Duration(i+1)*time.Minute), "case-1"))
			}
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit}
			for i := 0; i < followup.FollowupTimelineMaxPages+1; i++ {
				fake.pages = append(fake.pages, page)
			}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			_, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).To(MatchError(followup.ErrFollowupTimelineScanBound))
		})

		It("fails closed when the correlation shrinks between pages (retention purge mid-scan — round-4 AB3 corrected trace)", func() {
			// A purge of an already-scanned row shifts retained rows into
			// read windows where they are silently skipped — dedup only
			// discards. The decreasing Total is the only observable: counts
			// are monotone under inserts, so a shrink means deletion.
			p0 := fullPage(pageIDs(followup.FollowupTimelinePageLimit, "a", 0), 0)
			p0.Total = 201
			p1 := fullPage([]string{"oldest"}, 1)
			p1.Total = 200 // one row was purged between the two fetches
			p1.HasMore = false
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{p0, p1}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			_, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).To(MatchError(followup.ErrFollowupTimelineShrankMidScan),
				"a mid-scan deletion must fail closed, never assemble an incomplete as-of-terminal snapshot")
		})

		It("fails closed when pagination metadata is untrustworthy", func() {
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{{
				Events: []ds.CorrelationAuditEvent{ev("a", terminal.Add(-time.Minute), "case-1")}, Total: 0, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: false,
			}}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			_, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).To(MatchError(followup.ErrFollowupTimelinePaginationUnknown))
		})

		It("sees a deterministic snapshot regardless of newer inserts (repeated query)", func() {
			older := ev("old-1", terminal.Add(-time.Minute), "case-1")
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{
				{Events: []ds.CorrelationAuditEvent{older}, Total: 1, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true},
			}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			first, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())

			// A post-terminal insert lands on page 1; the accumulated
			// in-window snapshot must not change.
			fake.pages[0].Events = append([]ds.CorrelationAuditEvent{ev("new-late", terminal.Add(time.Hour), "case-1")}, fake.pages[0].Events...)
			second, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(second).To(Equal(first))
		})
	})

	Describe("A8: whole-correlation case isolation", func() {
		It("refuses a correlation spanning two case refs (fail-closed, no assembly)", func() {
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{
				{Events: []ds.CorrelationAuditEvent{ev("a", terminal.Add(-time.Minute), "case-1"), ev("b", terminal.Add(-2*time.Minute), "case-2")}, Total: 2, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true},
			}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			_, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).To(MatchError(followup.ErrFollowupTimelineCaseConflict))
		})

		It("assembles a single-case correlation normally", func() {
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{
				{Events: []ds.CorrelationAuditEvent{ev("a", terminal.Add(-time.Minute), "case-1"), ev("b", terminal.Add(-2*time.Minute), "case-1")}, Total: 2, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true},
			}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(2))
		})

		It("excludes a CaseRef equal to the correlation id before the uniqueness check (resolveCase parity, round-4 AB4)", func() {
			// The console's #2749 read accepts this shape; the follow-up
			// timeline must not refuse what the console accepts.
			selfRef := ev("a", terminal.Add(-time.Minute), "rr-1") // CaseRef == correlation id
			linked := ev("b", terminal.Add(-2*time.Minute), "case-x")
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{
				{Events: []ds.CorrelationAuditEvent{selfRef, linked}, Total: 2, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true},
			}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(2), "the self-referencing ref is the correlation's own id, not a second case")
		})

		It("still fails closed when a self-referencing ref accompanies two distinct linked cases", func() {
			events := []ds.CorrelationAuditEvent{
				ev("a", terminal.Add(-time.Minute), "rr-1"),
				ev("b", terminal.Add(-2*time.Minute), "case-x"),
				ev("c", terminal.Add(-3*time.Minute), "case-y"),
			}
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{
				{Events: events, Total: 3, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true},
			}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			_, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).To(MatchError(followup.ErrFollowupTimelineCaseConflict))
		})
		It("excludes the follow-up class's own Q&A events from the assembled context (prefix match covers the persisted apifrontend. prefix)", func() {
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{{
				Events: []ds.CorrelationAuditEvent{
					ev("a", terminal.Add(-time.Minute), "case-1"),
					{EventID: "q1", Timestamp: terminal.Add(-30 * time.Second), EventType: "apifrontend.followup.query_received", Action: "query", Outcome: "success"},
					{EventID: "q2", Timestamp: terminal.Add(-20 * time.Second), EventType: "apifrontend.followup.answer_delivered", Action: "answer", Outcome: "success"},
				},
				Total: 3, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true,
			}}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(1), "only the non-followup event assembles")
			Expect(events[0].EventType).To(Equal("workflow.executed"))
		})

		It("does not exclude other services' followup-prefixed types (exact-prefix match only)", func() {
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, pages: []ds.CorrelationAuditPage{{
				Events: []ds.CorrelationAuditEvent{
					{EventID: "c1", Timestamp: terminal.Add(-time.Minute), EventType: "apifrontend.console.followup_hint", Action: "read", Outcome: "success"},
					{EventID: "k1", Timestamp: terminal.Add(-30 * time.Second), EventType: "kubernaut_agent.followup_note", Action: "note", Outcome: "success"},
				},
				Total: 2, Limit: 200, Offset: 0, HasMore: false, PaginationKnown: true,
			}}}
			adapter = followup.NewCorrelationFollowupTimeline(fake)

			events, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).NotTo(HaveOccurred())
			Expect(events).To(HaveLen(2), "foreign followup-prefixed types are NOT excluded — only apifrontend.followup.* is")
		})
	})

	Describe("query error propagation", func() {
		It("wraps the underlying DS error", func() {
			fake := &fakeTimelineDS{pageLimit: followup.FollowupTimelinePageLimit, queryErr: errors.New("boom")}
			adapter = followup.NewCorrelationFollowupTimeline(fake)
			_, err := adapter.FollowupTimeline(context.Background(), "rr-1", terminal)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("query correlation audit events"))
		})
	})
})
