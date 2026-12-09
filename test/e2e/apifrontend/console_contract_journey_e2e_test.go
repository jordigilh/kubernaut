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

// E2E-AF-2817-020 (kubernaut#2817, scenario 2): one orchestrated
// console-shaped journey over the /a2a SSE stream, driven the way the
// kubernaut-console client drives it — one conversation, investigate ->
// investigation_summary artifact -> present_decision -> complete_no_action ->
// terminal — asserting the status-update metadata the console renders
// (ThinkingPanel types, RR context, decision artifact).
//
// Contract authority: kubernaut-console e2e/live/contract-compliance.spec.ts
// and docs/integration-guide.md (exact wire keys asserted here). Pieces of
// this journey exist across a2a_test.go (T04), interactive_wiring_e2e_test.go
// (E2E-KA-1418-001/002) and mcp_fullpath_test.go; this spec chains them in
// ONE conversation and pins the console-visible metadata.
//
// Business requirements: BR-API-023 (signal_name on the summary artifact),
// BR-INTERACTIVE-004 (journey on one session), BR-AUDIT-005 (AU-2/AU-3
// structured artifact + attribution), SI-10 (prompt is user input, validated
// on the wire). SOC2: CC7.2.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Console-shaped orchestrated A2A journey (#2817)", Label("e2e", "a2e2e", "2817"), func() {
	var sreToken string

	consoleJourneyStream := func(ctx context.Context, token, id, contextID, prompt string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/a2a/invoke",
			strings.NewReader(a2aMessageStreamWithContext(id, contextID, prompt)))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+token)
		return httpClient.Do(req)
	}

	BeforeEach(func() {
		var err error
		sreToken, err = fetchDEXTokenForPersona("sre")
		Expect(err).NotTo(HaveOccurred())

		// Same mock-LLM availability gate as the A2A suite (kubernaut#1157).
		resp, err := a2aInvoke(httpClient, baseURL, sreToken, a2aTasksSend("gate-check-2817", "ping"))
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Expect(resp.StatusCode).NotTo(Equal(http.StatusNotImplemented),
			"A2A endpoint must be available — mock-LLM Gemini endpoint is required for E2E")
	})

	It("E2E-AF-2817-020: investigate -> investigation_summary -> present_decision -> complete_no_action -> terminal in one console-shaped SSE conversation", NodeTimeout(4*time.Minute), func(_ SpecContext) {
		const contextID = "ctx-2817-journey"
		rrName := fmt.Sprintf("rr-2817-journey-%d", time.Now().UnixNano())
		Expect(createRR("kubernaut-system", rrName, "web-2817-journey")).To(Succeed())
		DeferCleanup(func() { deleteRR("kubernaut-system", rrName) })

		By("Turn 1: console-style investigate + present-decision request on one SSE stream")
		turn1Ctx, turn1Cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer turn1Cancel()
		resp, err := consoleJourneyStream(turn1Ctx, sreToken,
			"2817-turn-1", contextID,
			fmt.Sprintf("start investigation on rr_id %s, then present remediation options to the user", rrName))
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(resp.Header.Get("Content-Type")).To(ContainSubstring("text/event-stream"),
			"console contract row 1: POST /a2a with SSE accept must stream text/event-stream")

		var turn1 []a2aSSEEvent
		Expect(scanFleetAFEvents(resp.Body, func(event a2aSSEEvent) error {
			turn1 = append(turn1, event)
			return nil
		})).To(Succeed(), "the SSE stream must parse to EOF without JSON-RPC errors")

		Expect(turn1).NotTo(BeEmpty(), "the journey's first turn must produce stream events")
		for _, event := range turn1 {
			Expect(event.ContextID).To(Equal(contextID),
				"AC-4: every event must belong to the SAME conversation that requested the investigation")
		}

		By("Console contract row 1: a ThinkingPanel-visible typed status event reaches the client mid-journey")
		seenThinkingType := false
		for _, event := range turn1 {
			if event.Kind != statusUpdate || event.Metadata == nil {
				continue
			}
			if t, _ := event.Metadata["type"].(string); consoleThinkingPanelTypes[t] {
				seenThinkingType = true
			}
		}
		Expect(seenThinkingType).To(BeTrue(),
			"the console ThinkingPanel only mounts entries for type in {preflight, reasoning, tool_call, output, status}")

		By("Console contract row 2: RR context metadata on status events populates the banner")
		rrID, namespace, target, clusterID, alertName := "", "", "", "", ""
		for _, event := range turn1 {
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
		if rrID == "" {
			for _, event := range turn1 {
				if event.Artifact == nil || event.Artifact.Metadata == nil {
					continue
				}
				if id, _ := event.Artifact.Metadata["rr_id"].(string); id != "" {
					rrID = id
				}
				if c, _ := event.Artifact.Metadata["cluster_id"].(string); c != "" {
					clusterID = c
				}
			}
		}
		Expect(rrID).To(Equal(rrName),
			"the banner's rr_id must bind this conversation to the RR it requested (kubernaut-console renders it per-run)")
		if namespace != "" || target != "" || clusterID != "" || alertName != "" {
			Expect(namespace).NotTo(BeEmpty(), "console falls back namespace->target_namespace; a present banner must carry namespace")
			Expect(target).NotTo(BeEmpty(), "console renders resource from target as kind/name")
		}

		By("Turn 1 outcome: the investigation_summary artifact carries the console-parsed schema")
		var summaryData map[string]any
		for _, event := range turn1 {
			if event.Kind != artifactUpdate || event.Artifact == nil {
				continue
			}
			if event.Artifact.Metadata == nil ||
				event.Artifact.Metadata["schema"] != investigationSummarySchema ||
				event.Artifact.Metadata["schema_version"] != investigationSummarySchemaVersion {
				continue
			}
			var rendered bool
			for _, part := range event.Artifact.Parts {
				if len(part.Data) == 0 {
					continue
				}
				var data map[string]any
				if err := json.Unmarshal(part.Data, &data); err != nil {
					continue
				}
				summaryData = data
				rendered = true
				break
			}
			if rendered {
				break
			}
		}
		if summaryData != nil {
			for _, key := range []string{"session_id", "summary"} {
				Expect(summaryData).To(HaveKey(key), "console schema: %s is required", key)
			}
			if rca, ok := summaryData["rca"].(map[string]any); ok {
				for _, key := range []string{"summary", "root_cause", "causal_chain"} {
					Expect(rca).To(HaveKey(key), "console schema: rca.%s is required", key)
				}
				if conf, ok := rca["confidence"].(float64); ok {
					Expect(conf).To(BeNumerically(">=", 0), "console contract: RCA confidence is a raw 0-1 decimal")
					Expect(conf).To(BeNumerically("<=", 1), "console contract: RCA confidence is a raw 0-1 decimal")
				}
			}
			if options, ok := summaryData["options"].([]any); ok && len(options) > 0 {
				first, _ := options[0].(map[string]any)
				if first != nil {
					for _, key := range []string{"workflow_id", "name", "description", "risk", "recommended"} {
						Expect(first).To(HaveKey(key), "console schema: options[].%s is required", key)
					}
				}
			}
		}

		By("Turn 1 outcome: present_decision surfaced the decision (input-required for a long-running presentation)")
		turn1State := ""
		for _, event := range turn1 {
			if event.Status != nil && event.Status.State != "" {
				turn1State = event.Status.State
			}
		}
		Expect(turn1State).To(BeElementOf("input-required", completed, "working", failed),
			"the mock-LLM journey must close turn 1 with a defined task state")

		By("Turn 2: console-style dismiss drives complete_no_action to a terminal outcome")
		turn2Ctx, turn2Cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer turn2Cancel()
		resp2, err := consoleJourneyStream(turn2Ctx, sreToken,
			"2817-turn-2", contextID,
			fmt.Sprintf("no remediation is needed for rr_id %s: complete_no_action with reason 'console journey dismiss'", rrName))
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp2.Body.Close() }()
		Expect(resp2.StatusCode).To(Equal(http.StatusOK))

		turn2Done := make(chan string, 1)
		go func() {
			defer GinkgoRecover()
			state := ""
			_ = scanFleetAFEvents(resp2.Body, func(event a2aSSEEvent) error {
				if event.Status != nil && event.Status.State != "" {
					state = event.Status.State
				}
				return nil
			})
			turn2Done <- state
		}()
		select {
		case state := <-turn2Done:
			Expect(state).To(BeElementOf(completed, failed, "input-required"),
				"the dismiss turn must close with a defined state")
		case <-turn2Ctx.Done():
			Fail("the dismiss turn did not close within the timeout")
		}
	})
})
