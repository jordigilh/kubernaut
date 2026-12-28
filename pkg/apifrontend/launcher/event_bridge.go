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
package launcher

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv/eventqueue"
	"github.com/go-logr/logr"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/security"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// #2110/#2111: a2a-go@v0.3.15's own internal/taskstore/store.go registers
// map[string]any and []any at init() too, but relying solely on that
// package being transitively imported by *something else* in this binary
// is fragile -- it depends on unrelated import-graph decisions elsewhere in
// this repo that have nothing to do with EmitArtifact's own correctness.
// Registering them here as well makes sanitizeArtifactData's gob-safety
// guarantee self-contained. gob.Register is idempotent, so duplicate
// registration (here and in a2a-go) is harmless.
func init() {
	gob.Register(map[string]any{})
	gob.Register([]any{})
}

type contextKey struct{}

// BridgeMetrics collects metrics for the EventBridge write path.
// Artifact and status channels have separate failure counters (SI-4)
// so operators can distinguish which channel is experiencing write failures.
type BridgeMetrics interface {
	IncBridgeEvents()
	IncBridgeWriteFailures()
	IncBridgeStatusEvents()
	IncBridgeStatusWriteFailures()
}

// Metadata type constants for TaskStatusUpdateEvent classification.
// Clients inspect metadata.type to style events differently (dimmed for
// reasoning, ephemeral for status, full render for output). Clients that
// ignore metadata still render every status.message as streaming text.
const (
	MetaTypeReasoning     = "reasoning"
	MetaTypeStatus        = "status"
	MetaTypeOutput        = "output"
	MetaTypeInvestigation = "investigation"
	MetaTypeKeepalive     = "keepalive"
	MetaTypeDecision      = "decision"
	MetaTypeToolCallDelta = "tool_call_delta"

	// MetaTypeReasoningContent tags KA's captured LLM reasoning/thinking
	// content (BR-AI-086), kept distinct from MetaTypeReasoning (AF's own
	// ADK Thought-part narration + KA's orchestration-progress narration)
	// so a client can render/handle genuine model deliberation differently
	// (#1634, #1635, DD-LLM-009).
	MetaTypeReasoningContent = "reasoning_content"

	MetaTypeVerificationStep = "verification_step"

	MetaTypeApprovalRequest         = "approval_request"
	MetaTypeApprovalRequestResolved = "approval_request_resolved"
	MetaTypeAlignmentCheckFailed    = "alignment_check_failed"
)

// RRContext holds RemediationRequest metadata that is merged into every status
// event emitted after SetRRContext is called. This enables Console banner
// population from the first status event after RR creation (#1423).
// Fields are server-sourced (validated at creation time per SI-10) and contain
// only identifiers (safe for boundary crossing per SC-7).
type RRContext struct {
	RRID      string `json:"rr_id"`
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Target    string `json:"target"`
	AlertName string `json:"alert_name"`
	Phase     string `json:"phase"`
	// ClusterID is the fleet cluster identifier (ADR-065). Empty for local-hub
	// (single-cluster) RRs, in which case it is omitted from event metadata
	// entirely (#1409, SI-10: no false attribution via empty-string noise).
	ClusterID string `json:"cluster_id,omitempty"`
	// SignalName is the RR's spec.signalName, projected as signal_name on
	// investigation_summary artifacts (#1414, BR-API-023). Unlike AlertName
	// it is only set from the RR object (takeover fetch, or the existing RR
	// on a dedup hit) or from the create result that wrote the spec, never
	// from caller arguments. Empty when the RR's signal name is unknown, in
	// which case the field is omitted.
	SignalName string `json:"signal_name,omitempty"`
}

// EventBridge enables tool handlers to emit progressive A2A events directly to
// the A2A event queue during execution. All streaming content is emitted as
// TaskStatusUpdateEvent with a metadata.type tag for semantic classification.
// This ensures A2A clients (Kagenti, Agent Stack, etc.) render streaming text
// correctly, since the A2A ecosystem convention routes streaming content through
// status-update events, not artifact-update events.
type EventBridge struct {
	mu                   sync.Mutex
	queue                eventqueue.Writer
	taskID               a2a.TaskID
	contextID            string
	metrics              BridgeMetrics
	rrCtx                *RRContext
	decisionSeverity     string
	decisionProvisional  bool
	decisionSelection    katypes.LiveSelectionContext
	decisionSelectionSet bool
	// msgSeq carries the live-side #2903 message_id sequence state. The
	// runner appends each event to the store BEFORE yielding it (ADK
	// run_node.go), so events reach the converter in store append order;
	// the sequencer mirrors the transcript projection's tie-group rule
	// (sessiontranscript.MessageID) so the live-streamed and resynced
	// representations of one stored event share one key. Partial events
	// (stream-only, never stored) never consume a sequence.
	//
	// Sequencing is event-granular and index-based (#2903 adversarial
	// finding A1): ADK's inputRequiredProcessor converts a long-running
	// part (e.g. kubernaut_present_decision) FIRST with the original
	// event, then converts the remaining parts with a modified event
	// sharing the same part pointers (input_required.go). Converter CALL
	// order therefore does not follow Content.Parts order — so the
	// sequence is derived from the part's index within the ORIGINAL
	// event's part list (first sight of an event ID always carries the
	// full original list, because the input-required batch is processed
	// first with the unmodified event), plus a per-tie-group base advanced
	// once per event by its full part count — exactly how the transcript
	// projection numbers the same stored event.
	msgSeqMu    sync.Mutex
	groupBase   map[string]int               // tie-group key -> next base for a new event
	fallbackSeq map[string]int               // tie-group key -> next NEGATIVE fallback sequence (unrecognized/extra parts; never collides with stored ids, ocr-gate round-12)
	eventInfo   map[string]*messageEventInfo // storage event ID -> sequencing info
}

