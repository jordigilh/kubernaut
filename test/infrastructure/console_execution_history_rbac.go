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
)

// consoleExecutionHistoryReaderCapabilities lists the named Console
// audit-reconstructed execution-HISTORY read capabilities (Issue #2833
// Milestone C, BR-API-021/BR-AUDIT-005 v2.0, AC-6). They are deliberately
// DISTINCT from the live #2766 execution-read capabilities: a live-only
// grant must never widen a reconstruction read and vice versa (ASVS V4.1
// deny-by-default; the backend enforces the split regardless of these
// harness grants).
var consoleExecutionHistoryReaderCapabilities = []string{
	"kubernaut_list_workflow_execution_history",
	"kubernaut_get_workflow_execution_history",
}

// BuildConsoleExecutionHistoryReaderRBACManifest returns the harness-owned
// ClusterRole granting the Console execution-history reconstruction read
// capabilities, plus its group ClusterRoleBinding. It grants nothing else:
// no live execution read, no tool calls, no target resources, no other
// console read (console_execution_rbac.go #2766 pattern).
func BuildConsoleExecutionHistoryReaderRBACManifest(group string) string {
	manifest := `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kubernaut-console-execution-history-reader
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2833"
rules:
- apiGroups: ["kubernaut.ai"]
  resources: ["tools"]
  verbs: ["use"]
  resourceNames:
`
	for _, capability := range consoleExecutionHistoryReaderCapabilities {
		manifest += fmt.Sprintf("  - %s\n", capability)
	}
	manifest += fmt.Sprintf(`---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kubernaut-console-execution-history-reader-%s-binding
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2833"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubernaut-console-execution-history-reader
subjects:
  - kind: Group
    name: %s
    apiGroup: rbac.authorization.k8s.io
`, group, group)
	return manifest
}

// C7 (CodeRabbit console_execution_history_rbac.go:88, N4/M22): the unused
// bind-and-wait path (BindConsoleExecutionHistoryReaderRBAC +
// waitForConsoleExecutionHistoryReaderRBAC) was removed — no history scenario
// exercised it and its progress-writer errors were ignored. The manifest
// builder above stays (the manifest tests decode the generated YAML); the
// apply-and-wait code returns when a history scenario can exercise the grant.
