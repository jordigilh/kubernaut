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

// HTTP handler for GET /api/v1/remediation-history/executions.
//
// Issue #2833 Milestone B — audit-sourced execution-history projection query.
//
// BR-AUDIT-005 v2.0: reconstruction from immutable audit events only.
// SOC2 CC7.2 (reconstruction completeness), FedRAMP AU-3 (record content),
// AU-11 (window honesty: echo the bounds actually served, surface retrieval-
// cap truncation, never imply a total), SI-10 (invalid parameters fail
// closed with 400 problem+json).
//
// Query modes:
//   - exact-identity: correlationId present — reconstruct every execution
//     row for one remediation lifecycle (no window applied).
//   - name-keyed: executionId present without correlationId — every
//     execution row whose recorded execution_name matches, across the
//     candidate correlations carrying that name (no window applied); the
//     AF console history detail read's single keyed lookup (#2842).
//   - windowed LIST: neither identity key — all executions whose audit
//     events fall within the effective (tier 2) window; this is the surface
//     the AF console history list needs for DELETED executions.
//
// This handler orchestrates: parse/validate params (SI-10), query audit
// events, project rows via pkg/datastorage/reconstruction, order newest
// first, page with an opaque cursor, and echo the window actually served.
package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/go-faster/jx"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/reconstruction"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server/response"
)

// executionHistoryCorrelationPattern mirrors the OpenAPI correlationId
// pattern (SI-10: a malformed correlation id is never a real RR name).
// C7 (CodeRabbit openapi_spec_data.yaml:1361): RemediationRequest names are
// lowercase DNS-1123 SUBDOMAINS — Kubernetes accepts dotted names (rr.prod)
// and the audit producer records them verbatim as correlation_id, so the
// exact-mode validation must accept every name the producer can write:
// dot-separated labels, each alnum-first/last.
var executionHistoryCorrelationPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// Opaque-cursor paging bounds for the execution-history LIST.
const (
	defaultExecutionHistoryLimit = 50
	maxExecutionHistoryLimit     = 200
)

// executionHistoryRequest holds the parsed, validated request parameters.
type executionHistoryRequest struct {
	correlationID string
	executionID   string
	clusterID     string
	tier1Window   time.Duration
	tier2Window   time.Duration
	limit         int
	cursor        executionHistoryCursor
}

// maxWFExecutionNameParamLength is the K8s object-name bound on the
// WorkflowExecution CRD's metadata.name (round 5, #4916597824 — the decode
// seam enforces the same bound on payload execution_name values).
const maxWFExecutionNameParamLength = 253

// executionHistoryCursor is the decoded opaque pagination cursor: the sort
// key of the last row served on the previous page (rows are ordered newest
// first by recorded execution time, tie-broken by cluster id, namespace,
// execution name, then correlation id — the composite identity tie-break
// separates fleet clusters sharing the same RR+WFE names, D6 #4905414516;
// the correlation tie-break separates zero-time marker rows that share no
// other key). Marker rows have no recorded execution time (zero key); the
// zero flag marks such cursors as server-minted so decode can still reject
// garbage (#2833 round 1 Major 3).
//
// C5-L6 (#4908387212): Since/Until carry the FIRST page's window bounds for
// windowed-mode continuations, so the lower bound is computed once per page
// sequence instead of per request (elapsed time between pages used to move
// the bound forward and silently drop boundary rows). They are minted only
// in windowed mode (the identity modes — correlation and execution-name
// keyed, #2842 — apply no bounds) and are validated
// on continuation (width == the request's tier2 window, until not in the
// future). They are QUERY bounds only: cursorKeysEqual never compares them
// — position equality is sort-key-only.
type executionHistoryCursor struct {
	Time         time.Time  `json:"t"`
	ClusterID    string     `json:"cl,omitempty"`
	Namespace    string     `json:"n"`
	ExecutionKey string     `json:"e"`
	Correlation  string     `json:"c"`
	Zero         bool       `json:"z,omitempty"`
	Since        *time.Time `json:"s,omitempty"`
	Until        *time.Time `json:"u,omitempty"`
}

// hasBounds reports whether the cursor carries first-page window bounds.
func (c executionHistoryCursor) hasBounds() bool {
	return c.Since != nil && c.Until != nil
}

