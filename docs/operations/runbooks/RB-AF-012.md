# RB-AF-012: Sustained Attack Pattern Detected

## Description

The `ApifrontendSustainedAttackPattern` alert fires when both rate-limit
rejections and HTTP 401 responses remain elevated simultaneously for 5+ minutes.
This pattern is a strong indicator of credential stuffing, brute force, or
automated attack tooling targeting the API Frontend.

## Indicators

The alert fires when BOTH rates exceed 5 per second (300/min) for 5+ minutes:
`sum(rate(af_rate_limit_rejections_total{job="apifrontend"}[5m])) > 5` AND
`sum(rate(af_http_requests_total{job="apifrontend",status="401"}[5m])) > 5`.
- Correlation: same source IPs appear in both rate-limited and 401 responses

## Probable Cause

1. **Credential stuffing** — automated tool trying leaked credentials.
2. **Brute force attack** — repeated auth attempts with variations.
3. **Misconfigured client** — legitimate client with expired credentials in a
   retry loop.
4. **Token replay attempt** — attacker reusing captured tokens (mitigated by
   JTI replay protection WHEN `auth.replayCache` is configured, or the
   legacy `auth.enableReplayProtection: true` flag; the default
   configuration enables neither — verify before relying on this line of
   defense). REPLICA CAVEAT: the legacy flag and an in-memory backend give
   each replica its own cache — a token first used on one replica replays
   undetected on another; with multiple AF replicas confirm the active
   `auth.replayCache` backend shares state across pods (e.g. Valkey).

## Triage Steps

1. Identify top source IPs — `af_http_requests_total` carries only method,
   path and status labels (no source IP), so query the stored audit events
   instead: AF persists `apifrontend.ratelimit.denied` and
   `apifrontend.auth.failure` events to Data Storage with source-IP and
   actor attribution; group them by source IP there.

2. Check if replay protection is triggering:
   ```
   rate(af_http_requests_total{status="401"}[5m])
   ```
   Cross-reference the Data Storage audit trail for
   `apifrontend.auth.failure` events with `failure_reason` indicating
   replay (the audit adapter persists the reason under `failure_reason`).

3. Review rate-limit tier distribution:
   ```
   sum by (tier) (rate(af_rate_limit_rejections_total[5m]))
   ```

4. Check the audit trail for the attack pattern (pod logs do not carry
   these events; they are persisted via the audit store) — query the
   DataStorage audit API for both event types over the firing window
   (response events under `.data[]`; pin ABSOLUTE `since`/`until` bounds
   and follow `pagination.has_more` — see RB-AF-004 step 4 for the full
   paginated command shape):
   ```bash
   kubectl -n kubernaut-system port-forward svc/data-storage-service 8080:8080 &
   TOKEN=$(kubectl -n kubernaut-system create-token <sa-with-audit-read> --duration=10m)
   curl -s --cacert <inter-service-ca> \
     --resolve data-storage-service.kubernaut-system.svc:8080:127.0.0.1 \
     -H "Authorization: Bearer $TOKEN" \
     "https://data-storage-service.kubernaut-system.svc:8080/api/v1/audit/events?event_type=apifrontend.auth.failure&since=$SINCE&until=$UNTIL" \
     | jq '[.data[] | {ip: .actor_ip, reason: .event_data.failure_reason}]'
   # repeat with event_type=apifrontend.ratelimit.denied for the denial side;
   # page through with offset until pagination.has_more is false; counts are
   # approximate while ingestion is ongoing (async pipeline)
   ```

## Response

### Immediate (P1 if sustained > 15min)

1. **Do NOT block IPs at the application level** — use the upstream WAF or
   cloud provider firewall for IP blocking.
2. Verify rate limits are functioning correctly (the AF is already protecting
   itself via the IP tier limiter).
3. If attack volume threatens service stability, tighten the limits in the
   ConfigMap using the ACTIVE config keys (lower `ipRequestsPerSec` — the
   effective default is 100, the base fixture ships 50) and restart AF to
   apply them (the watcher is validate-only; the running process keeps the
   old limits until restarted):
   ```yaml
   rateLimit:
     ipRequestsPerSec: 2   # tighten from the configured default (100; fixture: 50); burst is derived from this
   ```
   ```bash
   kubectl rollout restart deployment/apifrontend -n kubernaut-system
   ```

### Post-Incident

1. Collect affected source IPs for threat intelligence.
2. Verify no successful authentications from attacking IPs.
3. If token replay was detected, confirm replay protection is actually
   configured (`auth.replayCache`, or the legacy
   `auth.enableReplayProtection` flag — neither is set by default) AND that
   the backend shares state across all AF replicas (an in-memory or
   legacy-flag cache is per-process; a token replayed on a different
   replica escapes it); consider reducing token lifetime.

## Escalation

- If attack sustains > 30 minutes at high volume: escalate to Security team (P1).
- If any successful auth from attacking IPs: immediate incident — escalate to
  Security + Identity teams.

<!-- References from the archived source repository were dropped: their
     destinations (ARCHITECTURE.md, cycle-b TEST_PLAN) do not exist in this
     repository. -->

