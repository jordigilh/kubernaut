package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"runtime"

	"github.com/getkin/kin-openapi/openapi3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
)

// statusSSESpecPath resolves the committed OAS relative to this file, so
// the spec does not depend on the test's working directory.
func statusSSESpecPath() string {
	_, file, _, ok := runtime.Caller(0)
	ExpectWithOffset(1, ok).To(BeTrue())
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "api", "apifrontend", "openapi", "apifrontend-v1.yaml")
}

func loadStatusSSEOpenAPI() *openapi3.T {
	doc, err := openapi3.NewLoader().LoadFromFile(statusSSESpecPath())
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, doc.Validate(context.Background())).To(Succeed())
	return doc
}

// statusSSEResponseSchema resolves the /a2a/status 200 text/event-stream
// schema — the frame contract generated clients derive from.
func statusSSEResponseSchema(doc *openapi3.T) *openapi3.Schema {
	item := doc.Paths.Find("/a2a/status")
	ExpectWithOffset(1, item).NotTo(BeNil(), "the /a2a/status path must be declared")
	ExpectWithOffset(1, item.Post).NotTo(BeNil())
	response := item.Post.Responses.Status(http.StatusOK)
	ExpectWithOffset(1, response).NotTo(BeNil())
	content := response.Value.Content["text/event-stream"]
	ExpectWithOffset(1, content).NotTo(BeNil(), "the SSE media type must be declared")
	ExpectWithOffset(1, content.Schema).NotTo(BeNil())
	schema := content.Schema.Value
	ExpectWithOffset(1, schema.OneOf).To(HaveLen(2), "the SSE media type must carry the frame oneOf, not a bare string")
	return schema
}

// statusSubscribeRequestSchema resolves the /a2a/status request body schema.
func statusSubscribeRequestSchema(doc *openapi3.T) *openapi3.Schema {
	item := doc.Paths.Find("/a2a/status")
	ExpectWithOffset(1, item.Post).NotTo(BeNil())
	requestBody := item.Post.RequestBody
	ExpectWithOffset(1, requestBody).NotTo(BeNil())
	content := requestBody.Value.Content["application/json"]
	ExpectWithOffset(1, content).NotTo(BeNil())
	ExpectWithOffset(1, content.Schema).NotTo(BeNil())
	return content.Schema.Value
}

// statusFrameEnvelope mirrors the production SSE data payload
// (status_handler.go:459-462 and 478-483): a JSON-RPC notification envelope
// with no id, carrying the marshaled params of the real Go frame types.
func statusFrameEnvelope(method string, params any) map[string]any {
	data, err := json.Marshal(params)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	var decoded map[string]any
	ExpectWithOffset(1, json.Unmarshal(data, &decoded)).To(Succeed())
	return map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  decoded,
	}
}

// statusSchemaAccepts validates v against the schema with JSON Schema
// 2020-12 semantics (const, minLength) — the spec is OpenAPI 3.1.
func statusSchemaAccepts(schema *openapi3.Schema, v any) bool {
	return schema.VisitJSON(v, openapi3.EnableJSONSchema2020()) == nil
}

