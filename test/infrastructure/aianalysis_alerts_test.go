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

package infrastructure

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	aianalysis "github.com/jordigilh/kubernaut/pkg/aianalysis"
	aimetrics "github.com/jordigilh/kubernaut/pkg/aianalysis/metrics"
)

// Issue #2773: ship the documented AIAnalysis SLO alert rules in the
// monitoring configuration. The documented rules in
// docs/services/crd-controllers/02-aianalysis/metrics-slos.md are the source
// of truth; config/monitoring/aianalysis-alerts.yaml ships them as a
// ConfigMap (aianalysis-prometheus-rules) in the user-owned observability
// lane (same pattern as audit-prometheus-rules.yaml / gateway-alerts.yaml).
//
// Control objectives: SOC2 CC7.2 (anomaly monitoring — a degraded Rego policy
// engine silently forces every remediation into manual approval, BR-AI-014,
// and must be alerted on), CC8.1 (change control over shipped config).
// BRs: BR-AI-014 (graceful degradation), BR-AI-030 (Rego evaluation metrics).

const (
	aianalysisAlertsManifestPath = "config/monitoring/aianalysis-alerts.yaml"
	aianalysisSLODocPath         = "docs/services/crd-controllers/02-aianalysis/metrics-slos.md"
	aianalysisAlertsDataKey      = "aianalysis-alerts.yaml"
	alertRulesYAMLHeading        = "Alert Rules YAML"
	alertRulesHeadingRegex       = `^#{2,3} ` + alertRulesYAMLHeading + `$`
	minShippedAIAnalysisRules    = 5

	configMapKind                = "ConfigMap"
	aianalysisRulesConfigMapName = "aianalysis-prometheus-rules"
	kubernautSystemNamespace     = "kubernaut-system"
	yamlFence                    = "```yaml"
)

// alertRule is the subset of the Prometheus rule schema the sync contract
// cares about. Expressions are compared whitespace-normalized because the doc
// renders them as YAML block scalars (expr: |) whose leading indentation and
// trailing newlines are presentation, not semantics.
type alertRule struct {
	Alert       string            `yaml:"alert"`
	Expr        string            `yaml:"expr"`
	For         string            `yaml:"for"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

type ruleGroup struct {
	Name     string      `yaml:"name"`
	Interval string      `yaml:"interval"`
	Rules    []alertRule `yaml:"rules"`
}

type ruleGroups struct {
	Groups []ruleGroup `yaml:"groups"`
}

type monitoringConfigMap struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name      string            `yaml:"name"`
		Namespace string            `yaml:"namespace"`
		Labels    map[string]string `yaml:"labels"`
	} `yaml:"metadata"`
	Data map[string]string `yaml:"data"`
}

func normalizeExpr(expr string) string {
	return strings.Join(strings.Fields(expr), " ")
}

// extractAlertRulesBlock returns the fenced YAML block that follows the
// "Alert Rules YAML" heading in metrics-slos.md. The doc contains five fenced
// blocks (two of them yaml), so extraction must anchor on the heading, not on
// fence order. The heading must match at level 2 or 3 exactly so a future
// "### Sub Alert Rules YAML" cannot redirect the extraction.
func extractAlertRulesBlock(doc string) string {
	lines := strings.Split(doc, "\n")
	headingPattern := regexp.MustCompile(alertRulesHeadingRegex)
	inSection := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inSection {
			if headingPattern.MatchString(trimmed) {
				inSection = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") {
			Expect(trimmed).To(Equal(yamlFence), "block after Alert Rules YAML heading must be a yaml fence")
			var block []string
			for j := i + 1; j < len(lines); j++ {
				if strings.HasPrefix(strings.TrimSpace(lines[j]), "```") {
					return strings.Join(block, "\n")
				}
				block = append(block, lines[j])
			}
			Fail("Alert Rules YAML fence is never closed")
		}
	}
	Fail("no fenced block found after Alert Rules YAML heading")
	return ""
}

func parseRuleGroups(raw string) ruleGroups {
	var groups ruleGroups
	err := yaml.Unmarshal([]byte(raw), &groups)
	Expect(err).NotTo(HaveOccurred(), "rule YAML must parse")
	Expect(groups.Groups).NotTo(BeEmpty(), "rule YAML must contain at least one group")
	total := 0
	for _, group := range groups.Groups {
		total += len(group.Rules)
	}
	Expect(total).To(BeNumerically(">=", 1), "rule YAML must contain at least one rule")
	return groups
}

