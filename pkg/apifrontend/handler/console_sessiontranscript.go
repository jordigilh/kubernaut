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

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// Console session-transcript as-of read route (#2903,
// BR-INTERACTIVE-013). GET only (AU-9): the method-pattern mux rejects
// POST/PUT/DELETE with its automatic 405; HEAD matches the "GET" pattern
// (Go 1.22 semantics) and is rejected in-handler with the same 405 shape
// plus an explicit Allow header (ocr-gate round-9).
const consoleSessionTranscriptPathPattern = "/api/v1/console/sessions/{sessionID}/events"

// maxSessionTranscriptResponseBytes is the serialized-response safety guard
// for the transcript page, mirroring the audit lifecycle guard: model text
// and user messages are stored untrimmed, so an over-budget projection
// fails closed unavailable (retryable with a smaller tail) instead of
// becoming an oversized 200.
const maxSessionTranscriptResponseBytes int64 = 2 << 20

// ConsoleSessionTranscriptHandler serves the authenticated, read-only
// Console session-transcript as-of read (#2903, BR-INTERACTIVE-013).
type ConsoleSessionTranscriptHandler struct {
	service *sessiontranscript.Service
	logger  logr.Logger
}

// NewConsoleSessionTranscriptHandler constructs the Console
// session-transcript read handler. A nil service is a valid construction —
// every read fails closed state-only unavailable, never a local fallback.
func NewConsoleSessionTranscriptHandler(service *sessiontranscript.Service, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsoleSessionTranscriptHandler{service: service, logger: logger.WithName("console-session-transcript")}
}

func (h *ConsoleSessionTranscriptHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		// ocr-gate round-9: Go 1.22 method patterns match HEAD to "GET"
		// routes, so HEAD reaches this in-handler 405 rather than the
		// mux's automatic one. Set Allow explicitly (RFC 9110 §10.2.3)
		// so every non-GET probe gets the same 405 shape.
		w.Header().Set("Allow", http.MethodGet)
		h.writeProblem(w, r, http.StatusMethodNotAllowed, "Method Not Allowed", "the session transcript read is read-only")
		return
	}
	user := auth.UserIdentityFromContext(r.Context())
	if user == nil {
		h.writeProblem(w, r, http.StatusUnauthorized, "Unauthorized", "authentication required")
		return
	}
	// The narrow grant is human-only (AC-6): service accounts never read a
	// user's transcript, fail closed forbidden before the store is queried.
	// The rejection is audited with whatever attribution the request carried
	// (path session ID, lenient after marker) so the denied access is part
	// of the read trail (CC7.2) without parsing the full query.
	if user.IsServiceAccount {
		h.emitOutcome(r, user.Username, r.PathValue("sessionID"), lenientAfter(r), inventory.StateForbidden, 0, false)
		h.writeState(w, r, inventory.StateForbidden)
		return
	}
	if h.service == nil {
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}
	// Handler-owned audit boundary (#2825 projection.WithAuditBoundary,
	// #2903 adversarial finding A3): Service.Read skips its internal
	// emission and this handler emits exactly one event for the FINAL HTTP
	// outcome, so the audited result_state always matches the served wire
	// state — including the over-budget 503 downgrade.
	ctx := projection.WithAuditBoundary(r.Context())

	sessionID := r.PathValue("sessionID")
	query, err := parseSessionTranscriptQuery(r, sessionID)
	if err != nil {
		// CC7.2: an authenticated read attempt rejected by query validation
		// is still part of the read trail.
		h.service.EmitInvalidRead(ctx, user.Username, sessionID)
		h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid session transcript query")
		return
	}

	page, err := h.service.Read(ctx, user.Username, user.Groups, query)
	if err != nil {
		if errors.Is(err, sessiontranscript.ErrInvalidQuery) {
			h.service.EmitInvalidRead(ctx, user.Username, sessionID)
			h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid session transcript query")
			return
		}
		state := sessiontranscript.StateOf(err)
		h.emitOutcome(r, user.Username, sessionID, query.After, state, 0, false)
		h.writeReadError(w, r, err)
		return
	}
	h.writePage(w, r, user.Username, sessionID, query.After, page)
}

