# RB-AF-007: ApifrontendDependencyLatencyHigh

## Alert

- `ApifrontendDependencyLatencyHigh` — Downstream P95 > 2s for > 5 minutes
- Tool-call latency has its own alert, `ApifrontendToolLatencyHigh`, routed
  to RB-AF-009 — this runbook covers the downstream-dependency signal

## Symptoms

- User-facing operations (triage, remediation) are slow
- SSE streams may timeout waiting for tool results

## Diagnosis

1. Determine if it's a specific dependency:
   ```promql
   histogram_quantile(0.95, sum by (le, dependency) (rate(af_downstream_request_duration_seconds_bucket[5m])))
   ```

2. Identify slow tools riding on that dependency (see RB-AF-009 for the
   tool-latency alert):
   ```promql
   histogram_quantile(0.99, sum by (le, tool) (rate(af_tool_call_duration_seconds_bucket[5m])))
   ```

3. Check if LLM inference is the bottleneck (for proxy-type tools) — the
   bridge logs successful calls as `tool call succeeded` with a `duration_ms`
   field:
   ```bash
   kubectl logs -l app=apifrontend -n kubernaut-system | grep "tool call succeeded"
   ```

4. Check K8s API latency for CRD tools:
   ```promql
   apiserver_request_duration_seconds_bucket{resource="remediationrequests"}
   ```

## Resolution

1. If KA/DS dependency → check that service's performance
2. If K8s API → check etcd performance, API server resource utilization
3. If LLM inference → nothing AF can do; document and inform users
4. If specific tool consistently slow → consider timeout adjustment or caching

## Prevention

- Set per-tool SLO targets in SLO_DEFINITIONS.md
- Configure request timeouts per dependency in config.yaml
- Monitor downstream SLOs proactively