// encodeCursor renders the cursor as an opaque base64url token.
func (c executionHistoryCursor) encode() string {
	c.Zero = c.Time.IsZero()
	raw, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodeExecutionHistoryCursor parses an opaque cursor, rejecting any token
// that is not a well-formed server-minted cursor (SI-10). A zero-time key is
// legitimate ONLY when the server minted it with the zero flag — the minted
// key may still carry namespace/execution identity (an identity-bearing row
// with no recorded execution time, e.g. a selection-only chain; #2833 round 3
// Major: rejecting identity-bearing zero keys 400'd the server's own
// cursors). A bare zero-time payload without the flag is garbage.
func decodeExecutionHistoryCursor(raw string) (executionHistoryCursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return executionHistoryCursor{}, fmt.Errorf("cursor is not valid base64url")
	}
	var cursor executionHistoryCursor
	if err := json.Unmarshal(decoded, &cursor); err != nil {
		return executionHistoryCursor{}, fmt.Errorf("cursor is not a valid opaque pagination cursor")
	}
	if cursor.Time.IsZero() && !cursor.Zero {
		return executionHistoryCursor{}, fmt.Errorf("cursor is not a valid opaque pagination cursor")
	}
	return cursor, nil
}

// cursorKeysEqual reports whether two sort keys are the same served position.
// Explicit field-wise comparison with time.Time.Equal (instant equality):
// structurally comparing time.Time would distinguish the same instant stored
// with different monotonic/location internals (#2833 R2 Finding 5). The
// C5-L6 Since/Until bounds are DELIBERATELY excluded: position equality is
// sort-key-only; the bounds only feed the audit-event query.
func cursorKeysEqual(a, b executionHistoryCursor) bool {
	if !a.Time.Equal(b.Time) {
		return false
	}
	if a.ClusterID != b.ClusterID {
		return false
	}
	if a.Namespace != b.Namespace || a.ExecutionKey != b.ExecutionKey || a.Correlation != b.Correlation {
		return false
	}
	return a.Zero == b.Zero
}

// HandleGetExecutionHistory handles GET /api/v1/remediation-history/executions.
//
// Query Parameters (all optional):
//   - correlationId: switch to exact-identity reconstruction mode
//   - executionId: switch to name-keyed mode (#2842) — every execution row
//     whose recorded execution_name equals this value, across the candidate
//     correlations carrying that name; no window is applied. Composable with
//     correlationId (the chain read stays correlation-exact; the name filter
//     narrows the served rows) and clusterId.
//   - tier1Window: default "24h" (mirrors the context route's two-tier style)
//   - tier2Window: default "2160h"; the effective LIST window
//   - clusterId: optional fleet scoping filter (Issue #1802)
//   - limit: page size, default 50, max 200
//   - cursor: opaque pagination cursor
func (h *Handler) HandleGetExecutionHistory(w http.ResponseWriter, r *http.Request) {
	req, ok := h.parseExecutionHistoryRequest(w, r)
	if !ok {
		return
	}

	now := time.Now().UTC()
	ctx := r.Context()

	// C5-L6 (#4908387212): resolve the window bounds ONCE per page sequence:
	// windowed continuations reuse the cursor's first-page bounds instead of
	// recomputing from a later clock reading (which silently dropped boundary
	// rows between pages). Identity modes (correlation, executionId) apply no
	// bounds.
	since, until, ok := h.resolveHistoryBounds(w, req, now)
	if !ok {
		return
	}

	chains, eventsTruncated, ok := h.queryExecutionHistoryChains(w, ctx, req, since, until)
	if !ok {
		return
	}

	observedAt := time.Now().UTC()
	allRows := h.projectExecutionRows(chains, observedAt)
	// #2842 CodeRabbit F3: in KEYED mode, a candidate chain whose WFE
	// events decodable-but-unnamable (execution_name empty — required-field
	// omissions already surface via the skip signal) must weaken the miss
	// classification BEFORE the keyed filter deletes those rows: the
	// unreadable identity may BE the requested execution, so a keyed miss
	// over such a population can never claim confirmed absence. LIST and
	// correlation modes make no absence claim, so they stay on the
	// undecodable-skip signal alone.
	identityLoss := chainsHaveUndecodableWFEIdentity(chains)
	if req.executionID != "" {
		identityLoss = identityLoss || chainsHaveUnnamedWFEIdentity(chains)
	}
	// #2842: the name-keyed filter runs on the PROJECTED rows so the whole
	// correlation chain still feeds reconstruction (RO/EM verification
	// events carry no execution_name) while only the named execution's rows
	// are served. Rows whose execution_name could not be reconstructed
	// (marker rows) never match a keyed read.
	if req.executionID != "" {
		allRows = filterRowsByExecutionName(allRows, req.executionID)
	}
	sortExecutionHistoryRows(allRows)

	meta := executionHistoryPageMeta{
		since:           since,
		until:           until,
		eventsTruncated: eventsTruncated,
		identityLoss:    identityLoss,
	}
	page, nextCursor := pageExecutionHistoryRows(allRows, req, since, until)

	h.writeExecutionHistoryResponse(w, req, page, nextCursor, meta)
}

