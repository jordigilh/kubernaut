package policyread

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	policyScopeCapability         = "kubernaut_read_policy_scope"
	managedResourceListCapability = "kubernaut_list_managed_resources"
	managedResourceGetCapability  = "kubernaut_get_managed_resource"
)

// Service owns the Console projection boundary. It never exposes source
// objects directly and never selects a different cluster when the requested
// source is unavailable.
type Service struct {
	config       Config
	dependencies Dependencies
	historyLimit int
}

// NewService creates a read-only Console projection service. Current policy
// metadata is resolved from the operator-generated runtime ConfigMaps by the
// configured CurrentPolicySource.
func NewService(cfg Config, deps Dependencies) (*Service, error) {
	service := &Service{
		config:       cfg,
		dependencies: deps,
		historyLimit: cfg.HistoryLimit,
	}
	if service.dependencies.ReadGuard == nil {
		service.dependencies.ReadGuard = NewReadGuard(DefaultInventoryMaxConcurrentReads)
	}
	if service.dependencies.PolicyContextReadGuard == nil {
		service.dependencies.PolicyContextReadGuard = NewReadGuard(DefaultInventoryMaxConcurrentReads)
	}
	if service.config.BasePath == "" {
		service.config.BasePath = "/api/v1/console"
	}
	if service.historyLimit <= 0 {
		service.historyLimit = DefaultHistoryLimit
	}
	return service, nil
}

// ListInventory returns a bounded canonical inventory page after capability
// authorization and, for local reads, local target-scope authorization; for
// non-local reads, the namespace-list SAR authorizes the remote projection
// before dispatch (TP-2661 phase c).
func (s *Service) ListInventory(ctx context.Context, user *auth.UserIdentity, filters inventory.Filters) (page inventory.Page, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !auditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleManagedResourceListRead, filters.ClusterID, state, filterFingerprint(filters), "")
		}
	}()

	normalized, err := filters.Normalize()
	if err != nil {
		return inventory.StateOnly(inventory.StateUnavailable), err
	}
	if err = s.authorize(ctx, user, managedResourceListCapability, normalized, false); err != nil {
		state = StateOf(err)
		return inventory.StateOnly(state), err
	}

	page, err = s.readInventoryPage(ctx, normalized)
	if err != nil {
		state = StateOf(err)
		return inventory.StateOnly(state), err
	}
	state = page.State
	return page, nil
}

// GetInventory returns one managed canonical resource. A local target denial
// is intentionally mapped to not_found to prevent existence probing; a denied
// non-local namespace-list SAR surfaces as forbidden before the reader
// (TP-2661 phase c).
func (s *Service) GetInventory(ctx context.Context, user *auth.UserIdentity, filters inventory.Filters, resourceID string) (resource inventory.Resource, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !auditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleManagedResourceGetRead, filters.ClusterID, state, "", resourceFingerprint(resourceID))
		}
	}()

	if err = inventory.ValidateResourceID(resourceID); err != nil {
		return inventory.Resource{}, err
	}
	filters.ResourceID = resourceID
	normalized, err := filters.Normalize()
	if err != nil {
		return inventory.Resource{}, err
	}
	if err = s.authorize(ctx, user, managedResourceGetCapability, normalized, true); err != nil {
		state = StateOf(err)
		return inventory.Resource{}, err
	}

	reader, err := s.readerFor(normalized.ClusterID)
	if err != nil {
		state = inventory.StateUnavailable
		return inventory.Resource{}, err
	}
	resource, err = reader.Get(ctx, normalized.ClusterID, resourceID)
	if err != nil {
		state = stateForInventoryError(err, inventory.StateUnavailable)
		return inventory.Resource{}, stateError(state, err)
	}
	if validateErr := validateResource(resource, normalized.ClusterID, resourceID); validateErr != nil {
		state = stateForInventoryError(validateErr, inventory.StateUnavailable)
		return inventory.Resource{}, stateError(state, validateErr)
	}
	if !resource.Scope.Included {
		state = inventory.StateNotFound
		return inventory.Resource{}, stateError(state, inventory.ErrNotFound)
	}

	if authorizeErr := s.authorizeInventoryTarget(ctx, user, resource, normalized.ClusterID); authorizeErr != nil {
		state = StateOf(authorizeErr)
		return inventory.Resource{}, authorizeErr
	}

	state = inventory.StateSuccess
	return resource, nil
}

