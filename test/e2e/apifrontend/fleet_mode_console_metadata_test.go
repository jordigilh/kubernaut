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

package e2e_test

// E2E-AF-2817-030..032 (kubernaut#2817, scenario 3): pin the RR context and
// status metadata the kubernaut-console client consumes ON THE WIRE, in the
// fleet-mode AF lane where the real triager/registry emit them. These fields
// had zero E2E assertions before (UT-only: UT-AF-1460-006, UT-AF-1959-001/002,
// UT-AF-1426-006/007, UT-AF-1403-009/010).
//
// Contract authority: kubernaut-console e2e/live/contract-compliance.spec.ts
// rows 1-3. Each spec drives the console's own journey on ITS OWN dedicated
// deterministic target (plain grounding, then the structured decision — the
// drive pattern of E2E-AF-FLEET-2462-002) so sibling specs running in
// different ginkgo processes cannot contend on one RR.
//
// Business requirements: BR-API-023 (console banner signal_name contract),
// BR-AUDIT-005 (AU-3 typed artifact + context attribution),
// BR-INTERACTIVE-004 (AC-4 same-conversation binding), SI-10. SOC2: CC7.2.

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kinfra "github.com/jordigilh/kubernaut/test/infrastructure"
)

// consoleThinkingPanelTypes is the exact set of status-event type values the
// kubernaut-console ThinkingPanel mounts DOM entries from
// (e2e/live/contract-compliance.spec.ts row 1). Upstream emitter coverage
// note (#2817 review m5): today launcher event_bridge.go emits
// reasoning/status/output/tool_call_delta among these families. "preflight"
// and "tool_call" have no upstream producer at this revision and
// "tool_call_delta" (a real producer with no console-declared slot) is
// pending console-side confirmation — the assertion is an intersection (at
// least one emitted type in the console set), so the phantom values are
// harmless until the console contract clarifies them.
var consoleThinkingPanelTypes = map[string]bool{
	"preflight": true,
	"reasoning": true,
	"tool_call": true,
	"output":    true,
	"status":    true,
}

