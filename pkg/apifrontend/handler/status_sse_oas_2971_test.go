package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// statusFrameEnvelope builds a JSON-RPC notification envelope around the
// marshaled params of the real Go frame types. Used ONLY for the negative
// cells: the positive cells validate frames captured from the production
// writers (captureStatusFrames), so the schema is proven against what the
// server actually emits, not a test reconstruction.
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

// statusTestRR builds a RemediationRequest fixture in the handler namespace.
func statusTestRR(name string, phase remediationv1.RemediationPhase) *remediationv1.RemediationRequest {
	rr := &remediationv1.RemediationRequest{}
	rr.Name = name
	rr.Namespace = "kubernaut-system"
	rr.Status.OverallPhase = phase
	rr.Spec.TargetResource.Kind = "Pod"
	rr.Spec.TargetResource.Name = "api-nginx"
	rr.Spec.TargetResource.Namespace = "default"
	rr.Spec.SignalName = "HighMemoryUsage"
	return rr
}

// captureStatusFrames subscribes against the real StatusHandler and returns
// the parsed SSE data payloads keyed by event name — production writer
// output (status_handler.go writeStatusUpdate/writeStatusClosing), not a
// test reconstruction. A terminal RR yields a single final update; a
// non-terminal RR with a nonzero deadline yields the initial update plus
// the token-expiry closing frame (the pre-warning timer fires deadline-5s
// in). The deadline context is created AFTER the client and handler are
// built, so setup time cannot eat the pre-warning margin.
func captureStatusFrames(rr *remediationv1.RemediationRequest, deadline time.Duration) map[string]map[string]any {
	GinkgoHelper()
	client := fake.NewClientBuilder().
		WithScheme(bridgeTestScheme()).
		WithIndex(&remediationv1.RemediationRequest{}, "metadata.name", func(obj crclient.Object) []string {
			return []string{obj.GetName()}
		}).
		WithObjects(rr).
		Build()
	// 1h heartbeat: keep-alive comment frames would add nothing here.
	h := handler.NewStatusHandlerForTest(client, rr.Namespace, logr.Discard(), time.Hour)

	ctx := context.Background()
	if deadline > 0 {
		var cancel context.CancelFunc
		// 8s total: the pre-warning fires ~3s in, leaving setup and
		// scheduling a 3s margin on slow CI runners.
		ctx, cancel = context.WithTimeout(context.Background(), deadline)
		defer cancel()
	}

	body := `{"jsonrpc":"2.0","id":"cap-1","method":"status/subscribe","params":{"rr_id":"` + rr.Name + `"}}`
	req := httptest.NewRequest(http.MethodPost, "/a2a/status", strings.NewReader(body))
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	Eventually(done, 30*time.Second).Should(BeClosed(), "the stream must terminate")

	frames := map[string]map[string]any{}
	for _, block := range strings.Split(rec.Body.String(), "\n\n") {
		var event, data string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event: ") {
				event = strings.TrimPrefix(line, "event: ")
			}
			if strings.HasPrefix(line, "data: ") {
				data = strings.TrimPrefix(line, "data: ")
			}
		}
		if event == "" || data == "" {
			continue
		}
		var payload map[string]any
		Expect(json.Unmarshal([]byte(data), &payload)).To(Succeed())
		frames[event] = payload
	}
	return frames
}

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

// statusSchemaAccepts validates v against the schema with JSON Schema
// 2020-12 semantics (const, minLength) — the spec is OpenAPI 3.1.
func statusSchemaAccepts(schema *openapi3.Schema, v any) bool {
	return schema.VisitJSON(v, openapi3.EnableJSONSchema2020()) == nil
}

var _ = Describe("UT-AF-2971: /a2a/status SSE frame contract in the OAS", func() {
	It("UT-AF-2971-001 [BR-API-001, FedRAMP SI-10]: status/update frames captured from the production writer satisfy the documented SSE schema", func() {
		doc := loadStatusSSEOpenAPI()
		schema := statusSSEResponseSchema(doc)

		By("terminal RR: a single final update emitted by writeStatusUpdate, then close")
		frames := captureStatusFrames(statusTestRR("rr-cap-terminal", remediationv1.PhaseCompleted), 0)
		Expect(frames).To(HaveKey("status/update"))
		Expect(frames).NotTo(HaveKey("status/closing"), "a terminal stream carries no closing frame")
		terminal := frames["status/update"]
		Expect(terminal["method"]).To(Equal("status/update"))
		Expect(statusSchemaAccepts(schema, terminal)).To(BeTrue())

		By("non-terminal RR: the initial mid-stream update (final=false) from the same writer")
		midStream := captureStatusFrames(statusTestRR("rr-cap-exec", remediationv1.PhaseExecuting), 8*time.Second)
		Expect(midStream).To(HaveKey("status/update"))
		update := midStream["status/update"]
		params := update["params"].(map[string]any)
		Expect(params["final"]).To(BeFalse())
		Expect(params["rr_id"]).To(Equal("rr-cap-exec"))
		Expect(statusSchemaAccepts(schema, update)).To(BeTrue())
	})

	It("UT-AF-2971-002 [BR-API-001, FedRAMP SI-10]: the production status/closing frame satisfies the documented SSE schema; wrong-method and unknown-member frames are rejected", func() {
		doc := loadStatusSSEOpenAPI()
		schema := statusSSEResponseSchema(doc)

		By("deadline pre-warning: the closing frame captured from writeStatusClosing")
		frames := captureStatusFrames(statusTestRR("rr-cap-closing", remediationv1.PhaseExecuting), 8*time.Second)
		Expect(frames).To(HaveKey("status/closing"))
		closing := frames["status/closing"]
		params := closing["params"].(map[string]any)
		Expect(params["reason"]).To(Equal("token_expiry"))
		Expect(params["reconnect"]).To(BeTrue())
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
