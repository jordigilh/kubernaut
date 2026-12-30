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

## Focus areas

Grant **focus areas**, not individual tools: the tools inside an area are used together, and granting an area always covers its operation completely. Each area lists its `kubernaut.ai/tools` resourceNames (verb `use`) and a ready-to-paste resourceNames block for your ClusterRole. Combine areas per team as you see fit -- and nothing more.

### Remediation tracking

Follow remediations from request to result without touching them.

| Action | Tool | Surfaces |
|---|---|---|
| List remediation requests | `kubernaut_list_remediations` | |
| Read one remediation request in full | `kubernaut_get_remediation` | |
| Follow a remediation's live progress | `kubernaut_watch` | |
| Wait for an agent session to become ready | `kubernaut_await_session` | |
| Read a remediation's execution history | `kubernaut_get_remediation_history` | |
| List remediation cases (console read) | `kubernaut_list_remediation_cases` | *(console read adapter only)* |
| Read one remediation case and its workspace relationship (console read) | `kubernaut_get_remediation_case` | *(console read adapter only)* |

Grant this area:

```yaml
resourceNames:
  - "kubernaut_list_remediations"
  - "kubernaut_get_remediation"
  - "kubernaut_watch"
  - "kubernaut_await_session"
  - "kubernaut_get_remediation_history"
  - "kubernaut_list_remediation_cases"
  - "kubernaut_get_remediation_case"
```

### Remediation execution

Start and stop remediations, e.g. from a pipeline or automation.

| Action | Tool | Surfaces |
|---|---|---|
| Check whether a remediation already exists before starting one | `kubernaut_check_existing_remediation` | *(agent/chat surface only; not on the raw MCP bridge)* |
| Start a new remediation from a signal or finding | `kubernaut_remediate` | *(agent/chat surface only; not on the raw MCP bridge)* |
| Cancel a running remediation | `kubernaut_cancel_remediation` | |

Grant this area:

```yaml
resourceNames:
  - "kubernaut_check_existing_remediation"
  - "kubernaut_remediate"
  - "kubernaut_cancel_remediation"
```

### Approval gate

Decide remediation plans awaiting human approval. Granted together: an approver always needs the full triad.

| Action | Tool | Surfaces |
|---|---|---|
| Approve a remediation awaiting approval | `kubernaut_approve` | |
| List approval requests waiting on you | `kubernaut_list_approval_requests` | |
| Read one approval request in full | `kubernaut_get_approval_request` | |
| Read the typed, redacted audit evidence behind an approval request (paged) | `kubernaut_list_approval_request_evidence` | |

Grant this area:

```yaml
resourceNames:
  - "kubernaut_approve"
  - "kubernaut_list_approval_requests"
  - "kubernaut_get_approval_request"
  - "kubernaut_list_approval_request_evidence"
```

### Agent-driven investigation

Run interactive investigations end to end: start one, drive the agent, pick and present the workflow, close the session.

| Action | Tool | Surfaces |
|---|---|---|
| Ask the agent to investigate an incident or finding | `kubernaut_investigate` | |
| Discover which workflows can handle a situation | `kubernaut_discover_workflows` | |
| Select the workflow an agent session should run | `kubernaut_select_workflow` | |
| Present a workflow decision for approval | `kubernaut_present_decision` | |
| Send a message into an agent session | `kubernaut_message` | |
| Read an agent session's status | `kubernaut_status` | |
| Complete an agent session | `kubernaut_complete` | |
| Cancel an agent session | `kubernaut_cancel` | |
| Reconnect to a live agent session | `kubernaut_reconnect` | |
| Complete an investigation without selecting a workflow -- dismiss or escalate to a human team | `kubernaut_complete_no_action` | *(raw MCP bridge only)* |
| Read an agent session's transcript (console read) | `kubernaut_get_session_transcript` | *(console read adapter only)* |

Grant this area:

