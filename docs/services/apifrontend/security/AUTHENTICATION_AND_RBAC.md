# Authentication and RBAC Model

**Service:** kubernaut-apifrontend
**NIST Controls:** AC-2, AC-3, AC-6, IA-2, IA-5, IA-8
**Source of truth:** `pkg/apifrontend/auth/sar.go` (per-tool SAR checks; role composition is operator-owned — see the demo example bundles in `test/fixtures/demo/rbac/`)
**Last updated:** 2026-11-28

---

## 1. Authentication Flow

Authenticated protocol requests to the API Frontend must carry a valid Bearer
token. The public health, readiness, metrics, agent-card, and Console contract
routes intentionally do not require authentication. The authentication
pipeline validates protocol tokens through a multi-stage process.

```mermaid
sequenceDiagram
    participant C as Client
    participant MW as Auth Middleware
    participant JV as JWTValidator
    participant JWKS as JWKS Cache
    participant TR as TokenReview API
    participant CTX as Request Context

    C->>MW: Request + Authorization: Bearer <token>
    MW->>MW: Validate header (size, chars, scheme)
    MW->>JV: Validate(ctx, token)

    alt Token has known OIDC issuer
        JV->>JWKS: Fetch signing keys (cached, CB-protected)
        JWKS-->>JV: JWK Set
        JV->>JV: Verify signature + exp + aud
        JV->>JV: Execute CEL validation rules
        JV-->>MW: UserIdentity
    else Unknown issuer (ServiceAccount token)
        JV->>TR: TokenReview.Create(token)
        TR-->>JV: {authenticated, username, groups}
        JV-->>MW: UserIdentity
    end

    MW->>CTX: WithUserIdentity(identity)
    MW->>MW: Emit auth.success audit event
    MW->>C: Continue to handler
```

### Validation Stages

| Stage | Code Location | Failure Mode |
|-------|--------------|--------------|
| Body size enforcement | `handler/router.go:maxBodyMiddleware` | Route-specific behavior: A2A/root retain the a2a-go JSON-RPC baseline, `/a2a/status` returns HTTP 400 with JSON-RPC `invalid_request`, and other handlers retain their existing behavior; there is no service-wide 413 promise |
| Header sanitization | `security.ValidateHeaderValue` | 400 if control chars |
| Bearer scheme check | `middleware.go` L71-78 | 401 if non-Bearer |
| OIDC signature verification | `jwt.go` JWTValidator.Validate | 401 if signature invalid |
| Expiry validation | Claims.exp check | 401 `token_expired` |
| Audience validation | Claims.aud vs configured audiences | 401 `invalid_audience` |
| CEL rule evaluation | Compiled CEL programs per provider | 401 `cel_rule_failed` |
| TokenReview fallback | `tokenreview.go` K8s API call | 401 if not authenticated |

### JWKS Caching and Circuit Breaker

The `JWKSCache` fetches provider signing keys with:
- In-memory cache with TTL refresh
- Circuit breaker to prevent cascading failures if the OIDC provider is down
- Fail-open semantics: if cache has valid keys and circuit is open, validation continues with cached keys (see ADR-016)

### Backend-incarnation lifecycle boundary (#2614)

The public `GET /.well-known/kubernaut-console-contract.json` response contains
only the opaque `backend_incarnation` value and is `no-store`; it does not
receive a lifecycle header. After successful authentication, the exact process
value is returned in `X-Kubernaut-Backend-Incarnation` on `POST /a2a/invoke`,
`POST /`, `POST /mcp`, and `POST /a2a/status`, including authenticated handler
errors and post-authentication rate-limit responses. Missing or invalid
authentication and pre-authentication rate-limit responses do not receive the
header. The value contains no bearer token, cookie, raw Authorization value, or
user identity.

Console #168 owns browser qualification: missing, malformed, or changed values
fence stale work and trigger revalidation; a transient lifecycle-check failure
is retried without logging the user out; ambiguous non-idempotent operations are
never automatically replayed. Console #168 v1 qualification requires one AF
replica plus external OAuth2 Proxy evidence. HA/failover remains kubernaut#2606.

---

## 2. RBAC Model (SAR-based, v1.5+)

> **ADR**: [ADR-021](../adr/ADR-021-sar-based-tool-authorization.md)
> **Breaking change from v1.4**: The file-based `rbac_roles.yaml` has been removed.
> Authorization is now enforced via Kubernetes SubjectAccessReview (SAR).

After authentication, tool-level access control is enforced via Kubernetes
SubjectAccessReview (SAR) calls. The model is **fail-closed**: SAR errors or
denials result in tool rejection and an audit event.

### How It Works

1. The AF extracts `username` and `groups` from the authenticated JWT token.
2. On every `tools/call`, the AF performs a SAR check:
   ```yaml
   verb:     use
   group:    kubernaut.ai
   resource: tools
   name:     <toolName>
   ```
