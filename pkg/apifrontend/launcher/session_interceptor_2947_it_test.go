package launcher_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"google.golang.org/adk/v2/agent"
	adksession "google.golang.org/adk/v2/session"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	agentpkg "github.com/jordigilh/kubernaut/pkg/apifrontend/agent"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/shared/types"
)

// capturingAuditor records audit events for stamp/audit-pairing assertions.
type capturingAuditor struct {
	mu     sync.Mutex
	events []audit.Event
}

func (a *capturingAuditor) Emit(_ context.Context, e *audit.Event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, *e)
}

func (a *capturingAuditor) sessionCreatedIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var ids []string
	for _, e := range a.events {
		if e.Type == audit.EventSessionCreated {
			ids = append(ids, e.Detail["session_id"])
		}
	}
	return ids
}

// reset drops captured events so seeded Creates do not pollute send-time
// audit assertions.
func (a *capturingAuditor) reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = nil
}

var _ = Describe("SessionInterceptor fresh-start discriminator IT (#2947, BR-SESS-026)", func() {
	var (
		rootAgent  agent.Agent
		sessionSvc *session.CRDSessionService
		auditor    *capturingAuditor
		logger     logr.Logger
		llmServer  *httptest.Server
	)

	BeforeEach(func() {
		var err error
		// Mock LLM so sends complete normally with a final Task.
		llmServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],
				"modelVersion":"mock-model"
			}`))
		}))
		llmModel, err := launcher.NewModelFromConfig(context.Background(), types.LLMConfig{
			Provider: types.LLMProviderGemini,
			Model:    "mock-model",
			Endpoint: llmServer.URL,
			APIKey:   "test-key",
		})
		Expect(err).NotTo(HaveOccurred())

		rootAgent, _, err = agentpkg.NewRootAgent(agentpkg.AgentConfig{
			Instruction: "Test agent for #2947 fresh-start discriminator IT.",
			LLMModel:    llmModel,
		})
		Expect(err).NotTo(HaveOccurred())

		// Fake k8s client models production: AppendEvent's best-effort CRD
		// status update dereferences the reader, and a nil client panics
		// (CI receipt: run 160442521831 — the recovered panic raced the
		// final-task write). Pattern: session/service_test.go newFakeClient.
		scheme := runtime.NewScheme()
		Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&v1alpha1.InvestigationSession{}).Build()
		auditor = &capturingAuditor{}
		sessionSvc = session.NewCRDSessionService(
			adksession.InMemoryService(), fakeClient, scheme, "test-ns",
			session.WithAuditor(auditor),
			session.WithAPIReader(fakeClient),
		)
		logger = funcr.New(func(prefix, args string) {}, funcr.Options{})
	})

	AfterEach(func() {
		llmServer.Close()
	})

	buildHandler := func(registry *launcher.ActiveContextRegistry) http.Handler {
		interceptor := launcher.NewSessionInterceptor(registry, logger)
		h, err := launcher.NewA2AHandler(launcher.A2AConfig{
			Agent:              rootAgent,
			SessionService:     sessionSvc,
			AppName:            "kubernaut-apifrontend-2947",
			Logger:             logger,
			SessionInterceptor: interceptor,
			Auditor:            auditor,
		})
		Expect(err).NotTo(HaveOccurred())
		return h
	}

	// sendSync posts message/send and returns the JSON-RPC result object.
	sendSync := func(h http.Handler, contextID, text string) map[string]any {
		body := fmt.Sprintf(
			`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"messageId":"msg-%s","role":"user","contextId":"%s","parts":[{"kind":"text","text":"%s"}]}}}`,
			contextID, contextID, text,
		)
		req := httptest.NewRequest("POST", "/a2a/invoke", bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{
			Username: "alice", Groups: []string{"sre"},
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusOK))
		var envelope struct {
			Result map[string]any `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		Expect(json.Unmarshal(rec.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope.Error).To(BeNil(), "send must not fail at the JSON-RPC layer: %v", envelope.Error)
		Expect(envelope.Result).NotTo(BeNil())
		return envelope.Result
	}

	stampOf := func(result map[string]any) (string, bool) {
		meta, _ := result["metadata"].(map[string]any)
		v, ok := meta[session.ContextStartedMetadataKey]
		if !ok {
			return "", false
		}
		s, _ := v.(string)
		return s, true
	}

	seedSession := func(sessionID string) {
		_, err := sessionSvc.Create(context.Background(), &adksession.CreateRequest{
			AppName: "kubernaut-apifrontend-2947", UserID: "alice", SessionID: sessionID,
		})
		Expect(err).NotTo(HaveOccurred())
		auditor.reset() // seeded Create's audit must not pollute send-time assertions
	}

	It("IT-AF-2947-010: empty contextId + registry miss → minted contextId, stamp, session.created (BR-SESS-026, AU-2)", func() {
		h := buildHandler(launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute))

		result := sendSync(h, "", "explore remediation options")

		minted, _ := result["contextId"].(string)
		Expect(minted).NotTo(BeEmpty(), "registry miss must mint a new contextId")

		stamp, ok := stampOf(result)
		Expect(ok).To(BeTrue(), "fresh start must carry the stamp on the final result")
		Expect(stamp).To(Equal(session.ContextStartedValue))

		Expect(auditor.sessionCreatedIDs()).To(ContainElement(minted),
			"the fresh start must pair with a session.created audit event for the minted session_id")
	})

	It("IT-AF-2947-011: empty contextId + registry hit + live store → redirect, NO stamp (BR-SESS-020 regression pin)", func() {
		seedSession("ctx-live-011")
		registry := launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute)
		registry.Set("alice", "ctx-live-011")
		h := buildHandler(registry)

		result := sendSync(h, "", "continue the investigation")

		Expect(result["contextId"]).To(Equal("ctx-live-011"),
			"empty contextId must redirect to the live registry context")

		_, ok := stampOf(result)
		Expect(ok).To(BeFalse(), "resumed session must NOT carry the fresh-start stamp")
		Expect(auditor.sessionCreatedIDs()).NotTo(ContainElement("ctx-live-011"),
			"resume must not Create: absence of the stamp must mean resume, not a send that never reached session resolution")
	})

	It("IT-AF-2947-012: empty contextId + registry hit whose store session was deleted → stamp, same contextId (BR-SESS-026)", func() {
		registry := launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute)
		registry.Set("alice", "ctx-target-012") // no seeded store session
		h := buildHandler(registry)

		result := sendSync(h, "", "continue please")

		Expect(result["contextId"]).To(Equal("ctx-target-012"),
			"redirect target keeps the registry contextId")

		stamp, ok := stampOf(result)
		Expect(ok).To(BeTrue(), "redirect target lost to store deletion must report fresh start")
		Expect(stamp).To(Equal(session.ContextStartedValue))
	})

	It("IT-AF-2947-013: explicit contextId + live store + expired registry → resume with history, NO stamp (two-window pin)", func() {
		seedSession("ctx-old-013")
		clock := launcher.NewMockClock(time.Now())
		registry := launcher.NewActiveContextRegistryWithClock(2*time.Hour, 1*time.Millisecond, clock)
		registry.Set("alice", "ctx-old-013")
		clock.Advance(5 * time.Millisecond) // registry entry idle-expired
		h := buildHandler(registry)

		result := sendSync(h, "ctx-old-013", "resume with history")

		Expect(result["contextId"]).To(Equal("ctx-old-013"))
		_, ok := stampOf(result)
		Expect(ok).To(BeFalse(),
			"explicit contextId is bounded by store residency, not the registry window: resume must not stamp")
		Expect(auditor.sessionCreatedIDs()).NotTo(ContainElement("ctx-old-013"),
			"resume must not Create: stamp absence must prove resume, not a send that never resolved a session")
	})

	It("IT-AF-2947-014: explicit contextId + lost store → same-ID fresh session, stamp, session.created (SC-7)", func() {
		h := buildHandler(launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute))

		result := sendSync(h, "ctx-lost-014", "hello after restart")

		Expect(result["contextId"]).To(Equal("ctx-lost-014"),
			"store loss must reuse the SAME contextId (AutoCreateSession)")

		stamp, ok := stampOf(result)
		Expect(ok).To(BeTrue(), "the same-ID fresh start must be visible on the wire (SC-7)")
		Expect(stamp).To(Equal(session.ContextStartedValue))

		Expect(auditor.sessionCreatedIDs()).To(ContainElement("ctx-lost-014"))
	})

	// Harness: mock LLM completes sends normally, so stamp assertions never
	// depend on a2a-go panic-recovery ordering.
	It("IT-AF-2947-015: streaming — post-Create events stamped; final event authoritative (BR-SESS-026)", func() {
		h := buildHandler(launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute))

		body := `{"jsonrpc":"2.0","id":"1","method":"message/stream","params":{"message":{"messageId":"msg-stream","role":"user","contextId":"ctx-stream-015","parts":[{"kind":"text","text":"stream this"}]}}}`
		req := httptest.NewRequest("POST", "/a2a/invoke", bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{
			Username: "alice", Groups: []string{"sre"},
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))

		raw, err := io.ReadAll(rec.Body)
		Expect(err).NotTo(HaveOccurred())

		var events []map[string]any
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" {
				continue
			}
			var envelope map[string]any
			Expect(json.Unmarshal([]byte(payload), &envelope)).To(Succeed())
			events = append(events, envelope)
		}
		Expect(events).NotTo(BeEmpty(), "stream must yield events")

		// Each SSE line is a JSON-RPC envelope; the event is under "result".
		resultOf := func(ev map[string]any) map[string]any {
			result, ok := ev["result"].(map[string]any)
			ExpectWithOffset(1, ok).To(BeTrue(), "stream line must carry a result envelope")
			return result
		}
		stampIn := func(result map[string]any) (string, bool) {
			meta, _ := result["metadata"].(map[string]any)
			v, ok := meta[session.ContextStartedMetadataKey]
			if !ok {
				return "", false
			}
			s, _ := v.(string)
			return s, true
		}

		lastResult := resultOf(events[len(events)-1])
		stamp, ok := stampIn(lastResult)
		Expect(ok).To(BeTrue(),
			"the final stream event must carry the authoritative fresh-start stamp")
		Expect(stamp).To(Equal(session.ContextStartedValue))

		// The stamp rides every event serialized after Create; the final
		// event is the authoritative one for resumed-vs-fresh discrimination.
		stamped := 0
		for _, ev := range events {
			if s, ok := stampIn(resultOf(ev)); ok && s == session.ContextStartedValue {
				stamped++
			}
		}
		Expect(stamped).To(BeNumerically(">", 0),
			"at least the post-Create events must carry the stamp")
	})
})
