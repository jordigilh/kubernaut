// Package auditlifecycle implements the authenticated, read-only Console
// correlation-ID lifecycle audit read (#2749, BR-AUDIT-005): a typed,
// sanitized, redacted projection of correlation-scoped audit events with
// bounded paging, completeness/truncation/retention signals, per-event human
// attribution (AU-3), a narrow l3-audit grant (AC-6) and fail-closed
// correlation semantics (AU-9). It follows the DD-AF-018 policyread lineage.
package auditlifecycle

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	// AuditReadCapability is the narrow SAR verb gating this read (AC-6): the
	// kubernaut_get_audit_trail tool grant held by the l3-audit persona via
	// the kubernaut-tool-audit ClusterRole. It is deliberately NOT a general
	// audit entitlement.
	AuditReadCapability = "kubernaut_get_audit_trail"

	// DefaultPageLimit is the default event page size.
	DefaultPageLimit = 50
	// MaxPageLimit bounds the event page size (1-200).
	MaxPageLimit = 200

	// APIVersion is the stable response version for Console audit reads.
	APIVersion = "console.kubernaut.ai/v1"
	// Kind is the stable response kind for Console audit reads.
	Kind = "AuditLifecycleList"

	// ActorKindHuman marks an event whose actor is the real acting human.
	ActorKindHuman = "human"
	// ActorKindService marks an event whose actor is a service identity.
	ActorKindService = "service"
)

// ErrInvalidQuery marks a client-side query error (SI-10): invalid, missing
// or malformed parameters. The handler maps it to a 400 problem envelope.
var ErrInvalidQuery = errors.New("invalid audit lifecycle query")

// Source is the narrow DataStorage seam consumed by the service. It is
// intentionally narrower than ds.Client.
type Source interface {
	QueryCorrelationAuditEvents(ctx context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error)
}

// Authorizer performs the named-capability SAR check (auth.SARChecker
// implements this via its Check method).
type Authorizer interface {
	Check(ctx context.Context, user string, groups []string, capability string) (bool, error)
}

// Dependencies are the narrow seams used by Service.
type Dependencies struct {
	Source     Source
	Authorizer Authorizer
	Auditor    audit.Emitter
	Logger     logr.Logger
}

// Service serves the Console correlation-ID lifecycle audit read.
type Service struct {
	deps Dependencies
}

// NewService validates dependencies and constructs the Service.
func NewService(deps Dependencies) (*Service, error) {
	if deps.Source == nil {
		return nil, fmt.Errorf("auditlifecycle: source is required")
	}
	if deps.Authorizer == nil {
		return nil, fmt.Errorf("auditlifecycle: authorizer is required")
	}
	if deps.Logger.GetSink() == nil {
		deps.Logger = logr.Discard()
	}
	return &Service{deps: deps}, nil
}

// Query is the validated client query for one lifecycle page.
type Query struct {
	CorrelationID string
	Limit         int
	// Cursor is the opaque forward-paging cursor from a previous page
	// (encodes the next page offset; ordering is pinned server-side).
	Cursor string
}

// Actor is the per-event actor projection: kind distinguishes the real
// acting human from service identities (AU-3).
type Actor struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Event is the typed, sanitized, redacted per-event projection. It carries
// no raw event_data, actor IP, error message or chain hash (AU-9/ASVS 7.x).
type Event struct {
	ID            string `json:"id"`
	Version       string `json:"version"`
	Time          string `json:"time"`
	Phase         string `json:"phase"`
	Category      string `json:"category"`
	Type          string `json:"type"`
	Action        string `json:"action"`
	Outcome       string `json:"outcome"`
	Actor         Actor  `json:"actor"`
	ActingUser    string `json:"acting_user,omitempty"`
	Initiator     string `json:"initiator,omitempty"`
	Reviewer      string `json:"reviewer,omitempty"`
	Reason        string `json:"reason,omitempty"`
	PolicyRef     string `json:"policy_ref,omitempty"`
	Resource      string `json:"resource,omitempty"`
	Severity      string `json:"severity,omitempty"`
	ClusterID     string `json:"cluster_id,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
	LegalHold     bool   `json:"legal_hold"`
	RetentionDays *int   `json:"retention_days,omitempty"`
}

// Paging carries the honest completeness signals: total, whether more pages
// exist, and the opaque forward cursor. A single page never implies
// completeness (#2749).
type Paging struct {
	Total      int    `json:"total"`
	Limit      int    `json:"limit"`
	Offset     int    `json:"offset"`
	HasMore    bool   `json:"has_more"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// Retention summarizes the retention posture of the returned page (AU-11).
type Retention struct {
	MinRetentionDays *int `json:"min_retention_days,omitempty"`
	HasLegalHold     bool `json:"has_legal_hold"`
}

// Page is the Console audit lifecycle response envelope.
type Page struct {
	APIVersion    string                      `json:"apiVersion"`
	Kind          string                      `json:"kind"`
	State         inventory.State             `json:"state"`
	CorrelationID string                      `json:"correlation_id"`
	CaseID        string                      `json:"case_id"`
	Completeness  inventory.CompletenessState `json:"completeness"`
	Truncated     bool                        `json:"truncated"`
	Retention     Retention                   `json:"retention"`
	Paging        Paging                      `json:"paging"`
	Events        []Event                     `json:"events"`
}

// StateError carries a safe wire state while retaining an internal cause for
// tests and handler classification (policyread pattern). NOTE: it must stay
// a distinct type here — policyread imports this package (policy_context),
// so aliasing to policyread.StateError would create an import cycle.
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

// StateOf returns the bounded read state for handler classification.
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

// maxReasonChars bounds the sanitized reason/policy_ref projection values in
// Unicode characters; longer recorded rationales are truncated with an
// explicit marker so the console never renders them as complete. The cut
// lands on a UTF-8 rune boundary (#2749 review findings).
const maxReasonChars = 512

func sanitizeReason(value string) string {
	if utf8.RuneCountInString(value) <= maxReasonChars {
		return value
	}
	runes := []rune(value)
	cut := string(runes[:maxReasonChars])
	// The rune slice already guarantees a valid boundary; the prefix
	// validation keeps malformed input from slipping through unchanged.
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…[truncated]"
}
