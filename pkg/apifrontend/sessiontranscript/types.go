// Package sessiontranscript implements the authenticated, read-only Console
// session-transcript as-of read (#2903, BR-INTERACTIVE-013): a SAR-gated,
// ownership-checked, console-typed projection of one interactive session's
// stored ADK transcript events with an inclusive timestamp floor and a
// most-recent-N tail window (composed floor-first-then-tail, so a cut
// floor-qualifying event is always visible), honest
// completeness/limits signals and deterministic message_id identity. It
// follows the DD-AF-018/#2749 auditlifecycle fail-closed lineage.
package sessiontranscript

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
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

	// messageIDPrefix marks the deterministic message_id composite on the
	// wire. Clients must treat the whole value as opaque.
	messageIDPrefix = "st-"
	// fingerprintDomain is the fixed sha256 domain separator shared by the
	// message_id composite and the audit session fingerprint (#2903).
	fingerprintDomain = "session-transcript:"
)

// ErrInvalidQuery marks a client-side query error (SI-10).
var ErrInvalidQuery = errors.New("invalid session transcript query")

// sessionIDAllowed bounds the accepted session ID charset (SI-10): the
// session IDs AF mints are DNS-label-like; this is deliberately permissive
// for generated IDs but rejects injection-bearing input.
const sessionIDAllowed = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-"

// maxSessionIDLength bounds the accepted session ID.
const maxSessionIDLength = 253

// Wire event kinds (open string; unknown kinds must render opaque, never
// dropped — see the pinned spec).
const (
	KindMessage    = "message"
	KindReasoning  = "reasoning"
	KindToolCall   = "tool_call"
	KindToolResult = "tool_result"
	KindDecision   = "decision"
)

// Source is the narrow session-store seam consumed by the service.
type Source interface {
	// ResolveOwner returns the owning username for the session; a missing
	// session must return an error wrapping adksession.ErrNotFound.
	ResolveOwner(ctx context.Context, sessionID string) (string, error)
	// ReadEvents returns the stored events for the owner's session within
	// the inclusive after floor, strictly below the backward-paging
	// cursor's boundary event when a cursor is supplied (#2950), and the
	// most-recent-N tail window — floor first, then the cursor bound,
	// then tail, composed client-side by the store so a cut
	// floor-qualifying event is always visible — plus per-tie-group
	// sequence offsets for the events the tail window dropped (key:
	// invocation_id + "\x1f" + UTC-nanoseconds, the live bridge's
	// group-base key; value: the parts its dropped events consumed) and
	// whether the window cut floor-passing events. A cursor that resolves
	// to no stored part fails closed not_found.
	ReadEvents(ctx context.Context, sessionID, owner string, after time.Time, tail int, cursor string) ([]adksession.Event, map[string]int, bool, error)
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
	// Tail is the most-recent-N window applied AFTER the inclusive floor;
	// 0 means the default (DefaultTailLimit).
	Tail int
	// Cursor is the backward-paging bound (#2950): an opaque message_id
	// previously served for the same session (the oldest event of the
	// page above). The window is composed over events strictly below the
	// cursor's stored event: floor first, then the cursor bound, then the
	// tail window. Empty means no bound (the #2903 read).
	Cursor string
}

// cursorIDPattern bounds the accepted cursor shape (SI-10): the wire
// message_id composite — "st-" followed by 16 bytes of lowercase hex.
// Clients must treat the value as opaque; validation is shape-only.
var cursorIDPattern = regexp.MustCompile(`^st-[0-9a-f]{32}$`)

// ValidateQuery checks the client query (SI-10): session ID required,
// bounded, allowed charset; tail within 1-MaxTailLimit (default applied).
func ValidateQuery(query Query) (Query, error) {
	if query.SessionID == "" || len(query.SessionID) > maxSessionIDLength || strings.Trim(query.SessionID, sessionIDAllowed) != "" {
		return query, fmt.Errorf("%w: invalid session id", ErrInvalidQuery)
	}
	if query.Tail == 0 {
		query.Tail = DefaultTailLimit
	}
	if query.Tail < 1 || query.Tail > MaxTailLimit {
		return query, fmt.Errorf("%w: tail must be between 1 and %d", ErrInvalidQuery, MaxTailLimit)
	}
	if query.Cursor != "" && !cursorIDPattern.MatchString(query.Cursor) {
		return query, fmt.Errorf("%w: invalid cursor", ErrInvalidQuery)
	}
	return query, nil
}

// MessageID derives the deterministic, opaque message_id composite from
// invocation identity, event timestamp and per-invocation sequence. Pure:
// identical inputs always yield the identical id (cold start, mid-turn and
// post-restart are indistinguishable). The sequence is the index within the
// (invocation_id, timestamp) tie-group in append order — the only ordering
// both the live stream and the stored transcript share (the runner appends
// each event before yielding it, so stream order IS store order).
func MessageID(invocationID string, ts time.Time, sequence int) string {
	sum := sha256.Sum256([]byte(fingerprintDomain + "\x1f" + invocationID +
		"\x1f" + strconv.FormatInt(ts.UTC().UnixNano(), 10) +
		"\x1f" + strconv.Itoa(sequence)))
	return messageIDPrefix + hex.EncodeToString(sum[:16])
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
	ToolName string         `json:"tool_name,omitempty"`
	ToolArgs map[string]any `json:"tool_args,omitempty"`
	// ToolResult carries the stored FunctionResponse payload. KNOWN
	// CONFLATION (ocr-gate round-16, documented rather than re-shaped
	// mid-review): the field is `any` with omitempty, so a non-nil
	// Response that redacts/normalizes to a JSON-empty value ("", {},
	// false, 0) is dropped from the wire — the client cannot distinguish
	// "tool returned an empty result" from "no result shipped" (the
	// explicit nil-Response branch omits the field for the latter). The
	// empty-but-present case is rare (a tool response that redacts to
	// nothing); if the console ever needs the distinction, change the
	// wire shape to a sentinel (e.g. an always-present wrapper object)
	// in a coordinated spec repin — do not widen this field's zero-value
	// semantics unilaterally.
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
