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
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/workflowread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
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
	ctx := projection.WithAuditBoundary(r.Context())
	ctx = projection.WithRequestID(ctx, requestid.FromContext(r.Context()))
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
	// A SUPPLIED key with an empty value is a malformed request, not an
	// omitted filter (#2825 D2 ratified contract); only genuinely absent
	// keys keep their defaults.
	for _, key := range []string{"status", "actionType", "cursor"} {
		if supplied, present := values[key]; present && supplied[0] == "" {
			return workflowread.Filters{}, fmt.Errorf("%w: %s must not be empty when supplied", workflowread.ErrInvalidFilter, key)
		}
	}
	filters := workflowread.Filters{
		Status:     values.Get("status"),
		ActionType: values.Get("actionType"),
		Cursor:     values.Get("cursor"),
	}
	if rawLimit, present := values["limit"]; present {
		// Presence, not emptiness, decides: an explicitly requested empty
		// limit (?limit=) is a malformed request, not "use the default"
		// (#2825 D2). Duplicated values were already rejected by the closed
		// query-parameter set above.
		if rawLimit[0] == "" {
			return workflowread.Filters{}, fmt.Errorf("%w: limit must be an integer", workflowread.ErrInvalidFilter)
		}
		limit, err := strconv.Atoi(rawLimit[0])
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
	return rejectAnyConsoleQueryParam(r.URL.RawQuery, workflowread.ErrInvalidFilter, "exact workflow")
}

func (h *ConsoleWorkflowReadHandler) writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, workflowread.ErrInvalidFilter) {
		writeConsoleProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console workflow read filter")
		return
	}
	state := consoleStateOf(err)
	status, message := consoleProjectionResponse(state, "workflow not found")
	h.writeJSON(w, r, status, consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	}, state)
	if status >= http.StatusInternalServerError {
		h.logger.Error(err, "Console workflow projection read failed", "state", state)
	}
}

func (h *ConsoleWorkflowReadHandler) writeInvalidFilter(w http.ResponseWriter, r *http.Request) inventory.State {
	writeConsoleProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console workflow read filter")
	return inventory.StateUnavailable
}

func (h *ConsoleWorkflowReadHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	writeConsoleProblem(w, r, status, title, detail)
}

func (h *ConsoleWorkflowReadHandler) writeState(w http.ResponseWriter, r *http.Request, state inventory.State) {
	status, message := consoleProjectionResponse(state, "workflow not found")
	_ = h.writeJSON(w, r, status, consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	}, state)
}

func (h *ConsoleWorkflowReadHandler) writeJSON(w http.ResponseWriter, r *http.Request, status int, value any, state inventory.State) inventory.State {
	return writeConsoleProjectionJSON(consoleProjectionJSONParams{
		logger: h.logger, w: w, status: status, value: value, state: state,
		budget: consoleProjectionResponseBytes, label: "workflow", requestID: requestid.FromContext(r.Context()),
	})
}

func consoleWorkflowReadEventType(exact bool) audit.EventType {
	if exact {
		return audit.EventConsoleWorkflowGetRead
	}
	return audit.EventConsoleWorkflowListRead
}