// messageEventInfo pins one stored event's live sequencing context: the
// per-pointer slot-index queues for the original part list (pointer-stable
// snapshot taken at first sight) and the tie-group base the event's slot
// indices are added to. Slot queues (ocr-gate round-10, superseding the
// round-9 consumed counter) guarantee that a part POINTER appearing in
// several slots ([P, X, P]) hands each conversion its OWN slot index in
// conversion order — matching the transcript projection's per-slot
// numbering — so two emissions never share a message_id (a shared id is
// a dropped message under console dedup). Conversions beyond a pointer's
// slot count (unknown pointers, or re-conversions of a modified event
// ADK re-split) draw a NEGATIVE tie-group sequence recorded in allocated,
// so repeats reuse the same id and the value can never collide with any
// stored id or a later event's base (mismatch direction: unmatched keys,
// harmless per the a2a convention).
type messageEventInfo struct {
	base      int
	slots     map[*genai.Part][]int
	allocated map[*genai.Part]int
}

// newMessageEventInfo snapshots the event's part list as per-pointer
// slot-index queues and consumes the tie-group base exactly as the
// transcript projection will when numbering this event's parts.
func newMessageEventInfo(base int, parts []*genai.Part) *messageEventInfo {
	slots := make(map[*genai.Part][]int, len(parts))
	for i, part := range parts {
		slots[part] = append(slots[part], i)
	}
	return &messageEventInfo{
		base:      base,
		slots:     slots,
		allocated: make(map[*genai.Part]int),
	}
}

const (
	maxBridgeTextLen    = 512
	maxReasoningTextLen = 4096
)

// SetRRContext stores RR metadata on the bridge so all subsequent status events
// include rr_id, namespace, kind, target, alert_name, and phase in their
// metadata map (AU-3 traceability, SI-4 monitoring, SC-7 Console association).
// Thread-safe: protected by the bridge mutex.
func (b *EventBridge) SetRRContext(rc *RRContext) {
	b.mu.Lock()
	b.rrCtx = rc
	b.mu.Unlock()
}

// UpdatePhase updates the phase field in the stored RR context so subsequent
// status events reflect the current lifecycle phase (SI-4). No-op if
// SetRRContext has not been called.
func (b *EventBridge) UpdatePhase(phase string) {
	b.mu.Lock()
	if b.rrCtx != nil {
		b.rrCtx.Phase = phase
	}
	b.mu.Unlock()
}

// mergeRRContext copies RR context fields into meta without overwriting
// caller-supplied keys (SI-10: caller metadata takes precedence).
// Must be called under the bridge mutex.
func (b *EventBridge) mergeRRContext(meta map[string]any) map[string]any {
	if b.rrCtx == nil {
		return meta
	}
	if meta == nil {
		meta = map[string]any{}
	}
	fields := map[string]string{
		"rr_id":      b.rrCtx.RRID,
		"namespace":  b.rrCtx.Namespace,
		"kind":       b.rrCtx.Kind,
		"target":     b.rrCtx.Target,
		"alert_name": b.rrCtx.AlertName,
		"phase":      b.rrCtx.Phase,
		"cluster_id": b.rrCtx.ClusterID,
	}
	for k, v := range fields {
		if v == "" {
			continue
		}
		if _, exists := meta[k]; !exists {
			meta[k] = v
		}
	}
	return meta
}

// SetRRContextSafe sets RR context on the EventBridge from context. Nil-safe:
// no-op when no bridge is present. Used by tool handlers after RR creation.
func SetRRContextSafe(ctx context.Context, rc *RRContext) {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return
	}
	bridge.SetRRContext(rc)
}

// RRContext returns a copy of the bridge's stored RR context, or nil if
// SetRRContext has not been called. Thread-safe: protected by the bridge
// mutex. Used by artifact producers (e.g. emitDecisionEvent) and callers
// outside this package that need to read back server-sourced fields such
// as ClusterID (#1409) without a data race on the underlying pointer.
func (b *EventBridge) RRContext() *RRContext {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rrCtx == nil {
		return nil
	}
	rc := *b.rrCtx
	return &rc
}

