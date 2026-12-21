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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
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
	if query.SessionID == "" || len(query.SessionID) > maxSessionIDLength || strings.Trim(query.SessionID, sessionIDAllowed) != "" {
		return query, fmt.Errorf("%w: invalid session id", ErrInvalidQuery)
	}
	if query.Tail == 0 {
		query.Tail = DefaultTailLimit
	}
	if query.Tail < 1 || query.Tail > MaxTailLimit {
		return query, fmt.Errorf("%w: tail must be between 1 and %d", ErrInvalidQuery, MaxTailLimit)
	}
	return query, nil
}

// MessageID derives the deterministic, opaque message_id composite from
// invocation identity, event timestamp and per-invocation sequence. Pure:
// identical inputs always yield the identical id (cold start, mid-turn and
// post-restart are indistinguishable). The sequence is the index within the
// (invocation_id, timestamp) tie-group in append order — the only ordering
// both the live stream and the stored transcript share.
func MessageID(invocationID string, ts time.Time, sequence int) string {
	sum := sha256.Sum256([]byte("session-transcript:\x1f" + invocationID +
		"\x1f" + strconv.FormatInt(ts.UTC().UnixNano(), 10) +
		"\x1f" + strconv.Itoa(sequence)))
	return "st-" + hex.EncodeToString(sum[:16])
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
	validated, err := ValidateQuery(query)
	if err != nil {
		return Page{}, err
	}

	allowed, err := s.deps.Authorizer.Check(ctx, user, groups, TranscriptReadCapability)
	if err != nil {
		// Fail closed on authorizer errors: an authorization infrastructure
		// failure must never degrade into an allowed or ambiguous read.
		s.emitRead(ctx, user, query.SessionID, validated.After, inventory.StateUnavailable, 0, false)
		return Page{}, stateError(inventory.StateUnavailable, fmt.Errorf("transcript read authorization check failed: %w", err))
	}
	if !allowed {
		s.emitRead(ctx, user, query.SessionID, validated.After, inventory.StateForbidden, 0, false)
		return Page{}, stateError(inventory.StateForbidden, fmt.Errorf("transcript read capability %s denied", TranscriptReadCapability))
	}

	owner, err := s.deps.Source.ResolveOwner(ctx, query.SessionID)
	if err != nil {
		state := inventory.StateUnavailable
		if errors.Is(err, adksession.ErrNotFound) {
			state = inventory.StateNotFound
		}
		s.emitRead(ctx, user, query.SessionID, validated.After, state, 0, false)
		return Page{}, stateError(state, fmt.Errorf("resolve session owner: %w", err))
	}
	if owner != user {
		s.emitRead(ctx, user, query.SessionID, validated.After, inventory.StateForbidden, 0, false)
		return Page{}, stateError(inventory.StateForbidden, fmt.Errorf("caller is not the session owner"))
	}

	events, truncated, err := s.deps.Source.ReadEvents(ctx, query.SessionID, owner, validated.After, validated.Tail)
	if err != nil {
		state := inventory.StateUnavailable
		if errors.Is(err, adksession.ErrNotFound) {
			state = inventory.StateNotFound
		}
		s.emitRead(ctx, user, query.SessionID, validated.After, state, 0, false)
		return Page{}, stateError(state, fmt.Errorf("read session events: %w", err))
	}

	page := projectPage(query.SessionID, events, truncated)
	s.emitRead(ctx, user, query.SessionID, validated.After, page.State, len(page.Events), truncated)
	return page, nil
}

// EmitInvalidRead records an authenticated read attempt that failed query
// validation (CC7.2): the request never reached the session store, but the
// rejected attempt is part of the read trail.
func (s *Service) EmitInvalidRead(ctx context.Context, user, sessionID string) {
	s.emitRead(ctx, user, sessionID, time.Time{}, inventory.StateUnavailable, 0, false)
}

// emitRead records the console transcript read itself (AU-2/AU-3, CC7.2).
// The session ID is fingerprinted, never echoed raw, mirroring the
// auditlifecycle correlation-fingerprint convention; the event's own
// correlation_id is the REQUEST id so a read-audit event never joins the
// business correlation's audit stream.
func (s *Service) emitRead(ctx context.Context, user, sessionID string, after time.Time, state inventory.State, count int, truncated bool) {
	if s.deps.Auditor == nil {
		return
	}
	asOf := ""
	if !after.IsZero() {
		asOf = after.UTC().Format(time.RFC3339Nano)
	}
	s.deps.Auditor.Emit(ctx, &audit.Event{
		Type:          audit.EventConsoleSessionTranscriptRead,
		CorrelationID: requestid.FromContext(ctx),
		RequestID:     requestid.FromContext(ctx),
		UserID:        user,
		Detail: map[string]string{
			"result_state":        string(state),
			"session_fingerprint": sessionFingerprint(sessionID),
			"as_of":               asOf,
			"event_count":         strconv.Itoa(count),
			"truncated":           strconv.FormatBool(truncated),
		},
	})
}

