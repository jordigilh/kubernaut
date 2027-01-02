package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// capturingFallbackObserver records EnumFallbackObserver increments.
type capturingFallbackObserver struct {
	observations []string
}

func (o *capturingFallbackObserver) ObserveAuditEnumFallback(site, field string) {
	o.observations = append(o.observations, site+"/"+field)
}

// stubAuditStore records stored requests without validation (the fallback
// assertions here run below the persist-path validation layer).
type stubAuditStore struct {
	stored []*ogenclient.AuditEventRequest
}

func (s *stubAuditStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	s.stored = append(s.stored, event)
	return nil
}
func (*stubAuditStore) Flush(context.Context) error { return nil }
func (*stubAuditStore) Close() error                 { return nil }

var _ sharedaudit.AuditStore = (*stubAuditStore)(nil)

// UT-AF-2989-012 [BR-AUDIT-005, AU-3, SI-10]: the MCP stub fallback handler
// (DefaultMCPTools path, used when Bridge is not configured) emits a measured
// numeric execution_duration_ms on its tool.executed event, so the detail_int
// containment site records no fallback on the stub path either.
var _ = Describe("MCP stub handler audit duration (#2989 fresh-eyes)", func() {
	It("UT-AF-2989-012: a stub tool call emits a measured execution_duration_ms and raises no detail_int fallback", func() {
		obs := &capturingFallbackObserver{}
		store := &stubAuditStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(obs))

		mcpHandler, err := handler.NewMCPHandler(handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0",
			Tools:         handler.DefaultMCPTools(true),
			Auditor:       adapter,
			Enabled:       true,
		})
		Expect(err).NotTo(HaveOccurred())

		send := func(method string, id int, params any, sessionID string) *httptest.ResponseRecorder {
			reqBody := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
			if params != nil {
				reqBody["params"] = params
			}
			body, _ := json.Marshal(reqBody)
			req := httptest.NewRequest("POST", "/mcp", strings.NewReader(string(body)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if sessionID != "" {
				req.Header.Set("Mcp-Session-Id", sessionID)
			}
			req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{
				Username: "stub-2989", Groups: []string{"sre"}, Issuer: "test", RawToken: "tok",
			}))
			rec := httptest.NewRecorder()
			mcpHandler.ServeHTTP(rec, req)
			return rec
		}

		initRec := send("initialize", 1, map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "stub-2989", "version": "1.0"},
		}, "")
		Expect(initRec.Code).To(Equal(http.StatusOK))
		sessionID := initRec.Header().Get("Mcp-Session-Id")

		callRec := send("tools/call", 2, map[string]any{
			"name":      "kubernaut_list_remediations",
			"arguments": map[string]any{},
		}, sessionID)
		Expect(callRec.Code).To(Equal(http.StatusOK))

		Expect(store.stored).To(HaveLen(2),
			"one session_init (initialize) and one tool.executed event")
		var toolEvent *ogenclient.AuditEventRequest
		for _, ev := range store.stored {
			if ev.EventType == "apifrontend.tool.executed" {
				toolEvent = ev
			}
		}
		Expect(toolEvent).NotTo(BeNil(), "the stub call must persist a tool.executed event")
		raw, err := toolEvent.MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		_, ok := envelope.EventData["execution_duration_ms"].(float64)
		Expect(ok).To(BeTrue(), "the stub path must emit a measured numeric execution_duration_ms")
		Expect(obs.observations).To(BeEmpty(),
			"a contract-complete stub emitter must not raise a numeric containment fallback")
	})
})