// emitOutcome records the final HTTP outcome of one transcript read
// (handler-owned audit boundary; AU-2/AU-3): exactly one attributed event
// per request, matching the served wire state.
func (h *ConsoleSessionTranscriptHandler) emitOutcome(r *http.Request, user, sessionID string, after time.Time, state inventory.State, count int, truncated bool) {
	if h.service == nil {
		return
	}
	h.service.EmitReadOutcome(r.Context(), user, sessionID, after, state, count, truncated)
}

// parseSessionTranscriptQuery validates the bounded query surface (SI-10,
// #2825 conventions, #2950 cursor): exactly after, tail and cursor are
// accepted, each at most once, never silently. A supplied-but-empty value
// is a malformed request, never an omitted filter; a malformed raw query
// encoding is a 400. The session ID path segment shares the service
// validator so every caller holds one contract.
func parseSessionTranscriptQuery(r *http.Request, sessionID string) (sessiontranscript.Query, error) {
	// URL.Query() silently drops undecodable pairs; parsing the raw query
	// rejects malformed encodings (e.g. ?after=%ZZ) instead of accepting a
	// request whose real content was discarded (#2825 D1).
	values, parseErr := url.ParseQuery(r.URL.RawQuery)
	if parseErr != nil {
		parseErr = fmt.Errorf("%w: malformed query encoding", sessiontranscript.ErrInvalidQuery)
	}
	allowed := map[string]bool{"after": true, "tail": true, "cursor": true}
	query := sessiontranscript.Query{}
	for key, items := range values {
		if !allowed[key] || len(items) != 1 {
			return query, fmt.Errorf("%w: unsupported or duplicated query parameter %q", sessiontranscript.ErrInvalidQuery, key)
		}
	}
	// A SUPPLIED key with an empty value is a malformed request, not an
	// "omitted" filter (#2825 D2); only genuinely absent keys keep defaults.
	if raw, present := values["after"]; present {
		parsed, err := parseSuppliedAfter(raw[0])
		if err != nil {
			return query, err
		}
		query.After = parsed
	}
	if raw, present := values["tail"]; present {
		tail, err := parseSuppliedTail(raw[0])
		if err != nil {
			return query, err
		}
		query.Tail = tail
	}
	if raw, present := values["cursor"]; present {
		if raw[0] == "" {
			return query, fmt.Errorf("%w: cursor must not be empty when supplied", sessiontranscript.ErrInvalidQuery)
		}
		// Shape validation lives in the service validator (one contract for
		// every caller); the value rides the query verbatim.
		query.Cursor = raw[0]
	}
	if parseErr != nil {
		return query, parseErr
	}
	// Full validation (session ID charset/bounds, effective tail) lives in
	// the service so every caller shares one contract.
	validated, err := sessiontranscript.ValidateQuery(sessiontranscript.Query{
		SessionID: sessionID,
		After:     query.After,
		Tail:      query.Tail,
		Cursor:    query.Cursor,
	})
	if err != nil {
		return query, err
	}
	return validated, nil
}

// parseSuppliedAfter parses one supplied after value: empty is a
// malformed request, never an omitted filter (#2825 D2).
func parseSuppliedAfter(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, fmt.Errorf("%w: after must not be empty when supplied", sessiontranscript.ErrInvalidQuery)
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: after must be an RFC3339 timestamp", sessiontranscript.ErrInvalidQuery)
	}
	return parsed, nil
}

