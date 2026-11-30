# Interactive Mode Setup Guide (Console + APIFrontend + OIDC)

**Status**: Operator-facing setup guide for the Kubernaut Operator deployment.
**Audience**: Operators and SREs who want chat-driven investigation — a human (or an
external agent) asks Kubernaut to investigate or remediate something on demand, via a
browser console or directly against APIFrontend's MCP/API surface.
**Authority**: [Kubernaut Operator installation guide](https://github.com/jordigilh/kubernaut-operator/blob/main/docs/installation/00-quickstart.md),
Issue #2162, BR-PLATFORM-006.

---

## What you're building

```
Browser ──OIDC login──▶ oauth2-proxy (Console) ──▶ Console (static SPA)
                                                          │ A2A chat
                                                          ▼
                                                     APIFrontend
                                                          │ MCP tool calls (kubernaut_investigate, kubernaut_approve, ...)
                                                          ▼
                                RemediationRequest CRD created directly (no Gateway involved)
                                                          │
                                                          ▼
                    SignalProcessing → AIAnalysis → RemediationWorkflow → WorkflowExecution
```

APIFrontend creates `RemediationRequest` CRs directly via the Kubernetes API when a chat
investigation asks for one (`pkg/apifrontend/tools/af_create_rr.go`) — it never calls
Gateway's webhook endpoint. Gateway and APIFrontend are independent entry points into the
same pipeline (Issue #2162); this guide only sets up APIFrontend's.

If you also want the alert-driven path, see
[AUTONOMOUS_MODE_SETUP_GUIDE.md](./AUTONOMOUS_MODE_SETUP_GUIDE.md) — the two are
independent and can both be enabled on the same install.

### Does enabling this let Gateway/AlertManager "take over" too?

No. Leave Gateway enabled in the `Kubernaut` CR — it costs nothing to run
alongside Interactive mode, because `gateway.auth.signalSources` (the actual
authorization gate on who can call Gateway's webhook endpoint) defaults to an **empty
list**. With no entry in it, Gateway rejects every request with `403` regardless of
whether it's running — there's no external sender authorized to reach it until you
explicitly add one (see [AUTONOMOUS_MODE_SETUP_GUIDE.md](./AUTONOMOUS_MODE_SETUP_GUIDE.md)
step 1). Disabling Gateway outright is unnecessary defense-in-depth for a purely
interactive deployment, not a required step.

---

## Prerequisites

- A Kubernetes cluster with a dynamic-provisioning `StorageClass` (for PostgreSQL/Valkey)
- An API key from an LLM provider (OpenAI, Anthropic, etc.)
- An OIDC provider (Keycloak, Dex, or any standards-compliant OIDC IdP) reachable from the
  cluster, with a browser-login-capable client for Console and (optionally) an audience
  claim for APIFrontend

---

## 1. Configure your OIDC provider

Create an OIDC client for Console (confidential, redirect URI `https://<your console
host>/oauth2/callback`). APIFrontend validates the resulting JWTs — either the simple
single-provider form or the production multi-provider form:

```yaml
# Simple (dev/test convenience)
apifrontend:
  config:
    auth:
      issuerURL: "https://keycloak.example.com/realms/kagenti"

# Production (multi-provider, #1436)
apifrontend:
  config:
    auth:
      jwtProviders:
        - name: "keycloak"
          issuerURL: "https://keycloak.example.com/realms/kagenti"
          jwksURL: "http://keycloak-service.keycloak:8080/realms/kagenti/protocol/openid-connect/certs"
          audiences: ["kubernaut-apifrontend"]
          claimMappings:
            username: "preferred_username"
            groups: "groups"
```

If your IdP doesn't inject an audience claim naming `kubernaut-apifrontend` by default
(Keycloak doesn't, out of the box), add a client scope with an audience mapper and assign
it as a default scope on Console's client — otherwise APIFrontend's strict audience-list
match rejects every console-issued token.

## 2. Pre-create Console's OIDC client Secret

```bash
kubectl create secret generic console-oauth-creds \
  --from-literal=client-id=kubernaut-console \
  --from-literal=client-secret="$OIDC_CLIENT_SECRET" \
  --from-literal=cookie-secret="$(openssl rand -base64 32 | head -c 32 | base64)" \
  -n kubernaut-system
```

`cookie-secret` is a random 32-byte value oauth2-proxy uses to encrypt its session cookie —
not from your OIDC provider.

## 3. Install with Console + APIFrontend enabled

Install the Kubernaut Operator and apply a `Kubernaut` CR using the
[operator installation guide](https://github.com/jordigilh/kubernaut-operator/blob/main/docs/installation/00-quickstart.md).
Configure the CR's Console, APIFrontend, OIDC, LLM, policy, and dependency fields for
this mode; the application Helm chart is no longer shipped by this repository.

APIFrontend must be enabled when Console is enabled because Console proxies to it. Configure
a resolvable OIDC issuer in the `Kubernaut` CR; the Operator validates the resulting workload
configuration before reconciliation.

`console.ingress.host` is **required** whenever `console.enabled=true`, even if you leave
`console.ingress.enabled=false` (the default, per BR-PLATFORM-009's opt-in-only stance on
externally exposing Kubernaut's ingress points) to front Console with your own
Ingress/Route/mesh gateway instead — oauth2-proxy needs the browser-facing hostname for its
OIDC redirect URL regardless of who creates the Ingress.

For production, use the `kubernaut` realm (or provide your organization's full issuer URL).
The `kubernaut-demo` realm is reserved for the repository's explicit demo/test installation
path. When upgrading an installation that uses another realm, migrate the Keycloak client,
issuer configuration, and active sessions before changing `issuerURL`; do not switch realms
while existing tokens are expected to remain valid.

## 4. RBAC: roles-only model

Every tool call and console read is authorized with a real Kubernetes
`SubjectAccessReview` as the logged-in user, and every check is
**deny-by-default**: a user holds a capability only if a ClusterRole bound to
one of their OIDC groups grants it (AC-6 least privilege).

The operator renders three ClusterRoles, unbound, with fixed names
(kubernaut-operator#691):

| ClusterRole | Grants |
|---|---|
| `kubernaut-console-access` | Passing the console login gate |
| `kubernaut-console-reader` | Console read capabilities (`kubernaut_read_policy_scope`, `kubernaut_list/get_managed_resource(s)`) |
| `kubernaut-console-inventory-reader` | Local-target `get`/`list` for the console inventory projection |

It renders no user-facing tool roles and no user-facing ClusterRoleBindings,
and the CR carries no user-access policy. The per-tool capability role is the
primitive: compose your own roles and bind them to your IdP groups
(`kubectl apply`, GitOps, OpenShift RBAC) after the CR is reconciled — any
group-to-role mapping is equally supported. The generated user reference
[`docs/user/ROLES_AND_CAPABILITIES.md`](../../../user/ROLES_AND_CAPABILITIES.md)
has the action catalog and copy-paste role + binding templates. Ready-made
example bundles — six demo capability-role compositions plus bindings for the
three console roles — live in
[`test/fixtures/demo/rbac/`](../../../test/fixtures/demo/rbac/).

If a bundle grants alert access, it carries the canonical names. Since #2713
`kubernaut_list_alerts` is authorized under the same name on both the chat/A2A
and raw-MCP surfaces; `kubernaut_get_alert_details` is chat/A2A-only and is not
registered on the raw MCP bridge.

`spec.apiFrontend.rbac` configures APIFrontend itself, not users:
`consoleAccessAuthorizationCheckEnabled` (default `false` — auth-only gate)
and `sarCacheTTL`. Enable the check only after binding
`kubernaut-console-access` to your groups; without the binding it denies
every user.

Without a matching group claim and role binding, the symptom looks like
"login works, then every tool call silently fails" rather than an obvious
auth error — check for `403`s from a real `SubjectAccessReview` denial, not a
login/redirect loop.

---

## Verify

```bash
kubectl get pods -n kubernaut-system -l app=console,app=apifrontend
```

Open `https://<console.ingress.host>` in a browser, log in via your OIDC provider, and
start a chat asking Kubernaut to investigate a real resource in your cluster. Confirm an
`InvestigationSession`/`AgentSession` is created:

```bash
kubectl get investigationsessions,agentsessions -n kubernaut-system
```

---

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| Console redirects to login in a loop, never completes | Missing/incorrect audience claim on the OIDC token for Console's own client ID | Add a self-referential audience mapper (`aud` must include `kubernaut-console` itself, not just `kubernaut-apifrontend`) |
| Login succeeds, but every real tool call fails | No ClusterRole bound to the logged-in user's group | See step 4 — compose roles and apply external ClusterRoleBindings ([demo examples](../../../test/fixtures/demo/rbac/)) |
| Console reconciliation fails | Missing Console secret, OIDC issuer, or ingress host | Inspect the `Kubernaut` CR conditions and Operator events |
| APIFrontend rejects every console-issued token outright | No audience mapper injecting `kubernaut-apifrontend` into `aud` | See step 1's note on audience mappers — common on a fresh Keycloak realm with no existing kubernaut-apifrontend-aware client scope |
| Investigating a spoke resource fails with "cannot determine which cluster it belongs to" (or "not managed") despite the `kubernaut.ai/managed=true` label | No `cluster_id` was supplied and the alert/rule carries no `cluster` label, so fleet scope attribution is ambiguous — by design this refuses rather than guessing (Issue #2362) | Pass `cluster_id` (e.g. from the alert's `cluster` label, see `list_clusters` for IDs); for alerts, bake a static `cluster:` label into the alerting rule so every evaluation carries attribution |

---

## References

- [Kubernaut Operator installation guide](https://github.com/jordigilh/kubernaut-operator/blob/main/docs/installation/00-quickstart.md)
- [AUTONOMOUS_MODE_SETUP_GUIDE.md](./AUTONOMOUS_MODE_SETUP_GUIDE.md) — the complementary alert-driven entry point
- [FLEET_SETUP_GUIDE.md](./FLEET_SETUP_GUIDE.md) — layering multi-cluster fleet mode on top of this
- `pkg/apifrontend/tools/af_create_rr.go` — source of truth for how AF creates `RemediationRequest` directly
- [Issue #2162: Gateway/APIFrontend independent enable toggles](https://github.com/jordigilh/kubernaut/issues/2162)
