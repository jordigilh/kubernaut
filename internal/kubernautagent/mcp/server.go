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

package mcp

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	sharedauth "github.com/jordigilh/kubernaut/pkg/shared/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPServer wraps the go-sdk MCP server with Kubernaut-specific metadata.
type MCPServer struct {
	server    *mcpsdk.Server
	impl      *mcpsdk.Implementation
	toolCount atomic.Int32
}

// MCPServerOption configures optional NewMCPServer behavior. Additive: callers
// that pass none get the pre-#2016 default (an unset Logger, i.e. go-sdk's
// discard logger).
type MCPServerOption func(*mcpsdk.ServerOptions)

// WithMCPLogger threads a logr.Logger into the go-sdk server's ServerOptions
// via the logr->slog adapter, so SDK-internal log/error events (including
// OnInternalError -- go-sdk#1147/go-sdk#1153) reach KA's log stream instead
// of being silently dropped by the SDK's default discard logger (#2016/#2017).
func WithMCPLogger(logger logr.Logger) MCPServerOption {
	return func(opts *mcpsdk.ServerOptions) {
		opts.Logger = slog.New(reservedKeyHandler{Handler: logr.ToSlogHandler(logger)})
	}
}

// sdkReservedKeys are the DD-METRICS-002 keys KA's logger writes itself or
// owns by definition (Issue #2820). The go-sdk passes some of them as its
// own attributes (v1.9.1: "level" on "client log level set", "request_id",
// the JSON-RPC id, on "resource subscribed"), which would repeat the key on
// one JSON line, so they are renamed with an "mcp_" prefix. "error" is not
// renamed: on the slog path zapr writes it only once.
var sdkReservedKeys = map[string]string{
	"timestamp":      "mcp_timestamp",
	"level":          "mcp_log_level",
	"message":        "mcp_message",
	"service":        "mcp_service",
	"schema_version": "mcp_schema_version",
	"logger":         "mcp_logger",
	"caller":         "mcp_caller",
	"correlation_id": "mcp_correlation_id",
	"request_id":     "mcp_request_id",
}

// reservedKeyHandler renames top-level SDK attributes that collide with the
// line schema before handing the record to KA's logger.
type reservedKeyHandler struct {
	slog.Handler
}

// renameReserved renames a reserved top-level key. An empty-key group (also
// one an slog.LogValuer resolves to) is inlined at the top level by zapr, so
// its members are renamed too; named groups stay nested and untouched.
func renameReserved(a slog.Attr) slog.Attr {
	a.Value = a.Value.Resolve()
	if a.Key == "" && a.Value.Kind() == slog.KindGroup {
		members := a.Value.Group()
		renamed := make([]slog.Attr, len(members))
		for i, m := range members {
			renamed[i] = renameReserved(m)
		}
		a.Value = slog.GroupValue(renamed...)
		return a
	}
	if key, ok := sdkReservedKeys[a.Key]; ok {
		a.Key = key
	}
	return a
}

func (h reservedKeyHandler) Handle(ctx context.Context, r slog.Record) error {
	renamed := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		renamed.AddAttrs(renameReserved(a))
		return true
	})
	return h.Handler.Handle(ctx, renamed)
}

func (h reservedKeyHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = renameReserved(a)
	}
	return reservedKeyHandler{Handler: h.Handler.WithAttrs(out)}
}

// WithGroup nests later attributes under the group key, so they can't
// collide with top-level schema keys and are passed through unchanged
// (empty-key groups inside Handle/WithAttrs are inlined and renamed above).
func (h reservedKeyHandler) WithGroup(name string) slog.Handler {
	return h.Handler.WithGroup(name)
}

// NewMCPServer creates a new MCP server instance configured for Kubernaut Agent
// interactive mode. The server starts with zero tools; tools are registered
// via RegisterTools before the handler is created.
func NewMCPServer(keepAlive time.Duration, options ...MCPServerOption) *MCPServer {
	impl := &mcpsdk.Implementation{
		Name:    "kubernaut-agent-interactive",
		Version: "1.5.0",
	}

	opts := &mcpsdk.ServerOptions{}
	if keepAlive > 0 {
		opts.KeepAlive = keepAlive
	}
	for _, option := range options {
		option(opts)
	}
	server := mcpsdk.NewServer(impl, opts)

	return &MCPServer{
		server: server,
		impl:   impl,
	}
}

// Implementation returns the MCP server implementation metadata.
func (s *MCPServer) Implementation() *mcpsdk.Implementation {
	return s.impl
}

// ToolCount returns the number of tools registered with the MCP SDK server.
func (s *MCPServer) ToolCount() int {
	return int(s.toolCount.Load())
}

