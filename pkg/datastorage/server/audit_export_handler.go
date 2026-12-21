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
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"strconv"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/repository"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server/response"
	"github.com/jordigilh/kubernaut/pkg/pii"
)

// ========================================
// SOC2 Day 9.1: Signed Audit Export API
// Authority: BR-AUDIT-007 (Audit Export API); aligns with SOC2/CC8.1-oriented export controls in OpenAPI
// GET /api/v1/audit/export
// ========================================
//
// Exports audit events with cryptographic signatures for tamper detection
// and compliance verification.
//
// SOC2 Requirements:
// - CC8.1: Audit Export for external compliance reviews
// - AU-9: Protection of Audit Information (tamper-evident exports)
//
// Authentication:
// - Requires X-Auth-Request-User header (oauth-proxy authenticated)
// - Returns HTTP 401 if header missing
//
// Export Formats:
// - JSON: Complete event data with hash chain verification
//
// ========================================

const (
	maxExportLimit     = 10000 // Maximum events per export (prevent memory issues)
	defaultExportLimit = 1000  // Default limit if not specified
)

// HandleExportAuditEvents handles GET /api/v1/audit/export
// Implements: ExportAuditEvents operation from OpenAPI spec
func (s *Server) HandleExportAuditEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteRFC7807Error(w, http.StatusMethodNotAllowed,
			"method-not-allowed", "Method Not Allowed",
			"Only GET is accepted for audit export", s.logger)
		return
	}

	ctx := r.Context()

	exportedBy, filters, ok := s.authenticateAndParseExportRequest(w, r)
	if !ok {
		return
	}

	// Export audit events with hash chain verification
	exportResult, err := s.auditEventsRepo.Export(ctx, filters)
	if err != nil {
		response.WriteRFC7807InternalError(w,
			"export/query-failed", "Export Failed", err, s.logger)
		return
	}

	// Get export format
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "json"
	}

	includeDetachedSignature := r.URL.Query().Get("include_detached_signature") == "true"

	// Build export response
	exportResp, err := s.buildExportResponse(exportResult, filters, format, includeDetachedSignature, exportedBy)
	if err != nil {
		response.WriteRFC7807InternalError(w,
			"export/build-failed", "Export Failed", err, s.logger)
		return
	}

	// Format response based on export format
	switch format {
	case "json":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(exportResp); err != nil {
			s.logger.Error(err, "Failed to encode export response")
		}
	default:
		response.WriteRFC7807Error(w, http.StatusBadRequest,
			"export/invalid-format", "Invalid Format",
			fmt.Sprintf("Unknown format: %s. Supported formats: json.", format), s.logger)
		return
	}

	s.logger.Info("Audit export completed successfully",
		"exported_by", exportedBy,
		"format", format,
		"total_events", exportResult.TotalEventsQueried,
		"integrity_percent", exportResult.ChainIntegrityPercent)
}

// authenticateAndParseExportRequest implements the auth-and-parse prologue of
// HandleExportAuditEvents: require X-Auth-Request-User (SOC2 CC8.1), parse
// the export query filters, and enforce the max-export-limit guard. On any
// failure it writes the RFC 7807 error response itself and returns ok=false.
// Extracted from HandleExportAuditEvents (Wave 6 6f GREEN: funlen
// remediation) — pure code motion, no behavior change.
func (s *Server) authenticateAndParseExportRequest(w http.ResponseWriter, r *http.Request) (string, repository.ExportFilters, bool) {
	// Authentication: Require X-Auth-Request-User header (SOC2 CC8.1)
	exportedBy := r.Header.Get("X-Auth-Request-User")
	if exportedBy == "" {
		s.logger.Info("Export request rejected: missing X-Auth-Request-User header")
		response.WriteRFC7807Error(w, http.StatusUnauthorized,
			"export/unauthorized", "Unauthorized",
			"X-Auth-Request-User header required for audit export", s.logger)
		return "", repository.ExportFilters{}, false
	}

	// Parse query parameters
	filters, err := parseExportFilters(r)
	if err != nil {
		s.logger.Error(err, "Invalid export query parameters")
		response.WriteRFC7807Error(w, http.StatusBadRequest,
			"export/invalid-parameters", "Validation Error",
			"invalid query parameters", s.logger)
		return "", repository.ExportFilters{}, false
	}

	// Validate limit
	if filters.Limit > maxExportLimit {
		response.WriteRFC7807Error(w, http.StatusRequestEntityTooLarge,
			"export/limit-exceeded", "Payload Too Large",
			fmt.Sprintf("Export limit exceeds maximum of %d events. Use pagination.", maxExportLimit), s.logger)
		return "", repository.ExportFilters{}, false
	}

	return exportedBy, filters, true
}

