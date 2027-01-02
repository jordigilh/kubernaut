package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/semaphore"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/httputil"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	prom "github.com/jordigilh/kubernaut/pkg/apifrontend/prometheus"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/security"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/severity"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

const (
	defaultToolTimeout       = 30 * time.Second
	defaultMaxConcurrentTool = 10
)

// ISPhaseFinalizer updates the IS CRD phase after a terminal MCP action
// (complete/cancel). Implemented by session.CRDSessionService.
type ISPhaseFinalizer interface {
	FinalizeSessionByRR(ctx context.Context, rrNamespace, rrName string, phase isv1alpha1.SessionPhase) error
}

// ISPhaseForceFinalizer is the stronger finalization contract the #2370
// browser-safe cancel route needs: a successful user cancellation records
// Cancelled even over a racing terminal write (Completed), which
// FinalizeSessionByRR deliberately skips. Implemented by
// session.CRDSessionService (ForceFinalizeSessionsByRR); callers fall back
// to plain ISPhaseFinalizer when the concrete finalizer does not implement
// the force variant.
type ISPhaseForceFinalizer interface {
	ForceFinalizeSessionsByRR(ctx context.Context, rrNamespace, rrName string, phase isv1alpha1.SessionPhase) error
}

// ISSessionInitializer creates an IS CRD for interactive investigation flows.
// Implemented by session.CRDSessionService.
type ISSessionInitializer interface {
	InitializeSessionByRR(ctx context.Context, rrNamespace, rrName, kaSessionID, username string, groups []string) error
	CreateInvestigationSession(ctx context.Context, cfg session.CreateISConfig) (string, error)
	UpdateISCorrelation(ctx context.Context, crdName, kaSessionID string) error
	// BackfillOwnerReference sets the OwnerReference on an IS CRD created
	// before its target RR existed (#2265), once the RR is persisted.
	BackfillOwnerReference(ctx context.Context, rrNamespace, rrName string, rrUID types.UID)
}

// MCPBridgeConfig holds the configuration for the real MCP tool bridge.
type MCPBridgeConfig struct {
	// K8sClient is the dynamic K8s client used to ground newly-created
	// investigation RRs from Kubernetes Events.
	K8sClient             dynamic.Interface
	TypedClient           crclient.WithWatch
	Namespace             string
	KAMCPClient           ka.MCPClient
	KADedicatedClient     ka.MCPClient
	InvestigationRegistry *tools.MonitorRegistry
	DSClient              ds.Client
	PromClient            prom.Client
	Triager               *severity.Triager
	Authorizer            auth.ToolAuthorizer
	Auditor               audit.Emitter
	Logger                logr.Logger
	Metrics               *MCPBridgeMetrics
	ToolTimeout           time.Duration
	ToolTimeouts          map[string]time.Duration
	MaxConcurrentTools    int64
	UserLimiter           *ratelimit.UserLimiter
	SessionFinalizer      ISPhaseFinalizer
	SessionInitializer    ISSessionInitializer
	// ActiveContextRegistry enables clearing the per-user session mapping when
	// a terminal MCP tool (e.g. kubernaut_complete_no_action) succeeds (#1496).
	// When non-nil, the CNA handler calls Clear(username) on success.
	ActiveContextRegistry *launcher.ActiveContextRegistry
	// InteractiveEnabled controls whether session-dependent tools are registered.
	// When false, tools in tools.SessionDependentTools are skipped (#1366).
	InteractiveEnabled bool
	// RESTMapper resolves Kind strings to GVR for scope-aware namespace stripping.
	// If nil, falls back to the static clusterScopedKinds map.
	RESTMapper meta.RESTMapper
	// ScopeChecker rejects kubernaut_investigate RR creation for resources
	// outside Kubernaut's management scope (ADR-053; #2025, main-tracking
	// clone of #2022). Nil fails closed because scope cannot be verified.
	ScopeChecker scope.ScopeChecker
	// ClusterLister names known fleet clusters for the unattributed-refusal
	// message (#2362). Nil-safe: a nil lister preserves the legacy message.
	ClusterLister tools.ClusterLister
}

// MCPBridgeMetrics holds Prometheus collectors specific to MCP bridge operations.
type MCPBridgeMetrics struct {
	ToolCallsTotal   *prometheus.CounterVec
	ToolCallDuration *prometheus.HistogramVec
}

// GetToolTimeout returns the configured tool timeout or the default.
func (c *MCPBridgeConfig) GetToolTimeout() time.Duration {
	if c.ToolTimeout > 0 {
		return c.ToolTimeout
	}
	return defaultToolTimeout
}

// GetToolTimeoutFor returns the timeout for a specific tool, falling back
// to the global ToolTimeout if no per-tool override exists.
func (c *MCPBridgeConfig) GetToolTimeoutFor(toolName string) time.Duration {
	if c.ToolTimeouts != nil {
		if t, ok := c.ToolTimeouts[toolName]; ok && t > 0 {
			return t
		}
	}
	return c.GetToolTimeout()
}

// GetMaxConcurrentTools returns the configured max concurrency or the default.
func (c *MCPBridgeConfig) GetMaxConcurrentTools() int64 {
	if c.MaxConcurrentTools > 0 {
		return c.MaxConcurrentTools
	}
	return defaultMaxConcurrentTool
}

// toolGate reports whether a session-dependent tool should be registered,
// given cfg.InteractiveEnabled (#1366).
type toolGate func(name string) bool