// sessionFingerprint renders the non-echo fingerprint for a session ID
// (#2903): a sha256 over a fixed domain prefix, never the raw id.
func sessionFingerprint(sessionID string) string {
	sum := sha256.Sum256([]byte("session-transcript:" + sessionID))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// stateError wraps a safe wire state with an internal cause.
func stateError(state inventory.State, err error) error {
	if err == nil {
		err = errors.New(string(state))
	}
	return &StateError{State: state, Err: err}
}

// projectPage builds the console-typed projection with the pinned
// message_id sequence rule: the running index across parts within each
// (invocation_id, timestamp) tie-group, in append order. Internal ADK
// event IDs, state deltas, branch and isolation-scope never cross the
// wire; events with no content contribute no parts and consume no
// sequence.
func projectPage(sessionID string, events []adksession.Event, truncated bool) Page {
	projected := make([]Event, 0, len(events))
	sequences := make(map[string]int)
	for _, evt := range events {
		if evt.Content == nil {
			continue
		}
		key := evt.InvocationID + "\x1f" + strconv.FormatInt(evt.Timestamp.UTC().UnixNano(), 10)
		for _, part := range evt.Content.Parts {
			if part == nil {
				continue
			}
			seq := sequences[key]
			sequences[key] = seq + 1
			projected = append(projected, projectPart(evt, part, seq))
		}
	}

	state := inventory.StateSuccess
	if len(projected) == 0 {
		state = inventory.StateEmpty
	}
	completeness := CompletenessComplete
	if truncated {
		completeness = CompletenessTruncated
	}
	return Page{
		APIVersion:   APIVersion,
		Kind:         Kind,
		State:        state,
		SessionID:    sessionID,
		Completeness: completeness,
		Events:       projected,
	}
}

// presentDecisionTool is the stored function call whose args carry the
// durable decision structure and the approval reference (#2903 gap 2).
const presentDecisionTool = "kubernaut_present_decision"

// projectPart maps one stored part onto the console-typed wire event. The
// text field is always present as the degraded rendering; payload carries
// the typed structure per kind. Unknown part shapes degrade to an empty
// message, never dropped (open kind string contract).
func projectPart(evt adksession.Event, part *genai.Part, seq int) Event {
	projected := Event{
		MessageID:    MessageID(evt.InvocationID, evt.Timestamp, seq),
		InvocationID: evt.InvocationID,
		Author:       evt.Author,
		Time:         evt.Timestamp.UTC().Format(time.RFC3339Nano),
		Kind:         KindMessage,
		Text:         part.Text,
	}
	switch {
	case part.FunctionCall != nil && part.FunctionCall.Name == presentDecisionTool:
		projected.Kind = KindDecision
		if summary, ok := part.FunctionCall.Args["summary"].(string); ok {
			projected.Text = summary
		}
		projected.Payload = projectDecision(part.FunctionCall.Args)
	case part.FunctionCall != nil:
		projected.Kind = KindToolCall
		projected.Text = part.FunctionCall.Name
		projected.Payload = &Payload{ToolName: part.FunctionCall.Name, ToolArgs: part.FunctionCall.Args}
	case part.FunctionResponse != nil:
		projected.Kind = KindToolResult
		projected.Text = part.FunctionResponse.Name
		projected.Payload = &Payload{ToolName: part.FunctionResponse.Name, ToolResult: part.FunctionResponse.Response}
	case part.Thought:
		projected.Kind = KindReasoning
	}
	return projected
}

// projectDecision maps the stored present_decision function-call args onto
// the typed decision payload. approval_ref is the durable lightweight
// reference marker derived from the stored rr_id (#2903 gap 2): the
// approval card, its payload and its action surface never ride the
// transcript (RAR-08, NAV-04).
func projectDecision(args map[string]any) *Payload {
	payload := &Payload{}
	if rca, ok := args["rca"].(map[string]any); ok {
		payload.CausalChain = projectCausalChain(rca["causal_chain"])
		if count, ok := rca["tool_calls_count"].(float64); ok {
			payload.ToolCallsCount = int(count)
		}
	}
	payload.WorkflowOptions = projectWorkflowOptions(args["options"])
	if rrID, ok := args["rr_id"].(string); ok {
		payload.ApprovalRef = rrID
	}
	return payload
}

// projectCausalChain extracts the recorded causal-chain entries as strings;
// non-string entries are skipped (SI-10: never a raw pass-through).
func projectCausalChain(raw any) []string {
	chain, ok := raw.([]any)
	if !ok {
		return nil
	}
	entries := make([]string, 0, len(chain))
	for _, entry := range chain {
		if s, ok := entry.(string); ok {
			entries = append(entries, s)
		}
	}
	return entries
}

// projectWorkflowOptions extracts the recorded workflow options; entries
// missing a name are skipped (the wire schema requires name).
func projectWorkflowOptions(raw any) []WorkflowOption {
	options, ok := raw.([]any)
	if !ok {
		return nil
	}
	projected := make([]WorkflowOption, 0, len(options))
	for _, entry := range options {
		option, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name, _ := option["name"].(string)
		if name == "" {
			continue
		}
		projectedOption := WorkflowOption{Name: name}
		if s, ok := option["description"].(string); ok {
			projectedOption.Description = s
		}
		if c, ok := option["confidence"].(float64); ok {
			confidence := c
			projectedOption.Confidence = &confidence
		}
		projected = append(projected, projectedOption)
	}
	return projected
}
