# RB-AF-001: ApifrontendDown

## Alert

`ApifrontendDown` — API Frontend service has been unreachable for > 5 minutes.

## Symptoms

- `up{job="apifrontend"} == 0` persists beyond the 5-minute window
- Upstream clients (UI, A2A callers) receive connection refused or timeout errors
- No new entries in the DS audit log from AF

## Diagnosis

1. Check pod status:
   ```bash
   kubectl get pods -l app=apifrontend -n kubernaut-system
   ```

2. Check pod logs for crash loop or OOM:
   ```bash
   kubectl logs -l app=apifrontend --tail=100 -n kubernaut-system
   ```

3. Check node resource pressure:
   ```bash
   kubectl top nodes
   kubectl describe pod <pod-name> -n kubernaut-system | grep -A5 "Conditions"
   ```

4. Verify the ServiceMonitor is scraping correctly:
   ```bash
   kubectl get servicemonitor apifrontend -n kubernaut-system
   ```

## Resolution

1. If CrashLoopBackOff due to config error → fix ConfigMap and restart:
   ```bash
   kubectl rollout restart deployment/apifrontend -n kubernaut-system
   ```

2. If OOMKilled → increase memory limits in Helm values and redeploy

3. If node pressure → cordon the node, then drain it so the running AF pod is
   evicted and rescheduled. Note: drain evicts EVERY evictable workload on
   the node, and --delete-emptydir-data permits deleting their emptyDir
   contents — check what else runs there first. To move only AF: note that
   `kubectl delete pod` BYPASSES the PodDisruptionBudget — verify a
   replacement pod schedules (or use the drain/eviction path above, which
   respects it):
   ```bash
   kubectl cordon <node>
   kubectl delete pod <af-pod> -n kubernaut-system
   # or, to move everything: kubectl drain <node> --ignore-daemonsets --delete-emptydir-data
   ```

4. If readyz failing but pod running → check downstream dependencies (KA, DS, K8s API) via circuit breaker state metrics

## Prevention

- Ensure resource requests/limits are set appropriately for expected load
- Configure PodDisruptionBudget with `minAvailable: 1`
- Set up multi-AZ pod anti-affinity for HA deployments

## Escalation (FedRAMP IR-4)

If resolution exceeds 15 minutes:
1. Page on-call SRE via PagerDuty
2. Open incident in the incident management system
3. Preserve pod logs and events as evidence (`kubectl get events -n kubernaut-system --sort-by=.metadata.creationTimestamp`)