// RegisterTools registers all MCP domain tools on the server with the real dispatch handlers.
// When cfg.InteractiveEnabled is false, session-dependent tools (those in
// tools.SessionDependentTools) are skipped (#1366).
func RegisterTools(srv *mcp.Server, cfg *MCPBridgeConfig) {
	if cfg == nil {
		panic("RegisterTools: cfg must not be nil")
	}
	if cfg.Authorizer == nil {
		panic("RegisterTools: Authorizer must not be nil")
	}
	if cfg.Logger.GetSink() == nil {
		cfg.Logger = logr.Discard()
	}
	sem := semaphore.NewWeighted(cfg.GetMaxConcurrentTools())
	shouldRegister := newToolGate(cfg)

	registerCRDTools(srv, cfg, sem, shouldRegister)
	registerInvestigationTool(srv, cfg, sem, shouldRegister)
	registerKAMCPTools(srv, cfg, sem, shouldRegister)
	registerDSTools(srv, cfg, sem)
	registerInteractiveTools(srv, cfg, sem, shouldRegister)
	registerAlertTools(srv, cfg, sem)
}

// newToolGate builds the shouldRegister predicate used to skip session-dependent
// tools (those in tools.SessionDependentTools) when interactive mode is disabled.
func newToolGate(cfg *MCPBridgeConfig) toolGate {
	return func(name string) bool {
		if cfg.InteractiveEnabled {
			return true
		}
		if tools.SessionDependentTools[name] {
			cfg.Logger.Info("skipping session-dependent tool (interactive disabled)", "tool", name)
			return false
		}
		return true
	}
}

// registerCRDTools registers the K8s CRD tools (ADR-022: all use AF's ServiceAccount).
// Namespace is always injected server-side — never exposed to LLM.
func registerCRDTools(srv *mcp.Server, cfg *MCPBridgeConfig, sem *semaphore.Weighted, shouldRegister toolGate) {
	registerTool(srv, cfg, sem, "kubernaut_list_remediations", "List active and recent remediations",
		func(ctx context.Context, args tools.ListRemediationsArgs) (any, error) {
			args.Namespace = cfg.Namespace
			return tools.HandleListRemediations(ctx, cfg.TypedClient, args)
		})

	registerTool(srv, cfg, sem, "kubernaut_get_remediation", "Get details of a specific remediation",
		func(ctx context.Context, args tools.GetRemediationArgs) (any, error) {
			args.Namespace = cfg.Namespace
			return tools.HandleGetRemediation(ctx, cfg.TypedClient, args)
		})

	registerTool(srv, cfg, sem, "kubernaut_list_approval_requests", "List remediation approval requests with optional filtering by decision status",
		func(ctx context.Context, args tools.ListApprovalRequestsArgs) (any, error) {
			args.Namespace = cfg.Namespace
			return tools.HandleListApprovalRequests(ctx, cfg.TypedClient, args)
		})

	registerTool(srv, cfg, sem, "kubernaut_get_approval_request", "Get full details of a specific remediation approval request, including the review_token that kubernaut_approve requires",
		func(ctx context.Context, args tools.GetApprovalRequestArgs) (any, error) {
			args.Namespace = cfg.Namespace
			return tools.HandleGetApprovalRequest(ctx, cfg.TypedClient, args)
		})

	// #2761 (DD-AF-020): typed, paged, redacted RAR-scoped review evidence for
	// the approval reviewer. Read-only; review_token remains the only
	// reviewed-content binding. Stateless: registered regardless of
	// interactive mode; the handler fails closed to the unavailable state when
	// DS is not configured.
	registerTool(srv, cfg, sem, "kubernaut_list_approval_request_evidence", "List the typed, redacted audit evidence for a remediation approval request's owning remediation (paged; pass next_cursor to page). Read-only review evidence; it does not affect approvals.",
		func(ctx context.Context, args tools.ListApprovalRequestEvidenceArgs) (any, error) {
			args.Namespace = cfg.Namespace
			return tools.HandleListApprovalRequestEvidence(ctx, cfg.TypedClient, cfg.DSClient, args)
		})

	registerApprovalTool(srv, cfg, sem)

	registerTool(srv, cfg, sem, "kubernaut_cancel_remediation", "Cancel an active remediation",
		func(ctx context.Context, args tools.CancelRemediationArgs) (any, error) {
			args.Namespace = cfg.Namespace
			return tools.HandleCancelRemediation(ctx, cfg.TypedClient, args)
		})

	registerTool(srv, cfg, sem, "kubernaut_watch", "Watch for remediation state changes",
		func(ctx context.Context, args tools.WatchArgs) (any, error) {
			args.Namespace = cfg.Namespace
			return tools.HandleWatch(ctx, cfg.TypedClient, args)
		})

	if shouldRegister("kubernaut_await_session") {
		registerTool(srv, cfg, sem, "kubernaut_await_session", "Wait for KA investigation session to become ready",
			func(ctx context.Context, args tools.AwaitSessionArgs) (any, error) {
				args.Namespace = cfg.Namespace
				return tools.HandleAwaitSession(ctx, cfg.TypedClient, args)
			})
	}
}

