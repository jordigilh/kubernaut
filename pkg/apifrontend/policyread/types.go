// Package policyread implements the authenticated, read-only Console policy
// and managed-resource projections described by DD-AF-018.
package policyread

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

const (
	// LocalClusterID is the internal canonical-ID hash salt for AF's hub
	// cluster (issue #2792, DD-AF-022 v2). Under the final identity model the
	// hub is the EMPTY wire identity — local-mode reads carry no cluster_id —
	// so this constant is never a wire token: it survives only as the opaque
	// canonical-ID hash salt used by identityFromAI/historyKey and the local
	// inventory reader, keeping persisted hub-local resource IDs stable.
	LocalClusterID = registry.ReservedHubClusterID
	// PolicyScopeAPIVersion is the stable response version for Console policy reads.
	PolicyScopeAPIVersion = "console.kubernaut.ai/v1"
	// PolicyScopeKind is the stable response kind for Console policy reads.
	PolicyScopeKind = "PolicyScopeList"
	// DefaultHistoryLimit bounds historical records joined to one resource.
	DefaultHistoryLimit = 20

	// PolicyContextAPIVersion is the stable response version for the
	// policy-context read (#2772).
	PolicyContextAPIVersion = "console.kubernaut.ai/v1"
	// PolicyContextKind is the stable response kind for the policy-context read.
	PolicyContextKind = "PolicyContext"
	// PolicyContextSourceName is the provenance string surfaced in the
	// policy-context envelope: AF read the operator-generated policy
	// ConfigMaps directly.
	PolicyContextSourceName = "policy-configmaps"
	// RevisionSourceConfigMapContent states on the wire that Revision is the
	// sha256 of the ConfigMap key content AF read at request time, not the
	// evaluator's in-memory hash. The only skew is kubelet mount propagation
	// plus hot-reload pickup of the same file.
	RevisionSourceConfigMapContent = "configMap-content"
	// DefaultPolicySourceBytes caps the read-only Rego disclosure per engine.
	// It is a response-safety default, not a product limit; the evaluator's
	// mounted file is never truncated.
	DefaultPolicySourceBytes int64 = 64 << 10

	// PolicyEngineAIAnalysis and PolicyEngineSignalProcessing are the two
	// Rego engines the Console policy-context screen names.
	PolicyEngineAIAnalysis       = "aiAnalysis"
	PolicyEngineSignalProcessing = "signalProcessing"

	// PolicyHealthHealthy, PolicyHealthDegraded and PolicyHealthUnknown are
	// the only health states the contract publishes. Unknown is never coerced
	// to healthy.
	PolicyHealthHealthy  = "healthy"
	PolicyHealthDegraded = "degraded"
	PolicyHealthUnknown  = "unknown"

	// AIAnalysisHealthSource is the persisted AIAnalysis field the health
	// projection reads (BR-AI-014). SignalProcessing has no equivalent
	// persisted engine-health field, so its health stays explicitly unknown.
	AIAnalysisHealthSource = "AIAnalysis.status.investigationMetadata.degradedMode"
	// HealthSourceNotRecorded is the explicit "no persisted health signal"
	// provenance. It is never a default for a present signal.
	HealthSourceNotRecorded = "not-recorded"
	SPHealthSource          = HealthSourceNotRecorded
)

// Config contains startup-only policy projection settings. Policy metadata is
// read from the operator-generated service ConfigMaps at request time; AF does
// not maintain a second operator-owned policy metadata source.
type Config struct {
	Namespace    string
	BasePath     string
	HistoryLimit int
	// DisableCaseLinks omits caseLink when the audit-lifecycle route is not
	// registered (DS-less deployment). CaseID remains because the evaluation
	// itself still carries the recorded correlation.
	DisableCaseLinks bool
}

// Dependencies are the narrow source and authorization seams used by Service.
type Dependencies struct {
	LocalInventory  InventoryReader
	RemoteInventory InventoryReader
	Policies        PolicySource
	CurrentPolicies CurrentPolicySource
	PolicyContext   PolicyContextSource
	History         HistorySource
	Authorizer      Authorizer
	ScopeChecker    scope.ScopeChecker
	ReadGuard       *ReadGuard
	// PolicyContextReadGuard isolates the full AIAnalysis traversal from the
	// inventory/policy-scope read budget so a large corpus cannot starve every
	// other Console read. Nil selects an independent default guard.
	PolicyContextReadGuard *ReadGuard
	Auditor                audit.Emitter
	Logger                 logr.Logger
}

