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

package authwebhook

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	audit "github.com/jordigilh/kubernaut/pkg/audit"
)

// UT-AW-2851-034 (CodeRabbit #2851, comment 4922874532 / plan item C1): the
// admission audit budget must stay strictly below the apiserver webhook
// deadline. admissionAuditCtx derives its budget as
// AdmissionWebhookDeadline - auditWebhookResponseMargin; nothing fails if
// that margin were ever set to 0 or negative — this pin does.
//
// BR-AUDIT-005 / ADR-032: a budget ≥ the deadline would let a buffer-full
// admission wait consume the whole webhook window, converting backpressure
// into webhook timeouts (#2769 wedge precedent).
// NOTE: this file lives in package `authwebhook` (internal) to pin the
// unexported auditWebhookResponseMargin; it registers into the same Ginkgo
// suite as suite_test.go (package authwebhook_test).
var _ = Describe("admission audit budget pin (Issue #2844, CodeRabbit #2851)", func() {
	It("UT-AW-2851-034: reserves a positive response margin below the admission webhook deadline", func() {
		budget := audit.AdmissionWebhookDeadline - auditWebhookResponseMargin
		Expect(budget).To(BeNumerically(">", 0),
			"the budget must be positive: a non-positive margin breaks the derivation")
		Expect(budget).To(BeNumerically("<", audit.AdmissionWebhookDeadline),
			"the audit-store portion must leave response margin inside the webhook deadline")
		Expect(audit.DefaultAdmissionWaitLimit).To(BeNumerically("<=", budget),
			"the default admission wait must fit inside the budget (defense-in-depth, not a behavior change)")
		Expect(auditWebhookResponseMargin).To(BeNumerically(">=", 500*time.Millisecond),
			"the reserved margin must be non-trivial so the handler can still respond")
	})
})
