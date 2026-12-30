/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package rbacdocs

import (
	"fmt"
	"sort"
	"strings"
)

// ToolAction maps one authorizable tool to the plain-language user
// action it grants. Tool is the kubernaut.ai/tools resourceName checked
// by SubjectAccessReview (verb "use"); the surfaces each tool is
// registered on are derived from the production registries by
// ProductionAuthorizableTools, not hand-written here.
type ToolAction struct {
	Tool   string
	Action string
}

// FocusArea is a capability bundle: the grant unit of the user-facing
// roles documentation. Tools inside one area are granted together -- a
// user who can approve always needs the approval triad, an investigator
// always needs the session tools -- so the deployer grants areas, not
// individual tools, and never under-grants an operation. Areas are
// capability bundles only: no bindings, groups, or personas.
type FocusArea struct {
	Name        string
	Description string
	Tools       []ToolAction
}

// FocusAreaCatalog partitions the production tool registry into the
// focus areas a deployer grants. UT-INFRA-RBAC-003 fails when the
// catalog and the production registry diverge in either direction.
var FocusAreaCatalog = []FocusArea{
	{
		Name:        "Remediation tracking",
		Description: "Follow remediations from request to result without touching them.",
		Tools: []ToolAction{
			{Tool: "kubernaut_list_remediations", Action: "List remediation requests"},
			{Tool: "kubernaut_get_remediation", Action: "Read one remediation request in full"},
			{Tool: "kubernaut_watch", Action: "Follow a remediation's live progress"},
			{Tool: "kubernaut_await_session", Action: "Wait for an agent session to become ready"},
			{Tool: "kubernaut_get_remediation_history", Action: "Read a remediation's execution history"},
			// Console read adapter capabilities (DD-TEST-023): grantable
			// console SAR capabilities alongside their agent-tool siblings.
			{Tool: "kubernaut_list_remediation_cases", Action: "List remediation cases (console read)"},
			{Tool: "kubernaut_get_remediation_case", Action: "Read one remediation case and its workspace relationship (console read)"},
		},
	},
	{
		Name:        "Remediation execution",
		Description: "Start and stop remediations, e.g. from a pipeline or automation.",
		Tools: []ToolAction{
			{Tool: "kubernaut_check_existing_remediation", Action: "Check whether a remediation already exists before starting one"},
			{Tool: "kubernaut_remediate", Action: "Start a new remediation from a signal or finding"},
			{Tool: "kubernaut_cancel_remediation", Action: "Cancel a running remediation"},
		},
	},
	{
		Name:        "Approval gate",
		Description: "Decide remediation plans awaiting human approval. Granted together: an approver always needs the full triad.",
		Tools: []ToolAction{
			{Tool: "kubernaut_approve", Action: "Approve a remediation awaiting approval"},
			{Tool: "kubernaut_list_approval_requests", Action: "List approval requests waiting on you"},
			{Tool: "kubernaut_get_approval_request", Action: "Read one approval request in full"},
			{Tool: "kubernaut_list_approval_request_evidence", Action: "Read the typed, redacted audit evidence behind an approval request (paged)"},
		},
	},
	{
		Name:        "Agent-driven investigation",
		Description: "Run interactive investigations end to end: start one, drive the agent, pick and present the workflow, close the session.",
		Tools: []ToolAction{
			{Tool: "kubernaut_investigate", Action: "Ask the agent to investigate an incident or finding"},
			{Tool: "kubernaut_discover_workflows", Action: "Discover which workflows can handle a situation"},
			{Tool: "kubernaut_select_workflow", Action: "Select the workflow an agent session should run"},
			{Tool: "kubernaut_present_decision", Action: "Present a workflow decision for approval"},
			{Tool: "kubernaut_message", Action: "Send a message into an agent session"},
			{Tool: "kubernaut_status", Action: "Read an agent session's status"},
			{Tool: "kubernaut_complete", Action: "Complete an agent session"},
			{Tool: "kubernaut_cancel", Action: "Cancel an agent session"},
			{Tool: "kubernaut_reconnect", Action: "Reconnect to a live agent session"},
			{Tool: "kubernaut_complete_no_action", Action: "Complete an investigation without selecting a workflow -- dismiss or escalate to a human team"},
			// Session transcript read (console read adapter, DD-TEST-023):
			// narrow capability SAR plus session ownership on top.
			{Tool: "kubernaut_get_session_transcript", Action: "Read an agent session's transcript (console read)"},
		},
	},
	{
		Name:        "Review and audit",
		Description: "Read-only postmortem and compliance access: workflow catalog, effectiveness metrics, audit trails.",
		Tools: []ToolAction{
			{Tool: "kubernaut_list_workflows", Action: "List available workflows"},
			{Tool: "kubernaut_get_workflow", Action: "Read one workflow's definition at an exact version"},
			{Tool: "kubernaut_get_effectiveness", Action: "Read effectiveness metrics for a remediation or workflow"},
			{Tool: "kubernaut_get_audit_trail", Action: "Read the audit trail of a remediation"},
			{Tool: "kubernaut_followup_query", Action: "Ask a terminal remediation a follow-up question from recorded context (#2884)"},
			// Audit-reconstructed execution history (console read
			// adapter, DD-TEST-023): deliberately distinct from the
			// live execution-read pair below.
			{Tool: "kubernaut_list_workflow_execution_history", Action: "List audit-reconstructed execution history for remediations (console read)"},
			{Tool: "kubernaut_get_workflow_execution_history", Action: "Read one audit-reconstructed execution history record (console read)"},
		},
	},
	{
		Name:        "Execution visibility",
		Description: "Read live workflow executions as they run. Deliberately separate from the audit-reconstructed history above: a live-only grant never widens a reconstruction read and vice versa.",
		Tools: []ToolAction{
			// Live execution read (console read adapter, DD-TEST-023).
			{Tool: "kubernaut_list_workflow_executions", Action: "List live workflow executions (console read)"},
			{Tool: "kubernaut_get_workflow_execution", Action: "Read one live workflow execution and its verification subresource (console read)"},
		},
	},
	{
		Name:        "Alert triage",
		Description: "Triage firing alerts and hand them to an investigation.",
		Tools: []ToolAction{
			{Tool: "kubernaut_list_alerts", Action: "List alerts"},
			{Tool: "kubernaut_get_alert_details", Action: "Read one alert in full"},
			{Tool: "kubernaut_investigate_alert", Action: "Ask the agent to investigate an alert"},
		},
	},
	{
		Name:        "Policy and inventory read",
		Description: "Read-only console projection of resolved policy context, policy scope, managed resources, and fleet cluster identity.",
		Tools: []ToolAction{
			// Policy/inventory read adapter (DD-AF-018, DD-TEST-023).
			{Tool: "kubernaut_read_policy_context", Action: "Read the resolved policy context for a target (console read)"},
			{Tool: "kubernaut_read_policy_scope", Action: "Read the policy scope projection for a target (console read)"},
			{Tool: "kubernaut_list_managed_resources", Action: "List managed resources (console read)"},
			{Tool: "kubernaut_get_managed_resource", Action: "Read one managed resource in full (console read)"},
			// Fleet cluster identity/classification read (console read
			// adapter, DD-AF-020/first implementation, DD-TEST-023).
			{Tool: "kubernaut_list_fleet_clusters", Action: "List fleet clusters (console read)"},
			{Tool: "kubernaut_get_fleet_cluster", Action: "Read one fleet cluster's identity and classification (console read)"},
		},
	},
}

