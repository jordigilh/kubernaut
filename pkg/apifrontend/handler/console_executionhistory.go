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
	"time"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	// consoleExecutionHistoryListPath is the history list route (#2833).
	// C7 (CodeRabbit router.go:377): the history routes live under their own
	// NON-OVERLAPPING prefix (/api/v1/console/execution-history) — the
	// prior /executions/history sibling path was a literal segment of the
	// live {executionID} route space, shadowing BOTH live URLs for an
	// execution literally named "history" (its detail URL served the
	// history list; its verification URL served a reconstruction of an
	// execution named "verification").
	consoleExecutionHistoryListPath = "/api/v1/console/execution-history"
)

// ConsoleExecutionHistoryHandler serves the authenticated, same-origin
// Console audit-reconstructed execution-HISTORY sibling reads (Issue
// #2833 Milestone C, BR-API-021, BR-AUDIT-005 v2.0). The two routes are
// deliberate siblings of — never query-param modes on — the live CR reads:
// a distinct envelope source const ("workflow-execution-history") and
// distinct capabilities, so a live-only grant can never widen a
// reconstruction read and vice versa (ASVS V4.1 deny-by-default).
//
// Route shape: literal "." / ".." path segments never reach this handler —
// http.ServeMux normalizes them with a 301 redirect before dispatch;
// percent-encoded dot segments (%2E) reach the handler and are rejected
// with 400 by executionread.ValidateExecutionID (same note as the live
// family, #2763 round-3 finding 8).
type ConsoleExecutionHistoryHandler struct {
	service *executionread.Service
	logger  logr.Logger
}

// NewConsoleExecutionHistoryHandler constructs the two Console
// execution-history reconstruction read operations.
func NewConsoleExecutionHistoryHandler(service *executionread.Service, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsoleExecutionHistoryHandler{service: service, logger: logger.WithName("console-execution-history")}
}

func (h *ConsoleExecutionHistoryHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// GET-only contract (AU-9): the Go method-pattern mux matches HEAD
	// for GET patterns, so an explicit guard is required — a HEAD request
	// must never perform the reconstruction read (CodeRabbit #2776
	// precedent).
	if r.Method != http.MethodGet {
		h.writeProblem(w, r, http.StatusMethodNotAllowed, "Method Not Allowed", "Console execution history reads are GET-only")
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
	eventType := consoleExecutionHistoryEventType(r.URL.Path, executionID)
	state := inventory.StateUnavailable
	filters := executionread.HistoryFilters{}
	// C5-L4/L5: the exact read's qualified row address — parsed and validated
	// before the service call; an INVALID scope audits as unscoped (F1
	// mirror) so the typed audit payload never carries unvalidated identity.
	getScope := executionread.HistoryDetailScope{}
	getScopeValid := false
	ctx := projection.WithAuditBoundary(r.Context())
	ctx = projection.WithRequestID(ctx, requestid.FromContext(r.Context()))
	r = r.WithContext(ctx)
	defer func() {
		if eventType == "" {
			return
		}
		if eventType == audit.EventConsoleExecutionHistoryGetRead {
			h.service.EmitHistoryReadAuditScoped(ctx, user, eventType, getScope, getScopeValid, executionID, state)
			return
		}
		h.service.EmitHistoryReadAudit(ctx, user, eventType, filters, "", state)
	}()

	switch {
	case r.URL.Path == consoleExecutionHistoryListPath:
		parsed, err := parseExecutionHistoryListFilters(r)
		if err != nil {
			state = h.writeInvalidQuery(w, r)
			return
		}
		filters = parsed
		state = h.serveHistoryList(w, r, user, filters)
	case executionID != "":
		scope, err := parseExecutionHistoryGetScope(r)
		if err != nil {
			state = h.writeInvalidQuery(w, r)
			return
		}
		getScope = scope
		getScopeValid = true
		state = h.serveHistoryGet(w, r, user, executionID, scope)
	default:
		h.writeProblem(w, r, http.StatusNotFound, "Not Found", "Console execution history route not found")
	}
}

func (h *ConsoleExecutionHistoryHandler) serveHistoryList(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, filters executionread.HistoryFilters) inventory.State {
	result, err := h.service.ListExecutionHistory(r.Context(), user, filters)
	if err != nil {
		return h.writeServiceError(w, r, err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

func (h *ConsoleExecutionHistoryHandler) serveHistoryGet(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, executionID string, scope executionread.HistoryDetailScope) inventory.State {
	result, err := h.service.GetExecutionHistory(r.Context(), user, executionID, scope)
	if err != nil {
		if errors.Is(err, executionread.ErrInvalidExecutionID) || errors.Is(err, executionread.ErrInvalidHistoryQuery) {
			h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid execution history request")
			return inventory.StateUnavailable
		}
		return h.writeServiceError(w, r, err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

// parseExecutionHistoryGetScope parses the exact read's optional qualified
// row address (C5-L4/L5, #4908387197/#4908387205): correlationId,
// clusterId and namespace — a closed parameter set; any other query
// parameter, or a supplied-but-empty or malformed value, is a 400 (SI-10
// fail-closed, mirroring the list route's discipline). All three are
// optional: an unscoped read keeps the name-only newest-wins rule.
func parseExecutionHistoryGetScope(r *http.Request) (executionread.HistoryDetailScope, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return executionread.HistoryDetailScope{}, fmt.Errorf("%w: malformed query encoding", executionread.ErrInvalidHistoryQuery)
	}
	scope := executionread.HistoryDetailScope{}
	allowed := map[string]bool{"correlationId": true, "clusterId": true, "namespace": true}
	for name := range values {
		if !allowed[name] {
			return executionread.HistoryDetailScope{}, fmt.Errorf("%w: unsupported query parameter %q on the exact execution history read", executionread.ErrInvalidHistoryQuery, name)
		}
	}
	for _, name := range []string{"correlationId", "clusterId", "namespace"} {
		// C6: a supplied key with other than exactly one value is ambiguous
		// input — reject it, mirroring the list route's duplicate rejection
		// (parseExecutionHistoryListFilters, len(items) != 1).
		if items, present := values[name]; present && len(items) != 1 {
			return executionread.HistoryDetailScope{}, fmt.Errorf("%w: %s must be supplied exactly once", executionread.ErrInvalidHistoryQuery, name)
		}
		if raw, present := values[name]; present && raw[0] == "" {
			return executionread.HistoryDetailScope{}, fmt.Errorf("%w: %s must not be empty when supplied", executionread.ErrInvalidHistoryQuery, name)
		}
	}
	scope.CorrelationID = values.Get("correlationId")
	scope.ClusterID = values.Get("clusterId")
	scope.Namespace = values.Get("namespace")
	if err := executionread.ValidateHistoryDetailScope(scope); err != nil {
		return executionread.HistoryDetailScope{}, err
	}
	return scope, nil
}

// parseExecutionHistoryListFilters accepts only the v1 server-side history
// filters (correlationId, tier1Window, tier2Window, clusterId, limit,
// cursor). Any other query parameter — or a supplied-but-empty or
// malformed value — is a 400 (SI-10 fail-closed, closed parameter set).
func parseExecutionHistoryListFilters(r *http.Request) (executionread.HistoryFilters, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		// URL.Query() silently drops undecodable pairs; parsing the raw
		// query rejects malformed encodings instead of accepting a request
		// whose real content was discarded (CodeRabbit #2752).
		return executionread.HistoryFilters{}, fmt.Errorf("%w: malformed query encoding", executionread.ErrInvalidHistoryQuery)
	}
	if err := rejectUnknownHistoryQueryParams(values); err != nil {
		return executionread.HistoryFilters{}, err
	}
	filters := executionread.HistoryFilters{
		CorrelationID: values.Get("correlationId"),
		ClusterID:     values.Get("clusterId"),
		Cursor:        values.Get("cursor"),
	}
	if raw, present := values["tier1Window"]; present {
		window, err := time.ParseDuration(raw[0])
		if err != nil {
			return executionread.HistoryFilters{}, fmt.Errorf("%w: tier1Window must be a valid duration string", executionread.ErrInvalidHistoryQuery)
		}
		// C7 (#4911065744-adjacent, console_executionhistory.go:214):
		// presence decides — an explicitly supplied zero/negative window is
		// a malformed request, not "use the default" (the service would
		// silently widen it to the 90-day default).
		if window <= 0 {
			return executionread.HistoryFilters{}, fmt.Errorf("%w: tier1Window must be a positive duration", executionread.ErrInvalidHistoryQuery)
		}
		filters.Tier1Window = window
	}
	if raw, present := values["tier2Window"]; present {
		window, err := time.ParseDuration(raw[0])
		if err != nil {
			return executionread.HistoryFilters{}, fmt.Errorf("%w: tier2Window must be a valid duration string", executionread.ErrInvalidHistoryQuery)
		}
		if window <= 0 {
			return executionread.HistoryFilters{}, fmt.Errorf("%w: tier2Window must be a positive duration", executionread.ErrInvalidHistoryQuery)
		}
		filters.Tier2Window = window
	}
	if rawLimit, present := values["limit"]; present {
		// Presence, not emptiness, decides: an explicitly requested empty
		// limit (?limit=) is a malformed request, not "use the default"
		// (#2763 re-review finding 4 pattern).
		if rawLimit[0] == "" {
			return executionread.HistoryFilters{}, fmt.Errorf("%w: limit must be an integer", executionread.ErrInvalidHistoryQuery)
		}
		limit, err := strconv.Atoi(rawLimit[0])
		if err != nil {
			return executionread.HistoryFilters{}, fmt.Errorf("%w: limit must be an integer", executionread.ErrInvalidHistoryQuery)
		}
		if limit < 1 || limit > executionread.HistoryMaxLimit {
			// An explicitly requested limit of zero or a negative value is
			// a malformed request, not "use the default" (SI-10).
			return executionread.HistoryFilters{}, fmt.Errorf("%w: limit must be between 1 and %d", executionread.ErrInvalidHistoryQuery, executionread.HistoryMaxLimit)
		}
		filters.Limit = limit
	}
	return filters, nil
}

// rejectUnknownHistoryQueryParams enforces the list route's closed query
// parameter set and the supplied-empty-value rule, mirroring the live
// family's closed-query contract (SI-10, #2763 round-3 finding 9).
func rejectUnknownHistoryQueryParams(values url.Values) error {
	allowed := map[string]bool{
		"correlationId": true,
		"tier1Window":   true,
		"tier2Window":   true,
		"clusterId":     true,
		"limit":         true,
		"cursor":        true,
	}
	for key, items := range values {
		if !allowed[key] || len(items) != 1 {
			return fmt.Errorf("%w: unsupported or duplicated query parameter", executionread.ErrInvalidHistoryQuery)
		}
	}
	for _, key := range []string{"correlationId", "tier1Window", "tier2Window", "clusterId", "cursor"} {
		if supplied, present := values[key]; present && supplied[0] == "" {
			return fmt.Errorf("%w: %s must not be empty when supplied", executionread.ErrInvalidHistoryQuery, key)
		}
	}
	return nil
}

// writeServiceError writes the fail-closed state envelope and returns the
// FINAL wire state: a failed response write downgrades the reported state
// to unavailable so the deferred audit records what the caller actually
// received (CodeRabbit #2776).
func (h *ConsoleExecutionHistoryHandler) writeServiceError(w http.ResponseWriter, r *http.Request, err error) inventory.State {
	if errors.Is(err, executionread.ErrInvalidHistoryQuery) {
		writeConsoleProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console execution history query")
		return inventory.StateUnavailable
	}
	state := consoleStateOf(err)
	if status, _ := consoleProjectionResponse(state, "execution history not found"); status >= http.StatusInternalServerError {
		h.logger.Error(err, "Console execution history reconstruction read failed", "state", state)
	}
	return h.writeState(w, r, state)
}

func (h *ConsoleExecutionHistoryHandler) writeInvalidQuery(w http.ResponseWriter, r *http.Request) inventory.State {
	writeConsoleProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console execution history query")
	return inventory.StateUnavailable
}

func (h *ConsoleExecutionHistoryHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	writeConsoleProblem(w, r, status, title, detail)
}

// writeState writes the state-only envelope and returns the final wire
// state (a failed write reports unavailable).
func (h *ConsoleExecutionHistoryHandler) writeState(w http.ResponseWriter, r *http.Request, state inventory.State) inventory.State {
	status, message := consoleProjectionResponse(state, "execution history not found")
	return h.writeJSON(w, r, status, consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	}, state)
}

func (h *ConsoleExecutionHistoryHandler) writeJSON(w http.ResponseWriter, request *http.Request, status int, value any, state inventory.State) inventory.State {
	return writeConsoleProjectionJSON(consoleProjectionJSONParams{
		logger: h.logger, w: w, status: status, value: value, state: state,
		budget: consoleProjectionResponseBytes, label: "execution history", requestID: requestid.FromContext(request.Context()),
	})
}

// consoleExecutionHistoryEventType resolves the audit event type from the
// dispatched route before the read runs.
func consoleExecutionHistoryEventType(path, executionID string) audit.EventType {
	switch {
	case path == consoleExecutionHistoryListPath:
		return audit.EventConsoleExecutionHistoryListRead
	case executionID != "":
		return audit.EventConsoleExecutionHistoryGetRead
	default:
		return ""
	}
}
