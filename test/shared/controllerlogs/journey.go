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

package controllerlogs

import (
	"time"

	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
	. "github.com/onsi/gomega"
)

// ExpectJourney waits for each object to reach message and checks every captured
// line identifying the object or its RR, independently of the field under test.
func (c *Capture) ExpectJourney(service string, objects map[string]string, message string) {
	Expect(objects).NotTo(BeEmpty())
	Eventually(func(g Gomega) {
		seen := map[string]bool{}
		for _, line := range logschema.Lines(c.String()) {
			event, err := logschema.Decode(line)
			g.Expect(err).NotTo(HaveOccurred())
			for object, rr := range objects {
				child := mentions(event, object)
				// AA also logs the AgentSession name on its own and passes
				// that name as the session ID for the submit audit.
				session := service == kubelog.ServiceAIAnalysis &&
					(event["agentSession"] == "as-"+rr || event["sessionID"] == "as-"+rr)
				if !child && !session && !mentions(event, rr) {
					continue
				}
				g.Expect(logschema.CheckLine(line, service)).To(Succeed())
				g.Expect(event).NotTo(HaveKey("correlationID"), line)
				g.Expect(event).NotTo(HaveKey("parentRRName"), line)
				switch event["message"] {
				case "Reconciler error", "Reconciling SignalProcessing", "AIAnalysis lookup failed":
					g.Expect(event).NotTo(HaveKey("correlation_id"), line)
				default:
					g.Expect(event).To(HaveKeyWithValue("correlation_id", rr), line)
					if child && event["message"] == message {
						seen[object] = true
					}
				}
			}
		}
		for object := range objects {
			g.Expect(seen).To(HaveKey(object), "missing %q for %s", message, object)
		}
	}, 30*time.Second, 100*time.Millisecond).Should(Succeed())
}

// Check framework identities and the fields emitted by the handlers themselves.
// A handler that reverts to a stored logger loses the framework's name field.
func mentions(event map[string]any, name string) bool {
	for _, key := range []string{
		"name", "object", "remediationRequest", "RemediationRequest", "remediationRequestRef", "rr", "rrName",
		"SignalProcessing", "signalProcessing", "signal_name", "sp", "spName",
		"AIAnalysis", "aianalysis", "analysis", "analysis_name", "agentSession",
		"parentRRName", "correlationID",
	} {
		switch ref := event[key].(type) {
		case string:
			if ref == name {
				return true
			}
		case map[string]any:
			if ref["name"] == name {
				return true
			}
		}
	}
	return false
}