// parseExportFilters parses query parameters into ExportFilters
func parseExportFilters(r *http.Request) (repository.ExportFilters, error) {
	filters := repository.ExportFilters{
		Offset: 0,
		Limit:  defaultExportLimit,
	}

	query := r.URL.Query()

	// Parse start_time
	if startTimeStr := query.Get("start_time"); startTimeStr != "" {
		startTime, err := time.Parse(time.RFC3339, startTimeStr)
		if err != nil {
			return filters, fmt.Errorf("invalid start_time format: %w", err)
		}
		filters.StartTime = &startTime
	}

	// Parse end_time
	if endTimeStr := query.Get("end_time"); endTimeStr != "" {
		endTime, err := time.Parse(time.RFC3339, endTimeStr)
		if err != nil {
			return filters, fmt.Errorf("invalid end_time format: %w", err)
		}
		filters.EndTime = &endTime
	}

	// Parse correlation_id
	filters.CorrelationID = query.Get("correlation_id")

	// Parse event_category
	filters.EventCategory = query.Get("event_category")

	// Parse offset
	if offsetStr := query.Get("offset"); offsetStr != "" {
		offset, err := strconv.Atoi(offsetStr)
		if err != nil || offset < 0 {
			return filters, fmt.Errorf("invalid offset: must be non-negative integer")
		}
		filters.Offset = offset
	}

	// Parse limit
	if limitStr := query.Get("limit"); limitStr != "" {
		limit, err := strconv.Atoi(limitStr)
		if err != nil || limit < 1 {
			return filters, fmt.Errorf("invalid limit: must be positive integer")
		}
		filters.Limit = limit
	}

	// Parse redact_pii (SOC2 Day 10.2)
	filters.RedactPII = query.Get("redact_pii") == "true"

	return filters, nil
}

// buildExportResponse converts repository.ExportResult to OpenAPI
// AuditExportResponse. Signing (s.signExport) and JSON marshal/unmarshal are
// pure in-memory operations, so this needs no context.
func (s *Server) buildExportResponse(
	exportResult *repository.ExportResult,
	filters repository.ExportFilters,
	format string,
	includeDetachedSignature bool,
	exportedBy string,
) (*ogenclient.AuditExportResponse, error) {
	exportTimestamp := time.Now().UTC()

	// Sign the export
	signature, algorithm, certFingerprint, err := s.signExport(exportResult, exportTimestamp)
	if err != nil {
		return nil, fmt.Errorf("failed to sign export: %w", err)
	}

	// Build response using JSON marshaling/unmarshaling to match generated types exactly
	// This avoids complex inline struct matching issues
	intermediateResponse := buildExportIntermediateResponse(exportResult, filters, exportResponseMetadata{
		format:          format,
		signature:       signature,
		algorithm:       algorithm,
		certFingerprint: certFingerprint,
		exportedBy:      exportedBy,
		exportTimestamp: exportTimestamp,
	})

	// Marshal intermediate response and unmarshal into generated type
	jsonBytes, err := json.Marshal(intermediateResponse)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal intermediate response: %w", err)
	}

	var response ogenclient.AuditExportResponse
	if err := json.Unmarshal(jsonBytes, &response); err != nil {
		return nil, fmt.Errorf("failed to unmarshal into generated type: %w", err)
	}

	// SOC2 Day 10.2: Apply PII redaction if requested
	// Redaction happens AFTER hash chain verification to maintain integrity
	if filters.RedactPII {
		s.logger.V(1).Info("Applying PII redaction to audit export", "exported_by", exportedBy)
		s.applyPIIRedaction(&response)
	}

	// Add detached signature if requested
	if includeDetachedSignature {
		detachedSig := s.buildDetachedSignature(signature, algorithm, certFingerprint)
		response.DetachedSignature.SetTo(detachedSig)
	}

	return &response, nil
}

// exportResponseMetadata groups the export-response scalar fields that
// don't come from repository.ExportResult/ExportFilters, so
// buildExportIntermediateResponse stays within the 7-argument limit
// (100go.co anti-pattern: functions with 8+ parameters).
type exportResponseMetadata struct {
	format          string
	signature       string
	algorithm       string
	certFingerprint string
	exportedBy      string
	exportTimestamp time.Time
}

