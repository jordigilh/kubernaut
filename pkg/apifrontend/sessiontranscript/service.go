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

package sessiontranscript

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-logr/logr"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/security"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// Service serves the Console session-transcript read.
type Service struct {
	deps   Dependencies
	logger logr.Logger
}

// NewService validates dependencies and constructs the Service. A nil
// Logger (or one without a sink) defaults to Discard (ocr-gate round-10:
// the declared dependency is now actually used — every fail-closed error
// path in Read is logged so no rejection is silent).
func NewService(deps Dependencies) (*Service, error) {
	if deps.Source == nil {
		return nil, fmt.Errorf("sessiontranscript: source is required")
	}
	if deps.Authorizer == nil {
		return nil, fmt.Errorf("sessiontranscript: authorizer is required")
	}
	if deps.Logger.GetSink() == nil {
		deps.Logger = logr.Discard()
	}
	return &Service{deps: deps, logger: deps.Logger.WithName("sessiontranscript")}, nil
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
		s.logger.Error(err, "transcript read failed closed: authorization check unavailable",
			"session_id", query.SessionID)
		s.emitReadIfUnowned(ctx, user, query.SessionID, validated.After, inventory.StateUnavailable, 0, false)
		return Page{}, stateError(inventory.StateUnavailable, fmt.Errorf("transcript read authorization check failed: %w", err))
	}
	if !allowed {
		s.logger.Info("transcript read failed closed: capability denied",
			"session_id", query.SessionID, "capability", TranscriptReadCapability)
		s.emitReadIfUnowned(ctx, user, query.SessionID, validated.After, inventory.StateForbidden, 0, false)
		return Page{}, stateError(inventory.StateForbidden, fmt.Errorf("transcript read capability %s denied", TranscriptReadCapability))
	}

	owner, err := s.deps.Source.ResolveOwner(ctx, query.SessionID)
	if err != nil {
		state := inventory.StateUnavailable
		if errors.Is(err, adksession.ErrNotFound) {
			state = inventory.StateNotFound
		}
		s.logger.Error(err, "transcript read failed closed: owner resolution failed",
			"session_id", query.SessionID, "state", state)
		s.emitReadIfUnowned(ctx, user, query.SessionID, validated.After, state, 0, false)
		return Page{}, stateError(state, fmt.Errorf("resolve session owner: %w", err))
	}
	if owner != user {
		s.logger.Info("transcript read failed closed: caller is not the owner",
			"session_id", query.SessionID)
		s.emitReadIfUnowned(ctx, user, query.SessionID, validated.After, inventory.StateForbidden, 0, false)
		return Page{}, stateError(inventory.StateForbidden, fmt.Errorf("caller is not the session owner"))
	}

	events, seqOffsets, truncated, err := s.deps.Source.ReadEvents(ctx, query.SessionID, owner, validated.After, validated.Tail, validated.Cursor)
	if err != nil {
		state := inventory.StateUnavailable
		if errors.Is(err, adksession.ErrNotFound) {
			state = inventory.StateNotFound
		}
		s.logger.Error(err, "transcript read failed closed: event read failed",
			"session_id", query.SessionID, "state", state)
		s.emitReadIfUnowned(ctx, user, query.SessionID, validated.After, state, 0, false)
		return Page{}, stateError(state, fmt.Errorf("read session events: %w", err))
	}

	page := projectPage(query.SessionID, events, seqOffsets, truncated)
	s.emitReadIfUnowned(ctx, user, query.SessionID, validated.After, page.State, len(page.Events), truncated)
	return page, nil
}

// EmitInvalidRead records an authenticated read attempt that failed query
// validation (CC7.2): the request never reached the session store, but the
// rejected attempt is part of the read trail.
func (s *Service) EmitInvalidRead(ctx context.Context, user, sessionID string) {
	s.emitRead(ctx, user, sessionID, time.Time{}, inventory.StateUnavailable, 0, false)
}

