package metrics_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	promparser "github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/promqltest"
	"gopkg.in/yaml.v3"
)

// prometheusRuleFile mirrors the relevant portion of the PrometheusRule CRD spec.
type prometheusRuleFile struct {
	Spec struct {
		Groups []ruleGroup `yaml:"groups"`
	} `yaml:"spec"`
}

type ruleGroup struct {
	Name  string `yaml:"name"`
	Rules []rule `yaml:"rules"`
}

type rule struct {
	Alert       string            `yaml:"alert"`
	Expr        string            `yaml:"expr"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

// loadPrometheusRules loads the test-owned APIFrontend PrometheusRule fixture.
func loadPrometheusRules() prometheusRuleFile {
	_, thisFile, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(thisFile), "..", "..", "..")
	path := filepath.Join(root, "test", "fixtures", "kubernetes", "apifrontend", "base", "05-prometheusrule.yaml")

	data, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred(), "failed to read prometheus-rules.yaml")

	var prf prometheusRuleFile
	Expect(yaml.Unmarshal(data, &prf)).To(Succeed())
	return prf
}

// promrulesRepoRoot returns this repository's root as seen from this test
// file, for resolving runbook_url targets against the working tree.
func promrulesRepoRoot() string {
	_, thisFile, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(thisFile), "..", "..", "..")
}

// runbookURLViolation returns a descriptive error for the first violation of
// the in-repo runbook contract in url, or nil when the link is a
// jordigilh/kubernaut blob URL that resolves to a regular document under
// docs/operations/runbooks/. Containment is checked AFTER path
// normalization and symlink resolution so a lexical or symlink escape of
// the runbooks directory is rejected, not just the literal ".." spelling.
func runbookURLViolation(alert, url, repoRoot string) error {
	const blobPrefix = "https://github.com/jordigilh/kubernaut/blob/main/"
	if !strings.HasPrefix(url, blobPrefix) {
		return fmt.Errorf("alert %s must link its runbook inside this repository, got %s", alert, url)
	}
	relPath := filepath.Clean(strings.TrimPrefix(url, blobPrefix))
	if !strings.HasPrefix(relPath, "docs/operations/runbooks/") {
		return fmt.Errorf("alert %s must link a runbook under docs/operations/runbooks/, got %s", alert, relPath)
	}
	resolvedRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return fmt.Errorf("resolve repository root %s: %w", repoRoot, err)
	}
	info, err := os.Stat(filepath.Join(repoRoot, relPath))
	if err != nil {
		return fmt.Errorf("alert %s links runbook %s which does not exist in this repository: %w", alert, relPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("alert %s runbook path %s must be a regular document, got mode %s", alert, relPath, info.Mode())
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(repoRoot, relPath))
	if err != nil {
		return fmt.Errorf("resolve runbook %s: %w", relPath, err)
	}
	if !strings.HasPrefix(resolved, filepath.Join(resolvedRoot, "docs", "operations", "runbooks")+string(filepath.Separator)) {
		return fmt.Errorf("alert %s runbook path %s resolves outside the runbooks directory, to %s", alert, relPath, resolved)
	}
	return nil
}

var _ = Describe("SLO Conformance — Prometheus Rules", func() {
	var (
		prf       prometheusRuleFile
		pqlParser promparser.Parser
	)

	BeforeEach(func() {
		prf = loadPrometheusRules()
		pqlParser = promparser.NewParser(promparser.Options{})
	})

	It("UT-AF-SLO-001: all PromQL expressions are syntactically valid", func() {
		for _, group := range prf.Spec.Groups {
			for _, r := range group.Rules {
				if r.Expr == "" {
					continue
				}
				expr := strings.TrimSpace(r.Expr)
				_, err := pqlParser.ParseExpr(expr)
				Expect(err).NotTo(HaveOccurred(),
					"invalid PromQL in alert %s (group %s): %s", r.Alert, group.Name, expr)
			}
		}
	})

	It("UT-AF-SLO-002: all alerts have a runbook_url annotation", func() {
		for _, group := range prf.Spec.Groups {
			for _, r := range group.Rules {
				if r.Alert == "" {
					continue
				}
				Expect(r.Annotations).To(HaveKey("runbook_url"),
					"alert %s in group %s is missing runbook_url annotation", r.Alert, group.Name)
				Expect(r.Annotations["runbook_url"]).NotTo(BeEmpty(),
					"alert %s has empty runbook_url", r.Alert)
			}
		}
	})

	// UT-AF-SLO-007: a runbook_url pointing outside this repository (the
	// archived kubernaut-apifrontend repo class) or at a path that does not
	// exist here is a dead link an operator hits mid-incident — the spec
	// fails the suite at that moment, not during the outage.
	It("UT-AF-SLO-007: every alert's runbook_url resolves to a document in this repository", func() {
		repoRoot := promrulesRepoRoot()
		alertsWithRunbooks := 0
		for _, group := range prf.Spec.Groups {
			for _, r := range group.Rules {
				if r.Alert == "" {
					continue
				}
				alertsWithRunbooks++
				Expect(runbookURLViolation(r.Alert, r.Annotations["runbook_url"], repoRoot)).To(Succeed())
			}
		}
		// Floor: the fixture is known to carry 18 alerts; an emptied or
		// truncated groups list must not pass vacuously.
		Expect(alertsWithRunbooks).To(BeNumerically(">=", 18))
	})

	// UT-AF-SLO-007b: the rejected shapes of the runbook-link contract — a
	// directory target, a traversal target, a missing document and a
	// foreign host must violate the predicate, not pass it.
	It("UT-AF-SLO-007b: the runbook-link predicate rejects directory and traversal targets", func() {
		const blobPrefix = "https://github.com/jordigilh/kubernaut/blob/main/"
		repoRoot := promrulesRepoRoot()

		Expect(runbookURLViolation("ValidShape", blobPrefix+"docs/operations/runbooks/RB-AF-001.md", repoRoot)).To(Succeed())

		Expect(runbookURLViolation("DirectoryShape", blobPrefix+"docs/operations/runbooks/", repoRoot)).
			To(MatchError(ContainSubstring("under docs/operations/runbooks")))

		Expect(runbookURLViolation("TraversalShape", blobPrefix+"docs/operations/runbooks/../../../README.md", repoRoot)).
			To(MatchError(ContainSubstring("under docs/operations/runbooks")))

		Expect(runbookURLViolation("MissingShape", blobPrefix+"docs/operations/runbooks/RB-AF-999.md", repoRoot)).
			To(MatchError(ContainSubstring("does not exist")))

		Expect(runbookURLViolation("ForeignShape", "https://example.com/runbook.md", repoRoot)).
			To(MatchError(ContainSubstring("inside this repository")))

		// Symlink-escape shape: a regular file inside the runbooks directory
		// that resolves outside it must be rejected (built in a temp tree so
		// the working tree stays untouched).
		tmpRoot := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(tmpRoot, "docs", "operations", "runbooks"), 0o755)).To(Succeed())
		outside := filepath.Join(tmpRoot, "outside.md")
		Expect(os.WriteFile(outside, []byte("escaped target"), 0o644)).To(Succeed())
		Expect(os.Symlink(outside, filepath.Join(tmpRoot, "docs", "operations", "runbooks", "escape.md"))).To(Succeed())
		Expect(runbookURLViolation("SymlinkEscapeShape", blobPrefix+"docs/operations/runbooks/escape.md", tmpRoot)).
			To(MatchError(ContainSubstring("resolves outside the runbooks directory")))
	})

	It("UT-AF-SLO-003: all alerts have a severity label", func() {
		validSeverities := map[string]bool{"info": true, "warning": true, "critical": true}
		for _, group := range prf.Spec.Groups {
			for _, r := range group.Rules {
				if r.Alert == "" {
					continue
				}
				Expect(r.Labels).To(HaveKey("severity"),
					"alert %s in group %s is missing severity label", r.Alert, group.Name)
				Expect(validSeverities).To(HaveKey(r.Labels["severity"]),
					"alert %s has invalid severity: %s", r.Alert, r.Labels["severity"])
			}
		}
	})

	It("UT-AF-SLO-004: metric names in rules match registered AF metrics", func() {
		// SYNC: update this map when adding/removing metrics in metrics.go.
		// Include _bucket suffixes for histograms referenced by prometheus-rules.yaml.
		knownMetrics := map[string]bool{
			"af_http_request_duration_seconds":              true,
			"af_http_request_duration_seconds_bucket":       true,
			"af_http_requests_total":                        true,
			"af_http_panics_total":                          true,
			"af_tool_call_duration_seconds":                 true,
			"af_tool_call_duration_seconds_bucket":          true,
			"af_tool_calls_total":                           true,
			"af_circuit_breaker_state":                      true,
			"af_downstream_request_duration_seconds":        true,
			"af_downstream_request_duration_seconds_bucket": true,
			"af_rate_limit_rejections_total":                true,
			"af_auth_duration_seconds":                      true,
			"af_auth_duration_seconds_bucket":               true,
			"af_sse_active_connections":                     true,
			"af_audit_enum_fallback_total":                  true,
			"up":                                            true,
		}

		for _, group := range prf.Spec.Groups {
			for _, r := range group.Rules {
				if r.Expr == "" {
					continue
				}
				expr, err := pqlParser.ParseExpr(strings.TrimSpace(r.Expr))
				if err != nil {
					continue
				}
				promparser.Inspect(expr, func(node promparser.Node, _ []promparser.Node) error {
					if vs, ok := node.(*promparser.VectorSelector); ok {
						metricName := vs.Name
						if metricName != "" {
							Expect(knownMetrics).To(HaveKey(metricName),
								"alert %s references unknown metric %s", r.Alert, metricName)
						}
					}
					return nil
				})
			}
		}
	})

	It("UT-AF-SLO-005: DefBuckets align with SLO thresholds", func() {
		defBuckets := []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}
		sloThresholds := []float64{0.05, 0.2, 0.5, 1.0, 2.0}

		for _, threshold := range sloThresholds {
			found := false
			for _, bucket := range defBuckets {
				ratio := bucket / threshold
				if ratio >= 0.75 && ratio <= 1.5 {
					found = true
					break
				}
			}
			Expect(found).To(BeTrue(),
				"SLO threshold %f has no aligned DefBucket within 50%%", threshold)
		}
	})

	// UT-AF-SLO-006: the enum-fallback alert fires for a fallback even when
	// the (site, field) series has no scraped zero baseline — CounterVec
	// children are created lazily, so the first fallback scrapes as absent
	// → 1 → 1, which increase() alone misses. The behavioral cases run on
	// the alert expression loaded from the rules fixture, not a copy.
	//
	// Timeline: detail_enum has a zero baseline and increments at 5m
	// (increase() detects it); degraded_marker exists from t=0 with value 1
	// and no earlier history (the no-baseline shape — at eval 3m its
	// offset-5m lookup predates the series); ambiguity_reason stays 0.
	It("UT-AF-SLO-006: the enum-fallback alert expression detects a new label pair without a zero baseline", func() {
		prf := loadPrometheusRules()
		var alertExpr string
		for _, group := range prf.Spec.Groups {
			for _, r := range group.Rules {
				if r.Alert == "ApifrontendAuditEnumFallback" {
					alertExpr = strings.TrimSpace(r.Expr)
				}
			}
		}
		Expect(alertExpr).NotTo(BeEmpty(), "the ApifrontendAuditEnumFallback alert must exist in the rules fixture")
		// promqltest eval lines are single-line: collapse the fixture's
		// multi-line expression (parsed verbatim from the yaml) to one line.
		singleLineExpr := strings.Join(strings.Fields(alertExpr), " ")

		testInput := fmt.Sprintf(`
load 1m
  af_audit_enum_fallback_total{job="apifrontend",site="detail_enum",field="join_mode"} 0+0x4 1+0x10
  af_audit_enum_fallback_total{job="apifrontend",site="degraded_marker",field="degraded"} 1+0x15
  af_audit_enum_fallback_total{job="apifrontend",site="ambiguity_reason",field="ambiguity_reason"} 0+0x15

eval instant at 3m %s
  af_audit_enum_fallback_total{job="apifrontend",site="degraded_marker",field="degraded"} 1

eval instant at 6m %s
  {job="apifrontend",site="detail_enum",field="join_mode"} 1

eval instant at 11m %s
`, singleLineExpr, singleLineExpr, singleLineExpr)

		engine := promqltest.NewTestEngine(suiteT, false, 0, promqltest.DefaultMaxSamplesPerQuery)
		promqltest.RunTest(suiteT, testInput, engine)
	})

	// UT-AF-2989-013: the alert split. The critical
	// ApifrontendAuditEnumFallback alert never fires for the remaining
	// known pre-existing detail_int producer series (total_duration_ms,
	// the statemachine degraded path) while still firing for every other
	// series — including triage_duration_ms, whose producer now measures
	// the task span so a firing is a genuine regression; the
	// warning-severity ApifrontendAuditEnumFallbackKnownSeries alert fires
	// for exactly the known series. Both expressions are loaded from the
	// rules fixture, never copied.
	It("UT-AF-2989-013: the known detail_int series pages warning, everything else pages critical", func() {
		prf := loadPrometheusRules()
		var criticalExpr, warningExpr string
		for _, group := range prf.Spec.Groups {
			for _, r := range group.Rules {
				switch r.Alert {
				case "ApifrontendAuditEnumFallback":
					criticalExpr = strings.TrimSpace(r.Expr)
				case "ApifrontendAuditEnumFallbackKnownSeries":
					warningExpr = strings.TrimSpace(r.Expr)
				}
			}
		}
		Expect(criticalExpr).NotTo(BeEmpty(), "the critical alert must exist in the rules fixture")
		Expect(warningExpr).NotTo(BeEmpty(), "the warning-severity known-series alert must exist in the rules fixture")
		critical := strings.Join(strings.Fields(criticalExpr), " ")
		warning := strings.Join(strings.Fields(warningExpr), " ")

		// No zero baseline anywhere: every series is the no-baseline shape
		// the unless arm must catch.
		testInput := fmt.Sprintf(`
load 1m
  af_audit_enum_fallback_total{job="apifrontend",site="detail_int",field="failure_count"} 1+0x15
  af_audit_enum_fallback_total{job="apifrontend",site="detail_int",field="triage_duration_ms"} 1+0x15
  af_audit_enum_fallback_total{job="apifrontend",site="detail_int",field="total_duration_ms"} 1+0x15
  af_audit_enum_fallback_total{job="apifrontend",site="detail_enum",field="join_mode"} 1+0x15

eval instant at 3m %s
  af_audit_enum_fallback_total{job="apifrontend",site="detail_int",field="failure_count"} 1
  af_audit_enum_fallback_total{job="apifrontend",site="detail_int",field="triage_duration_ms"} 1
  af_audit_enum_fallback_total{job="apifrontend",site="detail_enum",field="join_mode"} 1

eval instant at 3m %s
  af_audit_enum_fallback_total{job="apifrontend",site="detail_int",field="total_duration_ms"} 1
`, critical, warning)

		engine := promqltest.NewTestEngine(suiteT, false, 0, promqltest.DefaultMaxSamplesPerQuery)
		promqltest.RunTest(suiteT, testInput, engine)
	})
})
