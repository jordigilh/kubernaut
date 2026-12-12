package handler

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	consolePolicyScopePath   = "/api/v1/console/policies/scope"
	consolePolicyContextPath = "/api/v1/console/policies/context"
	consoleInventoryListPath = "/api/v1/console/inventory/managed-resources"
)

// ConsolePolicyReadHandler serves the authenticated, same-origin Console
// policy and managed-resource projection routes.
type ConsolePolicyReadHandler struct {
	service *policyread.Service
	logger  logr.Logger
}

// NewConsolePolicyReadHandler constructs the four Console read operations.
func NewConsolePolicyReadHandler(service *policyread.Service, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsolePolicyReadHandler{service: service, logger: logger.WithName("console-policy-read")}
}

func (h *ConsolePolicyReadHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user := auth.UserIdentityFromContext(r.Context())
	if user == nil {
		h.writeProblem(w, r, http.StatusUnauthorized, "Unauthorized", "authentication required")
		return
	}
	if h.service == nil {
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}

	eventType := consoleReadEventType(r.URL.Path)
	filters := inventory.Filters{}
	resourceID := r.PathValue("resourceID")
	state := inventory.StateUnavailable
	ctx := projection.WithAuditBoundary(r.Context())
	ctx = projection.WithRequestID(ctx, requestid.FromContext(r.Context()))
	r = r.WithContext(ctx)
	defer func() {
		if eventType == "" {
			return
		}
		if eventType == audit.EventConsolePolicyContextRead {
			h.service.EmitPolicyContextAudit(ctx, user, state)
			return
		}
		h.service.EmitReadAudit(ctx, user, eventType, filters, resourceID, state)
	}()

	switch {
	case r.URL.Path == consolePolicyContextPath:
		if err := rejectConsolePolicyContextQuery(r); err != nil {
			h.writeInvalidFilter(w, r)
			state = inventory.StateUnavailable
			return
		}
		state = h.servePolicyContext(w, r, user)
	case r.URL.Path == consolePolicyScopePath:
		var err error
		filters, err = parseConsoleFilters(r, false)
		if err != nil {
			h.writeInvalidFilter(w, r)
			return
		}
		state = h.servePolicyScope(w, r, user, filters)
	case r.URL.Path == consoleInventoryListPath:
		var err error
		filters, err = parseConsoleFilters(r, false)
		if err != nil {
			h.writeInvalidFilter(w, r)
			return
		}
		state = h.serveInventoryList(w, r, user, filters)
	case r.PathValue("resourceID") != "":
		var err error
		filters, err = parseConsoleFilters(r, true)
		if err != nil {
			h.writeInvalidFilter(w, r)
			return
		}
		state = h.serveInventoryGet(w, r, user, filters, resourceID)
	default:
		h.writeProblem(w, r, http.StatusNotFound, "Not Found", "Console read route not found")
	}
}

func (h *ConsolePolicyReadHandler) servePolicyContext(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity) inventory.State {
	result, err := h.service.ListPolicyContext(r.Context(), user)
	if err != nil {
		h.writeServiceError(w, r, err)
		return consoleStateOf(err)
	}
	return writeConsoleJSON(h, w, r, http.StatusOK, result, result.State)
}

// rejectConsolePolicyContextQuery enforces the policy-context read's closed,
// empty query set (SI-10, shared #2825 kit). There is no cluster/filter
// surface: both engines are hub-local, so any parameter is a malformed
// request.
func rejectConsolePolicyContextQuery(r *http.Request) error {
	return rejectAnyConsoleQueryParam(r.URL.RawQuery, inventory.ErrInvalidFilter, "policy-context")
}

func (h *ConsolePolicyReadHandler) servePolicyScope(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, filters inventory.Filters) inventory.State {
	result, err := h.service.ListPolicyScope(r.Context(), user, filters)
	if err != nil {
		h.writeServiceError(w, r, err)
		return consoleStateOf(err)
	}
	return writeConsoleJSON(h, w, r, http.StatusOK, result, result.State)
}

func (h *ConsolePolicyReadHandler) serveInventoryList(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, filters inventory.Filters) inventory.State {
	result, err := h.service.ListInventory(r.Context(), user, filters)
	if err != nil {
		h.writeServiceError(w, r, err)
		return consoleStateOf(err)
	}
	return writeConsoleJSON(h, w, r, http.StatusOK, managedResourceListResponse{
		ObservedAt:   result.ObservedAt,
		Freshness:    result.Freshness,
		State:        result.State,
		Completeness: result.Completeness,
		Items:        result.Items,
		NextCursor:   result.NextCursor,
	}, result.State)
}

func (h *ConsolePolicyReadHandler) serveInventoryGet(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, filters inventory.Filters, resourceID string) inventory.State {
	result, err := h.service.GetInventory(r.Context(), user, filters, resourceID)
	if err != nil {
		h.writeServiceError(w, r, err)
		return consoleStateOf(err)
	}
	return writeConsoleJSON(h, w, r, http.StatusOK, result, resultState(result))
}