func loadShippedAIAnalysisRules() (ruleGroups, monitoringConfigMap) {
	root := getProjectRoot()
	data, err := os.ReadFile(filepath.Join(root, aianalysisAlertsManifestPath)) //nolint:gosec // G304: fixed repository path
	Expect(err).NotTo(HaveOccurred(), "%s must exist (issue #2773)", aianalysisAlertsManifestPath)

	var cm monitoringConfigMap
	err = yaml.Unmarshal(data, &cm)
	Expect(err).NotTo(HaveOccurred(), "%s must parse as a ConfigMap", aianalysisAlertsManifestPath)

	rulesRaw, ok := cm.Data[aianalysisAlertsDataKey]
	Expect(ok).To(BeTrue(), "ConfigMap must carry the %s data key", aianalysisAlertsDataKey)
	return parseRuleGroups(rulesRaw), cm
}

func loadDocumentedAIAnalysisRules() ruleGroups {
	root := getProjectRoot()
	data, err := os.ReadFile(filepath.Join(root, aianalysisSLODocPath)) //nolint:gosec // G304: fixed repository path
	Expect(err).NotTo(HaveOccurred(), "%s must exist", aianalysisSLODocPath)
	return parseRuleGroups(extractAlertRulesBlock(string(data)))
}

func rulesByName(groups ruleGroups) map[string]alertRule {
	byName := make(map[string]alertRule)
	for _, group := range groups.Groups {
		for _, rule := range group.Rules {
			byName[rule.Alert] = rule
		}
	}
	return byName
}

func totalRules(groups ruleGroups) int {
	total := 0
	for _, group := range groups.Groups {
		total += len(group.Rules)
	}
	return total
}

// groupIdentity renders each rule group's name and evaluation interval — both
// Prometheus semantics (group identity and evaluation cadence) that must stay
// in sync between the doc and the shipped ConfigMap.
func groupIdentity(groups ruleGroups) []string {
	ids := make([]string, 0, len(groups.Groups))
	for _, group := range groups.Groups {
		ids = append(ids, group.Name+"/"+group.Interval)
	}
	return ids
}

