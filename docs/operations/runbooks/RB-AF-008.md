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

2. For IP-tier storms, identify candidate offending IPs from the audit trail
   — AF persists `apifrontend.ratelimit.denied` audit events to Data Storage
   carrying the source IP (pod logs do not carry a `rate_limit_denied`
   line). Retrieve them with the DataStorage audit query API (response
   events are under `.data[]`; the API paginates at 50 by default — follow
   `pagination.has_more` until the window is covered, then count):
   ```bash
   kubectl -n kubernaut-system port-forward svc/data-storage-service 8080:8080 &
   TOKEN=$(kubectl -n kubernaut-system create-token <sa-with-audit-read> --duration=10m)
   # Pin ABSOLUTE window bounds and reuse them for every page — a relative
   # since=1h is recomputed per request, so pages drift mid-storm and counts
   # double-count or miss events. --resolve points the service DNS name at
   # the port-forward for the TLS hostname check — the API listener's cert
   # comes from the deployment-configured server.TLS.certDir (not the
   # signing cert); a hostname-verification failure means the served SANs
   # are wrong — fix the cert, do not disable verification
   SINCE=<RFC3339 window start, e.g. 2027-01-01T19:00:00Z>
   UNTIL=<RFC3339 window end, e.g. 2027-01-01T20:00:00Z>
   fetch() { curl -s --cacert <inter-service-ca> \
     --resolve data-storage-service.kubernaut-system.svc:8080:127.0.0.1 \
     -H "Authorization: Bearer $TOKEN" \
     "https://data-storage-service.kubernaut-system.svc:8080/api/v1/audit/events?event_type=apifrontend.ratelimit.denied&since=$SINCE&until=$UNTIL&offset=$1"; }
   OFF=0
   while :; do
     PAGE=$(fetch $OFF)
     printf '%s\n' "$PAGE"
     OFF=$(jq -r '.pagination.offset + (.data | length)' <<<"$PAGE")
     [ "$(jq -r '.pagination.has_more' <<<"$PAGE")" = true ] || break
   done | jq -s '[.[].data[] | .actor_ip] | group_by(.) | map({ip: .[0], count: length}) | sort_by(-.count) | .[0:10]'
   ```
   (the audit pipeline is async — late arrivals shift offset pages while
   ingestion is ongoing, so treat these counts as approximate during the
   incident; re-run after ingestion settles for authoritative numbers)
   CAVEAT: user-tier denials use the same event type and also carry an
   actor IP, and the payload does not record the tier (the `limit_type`
   field is not populated by the emitters — see the follow-up issue) —
   treat grouped IPs as CANDIDATES and corroborate (request patterns, user
   identity) before blocking. Use `af_rate_limit_rejections_total{tier="ip"}`
   for the tier split.

3. For SSE connection accumulation:
   ```promql
   af_sse_active_connections
   ```

4. Check if connections are being properly closed (the production AF image is
   scratch-based with no `ss` — use the gauge trend above, and for deeper
   inspection an ephemeral debug container sharing the pod's network
   namespace; -it attaches so the output is visible):
   ```bash
   kubectl debug -n kubernaut-system -it <af-pod> --image=nicolaka/netshoot -- netstat -s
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
