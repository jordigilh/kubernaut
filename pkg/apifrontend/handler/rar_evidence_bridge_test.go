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

package handler_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	kinfra "github.com/jordigilh/kubernaut/test/infrastructure"
)

// ────────────────────────────────────────────────────────────────────────────
// IT-AF-2761 — kubernaut_list_approval_request_evidence through the
// production MCP bridge dispatch path (Wiring Manifest, docs/tests/2761/
// IMPLEMENTATION_PLAN.md). Grounded in the #2760 review-binding harness.
// ────────────────────────────────────────────────────────────────────────────

const rarEvidenceTool = "kubernaut_list_approval_request_evidence"

var _ = Describe("MCP bridge: kubernaut_list_approval_request_evidence (#2761)", func() {
	reviewer := &auth.UserIdentity{Username: "reviewer-2761", Groups: []string{"remediation-approver"}, Issuer: "test"}
	viewer := &auth.UserIdentity{Username: "viewer-2761", Groups: []string{"observability"}, Issuer: "test"}

	// personaRBAC mirrors the LoadPersonaTools contract for the two personas
	// under test: the narrow approver grant vs a read-only viewer.
	personaRBAC := func() *mapAuthorizer {
		personas, err := kinfra.LoadPersonaTools()
		Expect(err).NotTo(HaveOccurred())
		return &mapAuthorizer{roles: personas}
	}

	rarEvidenceDS := func() *ds.MockClient {
		return &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
			Expect(opts.CorrelationID).To(Equal("rr-2761"), "the bridge handler must derive the correlation from the RAR")
			if opts.Limit == 200 {
				// whole-correlation case-scan view
				return ds.CorrelationAuditPage{Total: 1, Limit: opts.Limit, Offset: opts.Offset, PaginationKnown: true}, nil
			}
			return ds.CorrelationAuditPage{
				Events: []ds.CorrelationAuditEvent{{
					EventID:   "e-2761-1",
					Version:   "1",
					EventType: "remediation.request.created",
					Category:  "compliance",
					Action:    "create",
					Outcome:   "success",
					ActorType: "user",
					ActorID:   "reviewer-2761",
					// group-ful related resource (fixture ground-truth rule)
					ResourceKind:  "Deployment",
					ResourceName:  "payments-api",
					CorrelationID: "rr-2761",
					Namespace:     "payments",
				}},
				Total:           1,
				Limit:           opts.Limit,
				Offset:          opts.Offset,
				PaginationKnown: true,
			}, nil
		}}
	}

	newHandler := func(authorizer *mapAuthorizer) (http.Handler, *fakeAuditor) {
		auditor := &fakeAuditor{}
		rar := reviewBoundRAR("rar-2761", "uid-2761", "reviewed change")
		rar.Spec.RemediationRequestRef.Name = "rr-2761"
		cfg := handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:          newFakeDynamicClient(),
				TypedClient:        newBridgeTypedClient(rar),
				DSClient:           rarEvidenceDS(),
				Namespace:          "default",
				Authorizer:         authorizer,
				Auditor:            auditor,
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 5,
			},
		}
		h, err := handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())
		return h, auditor
	}

	It("IT-AF-2761-001: bridge registers the tool; approver granted, viewer denied (AC-6 fail-closed)", func() {
		h, _ := newHandler(personaRBAC())
		sessionID := mcpInitialize(h, reviewer)

		// Approver dispatch through the production path.
		status, result := mcpCallTool(h, sessionID, rarEvidenceTool, map[string]any{"name": "rar-2761"}, reviewer)
		Expect(status).To(Equal(200))
		Expect(isErrorResult(result)).To(BeFalse(), "approver must read evidence: %s", result)
		Expect(extractTextContent(result)).To(ContainSubstring("rar_name"))

		// Viewer: no grant, guard-level denial, never an envelope state.
		viewerSession := mcpInitialize(h, viewer)
		_, denied := mcpCallTool(h, viewerSession, rarEvidenceTool, map[string]any{"name": "rar-2761"}, viewer)
		Expect(isErrorResult(denied)).To(BeTrue(), "viewer must be denied at the RBAC guard")
		Expect(extractTextContent(denied)).To(ContainSubstring("permission denied"))
	})

	It("IT-AF-2761-002: registration surfaces and the narrow persona grant", func() {
		// mcpToolRegistry catalog (agentcard skills and tools/list derive from it)
		Expect(handler.DefaultMCPTools(true)).To(ContainElement(HaveField("Name", rarEvidenceTool)))

		// Persona contract: approver-only narrow grant (AC-6).
		personas, err := kinfra.LoadPersonaTools()
		Expect(err).NotTo(HaveOccurred())
		Expect(personas["remediation-approver"]).To(ContainElement(rarEvidenceTool))
		Expect(personas["observability"]).NotTo(ContainElement(rarEvidenceTool))
		Expect(personas["l3-audit"]).NotTo(ContainElement(rarEvidenceTool))
	})

	It("IT-AF-2761-003: production dispatch returns the typed result envelope", func() {
		h, _ := newHandler(personaRBAC())
		sessionID := mcpInitialize(h, reviewer)
		_, result := mcpCallTool(h, sessionID, rarEvidenceTool, map[string]any{"name": "rar-2761"}, reviewer)
		Expect(isErrorResult(result)).To(BeFalse(), "evidence read must succeed: %s", result)

		var envelope struct {
			RARName       string `json:"rar_name"`
			CorrelationID string `json:"correlation_id"`
			State         string `json:"state"`
			Truncated     bool   `json:"truncated"`
			Paging        struct {
				Total      int    `json:"total"`
				Limit      int    `json:"limit"`
				NextCursor string `json:"next_cursor"`
			} `json:"paging"`
			Events []struct {
				ID    string `json:"id"`
				Actor struct {
					Kind string `json:"kind"`
					Name string `json:"name"`
				} `json:"actor"`
				Resource string `json:"resource"`
			} `json:"events"`
		}
		Expect(json.Unmarshal([]byte(extractTextContent(result)), &envelope)).To(Succeed())
		Expect(envelope.RARName).To(Equal("rar-2761"))
		Expect(envelope.CorrelationID).To(Equal("rr-2761"))
		Expect(envelope.State).To(Equal("success"))
		Expect(envelope.Truncated).To(BeFalse())
		Expect(envelope.Paging.Limit).To(Equal(25))
		Expect(envelope.Paging.NextCursor).To(BeEmpty())
		Expect(envelope.Events).To(HaveLen(1))
		Expect(envelope.Events[0].ID).To(Equal("e-2761-1"))
		Expect(envelope.Events[0].Actor.Kind).To(Equal("human"))
		Expect(envelope.Events[0].Resource).To(Equal("Deployment/payments-api"))
	})

	// readEventFinder returns the tool_executed audit event for the evidence
	// read from the captured events (#2808 harness; nil when absent).
	var readEventFinder = func(auditor *fakeAuditor) *audit.Event {
		for _, event := range auditor.Events() {
			if event.Type == audit.EventToolExecuted && event.Detail["tool_name"] == rarEvidenceTool {
				return event
			}
		}
		return nil
	}

	It("IT-AF-2808-001: read trail fingerprints the RESOLVED correlation, not only the requested RAR identity (AU-12/CC7.2)", func() {
		h, auditor := newHandler(personaRBAC())
		sessionID := mcpInitialize(h, reviewer)
		auditor.Reset()

		_, result := mcpCallTool(h, sessionID, rarEvidenceTool, map[string]any{"name": "rar-2761"}, reviewer)
		Expect(isErrorResult(result)).To(BeFalse())

		readEvent := readEventFinder(auditor)
		Expect(readEvent).NotTo(BeNil(), "the evidence read must be audited")
		// Requested identity stays intact: the RAR the reviewer addressed (the
		// pre-resolution fingerprint domain is pinned by its preimage).
		Expect(readEvent.Detail["resource_name"]).To(Equal("rar-2761"))
		requestedSum := sha256.Sum256([]byte("rar-evidence:rar-2761"))
		Expect(readEvent.Detail["correlation_fingerprint"]).To(Equal("sha256:" + hex.EncodeToString(requestedSum[:])))
		// Post-resolution enrichment (#2808): the correlation the read
		// targeted (resolved server-side from the RAR's
		// RemediationRequestRef, even when the DS serves no events) —
		// the audit-lifecycle (non-echo) domain, so the tool_executed read
		// trail joins the #2749 console read trail for the same correlation.
		Expect(readEvent.Detail).To(HaveKey("resolved_correlation_fingerprint"))
		Expect(readEvent.Detail["resolved_correlation_fingerprint"]).To(Equal(auditlifecycle.CorrelationFingerprint("rr-2761")))
		for _, value := range readEvent.Detail {
			Expect(value).NotTo(ContainSubstring("rr-2761"), "the raw correlation is never echoed in the read trail")
		}
		// Read events never join the business correlation stream: the event's
		// own correlation id must not be the remediation correlation.
		Expect(readEvent.CorrelationID).NotTo(Equal("rr-2761"))
	})

	It("IT-AF-2808-003: a DS-failing read keeps the resolved fingerprint — the read targeted the correlation (CONTRACT §5 partial row, AU-12)", func() {
		// ReadPage fails after the RAR (and its RemediationRequestRef) was
		// fetched: the envelope carries the resolved correlation with a
		// degraded state and NO events. The trail must still attribute the
		// read to that correlation — losing attribution exactly when the DS
		// is degraded would blind CC7.2 reconstruction of what was attempted.
		failingDS := &ds.MockClient{QueryCorrelationAuditEventsFn: func(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
			Expect(opts.CorrelationID).To(Equal("rr-2761"))
			return ds.CorrelationAuditPage{}, fmt.Errorf("datastore degraded")
		}}
		rar := reviewBoundRAR("rar-2761", "uid-2761", "reviewed change")
		rar.Spec.RemediationRequestRef.Name = "rr-2761"
		auditor := &fakeAuditor{}
		cfg := handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:          newFakeDynamicClient(),
				TypedClient:        newBridgeTypedClient(rar),
				DSClient:           failingDS,
				Namespace:          "default",
				Authorizer:         personaRBAC(),
				Auditor:            auditor,
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 5,
			},
		}
		h, err := handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())
		sessionID := mcpInitialize(h, reviewer)

		_, result := mcpCallTool(h, sessionID, rarEvidenceTool, map[string]any{"name": "rar-2761"}, reviewer)
		Expect(isErrorResult(result)).To(BeFalse(), "a DS failure is a typed envelope state, never an error result")

		readEvent := readEventFinder(auditor)
		Expect(readEvent).NotTo(BeNil())
		Expect(readEvent.Detail).To(HaveKeyWithValue("resolved_correlation_fingerprint", auditlifecycle.CorrelationFingerprint("rr-2761")))
		for _, value := range readEvent.Detail {
			Expect(value).NotTo(ContainSubstring("rr-2761"), "the raw correlation is never echoed in the read trail")
		}
	})

	It("IT-AF-2808-002: unresolvable correlation leaves the resolved fingerprint absent (AU-12 fail-closed)", func() {
		// A RAR whose RemediationRequestRef is empty resolves no correlation;
		// the trail must not fabricate a resolved fingerprint (a fingerprint of
		// the empty string would falsely join every unresolvable read).
		noRef := reviewBoundRAR("rar-2761", "uid-2761", "reviewed change")
		noRef.Spec.RemediationRequestRef.Name = ""
		auditor := &fakeAuditor{}
		cfg := handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:          newFakeDynamicClient(),
				TypedClient:        newBridgeTypedClient(noRef),
				DSClient:           rarEvidenceDS(),
				Namespace:          "default",
				Authorizer:         personaRBAC(),
				Auditor:            auditor,
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 5,
			},
		}
		h, err := handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())
		sessionID := mcpInitialize(h, reviewer)

		_, result := mcpCallTool(h, sessionID, rarEvidenceTool, map[string]any{"name": "rar-2761"}, reviewer)
		Expect(isErrorResult(result)).To(BeFalse())

		readEvent := readEventFinder(auditor)
		Expect(readEvent).NotTo(BeNil())
		Expect(readEvent.Detail).NotTo(HaveKey("resolved_correlation_fingerprint"))
	})

	It("IT-AF-2761-004: read trail carries RAR name + correlation fingerprint (AU-3/CC7.2)", func() {
		h, auditor := newHandler(personaRBAC())
		sessionID := mcpInitialize(h, reviewer)
		auditor.Reset()

		_, result := mcpCallTool(h, sessionID, rarEvidenceTool, map[string]any{"name": "rar-2761"}, reviewer)
		Expect(isErrorResult(result)).To(BeFalse())

		var readEvent *audit.Event
		for _, event := range auditor.Events() {
			if event.Type == audit.EventToolExecuted && event.Detail["tool_name"] == rarEvidenceTool {
				readEvent = event
				break
			}
		}
		Expect(readEvent).NotTo(BeNil(), "the evidence read must be audited")
		Expect(readEvent.UserID).To(Equal("reviewer-2761"))
		Expect(readEvent.Detail).To(HaveKeyWithValue("tool_outcome", "success"))
		Expect(readEvent.Detail).To(HaveKeyWithValue("resource_name", "rar-2761"))
		Expect(readEvent.Detail).To(HaveKey("correlation_fingerprint"))
		Expect(readEvent.Detail["correlation_fingerprint"]).To(HavePrefix("sha256:"))
		for _, value := range readEvent.Detail {
			Expect(value).NotTo(ContainSubstring("rr-2761"), "the raw correlation is never echoed in the read trail")
		}
	})
})