// InventoryReader is the sanitized inventory contract consumed by AF. It is
// intentionally narrower than any Kubernetes or MCP client.
type InventoryReader interface {
	List(ctx context.Context, filters inventory.Filters) (inventory.Page, error)
	Get(ctx context.Context, clusterID, resourceID string) (inventory.Resource, error)
}

// PolicySource returns the bytes of one explicitly configured policy key. The
// service hashes the bytes and never places them in a response or audit event.
type PolicySource interface {
	Read(ctx context.Context, namespace, name, key string) ([]byte, error)
}

// CurrentPolicySource reads the current policy projection metadata from the
// operator-generated AIAnalysis and SignalProcessing runtime ConfigMaps. The
// implementation must read through an uncached source for each operation and
// must never return policy source text.
type CurrentPolicySource interface {
	ReadCurrentPolicies(ctx context.Context, namespace string) ([]PolicyMetadata, error)
}

// HistorySource returns the existing CRD records used for bounded, exact-target
// historical projection. Implementations must not fetch arbitrary objects.
//
// SignalProcessing history is deliberately not part of this source: the SP CRD
// does not persist targetResource.apiVersion, so its targets cannot be safely
// matched to inventory identities. SP history is fail-closed skipped since
// #2592, and the dead SP reads were dropped in #2651. See DD-AF-018 §4.
type HistorySource interface {
	ListAIAnalysis(ctx context.Context) ([]aianalysisv1.AIAnalysis, error)
}

// StreamingHistorySource is the bounded history seam used by the production
// Kubernetes source. Each callback receives one decoded record and may stop
// the traversal with an error; implementations must page and discard backend
// lists rather than retain the complete source collection. SignalProcessing
// is not traversed for the reason documented on HistorySource (#2592, #2651).
type StreamingHistorySource interface {
	ForEachAIAnalysis(ctx context.Context, visit func(aianalysisv1.AIAnalysis) error) error
}

// Authorizer combines named capability SARs with exact local target SARs.
// auth.SARChecker implements this interface after the target-SAR extension.
type Authorizer interface {
	Check(ctx context.Context, user string, groups []string, capability string) (bool, error)
	CheckTarget(ctx context.Context, user string, groups []string, target auth.TargetAccess) (bool, error)
}

// PolicyScopePage is the typed, sanitized policy/scope list response.
type PolicyScopePage struct {
	APIVersion   string                      `json:"apiVersion"`
	Kind         string                      `json:"kind"`
	State        inventory.State             `json:"state"`
	ObservedAt   time.Time                   `json:"observedAt"`
	Freshness    inventory.Freshness         `json:"freshness"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Items        []PolicyScopeItem           `json:"items,omitempty"`
	NextCursor   string                      `json:"nextCursor,omitempty"`
}

// PolicyScopeItem joins current operator policy metadata with bounded history
// for one canonical managed-resource identity.
type PolicyScopeItem struct {
	ID                    string                 `json:"id"`
	Resource              inventory.Resource     `json:"resource"`
	CurrentPolicies       []PolicyMetadata       `json:"currentPolicies"`
	HistoricalEvaluations []HistoricalEvaluation `json:"historicalEvaluations,omitempty"`
	InventoryLink         string                 `json:"inventoryLink"`
}

// PolicyContextSource reads the operator-configured policy identity and the
// configured policy content in one operation. Unlike PolicySource and
// CurrentPolicySource, it deliberately returns the Rego source text for the
// design-owner-approved read-only Console disclosure (kubernaut-console#232,
// issue #2772). Implementations must read only the two explicitly configured
// policy ConfigMap keys and must return their metadata timestamp.
type PolicyContextSource interface {
	ReadPolicyContext(ctx context.Context, namespace string) ([]PolicyConfig, error)
}

// PolicyConfig is one engine's raw policy read. The service hashes Content
// immediately, caps the disclosure, and never persists the bytes in audit.
type PolicyConfig struct {
	Type            string
	ConfigMapName   string
	ConfigMapKey    string
	Content         []byte
	UpdatedAt       *time.Time
	UpdatedAtSource string
	Threshold       *Threshold
}

// PolicyContextPage is the typed, sanitized two-engine policy-context response.
type PolicyContextPage struct {
	APIVersion   string                      `json:"apiVersion"`
	Kind         string                      `json:"kind"`
	State        inventory.State             `json:"state"`
	Source       string                      `json:"source"`
	ObservedAt   time.Time                   `json:"observedAt"`
	Freshness    inventory.Freshness         `json:"freshness"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Engines      []PolicyEngineContext       `json:"engines"`
}

