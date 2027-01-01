# RB-AF-011: Auth Middleware Latency High

## Description

The `ApifrontendAuthLatencyHigh` alert fires when the P99 authentication
middleware latency exceeds 1 second for 5 minutes. This indicates JWT validation
is slower than expected — typically caused by JWKS fetch issues or network
degradation to the identity provider.

## Probable Cause

1. **JWKS endpoint slow or unreachable** — the JWKS circuit breaker may be
   half-open, causing retries on each request.
2. **Certificate validation issues** — TLS handshake to JWKS endpoint is slow
   due to OCSP stapling or CRL downloads.
3. **CPU saturation** — RSA signature verification under high request rate.
4. **Network policy blocking egress** — partial connectivity to the OIDC issuer.

## Triage Steps

1. Check the JWKS circuit breaker state:
   ```
   af_circuit_breaker_state{dependency=~"jwks_.*"}
   ```
   Value `2` (open) means fetches are failing. Value `1` (half-open) means
   recovery is being attempted.

2. Check auth duration distribution (match the alert's aggregation — the
   alert sums buckets by `le` across all instances before the quantile):
   ```
   histogram_quantile(0.99, sum(rate(af_auth_duration_seconds_bucket{job="apifrontend"}[5m])) by (le))
   ```

3. Review pod logs for JWKS fetch errors (these log at DEBUG verbosity —
   at the default `logging.level: INFO` this grep returns nothing; the
   circuit-breaker state in step 1 is the level-independent signal):
   ```
   kubectl logs -l app=apifrontend -c apifrontend -n kubernaut-system | grep "JWKS"
   ```

4. Verify network connectivity to the OIDC issuer from the AF pod's own
   network-policy identity (an ephemeral container in the AF pod shares its
   labels and egress policy; the production image itself is scratch-based
   with no curl):
   ```
   kubectl debug -n kubernaut-system -it <af-pod> --image=curlimages/curl:latest -- curl -sfv <issuer-url>/.well-known/openid-configuration
   ```
   (If the issuer uses a private CA, the ephemeral container cannot mount
   the AF pod's CA — verify the cert separately or port-forward to a
   diagnostic pod with the CA and AF labels mounted.)

## Resolution

- If JWKS endpoint is down: wait for circuit breaker recovery (30s timeout).
  Cached keys serve existing sessions, but only within the cache's one-hour
  staleness limit — beyond that, cached keys are rejected as expired and
  authentication fails even for previously working sessions. If the outage
  will exceed an hour, escalate immediately rather than waiting.
- If network policy blocks egress: verify the `apifrontend` NetworkPolicy
  (the AF egress policy permitting HTTPS to OIDC endpoints) is applied and
  the issuer IP hasn't changed.
- If CPU saturation: scale horizontally via HPA.

## Escalation

- If unresolved after 15 minutes: escalate to the Identity team for OIDC
  issuer investigation.
- If circuit breaker remains open: page the on-call SRE (P2).

<!-- References from the archived source repository were dropped: their
     destinations (ARCHITECTURE.md, cycle-a TEST_PLAN) do not exist in this
     repository. -->

