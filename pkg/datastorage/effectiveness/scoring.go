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

// Package effectiveness holds the DD-017 v2.1 effectiveness scoring
// kernel shared by the two DS consumers of the formula (#2842): the
// per-correlation route (pkg/datastorage/server/effectiveness_handler.go,
// GET /api/v1/effectiveness/{correlation_id}) and the execution-history
// projection mapper (pkg/datastorage/reconstruction), which derives
// cluster-qualified per-row scores from the same audit events. One
// implementation, two read shapes — a compliance hazard otherwise.
package effectiveness

import eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"

// Component base weights per DD-017 v2.1.
const (
	WeightHealth  = 0.40
	WeightAlert   = 0.35
	WeightMetrics = 0.25
)

// ComponentObservation is one component's recorded assessment evidence:
// whether the component was assessed at all and its recorded score (nil
// when none was recorded). An assessed component without a score
// contributes no weight (DD-017 v2.1: score = sum(score_i * weight_i) /
// sum(weight_i) over assessed components with a non-nil score).
type ComponentObservation struct {
	Assessed bool
	Score    *float64
}

// WeightedScore computes the DD-017 v2.1 weighted effectiveness score:
// sum(score_i * weight_i) / sum(weight_i) where weight_i is the base
// weight of each assessed component with a non-nil score. Missing
// components have their weight redistributed proportionally. Returns nil
// when no component contributes.
func WeightedScore(health, alert, metrics ComponentObservation) *float64 {
	var totalWeight, weightedSum float64
	observations := []struct {
		obs    ComponentObservation
		weight float64
	}{
		{health, WeightHealth},
		{alert, WeightAlert},
		{metrics, WeightMetrics},
	}
	for _, entry := range observations {
		if entry.obs.Assessed && entry.obs.Score != nil {
			totalWeight += entry.weight
			weightedSum += *entry.obs.Score * entry.weight
		}
	}
	if totalWeight == 0 {
		return nil
	}
	score := weightedSum / totalWeight
	return &score
}

// IsSpecDrift reports whether a recorded assessment status is the
// terminal SpecDrift completion (DD-EM-002 v1.1).
func IsSpecDrift(status string) bool {
	return status == eav1.AssessmentReasonSpecDrift
}

// DeriveStatus derives the assessment status: the RECORDED completion
// reason verbatim when one exists (SpecDrift terminal and never
// overwritten by a later reason — DD-EM-002 v1.1), in_progress when some
// component was assessed but no completion was recorded, no_data
// otherwise.
func DeriveStatus(recordedReason string, anyAssessed bool) string {
	if recordedReason != "" {
		return recordedReason
	}
	if anyAssessed {
		return "in_progress"
	}
	return "no_data"
}

// FinalizeScore applies the DD-EM-002 v1.1 spec-drift short-circuit:
// spec drift means remediation was unsuccessful and component scores are
// unreliable (the target resource spec was modified, likely by another
// remediation), so the score is a RECORDED 0.0 — never null (a recorded
// zero is attribution-invalid drift data, never missing data). Every
// other status keeps the weighted score as computed (nil when no
// component contributed).
func FinalizeScore(score *float64, status string) *float64 {
	if IsSpecDrift(status) {
		recorded := 0.0
		return &recorded
	}
	return score
}

// Score derives the score and status from the recorded evidence in one
// call (the composition both consumers use): the weighted score over the
// component observations, the status derived from the recorded reason
// and the assessed flag, and the spec-drift short-circuit applied.
func Score(recordedReason string, health, alert, metrics ComponentObservation) (*float64, string) {
	status := DeriveStatus(recordedReason, health.Assessed || alert.Assessed || metrics.Assessed)
	score := WeightedScore(health, alert, metrics)
	return FinalizeScore(score, status), status
}
