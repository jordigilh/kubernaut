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
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/remediationcase"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	// consoleRemediationCaseListPath is the list route.
	consoleRemediationCaseListPath = "/api/v1/console/remediation-cases"
)

// ConsoleRemediationCaseHandler serves the authenticated, same-origin
// Console remediation-case read routes (Issue #2757, BR-API-021).
//
// Route shape note (#2763 round-3 finding 8): literal "." / ".." path
// segments never reach this handler — http.ServeMux normalizes them with
// a 301 redirect before dispatch. Percent-encoded dot segments (%2E) DO
// reach the handler and are rejected with 400 by ValidateRRID; names
// containing dots (rr.alpha) stay valid.
type ConsoleRemediationCaseHandler struct {
	service *remediationcase.Service
	logger  logr.Logger
}

// NewConsoleRemediationCaseHandler constructs the three Console
// remediation-case read operations.
func NewConsoleRemediationCaseHandler(service *remediationcase.Service, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsoleRemediationCaseHandler{service: service, logger: logger.WithName("console-remediation-case")}
}

func (h *ConsoleRemediationCaseHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user := auth.UserIdentityFromContext(r.Context())
	if user == nil {
		h.writeProblem(w, r, http.StatusUnauthorized, "Unauthorized", "authentication required")
		return
	}
	if h.service == nil {
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}

	rrID := r.PathValue("rrID")
	eventType := consoleRemediationCaseEventType(r.URL.Path, rrID)
	state := inventory.StateUnavailable
	ctx := policyread.WithAuditBoundary(r.Context())
	ctx = policyread.WithRequestID(ctx, requestid.FromContext(r.Context()))
	r = r.WithContext(ctx)
	defer func() {
		if eventType != "" {
			h.service.EmitReadAudit(ctx, user, eventType, rrID, state)
		}
	}()

	switch {
	case r.URL.Path == consoleRemediationCaseListPath:
		parsed, err := parseRemediationCaseListFilters(r)
		if err != nil {
			state = h.writeInvalidQuery(w, r)
			return
		}
		state = h.serveCaseList(w, r, user, parsed)
	case rrID != "" && isWorkspaceRoute(r.URL.Path, rrID):
		if err := rejectAnyQueryParam(r); err != nil {
			state = h.writeInvalidQuery(w, r)
			return
		}
		state = h.serveCaseWorkspace(w, r, user, rrID)
	case rrID != "":
		if err := rejectAnyQueryParam(r); err != nil {
			state = h.writeInvalidQuery(w, r)
			return
		}
		state = h.serveCaseGet(w, r, user, rrID)
	default:
		h.writeProblem(w, r, http.StatusNotFound, "Not Found", "Console remediation case route not found")
	}
}

