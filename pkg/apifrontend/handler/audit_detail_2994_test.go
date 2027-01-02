package handler_test

import (
	"net/http"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
)

// BR-AUDIT-005 (#2994 Slice 1): mcp.session_init and the stub-path
// tool.executed Detail maps must use the keys audit.store_adapter reads, or
// REQUIRED payload fields persist empty and one sibling records a fabricated
// outcome (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0 V16.2.1/V16.2.4/V16.5.3).
var _ = Describe("MCP handler audit detail keys (#2994)", func() {
	It("UT-AF-2994-002: session_init carries mcp_session_id matching the assigned session", func() {
		spy := &handlerAuditSpy{}
		h, err := handler.NewMCPHandler(handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0",
			Enabled:       true,
			Auditor:       spy,
		})
		Expect(err).NotTo(HaveOccurred())

		sessionID := mcpInitialize(h, nil)
		Expect(sessionID).NotTo(BeEmpty())

		events := spy.eventsByType(audit.EventMCPSessionInit)
		Expect(events).To(HaveLen(1), "expected exactly one mcp.session_init event")
		Expect(events[0].Detail).To(HaveKeyWithValue("mcp_session_id", sessionID),
			"BR-AUDIT-005/AU-3: buildMCPSessionInitPayload reads mcp_session_id; without it the REQUIRED field persists empty")
	})

	It("UT-AF-2994-003: stub tool.executed records the actual outcome and execution duration", func() {
		spy := &handlerAuditSpy{}
		h, err := handler.NewMCPHandler(handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0",
			Enabled:       true,
			Auditor:       spy,
		})
		Expect(err).NotTo(HaveOccurred())

		sessionID := mcpInitialize(h, nil)
		status, body := mcpCallTool(h, sessionID, "kubernaut_list_approval_requests", map[string]any{}, nil)
		Expect(status).To(Equal(http.StatusOK), body)

		events := spy.eventsByType(audit.EventToolExecuted)
		Expect(events).To(HaveLen(1), "expected exactly one tool.executed event")
		detail := events[0].Detail
		Expect(detail["tool_outcome"]).To(Equal("success"),
			"AU-3: the stub call returns a result; hardcoding failure fabricates the record")
		Expect(detail).To(HaveKey("execution_duration_ms"),
			"BR-AUDIT-005/AU-3: buildToolExecutedPayload reads execution_duration_ms; without it the REQUIRED field persists empty")
		duration, convErr := strconv.Atoi(detail["execution_duration_ms"])
		Expect(convErr).NotTo(HaveOccurred())
		Expect(duration).To(BeNumerically(">=", 0))
	})
})
