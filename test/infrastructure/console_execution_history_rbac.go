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
	"context"
	"fmt"
	"io"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// BindConsoleExecutionHistoryReaderRBAC applies the harness-owned Console
// execution-history-reader ClusterRole and binding, then waits until the
// list capability SAR allows the demo user (console_execution_rbac.go
// #2766 pattern).
func BindConsoleExecutionHistoryReaderRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	_, _ = fmt.Fprintf(writer, "  🔑 Binding harness-owned Console execution-history-reader capabilities to group %q (#2833)...\n", group)
	if err := kubectlAuthReconcileManifest(ctx, kubeconfigPath, writer, BuildConsoleExecutionHistoryReaderRBACManifest(group)); err != nil {
		return fmt.Errorf("failed to bind Console execution history reader RBAC: %w", err)
	}
	return waitForConsoleExecutionHistoryReaderRBAC(ctx, kubeconfigPath, group, writer)
}

func waitForConsoleExecutionHistoryReaderRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	clientset, err := getKubernetesClient(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for Console execution history reader RBAC verification: %w", err)
	}
	// A 60-second child context bounds the whole wait — probes and sleeps
	// alike — so the deadline guarantee holds even when an iteration
	// starts just before the deadline (CodeRabbit #2776 pattern).
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var lastSARErr error
	var lastDenied bool
	for {
		probeCtx, probeCancel := context.WithTimeout(waitCtx, 5*time.Second)
		result, sarErr := clientset.AuthorizationV1().SubjectAccessReviews().Create(probeCtx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   demoConsoleSARUser,
				Groups: []string{group},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Verb:     "use",
					Group:    "kubernaut.ai",
					Resource: "tools",
					Name:     consoleExecutionHistoryReaderCapabilities[0],
				},
			},
		}, metav1.CreateOptions{})
		probeCancel()
		lastSARErr, lastDenied = sarErr, sarErr == nil && !result.Status.Allowed
		if sarErr == nil && result.Status.Allowed {
			_, _ = fmt.Fprintf(writer, "  ✅ Console execution-history-reader SAR verified for %s/%s\n", group, consoleExecutionHistoryReaderCapabilities[0])
			return nil
		}
		select {
		case <-waitCtx.Done():
			return executionHistoryReaderRBACWaitError("timed out waiting for Console execution history reader RBAC", waitCtx.Err(), lastSARErr, lastDenied, group)
		case <-ctx.Done():
			return executionHistoryReaderRBACWaitError("timed out waiting for Console execution history reader RBAC", ctx.Err(), lastSARErr, lastDenied, group)
		case <-time.After(2 * time.Second):
		}
	}
}

func executionHistoryReaderRBACWaitError(message string, cause, lastSARErr error, lastDenied bool, group string) error {
	diagnostic := fmt.Errorf("%s: %w", message, cause)
	switch {
	case lastSARErr != nil:
		return fmt.Errorf("%w (last SAR error: %w)", diagnostic, lastSARErr)
	case lastDenied:
		return fmt.Errorf("%w (capability SAR %s still denied for group %q)", diagnostic, consoleExecutionHistoryReaderCapabilities[0], group)
	default:
		return diagnostic
	}
}