// PolicyEngineContext is one Rego engine's policy-centric projection.
// Threshold is nil/omitted for SignalProcessing, which has no confidence
// threshold. RecentEvaluations is always emitted (possibly empty): an empty
// array is a measured "no persisted evaluations", never an absent field.
type PolicyEngineContext struct {
	Type              string                 `json:"type"`
	ConfigMapName     string                 `json:"configMapName"`
	ConfigMapKey      string                 `json:"configMapKey"`
	Revision          string                 `json:"revision"`
	RevisionSource    string                 `json:"revisionSource"`
	UpdatedAt         *time.Time             `json:"updatedAt,omitempty"`
	UpdatedAtSource   string                 `json:"updatedAtSource,omitempty"`
	Threshold         *Threshold             `json:"threshold,omitempty"`
	Health            PolicyHealth           `json:"health"`
	Source            string                 `json:"source"`
	SourceTruncated   bool                   `json:"sourceTruncated"`
	RecentEvaluations []HistoricalEvaluation `json:"recentEvaluations"`
}

// PolicyHealth reports one engine's runtime health with its source. Status is
// healthy, degraded or unknown; unknown is explicit and never a default.
type PolicyHealth struct {
	Status     string     `json:"status"`
	Source     string     `json:"source"`
	ObservedAt *time.Time `json:"observedAt,omitempty"`
}

// PolicyMetadata is identity/revision metadata only; source text is excluded.
type PolicyMetadata struct {
	Type          string     `json:"type"`
	ConfigMapName string     `json:"configMapName"`
	ConfigMapKey  string     `json:"configMapKey"`
	Revision      string     `json:"revision"`
	Threshold     *Threshold `json:"threshold,omitempty"`
}

// Threshold is the operator-supplied AIAnalysis approval threshold. It is not
// a claim about every rule in custom Rego.
type Threshold struct {
	Value  float64 `json:"value"`
	Source string  `json:"source"`
	Kind   string  `json:"kind"`
}

// HistoricalEvaluation contains only fields already persisted by the source
// CRD. CaseID and CaseLink are populated by the policy-context read: CaseID is
// the AIAnalysis remediation correlation (RR name), CaseLink is the
// server-issued authorized audit-lifecycle reference (the #2584 inventoryLink
// precedent), and the link target enforces its own audit capability.
type HistoricalEvaluation struct {
	Source       string    `json:"source"`
	ObservedAt   time.Time `json:"observedAt"`
	PolicyHash   string    `json:"policyHash,omitempty"`
	MatchedRules []string  `json:"matchedRules,omitempty"`
	Decision     string    `json:"decision,omitempty"`
	CaseID       string    `json:"caseId,omitempty"`
	CaseLink     string    `json:"caseLink,omitempty"`
}

// StateError carries a safe wire state while retaining an internal cause for
// tests and handler classification. Handlers must serialize only State.
type StateError struct {
	State inventory.State
	Err   error
}

func (e *StateError) Error() string {
	if e == nil || e.Err == nil {
		return string(e.State)
	}
	return fmt.Sprintf("%s: %v", e.State, e.Err)
}

func (e *StateError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// StateOf returns a bounded read state for handler and test classification.
func StateOf(err error) inventory.State {
	var stateErr *StateError
	if errors.As(err, &stateErr) && stateErr != nil {
		return stateErr.State
	}
	return inventory.StateUnavailable
}

func stateError(state inventory.State, err error) error {
	if err == nil {
		err = errors.New(string(state))
	}
	return &StateError{State: state, Err: err}
}
