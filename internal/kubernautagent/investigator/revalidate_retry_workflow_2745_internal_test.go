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

package investigator

import (
	"context"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/parser"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/llm"
	toolregistry "github.com/jordigilh/kubernaut/pkg/kubernautagent/tools/registry"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// rcaRetryClient answers every call with one scripted reply, the way a model
// answers the gate's RCA-schema retry: no workflow fields.
type rcaRetryClient struct {
	reply string
	calls []llm.ChatRequest
}

func (c *rcaRetryClient) Close() error { return nil }
func (c *rcaRetryClient) StreamChat(ctx context.Context, req llm.ChatRequest, _ func(llm.ChatStreamEvent) error) (llm.ChatResponse, error) {
	return c.Chat(ctx, req)
}
func (c *rcaRetryClient) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	c.calls = append(c.calls, req)
	return llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: c.reply}}, nil
}

// retryDiscoveryTool is target-scoped discovery that serves apps/v1 StatefulSet.
type retryDiscoveryTool struct{ name, out string }

func (t *retryDiscoveryTool) Name() string        { return t.name }
func (t *retryDiscoveryTool) Description() string { return "discovery fixture (#2745)" }
func (t *retryDiscoveryTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (t *retryDiscoveryTool) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	return t.out, nil
}

// Issue #2745 (BR-KA-212, BR-AI-1044): revalidateFinalizedWorkflowTarget
// reuses the post-RCA apiVersionValidationGate on a finalized workflow
// result. An accepted retry must update only the verified target there; on
// the RCA path the retry result still replaces the input as before.
var _ = Describe("api_version gate retry on a finalized workflow result — Issue #2745 (BR-KA-212)", func() {

	const (
		retryOK = `{"rca_summary":"retry summary","confidence":0.6,` +
			`"remediation_target":{"kind":"StatefulSet","name":"kv-store","namespace":"demo","api_version":"apps/v1"}}`
		retryLowercaseKind = `{"rca_summary":"retry summary","confidence":0.6,` +
			`"remediation_target":{"kind":"statefulset","name":"kv-store","namespace":"demo","api_version":"apps/v1"}}`
		retryNoAPIVersion = `{"rca_summary":"retry summary","confidence":0.6,` +
			`"remediation_target":{"kind":"StatefulSet","name":"kv-store","namespace":"demo"}}`
	)

	newInvestigator := func() *Investigator {
		registry := toolregistry.New()
		registry.Register(&retryDiscoveryTool{name: "api_resources_list",
			out: `{"resources":[{"apiVersion":"apps/v1","kind":"StatefulSet","name":"statefulsets","namespaced":true}]}`})
		registry.Register(&retryDiscoveryTool{name: "resources_list",
			out: `{"apiVersion":"apps/v1","kind":"StatefulSetList","items":[]}`})
		return New(Config{Registry: registry, AuditStore: audit.NopAuditStore{}, ResultParser: parser.NewResultParser()})
	}

	unversionedTarget := katypes.RemediationTarget{Kind: "StatefulSet", Name: "kv-store", Namespace: "demo"}

	// Finalized workflow result whose target has no api_version.
	finalizedWorkflow := func() *katypes.InvestigationResult {
		return &katypes.InvestigationResult{
			RCASummary:            "kv-store OOM",
			WorkflowID:            "wf-restart-statefulset",
			WorkflowVersion:       "1.2.0",
			WorkflowRationale:     "restart clears the leaked memory",
			ActionType:            "RestartWorkload",
			ExecutionEngine:       "job",
			ExecutionBundle:       "quay.io/kubernaut/restart",
			ExecutionBundleDigest: "sha256:abc",
			ServiceAccountName:    "kubernaut-workflow",
			Confidence:            0.95, ConfidenceSet: true,
			Parameters: map[string]interface{}{
				"TARGET_RESOURCE_NAME": "kv-store", "TARGET_RESOURCE_KIND": "StatefulSet",
				"TARGET_RESOURCE_NAMESPACE": "demo", "GRACE_PERIOD": "30",
			},
			RemediationTarget: unversionedTarget,
		}
	}
	ctx := audit.WithCorrelationID(context.Background(), "rr-2745")

	It("UT-KA-2745-001: accepted retry keeps the workflow and takes only the verified target", func() {
		inv := newInvestigator()
		client := &rcaRetryClient{reply: retryOK}
		wf := finalizedWorkflow()

		result := inv.revalidateFinalizedWorkflowTarget(ctx, wf, &katypes.InvestigationResult{RemediationTarget: unversionedTarget}, client, llm.RuntimeParams{}, "rr-2745")

		Expect(client.calls).To(HaveLen(1), "the gate ran its LLM retry")
		Expect(client.calls[0].Options.OutputSchema).To(Equal(parser.RCAResultSchema()), "retry asks for the RCA schema")

		By("workflow selection is kept")
		Expect(result.WorkflowID).To(Equal("wf-restart-statefulset"))
		Expect(result.WorkflowVersion).To(Equal("1.2.0"))
		Expect(result.WorkflowRationale).To(Equal("restart clears the leaked memory"))
		Expect(result.ActionType).To(Equal("RestartWorkload"))
		Expect(result.ExecutionEngine).To(Equal("job"))
		Expect(result.ExecutionBundle).To(Equal("quay.io/kubernaut/restart"))
		Expect(result.ExecutionBundleDigest).To(Equal("sha256:abc"))
		Expect(result.ServiceAccountName).To(Equal("kubernaut-workflow"))
		Expect(result.Parameters).To(HaveKeyWithValue("GRACE_PERIOD", "30"))
		Expect(result.Confidence).To(Equal(0.95), "workflow confidence, not the retry's 0.6")
		Expect(result.RCASummary).To(Equal("kv-store OOM"), "finalized RCA summary, not the retry's")

		By("target and provenance come from the verified retry")
		Expect(result.RemediationTarget).To(Equal(katypes.RemediationTarget{
			Kind: "StatefulSet", Name: "kv-store", Namespace: "demo", APIVersion: "apps/v1", APIVersionValidated: true,
		}))
		Expect(result.APIVersionValidation).NotTo(BeNil())
		Expect(result.APIVersionValidation.APIVersion).To(Equal("apps/v1"))
		Expect(result.APIVersionValidation.Source).NotTo(BeEmpty())
		Expect(TargetAPIVersionValidationMatches(result, "")).To(BeTrue())
		Expect(result.Parameters).To(HaveKeyWithValue("TARGET_RESOURCE_API_VERSION", "apps/v1"),
			"managed target parameters follow the verified target")

		By("review state is unchanged from the input")
		Expect(result.HumanReviewNeeded).To(BeFalse())
		Expect(result.HumanReviewReason).To(BeEmpty())
	})

	It("UT-KA-2745-002: accepted retry leaves an existing human review decision as it was", func() {
		inv := newInvestigator()
		client := &rcaRetryClient{reply: retryOK}
		wf := finalizedWorkflow()
		wf.HumanReviewNeeded = true
		wf.HumanReviewReason = katypes.HumanReviewReasonRCAIncomplete

		result := inv.revalidateFinalizedWorkflowTarget(ctx, wf, &katypes.InvestigationResult{RemediationTarget: unversionedTarget}, client, llm.RuntimeParams{}, "rr-2745")

		Expect(client.calls).To(HaveLen(1))
		Expect(result.WorkflowID).To(Equal("wf-restart-statefulset"))
		Expect(result.RemediationTarget.APIVersion).To(Equal("apps/v1"))
		Expect(result.HumanReviewNeeded).To(BeTrue())
		Expect(result.HumanReviewReason).To(Equal(katypes.HumanReviewReasonRCAIncomplete))
	})

	It("UT-KA-2745-003: retry still without api_version clears the workflow and requires review (unchanged)", func() {
		inv := newInvestigator()
		client := &rcaRetryClient{reply: retryNoAPIVersion}

		result := inv.revalidateFinalizedWorkflowTarget(ctx, finalizedWorkflow(), &katypes.InvestigationResult{RemediationTarget: unversionedTarget}, client, llm.RuntimeParams{}, "rr-2745")

		Expect(client.calls).NotTo(BeEmpty())
		Expect(result.WorkflowID).To(BeEmpty())
		Expect(result.HumanReviewNeeded).To(BeTrue())
		Expect(result.Confidence).To(BeZero())
	})

	It("UT-KA-2745-004: RCA-phase gate call still returns the retry's RCA result (BR-AI-1044)", func() {
		inv := newInvestigator()
		client := &rcaRetryClient{reply: retryOK}
		rca := &katypes.InvestigationResult{
			RCASummary: "first summary", Confidence: 0.85, ConfidenceSet: true,
			RemediationTarget: unversionedTarget,
		}

		result := inv.apiVersionValidationGate(ctx, rca, nil, LLMInvocationContext{Client: client, CorrelationID: "rr-2745"})

		Expect(client.calls).To(HaveLen(1))
		Expect(result).NotTo(BeIdenticalTo(rca), "the accepted retry replaces the RCA result")
		Expect(result.RCASummary).To(Equal("retry summary"))
		Expect(result.Confidence).To(Equal(0.6))
		Expect(result.RemediationTarget.APIVersion).To(Equal("apps/v1"))
		Expect(TargetAPIVersionValidationMatches(result, "")).To(BeTrue())
	})

	It("UT-KA-2745-005: RCA-phase input carrying a model workflow_id is still replaced by the retry", func() {
		inv := newInvestigator()
		client := &rcaRetryClient{reply: retryOK}
		rca := &katypes.InvestigationResult{
			RCASummary: "first summary", WorkflowID: "model-supplied",
			RemediationTarget: unversionedTarget,
		}

		result := inv.apiVersionValidationGate(ctx, rca, nil, LLMInvocationContext{Client: client, CorrelationID: "rr-2745"})

		Expect(result).NotTo(BeIdenticalTo(rca))
		Expect(result.WorkflowID).To(BeEmpty(), "only revalidateFinalizedWorkflowTarget opts into keeping the workflow")
		Expect(result.RCASummary).To(Equal("retry summary"))
	})

	It("UT-KA-2745-006: a retry that only changes the kind's case keeps the finalized kind", func() {
		inv := newInvestigator()
		client := &rcaRetryClient{reply: retryLowercaseKind}

		result := inv.revalidateFinalizedWorkflowTarget(ctx, finalizedWorkflow(), &katypes.InvestigationResult{RemediationTarget: unversionedTarget}, client, llm.RuntimeParams{}, "rr-2745")

		Expect(client.calls).To(HaveLen(1))
		Expect(result.WorkflowID).To(Equal("wf-restart-statefulset"))
		Expect(result.RemediationTarget).To(Equal(katypes.RemediationTarget{
			Kind: "StatefulSet", Name: "kv-store", Namespace: "demo", APIVersion: "apps/v1", APIVersionValidated: true,
		}), "the model's casing must not replace the server-finalized kind")
		Expect(result.Parameters).To(HaveKeyWithValue("TARGET_RESOURCE_KIND", "StatefulSet"))
		Expect(result.Parameters).To(HaveKeyWithValue("TARGET_RESOURCE_API_VERSION", "apps/v1"))
		Expect(TargetAPIVersionValidationMatches(result, "")).To(BeTrue())
	})
})
