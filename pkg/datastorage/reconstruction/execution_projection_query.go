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
	"time"

	"github.com/go-logr/logr"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// ExecutionHistoryQuery selects the audit events feeding the
// execution-history projection. Exactly one mode applies:
//   - CorrelationID non-empty: exact-identity mode (the CC7.2 reconstruction
//     join key); no window is applied.
//   - CorrelationID empty: windowed LIST mode; Since (inclusive) and Until
//     (exclusive) bound the executed events. ClusterID optionally restricts
//     provenance (fleet scope, Issue #1802).
type ExecutionHistoryQuery struct {
	CorrelationID string
	ClusterID     string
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

// executionHistoryEventTypeSet is the lookup form of
// executionHistoryEventTypes (used by the SQL IN list builder).
func executionHistoryEventTypeSet() map[string]bool {
	set := make(map[string]bool, len(executionHistoryEventTypes))
	for _, t := range executionHistoryEventTypes {
		set[t] = true
	}
	return set
}

// QueryExecutionHistoryEvents fetches the projection-relevant audit events
// and decodes them into per-correlation ordered chains. Events whose
// event_data fails to decode are logged and skipped: partial reconstruction
// is acceptable, fabricated rows are not.
func QueryExecutionHistoryEvents(
	ctx context.Context,
	db *sql.DB,
	logger logr.Logger,
	query ExecutionHistoryQuery,
) (map[string][]ExecutionChainEvent, error) {
	if db == nil {
		return nil, fmt.Errorf("database connection is nil")
	}

	rows, err := db.QueryContext(ctx, executionHistorySQL(query), executionHistorySQLArgs(query)...)
	if err != nil {
		logger.Error(err, "Failed to query audit events for execution history",
			"correlation_id", query.CorrelationID)
		return nil, fmt.Errorf("failed to query audit events: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			logger.Error(err, "Failed to close execution history query rows")
		}
	}()

	chains := make(map[string][]ExecutionChainEvent)
	skipped := 0
	for rows.Next() {
		correlationID, event, decoded, err := scanExecutionHistoryEvent(rows)
		if err != nil {
			return nil, err
		}
		if !decoded {
			skipped++
			continue
		}
		chains[correlationID] = append(chains[correlationID], event)
	}
	if err := rows.Err(); err != nil {
		logger.Error(err, "Error iterating execution history rows",
			"correlation_id", query.CorrelationID)
		return nil, fmt.Errorf("failed to iterate audit events: %w", err)
	}

	if skipped > 0 {
		logger.V(1).Info("Skipped undecodable audit events for execution history",
			"skipped_events", skipped,
			"correlation_id", query.CorrelationID)
	}

	return chains, nil
}

// executionHistorySQL builds the parameterized audit_events query for the
// requested mode. Keep exact-identity and LIST in one statement so both use
// the same event-type filter and ordering; only the MATCHING predicate binds
// different arguments.
func executionHistorySQL(query ExecutionHistoryQuery) string {
	sql := `
		SELECT
			event_id, event_type, correlation_id, event_timestamp,
			namespace, cluster_id, event_data
		FROM audit_events
		WHERE event_type = ANY($1::text[])
	`
	if query.CorrelationID != "" {
		sql += ` AND correlation_id = $2`
	} else {
		sql += ` AND event_timestamp >= $2 AND event_timestamp < $3`
		if query.ClusterID != "" {
			sql += ` AND cluster_id = $4`
		}
	}
	sql += `
		ORDER BY event_timestamp ASC, event_id ASC
		LIMIT ` + fmt.Sprint(executionHistoryEventsCap)
	return sql
}

func executionHistorySQLArgs(query ExecutionHistoryQuery) []interface{} {
	args := []interface{}{executionHistoryEventTypes}
	if query.CorrelationID != "" {
		return append(args, query.CorrelationID)
	}
	args = append(args, query.Since, query.Until)
	if query.ClusterID != "" {
		args = append(args, query.ClusterID)
	}
	return args
}

// scanExecutionHistoryEvent scans one row and decodes its event_data into the
// typed payload family for the row's event_type. decoded=false means the
// row's event type is irrelevant or its payload failed to decode (caller
// skips it: partial reconstruction is acceptable, fabricated rows are not).
func scanExecutionHistoryEvent(rows *sql.Rows) (string, ExecutionChainEvent, bool, error) {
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
		return "", ExecutionChainEvent{}, false, fmt.Errorf("failed to scan audit event row: %w", err)
	}

	chainEvent, decoded := decodeExecutionHistoryEvent(eventType, timestamp, namespace, clusterID, eventDataJSON)
	return correlationID, chainEvent, decoded, nil
}

// decodeExecutionHistoryEvent decodes one event_data blob into the typed
// payload family for eventType. decoded=false means the event type is not
// part of the projection's closed set, the payload is empty, or the payload
// failed strict decoding — in all three cases the caller skips the event
// (partial reconstruction is acceptable, fabricated rows are not).
func decodeExecutionHistoryEvent(
	eventType string,
	timestamp time.Time,
	namespace, clusterID sql.NullString,
	eventDataJSON []byte,
) (ExecutionChainEvent, bool) {
	if !executionHistoryEventTypeSet()[eventType] {
		return ExecutionChainEvent{}, false
	}
	if len(eventDataJSON) == 0 {
		return ExecutionChainEvent{}, false
	}

	event := ExecutionChainEvent{EventType: eventType, Timestamp: timestamp}
	if namespace.Valid {
		event.Namespace = namespace.String
	}
	if clusterID.Valid {
		event.ClusterID = clusterID.String
	}

	var err error
	switch {
	case isWFEPayloadEvent(eventType):
		var payload ogenclient.WorkflowExecutionAuditPayload
		err = json.Unmarshal(eventDataJSON, &payload)
		event.WFE = &payload
	case isROPayloadEvent(eventType):
		var payload ogenclient.RemediationOrchestratorAuditPayload
		err = json.Unmarshal(eventDataJSON, &payload)
		event.RO = &payload
	case isEMPayloadEvent(eventType):
		var payload ogenclient.EffectivenessAssessmentAuditPayload
		err = json.Unmarshal(eventDataJSON, &payload)
		event.EM = &payload
	default:
		return ExecutionChainEvent{}, false
	}

	if err != nil {
		return ExecutionChainEvent{}, false //nolint:nilerr // skip-event policy: decode failure skips one event, it must not abort the whole reconstruction
	}
	return event, true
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
