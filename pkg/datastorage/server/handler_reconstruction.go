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
	"fmt"
	"time"

	"sigs.k8s.io/yaml"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/reconstruction"
)

// ========================================
// TDD GREEN PHASE: Ogen Handler for Reconstruction
// 📋 Business Requirement: BR-AUDIT-006
// 📋 Implements: ogen Handler interface for ReconstructRemediationRequest
// ========================================

// ReconstructRemediationRequest implements the ogen Handler interface for RR reconstruction.
// This method is called by the ogen-generated server when the reconstruction endpoint is hit.
//
// BR-AUDIT-006: Reconstruct RemediationRequest CRD from audit trail
// SOC2 Compliance: Enable complete reconstruction of RR state from immutable audit events
//
// Workflow:
//  1. Query audit events for correlation_id
//  2. Parse events to extract structured data
//  3. Merge data into RR fields
//  4. Build complete RR CRD
//  5. Validate and return
func (h *Handler) ReconstructRemediationRequest(
	ctx context.Context,
	params ogenclient.ReconstructRemediationRequestParams,
) (ogenclient.ReconstructRemediationRequestRes, error) {
	correlationID := params.CorrelationID

	h.logger.V(2).Info("Handling RemediationRequest reconstruction via ogen handler",
		"correlation_id", correlationID)

	// Steps 1-2: Query audit events and parse them into structured data
	parsedData, errRes := h.fetchAndParseAuditEvents(ctx, correlationID)
	if errRes != nil {
		return errRes, nil
	}

	// Steps 3-5: Merge, build, and validate the reconstructed RemediationRequest
	rr, rrFields, validationResult, errRes := h.buildAndValidateReconstructedRR(correlationID, parsedData)
	if errRes != nil {
		return errRes, nil
	}

	// Step 6: Convert RR to YAML
	yamlBytes, err := yaml.Marshal(rr)
	if err != nil {
		h.logger.Error(err, "Failed to marshal RR to YAML",
			"correlation_id", correlationID)
		return &ogenclient.ReconstructRemediationRequestInternalServerError{
			Type:   "https://kubernaut.ai/problems/reconstruction/yaml-marshal-failed",
			Title:  "YAML Marshaling Failed",
			Status: 500,
			Detail: ogenclient.NewOptString("An internal error occurred. Check server logs for details."),
		}, nil // Return 500 as success (ogen pattern)
	}

	// Step 7: Build ogen response
	reconstructedAt := time.Now().UTC()
	response := &ogenclient.ReconstructionResponse{
		RemediationRequestYaml: string(yamlBytes),
		Validation: ogenclient.ValidationResult{
			IsValid:      validationResult.IsValid,
			Completeness: validationResult.Completeness,
			Errors:       validationResult.Errors,
			Warnings:     validationResult.Warnings,
		},
		ReconstructedAt: ogenclient.NewOptDateTime(reconstructedAt),
		CorrelationID:   ogenclient.NewOptString(correlationID),
	}
	if rrFields.Spec.ClusterID != "" {
		response.ClusterID = ogenclient.NewOptString(rrFields.Spec.ClusterID)
	}
	// #2923 (BR-AUDIT-005 / SOC2 CC7.2 / FedRAMP AU-3): carry the
	// late-result observations through to the reconstruction response — the
	// event mutates no RR fields, so this forensic context is the
	// reconstruction surface for it (CodeRabbit PR #2929 review).
	if observations := lateResultObservationsFromParsed(parsedData); len(observations) > 0 {
		response.SetLateResultObservations(observations)
	}

	h.logger.V(2).Info("RemediationRequest reconstruction successful (ogen handler)",
		"correlation_id", correlationID,
		"completeness", validationResult.Completeness,
		"warnings", len(validationResult.Warnings),
		"errors", len(validationResult.Errors))

	return response, nil
}