// SetDecisionRCAClassification stores trusted server-side severity for the
// final decision artifact. It is separate from model arguments so the
// LLM-facing present_decision schema never grants severity write access.
func (b *EventBridge) SetDecisionRCAClassification(severity string, provisional bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if severity == "" || strings.EqualFold(strings.TrimSpace(severity), "unknown") {
		b.decisionSeverity = ""
		b.decisionProvisional = false
		return
	}
	b.decisionSeverity = severity
	b.decisionProvisional = provisional
}

// DecisionRCAClassification returns trusted severity and its provenance flag
// for artifact projection, or an empty severity when none is available.
func (b *EventBridge) DecisionRCAClassification() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.decisionSeverity, b.decisionProvisional
}

// SetDecisionRCAClassificationSafe stores decision severity when ctx carries
// an EventBridge; non-streaming callers are intentionally a no-op.
func SetDecisionRCAClassificationSafe(ctx context.Context, severity string, provisional bool) {
	if bridge := EventBridgeFromContext(ctx); bridge != nil {
		bridge.SetDecisionRCAClassification(severity, provisional)
	}
}

// DecisionRCAClassificationSafe reads the artifact classification from the
// EventBridge in ctx, returning empty values when no streaming bridge exists.
func DecisionRCAClassificationSafe(ctx context.Context) (string, bool) {
	if bridge := EventBridgeFromContext(ctx); bridge != nil {
		return bridge.DecisionRCAClassification()
	}
	return "", false
}

// SetDecisionSelectionContextSafe accepts only trusted KA context, independent
// of the model's present_decision arguments (DD-KA-2496). An empty value clears
// prior context, including across a new request's bridge restoration.
func SetDecisionSelectionContextSafe(ctx context.Context, selection katypes.LiveSelectionContext) {
	if bridge := EventBridgeFromContext(ctx); bridge != nil {
		bridge.mu.Lock()
		bridge.decisionSelection = selection.SafeCopy()
		bridge.decisionSelectionSet = true
		bridge.mu.Unlock()
	}
}

func (b *EventBridge) projectDecisionSelection(ctx context.Context, data map[string]any) map[string]any {
	b.mu.Lock()
	selection, set := b.decisionSelection, b.decisionSelectionSet
	b.mu.Unlock()
	if !set {
		return data
	}
	projectedData := cloneMap(data)
	delete(projectedData, "selected_workflow")
	delete(projectedData, "selection_assessment")
	projected, err := selection.ToMap()
	if err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "failed to project trusted decision selection context")
		return projectedData
	}
	for key, value := range projected {
		projectedData[key] = value
	}
	return projectedData
}

// projectSignalName adds the RR's spec.signalName (RRContext.SignalName) as a
// top-level signal_name on investigation_summary payloads so the Console
// banner can show the alert name (#1414, BR-API-023, SI-4). signal_name is
// server-owned: any caller value is dropped and replaced with the RR's value.
// When the RR context has no signal name (no context yet, the takeover RR
// fetch failed, or the RR's spec.signalName is empty) the key is removed, so
// the field is absent rather than empty or wrong. The caller's map is never
// modified.
func (b *EventBridge) projectSignalName(data map[string]any) map[string]any {
	b.mu.Lock()
	var signalName string
	if b.rrCtx != nil {
		signalName = b.rrCtx.SignalName
	}
	b.mu.Unlock()
	if _, callerSet := data["signal_name"]; signalName == "" && !callerSet {
		return data
	}
	projected := cloneMap(data)
	delete(projected, "signal_name")
	if signalName != "" {
		projected["signal_name"] = signalName
	}
	return projected
}

// RRContextSafe is a nil-safe helper that returns a copy of the RR context
// stored on the EventBridge in ctx. Returns nil when no bridge is present or
// no context has been set yet.
func RRContextSafe(ctx context.Context) *RRContext {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return nil
	}
	return bridge.RRContext()
}

// UpdatePhaseSafe updates the phase on the EventBridge from context. Nil-safe.
func UpdatePhaseSafe(ctx context.Context, phase string) {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return
	}
	bridge.UpdatePhase(phase)
}

// WithEventBridge attaches an EventBridge to the context, enabling
// downstream tool handlers to emit progressive reasoning artifacts.
func WithEventBridge(ctx context.Context, queue eventqueue.Writer, taskID a2a.TaskID, contextID string, m BridgeMetrics) context.Context {
	bridge := &EventBridge{queue: queue, taskID: taskID, contextID: contextID, metrics: m}
	return context.WithValue(ctx, contextKey{}, bridge)
}

// EventBridgeFromContext retrieves the EventBridge from the context.
// Returns nil if not in a streaming A2A execution.
func EventBridgeFromContext(ctx context.Context) *EventBridge {
	v := ctx.Value(contextKey{})
	if v == nil {
		return nil
	}
	bridge, _ := v.(*EventBridge)
	return bridge
}