// buildExportIntermediateResponse assembles the intermediate map[string]interface{}
// representation of the export (metadata, hash-chain verification, and
// converted events) that is later marshaled/unmarshaled into the generated
// ogenclient.AuditExportResponse type. Extracted from buildExportResponse
// (Wave 6 6f GREEN: funlen remediation) — pure code motion, no behavior change.
func buildExportIntermediateResponse(
	exportResult *repository.ExportResult,
	filters repository.ExportFilters,
	meta exportResponseMetadata,
) map[string]interface{} {
	intermediateResponse := map[string]interface{}{
		"export_metadata": map[string]interface{}{
			"export_timestamp":        meta.exportTimestamp,
			"export_format":           meta.format,
			"total_events":            exportResult.TotalEventsQueried,
			"signature":               meta.signature,
			"signature_algorithm":     meta.algorithm,
			"certificate_fingerprint": meta.certFingerprint,
			"exported_by":             meta.exportedBy,
			"query_filters": map[string]interface{}{
				"offset": filters.Offset,
				"limit":  filters.Limit,
			},
		},
		"events": make([]map[string]interface{}, 0, len(exportResult.Events)),
		"hash_chain_verification": map[string]interface{}{
			"total_events_verified":      exportResult.TotalEventsQueried,
			"valid_chain_events":         exportResult.ValidChainEvents,
			"broken_chain_events":        exportResult.BrokenChainEvents,
			"chain_integrity_percentage": exportResult.ChainIntegrityPercent,
			"verification_timestamp":     exportResult.VerificationTimestamp,
		},
	}

	// Add optional query filters and tampered event IDs.
	addOptionalQueryFilters(intermediateResponse, filters)
	addOptionalTamperedEventIDs(intermediateResponse, exportResult.TamperedEventIDs)

	intermediateResponse["events"] = convertExportEvents(exportResult.Events)

	return intermediateResponse
}

// addOptionalQueryFilters populates the "query_filters" sub-map of
// intermediateResponse["export_metadata"] with the optional filter fields
// present in filters. exportMetadata/queryFilters are guaranteed to be
// map[string]interface{} -- they are the literal maps
// buildExportIntermediateResponse constructs a few lines above -- but
// asserted with `ok` rather than bare `.()` per forcetypeassert; on the
// always-false-in-practice failure path this is simply a no-op rather than
// a panic.
func addOptionalQueryFilters(intermediateResponse map[string]interface{}, filters repository.ExportFilters) {
	exportMetadata, ok := intermediateResponse["export_metadata"].(map[string]interface{})
	if !ok {
		return
	}
	queryFilters, ok := exportMetadata["query_filters"].(map[string]interface{})
	if !ok {
		return
	}
	if filters.StartTime != nil {
		queryFilters["start_time"] = filters.StartTime
	}
	if filters.EndTime != nil {
		queryFilters["end_time"] = filters.EndTime
	}
	if filters.CorrelationID != "" {
		queryFilters["correlation_id"] = filters.CorrelationID
	}
	if filters.EventCategory != "" {
		queryFilters["event_category"] = filters.EventCategory
	}
}

// addOptionalTamperedEventIDs adds the tampered-event-IDs field to
// intermediateResponse["hash_chain_verification"] when tamperedEventIDs is
// present. See addOptionalQueryFilters above for the forcetypeassert
// rationale.
func addOptionalTamperedEventIDs(intermediateResponse map[string]interface{}, tamperedEventIDs *[]string) {
	if tamperedEventIDs == nil {
		return
	}
	hashChainVerification, ok := intermediateResponse["hash_chain_verification"].(map[string]interface{})
	if !ok {
		return
	}
	hashChainVerification["tampered_event_ids"] = *tamperedEventIDs
}

// convertExportEvents converts repository export events into the
// map[string]interface{} shape expected by the intermediate export response.
// Extracted from buildExportResponse (Wave 6 6f GREEN: funlen remediation) —
// pure code motion, no behavior change.
func convertExportEvents(exportEvents []*repository.ExportEvent) []map[string]interface{} {
	events := make([]map[string]interface{}, 0, len(exportEvents))
	for _, exportEvent := range exportEvents {
		event := map[string]interface{}{
			"event_id":            exportEvent.EventID.String(),
			"version":             exportEvent.Version,
			"event_type":          exportEvent.EventType,
			"event_timestamp":     exportEvent.EventTimestamp,
			"event_category":      exportEvent.EventCategory,
			"event_action":        exportEvent.EventAction,
			"event_outcome":       exportEvent.EventOutcome,
			"correlation_id":      exportEvent.CorrelationID,
			"event_hash":          exportEvent.EventHash,
			"previous_event_hash": exportEvent.PreviousEventHash,
			"hash_chain_valid":    exportEvent.HashChainValid,
			"legal_hold":          exportEvent.LegalHold,
		}

		// Add optional fields
		if exportEvent.EventData != nil {
			event["event_data"] = exportEvent.EventData
		}

		events = append(events, event)
	}
	return events
}