// fetchAndParseAuditEvents implements steps 1-2 of ReconstructRemediationRequest:
// query the audit trail for correlationID and parse each event into
// structured reconstruction data. Partial parse failures are tolerated
// (partial reconstruction is acceptable); a nil errRes means at least one
// event parsed successfully. Extracted from ReconstructRemediationRequest
// (Wave 6 6f GREEN: funlen remediation) — pure code motion, no behavior
// change.
func (h *Handler) fetchAndParseAuditEvents(ctx context.Context, correlationID string) ([]reconstruction.ParsedAuditData, ogenclient.ReconstructRemediationRequestRes) {
	// Step 1: Query audit events from database
	events, err := reconstruction.QueryAuditEventsForReconstruction(ctx, h.sqlDB, h.logger, correlationID)
	if err != nil {
		h.logger.Error(err, "Failed to query audit events for reconstruction",
			"correlation_id", correlationID)
		return nil, &ogenclient.ReconstructRemediationRequestInternalServerError{
			Type:   "https://kubernaut.ai/problems/reconstruction/query-failed",
			Title:  "Reconstruction Query Failed", // string (not OptString)
			Status: 500,                           // int32
			Detail: ogenclient.NewOptString("An internal error occurred. Check server logs for details."),
		} // Return error response as success (ogen pattern)
	}

	if len(events) == 0 {
		h.logger.V(1).Info("No audit events found for correlation ID",
			"correlation_id", correlationID)
		return nil, &ogenclient.ReconstructRemediationRequestNotFound{
			Type:   "https://kubernaut.ai/problems/audit/correlation-not-found",
			Title:  "Audit Events Not Found", // string (not OptString)
			Status: 404,                      // int32
			Detail: ogenclient.NewOptString(fmt.Sprintf("No audit events found for correlation_id: %s", correlationID)),
		} // Return 404 as success (ogen pattern)
	}

	// Step 2: Parse audit events to extract structured data
	parsedData := make([]reconstruction.ParsedAuditData, 0, len(events))
	for _, event := range events {
		parsed, err := reconstruction.ParseAuditEvent(event)
		if err != nil {
			h.logger.Error(err, "Failed to parse audit event",
				"correlation_id", correlationID,
				"event_id", event.EventID)
			// Continue with other events - partial reconstruction is acceptable
			continue
		}
		parsedData = append(parsedData, *parsed)
	}

	if len(parsedData) == 0 {
		h.logger.V(1).Info("No parseable audit events found",
			"correlation_id", correlationID)
		return nil, &ogenclient.ReconstructRemediationRequestBadRequest{
			Type:   "https://kubernaut.ai/problems/reconstruction/no-parseable-events",
			Title:  "Reconstruction Failed", // string (not OptString)
			Status: 400,                     // int32
			Detail: ogenclient.NewOptString("No parseable audit events found for reconstruction"),
		} // Return 400 as success (ogen pattern)
	}

	return parsedData, nil
}

