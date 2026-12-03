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

package investigator_test

// Issue #2742 (BR-KA-191, BR-KA-197): a self-correction turn whose LLM
// reply cannot be parsed (empty content, non-JSON text, or malformed
// submit_result_with_workflow arguments) must count as a failed
// self-correction attempt and end in the validator's typed exhaustion
// state (HumanReviewNeeded + llm_parsing_error + cleared workflow_id),
// never as a hard "validation self-correction failed" error that reaches
// the console as a redacted tool-handler error. Per DD-KA-001 the loop
// keeps its max-3-attempt budget: the unparseable turn consumes an
// attempt, the previous result is re-validated, and only exhaustion
// terminates. Parse failures must also be observable: an Error-level log
// line with the correlation id and attempt number, and the parse cause
// surfaced in the exhausted result's Reason (SOC2 CC7.2 diagnosability,
// FedRAMP AU-3 record content).

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/enrichment"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/investigator"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/parser"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/prompt"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/llm"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// correctionParseTestInvestigator mirrors loopCharTestInvestigator but
// captures log lines so specs can assert the diagnosability contract
// (Error-level log with correlation id and attempt number).
func correctionParseTestInvestigator(client llm.Client, pipeline investigator.Pipeline, auditStore audit.AuditStore) (func() []string, *investigator.Investigator) {
	var mu sync.Mutex
	var lines []string
	logger := funcr.New(func(prefix, args string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, prefix+" "+args)
	}, funcr.Options{Verbosity: 10})
	builder, err := prompt.NewBuilder()
	if err != nil {
		panic(err)
	}
	enricher := enrichment.NewEnricher(nopK8sClient{}, nopDSClient{}, audit.NopAuditStore{}, logger)
	inv := investigator.New(investigator.Config{
		Client:       client,
		Builder:      builder,
		ResultParser: parser.NewResultParser(),
		Enricher:     enricher,
		AuditStore:   auditStore,
		Logger:       logger,
		MaxTurns:     15,
		PhaseTools:   investigator.DefaultPhaseToolMap(),
		Pipeline:     pipeline,
	})
	get := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
	return get, inv
}

