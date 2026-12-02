package workflowread

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"

	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/shared/types"
)

// ErrInvalidFilter marks a malformed Console catalog request. The handler
// maps it to RFC 7807 400, distinct from every fail-closed read state.
var ErrInvalidFilter = errors.New("invalid console workflow filter")

// Service owns the Console workflow-catalog projection boundary. It never
// exposes source CRD objects directly, never synthesizes stored values, and
// resolves detail only by the exact id+version pair (#2751).
type Service struct {
	config       Config
	dependencies Dependencies
}

// NewService creates a read-only Console workflow-catalog projection service.
func NewService(cfg Config, deps Dependencies) (*Service, error) {
	if cfg.Limit <= 0 {
		cfg.Limit = DefaultLimit
	}
	if cfg.OperationTimeout <= 0 {
		cfg.OperationTimeout = DefaultOperationTimeout
	}
	return &Service{config: cfg, dependencies: deps}, nil
}

// ListWorkflows returns one authorized, sanitized catalog page. The catalog
// is hub-global: there is no cluster dimension, and the only authorization
// boundary is the named capability SAR (plus interactive-identity and
// service-account rejection shared with the other Console reads).
func (s *Service) ListWorkflows(ctx context.Context, user *auth.UserIdentity, filters Filters) (page WorkflowListPage, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !auditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleWorkflowListRead, state, filterFingerprint(filters), "")
		}
	}()

	if err := validateFilters(filters); err != nil {
		return stateOnlyList(inventory.StateUnavailable), err
	}
	if err := s.authorize(ctx, user, workflowListCapability); err != nil {
		state = StateOf(err)
		return stateOnlyList(state), err
	}

	operationCtx, cancel := context.WithTimeout(ctx, s.config.OperationTimeout)
	defer cancel()

	workflows, actionTypes, err := s.readCatalog(operationCtx)
	if err != nil {
		state = StateOf(err)
		return stateOnlyList(state), err
	}

	items, skipped := projectWorkflows(workflows, actionTypeDescriptions(actionTypes))
	items = applyWorkflowFilters(items, filters)
	sortWorkflows(items)

	page = WorkflowListPage{
		State:        inventory.StateSuccess,
		ObservedAt:   time.Now().UTC(),
		Completeness: inventory.CompletenessComplete,
	}
	if skipped > 0 {
		// A source record without a resolvable identity (no status.workflowId
		// or spec.version) cannot be projected or resolved by the console.
		// Reporting partial keeps the page honest instead of silently
		// shrinking the catalog.
		page.Completeness = inventory.CompletenessPartial
	}
	if err := s.applyPaging(&page, items, filters); err != nil {
		state = StateOf(err)
		return stateOnlyList(state), err
	}
	if len(page.Items) == 0 && firstPage(filters.Cursor) && skipped == 0 {
		page.State = inventory.StateEmpty
	}
	state = page.State
	return page, nil
}

