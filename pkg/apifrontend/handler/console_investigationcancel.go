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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/httputil"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/remediationcase"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// Console investigation cancellation route (#2370, BR-API-022).
const (
	// consoleInvestigationCancelPathPattern is the route pattern registered
	// on the shared authenticated Console middleware tier. POST only: the
	// Go 1.22 method-pattern mux rejects every other method with 405 before
	// the handler runs.
	consoleInvestigationCancelPathPattern = "/api/v1/console/investigations/{rrID}/cancel"
)

// ConsoleInvestigationCancelHandler serves the authenticated, browser-safe,
// idempotent interactive-investigation cancellation (#2370, BR-API-022).
//
// The route exists because browser unload delivery (`pagehide` /
// `beforeunload` + `fetch(..., {keepalive: true})`) cannot reliably carry the
// MCP request semantics the console's ordinary investigation path requires
// (MCP session affinity). This endpoint needs neither a request body nor any
// MCP session header: AF owns the pooled KA MCP session keyed by
// (rr_id, username), so a body-less same-origin POST through the normal
// production auth boundary is a complete, browser-lifecycle-safe request.
//
// Cancellation semantics are delegated unchanged to KA's existing
// kubernaut_investigate action=cancel handler: session release
// (reason=explicit), AgentSession terminal transition and the
// aiagent.interactive.completed audit event are preserved. This handler adds
// only the browser-safe HTTP contract on top:
//
//   - authorization parity with the MCP bridge (AC-6, #2370 review finding
//     1): the same ConsoleAuthorizer + per-tool SAR gates checkRBAC
//     (mcp_bridge.go) enforces for the kubernaut_cancel tool are enforced
//     here BEFORE any RR read, so the route cannot become an unauthenticated
//     oracle for RR existence or driver state, and a role lacking the cancel
//     capability cannot cancel through a side door.
//   - active-driver authorization is enforced KA-side (SEC-CRIT-01); a
//     session_active rejection maps to 403 and leaves the session untouched.
//   - already-terminal state is a safe idempotent result: KA's typed
//     not_found no-active-driver error (the #2370 KA change — the
//     pre-existing plain error was redacted by ErrorBoundary to an opaque
//     internal_error) maps to 200 {"status":"cancelled","idempotent":true}.
//     A terminal RemediationRequest is NOT short-circuited: its interactive
//     driver may still be active and is cancelled like any other (#2370
//     CodeRabbit F8).
//   - unknown RR, malformed references, and downstream failures fail closed.
type ConsoleInvestigationCancelHandler struct {
	client     ka.MCPClient
	reader     crclient.Client
	namespace  string
	authorizer auth.ToolAuthorizer
	finalizer  ISPhaseFinalizer
	auditor    audit.Emitter
	logger     logr.Logger

	// attemptsMu/attempts track RRs for which this process dispatched a
	// cancel to KA WITHOUT receiving a definitive typed denial — the cancel
	// may have committed even though the reply was lost (transport error,
	// 503). A later retry's typed not_found is then most plausibly our own
	// committed-but-unacknowledged cancel, so the retry finalizes the IS
	// (#2370 CodeRabbit round 3, AUrHP). Entries expire after
	// cancelAttemptTTL and are cleared on definitive denials (KA provably
	// did not commit) and on finalized outcomes.
	attemptsMu sync.Mutex
	attempts   map[string]time.Time
}

// cancelAttemptTTL bounds how long a lost-reply attempt can influence a
// retry. The browser's unload retry storm spans seconds; ten minutes covers
// reconnect-driven retries while keeping the map small.
const cancelAttemptTTL = 10 * time.Minute