// internalTools are the AF agent's own instruments: registered on the
// agent surface for minimal triage during investigations, but NOT part
// of Kubernaut's grantable surface. Kubernaut is not a frontend to
// Kubernetes -- a third party that wants to triage on its own uses its
// own mechanisms. The RBAC-guard exemption that makes them truly
// internal is tracked in issue #2734; they are excluded from the
// grantable catalog either way.
var internalTools = map[string]bool{
	"kubectl_get":         true,
	"kubectl_list":        true,
	"kubectl_list_events": true,
	"list_clusters":       true,
}

// surfaceLabel renders the surfaces a tool is registered on in user
// terms: "both" needs no note; agent-only, MCP-only, and
// console-read-only tools carry a surface qualifier so users know where
// the capability is usable.
func surfaceLabel(surfaces []string) string {
	hasAgent, hasMCP, hasConsoleRead := false, false, false
	for _, surface := range surfaces {
		switch surface {
		case surfaceAgent:
			hasAgent = true
		case surfaceMCP:
			hasMCP = true
		case surfaceConsoleRead:
			hasConsoleRead = true
		}
	}
	switch {
	case hasAgent && hasMCP:
		if hasConsoleRead {
			return " *(also on the console read adapter)*"
		}
		return ""
	case hasAgent:
		if hasConsoleRead {
			return " *(agent/chat and console read adapter; not on the raw MCP bridge)*"
		}
		return " *(agent/chat surface only; not on the raw MCP bridge)*"
	case hasMCP:
		label := " *(raw MCP bridge"
		if hasConsoleRead {
			label += " and the console read adapter"
		} else {
			label += " only"
		}
		return label + ")*"
	case hasConsoleRead:
		return " *(console read adapter only)*"
	default:
		return " *(unregistered)*"
	}
}

