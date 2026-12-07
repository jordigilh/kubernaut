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

package severity_test

import (
	"context"
	"errors"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	prom "github.com/jordigilh/kubernaut/pkg/apifrontend/prometheus"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/severity"
)

// UT-AF-2799-001..002 (issue #2799, forked from #2787; run 47735398055
// mechanism 2, BR-AUDIT-005). IDs live in the #2799 namespace: UT-AF-2787-001..006
// are owned by the scope-retry specs in pkg/apifrontend/tools/scope_retry_2787_test.go.
// the terminal 'no correlated alert or rule' triage failure is
// wire-identical whether every Prometheus query succeeded with no matching
// evidence (federation propagation lag) or a rules transport failure
// silently skipped Tier 1.5 and Tier 2. The failed-triage audit event
// must carry the discriminator: tiers_eligible, rules_fetched, and
// transport_failures. These specs pin all three values in both regimes.
//
// Controls: FedRAMP AU-3 (audit record content), SOC2 CC7.2 (failure
// class reconstructable from the audit trail alone), OWASP ASVS V7.3
// (transport_failures redacted — no endpoint/token material in persisted
// audit detail).
var _ = Describe("#2787: triage-failed audit event carries the transport-vs-evidence discriminator", func() {
	var spy *triageAuditSpy

	triageInput := severity.TriageInput{
		Namespace:   "prod",
		Kind:        "Deployment",
		Name:        "web",
		Description: "errors",
		Labels:      map[string]string{"namespace": "prod"},
	}

	BeforeEach(func() {
		spy = &triageAuditSpy{}
	})

	// The LLM double is inert by construction: with no rule evidence
	// runTier2 returns before the LLM is consulted, so both regimes
	// terminate in ErrSeverityUndetermined from empty evidence.
	triageCtx := func(ctx context.Context, prom *mockPromClient) error {
		triager := severity.NewTriager(prom, &mockLLM{}, severity.Config{
			Enabled:           true,
			MaxQueriesPerCall: 10,
			MaxRulesEvaluated: 100,
			CacheTTLSeconds:   30,
			LLMConfidence:     0.7,
		}, logr.Discard(), severity.WithAuditor(spy))
		_, err := triager.Triage(ctx, triageInput)
		return err
	}

	triage := func(prom *mockPromClient) error {
		return triageCtx(context.Background(), prom)
	}

	failedEvent := func() *audit.Event {
		events := spy.eventsByType(audit.EventSeverityTriageFailed)
		Expect(events).To(HaveLen(1), "expected exactly one severity_triage.failed event")
		return events[0]
	}

	It("UT-AF-2799-001: healthy transport records rules_fetched=true and full tier eligibility", func() {
		// Queries succeed but nothing matches: the federation-lag regime.
		prom := &mockPromClient{}
		err := triage(prom)
		Expect(err).To(HaveOccurred())
		Expect(prom.rulesCallCount).To(Equal(1),
			"exactly the pipeline's own fetch — no preliminary diagnostic probe")

		event := failedEvent()
		Expect(event.Detail).To(HaveKeyWithValue("tiers_eligible", "tier1,tier15,tier2"),
			"a responsive rules endpoint makes all three tiers eligible")
		Expect(event.Detail).To(HaveKeyWithValue("rules_fetched", "true"))
		Expect(event.Detail).To(HaveKeyWithValue("transport_failures", ""),
			"no transport failure: this is the evidence-absent (lag) class, not a transport fault")
	})

	It("UT-AF-2799-002: a rules transport failure names its class and drops tier eligibility", func() {
		// Both legs fail. runTier1 logs and continues on a GetAlerts error,
		// so the terminal failure is still ErrSeverityUndetermined — the
		// rules leg must be named in transport_failures to distinguish this
		// from the lag regime.
		prom := &mockPromClient{
			alertsErr: context.DeadlineExceeded,
			rulesErr:  context.DeadlineExceeded,
		}
		err := triage(prom)
		Expect(err).To(HaveOccurred())
		Expect(prom.rulesCallCount).To(Equal(1),
			"exactly the pipeline's own fetch — no preliminary diagnostic probe")

		event := failedEvent()
		Expect(event.Detail).To(HaveKeyWithValue("rules_fetched", "false"))
		Expect(event.Detail).To(HaveKeyWithValue("tiers_eligible", "tier1"),
			"only tier 1 is eligible when the rules endpoint does not answer")
		Expect(event.Detail).To(HaveKeyWithValue("transport_failures", "rules:deadline"),
			"the failure class is allowlisted, never raw error text")
	})

	It("UT-AF-2799-003: a canceled context before the pipeline records no rules fetch, not a failure", func() {
		// #2787 CodeRabbit remediation: the pipeline never reached its rules
		// fetch, so the audit event must state that — never a probe result
		// and never a transport failure that did not occur.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		prom := &mockPromClient{}
		err := triageCtx(ctx, prom)
		Expect(err).To(HaveOccurred())
		Expect(prom.rulesCallCount).To(Equal(0),
			"the pipeline returned before any rules request")

		event := failedEvent()
		Expect(event.Detail).To(HaveKeyWithValue("rules_fetched", "not_attempted"),
			"the pipeline never asked for rules: not a fetch failure")
		Expect(event.Detail).To(HaveKeyWithValue("tiers_eligible", "unknown"),
			"eligibility is unknown when nothing ran — never conflated with tier1 (endpoint-down class)")
		Expect(event.Detail).To(HaveKeyWithValue("transport_failures", ""),
			"no transport failure occurred")
	})

	It("UT-AF-2799-004: a Tier-1 short-circuit into undetermined records no rules fetch", func() {
		// A firing alert matches the namespace but carries no usable
		// severity label: runTier1 returns done with an empty severity and
		// the pipeline terminates undetermined BEFORE the rules fetch —
		// rules_fetched must be not_attempted, not the probe's stale fetch.
		prom := &mockPromClient{
			alerts: []prom.Alert{{
				State:  "firing",
				Labels: map[string]string{"namespace": "prod", "alertname": "NoSeverityLabel"},
			}},
		}
		err := triage(prom)
		Expect(err).To(HaveOccurred())
		Expect(prom.rulesCallCount).To(Equal(0),
			"Tier 1 short-circuited before any rules request")

		event := failedEvent()
		Expect(event.Detail).To(HaveKeyWithValue("rules_fetched", "not_attempted"),
			"Tier 1 short-circuited before the rules fetch")
		Expect(event.Detail).To(HaveKeyWithValue("tiers_eligible", "unknown"))
		Expect(event.Detail).To(HaveKeyWithValue("transport_failures", ""))
	})

	It("UT-AF-2799-007: credential-bearing endpoint error text never reaches transport_failures", func() {
		// CodeRabbit security finding on #2800: a misbehaving rules endpoint
		// can echo credentials in its API error envelope; RedactError does
		// not strip token=value or Basic-credential text. The audit field
		// must carry the allowlisted class only — never relayed error text.
		prom := &mockPromClient{
			rulesErr: errors.New(`rules API error: authentication failed: token=opaqueSecret123 for basicuser:basicpass@example.com`),
		}
		err := triage(prom)
		Expect(err).To(HaveOccurred())

		event := failedEvent()
		Expect(event.Detail).To(HaveKeyWithValue("transport_failures", "rules:failed"),
			"the allowlisted class, never raw error text")
		Expect(event.Detail["transport_failures"]).NotTo(ContainSubstring("opaqueSecret123"),
			"opaque token material must not reach the audit trail")
		Expect(event.Detail["transport_failures"]).NotTo(ContainSubstring("basicpass"),
			"Basic-credential material must not reach the audit trail")
	})

	It("UT-AF-2799-008: a production-shaped redacted error still classifies by its text", func() {
		// The prom client's redactErr rewrites errors via errors.New,
		// destroying wrap chains — errors.Is is dead on real client errors.
		// The substring fallback is the branch production executes; pin it
		// with the production shape (URL already redacted by RedactError).
		prom := &mockPromClient{
			rulesErr: errors.New("querying rules: Get [URL_REDACTED]: context deadline exceeded"),
		}
		err := triage(prom)
		Expect(err).To(HaveOccurred())

		event := failedEvent()
		Expect(event.Detail).To(HaveKeyWithValue("transport_failures", "rules:deadline"),
			"the unwrappable production error shape must classify as deadline, not the generic class")
	})
})
