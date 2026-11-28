<!-- GENERATED FILE: docs/user/ROLES_AND_CAPABILITIES.md -->
<!-- Do not edit by hand. Regenerate with: make docs-roles-matrix -->
<!-- Parity-enforced by UT-INFRA-RBAC-003 against LoadPersonaTools. -->

# Roles and capabilities: what do I need to do X?

Every action you take in Kubernaut — a chat tool call, a console read, a
raw MCP bridge call — is authorized as **you**, with a real Kubernetes
`SubjectAccessReview`: group `kubernaut.ai`, resource `tools`, verb `use`,
resourceName = the tool name from the matrix below. Access is
**deny-by-default**: you can do exactly what a ClusterRole bound to one of
your OIDC groups enumerates, and nothing more.


## Ready-made persona roles

These six example roles (from `test/fixtures/demo/rbac/persona-tool-roles.yaml`) cover the common personas. Bind one to your IdP group and every action marked with a check is authorized; anything unmarked is denied by default.

- **sre** — full operational persona: investigate, run, approve, and watch remediations end to end
- **ai-orchestrator** — autonomous agent persona: investigate and execute remediations, no approval authority
- **cicd** — pipeline persona: monitor remediations and agent sessions, nothing else
- **observability** — read-only persona: remediation status, workflow catalog, and effectiveness
- **l3-audit** — postmortem persona: remediation history, effectiveness, and audit trails
- **remediation-approver** — approval-gate persona: approve or reject remediation plans

## Action matrix

Find your action, then read down the column: any role with a check grants it. The *Tool* column is the `kubernaut.ai/tools` resourceName a role must enumerate (verb `use`) — copy it when composing your own role.

| Action | Tool | sre | ai-orchestrator | cicd | observability | l3-audit | remediation-approver |
|---|---|---|---|---|---|---|---|
| List remediation requests | `kubernaut_list_remediations` | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Read one remediation request in full | `kubernaut_get_remediation` | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Start a new remediation from a signal or finding | `kubernaut_remediate` | ✓ | ✓ |  |  |  |  |
| Check whether a remediation already exists before starting one | `kubernaut_check_existing_remediation` | ✓ | ✓ |  |  |  |  |
| Cancel a running remediation | `kubernaut_cancel_remediation` | ✓ |  |  |  |  |  |
| Read a remediation's execution history | `kubernaut_get_remediation_history` | ✓ |  |  |  | ✓ |  |
| Approve a remediation awaiting approval | `kubernaut_approve` | ✓ |  |  |  |  | ✓ |
| List approval requests waiting on you | `kubernaut_list_approval_requests` | ✓ | ✓ |  |  |  | ✓ |
| Read one approval request in full | `kubernaut_get_approval_request` | ✓ | ✓ |  |  |  | ✓ |
| Resolve an approval request without taking action | `kubernaut_complete_no_action` | ✓ |  |  |  |  |  |
| Follow a remediation's live progress | `kubernaut_watch` | ✓ | ✓ | ✓ | ✓ |  | ✓ |
| Wait for an agent session to finish | `kubernaut_await_session` | ✓ | ✓ | ✓ | ✓ |  | ✓ |
| Ask the agent to investigate an incident or finding | `kubernaut_investigate` | ✓ | ✓ |  |  |  |  |
| Send a message into an agent session | `kubernaut_message` | ✓ | ✓ |  |  |  |  |
| Complete an agent session | `kubernaut_complete` | ✓ | ✓ |  |  |  |  |
| Cancel an agent session | `kubernaut_cancel` | ✓ | ✓ |  |  |  |  |
| Read an agent session's status | `kubernaut_status` | ✓ | ✓ |  |  |  |  |
| Reconnect to a live agent session | `kubernaut_reconnect` | ✓ | ✓ |  |  |  |  |
| Discover which workflows can handle a situation | `kubernaut_discover_workflows` | ✓ | ✓ |  |  |  |  |
| Select the workflow an agent session should run | `kubernaut_select_workflow` | ✓ | ✓ |  |  |  |  |
| Present a workflow decision for approval | `kubernaut_present_decision` | ✓ | ✓ |  |  |  |  |
| List available workflows | `kubernaut_list_workflows` | ✓ |  |  | ✓ | ✓ |  |
| List alerts *(same name on chat/A2A and raw MCP surfaces)* | `kubernaut_list_alerts` | ✓ | ✓ |  |  |  |  |
| Read one alert in full *(chat/A2A only; not registered on the raw MCP bridge)* | `kubernaut_get_alert_details` | ✓ | ✓ |  |  |  |  |
| Ask the agent to investigate an alert | `kubernaut_investigate_alert` | ✓ | ✓ |  |  |  |  |
| Run kubectl get against target clusters | `kubectl_get` | ✓ | ✓ |  |  |  |  |
| Run kubectl list against target clusters | `kubectl_list` | ✓ | ✓ |  |  |  |  |
| List Kubernetes events on target clusters | `kubectl_list_events` | ✓ | ✓ |  |  |  |  |
| Read effectiveness metrics for a remediation or workflow | `kubernaut_get_effectiveness` | ✓ |  |  | ✓ | ✓ |  |
| Read the audit trail of a remediation | `kubernaut_get_audit_trail` | ✓ |  |  |  | ✓ |  |
| List the fleet's registered target clusters | `list_clusters` | ✓ | ✓ |  |  |  |  |

## Operator-rendered console roles

Besides the persona roles above, the operator renders three ClusterRoles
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
enumerates them. The ready-made bundles in
`test/fixtures/demo/rbac/` show full examples.

## When access is denied

A missing grant looks like "login works, then every tool call silently
fails": check for `403`s from a real `SubjectAccessReview` denial,
not a login/redirect loop. See the
[interactive mode setup guide](../operations/deployment/INTERACTIVE_MODE_SETUP_GUIDE.md)
for the full roles-only model.