// NewConsoleInvestigationCancelHandler constructs the Console
// investigation-cancel route handler. A nil ka client or nil K8s reader is a
// valid construction — the route stays registered and fails closed
// unavailable, mirroring the Console read-family nil-source contract. A nil
// authorizer fails every request closed (403), mirroring checkRBAC's
// "no authorizer configured" denial. A nil finalizer skips IS finalization
// (logged on success paths): the cancellation itself is the primary
// contract, finalization is best-effort.
func NewConsoleInvestigationCancelHandler(client ka.MCPClient, reader crclient.Client, namespace string, authorizer auth.ToolAuthorizer, finalizer ISPhaseFinalizer, auditor audit.Emitter, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsoleInvestigationCancelHandler{
		client:     client,
		reader:     reader,
		namespace:  namespace,
		authorizer: authorizer,
		finalizer:  finalizer,
		auditor:    auditor,
		logger:     logger.WithName("console-investigation-cancel"),
		attempts:   make(map[string]time.Time),
	}
}

// markCancelAttempt records that a cancel was dispatched to KA for rrID
// before the outcome is known.
func (h *ConsoleInvestigationCancelHandler) markCancelAttempt(rrID string) {
	h.attemptsMu.Lock()
	defer h.attemptsMu.Unlock()
	if h.attempts == nil {
		h.attempts = make(map[string]time.Time)
	}
	// Prune expired entries so the map stays bounded by live attempts.
	now := time.Now()
	for id, at := range h.attempts {
		if now.Sub(at) > cancelAttemptTTL {
			delete(h.attempts, id)
		}
	}
	h.attempts[rrID] = now
}

// clearCancelAttempt drops the marker on definitive non-commitment.
func (h *ConsoleInvestigationCancelHandler) clearCancelAttempt(rrID string) {
	h.attemptsMu.Lock()
	defer h.attemptsMu.Unlock()
	delete(h.attempts, rrID)
}

// consumeCancelAttempt reports (and drops) whether this process dispatched
// an unresolved cancel attempt for rrID.
func (h *ConsoleInvestigationCancelHandler) consumeCancelAttempt(rrID string) bool {
	h.attemptsMu.Lock()
	defer h.attemptsMu.Unlock()
	at, ok := h.attempts[rrID]
	if !ok {
		return false
	}
	delete(h.attempts, rrID)
	return time.Since(at) <= cancelAttemptTTL
}

// consoleInvestigationCancelResponse is the success wire shape.
type consoleInvestigationCancelResponse struct {
	Status     string `json:"status"`
	Idempotent bool   `json:"idempotent"`
	SessionID  string `json:"session_id,omitempty"`
	RequestID  string `json:"request_id"`
}

func (h *ConsoleInvestigationCancelHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user := auth.UserIdentityFromContext(r.Context())
	if user == nil {
		h.writeProblem(w, r, http.StatusUnauthorized, "Unauthorized", "authentication required")
		return
	}

	// Authorization parity with the MCP bridge (AC-6, #2370 review
	// finding 1): the same Console + per-tool SAR gates checkRBAC
	// enforces for the kubernaut_cancel tool, applied BEFORE the RR read
	// so the route cannot serve as an existence/driver-state oracle, and
	// a role without the cancel capability has no side door.
	if err := authorizeConsoleTool(r.Context(), h.authorizer, "kubernaut_cancel", user); err != nil {
		h.logger.Info("investigation cancellation denied", "rr_id", r.PathValue("rrID"), "username", user.Username, "reason", err.Error())
		h.emitAuthDenied(r.Context(), user, "console_cancel_authorization")
		h.writeProblem(w, r, http.StatusForbidden, "Forbidden", "not authorized to cancel investigations")
		return
	}

	// Closed, empty query parameter set (SI-10), matching the exact-read
	// Console routes: the keepalive unload POST carries no query either, so
	// only genuinely malformed clients are rejected here.
	if err := consoleInvestigationCancelRejectQuery(r); err != nil {
		h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "investigation cancellation accepts no query parameters")
		return
	}

	rrID := r.PathValue("rrID")
	if err := remediationcase.ValidateRRID(rrID); err != nil {
		h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid remediation case id")
		return
	}

	// The request body is intentionally ignored: the browser-safe contract
	// is a body-less (or empty-bodied) keepalive POST, and no cancellation
	// input exists beyond the rr_id path segment. maxBodyMiddleware already
	// bounds anything a client does send.

	if h.client == nil || h.reader == nil || h.namespace == "" {
		h.logger.Info("investigation cancellation unavailable: missing KA client or K8s reader (fail closed)",
			"rr_id", rrID)
		h.writeProblem(w, r, http.StatusServiceUnavailable, "Unavailable", "investigation cancellation unavailable")
		return
	}

	var rr remediationv1.RemediationRequest
	// #2370 CodeRabbit F5: bound the RR read with the same timeout the
	// KA invocation uses — a stalled apiserver must not hang the unload
	// request past the pooled tool-call budget. A deadline error follows
	// the existing fail-closed 503 path.
	readCtx, cancelRead := context.WithTimeout(r.Context(), tools.PooledToolCallTimeout)
	defer cancelRead()
	if err := h.reader.Get(readCtx, crclient.ObjectKey{Namespace: h.namespace, Name: rrID}, &rr); err != nil {
		if apierrors.IsNotFound(err) {
			h.writeProblem(w, r, http.StatusNotFound, "Not Found", "remediation case not found")
			return
		}
		h.logger.Error(err, "investigation cancellation RR read failed (fail closed)", "rr_id", rrID)
		h.writeProblem(w, r, http.StatusServiceUnavailable, "Unavailable", "investigation cancellation unavailable")
		return
	}

	// #2370 CodeRabbit F8: no terminal-RR short-circuit. An analyzing RR can
	// time out (terminal OverallPhase) while its interactive driver is still
	// active — returning success there would skip the requested
	// cancellation. Every request proceeds to KA: an active driver is
	// cancelled (even for a terminal RR), and no driver yields KA's typed
	// not_found, which serveInvokeError maps to the idempotent 200. The RR
	// read above remains purely the existence check (404, SI-10).

	// Bound the KA invocation the same way every pooled tool call is
	// bounded (tools.PooledToolCallTimeout): the socket write deadline set
	// by writeDeadlineMiddleware does not bound a blocked downstream call,
	// and an unbounded hang would stall the browser's unload retry (#2370
	// review finding 2).
	invokeCtx, cancelInvoke := context.WithTimeout(r.Context(), tools.PooledToolCallTimeout)
	defer cancelInvoke()
	result, err := h.client.InvokeAction(invokeCtx, ka.InvokeActionArgs{
		RRID:   rrID,
		Action: "cancel",
	})
	if err != nil {
		h.serveInvokeError(w, r, user, rrID, err)
		return
	}

	status := result.Status
	if status == "" {
		status = "cancelled"
	}
	h.emitAudit(r.Context(), user, rrID, result.SessionID, status, "success")
	h.clearCancelAttempt(rrID)

	// #2370 CodeRabbit F4: record the InvestigationSession as Cancelled
	// after a successful authorized cancel — the route bypasses the MCP
	// bridge, so the bridge's kubernaut_cancel finalization never runs.
	// The force variant wins the race against a reconciler-written
	// Completed; plain finalizers (test doubles) keep the skip-terminal
	// semantics. Denials and idempotent outcomes never reach here: the
	// session is left unchanged (or already terminal with no driver
	// action to record). Best-effort: a finalization error is logged,
	// never fails the 200.
	//
	// #2370 CodeRabbit round 2 (AT08_): the finalizer must NOT reuse the
	// request context — the browser tears the connection down right after
	// the unload POST, which cancels r.Context() and would abort the K8s
	// writes mid-flight, leaving an unrecoverable wrong phase (a retry
	// takes the no-driver branch and skips finalization). Detach with
	// context.WithoutCancel and a fresh bounded timeout.
	finalizeCtx, cancelFinalize := context.WithTimeout(context.WithoutCancel(r.Context()), tools.PooledToolCallTimeout)
	defer cancelFinalize()
	h.finalizeCancelled(finalizeCtx, rrID)

	h.writeCancelled(w, r, user, rrID, result.SessionID, false)
}

