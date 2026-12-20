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
	"strings"
	"time"

	"github.com/jordigilh/kubernaut/test/shared/logschema"
	. "github.com/onsi/gomega"
)

// ExpectJourney waits for each object to reach message and checks every captured
// line mentioning the object or its RR, independently of the field under test.
func (c *Capture) ExpectJourney(service string, objects map[string]string, message string) {
	Expect(objects).NotTo(BeEmpty())
	Eventually(func(g Gomega) {
		seen := map[string]bool{}
		for _, line := range logschema.Lines(c.String()) {
			event, err := logschema.Decode(line)
			g.Expect(err).NotTo(HaveOccurred())
			for object, rr := range objects {
				child := mentions(event, object)
				if !child && !mentions(event, rr) {
					continue
				}
				g.Expect(logschema.CheckLine(line, service)).To(Succeed())
				switch event["message"] {
				case "Reconciler error", "Reconciling SignalProcessing", "AIAnalysis lookup failed":
					g.Expect(event).NotTo(HaveKey("correlation_id"), line)
				default:
					g.Expect(event).To(HaveKeyWithValue("correlation_id", rr), line)
					g.Expect(event).NotTo(HaveKey("correlationID"), line)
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

func mentions(value any, name string) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, name)
	case map[string]any:
		for key, field := range v {
			if key == "correlation_id" {
				continue
			}
			if mentions(field, name) {
				return true
			}
		}
	case []any:
		for _, field := range v {
			if mentions(field, name) {
				return true
			}
		}
	}
	return false
}
