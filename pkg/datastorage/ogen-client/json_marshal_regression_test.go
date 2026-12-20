package api_test

import (
	"encoding/json"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// Regression probes for issue #2895: upgrading the ogen generator so that
// std json.Marshal of unset Opt* values emits "null" instead of failing with
// "unexpected end of JSON input" (ogen upstream #660 / #1828, fixed in the
// generator directive pinned in gen.go).
//
// Business Requirement: BR-STORAGE-033 / BR-AUDIT-005 (audit payload
// integrity). Controls: FedRAMP AU-3, SOC2 CC7.2.

var _ = Describe("ogen client std-json marshal of unset Opt* values", func() {
	// UT-KA-2895-001: every unset Opt* scalar/complex type marshals via
	// encoding/json to "null" without error. Pre-fix (generator v1.20.1)
	// this failed with `json: error calling MarshalJSON ... unexpected end
	// of JSON input` — the exact defect reported in issue #2895.
	It("UT-KA-2895-001: marshals every unset Opt* value to null without error", func() {
		probes := []interface{}{
			api.OptString{},
			api.OptBool{},
			api.OptInt{},
			api.OptInt32{},
			api.OptInt64{},
			api.OptFloat32{},
			api.OptFloat64{},
			api.OptDateTime{},
			api.OptUUID{},
			api.OptNilString{},
			api.OptNilBool{},
			api.OptNilInt{},
			api.OptNilFloat64{},
			api.OptNilDateTime{},
			api.OptNilUUID{},
			api.OptNilStringArray{},
			api.OptErrorDetails{},
			api.OptNilDate{},
			api.OptExecutionHistoryEffectiveness{},
			api.OptEffectivenessAssessmentAuditPayloadPhase{},
			api.OptEffectivenessAssessmentAuditPayloadPreviousPhase{},
			api.OptRemediationOrchestratorAuditPayloadOutcome{},
			api.OptRemediationOrchestratorAuditPayloadFailurePhase{},
			api.OptRemediationOrchestratorAuditPayloadFailureReason{},
		}
		for _, p := range probes {
			b, err := json.Marshal(p)
			Expect(err).NotTo(HaveOccurred(), "type %T must marshal without error", p)
			Expect(string(b)).To(Equal("null"), "type %T must marshal to null when unset", p)
		}
	})

	// UT-KA-2895-002: sibling sweep — bare payload structs whose fields are
	// all optional must marshal at zero value without error (issue #2895
	// ask #3: cover all payloads, not just the flagged one).
	It("UT-KA-2895-002: marshals all-optional payload structs at zero value without error", func() {
		probes := []interface{}{
			api.ListLegalHoldsOKHoldsItem{},
			api.PlaceLegalHoldOK{},
			api.WorkflowCatalogUpdatedFields{},
			api.ExecutionHistoryVerification{},
		}
		for _, p := range probes {
			_, err := json.Marshal(p)
			Expect(err).NotTo(HaveOccurred(), "payload %T must marshal without error", p)
		}
	})

	// UT-KA-2895-003: the issue's failing scenario shape — a payload with
	// required fields set and every optional field unset must marshal
	// without error. Pre-fix this errored on the first unset Opt* field.
	It("UT-KA-2895-003: marshals a payload with required fields set and optional fields unset", func() {
		p := api.AIAgentInteractiveCompletedPayload{
			EventType: api.AIAgentInteractiveCompletedPayloadEventTypeAiagentInteractiveCompleted,
			EventID:   "evt-2895",
			SessionID: "sess-2895",
			// Reason (OptString) deliberately unset.
		}
		b, err := json.Marshal(p)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(ContainSubstring(`"reason":null`))
		Expect(string(b)).To(ContainSubstring(`"event_id":"evt-2895"`))
	})

	// UT-KA-2895-004: null round-trip — UnmarshalJSON of "null" decodes as
	// unset, and a set value round-trips through std json (ogen v1.27.0
	// contract change called out in issue #2895's breaking-change note).
	It("UT-KA-2895-004: null unmarshals to unset and set values round-trip", func() {
		var s api.OptString
		Expect(json.Unmarshal([]byte("null"), &s)).To(Succeed())
		Expect(s.Set).To(BeFalse(), "null must decode as unset")

		s = api.NewOptString("reason-value")
		b, err := json.Marshal(s)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal(`"reason-value"`))

		var back api.OptString
		Expect(json.Unmarshal(b, &back)).To(Succeed())
		Expect(back.Set).To(BeTrue())
		Expect(back.Value).To(Equal("reason-value"))
	})

	// UT-KA-2895-005: OptNilUUID null round-trip keeps the generator's
	// nullable semantics intact after the upgrade.
	It("UT-KA-2895-005: OptNilUUID null round-trip preserves nullable semantics", func() {
		id := uuid.New()
		o := api.NewOptNilUUID(id)
		b, err := json.Marshal(o)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal(`"` + id.String() + `"`))

		var back api.OptNilUUID
		Expect(json.Unmarshal([]byte("null"), &back)).To(Succeed())
		Expect(back.Set).To(BeTrue())
		Expect(back.Null).To(BeTrue(), "null must decode as the explicit-null variant, not unset")
	})
})
