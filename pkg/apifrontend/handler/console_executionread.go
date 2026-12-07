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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/httputil"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	// consoleExecutionListPath is the list route.
	consoleExecutionListPath = "/api/v1/console/executions"
	// consoleExecutionResponseBytes is the provisional serialized-response
	// safety guard, matching the workflowread budget.
	consoleExecutionResponseBytes = 2 << 20
)

// ConsoleExecutionReadHandler serves the authenticated, same-origin
// Console execution-history and verification/outcome read routes (Issue
// #2766, BR-API-021, DD-AF-020).
//
// Route shape note (#2763 round-3 finding 8): literal "." / ".." path
// segments never reach this handler — http.ServeMux normalizes them with
// a 301 redirect before dispatch. Percent-encoded dot segments (%2E) DO
// reach the handler and are rejected with 400 by
// executionread.ValidateExecutionID; names containing dots stay valid.
type ConsoleExecutionReadHandler struct {
	service *executionread.Service
	logger  logr.Logger
}

// NewConsoleExecutionReadHandler constructs the three Console
// execution-history read operations.
func NewConsoleExecutionReadHandler(service *executionread.Service, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsoleExecutionReadHandler{service: service, logger: logger.WithName("console-execution-read")}
}

func (h *ConsoleExecutionReadHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// GET-only contract (AU-9): the Go method-pattern mux matches HEAD
	// for GET patterns, so an explicit guard is required — a HEAD request
	// must never perform the projection read (CodeRabbit #2776).
	if r.Method != http.MethodGet {
		h.writeProblem(w, r, http.StatusMethodNotAllowed, "Method Not Allowed", "Console execution reads are GET-only")
		return
	}
	user := auth.UserIdentityFromContext(r.Context())
	if user == nil {
		h.writeProblem(w, r, http.StatusUnauthorized, "Unauthorized", "authentication required")
		return
	}
	if h.service == nil {
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}

	executionID := r.PathValue("executionID")
	eventType := consoleExecutionReadEventType(r.URL.Path, executionID)
	state := inventory.StateUnavailable
	filters := executionread.Filters{}
	ctx := policyread.WithAuditBoundary(r.Context())
	ctx = policyread.WithRequestID(ctx, requestid.FromContext(r.Context()))
	r = r.WithContext(ctx)
	defer func() {
		if eventType != "" {
			h.service.EmitReadAudit(ctx, user, eventType, filters, executionID, state)
		}
	}()

	switch {
	case r.URL.Path == consoleExecutionListPath:
		parsed, err := parseExecutionListFilters(r)
		if err != nil {
			state = h.writeInvalidQuery(w, r)
			return
		}
		filters = parsed
		state = h.serveExecutionList(w, r, user, filters)
	case executionID != "" && isExecutionVerificationRoute(r.URL.Path, executionID):
		if err := rejectAnyExecutionQueryParam(r); err != nil {
			state = h.writeInvalidQuery(w, r)
			return
		}
		state = h.serveExecutionVerification(w, r, user, executionID)
	case executionID != "":
		if err := rejectAnyExecutionQueryParam(r); err != nil {
			state = h.writeInvalidQuery(w, r)
			return
		}
		state = h.serveExecutionGet(w, r, user, executionID)
	default:
		h.writeProblem(w, r, http.StatusNotFound, "Not Found", "Console execution route not found")
	}
}

