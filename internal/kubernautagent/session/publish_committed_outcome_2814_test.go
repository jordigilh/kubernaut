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

// CodeRabbit round on PR #2883 (manager.go:431): white-box coverage for the
// success-handler's post-commit re-read. If a concurrent timeout
// force-cancel commits StatusCancelled between handleInvestigationSuccess's
// store.Update(UserDriving) and its store.Get re-read, the success handler
// must NOT publish a second, reason-less Cancelled terminal snapshot -- the
// ForceCancelByRemediationID call site that committed the transition fires
// its own hook WITH the curated #2814 reason. A sparse snapshot from this
// path could win the AgentSession terminal write and leave Status.Error empty
// despite the reason-preservation guarantee.
//
// White-box (package session) on purpose: the interleaving is a microsecond
// window inside handleInvestigationSuccess that cannot be driven
// deterministically through the public Manager API; the extracted
// publishCommittedOutcome step is the seam where the decision lives.
package session

import (
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// hookRecorder captures TerminalHook invocations for inspection.
type hookRecorder struct {
	mu    sync.Mutex
	snaps []TerminalSnapshot
}

func (r *hookRecorder) record(snap TerminalSnapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snaps = append(r.snaps, snap)
}

func (r *hookRecorder) Snaps() []TerminalSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]TerminalSnapshot, len(r.snaps))
	copy(cp, r.snaps)
	return cp
}

var _ = ginkgo.Describe("UT-KA-2814-005 / #2814 (CodeRabbit manager.go:431): success re-read must not publish a reason-less Cancelled snapshot", func() {
	ginkgo.It("should skip the hook when the committed status was concurrently forced to Cancelled", func() {
		store := NewStore(30 * time.Minute)
		mgr := NewManager(store, logr.Discard(), nil, nil)
		hooks := &hookRecorder{}
		mgr.SetTerminalHook(hooks.record)

		// Seed a live session and commit it to UserDriving exactly as
		// handleInvestigationSuccess would have just done, with a result
		// carrying an evidence classification (CodeRabbit re-review: the
		// authoritative cancellation snapshot must preserve it).
		id, err := mgr.StartInvestigation(context.Background(), func(ctx context.Context) (*katypes.InvestigationResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, map[string]string{"remediation_id": "rr-2814-005"})
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(func() {
			_, _ = mgr.ForceCancelByRemediationID("rr-2814-005", "")
		})
		Eventually(func() Status {
			s, _ := mgr.GetSession(id)
			if s == nil {
				return ""
			}
			return s.Status
		}, "2s", "10ms").Should(Equal(StatusRunning))
		committed := &katypes.InvestigationResult{
			RCASummary: "hold",
			EvidenceStatus: &katypes.EvidenceStatus{
				Version: "1",
				Source:  katypes.EvidenceSourceMCP,
				Outcome: katypes.EvidenceOutcomeSuccess,
			},
		}
		Expect(store.Update(id, StatusUserDriving, committed, nil)).To(Succeed())

		// The timeout force-cancel wins the interleaving: commits Cancelled
		// WITH the curated reason and fires its own hook.
		_, forceErr := mgr.ForceCancelByRemediationID("rr-2814-005", "investigation exceeded its TimesOutAt deadline")
		Expect(forceErr).To(Succeed())
		Expect(hooks.Snaps()).To(HaveLen(1))
		Expect(hooks.Snaps()[0].CancelReason).NotTo(BeEmpty())
		Expect(hooks.Snaps()[0].EvidenceStatus).NotTo(BeNil(),
			"#2814 re-review: the cancellation owner is the sole publisher, so it must carry the stored result's evidence classification into the terminal snapshot")

		// NOW the success handler's re-read runs (the microsecond-late half
		// of the race). It must not publish another -- reason-less --
		// terminal snapshot for the already-cancelled session.
		mgr.publishCommittedOutcome(id, "rr-2814-005", StatusUserDriving, committed)

		snaps := hooks.Snaps()
		Expect(snaps).To(HaveLen(1),
			"the force-cancel owner already published the Cancelled+reason snapshot; a second, reason-less snapshot from the success handler could win the terminal status write and drop the cause (#2814)")
	})

	ginkgo.It("should still publish when the committed status is the one this handler owns", func() {
		store := NewStore(30 * time.Minute)
		mgr := NewManager(store, logr.Discard(), nil, nil)
		hooks := &hookRecorder{}
		mgr.SetTerminalHook(hooks.record)

		id, err := mgr.StartInvestigation(context.Background(), func(ctx context.Context) (*katypes.InvestigationResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, map[string]string{"remediation_id": "rr-2814-006"})
		Expect(err).NotTo(HaveOccurred())
		// Exit path for the blocked investigation goroutine even when
		// assertions fail (CodeRabbit: every goroutine needs an exit path;
		// Shutdown alone skips UserDriving sessions).
		ginkgo.DeferCleanup(func() {
			_, _ = mgr.ForceCancelByRemediationID("rr-2814-006", "")
		})
		Eventually(func() Status {
			s, _ := mgr.GetSession(id)
			if s == nil {
				return ""
			}
			return s.Status
		}, "2s", "10ms").Should(Equal(StatusRunning))
		Expect(store.Update(id, StatusUserDriving, &katypes.InvestigationResult{RCASummary: "hold"}, nil)).To(Succeed())

		// No concurrent cancellation: the success handler's re-read observes
		// the UserDriving status it just committed and publishes it.
		mgr.publishCommittedOutcome(id, "rr-2814-006", StatusUserDriving, &katypes.InvestigationResult{RCASummary: "hold"})

		snaps := hooks.Snaps()
		Expect(snaps).To(HaveLen(1))
		Expect(snaps[0].Status).To(Equal(StatusUserDriving))
	})
})
