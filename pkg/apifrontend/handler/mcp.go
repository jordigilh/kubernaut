package handler

import (
	"context"
	"fmt"
	"iter"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/httputil"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// MCPToolDef defines a tool to be registered with the MCP server.
type MCPToolDef struct {
	Name        string
	Description string
	InputSchema any
}

// MCPConfig holds configuration for the MCP Streamable HTTP handler.
type MCPConfig struct {
	ServerName    string
	ServerVersion string
	Tools         []MCPToolDef
	Auditor       audit.Emitter
	Enabled       bool
	// ToolCallback is invoked on each tool call for observability/testing hooks.
	ToolCallback func(ctx context.Context, toolName string)
	// Bridge enables real tool dispatch when set. When nil, stubs are registered.
	Bridge *MCPBridgeConfig
	// SessionTimeout configures idle session auto-close duration.
	SessionTimeout time.Duration
	// InteractiveEnabled controls tool filtering in the stub path. When Bridge
	// is non-nil, InteractiveEnabled is read from Bridge.InteractiveEnabled instead.
	InteractiveEnabled bool
	// Followup, when non-nil, enables the AF-managed terminal-remediation
	// follow-up session class (#2884, BR-INTERACTIVE-012): a second
	// mcp.Server behind the same StreamableHTTPHandler, selected at
	// initialize via _meta["kubernaut_session_type"]="followup".
	Followup *FollowupConfig
}

func (c MCPConfig) validate() error { //nolint:gocritic // hugeParam: value copy intentional for validation
	if c.ServerName == "" {
		return fmt.Errorf("server name is required")
	}
	if c.ServerVersion == "" {
		return fmt.Errorf("server version is required")
	}
	return nil
}

// NewMCPHandler creates an http.Handler serving the MCP Streamable HTTP protocol.
// When cfg.Enabled is false, returns a handler that responds 501 Not Implemented.
// When cfg.Bridge is set, tools dispatch to real Handle* implementations.
// Otherwise, tools are registered as pass-through stubs.
func NewMCPHandler(cfg MCPConfig) (http.Handler, error) { //nolint:gocritic // hugeParam: called once at startup
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid MCP config: %w", err)
	}

	if !cfg.Enabled {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httputil.WriteProblem(w, http.StatusNotImplemented,
				"Not Implemented", "MCP protocol is disabled in configuration")
		}), nil
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    cfg.ServerName,
		Version: cfg.ServerVersion,
	}, nil)

	if cfg.Bridge != nil {
		RegisterTools(srv, cfg.Bridge)
	} else {
		interactiveEnabled := cfg.InteractiveEnabled
		registerStubTools(srv, cfg, interactiveEnabled)
	}

	opts := &mcp.StreamableHTTPOptions{}
	if cfg.SessionTimeout > 0 {
		opts.SessionTimeout = cfg.SessionTimeout
	}

	auditor := cfg.Auditor

	// Follow-up session class (#2884) and universal session ownership
	// (I6/A6): the dispatcher — registry, EventStore wrapper and DELETE
	// ownership gate — exists for EVERY MCP handler, so interactive
	// sessions are bound to their initializing principal and the shared
	// DELETE route enforces ownership even when follow-up is disabled or
	// unconfigured. getServer is consulted only for session-creating
	// requests and reads the class from the request context (SPIKE.md
	// Q1/Q3 pins).
	var dispatcher *followupDispatchHandler
	getServer := func(_ *http.Request) *mcp.Server { return srv }
	if cfg.Followup != nil {
		fcfg := cfg.Followup
		// AC-6 fail-closed: the follow-up class requires the SAR gate, the
		// terminal-RR resolver and an active bridge, matching the
		// interactive path's nil-Authorizer construction panic.
		if fcfg.Enabled && fcfg.Authorizer == nil {
			return nil, fmt.Errorf("follow-up session class requires an authorizer (fail-closed, AC-6)")
		}
		if fcfg.Enabled && fcfg.Resolver == nil {
			return nil, fmt.Errorf("follow-up session class requires a terminal-RR resolver (fail-closed)")
		}
		// Fail-open observability guard: the disabled states (wiring
		// failures, provider-empty, disabled config) still enforce the
		// always-on gates — their typed refusals must be auditable, so a
		// nil Auditor falls back to the handler-level auditor.
		if fcfg.Auditor == nil {
			fcfg.Auditor = auditor
		}
		dispatcher = &followupDispatchHandler{
			followup:     followupServerFor(fcfg),
			cfg:          fcfg,
			registry:     newFollowupRegistry(),
			bridgeActive: cfg.Bridge != nil,
			stop:         make(chan struct{}),
		}
		interactive := srv
		getServer = dispatcher.getServerClosure(interactive)
	} else {
		// No follow-up configuration: a disabled dispatcher still binds
		// sessions and enforces DELETE ownership (I6's follow-up-disabled
		// probe) — no follow-up server, no reaper. The handler-level
		// auditor keeps its refusals auditable (no silent enforcement).
		dispatcher = &followupDispatchHandler{
			followup:     nil,
			cfg:          &FollowupConfig{Enabled: false, Auditor: auditor},
			registry:     newFollowupRegistry(),
			bridgeActive: cfg.Bridge != nil,
			stop:         make(chan struct{}),
		}
	}

	// The registry-evicting wrapper now runs in EVERY state (the dispatcher
	// always exists): without it, no teardown path would evict registry
	// entries and the (principal, rr_id) pair — or an interactive owner
	// entry — would leak. Emission of the disposed event stays conditional
	// on the auditor.
	if auditor != nil {
		store := newAuditingEventStore(auditor)
		// The wrapper observes every Open (bind, both classes), Append
		// (started event on successful initialize) and SessionClosed
		// (idle TTL, synthesized cap DELETE, client DELETE) and emits
		// followup.session_disposed exactly once via registry eviction.
		opts.EventStore = &followupEventStore{inner: store, registry: dispatcher.registry, auditor: auditor}
	} else {
		opts.EventStore = &followupEventStore{inner: mcp.NewMemoryEventStore(nil), registry: dispatcher.registry}
	}

	// The SDK may call getServer while validating a request before it routes the
	// request to an existing or new session. Keep this callback side-effect-free;
	// auditingEventStore.Open observes the actual session stream lifecycle.
	h := mcp.NewStreamableHTTPHandler(
		getServer,
		opts,
	)

	dispatcher.inner = h
	if dispatcher.cfg.LifetimeCap > 0 && dispatcher.cfg.Enabled {
		// Guarded on Enabled (CodeRabbit round-7, thread 4989813345): a
		// disabled dispatcher rejects every follow-up initialize at the
		// availability gate, so nothing can ever bind and the reaper would
		// sweep an empty registry forever. Production disabled configs set
		// no cap, so this is defense-in-depth for hand-built configs.
		dispatcher.startReaper()
	}
	return dispatcher, nil
}

