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
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// consoleRemediationCaseReaderCapabilities lists the named Console
// remediation-case read capabilities (Issue #2757, BR-API-021/BR-CRD-001).
// Until the operator repo renders them into the console-reader example
// bundle, these harness-owned grants are the E2E qualification wiring —
// the same harness-owned-roles pattern the console cluster reader uses
// (#2750/#2702). Backend denial stays the fail-closed default without
// them.
var consoleRemediationCaseReaderCapabilities = []string{
	"kubernaut_list_remediation_cases",
	"kubernaut_get_remediation_case",
}

// BuildConsoleRemediationCaseReaderRBACManifest returns the harness-owned
// ClusterRole granting the Console remediation-case read capabilities,
// plus its group ClusterRoleBinding. It grants nothing else: no tool
// calls, no target resources, no other console read.
func BuildConsoleRemediationCaseReaderRBACManifest(group string) string {
	manifest := `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kubernaut-console-remediation-case-reader
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2757"
rules:
- apiGroups: ["kubernaut.ai"]
  resources: ["tools"]
  verbs: ["use"]
  resourceNames:
`
	for _, capability := range consoleRemediationCaseReaderCapabilities {
		manifest += fmt.Sprintf("  - %s\n", capability)
	}
	manifest += fmt.Sprintf(`---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kubernaut-console-remediation-case-reader-%s-binding
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2757"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubernaut-console-remediation-case-reader
subjects:
  - kind: Group
    name: %s
    apiGroup: rbac.authorization.k8s.io
`, group, group)
	return manifest
}

// BindConsoleRemediationCaseReaderRBAC applies the harness-owned Console
// remediation-case reader ClusterRole and binding, then waits until the
// list capability SAR allows the demo user (console_cluster_rbac.go
// pattern, #2750).
func BindConsoleRemediationCaseReaderRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	_, _ = fmt.Fprintf(writer, "  🔑 Binding harness-owned Console remediation-case-reader capabilities to group %q (#2757)...\n", group)
	if err := kubectlAuthReconcileManifest(ctx, kubeconfigPath, writer, BuildConsoleRemediationCaseReaderRBACManifest(group)); err != nil {
		return fmt.Errorf("failed to bind Console remediation case reader RBAC: %w", err)
	}
	return waitForConsoleRemediationCaseReaderRBAC(ctx, kubeconfigPath, group, writer)
}

func waitForConsoleRemediationCaseReaderRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	clientset, err := getKubernetesClient(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for Console remediation case reader RBAC verification: %w", err)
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
					Name:     consoleRemediationCaseReaderCapabilities[0],
				},
			},
		}, metav1.CreateOptions{})
		cancel()
		if sarErr == nil && result.Status.Allowed {
			_, _ = fmt.Fprintf(writer, "  ✅ Console remediation-case-reader SAR verified for %s/%s\n", group, consoleRemediationCaseReaderCapabilities[0])
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for Console remediation case reader RBAC: %w", ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("console remediation case reader capability SAR still denied after 60s for group %q", group)
}

// consoleInvestigativeOnlyCapabilities lists the agent-side investigative
// tool grants used by the #2757 denied-journey E2E persona: the
// remediation-approver group gets investigative tools but deliberately NO
// console-read capability, proving an investigative-only identity cannot
// list or read remediation cases (AC-6).
var consoleInvestigativeOnlyCapabilities = []string{
	"kubernaut_list_alerts",
	"kubernaut_get_alert_details",
	"kubernaut_investigate_alert",
}

// BuildConsoleInvestigativeOnlyRBACManifest returns the harness-owned
// ClusterRole granting investigative agent tools (and nothing else — no
// console-read capability, no target resources) to a group, plus its
// ClusterRoleBinding. It is the #2757 E2E qualification wiring for the
// denied journeys.
func BuildConsoleInvestigativeOnlyRBACManifest(group string) string {
	manifest := `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kubernaut-console-investigative-only
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2757"
rules:
- apiGroups: ["kubernaut.ai"]
  resources: ["tools"]
  verbs: ["use"]
  resourceNames:
`
	for _, capability := range consoleInvestigativeOnlyCapabilities {
		manifest += fmt.Sprintf("  - %s\n", capability)
	}
	manifest += fmt.Sprintf(`---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kubernaut-console-investigative-only-%s-binding
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2757"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubernaut-console-investigative-only
subjects:
  - kind: Group
    name: %s
    apiGroup: rbac.authorization.k8s.io
`, group, group)
	return manifest
}

