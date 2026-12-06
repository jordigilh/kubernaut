package e2e_test

import (
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("MCP tool response validation", func() {
	It("UT-AF-2598-001 [BR-INTERACTIVE-001]: rejects notification-only responses", func() {
		_, _, err := parseMCPToolPayload(`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`, "rpc-notification")

		Expect(err).To(HaveOccurred())
	})

	It("UT-AF-2598-002 [BR-INTERACTIVE-001]: rejects a result for a different RPC request", func() {
		_, _, err := parseMCPToolPayload(`{"jsonrpc":"2.0","id":"other-request","result":{"content":[{"type":"text","text":"unexpected"}]}}`, "rpc-request")

		Expect(err).To(HaveOccurred())
	})

	It("UT-AF-2598-003 [BR-INTERACTIVE-001]: accepts a result for the requested RPC", func() {
		text, toolIsError, err := parseMCPToolPayload(`{"jsonrpc":"2.0","id":"rpc-request","result":{"content":[{"type":"text","text":"completed"}]}}`, "rpc-request")

		Expect(err).NotTo(HaveOccurred())
		Expect(toolIsError).To(BeFalse())
		Expect(text).To(Equal("completed"))
	})
})

// fetchReviewToken reads the approval request through the production MCP read
// tool and returns its reviewed-content binding token (#2760, DD-AF-018).
// A decision must present this token, so an E2E journey exercises the real
// read-then-decide sequence instead of fabricating the value.
func fetchReviewToken(token, sessionID, rarName, rpcID string) (string, error) {
	body := buildJSONRPC(rpcID, "tools/call", map[string]interface{}{
		"name":      "kubernaut_get_approval_request",
		"arguments": map[string]interface{}{"name": rarName},
	})
	raw, status, err := mcpPOST(token, sessionID, body)
	if err != nil {
		return "", fmt.Errorf("read approval request: %w", err)
	}
	if status >= 400 {
		return "", fmt.Errorf("read approval request returned status %d: %s", status, raw)
	}
	text, toolErr, err := parseMCPToolPayload(unwrapSSEDataLine(raw), rpcID)
	if err != nil {
		return "", fmt.Errorf("parse approval read: %w", err)
	}
	if toolErr {
		return "", fmt.Errorf("approval read returned a tool error: %s", text)
	}
	var payload struct {
		ReviewToken string `json:"review_token"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return "", fmt.Errorf("decode approval read payload: %w", err)
	}
	if payload.ReviewToken == "" {
		return "", fmt.Errorf("approval read payload has no review_token")
	}
	return payload.ReviewToken, nil
}
