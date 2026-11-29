<!-- GENERATED FILE: docs/user/ROLES_AND_CAPABILITIES.md -->
<!-- Do not edit by hand. Regenerate with: make docs-roles-matrix -->
<!-- Parity-enforced by UT-INFRA-RBAC-003 against the production tool registry. -->

# Roles and capabilities: what do I need to do X?

Every action you take in Kubernaut — a chat tool call, a console read, a
raw MCP bridge call — is authorized as **you**, with a real Kubernetes
`SubjectAccessReview`: group `kubernaut.ai`, resource `tools`, verb `use`,
resourceName = the tool name from the catalog below. Access is
**deny-by-default**: you can do exactly what a ClusterRole bound to one of
your OIDC groups enumerates, and nothing more.

## Action catalog

Find your action; the *Tool* column is the `kubernaut.ai/tools` resourceName your ClusterRole must enumerate (verb `use`). Role composition and bindings are yours: grant exactly the capabilities each team needs, and nothing more.

| Action | Tool | Surfaces |
|---|---|---|
| List remediation requests | `kubernaut_list_remediations` | |
| Read one remediation request in full | `kubernaut_get_remediation` | |
| Start a new remediation from a signal or finding | `kubernaut_remediate` | *(agent/chat surface only; not on the raw MCP bridge)* |
| Check whether a remediation already exists before starting one | `kubernaut_check_existing_remediation` | *(agent/chat surface only; not on the raw MCP bridge)* |
| Cancel a running remediation | `kubernaut_cancel_remediation` | |
| Read a remediation's execution history | `kubernaut_get_remediation_history` | |
| Approve a remediation awaiting approval | `kubernaut_approve` | |
| List approval requests waiting on you | `kubernaut_list_approval_requests` | |
| Read one approval request in full | `kubernaut_get_approval_request` | |
| Resolve an approval request without taking action | `kubernaut_complete_no_action` | *(raw MCP bridge only)* |
| Follow a remediation's live progress | `kubernaut_watch` | |
| Wait for an agent session to finish | `kubernaut_await_session` | |
| Ask the agent to investigate an incident or finding | `kubernaut_investigate` | |
| Send a message into an agent session | `kubernaut_message` | |
| Complete an agent session | `kubernaut_complete` | |
| Cancel an agent session | `kubernaut_cancel` | |
| Read an agent session's status | `kubernaut_status` | |
| Reconnect to a live agent session | `kubernaut_reconnect` | |
| Discover which workflows can handle a situation | `kubernaut_discover_workflows` | |
| Select the workflow an agent session should run | `kubernaut_select_workflow` | |
| Present a workflow decision for approval | `kubernaut_present_decision` | |
| List available workflows | `kubernaut_list_workflows` | *(raw MCP bridge only)* |
| List alerts | `kubernaut_list_alerts` | |
| Read one alert in full | `kubernaut_get_alert_details` | *(agent/chat surface only; not on the raw MCP bridge)* |
| Ask the agent to investigate an alert | `kubernaut_investigate_alert` | *(agent/chat surface only; not on the raw MCP bridge)* |
| Run kubectl get against target clusters | `kubectl_get` | *(agent/chat surface only; not on the raw MCP bridge)* |
| Run kubectl list against target clusters | `kubectl_list` | *(agent/chat surface only; not on the raw MCP bridge)* |
| List Kubernetes events on target clusters | `kubectl_list_events` | *(agent/chat surface only; not on the raw MCP bridge)* |
| Read effectiveness metrics for a remediation or workflow | `kubernaut_get_effectiveness` | |
| Read the audit trail of a remediation | `kubernaut_get_audit_trail` | |
| List the fleet's registered target clusters | `list_clusters` | *(agent/chat surface only; not on the raw MCP bridge)* |

## Operator-rendered console roles

The operator renders three ClusterRoles
(unbound, prefixed with your CR's namespace):

| ClusterRole | Grants |
|---|---|
| `<ns>-console-access` | Passing the console login gate |
| `<ns>-console-reader` | Console reads: `kubernaut_read_policy_scope`, `kubernaut_list/get_managed_resource(s)` |
| `<ns>-console-inventory-reader` | Local-target `get`/`list` for the console inventory projection |

## Composing your own role

Want a single capability? Grant exactly its tool name:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: my-team-approver
rules:
  - apiGroups: ["kubernaut.ai"]
    resources: ["tools"]
    verbs: ["use"]
    resourceNames:
      - "kubernaut_approve"        # replace with the Tool column value
      - "kubernaut_list_approval_requests"
```

Bind it to your IdP group:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: my-team-approver-binding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: my-team-approver
subjects:
  - kind: Group
    name: my-team            # your OIDC group claim
    apiGroup: rbac.authorization.k8s.io
```

A binding grants nothing by itself — capabilities exist only where a role
enumerates them. Compose each role from exactly the capabilities its
users need (least privilege, FedRAMP AC-6).

## When access is denied

A missing grant looks like "login works, then every tool call silently
fails": check for `403`s from a real `SubjectAccessReview` denial,
not a login/redirect loop. See the
[interactive mode setup guide](../operations/deployment/INTERACTIVE_MODE_SETUP_GUIDE.md)
for the full roles-only model.