// ListPolicyScope returns current policy metadata and bounded historical
// evaluations joined to each resource in a complete inventory page.
func (s *Service) ListPolicyScope(ctx context.Context, user *auth.UserIdentity, filters inventory.Filters) (result PolicyScopePage, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !auditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsolePolicyScopeRead, filters.ClusterID, state, filterFingerprint(filters), "")
		}
	}()

	normalized, err := filters.Normalize()
	if err != nil {
		return stateOnlyPolicyPage(inventory.StateUnavailable), err
	}
	if err = s.authorize(ctx, user, policyScopeCapability, normalized, false); err != nil {
		state = StateOf(err)
		return stateOnlyPolicyPage(state), err
	}
	if normalized.ClusterID != "" {
		err = stateError(inventory.StateUnavailable, errors.New("remote policy-scope list unavailable"))
		state = StateOf(err)
		return stateOnlyPolicyPage(state), err
	}

	operationCtx, cancel := context.WithTimeout(ctx, DefaultInventoryOperationTimeout)
	defer cancel()
	guardCtx, release, err := s.dependencies.ReadGuard.Acquire(operationCtx)
	if err != nil {
		state = inventory.StateUnavailable
		return stateOnlyPolicyPage(state), stateError(state, err)
	}
	defer release()
	guardCtx = context.WithValue(guardCtx, workingSetContextKey{}, &retainedWorkingSet{limit: DefaultInventoryWorkingSetBytes})

	page, err := s.readInventoryPage(guardCtx, normalized)
	if err != nil {
		state = StateOf(err)
		return stateOnlyPolicyPage(state), err
	}
	state = page.State
	result = PolicyScopePage{
		APIVersion:   PolicyScopeAPIVersion,
		Kind:         PolicyScopeKind,
		State:        page.State,
		ObservedAt:   page.ObservedAt,
		Freshness:    page.Freshness,
		Completeness: page.Completeness,
		NextCursor:   page.NextCursor,
	}

	policies, err := s.readCurrentPolicies(guardCtx)
	if err != nil {
		state = inventory.StateUnavailable
		return stateOnlyPolicyPage(state), stateError(state, err)
	}
	if page.State == inventory.StateEmpty {
		return result, nil
	}
	history, err := s.readHistory(guardCtx, page.Items)
	if err != nil {
		state = inventory.StateUnavailable
		return stateOnlyPolicyPage(state), stateError(state, err)
	}

	result.Items = make([]PolicyScopeItem, 0, len(page.Items))
	for _, resource := range page.Items {
		result.Items = append(result.Items, PolicyScopeItem{
			ID:                    resource.ID,
			Resource:              resource,
			CurrentPolicies:       clonePolicies(policies),
			HistoricalEvaluations: historyForResource(history, resource, s.historyLimit),
			InventoryLink:         s.inventoryLink(resource),
		})
	}
	return result, nil
}

func (s *Service) readInventoryPage(ctx context.Context, filters inventory.Filters) (inventory.Page, error) {
	reader, err := s.readerFor(filters.ClusterID)
	if err != nil {
		return inventory.StateOnly(inventory.StateUnavailable), err
	}
	page, err := reader.List(ctx, filters)
	if err != nil {
		state := stateForInventoryError(err, inventory.StateUnavailable)
		return inventory.StateOnly(state), stateError(state, err)
	}
	if filters.ClusterID == "" && (page.State == inventory.StatePartial ||
		(page.State == inventory.StateSuccess && page.Completeness != inventory.CompletenessComplete)) {
		incompleteErr := fmt.Errorf("%w: local inventory page is incomplete", inventory.ErrUnavailable)
		return inventory.StateOnly(inventory.StatePartial), stateError(inventory.StatePartial, incompleteErr)
	}
	if validateErr := page.Validate(); validateErr != nil {
		return inventory.StateOnly(inventory.StateUnavailable), stateError(inventory.StateUnavailable, validateErr)
	}
	if page.State != inventory.StateSuccess && page.State != inventory.StateEmpty {
		return inventory.StateOnly(page.State), stateError(page.State, errors.New(string(page.State)))
	}
	for _, resource := range page.Items {
		validateErr := validateResource(resource, filters.ClusterID, resource.ID)
		if validateErr != nil || !resource.Scope.Included {
			if validateErr == nil {
				validateErr = inventory.ErrUnavailable
			}
			return inventory.StateOnly(inventory.StateUnavailable), stateError(inventory.StateUnavailable, validateErr)
		}
	}
	return page, nil
}

