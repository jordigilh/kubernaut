# RB-AF-004: ApifrontendAuthFailureSpike

## Alert

`ApifrontendAuthFailureSpike` — 401 rate > 10% of total requests for > 2 minutes.

## Symptoms

- Legitimate users unable to authenticate
- Burst of 401 responses in metrics
- Possible IdP outage or credential rotation issues

## Diagnosis

1. Check JWT validator readiness (readiness is served on the health port, 8081
   by default — 8443 is the API port; the endpoint returns plain `ok` on 200
   or a problem+json 503, and the production image has no shell or curl —
   use the API-server proxy):
   ```bash
   kubectl get --raw "/api/v1/namespaces/kubernaut-system/pods/<pod-name>:8081/proxy/readyz"
   ```

2. Check if OIDC issuer is reachable from the cluster network (run from a
   diagnostic container — the production AF image is scratch-based with no
   wget/curl):
   ```bash
   kubectl run af-diag --rm -it --restart=Never -n kubernaut-system \
     --image=curlimages/curl:latest -- curl -sf <issuer-url>/.well-known/openid-configuration
   ```

3. Check if JWKS fetches are failing — the JWKS-specific signal is the JWKS
   fetch circuit breaker (one per issuer URL, labeled `jwks_<hash>`):
   ```promql
   af_circuit_breaker_state{dependency=~"jwks_.*"} == 2
   ```
   An open breaker (`2`) means fetches are failing; `1` (half-open) means
   recovery is being attempted. CAVEAT: a failed fetch can be masked by
   cached keys, so validation may still succeed while the breaker is open.
   The auth-duration histogram's `failure` label is NOT JWKS-specific — it
   counts every failed validation (audience mismatch, expired token, …):
   ```promql
   rate(af_auth_duration_seconds_count{result="failure"}[5m])
   ```
   For the returned error classes, the middleware logs
   `auth failed: token validation` with the reason at DEBUG verbosity.

4. Check audit trail for the failure pattern — AF persists
   `apifrontend.auth.failure` audit events to Data Storage with
   `failure_reason` and the SOURCE IP as attribution (a failed validation
   has no verified user identity: the event's actor is the `apifrontend`
   service, never a username, so look at source-IP concentration, not
   "single user"). The audit query API paginates (default page size 50) —
   follow `pagination.has_more` until the window is covered:
   ```bash
   kubectl -n kubernaut-system port-forward svc/data-storage-service 8080:8080 &
   TOKEN=$(kubectl -n kubernaut-system create-token <sa-with-audit-read> --duration=10m)
   # Pin ABSOLUTE window bounds and reuse them for every page — a relative
   # since=1h is recomputed per request, shifting the pages mid-incident.
   # --resolve points the service DNS name at the port-forward so the TLS
   # hostname check runs against the name the API listener's certificate
   # should carry. NOTE: that certificate is served from the
   # deployment-configured server.TLS.certDir — it is NOT the
   # datastorage-signing-cert secret. If hostname verification fails, the
   # served cert's SANs are missing the service DNS name — fix the cert
   # configuration; do not disable verification
   SINCE=<RFC3339 window start, e.g. 2027-01-01T19:00:00Z>
   UNTIL=<RFC3339 window end, e.g. 2027-01-01T20:00:00Z>
   fetch() { curl -s --cacert <inter-service-ca> \
     --resolve data-storage-service.kubernaut-system.svc:8080:127.0.0.1 \
     -H "Authorization: Bearer $TOKEN" \
     "https://data-storage-service.kubernaut-system.svc:8080/api/v1/audit/events?event_type=apifrontend.auth.failure&since=$SINCE&until=$UNTIL&offset=$1"; }
   OFF=0
   while :; do
     PAGE=$(fetch $OFF)
     printf '%s\n' "$PAGE"
     OFF=$(jq -r '.pagination.offset + (.data | length)' <<<"$PAGE")
     [ "$(jq -r '.pagination.has_more' <<<"$PAGE")" = true ] || break
   done | jq -s '[.[].data[] | {ip: .actor_ip, reason: .event_data.failure_reason}]'
   ```
   (query parameters per the DataStorage audit API: `event_type`, `since`,
   `until`, `event_outcome`, `correlation_id`, `limit`, `offset` — absolute
   RFC3339 bounds recommended). The audit pipeline is ASYNC (buffered
   store): late-arriving events shift offset-based pages while ingestion
   is ongoing, so these pages are a best-effort snapshot — treat the
   results as approximate during the incident and re-run the query after
   ingestion settles for the authoritative counts.
   ```promql
   # metric-side confirmation of the 401 share:
   sum(rate(af_http_requests_total{status="401"}[5m])) / sum(rate(af_http_requests_total[5m]))
   ```

## Resolution

1. If IdP is down → wait for recovery; circuit breaker on JWKS fetches prevents retry storms
2. If token audience mismatch (post-IdP config change) → update `auth.audience` in ConfigMap and restart
3. If brute-force attack → IP rate limiter should handle; escalate to security team if sustained
4. If JWKS rotation → trigger manual JWKS refresh by restarting AF pods

## Prevention

- Configure multiple JWT providers for resilience
- Monitor IdP SLOs independently
- Set up IP-based blocking at the ingress layer for known bad actors

## Escalation (FedRAMP IR-4)

If pattern indicates credential stuffing or brute-force attack:
1. Notify security team immediately
2. Preserve audit logs as evidence
3. Consider temporary IP block at ingress/WAF level
