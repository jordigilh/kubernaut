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

// Audit-event query for the execution-history projection (Issue #2833
// Milestone B). Reconstructs execution rows from audit_events queries only —
// no new tables, no live CR reads (BR-AUDIT-005 v2.0).
package reconstruction

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// ExecutionHistoryQuery selects the audit events feeding the
// execution-history projection. Exactly one primary mode applies:
//   - CorrelationID non-empty: exact-identity mode (the CC7.2 reconstruction
//     join key); no window is applied.
//   - CorrelationID empty and ExecutionID non-empty: name-keyed mode (Issue
//     #2842, DS-lane follow-up from #2837); no window is applied. The SQL
//     narrows candidate correlations to those carrying a WFE event whose
//     payload records this execution_name; the handler additionally filters
//     the PROJECTED rows by execution_name so keyed semantics hold even in
//     correlation mode (RO/EM verification events carry no execution_name,
//     so the whole chain must stay in scope for complete rows).
//   - Both empty: windowed LIST mode; Since (inclusive) and Until
//     (exclusive) bound the executed events. ClusterID optionally restricts
//     provenance (fleet scope, Issue #1802).
type ExecutionHistoryQuery struct {
	CorrelationID string
	ClusterID     string
	ExecutionID   string
	Since         time.Time
	Until         time.Time
}

// executionHistoryEventsCap bounds the audit events fetched for one request
// (defense-in-depth; mirrors the RR reconstruction query's LIMIT discipline).
const executionHistoryEventsCap = 5000

// executionHistoryEventTypes is the closed set of audit event types the
// projection consumes, grouped by payload family. All types exist in the
// ADR-034 unified audit_events table and the OpenAPI discriminator mapping.
var executionHistoryEventTypes = []string{
	// WorkflowExecution family
	evtWFSelectionCompleted,
	evtWFExecutionStarted,
	evtWFStarted,
	evtWFPhaseTransitioned,
	evtWFCompleted,
	evtWFFailed,
	// RemediationOrchestrator family
	evtROWorkflowCreated,
	evtROLifecycleTransitioned,
	evtROLifecycleCompleted,
	evtROLifecycleFailed,
	evtROLifecycleVerifyCompleted,
	evtROLifecycleVerifyTimedOut,
	// EffectivenessAssessment family
	evtEMHealthAssessed,
	evtEMAlertAssessed,
	evtEMMetricsAssessed,
	evtEMHashComputed,
	evtEMAssessmentScheduled,
	evtEMAssessmentCompleted,
	evtEMPhaseTransitioned,
}

// ExecutionChain is the projection input for one remediation lifecycle: the
// decoded audit events, the per-type count of events that were present in
// the trail but failed strict payload decoding (undecodable), and whether
// the request's retrieval cap may have dropped older in-window events.
// Skipped>0 chains must never project a complete row — the mapper enforces
// that. Truncated does NOT force partiality: a truncated request may still
// have read every event of THIS chain, so truncation is surfaced through the
// response-level events_truncated flag and the qualified (no-decodable-read)
// marker reasons instead of a completeness claim (CC7.2/AU-3 honesty, #2833
// rounds 1-3).
type ExecutionChain struct {
	Events []ExecutionChainEvent
	// Skipped maps event_type -> number of events of that type that were
	// present in the trail but excluded because their event_data failed
	// strict decoding (or was empty).
	Skipped map[string]int
	// Truncated reports that the audit-event query reached its retrieval
	// cap: older in-window events may have been dropped, so claims that
	// "no event exists" are weakened to "no event read" (reason pairs) and
	// the response's window.events_truncated flag reports the cut (AU-11).
	Truncated bool
	// WindowIncomplete (#2842 CodeRabbit r4) reports that the WINDOWED
	// retrieval excluded WFE identity evidence belonging to this
	// correlation: a WFE-family event outside the served [Since, Until)
	// bounds exists, so the chain's group set is a sample, not the
	// correlation's full identity population — attribution by exhaustion
	// is unprovable. Identity modes (correlation, execution-name keyed)
	// apply no window and never set this flag; the mapper folds it into
	// wfeIdentityUncertain for the score-attribution gate.
	WindowIncomplete bool
}