```yaml
resourceNames:
  - "kubernaut_investigate"
  - "kubernaut_discover_workflows"
  - "kubernaut_select_workflow"
  - "kubernaut_present_decision"
  - "kubernaut_message"
  - "kubernaut_status"
  - "kubernaut_complete"
  - "kubernaut_cancel"
  - "kubernaut_reconnect"
  - "kubernaut_complete_no_action"
  - "kubernaut_get_session_transcript"
```

### Review and audit

Read-only postmortem and compliance access: workflow catalog, effectiveness metrics, audit trails.

| Action | Tool | Surfaces |
|---|---|---|
| List available workflows | `kubernaut_list_workflows` | *(raw MCP bridge and the console read adapter)* |
| Read one workflow's definition at an exact version | `kubernaut_get_workflow` | *(console read adapter only)* |
| Read effectiveness metrics for a remediation or workflow | `kubernaut_get_effectiveness` | |
| Read the audit trail of a remediation | `kubernaut_get_audit_trail` | *(also on the console read adapter)* |
| Ask a terminal remediation a follow-up question from recorded context (#2884) | `kubernaut_followup_query` | *(raw MCP bridge only)* |
| List audit-reconstructed execution history for remediations (console read) | `kubernaut_list_workflow_execution_history` | *(console read adapter only)* |
| Read one audit-reconstructed execution history record (console read) | `kubernaut_get_workflow_execution_history` | *(console read adapter only)* |

Grant this area:

```yaml
resourceNames:
  - "kubernaut_list_workflows"
  - "kubernaut_get_workflow"
  - "kubernaut_get_effectiveness"
  - "kubernaut_get_audit_trail"
  - "kubernaut_followup_query"
  - "kubernaut_list_workflow_execution_history"
  - "kubernaut_get_workflow_execution_history"
```

### Execution visibility

Read live workflow executions as they run. Deliberately separate from the audit-reconstructed history above: a live-only grant never widens a reconstruction read and vice versa.

| Action | Tool | Surfaces |
|---|---|---|
| List live workflow executions (console read) | `kubernaut_list_workflow_executions` | *(console read adapter only)* |
| Read one live workflow execution and its verification subresource (console read) | `kubernaut_get_workflow_execution` | *(console read adapter only)* |

Grant this area:

```yaml
resourceNames:
  - "kubernaut_list_workflow_executions"
  - "kubernaut_get_workflow_execution"
```

### Alert triage

Triage firing alerts and hand them to an investigation.

| Action | Tool | Surfaces |
|---|---|---|
| List alerts | `kubernaut_list_alerts` | |
| Read one alert in full | `kubernaut_get_alert_details` | *(agent/chat surface only; not on the raw MCP bridge)* |
| Ask the agent to investigate an alert | `kubernaut_investigate_alert` | *(agent/chat surface only; not on the raw MCP bridge)* |

Grant this area:

```yaml
resourceNames:
  - "kubernaut_list_alerts"
  - "kubernaut_get_alert_details"
  - "kubernaut_investigate_alert"
```

### Policy and inventory read

Read-only console projection of resolved policy context, policy scope, managed resources, and fleet cluster identity.

| Action | Tool | Surfaces |
|---|---|---|
| Read the resolved policy context for a target (console read) | `kubernaut_read_policy_context` | *(console read adapter only)* |
| Read the policy scope projection for a target (console read) | `kubernaut_read_policy_scope` | *(console read adapter only)* |
| List managed resources (console read) | `kubernaut_list_managed_resources` | *(console read adapter only)* |
| Read one managed resource in full (console read) | `kubernaut_get_managed_resource` | *(console read adapter only)* |
| List fleet clusters (console read) | `kubernaut_list_fleet_clusters` | *(console read adapter only)* |
| Read one fleet cluster's identity and classification (console read) | `kubernaut_get_fleet_cluster` | *(console read adapter only)* |

Grant this area:

```yaml
resourceNames:
  - "kubernaut_read_policy_context"
  - "kubernaut_read_policy_scope"
  - "kubernaut_list_managed_resources"
  - "kubernaut_get_managed_resource"
  - "kubernaut_list_fleet_clusters"
  - "kubernaut_get_fleet_cluster"
```

### Agent-internal tools

The AF agent has internal instruments for minimal triage during an
investigation -- read-only kubectl operations (`kubectl_get`, `kubectl_list`, `kubectl_list_events`) and fleet cluster discovery (`list_clusters`), executed with the API Frontend's own ServiceAccount. These are **not grantable capabilities**: Kubernaut is not a frontend to Kubernetes. A third party or agent that wants to triage on its own uses its own mechanisms at its disposal. Authorizing an investigation (`kubernaut_investigate` in the Agent-driven investigation area) authorizes the agent's evidence gathering as a whole.


## Operator-rendered console roles

The operator renders three ClusterRoles (unbound, fixed names —
kubernaut-operator#691, implemented in #694):

| ClusterRole | Grants |
|---|---|
| `kubernaut-console-access` | Passing the console login gate |
| `kubernaut-console-reader` | Console reads: `kubernaut_read_policy_scope`, `kubernaut_list_managed_resources`, `kubernaut_get_managed_resource`, `kubernaut_read_policy_context`, `kubernaut_list_fleet_clusters`, `kubernaut_get_fleet_cluster`, `kubernaut_list_workflows`, `kubernaut_get_workflow`, `kubernaut_list_remediation_cases`, `kubernaut_get_remediation_case` (verified against the operator's rendered `ConsoleReaderClusterRole`) |
| `kubernaut-console-inventory-reader` | Local-target `get`/`list` for the console inventory projection |

The two remediation-case capabilities (Issue #2757) are console SAR
capabilities, not agent tools: `kubernaut_list_remediation_cases`
authorizes the case list read and `kubernaut_get_remediation_case`
authorizes the exact case read and its workspace-relationship
subresource. The operator's rendered `kubernaut-console-reader`
ClusterRole has carried both resourceNames since kubernaut-operator
#706; an operator release older than that renders the role without
them, in which case grant them manually with a ClusterRole whose
single rule is `kubernaut.ai` / `tools` / `use` with both
capability names in resourceNames (deny-by-default without it — the
documented default). Like every console read capability they use the
`kubernaut.ai` / `tools` / `use` / resourceName SAR shape.

The two audit-reconstructed execution-history capabilities (Issue #2837)
are likewise console SAR capabilities, not agent tools: `kubernaut_list_workflow_execution_history`
authorizes the reconstruction list read and `kubernaut_get_workflow_execution_history`
authorizes the exact reconstruction read. They are deliberately distinct
from the live execution-read capabilities (`kubernaut_list_workflow_executions` /
`kubernaut_get_workflow_execution`, Issue #2766): a live-only grant must
never widen a reconstruction read and vice versa. No operator-rendered
role carries them today (the only ClusterRole that does, a test-only
e2e-harness role named `kubernaut-console-execution-history-reader`, exists in
tests only); unless/until the operator adds them, grant them manually
with a ClusterRole whose single rule is `kubernaut.ai` / `tools` /
`use` with both capability names in resourceNames (deny-by-default
without it — the documented default).

The two live execution-read capabilities (Issue #2766) are likewise
console SAR capabilities, not agent tools: `kubernaut_list_workflow_executions`
authorizes the live execution list read and `kubernaut_get_workflow_execution`
authorizes the exact execution read and its verification subresource.
They stay deliberately distinct from the audit-reconstructed history
pair above: a live-only grant must never widen a reconstruction read
and vice versa. No operator-rendered role carries them today (the only
ClusterRole that does, a test-only e2e-harness role named `kubernaut-console-execution-reader`,
exists in tests only); unless/until the operator adds them, grant them
manually with a ClusterRole whose single rule is `kubernaut.ai` / `tools` /
`use` with both capability names in resourceNames (deny-by-default
without it — the documented default).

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
