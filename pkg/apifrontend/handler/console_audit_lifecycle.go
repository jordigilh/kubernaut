package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const consoleAuditLifecyclePath = "/api/v1/console/audit/lifecycle"

// consoleSessionTranscriptBasePath is the fixed prefix of the #2903
// parameterized session-transcript read route.
const consoleSessionTranscriptBasePath = "/api/v1/console/sessions"

// maxAuditLifecycleResponseBytes is the serialized-response safety guard for
// the audit lifecycle page (bounded paging keeps pages well under this; the
// guard prevents a malformed upstream page from becoming an oversized 200).
const maxAuditLifecycleResponseBytes int64 = 2 << 20

// ConsoleAuditLifecycleHandler serves the authenticated, read-only Console
// correlation-ID lifecycle audit read (#2749). GET only (AU-9): no mutation,
// delete, clear or export surface exists on this path.
type ConsoleAuditLifecycleHandler struct {
	service *auditlifecycle.Service
	logger  logr.Logger
}

// NewConsoleAuditLifecycleHandler constructs the Console audit lifecycle
// read handler.
func NewConsoleAuditLifecycleHandler(service *auditlifecycle.Service, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsoleAuditLifecycleHandler{service: service, logger: logger.WithName("console-audit-lifecycle")}
}

func (h *ConsoleAuditLifecycleHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.writeProblem(w, r, http.StatusMethodNotAllowed, "Method Not Allowed", "the audit lifecycle read is read-only")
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

	query, err := parseAuditLifecycleQuery(r)
	if err != nil {
		// CC7.2 (CodeRabbit review): an authenticated read attempt rejected
		// by query validation is still part of the read trail. Emitted here
		// only, so requests that reach Service.Read produce exactly one
		// audit event.
		h.service.EmitInvalidRead(r.Context(), user.Username, query.CorrelationID)
		h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid audit lifecycle query")
		return
	}

	result, err := h.service.Read(r.Context(), user.Username, user.Groups, query)
	if err != nil {
		h.writeReadError(w, r, err)
		return
	}
	h.writePage(w, r, result)
}

// parseAuditLifecycleQuery validates the bounded query surface (SI-10):
// exactly correlation_id, limit and cursor are accepted, each at most once,
// and never silently: a malformed raw query encoding is a 400 (#2825 D1) —
// but the partially parsed pairs survive so the caller can still audit the
// rejected attempt with whatever correlation identity was supplied. A
// supplied-but-empty limit or cursor is a malformed request, never an
// omitted filter (#2825 D2): only genuinely absent keys keep defaults.
func parseAuditLifecycleQuery(r *http.Request) (auditlifecycle.Query, error) {
	// URL.Query() silently drops undecodable pairs; parsing the raw query
	// rejects malformed encodings (e.g. ?cursor=%ZZ) instead of accepting a
	// request whose real content was discarded (#2825 D1, CodeRabbit #2752).
	// Go returns the successfully parsed pairs alongside the error, so the
	// invalid-read audit event still carries the supplied correlation id.
	values, parseErr := url.ParseQuery(r.URL.RawQuery)
	if parseErr != nil {
		parseErr = fmt.Errorf("%w: malformed query encoding", auditlifecycle.ErrInvalidQuery)
	}
	allowed := map[string]bool{"correlation_id": true, "limit": true, "cursor": true}
	query := auditlifecycle.Query{
		CorrelationID: values.Get("correlation_id"),
		Cursor:        values.Get("cursor"),
	}
	for key, items := range values {
		if !allowed[key] || len(items) != 1 {
			return query, fmt.Errorf("%w: unsupported or duplicated query parameter %q", auditlifecycle.ErrInvalidQuery, key)
		}
	}
	// A SUPPLIED key with an empty value is a malformed request, not an
	// omitted filter (#2825 D2); only genuinely absent keys keep defaults.
	for _, key := range []string{"correlation_id", "cursor"} {
		if supplied, present := values[key]; present && supplied[0] == "" {
			return query, fmt.Errorf("%w: %s must not be empty when supplied", auditlifecycle.ErrInvalidQuery, key)
		}
	}
	if rawLimit, present := values["limit"]; present {
		// Presence, not emptiness, decides: an explicitly requested empty
		// limit (?limit=) is a malformed request, not "use the default".
		if rawLimit[0] == "" {
			return query, fmt.Errorf("%w: limit must be an integer", auditlifecycle.ErrInvalidQuery)
		}
		limit, err := strconv.Atoi(rawLimit[0])
		if err != nil {
			return query, fmt.Errorf("%w: limit must be an integer", auditlifecycle.ErrInvalidQuery)
		}
		// An explicitly supplied limit must be within the wire bounds; the
		// service treats an unset (zero) limit as the default, so the bound
		// check for the explicit value happens here (SI-10).
		if limit < 1 || limit > auditlifecycle.MaxPageLimit {
			return query, fmt.Errorf("%w: limit must be between 1 and %d", auditlifecycle.ErrInvalidQuery, auditlifecycle.MaxPageLimit)
		}
		query.Limit = limit
	}
	if parseErr != nil {
		return query, parseErr
	}
	// Full validation (bounds, charset, cursor form) lives in the service so
	// every caller shares one contract.
	if _, _, err := auditlifecycle.ValidateQuery(query); err != nil {
		return query, err
	}
	return query, nil
}

func (h *ConsoleAuditLifecycleHandler) writeReadError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, auditlifecycle.ErrInvalidQuery) {
		h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid audit lifecycle query")
		return
	}
	switch auditlifecycle.StateOf(err) {
	case inventory.StateForbidden:
		h.writeState(w, r, inventory.StateForbidden)
	case inventory.StateNotFound:
		// Fail-closed not-found: unresolvable, out-of-scope or
		// correlation-spans-cases. Never another record's events.
		h.writeState(w, r, inventory.StateNotFound)
	default:
		if h.logger.GetSink() != nil {
			h.logger.Error(err, "Console audit lifecycle read failed")
		}
		h.writeState(w, r, inventory.StateUnavailable)
	}
}

func (h *ConsoleAuditLifecycleHandler) writePage(w http.ResponseWriter, r *http.Request, page auditlifecycle.Page) {
	body, err := json.Marshal(page)
	if err != nil {
		h.logger.Error(err, "encode Console audit lifecycle response")
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}
	if int64(len(body)) > maxAuditLifecycleResponseBytes {
		h.logger.Error(fmt.Errorf("serialized Console audit lifecycle response exceeds provisional response budget"), "reject Console audit lifecycle response", "bytes", len(body))
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		h.logger.Error(err, "write Console audit lifecycle response")
	}
}

func (h *ConsoleAuditLifecycleHandler) writeState(w http.ResponseWriter, r *http.Request, state inventory.State) {
	status := http.StatusServiceUnavailable
	message := "Console audit lifecycle read unavailable"
	//nolint:exhaustive // the unhandled states share the fail-safe 503 default
	switch state {
	case inventory.StateForbidden:
		status = http.StatusForbidden
		message = "audit lifecycle read capability denied"
	case inventory.StateNotFound:
		status = http.StatusNotFound
		message = "no audit lifecycle found for the correlation id"
	}
	body, err := json.Marshal(consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	})
	if err != nil {
		h.logger.Error(err, "encode Console audit lifecycle state response", "state", state)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		h.logger.Error(err, "write Console audit lifecycle state response", "state", state)
	}
}

func (h *ConsoleAuditLifecycleHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	writeConsoleProblem(w, r, status, title, detail)
}
