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

// Real authentication/authorization harness for the datastorage integration
// suite (Issue #2854).
//
// Replaces the suite's historical mock auth seam (issue #2854) with the SAME
// seam with the SAME production implementations cmd/datastorage/main.go builds
// (buildK8sAuthDeps, DD-AUTH-014): auth.NewK8sAuthenticator (TokenReview) +
// auth.NewK8sAuthorizer (SubjectAccessReview) against a real kube-apiserver
// (envtest). Real RBAC backs the authorization decision — the negative
// principal is a real ServiceAccount with NO binding, so deny-by-default
// (FedRAMP AC-6, OWASP ASVS V4.1.3) is exercised through the production
// middleware, not a stub's canned answer.
//
// Pattern authority: test/integration/gateway/suite_test.go (per-process
// envtest + suite authenticator/authorizer) and
// test/integration/fleetmetadatacache/helpers_test.go (local SA + ClusterRole
// helper pair — preferred over importing the gateway suite's helpers package,
// which would couple the two suites).
package datastorage

import (
	"context"
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/jordigilh/kubernaut/pkg/shared/auth"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// dsAuthClusterRole grants exactly the tiered SAR verbs the production
// /api/v1 middleware checks (pkg/datastorage/server/server_routes.go,
// DD-AUTH-011): base "get" router-wide, plus route-level "create" (write)
// and "update" (mutate) on services/data-storage-service.
const dsAuthClusterRole = "ds-it-real-auth"

// dsAuthVerbs are the tiered SAR verbs the production /api/v1 middleware
// checks. Shared by the ClusterRole rules and the propagation probe so the
// gate can never prove a verb the binding does not grant.
var dsAuthVerbs = []string{"get", "create", "update"}

// Names of the two real principals provisioned per parallel process. Each
// process runs its own envtest apiserver, so plain names cannot collide.
const (
	dsAuthorizedSA = "ds-it-authorized-sa"
	dsDeniedSA     = "ds-it-denied-sa"
)

// dsAuthTokenExpiration keeps minted TokenRequest bearer tokens valid for
// the whole suite run (ginkgo --timeout default is well under 6h; 1h tokens
// were observed to be cutting close on saturated CI runners).
const dsAuthTokenExpiration = int64(21600)

// startDatastorageRealAuthHarness starts the per-process envtest
// kube-apiserver and provisions the real auth pair plus the two real
// principals. Called from SynchronizedBeforeSuite phase 2 (all parallel
// processes); teardown is stopDatastorageRealAuthHarness in
// SynchronizedAfterSuite phase 1.
func startDatastorageRealAuthHarness(ctx context.Context) {
	GinkgoHelper()

	Expect(os.Getenv("KUBEBUILDER_ASSETS")).ToNot(BeEmpty(),
		"KUBEBUILDER_ASSETS must be set (make test-integration-datastorage -> setup-envtest)")

	// No CRDs needed: the DS auth surface only exercises TokenReview and
	// SubjectAccessReview, both served by the envtest core apiserver.
	dsAuthEnv = &envtest.Environment{}
	k8sConfig, err := dsAuthEnv.Start()
	Expect(err).ToNot(HaveOccurred(), "envtest kube-apiserver should start")
	Expect(k8sConfig).ToNot(BeNil())

	// Same client tuning as cmd/datastorage/main.go buildK8sAuthDeps —
	// SAR/TokenReview are two round-trips per request.
	k8sConfig.QPS = 1000
	k8sConfig.Burst = 2000

	clientset, err := kubernetes.NewForConfig(k8sConfig)
	Expect(err).ToNot(HaveOccurred(), "clientset for envtest should be created")

	// The production pair (cmd/datastorage/main.go:526-527): the auth seam
	// under test is exactly what production runs.
	suiteAuthenticator = auth.NewK8sAuthenticator(clientset)
	suiteAuthorizer = auth.NewK8sAuthorizer(clientset)

	// Namespace hosting the principals; also the SAR namespace the suite's
	// servers pass as AuthNamespace (dsAuthNamespace).
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dsAuthNamespace}}
	_, err = clientset.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).ToNot(HaveOccurred(), "namespace %s should be created", dsAuthNamespace)
	}

	// ClusterRole mirroring the DS OAS security scheme (DD-AUTH-011 tiered
	// verbs on services/data-storage-service).
	cr := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name: dsAuthClusterRole,
			Labels: map[string]string{
				"app.kubernetes.io/name":      "kubernaut",
				"app.kubernetes.io/component": "datastorage",
				"test":                        "integration",
			},
		},
		Rules: []rbacv1.PolicyRule{{
			APIGroups:     []string{""},
			Resources:     []string{"services"},
			ResourceNames: []string{"data-storage-service"},
			Verbs:         dsAuthVerbs,
		}},
	}
	_, err = clientset.RbacV1().ClusterRoles().Create(ctx, cr, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).ToNot(HaveOccurred(), "ClusterRole %s should be created", dsAuthClusterRole)
	}

	// Authorized principal: SA + ClusterRoleBinding + real TokenRequest token.
	dsCreateServiceAccount(ctx, clientset, dsAuthorizedSA)
	dsBindServiceAccountToClusterRole(ctx, clientset, dsAuthorizedSA, dsAuthClusterRole)
	// CodeRabbit (#2857): the apiserver's RBAC authorizer is informer-backed,
	// so the binding above becomes effective asynchronously — gate setup on a
	// real SubjectAccessReview for every verb the production middleware
	// checks, so no spec can observe a not-yet-propagated 403.
	dsWaitForRBACPropagation(ctx, clientset)
	suiteAuthToken = dsServiceAccountToken(ctx, clientset, dsAuthorizedSA)
	Expect(suiteAuthToken).ToNot(BeEmpty(), "authorized SA token must not be empty")

	// Denied principal: a REAL SA with no RBAC binding — TokenReview
	// authenticates it, SAR denies it (AC-6 deny-by-default).
	dsCreateServiceAccount(ctx, clientset, dsDeniedSA)
	dsDeniedSAToken = dsServiceAccountToken(ctx, clientset, dsDeniedSA)
	Expect(dsDeniedSAToken).ToNot(BeEmpty(), "denied SA token must not be empty")
}