// recordSkip adds one undecodable event of eventType to the chain's count.
func (c *ExecutionChain) recordSkip(eventType string) {
	if c.Skipped == nil {
		c.Skipped = make(map[string]int, 1)
	}
	c.Skipped[eventType]++
}

// skippedTotal returns the total number of undecodable events in the chain.
func (c *ExecutionChain) skippedTotal() int {
	total := 0
	for _, count := range c.Skipped {
		total += count
	}
	return total
}

// QueryExecutionHistoryEvents fetches the projection-relevant audit events
// and decodes them into per-correlation chains. Events whose event_data
// fails to decode are skipped with an Error-level log AND counted on the
// chain: partial reconstruction is acceptable, but it must never be served
// as complete (CC7.2, #2833 round 1 Major 1).
//
// When the query reaches executionHistoryEventsCap, the response pages are
// built from the NEWEST retained events (the SQL orders newest-first) and
// the returned truncated flag is true — the caller must surface it (AU-11,
// #2833 round 1 Major 2).
func QueryExecutionHistoryEvents(
	ctx context.Context,
	db *sql.DB,
	logger logr.Logger,
	query ExecutionHistoryQuery,
) (map[string]ExecutionChain, bool, error) {
	if db == nil {
		return nil, false, fmt.Errorf("database connection is nil")
	}

	rows, err := db.QueryContext(ctx, executionHistorySQL(query), executionHistorySQLArgs(query)...)
	if err != nil {
		logger.Error(err, "Failed to query audit events for execution history",
			"correlation_id", query.CorrelationID)
		return nil, false, fmt.Errorf("failed to query audit events: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			logger.Error(err, "Failed to close execution history query rows")
		}
	}()

	chains := make(map[string]*ExecutionChain)
	scannedCount := 0
	for rows.Next() {
		scannedCount++
		scanned, err := scanExecutionHistoryEvent(rows)
		if err != nil {
			return nil, false, err
		}
		if !scanned.decoded {
			if scanned.decodeErr == nil {
				// Out-of-closed-set type (defense-in-depth; the SQL already
				// filters). Not an incident, nothing to attribute.
				continue
			}
			// The event exists in the immutable trail but cannot contribute:
			// log at Error (fail-open safety — never a silent drop) and pin
			// the honesty marker material the mapper needs (#2833 R1).
			logger.Error(scanned.decodeErr,
				"Undecodable audit event excluded from execution-history reconstruction",
				"correlation_id", scanned.correlationID,
				"event_type", scanned.eventType)
			chainFor(chains, scanned.correlationID).recordSkip(scanned.eventType)
			continue
		}
		chain := chainFor(chains, scanned.correlationID)
		chain.Events = append(chain.Events, scanned.event)
	}
	if err := rows.Err(); err != nil {
		logger.Error(err, "Error iterating execution history rows",
			"correlation_id", query.CorrelationID)
		return nil, false, fmt.Errorf("failed to iterate audit events: %w", err)
	}

	// ORDER BY event_timestamp DESC keeps the newest events under the cap
	// (the console history list needs the recent ones); the mapper sorts each
	// chain by timestamp itself, so no per-correlation reversal is needed.
	truncated := scannedCount >= executionHistoryEventsCap

	result := make(map[string]ExecutionChain, len(chains))
	undecodableTotal := 0
	for correlationID, chain := range chains {
		undecodableTotal += chain.skippedTotal()
		chain.Truncated = truncated
		result[correlationID] = *chain
	}
	if undecodableTotal > 0 {
		logger.Error(fmt.Errorf("%d undecodable audit events excluded from execution-history reconstruction", undecodableTotal),
			"Execution-history reconstruction is partial: rows will be marked incomplete",
			"correlation_id", query.CorrelationID,
			"undecodable_events", undecodableTotal)
	}

	// #2842 CodeRabbit r4: a WINDOWED retrieval is a sample of each
	// correlation's event population — probe the excluded identity
	// evidence (identity modes read unbounded and skip the probe).
	if err := applyWindowIdentityProbe(ctx, db, logger, query, result); err != nil {
		return nil, false, err
	}

	return result, truncated, nil
}

