# RB-AF-008: ApifrontendRateLimitStorm / SSEConnectionsHigh

## Alert

- `ApifrontendRateLimitStorm` — Rate limit rejections > 10/s for > 3 minutes
- `ApifrontendSSEConnectionsHigh` — Active SSE connections > 100 for > 5 minutes

## Symptoms

- Legitimate users receiving 429 responses
- Connection pool exhaustion for SSE streams
- Possible DoS or misconfigured client

## Diagnosis

1. Identify rate limit tier and source:
   ```promql
   sum by (tier, reason) (rate(af_rate_limit_rejections_total[5m]))
   ```

2. For IP-tier storms, identify the offending IPs from the audit trail — AF
   persists `apifrontend.ratelimit.denied` audit events to Data Storage
   carrying the source IP (pod logs do not carry a `rate_limit_denied`
   line). Query the audit store for `event_type` =
   `apifrontend.ratelimit.denied` over the firing window and group by the
   actor IP; the metric's `tier` label gives the per-tier breakdown the
   payload currently does not (the persisted `limit_type` field is not
   populated by the emitters — tracked in the follow-up issue, use
   `af_rate_limit_rejections_total{tier="ip"}` for the tier split).

3. For SSE connection accumulation:
   ```promql
   af_sse_active_connections
   ```

4. Check if connections are being properly closed:
   ```bash
   kubectl exec <af-pod> -n kubernaut-system -- ss -s
   ```

## Resolution

1. If single-IP DDoS → block at ingress/WAF level
2. If misconfigured client (retry storm) → identify client and fix retry logic
3. If legitimate traffic spike → raise the limits in the ConfigMap AND
   restart AF to apply them (the config watcher is validate-only; it never
   applies changes to the running process, so the old limits stay in force
   until a restart):
   ```yaml
   rateLimit:
     ipRequestsPerSec: 200
     userRequestsPerSec: 100
   ```
   ```bash
   kubectl rollout restart deployment/apifrontend -n kubernaut-system
   ```
4. If SSE leak → restart AF pods (graceful drain handles in-flight)

## Prevention

- Implement exponential backoff guidance in API docs
- Set connection limits at the ingress controller level
- Monitor rate limit metrics as leading indicator of traffic anomalies