// registerInvestigationTool registers the KA investigation tool (MCP-only, non-blocking).
// Uses KADedicatedClient (SDKMCPClient) which creates dedicated non-pooled
// sessions for StartInvestigation. PooledMCPClient does not support StartInvestigation.
func registerInvestigationTool(srv *mcp.Server, cfg *MCPBridgeConfig, sem *semaphore.Weighted, shouldRegister toolGate) {
	if !shouldRegister("kubernaut_investigate") {
		return
	}
	dedicatedClient := cfg.KADedicatedClient
	if dedicatedClient == nil {
		dedicatedClient = cfg.KAMCPClient
	}
	isSignaler := buildISSignaler(cfg)
	var onInvestigateStarted tools.SessionStartedHook
	if isSignaler == nil {
		onInvestigateStarted = buildSessionStartedHook(cfg)
	}
	registerTool(srv, cfg, sem, "kubernaut_investigate", "Investigate an infrastructure incident",
		func(ctx context.Context, args tools.InvestigateMCPArgs) (any, error) {
			ctx = tools.ContextWithRESTMapper(ctx, cfg.RESTMapper)
			return tools.HandleInvestigationMCPWithRegistry(ctx, &tools.InvestigateConfig{
				MCPClient:     dedicatedClient,
				Client:        cfg.TypedClient,
				DynClient:     cfg.K8sClient,
				Namespace:     cfg.Namespace,
				Auditor:       cfg.Auditor,
				Registry:      cfg.InvestigationRegistry,
				OnStarted:     onInvestigateStarted,
				Signaler:      isSignaler,
				Triager:       cfg.Triager,
				ScopeChecker:  cfg.ScopeChecker,
				ClusterLister: cfg.ClusterLister,
				// #2853 (AF-CRIT-2): AF-side per-user concurrent session
				// cap, shared with the A2A lane's UserLimiter instance.
				SessionLimiter: cfg.UserLimiter,
			}, args, false, "")
		})
}

// registerKAMCPTools registers the workflow-selection/discovery/decision/catalog KA MCP tools.
func registerKAMCPTools(srv *mcp.Server, cfg *MCPBridgeConfig, sem *semaphore.Weighted, shouldRegister toolGate) {
	if shouldRegister("kubernaut_select_workflow") {
		registerTool(srv, cfg, sem, "kubernaut_select_workflow", "Select a workflow for an investigation",
			func(ctx context.Context, args tools.SelectWorkflowArgs) (any, error) {
				return tools.HandleSelectWorkflow(ctx, cfg.KAMCPClient, args, cfg.Auditor)
			})
	}

	if shouldRegister("kubernaut_discover_workflows") {
		registerTool(srv, cfg, sem, "kubernaut_discover_workflows", "Discover available workflows with parameter schemas",
			func(ctx context.Context, args tools.DiscoverWorkflowsArgs) (any, error) {
				result, err := tools.HandleDiscoverWorkflows(ctx, cfg.KAMCPClient, args)
				if err != nil {
					return result, err
				}
				emitAudit(ctx, cfg, "kubernaut_discover_workflows", audit.EventWorkflowDiscovery,
					map[string]string{"rr_id": args.RRID, "workflow_count": strconv.Itoa(result.Count)},
					withCorrelationID(args.RRID))
				return result, nil
			})
	}

	if shouldRegister("kubernaut_present_decision") {
		registerTool(srv, cfg, sem, "kubernaut_present_decision", "Present a decision point requiring user input",
			func(_ context.Context, args tools.PresentDecisionArgs) (any, error) {
				return tools.HandlePresentDecision(args), nil
			})
	}

	// kubernaut_list_workflows: moved from registerDSTools -- now backed by
	// KA's workflow catalog (cache-backed), not DS's REST API. #1677 Phase
	// 2f (DD-WORKFLOW-019).
	//
	// Bug fix (found via E2E TC-E2E-MCP-FULL-03, CI run on #1718): this was
	// wired to cfg.KAMCPClient (PooledMCPClient), which always fails --
	// ListWorkflows is a stateless catalog browse with no rr_id to key a
	// pooled session on (see PooledMCPClient.ListWorkflows's own doc
	// comment), so every call returned "ListWorkflows is a stateless
	// catalog query; use SDKMCPClient for non-interactive calls" instead of
	// a workflow list. registerInvestigationTool already established the
	// correct pattern for this exact class of stateless call (prefer
	// KADedicatedClient, the SDKMCPClient, falling back to KAMCPClient) --
	// this mirrors it.
	registerTool(srv, cfg, sem, "kubernaut_list_workflows", "List available workflows",
		func(ctx context.Context, args tools.ListWorkflowsArgs) (any, error) {
			listClient := cfg.KADedicatedClient
			if listClient == nil {
				listClient = cfg.KAMCPClient
			}
			return tools.HandleListWorkflowsKA(ctx, listClient, args)
		})
}

// registerDSTools registers the DataStorage-backed read-only query tools.
// These are always registered regardless of InteractiveEnabled.
func registerDSTools(srv *mcp.Server, cfg *MCPBridgeConfig, sem *semaphore.Weighted) {
	registerTool(srv, cfg, sem, "kubernaut_get_remediation_history", "Get remediation execution history",
		func(ctx context.Context, args tools.GetRemediationHistoryArgs) (any, error) {
			if cfg.DSClient == nil {
				return nil, fmt.Errorf("datastorage service unavailable")
			}
			return tools.HandleGetRemediationHistory(ctx, cfg.DSClient, args)
		})

	registerTool(srv, cfg, sem, "kubernaut_get_effectiveness", "Get remediation effectiveness metrics",
		func(ctx context.Context, args tools.GetEffectivenessArgs) (any, error) {
			if cfg.DSClient == nil {
				return nil, fmt.Errorf("datastorage service unavailable")
			}
			return tools.HandleGetEffectiveness(ctx, cfg.DSClient, args)
		})

	registerTool(srv, cfg, sem, "kubernaut_get_audit_trail", "Get audit trail for remediations",
		func(ctx context.Context, args tools.GetAuditTrailArgs) (any, error) {
			if cfg.DSClient == nil {
				return nil, fmt.Errorf("datastorage service unavailable")
			}
			return tools.HandleGetAuditTrail(ctx, cfg.DSClient, args)
		})
}

