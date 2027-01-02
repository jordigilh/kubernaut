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
   from the deployed ConfigMap). The production AF image is scratch-based
   with no curl — run TLS checks from a diagnostic pod that mounts the
   inter-service CA (the same tls-ca source the AF deployment mounts) AND
   carries the AF labels (`app.kubernetes.io/name: kubernaut-apifrontend`,
   `app.kubernetes.io/component: apifrontend`) so the AF NetworkPolicy
   governs its egress — otherwise the check succeeds even when AF egress
   is blocked. Note KA serves `/healthz` only on its dedicated health
   server, NOT the API port — for KA use pod readiness, or its health
   endpoint per its own runtime configuration:
   ```bash
   kubectl get pods -n kubernaut-system | grep kubernaut-agent
   kubectl apply -f - <<'EOF'
   apiVersion: v1
   kind: Pod
   metadata:
     name: af-diag
     namespace: kubernaut-system
     labels:
       app.kubernetes.io/name: kubernaut-apifrontend
       app.kubernetes.io/component: apifrontend
   spec:
     restartPolicy: Never
     containers:
     - name: diag
       image: curlimages/curl:latest
       args: ["curl","-s","--cacert","/etc/apifrontend/tls-ca/ca.crt","<ds-base-url>/readyz"]
       volumeMounts:
       - name: tls-ca
         mountPath: /etc/apifrontend/tls-ca
     volumes:
     - name: tls-ca
       configMap:
         name: <tls-ca-configmap>
   EOF
   kubectl wait -n kubernaut-system --for=jsonpath='{.status.containerStatuses[0].state.terminated}' pod/af-diag --timeout=60s \
     && kubectl logs -n kubernaut-system af-diag \
     && kubectl delete pod af-diag -n kubernaut-system
   ```
   (the wait matches EITHER successful or failed termination; if it times out,
   the chain stops and the pod is left for inspection rather than deleted
   mid-check)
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