// applyPaging slices the ordered catalog into the requested page. Items is
// always a non-nil array on the wire: the console's fail-closed adapter
// classifies an absent items key as a contract mismatch, not an empty page.
// An offset at or past the end of the (re-listed, re-filtered) catalog is
// paging drift — e.g. deletions between pages — and returns an empty success
// page, not an error: it is neither an outage nor a malformed request
// (CodeRabbit #2752 round 3).
func (s *Service) applyPaging(page *WorkflowListPage, items []WorkflowSummary, filters Filters) error {
	offset, err := decodeCursor(filters.Cursor)
	if err != nil {
		return stateError(inventory.StateUnavailable, err)
	}
	limit := filters.Limit
	if limit <= 0 {
		limit = s.config.Limit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	if offset >= end {
		// At or past the end of the current catalog: an empty success page,
		// never a slice error (paging drift, see the method comment).
		page.Items = []WorkflowSummary{}
		return nil
	}
	page.Items = items[offset:end]
	if page.Items == nil {
		page.Items = []WorkflowSummary{}
	}
	if end < len(items) {
		page.NextCursor = encodeCursor(end)
	}
	return nil
}

func firstPage(cursor string) bool {
	return cursor == ""
}

// GetWorkflow returns one exact stored workflow version. Absent or unknown
// version, or an id+version mismatch, is not_found: the read never falls
// back to a latest or first record (#2751 fail-closed detail semantics).
func (s *Service) GetWorkflow(ctx context.Context, user *auth.UserIdentity, id, version string) (page WorkflowDetailPage, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !auditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleWorkflowGetRead, state, "", resourceFingerprint(id, version))
		}
	}()

	// Authorization runs before any id or version classification so a denied
	// caller can never use the not_found path as an existence oracle.
	if err := s.authorize(ctx, user, workflowGetCapability); err != nil {
		state = StateOf(err)
		return stateOnlyDetail(state), err
	}
	// The deferred audit must record the same not_found outcome the caller
	// receives for an invalid exact pair, not the fail-safe unavailable
	// default (CodeRabbit #2752).
	if !validWorkflowID(id) {
		state = inventory.StateNotFound
		return stateOnlyDetail(inventory.StateNotFound), stateError(inventory.StateNotFound, errors.New("workflow id is invalid"))
	}
	if !validVersion(version) {
		// An absent or malformed version is a missing exact pair, not a
		// request to broaden: fail closed as not_found.
		state = inventory.StateNotFound
		return stateOnlyDetail(inventory.StateNotFound), stateError(inventory.StateNotFound, errors.New("workflow version is absent or invalid"))
	}

	operationCtx, cancel := context.WithTimeout(ctx, s.config.OperationTimeout)
	defer cancel()

	workflows, actionTypes, err := s.readCatalog(operationCtx)
	if err != nil {
		state = StateOf(err)
		return stateOnlyDetail(state), err
	}

	for i := range workflows {
		workflow := &workflows[i]
		if workflow.Status.WorkflowID != id || workflow.Spec.Version != version {
			continue
		}
		detail := projectWorkflow(workflow, actionTypeDescriptions(actionTypes))
		if detail == nil {
			break
		}
		state = inventory.StateSuccess
		return WorkflowDetailPage{State: inventory.StateSuccess, ObservedAt: time.Now().UTC(), Workflow: detail}, nil
	}
	state = inventory.StateNotFound
	return stateOnlyDetail(state), stateError(state, inventory.ErrNotFound)
}

func (s *Service) authorize(ctx context.Context, user *auth.UserIdentity, capability string) error {
	if user == nil || user.Username == "" {
		return stateError(inventory.StateForbidden, errors.New("authentication required"))
	}
	if user.IsServiceAccount {
		return stateError(inventory.StateForbidden, errors.New("service account is not permitted on Console reads"))
	}
	if s.dependencies.Authorizer == nil {
		return stateError(inventory.StateUnavailable, errors.New("console authorizer unavailable"))
	}
	allowed, err := s.dependencies.Authorizer.Check(ctx, user.Username, user.Groups, capability)
	if err != nil {
		return stateError(inventory.StateUnavailable, err)
	}
	if !allowed {
		return stateError(inventory.StateForbidden, errors.New("console capability denied"))
	}
	return nil
}

func (s *Service) readCatalog(ctx context.Context) ([]rwv1alpha1.RemediationWorkflow, []atv1alpha1.ActionType, error) {
	if s.dependencies.Source == nil {
		return nil, nil, stateError(inventory.StateUnavailable, errors.New("workflow catalog source unavailable"))
	}
	workflows, err := s.dependencies.Source.ListWorkflows(ctx)
	if err != nil {
		return nil, nil, stateError(inventory.StateUnavailable, fmt.Errorf("list workflows: %w", err))
	}
	actionTypes, err := s.dependencies.Source.ListActionTypes(ctx)
	if err != nil {
		// The ActionType dimension carries only optional descriptions, so a
		// failed read must not fail the whole catalog closed: descriptions
		// are omitted and the page stays complete. The degradation is logged
		// (never silent) because it is also the observable symptom of the AF
		// service account lacking the actiontypes RBAC grant.
		logger := s.dependencies.Logger
		if logger.GetSink() == nil {
			logger = logr.Discard()
		}
		logger.Error(err, "ActionType dimension unavailable for Console workflow catalog; action-type descriptions will be omitted")
		actionTypes = nil
	}
	return workflows, actionTypes, nil
}