// registerInteractiveTools registers the interactive investigation tools (G1: 4-phase journey).
//
// Internal triage tools (kubectl_get, kubectl_list, kubectl_list_events,
// kubernaut_check_existing_remediation, kubernaut_remediate) are available
// only to AF's LLM agent (ADK path) and are not exposed via MCP.
// Stream investigation tool removed — merged into kubernaut_investigate.
func registerInteractiveTools(srv *mcp.Server, cfg *MCPBridgeConfig, sem *semaphore.Weighted, shouldRegister toolGate) {
	if shouldRegister("kubernaut_message") {
		registerTool(srv, cfg, sem, "kubernaut_message", "Send a message to an active investigation session",
			func(ctx context.Context, args tools.InteractiveActionArgs) (any, error) {
				return tools.HandleMessage(ctx, cfg.KAMCPClient, args, cfg.Auditor)
			})
	}

	if shouldRegister("kubernaut_complete") {
		registerTool(srv, cfg, sem, "kubernaut_complete", "Complete an investigation session",
			func(ctx context.Context, args tools.InteractiveActionArgs) (any, error) {
				result, err := tools.HandleComplete(ctx, cfg.KAMCPClient, args, cfg.Auditor)
				finalizeSessionPhase(ctx, cfg, args.RRID, isv1alpha1.SessionPhaseCompleted, err)
				return result, err
			})
	}

	if shouldRegister("kubernaut_cancel") {
		registerTool(srv, cfg, sem, "kubernaut_cancel", "Cancel an active investigation session",
			func(ctx context.Context, args tools.InteractiveActionArgs) (any, error) {
				result, err := tools.HandleCancel(ctx, cfg.KAMCPClient, args, cfg.Auditor)
				finalizeSessionPhase(ctx, cfg, args.RRID, isv1alpha1.SessionPhaseCancelled, err)
				return result, err
			})
	}

	if shouldRegister("kubernaut_complete_no_action") {
		registerTool(srv, cfg, sem, "kubernaut_complete_no_action", "Complete an investigation without selecting a workflow — dismiss or escalate to a human team",
			func(ctx context.Context, args tools.CompleteNoActionArgs) (any, error) {
				result, err := tools.HandleCompleteNoAction(ctx, cfg.KAMCPClient, args, cfg.Auditor)
				finalizeSessionPhase(ctx, cfg, args.RRID, isv1alpha1.SessionPhaseCompleted, err)
				if err == nil && cfg.ActiveContextRegistry != nil {
					if username := usernameFromCtx(ctx); username != "system" {
						cfg.ActiveContextRegistry.Clear(username)
					}
				}
				return result, err
			})
	}

	if shouldRegister("kubernaut_status") {
		registerTool(srv, cfg, sem, "kubernaut_status", "Get the current status of an investigation session",
			func(ctx context.Context, args tools.InteractiveActionArgs) (any, error) {
				return tools.HandleStatus(ctx, cfg.KAMCPClient, args, cfg.Auditor)
			})
	}

	if shouldRegister("kubernaut_reconnect") {
		registerTool(srv, cfg, sem, "kubernaut_reconnect", "Reconnect to a disconnected investigation session",
			func(ctx context.Context, args tools.InteractiveActionArgs) (any, error) {
				return tools.HandleReconnect(ctx, cfg.KAMCPClient, cfg.TypedClient, cfg.Namespace, args, cfg.Auditor)
			})
	}
}

// finalizeSessionPhase transitions the IS CRD to the given terminal phase after
// a successful interactive-action handler call, logging (not failing the tool
// call) if finalization itself errors.
func finalizeSessionPhase(ctx context.Context, cfg *MCPBridgeConfig, rrID string, phase isv1alpha1.SessionPhase, handlerErr error) {
	if handlerErr != nil || cfg.SessionFinalizer == nil {
		return
	}
	if fErr := cfg.SessionFinalizer.FinalizeSessionByRR(ctx, cfg.Namespace, rrID, phase); fErr != nil {
		cfg.Logger.Error(fErr, "IS CRD phase finalization failed", "rr_id", rrID, "phase", phase)
	}
}

// registerAlertTools registers alert observation tools (#1412) — only when
// Prometheus/Thanos is configured.
func registerAlertTools(srv *mcp.Server, cfg *MCPBridgeConfig, sem *semaphore.Weighted) {
	if cfg.PromClient == nil {
		return
	}
	registerTool(srv, cfg, sem, "kubernaut_list_alerts", "List currently firing or pending Prometheus/Thanos alerts, optionally filtered by namespace, severity, or state",
		func(ctx context.Context, args tools.ListAlertsArgs) (any, error) {
			return tools.HandleListAlerts(ctx, cfg.PromClient, args)
		})
}

// registerTool is a generic helper that registers a single tool with all cross-cutting concerns:
// RBAC enforcement, timeout, semaphore concurrency limiting, metrics, audit, and error redaction.
// Uses the generic mcp.AddTool to auto-generate InputSchema from the In struct.
func registerTool[In any](srv *mcp.Server, cfg *MCPBridgeConfig, sem *semaphore.Weighted, name, description string, handler func(context.Context, In) (any, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: description},
		wrapTool(cfg, sem, name, handler),
	)
}

