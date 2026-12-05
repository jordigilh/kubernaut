package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/httputil"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/workflowread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	// consoleWorkflowResponseBytes is the provisional serialized-response
	// safety guard for the workflow catalog, matching the policyread budget.
	consoleWorkflowResponseBytes = 2 << 20
	consoleWorkflowListPath      = "/api/v1/console/workflows"
	consoleWorkflowDetailPattern = consoleWorkflowListPath + "/{workflowID}"
)

// ConsoleWorkflowReadHandler serves the authenticated, same-origin Console
// workflow-catalog read routes (#2751).
type ConsoleWorkflowReadHandler struct {
	service *workflowread.Service
	logger  logr.Logger
}

// NewConsoleWorkflowReadHandler constructs the two Console catalog operations.
func NewConsoleWorkflowReadHandler(service *workflowread.Service, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsoleWorkflowReadHandler{service: service, logger: logger.WithName("console-workflow-read")}
}

func (h *ConsoleWorkflowReadHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user := auth.UserIdentityFromContext(r.Context())
	if user == nil {
		h.writeProblem(w, r, http.StatusUnauthorized, "Unauthorized", "authentication required")
		return
	}
	if h.service == nil {
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}

	workflowID := r.PathValue("workflowID")
	eventType := consoleWorkflowReadEventType(workflowID != "")
	state := inventory.StateUnavailable
	filters := workflowread.Filters{}
	ctx := workflowread.WithAuditBoundary(r.Context())
	ctx = workflowread.WithRequestID(ctx, requestid.FromContext(r.Context()))
	r = r.WithContext(ctx)
	defer func() {
		if eventType != "" {
			h.service.EmitReadAudit(ctx, user, eventType, filters, workflowID, state)
		}
	}()

	if workflowID == "" {
		parsed, err := parseWorkflowListFilters(r)
		if err != nil {
			state = h.writeInvalidFilter(w, r)
			return
		}
		filters = parsed
		state = h.serveWorkflowList(w, r, user, filters)
		return
	}

	if err := parseWorkflowDetailQuery(r); err != nil {
		state = h.writeInvalidFilter(w, r)
		return
	}
	state = h.serveWorkflowGet(w, r, user, workflowID)
}

func (h *ConsoleWorkflowReadHandler) serveWorkflowList(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, filters workflowread.Filters) inventory.State {
	result, err := h.service.ListWorkflows(r.Context(), user, filters)
	if err != nil {
		h.writeServiceError(w, r, err)
		return workflowread.StateOf(err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

func (h *ConsoleWorkflowReadHandler) serveWorkflowGet(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, id string) inventory.State {
	result, err := h.service.GetWorkflow(r.Context(), user, id)
	if err != nil {
		h.writeServiceError(w, r, err)
		return workflowread.StateOf(err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

// parseWorkflowListFilters accepts only the v1 server-side catalog filters.
// Any other query parameter is a 400, mirroring the policyread contract.
func parseWorkflowListFilters(r *http.Request) (workflowread.Filters, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		// URL.Query() silently drops undecodable pairs; parsing the raw query
		// rejects malformed encodings (e.g. ?status=%ZZ) instead of accepting
		// a request whose real content was discarded (CodeRabbit #2752).
		return workflowread.Filters{}, fmt.Errorf("%w: malformed query encoding", workflowread.ErrInvalidFilter)
	}
	allowed := map[string]bool{"status": true, "actionType": true, "limit": true, "cursor": true}
	for key, items := range values {
		if !allowed[key] || len(items) != 1 {
			return workflowread.Filters{}, fmt.Errorf("%w: unsupported or duplicated query parameter", workflowread.ErrInvalidFilter)
		}
	}
	filters := workflowread.Filters{
		Status:     values.Get("status"),
		ActionType: values.Get("actionType"),
		Cursor:     values.Get("cursor"),
	}
	if rawLimit := values.Get("limit"); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil {
			return workflowread.Filters{}, fmt.Errorf("%w: limit must be an integer", workflowread.ErrInvalidFilter)
		}
		if limit < 1 || limit > workflowread.MaxLimit {
			// An explicitly requested limit of zero or a negative value is a
			// malformed request, not "use the default": the published contract
			// declares minimum 1 (SI-10).
			return workflowread.Filters{}, fmt.Errorf("%w: limit must be between 1 and %d", workflowread.ErrInvalidFilter, workflowread.MaxLimit)
		}
		filters.Limit = limit
	}
	return filters, nil
}

// parseWorkflowDetailQuery enforces the detail route's closed, empty query
// parameter set. The detail read resolves by the exact content-hash id alone
// (maintainer contract change, 2026-12-02): every query parameter — including
// legacy ?version= links — is rejected with 400; there is deliberately no
// back-compat surface.
func parseWorkflowDetailQuery(r *http.Request) error {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return fmt.Errorf("%w: malformed query encoding", workflowread.ErrInvalidFilter)
	}
	for key := range values {
		return fmt.Errorf("%w: exact workflow reads accept no query parameters (unknown %q)", workflowread.ErrInvalidFilter, key)
	}
	return nil
}

func (h *ConsoleWorkflowReadHandler) writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, workflowread.ErrInvalidFilter) {
		h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console workflow read filter")
		return
	}
	state := workflowread.StateOf(err)
	if state == "" {
		state = inventory.StateUnavailable
	}
	status, message := workflowStateResponse(state)
	h.writeJSON(w, r, status, consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	}, state)
	if status >= http.StatusInternalServerError {
		h.logger.Error(err, "Console workflow projection read failed", "state", state)
	}
}