// finalizeCancelled transitions the RR's InvestigationSession(s) to
// Cancelled, preferring the force finalizer when available.
func (h *ConsoleInvestigationCancelHandler) finalizeCancelled(ctx context.Context, rrID string) {
	if h.finalizer == nil {
		h.logger.Info("investigation cancellation: no IS finalizer wired; skipping IS finalization",
			"rr_id", rrID)
		return
	}
	if ff, ok := h.finalizer.(ISPhaseForceFinalizer); ok {
		if err := ff.ForceFinalizeSessionsByRR(ctx, h.namespace, rrID, isv1alpha1.SessionPhaseCancelled); err != nil {
			h.logger.Error(err, "IS CRD forced cancellation finalization failed (best-effort)", "rr_id", rrID)
		}
		return
	}
	if err := h.finalizer.FinalizeSessionByRR(ctx, h.namespace, rrID, isv1alpha1.SessionPhaseCancelled); err != nil {
		h.logger.Error(err, "IS CRD cancellation finalization failed (best-effort)", "rr_id", rrID)
	}
}

// serveInvokeError maps KA's typed MCP tool errors onto the browser-safe HTTP
// contract. Classification uses the typed *ka.ToolError the pooled client
// builds from KA's "<code>: <message>" wire format (#2370 CodeRabbit F7) —
// transport errors are never ToolErrors, so they can only reach the
// fail-closed default, never the idempotent-success branch. Order matters:
// rr_not_found is matched before the shorter not_found code.
func (h *ConsoleInvestigationCancelHandler) serveInvokeError(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, rrID string, err error) {
	toolErr, isToolErr := ka.AsToolError(err)
	if isToolErr {
		switch toolErr.Code {
		case "rr_not_found":
			h.writeProblem(w, r, http.StatusNotFound, "Not Found", "remediation case not found")
			return
		case "session_active":
			// SEC-CRIT-01 / AC-6: only the active driver may cancel. The
			// session is unchanged; the other driver's identity is logged
			// server-side only, never echoed to the caller. A definitive
			// denial: KA did NOT commit our cancel, so a later not_found
			// must not be attributed to us (#2370 CodeRabbit AUrHP).
			h.clearCancelAttempt(rrID)
			h.logger.Info("investigation cancellation rejected: caller is not the active driver",
				"rr_id", rrID, "username", user.Username)
			h.emitAudit(r.Context(), user, rrID, "", "rejected", "failure")
			h.writeProblem(w, r, http.StatusForbidden, "Forbidden", "investigation is driven by another user")
			return
		case "forbidden":
			// KA-side RBAC denial (ErrCodeForbidden): fail closed as 403, not
			// the generic 503 (#2370 review finding 7). Definitive
			// non-commitment — clear the attempt marker (AUrHP).
			h.clearCancelAttempt(rrID)
			h.logger.Info("investigation cancellation rejected: KA-side RBAC denial",
				"rr_id", rrID, "username", user.Username)
			h.emitAudit(r.Context(), user, rrID, "", "rejected", "failure")
			h.writeProblem(w, r, http.StatusForbidden, "Forbidden", "not authorized to cancel investigations")
			return
		case "not_found":
			// No active driver session: already cancelled / terminal — the
			// safe idempotent result (#2370). If this process previously
			// dispatched a cancel whose reply was lost (AUrHP), that
			// not_found is most plausibly our own committed cancel: finalize
			// the IS now — a retry is the only repair path, because this
			// branch is where a lost reply's retry lands. Without a prior
			// attempt, the session ended without this request's
			// cancellation (expiry, another driver) and is left to its own
			// terminal record.
			if h.consumeCancelAttempt(rrID) {
				finalizeCtx, cancelFinalize := context.WithTimeout(context.WithoutCancel(r.Context()), tools.PooledToolCallTimeout)
				defer cancelFinalize()
				h.finalizeCancelled(finalizeCtx, rrID)
			}
			h.emitAudit(r.Context(), user, rrID, "", "already_cancelled", "success")
			h.writeCancelled(w, r, user, rrID, "", true)
			return
		}
	}
	// #2370 CodeRabbit round 3 (AUrHP): the outcome is UNKNOWN — KA may
	// have committed the cancel before the transport failed (or returned a
	// reply we could not parse). Mark the attempt so a retry's typed
	// not_found finalizes the IS; that retry is the only repair path.
	h.markCancelAttempt(rrID)
	h.logger.Error(err, "investigation cancellation KA invocation failed (fail closed)", "rr_id", rrID)
	h.emitAudit(r.Context(), user, rrID, "", "unavailable", "failure")
	h.writeProblem(w, r, http.StatusServiceUnavailable, "Unavailable", "investigation cancellation unavailable")
}

