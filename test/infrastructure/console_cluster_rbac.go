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

// ConsoleClusterReaderCapabilities lists the named Console fleet-registry
// cluster read capabilities (Issue #2750 / DD-AF-020, BR-API-021). Until the
// operator repo renders them into the console-reader example bundle, these
// harness-owned grants are the E2E qualification wiring — the same
// harness-owned-roles pattern the persona tool ClusterRoles use (#2702).
// Backend denial stays the fail-closed default without them.
var consoleClusterReaderCapabilities = []string{
	"kubernaut_list_fleet_clusters",
	"kubernaut_get_fleet_cluster",
	// #2782: grants the console policy-context read path (#2775 / DD-AF-021)
	// so the console↔AF E2E lane can exercise the authorized GET
	// /api/v1/console/policies/context route; denial stays the fail-closed
	// default on unbound installs.
	"kubernaut_read_policy_context",
}

// BuildConsoleClusterReaderRBACManifest returns the harness-owned
// ClusterRole granting the Console cluster read capabilities, plus its
// group ClusterRoleBinding. It grants nothing else: no tool calls, no
// target resources, no other console read.
func BuildConsoleClusterReaderRBACManifest(group string) string {
	manifest := `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kubernaut-console-cluster-reader
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2750"
rules:
- apiGroups: ["kubernaut.ai"]
  resources: ["tools"]
  verbs: ["use"]
  resourceNames:
`
	for _, capability := range consoleClusterReaderCapabilities {
		manifest += fmt.Sprintf("  - %s\n", capability)
	}
	manifest += fmt.Sprintf(`---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kubernaut-console-cluster-reader-%s-binding
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2750"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubernaut-console-cluster-reader
subjects:
  - kind: Group
    name: %s
    apiGroup: rbac.authorization.k8s.io
`, group, group)
	return manifest
}

// BindConsoleClusterReaderRBAC applies the harness-owned Console cluster
// reader ClusterRole and binding, then waits until the list capability SAR
// allows the demo user. Mirrors BindDemoConsoleRBAC's shape but owns the
// role itself (the operator has not rendered these capability names yet);
// once it does, this collapses into an external binding like the others.
func BindConsoleClusterReaderRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	_, _ = fmt.Fprintf(writer, "  🔑 Binding harness-owned Console cluster-reader capabilities to group %q (#2750)...\n", group)
	if err := kubectlAuthReconcileManifest(ctx, kubeconfigPath, writer, BuildConsoleClusterReaderRBACManifest(group)); err != nil {
		return fmt.Errorf("failed to bind Console cluster reader RBAC: %w", err)
	}
	return waitForConsoleClusterReaderRBAC(ctx, kubeconfigPath, group, writer)
}

func waitForConsoleClusterReaderRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	clientset, err := getKubernetesClient(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for Console cluster reader RBAC verification: %w", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		// Bound each SAR call so a stalled API request cannot outlast the
		// wait deadline (the child context also inherits caller
		// cancellation).
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		result, sarErr := clientset.AuthorizationV1().SubjectAccessReviews().Create(probeCtx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   demoConsoleSARUser,
				Groups: []string{group},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Verb:     "use",
					Group:    "kubernaut.ai",
					Resource: "tools",
					Name:     consoleClusterReaderCapabilities[0],
				},
			},
		}, metav1.CreateOptions{})
		cancel()
		if sarErr == nil && result.Status.Allowed {
			_, _ = fmt.Fprintf(writer, "  ✅ Console cluster-reader SAR verified for %s/%s\n", group, consoleClusterReaderCapabilities[0])
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for Console cluster reader RBAC: %w", ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("console cluster reader capability SAR still denied after 60s for group %q", group)
}