func registerStubTools(srv *mcp.Server, cfg MCPConfig, interactiveEnabled bool) { //nolint:gocritic // hugeParam: called once at startup
	defs := cfg.Tools
	if defs == nil {
		defs = DefaultMCPTools(interactiveEnabled)
	}

	for _, t := range defs {
		toolDef := &mcp.Tool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
		}
		cb := cfg.ToolCallback
		auditor := cfg.Auditor
		toolName := t.Name
		srv.AddTool(toolDef, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			start := time.Now()
			if cb != nil {
				cb(ctx, toolName)
			}
			result := &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: fmt.Sprintf("tool %q: not yet wired to backend", toolName)},
				},
			}
			if auditor != nil {
				username := ""
				if user := auth.UserIdentityFromContext(ctx); user != nil {
					username = user.Username
				}
				// #2994: record the actual outcome of the stub call and its
				// duration — buildToolExecutedPayload reads tool_outcome and
				// execution_duration_ms, and the hardcoded failure fabricated
				// the record (AU-3). The stub cannot fail: it always returns
				// a result, so the outcome is success.
				auditor.Emit(ctx, &audit.Event{
					Type:   audit.EventToolExecuted,
					UserID: username,
					Detail: map[string]string{
						"tool_name":            toolName,
						"tool_outcome":         string(ogenclient.ApifrontendToolExecutedPayloadToolOutcomeSuccess),
						"execution_duration_ms": strconv.FormatInt(time.Since(start).Milliseconds(), 10),
					},
				})
			}
			return result, nil
		})
	}
}

