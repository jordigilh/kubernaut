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

package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/tool"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/security"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// resultLabelSuccess is the tool-call/audit result label used when a tool
// invocation completes without error.
const resultLabelSuccess = string(ogenclient.ApifrontendToolExecutedPayloadToolOutcomeSuccess)

// auditStartRetention is how long the audit callback's start-time map
// retains an entry: strictly longer than the longest supported tool call
// (tools.MaxWatchDuration — a 15-minute kubernaut_watch) plus a sweep-tick
// margin, so a sweep can never evict the start of an ACTIVE call; a longer
// horizon only delays the eviction of genuinely abandoned entries.
const auditStartRetention = tools.MaxWatchDuration + 5*time.Minute

// NewRootAgent creates the ADK root agent with all registered tools.
// Returns the agent, the full tool list (for RBAC filtering), and any error.
//
//nolint:gocritic // hugeParam: value receiver intentional for immutable copy semantics
func NewRootAgent(cfg AgentConfig, opts ...Option) (agent.Agent, []tool.Tool, error) {
	cfg = cfg.Apply(opts...)

	if cfg.Instruction == "" {
		return nil, nil, fmt.Errorf("agent instruction must not be empty")
	}

	allTools, err := buildToolList(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("building tool list: %w", err)
	}

	if len(allTools) == 0 {
		return nil, nil, fmt.Errorf("tool list must not be empty: at least one tool is required")
	}

	beforeMetrics, afterMetrics := newMetricsToolCallbacks(cfg.ToolCallsTotal, cfg.ToolCallDuration)
	beforeAudit, afterAudit := newAuditToolCallbacks(cfg.Auditor, cfg.SessionService, cfg.Namespace)

	var beforeCallbacks []llmagent.BeforeToolCallback
	// beforeAudit runs FIRST so the measured execution_duration_ms is recorded
	// for every tool call, including ones a later guard (RBAC, rate limit)
	// short-circuits — ADK runs AfterToolCallbacks even then
	// (adk v1.0.0 internal/llmagent/base_flow.go:688-712 skips only tool.Run
	// when a before callback returns a response/error), and the audit event
	// must stay contract-complete on the denial path too (UT-AF-2989-009b).
	beforeCallbacks = append(beforeCallbacks, beforeAudit)
	if cfg.Authorizer != nil {
		beforeCallbacks = append(beforeCallbacks, newRBACGuard(cfg.Authorizer, cfg.Auditor))
	}
	if cfg.UserLimiter != nil {
		beforeCallbacks = append(beforeCallbacks, newRateLimitGuard(cfg.UserLimiter, cfg.Auditor))
	}
	beforeCallbacks = append(beforeCallbacks, beforeMetrics)

	beforePhase, afterPhase := newPhaseGuard(cfg.ActiveContextRegistry)
	beforeCallbacks = append(beforeCallbacks, beforePhase)

	beforeLog, afterLog := newToolLoggingCallbacks()
	beforeCallbacks = append(beforeCallbacks, beforeLog)

	a, err := llmagent.New(llmagent.Config{
		Name:                 "kubernaut-apifrontend",
		Description:          "Kubernaut API Frontend agent for incident triage and remediation",
		Model:                cfg.LLMModel,
		Tools:                allTools,
		Instruction:          cfg.Instruction,
		InstructionProvider:  cfg.InstructionProvider,
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{historySanitizer, checkpointToolFilter},
		AfterModelCallbacks:  []llmagent.AfterModelCallback{sanitizePresentDecisionResponse},
		BeforeToolCallbacks:  beforeCallbacks,
		AfterToolCallbacks:   []llmagent.AfterToolCallback{afterMetrics, afterAudit, afterPhase, afterLog},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating agent: %w", err)
	}

	return a, allTools, nil
}

// toolConstructor pairs a diagnostic name with its constructor function.
type toolConstructor struct {
	name string
	fn   func() (tool.Tool, error)
}

//nolint:gocritic // hugeParam: value copy intentional; function is internal
func buildToolList(cfg AgentConfig) ([]tool.Tool, error) {
	if cfg.SkipTools {
		return nil, nil
	}

	constructors := coreToolConstructors(cfg)
	if cfg.PromClient != nil {
		constructors = append(constructors, alertToolConstructors(cfg)...)
	}
	return instantiateTools(cfg, constructors)
}

// coreToolConstructors builds the always-registered tool constructors: K8s
// triage/remediation tools (AF SA), interactive KA-MCP tools, and fleet
// cluster discovery (registered conditionally when fleet is configured).
//
//nolint:gocritic // hugeParam: value copy intentional; function is internal
func coreToolConstructors(cfg AgentConfig) []toolConstructor {
	k8s := cfg.K8sClient
	dsC := cfg.DSClient
	mcpC := cfg.MCPClient
	dedicatedC := cfg.DedicatedClient
	if dedicatedC == nil {
		dedicatedC = mcpC
	}

	// All internal tools use AF ServiceAccount. Access control is enforced
	// at the MCP tool level (RBAC guard): if the user has permission to invoke
	// kubernaut_investigate, AF investigates on their behalf using its
	// own SA. Users do not need direct K8s permissions for triage.
	saFactory := auth.StaticDynamicFactory(k8s)

	return []toolConstructor{
		{"list_remediations", func() (tool.Tool, error) { return tools.NewListRemediationsTool(cfg.TypedClient, cfg.Namespace) }},
		{"get_remediation", func() (tool.Tool, error) { return tools.NewGetRemediationTool(cfg.TypedClient, cfg.Namespace) }},
		{"list_approval_requests", func() (tool.Tool, error) { return tools.NewListApprovalRequestsTool(cfg.TypedClient, cfg.Namespace) }},
		{"get_approval_request", func() (tool.Tool, error) { return tools.NewGetApprovalRequestTool(cfg.TypedClient, cfg.Namespace) }},
		// #2761 (DD-AF-020): RAR-scoped review-evidence read. Stateless; the
		// MCP RBAC guard enforces the narrow remediation-approver per-tool SAR
		// before the handler runs. Fails closed to unavailable without DS.
		{"list_approval_request_evidence", func() (tool.Tool, error) {
			return tools.NewListApprovalRequestEvidenceTool(cfg.TypedClient, dsC, cfg.Namespace)
		}},
		{"cancel_remediation", func() (tool.Tool, error) { return tools.NewCancelRemediationTool(cfg.TypedClient, cfg.Namespace) }},
		{"watch", func() (tool.Tool, error) { return tools.NewWatchTool(cfg.TypedClient, cfg.Namespace, cfg.Pool) }},
		{"investigate", func() (tool.Tool, error) {
			return tools.NewInvestigateMCPTool(&tools.InvestigateConfig{
				MCPClient:     dedicatedC,
				Client:        cfg.TypedClient,
				DynClient:     cfg.K8sClient,
				Namespace:     cfg.Namespace,
				Auditor:       cfg.Auditor,
				Registry:      cfg.InvestigationRegistry,
				Pool:          cfg.Pool,
				Signaler:      buildAgentISSignaler(cfg),
				Triager:       cfg.Triager,
				ScopeChecker:  cfg.ScopeChecker,
				ClusterLister: cfg.ClusterRegistry,
				// #2853 (AF-CRIT-2): AF-side per-user concurrent session
				// cap, the same UserLimiter instance the MCP bridge lane and
				// the newRateLimitGuard use, so both investigate lanes count
				// against one per-user budget.
				SessionLimiter: cfg.UserLimiter,
			}, cfg.RESTMapper)
		}},
		{"discover_workflows", func() (tool.Tool, error) { return tools.NewDiscoverWorkflowsTool(mcpC) }},
		{"select_workflow", func() (tool.Tool, error) { return tools.NewSelectWorkflowTool(mcpC, cfg.Auditor) }},
		{"present_decision", func() (tool.Tool, error) { return tools.NewPresentDecisionTool() }},
		{"get_remediation_history", func() (tool.Tool, error) { return tools.NewGetRemediationHistoryTool(dsC) }},
		{"get_effectiveness", func() (tool.Tool, error) { return tools.NewGetEffectivenessTool(dsC) }},
		{"get_audit_trail", func() (tool.Tool, error) { return tools.NewGetAuditTrailTool(dsC) }},
		// Generic K8s triage tools (#1230) — AF SA reads; access gated by MCP RBAC
		{"kubectl_get", func() (tool.Tool, error) {
			return tools.NewKubectlGetTool(saFactory, cfg.RESTMapper, cfg.FleetReaderFactory)
		}},
		{"kubectl_list", func() (tool.Tool, error) {
			return tools.NewKubectlListTool(saFactory, cfg.RESTMapper, cfg.FleetReaderFactory)
		}},
		{"kubectl_list_events", func() (tool.Tool, error) { return tools.NewKubectlListEventsTool(saFactory) }},
		// Fleet cluster discovery (BR-FLEET-054) — registered only when fleet is configured
		{"list_clusters", func() (tool.Tool, error) {
			if cfg.ClusterRegistry == nil {
				return nil, nil
			}
			return tools.NewListClustersTool(cfg.ClusterRegistry)
		}},
		// Interactive investigation tools — KA MCP backed
		{"message", func() (tool.Tool, error) { return tools.NewMessageTool(mcpC, cfg.Auditor) }},
		{"complete", func() (tool.Tool, error) { return tools.NewCompleteTool(mcpC, cfg.Auditor) }},
		{"cancel", func() (tool.Tool, error) { return tools.NewCancelInvestigationTool(mcpC, cfg.Auditor) }},
		{"status", func() (tool.Tool, error) { return tools.NewStatusTool(mcpC, cfg.Auditor) }},
		{"reconnect", func() (tool.Tool, error) {
			return tools.NewReconnectTool(mcpC, cfg.TypedClient, cfg.Namespace, cfg.Auditor)
		}},
		// RR tools — AF SA writes AF-owned CRDs
		{"check_existing_remediation", func() (tool.Tool, error) {
			return tools.NewCheckExistingRemediationTool(cfg.TypedClient, cfg.Namespace)
		}},
		{"remediate", func() (tool.Tool, error) {
			return tools.NewRemediateTool(cfg.TypedClient, k8s, cfg.Namespace, cfg.Triager, cfg.Auditor, cfg.ScopeChecker, cfg.ClusterRegistry)
		}},
	}
}

// alertToolConstructors builds the alert-observation tool constructors
// (#1367), registered only when Prometheus/Thanos is configured
// (severityTriage.enabled: true). Caller must check cfg.PromClient != nil.
//
//nolint:gocritic // hugeParam: value copy intentional; function is internal
func alertToolConstructors(cfg AgentConfig) []toolConstructor {
	return []toolConstructor{
		{"kubernaut_list_alerts", func() (tool.Tool, error) {
			return tools.NewListAlertsTool(cfg.PromClient)
		}},
		{"kubernaut_get_alert_details", func() (tool.Tool, error) {
			return tools.NewGetAlertDetailsTool(cfg.PromClient)
		}},
		{"kubernaut_investigate_alert", func() (tool.Tool, error) {
			return tools.NewInvestigateAlertTool(tools.InvestigateAlertConfig{
				Client:             cfg.TypedClient,
				DynClient:          cfg.K8sClient,
				ControllerNS:       cfg.Namespace,
				Triager:            cfg.Triager,
				PromClient:         cfg.PromClient,
				Auditor:            cfg.Auditor,
				ValidationFailures: cfg.AlertValidationFailures,
				Mapper:             cfg.RESTMapper,
				Signaler:           buildAlertISSignaler(cfg),
				ScopeChecker:       cfg.ScopeChecker,
				ClusterLister:      cfg.ClusterRegistry,
			})
		}},
	}
}

// instantiateTools calls each constructor, dropping tools that return a nil
// Tool (feature not configured, e.g. list_clusters without a ClusterRegistry)
// and session-dependent tools when interactive mode is disabled for cfg.
//
//nolint:gocritic // hugeParam: value copy intentional; function is internal
func instantiateTools(cfg AgentConfig, constructors []toolConstructor) ([]tool.Tool, error) {
	result := make([]tool.Tool, 0, len(constructors))
	for _, c := range constructors {
		t, err := c.fn()
		if err != nil {
			return nil, fmt.Errorf("creating tool %q: %w", c.name, err)
		}
		if t == nil {
			continue
		}
		if !cfg.InteractiveEnabled && tools.SessionDependentTools[t.Name()] {
			continue
		}
		result = append(result, t)
	}
	return result, nil
}

// NewRBACGuardForTest is an exported alias of newRBACGuard for integration
// testing via runner.Run. Production code should use the unexported constructor.
func NewRBACGuardForTest(authorizer auth.ToolAuthorizer, auditor audit.Emitter) llmagent.BeforeToolCallback {
	return newRBACGuard(authorizer, auditor)
}

// NewRateLimitGuardForTest is an exported alias of newRateLimitGuard for
// integration testing, mirroring NewRBACGuardForTest. Production code should
// use the unexported constructor.
func NewRateLimitGuardForTest(limiter *ratelimit.UserLimiter, auditor audit.Emitter) llmagent.BeforeToolCallback {
	return newRateLimitGuard(limiter, auditor)
}

// denyRBACGuard emits an EventAuthAccessDenied audit event (AU-12, if auditor
// is non-nil) and logs the denial, mirroring denyRBAC's contract in
// mcp_bridge.go for the A2A tool-calling path. userID may be empty (no
// identity yet resolved).
func denyRBACGuard(ctx agent.Context, auditor audit.Emitter, toolName, userID, reason string, groups []string, logErr error) {
	logger := logr.FromContextOrDiscard(ctx)
	if logErr != nil {
		logger.Error(logErr, "rbac-guard denied tool", "tool", toolName, "user", userID, "reason", reason)
	} else {
		logger.Info("rbac-guard denied tool", "tool", toolName, "user", userID, "reason", reason)
	}
	if auditor == nil {
		return
	}
	detail := map[string]string{
		"tool_name": toolName,
		"endpoint":  string(ogenclient.ApifrontendAuthAccessDeniedPayloadEndpointA2a),
	}
	if reason != "" {
		detail["reason"] = reason
	}
	if groups != nil {
		// user_role carries the JWT's group claims (the schema's
		// "User's actual role from JWT" field); the schema has no
		// groups field, so a groups key would never persist.
		detail["user_role"] = strings.Join(groups, ",")
	}
	auditor.Emit(ctx, &audit.Event{
		Type:   audit.EventAuthAccessDenied,
		UserID: userID,
		Detail: detail,
	})
}

// checkConsoleAccessGuard enforces the #1919 (AC-3, AC-6) coarse-grained
// console-access gate for the A2A tool-calling path: a separate, coarser gate
// than per-tool authorization, enforced here (not just at the advisory
// GET /a2a/access endpoint) so a client driving the A2A tool-calling loop
// directly cannot bypass it. Optional-interface type-assertion: authorizers
// that don't implement ConsoleAuthorizer (all pre-existing test doubles) skip
// this check unchanged (result == nil, ok == true). Returns the guard's
// terminal result (non-nil) when access is denied or the check errors.
func checkConsoleAccessGuard(ctx agent.Context, authorizer auth.ToolAuthorizer, auditor audit.Emitter, identity *auth.UserIdentity, toolName string) (result map[string]any, ok bool) {
	ca, isConsoleAuthorizer := authorizer.(auth.ConsoleAuthorizer)
	if !isConsoleAuthorizer {
		return nil, true
	}

	consoleAllowed, cErr := ca.CheckConsoleAccess(ctx, identity.Username, identity.Groups)
	if cErr != nil {
		denyRBACGuard(ctx, auditor, toolName, identity.Username, "console_authorizer_error", identity.Groups, cErr)
		return map[string]any{"error": "authorization check failed: console access"}, false
	}
	if !consoleAllowed {
		denyRBACGuard(ctx, auditor, toolName, identity.Username, "console_access_denied", identity.Groups, nil)
		return map[string]any{"error": "forbidden: no console access"}, false
	}
	return nil, true
}

// internalTriageTools lists the AF agent's own triage instruments: tools the
// agent uses to gather evidence during an investigation (registered on the
// ADK agent surface in pkg/apifrontend/tools, deliberately excluded from the
// MCP bridge) that are NOT part of Kubernaut's user-grantable surface.
// Kubernaut is not a frontend to Kubernetes; authorizing
// kubernaut_investigate authorizes the agent's evidence gathering as a whole
// (issue #2734, BR-INTERACTIVE-002). These tools execute as AF's
// ServiceAccount with read-only verbs; newRBACGuard authorizes them via the
// acting user's kubernaut_investigate grant instead of a per-tool grant --
// identity and console-access gates still apply fail-closed, and audit
// attribution of the agent's internal reads to the acting user is unchanged
// (AU-12/AU-3, BR-INTERACTIVE-003).
//
// Keep in sync with the kubectl/cluster-discovery constructors below and the
// rbacdocs parity generator's internalTools set (PR #2727).
var internalTriageTools = map[string]bool{
	"kubectl_get":         true,
	"kubectl_list":        true,
	"kubectl_list_events": true,
	"list_clusters":       true,
}

// IsInternalTriageTool reports whether name is one of the AF agent's
// internal triage instruments (#2734) -- agent-internal, not user-grantable,
// authorized via the acting user's kubernaut_investigate grant.
func IsInternalTriageTool(name string) bool {
	return internalTriageTools[name]
}

// newRBACGuard returns a BeforeToolCallback that enforces RBAC via SAR.
// Fail-closed: if no identity, authorizer error, or denial, the tool call is rejected.
// Denied attempts are emitted as audit events for FedRAMP SI-4 compliance.
// Internal triage tools (internalTriageTools, #2734) are authorized via the
// acting user's kubernaut_investigate grant (authorizing the investigation
// authorizes the agent's evidence gathering as a whole) rather than a per-tool
// grant; identity and console-access gates still apply.
func newRBACGuard(authorizer auth.ToolAuthorizer, auditor audit.Emitter) llmagent.BeforeToolCallback {
	return func(ctx agent.Context, t tool.Tool, _ map[string]any) (map[string]any, error) {
		toolName := t.Name()

		identity := auth.UserIdentityFromContext(ctx)
		if identity == nil {
			denyRBACGuard(ctx, auditor, toolName, "", "no_identity_in_context", nil, nil)
			return map[string]any{"error": "unauthorized: no identity in context"}, nil
		}

		if result, ok := checkConsoleAccessGuard(ctx, authorizer, auditor, identity, toolName); !ok {
			return result, nil
		}

		if internalTriageTools[toolName] {
			// #2734: the agent's internal evidence gathering is authorized by
			// the investigation grant, not by per-tool grants. Fail-closed on
			// authorizer errors, same as the per-tool path below.
			allowed, err := authorizer.Check(ctx, identity.Username, identity.Groups, "kubernaut_investigate")
			if err != nil {
				denyRBACGuard(ctx, auditor, toolName, identity.Username, "authorizer_error", identity.Groups, err)
				return map[string]any{"error": "authorization check failed"}, nil
			}
			if allowed {
				return nil, nil
			}
			denyRBACGuard(ctx, auditor, toolName, identity.Username, "no_investigate_grant", identity.Groups, nil)
			return map[string]any{"error": fmt.Sprintf("forbidden: kubernaut_investigate grant required for internal tool %q", toolName)}, nil
		}

		allowed, err := authorizer.Check(ctx, identity.Username, identity.Groups, toolName)
		if err != nil {
			denyRBACGuard(ctx, auditor, toolName, identity.Username, "authorizer_error", identity.Groups, err)
			return map[string]any{"error": "authorization check failed"}, nil
		}
		if allowed {
			return nil, nil
		}

		denyRBACGuard(ctx, auditor, toolName, identity.Username, "", identity.Groups, nil)
		return map[string]any{"error": fmt.Sprintf("forbidden: role does not grant access to tool %q", toolName)}, nil
	}
}

// newRateLimitGuard returns a BeforeToolCallback that enforces per-user
// tool-call rate limits in the A2A path (SEC-05). MCP bridge has its own
// rate limiter in wrapTool; this mirrors it for the A2A entry point.
func newRateLimitGuard(limiter *ratelimit.UserLimiter, auditor audit.Emitter) llmagent.BeforeToolCallback {
	return func(ctx agent.Context, t tool.Tool, _ map[string]any) (map[string]any, error) {
		identity := auth.UserIdentityFromContext(ctx)
		if identity == nil {
			return nil, nil
		}
		if limiter.AllowToolCall(identity.Username) {
			return nil, nil
		}
		logr.FromContextOrDiscard(ctx).Info("rate-limit-guard denied tool", "tool", t.Name(), "user", identity.Username, "reason", "rate_limited")
		if auditor != nil {
			auditor.Emit(ctx, &audit.Event{
				Type:   audit.EventRateLimitDenied,
				UserID: identity.Username,
				// The schema key is limit_type: the payload builder
				// reads limit_type/limit_value, never a tier key.
				Detail: map[string]string{
					"tool_name":   t.Name(),
					"endpoint":    string(ogenclient.ApifrontendAuthAccessDeniedPayloadEndpointA2a),
					"limit_type":  "a2a_tool",
					"limit_value": limiter.ToolCallsSnapshot(),
				},
			})
		}
		return map[string]any{"error": "rate limit exceeded — too many tool calls per minute, please retry later"}, nil
	}
}

// newMetricsToolCallbacks returns Before/After callbacks that track tool call
// metrics: af_tool_calls_total (counter) and af_tool_call_duration_seconds (histogram).
// Safe for concurrent use via sync.Map keyed by FunctionCallID.
//
// Leak analysis (SRE-1): entries are removed in `after` via LoadAndDelete. If `after`
// never runs (panic/cancel), leaked entries are bounded by LLM call rate (typically
// <100/min). Each entry is 24 bytes (time.Time). Worst case at 100 RPM with 100% loss
// is ~140KB/day — negligible for a long-running service. A periodic sweep is added as
// defense-in-depth.
//
// nolint:nilnil // every (nil, nil) return below is the ADK
// llmagent.BeforeToolCallback / AfterToolCallback contract's documented
// "don't override, proceed normally" signal, not our design choice — see the
// type doc: "To modify tool arguments and still run the tool, update args in
// place and return (nil, nil)." A non-nil map short-circuits the actual tool
// call, which these observability-only callbacks must never do
// (Issue #1546 Tier 2).
func newMetricsToolCallbacks(toolCalls *prometheus.CounterVec, toolDuration *prometheus.HistogramVec) (llmagent.BeforeToolCallback, llmagent.AfterToolCallback) {
	var starts sync.Map
	// 5-minute horizon: metrics-only (a >5-minute tool call loses its
	// histogram sample, the accepted bound when this pattern landed).
	go sweepAbandonedToolCallStarts(&starts, 5*time.Minute)

	before := func(ctx agent.Context, _ tool.Tool, _ map[string]any) (map[string]any, error) {
		if toolCalls == nil && toolDuration == nil {
			return nil, nil // nolint:nilnil
		}
		starts.Store(ctx.FunctionCallID(), time.Now())
		return nil, nil // nolint:nilnil
	}

	after := func(ctx agent.Context, t tool.Tool, _, _ map[string]any, toolErr error) (map[string]any, error) {
		resultLabel := resultLabelSuccess
		if toolErr != nil {
			resultLabel = "error"
		}
		if toolCalls != nil {
			toolCalls.WithLabelValues(t.Name(), resultLabel).Inc()
		}
		if toolDuration != nil {
			recordToolDuration(&starts, ctx, t, toolDuration)
		}
		return nil, nil // nolint:nilnil
	}

	return before, after
}

// sweepAbandonedToolCallStarts periodically evicts starts entries older than
// the given retention (tool calls that never reached the "after" callback,
// e.g. due to a crashed goroutine or dropped context) to prevent unbounded
// map growth. The metrics pair keeps its 5-minute horizon; the
// audit pair passes auditStartRetention, which exceeds the longest supported
// tool call so a sweep can never evict the start of an ACTIVE call (a
// 15-minute kubernaut_watch would otherwise record a fabricated 0).
func sweepAbandonedToolCallStarts(starts *sync.Map, retention time.Duration) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		sweepToolCallStartsOlderThan(starts, retention)
	}
}