func validateFilters(filters Filters) error {
	if filters.Status != "" && !validCatalogStatus(filters.Status) {
		return fmt.Errorf("%w: status must be a canonical catalog status", ErrInvalidFilter)
	}
	if filters.ActionType != "" && !validActionTypeName(filters.ActionType) {
		return fmt.Errorf("%w: actionType must be a PascalCase action type name", ErrInvalidFilter)
	}
	if filters.Limit < 0 || filters.Limit > MaxLimit {
		// Limit 0 means "absent, use the default" for in-process callers
		// using a zero-value Filters struct; the HTTP surface additionally
		// rejects an explicitly requested limit below 1 (published contract:
		// minimum 1), so explicit zeros cannot reach the service from HTTP.
		return fmt.Errorf("%w: limit must be between 0 and %d", ErrInvalidFilter, MaxLimit)
	}
	if _, err := decodeCursor(filters.Cursor); err != nil {
		return fmt.Errorf("%w: cursor is invalid", ErrInvalidFilter)
	}
	return nil
}

func validCatalogStatus(status string) bool {
	switch types.CatalogStatus(status) {
	case types.CatalogStatusActive, types.CatalogStatusInvalid, types.CatalogStatusPending,
		types.CatalogStatusDeprecated, types.CatalogStatusArchived, types.CatalogStatusDisabled,
		types.CatalogStatusSuperseded:
		return true
	}
	return false
}

func validActionTypeName(name string) bool {
	if name == "" || len(name) > 255 {
		return false
	}
	for i, r := range name {
		if i == 0 {
			if r < 'A' || r > 'Z' {
				return false
			}
			continue
		}
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func validWorkflowID(id string) bool {
	if len(id) < 1 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') && r != '-' {
			return false
		}
	}
	return true
}

// semverCorePattern mirrors the RemediationWorkflow CRD's spec.version
// pattern (semver-core with optional pre-release and build suffixes, semver.org
// §9-10). The detail read must accept every version the CRD can store, or a
// legally stored pre-release version would be unreachable (#2751 review).
const semverCorePattern = `^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`

var semverCore = regexp.MustCompile(semverCorePattern)

func validVersion(version string) bool {
	return version != "" && len(version) <= 50 && semverCore.MatchString(version)
}

// projectWorkflows maps stored CRD records onto the sanitized projection.
// Records without a resolvable identity (status.workflowId or spec.version
// absent) are skipped and counted so the page can report partial
// completeness instead of silently shrinking the catalog.
func projectWorkflows(workflows []rwv1alpha1.RemediationWorkflow, descriptions map[string]string) ([]WorkflowSummary, int) {
	items := make([]WorkflowSummary, 0, len(workflows))
	skipped := 0
	for i := range workflows {
		workflow := &workflows[i]
		if workflow.Status.WorkflowID == "" || workflow.Spec.Version == "" {
			skipped++
			continue
		}
		if summary := projectWorkflow(workflow, descriptions); summary != nil {
			items = append(items, summary.WorkflowSummary)
		} else {
			skipped++
		}
	}
	return items, skipped
}

func projectWorkflow(workflow *rwv1alpha1.RemediationWorkflow, descriptions map[string]string) *WorkflowDetail {
	if workflow.Status.WorkflowID == "" || workflow.Spec.Version == "" {
		return nil
	}
	summary := WorkflowSummary{
		ID:            workflow.Status.WorkflowID,
		Version:       workflow.Spec.Version,
		Name:          workflow.Name,
		Description:   workflow.Spec.Description.What,
		Applicability: workflow.Spec.Description.WhenToUse,
		ActionType: ActionTypeRef{
			Name:        workflow.Spec.ActionType,
			Description: descriptions[workflow.Spec.ActionType],
		},
		Status: string(workflow.Status.CatalogStatus),
	}
	if !workflow.CreationTimestamp.IsZero() {
		createdAt := workflow.CreationTimestamp.UTC()
		summary.CreatedAt = &createdAt
	}
	if workflow.Status.RegisteredAt != nil && !workflow.Status.RegisteredAt.IsZero() {
		registeredAt := workflow.Status.RegisteredAt.UTC()
		summary.RegisteredAt = &registeredAt
	}
	return &WorkflowDetail{
		WorkflowSummary: summary,
		WhenNotToUse:    workflow.Spec.Description.WhenNotToUse,
		Preconditions:   workflow.Spec.Description.Preconditions,
	}
}

