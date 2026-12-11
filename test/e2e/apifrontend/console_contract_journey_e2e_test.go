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

// E2E-AF-2817-020 (kubernaut#2817, scenario 2): the multi-turn
// console-shaped journey over the /a2a SSE stream in the LOCAL lane: one
// conversation, the dedicated "console journey opens its investigation"
// prompt (#2817 B1: collision-free keyword + dedicated managed fixture,
// because the phase scope gate kills phase-scoped investigations for
// non-"investigate"-substring prompts and the builtin afCreateRR wildcard
// would otherwise serve the memory-eater remediate path — pod-log RCA
// 2026-12-11) binds the conversation to the RR it created on the wire, and a follow-up
// message on the SAME conversation is served with session continuity — the
// events of both turns stay on one contextId and the RR stays bound.
//
// Scope note (live-lane evidence, run 2026-12-10): the local mock-LLM has no
// complete_no_action scenario, so the dismiss-to-terminal close of the
// journey is NOT drivable in this lane; it is pinned by E2E-KA-1418-001
// (MCP dismiss) and by the fleet-lane E2E-AF-2817-010 (dismissal on the
// joining conversation after the replay). Console contract rows 1-3
// (ThinkingPanel types, banner keys, summary schema) are pinned by the
// fleet-lane E2E-AF-2817-030..032 against the real emitters.
//
// Business requirements: BR-API-023, BR-INTERACTIVE-004 (journey on one
// session), BR-AUDIT-005 (AU-2/AU-3 attribution), SI-10. SOC2: CC7.2.

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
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

	It("E2E-AF-2817-020: a console-shaped investigate request binds the conversation to its RR on the wire, and a follow-up message keeps the session on one conversation", NodeTimeout(5*time.Minute), func(ctx SpecContext) {
		const contextID = "ctx-2817-journey"

		By("Turn 1: the console's opening 'start investigation' request on one SSE stream")
		turn1Ctx, turn1Cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer turn1Cancel()
		resp, err := consoleJourneyStream(turn1Ctx, sreToken,
			"2817-turn-1", contextID, "console journey opens its investigation")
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

		var boundRRID string
		for _, event := range turn1 {
			Expect(event.ContextID).To(Equal(contextID),
				"AC-4: every event must belong to the SAME conversation that requested the investigation")
			for _, meta := range []map[string]any{event.Metadata, artifactMetaOf(event)} {
				if meta == nil {
					continue
				}
				if id, _ := meta["rr_id"].(string); id != "" {
					boundRRID = id
				}
			}
		}
		Expect(boundRRID).NotTo(BeEmpty(),
			"the console's opening request must receive its RR's rr_id on the wire via #1423 RRContext metadata. "+
				"Turn-1 events: %v. AF pod scope/RR log: %q",
			consoleJourneyEventDump(turn1), consoleJourneyAFPodLog(ctx))

		By("Turn 2: a follow-up message on the SAME conversation keeps the session continuous")
		turn2Ctx, turn2Cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer turn2Cancel()
		resp2, err := consoleJourneyStream(turn2Ctx, sreToken,
			"2817-turn-2", contextID,
			"stream the investigation updates")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp2.Body.Close() }()
		Expect(resp2.StatusCode).To(Equal(http.StatusOK), "the follow-up turn must be accepted")

		states := map[string]bool{}
		boundOnTurn2 := false
		Expect(scanFleetAFEvents(resp2.Body, func(event a2aSSEEvent) error {
			Expect(event.ContextID).To(Equal(contextID),
				"the follow-up turn must stay on the SAME conversation (session continuity, BR-INTERACTIVE-004)")
			if event.Status != nil && event.Status.State != "" {
				states[event.Status.State] = true
			}
			for _, meta := range []map[string]any{event.Metadata, artifactMetaOf(event)} {
				if id, _ := meta["rr_id"].(string); id == boundRRID {
					boundOnTurn2 = true
				}
			}
			return nil
		})).To(Succeed())
		Expect(states).NotTo(BeEmpty(),
			"the follow-up turn must close with a defined task state, not an empty transport success")
		for state := range states {
			// "submitted" joined the accepted set in #2817 round 2: with the
			// resume selector fixed to a real rr_id, the follow-up investigate
			// actually runs and its stream carries the full A2A task
			// lifecycle (submitted is the protocol's initial state; a rejected
			// tool call — the pre-fix behavior — never produced a lifecycle).
			Expect(state).To(BeElementOf(completed, failed, "submitted", "working", "input-required", "canceled", "rejected"),
				"only valid A2A task states may reach the console. Observed states: %v", states)
		}
		// #2817 CodeRabbit round 2 (outside-diff): the continuation must be a
		// REAL RR-bound follow-up, not a rejected tool call whose bare text
		// response still closes the task. Previously the resume selector sent
		// session_id only (rejected by resolveInvestigationRR) and this spec
		// passed vacuously on any valid terminal state.
		Expect(boundOnTurn2).To(BeTrue(),
			"the follow-up turn must reference the conversation's bound RR on the wire (#1423 RRContext continuity)")
	})
})

// consoleJourneyEventDump renders each event's kind/metadata/status text for
// failure-message triage (#2817-020: a local-lane rr_id gap could be a real
// #1423 console-banner finding, so the dump shows exactly what streamed).
func consoleJourneyEventDump(events []a2aSSEEvent) []string {
	dump := make([]string, 0, len(events))
	for _, event := range events {
		text := ""
		if event.Status != nil && event.Status.Message != nil {
			for _, part := range event.Status.Message.Parts {
				text += part.Text
			}
		}
		dump = append(dump, fmt.Sprintf("kind=%s task=%s meta=%v state=%s text=%q",
			event.Kind, event.TaskID, event.Metadata,
			func() string {
				if event.Status == nil {
					return ""
				}
				return event.Status.State
			}(), text))
	}
	return dump
}

// consoleJourneyAFPodLog pulls the AF deployment's recent scope and
// RR-creation log lines live from the cluster (the teardown diagnostics do
// not preserve app pod logs). Diagnostic only: failures degrade to an
// explanatory string, never a spec failure.
func consoleJourneyAFPodLog(ctx context.Context) string {
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"-n", "kubernaut-system", "logs", "deployment/apifrontend", "--tail=400")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Sprintf("log capture failed: %v", err)
	}
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "scope validation") ||
			strings.Contains(line, "scope checker") ||
			strings.Contains(line, "K8s typed client unavailable") ||
			strings.Contains(line, "RR-creation") ||
			strings.Contains(line, "resolveInvestigationRR") {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		tail := strings.Split(string(out), "\n")
		if len(tail) > 60 {
			tail = tail[len(tail)-60:]
		}
		lines = tail
	}
	return strings.Join(lines, "\n")
}
