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

package infrastructure

import (
	"fmt"
	"strings"
)

// ToolAction maps one authorizable tool to the plain-language user action
// it grants, for the user-facing roles reference
// (docs/user/ROLES_AND_CAPABILITIES). Tool is the kubernaut.ai/tools
// resourceName checked by SubjectAccessReview (verb "use"); SurfaceNote
// records surface constraints (chat/A2A vs raw MCP).
type ToolAction struct {
	Tool        string
	Action      string
	SurfaceNote string
}

// ToolActionCatalog is the ordered, plain-language action catalog for the
// persona tool contract (LoadPersonaTools). UT-INFRA-RBAC-003 fails when a
// persona tool is missing from this catalog or a catalog entry is granted
// by no persona.
var ToolActionCatalog = []ToolAction{
	// Remediations
	{Tool: "kubernaut_list_remediations", Action: "List remediation requests"},
	{Tool: "kubernaut_get_remediation", Action: "Read one remediation request in full"},
	{Tool: "kubernaut_remediate", Action: "Start a new remediation from a signal or finding"},
	{Tool: "kubernaut_check_existing_remediation", Action: "Check whether a remediation already exists before starting one"},
	{Tool: "kubernaut_cancel_remediation", Action: "Cancel a running remediation"},
	{Tool: "kubernaut_get_remediation_history", Action: "Read a remediation's execution history"},
	// Approvals
	{Tool: "kubernaut_approve", Action: "Approve a remediation awaiting approval"},
	{Tool: "kubernaut_list_approval_requests", Action: "List approval requests waiting on you"},
	{Tool: "kubernaut_get_approval_request", Action: "Read one approval request in full"},
	{Tool: "kubernaut_complete_no_action", Action: "Resolve an approval request without taking action"},
	// Chat / A2A session
	{Tool: "kubernaut_watch", Action: "Follow a remediation's live progress"},
	{Tool: "kubernaut_await_session", Action: "Wait for an agent session to finish"},
	{Tool: "kubernaut_investigate", Action: "Ask the agent to investigate an incident or finding"},
	{Tool: "kubernaut_message", Action: "Send a message into an agent session"},
	{Tool: "kubernaut_complete", Action: "Complete an agent session"},
	{Tool: "kubernaut_cancel", Action: "Cancel an agent session"},
	{Tool: "kubernaut_status", Action: "Read an agent session's status"},
	{Tool: "kubernaut_reconnect", Action: "Reconnect to a live agent session"},
	// Workflows
	{Tool: "kubernaut_discover_workflows", Action: "Discover which workflows can handle a situation"},
	{Tool: "kubernaut_select_workflow", Action: "Select the workflow an agent session should run"},
	{Tool: "kubernaut_present_decision", Action: "Present a workflow decision for approval"},
	{Tool: "kubernaut_list_workflows", Action: "List available workflows"},
	// Alerts
	{Tool: "kubernaut_list_alerts", Action: "List alerts", SurfaceNote: "same name on chat/A2A and raw MCP surfaces"},
	{Tool: "kubernaut_get_alert_details", Action: "Read one alert in full", SurfaceNote: "chat/A2A only; not registered on the raw MCP bridge"},
	{Tool: "kubernaut_investigate_alert", Action: "Ask the agent to investigate an alert"},
	// Read-only cluster access
	{Tool: "kubectl_get", Action: "Run kubectl get against target clusters"},
	{Tool: "kubectl_list", Action: "Run kubectl list against target clusters"},
	{Tool: "kubectl_list_events", Action: "List Kubernetes events on target clusters"},
	// Effectiveness and audit
	{Tool: "kubernaut_get_effectiveness", Action: "Read effectiveness metrics for a remediation or workflow"},
	{Tool: "kubernaut_get_audit_trail", Action: "Read the audit trail of a remediation"},
	// Fleet
	{Tool: "list_clusters", Action: "List the fleet's registered target clusters"},
}

// RenderRolesCapabilityMatrix renders the complete user-facing roles
// reference from the persona tool contract. The committed
// docs/user/ROLES_AND_CAPABILITIES.md must byte-for-byte equal this output
// (UT-INFRA-RBAC-003); regenerate with `make docs-roles-matrix`.
func RenderRolesCapabilityMatrix(personas map[string][]string) (string, error) {
	if len(personas) == 0 {
		return "", fmt.Errorf("persona tool contract is empty; refusing to render a vacuous roles matrix")
	}
	// The persona tool contract is the anti-drift source of truth for
	// which tools exist, but the rendered user doc is deliberately
	// role-agnostic: role composition is the deployer's bespoke
	// configuration and out of Kubernaut's scope, so no example roles,
	// personas, or group bindings appear in the documentation.
	grantedTools := make(map[string]bool)
	for _, tools := range personas {
		for _, tool := range tools {
			grantedTools[tool] = true
		}
	}
	for _, entry := range ToolActionCatalog {
		if !grantedTools[entry.Tool] {
			return "", fmt.Errorf("catalog tool %q is granted by no contract persona; the action table would list a capability nothing registers", entry.Tool)
		}
	}

	var b strings.Builder
	b.WriteString(docHeader)

	b.WriteString("\n## Action catalog\n\n")
	b.WriteString("Find your action; the *Tool* column is the `kubernaut.ai/tools` ")
	b.WriteString("resourceName your ClusterRole must enumerate (verb `use`). ")
	b.WriteString("Role composition and bindings are yours: grant exactly the ")
	b.WriteString("capabilities each team needs, and nothing more.\n\n")
	b.WriteString("| Action | Tool |\n")
	b.WriteString("|---|---|\n")
	for _, entry := range ToolActionCatalog {
		fmt.Fprintf(&b, "| %s | `%s` |\n", entry.label(), entry.Tool)
	}

	b.WriteString(docFooter)
	return b.String(), nil
}

// label renders the catalog entry's action with its optional surface note.
func (e ToolAction) label() string {
	if e.SurfaceNote == "" {
		return e.Action
	}
	return e.Action + " *(" + e.SurfaceNote + ")*"
}

const docHeader = `<!-- GENERATED FILE: docs/user/ROLES_AND_CAPABILITIES.md -->
<!-- Do not edit by hand. Regenerate with: make docs-roles-matrix -->
<!-- Parity-enforced by UT-INFRA-RBAC-003 against the tool contract. -->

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

The operator renders three ClusterRoles
(unbound, prefixed with your CR's namespace):

| ClusterRole | Grants |
|---|---|
| ` + "`<ns>-console-access`" + ` | Passing the console login gate |
| ` + "`<ns>-console-reader`" + ` | Console reads: ` + "`kubernaut_read_policy_scope`" + `, ` + "`kubernaut_list/get_managed_resource(s)`" + ` |
| ` + "`<ns>-console-inventory-reader`" + ` | Local-target ` + "`get`" + `/` + "`list`" + ` for the console inventory projection |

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
      - "kubernaut_list_approval_requests"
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