// windowedMode reports whether the request selects the WINDOWED LIST mode
// (the SQL builder's default branch). The probe mirrors THIS predicate —
// identity modes (correlation, execution-name keyed) read unbounded and
// must never probe. Exposed for the UT that pins the mode test against
// production (UT-DS-2842-009).
func windowedMode(query ExecutionHistoryQuery) bool {
	return query.CorrelationID == "" && query.ExecutionID == ""
}

// applyWindowIdentityProbe marks chains whose WFE identity evidence falls
// outside the WINDOWED request's [Since, Until) bounds (CodeRabbit r4):
// the served chains are a sample, so a single-group chain cannot claim
// attribution by exhaustion. Identity modes (correlation, execution-name
// keyed) apply no window and skip the probe; the mode test mirrors the
// SQL builder's switch, not an implicit zero-time invariant. A defensive
// zero-bounds skip guards future callers that select windowed mode
// without setting bounds (fail-open would flag every WFE row).
func applyWindowIdentityProbe(ctx context.Context, db *sql.DB, logger logr.Logger, query ExecutionHistoryQuery, chains map[string]ExecutionChain) error {
	if !windowedMode(query) || len(chains) == 0 || query.Since.IsZero() || query.Until.IsZero() {
		return nil
	}
	correlationIDs := make([]string, 0, len(chains))
	for correlationID := range chains {
		correlationIDs = append(correlationIDs, correlationID)
	}
	excluded, err := queryWindowExcludedIdentity(ctx, db, logger, query, correlationIDs)
	if err != nil {
		return err
	}
	for correlationID := range excluded {
		chain := chains[correlationID]
		chain.WindowIncomplete = true
		chains[correlationID] = chain
	}
	return nil
}

// queryWindowExcludedIdentity probes whether the served correlations carry
// WFE-family identity evidence OUTSIDE the windowed request's [Since,
// Until) bounds (#2842 CodeRabbit r4): one aggregate over the page's
// correlation set, restricted to the name-bearing WFE event types (only
// WFE events form execution groups — RO/EM out-of-window events carry no
// execution identity) and, when the request is cluster-scoped, to the SAME
// cluster predicate the main query applies (a foreign cluster's sibling
// can never be confused with the served population's evidence). Served by
// idx_audit_events_correlation_id. Both bounds matter: the lower bound
// drops older siblings; the upper bound (frozen first-page `now` on
// continuations, C5-L6) drops events written since the page sequence
// started.
func queryWindowExcludedIdentity(ctx context.Context, db *sql.DB, logger logr.Logger, query ExecutionHistoryQuery, correlationIDs []string) (map[string]bool, error) {
	sqlStr := windowExcludedIdentitySQL(query.ClusterID != "")
	args := []interface{}{correlationIDs, executionHistoryNameBearingEventTypes, query.Since, query.Until}
	if query.ClusterID != "" {
		args = append(args, query.ClusterID)
	}

	rows, err := db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to probe window-excluded identity evidence: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			logger.Error(err, "Failed to close window-excluded identity probe rows")
		}
	}()

	excluded := make(map[string]bool)
	for rows.Next() {
		var correlationID string
		if err := rows.Scan(&correlationID); err != nil {
			return nil, fmt.Errorf("failed to scan window-excluded identity probe row: %w", err)
		}
		excluded[correlationID] = true
	}
	return excluded, rows.Err()
}

// windowExcludedIdentitySQL builds the probe statement. The cluster
// predicate mirrors the main windowed query's exactly (NULL-cluster legacy
// rows are excluded in both, so the probe and the taint gates agree on
// cluster-scoped reads).
func windowExcludedIdentitySQL(clusterScoped bool) string {
	sqlStr := `
		SELECT correlation_id FROM audit_events
		WHERE correlation_id = ANY($1::text[])
			AND event_type = ANY($2::text[])
			AND (event_timestamp < $3 OR event_timestamp >= $4)`
	if clusterScoped {
		sqlStr += ` AND cluster_id = $5`
	}
	return sqlStr + ` GROUP BY correlation_id`
}

// HasUndecodableWFEEvents reports whether any WFE-family event present in
// the trail was skipped (undecodable payload, payload/event-type
// disagreement, or a missing required field): the unread events may carry
// an execution identity the consumer cannot see, so absence claims and
// newest-match selections over this chain's population are uncertain (C7
// round 2, #4913101229/#4913101263). The signal is QUERY-level — it cannot
// be hidden by row ordering or pagination.
func (c ExecutionChain) HasUndecodableWFEEvents() bool {
	for eventType := range c.Skipped {
		if isWFEPayloadEvent(eventType) {
			return true
		}
	}
	return false
}

