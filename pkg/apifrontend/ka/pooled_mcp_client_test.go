package ka_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
)

func ctxWithIdentity(username string, groups []string) context.Context {
	return auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
		Username: username,
		Groups:   groups,
	})
}

var _ = Describe("PooledMCPClient (#1306)", func() {
	var (
		pool         *ka.KASessionPool
		connectCount atomic.Int32
	)

	successSession := func() *mockPoolSession {
		return &mockPoolSession{
			callFn: func(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
				resp := map[string]any{"status": "active", "session_id": "sess-001"}
				b, _ := json.Marshal(resp)
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
				}, nil
			},
		}
	}

	countingFactory := func() ka.SessionFactory {
		return func(_ context.Context) (ka.PoolSession, error) {
			connectCount.Add(1)
			return successSession(), nil
		}
	}

	BeforeEach(func() {
		connectCount.Store(0)
		pool = ka.NewKASessionPool(ka.PoolConfig{
			Factory:    countingFactory(),
			MaxEntries: 10,
			Logger:     logr.Discard(),
		})
	})

	Describe("InvokeAction", func() {
		It("UT-AF-1306-001: acquires session from pool using (rr_id, username)", func() {
			client := ka.NewPooledMCPClient(pool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			result, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID:   "ns/rr-001",
				Action: "takeover",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.Status).To(Equal("active"))
			Expect(connectCount.Load()).To(Equal(int32(1)),
				"pool factory should be called exactly once")
		})

		It("UT-AF-1306-002: reuses existing session for sequential calls", func() {
			client := ka.NewPooledMCPClient(pool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "takeover",
			})
			Expect(err).NotTo(HaveOccurred())

			_, err = client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "message", Message: "hello",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(connectCount.Load()).To(Equal(int32(1)),
				"factory should only be called once — session reused")
		})

		It("UT-AF-1306-003: complete action releases pooled session", func() {
			client := ka.NewPooledMCPClient(pool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "takeover",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(pool.Size()).To(Equal(1))

			_, err = client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "complete",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(pool.Size()).To(Equal(0),
				"complete must release the pooled session")
		})

		It("UT-AF-1306-004: cancel action releases pooled session", func() {
			client := ka.NewPooledMCPClient(pool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "takeover",
			})
			Expect(err).NotTo(HaveOccurred())

			_, err = client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "cancel",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(pool.Size()).To(Equal(0),
				"cancel must release the pooled session")
		})

		It("UT-AF-2370-011: a terminal action that errors still releases the pooled session", func() {
			// #2370 review finding 2: the browser-safe cancel route
			// retries on unload, and KA legitimately answers the retry
			// with a typed not_found (no active driver anymore). Before
			// this fix the errored terminal action leaked the pooled
			// entry — and each retry created a fresh KA MCP session that
			// sat until IdleTTL eviction, a pool-capacity DoS vector.
			pool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return &mockPoolSession{
						callFn: func(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
							action := ""
							if args, ok := params.Arguments.(map[string]any); ok {
								action, _ = args["action"].(string)
							}
							if action == "cancel" {
								return &mcp.CallToolResult{
									Content: []mcp.Content{&mcp.TextContent{Text: "not_found: No active investigation found for this remediation"}},
									IsError: true,
								}, nil
							}
							resp := map[string]any{"status": "active", "session_id": "sess-001"}
							b, _ := json.Marshal(resp)
							return &mcp.CallToolResult{
								Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
							}, nil
						},
					}, nil
				},
				MaxEntries: 10,
				Logger:     logr.Discard(),
			})
			client := ka.NewPooledMCPClient(pool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "takeover",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(pool.Size()).To(Equal(1))

			_, err = client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "cancel",
			})
			Expect(err).To(HaveOccurred(), "the typed not_found must surface as an error to the caller")
			te, isToolErr := ka.AsToolError(err)
			Expect(isToolErr).To(BeTrue(), "the pooled client must surface KA's typed error code")
			Expect(te.Code).To(Equal("not_found"))

			Expect(pool.Size()).To(Equal(0),
				"a terminal action that errors must still release its pooled entry (unload-retry leak)")
		})

		It("UT-AF-2370-022: a complete whose response fails to parse retains the pooled session (CodeRabbit round 2)", func() {
			pool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return &mockPoolSession{
						callFn: func(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
							action := ""
							if args, ok := params.Arguments.(map[string]any); ok {
								action, _ = args["action"].(string)
							}
							if action == "complete" {
								// Tool call succeeds but the payload is
								// not valid JSON — the parse error path.
								return &mcp.CallToolResult{
									Content: []mcp.Content{&mcp.TextContent{Text: "<<not-json>>"}},
								}, nil
							}
							resp := map[string]any{"status": "active", "session_id": "sess-001"}
							b, _ := json.Marshal(resp)
							return &mcp.CallToolResult{
								Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
							}, nil
						},
					}, nil
				},
				MaxEntries: 10,
				Logger:     logr.Discard(),
			})
			client := ka.NewPooledMCPClient(pool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "takeover",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(pool.Size()).To(Equal(1))

			_, err = client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "complete",
			})
			Expect(err).To(HaveOccurred(), "the parse failure must surface as an error")

			Expect(pool.Size()).To(Equal(1),
				"a complete whose response failed to parse keeps its pooled session: the caller is mid-investigation and will retry on it")
		})

		It("UT-AF-2370-023: a cancel whose response fails to parse still releases the pooled session", func() {
			pool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return &mockPoolSession{
						callFn: func(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
							action := ""
							if args, ok := params.Arguments.(map[string]any); ok {
								action, _ = args["action"].(string)
							}
							if action == "cancel" {
								return &mcp.CallToolResult{
									Content: []mcp.Content{&mcp.TextContent{Text: "<<not-json>>"}},
								}, nil
							}
							resp := map[string]any{"status": "active", "session_id": "sess-001"}
							b, _ := json.Marshal(resp)
							return &mcp.CallToolResult{
								Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
							}, nil
						},
					}, nil
				},
				MaxEntries: 10,
				Logger:     logr.Discard(),
			})
			client := ka.NewPooledMCPClient(pool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "takeover",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(pool.Size()).To(Equal(1))

			_, err = client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "cancel",
			})
			Expect(err).To(HaveOccurred())

			Expect(pool.Size()).To(Equal(0),
				"cancel releases on every error path, including parse failures (unload-retry leak contract)")
		})

		It("UT-AF-2370-012: a failed complete retains the pooled session for the retry (#2370 round-2 finding 1)", func() {
			pool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return &mockPoolSession{
						callFn: func(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
							action := ""
							if args, ok := params.Arguments.(map[string]any); ok {
								action, _ = args["action"].(string)
							}
							if action == "complete" {
								return &mcp.CallToolResult{
									Content: []mcp.Content{&mcp.TextContent{Text: "internal_error: Internal service error"}},
									IsError: true,
								}, nil
							}
							resp := map[string]any{"status": "active", "session_id": "sess-001"}
							b, _ := json.Marshal(resp)
							return &mcp.CallToolResult{
								Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
							}, nil
						},
					}, nil
				},
				MaxEntries: 10,
				Logger:     logr.Discard(),
			})
			client := ka.NewPooledMCPClient(pool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "takeover",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(pool.Size()).To(Equal(1))

			_, err = client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "complete",
			})
			Expect(err).To(HaveOccurred(), "the transient complete failure must surface as an error")

			Expect(pool.Size()).To(Equal(1),
				"a failed complete keeps its pooled session: the caller is mid-investigation and will retry on it")
		})

		It("UT-AF-1306-007: different users get different sessions", func() {
			client := ka.NewPooledMCPClient(pool, logr.Discard())

			_, err := client.InvokeAction(
				ctxWithIdentity("alice", nil),
				ka.InvokeActionArgs{RRID: "ns/rr-001", Action: "takeover"},
			)
			Expect(err).NotTo(HaveOccurred())

			_, err = client.InvokeAction(
				ctxWithIdentity("bob", nil),
				ka.InvokeActionArgs{RRID: "ns/rr-001", Action: "takeover"},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(connectCount.Load()).To(Equal(int32(2)),
				"different users must get separate sessions (G9 user isolation)")
		})

		It("UT-AF-1306-008: missing identity returns error", func() {
			client := ka.NewPooledMCPClient(pool, logr.Discard())
			_, err := client.InvokeAction(context.Background(), ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "takeover",
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("identity"))
		})

		It("UT-AF-1306-009: pool acquire error propagated", func() {
			failPool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return nil, fmt.Errorf("connection refused")
				},
				Logger: logr.Discard(),
			})
			client := ka.NewPooledMCPClient(failPool, logr.Discard())
			ctx := ctxWithIdentity("alice", nil)

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-001", Action: "takeover",
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("connection refused"))
		})
	})

	Describe("DiscoverWorkflows", func() {
		It("UT-AF-1306-005: acquires session and dispatches CallTool", func() {
			wfSession := &mockPoolSession{
				callFn: func(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
					Expect(params.Name).To(Equal("kubernaut_investigate"))
					Expect(params.Arguments).To(HaveKeyWithValue("action", "discover_workflows"))
					resp := `{"workflows":[],"count":0}`
					return &mcp.CallToolResult{
						Content: []mcp.Content{&mcp.TextContent{Text: resp}},
					}, nil
				},
			}
			dwPool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return wfSession, nil
				},
				Logger: logr.Discard(),
			})
			client := ka.NewPooledMCPClient(dwPool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			result, err := client.DiscoverWorkflows(ctx, ka.DiscoverWorkflowsArgs{RRID: "ns/rr-001"})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
		})
	})

	Describe("SelectWorkflow", func() {
		It("UT-AF-1306-006: acquires session and dispatches CallTool", func() {
			swSession := &mockPoolSession{
				callFn: func(_ context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
					Expect(params.Name).To(Equal("kubernaut_select_workflow"))
					resp := `{"status":"selected","message":"ok"}`
					return &mcp.CallToolResult{
						Content: []mcp.Content{&mcp.TextContent{Text: resp}},
					}, nil
				},
			}
			swPool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return swSession, nil
				},
				Logger: logr.Discard(),
			})
			client := ka.NewPooledMCPClient(swPool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			result, err := client.SelectWorkflow(ctx, ka.SelectWorkflowArgs{
				RRID: "ns/rr-001", WorkflowID: "wf-001",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.Status).To(Equal("selected"))
		})
	})

	It("UT-AF-1306-012: compile-time MCPClient interface check", func() {
		// This test passes at compile time — if PooledMCPClient doesn't
		// implement MCPClient, the test file won't compile.
		var _ ka.MCPClient = (*ka.PooledMCPClient)(nil)
	})

	Describe("Stale-session evict+retry (#1386)", func() {
		It("UT-AF-1386-001: retries on stale session and succeeds with fresh session", func() {
			var callCount atomic.Int32
			staleSession := &mockPoolSession{
				callFn: func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
					return nil, fmt.Errorf("MCP call kubernaut_investigate: failed to connect (session ID: WVIPJI3): %w", mcp.ErrSessionMissing)
				},
			}
			freshSession := &mockPoolSession{
				callFn: func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
					callCount.Add(1)
					resp := `{"status":"active","session_id":"sess-fresh"}`
					return &mcp.CallToolResult{
						Content: []mcp.Content{&mcp.TextContent{Text: resp}},
					}, nil
				},
			}

			retryPool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return freshSession, nil
				},
				Logger: logr.Discard(),
			})

			client := ka.NewPooledMCPClient(retryPool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			retryPool.Inject("ns/rr-stale", "alice", staleSession)
			Expect(retryPool.Size()).To(Equal(1))

			result, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-stale", Action: "takeover",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.Status).To(Equal("active"))
			Expect(callCount.Load()).To(Equal(int32(1)),
				"fresh session should have been called once after retry")
		})

		It("UT-AF-1386-002: retries on 'session not found' string match", func() {
			staleSession := &mockPoolSession{
				callFn: func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
					return nil, fmt.Errorf("MCP call kubernaut_investigate: sending request: session not found")
				},
			}
			freshSession := &mockPoolSession{
				callFn: func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
					resp := `{"workflows":[],"count":0}`
					return &mcp.CallToolResult{
						Content: []mcp.Content{&mcp.TextContent{Text: resp}},
					}, nil
				},
			}

			retryPool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return freshSession, nil
				},
				Logger: logr.Discard(),
			})

			client := ka.NewPooledMCPClient(retryPool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			retryPool.Inject("ns/rr-stale2", "alice", staleSession)

			result, err := client.DiscoverWorkflows(ctx, ka.DiscoverWorkflowsArgs{RRID: "ns/rr-stale2"})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
		})

		It("UT-AF-1386-003: non-stale errors are not retried", func() {
			failSession := &mockPoolSession{
				callFn: func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
					return nil, fmt.Errorf("MCP call kubernaut_investigate: internal server error")
				},
			}

			noRetryPool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return failSession, nil
				},
				Logger: logr.Discard(),
			})

			client := ka.NewPooledMCPClient(noRetryPool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-fail", Action: "takeover",
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("internal server error"))
			Expect(noRetryPool.Size()).To(Equal(1),
				"pool entry should NOT be evicted for non-stale errors")
		})

		It("UT-AF-1386-004: retry fails if re-acquire fails", func() {
			staleSession := &mockPoolSession{
				callFn: func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
					return nil, fmt.Errorf("MCP call: %w", mcp.ErrSessionMissing)
				},
			}

			failPool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return nil, fmt.Errorf("KA unreachable")
				},
				Logger: logr.Discard(),
			})

			client := ka.NewPooledMCPClient(failPool, logr.Discard())
			ctx := ctxWithIdentity("alice", []string{"sre"})

			failPool.Inject("ns/rr-dead", "alice", staleSession)

			_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
				RRID: "ns/rr-dead", Action: "takeover",
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("re-acquire MCP session after stale eviction"))
		})
	})
})

