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

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/datastorage/effectiveness"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server/helpers"
	"github.com/jordigilh/kubernaut/pkg/datastorage/validation"
)

// ============================================================================
// TYPES
// ============================================================================

// EffectivenessScoreResponse is the response for GET /api/v1/effectiveness/{correlation_id}.
// Per ADR-EM-001 Principle 5 and DD-017 v2.1 scoring formula.
type EffectivenessScoreResponse struct {
	CorrelationID    string                  `json:"correlation_id"`
	Score            *float64                `json:"score"`
	Components       EffectivenessComponents `json:"components"`
	HashComparison   HashComparisonData      `json:"hash_comparison,omitempty"`
	AssessmentStatus string                  `json:"assessment_status"`
	ComputedAt       time.Time               `json:"computed_at"`
}

// EffectivenessComponents holds individual component assessment scores.
type EffectivenessComponents struct {
	HealthAssessed  bool     `json:"health_assessed"`
	HealthScore     *float64 `json:"health_score"`
	HealthDetails   string   `json:"health_details,omitempty"`
	AlertAssessed   bool     `json:"alert_assessed"`
	AlertScore      *float64 `json:"alert_score"`
	AlertDetails    string   `json:"alert_details,omitempty"`
	MetricsAssessed bool     `json:"metrics_assessed"`
	MetricsScore    *float64 `json:"metrics_score"`
	MetricsDetails  string   `json:"metrics_details,omitempty"`
}

// HashComparisonData holds pre/post remediation spec hash comparison.
// Supplementary signal, not part of the scoring formula (DD-EM-002).
type HashComparisonData struct {
	PreHash  string `json:"pre_remediation_spec_hash,omitempty"`
	PostHash string `json:"post_remediation_spec_hash,omitempty"`
	Match    *bool  `json:"hash_match,omitempty"`
}

// EffectivenessEvent represents a parsed audit event for effectiveness scoring.
type EffectivenessEvent struct {
	EventData map[string]interface{}
}

// ============================================================================
// DD-017 v2.1 WEIGHTED SCORING
// ============================================================================

// Component base weights per DD-017 v2.1 — the single source is the
// shared scoring kernel (pkg/datastorage/effectiveness, #2842), which the
// execution-history projection mapper also uses for row-qualified scores.

// ComputeWeightedScore computes the weighted effectiveness score from component scores.
// Per DD-017 v2.1: score = sum(score_i * weight_i) / sum(weight_i)
// where weight_i is the base weight of each assessed component with a non-nil score.
// Missing components have their weight redistributed proportionally.
// Returns nil if no components have scores.
func ComputeWeightedScore(c *EffectivenessComponents) *float64 {
	return effectiveness.WeightedScore(
		effectiveness.ComponentObservation{Assessed: c.HealthAssessed, Score: c.HealthScore},
		effectiveness.ComponentObservation{Assessed: c.AlertAssessed, Score: c.AlertScore},
		effectiveness.ComponentObservation{Assessed: c.MetricsAssessed, Score: c.MetricsScore},
	)
}

// ============================================================================
// RESPONSE BUILDER
// ============================================================================

// effectivenessEventAppliers dispatches BuildEffectivenessResponse's per-event
// merging by event_type (registry pattern), replacing a large switch statement.
// Unknown event types have no entry and are ignored.
var effectivenessEventAppliers = map[string]func(*EffectivenessScoreResponse, map[string]interface{}){
	"effectiveness.health.assessed":      applyHealthAssessedEvent,
	"effectiveness.alert.assessed":       applyAlertAssessedEvent,
	"effectiveness.metrics.assessed":     applyMetricsAssessedEvent,
	"effectiveness.hash.computed":        applyHashComputedEvent,
	"effectiveness.assessment.completed": applyAssessmentCompletedEvent,
}

// BuildEffectivenessResponse constructs the response from audit events.
// This is pure logic (no I/O) - extracts component scores from event payloads
// and applies the DD-017 v2.1 weighted scoring formula.
//
// When multiple events of the same type exist, the last one (by event_timestamp
// ASC order from the query) wins. This is a deliberate design choice: later
// assessments supersede earlier ones.
func BuildEffectivenessResponse(correlationID string, events []*EffectivenessEvent) *EffectivenessScoreResponse {
	resp := &EffectivenessScoreResponse{
		CorrelationID:    correlationID,
		AssessmentStatus: "no_data",
		ComputedAt:       time.Now().UTC(),
	}

	if len(events) == 0 {
		return resp
	}

	for _, event := range events {
		eventData := event.EventData
		if eventData == nil {
			continue
		}

		eventType, _ := eventData["event_type"].(string)
		if applier, ok := effectivenessEventAppliers[eventType]; ok {
			applier(resp, eventData)
		}
	}

	return finalizeEffectivenessResponse(resp)
}

