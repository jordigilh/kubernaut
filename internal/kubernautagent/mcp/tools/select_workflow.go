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

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/go-logr/logr"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/enrichment"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/investigator"
	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	"github.com/jordigilh/kubernaut/pkg/datastorage/models"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	"github.com/jordigilh/kubernaut/pkg/remediationapprovalrequest"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// EnrichmentRunner abstracts the enrichment call for testability.
type EnrichmentRunner interface {
	Enrich(ctx context.Context, req enrichment.EnrichRequest) (*enrichment.EnrichmentResult, error)
}

// WorkflowCatalog abstracts the workflow catalog lookup for testability.
type WorkflowCatalog interface {
	GetWorkflowByID(ctx context.Context, workflowID string) (*CatalogWorkflow, error)
}

// CatalogWorkflow represents the essential fields from a DataStorage workflow
// entry needed for the interactive selection response.
type CatalogWorkflow struct {
	WorkflowID             string                       `json:"workflow_id"`
	WorkflowName           string                       `json:"workflow_name"`
	ActionType             string                       `json:"action_type"`
	Version                string                       `json:"version"`
	ExecutionEngine        string                       `json:"execution_engine,omitempty"`
	ExecutionBundle        string                       `json:"execution_bundle,omitempty"`
	ExecutionBundleDigest  string                       `json:"execution_bundle_digest,omitempty"`
	ServiceAccountName     string                       `json:"service_account_name,omitempty"`
	ExecutionClusterID     string                       `json:"execution_cluster_id,omitempty"`
	EngineConfig           *apiextensionsv1.JSON        `json:"engine_config,omitempty"`
	Dependencies           *models.WorkflowDependencies `json:"dependencies,omitempty"`
	Resources              *corev1.ResourceRequirements `json:"resources,omitempty"`
	DeclaredParameterNames map[string]bool              `json:"declared_parameter_names,omitempty"`
	ParameterSchema        []models.WorkflowParameter   `json:"parameter_schema,omitzero"`
}

// PreSelectionContext accumulates results from pre-selection pipeline hooks
// that run before catalog lookup. Each hook may populate fields consumed by
// subsequent hooks or the final output.
//
// Pipeline ordering (PROPOSAL-EXT-003 §3, five-phase model):
//
//	pre-investigation → investigation → rca-resolution → pre-workflow-selection → workflow-selection
//
// Within pre-workflow-selection, hooks execute in registration order:
//
//	[enrichment] → [Goose recipe injection] → catalog lookup
//
// Enrichment always runs first so that Goose recipe prompt injections have
// access to the full enrichment context (owner chain, labels, history).
// See PROPOSAL-EXT-003 §3.3 and PROPOSAL-EXT-002 §5.2 for the data contract.
type PreSelectionContext struct {
	Enrichment *enrichment.EnrichmentResult
	// SessionID is the active interactive session ID, populated by Handle
	// before hooks run so hooks needing session-scoped audit attribution
	// (e.g. enrichment's K8s call audit, #1288 follow-up) don't need a
	// second sessions.GetDriver lookup.
	SessionID string
}

// PreSelectionHook is a single stage in the pre-workflow-selection pipeline.
// Hooks run in registration order before catalog lookup. A hook may read and
// write fields on PreSelectionContext; errors abort the pipeline.
//
// v1.5: enrichment (WithEnrichmentRunner) is the only registered hook.
// Next release: Goose recipe prompt injection hooks append after enrichment,
// receiving the populated Enrichment field as recipe parameter context --
// add a dedicated WithXxxHook option mirroring WithEnrichmentRunner's pattern
// when that lands (the generic WithPreSelectionHook constructor was removed
// as dead code in the #1677 dead-code sweep since nothing used it).
type PreSelectionHook func(ctx context.Context, input SelectWorkflowInput, user mcpinternal.UserInfo, pctx *PreSelectionContext) error

// SelectWorkflowInput defines the input schema for the kubernaut_select_workflow MCP tool.
type SelectWorkflowInput struct {
	RRID             string         `json:"rr_id"`
	WorkflowID       string         `json:"workflow_id"`
	Kind             string         `json:"kind,omitempty"`
	Name             string         `json:"name,omitempty"`
	Namespace        string         `json:"namespace,omitempty"`
	APIVersion       string         `json:"api_version,omitempty"`
	SpecHash         string         `json:"spec_hash,omitempty"`
	IncidentID       string         `json:"incident_id,omitempty"`
	Parameters       map[string]any `json:"parameters,omitempty"`
	ActingUser       string         `json:"acting_user,omitempty"`
	ActingUserGroups []string       `json:"acting_user_groups,omitempty"`
}