// keyedMode reports whether the request selects an identity mode (correlation
// or execution-name keyed, #2842): unbounded, window.applied=false, and
// minted cursors carry no window bounds. A windowed-mode cursor (carrying
// first-page bounds) replayed against a keyed request is accepted with its
// bounds ignored — the pre-existing correlation-mode precedent (rows are
// globally sort-key ordered, so pagination stays consistent); the inverse
// (bounds-less keyed cursor into windowed mode) is rejected 400 by
// resolveHistoryBounds.
func (r executionHistoryRequest) keyedMode() bool {
	return r.correlationID != "" || r.executionID != ""
}

// filterRowsByExecutionName narrows projected rows to the named execution
// (#2842). Exact-match on the reconstructed execution_name; marker rows
// (unreconstructable name) never match.
func filterRowsByExecutionName(rows []ogenclient.ExecutionHistoryProjection, executionID string) []ogenclient.ExecutionHistoryProjection {
	filtered := make([]ogenclient.ExecutionHistoryProjection, 0, len(rows))
	for i := range rows {
		if rows[i].ExecutionName.IsSet() && rows[i].ExecutionName.Value == executionID {
			filtered = append(filtered, rows[i])
		}
	}
	return filtered
}

// cursorBoundFreshnessTolerance bounds how far a cursor's first-page upper
// bound may sit in the future: the bound is minted from the serving clock, so
// clock skew between mint and continuation of more than this is a forged or
// foreign token (SI-10).
const cursorBoundFreshnessTolerance = time.Minute

// resolveHistoryBounds computes the audit-event query bounds for one request
// (C5-L6, #4908387212): correlation mode is unbounded; a windowed first page
// computes from now; a windowed CONTINUATION must carry the first page's
// bounds on its cursor and they must match the requested window width, with
// an upper bound not in the future beyond the skew tolerance. A windowed
// continuation without cursor bounds is a malformed or cross-mode token —
// 400, never a silent recompute (which would move the bound and drop rows).
func (h *Handler) resolveHistoryBounds(w http.ResponseWriter, req executionHistoryRequest, now time.Time) (time.Time, time.Time, bool) {
	if req.keyedMode() {
		return time.Time{}, time.Time{}, true
	}
	cursorPresent := !req.cursor.Time.IsZero() || req.cursor.Zero
	if !cursorPresent {
		return now.Add(-req.tier2Window), now, true
	}
	if !req.cursor.hasBounds() {
		response.WriteRFC7807Error(w, http.StatusBadRequest,
			"invalid-parameter", "Invalid Parameter",
			"cursor does not carry the window bounds of its page sequence", h.logger)
		return time.Time{}, time.Time{}, false
	}
	since, until := *req.cursor.Since, *req.cursor.Until
	if until.Sub(since) != req.tier2Window {
		response.WriteRFC7807Error(w, http.StatusBadRequest,
			"invalid-parameter", "Invalid Parameter",
			"cursor window bounds do not match the requested tier2Window", h.logger)
		return time.Time{}, time.Time{}, false
	}
	if until.After(now.Add(cursorBoundFreshnessTolerance)) {
		response.WriteRFC7807Error(w, http.StatusBadRequest,
			"invalid-parameter", "Invalid Parameter",
			"cursor window bounds extend into the future", h.logger)
		return time.Time{}, time.Time{}, false
	}
	return since, until, true
}