// EmitReadOutcome records the final HTTP outcome of a console transcript
// read when the handler owns the audit boundary
// (projection.WithAuditBoundary, #2825): the handler is the only emitter,
// so the audited result_state always matches the served wire state —
// including the over-budget 503 downgrade (#2903 adversarial finding A3).
func (s *Service) EmitReadOutcome(ctx context.Context, user, sessionID string, after time.Time, state inventory.State, count int, truncated bool) {
	s.emitRead(ctx, user, sessionID, after, state, count, truncated)
}

// emitReadIfUnowned emits the read audit unless the handler marked the
// request as handler-audited (audit boundary): with the boundary set, the
// handler emits exactly one event for the final HTTP outcome instead.
func (s *Service) emitReadIfUnowned(ctx context.Context, user, sessionID string, after time.Time, state inventory.State, count int, truncated bool) {
	if projection.AuditBoundaryRequested(ctx) {
		return
	}
	s.emitRead(ctx, user, sessionID, after, state, count, truncated)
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
	sum := sha256.Sum256([]byte(fingerprintDomain + sessionID))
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
// (invocation_id, timestamp) tie-group, in append order, with nil part
// slots consuming a sequence (matching the live bridge's index-based
// numbering). Internal ADK event IDs, state deltas, branch and
// isolation-scope never cross the wire; events with no content contribute
// no parts and consume no sequence.
func projectPage(sessionID string, events []adksession.Event, seqOffsets map[string]int, truncated bool) Page {
	projected := make([]Event, 0, len(events))
	sequences := make(map[string]int)
	for _, evt := range events {
		if evt.Content == nil {
			continue
		}
		key := evt.InvocationID + "\x1f" + strconv.FormatInt(evt.Timestamp.UTC().UnixNano(), 10)
		for _, part := range evt.Content.Parts {
			if part == nil {
				// A nil slot consumes a sequence, matching the live
				// bridge's index-based numbering (partIndexOf over the
				// full part slice) and GetTranscript's eventPartCount
				// offset basis (len(Parts), nils included), so a
				// nil-bearing tie group keeps one message_id across
				// tail sizes (#2908 CodeRabbit nil-part fix).
				sequences[key]++
				continue
			}
			// seqOffsets carries the live bridge's group-base for tie
			// groups whose earlier events the tail window dropped, so a
			// cut tie group keeps the live numbering at every tail size
			// (#2908 CodeRabbit round-3). A nil map reads as 0.
			seq := seqOffsets[key] + sequences[key]
			sequences[key]++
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

// getApprovalRequestTool is the approval-read tool whose stored response
// carries the full approval card payload (workflow, parameters, actions,
// evidence, review_token). The transcript contract is reference-only for
// approvals (RAR-08, NAV-04): its response NEVER rides the ToolResult
// payload — the tool_call renders by name and the decision event's
// approval_ref marker is the durable reference (CodeRabbit 5037493508).
const getApprovalRequestTool = "kubernaut_get_approval_request"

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
		projected.Payload = &Payload{ToolName: part.FunctionCall.Name, ToolArgs: redactArgsMap(part.FunctionCall.Args)}
	case part.FunctionResponse != nil:
		projected.Kind = KindToolResult
		projected.Text = part.FunctionResponse.Name
		// Reference-only approval tools (CodeRabbit 5037493508): the
		// stored kubernaut_get_approval_request response carries the
		// workflow, parameters, recommended actions, evidence and
		// review_token — the approval payload and its action surface
		// NEVER ride the transcript (RAR-08, NAV-04, BR-INTERACTIVE-013
		// SC-5). The tool call renders by name only; the durable
		// approval_ref marker on the decision event is the reference.
		if part.FunctionResponse.Name == getApprovalRequestTool {
			break
		}
		// The pinned schema types tool_result as oneOf [string, object].
		// The ADK shape is map[string]any (always a JSON object); a nil
		// response would serialize as null and fail the console adapter's
		// validation, so only a non-nil response rides the payload (the
		// degraded text rendering still covers it).
		if part.FunctionResponse.Response != nil {
			projected.Payload = &Payload{
				ToolName:   part.FunctionResponse.Name,
				ToolResult: redactPayloadStrings(part.FunctionResponse.Response),
			}
		}
	case part.Thought:
		projected.Kind = KindReasoning
	}
	// Live-parity redaction (#2903 CodeRabbit review, security MAJOR; #2908
	// round-3): every live bridge text emission strips control characters
	// and passes security.RedactText/RedactJSONPayload (sanitizeTextWithLimit
	// / sanitizeStructuredText, event_bridge.go) before reaching the client;
	// the replay projection applies the same passes so the authorized owner
	// never receives stored text the live stream had redacted or normalized
	// — including a credential split by a control character
	// ("Bearer\x00 <token>"). Whole-text parts take RedactJSONPayload to
	// match the live structured path's value-by-value redaction; plain-text
	// parts fall back to the raw pass inside it. The live path's length
	// budget is the only part deliberately NOT mirrored: serving the full
	// durable text is the read's parity goal.
	projected.Text = security.RedactJSONPayload(stripControlChars(projected.Text))
	return projected
}

// stripControlChars mirrors the live bridge's control-character
// normalization (sanitizeStructuredText, event_bridge.go; that package
// cannot be imported here — import cycle via sessiontranscript.MessageID).
// \n and \t are the two control runes both paths keep.
func stripControlChars(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, text)
}

// redactArgsMap applies the payload redaction pass to a tool args map,
// preserving nil. KEYS are normalized exactly like values (ocr-gate
// round-10): a credential or control-character payload stored as a map
// key must not ride through raw while the same content in a value is
// redacted — key/value parity is the invariant the live/replay redaction
// contract states. Redaction is lossy: distinct keys that normalize to
// the same string collapse to one entry (last wins), which is the same
// lossiness the value path already has for repeated redacted text.
func redactArgsMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, val := range m {
		out[redactPayloadText(k)] = redactPayloadStrings(val)
	}
	return out
}