var _ = Describe("Console contract metadata on Fleet AF streams (#2817)", Label("e2e", "fleet-mode-af", "issue-2817"), func() {
	var authToken string

	BeforeEach(func() {
		Expect(fleetAFEnabled).To(BeTrue(), "Fleet AF infrastructure must be enabled for Fleet-mode contracts")
		token, err := fetchFleetAFA2AToken()
		Expect(err).NotTo(HaveOccurred(), "Fleet AF SRE Keycloak password token")
		authToken = token
	})

	// groundAndDecide drives the console's two-message journey on one
	// dedicated per-spec target: plain grounding (kubernaut_investigate on
	// the target's deterministic alert), then the structured decision
	// (reconnect -> discover_workflows -> present_decision), both on ONE
	// conversation. Returns BOTH turns' events: RRContext banner metadata and
	// the grounding-turn summary artifact (rr_id/signal_name per #1423/BR-API-023)
	// ride the grounding turn's fresh EventBridge, while the decision
	// artifact (rca/options/summary) rides the second turn's — the two-artifact
	// wire reality the console renders.
	groundAndDecide := func(ctx context.Context, groundingPrompt, decisionPrompt string) (contextID string, groundingEvents, decisionEvents []a2aSSEEvent) {
		contextID = fleetAFUniqueTaskID("ctx-fleet-af-console-meta")

		By("Grounding: plain kubernaut_investigate on the spec's dedicated alert target")
		gResp, err := fleetA2AStream(ctx, authToken,
			a2aMessageStreamWithContext(fleetAFUniqueTaskID("fleet-af-console-meta-ground"), contextID, groundingPrompt))
		Expect(err).NotTo(HaveOccurred(), "the grounding stream must start")
		groundingEvents = readFleetAFEvents(gResp)
		requireFleetAFGroundedInvestigation(ctx, contextID, groundingEvents)
		Expect(gResp.Body.Close()).To(Succeed())

		By("Console-shaped decision: structured reconnect -> discover -> present on the SAME conversation")
		resp, err := fleetA2AStream(ctx, authToken,
			a2aMessageStreamWithContext(fleetAFUniqueTaskID("fleet-af-console-meta-decision"), contextID, decisionPrompt))
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(resp.Header.Get("Content-Type")).To(ContainSubstring("text/event-stream"))
		decisionEvents = readFleetAFEvents(resp)
		Expect(decisionEvents).NotTo(BeEmpty(), "the decision turn must produce stream events")
		return contextID, groundingEvents, decisionEvents
	}

	It("E2E-AF-2817-030: RR context metadata on status events populates the console banner on the same conversation", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		Expect(waitForFleetAFPrometheusRule(ctx, "FleetConsoleMetaGrounding1", kinfra.RuleStateFiring)).To(Succeed())
		// Isolation (#2817): retire only this spec's OWN dedicated-fixture
		// leftovers; shared-target retirement is unsafe under multi-process
		// lane runs.
		retireFleetAFNonTerminalRRs(ctx, "fleet-console-meta-e2e", "fleet-console-meta-target-1")

		contextID, groundingEvents, decisionEvents := groundAndDecide(ctx, "fleet console meta grounding one", "fleet console meta decision one")

		rrID, namespace, target, clusterID, alertName := "", "", "", "", ""
		for _, event := range append(append([]a2aSSEEvent{}, groundingEvents...), decisionEvents...) {
			Expect(event.ContextID).To(Equal(contextID),
				"AC-4: banner metadata must arrive on the SAME conversation that requested the investigation")
			for _, meta := range []map[string]any{event.Metadata, artifactMetaOf(event)} {
				if meta == nil {
					continue
				}
				if id, _ := meta["rr_id"].(string); id != "" {
					rrID = id
				}
				if ns, _ := meta["namespace"].(string); ns != "" {
					namespace = ns
				}
				if t, _ := meta["target"].(string); t != "" {
					target = t
				}
				if c, _ := meta["cluster_id"].(string); c != "" {
					clusterID = c
				}
				if a, _ := meta["alert_name"].(string); a != "" {
					alertName = a
				}
			}
		}

		Expect(rrID).NotTo(BeEmpty(),
			"console row 2: the banner's rr_id is the primary per-run correlation key")
		// r4881549968: unconditional — a regression dropping these fields must
		// fail, not silently skip; the lane proves they arrive populated.
		Expect(namespace).NotTo(BeEmpty(), "banner namespace (fallback target_namespace) must be present")
		Expect(target).NotTo(BeEmpty(), "banner resource (from target, rendered kind/name) must be present")
		// Scenario-3 linked-issues disposition (#2817 CodeRabbit round 2):
		// cluster_id is shown on the wire — the banner's Cluster field is
		// the grounding RR's hub attribution, asserted unconditionally
		// (present AND equal), never a silent conditional.
		Expect(clusterID).NotTo(BeEmpty(),
			"banner Cluster: the fleet lane's grounded RR is hub-attributed; cluster_id must reach the wire")
		Expect(clusterID).To(Equal(hubClusterID),
			"the fleet lane's grounded RR is hub-attributed; the banner Cluster must match")
		Expect(alertName).To(Equal("FleetConsoleMetaGrounding1"),
			"banner Alert must carry the RR's signal name (alert_name <- signal_name)")
	})

	It("E2E-AF-2817-031: a typed status event in the console ThinkingPanel set reaches the client mid-journey", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		Expect(waitForFleetAFPrometheusRule(ctx, "FleetConsoleMetaGrounding2", kinfra.RuleStateFiring)).To(Succeed())
		retireFleetAFNonTerminalRRs(ctx, "fleet-console-meta-e2e", "fleet-console-meta-target-2")

		_, groundingEvents, decisionEvents := groundAndDecide(ctx, "fleet console meta grounding two", "fleet console meta decision two")

		seen := map[string]bool{}
		for _, event := range append(append([]a2aSSEEvent{}, groundingEvents...), decisionEvents...) {
			if t, _ := event.Metadata["type"].(string); consoleThinkingPanelTypes[t] {
				seen[t] = true
			}
		}
		Expect(seen).NotTo(BeEmpty(),
			"console row 1: the ThinkingPanel only mounts DOM entries from type in {preflight, reasoning, tool_call, output, status}")
	})

	It("E2E-AF-2817-032: the investigation_summary DataPart carries the console schema with options and raw-decimal confidence", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		Expect(waitForFleetAFPrometheusRule(ctx, "FleetConsoleMetaGrounding3", kinfra.RuleStateFiring)).To(Succeed())
		retireFleetAFNonTerminalRRs(ctx, "fleet-console-meta-e2e", "fleet-console-meta-target-3")

		contextID, groundingEvents, decisionEvents := groundAndDecide(ctx, "fleet console meta grounding three", "fleet console meta decision three")

		// The grounding turn's summary artifact carries the RR-bound context
		// the console banner uses: session_id (== the RR) and signal_name
		// (BR-API-023). Pinned here because the decision turn's fresh
		// EventBridge does not re-emit them.
		for _, event := range groundingEvents {
			if !fleetAFHasInvestigationSummary(event) {
				continue
			}
			for _, part := range event.Artifact.Parts {
				if len(part.Data) == 0 {
					continue
				}
				var data map[string]any
				if err := json.Unmarshal(part.Data, &data); err != nil {
					continue
				}
				Expect(event.ContextID).To(Equal(contextID))
				Expect(data).To(HaveKey("signal_name"), "BR-API-023: the grounding artifact carries the server-owned signal name")
				Expect(data["signal_name"]).To(Equal("FleetConsoleMetaGrounding3"))
				break
			}
		}

		var summary map[string]any
		decisionSeen := false
		for _, event := range decisionEvents {
			for _, meta := range []map[string]any{event.Metadata, artifactMetaOf(event)} {
				if meta != nil && meta["type"] == "decision" {
					decisionSeen = true
				}
			}
			if summary != nil || !fleetAFHasInvestigationSummary(event) {
				continue
			}
			Expect(event.Artifact.Metadata["schema_version"]).To(Equal("1.0"),
				"console row 3: the summary artifact pins its schema version on the wire")
			for _, part := range event.Artifact.Parts {
				if len(part.Data) == 0 {
					continue
				}
				var data map[string]any
				if err := json.Unmarshal(part.Data, &data); err != nil {
					continue
				}
				Expect(event.ContextID).To(Equal(contextID))
				summary = data
				break
			}
		}
		Expect(decisionSeen).To(BeTrue(),
			"the console-shaped decision event (type=decision) must reach the wire")
		Expect(summary).NotTo(BeNil(), "console row 3: the decision turn must emit the investigation_summary DataPart")

		for _, key := range []string{"session_id", "summary", "rca", "options"} {
			Expect(summary).To(HaveKey(key), "console row 3 schema: %s is required on the decision artifact", key)
		}
		Expect(summary["signal_name"]).To(BeNil(),
			"BR-API-023: signal_name is server-owned and dropped when the decision turn's bridge has no RR signal context — the model's copy never passes through")
		rca, ok := summary["rca"].(map[string]any)
		Expect(ok).To(BeTrue(), "console row 3 schema: rca must be an object")
		if ok {
			for _, key := range []string{"severity", "confidence", "causal_chain", "tool_calls_count", "llm_turns"} {
				Expect(rca).To(HaveKey(key), "console row 3 schema: rca.%s is required (RCAData wire shape)", key)
			}
			// r4881549971: a null or string confidence ("80%") must fail here,
			// not silently skip the range checks.
			conf, confOK := rca["confidence"].(float64)
			Expect(confOK).To(BeTrue(),
				"console contract: RCA confidence must be numeric (raw 0-1 decimal) — null or formatted strings fail")
			if confOK {
				Expect(conf).To(BeNumerically(">=", 0),
					"console contract: RCA confidence is a raw decimal 0-1, never a formatted percentage")
				Expect(conf).To(BeNumerically("<=", 1),
					"console contract: RCA confidence is a raw decimal 0-1, never a formatted percentage")
			}
		}
		options, _ := summary["options"].([]any)
		Expect(options).NotTo(BeEmpty(), "the structured decision must present workflow options")
		// r4881549976: validate EVERY option as a workflow object, not just the
		// first — null or non-object entries must fail.
		for i, opt := range options {
			m, mok := opt.(map[string]any)
			Expect(mok).To(BeTrue(), "console row 3 schema: options[%d] must be a workflow object", i)
			if mok {
				for _, key := range []string{"workflow_id", "name", "description"} {
					Expect(m).To(HaveKey(key), "console row 3 schema: options[%d].%s is required", i, key)
				}
			}
		}
		for _, opt := range options {
			m, _ := opt.(map[string]any)
			if m == nil {
				continue
			}
			if _, ruledOut := m["ruled_out_reason"]; ruledOut {
				Expect(m["ruled_out_reason"]).NotTo(BeEmpty(),
					"options[].ruled_out_reason carries the console's ruled-out explanation")
			}
		}
	})
})

func artifactMetaOf(event a2aSSEEvent) map[string]any {
	if event.Artifact == nil {
		return nil
	}
	return event.Artifact.Metadata
}