// sweepToolCallStartsOlderThan evicts every starts entry older than the
// retention horizon in one pass (testable single sweep iteration).
func sweepToolCallStartsOlderThan(starts *sync.Map, retention time.Duration) {
	cutoff := time.Now().Add(-retention)
	starts.Range(func(key, value any) bool {
		if t, ok := value.(time.Time); ok && t.Before(cutoff) {
			starts.Delete(key)
		}
		return true
	})
}

// recordToolDuration observes the elapsed time since the matching "before"
// callback recorded a start time for this tool call, if one was recorded.
func recordToolDuration(starts *sync.Map, ctx agent.Context, t tool.Tool, toolDuration *prometheus.HistogramVec) {
	raw, ok := starts.LoadAndDelete(ctx.FunctionCallID())
	if !ok {
		return
	}
	start, ok := raw.(time.Time)
	if !ok {
		return
	}
	elapsed := time.Since(start).Seconds()
	toolDuration.WithLabelValues(t.Name(), "function").Observe(elapsed)
}

// NewToolLoggingCallbacksForTest is an exported alias of newToolLoggingCallbacks
// for unit testing. Production code should use the unexported constructor.
func NewToolLoggingCallbacksForTest() (llmagent.BeforeToolCallback, llmagent.AfterToolCallback) {
	return newToolLoggingCallbacks()
}