var _ = Describe("Kubernaut Agent Investigator — correction-turn parse failures (#2742, BR-KA-191/BR-KA-197)", func() {

	rcaStep := func() scriptedStep {
		return scriptedStep{resp: llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: `{"rca_summary":"OOMKilled","confidence":0.9}`}}}
	}
	// The first selection proposes a workflow absent from the stub catalog,
	// forcing the self-correction loop to engage.
	invalidSelectionStep := func() scriptedStep {
		return scriptedStep{resp: llm.ChatResponse{
			Message:   llm.Message{Role: "assistant", Content: ""},
			ToolCalls: []llm.ToolCall{{ID: "tc_sel", Name: "submit_result_with_workflow", Arguments: `{"workflow_id":"wf-hallucinated","confidence":0.9}`}},
		}}
	}
	fetcher := func() *stubCatalogFetcher {
		v := parser.NewValidator([]string{"wf-known"})
		v.SetWorkflowMeta("wf-known", parser.WorkflowMeta{WorkflowName: "known-workflow"})
		return &stubCatalogFetcher{
			validator:             v,
			discoveredWorkflowIDs: []string{"wf-known"},
		}
	}

	Describe("UT-KA-2742-008: empty correction-turn content consumes the attempt and ends in typed human review", func() {
		It("returns a human-review result with llm_parsing_error, not a hard validation self-correction error", func() {
			mockClient := &scriptedMockClient{
				steps: []scriptedStep{
					rcaStep(),
					invalidSelectionStep(),
					{resp: llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: ""}}},
					{resp: llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: ""}}},
				},
			}
			spyStore := &cancelTestSpyAuditStore{}
			getLogs, inv := correctionParseTestInvestigator(mockClient, investigator.Pipeline{CatalogFetcher: fetcher()}, spyStore)

			result, err := inv.Investigate(context.Background(), testSignal)

			Expect(err).NotTo(HaveOccurred(),
				"#2742: an unparseable correction turn must degrade to human review, never a hard error")
			Expect(result).NotTo(BeNil())
			Expect(result.HumanReviewNeeded).To(BeTrue())
			Expect(result.HumanReviewReason).To(Equal("llm_parsing_error"),
				"BR-KA-197: exhaustion must carry a typed reason the console can show")
			Expect(result.WorkflowID).To(BeEmpty(),
				"DD-KA-001: an unvalidated workflow_id must not propagate to execution")
			Expect(result.Reason).To(ContainSubstring("self-correction exhausted after 3 attempts"))
			Expect(result.Reason).To(ContainSubstring("empty JSON content"),
				"#2742 diagnosability: the parse cause must be surfaced in the terminal reason")
			Expect(result.WorkflowDiscoveryStatus).To(Equal(sharedtypes.WorkflowDiscoveryStatusFailed))
			Expect(result.ValidationAttemptsHistory).To(HaveLen(3),
				"BR-KA-191: parse-failed turns consume attempts within the max-3 budget")
			// Both correction turns ran: RCA + selection + 2 correction LLM calls.
			Expect(mockClient.callIdx).To(Equal(4))

			By("folding the parse cause into the terminal validation audit event (AU-3)")
			valEvents := spyStore.eventsByType(audit.EventTypeValidationAttempt)
			Expect(valEvents).NotTo(BeEmpty())
			terminal := valEvents[len(valEvents)-1]
			Expect(terminal.EventOutcome).To(Equal(audit.OutcomeFailure))
			valStrs, _ := terminal.Data["errors"].([]string)
			Expect(valStrs).To(ContainElement(ContainSubstring("empty JSON content")),
				"AU-3: the audit record must name the parse cause, not only 'exhausted'")

			By("naming the parse cause on the follow-up attempt's event too, not only the repeated validation error")
			Expect(valEvents).To(HaveLen(3), "attempt 1, attempt 2, terminal")
			attempt2, _ := valEvents[1].Data["errors"].([]string)
			Expect(attempt2).To(ContainElement(ContainSubstring("empty JSON content")),
				"the attempt-2 event must record why attempt 1 produced no new selection")
			By("logging the parse failure at Error level with correlation id and attempt")
			var unparseableLines []string
			for _, l := range getLogs() {
				if strings.Contains(l, "unparseable") {
					unparseableLines = append(unparseableLines, l)
				}
			}
			Expect(unparseableLines).To(HaveLen(2), "each parse-failed correction turn must be logged")
			Expect(unparseableLines[0]).To(And(
				ContainSubstring("correlation_id"),
				ContainSubstring(`"attempt"=1`),
			))
		})
	})

	Describe("UT-KA-2742-009: non-JSON garbage correction-turn content is treated identically", func() {
		It("consumes attempts and ends in typed human review without a hard error", func() {
			mockClient := &scriptedMockClient{
				steps: []scriptedStep{
					rcaStep(),
					invalidSelectionStep(),
					{resp: llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "the pod is clearly unhappy"}}},
					{resp: llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "no JSON here either"}}},
				},
			}
			_, inv := correctionParseTestInvestigator(mockClient, investigator.Pipeline{CatalogFetcher: fetcher()}, audit.NopAuditStore{})

			result, err := inv.Investigate(context.Background(), testSignal)

			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.HumanReviewNeeded).To(BeTrue())
			Expect(result.HumanReviewReason).To(Equal("llm_parsing_error"))
			Expect(result.WorkflowID).To(BeEmpty())
			Expect(result.Reason).To(ContainSubstring("self-correction exhausted after 3 attempts"))
			Expect(result.ValidationAttemptsHistory).To(HaveLen(3))
		})
	})

	Describe("UT-KA-2742-010: malformed submit_result_with_workflow arguments on a correction turn", func() {
		It("consume the attempt and end in typed human review without a hard error", func() {
			mockClient := &scriptedMockClient{
				steps: []scriptedStep{
					rcaStep(),
					invalidSelectionStep(),
					{resp: llm.ChatResponse{
						Message:   llm.Message{Role: "assistant", Content: ""},
						ToolCalls: []llm.ToolCall{{ID: "tc_corr1", Name: "submit_result_with_workflow", Arguments: `not-valid-json`}},
					}},
					{resp: llm.ChatResponse{
						Message:   llm.Message{Role: "assistant", Content: ""},
						ToolCalls: []llm.ToolCall{{ID: "tc_corr2", Name: "submit_result_with_workflow", Arguments: `{"workflow_id":`}},
					}},
				},
			}
			_, inv := correctionParseTestInvestigator(mockClient, investigator.Pipeline{CatalogFetcher: fetcher()}, audit.NopAuditStore{})

			result, err := inv.Investigate(context.Background(), testSignal)

			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.HumanReviewNeeded).To(BeTrue())
			Expect(result.HumanReviewReason).To(Equal("llm_parsing_error"))
			Expect(result.WorkflowID).To(BeEmpty())
			Expect(result.ValidationAttemptsHistory).To(HaveLen(3))
		})
	})

	Describe("UT-KA-2742-011: a parseable correction turn still converges (regression guard)", func() {
		It("recovers the selection with a valid workflow on the correction turn", func() {
			mockClient := &scriptedMockClient{
				steps: []scriptedStep{
					rcaStep(),
					invalidSelectionStep(),
					{resp: llm.ChatResponse{
						Message:   llm.Message{Role: "assistant", Content: ""},
						ToolCalls: []llm.ToolCall{{ID: "tc_corr_ok", Name: "submit_result_with_workflow", Arguments: `{"workflow_id":"wf-known","confidence":0.9}`}},
					}},
				},
			}
			_, inv := correctionParseTestInvestigator(mockClient, investigator.Pipeline{CatalogFetcher: fetcher()}, audit.NopAuditStore{})

			result, err := inv.Investigate(context.Background(), testSignal)

			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.HumanReviewNeeded).To(BeFalse(),
				"a valid correction must still resolve the selection")
			Expect(result.WorkflowID).To(Equal("wf-known"))
			Expect(result.WorkflowDiscoveryStatus).To(Equal(sharedtypes.WorkflowDiscoveryStatusCompletedSelected))
		})
	})

	Describe("UT-KA-2742-013: mixed sequence — unparseable turn then valid correction converges with the parse failure still audited", func() {
		It("recovers the selection and records the wasted turn in the terminal validation event and logs", func() {
			mockClient := &scriptedMockClient{
				steps: []scriptedStep{
					rcaStep(),
					invalidSelectionStep(),
					{resp: llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: ""}}},
					{resp: llm.ChatResponse{
						Message:   llm.Message{Role: "assistant", Content: ""},
						ToolCalls: []llm.ToolCall{{ID: "tc_corr_ok", Name: "submit_result_with_workflow", Arguments: `{"workflow_id":"wf-known","confidence":0.9}`}},
					}},
				},
			}
			spyStore := &cancelTestSpyAuditStore{}
			getLogs, inv := correctionParseTestInvestigator(mockClient, investigator.Pipeline{CatalogFetcher: fetcher()}, spyStore)

			result, err := inv.Investigate(context.Background(), testSignal)

			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.HumanReviewNeeded).To(BeFalse(),
				"a valid correction after a parse-failed turn must still converge")
			Expect(result.WorkflowID).To(Equal("wf-known"))
			Expect(result.WorkflowDiscoveryStatus).To(Equal(sharedtypes.WorkflowDiscoveryStatusCompletedSelected))

			By("recording the parse failure in the terminal validation event even on success (AU-3/CC7.2)")
			valEvents := spyStore.eventsByType(audit.EventTypeValidationAttempt)
			Expect(valEvents).NotTo(BeEmpty())
			terminal := valEvents[len(valEvents)-1]
			Expect(terminal.EventOutcome).To(Equal(audit.OutcomeSuccess))
			valStrs, _ := terminal.Data["errors"].([]string)
			Expect(valStrs).To(ContainElement(ContainSubstring("empty JSON content")),
				"CC7.2 reconstruction: a converged run must still record that a turn was wasted on an unparseable reply")

			By("logging the parse failure at Error level")
			Expect(getLogs()).To(ContainElement(And(
				ContainSubstring("unparseable content"),
				ContainSubstring(`"attempt"=1`),
			)))
		})
	})

	Describe("UT-KA-2742-012: transport errors on a correction turn remain hard failures", func() {
		It("propagates the wrapped validation self-correction error", func() {
			mockClient := &scriptedMockClient{
				steps: []scriptedStep{
					rcaStep(),
					invalidSelectionStep(),
					{err: errors.New("correction upstream 503")},
				},
			}
			_, inv := correctionParseTestInvestigator(mockClient, investigator.Pipeline{CatalogFetcher: fetcher()}, audit.NopAuditStore{})

			result, err := inv.Investigate(context.Background(), testSignal)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("validation self-correction failed"),
				"the fix is scoped to parse failures; LLM transport errors keep failing hard")
			Expect(result).To(BeNil())
		})
	})
})
