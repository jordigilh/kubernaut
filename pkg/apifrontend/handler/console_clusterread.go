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
	"net/http"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/clusterread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const consoleClusterListPath = "/api/v1/console/clusters"

// ConsoleClusterReadHandler serves the authenticated, same-origin Console
// fleet-registry cluster identity/classification projection routes
// (DD-AF-020, Issue #2750, BR-API-021).
type ConsoleClusterReadHandler struct {
	service *clusterread.Service
	logger  logr.Logger
}

// NewConsoleClusterReadHandler constructs the Console cluster read operations.
func NewConsoleClusterReadHandler(service *clusterread.Service, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsoleClusterReadHandler{service: service, logger: logger.WithName("console-cluster-read")}
}

func (h *ConsoleClusterReadHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user := auth.UserIdentityFromContext(r.Context())
	if user == nil {
		h.writeProblem(w, r, http.StatusUnauthorized, "Unauthorized", "authentication required")
		return
	}
	if h.service == nil {
		h.writeState(w, r, inventory.StateUnavailable)
		return
	}

	eventType := clusterReadEventType(r.URL.Path)
	clusterID := r.PathValue("clusterID")
	state := inventory.StateUnavailable
	ctx := projection.WithAuditBoundary(r.Context())
	ctx = projection.WithRequestID(ctx, requestid.FromContext(r.Context()))
	r = r.WithContext(ctx)
	defer func() {
		if eventType != "" {
			h.service.EmitReadAudit(ctx, user, eventType, clusterID, state)
		}
	}()

	switch {
	case r.URL.Path == consoleClusterListPath:
		if r.URL.RawQuery != "" {
			// The list read is parameterless by contract; any raw query
			// content is a permanent caller defect (SI-10), not a retryable
			// state. RawQuery is checked before parsing so a malformed
			// query string that decodes to zero parameters is still
			// rejected.
			h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "cluster list read accepts no query parameters")
			return
		}
		state = h.serveClusterList(w, r, user)
	case clusterID != "":
		state = h.serveClusterGet(w, r, user, clusterID)
	default:
		h.writeProblem(w, r, http.StatusNotFound, "Not Found", "Console cluster read route not found")
	}
}

func (h *ConsoleClusterReadHandler) serveClusterList(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity) inventory.State {
	result, err := h.service.ListClusters(r.Context(), user)
	if err != nil {
		h.writeServiceError(w, r, err)
		return consoleStateOf(err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

func (h *ConsoleClusterReadHandler) serveClusterGet(w http.ResponseWriter, r *http.Request, user *auth.UserIdentity, clusterID string) inventory.State {
	result, err := h.service.GetCluster(r.Context(), user, clusterID)
	if err != nil {
		if errors.Is(err, clusterread.ErrInvalidClusterID) {
			h.writeProblem(w, r, http.StatusBadRequest, "Invalid request", "invalid cluster id")
			return inventory.StateUnavailable
		}
		h.writeServiceError(w, r, err)
		return consoleStateOf(err)
	}
	return h.writeJSON(w, r, http.StatusOK, result, result.State)
}

func (h *ConsoleClusterReadHandler) writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	state := consoleStateOf(err)
	h.writeState(w, r, state)
	if status, _ := consoleProjectionResponse(state, "resource not found"); status >= http.StatusInternalServerError {
		h.logger.Error(err, "Console cluster projection read failed", "state", state)
	}
}

func (h *ConsoleClusterReadHandler) writeProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	writeConsoleProblem(w, r, status, title, detail)
}

func (h *ConsoleClusterReadHandler) writeState(w http.ResponseWriter, r *http.Request, state inventory.State) {
	status, message := consoleProjectionResponse(state, "resource not found")
	_ = h.writeJSON(w, r, status, consoleStateEnvelope{
		State: state, RequestID: requestid.FromContext(r.Context()), Message: message,
	}, state)
}

func (h *ConsoleClusterReadHandler) writeJSON(w http.ResponseWriter, request *http.Request, status int, value any, state inventory.State) inventory.State {
	return writeConsoleProjectionJSON(consoleProjectionJSONParams{
		logger: h.logger, w: w, status: status, value: value, state: state,
		budget: consoleProjectionResponseBytes, label: "cluster", requestID: requestid.FromContext(request.Context()),
	})
}

func clusterReadEventType(path string) audit.EventType {
	switch path {
	case consoleClusterListPath:
		return audit.EventConsoleClusterListRead
	case "":
		return ""
	default:
		if len(path) > len(consoleClusterListPath)+1 && path[:len(consoleClusterListPath)+1] == consoleClusterListPath+"/" {
			return audit.EventConsoleClusterGetRead
		}
		return ""
	}
}
