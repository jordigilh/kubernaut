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

package tools_test

import (
	"context"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	mcptools "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp/tools"
)

// Browser-safe cancellation for abandoned interactive investigations
// (#2370, BR-INTERACTIVE-005 / BR-API-022; FedRAMP AC-12/AC-6, OWASP ASVS
// V3).
//
// The console fires the cancel from pagehide/beforeunload through AF's
// browser-safe endpoint, which delegates to action=cancel here. These
// specs pin the KA-side halves of that contract that
// cancel_lifecycle_test.go's UT-KA-2370-001/002 (typed not_found on the
// no-active-driver path) do not cover: the repeat-cancel wire behavior AF
// maps to the idempotent 200, and the no-state-change guarantee on
// wrong-user rejection.
var _ = Describe("UT-KA-2370: browser-safe cancellation contract", func() {
	Describe("UT-KA-2370-003: repeated cancel after a successful cancel", func() {
		It("releases exactly once and answers the retry from committed-cancel evidence (AVNb9)", func() {
			sessionMgr := &mockSessionManager{
				getDriverResult: &mcpinternal.InteractiveSession{
					SessionID:     "sess-2370-repeat",
					CorrelationID: "rr-2370-repeat",
					ActingUser:    mcpinternal.UserInfo{Username: "alice"},
				},
				isActive: true,
			}

			tool := mcptools.NewInvestigateTool(sessionMgr, &mockInvestigatorRunner{}, &mockContextReconstructor{}, mcptools.NopAutonomousManager{})
			alice := mcpinternal.UserInfo{Username: "alice"}

			out, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID: "rr-2370-repeat", Action: mcptools.ActionCancel,
			}, alice)
			Expect(err).NotTo(HaveOccurred())
			Expect(out.Status).To(Equal("cancelled"))
			Expect(sessionMgr.releaseCount()).To(Equal(1))

			// The unload path may re-send the cancel after KA's reply was
			// lost in transport: no active driver remains, but the
			// committed-cancel evidence answers the retry with the
			// idempotent success carrying the original session identity —
			// the authoritative signal AF's retry finalizes on.
			sessionMgr.isActive = false
			out2, err2 := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID: "rr-2370-repeat", Action: mcptools.ActionCancel,
			}, alice)
			Expect(err2).NotTo(HaveOccurred(), "a committed cancel answers retries with success, not an error")
			Expect(out2.Status).To(Equal("cancelled"))
			Expect(out2.SessionID).To(Equal("sess-2370-repeat"))
			Expect(sessionMgr.releaseCount()).To(Equal(1), "no second release may occur")
		})

		It("returns typed not_found when no cancel was ever committed (expiry, another driver)", func() {
			sessionMgr := &mockSessionManager{isActive: false}

			tool := mcptools.NewInvestigateTool(sessionMgr, &mockInvestigatorRunner{}, &mockContextReconstructor{}, mcptools.NopAutonomousManager{})
			_, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID: "rr-2370-never", Action: mcptools.ActionCancel,
			}, mcpinternal.UserInfo{Username: "alice"})
			Expect(err).To(HaveOccurred())
			var mcpErr *mcptools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeTrue())
			Expect(mcpErr.Code).To(Equal("not_found"),
				"without committed-cancel evidence the investigation's own terminal record stands")
		})
	})

	Describe("UT-KA-2370-004: wrong-user cancel of an active session changes nothing", func() {
		It("returns session_active and performs no release (SEC-CRIT-01, AC-6)", func() {
			sessionMgr := &mockSessionManager{
				isActive: true,
				getDriverResult: &mcpinternal.InteractiveSession{
					SessionID:     "sess-2370-wronguser",
					CorrelationID: "rr-2370-wronguser",
					ActingUser:    mcpinternal.UserInfo{Username: "alice"},
				},
			}

			tool := mcptools.NewInvestigateTool(sessionMgr, &mockInvestigatorRunner{}, &mockContextReconstructor{}, mcptools.NopAutonomousManager{})
			_, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID: "rr-2370-wronguser", Action: mcptools.ActionCancel,
			}, mcpinternal.UserInfo{Username: "mallory"})
			Expect(err).To(HaveOccurred())
			var mcpErr *mcptools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeTrue())
			Expect(mcpErr.Code).To(Equal("session_active"))
			Expect(sessionMgr.releaseCount()).To(Equal(0), "wrong-user cancel must not change session state")
			Expect(sessionMgr.releasedReason).To(BeEmpty())
		})
	})

	Describe("UT-KA-2370-006: cancel distinguishes clean expiry from failed expiry cleanup (CodeRabbit F6)", func() {
		It("propagates an expiry-cleanup failure instead of returning not_found", func() {
			expiryErr := fmt.Errorf("%w; %w: %w",
				mcpinternal.ErrSessionExpired,
				mcpinternal.ErrExpiryCleanupFailed,
				errors.New("delete lease for session: etcd unavailable"))
			sessionMgr := &mockSessionManager{isActive: true, getDriverErr: expiryErr}

			tool := mcptools.NewInvestigateTool(sessionMgr, &mockInvestigatorRunner{}, &mockContextReconstructor{}, mcptools.NopAutonomousManager{})
			_, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID: "rr-2370-cleanup-failed", Action: mcptools.ActionCancel,
			}, mcpinternal.UserInfo{Username: "alice"})

			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, mcpinternal.ErrExpiryCleanupFailed)).To(BeTrue(),
				"a failed cleanup (driver still registered) must surface as an error")
			var mcpErr *mcptools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeFalse(),
				"the cleanup failure must NOT be the typed not_found the AF route maps to idempotent success")
			Expect(sessionMgr.releaseCount()).To(Equal(0))
		})

		It("maps a clean expiry to the typed not_found idempotent result", func() {
			sessionMgr := &mockSessionManager{isActive: true, getDriverErr: mcpinternal.ErrSessionExpired}

			tool := mcptools.NewInvestigateTool(sessionMgr, &mockInvestigatorRunner{}, &mockContextReconstructor{}, mcptools.NopAutonomousManager{})
			_, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID: "rr-2370-clean-expiry", Action: mcptools.ActionCancel,
			}, mcpinternal.UserInfo{Username: "alice"})

			Expect(err).To(HaveOccurred())
			var mcpErr *mcptools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeTrue())
			Expect(mcpErr.Code).To(Equal("not_found"),
				"a cleanly expired session is the safe idempotent result")
		})
	})
})
