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

package audit_test

import (
	"context"
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/investigator"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/shared/audit"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// goconst dedup: test-fixture literals deduplicated below.
const (
	inc001               = "inc-001"
	test                 = "test"
	remoteCluster        = "remote-cluster"
	oversized2496        = "oversized"
	rejectedComplete2496 = "rejected-complete"
	rejectedAbsent2496   = "rejected-absent"
	rejectedMinimal2496  = "rejected-minimal"
	sessionResetFailure  = "session_reset"
)

var _ = Describe("Kubernaut Agent DS Audit Store — TP-433-WIR Phase 7", func() {
	DescribeTable("UT-KA-2586-030: KA durable completion audits preserve independent confidence presence (BR-AUDIT-005, AU-3, CC7.2)",
		func(eventType string, score *float64) {
			workflow := 0.95
			result := &katypes.InvestigationResult{RCASummary: "RCA", Severity: "high", Confidence: workflow, RCAConfidence: score, WorkflowID: "workflow", WorkflowName: "workflow", WorkflowSelectionConfidence: &workflow}
			// #2746: production response_complete audits fire after the typed
			// status is applied (applyWorkflowDiscoveryTypedStatus marks a
			// selection completed_selected); the live-selection projection
			// demotes any unconfirmed selection, so the fixture must carry
			// the production shape to assert selectedWorkflow preservation.
			result.WorkflowDiscoveryStatus = sharedtypes.WorkflowDiscoveryStatusCompletedSelected
			if eventType == audit.EventTypeRCAComplete {
				result.WorkflowID, result.WorkflowName, result.WorkflowSelectionConfidence = "", "", nil
				result.Confidence = 0
				if score != nil {
					result.Confidence = *score
				}
			}
			raw, err := json.Marshal(investigator.ResultToAuditJSON(result))
			Expect(err).NotTo(HaveOccurred())
			event := audit.NewEvent(eventType, "rr-audit-2586")
			event.EventAction, event.EventOutcome = audit.ActionResponseSent, audit.OutcomeSuccess
			event.Data["response_data"] = string(raw)
			recorder := &fakeOgenClient{}
			Expect(audit.NewDSAuditStore(recorder).StoreAudit(context.Background(), event)).To(Succeed())
			Expect(recorder.calls).To(HaveLen(1))
			payload, err := json.Marshal(recorder.calls[0].EventData)
			Expect(err).NotTo(HaveOccurred())
			var body struct {
				Response map[string]json.RawMessage `json:"response_data"`
			}
			Expect(json.Unmarshal(payload, &body)).To(Succeed())
			if score == nil {
				Expect(body.Response).NotTo(HaveKey("rca_confidence"))
			} else {
				var actual float64
				Expect(json.Unmarshal(body.Response["rca_confidence"], &actual)).To(Succeed())
				Expect(actual).To(Equal(*score))
			}
			if eventType == audit.EventTypeRCAComplete {
				Expect(body.Response).NotTo(HaveKey("selectedWorkflow"))
			} else {
				var selection map[string]json.RawMessage
				Expect(json.Unmarshal(body.Response["selectedWorkflow"], &selection)).To(Succeed())
				Expect(string(selection["workflow_selection_confidence"])).To(MatchJSON("0.95"))
			}
		},
		Entry("RCA event missing", audit.EventTypeRCAComplete, (*float64)(nil)),
		Entry("RCA event zero", audit.EventTypeRCAComplete, func() *float64 { v := 0.0; return &v }()),
		Entry("response event missing", audit.EventTypeResponseComplete, (*float64)(nil)),
		Entry("response event zero", audit.EventTypeResponseComplete, func() *float64 { v := 0.0; return &v }()),
		Entry("response event nonzero", audit.EventTypeResponseComplete, func() *float64 { v := 0.65; return &v }()),
	)

	DescribeTable("UT-KA-2496-009: production result and typed DS audit preserve selection/review context (BR-KA-016, BR-AUDIT-005, AU-3, CC7.2)",
		func(confidence float64, mode string) {
			required, matched, rcaConfidence := true, true, .93
			result := &katypes.InvestigationResult{
				RCASummary: "Memory pressure", Severity: "high", Confidence: confidence, RCAConfidence: &rcaConfidence,
				WorkflowID: "catalog-2496", WorkflowName: "increase-memory", WorkflowSelectionConfidence: &confidence,
				// #2746: production response_complete audits fire after the
				// typed status is applied; the live-selection projection demotes
				// any unconfirmed selection, so selected-mode fixtures must
				// carry completed_selected (rejected modes clear the workflow
				// fields regardless).
				WorkflowDiscoveryStatus:     sharedtypes.WorkflowDiscoveryStatusCompletedSelected,
				RepeatJustification:         &sharedtypes.RepeatJustification{EvidenceBasis: "New limit observed", PriorOutcomeRelevance: "Prior Full zero", ExpectedMechanism: "Increase limit"},
				RepeatJustificationRequired: &required, PriorWorkflowMatch: &matched, RepeatValidationOutcome: "accepted",
				HandoffDigest: "sha256:" + strings.Repeat("b", 64), PriorRemediationUIDs: []string{"trusted-prior-2496"},
			}
			switch mode {
			case "review":
				result.HumanReviewNeeded, result.HumanReviewReason = true, "low_confidence"
			case "unknown":
				result.WorkflowSelectionConfidence = nil
			case "rejected", rejectedComplete2496, oversized2496, rejectedAbsent2496, rejectedMinimal2496:
				result.WorkflowID, result.ProposedWorkflowID = "", "catalog-2496"
				result.HumanReviewNeeded, result.HumanReviewReason = true, "rca_incomplete"
				result.RepeatValidationOutcome = "rejected"
				if mode != rejectedComplete2496 {
					result.RepeatJustification.ExpectedMechanism = ""
				}
				result.Parameters = map[string]interface{}{"PRIOR": "private-private"}
				result.ExecutionBundle = "private-bundle-2496"
				if mode == oversized2496 {
					result.RepeatJustification.EvidenceBasis = strings.Repeat("x", 2001)
				}
				if mode == rejectedAbsent2496 || mode == rejectedMinimal2496 {
					result.RepeatJustification = nil
				}
				if mode == rejectedMinimal2496 {
					result.WorkflowName, result.HandoffDigest = "", ""
					result.WorkflowSelectionConfidence = nil
					result.RepeatJustificationRequired, result.PriorWorkflowMatch = nil, nil
				}
			case "no-workflow":
				result = &katypes.InvestigationResult{RCASummary: "No suitable workflow", HumanReviewNeeded: true, HumanReviewReason: "no_matching_workflows"}
			}
			raw, err := json.Marshal(investigator.ResultToAuditJSON(result))
			Expect(err).NotTo(HaveOccurred())
			event := audit.NewEvent(audit.EventTypeResponseComplete, "rr-audit-2496")
			event.EventAction, event.EventOutcome = audit.ActionResponseSent, audit.OutcomeSuccess
			event.Data["response_data"] = string(raw)
			recorder := &fakeOgenClient{}
			Expect(audit.NewDSAuditStore(recorder).StoreAudit(context.Background(), event)).To(Succeed())
			Expect(recorder.calls).To(HaveLen(1))
			Expect(recorder.calls[0].CorrelationID).To(Equal("rr-audit-2496"))
			raw, err = json.Marshal(recorder.calls[0].EventData)
			Expect(err).NotTo(HaveOccurred())
			var payload map[string]json.RawMessage
			Expect(json.Unmarshal(raw, &payload)).To(Succeed())
			var response map[string]json.RawMessage
			Expect(json.Unmarshal(payload["response_data"], &response)).To(Succeed())
			if mode == "no-workflow" {
				Expect(response).NotTo(HaveKey("selectedWorkflow"))
				Expect(response).NotTo(HaveKey("selection_assessment"))
				return
			}
			var selection map[string]json.RawMessage
			if result.ProposedWorkflowID != "" {
				Expect(response).NotTo(HaveKey("selectedWorkflow"))
				Expect(response).To(HaveKey("selection_assessment"))
				Expect(json.Unmarshal(response["selection_assessment"], &selection)).To(Succeed())
				Expect(string(selection["proposed_workflow_id"])).To(Equal(`"catalog-2496"`))
				Expect(selection).NotTo(HaveKey("workflow_id"))
				Expect(string(raw)).NotTo(ContainSubstring("private-"))
			} else {
				Expect(response).To(HaveKey("selectedWorkflow"))
				Expect(json.Unmarshal(response["selectedWorkflow"], &selection)).To(Succeed())
				Expect(string(selection["workflowId"])).To(Equal(`"catalog-2496"`))
				Expect(string(selection["workflowName"])).To(Equal(`"increase-memory"`))
			}
			if mode == "unknown" || mode == rejectedMinimal2496 {
				Expect(selection).NotTo(HaveKey("workflow_selection_confidence"))
			} else {
				var actual float64
				Expect(json.Unmarshal(selection["workflow_selection_confidence"], &actual)).To(Succeed())
				Expect(actual).To(BeNumerically("~", confidence, 0.000001))
			}
			if mode == rejectedMinimal2496 {
				Expect(selection).NotTo(HaveKey("workflow_name"))
				Expect(selection).NotTo(HaveKey("repeat_justification_required"))
				Expect(selection).NotTo(HaveKey("prior_workflow_match"))
				Expect(selection).NotTo(HaveKey("handoff_digest"))
			} else {
				Expect(string(selection["repeat_justification_required"])).To(Equal("true"))
				Expect(string(selection["prior_workflow_match"])).To(Equal("true"))
				Expect(string(selection["handoff_digest"])).To(Equal(`"` + result.HandoffDigest + `"`))
			}
			Expect(string(selection["repeat_validation_outcome"])).To(Equal(`"` + result.RepeatValidationOutcome + `"`))
			Expect(string(selection["prior_remediation_uids"])).To(MatchJSON(`["trusted-prior-2496"]`))
			if result.RepeatJustification == nil {
				Expect(selection).NotTo(HaveKey("repeat_justification"), "missing rejected reasoning must remain absent, not prevent audit persistence")
				return
			}
			var reason map[string]json.RawMessage
			Expect(json.Unmarshal(selection["repeat_justification"], &reason)).To(Succeed())
			if mode == oversized2496 {
				Expect(reason).NotTo(HaveKey("evidence_basis"), "omit invalid rejected parts, never truncate")
			} else {
				Expect(string(reason["evidence_basis"])).To(Equal(`"New limit observed"`))
			}
			if mode == rejectedComplete2496 {
				Expect(string(reason["prior_outcome_relevance"])).To(Equal(`"Prior Full zero"`))
				Expect(string(reason["expected_mechanism"])).To(Equal(`"Increase limit"`), "complete rejected reasoning remains audit context, not executable selection")
			}
		},
		Entry("selected success", .84, "success"), Entry("explicit zero review", 0., "review"),
		Entry("partial review", .84, "review"), Entry("unknown confidence", .84, "unknown"),
		Entry("rejected incomplete", .84, "rejected"), Entry("rejected oversized", .84, oversized2496),
		Entry("rejected with complete bounded reasoning", .84, rejectedComplete2496),
		Entry("rejected with no submitted reasoning", .84, rejectedAbsent2496),
		Entry("rejected with unknown optional context", .84, rejectedMinimal2496),
		Entry("no workflow", 0., "no-workflow"),
	)

	Describe("UT-KA-433W-008: DSAuditStore maps event fields to ogen request", func() {
		It("should map EventType, EventCategory, CorrelationID, EventAction, EventOutcome", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := &audit.AuditEvent{
				EventType:     audit.EventTypeLLMRequest,
				EventCategory: audit.EventCategory,
				CorrelationID: "corr-123",
				EventAction:   "llm.request",
				EventOutcome:  "success",
			}
			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(req.EventType).To(Equal(audit.EventTypeLLMRequest))
			Expect(string(req.EventCategory)).To(Equal(audit.EventCategory))
			Expect(req.CorrelationID).To(Equal("corr-123"))
			Expect(req.EventAction).To(Equal("llm.request"))
			Expect(string(req.EventOutcome)).To(Equal("success"))
		})
	})

	Describe("UT-KA-433W-009: DSAuditStore propagates ogen client errors", func() {
		It("should return wrapped error when ogen client fails", func() {
			recorder := &fakeOgenClient{err: errFakeOgen}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeLLMResponse, "corr-456")
			err := store.StoreAudit(context.Background(), event)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("audit store"))
		})
	})

	Describe("UT-KA-433W-010: DSAuditStore builds enrichment.completed EventData payload", func() {
		It("should populate AIAgentEnrichmentCompletedPayload from event Data map", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeEnrichmentCompleted, "corr-enr")
			event.Data["event_id"] = "evt-001"
			event.Data["incident_id"] = inc001
			event.Data["root_owner_kind"] = "Deployment"
			event.Data["root_owner_name"] = "api-server"
			event.Data["root_owner_namespace"] = "production"
			event.Data["owner_chain_length"] = 2
			event.Data["detected_labels_summary"] = map[string]interface{}{
				"gitOpsManaged": true,
				"gitOpsTool":    "argocd",
			}
			event.Data["failed_detections"] = []string{}
			event.Data["remediation_history_fetched"] = true
			event.Data["cluster_id"] = "prod-east"
			event.Data["source"] = "bridge_tool"
			event.Data["tool_class"] = "read"
			event.Data["logical_tool"] = "resources_get"
			event.Data["attempt"] = 2
			event.Data["retry_outcome"] = "success"
			event.Data["failure_class"] = sessionResetFailure
			event.Data["failure_code"] = sessionResetFailure
			event.Data["evidence_source"] = "mcp"
			event.Data["evidence_outcome"] = "success"

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(req.EventData.Type).To(Equal(ogenclient.AIAgentEnrichmentCompletedPayloadAuditEventRequestEventData))

			payload, ok := req.EventData.GetAIAgentEnrichmentCompletedPayload()
			Expect(ok).To(BeTrue(), "should extract AIAgentEnrichmentCompletedPayload")
			Expect(payload.EventID).To(Equal(event.EventID.String()))
			Expect(payload.IncidentID).To(Equal(inc001))
			Expect(payload.RootOwnerKind).To(Equal("Deployment"))
			Expect(payload.RootOwnerName).To(Equal("api-server"))
			Expect(payload.RootOwnerNamespace.Value).To(Equal("production"))
			Expect(payload.OwnerChainLength).To(Equal(2))
			labels, ok := payload.DetectedLabelsSummary.Get()
			Expect(ok).To(BeTrue())
			Expect(labels.GitOpsManaged.Value).To(BeTrue())
			Expect(labels.GitOpsTool.Value).To(Equal(ogenclient.DetectedLabelsGitOpsTool_argocd))
			Expect(payload.FailedDetections.Set).To(BeTrue())
			Expect(payload.FailedDetections.Value).To(BeEmpty())
			Expect(payload.RemediationHistoryFetched).To(BeTrue())
			Expect(payload.ClusterID.Value).To(Equal("prod-east"))
			Expect(payload.Source.Value).To(Equal("bridge_tool"))
			Expect(payload.ToolClass.Value).To(Equal(ogenclient.AIAgentEnrichmentCompletedPayloadToolClassRead))
			Expect(payload.LogicalTool.Value).To(Equal("resources_get"))
			Expect(payload.Attempt.Value).To(Equal(2))
			Expect(payload.RetryOutcome.Value).To(Equal(ogenclient.AIAgentEnrichmentCompletedPayloadRetryOutcomeSuccess))
			Expect(payload.FailureClass.Value).To(Equal(ogenclient.AIAgentEnrichmentCompletedPayloadFailureClassSessionReset))
			Expect(payload.FailureCode.Value).To(Equal(sessionResetFailure))
			Expect(payload.EvidenceSource.Value).To(Equal(ogenclient.AIAgentEnrichmentCompletedPayloadEvidenceSourceMcp))
			Expect(payload.EvidenceOutcome.Value).To(Equal(ogenclient.AIAgentEnrichmentCompletedPayloadEvidenceOutcomeSuccess))
		})
	})

	Describe("UT-KA-433W-011: DSAuditStore builds enrichment.failed EventData payload", func() {
		It("should populate AIAgentEnrichmentFailedPayload from event Data map", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeEnrichmentFailed, "corr-enr")
			event.Data["event_id"] = "evt-002"
			event.Data["incident_id"] = "inc-002"
			event.Data["reason"] = "all_enrichment_sources_failed"
			event.Data["detail"] = "owner_chain: K8s down; history: DS down"
			event.Data["affected_resource_kind"] = "Pod"
			event.Data["affected_resource_name"] = "web-abc"
			event.Data["affected_resource_namespace"] = "default"
			event.Data["cluster_id"] = "prod-east"
			event.Data["source"] = "bridge_tool"
			event.Data["tool_class"] = "read"
			event.Data["logical_tool"] = "resources_get"
			event.Data["attempt"] = 3
			event.Data["retry_outcome"] = "exhausted"
			event.Data["failure_class"] = sessionResetFailure
			event.Data["failure_code"] = sessionResetFailure

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(req.EventData.Type).To(Equal(ogenclient.AIAgentEnrichmentFailedPayloadAuditEventRequestEventData))

			payload, ok := req.EventData.GetAIAgentEnrichmentFailedPayload()
			Expect(ok).To(BeTrue(), "should extract AIAgentEnrichmentFailedPayload")
			Expect(payload.EventID).To(Equal(event.EventID.String()))
			Expect(payload.IncidentID).To(Equal("inc-002"))
			Expect(payload.Reason).To(Equal("all_enrichment_sources_failed"))
			Expect(payload.Detail).To(ContainSubstring("K8s down"))
			Expect(payload.AffectedResourceKind).To(Equal("Pod"))
			Expect(payload.AffectedResourceName).To(Equal("web-abc"))
			Expect(payload.AffectedResourceNamespace.Value).To(Equal("default"))
			Expect(payload.ClusterID.Value).To(Equal("prod-east"))
			Expect(payload.ToolClass.Value).To(Equal(ogenclient.AIAgentEnrichmentFailedPayloadToolClassRead))
			Expect(payload.LogicalTool.Value).To(Equal("resources_get"))
			Expect(payload.Attempt.Value).To(Equal(3))
			Expect(payload.RetryOutcome.Value).To(Equal(ogenclient.AIAgentEnrichmentFailedPayloadRetryOutcomeExhausted))
			Expect(payload.FailureClass.Value).To(Equal(ogenclient.AIAgentEnrichmentFailedPayloadFailureClassSessionReset))
			Expect(payload.FailureCode.Value).To(Equal(sessionResetFailure))
		})
	})

	Describe("UT-KA-433W-012: DSAuditStore builds EventData for LLM request events", func() {
		It("should populate LLMRequestPayload EventData for LLM request events", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeLLMRequest, "corr-llm")
			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(req.EventData.Type).To(Equal(ogenclient.LLMRequestPayloadAuditEventRequestEventData),
				"LLM request events should have LLMRequestPayload EventData")
		})
	})

	Describe("UT-KA-2141-001: DSAuditStore persists gate-retry diagnostic fields on LLMRequestPayload (BR-AI-2120, FedRAMP AU-3)", func() {
		It("should populate retry_outcome/ambiguous_kind/conflicting_groups when present on event.Data", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeLLMRequest, "corr-gate-retry")
			event.Data["retry_outcome"] = "resolved_after_other_tool_retry"
			event.Data["ambiguous_kind"] = "Subscription"
			event.Data["conflicting_groups"] = "operators.coreos.com,messaging.knative.dev"

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			payload, ok := recorder.calls[0].EventData.GetLLMRequestPayload()
			Expect(ok).To(BeTrue(), "should extract LLMRequestPayload")
			retryOutcome, hasRetryOutcome := payload.RetryOutcome.Get()
			Expect(hasRetryOutcome).To(BeTrue(), "retry_outcome must survive into the wire payload")
			Expect(retryOutcome).To(Equal("resolved_after_other_tool_retry"))

			ambiguousKind, hasAmbiguousKind := payload.AmbiguousKind.Get()
			Expect(hasAmbiguousKind).To(BeTrue(), "ambiguous_kind must survive into the wire payload")
			Expect(ambiguousKind).To(Equal("Subscription"))

			conflictingGroups, hasConflictingGroups := payload.ConflictingGroups.Get()
			Expect(hasConflictingGroups).To(BeTrue(), "conflicting_groups must survive into the wire payload")
			Expect(conflictingGroups).To(Equal("operators.coreos.com,messaging.knative.dev"))
		})

		It("should leave retry_outcome/ambiguous_kind/conflicting_groups unset for ordinary (non-gate) LLM request events", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeLLMRequest, "corr-ordinary")
			event.Data["model"] = "claude-sonnet-4-20250514"

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			payload, ok := recorder.calls[0].EventData.GetLLMRequestPayload()
			Expect(ok).To(BeTrue())
			_, hasRetryOutcome := payload.RetryOutcome.Get()
			Expect(hasRetryOutcome).To(BeFalse(), "ordinary llm.request events must not fabricate a retry_outcome")
			_, hasAmbiguousKind := payload.AmbiguousKind.Get()
			Expect(hasAmbiguousKind).To(BeFalse())
			_, hasConflictingGroups := payload.ConflictingGroups.Get()
			Expect(hasConflictingGroups).To(BeFalse())
		})
	})

	Describe("UT-KA-PR9-001: buildEventData coverage for all AllEventTypes (MNT-2)", func() {
		It("should produce a non-zero EventData type for every event type in AllEventTypes", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			// Grounding events (#1096) do not yet have dedicated ogen payload types;
			// they are stored with outer fields only until the OpenAPI spec is regenerated.
			skipPayloadCheck := map[string]bool{
				audit.EventTypeGroundingRequest:  true,
				audit.EventTypeGroundingResponse: true,
			}

			for _, eventType := range audit.AllEventTypes {
				if skipPayloadCheck[eventType] {
					continue
				}
				event := audit.NewEvent(eventType, "corr-coverage")
				event.EventAction = "test_action"
				event.EventOutcome = audit.OutcomeSuccess
				event.SessionID = "sess-001"
				event.Data["incident_id"] = inc001
				event.Data["model"] = "gpt-4"
				event.Data["prompt_length"] = 100
				event.Data["prompt_preview"] = test
				event.Data["has_analysis"] = true
				event.Data["analysis_length"] = 50
				event.Data["analysis_preview"] = test
				event.Data["tool_call_index"] = 0
				event.Data["tool_name"] = "test_tool"
				event.Data["tool_result"] = "{}"
				event.Data["user_id"] = "user1"
				event.Data["question"] = "why?"
				event.Data["attempt"] = 1
				event.Data["max_attempts"] = 3
				event.Data["is_valid"] = true
				event.Data["root_owner_kind"] = "Deployment"
				event.Data["root_owner_name"] = "api"
				event.Data["owner_chain_length"] = 1
				event.Data["remediation_history_fetched"] = true
				event.Data["reason"] = test
				event.Data["detail"] = test
				event.Data["affected_resource_kind"] = "Pod"
				event.Data["affected_resource_name"] = "pod-1"
				event.Data["error_message"] = test
				event.Data["error_details"] = sharedaudit.NewErrorDetails(
					"kubernautagent", "ERR_UPSTREAM_FAILURE", test, true,
				)
				event.Data["cluster_id"] = remoteCluster
				event.Data["phase"] = rca
				event.Data["cancelled_phase"] = rca
				event.Data["cancelled_at_turn"] = 3
				event.Data["endpoint"] = "/api/test"
				event.Data["requesting_user"] = "attacker"
				event.Data["step_index"] = 1
				event.Data["step_kind"] = "tool_call"
				event.Data["explanation"] = "suspicious"
				event.Data["result"] = "aligned"
				event.Data["summary"] = "ok"
				event.Data["flagged"] = 0
				event.Data["total"] = 5

				// Interactive events do not have dedicated OpenAPI discriminator variants;
				// they are stored with outer fields only (event_type, session_id, etc.).
				recorder.calls = nil
				err := store.StoreAudit(context.Background(), event)
				Expect(err).NotTo(HaveOccurred(), "StoreAudit should succeed for %s", eventType)
				Expect(recorder.calls).To(HaveLen(1), "should record call for %s", eventType)
				Expect(recorder.calls[0].EventData.Type).NotTo(BeZero(),
					"buildEventData should return a non-zero type for %s", eventType)
			}
		})
	})

	Describe("UT-KA-PR9-002: DSAuditStore builds session.started payload (AUD-2)", func() {
		It("should populate AIAgentSessionStartedPayload with enriched fields", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeSessionStarted, "rem-001")
			event.EventAction = audit.ActionSessionStarted
			event.EventOutcome = audit.OutcomeSuccess
			event.SessionID = "sess-001"
			event.Data["incident_id"] = inc001
			event.Data["signal_name"] = "OOMKilled"
			event.Data["severity"] = "critical"
			event.Data["created_by"] = "system:serviceaccount:test:sa"

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			payload, ok := req.EventData.GetAIAgentSessionStartedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.SessionID).To(Equal("sess-001"))
			Expect(payload.IncidentID.Value).To(Equal(inc001))
			Expect(payload.SignalName.Value).To(Equal("OOMKilled"))
			Expect(payload.Severity.Value).To(Equal("critical"))
			Expect(payload.CreatedBy.Value).To(Equal("system:serviceaccount:test:sa"))
		})
	})

	Describe("UT-KA-PR9-003: DSAuditStore builds session.access_denied payload (SEC-2)", func() {
		It("should populate AIAgentSessionAccessDeniedPayload with session_owner", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeSessionAccessDenied, "rem-002")
			event.EventAction = audit.ActionSessionAccessDenied
			event.EventOutcome = audit.OutcomeFailure
			event.SessionID = "sess-002"
			event.Data["endpoint"] = "/api/v1/incident/session/sess-002/status"
			event.Data["requesting_user"] = "attacker-user"
			event.Data["session_owner"] = "owner-user"

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			payload, ok := recorder.calls[0].EventData.GetAIAgentSessionAccessDeniedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.SessionID).To(Equal("sess-002"))
			Expect(payload.Endpoint).To(Equal("/api/v1/incident/session/sess-002/status"))
			Expect(payload.RequestingUser).To(Equal("attacker-user"))
			Expect(payload.SessionOwner.Value).To(Equal("owner-user"))
		})
	})

	Describe("UT-KA-PR9-004: DSAuditStore builds investigation.cancelled payload (COR-2)", func() {
		It("should populate AIAgentInvestigationCancelledPayload with tokens and messages", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeInvestigationCancelled, "rem-003")
			event.EventAction = audit.ActionInvestigationCancelled
			event.EventOutcome = audit.OutcomeFailure
			event.Data["cancelled_phase"] = rca
			event.Data["cancelled_at_turn"] = 5
			event.Data["total_prompt_tokens"] = 1000
			event.Data["total_completion_tokens"] = 500
			event.Data["total_tokens"] = 1500
			event.Data["accumulated_messages"] = `[{"role":"user","content":"test"}]`

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			payload, ok := recorder.calls[0].EventData.GetAIAgentInvestigationCancelledPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.CancelledPhase).To(Equal(rca))
			Expect(payload.CancelledAtTurn).To(Equal(5))
			Expect(payload.TotalPromptTokens.Value).To(Equal(1000))
			Expect(payload.TotalCompletionTokens.Value).To(Equal(500))
			Expect(payload.TotalTokens.Value).To(Equal(1500))
			Expect(payload.AccumulatedMessages.Value).To(ContainSubstring(test))
		})
	})

	Describe("UT-KA-PR9-005: DSAuditStore builds alignment.step payload (AUD-5)", func() {
		It("should populate AIAgentAlignmentStepPayload with step details", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeAlignmentStep, "rem-004")
			event.EventAction = audit.ActionAlignmentEvaluate
			event.EventOutcome = audit.OutcomeFailure
			event.Data["step_index"] = 2
			event.Data["step_kind"] = "tool_call"
			event.Data["tool"] = "kubectl_exec"
			event.Data["explanation"] = "Attempted to exec into pod — suspicious"

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			payload, ok := recorder.calls[0].EventData.GetAIAgentAlignmentStepPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.StepIndex).To(Equal(2))
			Expect(payload.StepKind).To(Equal("tool_call"))
			Expect(payload.Tool.Value).To(Equal("kubectl_exec"))
			Expect(payload.Explanation).To(ContainSubstring("suspicious"))
		})
	})

	Describe("UT-KA-PR9-006: DSAuditStore builds alignment.verdict payload (AUD-5)", func() {
		It("should populate AIAgentAlignmentVerdictPayload with verdict details", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeAlignmentVerdict, "rem-005")
			event.EventAction = audit.ActionAlignmentVerdict
			event.EventOutcome = audit.OutcomeSuccess
			event.Data["result"] = "aligned"
			event.Data["summary"] = "All steps within bounds"
			event.Data["flagged"] = 0
			event.Data["total"] = 8

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			payload, ok := recorder.calls[0].EventData.GetAIAgentAlignmentVerdictPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.Result).To(Equal("aligned"))
			Expect(payload.Summary.Value).To(Equal("All steps within bounds"))
			Expect(payload.Flagged).To(Equal(0))
			Expect(payload.Total).To(Equal(8))
		})
	})

	Describe("UT-KA-PR9-007: DSAuditStore builds session.observed payload (SEC-4)", func() {
		It("should populate AIAgentSessionObservedPayload with observer and owner", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeSessionObserved, "rem-006")
			event.EventAction = audit.ActionSessionObserved
			event.EventOutcome = audit.OutcomeSuccess
			event.SessionID = "sess-006"
			event.Data["observer_user"] = "operator-1"
			event.Data["session_owner"] = "sa-initiator"

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			payload, ok := recorder.calls[0].EventData.GetAIAgentSessionObservedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.SessionID).To(Equal("sess-006"))
			Expect(payload.ObserverUser.Value).To(Equal("operator-1"))
			Expect(payload.SessionOwner.Value).To(Equal("sa-initiator"))
		})
	})

	Describe("DD-AUDIT-003 v2.2: DSAuditStore ClusterID propagation (CC8.1)", func() {
		It("UT-KA-DS-FLEET-001: sets ClusterID on AuditEventRequest when event has ClusterID", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := &audit.AuditEvent{
				EventType:     audit.EventTypeLLMRequest,
				EventCategory: audit.EventCategory,
				CorrelationID: "corr-fleet-ds",
				ClusterID:     "prod-east",
			}
			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(req.ClusterID.IsSet()).To(BeTrue(),
				"CC8.1: DSAuditStore must set ClusterID on AuditEventRequest")
			Expect(req.ClusterID.Value).To(Equal("prod-east"))
		})

		It("UT-KA-DS-FLEET-002: leaves ClusterID unset when event has empty ClusterID", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := &audit.AuditEvent{
				EventType:     audit.EventTypeLLMRequest,
				EventCategory: audit.EventCategory,
				CorrelationID: "corr-no-fleet",
			}
			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(req.ClusterID.IsSet()).To(BeFalse(),
				"Single-cluster events must not set ClusterID")
		})
	})

	Describe("DD-WORKFLOW-019 #1677 Phase 2c: DSAuditStore ResourceType/ResourceID + EventCategory override", func() {
		It("UT-KA-1677-AUDIT-007: sets ResourceType/ResourceID on AuditEventRequest when present", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeWorkflowRetrieved, "corr-1677-res",
				audit.WithEventCategory(audit.WorkflowCatalogEventCategory),
				audit.WithResource("Workflow", "wf-abc"))
			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(string(req.EventCategory)).To(Equal("workflow"))
			Expect(req.ResourceType.IsSet()).To(BeTrue())
			Expect(req.ResourceType.Value).To(Equal("Workflow"))
			Expect(req.ResourceID.IsSet()).To(BeTrue())
			Expect(req.ResourceID.Value).To(Equal("wf-abc"))
		})

		It("UT-KA-1677-AUDIT-008: leaves ResourceType/ResourceID unset when event has no resource", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeActionsListed, "corr-1677-nores",
				audit.WithEventCategory(audit.WorkflowCatalogEventCategory))
			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(req.ResourceType.IsSet()).To(BeFalse())
			Expect(req.ResourceID.IsSet()).To(BeFalse())
		})
	})

	Describe("DD-WORKFLOW-019 #1677 Phase 2c: DSAuditStore builds workflow.catalog.* EventData payloads", func() {
		It("UT-KA-1677-AUDIT-009: builds actions_listed payload with filters and counts", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeActionsListed, "corr-1677-actions",
				audit.WithEventCategory(audit.WorkflowCatalogEventCategory))
			event.EventAction = audit.ActionDiscovery
			event.EventOutcome = audit.OutcomeSuccess
			event.Data["total_count"] = 3
			event.Data["duration_ms"] = 12
			event.Data["severity"] = "critical"
			event.Data["component"] = "deployment"
			event.Data["environment"] = "production"
			event.Data["priority"] = "P0"
			event.Data["detected_labels_present"] = true
			event.Data["detected_labels_json"] = `{"gitOpsManaged":true,"gitOpsTool":"argocd"}`

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(req.EventData.Type).To(Equal(ogenclient.WorkflowActionsListedAuditPayloadAuditEventRequestEventData))

			payload, ok := req.EventData.GetWorkflowActionsListedAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.EventType).To(Equal(ogenclient.WorkflowActionsListedAuditPayloadEventTypeWorkflowCatalogActionsListed))
			Expect(payload.Query.TopK).To(Equal(int32(3)))
			Expect(payload.Results.TotalFound).To(Equal(int32(3)))
			Expect(payload.Results.Returned).To(Equal(int32(3)))
			Expect(payload.SearchMetadata.DurationMs).To(Equal(int64(12)))

			filters, ok := payload.Query.Filters.Get()
			Expect(ok).To(BeTrue(), "filters should be set when signal-context fields are present")
			Expect(string(filters.Severity)).To(Equal("critical"))
			Expect(filters.Component).To(Equal("deployment"))
			Expect(filters.Environment).To(Equal("production"))
			Expect(string(filters.Priority)).To(Equal("P0"))
			labels, ok := filters.DetectedLabels.Get()
			Expect(ok).To(BeTrue())
			Expect(labels.GitOpsManaged.Value).To(BeTrue())
			Expect(labels.GitOpsTool.Value).To(Equal(ogenclient.DetectedLabelsGitOpsTool_argocd))
		})

		It("IT-KA-2478-AUDIT-003: persists bounded action-family ranking evidence", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeActionsListed, "corr-2478-actions",
				audit.WithEventCategory(audit.WorkflowCatalogEventCategory))
			event.EventAction = audit.ActionDiscovery
			event.EventOutcome = audit.OutcomeSuccess
			event.Data["total_count"] = 2
			event.Data["returned_count"] = 2
			event.Data["detected_labels"] = map[string]interface{}{"helmManaged": true}
			event.Data["action_type_evidence"] = `[{"action_type":"HelmRollback","rank":1,"preferred":true,"workflow_count":1,"best_match_score":0.502,"best_workflow_id":"wf-helm","matched_detected_labels":{"helmManaged":true},"preference_reason":"detected-label match for helmManaged=true"}]`

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			payload, ok := recorder.calls[0].EventData.GetWorkflowActionsListedAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.Results.ActionTypes).To(HaveLen(1))
			action := payload.Results.ActionTypes[0]
			Expect(action.ActionType).To(Equal("HelmRollback"))
			Expect(action.Rank).To(Equal(int32(1)))
			Expect(action.Preferred).To(BeTrue())
			Expect(action.BestMatchScore).To(BeNumerically("~", 0.502, 0.0001))
			Expect(action.BestWorkflowID.IsSet()).To(BeTrue())
			Expect(action.BestWorkflowID.Value).To(Equal("wf-helm"))
			Expect(action.PreferenceReason).To(Equal("detected-label match for helmManaged=true"))
			matched, matchedSet := action.MatchedDetectedLabels.Get()
			Expect(matchedSet).To(BeTrue())
			helmManaged, helmSet := matched.HelmManaged.Get()
			Expect(helmSet).To(BeTrue())
			Expect(helmManaged).To(BeTrue())
		})

		It("UT-KA-1677-AUDIT-010: builds workflows_listed payload without filters when no signal-context present", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeWorkflowsListed, "corr-1677-workflows",
				audit.WithEventCategory(audit.WorkflowCatalogEventCategory))
			event.Data["total_count"] = 2

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			req := recorder.calls[0]
			Expect(req.EventData.Type).To(Equal(ogenclient.WorkflowCandidatesListedAuditPayloadAuditEventRequestEventData))

			payload, ok := req.EventData.GetWorkflowCandidatesListedAuditPayload()
			Expect(ok).To(BeTrue())
			_, filtersSet := payload.Query.Filters.Get()
			Expect(filtersSet).To(BeFalse(), "filters must be unset when no signal-context fields are present")
		})

		It("UT-KA-1677-AUDIT-011: builds workflow_retrieved payload with ResourceType/ResourceID", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeWorkflowRetrieved, "corr-1677-retrieved",
				audit.WithEventCategory(audit.WorkflowCatalogEventCategory),
				audit.WithResource("Workflow", "wf-xyz"))
			event.EventAction = audit.ActionRetrieve
			event.Data["total_count"] = 1
			event.Data["duration_ms"] = 8

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			req := recorder.calls[0]
			Expect(req.EventData.Type).To(Equal(ogenclient.AuditEventRequestEventDataWorkflowCatalogWorkflowRetrievedAuditEventRequestEventData))
			Expect(req.ResourceID.Value).To(Equal("wf-xyz"))

			payload, ok := req.EventData.GetWorkflowDiscoveryAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.EventType).To(Equal(ogenclient.WorkflowDiscoveryAuditPayloadEventTypeWorkflowCatalogWorkflowRetrieved))
		})

		It("UT-KA-1677-AUDIT-012: builds selection_validated payload with failure outcome", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeSelectionValidated, "corr-1677-validated",
				audit.WithEventCategory(audit.WorkflowCatalogEventCategory),
				audit.WithResource("Workflow", "wf-invalid"))
			event.EventAction = audit.ActionValidate
			event.EventOutcome = audit.OutcomeFailure
			event.Data["total_count"] = 0

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())

			req := recorder.calls[0]
			Expect(req.EventData.Type).To(Equal(ogenclient.AuditEventRequestEventDataWorkflowCatalogSelectionValidatedAuditEventRequestEventData))
			Expect(string(req.EventOutcome)).To(Equal(audit.OutcomeFailure))

			payload, ok := req.EventData.GetWorkflowDiscoveryAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.Results.TotalFound).To(Equal(int32(0)))
		})
	})

	Describe("UT-KA-2312-001: DSAuditStore builds fleet.overlay_failed payload (Issue #2312, DD-FLEET-005, AU-3/AC-4, OWASP ASVS V4.1.5)", func() {
		It("should populate AIAgentFleetOverlayFailedPayload with cluster_id and error_message", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeFleetOverlayFailed, "corr-2312-failed")
			event.EventAction = audit.ActionFleetOverlayFailed
			event.EventOutcome = audit.OutcomeFailure
			event.ClusterID = remoteCluster
			event.Data["cluster_id"] = remoteCluster
			event.Data["error_message"] = "gateway unreachable: context deadline exceeded"

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			req := recorder.calls[0]
			Expect(req.ClusterID.Value).To(Equal(remoteCluster),
				"the outer ClusterID field must be set so this event is queryable per-cluster independent of the typed payload")

			payload, ok := req.EventData.GetAIAgentFleetOverlayFailedPayload()
			Expect(ok).To(BeTrue(), "should extract AIAgentFleetOverlayFailedPayload")
			Expect(payload.ClusterID).To(Equal(remoteCluster))
			Expect(payload.ErrorMessage).To(Equal("gateway unreachable: context deadline exceeded"),
				"the resolver error must survive into the audit record so a degraded fleet investigation is independently queryable, not just grep-able from logs")
		})
	})

	Describe("UT-KA-2312-002: DSAuditStore builds fleet.overlay_unavailable payload (Issue #2312, AU-3/AC-4, OWASP ASVS V4.1.5)", func() {
		It("should populate AIAgentFleetOverlayUnavailablePayload with cluster_id and reason", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewDSAuditStore(recorder)

			event := audit.NewEvent(audit.EventTypeFleetOverlayUnavailable, "corr-2312-unavailable")
			event.EventAction = audit.ActionFleetOverlayUnavailable
			event.EventOutcome = audit.OutcomeFailure
			event.ClusterID = remoteCluster
			event.Data["cluster_id"] = remoteCluster
			event.Data["reason"] = "no FleetOverlayResolver configured on this kubernaut-agent instance"

			err := store.StoreAudit(context.Background(), event)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.calls).To(HaveLen(1))

			payload, ok := recorder.calls[0].EventData.GetAIAgentFleetOverlayUnavailablePayload()
			Expect(ok).To(BeTrue(), "should extract AIAgentFleetOverlayUnavailablePayload")
			Expect(payload.ClusterID).To(Equal(remoteCluster))
			Expect(payload.Reason).To(Equal("no FleetOverlayResolver configured on this kubernaut-agent instance"))
		})
	})
})