type managedResourceListResponse struct {
	ObservedAt   time.Time                   `json:"observed_at"`
	Freshness    inventory.Freshness         `json:"freshness"`
	State        inventory.State             `json:"state"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Items        []inventory.Resource        `json:"items,omitempty"`
	NextCursor   string                      `json:"next_cursor,omitempty"`
}

// consoleInventoryMaxLimit is the ratified ConsoleLimit maximum for the
// policy/inventory and policy-scope reads (issue #2825 contract, OAS
// components/parameters/ConsoleLimit).
const consoleInventoryMaxLimit = 100

func parseConsoleFilters(r *http.Request, exact bool) (inventory.Filters, error) {
	// URL.Query() silently drops undecodable pairs; parsing the raw query
	// rejects malformed encodings (e.g. ?kind=%ZZ) instead of accepting a
	// request whose real content was discarded (#2825 D1, CodeRabbit #2752,
	// mirroring the workflowread/executionread/remediationcase contract).
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return inventory.Filters{}, fmt.Errorf("%w: malformed query encoding", inventory.ErrInvalidFilter)
	}
	allowed := map[string]bool{
		"cluster_id": true, "namespace": true, "group": true, "version": true,
		"kind": true, "name": true, "resource_id": true, "limit": true, "cursor": true,
	}
	if exact {
		for key := range values {
			if key != "cluster_id" {
				return inventory.Filters{}, fmt.Errorf("%w: exact resource reads accept only cluster_id", inventory.ErrInvalidFilter)
			}
		}
	}
	for key, items := range values {
		if !allowed[key] || len(items) != 1 {
			return inventory.Filters{}, fmt.Errorf("%w: unsupported or duplicated query parameter", inventory.ErrInvalidFilter)
		}
	}
	get := func(key string) string { return values.Get(key) }
	filters := inventory.Filters{
		ClusterID:  get("cluster_id"),
		Namespace:  get("namespace"),
		Group:      get("group"),
		Version:    get("version"),
		Kind:       get("kind"),
		Name:       get("name"),
		ResourceID: get("resource_id"),
		Cursor:     get("cursor"),
	}
	// A SUPPLIED key with an empty value is a malformed request, not an
	// omitted filter (#2825 D2, #2763 round-3 finding 9); only genuinely
	// absent keys keep their defaults (a hub-local read omits cluster_id).
	for _, key := range []string{"cluster_id", "namespace", "group", "version", "kind", "name", "resource_id", "cursor"} {
		if supplied, present := values[key]; present && supplied[0] == "" {
			return inventory.Filters{}, fmt.Errorf("%w: %s must not be empty when supplied", inventory.ErrInvalidFilter, key)
		}
	}
	if rawLimit, present := values["limit"]; present {
		limit, err := parseConsoleLimit(rawLimit[0])
		if err != nil {
			return inventory.Filters{}, err
		}
		filters.Limit = limit
	}
	return filters, nil
}

// parseConsoleLimit decodes one supplied limit value. Presence, not
// emptiness, decides: an explicitly requested empty limit (?limit=) is a
// malformed request, not "use the default" (#2763 re-review finding 4).
// Duplicated values were already rejected by the closed query-parameter
// set. An explicitly requested limit of zero or a negative value is a
// malformed request, not "use the default" (SI-10).
func parseConsoleLimit(raw string) (int, error) {
	if raw == "" {
		return 0, fmt.Errorf("%w: limit must be an integer", inventory.ErrInvalidFilter)
	}
	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: limit must be an integer", inventory.ErrInvalidFilter)
	}
	if limit < 1 || limit > consoleInventoryMaxLimit {
		return 0, fmt.Errorf("%w: limit must be between 1 and %d", inventory.ErrInvalidFilter, consoleInventoryMaxLimit)
	}
	return limit, nil
}

func (h *ConsolePolicyReadHandler) writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, inventory.ErrInvalidFilter) {
		h.writeInvalidFilter(w, r)
		return
	}
	state := consoleStateOf(err)
	status, message := consoleProjectionResponse(state, "resource not found")
	writeConsoleJSON(h, w, r, status, consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	}, state)
	if status >= http.StatusInternalServerError {
		h.logger.Error(err, "Console projection read failed", "state", state)
	}
}

func (h *ConsolePolicyReadHandler) writeInvalidFilter(w http.ResponseWriter, r *http.Request) {
	writeConsoleProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid Console read filter")
}

func (h *ConsolePolicyReadHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	writeConsoleProblem(w, r, status, title, detail)
}

func (h *ConsolePolicyReadHandler) writeState(w http.ResponseWriter, r *http.Request, state inventory.State) {
	status, message := consoleProjectionResponse(state, "resource not found")
	_ = writeConsoleJSON(h, w, r, status, consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	}, state)
}

type consoleStateEnvelope struct {
	State     inventory.State `json:"state"`
	RequestID string          `json:"request_id,omitempty"`
	Message   string          `json:"message"`
}

// writeConsoleJSON serializes one Console policy/inventory projection
// through the shared #2825 kit (budget guard, encoding fallback carrying
// the request id, write-failure observation).
func writeConsoleJSON[T any](h *ConsolePolicyReadHandler, w http.ResponseWriter, r *http.Request, status int, value T, state inventory.State) inventory.State {
	return writeConsoleProjectionJSON(consoleProjectionJSONParams{
		logger: h.logger, w: w, status: status, value: value, state: state,
		budget: consoleProjectionResponseBytes, label: "projection", requestID: requestid.FromContext(r.Context()),
	})
}

func consoleReadEventType(path string) audit.EventType {
	switch path {
	case consolePolicyScopePath:
		return audit.EventConsolePolicyScopeRead
	case consolePolicyContextPath:
		return audit.EventConsolePolicyContextRead
	case consoleInventoryListPath:
		return audit.EventConsoleManagedResourceListRead
	case "":
		return ""
	default:
		if strings.HasPrefix(path, consoleInventoryListPath+"/") {
			return audit.EventConsoleManagedResourceGetRead
		}
		return ""
	}
}

func resultState(resource inventory.Resource) inventory.State {
	if resource.ID == "" {
		return inventory.StateUnavailable
	}
	return inventory.StateSuccess
}