// NewMetricsToolCallbacksForTest is an exported alias of newMetricsToolCallbacks
// for unit testing. Production code should use the unexported constructor.
func NewMetricsToolCallbacksForTest(toolCalls *prometheus.CounterVec, toolDuration *prometheus.HistogramVec) (llmagent.BeforeToolCallback, llmagent.AfterToolCallback) {
	return newMetricsToolCallbacks(toolCalls, toolDuration)
}

// newToolLoggingCallbacks returns Before/After callbacks that log tool call
// start and completion at info level for operator observability (FedRAMP AU-12).
// Uses sync.Map keyed by FunctionCallID to correlate start times.
//
// nolint:nilnil // (nil, nil) below is the ADK llmagent.BeforeToolCallback /
// AfterToolCallback contract's documented "don't override, proceed normally"
// signal — see newMetricsToolCallbacks above for the full rationale.
func newToolLoggingCallbacks() (llmagent.BeforeToolCallback, llmagent.AfterToolCallback) {
	var starts sync.Map

	before := func(ctx agent.Context, t tool.Tool, _ map[string]any) (map[string]any, error) {
		starts.Store(ctx.FunctionCallID(), time.Now())
		logr.FromContextOrDiscard(ctx).Info("tool call started", "tool", t.Name(), "callID", ctx.FunctionCallID())
		return nil, nil // nolint:nilnil
	}

	after := func(ctx agent.Context, t tool.Tool, _, _ map[string]any, toolErr error) (map[string]any, error) {
		result := resultLabelSuccess
		if toolErr != nil {
			result = "error"
		}
		var durationMs int64
		if raw, ok := starts.LoadAndDelete(ctx.FunctionCallID()); ok {
			if start, ok := raw.(time.Time); ok {
				durationMs = time.Since(start).Milliseconds()
			}
		}
		logr.FromContextOrDiscard(ctx).Info("tool call completed", "tool", t.Name(), "callID", ctx.FunctionCallID(), "durationMs", durationMs, "result", result)
		return nil, nil // nolint:nilnil
	}

	return before, after
}