// Server returns the underlying go-sdk MCP server for handler construction.
func (s *MCPServer) Server() *mcpsdk.Server {
	return s.server
}

// ToolRegistration is a function that registers a tool with the MCP SDK server.
// Each tool package provides its own registration function that calls mcp.AddTool
// with the correct generic type parameters, avoiding import cycles.
type ToolRegistration func(server *mcpsdk.Server, userFromCtx func(context.Context) UserInfo)

// ToolDeps holds optional tool registration functions.
// nil fields are skipped during registration.
type ToolDeps struct {
	Investigate      ToolRegistration
	SelectWorkflow   ToolRegistration
	CompleteNoAction ToolRegistration
	// ListWorkflows registers the stateless kubernaut_list_workflows catalog
	// browse tool (#1677 Phase 2f, DD-WORKFLOW-019).
	ListWorkflows ToolRegistration
}

// MCPDeps holds the dependencies needed to bootstrap the MCP server.
type MCPDeps struct {
	// AuthMiddleware is required (non-nil) as proof that auth is available.
	// BootstrapMCP does NOT apply it; the caller must apply it at router level.
	AuthMiddleware func(http.Handler) http.Handler
	Tools          ToolDeps
	EventStore     *DelegatingEventStore // nil = no stream resumption or disconnect detection

	// KeepAlive is the server-side ping interval for MCP sessions (#1387).
	// Zero means no keepalive pings.
	KeepAlive time.Duration
	// SessionTimeout auto-closes idle MCP HTTP sessions (#1387).
	// Zero means never.
	SessionTimeout time.Duration
	// Logger receives go-sdk-internal log/error events (e.g. OnInternalError)
	// via the logr->slog adapter. Zero value (unset) preserves the pre-#2016
	// behavior of a discard logger. #2016/#2017.
	Logger logr.Logger
}

// userFromContext extracts the authenticated user identity from the request
// context (set by auth middleware). Returns the SA identity for trusted
// intermediary callers; tools.ResolveUser further resolves acting_user.
func userFromContext(ctx context.Context) UserInfo {
	info := sharedauth.GetUserInfoFromContext(ctx)
	if info.Username != "" {
		return UserInfo{Username: info.Username, Groups: info.Groups, ProviderType: info.ProviderType}
	}
	username := sharedauth.GetUserFromContext(ctx)
	return UserInfo{Username: username}
}

// registerTools invokes each non-nil ToolRegistration, which calls mcp.AddTool
// on the SDK server with the correct generic type parameters.
func (s *MCPServer) registerTools(deps ToolDeps) {
	userFn := userFromContext

	if deps.Investigate != nil {
		deps.Investigate(s.server, userFn)
		s.toolCount.Add(1)
	}
	if deps.SelectWorkflow != nil {
		deps.SelectWorkflow(s.server, userFn)
		s.toolCount.Add(1)
	}
	if deps.CompleteNoAction != nil {
		deps.CompleteNoAction(s.server, userFn)
		s.toolCount.Add(1)
	}
	if deps.ListWorkflows != nil {
		deps.ListWorkflows(s.server, userFn)
		s.toolCount.Add(1)
	}
}

// BootstrapMCP creates a fully configured MCP handler with tools registered
// via the MCP SDK's AddTool. Returns the raw handler and the MCPServer for
// lifecycle management.
//
// Authentication is NOT applied internally — the caller is responsible for
// wrapping the returned handler with auth middleware (e.g., via chi r.Use).
// This matches the production pattern in cmd/kubernautagent/main.go where
// auth is applied once at the /api/v1 router level.
//
// Panics if AuthMiddleware is nil — defense-in-depth guard ensuring the caller
// has auth available even though BootstrapMCP does not apply it (DD-AUTH-MCP-001).
func BootstrapMCP(deps MCPDeps) (http.Handler, *MCPServer) {
	if deps.AuthMiddleware == nil {
		panic("MCP interactive mode enabled but auth middleware is nil — refusing to start without authentication")
	}

	srv := NewMCPServer(deps.KeepAlive, WithMCPLogger(deps.Logger))
	srv.registerTools(deps.Tools)

	var opts *mcpsdk.StreamableHTTPOptions
	if deps.EventStore != nil || deps.SessionTimeout > 0 {
		opts = &mcpsdk.StreamableHTTPOptions{}
		if deps.EventStore != nil {
			opts.EventStore = deps.EventStore
		}
		if deps.SessionTimeout > 0 {
			opts.SessionTimeout = deps.SessionTimeout
		}
	}

	mcpHandler := mcpsdk.NewStreamableHTTPHandler(func(_ *http.Request) *mcpsdk.Server {
		return srv.Server()
	}, opts)

	return mcpHandler, srv
}

