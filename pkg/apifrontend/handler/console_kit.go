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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/httputil"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// Console handler kit (#2825): the shared wire mechanics of every Console
// read family. Each family previously carried byte-identical private copies
// of the problem writer, the projection response writer, the state-to-wire
// mapping and the closed-query rejector; the copies drifted (D1/D2/D3 in
// the #2825 contract) and now live here, parameterized only where behavior
// genuinely differs between families (the per-route "not found" message).

const (
	// consoleProjectionResponseBytes is the provisional serialized-response
	// safety guard shared by every Console read projection (matching
	// policyread.DefaultInventoryResponseBytes).
	consoleProjectionResponseBytes = 2 << 20
	// consoleProjectionUnavailableMessage is the shared fail-safe wire
	// message for Console projection reads.
	consoleProjectionUnavailableMessage = "Console projection unavailable"
	// consoleAccessForbiddenMessage is the shared fail-closed forbidden wire
	// message for the Console read handlers.
	consoleAccessForbiddenMessage = "access forbidden"
)

// writeConsoleProblem writes one RFC 7807 problem detail, carrying the
// request id for client-side correlation. Replaces the per-handler copies.
func writeConsoleProblem(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	httputil.WriteProblemFull(w, &httputil.ProblemDetail{
		Type:      "about:blank",
		Title:     title,
		Status:    status,
		Detail:    detail,
		RequestID: requestid.FromContext(r.Context()),
	})
}

// consoleProjectionResponse maps a projection state to its wire status and
// message. Explicitly listed states carry the shared contract; every other
// state (unavailable, partial, stale, future) keeps the fail-safe default
// (503 / unavailable) — a bare lookup would zero-value them and change the
// pinned partial-and-unavailable -> 503 state-only behavior (TP-2661).
// notFoundMessage varies per route family ("resource not found",
// "workflow not found", ...); every other mapping is shared contract.
func consoleProjectionResponse(state inventory.State, notFoundMessage string) (int, string) {
	switch state {
	case inventory.StateForbidden:
		return http.StatusForbidden, consoleAccessForbiddenMessage
	case inventory.StateNotFound:
		return http.StatusNotFound, notFoundMessage
	default:
		return http.StatusServiceUnavailable, consoleProjectionUnavailableMessage
	}
}

// consoleStateOf returns the bounded read state for handler classification
// (the former unavailableState / unavailableClusterState /
// remediationCaseState triples).
func consoleStateOf(err error) inventory.State {
	state := projection.StateOf(err)
	if state == "" {
		return inventory.StateUnavailable
	}
	return state
}

// rejectAnyConsoleQueryParam enforces a closed, empty query-parameter set
// (SI-10). Parsing the raw query rejects malformed encodings instead of
// silently discarding them (CodeRabbit #2752, #2825 D1). wrap is the
// family's invalid-filter sentinel; noun names the route in the message.
func rejectAnyConsoleQueryParam(rawQuery string, wrap error, noun string) error {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return fmt.Errorf("%w: malformed query encoding", wrap)
	}
	for key := range values {
		return fmt.Errorf("%w: %s reads accept no query parameters (unknown %q)", wrap, noun, key)
	}
	return nil
}

// consoleProjectionJSONParams bundles the shared Console projection
// response-writer inputs (revive argument-limit).
type consoleProjectionJSONParams struct {
	logger    logr.Logger
	w         http.ResponseWriter
	status    int
	value     any
	state     inventory.State
	budget    int64
	label     string
	requestID string
}

// writeConsoleProjectionJSON marshals and writes one bounded Console
// projection response. Every Console read handler serializes its response
// with the same encoding-failure fallback, serialized-response budget guard
// (checked before the first write so an oversized projection cannot become
// a partial success response) and write-failure observation. The two
// fail-safe 503 bodies carry the request id so the Console client can
// correlate the failure to its request (#2766 review round 1, #2825 D3).
func writeConsoleProjectionJSON(p consoleProjectionJSONParams) inventory.State {
	body, err := json.Marshal(p.value)
	if err != nil {
		p.logger.Error(err, "encode Console "+p.label+" response")
		writeConsoleProjectionFallback(p.logger, p.w, p.label, "encoding failure", p.requestID)
		return inventory.StateUnavailable
	}
	if int64(len(body)) > p.budget {
		p.logger.Error(errors.New("serialized Console "+p.label+" projection exceeds provisional response budget"), "reject Console "+p.label+" response", "bytes", len(body), "budget", p.budget)
		writeConsoleProjectionFallback(p.logger, p.w, p.label, "budget rejection", p.requestID)
		return inventory.StateUnavailable
	}
	p.w.Header().Set("Content-Type", "application/json")
	p.w.WriteHeader(p.status)
	if _, err := p.w.Write(body); err != nil {
		p.logger.Error(err, "write Console "+p.label+" response")
		return inventory.StateUnavailable
	}
	return p.state
}

// writeConsoleProjectionFallback writes the state-only unavailable
// envelope shared by the encoding-failure and budget-rejection paths.
func writeConsoleProjectionFallback(logger logr.Logger, w http.ResponseWriter, label, cause, requestID string) {
	envelope := consoleStateEnvelope{
		State:     inventory.StateUnavailable,
		RequestID: requestID,
		Message:   consoleProjectionUnavailableMessage,
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		logger.Error(err, "encode Console "+label+" "+cause+" fallback envelope")
		body = []byte(`{"state":"unavailable","message":"` + consoleProjectionUnavailableMessage + `"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	if _, err := w.Write(body); err != nil {
		logger.Error(err, "write Console "+label+" "+cause+" fallback")
	}
}