// HasUnnamedWFEEvents (#2842 CodeRabbit N1) reports whether the chain
// carries a DECODED WFE event whose execution_name is empty: the identity
// was read but carries no name, so it neither forms an execution group
// nor lands in Skipped — invisible to both the group set and
// HasUndecodableWFEEvents. The score-attribution gate
// (wfeIdentityUncertain) consumes it so unqualified legacy evidence is
// never attributed "by exhaustion" while an unnamed sibling may own it;
// the keyed-read handler additionally consumes it for the miss
// classification (server execution_history_handler.go, keyed-only —
// LIST/correlation modes make no absence claim).
func (c ExecutionChain) HasUnnamedWFEEvents() bool {
	for i := range c.Events {
		event := &c.Events[i]
		if event.WFE != nil && event.WFE.ExecutionName == "" {
			return true
		}
	}
	return false
}

// chainFor returns (creating if needed) the mutable chain for correlationID.
func chainFor(chains map[string]*ExecutionChain, correlationID string) *ExecutionChain {
	chain, ok := chains[correlationID]
	if !ok {
		chain = &ExecutionChain{}
		chains[correlationID] = chain
	}
	return chain
}

// executionHistoryEventTypesSet is the lookup form of
// executionHistoryEventTypes, built once at package init (#2833 round 2
// Finding 6: the per-row/per-call rebuild was a hot-path waste).
var executionHistoryEventTypesSet = func() map[string]bool {
	set := make(map[string]bool, len(executionHistoryEventTypes))
	for _, eventType := range executionHistoryEventTypes {
		set[eventType] = true
	}
	return set
}()

// executionHistoryNameBearingEventTypes is the closed set of event types
// whose payloads record execution_name — the WFE family
// (pkg/workflowexecution/audit/manager.go; the only producer that records
// the field). The keyed-mode subquery restricts its candidate scan to this
// set (#2842 review round 1, findings 1a/5): it keeps the subquery's
// candidate semantics identical to the mapper's identity set and lets the
// partial expression index (migrations/021) serve the whole predicate.
var executionHistoryNameBearingEventTypes = []string{
	evtWFSelectionCompleted,
	evtWFExecutionStarted,
	evtWFStarted,
	evtWFPhaseTransitioned,
	evtWFCompleted,
	evtWFFailed,
}

// sqlNameBearingTypeList renders the six name-bearing WFE event types as
// a literal SQL IN list (#2842 CodeRabbit N2). It is EMBEDDED in the
// keyed subquery's arm-2 predicate and must stay byte-identical to the
// complementary partial index predicate in migrations/021 — identical
// literals make the planner's partial-index implication check trivial,
// where a bound ANY($n) parameter would not be provable at plan time.
func sqlNameBearingTypeList() string {
	quoted := make([]string, 0, len(executionHistoryNameBearingEventTypes))
	for _, eventType := range executionHistoryNameBearingEventTypes {
		quoted = append(quoted, "'"+eventType+"'")
	}
	return strings.Join(quoted, ", ")
}

// executionHistorySQL builds the parameterized audit_events query for the
// requested mode. Keep the identity modes and LIST in one statement so all
// use the same event-type filter and ordering; only the MATCHING predicate
// binds different arguments. Newest-first ordering keeps the newest events
// when the retrieval cap truncates (AU-11; the truncated flag reports it).

// sqlAndClusterID is the clusterId fleet predicate with its bound
// placeholder; correlation mode and keyed mode both bind cluster_id at $3.
const sqlAndClusterID = ` AND cluster_id = $3`

