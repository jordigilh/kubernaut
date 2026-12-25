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
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// demoConsoleRoleBaseNames lists the operator-rendered, deliberately-unbound
// ClusterRoles the demo must bind externally (kubernaut-operator#682
// roles-only model):
//
//   - console-access: the coarse-grained kubernaut.ai/console verb=use gate
//     (#1919). Without an external binding, the console-access authorization
//     check is deny-by-default for every user.
//   - console-reader: the console REST read projection capabilities
//     (kubernaut_read_policy_scope / kubernaut_list_managed_resources /
//     kubernaut_get_managed_resource, #636/DD-662).
//   - console-inventory-reader: the user-side local-target get/list grants for
//     the console inventory projection (#663).
//
// The operator renders these with fixed kubernaut--prefixed names
// (kubernaut-console-access etc., operator#694 / kubernaut-operator#691); it
// never renders a user-facing ClusterRoleBinding. Binding them to the deployment's IdP groups is the demo
// operator's SOP (BR-PLATFORM-014; FedRAMP AC-6 least privilege -- capability
// SARs stay deny-by-default unless a role is explicitly bound).
var demoConsoleRoleBaseNames = []string{"console-access", "console-reader", "console-inventory-reader"}

// BuildDemoConsoleRBACManifest returns the demo-owned external
// ClusterRoleBindings that bind the operator-rendered console roles in the
// given namespace to the given IdP group. It renders bindings only -- never
// ClusterRoles and never inline rules -- so the demo cannot widen any
// capability beyond what the operator rendered.
func BuildDemoConsoleRBACManifest(namespace, group string) string {
	var b strings.Builder
	for _, base := range demoConsoleRoleBaseNames {
		fmt.Fprintf(&b, `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: demo-%s-%s-binding
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2703"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubernaut-%s
subjects:
  - kind: Group
    name: %s
    apiGroup: rbac.authorization.k8s.io
`, base, namespace, base, group)
	}
	return b.String()
}

// BindDemoConsoleRBAC applies the demo-owned console ClusterRoleBindings and
// waits until the coarse-grained console-access SAR allows the demo user.
// Must run after operator reconciliation -- the ClusterRoles it binds are
// rendered by the operator and do not exist before it. Mirrors
// BindAFPersonaRBAC (which owns the persona tool roles) for the console
// surface; the two are separate because the persona seam is shared with the
// E2E harness lanes (#2702) while the console bindings are demo SOP (#2703).
func BindDemoConsoleRBAC(ctx context.Context, kubeconfigPath, namespace, group string, writer io.Writer) error {
	_, _ = fmt.Fprintf(writer, "  🔑 Binding operator-rendered console roles to demo IdP group %q...\n", group)
	// kubectl auth reconcile, not apply: roleRef is immutable on
	// ClusterRoleBindings, so re-running the demo over a pre-fixed-names
	// install (bindings referencing the old <ns>-console-* roles) must
	// replace the bindings rather than patch them.
	if err := kubectlAuthReconcileManifest(ctx, kubeconfigPath, writer, BuildDemoConsoleRBACManifest(namespace, group)); err != nil {
		return fmt.Errorf("failed to bind demo console RBAC: %w", err)
	}
	return waitForDemoConsoleRBAC(ctx, kubeconfigPath, namespace, group, writer)
}

// BindDemoConsoleAccessRBAC applies the demo-owned console-access
// ClusterRoleBinding for the reader persona (Issue #2934) and waits until
// the coarse-grained console-access SAR allows the persona's user, proving
// the real deny persona can pass the console login gate. It binds ONLY the
// console-access role -- not the full three-role demo set -- so the
// persona stays least-privileged (AC-6): it can log into the console UI
// and holds only whatever capabilities its other harness-owned grants
// (BindConsoleRemediationCaseReaderRBAC) give it. Must run after operator
// reconciliation, like BindDemoConsoleRBAC.
func BindDemoConsoleAccessRBAC(ctx context.Context, kubeconfigPath, namespace, group string, writer io.Writer) error {
	_, _ = fmt.Fprintf(writer, "  🔑 Binding operator-rendered console-access role to demo IdP group %q (#2934)...\n", group)
	// kubectl auth reconcile, not apply: same roleRef-immutability rationale
	// as BindDemoConsoleRBAC.
	if err := kubectlAuthReconcileManifest(ctx, kubeconfigPath, writer, BuildDemoConsoleAccessRBACManifest(namespace, group)); err != nil {
		return fmt.Errorf("failed to bind demo console access RBAC: %w", err)
	}
	return waitForDemoConsoleAccessRBAC(ctx, kubeconfigPath, group, writer)
}

// BuildDemoConsoleAccessRBACManifest returns the demo-owned external
// ClusterRoleBinding that binds the operator-rendered console-access role
// in the given namespace to the given IdP group (Issue #2934). It renders
// one binding only -- never a ClusterRole and never inline rules -- and
// deliberately NOT the console-reader / console-inventory-reader roles, so
// the reader persona gains the login gate alone and stays denied every
// other console capability unless a separate harness grant says otherwise.
// The binding name carries a "persona" marker so it can never collide with
// BuildDemoConsoleRBACManifest's demo-console-access-<ns>-<group>-binding
// shape for any (namespace, group) pair -- auth reconcile on a colliding
// name would silently flip the demo bundle's binding subjects.
func BuildDemoConsoleAccessRBACManifest(namespace, group string) string {
	return fmt.Sprintf(`---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: demo-console-access-persona-%s-%s-binding
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/demo-rbac: "2934"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubernaut-console-access
subjects:
  - kind: Group
    name: %s
    apiGroup: rbac.authorization.k8s.io
`, namespace, group, group)
}

