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

package controller

// Issue #2833 review finding #1 (BLOCKER) regression guard: the steady-state
// terminal completion (EA durably in Assessing from an EARLIER reconcile —
// the production norm when components span reconciles) must emit its own
// effectiveness.phase.transitioned (Assessing -> Completed/Failed), and the
// single-reconcile deferred path must NOT emit a second event for one commit.
// BR-AUDIT-005 / SOC2 CC7.2: without the steady-state emission the lifecycle
// trajectory is broken after EA CR cleanup for the most common completion.

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("terminalTransitionEmitFrom (BR-AUDIT-005, CC7.2 — steady-state terminal emission)", func() {
	It("UT-EM-2833-005: steady-state completion (no pending transition) emits from the durable pre-terminal phase", func() {
		from, emit := terminalTransitionEmitFrom(false, "Assessing")

		Expect(emit).To(BeTrue(),
			"BUSINESS OUTCOME: an EA that was durably Assessing before Step 8 completed it in this reconcile MUST record the Assessing->Completed transition — the projection's lifecycle dimension depends on it after CR cleanup")
		Expect(from).To(Equal("Assessing"),
			"the pre-transition phase is the durably recorded one, carried verbatim (AU-3)")
	})

	It("UT-EM-2833-006: single-reconcile deferred completion does not emit twice for one commit", func() {
		from, emit := terminalTransitionEmitFrom(true, "Assessing")

		Expect(emit).To(BeFalse(),
			"#1597 discipline: the pendingTransition branch already emitted Assessing->terminal for this same committed update; a second event would double-audit one transition")
		Expect(from).To(Equal("Assessing"),
			"the already-emitted event carries this pre-transition phase")
	})
})