// workflowStateResponse maps projection states to wire responses. Unlisted
// states keep the fail-safe default (503 / unavailable).
func workflowStateResponse(state inventory.State) (int, string) {
	switch state {
	case inventory.StateForbidden:
		return http.StatusForbidden, "access forbidden"
	case inventory.StateNotFound:
		return http.StatusNotFound, "workflow not found"
	default:
		return http.StatusServiceUnavailable, consoleProjectionUnavailableMessage
	}
}

func (h *ConsoleWorkflowReadHandler) writeInvalidFilter(w http.ResponseWriter, r *http.Request) inventory.State {
	h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console workflow read filter")
	return inventory.StateUnavailable
}

func (h *ConsoleWorkflowReadHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	httpProblem := &httputil.ProblemDetail{
		Type:      "about:blank",
		Title:     title,
		Status:    status,
		Detail:    detail,
		RequestID: requestid.FromContext(r.Context()),
	}
	httputil.WriteProblemFull(w, httpProblem)
}

func (h *ConsoleWorkflowReadHandler) writeState(w http.ResponseWriter, r *http.Request, state inventory.State) {
	status, message := workflowStateResponse(state)
	_ = h.writeJSON(w, r, status, consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	}, state)
}

func (h *ConsoleWorkflowReadHandler) writeJSON(w http.ResponseWriter, r *http.Request, status int, value any, state inventory.State) inventory.State {
	body, err := json.Marshal(value)
	if err != nil {
		return h.writeJSONEncodingFailure(w, err)
	}
	if int64(len(body)) > consoleWorkflowResponseBytes {
		// Serialized-response safety guard, checked before the first write so
		// an oversized projection cannot become a partial success response.
		h.logger.Error(fmt.Errorf("serialized Console workflow projection exceeds provisional response budget"), "reject Console workflow projection response", "bytes", len(body), "budget", consoleWorkflowResponseBytes)
		h.writeState(w, r, inventory.StateUnavailable)
		return inventory.StateUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		h.logger.Error(err, "write Console workflow projection response")
		return inventory.StateUnavailable
	}
	return state
}

func (h *ConsoleWorkflowReadHandler) writeJSONEncodingFailure(w http.ResponseWriter, err error) inventory.State {
	h.logger.Error(err, "encode Console workflow projection response")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	if _, writeErr := w.Write([]byte(`{"state":"unavailable","message":"Console projection unavailable"}`)); writeErr != nil {
		h.logger.Error(writeErr, "write Console workflow projection encoding failure")
	}
	return inventory.StateUnavailable
}

func consoleWorkflowReadEventType(exact bool) audit.EventType {
	if exact {
		return audit.EventConsoleWorkflowGetRead
	}
	return audit.EventConsoleWorkflowListRead
}
