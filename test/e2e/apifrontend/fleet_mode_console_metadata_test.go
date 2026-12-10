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
// rows 1-3 (exact wire keys asserted).
//
// Business requirements: BR-API-023 (console banner signal_name contract),
// BR-AUDIT-005 (AU-3 typed artifact + context attribution), BR-INTERACTIVE-004
// (AC-4 same-conversation binding), SI-10. SOC2: CC7.2.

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
		// Isolation (#2817): retire only this spec's OWN dedicated-fixture
		// leftovers; shared-target retirement is unsafe under multi-process
		// lane runs.
		retireFleetAFNonTerminalRRs(context.Background(), "fleet-console-meta-e2e", "fleet-console-meta-target")
	})

	groundOnce := func(ctx context.Context) (string, []a2aSSEEvent) {
		Expect(waitForFleetAFPrometheusRule(ctx, "FleetConsoleMetaGrounding", kinfra.RuleStateFiring)).To(Succeed())
		contextID := fleetAFUniqueTaskID("ctx-fleet-af-console-meta")
		resp, err := fleetA2AStream(ctx, authToken,
			a2aMessageStreamWithContext(fleetAFUniqueTaskID("fleet-af-console-meta"), contextID,
				"fleet console meta investigate"))
		Expect(err).NotTo(HaveOccurred(), "the console-metadata grounding stream must start")
		defer func() { _ = resp.Body.Close() }()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(resp.Header.Get("Content-Type")).To(ContainSubstring("text/event-stream"))
		events := readFleetAFEvents(resp)
		requireFleetAFGroundedInvestigation(ctx, contextID, events)
		return contextID, events
	}

	It("E2E-AF-2817-030: RR context metadata on status events populates the console banner on the same conversation", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		contextID, events := groundOnce(ctx)

		rrID, namespace, target, clusterID, alertName := "", "", "", "", ""
		for _, event := range events {
			Expect(event.ContextID).To(Equal(contextID),
				"AC-4: banner metadata must arrive on the SAME conversation that requested the investigation")
			if event.Kind != statusUpdate || event.Metadata == nil {
				continue
			}
			if id, _ := event.Metadata["rr_id"].(string); id != "" {
				rrID = id
			}
			if ns, _ := event.Metadata["namespace"].(string); ns != "" {
				namespace = ns
			}
			if t, _ := event.Metadata["target"].(string); t != "" {
				target = t
			}
			if c, _ := event.Metadata["cluster_id"].(string); c != "" {
				clusterID = c
			}
			if a, _ := event.Metadata["alert_name"].(string); a != "" {
				alertName = a
			}
		}

		Expect(rrID).NotTo(BeEmpty(),
			"console row 2: the banner's rr_id is the primary per-run correlation key")
		if namespace != "" || target != "" || clusterID != "" || alertName != "" {
			// The console falls back alert_name <- signal_name and
			// resource <- target; both upstream keys must stay coherent when
			// the banner context is emitted at all.
			Expect(namespace).NotTo(BeEmpty(), "banner namespace (fallback target_namespace) must be present with context")
			Expect(target).NotTo(BeEmpty(), "banner resource (from target, rendered kind/name) must be present with context")
			Expect(clusterID).To(Equal(hubClusterID),
				"the fleet lane's grounded RR is hub-attributed; the banner Cluster must match")
		}
	})

	It("E2E-AF-2817-031: a typed status event in the console ThinkingPanel set reaches the client mid-investigation", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		_, events := groundOnce(ctx)

		seen := map[string]bool{}
		for _, event := range events {
			if event.Kind != statusUpdate || event.Metadata == nil {
				continue
			}
			if t, _ := event.Metadata["type"].(string); consoleThinkingPanelTypes[t] {
				seen[t] = true
			}
		}
		Expect(seen).NotTo(BeEmpty(),
			"console row 1: the ThinkingPanel only mounts DOM entries from type in {preflight, reasoning, tool_call, output, status}")
	})

	It("E2E-AF-2817-032: the investigation_summary DataPart carries the full console schema with raw-decimal confidence", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		contextID, events := groundOnce(ctx)

		var summary map[string]any
		workflowIDSeen := false
		for _, event := range events {
			// Capture workflow_id wherever the wire carries it — status
			// metadata or artifact metadata (#2325: phase-independent).
			for _, meta := range []map[string]any{event.Metadata, artifactMetaOf(event)} {
				if meta == nil {
					continue
				}
				if id, _ := meta["workflow_id"].(string); id != "" {
					workflowIDSeen = true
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
		Expect(summary).NotTo(BeNil(), "console row 3: a grounded fleet investigation must emit the investigation_summary DataPart")

		for _, key := range []string{"session_id", "rr_id", "signal_name", "namespace", "rca", "options"} {
			Expect(summary).To(HaveKey(key), "console row 3 schema: %s is required", key)
		}
		rca, ok := summary["rca"].(map[string]any)
		Expect(ok).To(BeTrue(), "console row 3 schema: rca must be an object")
		if ok {
			for _, key := range []string{"summary", "root_cause", "causal_chain", "target", "namespace"} {
				Expect(rca).To(HaveKey(key), "console row 3 schema: rca.%s is required", key)
			}
			if conf, ok := rca["confidence"].(float64); ok {
				Expect(conf).To(BeNumerically(">=", 0),
					"console contract: RCA confidence is a raw decimal 0-1, never a formatted percentage")
				Expect(conf).To(BeNumerically("<=", 1),
					"console contract: RCA confidence is a raw decimal 0-1, never a formatted percentage")
			}
		}
		options, _ := summary["options"].([]any)
		if len(options) > 0 {
			first, _ := options[0].(map[string]any)
			if first != nil {
				for _, key := range []string{
					"workflow_id", "name", "description", "risk", "recommended",
					"ruled_out_reason", "parameters",
				} {
					Expect(first).To(HaveKey(key),
						"console row 3 schema: options[].%s is required (empty string when not ruled out)", key)
				}
			}
			Expect(workflowIDSeen).To(BeTrue(),
				"#2325: workflow_id must surface on the wire once a workflow option exists")
		}
	})
})

func artifactMetaOf(event a2aSSEEvent) map[string]any {
	if event.Artifact == nil {
		return nil
	}
	return event.Artifact.Metadata
}