// redactPayloadStrings applies the same control-character normalization
// and secret-redaction pass as the text path to every string — keys AND
// values (ocr-gate round-10) — inside a replayed tool payload. JSON-shaped containers (map[string]any, []any)
// walk the fast paths; named byte-slice types (json.RawMessage and kin)
// are treated as text payloads; every other composite written by tool
// code without a JSON round-trip — native maps/slices, structs, pointers,
// named types — is normalized through a JSON round-trip and walked, so no
// composite shape passes through unredacted (OCR round-4). Typed nil
// containers keep marshaling as null (the round-trip preserves them).
// The live stream never ships raw function call/response content
// (part_converter summarizes or suppresses it), so the replay must not
// hand the owner stored tool I/O text the live stream would have
// redacted (#2908 OCR gate). Identifiers that do not match a credential
// shape survive verbatim, so console matching keys are safe.
func redactPayloadStrings(raw any) any {
	if out, handled := redactFastPath(raw); handled {
		return out
	}

	rv := reflect.ValueOf(raw)
	// Named string types (type Text string) are text payloads exactly like
	// plain strings — redacted as such (including the base64 check), never
	// passed through verbatim.
	if rv.Kind() == reflect.String {
		return redactPayloadText(rv.String())
	}
	if out, handled := redactByteShapedValue(rv); handled {
		return out
	}
	switch rv.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map, reflect.Struct, reflect.Ptr:
		return redactViaJSONRoundTrip(raw, rv)
	default:
		// Scalars and nil pass through unchanged.
		return raw
	}
}

