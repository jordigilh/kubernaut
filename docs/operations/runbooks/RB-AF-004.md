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
   "single user"):
   ```bash
   kubectl -n kubernaut-system port-forward deploy/datastorage 8443:8443 &
   TOKEN=$(kubectl -n kubernaut-system create-token <sa-with-audit-read> --duration=10m)
   curl -s --cacert <inter-service-ca> -H "Authorization: Bearer $TOKEN" \
     "https://localhost:8443/api/v1/audit/events?event_type=apifrontend.auth.failure&since=1h" \
     | jq '[.events[] | {ip: .actor_ip, reason: .event_data.failure_reason}]' 
   ```
   (query parameters per the DataStorage audit API: `event_type`, `since`,
   `event_outcome`, `correlation_id`)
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