// parseSuppliedTail parses one supplied tail value: empty or non-integer
// is a malformed request; the window bound is enforced against the
// service's maximum.
func parseSuppliedTail(raw string) (int, error) {
	if raw == "" {
		return 0, fmt.Errorf("%w: tail must be an integer", sessiontranscript.ErrInvalidQuery)
	}
	tail, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: tail must be an integer", sessiontranscript.ErrInvalidQuery)
	}
	if tail < 1 || tail > sessiontranscript.MaxTailLimit {
		return 0, fmt.Errorf("%w: tail must be between 1 and %d", sessiontranscript.ErrInvalidQuery, sessiontranscript.MaxTailLimit)
	}
	return tail, nil
}

// lenientAfter extracts a valid after marker for attribution-only audit
// paths (the SA denial runs before full query parsing): a malformed or
// absent marker audits as no floor rather than rejecting the audit.
func lenientAfter(r *http.Request) time.Time {
	if raw := r.URL.Query().Get("after"); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func (h *ConsoleSessionTranscriptHandler) writeReadError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, sessiontranscript.ErrInvalidQuery) {
		h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid session transcript query")
		return
	}
	switch sessiontranscript.StateOf(err) {
	case inventory.StateForbidden:
		// Fail-closed forbidden: capability denied, service account, or a
		// caller that is not the session's owning user. Never another
		// user's transcript and never a hint about who the owner is.
		h.writeState(w, r, inventory.StateForbidden)
	case inventory.StateNotFound:
		// Fail-closed not-found: unknown session, never created, lost to a
		// restart of the process-bound store, or deleted by terminal
		// retention. Never an empty page.
		h.writeState(w, r, inventory.StateNotFound)
	default:
		if h.logger.GetSink() != nil {
			h.logger.Error(err, "Console session transcript read failed")
		}
		h.writeState(w, r, inventory.StateUnavailable)
	}
}

func (h *ConsoleSessionTranscriptHandler) writePage(w http.ResponseWriter, r *http.Request, user, sessionID string, after time.Time, page sessiontranscript.Page) {
	truncated := page.Completeness == sessiontranscript.CompletenessTruncated
	body, err := json.Marshal(page)
	if err != nil {
		h.logger.Error(err, "encode Console session transcript response")
		h.emitOutcome(r, user, sessionID, after, inventory.StateUnavailable, 0, false)
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}
	if int64(len(body)) > maxSessionTranscriptResponseBytes {
		// Retryable with a smaller tail (documented in the pinned spec's
		// 503 description); fail closed, never an oversized 200. The audit
		// outcome is the SERVED state (unavailable) with ZERO served
		// events and truncated=false — the client received an envelope,
		// not a page, so recording the projection's truncation would
		// describe a page that was never served (#2903 finding A3 +
		// CodeRabbit: the audit reflects the served outcome, not the
		// source outcome; ocr-gate round-13: the service log already
		// carries the projection-level truncation for operators).
		h.logger.Error(fmt.Errorf("serialized Console session transcript response exceeds provisional response budget"), "reject Console session transcript response", "bytes", len(body))
		h.emitOutcome(r, user, sessionID, after, inventory.StateUnavailable, 0, false)
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}
	h.emitOutcome(r, user, sessionID, after, page.State, len(page.Events), truncated)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		h.logger.Error(err, "write Console session transcript response")
	}
}

func (h *ConsoleSessionTranscriptHandler) writeState(w http.ResponseWriter, r *http.Request, state inventory.State) {
	status := http.StatusServiceUnavailable
	message := "Console session transcript read unavailable"
	//nolint:exhaustive // the unhandled states share the fail-safe 503 default
	switch state {
	case inventory.StateForbidden:
		status = http.StatusForbidden
		message = "session transcript read denied"
	case inventory.StateNotFound:
		status = http.StatusNotFound
		message = "no session transcript found for the session id"
	}
	body, err := json.Marshal(consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	})
	if err != nil {
		h.logger.Error(err, "encode Console session transcript state response", "state", state)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		h.logger.Error(err, "write Console session transcript state response", "state", state)
	}
}

func (h *ConsoleSessionTranscriptHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	writeConsoleProblem(w, r, status, title, detail)
}