// redactFastPath handles the JSON-shaped containers and scalars the walk
// hits most often; the second return is false for everything else (the
// reflect-based paths in redactPayloadStrings take over).
func redactFastPath(raw any) (any, bool) {
	switch v := raw.(type) {
	case string:
		return redactPayloadText(v), true
	case []byte:
		if v == nil {
			return nil, true
		}
		// Same handling as redactByteShapedValue (named byte-slice
		// types): JSON content keeps its inlined raw-JSON shape,
		// UTF-8 text degrades to a redacted string, binary content
		// returns unchanged (handled=true) — the wire serializer
		// base64-encodes it exactly as stored (OCR round-4 parity; no
		// fallthrough to the reflect path that would re-scan it).
		if !utf8.Valid(v) {
			return raw, true
		}
		out, _ := redactByteText(v)
		return out, true
	case map[string]any:
		if v == nil {
			return v, true
		}
		return redactArgsMap(v), true
	case json.Number:
		// A number literal is not credential text; keep it exactly (the
		// normalizeJSONNumbers out-of-range fallback relies on this).
		return v, true
	case []any:
		if v == nil {
			return nil, true
		}
		out := make([]any, 0, len(v))
		for _, val := range v {
			out = append(out, redactPayloadStrings(val))
		}
		return out, true
	}
	return nil, false
}

// redactPayloadText applies the replay redaction pass to one text payload or
// string value: control-character stripping, secret redaction, and the base64
// check (a base64 string whose DECODED text carries a redactable pattern —
// e.g. a Marshal-encoded byte secret riding a fast-path string — is replaced
// by the redacted decoded text; secret-free base64 survives verbatim, so
// plain base64-shaped identifiers are untouched). RedactJSONPayload gives
// JSON-shaped text value-by-value redaction; plain text falls back to the raw
// pass inside it.
func redactPayloadText(text string) string {
	stripped := stripControlChars(text)
	if redacted, replaced := redactBase64EncodedText(stripped); replaced {
		return redacted
	}
	return security.RedactJSONPayload(stripped)
}

// redactByteShapedValue treats byte-shaped values (named byte-slice types
// like json.RawMessage, and fixed-size byte arrays) as text payloads
// redacted as such — never left for json.Marshal to base64-encode.
//
// Valid-UTF-8 content that parses as JSON (RawMessage's normal state) is
// redacted and returned as json.RawMessage, preserving the inlined-JSON
// wire shape (a redacted raw object stays a raw object, never an escaped
// string). Valid-UTF-8 non-JSON text is redacted as a plain string.
// Non-UTF-8 binary payloads (hashes, signature bytes) return handled=false:
// the caller's JSON round-trip serializes them exactly as the wire
// serializer would (base64 for named byte slices) — binary content carries
// no credential patterns to match. Typed nils keep marshaling as null.
func redactByteShapedValue(rv reflect.Value) (any, bool) {
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, false
	}
	if rv.Type().Elem().Kind() != reflect.Uint8 {
		return nil, false
	}
	if rv.Kind() == reflect.Slice {
		if rv.IsNil() {
			return nil, true
		}
		out, handled := redactByteText(rv.Bytes())
		return out, handled
	}
	b := make([]byte, rv.Len())
	for i := range b {
		b[i] = byte(rv.Index(i).Uint())
	}
	out, handled := redactByteText(b)
	return out, handled
}

// redactByteText redacts one byte-shaped payload's text form. JSON-shaped
// content keeps its raw-JSON wire shape (returned as json.RawMessage) when
// the redacted output is still valid JSON — a redaction that breaks JSON
// validity degrades to a redacted plain string rather than emitting
// malformed raw JSON; other UTF-8 text degrades to a redacted plain
// string; non-UTF-8 binary is reported unhandled so the caller's
// round-trip preserves it.
func redactByteText(b []byte) (any, bool) {
	if !utf8.Valid(b) {
		return nil, false
	}
	redacted := redactPayloadText(string(b))
	if json.Valid(b) && json.Valid([]byte(redacted)) {
		// Raw JSON: keep the inlined shape (a redacted raw object stays
		// raw, never an escaped string).
		return json.RawMessage(redacted), true
	}
	return redacted, true
}

