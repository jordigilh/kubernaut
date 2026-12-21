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
	"net/http"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// Console session-transcript as-of read route (#2903,
// BR-INTERACTIVE-013). GET only (AU-9): the Go 1.22 method-pattern mux
// rejects every other method with 405 before the handler runs.
const consoleSessionTranscriptPathPattern = "/api/v1/console/sessions/{sessionID}/events"

// ConsoleSessionTranscriptHandler serves the authenticated, read-only
// Console session-transcript as-of read (#2903, BR-INTERACTIVE-013).
//
// RED PHASE SKELETON: construction and route registration exist so the
// router/middleware wiring compiles; request behavior lands in GREEN.
type ConsoleSessionTranscriptHandler struct {
	service *sessiontranscript.Service
	logger  logr.Logger
}

// NewConsoleSessionTranscriptHandler constructs the Console
// session-transcript read handler.
func NewConsoleSessionTranscriptHandler(service *sessiontranscript.Service, logger logr.Logger) http.Handler {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &ConsoleSessionTranscriptHandler{service: service, logger: logger.WithName("console-session-transcript")}
}

func (h *ConsoleSessionTranscriptHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// RED: the HTTP contract (auth, query validation, fail-closed state
	// envelopes, budget guard) lands in GREEN. 501 keeps the route
	// observable without implementing behavior.
	writeConsoleProblem(w, r, http.StatusNotImplemented, "Not Implemented", "session transcript read not implemented (RED)")
}