func (h *ConsoleExecutionReadHandler) serveExecutionList(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, filters executionread.Filters) inventory.State {
	result, err := h.service.ListExecutions(r.Context(), user, filters)
	if err != nil {
		return h.writeServiceError(w, r, err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

func (h *ConsoleExecutionReadHandler) serveExecutionGet(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, executionID string) inventory.State {
	result, err := h.service.GetExecution(r.Context(), user, executionID)
	if err != nil {
		if errors.Is(err, executionread.ErrInvalidExecutionID) {
			h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid execution id")
			return inventory.StateUnavailable
		}
		return h.writeServiceError(w, r, err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

func (h *ConsoleExecutionReadHandler) serveExecutionVerification(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, executionID string) inventory.State {
	result, err := h.service.GetVerification(r.Context(), user, executionID)
	if err != nil {
		if errors.Is(err, executionread.ErrInvalidExecutionID) {
			h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid execution id")
			return inventory.StateUnavailable
		}
		return h.writeServiceError(w, r, err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

// parseExecutionListFilters accepts only the v1 server-side filters
// (workflowId, limit, cursor). Any other query parameter is a 400,
// mirroring the policyread/workflowread closed-query contract (SI-10).
func parseExecutionListFilters(r *http.Request) (executionread.Filters, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		// URL.Query() silently drops undecodable pairs; parsing the raw
		// query rejects malformed encodings instead of accepting a request
		// whose real content was discarded (CodeRabbit #2752).
		return executionread.Filters{}, fmt.Errorf("%w: malformed query encoding", executionread.ErrInvalidQuery)
	}
	allowed := map[string]bool{"workflowId": true, "limit": true, "cursor": true}
	for key, items := range values {
		if !allowed[key] || len(items) != 1 {
			return executionread.Filters{}, fmt.Errorf("%w: unsupported or duplicated query parameter", executionread.ErrInvalidQuery)
		}
	}
	filters := executionread.Filters{
		WorkflowID: values.Get("workflowId"),
		Cursor:     values.Get("cursor"),
	}
	// A SUPPLIED key with an empty value is a malformed request, not an
	// omitted filter (#2763 round-3 finding 9); only genuinely absent
	// keys keep their defaults.
	for _, key := range []string{"workflowId", "cursor"} {
		if supplied, present := values[key]; present && supplied[0] == "" {
			return executionread.Filters{}, fmt.Errorf("%w: %s must not be empty when supplied", executionread.ErrInvalidQuery, key)
		}
	}
	if rawLimit, present := values["limit"]; present {
		// Presence, not emptiness, decides: an explicitly requested empty
		// limit (?limit=) is a malformed request, not "use the default"
		// (#2763 re-review finding 4). Duplicated values were already
		// rejected by the closed query-parameter set above.
		if rawLimit[0] == "" {
			return executionread.Filters{}, fmt.Errorf("%w: limit must be an integer", executionread.ErrInvalidQuery)
		}
		limit, err := strconv.Atoi(rawLimit[0])
		if err != nil {
			return executionread.Filters{}, fmt.Errorf("%w: limit must be an integer", executionread.ErrInvalidQuery)
		}
		if limit < 1 || limit > executionread.MaxLimit {
			// An explicitly requested limit of zero or a negative value is
			// a malformed request, not "use the default" (SI-10).
			return executionread.Filters{}, fmt.Errorf("%w: limit must be between 1 and %d", executionread.ErrInvalidQuery, executionread.MaxLimit)
		}
		filters.Limit = limit
	}
	return filters, nil
}

// rejectAnyExecutionQueryParam enforces the exact-read routes' closed,
// empty query parameter set.
func rejectAnyExecutionQueryParam(r *http.Request) error {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return fmt.Errorf("%w: malformed query encoding", executionread.ErrInvalidQuery)
	}
	for key := range values {
		return fmt.Errorf("%w: exact execution reads accept no query parameters (unknown %q)", executionread.ErrInvalidQuery, key)
	}
	return nil
}

// writeServiceError writes the fail-closed state envelope and returns the
// FINAL wire state: a failed response write (encoding, budget, socket)
// downgrades the reported state to unavailable so the deferred audit
// records what the caller actually received, not what was intended
// (CodeRabbit #2776).
func (h *ConsoleExecutionReadHandler) writeServiceError(w http.ResponseWriter, r *http.Request, err error) inventory.State {
	if errors.Is(err, executionread.ErrInvalidQuery) {
		h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console execution query")
		return inventory.StateUnavailable
	}
	state := policyread.StateOf(err)
	if state == "" {
		state = inventory.StateUnavailable
	}
	if status := executionReadStatus(state); status >= http.StatusInternalServerError {
		h.logger.Error(err, "Console execution projection read failed", "state", state)
	}
	return h.writeState(w, r, state)
}

func (h *ConsoleExecutionReadHandler) writeInvalidQuery(w http.ResponseWriter, r *http.Request) inventory.State {
	h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console execution query")
	return inventory.StateUnavailable
}

func (h *ConsoleExecutionReadHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	httpProblem := &httputil.ProblemDetail{
		Type:      "about:blank",
		Title:     title,
		Status:    status,
		Detail:    detail,
		RequestID: requestid.FromContext(r.Context()),
	}
	httputil.WriteProblemFull(w, httpProblem)
}

// writeState writes the state-only envelope and returns the final wire
// state (a failed write reports unavailable).
func (h *ConsoleExecutionReadHandler) writeState(w http.ResponseWriter, r *http.Request, state inventory.State) inventory.State {
	return h.writeJSON(w, r, executionReadStatus(state), consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: executionReadMessage(state),
	}, state)
}

func (h *ConsoleExecutionReadHandler) writeJSON(w http.ResponseWriter, request *http.Request, status int, value any, state inventory.State) inventory.State {
	return writeConsoleProjectionJSON(consoleProjectionJSONParams{
		logger: h.logger, w: w, status: status, value: value, state: state,
		budget: consoleExecutionResponseBytes, label: "execution", requestID: requestid.FromContext(request.Context()),
	})
}

// consoleExecutionReadEventType resolves the audit event type from the
// dispatched route before the read runs.
func consoleExecutionReadEventType(path, executionID string) audit.EventType {
	switch {
	case path == consoleExecutionListPath:
		return audit.EventConsoleExecutionListRead
	case executionID != "" && isExecutionVerificationRoute(path, executionID):
		return audit.EventConsoleExecutionVerificationRead
	case executionID != "":
		return audit.EventConsoleExecutionGetRead
	default:
		return ""
	}
}

// isExecutionVerificationRoute matches ONLY the complete verification
// route shape /executions/{executionID}/verification. A bare suffix match
// would misroute an exact execution read whose id is literally
// "verification" (GET /executions/verification) to the verification read
// (#2763 review finding pattern).
func isExecutionVerificationRoute(path, executionID string) bool {
	return executionID != "" && path == consoleExecutionListPath+"/"+executionID+"/verification"
}

// executionReadStatus maps projection states to wire responses. Unlisted
// states keep the fail-safe default (503 / unavailable).
func executionReadStatus(state inventory.State) int {
	switch state {
	case inventory.StateForbidden:
		return http.StatusForbidden
	case inventory.StateNotFound:
		return http.StatusNotFound
	case inventory.StateSuccess, inventory.StateEmpty, inventory.StatePartial:
		return http.StatusOK
	default:
		return http.StatusServiceUnavailable
	}
}

func executionReadMessage(state inventory.State) string {
	switch state {
	case inventory.StateForbidden:
		return consoleAccessForbiddenMessage
	case inventory.StateNotFound:
		return "execution not found"
	default:
		return consoleProjectionUnavailableMessage
	}
}

// consoleAccessForbiddenMessage is the shared fail-closed forbidden wire
// message for the Console read handlers.
const consoleAccessForbiddenMessage = "access forbidden"
