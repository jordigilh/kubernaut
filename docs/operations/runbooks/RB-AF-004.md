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

3. Check if JWKS fetches are failing (the auth-duration histogram is exposed
   as `_bucket`/`_sum`/`_count` series; the failure label distinguishes
   failed validations from slow ones):
   ```promql
   rate(af_auth_duration_seconds_count{result="failure"}[5m])
   ```

4. Check audit trail for patterns (single IP, single user, or distributed) —
   AF persists `apifrontend.auth.failure` audit events to Data Storage with
   `failure_reason` and actor/IP attribution; query the audit store rather
   than pod logs:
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
