# RB-AF-013: ApifrontendPanicDetected

## Alert

`ApifrontendPanicDetected` — an HTTP handler panic was recovered in the API Frontend
(critical, fires immediately on any occurrence).

## Symptoms

- `increase(af_http_panics_total{job="apifrontend"}[5m]) > 0`
- One or more client requests were terminated mid-flight and returned an error to
  the caller (the recovery middleware aborts the response after the panic)
- A stack trace is logged by the recovery middleware at the moment of the panic

## Diagnosis

1. Find the panic and its stack trace in the pod logs (the recovery
   middleware logs the request method, path and stack — there is no request
   id on the panic line, so correlate by path and timestamp):
   ```bash
   kubectl logs -l app=apifrontend --tail=500 -n kubernaut-system | grep -B2 -A40 "panic"
   ```

2. Identify the handler from the stack trace — the recovered frame names the tool
   or HTTP route that panicked.

3. Correlate the request: match the logged request path and timestamp against
   the audit trail to see which operation was in flight
   (an in-flight investigation session may be stuck in a pre-terminal phase and
   needs a forced finalize — see the session statemachine runbook family).

4. Check whether the same request shape is still arriving (retrying client) —
   each retry re-triggers the panic until a fix deploys.

## Resolution

1. A recovered panic is always a programming error — capture the stack trace and
   the request payload shape, then file the defect with both.

2. If the panic is reachable from unauthenticated input (a parse or dispatch path
   before authz), treat it as a potential DoS surface: rate-limit or reject the
   offending request shape at the middleware until the fix ships.

3. Deploy the fix; confirm the counter stops increasing:
   ```promql
   increase(af_http_panics_total[5m])
   ```

## Prevention

- Handlers must validate inputs at the boundary (OpenAPI schema validation,
  `forcetypeassert` discipline: checked type assertions with safe fallbacks)
- The panic-recovery middleware must stay outermost in the middleware chain so
  no panic escapes to the transport
- Watch the panics counter on every deploy; any step is a regression

## Escalation (FedRAMP IR-4)

If the panic recurs after the mitigation or affects a compliance-relevant
operation (audit write path, session lifecycle):
1. Page on-call SRE via PagerDuty
2. Open an incident and attach the stack trace, request id and correlation id
3. Preserve pod logs as evidence
