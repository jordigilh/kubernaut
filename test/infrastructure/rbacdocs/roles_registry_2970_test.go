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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// UT-INFRA-2970-001: every console read adapter's package-level const
// capability literals are grantable production surface and MUST be
// registered by ProductionAuthorizableTools on the console-read
// surface (DD-TEST-023; DD-AF-018/DD-AF-020 establish the family
// shape). A const-declared capability an adapter's routes SAR
// against is as grantable as an agent or MCP tool; leaving it out of
// the registry silently omits it from the user-facing roles matrix.
// BR-RBAC-012; FedRAMP AC-6.
var _ = Describe("read-adapter registry coverage (UT-INFRA-2970-001)", func() {
	It("registers every console read adapter's capability consts on the console-read surface", func() {
		registry, err := ProductionAuthorizableTools(projectRoot())
		Expect(err).NotTo(HaveOccurred())

		expected := map[string]string{
			// workflowread: workflow catalog read
			"kubernaut_list_workflows": "workflowread",
			"kubernaut_get_workflow":   "workflowread",
			// executionread live pair: live execution reads
			"kubernaut_list_workflow_executions": "executionread",
			"kubernaut_get_workflow_execution":   "executionread",
			// executionread history pair — deliberately distinct
			// from the live pair: a live-only grant must never widen a
			// reconstruction read and vice versa.
			"kubernaut_list_workflow_execution_history": "executionread",
			"kubernaut_get_workflow_execution_history":  "executionread",
			// policyread: policy context/scope and managed resources
			"kubernaut_read_policy_context":    "policyread",
			"kubernaut_read_policy_scope":      "policyread",
			"kubernaut_list_managed_resources": "policyread",
			"kubernaut_get_managed_resource":   "policyread",
			// remediationcase: remediation case read
			"kubernaut_list_remediation_cases": "remediationcase",
			"kubernaut_get_remediation_case":   "remediationcase",
			// clusterread: fleet cluster identity/classification read
			"kubernaut_list_fleet_clusters": "clusterread",
			"kubernaut_get_fleet_cluster":   "clusterread",
			// sessiontranscript: agent session transcript read
			"kubernaut_get_session_transcript": "sessiontranscript",
			// auditlifecycle: correlation-scoped console audit read; the
			// capability is shared with the MCP tool surface
			"kubernaut_get_audit_trail": "auditlifecycle",
		}
		// Exactness: the console-read surface is exactly the expected
		// adapter capability set — presence alone cannot catch
		// over-registration (an agent-tool name const in an adapter
		// package must never gain grantable console-read surface).
		consoleRead := map[string]bool{}
		for tool, surfaces := range registry {
			for _, surface := range surfaces {
				if surface == surfaceConsoleRead {
					consoleRead[tool] = true
				}
			}
		}
		expectedConsoleRead := map[string]bool{}
		for capability := range expected {
			expectedConsoleRead[capability] = true
		}
		Expect(consoleRead).To(Equal(expectedConsoleRead),
			"the console-read surface must carry exactly the read-adapter capability consts; extras or missing entries are both drift")
		for capability, adapter := range expected {
			Expect(registry).To(HaveKey(capability),
				"#2970: %s capability %q must be registered as grantable production surface", adapter, capability)
			Expect(registry[capability]).To(ContainElement(surfaceConsoleRead),
				"#2970: %s capability %q must carry the console-read surface", adapter, capability)
		}
	})
})