// BindConsoleInvestigativeOnlyRBAC applies the harness-owned
// investigative-only ClusterRole and binding. No SAR wait is needed: the
// grant's purpose is to remain denied for every console-read capability;
// the E2E denied journeys assert that denial against the live AF.
func BindConsoleInvestigativeOnlyRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	_, _ = fmt.Fprintf(writer, "  🔑 Binding harness-owned investigative-only (no console-read) grants to group %q (#2757 denied journeys)...\n", group)
	if err := kubectlAuthReconcileManifest(ctx, kubeconfigPath, writer, BuildConsoleInvestigativeOnlyRBACManifest(group)); err != nil {
		return fmt.Errorf("failed to bind investigative-only RBAC: %w", err)
	}
	return nil
}

// VerifyConsoleInvestigativeOnlyRBAC reads the harness-bound
// kubernaut-console-investigative-only ClusterRole and its binding back
// from the cluster and asserts the grant surface (#2757 review nit 2): the
// role grants EXACTLY the three investigative agent tools — positively
// proving the persona's investigative authority — and therefore contains
// no console-read capability, so the "investigative authority does not
// widen into console reads" denial rests on observed cluster state, not
// on the infra manifest alone.
func VerifyConsoleInvestigativeOnlyRBAC(ctx context.Context, kubeconfigPath, group string) error {
	clientset, err := getKubernetesClient(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for investigative-only RBAC verification: %w", err)
	}
	role, err := clientset.RbacV1().ClusterRoles().Get(ctx, "kubernaut-console-investigative-only", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read kubernaut-console-investigative-only ClusterRole: %w", err)
	}
	if err := verifyInvestigativeOnlyRoleSurface(role); err != nil {
		return err
	}

	binding, err := clientset.RbacV1().ClusterRoleBindings().Get(ctx, "kubernaut-console-investigative-only-"+group+"-binding", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read investigative-only ClusterRoleBinding: %w", err)
	}
	// The binding must actually reference the inspected ClusterRole — a
	// same-named binding pointing at a different role would otherwise pass
	// on the subject check alone (#2763 re-review finding 8).
	if binding.RoleRef.Kind != "ClusterRole" ||
		binding.RoleRef.APIGroup != rbacv1.GroupName ||
		binding.RoleRef.Name != "kubernaut-console-investigative-only" {
		return fmt.Errorf("investigative-only binding roleRef %s/%s does not reference the inspected kubernaut-console-investigative-only ClusterRole", binding.RoleRef.Kind, binding.RoleRef.Name)
	}
	for _, subject := range binding.Subjects {
		if subject.Kind == "Group" && subject.Name == group {
			return nil
		}
	}
	return fmt.Errorf("investigative-only binding does not target group %q (subjects: %v)", group, binding.Subjects)
}

// verifyInvestigativeOnlyRoleSurface asserts the ClusterRole grants
// exactly the three investigative tools on the kubernaut.ai/tools/use
// surface and no console-read capability. EVERY rule must match the
// expected single-group/resource/verb shape — an unexpected rule (e.g. a
// console-read grant with verbs [use, get]) fails verification rather
// than being silently skipped (#2763 review finding 9).
func verifyInvestigativeOnlyRoleSurface(role *rbacv1.ClusterRole) error {
	granted := map[string]bool{}
	for _, rule := range role.Rules {
		if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "kubernaut.ai" ||
			len(rule.Resources) != 1 || rule.Resources[0] != "tools" ||
			len(rule.Verbs) != 1 || rule.Verbs[0] != "use" {
			return fmt.Errorf("investigative-only role carries an unexpected rule (apiGroups %v, resources %v, verbs %v); only kubernaut.ai/tools/use grants are permitted", rule.APIGroups, rule.Resources, rule.Verbs)
		}
		if len(rule.ResourceNames) == 0 {
			// A kubernaut.ai/tools/use rule with NO resourceNames grants
			// ALL names — every console capability included (#2763
			// re-review finding 9).
			return fmt.Errorf("investigative-only role carries a kubernaut.ai/tools/use rule with no resourceNames, which grants every capability")
		}
		for _, name := range rule.ResourceNames {
			granted[name] = true
		}
	}
	for _, consoleRead := range []string{
		"kubernaut_list_remediation_cases",
		"kubernaut_get_remediation_case",
		"kubernaut_list_fleet_clusters",
		"kubernaut_get_fleet_cluster",
	} {
		if granted[consoleRead] {
			return fmt.Errorf("investigative-only role must not grant console-read capability %q", consoleRead)
		}
	}
	if len(granted) != len(consoleInvestigativeOnlyCapabilities) {
		return fmt.Errorf("investigative-only role grants %v, want exactly %v", granted, consoleInvestigativeOnlyCapabilities)
	}
	for _, capability := range consoleInvestigativeOnlyCapabilities {
		if !granted[capability] {
			return fmt.Errorf("investigative-only role is missing grant %q (granted: %v)", capability, granted)
		}
	}
	return nil
}
