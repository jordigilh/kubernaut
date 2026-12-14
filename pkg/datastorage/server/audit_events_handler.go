/*
Copyright 2025 Jordi Gil.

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
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jordigilh/kubernaut/pkg/audit"
	"github.com/jordigilh/kubernaut/pkg/datastorage/dlq"
	dsclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/query"
	"github.com/jordigilh/kubernaut/pkg/datastorage/repository"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server/helpers"
	dsmiddleware "github.com/jordigilh/kubernaut/pkg/datastorage/server/middleware"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server/response"
	"github.com/jordigilh/kubernaut/pkg/datastorage/validation"
)

// ========================================
// RESPONSE TYPES (Structured Data)
// ========================================

// AuditEventCreatedResponse represents the response when an audit event is successfully created
type AuditEventCreatedResponse struct {
	EventID        string `json:"event_id"`
	EventTimestamp string `json:"event_timestamp"`
	Message        string `json:"message"`
}

// AuditEventAcceptedResponse represents the response when an audit event is queued for async processing (DLQ)
type AuditEventAcceptedResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// AuditEventsQueryResponse represents the response for audit events query API
type AuditEventsQueryResponse struct {
	Data       []*repository.AuditEvent       `json:"data"`
	Pagination *repository.PaginationMetadata `json:"pagination"`
}

// ========================================
// AUDIT EVENTS WRITE HANDLER (TDD GREEN Phase)
// 📋 Tests Define Contract: test/integration/datastorage/audit_events_write_api_test.go
// Authority: DAY21_PHASE1_IMPLEMENTATION_PLAN.md Phase 3
// ========================================
//
// This file implements HTTP WRITE API handler for unified audit_events table.
//
// TDD DRIVEN DESIGN:
// - Tests written FIRST (audit_events_write_api_test.go - 8 scenarios)
// - Handler implements MINIMAL functionality to pass tests
// - Contract defined by test expectations
//
// Business Requirements:
// - BR-STORAGE-033: Generic audit write API
// - BR-STORAGE-032: Unified audit trail
//
// OpenAPI Compliance:
// - Endpoint: POST /api/v1/audit/events
// - Request Body: JSON with required fields (version, service, event_type, event_timestamp, correlation_id, outcome, operation, event_data)
// - Response: 201 Created with event_id (UUID) and created_at
// - Errors: 400 Bad Request, 500 Internal Server Error (RFC 7807)
//
// ========================================

// handleCreateAuditEvent handles POST /api/v1/audit/events
// BR-STORAGE-033: Generic audit write API for unified audit table
//
// Request Body: JSON with required fields (version, service, event_type, event_timestamp, correlation_id, outcome, operation, event_data)
// Success Response: 201 Created with event_id (UUID) and created_at
// Error Responses: 400 Bad Request, 500 Internal Server Error (RFC 7807)
func (s *Server) handleCreateAuditEvent(w http.ResponseWriter, r *http.Request) {
	s.logger.V(2).Info("handleCreateAuditEvent called",
		"method", r.Method,
		"path", r.URL.Path,
		"remote_addr", r.RemoteAddr)

	// Create context with timeout for database operations
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	req, auditEvent, repositoryEvent, ok := s.parseAndValidateAuditEventRequest(ctx, w, r)
	if !ok {
		return
	}

	s.persistAuditEventWithDLQFallback(ctx, w, r, req, auditEvent, repositoryEvent)
}

// parseAndValidateAuditEventRequest implements steps 1-5 of handleCreateAuditEvent:
// decode the OpenAPI request body, validate business rules, convert to the
// internal audit event, resolve the parent_event_id FK, and convert to the
// repository type. On any failure it writes the RFC 7807 error response
// itself and returns ok=false. Extracted from handleCreateAuditEvent
// (Wave 6 6f GREEN: funlen remediation) — pure code motion, no behavior change.
func (s *Server) parseAndValidateAuditEventRequest(ctx context.Context, w http.ResponseWriter, r *http.Request) (dsclient.AuditEventRequest, *audit.AuditEvent, *repository.AuditEvent, bool) {
	// 1-3. Decode, validate business rules, and convert to the internal audit event
	req, auditEvent, ok := s.decodeAndConvertAuditEventRequest(w, r)
	if !ok {
		return req, nil, nil, false
	}

	// 4. Handle parent_event_id FK constraint (query parent's event_date)
	if !s.resolveParentEventFK(ctx, w, req, auditEvent) {
		return req, nil, nil, false
	}

	// 5. Convert to repository type
	s.logger.V(2).Info("Converting to repository type...")
	repositoryEvent, err := helpers.ConvertToRepositoryAuditEvent(auditEvent)
	if err != nil {
		// Conversion errors are client-side validation errors (e.g., invalid event_data JSON)
		// Return 400 Bad Request, not 500 Internal Server Error
		s.logger.Info("Invalid event_data format", "error", err)
		response.WriteRFC7807Error(w, http.StatusBadRequest, "invalid_event_data", "Invalid Event Data",
			"The event_data field could not be processed; check JSON structure and field types", s.logger)
		return req, nil, nil, false
	}

	s.logger.V(2).Info("Request parsed and validated successfully",
		"event_type", req.EventType,
		"event_category", string(req.EventCategory),
		"correlation_id", req.CorrelationID)

	return req, auditEvent, repositoryEvent, true
}

// decodeAndConvertAuditEventRequest implements steps 1-3 of handleCreateAuditEvent:
// decode the OpenAPI request body, validate business rules, convert to the
// internal audit event, and validate EventData size/depth (SI-10). On any
// failure it writes the RFC 7807 error response itself and returns ok=false.
// Extracted from parseAndValidateAuditEventRequest (Wave 6 6f GREEN: funlen
// remediation) — pure code motion, no behavior change.
func (s *Server) decodeAndConvertAuditEventRequest(w http.ResponseWriter, r *http.Request) (dsclient.AuditEventRequest, *audit.AuditEvent, bool) {
	// 1. Parse request body using OpenAPI type (type-safe, no manual parsing)
	s.logger.V(2).Info("Parsing request body with OpenAPI types...")
	var req dsclient.AuditEventRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if dsmiddleware.IsMaxBytesError(err) {
			dsmiddleware.WriteMaxBytesExceeded(w, s.logger)
			return req, nil, false
		}
		s.logger.Info("Invalid JSON in request body", "error", err, "remote_addr", r.RemoteAddr)
		response.WriteRFC7807Error(w, http.StatusBadRequest, "invalid_request", "Invalid Request",
			"The request body could not be parsed as valid JSON", s.logger)
		return req, nil, false
	}

	// 2. Validate business rules (OpenAPI already validated required fields, types, and enums)
	// Gap 1.2 REFACTOR: Enhanced validation (timestamp bounds, field lengths)
	s.logger.V(2).Info("Validating business rules...")
	if err := helpers.ValidateAuditEventRequest(&req); err != nil {
		s.logger.Info("Business validation failed", "error", err)
		response.WriteRFC7807Error(w, http.StatusBadRequest, "validation-error", "Validation Error", "audit event request failed validation", s.logger)
		return req, nil, false
	}

	// 3. Convert OpenAPI request to internal audit event (trusted actor from oauth-proxy header)
	s.logger.V(2).Info("Converting OpenAPI request to internal type...")
	authenticatedActorID := r.Header.Get("X-Auth-Request-User")
	auditEvent, err := helpers.ConvertAuditEventRequest(req, authenticatedActorID)
	if err != nil {
		s.logger.Error(err, "Failed to convert audit event request",
			"event_type", req.EventType,
			"correlation_id", req.CorrelationID)
		response.WriteRFC7807InternalError(w, "conversion_error", "Conversion Error", err, s.logger)
		return req, nil, false
	}

	// D2/SI-10: Validate EventData size and depth (defense-in-depth, consistent with DLQ replay)
	if err := dlq.ValidateEventData(auditEvent.EventData); err != nil {
		s.logger.Info("EventData validation failed", "error", err,
			"correlation_id", req.CorrelationID)
		response.WriteRFC7807Error(w, http.StatusBadRequest, "validation-error", "Validation Error",
			"event_data exceeds size or nesting depth limits", s.logger)
		return req, nil, false
	}

	return req, auditEvent, true
}

// resolveParentEventFK implements step 4 of handleCreateAuditEvent: when
// parent_event_id is set, resolve the parent's event_date so the composite FK
// (parent_event_id, parent_event_date) is fully satisfied (DF-C2). On failure
// it writes the RFC 7807 error response itself and returns false. Extracted
// from parseAndValidateAuditEventRequest (Wave 6 6f GREEN: funlen
// remediation) — pure code motion, no behavior change.
func (s *Server) resolveParentEventFK(ctx context.Context, w http.ResponseWriter, req dsclient.AuditEventRequest, auditEvent *audit.AuditEvent) bool {
	if !req.ParentEventID.IsSet() {
		return true
	}

	parentEventID := req.ParentEventID.Value
	var parentDate time.Time
	if err := s.db.QueryRowContext(ctx,
		"SELECT event_date FROM audit_events WHERE event_id = $1",
		parentEventID).Scan(&parentDate); err != nil {
		s.logger.Info("Parent event not found", "error", err, "parent_event_id", parentEventID.String())
		response.WriteRFC7807Error(w, http.StatusBadRequest, "validation-error", "Validation Error", "parent event does not exist", s.logger)
		return false
	}
	auditEvent.ParentEventID = &parentEventID
	auditEvent.ParentEventDate = &parentDate
	return true
}

// persistAuditEventWithDLQFallback implements steps 6-7 of handleCreateAuditEvent:
// write the audit event to the database, falling back to the DLQ (DD-009) on
// database failure, and emit the write-duration/audit-lag metrics
// (BR-STORAGE-019). Extracted from handleCreateAuditEvent (Wave 6 6f GREEN:
// funlen remediation) — pure code motion, no behavior change.
func (s *Server) persistAuditEventWithDLQFallback(ctx context.Context, w http.ResponseWriter, r *http.Request, req dsclient.AuditEventRequest, auditEvent *audit.AuditEvent, repositoryEvent *repository.AuditEvent) {
	// 6. Persist to database via repository
	s.logger.V(2).Info("Writing audit event to database...")

	// Record write duration metric (BR-STORAGE-019)
	start := time.Now()
	created, err := s.auditEventsRepo.Create(ctx, repositoryEvent)
	duration := time.Since(start).Seconds()

	// Emit write_duration metric for observability
	// Metrics are guaranteed non-nil by constructor
	s.metrics.WriteDuration.WithLabelValues("audit_events").Observe(duration)

	if err != nil {
		if errors.Is(err, repository.ErrAuditEventIDConflict) {
			response.WriteRFC7807ErrorWithRequestID(w, http.StatusConflict, "audit_event_id_conflict", "Audit Event ID Conflict", err.Error(), r.URL.Path, s.logger)
			return
		}
		s.logger.Error(err, "Database write failed",
			"event_type", req.EventType,
			"correlation_id", req.CorrelationID,
			"duration_seconds", duration)
		s.fallbackAuditEventToDLQ(w, r, req, auditEvent, err) //nolint:contextcheck // DLQ fallback is a last-resort integrity path; must not risk losing events to the same request context that saw the primary write fail
		return
	}

	// 7. Record metrics (BR-STORAGE-019: Logging and metrics)
	// Record audit lag (time between event occurrence and write)
	lag := time.Since(req.EventTimestamp).Seconds()
	s.metrics.AuditLagSeconds.WithLabelValues(normalizeEventCategory(string(req.EventCategory))).Observe(lag)

	// 7. Success - return 201 Created with event_id and created_at
	s.logger.Info("Audit event created successfully",
		"event_id", created.EventID.String(),
		"event_type", created.EventType,
		"event_category", created.EventCategory,
		"correlation_id", created.CorrelationID,
		"duration_seconds", duration)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	responseBody := AuditEventCreatedResponse{
		EventID:        created.EventID.String(),
		EventTimestamp: created.EventTimestamp.Format(time.RFC3339), // ADR-034
		Message:        "Audit event created successfully",
	}
	if err := json.NewEncoder(w).Encode(responseBody); err != nil {
		s.logger.Error(err, "failed to encode success response")
	}
}

// fallbackAuditEventToDLQ implements the DD-009 DLQ fallback path of
// persistAuditEventWithDLQFallback: on a database write failure, enqueue the
// audit event to the DLQ using a fresh (non-request-scoped) context so the
// fallback can still succeed even if the original DB operation timed out.
// Writes the RFC 7807/202-Accepted response itself. Extracted from
// persistAuditEventWithDLQFallback (Wave 6 6f GREEN: funlen remediation) —
// pure code motion, no behavior change.
func (s *Server) fallbackAuditEventToDLQ(w http.ResponseWriter, r *http.Request, req dsclient.AuditEventRequest, auditEvent *audit.AuditEvent, dbErr error) {
	// DD-009: DLQ fallback on database errors
	s.logger.Info("Attempting DLQ fallback for audit event",
		"event_type", req.EventType,
		"correlation_id", req.CorrelationID,
		"db_error", dbErr.Error())

	// Create a FRESH context for DLQ write (not tied to original request timeout)
	// DD-009: DLQ fallback must succeed even if DB operation timed out
	dlqCtx, dlqCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer dlqCancel()

	// Attempt to enqueue to DLQ
	// Note: auditEvent already has EventData as []byte from ConvertAuditEventRequest
	if dlqErr := s.dlqClient.EnqueueAuditEvent(dlqCtx, auditEvent, dbErr); dlqErr != nil {
		s.logger.Error(dlqErr, "DLQ fallback also failed - data loss risk",
			"event_type", req.EventType,
			"correlation_id", req.CorrelationID,
			"original_error", dbErr.Error())

		// Both database and DLQ failed - return 500
		response.WriteRFC7807ErrorWithRequestID(w, http.StatusInternalServerError, "database_error", "Database Error", "Failed to write audit event to database and DLQ", r.URL.Path, s.logger)
		return
	}

	s.logger.Info("DLQ fallback succeeded",
		"event_type", req.EventType,
		"correlation_id", req.CorrelationID)

	// DLQ success - return 202 Accepted (async processing)
	acceptedResp := AuditEventAcceptedResponse{
		Status:  "accepted",
		Message: "audit event queued for async processing",
	}
	response.WriteJSON(w, http.StatusAccepted, acceptedResp, s.logger)
}

// ========================================
// AUDIT EVENTS QUERY HANDLER (TDD GREEN Phase)
// 📋 Tests Define Contract: test/integration/datastorage/audit_events_query_api_test.go
// Authority: DD-STORAGE-010 Query API Pagination Strategy
// ========================================
//
// This file implements HTTP QUERY API handler for unified audit_events table.
//
// TDD DRIVEN DESIGN:
// - Tests written FIRST (audit_events_query_api_test.go - 10 scenarios)
// - Handler implements MINIMAL functionality to pass tests
// - Contract defined by test expectations
//
// Business Requirements:
// - BR-STORAGE-021: REST API Read Endpoints
// - BR-STORAGE-022: Query Filtering
// - BR-STORAGE-023: Pagination Validation
//
// DD-STORAGE-010 Compliance:
// - V1.0: Offset-based pagination (limit/offset)
// - Query Parameters: correlation_id, event_type, service, outcome, severity, since, until, limit, offset
// - Response: JSON with data array and pagination metadata
// - Errors: 400 Bad Request (RFC 7807)
//
// ========================================

// handleQueryAuditEvents handles GET /api/v1/audit/events
// BR-STORAGE-021: REST API Read Endpoints
// BR-STORAGE-022: Query Filtering
// BR-STORAGE-023: Pagination Validation
// DD-STORAGE-010: Offset-based pagination
func (s *Server) handleQueryAuditEvents(w http.ResponseWriter, r *http.Request) {
	s.logger.V(2).Info("handleQueryAuditEvents called",
		"method", r.Method,
		"path", r.URL.Path,
		"query", r.URL.RawQuery,
		"remote_addr", r.RemoteAddr)

	// Create context with timeout for database operations
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// 1. Parse and validate query parameters
	filters, err := s.parseQueryFilters(r)
	if err != nil {
		s.logger.Info("Invalid query parameters",
			"error", err,
			"query", r.URL.RawQuery)
		writeValidationRFC7807Error(w, validation.NewValidationErrorProblem("query parameters", map[string]string{
			"query": "invalid query parameters",
		}), s)
		return
	}

	// 2-3. Build SQL from filters and execute via repository
	events, pagination, ok := s.buildAndExecuteAuditEventsQuery(ctx, w, r, filters)
	if !ok {
		return
	}

	// 4. Success - return 200 OK with data and pagination metadata
	s.logger.Info("Audit events queried successfully",
		"count", len(events),
		"total", pagination.Total,
		"limit", pagination.Limit,
		"offset", pagination.Offset)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	responseBody := AuditEventsQueryResponse{
		Data:       events,
		Pagination: pagination,
	}
	if err := json.NewEncoder(w).Encode(responseBody); err != nil {
		s.logger.Error(err, "failed to encode query response")
	}
}

// buildAndExecuteAuditEventsQuery implements steps 2-3 of handleQueryAuditEvents:
// build the SQL query (and its count query) from the parsed filters, then
// execute both via the repository. On any failure it writes the RFC 7807
// error response itself and returns ok=false. Extracted from
// handleQueryAuditEvents (Wave 6 6f GREEN: funlen remediation) — pure code
// motion, no behavior change.
func (s *Server) buildAndExecuteAuditEventsQuery(ctx context.Context, w http.ResponseWriter, r *http.Request, filters *queryFilters) ([]*repository.AuditEvent, *repository.PaginationMetadata, bool) {
	// 2. Build SQL query using AuditEventsQueryBuilder
	builder := s.buildQueryFromFilters(filters)
	querySQL, args, err := builder.Build()
	if err != nil {
		s.logger.Info("Failed to build query",
			"error", err)
		writeValidationRFC7807Error(w, validation.NewValidationErrorProblem("query parameters", map[string]string{
			"pagination": "invalid pagination parameters",
		}), s)
		return nil, nil, false
	}

	// Build count query
	countSQL, _, err := builder.BuildCount()
	if err != nil {
		s.logger.Info("Failed to build count query",
			"error", err)
		writeValidationRFC7807Error(w, &validation.RFC7807Problem{
			Type:     "https://kubernaut.ai/problems/internal-error",
			Title:    "Internal Server Error",
			Status:   http.StatusInternalServerError,
			Detail:   "Failed to build count query",
			Instance: r.URL.Path,
		}, s)
		return nil, nil, false
	}

	// 3. Execute query via repository
	events, pagination, err := s.auditEventsRepo.Query(ctx, querySQL, countSQL, args)
	if err != nil {
		s.logger.Error(err, "Failed to query audit events")
		writeValidationRFC7807Error(w, &validation.RFC7807Problem{
			Type:     "https://kubernaut.ai/problems/database-error",
			Title:    "Database Error",
			Status:   http.StatusInternalServerError,
			Detail:   "Failed to query audit events from database",
			Instance: r.URL.Path,
		}, s)
		return nil, nil, false
	}

	return events, pagination, true
}

// parseQueryFilters extracts and validates query parameters from HTTP request
func (s *Server) parseQueryFilters(r *http.Request) (*queryFilters, error) {
	query := r.URL.Query()

	filters := &queryFilters{
		correlationID: query.Get("correlation_id"),
		eventType:     query.Get("event_type"),
		service:       query.Get("event_category"), // ADR-034: Use event_category parameter
		outcome:       query.Get("event_outcome"),  // ADR-034: Use event_outcome parameter
		severity:      query.Get("severity"),
		detailKey:     query.Get("detail_key"),   // Issue #1199
		detailValue:   query.Get("detail_value"), // Issue #1199
		// CR-D7 (#2837): the middleware no longer lets kin-openapi inject
		// schema defaults into the query, so the handler carries the
		// published contract's own default (spec: limit default 50). The
		// previous 100 was never observable on the wire — kin's injection
		// overrode it with 50 before the handler parsed.
		limit:  50, // Default limit (the OpenAPI contract's limit default)
		offset: 0,  // Default offset
	}

	// Issue #1199: detail_key and detail_value must be paired
	if (filters.detailKey != "" && filters.detailValue == "") || (filters.detailKey == "" && filters.detailValue != "") {
		return nil, fmt.Errorf("detail_key and detail_value must both be provided or both omitted")
	}

	// Parse time parameters
	if sinceParam := query.Get("since"); sinceParam != "" {
		since, err := s.parseTimeParam(sinceParam)
		if err != nil {
			return nil, err
		}
		filters.since = &since
	}

	if untilParam := query.Get("until"); untilParam != "" {
		until, err := s.parseTimeParam(untilParam)
		if err != nil {
			return nil, err
		}
		filters.until = &until
	}

	// Parse pagination parameters
	if limitParam := query.Get("limit"); limitParam != "" {
		var limit int
		if _, err := fmt.Sscanf(limitParam, "%d", &limit); err != nil {
			return nil, fmt.Errorf("invalid limit parameter: must be an integer")
		}
		filters.limit = limit
	}

	if offsetParam := query.Get("offset"); offsetParam != "" {
		var offset int
		if _, err := fmt.Sscanf(offsetParam, "%d", &offset); err != nil {
			return nil, fmt.Errorf("invalid offset parameter: must be an integer")
		}
		filters.offset = offset
	}

	return filters, nil
}

// parseTimeParam parses time parameters (relative or absolute)
// DD-STORAGE-010: Time parsing for query API
func (s *Server) parseTimeParam(param string) (time.Time, error) {
	// Import the time parser from query package
	return query.ParseTimeParam(param)
}

// buildQueryFromFilters creates an AuditEventsQueryBuilder from parsed filters
func (s *Server) buildQueryFromFilters(filters *queryFilters) *query.AuditEventsQueryBuilder {
	builder := query.NewAuditEventsQueryBuilder(query.WithAuditEventsLogger(s.logger))

	if filters.correlationID != "" {
		builder = builder.WithCorrelationID(filters.correlationID)
	}
	if filters.eventType != "" {
		builder = builder.WithEventType(filters.eventType)
	}
	if filters.service != "" {
		builder = builder.WithService(filters.service)
	}
	if filters.outcome != "" {
		builder = builder.WithOutcome(filters.outcome)
	}
	if filters.severity != "" {
		builder = builder.WithSeverity(filters.severity)
	}
	if filters.since != nil {
		builder = builder.WithSince(*filters.since)
	}
	if filters.until != nil {
		builder = builder.WithUntil(*filters.until)
	}

	if filters.detailKey != "" && filters.detailValue != "" {
		builder = builder.WithEventDataFilter(filters.detailKey, filters.detailValue)
	}

	builder = builder.WithLimit(filters.limit).WithOffset(filters.offset)

	return builder
}

// queryFilters holds parsed query parameters
// Note: 'service' and 'outcome' kept for API backward compatibility,
// but map to ADR-034 event_category and event_outcome in database
type queryFilters struct {
	correlationID string
	eventType     string
	service       string // Maps to event_category (ADR-034)
	outcome       string // Maps to event_outcome (ADR-034)
	severity      string
	detailKey     string // Issue #1199: JSONB field key for event_data filter
	detailValue   string // Issue #1199: JSONB field value for event_data filter
	since         *time.Time
	until         *time.Time
	limit         int
	offset        int
}

// ========================================
// NOTE: Meta-auditing removed per DD-AUDIT-002 V2.0.1
// ========================================
//
// The following self-audit events were removed as redundant:
// - datastorage.audit.written (event in DB IS proof of success)
// - datastorage.audit.failed (DLQ already captures failures)
// - datastorage.dlq.fallback (DLQ record IS proof of fallback)
//
// Operational visibility maintained through:
// - Prometheus metrics (audit_writes_total)
// - Structured logs (all operations logged)
// - DLQ records (failed writes captured)
//
// ========================================

// knownEventCategories bounds the set of values used as Prometheus label values
// to prevent unbounded cardinality from user-supplied input (Issue #674 Bug 9).
// Aligned with AuditEventRequestEventCategory enum in the OpenAPI spec.
var knownEventCategories = map[string]bool{
	"gateway":           true,
	"notification":      true,
	"analysis":          true,
	"aiagent":           true,
	"signalprocessing":  true,
	"workflow":          true,
	"workflowexecution": true,
	"orchestration":     true,
	"orchestrator":      true,
	"approval":          true,
	"effectiveness":     true,
	"actiontype":        true,
	"remediation":       true,
	"security":          true,
	"system":            true,
	"alert":             true,
	"aianalysis":        true,
	"apifrontend":       true,
}

// normalizeEventCategory maps request-supplied event categories to a bounded
// set for safe use as Prometheus label values.
func normalizeEventCategory(category string) string {
	if knownEventCategories[category] {
		return category
	}
	return "other"
}