// parseExecutionHistoryRequest parses and validates the query parameters,
// writing an RFC 7807 error and returning ok=false on any validation
// failure (SI-10: fail closed, mirror the context route's error shapes).
// The raw query string is parsed STRICTLY first (D7, #4905414532): a
// malformed percent-encoding is a 400 problem+json BEFORE any scope
// selection — the lenient r.URL.Query() silently drops the undecodable
// pairs and would have served a request whose real content was discarded.
// An omitted correlationId and an explicitly-empty cursor remain valid
// (they mean "windowed LIST" and "first page").
func (h *Handler) parseExecutionHistoryRequest(w http.ResponseWriter, r *http.Request) (executionHistoryRequest, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		response.WriteRFC7807Error(w, http.StatusBadRequest,
			"invalid-parameter", "Invalid Parameter",
			"malformed query encoding", h.logger)
		return executionHistoryRequest{}, false
	}

	req := executionHistoryRequest{
		correlationID: q.Get("correlationId"),
		executionID:   q.Get("executionId"),
		clusterID:     q.Get("clusterId"),
	}

	if req.correlationID != "" && !executionHistoryCorrelationPattern.MatchString(req.correlationID) {
		response.WriteRFC7807Error(w, http.StatusBadRequest,
			"invalid-parameter", "Invalid Parameter",
			fmt.Sprintf("correlationId %q is not a valid RemediationRequest name", req.correlationID), h.logger)
		return executionHistoryRequest{}, false
	}

	// SI-10 (#2842): executionId is the WorkflowExecution CRD's
	// metadata.name — same lowercase DNS-1123 subdomain shape as a
	// RemediationRequest name, bounded by the K8s object-name limit.
	if !h.validateHistoryExecutionID(w, req.executionID) {
		return executionHistoryRequest{}, false
	}

	tier1Window, ok := h.parseHistoryWindow(w, q, "tier1Window", defaultTier1Window)
	if !ok {
		return executionHistoryRequest{}, false
	}
	tier2Window, ok := h.parseHistoryWindow(w, q, "tier2Window", defaultTier2Window)
	if !ok {
		return executionHistoryRequest{}, false
	}
	if detail, ok := validateWindows(tier1Window, tier2Window); !ok {
		response.WriteRFC7807Error(w, http.StatusBadRequest,
			"invalid-parameter", "Invalid Parameter", detail, h.logger)
		return executionHistoryRequest{}, false
	}
	req.tier1Window = tier1Window
	req.tier2Window = tier2Window

	limit := defaultExecutionHistoryLimit
	if raw := q.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > maxExecutionHistoryLimit {
			response.WriteRFC7807Error(w, http.StatusBadRequest,
				"invalid-parameter", "Invalid Parameter",
				fmt.Sprintf("limit must be an integer between 1 and %d", maxExecutionHistoryLimit), h.logger)
			return executionHistoryRequest{}, false
		}
		limit = parsed
	}
	req.limit = limit

	if raw := q.Get("cursor"); raw != "" {
		cursor, err := decodeExecutionHistoryCursor(raw)
		if err != nil {
			response.WriteRFC7807Error(w, http.StatusBadRequest,
				"invalid-parameter", "Invalid Parameter", err.Error(), h.logger)
			return executionHistoryRequest{}, false
		}
		req.cursor = cursor
	}

	return req, true
}

// validateHistoryExecutionID validates the optional name-keyed mode
// parameter (SI-10, #2842): a supplied executionId must be a valid
// WorkflowExecution name (lowercase DNS-1123 subdomain, ≤253 chars) or the
// request fails closed 400 problem+json before any query.
func (h *Handler) validateHistoryExecutionID(w http.ResponseWriter, executionID string) bool {
	if executionID == "" {
		return true
	}
	if len(executionID) > maxWFExecutionNameParamLength || !executionHistoryCorrelationPattern.MatchString(executionID) {
		response.WriteRFC7807Error(w, http.StatusBadRequest,
			"invalid-parameter", "Invalid Parameter",
			fmt.Sprintf("executionId %q is not a valid WorkflowExecution name", executionID), h.logger)
		return false
	}
	return true
}

// queryExecutionHistoryChains executes the audit-event query for the
// requested mode, writing the RFC 7807 error response on failure. The
// eventsTruncated return value reports whether the audit-event query reached
// its retrieval cap (AU-11 signal threaded to the response window). The
// bounds come from resolveHistoryBounds — first-page bounds on a windowed
// request, the cursor's first-page bounds on a continuation (C5-L6).
func (h *Handler) queryExecutionHistoryChains(w http.ResponseWriter, ctx context.Context, req executionHistoryRequest, since, until time.Time) (map[string]reconstruction.ExecutionChain, bool, bool) {
	params := reconstruction.ExecutionHistoryQuery{
		ClusterID: req.clusterID,
	}
	switch {
	case req.correlationID != "":
		// Correlation mode is already chain-bounded; the executionId filter
		// is applied to the projected rows by the handler.
		params.CorrelationID = req.correlationID
	case req.executionID != "":
		params.ExecutionID = req.executionID
	default:
		params.Since = since
		params.Until = until
	}

	chains, eventsTruncated, err := reconstruction.QueryExecutionHistoryEvents(ctx, h.sqlDB, h.logger, params)
	if err != nil {
		h.logger.Error(err, "Failed to query audit events for execution history",
			"correlation_id", params.CorrelationID,
			"execution_id", params.ExecutionID,
			"cluster_id", params.ClusterID)
		response.WriteRFC7807Error(w, http.StatusInternalServerError,
			"query-error", "Internal Server Error",
			"Failed to query execution history", h.logger)
		return nil, false, false
	}
	return chains, eventsTruncated, true
}