var _ = Describe("UT-AF-2971: /a2a/status SSE frame contract in the OAS", func() {
	It("UT-AF-2971-001 [BR-API-001, FedRAMP SI-10]: status/update frames from the real Go types satisfy the documented SSE schema", func() {
		doc := loadStatusSSEOpenAPI()
		schema := statusSSEResponseSchema(doc)

		By("mid-stream update with metadata")
		update := statusFrameEnvelope("status/update", handler.StatusUpdateParams{
			RRID:      "rr-0fd7ce7b49a7-784e8ea4",
			Phase:     "Executing",
			Timestamp: "2026-12-29T10:00:00Z",
			Final:     false,
			Metadata:  map[string]any{"namespace": "default", "target": "Pod/api-nginx"},
		})
		Expect(statusSchemaAccepts(schema, update)).To(BeTrue())

		By("terminal update: final=true, metadata omitted per omitempty")
		terminal := statusFrameEnvelope("status/update", handler.StatusUpdateParams{
			RRID:      "rr-0fd7ce7b49a7-784e8ea4",
			Phase:     "Completed",
			Timestamp: "2026-12-29T10:05:00Z",
			Final:     true,
		})
		Expect(statusSchemaAccepts(schema, terminal)).To(BeTrue())
	})

	It("UT-AF-2971-002 [BR-API-001, FedRAMP SI-10]: status/closing frames satisfy the documented SSE schema; wrong-method and unknown-member frames are rejected", func() {
		doc := loadStatusSSEOpenAPI()
		schema := statusSSEResponseSchema(doc)

		closing := statusFrameEnvelope("status/closing", handler.StatusClosingParams{
			Reason:    "token deadline approaching",
			Reconnect: true,
		})
		Expect(statusSchemaAccepts(schema, closing)).To(BeTrue())

		By("a frame with an undocumented method matches no oneOf member")
		unknown := statusFrameEnvelope("status/unknown", handler.StatusClosingParams{Reason: "x", Reconnect: false})
		Expect(statusSchemaAccepts(schema, unknown)).To(BeFalse())

		By("an unknown envelope member is a contract violation, not an extension")
		const undocumentedFieldValue = "leaked"
		leaked := statusFrameEnvelope("status/update", handler.StatusUpdateParams{
			RRID: "rr-x", Phase: "Pending", Timestamp: "2026-12-29T10:00:00Z", Final: false,
		})
		leaked["undocumented_field"] = undocumentedFieldValue
		Expect(statusSchemaAccepts(schema, leaked)).To(BeFalse())

		By("an unknown params member is a contract violation, not an extension")
		leakedParams := statusFrameEnvelope("status/update", handler.StatusUpdateParams{
			RRID: "rr-x", Phase: "Pending", Timestamp: "2026-12-29T10:00:00Z", Final: false,
		})
		leakedParams["params"].(map[string]any)["undocumented_field"] = undocumentedFieldValue
		Expect(statusSchemaAccepts(schema, leakedParams)).To(BeFalse())

		By("a wrong jsonrpc version matches no frame member")
		wrongVersion := statusFrameEnvelope("status/closing", handler.StatusClosingParams{Reason: "x", Reconnect: true})
		wrongVersion["jsonrpc"] = "1.0"
		Expect(statusSchemaAccepts(schema, wrongVersion)).To(BeFalse())

		By("an update frame missing a required params member matches no frame member")
		missingFinal := statusFrameEnvelope("status/update", handler.StatusUpdateParams{
			RRID: "rr-x", Phase: "Pending", Timestamp: "2026-12-29T10:00:00Z",
		})
		delete(missingFinal["params"].(map[string]any), "final")
		Expect(statusSchemaAccepts(schema, missingFinal)).To(BeFalse())
	})

	It("UT-AF-2971-003 [BR-API-001, FedRAMP SI-10]: the subscribe request body carries the typed status/subscribe contract and rejects an empty rr_id", func() {
		doc := loadStatusSSEOpenAPI()
		schema := statusSubscribeRequestSchema(doc)

		valid := map[string]any{
			"jsonrpc": "2.0",
			"id":      "client-1",
			"method":  "status/subscribe",
			"params":  map[string]any{"rr_id": "rr-0fd7ce7b49a7-784e8ea4"},
		}
		Expect(statusSchemaAccepts(schema, valid)).To(BeTrue())

		By("an empty rr_id violates the required non-empty contract")
		invalid := map[string]any{
			"jsonrpc": "2.0",
			"id":      "client-1",
			"method":  "status/subscribe",
			"params":  map[string]any{"rr_id": ""},
		}
		Expect(statusSchemaAccepts(schema, invalid)).To(BeFalse())

		By("a raw integer id survives (json.RawMessage echo contract, PR #2887)")
		intID := map[string]any{
			"jsonrpc": "2.0",
			"id":      json.Number("9007199254740993"),
			"method":  "status/subscribe",
			"params":  map[string]any{"rr_id": "rr-x"},
		}
		Expect(statusSchemaAccepts(schema, intID)).To(BeTrue())
	})
})
