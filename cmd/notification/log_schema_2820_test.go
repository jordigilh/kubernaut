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

package main

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

// Issue #2820 (DD-METRICS-002 v1.7, BR-LOG-001, BR-LOG-004): Notification's
// service lines (delivery services, startup; §6.3 site #17) come from the
// pkg/log logger loadNotificationConfig builds. Its controller-runtime lines
// (ctrl.SetLogger(zap.New(...)), site #3) keep the old keys until PR 2a and
// are not checked here. TestMain ran the real loader once (suite_test.go).
var _ = Describe("Notification service-line logger writes the JSONL schema [Issue #2820]", func() {
	It("IT-NOT-2820-001 [BR-LOG-001, BR-LOG-004]: loadNotificationConfig lines carry the schema with service notification", func() {
		lines := logschema.Lines(notificationStartupOutput)
		// Emitted first: this line passed its own "service","notification"
		// pair before #2820.
		loaded := logschema.FindByMessage(lines, "Configuration loaded successfully (ADR-030)")
		Expect(loaded).To(HaveLen(1), "loadNotificationConfig output:\n%s", notificationStartupOutput)
		Expect(loaded[0]).To(HaveKeyWithValue("log_level", "INFO"))
		for _, line := range lines {
			Expect(logschema.CheckLine(line, kubelog.ServiceNotification)).To(Succeed())
		}
		Expect(notificationStartupOutput).NotTo(ContainSubstring(`"msg":`))
		Expect(notificationStartupOutput).NotTo(ContainSubstring(`"ts":`))
	})
})