// demoConsoleReaderSARUser is the demo Keycloak realm's reader persona
// (keycloak-realm-demo.json), a member of the console-remediation-reader
// group only. The access-gate probe runs as this user to prove the binding
// actually authorizes the real deny persona, not the sre persona whose
// broader grants would mask a gate regression (Issue #2934).
const demoConsoleReaderSARUser = "reader-user"

// waitForDemoConsoleAccessRBAC polls the coarse-grained console-access SAR
// as the reader persona's user until it allows, proving the #2934 binding
// took effect (the gate is deny-by-default without it). Same bounded-poll
// shape as waitForConsoleRemediationCaseReaderRBAC: each SAR Create gets a
// short-lived child context so a stalled API request cannot consume the
// whole poll budget, and the terminal error distinguishes the 60s poll
// deadline expiring from the caller's context being cancelled.
func waitForDemoConsoleAccessRBAC(ctx context.Context, kubeconfigPath, group string, writer io.Writer) error {
	clientset, err := getKubernetesClient(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for demo console access RBAC verification: %w", err)
	}
	pollCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	for {
		// Bound each SAR call (5s child) so a stalled API request cannot
		// outlast the poll deadline; the child inherits caller cancellation.
		probeCtx, probeCancel := context.WithTimeout(pollCtx, 5*time.Second)
		result, sarErr := clientset.AuthorizationV1().SubjectAccessReviews().Create(probeCtx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   demoConsoleReaderSARUser,
				Groups: []string{group},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Verb:     "use",
					Group:    "kubernaut.ai",
					Resource: "console",
				},
			},
		}, metav1.CreateOptions{})
		probeCancel()
		if sarErr == nil && result.Status.Allowed {
			_, _ = fmt.Fprintf(writer, "  ✅ console-access SAR verified for %s (reader persona)\n", group)
			return nil
		}
		if sarErr != nil {
			err = sarErr
		} else {
			err = fmt.Errorf("SubjectAccessReview denied kubernaut.ai/console for user %s in group %s: %s",
				demoConsoleReaderSARUser, group, result.Status.Reason)
		}
		if sleepErr := sleepOrDone(pollCtx); sleepErr != nil {
			// Distinguish the terminal causes. Check the CALLER's context
			// first: a pollCtx deadline fires either from this function's
			// own 60s budget or from the caller's earlier deadline, so
			// only a clean caller (ctx.Err() == nil) means the 60s poll
			// budget itself expired (RBAC never converged).
			if ctx.Err() != nil {
				return fmt.Errorf("demo console access RBAC SAR wait ended by caller context: %w (last probe error: %w)", ctx.Err(), err)
			}
			return fmt.Errorf("demo console access RBAC SAR did not allow console access within 60s: %w", err)
		}
	}
}

// demoConsoleSARUser is the demo Keycloak realm's primary human user
// (keycloak-realm-demo.json), a member of the group the console roles are
// bound to. The SAR probes run as this user to prove the bindings actually
// authorize a real demo identity.
const demoConsoleSARUser = "sre-user"

// waitForDemoConsoleRBAC polls SubjectAccessReviews as the demo user until
// the coarse-grained console-access gate and the console-reader capability
// SAR allow, proving the external bindings took effect (both checks are
// deny-by-default without them). Scope note: the wait checks only these two
// probed permissions — a missing kubernaut-console-inventory-reader role
// passes the wait and would surface later in the inventory projection.
// The 60s deadline is a child context, so a stalled SAR request (not just a
// slow retry loop) is bounded too.
func waitForDemoConsoleRBAC(ctx context.Context, kubeconfigPath, namespace, group string, writer io.Writer) error {
	clientset, err := getKubernetesClient(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for demo console RBAC verification: %w", err)
	}
	probes := []authorizationv1.ResourceAttributes{
		{Verb: "use", Group: "kubernaut.ai", Resource: "console"},
		{Verb: "use", Group: "kubernaut.ai", Resource: "tools", Name: "kubernaut_read_policy_scope"},
	}
	pollCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	for {
		allowed := true
		for _, probe := range probes {
			result, sarErr := clientset.AuthorizationV1().SubjectAccessReviews().Create(pollCtx, &authorizationv1.SubjectAccessReview{
				Spec: authorizationv1.SubjectAccessReviewSpec{
					User:   demoConsoleSARUser,
					Groups: []string{group},
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Verb:     probe.Verb,
						Group:    probe.Group,
						Resource: probe.Resource,
						Name:     probe.Name,
					},
				},
			}, metav1.CreateOptions{})
			if sarErr != nil {
				err = sarErr
				allowed = false
				break
			}
			if !result.Status.Allowed {
				err = fmt.Errorf("SubjectAccessReview denied %s/%s%s for group %s: %s",
					probe.Group, probe.Resource, probe.Name, group, result.Status.Reason)
				allowed = false
				break
			}
		}
		if allowed {
			_, _ = fmt.Fprintf(writer, "  ✅ console-access and console-reader SARs verified for %s/%s\n", group, namespace)
			return nil
		}
		if sleepErr := sleepOrDone(pollCtx); sleepErr != nil {
			return fmt.Errorf("demo console RBAC SARs did not allow console access within 60s: %w", err)
		}
	}
}