// projectExecutionRows builds projection rows for every correlation chain.
func (h *Handler) projectExecutionRows(chains map[string]reconstruction.ExecutionChain, observedAt time.Time) []ogenclient.ExecutionHistoryProjection {
	correlationIDs := make([]string, 0, len(chains))
	for correlationID := range chains {
		correlationIDs = append(correlationIDs, correlationID)
	}
	sort.Strings(correlationIDs)

	rows := make([]ogenclient.ExecutionHistoryProjection, 0, len(chains))
	for _, correlationID := range correlationIDs {
		rows = append(rows, reconstruction.BuildExecutionHistoryRows(correlationID, chains[correlationID], observedAt)...)
	}
	return rows
}

// executionHistorySortKey derives the deterministic sort key of a row from
// the row's own recorded data: the earliest recorded execution time
// (created_at, then started_at, then the first phase-trajectory entry),
// falling back to the zero time. Tie-break on the row's composite identity
// (cluster id, namespace, execution name — D6, #4905414516: same-name
// executions on different fleet clusters are distinct rows), then
// correlation id (zero-time marker rows differ only by correlation). Zero
// flags on both minted cursors and built keys so decoded cursors compare
// equal to the row keys they were minted from.
func executionHistorySortKey(row ogenclient.ExecutionHistoryProjection) executionHistoryCursor {
	key := executionHistoryCursor{
		ClusterID:    row.ClusterID.Value,
		Namespace:    row.Namespace.Value,
		ExecutionKey: row.ExecutionName.Value,
		Correlation:  row.CorrelationID,
	}
	switch {
	case row.CreatedAt.IsSet():
		key.Time = row.CreatedAt.Value
	case row.StartedAt.IsSet():
		key.Time = row.StartedAt.Value
	case len(row.PhaseHistory) > 0:
		key.Time = row.PhaseHistory[0].Timestamp
	}
	key.Zero = key.Time.IsZero()
	return key
}

// rowSortLess implements the newest-first ordering used both for the page
// and for opaque-cursor resumption. Zero-time rows (no recorded execution
// time) sort last; ties break on cluster id, namespace, execution name, then
// correlation.
func rowSortLess(a, b executionHistoryCursor) bool {
	if !a.Time.Equal(b.Time) {
		return a.Time.After(b.Time)
	}
	if a.ClusterID != b.ClusterID {
		return a.ClusterID < b.ClusterID
	}
	if a.Namespace != b.Namespace {
		return a.Namespace < b.Namespace
	}
	if a.ExecutionKey != b.ExecutionKey {
		return a.ExecutionKey < b.ExecutionKey
	}
	return a.Correlation < b.Correlation
}

func sortExecutionHistoryRows(rows []ogenclient.ExecutionHistoryProjection) {
	sort.SliceStable(rows, func(i, j int) bool {
		return rowSortLess(executionHistorySortKey(rows[i]), executionHistorySortKey(rows[j]))
	})
}

// pageExecutionHistoryRows applies opaque-cursor resumption and the page
// limit, returning the served page and the next cursor (empty string means
// no next page). Rows are ordered newest first, so resumption skips every
// row whose sort key is newer than, or equal to, the cursor key (already
// served — including ALL rows sharing the cursor key, so tied keys cannot
// loop), and the page starts at the first row strictly below it. In windowed
// mode the minted next cursor carries the page sequence's bounds (C5-L6,
// #4908387212) so the continuation reuses them instead of recomputing.
func pageExecutionHistoryRows(rows []ogenclient.ExecutionHistoryProjection, req executionHistoryRequest, since, until time.Time) ([]ogenclient.ExecutionHistoryProjection, string) {
	start := 0
	if !req.cursor.Time.IsZero() || req.cursor.Zero {
		for start < len(rows) {
			key := executionHistorySortKey(rows[start])
			if !rowSortLess(key, req.cursor) && !cursorKeysEqual(key, req.cursor) {
				break
			}
			start++
		}
	}

	if start >= len(rows) {
		return []ogenclient.ExecutionHistoryProjection{}, ""
	}

	end := start + req.limit
	if end > len(rows) {
		end = len(rows)
	}
	page := rows[start:end]

	if end < len(rows) {
		next := executionHistorySortKey(rows[end-1])
		if !req.keyedMode() {
			next.Since, next.Until = &since, &until
		}
		return page, next.encode()
	}
	return page, ""
}

