package handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
)

var _ = Describe("StatusHandler JSON-RPC parsing", func() {
	var h *handler.StatusHandler

	BeforeEach(func() {
		h = handler.NewStatusHandler(nil, "kubernaut-system", logr.Discard())
	})

	It("UT-AF-1460-001: valid status/subscribe request parses correctly", func() {
		body := map[string]any{
			"jsonrpc": "2.0",
			"id":      "status-1",
			"method":  "status/subscribe",
			"params":  map[string]any{"rr_id": "rr-0fd7ce7b49a7"},
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/a2a/status", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable),
			"valid request with no client returns 503 (parsing succeeded)")
		Expect(rec.Code).NotTo(Equal(http.StatusBadRequest),
			"valid request must not return 400")
	})

	It("UT-AF-2884-027 [round-7 R7-5 sibling]: the error envelope echoes the client's request id byte-for-byte (no float64 rounding, no HTML escaping)", func() {
		// Large integer id: an `any` id would decode to float64 and lose
		// precision above 2^53; RawMessage keeps it exact. Hand-built body
		// so the test's own marshal cannot pre-shape the token.
		rawBody := `{"jsonrpc":"2.0","id":9007199254740993,"method":"status/subscribe","params":{}}`
		req := httptest.NewRequest(http.MethodPost, "/a2a/status", bytes.NewReader([]byte(rawBody)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		Expect(rec.Body.String()).To(ContainSubstring(`"id":9007199254740993`),
			"the integer id echoes verbatim — ...992 would be float64 precision loss")
		Expect(rec.Body.String()).NotTo(ContainSubstring("9007199254740992"))

		// String id with an HTML-escapable character: unescaped through
		// the server's encoder.
		rawBody2 := `{"jsonrpc":"2.0","id":"we<ird","method":"status/subscribe","params":{}}`
		req2 := httptest.NewRequest(http.MethodPost, "/a2a/status", bytes.NewReader([]byte(rawBody2)))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)

		Expect(rec2.Code).To(Equal(http.StatusBadRequest))
		Expect(rec2.Body.String()).To(ContainSubstring(`"id":"we<ird"`))
		Expect(rec2.Body.String()).NotTo(ContainSubstring(`\u003c`))
	})

	It("UT-AF-1460-002: missing rr_id returns JSON-RPC error -32602", func() {
		body := map[string]any{
			"jsonrpc": "2.0",
			"id":      "status-2",
			"method":  "status/subscribe",
			"params":  map[string]any{},
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/a2a/status", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		var resp map[string]any
		Expect(json.Unmarshal(rec.Body.Bytes(), &resp)).To(Succeed())
		errObj, ok := resp["error"].(map[string]any)
		Expect(ok).To(BeTrue(), "response must contain error object")
		Expect(errObj["code"]).To(BeNumerically("==", -32602))
	})

	It("UT-AF-1460-003: wrong method returns JSON-RPC error -32601", func() {
		body := map[string]any{
			"jsonrpc": "2.0",
			"id":      "status-3",
			"method":  "status/unsubscribe",
			"params":  map[string]any{"rr_id": "rr-xxx"},
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/a2a/status", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		var resp map[string]any
		Expect(json.Unmarshal(rec.Body.Bytes(), &resp)).To(Succeed())
		errObj, ok := resp["error"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(errObj["code"]).To(BeNumerically("==", -32601))
	})

	It("UT-AF-1460-004: malformed JSON returns JSON-RPC error -32600", func() {
		req := httptest.NewRequest(http.MethodPost, "/a2a/status", bytes.NewReader([]byte("{invalid")))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		var resp map[string]any
		Expect(json.Unmarshal(rec.Body.Bytes(), &resp)).To(Succeed())
		errObj, ok := resp["error"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(errObj["code"]).To(BeNumerically("==", -32600))
	})
})