func (s *Service) readerFor(clusterID string) (InventoryReader, error) {
	if clusterID == "" {
		if s.dependencies.LocalInventory == nil {
			return nil, errors.New("local inventory unavailable")
		}
		return s.dependencies.LocalInventory, nil
	}
	if s.dependencies.RemoteInventory == nil {
		return nil, errors.New("remote inventory unavailable")
	}
	return s.dependencies.RemoteInventory, nil
}

// authorizeCapability enforces the shared Console identity rules and the named
// capability SAR. It never touches a reader.
func (s *Service) authorizeCapability(ctx context.Context, user *auth.UserIdentity, capability string) error {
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

func (s *Service) authorize(ctx context.Context, user *auth.UserIdentity, capability string, filters inventory.Filters, exact bool) error {
	if err := s.authorizeCapability(ctx, user, capability); err != nil {
		return err
	}

	if filters.ClusterID == "" {
		if exact {
			// Exact target authorization is performed after the opaque ID is
			// resolved, because the ID intentionally cannot be decoded locally.
			return nil
		}
		targets := listTargets(filters)
		if len(targets) == 0 {
			return stateError(inventory.StateForbidden, errors.New("console target list denied"))
		}
		for _, target := range targets {
			allowed, checkErr := s.dependencies.Authorizer.CheckTarget(ctx, user.Username, user.Groups, target)
			if checkErr != nil {
				return stateError(inventory.StateUnavailable, checkErr)
			}
			if !allowed {
				return stateError(inventory.StateForbidden, errors.New("console target list denied"))
			}
		}
		return nil
	}
	// Non-local reads carry no local target surface, so the hub namespace list
	// is the authorization boundary (TP-2661 phase c). The SAR runs against
	// the hub cluster and carries no remote cluster identity. A caller who
	// may not list hub namespaces may not project any remote inventory.
	// This arm is shared by list, exact-get and policy-scope reads because
	// authorize() is their common gate — a denial must surface before any
	// reader is consulted.
	return s.authorizeRemoteNamespaceList(ctx, user)
}

// authorizeRemoteNamespaceList enforces the non-local namespace-list SAR
// (list/core/v1/namespaces), evaluated against the hub cluster — the SAR
// carries no remote cluster identity, so this is not a per-cluster
// authorization guarantee. A denial surfaces as forbidden; an authorizer
// failure surfaces as unavailable. It never touches a reader.
func (s *Service) authorizeRemoteNamespaceList(ctx context.Context, user *auth.UserIdentity) error {
	allowed, err := s.dependencies.Authorizer.CheckTarget(ctx, user.Username, user.Groups, auth.TargetAccess{
		Verb:     "list",
		Version:  "v1",
		Resource: "namespaces",
	})
	if err != nil {
		return stateError(inventory.StateUnavailable, err)
	}
	if !allowed {
		return stateError(inventory.StateForbidden, errors.New("console remote namespace list denied"))
	}
	return nil
}

func (s *Service) authorizeTarget(ctx context.Context, user *auth.UserIdentity, resource inventory.Resource, exact bool) error {
	if !exact || s.dependencies.Authorizer == nil {
		return stateError(inventory.StateUnavailable, errors.New("console target authorizer unavailable"))
	}
	resourceName, ok := resourceNameFor(resource.Group, resource.Version, resource.Kind)
	if !ok {
		return stateError(inventory.StateUnavailable, fmt.Errorf("local resource kind %q is not allowlisted for %s/%s", resource.Kind, resource.Group, resource.Version))
	}
	allowed, err := s.dependencies.Authorizer.CheckTarget(ctx, user.Username, user.Groups, auth.TargetAccess{
		Verb:      "get",
		Group:     resource.Group,
		Version:   resource.Version,
		Resource:  resourceName,
		Namespace: resource.Namespace,
		Name:      resource.Name,
	})
	if err != nil {
		return stateError(inventory.StateUnavailable, err)
	}
	if !allowed {
		return stateError(inventory.StateNotFound, errors.New("console target get denied"))
	}
	return nil
}

func (s *Service) authorizeInventoryTarget(ctx context.Context, user *auth.UserIdentity, resource inventory.Resource, clusterID string) error {
	if clusterID == "" {
		return s.authorizeTarget(ctx, user, resource, true)
	}
	if s.dependencies.ScopeChecker == nil {
		return stateError(inventory.StateUnavailable, errors.New("remote scope checker unavailable"))
	}
	result, err := s.dependencies.ScopeChecker.Check(ctx, resource.Identity())
	if err != nil {
		return stateError(inventory.StateUnavailable, err)
	}
	if err := result.Validate(); err != nil {
		return stateError(inventory.StateUnavailable, err)
	}
	if result.State == scope.ScopeVerifiedUnmanaged {
		return stateError(inventory.StateNotFound, inventory.ErrNotFound)
	}
	if result.State != scope.ScopeVerifiedManaged {
		return stateError(inventory.StateUnavailable, inventory.ErrUnavailable)
	}
	return nil
}

func listTargets(filters inventory.Filters) []auth.TargetAccess {
	if filters.Kind != "" {
		for _, kind := range DefaultLocalResourceKinds {
			if kind.Kind == filters.Kind && (filters.Group == "" || filters.Group == kind.Group) && (filters.Version == "" || filters.Version == kind.Version) {
				return []auth.TargetAccess{listTargetForKind(filters, kind)}
			}
		}
		return nil
	}

	targets := make([]auth.TargetAccess, 0, len(DefaultLocalResourceKinds))
	for _, kind := range DefaultLocalResourceKinds {
		if filters.Group != "" && filters.Group != kind.Group {
			continue
		}
		if filters.Version != "" && filters.Version != kind.Version {
			continue
		}
		targets = append(targets, listTargetForKind(filters, kind))
	}
	return targets
}

func listTargetForKind(filters inventory.Filters, kind LocalResourceKind) auth.TargetAccess {
	return auth.TargetAccess{
		Verb:      "list",
		Group:     kind.Group,
		Version:   kind.Version,
		Resource:  kind.Resource,
		Namespace: filters.Namespace,
		Name:      filters.Name,
	}
}

func resourceNameFor(group, version, kind string) (string, bool) {
	for _, allowedKind := range DefaultLocalResourceKinds {
		if allowedKind.Group == group && allowedKind.Version == version && allowedKind.Kind == kind {
			return allowedKind.Resource, true
		}
	}
	return "", false
}

func validateResource(resource inventory.Resource, clusterID, resourceID string) error {
	if resource.ID == "" || resource.ID != resourceID || resource.ClusterID != clusterID || resource.Name == "" || resource.Kind == "" || resource.Version == "" {
		return inventory.ErrUnavailable
	}
	return nil
}

func stateForInventoryError(err error, fallback inventory.State) inventory.State {
	if errors.Is(err, inventory.ErrNotFound) {
		return inventory.StateNotFound
	}
	if errors.Is(err, inventory.ErrUnavailable) {
		return inventory.StateUnavailable
	}
	if errors.Is(err, inventory.ErrInvalidFilter) {
		return inventory.StateUnavailable
	}
	return fallback
}

func stateOnlyPolicyPage(state inventory.State) PolicyScopePage {
	return PolicyScopePage{APIVersion: PolicyScopeAPIVersion, Kind: PolicyScopeKind, State: state, Completeness: inventory.CompletenessPartial}
}

func (s *Service) readCurrentPolicies(ctx context.Context) ([]PolicyMetadata, error) {
	if s.dependencies.CurrentPolicies == nil {
		return nil, errors.New("current policy metadata source unavailable")
	}
	policies, err := s.dependencies.CurrentPolicies.ReadCurrentPolicies(ctx, s.config.Namespace)
	if err != nil {
		return nil, fmt.Errorf("read current policy metadata: %w", err)
	}
	return policies, nil
}

type historicalRecord struct {
	target     scope.ResourceIdentity
	evaluation HistoricalEvaluation
	size       int64
}

type historyIndex map[string][]historicalRecord

func (s *Service) readHistory(ctx context.Context, resources []inventory.Resource) (historyIndex, error) {
	if s.dependencies.History == nil {
		return nil, errors.New("history source unavailable")
	}
	targets := make(map[string]struct{}, len(resources))
	for _, resource := range resources {
		targets[historyKey(resource.Identity())] = struct{}{}
	}
	workingSet := &retainedWorkingSet{limit: DefaultInventoryWorkingSetBytes}
	if inherited, ok := ctx.Value(workingSetContextKey{}).(*retainedWorkingSet); ok && inherited != nil {
		workingSet = inherited
	}
	index := make(historyIndex, len(targets))
	if streaming, ok := s.dependencies.History.(StreamingHistorySource); ok {
		return s.readStreamingHistory(ctx, streaming, targets, index, workingSet)
	}
	return s.readLegacyHistory(ctx, targets, index, workingSet)
}

func (s *Service) readStreamingHistory(ctx context.Context, source StreamingHistorySource, targets map[string]struct{}, index historyIndex, workingSet *retainedWorkingSet) (historyIndex, error) {
	if err := source.ForEachAIAnalysis(ctx, func(record aianalysisv1.AIAnalysis) error {
		return s.addAIHistoryRecord(record, targets, index, workingSet)
	}); err != nil {
		return nil, fmt.Errorf("list AIAnalysis history: %w", err)
	}
	return index, nil
}

func (s *Service) readLegacyHistory(ctx context.Context, targets map[string]struct{}, index historyIndex, workingSet *retainedWorkingSet) (historyIndex, error) {
	aiRecords, err := s.dependencies.History.ListAIAnalysis(ctx)
	if err != nil {
		return nil, fmt.Errorf("list AIAnalysis history: %w", err)
	}
	for _, record := range aiRecords {
		if err := s.addAIHistoryRecord(record, targets, index, workingSet); err != nil {
			return nil, err
		}
	}
	return index, nil
}

func (s *Service) addAIHistoryRecord(record aianalysisv1.AIAnalysis, targets map[string]struct{}, index historyIndex, workingSet *retainedWorkingSet) error {
	target := record.Spec.AnalysisRequest.SignalContext.TargetResource
	identity, err := identityFromAI(record, target)
	if err != nil {
		return nil //nolint:nilerr // Unidentifiable history is intentionally omitted.
	}
	evaluation := HistoricalEvaluation{Source: "AIAnalysis", ObservedAt: objectTime(record.CreationTimestamp, record.Status.CompletedAt)}
	if record.Status.Approval != nil && record.Status.Approval.ApprovalContext != nil && record.Status.Approval.ApprovalContext.PolicyEvaluation != nil {
		policy := record.Status.Approval.ApprovalContext.PolicyEvaluation
		evaluation.PolicyHash = normalizedPolicyHash(bounded(policy.PolicyHash, 128))
		evaluation.MatchedRules = boundedStrings(policy.MatchedRules, 16, 128)
		evaluation.Decision = string(policy.Decision)
	}
	return s.addHistoricalRecord(index, targets, historicalRecord{target: identity, evaluation: evaluation}, workingSet)
}

func (s *Service) addHistoricalRecord(index historyIndex, targets map[string]struct{}, record historicalRecord, workingSet *retainedWorkingSet) error {
	key := historyKey(record.target)
	if _, ok := targets[key]; !ok {
		return nil
	}
	size, err := workingSet.retainValue(record.evaluation)
	if err != nil {
		return err
	}
	record.size = size
	index[key] = append(index[key], record)
	bucket := index[key]
	sort.SliceStable(bucket, func(i, j int) bool {
		if bucket[i].evaluation.ObservedAt.Equal(bucket[j].evaluation.ObservedAt) {
			return bucket[i].evaluation.Source < bucket[j].evaluation.Source
		}
		return bucket[i].evaluation.ObservedAt.After(bucket[j].evaluation.ObservedAt)
	})
	if len(bucket) > s.historyLimit {
		workingSet.release(bucket[len(bucket)-1].size)
		bucket = bucket[:s.historyLimit]
	}
	index[key] = bucket
	return nil
}

func identityFromAI(record aianalysisv1.AIAnalysis, target aianalysisv1.TargetResource) (scope.ResourceIdentity, error) {
	group, version, err := scope.ParseAPIVersion(target.APIVersion)
	if err != nil {
		return scope.ResourceIdentity{}, err
	}
	// An empty persisted ClusterID is the CRD contract for "this record
	// targets the hub cluster" (DD-AF-022 v2): it is kept verbatim — the hub
	// is the empty identity on every surface, the history join included.
	identity := scope.ResourceIdentity{ClusterID: record.Spec.ClusterID, Group: group, Version: version, Kind: target.Kind, Namespace: target.Namespace, Name: target.Name}
	_, err = scope.GVKForIdentity(identity)
	return identity, err
}

func objectTime(created metav1.Time, completed *metav1.Time) time.Time {
	if completed != nil && !completed.IsZero() {
		return completed.Time
	}
	return created.Time
}

func historyForResource(records historyIndex, resource inventory.Resource, limit int) []HistoricalEvaluation {
	bucket := records[historyKey(resource.Identity())]
	if len(bucket) > limit {
		bucket = bucket[:limit]
	}
	result := make([]HistoricalEvaluation, 0, len(bucket))
	for _, record := range bucket {
		result = append(result, record.evaluation)
	}
	return result
}

func historyKey(identity scope.ResourceIdentity) string {
	return inventory.CanonicalResourceID(identity)
}

func (s *Service) inventoryLink(resource inventory.Resource) string {
	return strings.TrimRight(s.config.BasePath, "/") + "/inventory/managed-resources/" + url.PathEscape(resource.ID) + "?cluster_id=" + url.QueryEscape(resource.ClusterID)
}

func clonePolicies(policies []PolicyMetadata) []PolicyMetadata {
	cloned := make([]PolicyMetadata, len(policies))
	copy(cloned, policies)
	return cloned
}

func revision(value []byte) string {
	digest := sha256.Sum256(value)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func bounded(value string, maxLength int) string {
	if len(value) <= maxLength {
		return value
	}
	truncated := value[:maxLength]
	for i := 0; i < utf8.UTFMax && len(truncated) > 0 && !utf8.ValidString(truncated); i++ {
		truncated = truncated[:len(truncated)-1]
	}
	return truncated
}

func boundedStrings(values []string, maxValues, maxLength int) []string {
	if len(values) > maxValues {
		values = values[:maxValues]
	}
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, bounded(value, maxLength))
	}
	return result
}