// executionHistoryPageMeta bundles the response-echo inputs so
// writeExecutionHistoryResponse stays within the anti-pattern parameter
// budget (C7 round 2).
type executionHistoryPageMeta struct {
	since           time.Time
	until           time.Time
	eventsTruncated bool
	// identityLoss (C7 round 2, #4913101229/#4913101263): any in-scope chain
	// skipped WFE-family events whose payload could not be accepted — the
	// unread events may carry an execution identity the consumer cannot see.
	identityLoss bool
}

// chainsHaveUndecodableWFEIdentity reports whether ANY chain in the served
// population skipped WFE-family events (see ExecutionChain.HasUndecodableWFEEvents).
func chainsHaveUndecodableWFEIdentity(chains map[string]reconstruction.ExecutionChain) bool {
	for _, chain := range chains {
		if chain.HasUndecodableWFEEvents() {
			return true
		}
	}
	return false
}

// chainsHaveUnnamedWFEIdentity reports whether any chain carries a
// DECODED WFE event whose execution_name is empty (#2842 CodeRabbit F3):
// the identity was read but carries no name, so a keyed read cannot
// attribute it — required-field omissions are NOT this case (they fail
// strict decode and surface via chainsHaveUndecodableWFEIdentity). It
// delegates to the chain method the score-attribution gate also uses
// (ExecutionChain.HasUnnamedWFEEvents) — the two consumers differ (this
// one feeds the KEYED miss classification only; the mapper's gate applies
// to score attribution on every row), so keep the handler's keyed-only
// call site gating this signal while the chain method stays general.
func chainsHaveUnnamedWFEIdentity(chains map[string]reconstruction.ExecutionChain) bool {
	for _, chain := range chains {
		if chain.HasUnnamedWFEEvents() {
			return true
		}
	}
	return false
}

// writeExecutionHistoryResponse encodes the typed response body. The ogen
// generated type is serialized with its jx encoder, the same serializer the
// ogen HTTP layer uses (unset Opt fields are omitted; encoding/json would
// fail on unset Opt fields). AU-11: the window object echoes the bounds
// actually served (first-page bounds on a continuation, C5-L6), the
// retrieval-cap truncation signal, and the response never carries a total
// row count.
func (h *Handler) writeExecutionHistoryResponse(w http.ResponseWriter, req executionHistoryRequest, rows []ogenclient.ExecutionHistoryProjection, nextCursor string, meta executionHistoryPageMeta) {
	window := ogenclient.ExecutionHistoryWindow{
		Tier1Window:     req.tier1Window.String(),
		Tier2Window:     req.tier2Window.String(),
		EffectiveWindow: req.tier2Window.String(),
		EventsTruncated: meta.eventsTruncated,
		IdentityLoss:    meta.identityLoss,
	}
	if !req.keyedMode() {
		window.Applied = true
		window.Since = ogenclient.NewOptDateTime(meta.since)
		window.Until = ogenclient.NewOptDateTime(meta.until)
	}

	resp := ogenclient.ExecutionHistoryResponse{
		Rows:   rows,
		Window: window,
	}
	if nextCursor != "" {
		resp.NextCursor = ogenclient.NewOptString(nextCursor)
	}

	encoder := &jx.Encoder{}
	resp.Encode(encoder)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	// C7 (CodeRabbit execution_history_handler.go:491): the write error after
	// the committed 200 is the only signal that the client may hold an
	// incomplete body — log it with request context (fail-observable); a
	// second response cannot be written after the headers are committed.
	if _, err := w.Write(encoder.Bytes()); err != nil {
		h.logger.Error(err, "Failed to write execution history response body after headers were committed",
			"correlation_id", req.correlationID,
			"cluster_id", req.clusterID,
			"rows", len(rows))
	}
}
