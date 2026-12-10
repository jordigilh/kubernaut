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
// console-shaped journey over the /a2a SSE stream — investigate ->
// investigate-tool-driven findings -> complete_no_action dismiss -> terminal
// — all on ONE conversation, bound to the RR it requested, closing it
// honestly. This spec owns the journey's END: the console's "no action
// needed" dismiss closing the remediation terminal-state through the same
// conversation that opened it. The console contract metadata pins
// (ThinkingPanel types, banner keys, summary DataPart schema) are owned by
// the fleet-lane specs E2E-AF-2817-030..032 against the real emitters; the
// complete_no_action dismiss/escalate tool behaviors themselves are pinned
// by E2E-KA-1418-001/002. What none of those pin: the multi-turn
// same-conversation close on the A2A SSE channel the console drives.
//
// Business requirements: BR-API-023, BR-INTERACTIVE-004 (journey on one
// session), BR-AUDIT-005 (AU-2/AU-3 structured artifact + attribution),
// SI-10 (prompt is user input, validated on the wire). SOC2: CC7.2.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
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

	It("E2E-AF-2817-020: investigate -> complete_no_action dismiss closes the remediation terminal on one console-shaped SSE conversation", NodeTimeout(5*time.Minute), func(_ SpecContext) {
		const contextID = "ctx-2817-journey"
		rrName := fmt.Sprintf("rr-2817-journey-%d", time.Now().UnixNano())
		Expect(createRR("kubernaut-system", rrName, "web-2817-journey")).To(Succeed())
		DeferCleanup(func() { deleteRR("kubernaut-system", rrName) })

		By("Turn 1: console-style investigate request on one SSE stream")
		turn1Ctx, turn1Cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer turn1Cancel()
		resp, err := consoleJourneyStream(turn1Ctx, sreToken,
			"2817-turn-1", contextID,
			fmt.Sprintf("start investigation on rr_id %s", rrName))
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
		// The investigation turn must bind this conversation to the RR it
		// asked for: rr_id surfaces either on status-event metadata or on an
		// artifact's metadata once the RR context is set (#1423).
		bound := false
		for _, event := range turn1 {
			for _, meta := range []map[string]any{event.Metadata, artifactMetaOf(event)} {
				if meta == nil {
					continue
				}
				if id, _ := meta["rr_id"].(string); id == rrName {
					bound = true
				}
			}
			if event.Kind != statusUpdate {
				continue
			}
			if id, _ := event.Metadata["rr_id"].(string); id == rrName {
				bound = true
			}
		}
		Expect(bound).To(BeTrue(),
			"the conversation must be bound to the RR it requested via status/artifact rr_id metadata (#1423)")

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

		By("The remediation reaches its terminal state on the same conversation's RR")
		rr := &remediationv1alpha1.RemediationRequest{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(context.Background(), client.ObjectKey{
				Namespace: "kubernaut-system", Name: rrName,
			}, rr)).To(Succeed())
			g.Expect(tools.IsTerminalPhase(string(rr.Status.OverallPhase))).To(BeTrue(),
				"the dismiss turn must terminal-close the RR; got phase %s", rr.Status.OverallPhase)
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})
})