// EmitReasoning writes a TaskStatusUpdateEvent with metadata.type="reasoning"
// for LLM inner thoughts and investigation reasoning deltas. Uses a 4096-rune
// limit (vs. 512 for ephemeral status) since reasoning can be multi-paragraph.
// #1435: raised from 512 to prevent mid-sentence truncation in the Console.
func (b *EventBridge) EmitReasoning(ctx context.Context, text string) error {
	return b.EmitReasoningWithMeta(ctx, text, nil)
}

// EmitReasoningWithMeta is EmitReasoning with caller-supplied extra
// metadata. The streaming converter (#2903) uses it to carry the
// deterministic message_id so a live-streamed reasoning part and its
// resynced transcript projection share one key.
func (b *EventBridge) EmitReasoningWithMeta(ctx context.Context, text string, extra map[string]any) error {
	meta := map[string]any{"type": MetaTypeReasoning}
	for key, value := range extra {
		meta[key] = value
	}
	return b.emitWithLimit(ctx, text, maxReasoningTextLen, meta, false)
}

// EmitOutput writes a TaskStatusUpdateEvent with metadata.type="output" for
// final LLM response content (the markdown answer). Uses a 4096-rune limit.
// #1435: raised from 512 to prevent truncation of final answers.
func (b *EventBridge) EmitOutput(ctx context.Context, text string) error {
	return b.emitWithLimit(ctx, text, maxReasoningTextLen, map[string]any{"type": MetaTypeOutput}, false)
}

// EmitReasoningContent writes a TaskStatusUpdateEvent with
// metadata.type="reasoning_content" for KA's captured LLM reasoning/thinking
// content (BR-AI-086 AC10). Distinct from EmitReasoning, which carries AF's
// own ADK Thought-part narration and KA's orchestration-progress narration
// (#1634, #1635, DD-LLM-009). Uses the same 4096-rune limit and
// no-op-on-empty semantics as EmitReasoning/EmitOutput for a genuinely empty,
// non-redacted turn. When redacted is true, an empty text does NOT no-op:
// a content-free signal (metadata.redacted=true, no visible text) is emitted
// instead, so Console can render a "reasoning hidden by provider" placeholder
// (#1716, DD-LLM-009 redaction sub-decision revisited).
func (b *EventBridge) EmitReasoningContent(ctx context.Context, text string, redacted bool) error {
	meta := map[string]any{"type": MetaTypeReasoningContent}
	if redacted {
		meta["redacted"] = true
	}
	return b.emitWithLimit(ctx, text, maxReasoningTextLen, meta, redacted)
}

// emitWithLimit sanitizes text with a caller-specified rune limit and emits
// a TaskStatusUpdateEvent. Used by EmitReasoning/EmitOutput (4096 runes) to
// differentiate from EmitStatus/EmitStatusWithMeta (512 runes). forceEmit
// bypasses the empty-text no-op guard (#1716): EmitReasoning/EmitOutput
// always pass false, preserving their original no-op-on-empty contract;
// EmitReasoningContent passes redacted, since a redacted turn's content-free
// signal must be emitted even though its text is empty.
func (b *EventBridge) emitWithLimit(ctx context.Context, text string, maxLen int, meta map[string]any, forceEmit bool) error {
	text = sanitizeTextWithLimit(ctx, text, maxLen)
	if text == "" && !forceEmit {
		return nil
	}

	b.mu.Lock()
	err := b.emitStatusEventWithMeta(ctx, text, meta)
	b.mu.Unlock()
	return err
}

// EmitKeepaliveDot writes a metadata-only TaskStatusUpdateEvent to prevent
// proxy/gateway idle timeouts. The event carries no Status.Message (avoiding
// Task.History pollution in the a2a-go taskupdate.Manager) and instead tags the
// dot in Metadata for renderers: {"type":"keepalive", "dot":"."}.
func (b *EventBridge) EmitKeepaliveDot(ctx context.Context) error {
	b.mu.Lock()
	err := b.emitKeepaliveEvent(ctx)
	b.mu.Unlock()
	return err
}

func (b *EventBridge) emitKeepaliveEvent(ctx context.Context) error {
	meta := b.mergeRRContext(map[string]any{
		"type": "keepalive",
		"dot":  ".",
	})
	now := time.Now().UTC()
	event := &a2a.TaskStatusUpdateEvent{
		TaskID:    b.taskID,
		ContextID: b.contextID,
		Status: a2a.TaskStatus{
			State:     a2a.TaskStateWorking,
			Timestamp: &now,
		},
		Metadata: meta,
	}
	err := b.queue.Write(ctx, event)
	if b.metrics != nil {
		if err != nil {
			b.metrics.IncBridgeStatusWriteFailures()
		} else {
			b.metrics.IncBridgeStatusEvents()
		}
	}
	return err
}

