# Test Plan — Issue #2773: Ship AIAnalysis SLO Alert Rules

**Issue**: [#2773](https://github.com/jordigilh/kubernaut/issues/2773)
**BRs**: BR-AI-014 (graceful degradation — the behavior alerted on), BR-AI-030 (Rego policy evaluation metrics)
**Control objectives**: SOC2 CC7.2 (monitoring of system components for anomalies — a degraded policy engine silently dropping remediation throughput is exactly the anomaly class CC7.2 requires detection for). FedRAMP SI-4 / AU-6 are related-but-secondary (these metrics are operational telemetry, not audit events; the audit path is `pkg/aianalysis/audit/`).

---

## 1. Scope

Ship the five documented AIAnalysis alert rules (`docs/services/crd-controllers/02-aianalysis/metrics-slos.md`, "Alert Rules YAML") as `config/monitoring/aianalysis-alerts.yaml` (ConfigMap `aianalysis-prometheus-rules`, the established user-owned observability lane alongside `audit-prometheus-rules.yaml` and `gateway-alerts.yaml`), plus an anti-drift sync test that keeps the shipped rules byte-equivalent to the documented SLOs (doc = source of truth).

**In scope**: ConfigMap with all five rules; doc corrections where the documented LowConfidence expression is invalid PromQL over a histogram (`avg()` of a histogram's base series); Ginkgo spec; deploy-manifest ownership list extension.
**Out of scope**: metric emission code (already exists), PrometheusRule CRD fixtures for other services, the console policy-context screen (#2772).

## 2. Design decisions

| Decision | Rationale |
|----------|-----------|
| Ship all five documented rules, not only `AIAnalysisRegoDegradedRateHigh` | The issue asks for "at minimum" the degraded-rate rule; the sync test asserts set equality between doc and shipped config, so shipping a subset would force either a failing test or doc amputation |
| Correct `avg(aianalysis_confidence_score_distribution)` to `sum(rate(_sum[10m])) / sum(rate(_count[10m]))` in doc + config | Ground truth: the metric is a `prometheus.HistogramVec`; `avg()` over its base series averages bucket counts, not confidence. The dashboard panel (`metrics-slos.md` panel 4) already uses the `_sum/_count` form. Fixed in all four doc locations (SLI table, SLO YAML, alert rule, query example) with a changelog entry (v3.1) |
| ConfigMap (not PrometheusRule CRD) | Repo has no Helm charts; `config/monitoring/*.yaml` ConfigMaps are the established shipping lane, guarded by `deploy_manifest_audit_test.go` |
| No `runbook_url` annotations | The documented rules carry none; annotations stay byte-synced with the doc (source of truth). Accepted risk, recorded here |
| Accepted risk: zero-seed histogram observations | `NewMetrics()` seeds each confidence series with one `Observe(0)` at process start; on a fresh idle deployment the `AIAnalysisLowConfidence` `_sum/_count` ratio can read ~0 for roughly the first 10 minutes. The alert's `for: 10m` window largely overlaps the seed aging out of the `[10m]` range window, and each seed dilutes the steady-state average by one 0 observation per series (negligible at volume). Not adding an existence guard to keep expressions byte-synced with the documented SLOs; recorded in the doc's denominators note |
| Accepted scope note: TransientError alert counts retry churn | `aianalysis_failures_total{reason="TransientError"}` is also recorded on every non-terminal transient retry (`pkg/aianalysis/handlers/investigating.go`), not only terminal failures — the doc's recording-call-sites table now states this; the extra sensitivity is desirable for the alert's purpose (KA session health) |
| Heading-anchored fence extraction in the sync test | `metrics-slos.md` contains five fenced blocks (two of them `yaml`); extraction anchors on the `## Alert Rules YAML` heading and asserts the fence language is `yaml` and parses with ≥1 group / ≥1 rule |

## 3. Wiring Manifest

| Component | Production entry point | Wiring code location | IT test ID |
|-----------|------------------------|---------------------|-----------|
| `config/monitoring/aianalysis-alerts.yaml` | User-owned observability input (Prometheus rule loading, same lane as audit/gateway rules) | `config/monitoring/` + required-fixtures entry in `test/infrastructure/deploy_manifest_audit_test.go` | UT-INFRA-DEPLOY-2551-001 (extended) |

No Go production code changes — metrics are already emitted by `pkg/aianalysis/handlers/analyzing.go`; this change ships the alerting configuration that consumes them.

## 4. Test Scenarios

| ID | Tier | Business outcome under test | Control | Phase |
|----|------|----------------------------|---------|-------|
| UT-INFRA-2773-001 | Unit | Shipped manifest exists as a ConfigMap named `aianalysis-prometheus-rules` in `kubernaut-system` with `app: aianalysis, component: monitoring` labels; embedded rule YAML parses with ≥1 group / ≥5 rules | CC7.2 | A |
| UT-INFRA-2773-002 | Unit | Anti-drift: every rule in the documented "Alert Rules YAML" block (source of truth) is present in the shipped ConfigMap with identical expr (whitespace-normalized), `for`, severity/slo labels, and summary/description annotations — and vice versa (no undocumented extras) | CC7.2, CC8.1 (change control over shipped config) | A |
| UT-INFRA-2773-003 | Unit | Fixture ground-truth fidelity: every `aianalysis_*` series referenced by shipped expressions is a `_bucket`/`_sum`/`_count` variant of a metric-name constant imported from `pkg/aianalysis/metrics`; the LowConfidence rule uses the `_sum/_count` ratio and does not `avg()` the histogram base series | CC7.2 | A |

Coverage statement: 3 of 3 defined in-scope business scenarios proven (100%); no additional scenarios exist for a config-shipping change — tests are not added for line coverage.

## 5. Pass/fail criteria

**PASS**: all three UTs pass; `go build ./...` and lint clean; existing `deploy_manifest_audit_test.go` suite passes with the new fixture entry; `make lint-test-patterns` clean.
**FAIL**: any UT fails; sync test finds drift between doc and shipped config; any expression references a metric family absent from `pkg/aianalysis/metrics`.