// registerApprovalTool keeps the MCP input schema as ordinary JSON while the
// typed handler still receives raw JSON through ApproveArgs.UnmarshalJSON. The
// generic registration path would infer its schema from WorkflowOverride and
// incorrectly expose the persisted discriminated union to LLM/tool callers.
func registerApprovalTool(srv *mcp.Server, cfg *MCPBridgeConfig, sem *semaphore.Weighted) {
	schemaJSON, err := json.Marshal(tools.ApproveInputSchema())
	if err != nil {
		panic(fmt.Sprintf("marshal approval input schema: %v", err))
	}
	var schema map[string]any
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		panic(fmt.Sprintf("decode approval input schema: %v", err))
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "kubernaut_approve",
		Description: "Approve or reject a remediation approval request. Pass the review_token returned by kubernaut_get_approval_request; it binds the decision to the reviewed instance and content and is rejected if the request changed since review.",
		InputSchema: schema,
	}, wrapTool(cfg, sem, "kubernaut_approve", func(ctx context.Context, args tools.ApproveArgs) (any, error) {
		args.Namespace = cfg.Namespace
		return tools.HandleApprove(ctx, cfg.TypedClient, args, usernameFromCtx(ctx))
	}))
}

// wrapTool applies cross-cutting middleware to a tool handler:
// 1. RBAC check
// 2. Semaphore acquisition
// 3. Timeout enforcement
// 4. Panic recovery
// 5. Metrics and audit emission
// 6. Error redaction
//
// Returns a mcp.ToolHandlerFor compatible with the generic mcp.AddTool.
func wrapTool[In any](cfg *MCPBridgeConfig, sem *semaphore.Weighted, toolName string, handler func(context.Context, In) (any, error)) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, input In) (toolResult *mcp.CallToolResult, extra any, retErr error) {
		start := time.Now()

		defer func() {
			if r := recover(); r != nil {
				recordMetrics(cfg, toolName, "panic", start)
				emitAudit(ctx, cfg, toolName, audit.EventMCPToolFailed, map[string]string{"error": "internal error"})
				cfg.Logger.Error(fmt.Errorf("panic: %v", r), "tool handler panicked",
					"tool", toolName, "user", usernameFromCtx(ctx))
				toolResult = toolErrorResult("internal error")
			}
		}()

		// RBAC enforcement at runtime
		if err := checkRBAC(ctx, cfg, toolName); err != nil {
			return denyRBAC(ctx, cfg, toolName, start, err), nil, nil
		}

		// Per-user tool call rate limiting
		if cfg.UserLimiter != nil && !cfg.UserLimiter.AllowToolCall(usernameFromCtx(ctx)) {
			return denyRateLimited(ctx, cfg, toolName, start), nil, nil
		}

		// Timeout enforcement — covers semaphore wait + tool execution
		toolCtx, cancel := context.WithTimeout(ctx, cfg.GetToolTimeoutFor(toolName))
		defer cancel()

		// Semaphore for per-session concurrency limiting
		if err := sem.Acquire(toolCtx, 1); err != nil {
			return denyThrottled(ctx, cfg, toolName, start), nil, nil
		}
		defer sem.Release(1)

		// Execute handler
		result, err := handler(toolCtx, input)
		if err != nil {
			errResult, _ := handleToolExecError(ctx, toolCtx, cfg, toolName, start, input, err)
			return errResult, nil, nil
		}

		// Marshal result to JSON text
		resultJSON, err := json.Marshal(result)
		if err != nil {
			return handleMarshalError(ctx, cfg, toolName, start, err), nil, nil
		}

		return handleToolSuccess(ctx, cfg, toolName, start, input, result, resultJSON), nil, nil
	}
}

// denyRBAC builds the response for an RBAC-denied tool call, recording
// metrics/audit/logging as a side effect.
func denyRBAC(ctx context.Context, cfg *MCPBridgeConfig, toolName string, start time.Time, err error) *mcp.CallToolResult {
	recordMetrics(cfg, toolName, "denied", start)
	// BR-AUDIT-005 / AU-3, SI-10 (#2500): preserve protocol provenance for
	// every MCP denial path without weakening the fail-closed guard.
	// #2991 (AU-3): user_role carries the JWT's group claims — the schema's
	// "User's actual role from JWT" field was never populated before.
	extra := map[string]string{"endpoint": string(ogenclient.ApifrontendAuthAccessDeniedPayloadEndpointMcp)}
	if identity := auth.UserIdentityFromContext(ctx); identity != nil {
		extra["user_role"] = strings.Join(identity.Groups, ",")
	}
	emitAudit(ctx, cfg, toolName, audit.EventAuthAccessDenied, extra)
	cfg.Logger.Info("tool call denied by RBAC", "tool", toolName, "user", usernameFromCtx(ctx))
	return toolErrorResult(err.Error())
}

// denyRateLimited builds the response for a per-user rate-limited tool call.
func denyRateLimited(ctx context.Context, cfg *MCPBridgeConfig, toolName string, start time.Time) *mcp.CallToolResult {
	username := usernameFromCtx(ctx)
	recordMetrics(cfg, toolName, "rate_limited", start)
	emitAudit(ctx, cfg, toolName, audit.EventMCPToolFailed, map[string]string{"error": "rate_limited"})
	cfg.Logger.Info("tool call rate limited", "tool", toolName, "user", username)
	return toolErrorResult("rate limit exceeded — too many tool calls per minute, please retry later")
}