// EmitStatus writes a TaskStatusUpdateEvent with metadata.type="status" for
// ephemeral progress messages (orchestration updates, tool call starts).
func (b *EventBridge) EmitStatus(ctx context.Context, text string) error {
	return b.EmitStatusWithMeta(ctx, text, map[string]any{"type": MetaTypeStatus})
}

// EmitStatusWithMeta writes a TaskStatusUpdateEvent with caller-supplied
// metadata. The text is sanitized and the metadata.type field controls how
// A2A clients classify and render the event.
func (b *EventBridge) EmitStatusWithMeta(ctx context.Context, text string, meta map[string]any) error {
	text = sanitizeBridgeText(ctx, text)
	if text == "" {
		return nil
	}

	b.mu.Lock()
	err := b.emitStatusEventWithMeta(ctx, text, meta)
	b.mu.Unlock()
	return err
}

// nextMessageID derives the deterministic message_id for one
// stored-eligible part (#2903, BR-INTERACTIVE-013 SC-3), sequence =
// tie-group base + the part's SLOT index within the original event's
// part list, consumed one per conversion of that pointer in slot order.
// The rule matches the transcript projection exactly (per-slot
// numbering) and is robust to ADK's inputRequiredProcessor part
// reordering (see the EventBridge field docs): bases are consumed once
// per event in append order, slot indices come from the original
// (first-sight) part list matched by pointer identity, which survives
// the processor's event splitting — including one pointer occupying
// several slots (ocr-gate round-10).
// Only call this for non-partial events: partial events are stream-only
// and never stored, so they must not consume a stored sequence.
func (b *EventBridge) nextMessageID(evt *adksession.Event, part *genai.Part) string {
	key := evt.InvocationID + "\x1f" + strconv.FormatInt(evt.Timestamp.UTC().UnixNano(), 10)
	b.msgSeqMu.Lock()
	defer b.msgSeqMu.Unlock()
	if b.groupBase == nil {
		b.groupBase = make(map[string]int)
		b.fallbackSeq = make(map[string]int)
		b.eventInfo = make(map[string]*messageEventInfo)
	}

	info, seen := b.eventInfo[evt.ID]
	if !seen {
		// First sight of this event always carries the original full part
		// list (the input-required batch is converted before the modified
		// event). Snapshot the slice so later mutation cannot shift the
		// indices, and consume the tie-group base exactly as the transcript
		// projection will when numbering this event's parts.
		var parts []*genai.Part
		if evt.Content != nil {
			parts = append([]*genai.Part(nil), evt.Content.Parts...)
		}
		info = newMessageEventInfo(b.groupBase[key], parts)
		b.eventInfo[evt.ID] = info
		b.groupBase[key] += len(parts)
	}

	// Slot-queue assignment (ocr-gate round-10): each conversion of a
	// pointer consumes its next slot index, so a pointer in two slots
	// derives two DIFFERENT ids matching the projection's per-slot
	// numbering. Conversions beyond the pointer's slot count draw one
	// recorded NEGATIVE sequence per tie-group (reused verbatim on
	// further repeats) — the projection's seqs are always >= 0, so a
	// negative fallback can never collide with any stored id OR with the
	// next event's base (ocr-gate round-12); still the unmatched-key
	// direction the a2a convention calls harmless.
	var seq int
	if idxs := info.slots[part]; len(idxs) > 0 {
		seq = info.base + idxs[0]
		info.slots[part] = idxs[1:]
	} else if fresh, have := info.allocated[part]; have {
		seq = fresh
	} else {
		// Defensive fallback (unreachable per ADK's pointer-preserving
		// splitting): an unrecognized or extra part draws a negative
		// tie-group sequence so the id stays unique against every stored
		// id (round-12: drawing from groupBase would collide with the
		// NEXT event's base in the same tie-group — a dropped message
		// under console dedup).
		seq = b.fallbackSeq[key] - 1
		b.fallbackSeq[key] = seq
		info.allocated[part] = seq
	}
	return sessiontranscript.MessageID(evt.InvocationID, evt.Timestamp, seq)
}

// mergeMessageID stamps the deterministic message_id into caller meta when
// present (#2903). Callers without a message_id (ephemeral progress,
// partial streams) pass the map through unchanged.
func mergeMessageID(meta map[string]any, messageID string) map[string]any {
	if messageID == "" {
		return meta
	}
	if meta == nil {
		meta = make(map[string]any, 1)
	}
	meta["message_id"] = messageID
	return meta
}