func executionHistorySQL(query ExecutionHistoryQuery) string {
	sql := `
		SELECT
			event_id, event_type, correlation_id, event_timestamp,
			namespace, cluster_id, event_data
		FROM audit_events
		WHERE event_type = ANY($1::text[])
	`
	switch {
	case query.CorrelationID != "":
		sql += ` AND correlation_id = $2`
		// D5 (#4905419880): correlation mode honors the clusterId fleet
		// predicate when supplied (the $3 bind alignment); an absent
		// clusterId stays the unfiltered exact-correlation read.
		if query.ClusterID != "" {
			sql += sqlAndClusterID
		}
	case query.ExecutionID != "":
		// Name-keyed mode (#2842): narrow candidate correlations to those
		// with a name-bearing WFE event recording this execution_name — and
		// (CodeRabbit #2842 F3) ALSO those carrying WFE identity evidence
		// that could not be named (execution_name NULL/empty in the JSONB:
		// required-field decode failures and empty-string legacy shapes).
		// Without the second arm, a lost-identity correlation is excluded
		// before its skip/unnamed evidence is read, and the keyed read
		// fabricates a confirmed miss the pre-#2842 windowed scan reported
		// as identity-loss unavailable.
		//
		// UNION (not an OR inside one subquery) is forced by partial-index
		// usability: PostgreSQL proves a partial index only when the query
		// predicate implies the index predicate, and an OR across the two
		// arms implies neither. Arm 1 keeps the ANY($n) family filter
		// (equality implies migrations/021's IS NOT NULL predicate); arm 2
		// embeds the six name-bearing types as a LITERAL IN list —
		// CodeRabbit N2: a bare 'workflowexecution.%' prefix would also
		// admit the healthy authwebhook workflowexecution.block.cleared
		// event type (workflow_name, never execution_name), whose
		// correlations' differently-named WFE events could displace an
		// older target under the retrieval cap. The literal list is
		// identical to the complementary partial index's predicate, so the
		// planner's implication check is trivial (an ANY($n) bind would not
		// be provable at plan time). With the restriction, the arm-2
		// population is bounded to corrupt/legacy unnamed events of the
		// six identity-bearing types only — healthy producers always set
		// the schema-required execution_name on them.
		// Bind layout: $1 outer event types, $2 the name, $3 the cluster
		// when supplied (referenced once per arm — the wire protocol
		// accepts repeated positional references), and the name-bearing
		// types fill the next position ($3 without a cluster, $4 with one).
		nameBearingBind := "$3"
		if query.ClusterID != "" {
			nameBearingBind = "$4"
		}
		sql += ` AND correlation_id IN (
			SELECT correlation_id FROM audit_events
			WHERE event_type = ANY(` + nameBearingBind + `::text[]) AND event_data->>'execution_name' = $2`
		if query.ClusterID != "" {
			sql += sqlAndClusterID
		}
		sql += `
			UNION
			SELECT correlation_id FROM audit_events
			WHERE event_type IN (` + sqlNameBearingTypeList() + `)
				AND (event_data->>'execution_name' IS NULL OR event_data->>'execution_name' = '')`
		if query.ClusterID != "" {
			sql += sqlAndClusterID
		}
		sql += `)`
		if query.ClusterID != "" {
			sql += sqlAndClusterID
		}
	default:
		sql += ` AND event_timestamp >= $2 AND event_timestamp < $3`
		if query.ClusterID != "" {
			sql += ` AND cluster_id = $4`
		}
	}
	sql += `
		ORDER BY event_timestamp DESC, event_id DESC
		LIMIT ` + fmt.Sprint(executionHistoryEventsCap)
	return sql
}

func executionHistorySQLArgs(query ExecutionHistoryQuery) []interface{} {
	args := []interface{}{executionHistoryEventTypes}
	switch {
	case query.CorrelationID != "":
		if query.ClusterID != "" {
			return append(args, query.CorrelationID, query.ClusterID)
		}
		return append(args, query.CorrelationID)
	case query.ExecutionID != "":
		if query.ClusterID != "" {
			// $3 is bound once and referenced twice in the SQL (subquery +
			// outer predicate); $4 is the subquery's WFE-family type filter.
			return append(args, query.ExecutionID, query.ClusterID, executionHistoryNameBearingEventTypes)
		}
		return append(args, query.ExecutionID, executionHistoryNameBearingEventTypes)
	default:
		args = append(args, query.Since, query.Until)
		if query.ClusterID != "" {
			args = append(args, query.ClusterID)
		}
		return args
	}
}