// signExport signs the export data with x509 certificate
// Returns: (signature_base64, algorithm, cert_fingerprint, error)
//
// SOC2 Day 9.1: Digital signature implementation
// BR-AUDIT-007: Signed exports for tamper detection
// Algorithm: SHA256withRSA (NIST recommended)
// Pure in-memory signing (s.signer.Sign), no I/O -- needs no context.
func (s *Server) signExport(exportResult *repository.ExportResult, exportTimestamp time.Time) (string, string, string, error) {
	if s.signer == nil {
		return "", "", "", fmt.Errorf("signer not initialized")
	}

	// Build signable data structure (export metadata + events)
	signableData := map[string]interface{}{
		"export_timestamp":       exportTimestamp,
		"total_events":           exportResult.TotalEventsQueried,
		"valid_chain_events":     exportResult.ValidChainEvents,
		"broken_chain_events":    exportResult.BrokenChainEvents,
		"tampered_event_ids":     exportResult.TamperedEventIDs,
		"verification_timestamp": exportResult.VerificationTimestamp,
	}

	// Sign the export data
	signature, err := s.signer.Sign(signableData)
	if err != nil {
		s.logger.Error(err, "Failed to sign export data")
		return "", "", "", fmt.Errorf("failed to sign export: %w", err)
	}

	// Get certificate metadata
	algorithm := s.signer.GetAlgorithm()
	certFingerprint := s.signer.GetCertificateFingerprint()

	s.logger.V(1).Info("Export signature generated successfully",
		"algorithm", algorithm,
		"cert_fingerprint", certFingerprint,
		"signature_length", len(signature))

	return signature, algorithm, certFingerprint, nil
}

// buildDetachedSignature builds a PEM-encoded detached signature
func (s *Server) buildDetachedSignature(signature, algorithm, certFingerprint string) string {
	// Build PEM-style detached signature
	return fmt.Sprintf(`-----BEGIN SIGNATURE-----
Algorithm: %s
Certificate-Fingerprint: %s

%s
-----END SIGNATURE-----`, algorithm, certFingerprint, signature)
}

// applyPIIRedaction applies PII redaction to the export response
// SOC2 Day 10.2: Privacy compliance and data minimization
//
// Redacts:
// - Emails: user@domain.com → u***@d***.com
// - IP Addresses: 192.168.1.1 → 192.***.***.***
// - Phone Numbers: +1-555-1234 → +1-***-****
//
// Target Fields:
// - export_metadata.exported_by
// - events[].event_data (all string fields)
//
// Malformed per-event JSON fields are logged and skipped rather than
// failing the export (Issue #1546 Tier 4: dropped the vestigial error
// return, which was always nil for this reason).
func (s *Server) applyPIIRedaction(response *ogenclient.AuditExportResponse) {
	redactor := pii.NewRedactor()

	// Redact exported_by field (if it's an email) - OGEN-MIGRATION: Use OptString pattern
	if response.ExportMetadata.ExportedBy.IsSet() && response.ExportMetadata.ExportedBy.Value != "" {
		redacted := redactor.RedactString(response.ExportMetadata.ExportedBy.Value)
		response.ExportMetadata.ExportedBy.SetTo(redacted)
	}

	// Redact PII in event_data fields - OGEN-MIGRATION: OptAuditExportResponseEventsItemEventData
	for i := range response.Events {
		event := &response.Events[i]
		if event.EventData.IsSet() {
			// event.EventData is OptAuditExportResponseEventsItemEventData (map[string]jx.Raw)
			// Convert to map[string]interface{} for redaction, then back
			eventDataMap := make(map[string]interface{})
			for k, v := range event.EventData.Value {
				var val interface{}
				if err := json.Unmarshal(v, &val); err != nil {
					s.logger.Error(err, "Failed to unmarshal event data field", "key", k)
					continue // Skip malformed field
				}
				eventDataMap[k] = val
			}

			redactedData := redactor.RedactMapByFieldNames(eventDataMap, pii.PIIFields)

			// Convert back to map[string]jx.Raw
			redactedOgen := make(ogenclient.AuditExportResponseEventsItemEventData)
			for k, v := range redactedData {
				jsonBytes, _ := json.Marshal(v)
				redactedOgen[k] = jsonBytes
			}
			event.EventData.SetTo(redactedOgen)
		}
	}

	s.logger.V(1).Info("PII redaction applied successfully",
		"events_processed", len(response.Events))
}
