// Package sessiontranscript implements the authenticated, read-only Console
// session-transcript as-of read (#2903, BR-INTERACTIVE-013): a SAR-gated,
// ownership-checked, console-typed projection of one interactive session's
// stored ADK transcript events with an inclusive timestamp floor and a
// most-recent-N tail window (composed tail-window-first-then-floor), honest
// completeness/limits signals and deterministic message_id identity. It
// follows the DD-AF-018/#2749 auditlifecycle fail-closed lineage.
//
// RED PHASE SKELETON: exported API shape only — behavior lands in GREEN.
package sessiontranscript

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	adksession "google.golang.org/adk/v2/session"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// TranscriptReadCapability is the narrow SAR verb gating this read (AC-6).
const TranscriptReadCapability = "kubernaut_get_session_transcript"

const (
	// APIVersion is the stable response version for Console reads.
	APIVersion = "console.kubernaut.ai/v1"
	// Kind is the stable response kind for this read.
	Kind = "SessionTranscriptList"

	// DefaultTailLimit is the default most-recent-N window.
	DefaultTailLimit = 200
	// MaxTailLimit bounds the most-recent-N window (1-500; owner-approved,
	// justified by the bounded remediation session).
	MaxTailLimit = 500
)

// ErrInvalidQuery marks a client-side query error (SI-10).
var ErrInvalidQuery = errors.New("invalid session transcript query")

// Source is the narrow session-store seam consumed by the service.
type Source interface {
	// ResolveOwner returns the owning username for the session; a missing
	// session must return an error wrapping adksession.ErrNotFound.
	ResolveOwner(ctx context.Context, sessionID string) (string, error)
	// ReadEvents returns the stored events for the owner's session with the
	// tail-window-then-floor filters applied by the store, and whether the
	// tail window cut events satisfying the floor.
	ReadEvents(ctx context.Context, sessionID, owner string, after time.Time, tail int) ([]adksession.Event, bool, error)
}

// Authorizer performs the named-capability SAR check.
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

// Query is the validated client query for one transcript window.
type Query struct {
	SessionID string
	// After is the inclusive RFC3339 timestamp floor (Timestamp >= After);
	// zero means no floor.
	After time.Time
	// Tail is the most-recent-N window applied before the floor; 0 means
	// the default (DefaultTailLimit).
	Tail int
}

// ValidateQuery checks the client query (SI-10): session ID required,
// bounded, allowed charset; tail within 1-MaxTailLimit (default applied).
func ValidateQuery(query Query) (Query, error) {
	return query, ErrInvalidQuery // RED: behavior lands in GREEN
}

// MessageID derives the deterministic, opaque message_id composite from
// invocation identity, event timestamp and per-invocation sequence. Pure:
// identical inputs always yield the identical id (cold start, mid-turn and
// post-restart are indistinguishable).
func MessageID(invocationID string, ts time.Time, sequence int) string {
	return "" // RED: behavior lands in GREEN
}

// WorkflowOption is the typed workflow-options payload entry.
type WorkflowOption struct {
	Name        string   `json:"name"`
	Confidence  *float64 `json:"confidence,omitempty"`
	Description string   `json:"description,omitempty"`
}

// Payload is the typed structured content per kind; a client unable to
// render it degrades to the sibling text field, never fails.
type Payload struct {
	ToolName        string           `json:"tool_name,omitempty"`
	ToolArgs        map[string]any   `json:"tool_args,omitempty"`
	ToolResult      any              `json:"tool_result,omitempty"`
	CausalChain     []string         `json:"causal_chain,omitempty"`
	ToolCallsCount  int              `json:"tool_calls_count,omitempty"`
	WorkflowOptions []WorkflowOption `json:"workflow_options,omitempty"`
	ApprovalRef     string           `json:"approval_ref,omitempty"`
}

// Event is the console-typed per-event projection. Internal ADK event IDs,
// state deltas, branch and isolation-scope metadata never appear here.
type Event struct {
	MessageID    string   `json:"message_id"`
	InvocationID string   `json:"invocation_id"`
	Author       string   `json:"author"`
	Time         string   `json:"time"`
	Kind         string   `json:"kind"`
	Text         string   `json:"text"`
	Payload      *Payload `json:"payload,omitempty"`
}

// Completeness values for the transcript page (spec: complete | truncated).
const (
	CompletenessComplete  = "complete"
	CompletenessTruncated = "truncated"
)

// Page is the Console session-transcript response envelope.
type Page struct {
	APIVersion   string          `json:"apiVersion"`
	Kind         string          `json:"kind"`
	State        inventory.State `json:"state"`
	SessionID    string          `json:"session_id"`
	Completeness string          `json:"completeness"`
	Events       []Event         `json:"events"`
}

// StateError carries a safe wire state while retaining an internal cause.
// Aliased to the shared projection.StateError (#2825).
type StateError = projection.StateError

// StateOf returns the bounded read state for handler classification.
func StateOf(err error) inventory.State {
	return projection.StateOf(err)
}

// Service serves the Console session-transcript read.
type Service struct {
	deps Dependencies
}

// NewService validates dependencies and constructs the Service.
func NewService(deps Dependencies) (*Service, error) {
	if deps.Source == nil {
		return nil, fmt.Errorf("sessiontranscript: source is required")
	}
	if deps.Authorizer == nil {
		return nil, fmt.Errorf("sessiontranscript: authorizer is required")
	}
	return &Service{deps: deps}, nil
}

// Read serves one transcript window. Fail-closed order (auditlifecycle
// lineage): validate (SI-10), authorize (AC-6, fail closed on authorizer
// error with the source never queried), resolve ownership, read, classify.
func (s *Service) Read(ctx context.Context, user string, groups []string, query Query) (Page, error) {
	return Page{}, nil // RED: behavior lands in GREEN
}