// stopDatastorageRealAuthHarness tears down the per-process envtest
// kube-apiserver (SynchronizedAfterSuite phase 1).
func stopDatastorageRealAuthHarness() {
	if dsAuthEnv != nil {
		// Report but do not fail: an Expect here would abort the remaining
		// suite cleanup (shared Podman infra teardown runs in phase 2).
		if err := dsAuthEnv.Stop(); err != nil {
			GinkgoWriter.Printf("⚠️  [Process %d] envtest stop failed: %v\n", GinkgoParallelProcess(), err)
		}
		dsAuthEnv = nil
	}
}

// dsWaitForRBACPropagation blocks until the apiserver's RBAC authorizer
// actually grants the authorized SA every verb the production DS middleware
// checks (DD-AUTH-011 tiered SAR: get base, create write, update mutate).
// The probe is a real SubjectAccessReview with exactly the attributes
// K8sAuthorizer sends (pkg/shared/auth/k8s_auth.go: user string,
// namespace, group "", resource "services", name "data-storage-service"),
// so "allowed" here proves what the middleware will ask at request time.
func dsWaitForRBACPropagation(ctx context.Context, clientset kubernetes.Interface) {
	GinkgoHelper()
	authUser := fmt.Sprintf("system:serviceaccount:%s:%s", dsAuthNamespace, dsAuthorizedSA)
	Eventually(func() error {
		for _, verb := range dsAuthVerbs {
			resp, err := clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx,
				&authorizationv1.SubjectAccessReview{
					Spec: authorizationv1.SubjectAccessReviewSpec{
						User: authUser,
						ResourceAttributes: &authorizationv1.ResourceAttributes{
							Namespace: dsAuthNamespace,
							Verb:      verb,
							Group:     "",
							Resource:  "services",
							Name:      "data-storage-service",
						},
					},
				}, metav1.CreateOptions{})
			if err != nil {
				return fmt.Errorf("sar probe (%s): %w", verb, err)
			}
			if !resp.Status.Allowed {
				return fmt.Errorf("verb %q on services/data-storage-service not yet allowed for %s", verb, authUser)
			}
		}
		return nil
	}).WithTimeout(10*time.Second).WithPolling(100*time.Millisecond).
		Should(Succeed(), "authorized SA RBAC must propagate before setup returns")
}

// dsCreateServiceAccount creates a real ServiceAccount in dsAuthNamespace.
func dsCreateServiceAccount(ctx context.Context, clientset kubernetes.Interface, name string) {
	GinkgoHelper()
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: dsAuthNamespace}}
	_, err := clientset.CoreV1().ServiceAccounts(dsAuthNamespace).Create(ctx, sa, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).ToNot(HaveOccurred(), "ServiceAccount %s should be created", name)
	}
}

// dsBindServiceAccountToClusterRole binds the SA to the suite ClusterRole —
// the same shape as production's ClusterRoleBindings (FMC helper pattern).
func dsBindServiceAccountToClusterRole(ctx context.Context, clientset kubernetes.Interface, saName, clusterRoleName string) {
	GinkgoHelper()
	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: saName + "-" + clusterRoleName},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: clusterRoleName},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: saName, Namespace: dsAuthNamespace}},
	}
	_, err := clientset.RbacV1().ClusterRoleBindings().Create(ctx, crb, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).ToNot(HaveOccurred(), "ClusterRoleBinding for %s should be created", saName)
	}
}

// dsServiceAccountToken mints a real TokenRequest bearer token (K8s 1.24+).
func dsServiceAccountToken(ctx context.Context, clientset kubernetes.Interface, name string) string {
	GinkgoHelper()
	resp, err := clientset.CoreV1().ServiceAccounts(dsAuthNamespace).CreateToken(ctx, name,
		&authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{
				// Empty audiences default to the apiserver's own audience on
				// both TokenRequest and the middleware's TokenReview, so the
				// pair always matches (envtest serves localhost URLs).
				ExpirationSeconds: ptr.To(dsAuthTokenExpiration),
			},
		}, metav1.CreateOptions{})
	Expect(err).ToNot(HaveOccurred(), "TokenRequest for %s should succeed", name)
	return resp.Status.Token
}