// BuildAgentISSignalerForTest exposes buildAgentISSignaler for integration tests.
func BuildAgentISSignalerForTest(cfg AgentConfig) tools.ISSignaler {
	return buildAgentISSignaler(cfg)
}

// buildAgentISSignaler returns an ISSignaler wired to the CRDSessionService.
// Returns nil when no SessionService is configured (e.g., unit tests).
func buildAgentISSignaler(cfg AgentConfig) tools.ISSignaler {
	if cfg.SessionService == nil {
		return nil
	}
	return &agentISSignalerAdapter{svc: cfg.SessionService}
}

type agentISSignalerAdapter struct {
	svc *session.CRDSessionService
}

func (a *agentISSignalerAdapter) SignalInteractive(ctx context.Context, rrNamespace, rrName, taskID, username string, groups []string, joinMode string) (string, error) {
	jm := isv1alpha1.SessionJoinModeStart
	if joinMode == "takeover" {
		jm = isv1alpha1.SessionJoinModeTakeover
	}
	return a.svc.CreateInvestigationSession(ctx, session.CreateISConfig{
		RRNamespace: rrNamespace,
		RRName:      rrName,
		TaskID:      taskID,
		Username:    username,
		Groups:      groups,
		JoinMode:    jm,
	})
}

func (a *agentISSignalerAdapter) UpdateCorrelation(ctx context.Context, crdName, kaSessionID string) error {
	return a.svc.UpdateISCorrelation(ctx, crdName, kaSessionID)
}