func (h *ConsoleInvestigationCancelHandler) writeCancelled(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, rrID, sessionID string, idempotent bool) {
	body, err := json.Marshal(consoleInvestigationCancelResponse{
		Status:     "cancelled",
		Idempotent: idempotent,
		SessionID:  sessionID,
		RequestID:  requestid.FromContext(r.Context()),
	})
	if err != nil {
		h.logger.Error(err, "encode investigation cancellation response", "rr_id", rrID)
		h.writeProblem(w, r, http.StatusServiceUnavailable, "Unavailable", "investigation cancellation unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		h.logger.Error(err, "write investigation cancellation response", "rr_id", rrID, "username", user.Username)
	}
}

// emitAudit emits the existing ka.result_received cancellation audit event
// (result_type=cancelled), mirroring tools.HandleCancel's emission so the
// browser-safe path is as auditable as the explicit MCP cancel (AU-2/AU-3,
// AC-12). Fire-and-forget per the Emitter contract.
func (h *ConsoleInvestigationCancelHandler) emitAudit(ctx context.Context, user *auth.UserIdentity, rrID, sessionID, status, outcome string) {
	if h.auditor == nil {
		return
	}
	detail := map[string]string{
		"rr_id":             rrID,
		"action":            "cancel",
		"session_id":        sessionID,
		"status":            status,
		"ka_correlation_id": sessionID,
		"delegation_type":   "interactive",
		"tool_outcome":      outcome,
		"result_type":       "cancelled",
		"delivery":          "console_browser_safe",
	}
	h.auditor.Emit(ctx, &audit.Event{
		Type:   audit.EventKAResultReceived,
		UserID: user.Username,
		// #2370 CodeRabbit F2: the typed ka.result_received payload drops
		// Detail["rr_id"], and StoreAdapter's correlation fallback mints a
		// random UUID when both fields are empty — the terminal/no-driver
		// outcomes (empty session IDs) were uncorrelated. Set both
		// explicitly so every outcome reconstructs by remediation_id
		// (CC7.2).
		CorrelationID: rrID,
		RequestID:     requestid.FromContext(ctx),
		Detail:        detail,
	})
}

// emitAuthDenied emits the EventAuthAccessDenied audit event on an
// authorization denial, mirroring console_access.go's deny (AU-12).
func (h *ConsoleInvestigationCancelHandler) emitAuthDenied(ctx context.Context, user *auth.UserIdentity, reason string) {
	if h.auditor == nil {
		return
	}
	h.auditor.Emit(ctx, &audit.Event{
		Type:   audit.EventAuthAccessDenied,
		UserID: user.Username,
		Detail: map[string]string{
			"endpoint": "console-investigation-cancel",
			"reason":   reason,
		},
	})
}

func (h *ConsoleInvestigationCancelHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	httputil.WriteProblemFull(w, &httputil.ProblemDetail{
		Type:      "about:blank",
		Title:     title,
		Status:    status,
		Detail:    detail,
		RequestID: requestid.FromContext(r.Context()),
	})
}

// consoleInvestigationCancelRejectQuery enforces the route's closed, empty
// query parameter set.
func consoleInvestigationCancelRejectQuery(r *http.Request) error {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return fmt.Errorf("malformed query encoding")
	}
	for key := range values {
		return fmt.Errorf("unsupported query parameter %q", key)
	}
	return nil
}