// RenderRolesCapabilityMatrix renders the complete user-facing roles
// reference from the production tool registry
// (ProductionAuthorizableTools). The committed
// docs/user/ROLES_AND_CAPABILITIES.md must byte-for-byte equal this output
// (UT-INFRA-RBAC-003); regenerate with `make docs-roles-matrix`.
//
// The doc is deliberately role-agnostic: role composition is the
// deployer's bespoke configuration and out of Kubernaut's scope, so no
// example roles, personas, or group bindings appear in it.
func RenderRolesCapabilityMatrix(registry map[string][]string) (string, error) {
	if len(registry) == 0 {
		return "", fmt.Errorf("production tool registry is empty; refusing to render a vacuous roles matrix")
	}
	// The focus areas must partition the production registry exactly:
	// every registered tool appears in exactly one area (so granting
	// areas never under-covers an operation), and no area lists a tool
	// nothing serves (so the doc never promises a dead capability).
	seen := make(map[string]string, len(registry))
	for _, area := range FocusAreaCatalog {
		for _, entry := range area.Tools {
			if prev, dup := seen[entry.Tool]; dup {
				return "", fmt.Errorf("tool %q appears in both %q and %q; focus areas must partition the registry", entry.Tool, prev, area.Name)
			}
			if _, ok := registry[entry.Tool]; !ok {
				return "", fmt.Errorf("focus area %q lists tool %q which no production surface registers", area.Name, entry.Tool)
			}
			seen[entry.Tool] = area.Name
		}
	}
	for name := range registry {
		if _, ok := seen[name]; !ok && !internalTools[name] {
			return "", fmt.Errorf("production tool %q is neither in a focus area nor in internalTools; classify it", name)
		}
	}
	for name := range internalTools {
		if _, ok := registry[name]; !ok {
			return "", fmt.Errorf("internal tool %q is no longer registered by any production surface; remove it from internalTools", name)
		}
	}

	var b strings.Builder
	b.WriteString(docHeader)

	b.WriteString("\n## Focus areas\n\n")
	b.WriteString("Grant **focus areas**, not individual tools: the tools inside an area are ")
	b.WriteString("used together, and granting an area always covers its operation completely. ")
	b.WriteString("Each area lists its `kubernaut.ai/tools` resourceNames (verb `use`) and a ")
	b.WriteString("ready-to-paste resourceNames block for your ClusterRole. Combine areas per ")
	b.WriteString("team as you see fit -- and nothing more.\n\n")

	for _, area := range FocusAreaCatalog {
		fmt.Fprintf(&b, "### %s\n\n%s\n\n", area.Name, area.Description)
		b.WriteString("| Action | Tool | Surfaces |\n")
		b.WriteString("|---|---|---|\n")
		for _, entry := range area.Tools {
			fmt.Fprintf(&b, "| %s | `%s` |%s |\n", entry.Action, entry.Tool, surfaceLabel(registry[entry.Tool]))
		}
		b.WriteString("\nGrant this area:\n\n```yaml\nresourceNames:\n")
		for _, entry := range area.Tools {
			fmt.Fprintf(&b, "  - %q\n", entry.Tool)
		}
		b.WriteString("```\n\n")
	}

	b.WriteString(internalToolsNote)
	b.WriteString(docFooter)
	return b.String(), nil
}

// internalToolsNote documents the agent-internal instruments excluded
// from the grantable surface.
const internalToolsNote = `### Agent-internal tools

The AF agent has internal instruments for minimal triage during an
investigation -- read-only kubectl operations (` + "`kubectl_get`" + `, ` + "`kubectl_list`" + `, ` + "`kubectl_list_events`" + `) and fleet cluster discovery (` + "`list_clusters`" + `), executed with the API Frontend's own ServiceAccount. These are **not grantable capabilities**: Kubernaut is not a frontend to Kubernetes. A third party or agent that wants to triage on its own uses its own mechanisms at its disposal. Authorizing an investigation (` + "`kubernaut_investigate`" + ` in the Agent-driven investigation area) authorizes the agent's evidence gathering as a whole.

`