// BackfillOwnerReference implements tools.OwnerReferenceBackfiller (#2265).
func (a *agentISSignalerAdapter) BackfillOwnerReference(ctx context.Context, rrNamespace, rrName string, rrUID types.UID) {
	a.svc.BackfillOwnerReference(ctx, rrNamespace, rrName, rrUID)
}

// buildAlertISSignaler returns an AlertISSignaler wired to the CRDSessionService.
// Returns nil when no SessionService is configured (backward compat).
func buildAlertISSignaler(cfg AgentConfig) tools.AlertISSignaler {
	if cfg.SessionService == nil {
		return nil
	}
	return &alertISSignalerAdapter{svc: cfg.SessionService, namespace: cfg.Namespace}
}

type alertISSignalerAdapter struct {
	svc       *session.CRDSessionService
	namespace string
}

func (a *alertISSignalerAdapter) SignalInteractive(ctx context.Context, taskID, rrName, username string, groups []string) error {
	_, err := a.svc.CreateInvestigationSession(ctx, session.CreateISConfig{
		RRNamespace: a.namespace,
		RRName:      rrName,
		TaskID:      taskID,
		Username:    username,
		Groups:      groups,
		JoinMode:    isv1alpha1.SessionJoinModeStart,
	})
	return err
}

// BackfillOwnerReference implements tools.OwnerReferenceBackfiller (#2265).
func (a *alertISSignalerAdapter) BackfillOwnerReference(ctx context.Context, rrNamespace, rrName string, rrUID types.UID) {
	a.svc.BackfillOwnerReference(ctx, rrNamespace, rrName, rrUID)
}

