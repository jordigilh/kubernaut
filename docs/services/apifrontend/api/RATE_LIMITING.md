# Rate Limiting

The API Frontend enforces rate limits at two levels: per-IP and per-user. Limits are configurable via the `rateLimit` section of `config.yaml`.

## Default Limits

| Scope | Limit | Burst | Description |
|-------|-------|-------|-------------|
| Per IP | 10 req/s | 20 | Protects against DDoS; applies before authentication |
| Per User — requests | 30 req/min | 30 | Total HTTP requests per authenticated user |
| Per User — tool calls | 60 calls/min | 60 | MCP `tools/call` invocations per user |
| Per User — sessions | 3 concurrent | — | Maximum concurrent investigation sessions per user (`UserLimiter.AcquireSession`, enforced on the `kubernaut_investigate` production path in both the MCP-bridge and A2A lanes; #2853, BR-RBAC-005, SOC2 AC-2). A refusal is checked before the KA session is started and emits a `ratelimit.denied` audit event (tier `user_session`). Refusal surfacing is lane-specific: the MCP bridge lane returns HTTP 200 with an `isError: true` tool result carrying the rate-limit message (metrics classify it `rate_limited`); the A2A lane surfaces the tool error to the agent inside the JSON-RPC result. The `httputil.ErrRateLimited` sentinel carried by the error classifies to an RFC 7807 429 problem via `httputil.WriteError` for any HTTP surface that adopts it. Same-user reconnections/takeover handbacks never consume a second slot. Distinct from the KA-side global per-replica cap (`interactive.maxConcurrentSessions`). |
| Per Session — tools | 10 concurrent | — | Maximum concurrent tool calls within a single session (semaphore) |

## Response Headers

When a request is rate-limited, the response includes:

| Header | Value | Description |
|--------|-------|-------------|
| `Retry-After` | seconds (integer) | Minimum time to wait before retrying |

## HTTP Status Codes

| Code | Meaning |
|------|---------|
| `429 Too Many Requests` | IP or user rate limit exceeded |
| MCP `isError: true` with `"server busy — too many concurrent tool calls, please retry"` | Per-session semaphore full |

## Retry Guidance

1. **On 429**: Wait for the `Retry-After` duration, then retry with exponential backoff
2. **On semaphore throttle**: Wait 1-2 seconds and retry; reduce concurrent tool calls
3. **Do not** retry immediately — the rate limiter uses a token bucket algorithm; immediate retries will continue to be rejected

## Configuration

```yaml
rateLimit:
  ipRequestsPerSec: 10
  userRequestsPerSec: 30
  maxConcurrentSessions: 3
  toolCallsPerMinute: 60
  # Optional: global LLM concurrency bound for the A2A lane. Falls back to
  # maxConcurrentSessions when unset (the pre-#2853 shared-knob behavior).
  # maxLLMConcurrency: 10
```

These values can be updated at runtime via config hot-reload (the service watches `config.yaml` for changes).

## MCP-Specific Behavior

- The per-session semaphore (`MaxConcurrentTools: 10`) limits how many tool calls can execute simultaneously within a single MCP session
- `tools/list` is not rate-limited (lightweight metadata operation)
- RBAC denials (HTTP 200 with `isError: true`) do not count against rate limits