// denyThrottled builds the response for a concurrency-throttled tool call
// (per-session semaphore exhausted).
func denyThrottled(ctx context.Context, cfg *MCPBridgeConfig, toolName string, start time.Time) *mcp.CallToolResult {
	recordMetrics(cfg, toolName, "throttled", start)
	emitAudit(ctx, cfg, toolName, audit.EventMCPToolFailed, map[string]string{"error": "throttled"})
	cfg.Logger.Info("tool call throttled", "tool", toolName, "user", usernameFromCtx(ctx))
	return toolErrorResult("server busy — too many concurrent tool calls, please retry")
}

// handleToolExecError builds the response for a failed tool handler
// invocation, classifying the failure as "timeout" (toolCtx deadline
// exceeded/cancelled) or "error" otherwise. Returns the response and the
// resultLabel the caller should record for its own bookkeeping.
func handleToolExecError[In any](ctx, toolCtx context.Context, cfg *MCPBridgeConfig, toolName string, start time.Time, input In, err error) (*mcp.CallToolResult, string) {
	var denied *tools.ApprovalDecisionDeniedError
	if errors.As(err, &denied) {
		return handleApprovalDecisionDenied(ctx, cfg, toolName, start, input, err, denied), "denied"
	}
	resultLabel := "error"
	if toolCtx.Err() != nil {
		resultLabel = "timeout"
	}
	// #2853 (AF-CRIT-2): a per-user session-cap refusal is a rate-limit
	// outcome, not a generic error — classify it like denyRateLimited so
	// metrics and audit distinguish capacity refusals from failures.
	rateLimited := errors.Is(err, httputil.ErrRateLimited)
	if rateLimited {
		resultLabel = "rate_limited"
	}
	recordMetrics(cfg, toolName, resultLabel, start)
	redacted := security.RedactError(err)
	errDetail := map[string]string{"error": redacted}
	// #2853: the dedicated EventRateLimitDenied (tier user_session) was
	// already emitted at the refusal point (tools.acquireSessionSlot);
	// this protocol-level trace must not read as a generic tool failure,
	// so it carries the compact classifier instead of the full error
	// string (AU-2 reconstruction disambiguation).
	if rateLimited {
		errDetail["error"] = "rate_limited"
	}
	enrichAuditFromArgs(errDetail, input)
	if cfg.Namespace != "" {
		errDetail["namespace"] = cfg.Namespace
	}
	emitAudit(ctx, cfg, toolName, audit.EventMCPToolFailed, errDetail)
	if rateLimited {
		// Info, not Error: a capacity refusal is a client outcome, not a
		// service fault (parity with denyRateLimited's severity).
		cfg.Logger.Info("tool call rate limited",
			"tool", toolName, "result", resultLabel, "user", usernameFromCtx(ctx))
	} else {
		cfg.Logger.Error(err, "tool call failed",
			"tool", toolName, "result", resultLabel, "user", usernameFromCtx(ctx))
	}
	return toolErrorResult(redacted), resultLabel
}

func handleApprovalDecisionDenied[In any](ctx context.Context, cfg *MCPBridgeConfig, toolName string, start time.Time, input In, err error, denied *tools.ApprovalDecisionDeniedError) *mcp.CallToolResult {
	recordMetrics(cfg, toolName, "denied", start)
	errorCode := "invalid_input"
	if errors.Is(err, tools.ErrStaleReview) {
		// #2760 / DD-AF-018: a decision that does not name the reviewed
		// instance and content is a distinct, queryable denial outcome (AU-3,
		// SOC 2 CC7.2), not a generic validation failure.
		errorCode = "stale_review"
	}
	detail := map[string]string{
		"tool_outcome":          string(ogenclient.ApifrontendToolExecutedPayloadToolOutcomeDenied),
		"execution_duration_ms": fmt.Sprintf("%d", time.Since(start).Milliseconds()),
		"error_code":            errorCode,
	}
	enrichAuditFromArgs(detail, input)
	if args, ok := any(input).(tools.ApproveArgs); ok {
		detail["approval_request"] = args.RARName
		detail["approval_decision"] = args.Decision
	}
	if cfg.Namespace != "" {
		detail["namespace"] = cfg.Namespace
	}
	var options []emitAuditOption
	if denied != nil && denied.Audit != nil {
		info := denied.Audit
		if info.CorrelationID != "" {
			options = append(options, withCorrelationID(info.CorrelationID))
		}
		options = append(options, func(event *audit.Event) {
			event.Approval = &audit.ApprovalAudit{
				WorkflowID:          info.WorkflowID,
				OriginalParameters:  info.OriginalParameters,
				OverrideParameters:  info.OverrideParameters,
				EffectiveParameters: info.EffectiveParameters,
				ParameterEvidence:   info.ParameterEvidence,
				OverrideRationale:   info.OverrideRationale,
			}
		})
	}
	emitAudit(ctx, cfg, toolName, audit.EventToolExecuted, detail, options...)
	redacted := security.RedactError(err)
	cfg.Logger.Info("tool call denied", "tool", toolName, "user", usernameFromCtx(ctx), "reason", redacted)
	return toolErrorResult(redacted)
}

