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

// consoleExecutionReaderCapabilities lists the named Console
// execution-history read capabilities (Issue #2766, BR-API-021/BR-CRD-001).
// Until the operator repo renders them into the console-reader example
// bundle, these harness-owned grants are the E2E qualification wiring —
// the same harness-owned-roles pattern the console cluster reader uses
// (#2750/#2702). Backend denial stays the fail-closed default without
// them.
var consoleExecutionReaderCapabilities = []string{
	"kubernaut_list_workflow_executions",
	"kubernaut_get_workflow_execution",
}

// BuildConsoleExecutionReaderRBACManifest returns the harness-owned
// ClusterRole granting the Console execution-history read capabilities,
// plus its group ClusterRoleBinding. It grants nothing else: no tool
// calls, no target resources, no other console read.
func BuildConsoleExecutionReaderRBACManifest(group string) string {
	manifest := `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kubernaut-console-execution-reader
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2766"
rules:
- apiGroups: ["kubernaut.ai"]
  resources: ["tools"]
  verbs: ["use"]
  resourceNames:
`
	for _, capability := range consoleExecutionReaderCapabilities {
		manifest += fmt.Sprintf("  - %s\n", capability)
	}
	manifest += fmt.Sprintf(`---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kubernaut-console-execution-reader-%s-binding
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2766"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubernaut-console-execution-reader
subjects:
  - kind: Group
    name: %s
    apiGroup: rbac.authorization.k8s.io
`, group, group)
	return manifest
}

// BindConsoleExecutionReaderRBAC applies the harness-owned Console
// execution-reader ClusterRole and binding, then waits until the list
// capability SAR allows the demo user (console_cluster_rbac.go pattern,
// #2750).
func BindConsoleExecutionReaderRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	_, _ = fmt.Fprintf(writer, "  🔑 Binding harness-owned Console execution-reader capabilities to group %q (#2766)...\n", group)
	if err := kubectlAuthReconcileManifest(ctx, kubeconfigPath, writer, BuildConsoleExecutionReaderRBACManifest(group)); err != nil {
		return fmt.Errorf("failed to bind Console execution reader RBAC: %w", err)
	}
	return waitForConsoleExecutionReaderRBAC(ctx, kubeconfigPath, group, writer)
}

func waitForConsoleExecutionReaderRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	clientset, err := getKubernetesClient(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for Console execution reader RBAC verification: %w", err)
	}
	// A 60-second child context bounds the whole wait — probes and sleeps
	// alike — so the deadline guarantee holds even when an iteration
	// starts just before the deadline (CodeRabbit #2776).
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	// Retain the last observed probe outcome so the final diagnostic
	// distinguishes an API failure from a persistent authorization denial
	// (CodeRabbit #2776: never swallow the SubjectAccessReview error).
	var lastSARErr error
	var lastDenied bool
	for {
		// Bound each SAR call so a stalled API request cannot outlast the
		// wait deadline (the child context also inherits caller
		// cancellation).
		probeCtx, probeCancel := context.WithTimeout(waitCtx, 5*time.Second)
		result, sarErr := clientset.AuthorizationV1().SubjectAccessReviews().Create(probeCtx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   demoConsoleSARUser,
				Groups: []string{group},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Verb:     "use",
					Group:    "kubernaut.ai",
					Resource: "tools",
					Name:     consoleExecutionReaderCapabilities[0],
				},
			},
		}, metav1.CreateOptions{})
		probeCancel()
		lastSARErr, lastDenied = sarErr, sarErr == nil && !result.Status.Allowed
		if sarErr == nil && result.Status.Allowed {
			_, _ = fmt.Fprintf(writer, "  ✅ Console execution-reader SAR verified for %s/%s\n", group, consoleExecutionReaderCapabilities[0])
			return nil
		}
		select {
		case <-waitCtx.Done():
			return executionReaderRBACWaitError("timed out waiting for Console execution reader RBAC", waitCtx.Err(), lastSARErr, lastDenied, group)
		case <-ctx.Done():
			return executionReaderRBACWaitError("timed out waiting for Console execution reader RBAC", ctx.Err(), lastSARErr, lastDenied, group)
		case <-time.After(2 * time.Second):
		}
	}
}

// executionReaderRBACWaitError folds the last observed probe outcome into
// the wait's terminal diagnostic: the deadline cause plus either the last
// SAR API error or the persistent denial, so an operator can tell an
// apiserver failure from an authorization denial.
func executionReaderRBACWaitError(message string, cause, lastSARErr error, lastDenied bool, group string) error {
	diagnostic := fmt.Errorf("%s: %w", message, cause)
	switch {
	case lastSARErr != nil:
		return fmt.Errorf("%w (last SAR error: %w)", diagnostic, lastSARErr)
	case lastDenied:
		return fmt.Errorf("%w (capability SAR %s still denied for group %q)", diagnostic, consoleExecutionReaderCapabilities[0], group)
	default:
		return diagnostic
	}
}
