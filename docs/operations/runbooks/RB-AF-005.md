# RB-AF-005: ApifrontendCircuitBreakerOpen

## Alert

`ApifrontendCircuitBreakerOpen` — Circuit breaker for a dependency is open for > 2 minutes.

## Symptoms

- Requests to the affected dependency fail-fast with 503
- Dependent features (tool calls, session creation, audit flush) are degraded
- `af_circuit_breaker_state{dependency="<name>"} == 2`

## Diagnosis

1. Identify which dependency is affected:
   ```promql
   af_circuit_breaker_state{job="apifrontend"} == 2
   ```

2. Check dependency health at the CONFIGURED endpoints (AF speaks TLS to both;
   the base fixture uses `https://kubernaut-agent:8443` and
   `https://data-storage:8443` — read `agent.kaBaseURL` / `agent.dsBaseURL`
   from the deployed ConfigMap and query with the CA the pod mounts). Note
   KA serves `/healthz` only on its dedicated health server, NOT the API
   port — for KA use pod readiness, or its health endpoint per its own
   runtime configuration:
   ```bash
   kubectl get pods -n kubernaut-system | grep kubernaut-agent
   kubectl exec -it <af-pod> -n kubernaut-system -- curl -s --cacert /etc/apifrontend/tls-ca/ca.crt <ds-base-url>/readyz
   ```
   - **K8s** API: `kubectl get --raw /healthz`

3. Check the failure pattern from the downstream latency histogram (there is
   no dedicated retry counter on the AF registry; status-classed request
   rates show how calls are failing):
   ```promql
   sum by (status) (rate(af_downstream_request_duration_seconds_count{dependency="<name>"}[5m]))
   ```

4. Check downstream pod status:
   ```bash
   kubectl get pods -n kubernaut-system | grep <dependency>
   ```

## Resolution

1. If dependency is recovering → CB will auto-transition to half-open after configured timeout (15-30s)
2. If dependency is permanently down → escalate to that service's on-call
3. If network partition → check NetworkPolicies and DNS resolution
4. If AF-side misconfiguration (wrong URL) → fix ConfigMap and restart AF

## Prevention

- Configure CB thresholds conservatively (allow for transient failures)
- Ensure dependencies have their own health monitoring
- Deploy multi-replica dependencies for resilience