// scannedExecutionEvent is one scanned row's outcome: the decoded chain
// event, or — when decoded is false — the correlation/event_type needed to
// log and count the exclusion, with decodeErr explaining why the payload
// could not be read.
type scannedExecutionEvent struct {
	correlationID string
	eventType     string
	event         ExecutionChainEvent
	decoded       bool
	decodeErr     error
}

// scanExecutionHistoryEvent scans one row and decodes its event_data into the
// typed payload family for the row's event_type. decoded=false means the
// row's event type is out of the projection's closed set (decodeErr nil —
// by-design filtering) or its payload failed strict decoding (decodeErr
// explains the failure — caller must log + count it).
func scanExecutionHistoryEvent(rows *sql.Rows) (scannedExecutionEvent, error) {
	var (
		eventID       sql.NullString
		eventType     string
		correlationID string
		timestamp     time.Time
		namespace     sql.NullString
		clusterID     sql.NullString
		eventDataJSON []byte
	)

	if err := rows.Scan(&eventID, &eventType, &correlationID, &timestamp, &namespace, &clusterID, &eventDataJSON); err != nil {
		return scannedExecutionEvent{}, fmt.Errorf("failed to scan audit event row: %w", err)
	}

	event, decoded, decodeErr := decodeExecutionHistoryEvent(eventType, timestamp, namespace, clusterID, eventDataJSON)
	return scannedExecutionEvent{
		correlationID: correlationID,
		eventType:     eventType,
		event:         event,
		decoded:       decoded,
		decodeErr:     decodeErr,
	}, nil
}

// decodeExecutionHistoryEvent decodes one event_data blob into the typed
// payload family for eventType (#2833 round 1, Minor 9: the payload-family
// switch is the single relevance check — no per-row map allocations).
// decoded false with a non-nil error means the event is in the projection's
// closed set but its payload failed strict decoding (caller must log +
// count); decoded false with a nil error means the type is out of the set.
func decodeExecutionHistoryEvent(
	eventType string,
	timestamp time.Time,
	namespace, clusterID sql.NullString,
	eventDataJSON []byte,
) (ExecutionChainEvent, bool, error) {
	family := familyForEventType(eventType)
	if family == eventFamilyNone {
		return ExecutionChainEvent{}, false, nil
	}
	if len(eventDataJSON) == 0 {
		return ExecutionChainEvent{}, false, fmt.Errorf("event_data is empty")
	}

	event := ExecutionChainEvent{EventType: eventType, Timestamp: timestamp}
	if namespace.Valid {
		event.Namespace = namespace.String
	}
	if clusterID.Valid {
		event.ClusterID = clusterID.String
	}

	var err error
	var discriminator string
	switch family {
	case eventFamilyWFE:
		var payload ogenclient.WorkflowExecutionAuditPayload
		err = decodeAndValidateExecutionHistoryPayload(eventDataJSON, &payload)
		discriminator = string(payload.EventType)
		event.WFE = &payload
	case eventFamilyRO:
		var payload ogenclient.RemediationOrchestratorAuditPayload
		err = decodeAndValidateExecutionHistoryPayload(eventDataJSON, &payload)
		discriminator = string(payload.EventType)
		event.RO = &payload
	case eventFamilyEM:
		var payload ogenclient.EffectivenessAssessmentAuditPayload
		err = decodeAndValidateExecutionHistoryPayload(eventDataJSON, &payload)
		discriminator = string(payload.EventType)
		event.EM = &payload
	case eventFamilyNone:
		// Unreachable (familyForEventType already filtered); defensive
		// default keeps the switch exhaustive.
		return ExecutionChainEvent{}, false, nil
	}

	if err != nil {
		return ExecutionChainEvent{}, false, err
	}
	// C7 (#4911065764): generated validation checks each payload enum in
	// isolation — it accepts a payload whose event_type discriminator
	// belongs to the same family but not to the audit ROW's event_type
	// column (e.g. a workflow.completed row carrying an execution.started
	// payload). The projector dispatches on the column, so such a row would
	// fold the payload under the wrong event semantics. A disagreement is
	// an unacceptable event: route it through the family-agnostic
	// skip-and-count path exactly like a decode failure.
	if discriminator != eventType {
		return ExecutionChainEvent{}, false, fmt.Errorf(
			"payload event_type %q disagrees with the audit row's event_type %q",
			discriminator, eventType)
	}
	// C7 (#4911065755): an effectiveness.phase.transitioned payload without
	// its destination phase passes generated validation (Phase is optional
	// on the EM payload) and folds nothing — the previous EA phase silently
	// survives and the row can still claim completeness. Require the
	// destination on this event type; keep previous_phase optional (the
	// builder-design start shape). The real EM producer always sets Phase
	// (pkg/effectivenessmonitor/audit/manager.go:725).
	if eventType == evtEMPhaseTransitioned && !event.EM.Phase.IsSet() {
		return ExecutionChainEvent{}, false, fmt.Errorf(
			"effectiveness.phase.transitioned payload carries no destination phase")
	}
	// Round 5 (#4916597824): execution_name is the WorkflowExecution CRD's
	// metadata.name — the K8s API bounds it to 253 characters (DNS
	// subdomain), and the real WFE producer copies wfe.Name verbatim
	// (pkg/workflowexecution/audit/manager.go:494/:553/:710). A longer name
	// can only reach the trail through the loosely-typed JSONB ingest from a
	// non-K8s writer; accepting it would let the projection mint a
	// continuation cursor exceeding the Console's accepted bound (16384) and
	// 400 the page sequence on replay. An over-bound name is an unacceptable
	// event: skip-and-count (the window discloses it via identity_loss),
	// never paged on.
	if event.WFE != nil && len(event.WFE.ExecutionName) > maxWFExecutionNameLength {
		return ExecutionChainEvent{}, false, fmt.Errorf(
			"payload execution_name exceeds %d characters", maxWFExecutionNameLength)
	}
	return event, true, nil
}