func (b *EventBridge) emitStatusEventWithMeta(ctx context.Context, text string, meta map[string]any) error {
	meta = b.mergeRRContext(meta)
	now := time.Now().UTC()
	event := &a2a.TaskStatusUpdateEvent{
		TaskID:    b.taskID,
		ContextID: b.contextID,
		Status: a2a.TaskStatus{
			State:     a2a.TaskStateWorking,
			Timestamp: &now,
			Message: &a2a.Message{
				Role: a2a.MessageRoleAgent,
				Parts: []a2a.Part{
					a2a.TextPart{Text: text},
				},
			},
		},
		Metadata: meta,
	}
	err := b.queue.Write(ctx, event)
	if b.metrics != nil {
		if err != nil {
			b.metrics.IncBridgeStatusWriteFailures()
		} else {
			b.metrics.IncBridgeStatusEvents()
		}
	}
	return err
}

// sanitizeBridgeText applies SI-10 input validation (control char stripping),
// SC-7 boundary protection (secret redaction), and length truncation at 512 runes.
// Used for ephemeral status messages ("Connecting to KA...") which are short by nature.
// Forwards the caller's ctx (rather than context.Background()) so truncation
// logging in sanitizeTextWithLimit retains request-scoped logger fields (#1435).
func sanitizeBridgeText(ctx context.Context, text string) string {
	return sanitizeTextWithLimit(ctx, text, maxBridgeTextLen)
}

// sanitizeTextWithLimit applies SI-10 control-char stripping, SC-7 secret
// redaction, and length truncation at the specified rune limit. Logs when
// truncation occurs so operators can monitor payload sizing (#1435).
// Redaction is value-aware (security.RedactJSONPayload): plain text takes
// the raw pass inside it, and JSON-shaped text redacts per value so live
// plain-text emissions match the replay projection's redaction.
func sanitizeTextWithLimit(ctx context.Context, text string, maxLen int) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, text)

	text = security.RedactJSONPayload(text)

	runeCount := len([]rune(text))
	if runeCount > maxLen {
		logr.FromContextOrDiscard(ctx).V(1).Info("bridge text truncated",
			"original_runes", runeCount,
			"max_runes", maxLen,
			"truncated_runes", runeCount-maxLen,
		)
		text = string([]rune(text)[:maxLen]) + "..."
	}
	return text
}

const maxStructuredPayloadLen = 8192

// EmitStructuredMeta writes a TaskStatusUpdateEvent for structured JSON payloads
// (decision cards, remediation output) that must NOT be truncated at 512 runes.
// Applies SI-10 control-char sanitization and SC-7 secret redaction, but skips
// length truncation. Rejects payloads exceeding 8KB with a fallback status
// message and metric increment (defense-in-depth).
func (b *EventBridge) EmitStructuredMeta(ctx context.Context, text string, meta map[string]any) error {
	text = sanitizeStructuredText(text)
	if text == "" {
		return nil
	}
	if len(text) > maxStructuredPayloadLen {
		if b.metrics != nil {
			b.metrics.IncBridgeWriteFailures()
		}
		logr.FromContextOrDiscard(ctx).Error(nil, "structured payload exceeds size limit",
			"len", len(text), "max", maxStructuredPayloadLen)
		return b.EmitStatus(ctx, "Decision payload too large to render.\n\n")
	}
	b.mu.Lock()
	err := b.emitStatusEventWithMeta(ctx, text, meta)
	b.mu.Unlock()
	return err
}

// sanitizeStructuredText applies SI-10 control-char stripping and SC-7 secret
// redaction WITHOUT length truncation. Used for structured JSON payloads that
// must preserve their full content for machine parsing: the redaction is
// value-by-value (security.RedactJSONPayload), so a credential shape cannot
// bind across JSON string boundaries.
func sanitizeStructuredText(text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, text)
	return security.RedactJSONPayload(text)
}

// EmitReasoningSafe is a nil-safe helper that emits reasoning via the bridge.
// If no bridge is present, it's a no-op. Write failures are logged (AU-2).
func EmitReasoningSafe(ctx context.Context, text string) error {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return nil
	}
	if err := bridge.EmitReasoning(ctx, text); err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "A2A bridge write failed", "channel", "reasoning")
		return err
	}
	return nil
}

// EmitOutputSafe is a nil-safe helper that emits final LLM output via the
// bridge. If no bridge is present, it's a no-op. Write failures are logged.
func EmitOutputSafe(ctx context.Context, text string) error {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return nil
	}
	if err := bridge.EmitOutput(ctx, text); err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "A2A bridge write failed", "channel", "output")
		return err
	}
	return nil
}

// EmitReasoningContentSafe is a nil-safe helper that emits KA's captured
// reasoning content via the bridge. If no bridge is present, it's a no-op.
// Write failures are logged (AU-2). #1635; redacted param added by #1716.
func EmitReasoningContentSafe(ctx context.Context, text string, redacted bool) error {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return nil
	}
	if err := bridge.EmitReasoningContent(ctx, text, redacted); err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "A2A bridge write failed", "channel", "reasoning_content")
		return err
	}
	return nil
}

// EmitStatusSafe is a nil-safe helper that emits a status update via the
// bridge. If no bridge is present, it's a no-op. Write failures are logged.
func EmitStatusSafe(ctx context.Context, text string) error {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return nil
	}
	if err := bridge.EmitStatus(ctx, text); err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "A2A bridge write failed", "channel", "status")
		return err
	}
	return nil
}