// UnmarshalJSON keeps MCP selection parameters as ordinary JSON while using
// json.Number for every numeric token. The persisted typed union is constructed
// only after this boundary; decoding through interface{} without UseNumber can
// round values such as 9007199254740993 before validation.
func (i *SelectWorkflowInput) UnmarshalJSON(data []byte) error {
	var wire struct {
		RRID             string          `json:"rr_id"`
		WorkflowID       string          `json:"workflow_id"`
		Kind             string          `json:"kind,omitempty"`
		Name             string          `json:"name,omitempty"`
		Namespace        string          `json:"namespace,omitempty"`
		APIVersion       string          `json:"api_version,omitempty"`
		SpecHash         string          `json:"spec_hash,omitempty"`
		IncidentID       string          `json:"incident_id,omitempty"`
		Parameters       json.RawMessage `json:"parameters"`
		ActingUser       string          `json:"acting_user,omitempty"`
		ActingUserGroups []string        `json:"acting_user_groups,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*i = SelectWorkflowInput{
		RRID: wire.RRID, WorkflowID: wire.WorkflowID, Kind: wire.Kind,
		Name: wire.Name, Namespace: wire.Namespace, APIVersion: wire.APIVersion,
		SpecHash: wire.SpecHash, IncidentID: wire.IncidentID,
		ActingUser: wire.ActingUser, ActingUserGroups: wire.ActingUserGroups,
	}
	raw := bytes.TrimSpace(wire.Parameters)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if _, _, err := sharedtypes.DecodeTypedParameterMap(raw); err != nil {
		return fmt.Errorf("invalid workflow parameters: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&i.Parameters); err != nil {
		return fmt.Errorf("decode workflow parameters: %w", err)
	}
	return nil
}

// actingUserOverride implements actingUserInput (registration.go).
func (i SelectWorkflowInput) actingUserOverride() (string, []string) {
	return i.ActingUser, i.ActingUserGroups
}

// SelectWorkflowOutput defines the output schema for the kubernaut_select_workflow MCP tool.
type SelectWorkflowOutput struct {
	Status     string                       `json:"status"`
	Workflow   *CatalogWorkflow             `json:"workflow,omitempty"`
	Enrichment *enrichment.EnrichmentResult `json:"enrichment,omitempty"`
	Confidence float64                      `json:"confidence"`
	Rationale  string                       `json:"rationale"`
}

// SelectWorkflowOption configures optional dependencies on SelectWorkflowTool.
type SelectWorkflowOption func(*SelectWorkflowTool)

// WithSelectWorkflowSignalContextResolver supplies the authoritative signal
// context used to scope interactive enrichment to the target fleet cluster.
func WithSelectWorkflowSignalContextResolver(resolver SignalContextResolver) SelectWorkflowOption {
	return func(t *SelectWorkflowTool) {
		t.signalResolver = resolver
	}
}

// WithSelectWorkflowFleetOverlayResolver supplies the authoritative fleet
// tool overlay resolver for interactive enrichment.
func WithSelectWorkflowFleetOverlayResolver(resolver investigator.FleetOverlayResolver) SelectWorkflowOption {
	return func(t *SelectWorkflowTool) {
		t.fleetOverlayResolver = resolver
	}
}

// WithEnrichmentRunner registers enrichment as the first pre-selection hook.
// Enrichment runs before any Goose recipe prompt injection hooks so that
// recipe parameters have access to the full enrichment context (#1012).
func WithEnrichmentRunner(runner EnrichmentRunner) SelectWorkflowOption {
	return func(t *SelectWorkflowTool) {
		t.preSelectionHooks = append(t.preSelectionHooks, func(ctx context.Context, input SelectWorkflowInput, user mcpinternal.UserInfo, pctx *PreSelectionContext) error {
			return t.runEnrichment(ctx, input, user, pctx, runner)
		})
	}
}

func (t *SelectWorkflowTool) runEnrichment(ctx context.Context, input SelectWorkflowInput, user mcpinternal.UserInfo, pctx *PreSelectionContext, runner EnrichmentRunner) error {
	if input.Kind == "" {
		t.logger.V(1).Info("enrichment skipped: kind not provided in select_workflow input")
		return nil
	}
	clusterID, incidentID, err := t.resolveSignalScope(ctx, input)
	if err != nil {
		return err
	}
	// #2792 (DD-AF-022): the reserved hub-local sentinel identifies the hub
	// cluster — enrichment runs against the hub with no fleet overlay, never
	// an overlay resolved for a gateway registration colliding with the
	// sentinel.
	if clusterID != "" && clusterID != fleet.ReservedHubClusterID {
		if t.fleetOverlayResolver == nil {
			return fmt.Errorf("resolve fleet overlay for cluster %q: resolver unavailable", clusterID)
		}
		overlay, overlayErr := t.fleetOverlayResolver.Overlay(ctx, clusterID)
		if overlayErr != nil {
			return fmt.Errorf("resolve fleet overlay for cluster %q: %w", clusterID, overlayErr)
		}
		if len(overlay) == 0 {
			return fmt.Errorf("resolve fleet overlay for cluster %q: overlay is empty", clusterID)
		}
		ctx = investigator.WithFleetOverlay(ctx, overlay)
	}
	result, err := runner.Enrich(ctx, enrichment.EnrichRequest{Kind: input.Kind, Name: input.Name, Namespace: input.Namespace, APIVersion: input.APIVersion, SpecHash: input.SpecHash, ClusterID: clusterID, IncidentID: incidentID})
	t.emitInteractiveK8sCall(input, user, pctx.SessionID, err) //nolint:contextcheck // emitInteractiveK8sCall uses audit.StoreBestEffort by design (ADR-038); see its doc comment
	if err != nil {
		if errors.Is(err, enrichment.ErrRBACForbidden) {
			return ErrCodeForbidden.WithDetail("namespace", input.Namespace)
		}
		t.logger.Error(err, "enrichment failed", "namespace", input.Namespace, "kind", input.Kind)
		return ErrCodeInternalError.WithDetail("stage", "enrichment")
	}
	pctx.Enrichment = result
	return nil
}

func (t *SelectWorkflowTool) resolveSignalScope(ctx context.Context, input SelectWorkflowInput) (string, string, error) {
	incidentID := input.IncidentID
	if t.signalResolver == nil {
		return "", incidentID, nil
	}
	signal, err := t.signalResolver.ResolveSignalContext(ctx, input.RRID)
	if err != nil {
		return "", "", fmt.Errorf("resolve signal context: %w", err)
	}
	if signal == nil {
		return "", incidentID, nil
	}
	if incidentID == "" {
		incidentID = signal.IncidentID
	}
	return signal.ClusterID, incidentID, nil
}

// WithSelectWorkflowAuditStore enables aiagent.interactive.k8s_call audit
// emission for the K8s lookups enrichment performs during workflow selection
// (BR-INTERACTIVE-003 #3, audit catalog gap follow-up). #1288: KA never
// impersonates the user at the K8s API level -- the call always executes
// under KA's own SA -- so this event's purpose is audit attribution, not
// RBAC enforcement.
func WithSelectWorkflowAuditStore(store audit.AuditStore) SelectWorkflowOption {
	return func(t *SelectWorkflowTool) {
		if store != nil {
			t.auditStore = store
		}
	}
}

// emitInteractiveK8sCall records aiagent.interactive.k8s_call for the K8s
// lookup enrichment performs on behalf of the acting user during interactive
// workflow selection. One event summarizes the enrichment call (owner-chain
// walk + spec-hash fetch) rather than each individual dynamic-client Get,
// matching EventTypeEnrichmentCompleted's existing per-Enrich()-call
// granularity. Fire-and-forget (ADR-038): no-op when no store is configured.
func (t *SelectWorkflowTool) emitInteractiveK8sCall(input SelectWorkflowInput, user mcpinternal.UserInfo, sessionID string, enrichErr error) {
	if t.auditStore == nil {
		return
	}
	event := audit.NewEvent(audit.EventTypeInteractiveK8sCall, input.RRID,
		audit.WithSessionID(sessionID),
		audit.WithActingUser(user.Username),
	)
	event.EventAction = audit.ActionInteractiveK8sCall
	if clusterID := t.clusterIDForSession(sessionID); clusterID != "" {
		event.ClusterID = clusterID
	}
	event.Data["resource"] = input.Kind
	event.Data["verb"] = "get"
	event.Data["namespace"] = input.Namespace
	event.Data["resource_name"] = input.Name

	switch {
	case enrichErr == nil:
		event.EventOutcome = audit.OutcomeSuccess
		event.Data["http_status_code"] = 200
	case errors.Is(enrichErr, enrichment.ErrRBACForbidden):
		event.EventOutcome = audit.OutcomeFailure
		event.Data["http_status_code"] = 403
	default:
		event.EventOutcome = audit.OutcomeFailure
		event.Data["http_status_code"] = 500
	}
	audit.StoreBestEffort(context.Background(), t.auditStore, event, t.logger)
}

func (t *SelectWorkflowTool) clusterIDForSession(sessionID string) string {
	if t.sessions == nil {
		return ""
	}
	signal := t.sessions.GetSignalContext(sessionID)
	if signal == nil {
		return ""
	}
	return signal.ClusterID
}

// SelectWorkflowTool handles the kubernaut_select_workflow MCP tool.
// BR-INTERACTIVE-005: enables interactive workflow selection.
// #1012: internalized enrichment via pre-selection pipeline.
type SelectWorkflowTool struct {
	catalog              WorkflowCatalog
	sessions             mcpinternal.SessionManager
	httpCompleter        HTTPSessionCompleter
	mutexProvider        SessionMutexProvider
	timeoutTracker       TimeoutTracker
	preSelectionHooks    []PreSelectionHook
	auditStore           audit.AuditStore
	logger               logr.Logger
	signalResolver       SignalContextResolver
	fleetOverlayResolver investigator.FleetOverlayResolver
}

// WithHTTPSessionCompleter enables session completion (auto-complete) for the
// select_workflow tool. When set, selecting a workflow writes the final result
// to the HTTP session store and releases the MCP lease.
func WithHTTPSessionCompleter(completer HTTPSessionCompleter) SelectWorkflowOption {
	return func(t *SelectWorkflowTool) {
		if completer != nil {
			t.httpCompleter = completer
		}
	}
}

// WithMutexProvider enables per-rrID mutex sharing for concurrency safety.
func WithMutexProvider(provider SessionMutexProvider) SelectWorkflowOption {
	return func(t *SelectWorkflowTool) {
		if provider != nil {
			t.mutexProvider = provider
		}
	}
}

// WithLogger sets the logger for the tool. Hooks use this logger to emit
// debug-level diagnostics (e.g. enrichment skipped when kind is empty).
func WithLogger(logger logr.Logger) SelectWorkflowOption {
	return func(t *SelectWorkflowTool) {
		t.logger = logger
	}
}

// WithSelectWorkflowTimeoutTracker sets the inactivity-timeout tracker so
// select_workflow can cancel the session's timer on completion (#1654), the
// same way complete_no_action and investigate(cancel) already do. Without
// this, a session terminated by workflow selection keeps its inactivity
// timer running until it fires ~InactivityTimeout later against an
// already-terminal session.
func WithSelectWorkflowTimeoutTracker(tt TimeoutTracker) SelectWorkflowOption {
	return func(t *SelectWorkflowTool) {
		if tt != nil {
			t.timeoutTracker = tt
		}
	}
}

// NewSelectWorkflowTool creates the tool handler with its dependencies.
func NewSelectWorkflowTool(catalog WorkflowCatalog, sessions mcpinternal.SessionManager, opts ...SelectWorkflowOption) *SelectWorkflowTool {
	t := &SelectWorkflowTool{catalog: catalog, sessions: sessions, logger: logr.Discard()}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// Handle executes the workflow selection after validating input and session.
//
// v1.5: requires a prior discover_workflows call (strict gating). The workflow_id
// must be one of the IDs from the discovery result. After selection, the tool
// auto-completes the session by writing the final InvestigationResult to the HTTP
// session store and releasing the MCP lease.
//
// The pre-workflow-selection pipeline runs all registered hooks in order before
// catalog lookup. In v1.5, enrichment is the only hook. Future releases add
// Goose recipe prompt injection as subsequent hooks — see PROPOSAL-EXT-003 §3.3
// (pre-workflow-selection) and PROPOSAL-EXT-002.
func (t *SelectWorkflowTool) Handle(ctx context.Context, input SelectWorkflowInput, user mcpinternal.UserInfo) (SelectWorkflowOutput, error) {
	if err := validateSelectWorkflowInput(input); err != nil {
		return SelectWorkflowOutput{}, err
	}

	if t.mutexProvider != nil {
		mu := t.mutexProvider.GetSessionMutex(input.RRID)
		mu.Lock()
		defer mu.Unlock()
	}

	driver, driverErr := t.authorizeSelectionDriver(input, user)
	if driverErr != nil {
		return SelectWorkflowOutput{}, driverErr
	}

	backfillTargetFromRCA(&input, driver)
	if err := t.validateSelectionTarget(input, driver); err != nil {
		return SelectWorkflowOutput{}, err
	}

	pctx := &PreSelectionContext{SessionID: driver.SessionID}
	for _, hook := range t.preSelectionHooks {
		if err := hook(ctx, input, user, pctx); err != nil {
			return SelectWorkflowOutput{}, err
		}
	}

	workflow, err := t.catalog.GetWorkflowByID(ctx, input.WorkflowID)
	if err != nil {
		return SelectWorkflowOutput{}, fmt.Errorf("workflow catalog lookup failed: %w", err)
	}
	parameters := input.Parameters
	if workflow.ParameterSchema != nil && driver.RCAResult != nil {
		selected := buildFinalResult(driver.RCAResult, workflow, driver.DiscoveryResult)
		applySelectionParameterOverrides(selected, input.Parameters)
		parameters = selected.Parameters
	}
	if err := validateSelectedParameters(parameters, workflow); err != nil {
		return SelectWorkflowOutput{}, err
	}

	// #1654: stop the inactivity timer synchronously (not deferred to the
	// completion goroutine below) — the session is terminating regardless of
	// whether an HTTP completer is wired, so the timer must not be left
	// running to fire later against an already-terminal session.
	if t.timeoutTracker != nil {
		t.timeoutTracker.StopTracking(driver.SessionID)
	}

	// Auto-complete: build final InvestigationResult from RCA + selected workflow,
	// write to HTTP session store, and release the MCP lease. Deferred to a
	// goroutine so the tool response reaches the caller before session teardown
	// closes the transport (fixes "incomplete chunked read" in kagenti).
	t.completeSelectionAsync(input, driver, workflow)

	return SelectWorkflowOutput{
		Status:     "workflow_selected",
		Workflow:   workflow,
		Enrichment: pctx.Enrichment,
		Confidence: 1.0,
		Rationale:  "User-selected via interactive mode",
	}, nil
}

// validateSelectionTarget prevents an interactive caller from turning a
// stale discovery snapshot or a caller-supplied target override into an
// executable workflow. The RCA target's exact GVK must have been verified on
// the same cluster before selection; generic RCA results without a target do
// not require this Kubernetes-specific check.
func (t *SelectWorkflowTool) validateSelectionTarget(input SelectWorkflowInput, driver *mcpinternal.InteractiveSession) error {
	if driver == nil || driver.RCAResult == nil {
		return ErrCodeNoSession
	}
	target := driver.RCAResult.RemediationTarget
	if target.Kind == "" {
		// #2746 review r6 finding 1: the HumanReviewNeeded rejection below is
		// deliberately scoped to TARGETED RCAs. A targeted review-required RCA
		// rejects here because the target itself is unverified; a target-less
		// review-required RCA (e.g. a #2746 stored-RCA short-circuit whose
		// alternatives remain presented) stays selectable so the operator can
		// confirm a catalog-validated alternative — the review flag survives
		// on the result and re-surfaces as NeedsHumanReview at the AgentSession
		// boundary (mapping.go), where the approval flow gates execution.
		return nil
	}
	if driver.RCAResult.HumanReviewNeeded {
		return ErrCodeInvalidWorkflow.WithDetail("reason", "RCA requires human review before workflow selection")
	}
	if !investigator.TargetAPIVersionValidationMatches(driver.RCAResult, t.clusterIDForSession(driver.SessionID)) {
		return ErrCodeInvalidInput.WithDetail("field", "remediation_target.api_version")
	}
	if !strings.EqualFold(input.Kind, target.Kind) || input.Name != target.Name ||
		input.Namespace != target.Namespace || input.APIVersion != target.APIVersion {
		return ErrCodeInvalidInput.WithDetail("field", "remediation_target")
	}
	return nil
}

// authorizeSelectionDriver verifies the requesting user is the active driver
// of an interactive session that has already completed discover_workflows
// for a workflow_id present in the discovery result (v1.5 strict gating).
func (t *SelectWorkflowTool) authorizeSelectionDriver(input SelectWorkflowInput, user mcpinternal.UserInfo) (*mcpinternal.InteractiveSession, error) {
	if !t.sessions.IsDriverActive(input.RRID) {
		return nil, ErrCodeNoSession
	}

	driver, err := t.sessions.GetDriver(input.RRID)
	if err != nil || driver == nil {
		return nil, ErrCodeNoSession
	}

	if driver.ActingUser.Username != user.Username {
		return nil, ErrCodeNotDriver
	}

	// v1.5 strict gating: require prior discover_workflows call.
	if driver.DiscoveryResult == nil {
		return nil, ErrCodeDiscoveryRequired
	}

	// v1.5 strict validation: workflow_id must be from the discovery results.
	if !isWorkflowInDiscoveryResult(input.WorkflowID, driver.DiscoveryResult) {
		return nil, ErrCodeInvalidWorkflow
	}

	return driver, nil
}

// backfillTargetFromRCA fills empty target-resource fields on input from the
// stored RCA when the caller (AF's LLM) omits them. The RCA already
// identified the target during investigation — no reason to require the
// caller to repeat it.
func backfillTargetFromRCA(input *SelectWorkflowInput, driver *mcpinternal.InteractiveSession) {
	if driver.RCAResult == nil {
		return
	}
	target := driver.RCAResult.RemediationTarget
	if input.Kind == "" {
		input.Kind = target.Kind
	}
	if input.Name == "" {
		input.Name = target.Name
	}
	if input.Namespace == "" {
		input.Namespace = target.Namespace
	}
	if input.APIVersion == "" {
		input.APIVersion = target.APIVersion
	}
}

// completeSelectionAsync builds the final InvestigationResult from the RCA +
// selected workflow, then writes it to the HTTP session store and releases
// the MCP lease in a background goroutine. Deferring to a goroutine lets the
// tool response reach the caller before session teardown closes the
// transport (fixes "incomplete chunked read" in kagenti). No-op when the
// HTTP completer or RCA result is unavailable.
func (t *SelectWorkflowTool) completeSelectionAsync(input SelectWorkflowInput, driver *mcpinternal.InteractiveSession, workflow *CatalogWorkflow) {
	if t.httpCompleter == nil || driver.RCAResult == nil {
		return
	}

	finalResult := buildFinalResult(driver.RCAResult, workflow, driver.DiscoveryResult)
	applySelectionParameterOverrides(finalResult, input.Parameters)
	if finalResult.Parameters == nil && driver.DiscoveryResult != nil {
		t.logger.V(1).Info("no discovered parameters resolved for selected workflow",
			"rr_id", input.RRID, "workflow_id", input.WorkflowID)
	}
	sessionID := driver.SessionID
	rrID := input.RRID
	logger := t.logger
	completer := t.httpCompleter
	sessions := t.sessions
	mutexProvider := t.mutexProvider
	go func() {
		// KA-HIGH-3: Re-acquire the session mutex to prevent TOCTOU
		// between response delivery and HTTP/lease cleanup.
		if mutexProvider != nil {
			mu := mutexProvider.GetSessionMutex(rrID)
			mu.Lock()
			defer mu.Unlock()
		}
		CompleteHTTPSession(completer, rrID, finalResult, logger, "select_workflow")

		if releaseErr := sessions.Release(sessionID, "workflow_selected"); releaseErr != nil {
			if !errors.Is(releaseErr, mcpinternal.ErrSessionNotFound) {
				logger.Error(releaseErr, "failed to release MCP lease", "session_id", sessionID)
			}
		}
	}()
}

// applySelectionParameterOverrides merges explicitly supplied values into the
// selected workflow's discovered parameters. KA-owned target values are
// reinjected afterward so callers cannot replace the authoritative target.
func applySelectionParameterOverrides(result *katypes.InvestigationResult, parameters map[string]interface{}) {
	if len(parameters) == 0 {
		return
	}
	if result.Parameters == nil {
		result.Parameters = make(map[string]interface{}, len(parameters))
	}
	for name, value := range parameters {
		result.Parameters[name] = value
	}
	investigator.InjectTargetResourceParameters(result)
}

// isWorkflowInDiscoveryResult checks if the given workflow_id is in the
// discovery result (recommended or alternatives).
func isWorkflowInDiscoveryResult(workflowID string, dr *mcpinternal.WorkflowDiscoveryResult) bool {
	if dr.Recommended != nil && dr.Recommended.WorkflowID == workflowID {
		return true
	}
	for _, alt := range dr.Alternatives {
		if alt.WorkflowID == workflowID {
			return true
		}
	}
	return false
}

// buildFinalResult constructs the final InvestigationResult by merging the RCA
// with the selected workflow details from the catalog and per-workflow parameters
// from the discovery result (#1169).
func buildFinalResult(rca *katypes.InvestigationResult, workflow *CatalogWorkflow, discovery *mcpinternal.WorkflowDiscoveryResult) *katypes.InvestigationResult {
	result := *rca
	result.RCAConfidence = cloneSelectionValue(rca.RCAConfidence)

	applyDiscoveryFullResult(&result, discovery)
	applySelectedWorkflow(&result, workflow)
	applyDiscoverySelection(&result, workflow, discovery)

	if discovery != nil && workflow != nil {
		if params, found := lookupDiscoveredParameters(workflow.WorkflowID, discovery); found {
			result.Parameters = cloneParameterMap(params)
		}
	}

	// KA-MED-2: Propagate alternative workflows from discovery so AA and the
	// operator have visibility into what other options were available.
	result.AlternativeWorkflows = discoveryAlternativeWorkflows(discovery)

	// Re-inject KA-managed target resource parameters after the discovery
	// merge, which may have replaced the RCA parameter map entirely.
	investigator.InjectTargetResourceParameters(&result)

	// #2746 (review r5 finding 1, BR-WORKFLOW-004): select_workflow IS the
	// confirmation act — the strict gate validated membership at selection
	// time. The stored RCA the selection was merged from can carry a
	// non-completed discovery status (a #2746 stored-RCA short-circuit typed
	// not_started), and downstream boundaries (AgentSession mapping's
	// demoteFailedSelection, extractDiscoveryResult's presentation gate)
	// demote any retained selection without completed_selected — which would
	// wrongly demote THIS user-confirmed, catalog- and parameter-validated
	// selection to a rejected proposal. Type it the same way the autonomous
	// path does (markWorkflowDiscoverySelected semantics).
	if result.WorkflowID != "" {
		result.WorkflowDiscoveryStatus = sharedtypes.WorkflowDiscoveryStatusCompletedSelected
		result.TerminalOutcome = sharedtypes.TerminalOutcomeWorkflowSelected
	}

	return &result
}

// applyDiscoveryFullResult overlays the Phase 3 (FullResult) fields onto
// result. Phase 3 is authoritative for post-RCA fields populated during
// workflow discovery: RemediationTarget (K8s-verified vs LLM-parsed),
// labels, warnings, outcome, and actionability. Overrides Phase 2
// values only when Phase 3 provides non-zero/non-nil replacements.
func applyDiscoveryFullResult(result *katypes.InvestigationResult, discovery *mcpinternal.WorkflowDiscoveryResult) {
	if discovery == nil || discovery.FullResult == nil {
		return
	}
	fr := discovery.FullResult
	if result.RCAConfidence == nil {
		result.RCAConfidence = cloneSelectionValue(fr.RCAConfidence)
	}
	if fr.RemediationTarget.Kind != "" {
		result.RemediationTarget = fr.RemediationTarget
	}
	if len(fr.DetectedLabels) > 0 {
		result.DetectedLabels = fr.DetectedLabels
	}
	if len(fr.Warnings) > 0 {
		result.Warnings = fr.Warnings
	}
	if fr.IsActionable != nil {
		result.IsActionable = fr.IsActionable
	}
	if fr.InvestigationOutcome != "" {
		result.InvestigationOutcome = fr.InvestigationOutcome
	}
}

// applyDiscoverySelection binds score/reasoning to the actual user-selected ID,
// never to RCA confidence or another candidate's recommendation. DD-KA-2496:
// a same-ID FullResult preserves unknown versus explicit zero and is copied so
// completing the session cannot mutate its frozen discovery context.
func applyDiscoverySelection(result *katypes.InvestigationResult, workflow *CatalogWorkflow, discovery *mcpinternal.WorkflowDiscoveryResult) {
	if discovery == nil || workflow == nil {
		return
	}
	result.Confidence = 0
	result.WorkflowSelectionConfidence = nil
	result.RepeatJustification = nil
	result.RepeatJustificationRequired = nil
	result.PriorWorkflowMatch = nil
	result.RepeatValidationOutcome = ""
	result.PriorRemediationUIDs = nil
	result.ProposedWorkflowID = ""
	if full := discovery.FullResult; full != nil {
		result.HandoffDigest = full.HandoffDigest
		if full.WorkflowID == workflow.WorkflowID {
			result.Confidence = full.Confidence
			result.WorkflowSelectionConfidence = cloneSelectionValue(full.WorkflowSelectionConfidence)
			result.RepeatJustification = full.RepeatJustification.DeepCopy()
			result.RepeatJustificationRequired = cloneSelectionValue(full.RepeatJustificationRequired)
			result.PriorWorkflowMatch = cloneSelectionValue(full.PriorWorkflowMatch)
			result.RepeatValidationOutcome = full.RepeatValidationOutcome
			result.PriorRemediationUIDs = append([]string(nil), full.PriorRemediationUIDs...)
			return
		}
	}
	if recommended := discovery.Recommended; recommended != nil && recommended.WorkflowID == workflow.WorkflowID {
		result.Confidence = recommended.Confidence
		result.WorkflowSelectionConfidence = cloneSelectionValue(&recommended.Confidence)
		return
	}
	for _, alternative := range discovery.Alternatives {
		if alternative.WorkflowID == workflow.WorkflowID {
			result.Confidence = alternative.Confidence
			result.WorkflowSelectionConfidence = cloneSelectionValue(&alternative.Confidence)
			return
		}
	}
}

func cloneSelectionValue[T bool | float64](value *T) *T {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// applySelectedWorkflow copies the catalog-resolved workflow identity/version
// fields onto result.
func applySelectedWorkflow(result *katypes.InvestigationResult, workflow *CatalogWorkflow) {
	if workflow == nil {
		return
	}
	result.WorkflowID = workflow.WorkflowID
	result.ExecutionEngine = workflow.ExecutionEngine
	result.ExecutionBundle = workflow.ExecutionBundle
	result.ExecutionBundleDigest = workflow.ExecutionBundleDigest
	result.ServiceAccountName = workflow.ServiceAccountName
	result.ExecutionClusterID = workflow.ExecutionClusterID
	result.EngineConfig = workflow.EngineConfig
	result.Dependencies = workflow.Dependencies
	result.Resources = workflow.Resources
	result.DeclaredParameterNames = workflow.DeclaredParameterNames
	if workflow.ParameterSchema != nil {
		result.ParameterSchema = append([]models.WorkflowParameter{}, workflow.ParameterSchema...)
	} else {
		result.ParameterSchema = nil
	}
	result.WorkflowVersion = workflow.Version
	result.WorkflowRationale = "User-selected via interactive mode"
	// Issue #1661 Change 12: catalog-authoritative, mirroring the
	// autonomous path's enrichFromCatalog -- CatalogWorkflow already
	// carries both from the DS catalog lookup one call up.
	result.ActionType = workflow.ActionType
	result.WorkflowName = workflow.WorkflowName
}

// discoveryAlternativeWorkflows converts the discovery result's alternative
// workflows into the katypes wire format, returning nil when there are none
// (preserving the original nil-vs-empty-slice semantics for callers that
// serialize this field).
func discoveryAlternativeWorkflows(discovery *mcpinternal.WorkflowDiscoveryResult) []katypes.AlternativeWorkflow {
	if discovery == nil || len(discovery.Alternatives) == 0 {
		return nil
	}
	alts := make([]katypes.AlternativeWorkflow, 0, len(discovery.Alternatives))
	for _, alt := range discovery.Alternatives {
		alts = append(alts, katypes.AlternativeWorkflow{
			WorkflowID:      alt.WorkflowID,
			ExecutionBundle: alt.ExecutionBundle,
			Confidence:      alt.Confidence,
			Rationale:       alt.Rationale,
			Parameters:      cloneParameterMap(alt.Parameters),
		})
	}
	return alts
}

// lookupDiscoveredParameters finds the parameter map for a given workflow_id
// in the discovery result (recommended or alternatives).
func lookupDiscoveredParameters(workflowID string, dr *mcpinternal.WorkflowDiscoveryResult) (map[string]interface{}, bool) {
	if dr.Recommended != nil && dr.Recommended.WorkflowID == workflowID {
		return dr.Recommended.Parameters, true
	}
	for _, alt := range dr.Alternatives {
		if alt.WorkflowID == workflowID {
			return alt.Parameters, true
		}
	}
	return nil, false
}

// cloneParameterMap creates a shallow clone of a parameter map to prevent
// aliasing between the result and the stored discovery/RCA maps (Go mistake #78).
func cloneParameterMap(src map[string]interface{}) map[string]interface{} {
	if src == nil {
		return nil
	}
	dst := make(map[string]interface{}, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// validateSelectedParameters prevents selection input from adding undeclared
// parameters to the selected workflow's execution request.
func validateSelectedParameters(parameters map[string]interface{}, workflow *CatalogWorkflow) error {
	typed, _, err := sharedtypes.TypedParameterMapFromValues(parameters)
	if err != nil {
		return ErrCodeInvalidParameter.WithDetail("reason", err.Error())
	}
	if workflow == nil {
		return ErrCodeInvalidParameter.WithDetail("reason", "selected workflow is missing")
	}
	if workflow.ParameterSchema != nil {
		if err := remediationapprovalrequest.ValidateTypedParameterSet(workflow.ParameterSchema, typed); err != nil {
			return ErrCodeInvalidParameter.WithDetail("reason", err.Error())
		}
		return nil
	}

	names := make([]string, 0, len(parameters))
	for name := range parameters {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !workflow.DeclaredParameterNames[name] {
			return ErrCodeInvalidParameter.WithDetail("parameter", name)
		}
	}
	return nil
}

func validateSelectWorkflowInput(input SelectWorkflowInput) error {
	if input.RRID == "" {
		return ErrCodeInvalidInput.WithDetail("field", "rr_id")
	}
	if input.WorkflowID == "" {
		return ErrCodeInvalidInput.WithDetail("field", "workflow_id")
	}
	return nil
}