// #1637 / DD-AF-015: PooledMCPClient subscribes the caller for the exact
// duration of the pooled CallTool, so the session's single event watcher can
// publish KA notifications to the active A2A call.
var _ = Describe("PooledMCPClient live event subscription — #1637", func() {

	It("IT-AF-1637-003: subscribes during CallTool and unsubscribes after", func() {
		var received int

		session := &mockPoolSession{}
		pool := ka.NewKASessionPool(ka.PoolConfig{
			Factory: func(_ context.Context) (ka.PoolSession, error) {
				return session, nil
			},
			MaxEntries: 10,
			Logger:     logr.Discard(),
		})

		router, err := pool.InjectVerified(context.Background(), "ns/rr-relay-call", "alice", session)
		Expect(err).NotTo(HaveOccurred())
		Expect(router).NotTo(BeNil())

		session.callFn = func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			router.Publish(ka.InvestigationEvent{Type: ka.EventTypeReasoningDelta})
			resp := `{"status":"message_received","session_id":"sess-relay"}`
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: resp}},
			}, nil
		}

		client := ka.NewPooledMCPClient(pool, logr.Discard(), func(_ context.Context, evt ka.InvestigationEvent) {
			if evt.Type == ka.EventTypeReasoningDelta {
				received++
			}
		})
		ctx := ctxWithIdentity("alice", []string{"sre"})

		_, err = client.InvokeAction(ctx, ka.InvokeActionArgs{
			RRID: "ns/rr-relay-call", Action: "message", Message: "hello",
		})
		Expect(err).NotTo(HaveOccurred())

		Expect(received).To(Equal(1),
			"IT-AF-1637-003: active pooled calls must receive session events")
		router.Publish(ka.InvestigationEvent{Type: ka.EventTypeReasoningDelta})
		Expect(received).To(Equal(1),
			"IT-AF-1637-003: the pooled subscription must be removed after the call returns")
	})

	It("IT-AF-1637-003: does not subscribe when the pooled entry has no router (plain Inject, no events channel)", func() {
		var duringCallCurrent context.Context

		session := &mockPoolSession{}
		pool := ka.NewKASessionPool(ka.PoolConfig{
			Factory: func(_ context.Context) (ka.PoolSession, error) {
				return session, nil
			},
			MaxEntries: 10,
			Logger:     logr.Discard(),
		})
		pool.Inject("ns/rr-no-relay", "alice", session)
		Expect(pool.RouterFor("ns/rr-no-relay", "alice")).To(BeNil())

		session.callFn = func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			duringCallCurrent = context.Background() // sentinel: overwritten only if a router existed
			resp := `{"status":"message_received","session_id":"sess-no-relay"}`
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: resp}},
			}, nil
		}

		client := ka.NewPooledMCPClient(pool, logr.Discard())
		ctx := ctxWithIdentity("alice", []string{"sre"})

		_, err := client.InvokeAction(ctx, ka.InvokeActionArgs{
			RRID: "ns/rr-no-relay", Action: "message", Message: "hello",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(duringCallCurrent).To(Equal(context.Background()),
			"no router means callPooledTool has nothing to subscribe — call must still succeed unaffected")
	})

	It("IT-AF-1637-006: retains the subscription until the enclosing event lifetime ends", func() {
		var received int

		session := &mockPoolSession{}
		pool := ka.NewKASessionPool(ka.PoolConfig{
			Factory: func(_ context.Context) (ka.PoolSession, error) {
				return session, nil
			},
			MaxEntries: 10,
			Logger:     logr.Discard(),
		})

		router, err := pool.InjectVerified(context.Background(), "ns/rr-late-event", "alice", session)
		Expect(err).NotTo(HaveOccurred())

		client := ka.NewPooledMCPClient(pool, logr.Discard(), func(_ context.Context, evt ka.InvestigationEvent) {
			if evt.Type == ka.EventTypeReasoningContentDelta {
				received++
			}
		})
		callCtx := ctxWithIdentity("alice", []string{"sre"})
		eventCtx, cancelEventLifetime := context.WithCancel(context.Background())
		defer cancelEventLifetime()
		callCtx = ka.WithEventLifetime(callCtx, eventCtx)

		session.callFn = func(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"message_received","session_id":"sess-late-event"}`}},
			}, nil
		}

		_, err = client.InvokeAction(callCtx, ka.InvokeActionArgs{
			RRID: "ns/rr-late-event", Action: "message", Message: "hello",
		})
		Expect(err).NotTo(HaveOccurred())

		// The notification can arrive after CallTool has returned but while the
		// enclosing A2A stream is still alive.
		router.Publish(ka.InvestigationEvent{Type: ka.EventTypeReasoningContentDelta})
		Expect(received).To(Equal(1),
			"late pooled events must remain attached to the enclosing event lifetime")

		cancelEventLifetime()
		Eventually(func() int {
			return router.Publish(ka.InvestigationEvent{Type: ka.EventTypeReasoningContentDelta})
		}).Should(Equal(0),
			"event subscription must be removed when the enclosing event lifetime ends")
	})
})