// EmitStatusWithMetaSafe is a nil-safe helper that emits a status update with
// caller-supplied metadata via the bridge. If no bridge is present, it's a
// no-op. Write failures are logged (AU-2). Used by HandleWatch to emit
// phase-level metadata (stabilization_window, validity_deadline) on Verifying.
func EmitStatusWithMetaSafe(ctx context.Context, text string, meta map[string]any) error {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return nil
	}
	if err := bridge.EmitStatusWithMeta(ctx, text, meta); err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "A2A bridge write failed", "channel", "status")
		return err
	}
	return nil
}

// EmitKeepaliveDotSafe is a nil-safe helper that emits a keepalive dot via
// the bridge. If no bridge is present, it's a no-op. Write failures are
// logged (AU-2) so callers can use fire-and-forget semantics without silently
// swallowing errors.
func EmitKeepaliveDotSafe(ctx context.Context) error {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return nil
	}
	if err := bridge.EmitKeepaliveDot(ctx); err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "A2A bridge write failed", "channel", "keepalive")
		return err
	}
	return nil
}

// EmitStructuredMetaSafe is a nil-safe helper that emits structured JSON via
// the bridge. If no bridge is present, it's a no-op. Write failures are logged.
func EmitStructuredMetaSafe(ctx context.Context, text string, meta map[string]any) error {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return nil
	}
	if err := bridge.EmitStructuredMeta(ctx, text, meta); err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "A2A bridge write failed", "channel", "structured")
		return err
	}
	return nil
}

// EmitArtifactSafe is a nil-safe helper that emits a TaskArtifactUpdateEvent
// via the bridge. If no bridge is present, it's a no-op. Write failures are logged.
func EmitArtifactSafe(ctx context.Context, data map[string]any, textFallback string, meta map[string]any) error {
	bridge := EventBridgeFromContext(ctx)
	if bridge == nil {
		return nil
	}
	if err := bridge.EmitArtifact(ctx, data, textFallback, meta); err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "A2A bridge write failed", "channel", "artifact")
		return err
	}
	return nil
}

// stripEmoji removes Unicode emoji codepoints from the input string.
// Targets emoji presentation sequences while preserving valid Unicode
// (math symbols, currency, CJK, accented Latin, arrows, box drawing).
func stripEmoji(s string) string {
	return strings.Map(func(r rune) rune {
		if isEmoji(r) {
			return -1
		}
		return r
	}, s)
}

// EmitArtifact writes a TaskArtifactUpdateEvent with multi-part content:
// Part[0] = DataPart (structured JSON), Part[1] = TextPart (human-readable fallback).
// This is the A2A v1.0-compliant way to deliver structured results to clients.
//
// EmitArtifact is the single choke point every artifact producer in this
// package (present_decision's emitDecisionEvent, crd_tools.go's progress
// snapshot, ka_investigate_mcp.go's RCA artifact) shares before data
// reaches a2a-go@v0.3.15's task manager, which gob-encodes every artifact
// for its internal deep-copy fan-out (#2110/#2111: a *tools.RCAData struct
// pointer reaching that pipeline unregistered crashed every grounded
// present_decision call in v1.5.6-rc4 with "gob: type not registered for
// interface: tools.RCAData"). #2112/#2113 fixed that one call site by
// changing its return type, but nothing stopped a *future* caller from
// reintroducing the identical crash by assigning any other struct into any
// nested field of an artifact's data map. sanitizeArtifactData below closes
// that gap here, at the boundary every caller shares, instead of relying on
// each caller to remember the map[string]any convention.
func (b *EventBridge) EmitArtifact(ctx context.Context, data map[string]any, textFallback string, meta map[string]any) error {
	if b == nil || b.queue == nil {
		return nil
	}
	if meta["schema"] == "investigation_summary" && data != nil {
		data = b.projectDecisionSelection(ctx, data)
		data = b.projectSignalName(data)
	}

	parts := make(a2a.ContentParts, 0, 2)
	parts = b.appendArtifactDataPart(ctx, parts, data, meta)
	parts = append(parts, a2a.TextPart{Text: textFallback})

	evt := &a2a.TaskArtifactUpdateEvent{
		TaskID:    b.taskID,
		ContextID: b.contextID,
		Artifact: &a2a.Artifact{
			ID:       a2a.NewArtifactID(),
			Parts:    parts,
			Metadata: meta,
		},
		LastChunk: true,
	}

	b.mu.Lock()
	err := b.queue.Write(ctx, evt)
	b.mu.Unlock()

	if b.metrics != nil {
		if err != nil {
			b.metrics.IncBridgeStatusWriteFailures()
		} else {
			b.metrics.IncBridgeStatusEvents()
		}
	}
	return err
}