var _ = Describe("aianalysis SLO alert rules shipping [BR-AI-014, BR-AI-030, #2773]", func() {
	It("UT-INFRA-2773-001: ships the documented alert rules as a monitoring ConfigMap", func() {
		groups, cm := loadShippedAIAnalysisRules()

		Expect(cm.Kind).To(Equal(configMapKind))
		Expect(cm.Metadata.Name).To(Equal(aianalysisRulesConfigMapName))
		Expect(cm.Metadata.Namespace).To(Equal(kubernautSystemNamespace))
		Expect(cm.Metadata.Labels).To(SatisfyAll(
			HaveKeyWithValue("app", "aianalysis"),
			HaveKeyWithValue("component", "monitoring"),
		))

		Expect(totalRules(groups)).To(BeNumerically(">=", minShippedAIAnalysisRules),
			"all documented AIAnalysis SLO alert rules must ship, at minimum the five in the documented block")
	})

	It("UT-INFRA-2773-002: shipped rules stay in sync with the documented SLOs (doc is source of truth)", func() {
		shipped, _ := loadShippedAIAnalysisRules()
		documented := loadDocumentedAIAnalysisRules()

		shippedByName := rulesByName(shipped)
		documentedByName := rulesByName(documented)
		Expect(shippedByName).To(HaveLen(len(documentedByName)),
			"shipped rule set must match the documented rule set exactly (no undocumented extras, no missing rules)")
		Expect(totalRules(shipped)).To(Equal(totalRules(documented)),
			"shipped rule count must equal the documented rule count (a duplicated alert name in one group breaks Prometheus rule loading and must not pass)")
		Expect(groupIdentity(shipped)).To(Equal(groupIdentity(documented)),
			"shipped groups must match the documented group names and evaluation intervals (group identity and cadence are Prometheus semantics)")

		for name, doc := range documentedByName {
			shippedRule, ok := shippedByName[name]
			Expect(ok).To(BeTrue(), "documented rule %s must ship in %s", name, aianalysisAlertsManifestPath)

			Expect(normalizeExpr(shippedRule.Expr)).To(Equal(normalizeExpr(doc.Expr)),
				"%s: expr must match the documented SLO expression", name)
			Expect(shippedRule.For).To(Equal(doc.For), "%s: for must match the documented SLO", name)
			Expect(shippedRule.Labels).To(Equal(doc.Labels), "%s: labels (severity, slo) must match the documented SLO", name)
			Expect(shippedRule.Annotations).To(Equal(doc.Annotations), "%s: annotations must match the documented SLO", name)
		}
	})

	It("UT-INFRA-2773-003: shipped expressions reference only metrics that exist in pkg/aianalysis/metrics", func() {
		shipped, _ := loadShippedAIAnalysisRules()

		allowedSeries := make(map[string]bool)
		for _, base := range []string{
			aimetrics.MetricNameRegoEvaluationsTotal,
			aimetrics.MetricNameApprovalDecisionsTotal,
			aimetrics.MetricNameConfidenceScoreDistribution,
			aimetrics.MetricNameFailuresTotal,
		} {
			allowedSeries[base] = true
		}
		// Only the confidence metric is a histogram; _bucket/_sum/_count
		// variants exist for it alone. The three counters expose only their
		// base series — a *_sum reference to a counter matches no series.
		allowedSeries[aimetrics.MetricNameConfidenceScoreDistribution+"_bucket"] = true
		allowedSeries[aimetrics.MetricNameConfidenceScoreDistribution+"_sum"] = true
		allowedSeries[aimetrics.MetricNameConfidenceScoreDistribution+"_count"] = true

		seriesPattern := regexp.MustCompile(`[a-zA-Z_][a-zA-Z0-9_]*`)
		labelMatcherPattern := regexp.MustCompile(`(outcome|decision|degraded|reason)="([^"]+)"`)
		lowConfidenceSeen := false
		for _, group := range shipped.Groups {
			for _, rule := range group.Rules {
				for _, token := range seriesPattern.FindAllString(rule.Expr, -1) {
					if strings.HasPrefix(token, "aianalysis_") {
						Expect(allowedSeries[token]).To(BeTrue(),
							"%s: expr references %q which is not exported by pkg/aianalysis/metrics", rule.Alert, token)
					}
				}
				// Label-value ground truth (fixture fidelity): every label
				// matcher in a shipped expression must match a value the
				// emission code actually writes. Note pkg/aianalysis/metrics
				// also defines LabelDecisionRequireApproval = "require_approval"
				// (singular) which does NOT match what analyzing.go emits —
				// the emitted decision label values are the aianalysis
				// outcome constants, so those are the ground truth here.
				for _, match := range labelMatcherPattern.FindAllStringSubmatch(rule.Expr, -1) {
					label, value := match[1], match[2]
					switch label {
					case "outcome":
						Expect(value).To(SatisfyAny(
							Equal(string(aianalysis.OutcomeRequiresApproval)),
							Equal(string(aianalysis.OutcomeAutoApproved)),
							Equal("error"), // literal emitted by analyzing.go on unexpected Rego failure
						), "%s: outcome matcher %q must match a value emitted into aianalysis_rego_evaluations_total", rule.Alert, value)
					case "decision":
						Expect(value).To(SatisfyAny(
							Equal(string(aianalysis.OutcomeRequiresApproval)),
							Equal(string(aianalysis.OutcomeAutoApproved)),
						), "%s: decision matcher %q must match a value emitted by handlers/analyzing.go", rule.Alert, value)
					case "degraded":
						Expect(value).To(SatisfyAny(
							Equal(aimetrics.LabelDegradedTrue),
							Equal(aimetrics.LabelDegradedFalse),
						), "%s: degraded matcher %q must match a value emitted by RecordRegoEvaluation", rule.Alert, value)
					case "reason":
						// investigating.go:656 passes SubReasonTransientError in
						// the reason position; it is string-identical to
						// ReasonTransientError today — assert against both so a
						// future divergence between the aliases fails here
						// instead of silently matching no series.
						Expect(value).To(SatisfyAny(
							Equal(string(aianalysisv1.ReasonTransientError)),
							Equal(string(aianalysisv1.SubReasonTransientError)),
							Equal(string(aianalysisv1.ReasonAPIError)),
						), "%s: reason matcher %q must match a value emitted by the failure recorder", rule.Alert, value)
					}
				}
				switch rule.Alert {
				case "AIAnalysisRegoDegradedRateHigh":
					Expect(rule.Expr).To(ContainSubstring(`degraded="`+aimetrics.LabelDegradedTrue+`"`),
						"degraded-rate alert must select the degraded=%q series actually emitted", aimetrics.LabelDegradedTrue)
				case "AIAnalysisHighManualApprovalRate":
					Expect(rule.Expr).To(ContainSubstring(`decision="`+string(aianalysis.OutcomeRequiresApproval)+`"`),
						"manual-approval alert must select the decision=%q series actually emitted", aianalysis.OutcomeRequiresApproval)
				case "AIAnalysisTransientFailuresElevated":
					Expect(rule.Expr).To(ContainSubstring(`reason="`+string(aianalysisv1.ReasonTransientError)+`"`),
						"transient-failures alert must select the reason=%q series actually emitted", aianalysisv1.ReasonTransientError)
				}
				if rule.Alert == "AIAnalysisLowConfidence" {
					lowConfidenceSeen = true
					Expect(rule.Expr).To(And(
						ContainSubstring("_sum"),
						ContainSubstring("_count"),
					), "AIAnalysisLowConfidence must average the histogram via _sum/_count, not avg() over the base series")
					Expect(rule.Expr).NotTo(MatchRegexp(`avg\(\s*`+aimetrics.MetricNameConfidenceScoreDistribution+`\s*\)`),
						"avg() over a histogram base series averages bucket counts, not confidence")
				}
			}
		}
		Expect(lowConfidenceSeen).To(BeTrue(), "AIAnalysisLowConfidence must ship")
	})
})