func actionTypeDescriptions(actionTypes []atv1alpha1.ActionType) map[string]string {
	if len(actionTypes) == 0 {
		return nil
	}
	descriptions := make(map[string]string, len(actionTypes))
	for i := range actionTypes {
		actionType := &actionTypes[i]
		if actionType.Spec.Name == "" || actionType.Spec.Description.What == "" {
			continue
		}
		descriptions[actionType.Spec.Name] = actionType.Spec.Description.What
	}
	return descriptions
}

func applyWorkflowFilters(items []WorkflowSummary, filters Filters) []WorkflowSummary {
	if filters.Status == "" && filters.ActionType == "" {
		return items
	}
	kept := items[:0]
	for _, item := range items {
		if filters.Status != "" && item.Status != filters.Status {
			continue
		}
		if filters.ActionType != "" && item.ActionType.Name != filters.ActionType {
			continue
		}
		kept = append(kept, item)
	}
	return kept
}

func sortWorkflows(items []WorkflowSummary) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].ID != items[j].ID {
			return items[i].ID < items[j].ID
		}
		return items[i].Version < items[j].Version
	})
}

func encodeCursor(offset int) string {
	return "v1:" + strconv.Itoa(offset)
}

func decodeCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	if !strings.HasPrefix(cursor, "v1:") {
		return 0, errors.New("cursor prefix is invalid")
	}
	offset, err := strconv.Atoi(strings.TrimPrefix(cursor, "v1:"))
	if err != nil || offset < 0 {
		return 0, errors.New("cursor offset is invalid")
	}
	return offset, nil
}

func stateOnlyList(state inventory.State) WorkflowListPage {
	return WorkflowListPage{State: state}
}

func stateOnlyDetail(state inventory.State) WorkflowDetailPage {
	return WorkflowDetailPage{State: state}
}

func filterFingerprint(filters Filters) string {
	return fingerprint(strings.Join([]string{filters.Status, filters.ActionType, strconv.Itoa(filters.Limit), filters.Cursor}, "\x00"))
}

func resourceFingerprint(id, version string) string {
	return fingerprint(id + "\x00" + version)
}

func fingerprint(value string) string {
	digest := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func (s *Service) emitRead(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, state inventory.State, filterHash, resourceHash string) {
	if s.dependencies.Auditor == nil {
		return
	}
	detail := map[string]string{
		"result_state": string(state),
		"operation":    "read",
		"cluster_id":   "local",
	}
	if filterHash != "" {
		detail["filter_fingerprint"] = filterHash
	}
	if resourceHash != "" {
		detail["resource_fingerprint"] = resourceHash
	}
	requestID := requestIDFromContext(ctx)
	event := &audit.Event{Type: eventType, RequestID: requestID, CorrelationID: requestID, ClusterID: "local", Detail: detail}
	if user != nil {
		event.UserID = user.Username
	}
	s.dependencies.Auditor.Emit(ctx, event)
}

// EmitReadAudit records the final outcome of an HTTP-served Console read,
// mirroring policyread's handler-audit boundary so malformed requests and
// serialization failures are audited with their true wire state.
func (s *Service) EmitReadAudit(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, filters Filters, id, version string, state inventory.State) {
	filterHash := ""
	resourceHash := ""
	if id != "" || version != "" {
		resourceHash = resourceFingerprint(id, version)
	} else {
		filterHash = filterFingerprint(filters)
	}
	s.emitRead(ctx, user, eventType, state, filterHash, resourceHash)
}

func requestIDFromContext(ctx context.Context) string {
	if value, ok := ctx.Value(requestIDContextKey{}).(string); ok {
		return value
	}
	return ""
}

// WithRequestID carries the authenticated HTTP request ID into projection
// audit events without coupling this package to the HTTP request type.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	if requestID == "" {
		return ctx
	}
	return context.WithValue(ctx, requestIDContextKey{}, requestID)
}

type requestIDContextKey struct{}

type auditBoundaryContextKey struct{}

// WithAuditBoundary marks a request as handler-audited. Service methods skip
// their deferred emission so each read produces exactly one typed event.
func WithAuditBoundary(ctx context.Context) context.Context {
	return context.WithValue(ctx, auditBoundaryContextKey{}, true)
}

func auditBoundaryRequested(ctx context.Context) bool {
	requested, _ := ctx.Value(auditBoundaryContextKey{}).(bool)
	return requested
}