// sortedRegistryNames returns the registry's tool names in stable order
// (used by the parity spec's diagnostics).
func sortedRegistryNames(registry map[string][]string) []string {
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

const docHeader = `<!-- GENERATED FILE: docs/user/ROLES_AND_CAPABILITIES.md -->
<!-- Do not edit by hand. Regenerate with: make docs-roles-matrix -->
<!-- Parity-enforced by UT-INFRA-RBAC-003 against the production tool registry. -->

# Roles and capabilities: what do I need to do X?

Every action you take in Kubernaut — a chat tool call, a console read, a
raw MCP bridge call — is authorized as **you**, with a real Kubernetes
` + "`SubjectAccessReview`" + `: group ` + "`kubernaut.ai`" + `, resource ` + "`tools`" + `, verb ` + "`use`" + `,
resourceName = the tool name from the catalog below. Access is
**deny-by-default**: you can do exactly what a ClusterRole bound to one of
your OIDC groups enumerates, and nothing more.
`

const docFooter = `
## Operator-rendered console roles

The operator renders three ClusterRoles (unbound, fixed names —
kubernaut-operator#691, implemented in #694):

| ClusterRole | Grants |
|---|---|
| ` + "`kubernaut-console-access`" + ` | Passing the console login gate |
| ` + "`kubernaut-console-reader`" + ` | Console reads: ` + "`kubernaut_read_policy_scope`" + `, ` + "`kubernaut_list_managed_resources`" + `, ` + "`kubernaut_get_managed_resource`" + `, ` + "`kubernaut_read_policy_context`" + `, ` + "`kubernaut_list_fleet_clusters`" + `, ` + "`kubernaut_get_fleet_cluster`" + `, ` + "`kubernaut_list_workflows`" + `, ` + "`kubernaut_get_workflow`" + `, ` + "`kubernaut_list_remediation_cases`" + `, ` + "`kubernaut_get_remediation_case`" + ` (verified against the operator's rendered ` + "`ConsoleReaderClusterRole`" + `) |
| ` + "`kubernaut-console-inventory-reader`" + ` | Local-target ` + "`get`" + `/` + "`list`" + ` for the console inventory projection |

The two remediation-case capabilities (Issue #2757) are console SAR
capabilities, not agent tools: ` + "`kubernaut_list_remediation_cases`" + `
authorizes the case list read and ` + "`kubernaut_get_remediation_case`" + `
authorizes the exact case read and its workspace-relationship
subresource. The operator's rendered ` + "`kubernaut-console-reader`" + `
ClusterRole has carried both resourceNames since kubernaut-operator
#706; an operator release older than that renders the role without
them, in which case grant them manually with a ClusterRole whose
single rule is ` + "`kubernaut.ai`" + ` / ` + "`tools`" + ` / ` + "`use`" + ` with both
capability names in resourceNames (deny-by-default without it — the
documented default). Like every console read capability they use the
` + "`kubernaut.ai`" + ` / ` + "`tools`" + ` / ` + "`use`" + ` / resourceName SAR shape.

The two audit-reconstructed execution-history capabilities (Issue #2837)
are likewise console SAR capabilities, not agent tools: ` + "`kubernaut_list_workflow_execution_history`" + `
authorizes the reconstruction list read and ` + "`kubernaut_get_workflow_execution_history`" + `
authorizes the exact reconstruction read. They are deliberately distinct
from the live execution-read capabilities (` + "`kubernaut_list_workflow_executions`" + ` /
` + "`kubernaut_get_workflow_execution`" + `, Issue #2766): a live-only grant must
never widen a reconstruction read and vice versa. No operator-rendered
role carries them today (the only ClusterRole that does, a test-only
e2e-harness role named ` + "`kubernaut-console-execution-history-reader`" + `, exists in
tests only); unless/until the operator adds them, grant them manually
with a ClusterRole whose single rule is ` + "`kubernaut.ai`" + ` / ` + "`tools`" + ` /
` + "`use`" + ` with both capability names in resourceNames (deny-by-default
without it — the documented default).

The two live execution-read capabilities (Issue #2766) are likewise
console SAR capabilities, not agent tools: ` + "`kubernaut_list_workflow_executions`" + `
authorizes the live execution list read and ` + "`kubernaut_get_workflow_execution`" + `
authorizes the exact execution read and its verification subresource.
They stay deliberately distinct from the audit-reconstructed history
pair above: a live-only grant must never widen a reconstruction read
and vice versa. No operator-rendered role carries them today (the only
ClusterRole that does, a test-only e2e-harness role named ` + "`kubernaut-console-execution-reader`" + `,
exists in tests only); unless/until the operator adds them, grant them
manually with a ClusterRole whose single rule is ` + "`kubernaut.ai`" + ` / ` + "`tools`" + ` /
` + "`use`" + ` with both capability names in resourceNames (deny-by-default
without it — the documented default).

## Composing your own role

Want a single capability? Grant exactly its tool name:

` + "```yaml" + `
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
` + "```" + `

Bind it to your IdP group:

` + "```yaml" + `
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
` + "```" + `

A binding grants nothing by itself — capabilities exist only where a role
enumerates them. Compose each role from exactly the capabilities its
users need (least privilege, FedRAMP AC-6).

## When access is denied

A missing grant looks like "login works, then every tool call silently
fails": check for ` + "`403`" + `s from a real ` + "`SubjectAccessReview`" + ` denial,
not a login/redirect loop. See the
[interactive mode setup guide](../operations/deployment/INTERACTIVE_MODE_SETUP_GUIDE.md)
for the full roles-only model.
`