// handleMarshalError builds the response for a tool result that failed to
// marshal to JSON (should not normally happen; indicates a bug in the tool).
func handleMarshalError(ctx context.Context, cfg *MCPBridgeConfig, toolName string, start time.Time, err error) *mcp.CallToolResult {
	recordMetrics(cfg, toolName, "error", start)
	emitAudit(ctx, cfg, toolName, audit.EventMCPToolFailed, map[string]string{"error": "marshal failure"})
	cfg.Logger.Error(err, "tool result marshal failed", "tool", toolName, "user", usernameFromCtx(ctx))
	return toolErrorResult("internal error: failed to marshal result")
}

// handleToolSuccess builds the response for a successful tool call.
func handleToolSuccess[In any](ctx context.Context, cfg *MCPBridgeConfig, toolName string, start time.Time, input In, result any, resultJSON []byte) *mcp.CallToolResult {
	durationMs := fmt.Sprintf("%d", time.Since(start).Milliseconds())
	recordMetrics(cfg, toolName, "success", start)
	auditDetail := map[string]string{
		"tool_outcome":          string(ogenclient.ApifrontendToolExecutedPayloadToolOutcomeSuccess),
		"execution_duration_ms": durationMs,
	}
	enrichAuditFromArgs(auditDetail, input)
	if cfg.Namespace != "" {
		auditDetail["namespace"] = cfg.Namespace
	}
	// #2808 (AU-12): post-resolution enrichment. enrichAuditFromArgs runs on
	// the pre-resolution args, so it can only fingerprint the requested RAR
	// identity. Tools whose result resolves a remediation correlation
	// server-side expose it via ResolvedCorrelationResult; the resolved
	// correlation is fingerprinted with the #2749 non-echo helper — the raw
	// correlation is never echoed, and the read event never joins the
	// business correlation stream (CorrelationID is left untouched).
	if rc, ok := result.(tools.ResolvedCorrelationResult); ok {
		if resolved := rc.ResolvedCorrelation(); resolved != "" {
			auditDetail["resolved_correlation_fingerprint"] = auditlifecycle.CorrelationFingerprint(resolved)
		}
	}
	var auditOptions []emitAuditOption
	if approval, ok := result.(tools.ApproveResult); ok && approval.Audit != nil {
		info := approval.Audit
		if args, ok := any(input).(tools.ApproveArgs); ok {
			auditDetail["approval_request"] = args.RARName
			auditDetail["approval_decision"] = args.Decision
		}
		if info.CorrelationID != "" {
			auditOptions = append(auditOptions, withCorrelationID(info.CorrelationID))
		}
		auditOptions = append(auditOptions, func(event *audit.Event) {
			event.Approval = &audit.ApprovalAudit{WorkflowID: info.WorkflowID, OriginalParameters: info.OriginalParameters,
				OverrideParameters: info.OverrideParameters, EffectiveParameters: info.EffectiveParameters,
				ParameterEvidence: info.ParameterEvidence, OverrideRationale: info.OverrideRationale}
		})
	}
	emitAudit(ctx, cfg, toolName, audit.EventToolExecuted, auditDetail, auditOptions...)
	cfg.Logger.Info("tool call succeeded",
		"tool", toolName,
		"user", usernameFromCtx(ctx),
		"duration_ms", durationMs,
	)
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(resultJSON)}},
	}
}

// toolErrorResult builds an error CallToolResult with the given user-facing
// text.
func toolErrorResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
		IsError: true,
	}
}

// checkRBAC verifies the user has permission to invoke the named tool via SAR.
// Returns nil if allowed, or an error describing the denial.
func checkRBAC(ctx context.Context, cfg *MCPBridgeConfig, toolName string) error {
	return authorizeConsoleTool(ctx, cfg.Authorizer, toolName, auth.UserIdentityFromContext(ctx))
}

// authorizeConsoleTool enforces the shared Console authorization gates —
// the coarse-grained ConsoleAuthorizer check (#1919, AC-3/AC-6) followed by
// the per-tool ToolAuthorizer SAR — for every surface that dispatches a
// named tool on a user's behalf: the MCP bridge (checkRBAC) and the #2370
// browser-safe Console investigation-cancel route. Extracted so the two
// surfaces cannot drift (#2370 review finding 1: the cancel route
// initially enforced only authentication).
func authorizeConsoleTool(ctx context.Context, authorizer auth.ToolAuthorizer, toolName string, user *auth.UserIdentity) error {
	if user == nil {
		return fmt.Errorf("permission denied: authentication required to invoke %s", toolName)
	}

	if authorizer == nil {
		return fmt.Errorf("permission denied: no authorizer configured")
	}

	// #1919 (AC-3, AC-6): console access is a separate, coarser-grained gate
	// than per-tool authorization, enforced here (not just at the advisory
	// GET /a2a/access endpoint) so a client that never calls that endpoint
	// cannot bypass it. Optional-interface type-assertion: authorizers that
	// don't implement ConsoleAuthorizer (all pre-existing test doubles) skip
	// this check and fall through to the per-tool check unchanged.
	if ca, ok := authorizer.(auth.ConsoleAuthorizer); ok {
		consoleAllowed, cErr := ca.CheckConsoleAccess(ctx, user.Username, user.Groups)
		if cErr != nil {
			return fmt.Errorf("permission denied: console access check failed: %w", cErr)
		}
		if !consoleAllowed {
			return fmt.Errorf("permission denied: no console access")
		}
	}

	allowed, err := authorizer.Check(ctx, user.Username, user.Groups, toolName)
	if err != nil {
		return fmt.Errorf("permission denied: authorization check failed for %s: %w", toolName, err)
	}
	if !allowed {
		return fmt.Errorf("permission denied: role lacks access to %s", toolName)
	}
	return nil
}