// newAuditToolCallbacks returns the Before/After callback pair that emits a
// structured audit event for every tool invocation (FedRAMP AU-12
// compliance). The before half records the call's start time (keyed by
// FunctionCallID, the newMetricsToolCallbacks pattern) so the after half can
// measure execution_duration_ms — a schema-required numeric on
// tool.executed: a contract-complete emitter raises no numeric containment
// fallback. Entries abandoned by a missing after-callback are bounded and
// swept exactly like the metrics pair's (the SRE-1 receipt).
// Issue #1332: when kubernaut_remediate or kubernaut_investigate is called
// within an A2A task context, the audit event includes a2a_task_id for
// bidirectional task-to-RR correlation.
// G6 (revised #1332): IS CRD creation moved to kubernaut_investigate ISSignaler.
// The sessionSvc parameter is retained for future use but MaterializeCRD is no
// longer called from this callback.
//
//nolint:unparam // sessionSvc is intentionally unused (see doc comment above); kept in the signature -- and in cfg.SessionService at the sole call site -- for the planned future re-wiring rather than churning callers twice (Issue #1546 Tier 4)
func newAuditToolCallbacks(auditor audit.Emitter, sessionSvc *session.CRDSessionService, controllerNS string) (llmagent.BeforeToolCallback, llmagent.AfterToolCallback) {
	var starts sync.Map
	// The sweeper only has work when entries exist, and entries are only
	// stored when an auditor is configured — so a nil auditor (the dev/no
	// audit configuration) skips the goroutine entirely instead of ticking
	// over an always-empty map.
	if auditor != nil {
		go sweepAbandonedToolCallStarts(&starts, auditStartRetention)
	}

	before := func(ctx agent.Context, _ tool.Tool, _ map[string]any) (map[string]any, error) {
		if auditor == nil {
			return nil, nil // nolint:nilnil
		}
		starts.Store(ctx.FunctionCallID(), time.Now())
		return nil, nil // nolint:nilnil
	}

	after := func(ctx agent.Context, t tool.Tool, input, output map[string]any, toolErr error) (map[string]any, error) {
		if auditor == nil {
			return nil, nil // nolint:nilnil
		}

		detail := buildToolAuditDetail(ctx, t, input, toolErr)
		detail["execution_duration_ms"] = measuredToolDurationMs(&starts, ctx)

		// Issue #1189: A2A task-to-RR correlation. When kubernaut_remediate or
		// kubernaut_investigate succeeds within an A2A task, include both
		// a2a_task_id and rr_id in the audit event so the Data Store can
		// correlate them bidirectionally.
		sc := session.CreateContextFromContext(ctx)
		if sc != nil && sc.TaskID != "" {
			detail["a2a_task_id"] = sc.TaskID
		}
		correlateRRToSession(sc, t.Name(), toolErr, output, controllerNS, detail)
		// #2808 (AU-12): post-resolution enrichment for the evidence read.
		// The callback sees the untyped output map, so the resolved
		// correlation is lifted from the result wire fields and fingerprinted
		// with the #2749 non-echo helper — the raw correlation is never
		// echoed, and the read event never joins the business correlation
		// stream (the event's CorrelationID is never set to it).
		if t.Name() == "kubernaut_list_approval_request_evidence" && toolErr == nil {
			if resolved, _ := output["correlation_id"].(string); resolved != "" {
				detail["resolved_correlation_fingerprint"] = auditlifecycle.CorrelationFingerprint(resolved)
			}
		}

		userID := ""
		if identity := auth.UserIdentityFromContext(ctx); identity != nil {
			userID = identity.Username
		}

		auditor.Emit(ctx, &audit.Event{
			Type:   audit.EventToolExecuted,
			UserID: userID,
			Detail: detail,
		})

		return nil, nil // nolint:nilnil
	}

	return before, after
}