func filterFingerprint(filters inventory.Filters) string {
	value := strings.Join([]string{filters.ClusterID, filters.Namespace, filters.Group, filters.Version, filters.Kind, filters.Name, filters.ResourceID, strconv.Itoa(filters.Limit), filters.Cursor}, "\x00")
	return fingerprint(value)
}

func resourceFingerprint(resourceID string) string {
	return fingerprint(resourceID)
}

func fingerprint(value string) string {
	digest := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func (s *Service) emitRead(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, clusterID string, state inventory.State, filterHash, resourceHash string) {
	if s.dependencies.Auditor == nil {
		return
	}
	detail := map[string]string{
		"result_state": string(state),
		"operation":    "read",
	}
	if clusterID != "" {
		detail["cluster_id"] = clusterID
	}
	if filterHash != "" {
		detail["filter_fingerprint"] = filterHash
	}
	if resourceHash != "" {
		detail["resource_fingerprint"] = resourceHash
	}
	requestID := requestIDFromContext(ctx)
	event := &audit.Event{Type: eventType, RequestID: requestID, CorrelationID: requestID, ClusterID: clusterID, Detail: detail}
	if user != nil {
		event.UserID = user.Username
	}
	s.dependencies.Auditor.Emit(ctx, event)
}

// EmitReadAudit records the final outcome of an HTTP-served Console read.
// Handler callers use this after response serialization so the audit state
// includes malformed requests and response-size failures. Direct service
// callers retain the existing deferred service audit behavior.
func (s *Service) EmitReadAudit(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, filters inventory.Filters, resourceID string, state inventory.State) {
	filterHash := ""
	resourceHash := ""
	if resourceID != "" {
		resourceHash = resourceFingerprint(resourceID)
	} else {
		filterHash = filterFingerprint(filters)
	}
	s.emitRead(ctx, user, eventType, filters.ClusterID, state, filterHash, resourceHash)
}

func requestIDFromContext(ctx context.Context) string {
	// Avoid importing the HTTP request package into the projection core. The
	// handler passes the request ID through this private context key adapter in
	// future wiring; direct service tests remain valid with an empty ID.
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

// RequestIDFromContext returns the request ID carried by WithRequestID, or
// "". Clusterread shares the same request-attribution seam (AU-3).
func RequestIDFromContext(ctx context.Context) string {
	return requestIDFromContext(ctx)
}

// AuditBoundaryRequested reports whether WithAuditBoundary marked the
// context handler-audited. Clusterread shares the same single-event
// boundary discipline.
func AuditBoundaryRequested(ctx context.Context) bool {
	return auditBoundaryRequested(ctx)
}

type auditBoundaryContextKey struct{}

// WithAuditBoundary marks a request as handler-audited. Service methods skip
// their internal deferred event so the handler can emit exactly one event for
// the final HTTP outcome.
func WithAuditBoundary(ctx context.Context) context.Context {
	return context.WithValue(ctx, auditBoundaryContextKey{}, true)
}

func auditBoundaryRequested(ctx context.Context) bool {
	requested, _ := ctx.Value(auditBoundaryContextKey{}).(bool)
	return requested
}

type requestIDContextKey struct{}
