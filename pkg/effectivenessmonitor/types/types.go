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

// Package types provides shared types for the Effectiveness Monitor.
//
// Business Requirements:
// - BR-EM-001 through BR-EM-008: Core EM assessment types
// - BR-AUDIT-006: Audit event types for SOC 2 compliance
package types

// ComponentType identifies which assessment component produced a result.
type ComponentType string

const (
	// ComponentHealth is the K8s health check component (BR-EM-001).
	ComponentHealth ComponentType = "health"
	// ComponentAlert is the AlertManager resolution check component (BR-EM-002).
	ComponentAlert ComponentType = "alert"
	// ComponentMetrics is the Prometheus metric comparison component (BR-EM-003).
	ComponentMetrics ComponentType = "metrics"
	// ComponentHash is the spec hash comparison component (BR-EM-004).
	ComponentHash ComponentType = "hash"
	// ComponentAlertDecay is the alert decay detection pseudo-component (BR-EM-012).
	ComponentAlertDecay ComponentType = "alert_decay"
)

// ComponentResult represents the outcome of a single assessment component.
type ComponentResult struct {
	// Component identifies which check produced this result.
	Component ComponentType
	// Assessed indicates whether this component was successfully evaluated.
	Assessed bool
	// Score is the component score (0.0-1.0), nil if not assessed.
	Score *float64
	// Details provides human-readable details about the assessment.
	Details string
	// Error captures any error that occurred during assessment.
	Error error
}

// AuditEventType identifies the type of audit event emitted by EM.
// Per DD-AUDIT-CORRELATION-002: Each component emits its own audit event.
type AuditEventType string

const (
	// AuditHealthAssessed is emitted when health check completes.
	AuditHealthAssessed AuditEventType = "effectiveness.health.assessed"
	// AuditHashComputed is emitted when spec hash comparison completes.
	AuditHashComputed AuditEventType = "effectiveness.hash.computed"
	// AuditAlertAssessed is emitted when alert resolution check completes.
	AuditAlertAssessed AuditEventType = "effectiveness.alert.assessed"
	// AuditMetricsAssessed is emitted when metric comparison completes.
	AuditMetricsAssessed AuditEventType = "effectiveness.metrics.assessed"
	// AuditAssessmentScheduled is emitted on first reconciliation with derived timing (BR-EM-009.4).
	AuditAssessmentScheduled AuditEventType = "effectiveness.assessment.scheduled"
	// AuditAssessmentCompleted is emitted when the full assessment finishes.
	AuditAssessmentCompleted AuditEventType = "effectiveness.assessment.completed"
	// AuditAlertDecayDetected is emitted once when the EM first detects alert decay
	// (resource healthy but alert still firing). Subsequent re-checks are silent.
	// Reference: Issue #369, BR-EM-012
	AuditAlertDecayDetected AuditEventType = "effectiveness.alert_decay.detected"
	// AuditPhaseTransitioned is emitted when the EA transitions between CRD
	// lifecycle phases, carrying the phase pair in the verbatim CRD vocabulary.
	// Reference: Issue #2833 (post-CR-cleanup reconstruction; crd_* discipline)
	AuditPhaseTransitioned AuditEventType = "effectiveness.phase.transitioned"
)

// AuditEventTypeForComponent returns the audit event type for a given component name.
func AuditEventTypeForComponent(component string) AuditEventType {
	switch component {
	case string(ComponentHealth):
		return AuditHealthAssessed
	case string(ComponentAlert):
		return AuditAlertAssessed
	case string(ComponentMetrics):
		return AuditMetricsAssessed
	case string(ComponentHash):
		return AuditHashComputed
	case string(ComponentAlertDecay):
		return AuditAlertDecayDetected
	default:
		return AuditAssessmentCompleted
	}
}