// applyHealthAssessedEvent merges an "effectiveness.health.assessed" event's
// payload into the response's health component.
func applyHealthAssessedEvent(resp *EffectivenessScoreResponse, eventData map[string]interface{}) {
	c := &resp.Components
	if assessed, ok := eventData["assessed"].(bool); ok && assessed {
		c.HealthAssessed = true
	}
	if score, ok := eventData["score"].(float64); ok {
		c.HealthScore = &score
	}
	if details, ok := eventData["details"].(string); ok {
		c.HealthDetails = details
	}
}

// applyAlertAssessedEvent merges an "effectiveness.alert.assessed" event's
// payload into the response's alert component.
func applyAlertAssessedEvent(resp *EffectivenessScoreResponse, eventData map[string]interface{}) {
	c := &resp.Components
	if assessed, ok := eventData["assessed"].(bool); ok && assessed {
		c.AlertAssessed = true
	}
	if score, ok := eventData["score"].(float64); ok {
		c.AlertScore = &score
	}
	if details, ok := eventData["details"].(string); ok {
		c.AlertDetails = details
	}
}

// applyMetricsAssessedEvent merges an "effectiveness.metrics.assessed"
// event's payload into the response's metrics component.
func applyMetricsAssessedEvent(resp *EffectivenessScoreResponse, eventData map[string]interface{}) {
	c := &resp.Components
	if assessed, ok := eventData["assessed"].(bool); ok && assessed {
		c.MetricsAssessed = true
	}
	if score, ok := eventData["score"].(float64); ok {
		c.MetricsScore = &score
	}
	if details, ok := eventData["details"].(string); ok {
		c.MetricsDetails = details
	}
}

// applyHashComputedEvent merges an "effectiveness.hash.computed" event's
// payload into the response's hash comparison data.
func applyHashComputedEvent(resp *EffectivenessScoreResponse, eventData map[string]interface{}) {
	var hashData HashComparisonData
	if postHash, ok := eventData["post_remediation_spec_hash"].(string); ok {
		hashData.PostHash = postHash
	}
	if preHash, ok := eventData["pre_remediation_spec_hash"].(string); ok {
		hashData.PreHash = preHash
	}
	if match, ok := eventData["hash_match"].(bool); ok {
		hashData.Match = &match
	}
	if hashData.PreHash != "" || hashData.PostHash != "" {
		resp.HashComparison = hashData
	}
}

// applyAssessmentCompletedEvent merges an "effectiveness.assessment.completed"
// event's reason into the response's assessment status.
//
// DD-EM-002 v1.1: SpecDrift is terminal and takes priority over all other
// reasons. When multiple completed events exist (e.g., "Full" followed by
// "SpecDrift" after EA re-assessment), SpecDrift must not be overwritten by
// an earlier reason that sorts later.
func applyAssessmentCompletedEvent(resp *EffectivenessScoreResponse, eventData map[string]interface{}) {
	reason, ok := eventData["reason"].(string)
	if !ok {
		return
	}
	if resp.AssessmentStatus != eav1.AssessmentReasonSpecDrift {
		resp.AssessmentStatus = reason
	}
}

// finalizeEffectivenessResponse applies the DD-017 v2.1 weighted scoring
// formula (or the DD-EM-002 v1.1 spec-drift short-circuit) and derives the
// assessment status when no "assessment.completed" event set it explicitly.
// Both rules come from the shared scoring kernel (pkg/datastorage/
// effectiveness, #2842) so the per-correlation route and the
// execution-history row projection can never drift apart.
func finalizeEffectivenessResponse(resp *EffectivenessScoreResponse) *EffectivenessScoreResponse {
	// "no_data" is the unset sentinel (BuildEffectivenessResponse); a
	// recorded reason — including a terminal SpecDrift — passes through
	// DeriveStatus verbatim.
	recordedReason := ""
	if resp.AssessmentStatus != "no_data" {
		recordedReason = resp.AssessmentStatus
	}
	c := &resp.Components
	resp.AssessmentStatus = effectiveness.DeriveStatus(recordedReason,
		c.HealthAssessed || c.AlertAssessed || c.MetricsAssessed)
	resp.Score = effectiveness.FinalizeScore(ComputeWeightedScore(c), resp.AssessmentStatus)
	return resp
}