// buildAndValidateReconstructedRR implements steps 3-5 of
// ReconstructRemediationRequest: merge parsed audit data into RR fields,
// build the complete RemediationRequest CRD, and validate it (rejecting
// reconstructions under 50% completeness). Extracted from
// ReconstructRemediationRequest (Wave 6 6f GREEN: funlen remediation) — pure
// code motion, no behavior change.
func (h *Handler) buildAndValidateReconstructedRR(
	correlationID string,
	parsedData []reconstruction.ParsedAuditData,
) (*remediationv1.RemediationRequest, *reconstruction.ReconstructedRRFields, *reconstruction.ValidationResult, ogenclient.ReconstructRemediationRequestRes) {
	// Step 3: Map parsed data to RR Spec/Status fields
	rrFields, err := reconstruction.MergeAuditData(parsedData)
	if err != nil {
		h.logger.Error(err, "Failed to merge audit data",
			"correlation_id", correlationID)
		return nil, nil, nil, &ogenclient.ReconstructRemediationRequestBadRequest{
			Type:   "https://kubernaut.ai/problems/reconstruction/missing-gateway-event",
			Title:  "Reconstruction Failed",
			Status: 400,
			Detail: ogenclient.NewOptString("Required audit events are missing or incomplete for reconstruction"),
		} // Return 400 as success (ogen pattern); SEC-M2: generic detail, full error in logs
	}

	// Step 4: Build complete RemediationRequest CRD
	rr, err := reconstruction.BuildRemediationRequest(correlationID, rrFields)
	if err != nil {
		h.logger.Error(err, "Failed to build RemediationRequest",
			"correlation_id", correlationID)
		return nil, nil, nil, &ogenclient.ReconstructRemediationRequestBadRequest{
			Type:   "https://kubernaut.ai/problems/reconstruction/unprocessable",
			Title:  "Build Failed",
			Status: 422,
			Detail: ogenclient.NewOptString("Audit data present but RemediationRequest cannot be assembled"),
		}
	}

	// Step 5: Validate reconstructed RR
	validationResult, err := reconstruction.ValidateReconstructedRR(rr)
	if err != nil {
		h.logger.Error(err, "Failed to validate RemediationRequest",
			"correlation_id", correlationID)
		return nil, nil, nil, &ogenclient.ReconstructRemediationRequestBadRequest{
			Type:   "https://kubernaut.ai/problems/reconstruction/unprocessable",
			Title:  "Validation Failed",
			Status: 422,
			Detail: ogenclient.NewOptString("Reconstructed RemediationRequest does not pass validation rules"),
		}
	}

	// If completeness < 50%, return 400 error
	if validationResult.Completeness < 50 {
		h.logger.V(1).Info("Reconstruction incomplete",
			"correlation_id", correlationID,
			"completeness", validationResult.Completeness)
		return nil, nil, nil, &ogenclient.ReconstructRemediationRequestBadRequest{
			Type:   "https://kubernaut.ai/problems/reconstruction/incomplete-data",
			Title:  "Incomplete Reconstruction",
			Status: 400,
			Detail: ogenclient.NewOptString(fmt.Sprintf("Reconstructed RR is only %d%% complete", validationResult.Completeness)),
		} // Return 400 as success (ogen pattern)
	}

	return rr, rrFields, validationResult, nil
}

// lateResultObservationsFromParsed collects the #2923 late-result
// observations from the parsed audit events into the reconstruction
// response's typed shape. The reconstructed RR state is unchanged; the
// observations are forensic context (CodeRabbit PR #2929 review).
func lateResultObservationsFromParsed(parsedData []reconstruction.ParsedAuditData) []ogenclient.LateResultObservation {
	var observations []ogenclient.LateResultObservation
	for _, pd := range parsedData {
		if pd.EventType != reconstruction.EventTypeAnalysisLateResultObserved {
			continue
		}
		observations = append(observations, ogenclient.LateResultObservation{
			SessionID:               lateResultOptString(pd.LateResultSessionID),
			AgentSessionPhase:       lateResultOptString(pd.LateResultAgentPhase),
			AgentSessionCompletedAt: lateResultOptTime(pd.LateResultAgentCompletedAt),
			AnalysisCompletedAt:     lateResultOptTime(pd.LateResultAnalysisCompletedAt),
			ObservedAt:              lateResultOptTime(pd.LateResultObservedAt),
		})
	}
	return observations
}

// lateResultOptString maps a parsed RFC3339 string field onto the optional
// response field: unset when empty (OCR round: an empty value is omitted,
// never recorded as a set empty string).
func lateResultOptString(s string) ogenclient.OptString {
	if s == "" {
		return ogenclient.OptString{}
	}
	return ogenclient.NewOptString(s)
}

// lateResultOptTime maps a parsed RFC3339 timestamp onto the optional
// response field: unset when empty or unparseable (a malformed timestamp is
// omitted rather than zero-valued).
func lateResultOptTime(s string) ogenclient.OptDateTime {
	if s == "" {
		return ogenclient.OptDateTime{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return ogenclient.OptDateTime{}
	}
	return ogenclient.NewOptDateTime(t)
}
