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

	Describe("waitForOperatorAuthWebhookCAConvergence", func() {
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

			err := waitForOperatorAuthWebhookCAConvergence(context.Background(), clientset, convergenceConfig(), []byte(secretCA), writer)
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

			err := waitForOperatorAuthWebhookCAConvergence(context.Background(), clientset, convergenceConfig(), []byte(secretCA), writer)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("timed out waiting for operator AuthWebhook caBundle convergence"))

			// Both diagnostic collections must run, each labeled uniquely so
			// removing either call fails this spec (CodeRabbit: assert log and
			// event collection, not a shared header word).
			output := writer.String()
			Expect(output).To(ContainSubstring("collecting operator controller logs (deployment/" + operatorManagerDeploymentName + ")"))
			Expect(output).To(ContainSubstring("collecting application events (kubernaut-system)"))
			commands := operatorCAConvergenceDiagnosticsCommands(convergenceConfig())
			Expect(commands).To(HaveLen(2))
			Expect(commands[0]).To(ContainElement("logs"), "the first collection reads operator controller-manager logs")
			Expect(commands[0]).To(ContainElement("deployment/" + operatorManagerDeploymentName))
			Expect(commands[1]).To(ContainElement("events"), "the second collection reads application events")
			Expect(commands[1]).To(ContainElement("-n"))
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

			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			err := waitForOperatorAuthWebhookCAConvergence(cancelled, clientset, convergenceConfig(), []byte(secretCA), writer)
			Expect(err).To(MatchError(context.Canceled),
				"a cancelled parent context must propagate as-is, not as a convergence timeout")
			Expect(writer.String()).ToNot(ContainSubstring("collecting operator controller logs"),
				"cancellation must not spend the diagnostics budget or misreport the operator as pre-#701")
		})
	})
})

func strPtr(value string) *string {
	return &value
}
