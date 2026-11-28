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
	"sort"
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

// personaSummaries are the one-line descriptions shown above the matrix.
var personaSummaries = map[string]string{
	"sre":                 "full operational persona: investigate, run, approve, and watch remediations end to end",
	"ai-orchestrator":     "autonomous agent persona: investigate and execute remediations, no approval authority",
	"cicd":                "pipeline persona: monitor remediations and agent sessions, nothing else",
	"observability":       "read-only persona: remediation status, workflow catalog, and effectiveness",
	"l3-audit":            "postmortem persona: remediation history, effectiveness, and audit trails",
	"remediation-approver": "approval-gate persona: approve or reject remediation plans",
}

// RenderRolesCapabilityMatrix renders the complete user-facing roles
// reference from the persona tool contract. The committed
// docs/user/ROLES_AND_CAPABILITIES.md must byte-for-byte equal this output
// (UT-INFRA-RBAC-003); regenerate with `make docs-roles-matrix`.
func RenderRolesCapabilityMatrix(personas map[string][]string) (string, error) {
	if len(personas) == 0 {
		return "", fmt.Errorf("persona tool contract is empty; refusing to render a vacuous roles matrix")
	}
	for persona := range personas {
		if _, ok := personaSummaries[persona]; !ok {
			return "", fmt.Errorf("persona %q has no summary in personaSummaries; the doc would render an empty description", persona)
		}
	}
	personaTools := make(map[string]map[string]bool, len(personas))
	for persona, tools := range personas {
		set := make(map[string]bool, len(tools))
		for _, tool := range tools {
			set[tool] = true
		}
		personaTools[persona] = set
	}
	columns := matrixColumns(personas)

	var b strings.Builder
	b.WriteString(docHeader)
	b.WriteString("\n## Ready-made persona roles\n\n")
	b.WriteString("These six example roles (from `test/fixtures/demo/rbac/persona-tool-roles.yaml`) ")
	b.WriteString("cover the common personas. Bind one to your IdP group and every action marked ")
	b.WriteString("with a check is authorized; anything unmarked is denied by default.\n\n")
	for _, persona := range columns {
		fmt.Fprintf(&b, "- **%s** — %s\n", persona, personaSummaries[persona])
	}

	b.WriteString("\n## Action matrix\n\n")
	b.WriteString("Find your action, then read down the column: any role with a check grants it. ")
	b.WriteString("The *Tool* column is the `kubernaut.ai/tools` resourceName a role must ")
	b.WriteString("enumerate (verb `use`) — copy it when composing your own role.\n\n")

	header := "| Action | Tool |"
	divider := "|---|---|"
	for _, persona := range columns {
		header += " " + persona + " |"
		divider += "---|"
	}
	b.WriteString(header + "\n" + divider + "\n")

	for _, entry := range ToolActionCatalog {
		row := fmt.Sprintf("| %s | `%s` |", entry.label(), entry.Tool)
		for _, persona := range columns {
			if personaTools[persona][entry.Tool] {
				row += " ✓ |"
			} else {
				row += "  |"
			}
		}
		b.WriteString(row + "\n")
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

// matrixColumns returns the deterministic persona column order: the
// canonical personaOrder first, then any additional personas sorted by
// name (a persona unknown to personaOrder still gets a column, never a
// silent drop).
func matrixColumns(personas map[string][]string) []string {
	columns := make([]string, 0, len(personas))
	known := make(map[string]bool, len(personaOrder))
	for _, persona := range personaOrder {
		if _, ok := personas[persona]; ok {
			columns = append(columns, persona)
			known[persona] = true
		}
	}
	extra := make([]string, 0)
	for persona := range personas {
		if !known[persona] {
			extra = append(extra, persona)
		}
	}
	sort.Strings(extra)
	return append(columns, extra...)
}

const docHeader = `<!-- GENERATED FILE: docs/user/ROLES_AND_CAPABILITIES.md -->
<!-- Do not edit by hand. Regenerate with: make docs-roles-matrix -->
<!-- Parity-enforced by UT-INFRA-RBAC-003 against LoadPersonaTools. -->

# Roles and capabilities: what do I need to do X?

Every action you take in Kubernaut — a chat tool call, a console read, a
raw MCP bridge call — is authorized as **you**, with a real Kubernetes
` + "`SubjectAccessReview`" + `: group ` + "`kubernaut.ai`" + `, resource ` + "`tools`" + `, verb ` + "`use`" + `,
resourceName = the tool name from the matrix below. Access is
**deny-by-default**: you can do exactly what a ClusterRole bound to one of
your OIDC groups enumerates, and nothing more.

`

const docFooter = `
## Operator-rendered console roles

Besides the persona roles above, the operator renders three ClusterRoles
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
enumerates them. The ready-made bundles in
` + "`test/fixtures/demo/rbac/`" + ` show full examples.

## When access is denied

A missing grant looks like "login works, then every tool call silently
fails": check for ` + "`403`" + `s from a real ` + "`SubjectAccessReview`" + ` denial,
not a login/redirect loop. See the
[interactive mode setup guide](../operations/deployment/INTERACTIVE_MODE_SETUP_GUIDE.md)
for the full roles-only model.
`