// ============================================================================
// HTTP HANDLER
// ============================================================================

// handleGetEffectivenessScore handles GET /api/v1/effectiveness/{correlation_id}.
// It queries audit events and computes the weighted score on demand.
//
// Business Requirements: BR-EM-001 to BR-EM-004
// Architecture: ADR-EM-001 Principle 5, DD-017 v2.1
func (s *Server) handleGetEffectivenessScore(w http.ResponseWriter, r *http.Request) {
	correlationID := chi.URLParam(r, "correlation_id")
	if correlationID == "" {
		writeValidationRFC7807Error(w, &validation.RFC7807Problem{
			Type:     "https://kubernaut.ai/problems/effectiveness/missing-correlation-id",
			Title:    "Missing Correlation ID",
			Status:   http.StatusBadRequest,
			Detail:   "correlation_id path parameter is required",
			Instance: r.URL.Path,
		}, s)
		return
	}

	// Optional namespace scope (#2766): RemediationRequest names are unique
	// only within a namespace; scoping the event query to the recorded EA
	// namespace prevents a same-name request in another namespace from
	// polluting the score. Absent keeps the unfiltered behavior.
	namespace := r.URL.Query().Get("namespace")

	// Query effectiveness audit events from the database
	events, err := s.queryEffectivenessEvents(r.Context(), correlationID, namespace)
	if err != nil {
		s.logger.Error(err, "Failed to query effectiveness events (redacted from client)",
			"correlation_id", correlationID)
		writeValidationRFC7807Error(w, &validation.RFC7807Problem{
			Type:     "https://kubernaut.ai/problems/effectiveness/query-error",
			Title:    "Effectiveness Query Error",
			Status:   http.StatusInternalServerError,
			Detail:   "An internal error occurred. Check server logs for details.",
			Instance: r.URL.Path,
		}, s)
		return
	}

	if len(events) == 0 {
		writeValidationRFC7807Error(w, &validation.RFC7807Problem{
			Type:     "https://kubernaut.ai/problems/effectiveness/not-found",
			Title:    "Effectiveness Assessment Not Found",
			Status:   http.StatusNotFound,
			Detail:   "No effectiveness assessment events found for correlation_id: " + correlationID,
			Instance: r.URL.Path,
		}, s)
		return
	}

	// Build response from component events
	resp := BuildEffectivenessResponse(correlationID, events)

	s.logger.Info("Effectiveness score computed",
		"correlation_id", correlationID,
		"score", resp.Score,
		"status", resp.AssessmentStatus,
		"health_assessed", resp.Components.HealthAssessed,
		"alert_assessed", resp.Components.AlertAssessed,
		"metrics_assessed", resp.Components.MetricsAssessed,
	)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.logger.Error(err, "failed to encode effectiveness response")
	}
}

// queryEffectivenessEvents queries audit events for a given correlation ID.
// Returns events filtered by event_category='effectiveness'.
//
// Convention (#211): All audit_events ORDER BY clauses MUST include event_id
// as a deterministic tiebreaker. Without it, same-timestamp events return in
// non-deterministic order, causing flaky tests and wrong assessment status.
func (s *Server) queryEffectivenessEvents(ctx context.Context, correlationID, namespace string) ([]*EffectivenessEvent, error) {
	// The namespace filter is applied only when supplied (#2766): absent
	// keeps the historical cross-namespace aggregation for existing
	// callers.
	query := `SELECT event_type, event_data FROM audit_events
		WHERE correlation_id = $1
		AND event_category = 'effectiveness'`
	args := []interface{}{correlationID}
	if namespace != "" {
		query += ` AND namespace = $2`
		args = append(args, namespace)
	}
	query += `
		ORDER BY event_timestamp ASC, event_id ASC
		LIMIT ` + fmt.Sprintf("$%d", len(args)+1)
	args = append(args, helpers.MaxEffectivenessResults)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			s.logger.Error(cerr, "Failed to close effectiveness query rows")
		}
	}()

	var events []*EffectivenessEvent
	for rows.Next() {
		var eventType string
		var eventDataJSON []byte
		if err := rows.Scan(&eventType, &eventDataJSON); err != nil {
			return nil, err
		}
		var eventData map[string]interface{}
		if err := json.Unmarshal(eventDataJSON, &eventData); err != nil {
			return nil, fmt.Errorf("corrupt JSONB in effectiveness event (type=%s): %w", eventType, err)
		}
		eventData["event_type"] = eventType
		events = append(events, &EffectivenessEvent{EventData: eventData})
	}

	return events, rows.Err()
}