// redactViaJSONRoundTrip normalizes a composite the fast paths do not
// cover (native maps/slices, structs, pointers, named types) through a
// JSON round-trip — preserving json tags and null for typed nils — then
// walks the decoded containers. Numbers decode with UseNumber and are
// normalized back to int64/float64 so large integers never lose precision
// (OCR round-4). Strings inside the decoded structure additionally get a
// base64 check: json.Marshal base64-encodes any byte-shaped value nested
// inside a composite (a struct field, a typed map value), and RedactText
// cannot pattern-match the encoded form — a base64 string whose DECODED
// text contains a redactable pattern is replaced by the redacted decoded
// text (degrading to text beats leaking a decodable secret). Marshal or
// decode failures pass the original through: the wire serializer would
// face the same value.
func redactViaJSONRoundTrip(raw any, rv reflect.Value) any {
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Map || rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return raw
	}
	if decoded == nil {
		return nil
	}
	return redactPayloadStrings(normalizeJSONNumbers(decoded))
}

// normalizeJSONNumbers walks a UseNumber-decoded value and converts every
// json.Number back to its natural Go type: int64 when it parses exactly,
// float64 otherwise. This preserves large-integer payloads (snowflake IDs)
// that a plain json.Unmarshal into any would corrupt via float64.
func normalizeJSONNumbers(raw any) any {
	switch v := raw.(type) {
	case json.Number:
		if i, err := strconv.ParseInt(v.String(), 10, 64); err == nil {
			return i
		}
		if u, err := strconv.ParseUint(v.String(), 10, 64); err == nil {
			return u
		}
		f, err := v.Float64()
		if err != nil {
			// Outside every numeric range (e.g. an extreme exponent
			// literal): keep the json.Number — it marshals as its exact
			// numeric literal, preserving the wire type.
			return v
		}
		return f
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			out[k] = normalizeJSONNumbers(val)
		}
		return out
	case []any:
		out := make([]any, 0, len(v))
		for _, val := range v {
			out = append(out, normalizeJSONNumbers(val))
		}
		return out
	case string:
		// Strings pass through untouched here: redactPayloadText (reached
		// via redactPayloadStrings -> redactFastPath on the walk back up)
		// is the single redaction point and performs the base64-decode
		// check itself — duplicating it here would double the up-to-four
		// decode attempts per string on the request path (ocr-gate
		// round-17).
		return v
	default:
		return raw
	}
}

// maxBase64RedactDecode is the absolute length cap above which a
// non-JSON string skips the base64-decode redaction check entirely
// (ocr-gate round-16): credential-shaped base64 (bearer tokens, JWTs) is
// far below this bound, while multi-KB hex digests and log blobs would
// otherwise burn up to four full decode attempts per replayed read.
const maxBase64RedactDecode = 4096

// redactBase64EncodedText checks whether a round-trip-produced string is
// base64 whose decoded text carries a redactable pattern; if so it returns
// the redacted decoded text (and true). Non-base64 or secret-free values
// return false so the caller keeps the original.
func redactBase64EncodedText(s string) (string, bool) {
	// Guard: entire JSON documents (json.RawMessage payloads) reach this
	// function via redactByteText -> redactPayloadText; decoding
	// multi-KB documents as base64 is wasteful and never matches a
	// credential pattern. Scope the length guard to VALID JSON only
	// (ocr-gate round-12): a credential-shaped base64 string can be long
	// (a ~800-char JWT) and is never a JSON document, so it must still
	// be decoded and redacted — the flat length cap let such secrets
	// ride through verbatim. A non-JSON absolute cap above any plausible
	// credential (ocr-gate round-16): multi-KB hex digests or log blobs
	// would otherwise burn up to four full decode attempts per string per
	// replayed read — and a pure-alphanumeric string with length % 4 == 0
	// decodes on the first attempt, allocating 3/4 the input size.
	if len(s) > maxBase64RedactDecode {
		return "", false
	}
	if len(s) > 512 && json.Valid([]byte(s)) {
		return "", false
	}
	// Try the standard alphabet (padded and raw) then the URL-safe
	// alphabet (padded and raw) — URL-safe encoding is common for JWT
	// segments and token payloads (OCR round-4).
	var decoded []byte
	var err error
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		decoded, err = enc.DecodeString(s)
		if err == nil {
			break
		}
	}
	if err != nil {
		return "", false
	}
	if !utf8.Valid(decoded) {
		return "", false
	}
	text := string(decoded)
	stripped := stripControlChars(text)
	// The decoded text is ONE value: redact it raw. Its own JSON interior is
	// a double-encoded residual (documented on RedactJSONPayload), and the
	// verbatim-survival check below requires a no-reorder pass.
	redacted := security.RedactText(stripped)
	// Compare against the STRIPPED text: control characters alone must
	// not trigger a replacement (only a genuine redaction does), and the
	// returned value is the fully normalized redacted text.
	if redacted != stripped {
		return redacted, true
	}
	return "", false
}

