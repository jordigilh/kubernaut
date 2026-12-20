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

// #2814: ForceCancelByRemediationID must thread a curated cancel reason into
// both the TerminalSnapshot (so the AgentSession CRD status records WHY the
// session died) and the SessionCancelled audit event (FedRAMP AU-3: content of
// audit records; the kubernaut-agent AUDIT_EVENT_CATALOG.md already documents a
// `reason` payload field for aiagent.session.cancelled). Without this, the
// force-cancel terminal write lands as a sparse Cancelled status
// [completedAt, interactive, phase, sessionID] and postmortems need the owning
// RemediationRequest plus agent logs to reconstruct the cause (SOC2 CC7.2 gap).
package session_test

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

var _ = Describe("BR-AA-KA-065.11 / #2814: ForceCancelByRemediationID cancel-reason threading", func() {
	var store *session.Store
	var mgr *session.Manager
	var hooks *terminalHookRecorder

	BeforeEach(func() {
		store = session.NewStore(30 * time.Minute)
		mgr = session.NewManager(store, logr.Discard(), nil, nil)
		hooks = &terminalHookRecorder{}
		mgr.SetTerminalHook(hooks.record)
	})

	startBlocking := func(rrID string) string {
		id, err := mgr.StartInvestigation(context.Background(), func(ctx context.Context) (*katypes.InvestigationResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, map[string]string{"remediation_id": rrID})
		Expect(err).NotTo(HaveOccurred())
		// Exit path for the blocked investigation goroutine even when
		// assertions fail mid-example (CodeRabbit: every goroutine needs an
		// exit path; Shutdown alone skips non-terminal sessions).
		DeferCleanup(func() {
			_, _ = mgr.ForceCancelByRemediationID(rrID, "")
		})
		Eventually(func() session.Status {
			s, _ := mgr.GetSession(id)
			if s == nil {
				return ""
			}
			return s.Status
		}, 2*time.Second, 20*time.Millisecond).Should(Equal(session.StatusRunning))
		return id
	}

	Describe("UT-KA-2814-001: the cancel reason reaches the TerminalSnapshot", func() {
		It("should carry the curated reason on the StatusCancelled snapshot", func() {
			const reason = "investigation exceeded its TimesOutAt deadline"
			startBlocking("rr-2814-001")

			_, ferr := mgr.ForceCancelByRemediationID("rr-2814-001", reason)
			Expect(ferr).To(Succeed())

			calls := hooks.Calls()
			Expect(calls).To(HaveLen(1))
			Expect(calls[0].Status).To(Equal(session.StatusCancelled))
			Expect(calls[0].CancelReason).To(Equal(reason),
				"#2814: the terminal hook must receive WHY the session was force-cancelled so the AgentSession status can record it")
		})

		It("should leave CancelReason empty for an operator-initiated cancel (no reason given)", func() {
			startBlocking("rr-2814-002")

			_, ferr := mgr.ForceCancelByRemediationID("rr-2814-002", "")
			Expect(ferr).To(Succeed())

			calls := hooks.Calls()
			Expect(calls).To(HaveLen(1))
			Expect(calls[0].CancelReason).To(BeEmpty(),
				"an explicit operator cancel has no failure cause to record; existing sparse-status behavior is preserved")
		})
	})

	Describe("UT-KA-2814-002: emits the cancel reason in the SessionCancelled audit event (FedRAMP AU-3, SOC2 CC7.2)", func() {
		It("should record the reason in the audit event data", func() {
			auditSpy := &spyAuditStore{}
			mgr = session.NewManager(store, logr.Discard(), auditSpy, nil)
			mgr.SetTerminalHook(hooks.record)
			const reason = "investigation exceeded its TimesOutAt deadline"
			startBlocking("rr-2814-003")

			_, ferr := mgr.ForceCancelByRemediationID("rr-2814-003", reason)
			Expect(ferr).To(Succeed())

			var cancelled *audit.AuditEvent
			for _, e := range auditSpy.Events() {
				if e.EventType == audit.EventTypeSessionCancelled && e.CorrelationID == "rr-2814-003" {
					cancelled = e
				}
			}
			Expect(cancelled).NotTo(BeNil(),
				"ForceCancelByRemediationID must emit a SessionCancelled audit event")
			Expect(cancelled.Data).To(HaveKeyWithValue("reason", reason),
				"AU-3: the aiagent.session.cancelled audit event must carry the curated reason its catalog documents")
		})
	})

	Describe("UT-KA-2814-004: every sibling session sharing the remediation_id receives the cancel reason", func() {
		It("should carry the reason on each sibling's StatusCancelled snapshot", func() {
			// Mirrors UT-KA-2170-001's multi-sibling semantics, but proving
			// the reason threads to BOTH -- a sibling dropped mid-loop would
			// leave one sparse Cancelled status (#2814 half-fixed).
			startBlocking("rr-2814-004")
			startBlocking("rr-2814-004")
			const reason = "investigation exceeded its TimesOutAt deadline"

			_, ferr := mgr.ForceCancelByRemediationID("rr-2814-004", reason)
			Expect(ferr).To(Succeed())

			calls := hooks.Calls()
			Expect(calls).To(HaveLen(2),
				"both sibling sessions sharing the remediation_id must be force-cancelled")
			for _, snap := range calls {
				Expect(snap.Status).To(Equal(session.StatusCancelled))
				Expect(snap.CancelReason).To(Equal(reason),
					"#2814: every force-cancelled sibling's terminal snapshot must carry the cause")
			}
		})
	})

	Describe("UT-KA-2814-007: ForceCancelByRemediationID returns the commit-time capture for the fallback (#2896 finding 1)", func() {
		It("should return each cancelled session's ID and the result captured at the cancellation commit", func() {
			// The direct timeout fallback must use THIS capture rather than a
			// pre-cancel store lookup: the worker can commit classified
			// evidence in the window between the lookup and the cancel, and
			// can replace the stored result after the cancel via
			// storePartialResult. The capture under the cancellation lock is
			// the authoritative commit-time snapshot.
			id := startBlocking("rr-2814-010")
			Expect(store.Update(id, session.StatusUserDriving, &katypes.InvestigationResult{
				RCASummary: "hold",
				EvidenceStatus: &katypes.EvidenceStatus{
					Version: "1",
					Source:  katypes.EvidenceSourceMCP,
					Outcome: katypes.EvidenceOutcomeSuccess,
				},
			}, nil)).To(Succeed())

			cancelled, err := mgr.ForceCancelByRemediationID("rr-2814-010", "investigation exceeded its TimesOutAt deadline")
			Expect(err).NotTo(HaveOccurred())
			Expect(cancelled).To(HaveLen(1))
			Expect(cancelled[0].SessionID).To(Equal(id))
			Expect(cancelled[0].Result).NotTo(BeNil())
			Expect(cancelled[0].Result.EvidenceStatus).NotTo(BeNil(),
				"the capture must carry the commit-time evidence classification for the fallback")
		})

		It("should return one capture per sibling session", func() {
			idA := startBlocking("rr-2814-011")
			idB := startBlocking("rr-2814-011")
			Expect(store.Update(idB, session.StatusUserDriving, &katypes.InvestigationResult{
				RCASummary: "sibling b",
			}, nil)).To(Succeed())

			cancelled, err := mgr.ForceCancelByRemediationID("rr-2814-011", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(cancelled).To(HaveLen(2))
			byID := map[string]*katypes.InvestigationResult{}
			for _, c := range cancelled {
				byID[c.SessionID] = c.Result
			}
			Expect(byID).To(HaveKey(idA))
			Expect(byID).To(HaveKey(idB))
			Expect(byID[idB]).NotTo(BeNil(),
				"each sibling's capture carries its own commit-time result, keyed by SessionID so the fallback can match its attempt")
			Expect(byID[idA]).To(BeNil(),
				"a session with no committed result captures nil, never another sibling's result")
		})
	})

	Describe("UT-KA-2814-006: operator cancellation (terminateSession) preserves the committed evidence classification", func() {
		It("should carry the stored EvidenceStatus on the Cancelled snapshot without a CancelReason", func() {
			// CodeRabbit e14b0cf52 review: terminateSession is the
			// cancellation owner for operator-initiated cancels and, with
			// publishCommittedOutcome staying silent on Cancelled, the sole
			// publisher in the success-vs-cancel race -- it must carry the
			// stored result's classification (no reason: operator action).
			store := session.NewStore(30 * time.Minute)
			mgr := session.NewManager(store, logr.Discard(), nil, nil)
			hooks := &terminalHookRecorder{}
			mgr.SetTerminalHook(hooks.record)

			id, err := mgr.StartInvestigation(context.Background(), func(ctx context.Context) (*katypes.InvestigationResult, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}, map[string]string{"remediation_id": "rr-2814-009"})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _, _ = mgr.ForceCancelByRemediationID("rr-2814-009", "") })
			Eventually(func() session.Status {
				s, _ := mgr.GetSession(id)
				if s == nil {
					return ""
				}
				return s.Status
			}, "2s", "10ms").Should(Equal(session.StatusRunning))
			Expect(store.Update(id, session.StatusUserDriving, &katypes.InvestigationResult{
				RCASummary: "hold",
				EvidenceStatus: &katypes.EvidenceStatus{
					Version: "1",
					Source:  katypes.EvidenceSourceMCP,
					Outcome: katypes.EvidenceOutcomeSuccess,
				},
			}, nil)).To(Succeed())

			Expect(mgr.CancelInvestigation(id)).To(Succeed())

			calls := hooks.Calls()
			Expect(calls).To(HaveLen(1))
			Expect(calls[0].Status).To(Equal(session.StatusCancelled))
			Expect(calls[0].CancelReason).To(BeEmpty(),
				"an operator-initiated cancel carries no failure cause; the sparse-status reason behavior is preserved")
			Expect(calls[0].EvidenceStatus).NotTo(BeNil(),
				"the operator-cancel snapshot must preserve the committed evidence classification")
		})
	})
})