// validatedPayload is the constraint every decoded audit payload family
// satisfies: the ogen-generated Validate() method (D4, #4905414506).
type validatedPayload interface {
	Validate() error
}

// decodeAndValidateExecutionHistoryPayload strictly decodes one event_data
// blob into its typed family AND validates the decoded payload before
// acceptance (D4, #4905414506): the strict decoder enforces the required
// fields, Validate() detects enum violations a struct decode accepts (e.g.
// an out-of-vocabulary phase). A validation failure routes through the
// family-agnostic skip-and-count path exactly like a decode failure —
// partial reconstruction with a per-type marker, never a poisoned page.
func decodeAndValidateExecutionHistoryPayload(eventDataJSON []byte, payload validatedPayload) error {
	if err := json.Unmarshal(eventDataJSON, payload); err != nil {
		return err
	}
	if err := payload.Validate(); err != nil {
		return fmt.Errorf("payload validation failed: %w", err)
	}
	return nil
}

// eventFamily identifies which typed payload family an audit event type
// decodes into.
type eventFamily int

const (
	eventFamilyNone eventFamily = iota
	eventFamilyWFE
	eventFamilyRO
	eventFamilyEM
)

// familyForEventType is the check-free relevance test on the hot per-row
// path (#2833 round 1, Minor 9: replaces the per-row map allocation).
func familyForEventType(eventType string) eventFamily {
	switch {
	case isWFEPayloadEvent(eventType):
		return eventFamilyWFE
	case isROPayloadEvent(eventType):
		return eventFamilyRO
	case isEMPayloadEvent(eventType):
		return eventFamilyEM
	}
	return eventFamilyNone
}

func isWFEPayloadEvent(eventType string) bool {
	switch eventType {
	case evtWFSelectionCompleted, evtWFExecutionStarted, evtWFStarted,
		evtWFPhaseTransitioned, evtWFCompleted, evtWFFailed:
		return true
	}
	return false
}

func isROPayloadEvent(eventType string) bool {
	switch eventType {
	case evtROWorkflowCreated, evtROLifecycleTransitioned, evtROLifecycleCompleted,
		evtROLifecycleFailed, evtROLifecycleVerifyCompleted, evtROLifecycleVerifyTimedOut:
		return true
	}
	return false
}

func isEMPayloadEvent(eventType string) bool {
	switch eventType {
	case evtEMHealthAssessed, evtEMAlertAssessed, evtEMMetricsAssessed,
		evtEMHashComputed, evtEMAssessmentScheduled, evtEMAssessmentCompleted,
		evtEMPhaseTransitioned:
		return true
	}
	return false
}