func recordMetrics(cfg *MCPBridgeConfig, toolName, result string, start time.Time) {
	if cfg.Metrics == nil {
		return
	}
	duration := time.Since(start).Seconds()
	if cfg.Metrics.ToolCallsTotal != nil {
		cfg.Metrics.ToolCallsTotal.With(prometheus.Labels{"tool": toolName, "result": result}).Inc()
	}
	if cfg.Metrics.ToolCallDuration != nil {
		cfg.Metrics.ToolCallDuration.With(prometheus.Labels{"tool": toolName, "type": "mcp"}).Observe(duration)
	}
}

// emitAuditOption customizes a single emitAudit call without changing the
// signature (and therefore behavior) of its other call sites. Introduced for
// Issue #1923: emitAudit never set CorrelationID/RequestID on the audit.Event
// it built, so every event emitted through it fell back to a random UUID
// (see store_adapter.go's correlationID() fallback chain).
type emitAuditOption func(*audit.Event)

// withCorrelationID sets the audit.Event's CorrelationID, so downstream
// persistence (StoreAdapter) uses it instead of falling back to a synthetic
// UUID. Scoped narrowly to callers that opt in (e.g. kubernaut_discover_workflows
// passing the RR ID) -- other emitAudit call sites are unaffected.
func withCorrelationID(id string) emitAuditOption {
	return func(e *audit.Event) {
		e.CorrelationID = id
	}
}

func emitAudit(ctx context.Context, cfg *MCPBridgeConfig, toolName string, eventType audit.EventType, extra map[string]string, opts ...emitAuditOption) {
	if cfg.Auditor == nil {
		return
	}
	username := ""
	if user := auth.UserIdentityFromContext(ctx); user != nil {
		username = user.Username
	}
	detail := map[string]string{"tool_name": toolName}
	for k, v := range extra {
		detail[k] = v
	}
	event := &audit.Event{
		Timestamp: time.Now(),
		Type:      eventType,
		UserID:    username,
		Detail:    detail,
	}
	for _, opt := range opts {
		opt(event)
	}
	if clusterID := tools.ClusterIDFromContext(ctx); clusterID != "" {
		event.ClusterID = clusterID
		detail["cluster_id"] = clusterID
	}
	cfg.Auditor.Emit(ctx, event)
}

// enrichAuditFromArgs extracts known fields (session_id, rr_id, namespace) from tool
// args and adds them to the audit detail map. Uses JSON round-trip to inspect
// the generic In type without reflection, and also checks the AuditableInput interface.
func enrichAuditFromArgs[In any](detail map[string]string, input In) {
	if ai, ok := any(input).(tools.AuditableInput); ok {
		for k, v := range ai.AuditFields() {
			if v != "" {
				detail[k] = v
			}
		}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return
	}
	for _, key := range []string{"session_id", "rr_id"} {
		if v, ok := fields[key]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil && s != "" {
				detail[key] = s
			}
		}
	}
}

func usernameFromCtx(ctx context.Context) string {
	if identity := auth.UserIdentityFromContext(ctx); identity != nil && identity.Username != "" {
		return identity.Username
	}
	return "system"
}

// buildSessionStartedHook returns a SessionStartedHook that creates an IS CRD
// after a successful StartInvestigation. Returns nil if no SessionInitializer
// is configured. Legacy path retained for the non-blocking MCP bridge flow.
func buildSessionStartedHook(cfg *MCPBridgeConfig) tools.SessionStartedHook {
	if cfg.SessionInitializer == nil {
		return nil
	}
	return func(ctx context.Context, namespace, rrID, sessionID string) error {
		identity := auth.UserIdentityFromContext(ctx)
		if identity == nil {
			return nil
		}
		return cfg.SessionInitializer.InitializeSessionByRR(ctx, namespace, rrID, sessionID, identity.Username, identity.Groups)
	}
}

// buildISSignaler returns an ISSignaler adapter that wires
// CreateInvestigationSession + UpdateISCorrelation to the SessionInitializer.
// Returns nil if no SessionInitializer is configured.
func buildISSignaler(cfg *MCPBridgeConfig) tools.ISSignaler {
	if cfg.SessionInitializer == nil {
		return nil
	}
	return &isSignalerAdapter{
		initializer: cfg.SessionInitializer,
		namespace:   cfg.Namespace,
	}
}

type isSignalerAdapter struct {
	initializer ISSessionInitializer
	namespace   string
}

func (a *isSignalerAdapter) SignalInteractive(ctx context.Context, rrNamespace, rrName, taskID, username string, groups []string, joinMode string) (string, error) {
	jm := isv1alpha1.SessionJoinModeStart
	if joinMode == "takeover" {
		jm = isv1alpha1.SessionJoinModeTakeover
	}
	return a.initializer.CreateInvestigationSession(ctx, session.CreateISConfig{
		RRNamespace: rrNamespace,
		RRName:      rrName,
		TaskID:      taskID,
		Username:    username,
		Groups:      groups,
		JoinMode:    jm,
	})
}

func (a *isSignalerAdapter) UpdateCorrelation(ctx context.Context, crdName, kaSessionID string) error {
	return a.initializer.UpdateISCorrelation(ctx, crdName, kaSessionID)
}

// BackfillOwnerReference implements tools.OwnerReferenceBackfiller (#2265).
func (a *isSignalerAdapter) BackfillOwnerReference(ctx context.Context, rrNamespace, rrName string, rrUID types.UID) {
	a.initializer.BackfillOwnerReference(ctx, rrNamespace, rrName, rrUID)
}