func (b *EventBridge) appendArtifactDataPart(ctx context.Context, parts a2a.ContentParts, data map[string]any, meta map[string]any) a2a.ContentParts {
	if data == nil {
		return parts
	}
	safe, err := sanitizeArtifactData(data)
	if err == nil && meta["schema"] == "investigation_summary" {
		err = validateLiveSelectionContext(safe)
	}
	if err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "artifact data failed live schema or gob-safety validation -- "+
			"dropping structured DataPart and falling back to text-only artifact (DD-KA-2496, #2110/#2111 boundary guard)")
		if b.metrics != nil {
			b.metrics.IncBridgeWriteFailures()
		}
		return parts
	}
	return append(parts, a2a.DataPart{Data: safe, Metadata: map[string]any{"mediaType": "application/json"}})
}

// emojiRange is an inclusive Unicode codepoint range known to contain emoji.
type emojiRange struct {
	lo, hi rune
}

// emojiRanges enumerates the Unicode blocks isEmoji treats as emoji
// codepoints. Kept as a data table (rather than a switch) so isEmoji stays a
// single simple loop regardless of how many blocks are added.
var emojiRanges = []emojiRange{
	{0x1F600, 0x1F64F}, // Emoticons
	{0x1F300, 0x1F5FF}, // Misc Symbols and Pictographs
	{0x1F680, 0x1F6FF}, // Transport and Map
	{0x1F900, 0x1F9FF}, // Supplemental Symbols and Pictographs
	{0x1FA00, 0x1FA6F}, // Chess Symbols
	{0x1FA70, 0x1FAFF}, // Symbols and Pictographs Extended-A
	{0x2600, 0x26FF},   // Misc symbols (sun, cloud, etc.)
	{0x2700, 0x27BF},   // Dingbats
	{0xFE00, 0xFE0F},   // Variation Selectors
	{0x200D, 0x200D},   // Zero Width Joiner
	{0x20E3, 0x20E3},   // Combining Enclosing Keycap
	{0x2300, 0x23FF},   // Misc Technical (includes hourglass, keyboard, etc.)
	{0x2B50, 0x2B55},   // Stars and circles
}

// sanitizeArtifactData guarantees data can survive a2a-go@v0.3.15's task
// manager's gob-encoded deep-copy fan-out (#2110/#2111 -- see EmitArtifact's
// doc comment for full context), regardless of what any current or future
// artifact producer puts into an interface{}-typed field.
//
// The fast path probes data with the REAL encoding/gob encoder (gobProbe)
// rather than a hand-maintained list of "safe" types, so it stays correct
// if Go's or a2a-go's own registered type set ever changes. Data that is
// already gob-safe -- which is every existing caller in this package,
// since map[string]any/[]any/string/bool/nil/float64 and Go's own
// gob-builtin slice types ([]string, []int, etc., see encoding/gob's own
// type.go init()) all pass -- is returned completely unchanged, byte-for-
// byte and type-for-type. This matters: an earlier version of this fix
// naively JSON-round-tripped every call unconditionally, which silently
// coerced already-compliant []string/int values into []any/float64 and
// broke existing callers asserting on the original Go types (regression
// caught by UT-AF-1922-001/002 and UT-AF-WIRE-SESSION-003 in
// pkg/apifrontend/tools) -- exactly the kind of new, avoidable breakage a
// boundary hardening fix must not introduce.
//
// Only when gobProbe finds something actually unsafe (e.g. a bare struct
// value/pointer, exactly #2110's mistake) does this fall back to a JSON
// marshal/unmarshal round-trip, which normalizes the offending value into
// the same map[string]any/[]any/primitive shape every compliant caller in
// this package already produces by convention -- turning that convention
// into a structural guarantee instead of something merely documented.
func sanitizeArtifactData(data map[string]any) (map[string]any, error) {
	if gobProbe(data) == nil {
		return data, nil
	}

	raw, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("artifact data is not JSON-marshalable: %w", err)
	}
	var safe map[string]any
	if err := json.Unmarshal(raw, &safe); err != nil {
		return nil, fmt.Errorf("artifact data failed JSON round-trip: %w", err)
	}
	if err := gobProbe(safe); err != nil {
		return nil, fmt.Errorf("artifact data remains gob-unsafe after JSON normalization: %w", err)
	}
	return safe, nil
}

// gobProbe reports whether v can be gob-encoded through an interface{}
// value, using a scratch encoder discarded after one use so probing never
// has observable side effects (gob.Encoder accumulates per-instance type
// definitions across calls, purely as a wire-size optimization, but that
// state never escapes this function).
func gobProbe(v any) error {
	return gob.NewEncoder(io.Discard).Encode(v)
}

// isEmoji returns true if the rune is a Unicode emoji codepoint.
func isEmoji(r rune) bool {
	for _, rg := range emojiRanges {
		if r >= rg.lo && r <= rg.hi {
			return true
		}
	}
	return false
}
