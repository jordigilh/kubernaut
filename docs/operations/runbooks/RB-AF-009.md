# RB-AF-009: MCP Bridge Troubleshooting

## Overview

The MCP bridge dispatches tool calls from AI agents to backend services (K8s CRDs,
KA REST/MCP, DataStorage). This runbook covers diagnosing failures in the bridge.

## Alerts

| Alert | Meaning |
|-------|---------|
| `ApifrontendToolLatencyHigh` | Tool P99 > 5s — slow downstream |
| `ApifrontendToolErrorRate` | >5% of tool calls failing — service degradation |

## Key Metrics

```promql
# Tool call breakdown by result
sum by (tool, result) (rate(af_tool_calls_total[5m]))

# RBAC denials by tool (denials are recorded with result="denied")
sum by (tool) (rate(af_tool_calls_total{result="denied"}[5m]))

# P99 latency per tool
histogram_quantile(0.99, sum by (le, tool) (rate(af_tool_call_duration_seconds_bucket[5m])))

# Throttle rate
sum(rate(af_tool_calls_total{result="throttled"}[5m]))
```

## Configuration Reference

| Parameter | Default | Description |
|-----------|---------|-------------|
| `ToolTimeout` | 30s | Per-tool context deadline |
| `MaxConcurrentTools` | 10 | Shared tool-call semaphore — created once per process when tools register, shared across ALL sessions; set in code, not operator config |
| `ToolAuthorizer` | required | Kubernetes SubjectAccessReview-based authorizer (nil is rejected at construction) |

## Diagnosis Steps

### 1. RBAC Denials

1. Check `af_tool_calls_total{result="denied"}` by tool — which tool is being denied?
2. Production tool authorization is Kubernetes SubjectAccessReview (SAR): verify the caller's roles and bindings grant the required verb on the tool's target resource
3. Check audit trail (DataStorage) for `apifrontend.auth.access_denied`
   events with tool and actor attribution (the payload's `user_role` field
   is currently not populated by the emitters — see the follow-up issue;
   use the actor ID and tool name). Same query shape as the other audit
   lookups: `GET /api/v1/audit/events?event_type=apifrontend.auth.access_denied&since=1h`
   against the DataStorage audit API (authenticated with a
   service-account bearer token, see RB-AF-004 step 4 for the full
   command shape)
4. A missing authorizer fails AF startup (nil is rejected at construction);
   a DENIED at request time with an API error is different — SAR calls can
   fail against a degraded K8s API or a service account without
   `subjectaccessreviews` authorization, and the bridge surfaces that as a
   denied/failed tool call. Include the K8s API health and the AF service
   account's RBAC in runtime denial diagnosis

### 2. Tool Timeouts

1. Query `af_tool_calls_total{result="timeout"}` — which tools are timing out?
2. Check downstream health:
   - K8s API server: `kubectl get --raw /readyz`
   - KA: check pod readiness in kubernaut-system (`kubectl get pods -n kubernaut-system | grep kubernaut-agent`); `/healthz` is served only on KA's dedicated health server, not its API port
   - DataStorage: check DS liveness probe
3. If isolated to CRD tools, check K8s API server latency and etcd health
4. If isolated to KA tools, check KA circuit breaker state

### 3. Panics

1. Look for `result="panic"` in `af_tool_calls_total`
2. Check audit trail for `EventMCPToolFailed` with `error: "internal error"`
3. Check pod logs for panic stack traces (bridge logs with `"tool handler panicked"`)
4. Likely causes: nil pointer in handler, invalid type assertion, concurrent map write

### 4. Throttling

1. If `af_tool_calls_total{result="throttled"}` is elevated:
   - Check if many concurrent sessions are active
   - The concurrency limit is compiled in (10, shared across all sessions),
     not operator config — mitigate by scaling AF pods, fixing slow handlers,
     or reducing client-side parallelism; raising the limit requires a code
     change. PREREQUISITE for scale-out: confirm the ingress/Service
     provides MCP session affinity (`Mcp-Session-Id`-sticky routing) —
     without it, an existing session's requests can land on a replica that
     does not know it
   - Investigate slow handlers causing semaphore starvation

### 5. Session Issues

- MCP sessions require `Mcp-Session-Id` header after initialization
- Missing header → 400 Bad Request (not a bridge error)
- Expired session → re-initialize required

## Escalation

If the bridge itself is healthy but downstream fails:
- K8s issues → escalate to platform team
- KA issues → check `../kubernaut` service health
- DataStorage issues → check DS deployment and network policies