func (h *ConsoleRemediationCaseHandler) serveCaseList(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, filters remediationcase.Filters) inventory.State {
	result, err := h.service.ListCases(r.Context(), user, filters)
	if err != nil {
		h.writeServiceError(w, r, err)
		return consoleStateOf(err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

func (h *ConsoleRemediationCaseHandler) serveCaseGet(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, rrID string) inventory.State {
	result, err := h.service.GetCase(r.Context(), user, rrID)
	if err != nil {
		if errors.Is(err, remediationcase.ErrInvalidRRID) {
			h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid remediation case id")
			return inventory.StateUnavailable
		}
		h.writeServiceError(w, r, err)
		return consoleStateOf(err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

func (h *ConsoleRemediationCaseHandler) serveCaseWorkspace(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, rrID string) inventory.State {
	result, err := h.service.GetWorkspace(r.Context(), user, rrID)
	if err != nil {
		if errors.Is(err, remediationcase.ErrInvalidRRID) {
			h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid remediation case id")
			return inventory.StateUnavailable
		}
		h.writeServiceError(w, r, err)
		return consoleStateOf(err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

// parseRemediationCaseListFilters accepts only the v1 server-side filters
// (phase, kind, name, limit, cursor). Any other query parameter is a 400,
// mirroring the policyread/workflowread closed-query contract (SI-10).
func parseRemediationCaseListFilters(r *http.Request) (remediationcase.Filters, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		// URL.Query() silently drops undecodable pairs; parsing the raw
		// query rejects malformed encodings instead of accepting a request
		// whose real content was discarded (CodeRabbit #2752).
		return remediationcase.Filters{}, fmt.Errorf("%w: malformed query encoding", remediationcase.ErrInvalidQuery)
	}
	allowed := map[string]bool{"phase": true, "kind": true, "name": true, "limit": true, "cursor": true}
	for key, items := range values {
		if !allowed[key] || len(items) != 1 {
			return remediationcase.Filters{}, fmt.Errorf("%w: unsupported or duplicated query parameter", remediationcase.ErrInvalidQuery)
		}
	}
	filters := remediationcase.Filters{
		Phase:  values.Get("phase"),
		Kind:   values.Get("kind"),
		Name:   values.Get("name"),
		Cursor: values.Get("cursor"),
	}
	// A SUPPLIED key with an empty value is a malformed request, not an
	// omitted filter (#2763 round-3 finding 9); only genuinely absent
	// keys keep their defaults.
	for _, key := range []string{"phase", "kind", "name", "cursor"} {
		if supplied, present := values[key]; present && supplied[0] == "" {
			return remediationcase.Filters{}, fmt.Errorf("%w: %s must not be empty when supplied", remediationcase.ErrInvalidQuery, key)
		}
	}
	if rawLimit, present := values["limit"]; present {
		// Presence, not emptiness, decides: an explicitly requested empty
		// limit (?limit=) is a malformed request, not "use the default"
		// (#2763 re-review finding 4). Duplicated values were already
		// rejected by the closed query-parameter set above.
		if rawLimit[0] == "" {
			return remediationcase.Filters{}, fmt.Errorf("%w: limit must be an integer", remediationcase.ErrInvalidQuery)
		}
		limit, err := strconv.Atoi(rawLimit[0])
		if err != nil {
			return remediationcase.Filters{}, fmt.Errorf("%w: limit must be an integer", remediationcase.ErrInvalidQuery)
		}
		if limit < 1 || limit > remediationcase.MaxLimit {
			// An explicitly requested limit of zero or a negative value is
			// a malformed request, not "use the default" (SI-10).
			return remediationcase.Filters{}, fmt.Errorf("%w: limit must be between 1 and %d", remediationcase.ErrInvalidQuery, remediationcase.MaxLimit)
		}
		filters.Limit = limit
	}
	return filters, nil
}

// rejectAnyQueryParam enforces the exact-read routes' closed, empty query
// parameter set (shared #2825 kit).
func rejectAnyQueryParam(r *http.Request) error {
	return rejectAnyConsoleQueryParam(r.URL.RawQuery, remediationcase.ErrInvalidQuery, "exact remediation case")
}

func (h *ConsoleRemediationCaseHandler) writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, remediationcase.ErrInvalidQuery) {
		writeConsoleProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console remediation case query")
		return
	}
	state := consoleStateOf(err)
	h.writeState(w, r, state)
	if status, _ := consoleProjectionResponse(state, "remediation case not found"); status >= http.StatusInternalServerError {
		h.logger.Error(err, "Console remediation case projection read failed", "state", state)
	}
}

func (h *ConsoleRemediationCaseHandler) writeInvalidQuery(w http.ResponseWriter, r *http.Request) inventory.State {
	writeConsoleProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console remediation case query")
	return inventory.StateUnavailable
}

func (h *ConsoleRemediationCaseHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	writeConsoleProblem(w, r, status, title, detail)
}

func (h *ConsoleRemediationCaseHandler) writeState(w http.ResponseWriter, r *http.Request, state inventory.State) {
	status, message := consoleProjectionResponse(state, "remediation case not found")
	_ = h.writeJSON(w, r, status, consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	}, state)
}

func (h *ConsoleRemediationCaseHandler) writeJSON(w http.ResponseWriter, request *http.Request, status int, value any, state inventory.State) inventory.State {
	return writeConsoleProjectionJSON(consoleProjectionJSONParams{
		logger: h.logger, w: w, status: status, value: value, state: state,
		budget: consoleProjectionResponseBytes, label: "remediation case", requestID: requestid.FromContext(request.Context()),
	})
}

// consoleRemediationCaseEventType resolves the audit event type from the
// dispatched route before the read runs.
func consoleRemediationCaseEventType(path, rrID string) audit.EventType {
	switch {
	case path == consoleRemediationCaseListPath:
		return audit.EventConsoleRemediationCaseListRead
	case rrID != "" && isWorkspaceRoute(path, rrID):
		return audit.EventConsoleRemediationCaseWorkspaceRead
	case rrID != "":
		return audit.EventConsoleRemediationCaseGetRead
	default:
		return ""
	}
}

// isWorkspaceRoute matches ONLY the complete workspace-relationship route
// shape /remediation-cases/{rrID}/workspace. A bare suffix match would
// misroute an exact case read whose rr_id is literally "workspace"
// (GET /remediation-cases/workspace) to the workspace read (#2763
// review finding).
func isWorkspaceRoute(path, rrID string) bool {
	return rrID != "" && path == consoleRemediationCaseListPath+"/"+rrID+"/workspace"
}