3. The Kubernetes RBAC engine evaluates the request against ClusterRoles and
   ClusterRoleBindings.
4. Results are cached for `sarCacheTTL` (default 30s) to reduce API server load.

**Why these grants look unusual (and why that's fine).** Tool authorization is
not a Kubernetes object operation, so the rule reuses RBAC as a policy engine
over a **virtual resource**: `kubernaut.ai` / `tools` is never a real CRD or
APIService — RBAC matching is pure string comparison against request
attributes, so no registration is needed. The verb `use` follows the
Kubernetes convention for capability-style grants (PodSecurityPolicy used
`verbs: ["use"]` the same way), and `resourceNames` — normally an object name —
discriminates the capability being granted. The check is a genuine SubjectAccessReview whose **subject** is the logged-in
user: AF submits it with its own service account, setting the user's name and
OIDC groups as the SAR subject (`sar.go` → `checkSARAttributes`,
`Spec.User`/`Spec.Groups`). The RBAC engine answers for that subject, so it
works with `kubectl auth can-i` (same question, asked manually), standard
GitOps/IAM tooling, and K8s RBAC auditing, with no bespoke policy engine
(rationale: [ADR-021](../adr/ADR-021-sar-based-tool-authorization.md)).

### `tools/list` Is Unfiltered

Per [ADR-020](../adr/ADR-020-mcp-bridge-rbac-runtime.md), `tools/list` always
returns all registered tools regardless of caller identity. Authorization is
enforced only at `tools/call` execution time to eliminate TOCTOU races.

### Capability Roles (composition is the operator's)

The per-tool capability role is the product primitive: a ClusterRole
enumerating tool names under `kubernaut.ai/tools` (verb `use`,
resourceName = tool name), bound to OIDC groups via ClusterRoleBindings. The
operator renders only unbound generic console roles (kubernaut-operator#682);
which roles exist and which groups they bind to is the deployer's composition
decision (#2716: only roles and grants — no user classification).

The demo bundles (one role per demo IdP group, in
[`test/fixtures/demo/rbac/example-tool-roles.yaml`](../../../../test/fixtures/demo/rbac/example-tool-roles.yaml))
are a **worked example composition**, not a platform contract; an entirely
different set of roles and group mappings is equally supported. They are also
what the E2E harness renders (`test/infrastructure`, `UT-INFRA-RBAC-002`).

### Which grants exist, and how to compose roles

The authoritative, action-oriented reference — every operation's grant name,
surface notes, the operator-rendered console roles, and copy-paste
ClusterRole/ClusterRoleBinding templates — is the generated user reference:
[`docs/user/ROLES_AND_CAPABILITIES.md`](../../../../docs/user/ROLES_AND_CAPABILITIES.md)
(kubernaut#2727). It is rendered from the tool contract
(`LoadPersonaTools`) and CI-pinned against it
(`UT-INFRA-RBAC-003`, "Roles matrix doc parity" step inside the
`lint-go` CI job), so it cannot drift from the
registered tool set. Worked example compositions live in
[`test/fixtures/demo/rbac/example-tool-roles.yaml`](../../../../test/fixtures/demo/rbac/example-tool-roles.yaml).

### Roles the platform renders (and what they allow)

The operator renders exactly three unbound ClusterRoles, with fixed names
(kubernaut-operator#691, implemented in #694):

| ClusterRole | Rule | What it allows |
|---|---|---|
| `kubernaut-console-access` | `kubernaut.ai` `console`, verb `use` | Passing the console login gate (checked only when `consoleAccessAuthorizationCheckEnabled=true`; default is auth-only) |
| `kubernaut-console-reader` | `kubernaut.ai` `tools`, verb `use`, resourceNames: `kubernaut_read_policy_scope`, `kubernaut_list_managed_resources`, `kubernaut_get_managed_resource`, `kubernaut_read_policy_context`, `kubernaut_list_fleet_clusters`, `kubernaut_get_fleet_cluster`, `kubernaut_list_workflows`, `kubernaut_get_workflow`, `kubernaut_list_remediation_cases`, `kubernaut_get_remediation_case` (verified against the operator's rendered `ConsoleReaderClusterRole`) | The Console UI's read capabilities (policy scope/context, managed-resource projections, fleet-cluster identity, workflow catalog, remediation cases) |
| `kubernaut-console-inventory-reader` | core API-group `get`/`list` on local-target resources | The Console's inventory projection reads |

Everything else is operator-composed capability roles (#2716).

Bind them to your IdP groups via ClusterRoleBindings (see
[`test/fixtures/demo/rbac/console-bindings.yaml`](../../../../test/fixtures/demo/rbac/console-bindings.yaml)
for a worked example). All checks are deny-by-default.

Note on the execution-history reads: the Console's audit-reconstructed
execution-history endpoints (`/api/v1/console/execution-history` and its
`{executionID}` subresource, #2837) are enforced per-request with their own
capability names — `kubernaut_list_workflow_execution_history` /
`kubernaut_get_workflow_execution_history` — deliberately distinct from the
live execution-read capabilities (`kubernaut_list_workflow_executions` /
`kubernaut_get_workflow_execution`, #2766): a live-only grant must never widen
a reconstruction read and vice versa. No operator-rendered role carries the
history pair today (the only ClusterRole that does, a test-only e2e-harness
role named `kubernaut-console-execution-history-reader`, exists in tests
only); unless/until the operator adds them, grant them manually with a
ClusterRole whose single rule is `kubernaut.ai` / `tools` / `use` with both
capability names in resourceNames (deny-by-default without it — the
documented default). The live execution-read endpoints (`/api/v1/console/executions`,
its `{executionID}` subresource and the `{executionID}/verification`
subresource, #2766) follow the same model with their own pair of capability
names (`kubernaut_list_workflow_executions` / `kubernaut_get_workflow_execution`)
and the same manual-grant stopgap; the only ClusterRole carrying them today,
`kubernaut-console-execution-reader`, is likewise a test-only e2e-harness role.

### Enforcement Code Paths

| Path | Code | Description |
|------|------|-------------|
| MCP Bridge | `handler/mcp_bridge.go:checkRBAC()` | Calls `ToolAuthorizer.Check()` |
| A2A Agent | `agent/root.go:newRBACGuard()` | BeforeToolCallback delegates to `ToolAuthorizer` |

### Fail-Closed Guarantees

| Condition | Result |
|-----------|--------|
| No UserIdentity in context | DENY |
| No Authorizer configured | DENY (panic at startup) |
| SAR API call fails | DENY + log error |
| SAR returns `allowed: false` | DENY + audit event |
| Empty user or tool name | DENY + error |

### Configuration

```yaml
rbac:
  sarCacheTTL: 30s   # TTL for SAR result cache (0 = no cache)
```

### Example ClusterRoleBinding

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kubernaut-tool-sre-binding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubernaut-tool-sre
subjects:
  - kind: Group
    name: platform-sre        # OIDC group from JWT
    apiGroup: rbac.authorization.k8s.io
```

---

## 3. K8s Client Model: Unified AF ServiceAccount (ADR-022)

> **ADR**: [ADR-022](../adr/ADR-022-af-sa-unified-security-model.md)
> **Supersedes**: ADR-018 (impersonation risk acceptance), OIDC-direct mode (#1226)

All K8s API calls made by AF use the **AF pod ServiceAccount** regardless of
entry point (MCP or A2A). User identity is preserved in the application audit
trail via tool callbacks, not via K8s impersonation headers.

### K8s Client Flow

```mermaid
sequenceDiagram
    participant Tool as CRD/Triage Tool
    participant Bridge as MCP Bridge / A2A Agent
    participant K8s as K8s API Server
    participant Audit as Audit Trail

    Bridge->>Bridge: checkRBAC(user, toolName) via SAR
    Bridge->>Tool: handler(ctx, K8sClient, args)
    Tool->>K8s: List/Get/Create (AF SA identity)
    K8s->>K8s: Evaluate AF SA ClusterRole
    K8s-->>Tool: Result (or 403 if SA missing perms)
    Tool-->>Bridge: result
    Bridge->>Audit: Emit tool.executed {userId, toolName, params}
```

### Security Properties

- MCP RBAC (SAR-based) is the application-level access control gate
- Users never need K8s RBAC for kubernaut CRDs
- AF SA is the sole K8s identity for all tool operations
- User attribution is maintained via audit events (`tool.executed` with `UserID`)
- Impersonation headers are explicitly stripped by auth middleware (SEC-12)

---

## 4. Kubernetes RBAC (ClusterRole + namespace-scoped Role)

The operator-managed API Frontend grants follow a split posture (#2827): the
ClusterRole carries only genuinely cluster-scoped needs, while every
`kubernaut.ai` grant is a **namespace-scoped Role** in the APIFrontend
namespace (ADR-057: all kubernaut CRDs live in the controller namespace).
The repository copy at `test/fixtures/kubernetes/apifrontend/base/02-rbac.yaml` is a
test-only parity fixture, not a production source of truth, and mirrors the
same split (UT-INFRA-RBAC-004 — run in CI by the `rbac-parity-contract-checks`
job — fails the build if a `kubernaut.ai` rule is re-added to the fixture's
ClusterRole, including via a wildcard group/resource):

### ClusterRole — cluster-scoped grants only

| API Group | Resources | Verbs | Purpose |
|-----------|-----------|-------|---------|
| (core) | events | get, list, create, patch | Triage reads + event creation |
| (core) | pods, replicationcontrollers, services, endpoints, configmaps, secrets, namespaces, nodes, persistentvolumeclaims | get, list | Triage tool reads (#1308) |
| `apps` | deployments, statefulsets, replicasets, daemonsets | get, list | Workload triage |
| `batch` | jobs, cronjobs | get, list | Job triage |
| `networking.k8s.io` | ingresses, networkpolicies | get, list | Network triage (#1308) |
| `autoscaling` | horizontalpodautoscalers | get, list | HPA triage (#1308) |
| `policy` | poddisruptionbudgets | get, list | PDB triage (#1308) |
| `coordination.k8s.io` | leases | get, list, watch | KA lease observation |
| `authentication.k8s.io` | tokenreviews | create | JWT fallback validation |
| `authorization.k8s.io` | subjectaccessreviews | create | Authorization checks |

### Role (AF namespace) — all kubernaut.ai grants

| API Group | Resources | Verbs | Purpose |
|-----------|-----------|-------|---------|
| `kubernaut.ai` | remediationrequests | get, list, watch, create, update, patch | CRD lifecycle (cancel, watch) |
| `kubernaut.ai` | remediationrequests/status; remediationapprovalrequests/status | get, update, patch | Status subresource updates |
| `kubernaut.ai` | remediationapprovalrequests | get, list, create, update, patch | Approval workflow |
| `kubernaut.ai` | investigationsessions (and /status) | get, list, watch, create, update, delete; status get/update | Session lifecycle |
| `kubernaut.ai` | remediationworkflows, actiontypes | get, list, watch | Console workflow-catalog read (#2751, #2827) |
| `kubernaut.ai` | aianalyses | get, list, watch | Session readiness watch |
| `kubernaut.ai` | agentsessions | get, list, watch, update, patch | Terminal-close reconciler (#2214) |
| `kubernaut.ai` | effectivenessassessments | get, list, watch | Progress artifacts / SSE (#1403, #1460) |

---

## 4.1 External Dependency Authentication: Prometheus

The severity triage pipeline (`internal/severity/triage.go`) queries Prometheus via HTTP for alert and rule data. This uses **service identity** authentication, not end-user impersonation:

| Property | Value |
|----------|-------|
| Client scope | AF ServiceAccount (not user impersonation) |
| Auth mechanism | Bearer token from SA projected volume (`prometheus.bearerTokenFile`) |
| TLS | Optional custom CA file (`prometheus.tlsCaFile`) for mTLS environments |
| Rationale | Prometheus metrics/rules are cluster-wide data; user-scoped access is not applicable |
| NIST | AC-6 (least privilege): AF only needs read access to `/api/v1/{alerts,rules,query}` |

This is distinct from the internal triage tools (`kubectl_get`, `kubectl_list`, `kubectl_list_events`, `list_clusters`) which use AF's ServiceAccount. Since #2734 these tools are agent-internal, not user-grantable: they are registered only on the ADK agent surface (never the MCP bridge), and the ADK RBAC guard authorizes them via the acting user's `kubernaut_investigate` grant — a user who may start an investigation authorizes the agent's evidence gathering as a whole, executed read-only under AF's own SA.

---

## 5. Credential Lifecycle

| Credential | Type | Rotation | Storage |
|-----------|------|----------|---------|
| OIDC signing keys | JWKS (RS256/ES256) | Auto-refreshed from provider `.well-known/jwks.json` | In-memory cache |
| AF ServiceAccount token | K8s projected volume | Auto-rotated by kubelet (1h default) | tmpfs mount |
| User JWT | OIDC token | Short-lived (provider-configured, typically 5-60min) | Not stored; validated per-request |

---

## 6. Related ADRs

| ADR | Title | Relevance |
|-----|-------|-----------|
| ADR-013 | JWT Forwarding to KA | **Superseded by DD-AUTH-MCP-001 v3.0 (#1287)**: AF uses SA bearer token to KA/DS, not JWT delegation |
| ADR-016 | JWKS Fail-Open Rationale | When circuit breaker opens, cached keys allow validation to continue |
| ADR-018 | Impersonation Risk Acceptance | **Superseded by ADR-022** |
| ADR-022 | AF SA Unified Security Model | All K8s operations use AF SA; MCP RBAC is the application-level gate |

---

*Source files: `pkg/apifrontend/auth/middleware.go`, `pkg/apifrontend/auth/jwt.go`, `pkg/apifrontend/auth/tokenreview.go`, `pkg/apifrontend/auth/dynamic_impersonation.go`, and the operator RBAC contract; the repository fixture is `test/fixtures/kubernetes/apifrontend/base/02-rbac.yaml`.*