// measuredToolDurationMs returns the tool call's measured call-attempt wall
// time in milliseconds (guard evaluation plus tool run — the before-callback
// records the start ahead of the guards so denial paths stay measurable).
// execution_duration_ms is schema-required on tool.executed: the numeric
// containment site records no fallback for a contract-complete emitter. An
// absent start (a before-callback that never ran, or a genuinely abandoned
// entry past the retention horizon — which exceeds the longest supported
// tool call) records a measured ~0 rather than skipping the key: the denial
// path must stay contract-complete too.
func measuredToolDurationMs(starts *sync.Map, ctx agent.Context) string {
	elapsed := time.Duration(0)
	if raw, ok := starts.LoadAndDelete(ctx.FunctionCallID()); ok {
		if start, ok := raw.(time.Time); ok {
			elapsed = time.Since(start)
		}
	}
	return strconv.FormatInt(elapsed.Milliseconds(), 10)
}

// BuildToolAuditDetailForTest exposes buildToolAuditDetail for unit testing
// (A2A audit enrichment contracts), mirroring NewRBACGuardForTest.
func BuildToolAuditDetailForTest(ctx agent.Context, t tool.Tool, input map[string]any, toolErr error) map[string]string {
	return buildToolAuditDetail(ctx, t, input, toolErr)
}