// projectDecision maps the stored present_decision function-call args onto
// the typed decision payload. approval_ref is the durable lightweight
// reference marker derived from the stored rr_id (#2903 gap 2): the
// approval card, its payload and its action surface never ride the
// transcript (RAR-08, NAV-04).
//
// The args carry TWO shapes (#2903 CodeRabbit review): JSON-decoded model
// output (causal_chain []any, tool_calls_count float64) and the grounding
// guard's native backfill (canonicalGroundedRCA writes rca.CausalChain as
// []string and rca.TotalToolCalls as int — agent/phase_guard.go). Both are
// accepted; anything else is skipped, never a raw pass-through (SI-10).
func projectDecision(args map[string]any) *Payload {
	payload := &Payload{}
	if rca, ok := args["rca"].(map[string]any); ok {
		payload.CausalChain = projectCausalChain(rca["causal_chain"])
		payload.ToolCallsCount = projectCount(rca["tool_calls_count"])
	}
	payload.WorkflowOptions = projectWorkflowOptions(args["options"])
	if rrID, ok := args["rr_id"].(string); ok {
		payload.ApprovalRef = rrID
	}
	return payload
}

// projectCausalChain extracts the recorded causal-chain entries from either
// stored shape; non-string entries are skipped (SI-10).
func projectCausalChain(raw any) []string {
	switch chain := raw.(type) {
	case []string:
		entries := make([]string, 0, len(chain))
		for _, entry := range chain {
			// Defense-in-depth beyond the live stream: the live decision
			// artifact path does not redact causal_chain (EmitArtifact's
			// data map bypasses sanitizeStructuredText), so the replay's
			// redaction here is stricter than live — deliberately, per the
			// #2908 round-3 finding. Same normalization + redaction passes
			// as the text path.
			entries = append(entries, security.RedactText(stripControlChars(entry)))
		}
		return entries
	case []any:
		entries := make([]string, 0, len(chain))
		for _, entry := range chain {
			if s, ok := entry.(string); ok {
				entries = append(entries, security.RedactText(stripControlChars(s)))
			}
		}
		return entries
	default:
		return nil
	}
}

// projectCount extracts the recorded tool-call count from either stored
// shape: the grounding guard's native int or the JSON-decoded float64.
// Model-emitted JSON is untrusted input (SI-10): a huge or negative
// literal is clamped into [0, maxProjectedCount] instead of wrapping to a
// nonsense int (ocr-gate round-11). The field is informational and
// omitted when 0.
const maxProjectedCount = 1 << 24 // ~16.7M: far beyond any real tool-call count

func projectCount(raw any) int {
	var count float64
	switch c := raw.(type) {
	case int:
		count = float64(c)
	case int64:
		count = float64(c)
	case float64:
		count = c
	default:
		return 0
	}
	if count < 0 {
		count = 0
	}
	if count > maxProjectedCount {
		count = maxProjectedCount
	}
	return int(count)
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
			// Defense-in-depth beyond the live stream (see
			// projectCausalChain): descriptions are model-composed free
			// text replayed to the owner. The option name is deliberately
			// NOT redacted: it is an identifier the console matches, like
			// approval_ref.
			projectedOption.Description = security.RedactText(stripControlChars(s))
		}
		if c, ok := option["confidence"].(float64); ok {
			confidence := c
			projectedOption.Confidence = &confidence
		}
		projected = append(projected, projectedOption)
	}
	return projected
}