// DefaultMCPTools returns the MCP tool definitions as stub descriptors.
// When interactiveEnabled is false, session-dependent tools are excluded (#1366).
// When Bridge is configured, RegisterTools registers real handlers with
// SDK-derived input schemas; these stubs serve only the fallback/dev path.
func DefaultMCPTools(interactiveEnabled bool) []MCPToolDef {
	objectSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}

	result := make([]MCPToolDef, 0, len(mcpToolRegistry))
	for _, t := range mcpToolRegistry {
		if !interactiveEnabled && tools.SessionDependentTools[t.Name] {
			continue
		}
		result = append(result, MCPToolDef{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: objectSchema,
		})
	}
	return result
}

// auditingEventStore wraps the SDK's MemoryEventStore and emits an audit event
// when a console-facing MCP session is closed (idle timeout or explicit close).
// BR-OPS-013: session lifecycle events must be auditable.
type auditingEventStore struct {
	inner              *mcp.MemoryEventStore
	auditor            audit.Emitter
	initializedSession sync.Map
}

func newAuditingEventStore(auditor audit.Emitter) *auditingEventStore {
	return &auditingEventStore{
		inner:   mcp.NewMemoryEventStore(nil),
		auditor: auditor,
	}
}

func (s *auditingEventStore) Open(ctx context.Context, sessionID, streamID string) error {
	if err := s.inner.Open(ctx, sessionID, streamID); err != nil {
		return err
	}

	if s.auditor != nil {
		shouldEmit := sessionID == ""
		if sessionID != "" {
			_, alreadyInitialized := s.initializedSession.LoadOrStore(sessionID, struct{}{})
			shouldEmit = !alreadyInitialized
		}
		if shouldEmit {
			username := ""
			if user := auth.UserIdentityFromContext(ctx); user != nil {
				username = user.Username
			}
			s.auditor.Emit(ctx, &audit.Event{
				Type:   audit.EventMCPSessionInit,
				UserID: username,
				Detail: map[string]string{
					"protocol_version": "2025-03-26",
					// #2994: buildMCPSessionInitPayload reads
					// mcp_session_id; without the key the REQUIRED payload
					// field persists empty.
					"mcp_session_id": sessionID,
				},
			})
		}
	}

	return nil
}

func (s *auditingEventStore) Append(ctx context.Context, sessionID, streamID string, data []byte) error {
	return s.inner.Append(ctx, sessionID, streamID, data)
}

func (s *auditingEventStore) After(ctx context.Context, sessionID, streamID string, index int) iter.Seq2[[]byte, error] {
	return s.inner.After(ctx, sessionID, streamID, index)
}

func (s *auditingEventStore) SessionClosed(ctx context.Context, sessionID string) error {
	if s.auditor != nil {
		s.auditor.Emit(ctx, &audit.Event{
			Type: audit.EventMCPSessionClosed,
			Detail: map[string]string{
				"mcp_session_id": sessionID,
				"reason":         "session_closed",
			},
		})
	}
	err := s.inner.SessionClosed(ctx, sessionID)
	if err == nil && sessionID != "" {
		s.initializedSession.Delete(sessionID)
	}
	return err
}