// buildToolAuditDetail constructs the base audit-event detail map for a tool
// call: outcome, error (redacted), and namespace (when present in input).
// Logs the error at the call site (not in the audit event itself) for
// operator observability.
func buildToolAuditDetail(ctx agent.Context, t tool.Tool, input map[string]any, toolErr error) map[string]string {
	result := resultLabelSuccess
	if toolErr != nil {
		result = string(ogenclient.ApifrontendToolExecutedPayloadToolOutcomeFailure)
		logr.FromContextOrDiscard(ctx).Error(toolErr, "tool call failed", "tool", t.Name())
	}

	detail := map[string]string{
		"tool_name":    t.Name(),
		"tool_outcome": result,
	}
	if toolErr != nil {
		detail["error"] = security.RedactError(toolErr)
	}
	if ns, ok := input["namespace"].(string); ok && ns != "" {
		detail["namespace"] = ns
	}
	// #2761 (AU-3): the evidence read's subject must reach the audit trail on
	// the A2A path too. The callback sees the untyped input map, so the
	// addressing arguments are lifted here and run through the same shared
	// helper the MCP path's AuditableInput uses (tools.RAREvidenceAuditFields)
	// — never the raw correlation id.
	if t.Name() == "kubernaut_list_approval_request_evidence" {
		rarID, _ := input["rar_id"].(string)
		name, _ := input["name"].(string)
		for key, value := range tools.RAREvidenceAuditFields(rarID, name) {
			detail[key] = value
		}
	}
	return detail
}

// correlateRRToSession adds rr_id to detail (and updates sc's RR reference)
// when toolName is one of the RR-creating tools and it succeeded with a
// non-empty rr_id in output (#1189: A2A task-to-RR correlation).
func correlateRRToSession(sc *session.CreateContext, toolName string, toolErr error, output map[string]any, controllerNS string, detail map[string]string) {
	isRRCreatingTool := toolName == "kubernaut_remediate" || toolName == "kubernaut_investigate"
	if !isRRCreatingTool || toolErr != nil || output == nil {
		return
	}
	rrID, ok := output["rr_id"].(string)
	if !ok || rrID == "" {
		return
	}
	detail["rr_id"] = rrID
	if sc != nil {
		sc.RRName = rrID
		sc.RRNamespace = controllerNS
	}
}
