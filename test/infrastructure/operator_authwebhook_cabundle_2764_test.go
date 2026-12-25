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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	schema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// kubernaut#2764: the operator-managed E2E lanes no longer patch the
// AuthWebhook webhook clientConfig.caBundle themselves. Since
// kubernaut-operator#701 (fixes kubernaut#2759) the operator converges empty
// bundles from the authwebhook-tls Secret's verified ca.crt, so the harness
// only WAITS for convergence and ASSERTS the converged value equals the
// Secret's ca.crt. These specs prove the wait/predicate contract.
var _ = Describe("operator-managed AuthWebhook caBundle convergence (kubernaut#2764, BR-E2E-001)", func() {
	const secretCA = "-----BEGIN CERTIFICATE-----\nAUTHWEBHOOK-TLS-CA\n-----END CERTIFICATE-----\n"
	const foreignCA = "-----BEGIN CERTIFICATE-----\nINTER-SERVICE-CA\n-----END CERTIFICATE-----\n"

	buildMutating := func(bundles ...[]byte) *admissionregistrationv1.MutatingWebhookConfiguration {
		webhooks := make([]admissionregistrationv1.MutatingWebhook, 0, len(bundles))
		for _, bundle := range bundles {
			webhooks = append(webhooks, admissionregistrationv1.MutatingWebhook{
				Name: "mutate.kubernaut.ai",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Name:      "authwebhook",
						Namespace: "kubernaut-system",
						Path:      strPtr("/mutate"),
					},
					CABundle: bundle,
				},
			})
		}
		return &admissionregistrationv1.MutatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "kubernaut-system-authwebhook-mutating"},
			Webhooks:   webhooks,
		}
	}

	buildValidating := func(bundles ...[]byte) *admissionregistrationv1.ValidatingWebhookConfiguration {
		webhooks := make([]admissionregistrationv1.ValidatingWebhook, 0, len(bundles))
		for _, bundle := range bundles {
			webhooks = append(webhooks, admissionregistrationv1.ValidatingWebhook{
				Name: "validate.kubernaut.ai",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Name:      "authwebhook",
						Namespace: "kubernaut-system",
						Path:      strPtr("/validate"),
					},
					CABundle: bundle,
				},
			})
		}
		return &admissionregistrationv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "kubernaut-system-authwebhook-validating"},
			Webhooks:   webhooks,
		}
	}

	stampOperatorRevision := func(config metav1.Object) {
		config.SetAnnotations(map[string]string{operatorAuthWebhookCABundleRevisionAnnotation: "sha256:operator-published-generation"})
	}

	Describe("operatorAuthWebhookCABundlesConverged", func() {
		It("UT-2764-001 [BR-E2E-001]: is not converged while the operator has not created the webhook configurations yet", func() {
			Expect(operatorAuthWebhookCABundlesConverged(nil, nil, []byte(secretCA))).To(BeFalse(),
				"missing configurations must never read as converged")
		})

		It("UT-2764-002 [BR-E2E-001]: is not converged while any webhook still has an empty clientConfig.caBundle (pre-#701 deadlock state)", func() {
			mutating := buildMutating([]byte(secretCA), nil)
			validating := buildValidating([]byte(secretCA))
			stampOperatorRevision(mutating)
			stampOperatorRevision(validating)
			Expect(operatorAuthWebhookCABundlesConverged(mutating, validating, []byte(secretCA))).To(BeFalse(),
				"an empty bundle means the operator has not bootstrapped the admission path yet")
		})

		It("UT-2764-003 [BR-E2E-001]: is not converged when a bundle differs from the authwebhook-tls Secret ca.crt (wrong trust domain)", func() {
			mutating := buildMutating([]byte(secretCA))
			validating := buildValidating([]byte(foreignCA))
			stampOperatorRevision(mutating)
			stampOperatorRevision(validating)
			Expect(operatorAuthWebhookCABundlesConverged(mutating, validating, []byte(secretCA))).To(BeFalse(),
				"a bundle from any other trust domain (e.g. the inter-service CA) must fail the equality assertion")
		})

		It("UT-2764-004 [BR-E2E-001]: is converged when every webhook bundle equals the Secret's ca.crt and the operator stamped its revision", func() {
			mutating := buildMutating([]byte(secretCA), []byte(secretCA))
			validating := buildValidating([]byte(secretCA), []byte(secretCA))
			stampOperatorRevision(mutating)
			stampOperatorRevision(validating)
			Expect(operatorAuthWebhookCABundlesConverged(mutating, validating, []byte(secretCA))).To(BeTrue())
		})

		It("UT-2764-009 [BR-E2E-001]: is not converged when equal bundles carry no operator revision annotation (retained-cluster stale harness state)", func() {
			// CodeRabbit/OCR: a retained FullPipeline/Fleet cluster can still
			// hold bundles written by the OLD harness patch. They carry no
			// operator annotation, so they must never read as converged —
			// the wait keeps polling until the operator itself converges.
			mutating := buildMutating([]byte(secretCA))
			validating := buildValidating([]byte(secretCA))
			Expect(operatorAuthWebhookCABundlesConverged(mutating, validating, []byte(secretCA))).To(BeFalse(),
				"bundles the operator did not author must never read as converged, even when they equal the Secret ca.crt")
		})
	})

	Describe("pollOperatorAuthWebhookCAConvergence (budget identity carried from the wrapper)", func() {
		var (
			clientset   *fake.Clientset
			writer      *bytes.Buffer
			origTimeout time.Duration
			origPeriod  time.Duration
		)

		BeforeEach(func() {
			origTimeout = operatorAuthWebhookCAConvergenceTimeout
			origPeriod = operatorAuthWebhookCAConvergencePeriod
			operatorAuthWebhookCAConvergenceTimeout = 2 * time.Second
			operatorAuthWebhookCAConvergencePeriod = 20 * time.Millisecond
			writer = &bytes.Buffer{}
		})

		AfterEach(func() {
			operatorAuthWebhookCAConvergenceTimeout = origTimeout
			operatorAuthWebhookCAConvergencePeriod = origPeriod
		})

		convergenceConfig := func() OperatorDeploymentConfig {
			return OperatorDeploymentConfig{
				Namespace:         "kubernaut-system",
				OperatorNamespace: "kubernaut-operator",
				KubeconfigPath:    "/nonexistent/kubeconfig-2764",
			}
		}

		It("UT-2764-005 [BR-E2E-001]: converges when the operator writes the bundles and the harness performs no webhook writes itself", func() {
			mutating := buildMutating(nil, nil)
			validating := buildValidating(nil)
			clientset = fake.NewSimpleClientset(mutating, validating)

			// Simulate the operator (a foreign writer) bootstrapping the
			// bundles from the Secret's ca.crt after the first poll, stamped
			// with the operator's revision annotation (#701 contract).
			getCalls := 0
			mutatingGVR := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "mutatingwebhookconfigurations"}
			validatingGVR := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingwebhookconfigurations"}
			converge := func() {
				obj, err := clientset.Tracker().Get(mutatingGVR, "", mutating.Name)
				if err == nil {
					converged := obj.(*admissionregistrationv1.MutatingWebhookConfiguration).DeepCopy()
					for index := range converged.Webhooks {
						converged.Webhooks[index].ClientConfig.CABundle = []byte(secretCA)
					}
					stampOperatorRevision(converged)
					_ = clientset.Tracker().Update(mutatingGVR, converged, "")
				}
				obj, err = clientset.Tracker().Get(validatingGVR, "", validating.Name)
				if err == nil {
					converged := obj.(*admissionregistrationv1.ValidatingWebhookConfiguration).DeepCopy()
					for index := range converged.Webhooks {
						converged.Webhooks[index].ClientConfig.CABundle = []byte(secretCA)
					}
					stampOperatorRevision(converged)
					_ = clientset.Tracker().Update(validatingGVR, converged, "")
				}
			}
			clientset.PrependReactor("get", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
				getCalls++
				if getCalls == 2 {
					converge()
				}
				return false, nil, nil
			})

			pollCtx, cancelBudget, budgetDeadline := applyOperatorAuthWebhookCAConvergenceBudget(context.Background())
			defer cancelBudget()
			err := pollOperatorAuthWebhookCAConvergence(pollCtx, clientset, convergenceConfig(), []byte(secretCA), budgetDeadline, writer)
			Expect(err).NotTo(HaveOccurred())
			Expect(writer.String()).To(ContainSubstring("converged"), "success output should state that the operator converged the bundles")

			// Discriminating assertion (kubernaut#2764): the harness must not
			// write the webhook configurations; the operator is the only writer.
			for _, action := range clientset.Actions() {
				Expect(action.GetVerb()).ToNot(Equal("update"), "the harness must never update webhook configurations; the operator owns the bundle")
				Expect(action.GetVerb()).ToNot(Equal("patch"), "the harness must never patch webhook configurations; the operator owns the bundle")
			}
		})

		It("UT-2764-006 [BR-E2E-001]: times out with operator diagnostics when the operator never converges the bundles", func() {
			mutating := buildMutating(nil)
			validating := buildValidating(nil)
			clientset = fake.NewSimpleClientset(mutating, validating)

			// Both diagnostic collections must run, each labeled uniquely so
			// removing either call fails this spec (CodeRabbit: assert log and
			// event collection, not a shared header word). The recording fake
			// proves the kubectl invocations EXECUTE, not just their labels.
			var invoked [][]string
			origCollector := operatorCAConvergenceCollector
			operatorCAConvergenceCollector = func(ctx context.Context, kubeconfigPath string, args ...string) string {
				invoked = append(invoked, args)
				return collectedDiagnostics
			}
			defer func() { operatorCAConvergenceCollector = origCollector }()

			pollCtx, cancelBudget, budgetDeadline := applyOperatorAuthWebhookCAConvergenceBudget(context.Background())
			defer cancelBudget()
			err := pollOperatorAuthWebhookCAConvergence(pollCtx, clientset, convergenceConfig(), []byte(secretCA), budgetDeadline, writer)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("timed out waiting for operator AuthWebhook caBundle convergence"))

			output := writer.String()
			Expect(output).To(ContainSubstring("collecting operator controller logs (deployment/" + operatorManagerDeploymentName + ")"))
			Expect(output).To(ContainSubstring("collecting application events (kubernaut-system)"))
			Expect(invoked).To(HaveLen(2), "both diagnostic collections must run on the timeout path")
			Expect(invoked[0]).To(ContainElement("logs"), "the first collection reads operator controller-manager logs")
			Expect(invoked[0]).To(ContainElement("deployment/" + operatorManagerDeploymentName))
			Expect(invoked[0]).To(ContainElement(operatorNamespaceForConfig(convergenceConfig())), "log collection targets the operator namespace")
			Expect(invoked[1]).To(ContainElement("events"), "the second collection reads application events")
			Expect(invoked[1]).To(ContainElement(convergenceConfig().Namespace), "event collection targets the application namespace")
		})

		It("UT-2764-007 [BR-E2E-001]: every pre-#701 release image keeps the legacy patch; dev/post-#701 targets converge", func() {
			// No kubernaut-operator release tag contains #701, so any
			// release-resolved image (default RC27 digest, another release
			// tag, or a digest override on the release repository) cannot
			// converge and must keep the harness patch.
			Expect(demoOperatorNeedsLegacyCABundlePatch(demoOperatorImageRC27)).To(BeTrue())
			Expect(demoOperatorNeedsLegacyCABundlePatch("quay.io/kubernaut-ai/kubernaut-operator-image:1.6.0-rc32")).To(BeTrue())
			Expect(demoOperatorNeedsLegacyCABundlePatch("quay.io/kubernaut-ai/kubernaut-operator-image@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff")).To(BeTrue())
			Expect(demoOperatorNeedsLegacyCABundlePatch("quay.io/kubernaut-ai/kubernaut-operator-image")).To(BeTrue(),
				"the bare release repository reference is a release artifact")
			Expect(demoOperatorNeedsLegacyCABundlePatch("quay.io/kubernaut-ai/kubernaut-operator-image-dev:26a3ea9")).To(BeFalse(),
				"a development repository whose name merely starts with the release repository text is a distinct explicit override and converges")
			Expect(demoOperatorNeedsLegacyCABundlePatch("localhost/kubernaut-operator:26a3ea981dcd88bd787f95c2acada7488a5aac7a")).To(BeFalse(),
				"a main-built operator at the bumped pin converges the bundle itself")
			Expect(demoOperatorNeedsLegacyCABundlePatch("localhost/kubernaut-operator:9f99757-dev")).To(BeFalse(),
				"an explicit dev image override converges the bundle itself")
			Expect(demoOperatorNeedsLegacyCABundlePatch("registry.example.invalid/kubernaut-operator:custom")).To(BeFalse(),
				"an explicit third-party override takes the convergence wait; a pre-#701 revision there fails with convergence diagnostics")
			Expect(demoOperatorNeedsLegacyCABundlePatch("")).To(BeFalse())
		})

		It("UT-2764-008 [BR-E2E-001]: the legacy pre-#701 fallback still patches empty bundles from the Secret ca.crt", func() {
			mutating := buildMutating(nil)
			validating := buildValidating(nil)
			clientset = fake.NewSimpleClientset(mutating, validating)

			// Shorten the legacy poll period so the spec stays fast.
			origLegacyPeriod := legacyAuthWebhookCABundlePatchPeriod
			legacyAuthWebhookCABundlePatchPeriod = 20 * time.Millisecond
			defer func() { legacyAuthWebhookCABundlePatchPeriod = origLegacyPeriod }()

			err := waitAndPatchOperatorAuthWebhookCABundle(context.Background(), clientset, "kubernaut-system", []byte(secretCA), writer)
			Expect(err).NotTo(HaveOccurred())
			Expect(writer.String()).To(ContainSubstring("pre-#701 operator fallback"))

			patchedMutating, err := clientset.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(context.Background(), mutating.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(patchedMutating.Webhooks[0].ClientConfig.CABundle).To(Equal([]byte(secretCA)))
			patchedValidating, err := clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(context.Background(), validating.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(patchedValidating.Webhooks[0].ClientConfig.CABundle).To(Equal([]byte(secretCA)))
		})
		It("UT-2764-010 [BR-E2E-001]: the legacy fallback propagates an expired read immediately and never patches past its deadline (CodeRabbit #2933 sibling sweep)", func() {
			mutating := buildMutating(nil)
			validating := buildValidating(nil)
			clientset = fake.NewSimpleClientset(mutating, validating)

			// A context-expired read fails; the loop must surface it on the
			// first poll instead of retrying or patching past its deadline.
			// (The real client honors ctx; the fake is simulated via the
			// reactor. The wrapper bounds the caller's ctx by
			// legacyAuthWebhookCABundlePatchTimeout when it has no deadline.)
			clientset.PrependReactor("get", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, context.Canceled
			})
			err := waitAndPatchOperatorAuthWebhookCABundle(context.Background(), clientset, "kubernaut-system", []byte(secretCA), writer)
			Expect(err).To(MatchError(context.Canceled))
			for _, action := range clientset.Actions() {
				Expect(action.GetVerb()).ToNot(Equal("update"), "an expired legacy context must not patch webhook configurations")
			}
		})
		It("UT-2764-011 [BR-E2E-001]: parent-context cancellation propagates promptly without convergence-timeout diagnostics (OCR: cancellation is not a convergence timeout)", func() {
			mutating := buildMutating(nil)
			validating := buildValidating(nil)
			clientset = fake.NewSimpleClientset(mutating, validating)

			var invoked [][]string
			origCollector := operatorCAConvergenceCollector
			operatorCAConvergenceCollector = func(ctx context.Context, kubeconfigPath string, args ...string) string {
				invoked = append(invoked, args)
				return collectedDiagnostics
			}
			defer func() { operatorCAConvergenceCollector = origCollector }()

			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			pollCtx, cancelBudget, budgetDeadline := applyOperatorAuthWebhookCAConvergenceBudget(cancelled)
			defer cancelBudget()
			err := pollOperatorAuthWebhookCAConvergence(pollCtx, clientset, convergenceConfig(), []byte(secretCA), budgetDeadline, writer)
			Expect(err).To(MatchError(context.Canceled),
				"a cancelled parent context must propagate as-is, not as a convergence timeout")
			Expect(invoked).To(BeEmpty(),
				"cancellation must not run diagnostic collections, spend the diagnostics budget, or misreport the operator as pre-#701")
		})

		It("UT-2764-012 [BR-E2E-001]: Secret-read budget expiry routes through the timeout diagnostics with a distinct cause (CodeRabbit: no bare Secret-read timeout error)", func() {
			// Deterministic construction (adversarial-plan-review blocker):
			// a ZERO convergence budget means readCtx is already expired when
			// the kubectl Secret read runs, so the expiry branch is taken
			// deterministically regardless of how fast kubectl fails.
			origTimeout := operatorAuthWebhookCAConvergenceTimeout
			operatorAuthWebhookCAConvergenceTimeout = 0
			defer func() { operatorAuthWebhookCAConvergenceTimeout = origTimeout }()

			var invoked [][]string
			origCollector := operatorCAConvergenceCollector
			operatorCAConvergenceCollector = func(ctx context.Context, kubeconfigPath string, args ...string) string {
				invoked = append(invoked, args)
				return collectedDiagnostics
			}
			defer func() { operatorCAConvergenceCollector = origCollector }()

			// A parseable kubeconfig pointing at an unreachable server so
			// client construction succeeds and the Secret read is reached.
			kubeconfigPath := filepath.Join(GinkgoT().TempDir(), "kubeconfig")
			Expect(os.WriteFile(kubeconfigPath, []byte(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: c
  context:
    cluster: c
    user: u
current-context: c
users:
- name: u
  user: {}
`), 0o600)).To(Succeed())
			config := convergenceConfig()
			config.KubeconfigPath = kubeconfigPath

			err := WaitForOperatorAuthWebhookCAConvergence(context.Background(), config, writer)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("timed out reading the authwebhook-tls Secret"),
				"the Secret-read expiry must name the actual stall, not misattribute it to a pre-#701 operator")
			Expect(err.Error()).ToNot(ContainSubstring("verify the operator image includes"),
				"a failed Secret read is not evidence about the operator revision")
			Expect(invoked).To(HaveLen(2),
				"the Secret-read timeout still collects operator logs and application events")
		})
		It("UT-2764-013 [BR-E2E-001]: transient webhook-configuration read errors poll within the budget instead of aborting the deployment (OCR: only budget expiry aborts)", func() {
			mutating := buildMutating(nil)
			validating := buildValidating(nil)
			clientset = fake.NewSimpleClientset(mutating, validating)

			getCalls := 0
			mutatingGVR := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "mutatingwebhookconfigurations"}
			validatingGVR := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingwebhookconfigurations"}
			clientset.PrependReactor("get", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
				getCalls++
				if getCalls <= 2 {
					// A transient non-NotFound error (throttling, connection
					// blip) must not abort: the wait keeps polling.
					return true, nil, errors.New("transient API hiccup")
				}
				// Third poll: the operator converges.
				obj, err := clientset.Tracker().Get(mutatingGVR, "", mutating.Name)
				if err != nil {
					return false, nil, err
				}
				converged := obj.(*admissionregistrationv1.MutatingWebhookConfiguration).DeepCopy()
				for index := range converged.Webhooks {
					converged.Webhooks[index].ClientConfig.CABundle = []byte(secretCA)
				}
				stampOperatorRevision(converged)
				_ = clientset.Tracker().Update(mutatingGVR, converged, "")
				obj, err = clientset.Tracker().Get(validatingGVR, "", validating.Name)
				if err != nil {
					return false, nil, err
				}
				convergedValidating := obj.(*admissionregistrationv1.ValidatingWebhookConfiguration).DeepCopy()
				for index := range convergedValidating.Webhooks {
					convergedValidating.Webhooks[index].ClientConfig.CABundle = []byte(secretCA)
				}
				stampOperatorRevision(convergedValidating)
				_ = clientset.Tracker().Update(validatingGVR, convergedValidating, "")
				return false, nil, nil
			})

			pollCtx, cancelBudget, budgetDeadline := applyOperatorAuthWebhookCAConvergenceBudget(context.Background())
			defer cancelBudget()
			err := pollOperatorAuthWebhookCAConvergence(pollCtx, clientset, convergenceConfig(), []byte(secretCA), budgetDeadline, writer)
			Expect(err).NotTo(HaveOccurred(), "a transient read error must not abort the convergence wait")
			Expect(writer.String()).To(ContainSubstring("retrying within the convergence budget"))
			Expect(writer.String()).To(ContainSubstring("operator converged AuthWebhook webhook CA bundles"))
		})
		It("UT-2764-014 [BR-E2E-001]: a caller's own earlier deadline is never misattributed as a convergence timeout (OCR: parent-deadline misattribution)", func() {
			mutating := buildMutating(nil)
			validating := buildValidating(nil)
			clientset = fake.NewSimpleClientset(mutating, validating)

			var invoked [][]string
			origCollector := operatorCAConvergenceCollector
			operatorCAConvergenceCollector = func(ctx context.Context, kubeconfigPath string, args ...string) string {
				invoked = append(invoked, args)
				return collectedDiagnostics
			}
			defer func() { operatorCAConvergenceCollector = origCollector }()

			// The caller's deadline (50ms) is EARLIER than the 2s convergence
			// budget, so its expiry belongs to the caller: no convergence
			// timeout error, no diagnostics, no pre-#701 misreport.
			parentCtx, cancelParent := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancelParent()
			pollCtx, cancelBudget, zeroBudget := applyOperatorAuthWebhookCAConvergenceBudget(parentCtx)
			defer cancelBudget()
			err := pollOperatorAuthWebhookCAConvergence(pollCtx, clientset, convergenceConfig(), []byte(secretCA), zeroBudget, writer)
			Expect(err).To(MatchError(context.DeadlineExceeded),
				"the caller's own deadline must propagate as-is")
			Expect(err.Error()).ToNot(ContainSubstring("verify the operator image includes"),
				"caller deadline expiry is not evidence about the operator revision")
			Expect(invoked).To(BeEmpty(), "caller deadline expiry must not run convergence diagnostics")
		})

		It("UT-2764-015 [BR-E2E-001]: a polling timeout through the PUBLIC wrapper still returns convergence diagnostics (CodeRabbit: budget identity must survive the wrapper)", func() {
			// The wrapper applies the budget ONCE and carries the identity
			// into polling. Drive the full public path: a successful Secret
			// read (seamed reader) plus an unreachable API server, so polling
			// hits transient read errors until the budget expires — the
			// timeout must surface BOTH diagnostic collections, not a bare
			// context.DeadlineExceeded.
			var invoked [][]string
			origCollector := operatorCAConvergenceCollector
			operatorCAConvergenceCollector = func(ctx context.Context, kubeconfigPath string, args ...string) string {
				invoked = append(invoked, args)
				return collectedDiagnostics
			}
			defer func() { operatorCAConvergenceCollector = origCollector }()
			origReader := operatorAuthWebhookCASecretReader
			operatorAuthWebhookCASecretReader = func(ctx context.Context, kubeconfigPath, namespace string) ([]byte, error) {
				return []byte(secretCA), nil
			}
			defer func() { operatorAuthWebhookCASecretReader = origReader }()

			kubeconfigPath := filepath.Join(GinkgoT().TempDir(), "kubeconfig")
			Expect(os.WriteFile(kubeconfigPath, []byte(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: c
  context:
    cluster: c
    user: u
current-context: c
users:
- name: u
  user: {}
`), 0o600)).To(Succeed())
			config := convergenceConfig()
			config.KubeconfigPath = kubeconfigPath

			err := WaitForOperatorAuthWebhookCAConvergence(context.Background(), config, writer)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("timed out waiting for operator AuthWebhook caBundle convergence"),
				"budget expiry through the wrapper must be a convergence timeout, not a bare context error")
			Expect(err.Error()).To(ContainSubstring("webhook configuration reads kept failing"),
				"the unreachable server is a persistent read failure and the cause must name it")
			Expect(err.Error()).ToNot(BeEquivalentTo(context.DeadlineExceeded.Error()))
			Expect(invoked).To(HaveLen(2), "both diagnostic collections must run on the wrapper's polling-timeout path")
		})

		It("UT-2764-016 [BR-E2E-001]: operatorDeploymentFailure runs all three diagnostic collections under a non-cancelled, bounded context, with each result in its section (CodeRabbit: assert diagnostic execution and context lifetime)", func() {
			// Record the ACTUAL diagnostic invocations and their contexts:
			// the caller's cancellation must not reach them (WithoutCancel)
			// and each context must carry the bounded 30s deadline. Each
			// collection returns a DISTINCT value asserted to land in its
			// own diagnostics section, so discarding any result fails the
			// spec (CodeRabbit r5050962433).
			type invocation struct {
				ctxErr      error
				deadline    time.Time
				hasDeadline bool
				args        []string
			}
			var invoked []invocation
			origCollector := operatorDeploymentFailureCollector
			operatorDeploymentFailureCollector = func(ctx context.Context, kubeconfigPath string, args ...string) string {
				// Snapshot the context state at INVOCATION time: the
				// function's own deferred cancel() invalidates it after
				// return, which is exactly what the assertions must not
				// mistake for caller cancellation.
				deadline, hasDeadline := ctx.Deadline()
				invoked = append(invoked, invocation{ctxErr: ctx.Err(), deadline: deadline, hasDeadline: hasDeadline, args: args})
				return fmt.Sprintf("collection-result-%d", len(invoked))
			}
			defer func() { operatorDeploymentFailureCollector = origCollector }()

			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			config := convergenceConfig()
			before := time.Now()
			err := operatorDeploymentFailure(cancelled, config, "IT-2492-CR-001", errors.New("boom"), writer)
			Expect(err).To(MatchError(ContainSubstring("IT-2492-CR-001: boom")))

			Expect(invoked).To(HaveLen(3), "all three diagnostic collections must execute")
			// Collection-specific commands, in order: CR status, events, dependencies.
			Expect(invoked[0].args).To(ContainElement(operatorCRName), "the first collection reads the Kubernaut CR status")
			Expect(invoked[1].args).To(ContainElement("events"), "the second collection reads application events")
			Expect(invoked[2].args).To(ContainElement("deployments,services,pods"), "the third collection reads workload dependencies")
			for index, call := range invoked {
				Expect(call.ctxErr).ToNot(HaveOccurred(),
					"invocation %d must run under a NON-cancelled context despite the cancelled caller", index)
				Expect(call.hasDeadline).To(BeTrue(), "invocation %d must carry a bounded deadline", index)
				Expect(call.deadline.After(before)).To(BeTrue(), "invocation %d deadline must be in the future", index)
				Expect(call.deadline.Sub(before)).To(BeNumerically("<=", operatorDeploymentFailureDiagnosticsTimeout+time.Second),
					"invocation %d must be bounded by the failure-diagnostics timeout", index)
			}
			// Each collection's DISTINCT result must land in its own
			// diagnostics section — discarding a result now fails the spec.
			output := writer.String()
			sectionValue := func(header, nextHeader string) string {
				start := strings.Index(output, header)
				Expect(start).To(BeNumerically(">=", 0), "diagnostics must contain section %q", header)
				rest := output[start+len(header):]
				end := len(rest)
				if nextHeader != "" {
					if n := strings.Index(rest, nextHeader); n >= 0 {
						end = n
					}
				}
				return rest[:end]
			}
			Expect(sectionValue("--- status ---", "--- conditions ---")).To(ContainSubstring("collection-result-1"),
				"the CR-status result must appear in the status section")
			Expect(sectionValue("--- conditions ---", "--- events ---")).To(ContainSubstring("collection-result-1"),
				"conditions mirror the status collection")
			Expect(sectionValue("--- events ---", "--- dependencies ---")).To(ContainSubstring("collection-result-2"),
				"the events result must appear in the events section")
			Expect(sectionValue("--- dependencies ---", "")).To(ContainSubstring("collection-result-3"),
				"the dependencies result must appear in the dependencies section")
		})

		It("UT-2764-017 [BR-E2E-001]: a first read stalling until the budget names the read failure in the timeout cause (CodeRabbit: retain the current read error)", func() {
			// Zero budget: the context is already expired when the FIRST poll
			// runs, and the reactor surfaces the read error — the timeout
			// cause must carry it, not the generic missing-convergence
			// message. Deterministic: no timing race.
			origTimeout := operatorAuthWebhookCAConvergenceTimeout
			operatorAuthWebhookCAConvergenceTimeout = 0
			defer func() { operatorAuthWebhookCAConvergenceTimeout = origTimeout }()

			mutating := buildMutating(nil)
			validating := buildValidating(nil)
			clientset = fake.NewSimpleClientset(mutating, validating)
			clientset.PrependReactor("get", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, fmt.Errorf("first read stalled: %w", context.DeadlineExceeded)
			})

			var invoked [][]string
			origCollector := operatorCAConvergenceCollector
			operatorCAConvergenceCollector = func(ctx context.Context, kubeconfigPath string, args ...string) string {
				invoked = append(invoked, args)
				return collectedDiagnostics
			}
			defer func() { operatorCAConvergenceCollector = origCollector }()

			pollCtx, cancelBudget, budgetDeadline := applyOperatorAuthWebhookCAConvergenceBudget(context.Background())
			defer cancelBudget()
			err := pollOperatorAuthWebhookCAConvergence(pollCtx, clientset, convergenceConfig(), []byte(secretCA), budgetDeadline, writer)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("webhook configuration reads kept failing"),
				"the timeout cause must name the read path when the first read stalls to the deadline")
			Expect(err.Error()).To(ContainSubstring("first read stalled"),
				"the CURRENT read error must be retained in the cause, not discarded")
			Expect(invoked).To(HaveLen(2), "both diagnostic collections still run on this timeout path")
		})
		It("UT-2764-018 [BR-E2E-001]: the legacy fallback returns its descriptive error whichever clock expires first (CodeRabbit timing correction)", func() {
			// A Secret read longer than one poll period lets the WRAPPER's
			// context expire before the loop timer starts. The loop must
			// still return its descriptive timeout error — never a bare
			// context.DeadlineExceeded. Constructed by passing an
			// already-expired deadline to the loop directly (the equivalent
			// of the read having consumed the entire budget).
			mutating := buildMutating()
			validating := buildValidating()
			clientset = fake.NewSimpleClientset(mutating, validating)

			expiredCtx, cancel := context.WithTimeout(context.Background(), 0)
			defer cancel()
			err := waitAndPatchOperatorAuthWebhookCABundle(expiredCtx, clientset, "kubernaut-system", []byte(secretCA), writer)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("timed out waiting for AuthWebhook webhook configurations"),
				"context expiry must surface the loop's descriptive error, not a bare DeadlineExceeded")
			Expect(err).ToNot(MatchError(context.DeadlineExceeded))
			for _, action := range clientset.Actions() {
				Expect(action.GetVerb()).ToNot(Equal("update"), "an expired legacy context must not patch webhook configurations")
			}
		})
		It("UT-2764-019 [BR-E2E-001]: a read returning after the context expires still gets the descriptive timeout error (CodeRabbit r5051004514 reactor suggestion)", func() {
			// The bot's exact probe: a reactor returning
			// context.DeadlineExceeded simulates a context-aware read that
			// fails AFTER expiry — the loop must return its descriptive
			// timeout error, never the bare context error, and never patch.
			mutating := buildMutating()
			validating := buildValidating()
			clientset = fake.NewSimpleClientset(mutating, validating)
			clientset.PrependReactor("get", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, context.DeadlineExceeded
			})

			err := waitAndPatchOperatorAuthWebhookCABundle(context.Background(), clientset, "kubernaut-system", []byte(secretCA), writer)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(errLegacyAuthWebhookCABundlePatchTimeout),
				"a read failing after context expiry must surface the loop's descriptive timeout error")
			Expect(err.Error()).ToNot(BeEquivalentTo(context.DeadlineExceeded.Error()))
			for _, action := range clientset.Actions() {
				Expect(action.GetVerb()).ToNot(Equal("update"), "an expired legacy context must not patch webhook configurations")
			}
		})
		It("UT-2764-020 [BR-E2E-001]: the Secret-read timeout cause RETAINS the actual read error via %w (OCR: don't discard err)", func() {
			// Zero budget + a seamed reader returning a distinctive error:
			// the wrapper's Secret-read expiry path must chain the read error
			// into the timeout cause, not discard it.
			origTimeout := operatorAuthWebhookCAConvergenceTimeout
			operatorAuthWebhookCAConvergenceTimeout = 0
			defer func() { operatorAuthWebhookCAConvergenceTimeout = origTimeout }()

			origReader := operatorAuthWebhookCASecretReader
			operatorAuthWebhookCASecretReader = func(ctx context.Context, kubeconfigPath, namespace string) ([]byte, error) {
				return nil, errors.New("secret read stalled mysteriously")
			}
			defer func() { operatorAuthWebhookCASecretReader = origReader }()

			var invoked [][]string
			origCollector := operatorCAConvergenceCollector
			operatorCAConvergenceCollector = func(ctx context.Context, kubeconfigPath string, args ...string) string {
				invoked = append(invoked, args)
				return collectedDiagnostics
			}
			defer func() { operatorCAConvergenceCollector = origCollector }()

			config := convergenceConfig() // clientset construction uses the bogus kubeconfig path; it must parse
			kubeconfigPath := filepath.Join(GinkgoT().TempDir(), "kubeconfig")
			Expect(os.WriteFile(kubeconfigPath, []byte(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: c
  context:
    cluster: c
    user: u
current-context: c
users:
- name: u
  user: {}
`), 0o600)).To(Succeed())
			config.KubeconfigPath = kubeconfigPath

			err := WaitForOperatorAuthWebhookCAConvergence(context.Background(), config, writer)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("timed out reading the authwebhook-tls Secret"))
			Expect(err.Error()).To(ContainSubstring("secret read stalled mysteriously"),
				"the actual read error must be retained in the timeout cause, not discarded")
			Expect(invoked).To(HaveLen(2), "both diagnostic collections still run")
		})

		It("UT-2764-021 [BR-E2E-001]: the legacy fallback's Secret read converges on the descriptive sentinel after context expiry (OCR rule)", func() {
			// The wrapper always derives its bound; with the caller's deadline
			// already expired (the read consumed the whole budget), the kubectl
			// Secret read returns context.DeadlineExceeded from os/exec — the
			// wrapper must return the loop's descriptive sentinel, not the
			// bare context error.
			expired, cancel := context.WithTimeout(context.Background(), 0)
			defer cancel()

			kubeconfigPath := filepath.Join(GinkgoT().TempDir(), "kubeconfig")
			Expect(os.WriteFile(kubeconfigPath, []byte(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: c
  context:
    cluster: c
    user: u
current-context: c
users:
- name: u
  user: {}
`), 0o600)).To(Succeed())
			config := convergenceConfig()
			config.KubeconfigPath = kubeconfigPath

			err := ensureOperatorAuthWebhookCABundleLegacy(expired, config, writer)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(errLegacyAuthWebhookCABundlePatchTimeout),
				"a Secret read failing after context expiry must surface the legacy loop's descriptive sentinel")
			Expect(err.Error()).ToNot(BeEquivalentTo(context.DeadlineExceeded.Error()))
		})
	})
})

const collectedDiagnostics = "collected"

func strPtr(value string) *string {
	return &value
}
