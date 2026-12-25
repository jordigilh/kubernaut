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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// restoreEnvironment restores a test-scoped environment variable to its prior
// value and presence state.
func restoreEnvironment(name, value string, wasSet bool) {
	if wasSet {
		Expect(os.Setenv(name, value)).To(Succeed())
		return
	}
	Expect(os.Unsetenv(name)).To(Succeed())
}

var _ = Describe("issue #2492 operator deployment contracts", func() {
	DescribeTable("UT-2492-CI-001 [BR-PLATFORM-014]: runs the operator workflow preparation without changing source image authority",
		func(image string, valid bool) {
			workflow, err := os.ReadFile("../../.github/workflows/ci-pipeline.yml")
			Expect(err).NotTo(HaveOccurred())
			var document yaml.Node
			Expect(yaml.Unmarshal(workflow, &document)).To(Succeed())
			var prepare string
			var visit func(*yaml.Node)
			visit = func(node *yaml.Node) {
				if node.Kind == yaml.MappingNode {
					var name, run string
					for i := 0; i < len(node.Content); i += 2 {
						switch node.Content[i].Value {
						case "name":
							name = node.Content[i+1].Value
						case "run":
							run = node.Content[i+1].Value
						}
					}
					if name == "Prepare native cross-compile Dockerfile" {
						prepare = run
					}
				}
				for _, child := range node.Content {
					visit(child)
				}
			}
			visit(&document)
			Expect(prepare).NotTo(BeEmpty())
			root := GinkgoT().TempDir()
			operatorRoot := filepath.Join(root, "kubernaut-operator")
			Expect(os.Mkdir(operatorRoot, 0700)).To(Succeed())
			source := "FROM " + image + " AS builder\nARG TARGETARCH\nFROM scratch\n"
			Expect(os.WriteFile(filepath.Join(operatorRoot, "Dockerfile"), []byte(source), 0600)).To(Succeed())
			command := exec.Command("bash", "-c", prepare)
			command.Dir = root
			command.Env = append(os.Environ(), "BUILDPLATFORM=must-not-expand")
			output, err := command.CombinedOutput()
			if !valid {
				Expect(err).To(HaveOccurred(), string(output))
				return
			}
			Expect(err).NotTo(HaveOccurred(), string(output))
			generated, err := os.ReadFile(filepath.Join(operatorRoot, "Dockerfile.ci"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(generated)).To(Equal(strings.Replace(source, "FROM ", "FROM --platform=$BUILDPLATFORM ", 1)))
			original, err := os.ReadFile(filepath.Join(operatorRoot, "Dockerfile"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(original)).To(Equal(source))
		},
		Entry("previous source tag", "registry.access.redhat.com/ubi10/go-toolset:10.2", true),
		Entry("current source tag", "registry.access.redhat.com/ubi10/go-toolset:10.3", true),
		Entry("digest-pinned source", "registry.access.redhat.com/ubi10/go-toolset:10.3@sha256:"+strings.Repeat("a", 64), true),
		Entry("digest-only source", "registry.access.redhat.com/ubi10/go-toolset@sha256:"+strings.Repeat("b", 64), true),
		Entry("unexpected builder fails closed", "unexpected.example/go:latest", false),
	)
	It("UT-2492-ARTIFACT-002 [BR-PLATFORM-014]: resolves the published operator chart and image repositories", func() {
		resolved, err := ResolveDemoOperatorArtifacts(DemoArtifactResolutionInput{ReleaseLine: "1.6.0-rc27"})
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved.OperatorChart).To(Equal("oci://quay.io/kubernaut-ai/kubernaut-operator@sha256:8c28efdef6c2f13650146487e1254df8cf6dafc579046ac73d9d24da64987814"))
		Expect(resolved.OperatorImage).To(Equal("quay.io/kubernaut-ai/kubernaut-operator-image@sha256:bb98764927daef2e8e5feb871187799840174ca1ec35cc991247e94f34931c3a"))
	})
	It("UT-2492-ARTIFACT-001 [BR-PLATFORM-014]: defaults to the pinned rc27 release inputs", func() {
		resolved, err := ResolveDemoOperatorArtifacts(DemoArtifactResolutionInput{})
		Expect(err).NotTo(HaveOccurred())
		// #2764: the source-checkout pin includes kubernaut-operator#701, the
		// first revision whose operator converges the AuthWebhook caBundle the
		// harness now waits for instead of patching.
		Expect(operatorRevision).To(Equal("26a3ea981dcd88bd787f95c2acada7488a5aac7a"))
		Expect(resolved.KubernautVersion).To(Equal("1.6.0-rc27"))
		Expect(resolved.OperatorVersion).To(Equal("1.6.0-rc27"))
		Expect(resolved.OperatorImage).To(Equal("quay.io/kubernaut-ai/kubernaut-operator-image@sha256:bb98764927daef2e8e5feb871187799840174ca1ec35cc991247e94f34931c3a"))
		Expect(resolved.OperatorChart).To(Equal("oci://quay.io/kubernaut-ai/kubernaut-operator@sha256:8c28efdef6c2f13650146487e1254df8cf6dafc579046ac73d9d24da64987814"))
		Expect(resolved.DependencyChart).To(Equal("oci://quay.io/kubernaut-ai/kubernaut-development-dependencies@sha256:53a3155522cab4d743d304badab45863d2b099edbcc30e7a48861a2f5c9bcb2d"))
		Expect(resolved.DependencyChartVersion).To(Equal("0.1.1-run.4"))
	})
	It("UT-2492-016J [BR-PLATFORM-014]: keeps CLI operator repository and tag ahead of the environment image", func() {
		previousImage, hadPreviousImage := os.LookupEnv("KUBERNAUT_OPERATOR_IMAGE")
		previousRoot, hadPreviousRoot := os.LookupEnv("KUBERNAUT_OPERATOR_ROOT")
		previousChart, hadPreviousChart := os.LookupEnv("KUBERNAUT_OPERATOR_CHART_PATH")
		previousDependencyChart, hadPreviousDependencyChart := os.LookupEnv("KUBERNAUT_DEPENDENCY_CHART_PATH")
		previousReleaseLine, hadPreviousReleaseLine := os.LookupEnv("KUBERNAUT_RELEASE_LINE")
		DeferCleanup(func() {
			restoreEnvironment("KUBERNAUT_OPERATOR_IMAGE", previousImage, hadPreviousImage)
			restoreEnvironment("KUBERNAUT_OPERATOR_ROOT", previousRoot, hadPreviousRoot)
			restoreEnvironment("KUBERNAUT_OPERATOR_CHART_PATH", previousChart, hadPreviousChart)
			restoreEnvironment("KUBERNAUT_DEPENDENCY_CHART_PATH", previousDependencyChart, hadPreviousDependencyChart)
			restoreEnvironment("KUBERNAUT_RELEASE_LINE", previousReleaseLine, hadPreviousReleaseLine)
		})
		Expect(os.Setenv("KUBERNAUT_OPERATOR_IMAGE", "env/operator:wrong")).To(Succeed())
		Expect(os.Unsetenv("KUBERNAUT_OPERATOR_ROOT")).To(Succeed())
		Expect(os.Unsetenv("KUBERNAUT_OPERATOR_CHART_PATH")).To(Succeed())
		Expect(os.Unsetenv("KUBERNAUT_DEPENDENCY_CHART_PATH")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_RELEASE_LINE", "1.6.0-rc27")).To(Succeed())

		_, _, operatorImage, _, _, _, err := resolveDemoOperatorDeploymentInputs(context.Background(), DemoHelmOptions{
			OperatorArtifacts: DemoArtifactOverrides{OperatorImageRepository: "localhost/operator", OperatorImageTag: "cli"},
		})

		Expect(err).NotTo(HaveOccurred())
		Expect(operatorImage).To(Equal("localhost/operator:cli"))
	})
	It("UT-2492-016K [BR-PLATFORM-014]: accepts CLI operator selectors for an explicit source checkout", func() {
		previousImage, hadPreviousImage := os.LookupEnv("KUBERNAUT_OPERATOR_IMAGE")
		previousRoot, hadPreviousRoot := os.LookupEnv("KUBERNAUT_OPERATOR_ROOT")
		previousChart, hadPreviousChart := os.LookupEnv("KUBERNAUT_OPERATOR_CHART_PATH")
		previousDependencyChart, hadPreviousDependencyChart := os.LookupEnv("KUBERNAUT_DEPENDENCY_CHART_PATH")
		previousReleaseLine, hadPreviousReleaseLine := os.LookupEnv("KUBERNAUT_RELEASE_LINE")
		DeferCleanup(func() {
			restoreEnvironment("KUBERNAUT_OPERATOR_IMAGE", previousImage, hadPreviousImage)
			restoreEnvironment("KUBERNAUT_OPERATOR_ROOT", previousRoot, hadPreviousRoot)
			restoreEnvironment("KUBERNAUT_OPERATOR_CHART_PATH", previousChart, hadPreviousChart)
			restoreEnvironment("KUBERNAUT_DEPENDENCY_CHART_PATH", previousDependencyChart, hadPreviousDependencyChart)
			restoreEnvironment("KUBERNAUT_RELEASE_LINE", previousReleaseLine, hadPreviousReleaseLine)
		})
		Expect(os.Unsetenv("KUBERNAUT_OPERATOR_IMAGE")).To(Succeed())
		Expect(os.Unsetenv("KUBERNAUT_OPERATOR_ROOT")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_CHART_PATH", "operator-chart")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_DEPENDENCY_CHART_PATH", "dependency-chart")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_RELEASE_LINE", "1.6.0-rc27")).To(Succeed())

		_, _, operatorImage, _, _, _, err := resolveDemoOperatorDeploymentInputs(context.Background(), DemoHelmOptions{
			OperatorArtifacts: DemoArtifactOverrides{OperatorImageRepository: "localhost/operator", OperatorImageTag: "cli"},
		})

		Expect(err).NotTo(HaveOccurred())
		Expect(operatorImage).To(Equal("localhost/operator:cli"))
	})

	It("UT-2492-IMAGE-002 [BR-PLATFORM-014]: exposes the exact operator artifact reload path", func() {
		previous, hadPrevious := os.LookupEnv("KUBERNAUT_OPERATOR_IMAGE_TAR")
		defer func() {
			if hadPrevious {
				_ = os.Setenv("KUBERNAUT_OPERATOR_IMAGE_TAR", previous)
			} else {
				_ = os.Unsetenv("KUBERNAUT_OPERATOR_IMAGE_TAR")
			}
		}()

		Expect(os.Setenv("KUBERNAUT_OPERATOR_IMAGE_TAR", "/tmp/operator.tar")).To(Succeed())
		Expect(operatorImageArtifactPath()).To(Equal("/tmp/operator.tar"))
	})

	It("UT-2492-012 [BR-E2E-001]: mounts writable /tmp only on operator-managed deployments", func() {
		deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/managed-by": "kubernaut-operator"}}}
		deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: "gateway"}}
		Expect(ensureWritableTempVolume(deployment)).To(BeTrue())
		Expect(deployment.Spec.Template.Spec.Containers[0].VolumeMounts).To(ConsistOf(corev1.VolumeMount{Name: operatorRuntimeTempVolumeName, MountPath: "/tmp"}))
		Expect(deployment.Spec.Template.Spec.Volumes).To(ConsistOf(corev1.Volume{Name: operatorRuntimeTempVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}))
		Expect(ensureWritableTempVolume(deployment)).To(BeFalse())

		unmanaged := &appsv1.Deployment{}
		unmanaged.Spec.Template.Spec.Containers = []corev1.Container{{Name: "other"}}
		Expect(ensureWritableTempVolume(unmanaged)).To(BeFalse())

		existing := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/managed-by": "kubernaut-operator"}}}
		existing.Spec.Template.Spec.Containers = []corev1.Container{{Name: "data-storage", VolumeMounts: []corev1.VolumeMount{{Name: "existing-tmp", MountPath: "/tmp"}}}}
		Expect(ensureWritableTempVolume(existing)).To(BeFalse())
	})
	It("IT-2492-CR-002 [BR-E2E-001]: retries writable /tmp patch conflicts against operator reconciliation", func() {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "apifrontend",
				Namespace: "kubernaut-system",
				Labels:    map[string]string{"app.kubernetes.io/managed-by": "kubernaut-operator"},
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "apifrontend"}}}},
			},
		}
		clientset := fake.NewSimpleClientset(deployment)
		conflict := true
		clientset.PrependReactor("update", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if conflict {
				conflict = false
				return true, nil, apierrors.NewConflict(appsv1.Resource("deployments"), deployment.Name, errors.New("operator reconciliation won the update race"))
			}
			return false, nil, nil
		})

		updated, changed, err := ensureWritableTempVolumeWithRetry(context.Background(), clientset, deployment.Namespace, deployment.Name)

		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeTrue())
		Expect(deploymentHasWritableTemp(updated)).To(BeTrue())
		persisted, getErr := clientset.AppsV1().Deployments(deployment.Namespace).Get(context.Background(), deployment.Name, metav1.GetOptions{})
		Expect(getErr).NotTo(HaveOccurred())
		Expect(deploymentHasWritableTemp(persisted)).To(BeTrue())
	})
	It("UT-2492-001 [BR-PLATFORM-014]: records exact operator provenance", func() {
		data, err := BuildOperatorProvenanceJSON(OperatorArtifactProvenance{
			Repository:    "jordigilh/kubernaut-operator",
			RequestedRef:  "ad80481c3fb7cd1ea3c9d29c26b3d9a36a360906",
			ResolvedSHA:   "ad80481c3fb7cd1ea3c9d29c26b3d9a36a360906",
			ImageRef:      "localhost/kubernaut-operator:cebebf7",
			ImageDigest:   "sha256:operator",
			ChartRevision: "ad80481c3fb7cd1ea3c9d29c26b3d9a36a360906",
			UpstreamSHA:   "upstream-app-sha",
			WorkflowURL:   "https://github.example/runs/1",
			Profile:       "generic-kind-v1.6",
		})
		Expect(err).NotTo(HaveOccurred())
		var decoded map[string]string
		Expect(json.Unmarshal(data, &decoded)).To(Succeed())
		Expect(decoded).To(HaveKeyWithValue("resolvedSHA", "ad80481c3fb7cd1ea3c9d29c26b3d9a36a360906"))
		Expect(decoded).To(HaveKeyWithValue("imageDigest", "sha256:operator"))
		Expect(decoded).To(HaveKeyWithValue("profile", "generic-kind-v1.6"))
	})

	It("UT-2492-002 [BR-E2E-001]: accepts the complete 16-key operand map", func() {
		Expect(ValidateOperatorOperandImageMap(testOperatorOperandImages())).To(Succeed())
	})

	It("UT-2492-003 [BR-E2E-001]: rejects an incomplete operand map instead of falling back", func() {
		images := testOperatorOperandImages()
		delete(images, "console")
		Expect(ValidateOperatorOperandImageMap(images)).To(MatchError(ContainSubstring("console")))
	})

	It("UT-2492-004 [BR-PLATFORM-014]: renders exact operator image and relatedImages without latest", func() {
		args := BuildOperatorChartArgs(OperatorChartInstallOptions{
			Namespace:     "kubernaut-system",
			ChartPath:     "oci://example/charts/kubernaut-operator",
			ChartVersion:  "1.6.0-rc9",
			OperatorRef:   "localhost/kubernaut-operator@sha256:operator",
			RelatedImages: testOperatorOperandImages(),
		})
		joined := strings.Join(args, " ")
		Expect(joined).To(ContainSubstring("oci://example/charts/kubernaut-operator"))
		Expect(joined).To(ContainSubstring("--version 1.6.0-rc9"))
		Expect(joined).To(ContainSubstring("relatedImages.GATEWAY"))
		Expect(joined).To(ContainSubstring("sha256:operator"))
		Expect(joined).NotTo(ContainSubstring("latest"))
	})

	It("UT-2492-007 [BR-PLATFORM-014]: clears a stale digest for tag image overrides", func() {
		args := BuildOperatorChartArgs(OperatorChartInstallOptions{
			Namespace:     "kubernaut-system",
			ChartPath:     "oci://example/charts/kubernaut-operator",
			ChartVersion:  "1.6.0-rc30",
			OperatorRef:   "quay.io/kubernaut-ai/kubernaut-operator-image:1.6.0-rc30",
			RelatedImages: testOperatorOperandImages(),
		})
		joined := strings.Join(args, " ")
		Expect(joined).To(ContainSubstring("--set-string image.tag=1.6.0-rc30"))
		Expect(args).To(ContainElement("image.digest="))
	})

	It("UT-2492-005 [BR-E2E-001]: bootstrap arguments do not install a CR or application chart", func() {
		args := BuildOperatorBootstrapArgs(OperatorBootstrapOptions{
			Namespace: "kubernaut-system",
			ChartPath: "/artifacts/charts/kubernaut-operator",
		})
		joined := strings.Join(args, " ")
		Expect(joined).To(ContainSubstring("kubernaut-operator"))
		Expect(joined).NotTo(ContainSubstring("charts/kubernaut "))
		Expect(joined).NotTo(ContainSubstring("kind: Kubernaut"))
	})

	It("UT-2492-006 [BR-E2E-001]: dependency arguments own PostgreSQL and Valkey only", func() {
		args := BuildOperatorDependencyArgs(OperatorDependencyOptions{
			Namespace:       "kubernaut-system",
			ChartPath:       "oci://example/kubernaut-development-dependencies",
			ChartVersion:    "0.1.1-run.4",
			PostgreSQLImage: "docker.io/library/postgres:16.4@sha256:postgres",
			ValkeyImage:     "docker.io/valkey/valkey:8.0.2@sha256:valkey",
		})
		joined := strings.Join(args, " ")
		Expect(joined).To(ContainSubstring("--version 0.1.1-run.4"))
		Expect(joined).To(ContainSubstring("kubernaut-development-dependencies"))
		Expect(joined).To(ContainSubstring("postgresql.image.digest"))
		Expect(joined).To(ContainSubstring("valkey.image.digest"))
		Expect(joined).NotTo(ContainSubstring("fixtures."))
		Expect(joined).NotTo(ContainSubstring("client-secret"))
		Expect(joined).NotTo(ContainSubstring("charts/kubernaut/"))
	})

	It("UT-INFRA-2576-001 [BR-PLATFORM-014]: provisions application fixtures outside dependency Helm values", func() {
		llmManifest, err := buildOperatorLLMCredentialsManifest("kubernaut-system", "llm-credentials-primary", []byte("synthetic-key"))
		Expect(err).NotTo(HaveOccurred())
		var llmSecret corev1.Secret
		Expect(json.Unmarshal([]byte(llmManifest), &llmSecret)).To(Succeed())
		Expect(llmSecret.Type).To(Equal(corev1.SecretTypeOpaque))
		llmAPIKeyMatches := string(llmSecret.Data["api_key"]) == "synthetic-key"
		Expect(llmAPIKeyMatches).To(BeTrue(), "LLM Secret api_key must match the synthetic test key")
		Expect(llmSecret.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "setup-demo-infra"))
		Expect(llmSecret.Labels).To(HaveKeyWithValue("kubernaut.ai/e2e-owner", operatorOwnerLabel))

		policyManifest, err := buildOperatorPolicyConfigMapManifest("kubernaut-system", "aianalysis-policy", "approval.rego", "package aianalysis.approval\n")
		Expect(err).NotTo(HaveOccurred())
		var policy corev1.ConfigMap
		Expect(json.Unmarshal([]byte(policyManifest), &policy)).To(Succeed())
		Expect(policy.Data).To(HaveKeyWithValue("approval.rego", "package aianalysis.approval\n"))
		Expect(policy.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "setup-demo-infra"))
		Expect(policy.Labels).To(HaveKeyWithValue("kubernaut.ai/e2e-owner", operatorOwnerLabel))

		signalManifest, err := buildOperatorPolicyConfigMapManifest("kubernaut-system", "signalprocessing-policy", "policy.rego", "package signalprocessing\n")
		Expect(err).NotTo(HaveOccurred())
		var signalPolicy corev1.ConfigMap
		Expect(json.Unmarshal([]byte(signalManifest), &signalPolicy)).To(Succeed())
		Expect(signalPolicy.Data).To(HaveKeyWithValue("policy.rego", "package signalprocessing\n"))
	})

	It("UT-INFRA-2574-004 [BR-PLATFORM-014]: Console OIDC fixture uses exact operator and realm references", func() {
		consoleManifest, err := BuildDemoConsoleOIDCSecretManifest("kubernaut-system")
		Expect(err).NotTo(HaveOccurred())
		var consoleSecret corev1.Secret
		Expect(json.Unmarshal([]byte(consoleManifest), &consoleSecret)).To(Succeed())
		Expect(consoleSecret.StringData["client-id"]).To(Equal("kubernaut-console"))
		consoleClientSecretMatches := consoleSecret.StringData["client-secret"] == "e2e-console-secret"
		Expect(consoleClientSecretMatches).To(BeTrue(), "console client-secret must match the realm client secret")
		consoleCookieSecretMatches := consoleSecret.StringData["cookie-secret"] == "01234567890123456789012345678901"
		Expect(consoleCookieSecretMatches).To(BeTrue(), "console cookie-secret must match the expected cookie secret")
		Expect(consoleSecret.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "setup-demo-infra"))
		Expect(consoleSecret.Labels).To(HaveKeyWithValue("kubernaut.ai/e2e-owner", operatorOwnerLabel))
		Expect(strings.Contains(consoleManifest, "e2e-client")).To(BeFalse(), "console Secret manifest must not reference e2e-client")
	})

	It("UT-2492-006B [BR-E2E-001]: renders Valkey mTLS references for the dependency chart", func() {
		options := testOperatorCROptions()
		options.ValkeyTLS = &OperatorValkeyTLSOptions{Enabled: true, CASecretName: "valkey-ca", ClientCertSecretName: "valkey-tls-client"}
		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("enabled: true"))
		Expect(manifest).To(ContainSubstring("caSecretName: valkey-ca"))
		Expect(manifest).To(ContainSubstring("clientCertSecretName: valkey-tls-client"))
	})

	It("UT-2492-007 [BR-E2E-001]: renders the minimal required CR plus explicit profile settings", func() {
		manifest, err := BuildKubernautCRManifest(testOperatorCROptions())
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("apiVersion: kubernaut.ai/v1alpha2"))
		Expect(manifest).To(ContainSubstring("secretName: postgresql-secret"))
		Expect(manifest).To(ContainSubstring("configMapName: aianalysis-policy"))
		Expect(manifest).To(ContainSubstring("configMapName: signalprocessing-policy"))
		Expect(manifest).To(ContainSubstring("confidenceThreshold: 0.85"))
		Expect(manifest).To(ContainSubstring("provider: openai"))
		Expect(manifest).To(ContainSubstring("kubernautAgent:"))
		Expect(manifest).To(MatchRegexp(`(?m)^\s+apiFrontend:\s*\n\s+enabled: true\s`))
		Expect(manifest).To(ContainSubstring("monitoring:"))
		Expect(manifest).To(ContainSubstring("caCertSecretRef:"))
		Expect(manifest).To(ContainSubstring("name: monitoring-client-ca"))
		Expect(manifest).NotTo(ContainSubstring("pullPolicy:"))
		Expect(manifest).NotTo(ContainSubstring("port: 5432"))
		Expect(manifest).To(ContainSubstring("sslMode: require"))
		Expect(manifest).NotTo(ContainSubstring("maxTurns:"))
		Expect(manifest).NotTo(ContainSubstring("rateLimit:"))
		Expect(manifest).NotTo(ContainSubstring("workflowNamespace:"))
		Expect(strings.Count(manifest, "\n")).To(BeNumerically("<", 60), "the user-authored CR must remain a small contract; operator defaults belong to the operator")
		minimal := testOperatorCROptions()
		minimal.Monitoring = OperatorMonitoringOptions{}
		minimalManifest, minimalErr := BuildKubernautCRManifest(minimal)
		Expect(minimalErr).NotTo(HaveOccurred())
		Expect(minimalManifest).NotTo(ContainSubstring("monitoring:"))
	})

	It("UT-AF-2584-INFRA-001 [BR-AI-088, SI-10]: requires an explicit policy-read confidence threshold", func() {
		options := testOperatorCROptions()
		options.AIAnalysisConfidenceThreshold = ""

		_, err := BuildKubernautCRManifest(options)
		Expect(err).To(MatchError("kubernaut CR requires an AIAnalysis confidence threshold"))
	})

	It("UT-AF-2584-INFRA-002 [BR-AI-088, SI-10]: rejects invalid policy-read confidence thresholds", func() {
		for _, threshold := range []string{"not-a-number", "0", "-0.1", "1.1", "NaN", "+Inf", "-Inf"} {
			options := testOperatorCROptions()
			options.AIAnalysisConfidenceThreshold = threshold

			_, err := BuildKubernautCRManifest(options)
			Expect(err).To(MatchError(ContainSubstring("confidence threshold in (0, 1]")), threshold)
		}
	})

	It("UT-AF-2584-INFRA-003 [BR-AI-088]: renders a valid confidence threshold numerically in the CR", func() {
		options := testOperatorCROptions()
		options.AIAnalysisConfidenceThreshold = "0.850"

		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("confidenceThreshold: 0.85"))
		Expect(manifest).NotTo(ContainSubstring(`confidenceThreshold: "0.850"`))
	})

	It("UT-2492-007B [BR-PLATFORM-014]: explicitly enables API Frontend when the demo requests it", func() {
		manifest, err := BuildKubernautCRManifest(testOperatorCROptions())
		Expect(err).NotTo(HaveOccurred())
		var decoded operatorCRManifest
		Expect(yaml.Unmarshal([]byte(manifest), &decoded)).To(Succeed())
		Expect(decoded.Spec.APIFrontend).NotTo(BeNil())
		Expect(decoded.Spec.APIFrontend.Enabled).NotTo(BeNil())
		Expect(*decoded.Spec.APIFrontend.Enabled).To(BeTrue())
	})

	It("UT-2570-identity-001 [BR-AUDIT-005]: renders an explicitly configured Dex username mapping", func() {
		options := testOperatorCROptions()
		options.JWKSURL = "https://idp.example.com/keys"
		options.APIFrontendUsernameClaim = "claims.email"
		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		var decoded operatorCRManifest
		Expect(yaml.Unmarshal([]byte(manifest), &decoded)).To(Succeed())
		Expect(decoded.Spec.APIFrontend.Auth.JWTProviders).To(Equal([]operatorJWTProviderSpec{{
			Name: "e2e", IssuerURL: options.IssuerURL, JWKSURL: options.JWKSURL,
			Audiences:     []string{options.Audience},
			ClaimMappings: operatorJWTClaimMappings{Username: "claims.email", Groups: "claims.groups"},
		}}))
		options.JWKSURL = ""
		_, err = BuildKubernautCRManifest(options)
		Expect(err).To(MatchError(ContainSubstring("JWKS URL")))
	})

	It("UT-2492-007C [BR-E2E-001]: explicitly enables configured monitoring endpoints", func() {
		manifest, err := BuildKubernautCRManifest(testOperatorCROptions())
		Expect(err).NotTo(HaveOccurred())
		var decoded operatorCRManifest
		Expect(yaml.Unmarshal([]byte(manifest), &decoded)).To(Succeed())
		Expect(decoded.Spec.Monitoring).NotTo(BeNil())
		Expect(decoded.Spec.Monitoring.Prometheus).NotTo(BeNil())
		Expect(decoded.Spec.Monitoring.Prometheus.Enabled).NotTo(BeNil())
		Expect(*decoded.Spec.Monitoring.Prometheus.Enabled).To(BeTrue())
		Expect(decoded.Spec.Monitoring.AlertManager).NotTo(BeNil())
		Expect(decoded.Spec.Monitoring.AlertManager.Enabled).NotTo(BeNil())
		Expect(*decoded.Spec.Monitoring.AlertManager.Enabled).To(BeTrue())
	})

	It("UT-2492-TLS-001 [BR-E2E-001]: provides the manual-TLS trust bundle expected by API Frontend", func() {
		manifest := BuildOperatorTLSTrustBundleManifest("kubernaut-system", []byte("CA DATA\n"))
		Expect(manifest).To(ContainSubstring("kind: ConfigMap"))
		Expect(manifest).To(ContainSubstring("name: inter-service-trust-bundle"))
		Expect(manifest).To(ContainSubstring("service-ca.crt:"))
		Expect(manifest).To(ContainSubstring("CA DATA"))
	})

	It("UT-2492-TLS-002 [BR-E2E-001]: preserves the legacy inter-service CA alias for E2E helpers", func() {
		manifest := BuildOperatorInterServiceCAManifest("kubernaut-system", []byte("CA DATA\n"))
		Expect(manifest).To(ContainSubstring("name: inter-service-ca"))
		Expect(manifest).To(ContainSubstring("ca.crt:"))
		Expect(manifest).To(ContainSubstring("CA DATA"))
	})

	It("UT-2492-007A [BR-E2E-001]: renders KA investigation capacity when explicitly requested", func() {
		options := testOperatorCROptions()
		options.MaxConcurrentInvestigations = 50
		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("maxConcurrentInvestigations: 50"))
	})

	It("UT-2492-008 [BR-E2E-001]: requires Running, positive conditions, services, and EndpointSlices", func() {
		snapshot := OperatorStatusSnapshot{
			Phase: "Running",
			Conditions: map[string]string{
				"BYOValidated": "True", "MigrationComplete": "True", "ServicesDeployed": "True", "TLSReady": "True",
			},
			Services:       map[string]bool{"gateway": true, "datastorage": true, "apifrontend": true},
			EndpointSlices: map[string]bool{"gateway-service": true, "data-storage-service": true, "apifrontend": true},
		}
		Expect(OperatorStatusReady(snapshot, []string{"gateway", "datastorage", "apifrontend"}, []string{"gateway-service", "data-storage-service", "apifrontend"})).To(Succeed())
		snapshot.Phase = "Ready"
		Expect(OperatorStatusReady(snapshot, []string{"gateway"}, []string{"gateway-service"})).NotTo(Succeed())
	})

	It("UT-2492-009 [BR-E2E-001]: leaves CR image overrides absent unless explicitly requested", func() {
		manifest, err := BuildKubernautCRManifest(testOperatorCROptions())
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).NotTo(ContainSubstring("overrides:"))
		options := testOperatorCROptions()
		options.ImageOverrides = map[string]string{"gateway": "mirror.example/gateway@sha256:custom"}
		manifest, err = BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("mirror.example/gateway@sha256:custom"))
	})

	It("UT-2492-010 [BR-E2E-001]: references externally prepared manual TLS material", func() {
		manifest, err := BuildKubernautCRManifest(testOperatorCROptions())
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("mode: manual"))
		Expect(manifest).To(ContainSubstring("internalCASecretName: kubernaut-internal-ca"))
		Expect(manifest).To(ContainSubstring("gateway-tls"))
		Expect(manifest).NotTo(ContainSubstring("extraSANs:"))
	})

	It("UT-2492-010A [BR-E2E-001]: rejects removed TLS source modes instead of silently rewriting them", func() {
		options := testOperatorCROptions()
		options.TLS.Mode = "DevelopmentSelfSigned"
		_, err := BuildKubernautCRManifest(options)
		Expect(err).To(MatchError(`kubernaut CR supports only the v1alpha2 manual TLS mode, got "DevelopmentSelfSigned"`))
	})

	It("UT-2492-010B [BR-PLATFORM-014]: requires an explicit HTTPS Console callback URL", func() {
		options := testOperatorCROptions()
		options.ConsoleEnabled = true
		options.ConsoleAuthSecretName = "kubernaut-console-oidc"
		_, err := BuildKubernautCRManifest(options)
		Expect(err).To(MatchError("kubernaut CR requires an HTTPS Console redirect URL when Console is enabled"))
	})

	It("UT-2492-010C [BR-E2E-001]: includes every operator serving identity in manual TLS", func() {
		options := testOperatorCROptions()
		options.Fleet = &OperatorFleetOptions{Enabled: true, WriteCredentialsSecret: "fleet-write"}
		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("authwebhook: authwebhook-tls"))
		Expect(manifest).To(ContainSubstring("fleetmetadatacache: fleetmetadatacache-tls"))
	})

	It("UT-2492-010D [BR-E2E-001]: signs AuthWebhook with both service DNS identities", func() {
		names := qualificationServiceDNSNames("authwebhook-service", "kubernaut-system")
		Expect(names).To(ContainElements(
			"authwebhook-service",
			"authwebhook-service.kubernaut-system",
			"authwebhook-service.kubernaut-system.svc",
			"authwebhook-service.kubernaut-system.svc.cluster.local",
			"authwebhook",
			"authwebhook.kubernaut-system",
			"authwebhook.kubernaut-system.svc",
			"authwebhook.kubernaut-system.svc.cluster.local",
		))
	})

	It("UT-2492-011 [BR-E2E-001]: renders narrow test-owned adapter selectors and named target ports", func() {
		manifest, err := BuildOperatorExposureManifest(OperatorExposurePlan{
			Namespace: "kubernaut-system",
			Adapters:  []OperatorExposureAdapter{{Name: "kubernaut-e2e-gateway-nodeport", Component: "gateway", ServiceName: "gateway-service", NodePort: 31080, HostPort: 31080}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("kubernaut.ai/e2e-owner: upstream-2492"))
		Expect(manifest).To(ContainSubstring("app.kubernetes.io/managed-by: kubernaut-operator"))
		Expect(manifest).To(ContainSubstring("targetPort: https"))
		Expect(manifest).NotTo(ContainSubstring("ownerReferences:"))
	})

	It("UT-2492-020 [BR-E2E-001]: renders the Kind host gateway as an ingress CIDR for exposed components", func() {
		options := testOperatorCROptions()
		options.NetworkPolicies = OperatorNetworkPolicyOptions{IngressCIDRs: []string{"10.89.0.1/32"}}
		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("networkPolicies:"))
		Expect(manifest).To(ContainSubstring("gateway:"))
		Expect(manifest).To(ContainSubstring("apifrontend:"))
		Expect(manifest).To(ContainSubstring("datastorage:"))
		Expect(manifest).To(ContainSubstring("kubernautAgent:"))
		Expect(manifest).To(ContainSubstring("- 10.89.0.1/32"))
	})

	It("UT-2492-021 [BR-E2E-001]: extracts an IPv4 Kind bridge gateway from the node route", func() {
		gateway, err := parseKindIPv4DefaultGateway("default via 10.89.0.1 dev eth0 proto static metric 100\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(gateway).To(Equal("10.89.0.1"))
	})

	It("UT-2492-034 [BR-SECURITY-001]: isolates the operator manager namespace from application workloads", func() {
		Expect(operatorNamespaceForConfig(OperatorDeploymentConfig{Namespace: "kubernaut-system"})).To(Equal("kubernaut-operator-system"))
		Expect(operatorNamespaceForConfig(OperatorDeploymentConfig{OperatorNamespace: "custom-operator-system"})).To(Equal("custom-operator-system"))
	})

	It("UT-2492-012 [BR-E2E-001]: records CA-verified exposure evidence", func() {
		evidence := OperatorExposureEvidence{NodeAddress: "127.0.0.1", Hostname: "kubernaut-e2e.local", CAPath: "/tmp/inter-service-ca.pem", Adapters: []OperatorExposureAdapter{{Name: "gateway", NodePort: 31080, HostPort: 31080}}}
		data, err := BuildOperatorExposureEvidenceJSON(evidence)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("inter-service-ca.pem"))
		Expect(string(data)).To(ContainSubstring("31080"))
		Expect(string(data)).NotTo(ContainSubstring("InsecureSkipVerify"))
	})

	It("UT-2492-READINESS-001 [BR-PLATFORM-014]: treats non-success readiness responses as not ready", func() {
		Expect(operatorExposureHTTPReady(200)).To(BeTrue())
		Expect(operatorExposureHTTPReady(204)).To(BeTrue())
		Expect(operatorExposureHTTPReady(429)).To(BeFalse())
		Expect(operatorExposureHTTPReady(503)).To(BeFalse())
		Expect(operatorExposureRequiresHTTPReady("datastorage")).To(BeTrue())
		Expect(operatorExposureRequiresHTTPReady("apifrontend")).To(BeTrue())
		Expect(operatorExposureRequiresHTTPReady("gateway")).To(BeFalse())
		Expect(operatorExposureRequiresHTTPReady("kubernautagent")).To(BeFalse())
	})

	It("UT-2492-013 [BR-E2E-001]: appends allocated mappings before Kind creation", func() {
		config, err := appendKindPortMappings("kind: Cluster\nnodes:\n- role: control-plane\n  kubeadmConfigPatches:\n", []KindPortMapping{{ContainerPort: 31080, HostPort: 31080}})
		Expect(err).NotTo(HaveOccurred())
		Expect(config).To(ContainSubstring("containerPort: 31080"))
		Expect(strings.Index(config, "containerPort: 31080")).To(BeNumerically("<", strings.Index(config, "kubeadmConfigPatches")))
	})

	It("UT-2492-014 [BR-FLEET-004]: keeps Fleet read and write OAuth2 references separate", func() {
		options := testOperatorCROptions()
		options.Fleet = &OperatorFleetOptions{Enabled: true, ReadCredentialsSecret: "fleet-read", WriteCredentialsSecret: "fleet-write", GatewayEndpoint: "https://mcp.example/mcp", GatewayType: "eaigw", ScopeBackend: "fleetmetadatacache"}
		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).To(ContainSubstring("credentialsSecretRef: fleet-read"))
		Expect(manifest).To(ContainSubstring("oauth2CredentialsSecretRef: fleet-write"))
	})

	It("UT-2758-001 [BR-PLATFORM-014]: fleet CR renders scopeCheck.backend when explicitly set for a pre-#647 operator", func() {
		options := testOperatorCROptions()
		options.Fleet = &OperatorFleetOptions{Enabled: true, ReadCredentialsSecret: "fleet-read", WriteCredentialsSecret: "fleet-write", GatewayEndpoint: "https://mcp.example/mcp", GatewayType: "eaigw", ScopeBackend: operatorFleetScopeBackendFMC}
		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		var rendered operatorCRManifest
		Expect(yaml.Unmarshal([]byte(manifest), &rendered)).To(Succeed())
		Expect(rendered.Spec.Fleet).NotTo(BeNil())
		Expect(rendered.Spec.Fleet.ScopeCheck).NotTo(BeNil())
		Expect(rendered.Spec.Fleet.ScopeCheck.Backend).To(Equal(operatorFleetScopeBackendFMC))
	})

	It("UT-2758-002 [BR-PLATFORM-014]: fleet CR omits scopeCheck when no backend is set, for a post-#647 operator", func() {
		options := testOperatorCROptions()
		options.Fleet = &OperatorFleetOptions{Enabled: true, ReadCredentialsSecret: "fleet-read", WriteCredentialsSecret: "fleet-write", GatewayEndpoint: "https://mcp.example/mcp", GatewayType: "eaigw"}
		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		var rendered operatorCRManifest
		Expect(yaml.Unmarshal([]byte(manifest), &rendered)).To(Succeed())
		Expect(rendered.Spec.Fleet).NotTo(BeNil())
		Expect(rendered.Spec.Fleet.ScopeCheck).To(BeNil())
		Expect(manifest).NotTo(ContainSubstring("scopeCheck"))
	})

	It("UT-2758-003 [BR-PLATFORM-014]: fleet CR rejects the acm scopeCheck backend the renderer cannot fully specify", func() {
		options := testOperatorCROptions()
		options.Fleet = &OperatorFleetOptions{Enabled: true, ReadCredentialsSecret: "fleet-read", WriteCredentialsSecret: "fleet-write", GatewayEndpoint: "https://mcp.example/mcp", GatewayType: "eaigw", ScopeBackend: "acm"}
		_, err := BuildKubernautCRManifest(options)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("scopeCheck.acm endpoint and token Secret references"))
	})

	It("UT-2758-004 [BR-PLATFORM-014]: non-fleet CR renders no fleet block or scopeCheck", func() {
		options := testOperatorCROptions()
		manifest, err := BuildKubernautCRManifest(options)
		Expect(err).NotTo(HaveOccurred())
		var rendered operatorCRManifest
		Expect(yaml.Unmarshal([]byte(manifest), &rendered)).To(Succeed())
		Expect(rendered.Spec.Fleet).To(BeNil())
		Expect(manifest).NotTo(ContainSubstring("scopeCheck"))
	})

	It("UT-2492-015 [BR-PLATFORM-014]: diagnostic output contains the complete failure contract", func() {
		diagnostic := BuildOperatorDiagnostics(OperatorDiagnosticInput{Scenario: "IT-2492-CR-001", OperatorSHA: "cebebf7", OperatorImage: "operator@sha256:operator", CRManifest: "kind: Kubernaut", Status: "phase: Error", Conditions: "TLSReady=False", Events: "Warning ReconcileFailed", Dependencies: "postgresql Ready=false"})
		Expect(diagnostic).To(ContainSubstring("IT-2492-CR-001"))
		Expect(diagnostic).To(ContainSubstring("operator@sha256:operator"))
		Expect(diagnostic).To(ContainSubstring("kind: Kubernaut"))
		Expect(diagnostic).To(ContainSubstring("postgresql Ready=false"))
	})

	It("UT-2492-016 [BR-PLATFORM-014]: explicit demo artifact overrides win", func() {
		resolved, err := ResolveDemoOperatorArtifacts(DemoArtifactResolutionInput{ReleaseLine: "1.6", Explicit: DemoArtifactOverrides{OperatorImage: "operator@sha256:explicit", OperatorChart: "oci://example/operator", KubernautVersion: "1.6.0-rc9"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved.OperatorImage).To(Equal("operator@sha256:explicit"))
		Expect(resolved.OperatorChart).To(Equal("oci://example/operator"))
		Expect(resolved.KubernautVersion).To(Equal("1.6.0-rc9"))
	})
	It("UT-2492-016D [BR-PLATFORM-014]: rejects an unpaired operator release without a chart override", func() {
		_, err := ResolveDemoOperatorArtifacts(DemoArtifactResolutionInput{ReleaseLine: "1.6.0-rc28"})
		Expect(err).To(MatchError(`operator version "1.6.0-rc28" requires an explicit operator chart override`))
	})
	It("UT-2492-016E [BR-PLATFORM-014]: reads a bare relative local chart version", func() {
		chartDir, err := os.MkdirTemp(".", "operator-chart-")
		Expect(err).NotTo(HaveOccurred())
		GinkgoT().Cleanup(func() { _ = os.RemoveAll(chartDir) })
		Expect(os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nversion: 1.6.0-rc28\n"), 0o600)).To(Succeed())
		Expect(filepath.IsAbs(chartDir)).To(BeFalse())
		Expect(chartVersionOrDefault(chartDir, "fallback")).To(Equal("1.6.0-rc28"))
	})

	It("UT-2492-017 [BR-PLATFORM-014]: rejects dirty explicit operator source", func() {
		tmpDir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(tmpDir, ".git-dirty-marker"), []byte("x"), 0o600)).To(Succeed())
		Expect(ValidateOperatorSourceCheckout(tmpDir, " M charts/kubernaut-operator/values.yaml")).To(MatchError(ContainSubstring("dirty")))
	})

	It("UT-2492-016A [BR-PLATFORM-014]: records explicit operator ref and digest overrides", func() {
		resolved, err := ResolveDemoOperatorArtifacts(DemoArtifactResolutionInput{
			ReleaseLine: "1.6",
			Explicit: DemoArtifactOverrides{
				OperatorVersion:     "1.6.0-rc9",
				OperatorImage:       "quay.io/example/operator",
				OperatorDigest:      "sha256:operator",
				OperatorChart:       "oci://quay.io/example/operator",
				OperatorChartDigest: "sha256:chart",
				OperatorRef:         "9dc9394fd1844be4f4d4adb89db9a881dbc066ed",
				KubernautVersion:    "1.6.0-rc9",
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved.OperatorImage).To(Equal("quay.io/example/operator@sha256:operator"))
		Expect(resolved.OperatorChart).To(Equal("oci://quay.io/example/operator@sha256:chart"))
		Expect(resolved.OperatorRef).To(Equal("9dc9394fd1844be4f4d4adb89db9a881dbc066ed"))
		Expect(resolved.OperatorVersion).To(Equal("1.6.0-rc9"))
	})
	It("UT-2492-016F [BR-PLATFORM-014]: explicit digests replace pinned default artifacts", func() {
		resolved, err := ResolveDemoOperatorArtifacts(DemoArtifactResolutionInput{Explicit: DemoArtifactOverrides{
			OperatorDigest:      "sha256:operator-override",
			OperatorChartDigest: "sha256:chart-override",
		}})
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved.OperatorImage).To(HaveSuffix("@sha256:operator-override"))
		Expect(resolved.OperatorChart).To(HaveSuffix("@sha256:chart-override"))
	})

	It("UT-2492-016B [BR-PLATFORM-014]: keeps dependency, operator, and service artifact layers independent", func() {
		resolved, err := ResolveDemoOperatorArtifacts(DemoArtifactResolutionInput{
			ReleaseLine: "1.6",
			Explicit: DemoArtifactOverrides{
				OperatorImageRepository: "localhost/kubernaut-operator",
				OperatorImageTag:        "operator-3838",
				DependencyChart:         "oci://registry.example/kubernaut-development-dependencies",
				DependencyChartVersion:  "0.2.0",
				DependencyChartDigest:   "sha256:dependencies",
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved.OperatorImage).To(Equal("localhost/kubernaut-operator:operator-3838"))
		Expect(resolved.DependencyChart).To(Equal("oci://registry.example/kubernaut-development-dependencies@sha256:dependencies"))
		Expect(resolved.DependencyChartVersion).To(Equal("0.2.0"))
	})

	It("UT-2492-016G [BR-PLATFORM-014]: resolves a tag-only operator override from the default repository", func() {
		resolved, err := ResolveDemoOperatorArtifacts(DemoArtifactResolutionInput{
			Explicit: DemoArtifactOverrides{OperatorImageTag: "operator-3838"},
		})

		Expect(err).NotTo(HaveOccurred())
		Expect(resolved.OperatorImage).To(Equal("quay.io/kubernaut-ai/kubernaut-operator-image:operator-3838"))
	})
	It("UT-2492-016C [BR-PLATFORM-014]: applies explicit CLI artifact values over YAML defaults", func() {
		merged := MergeDemoArtifactOverrides(
			DemoArtifactOverrides{OperatorImage: "operator@sha256:file", OperatorDigest: "sha256:file", DependencyChart: "oci://file/dependencies"},
			DemoArtifactOverrides{OperatorImageRepository: "localhost/operator", OperatorImageTag: "ci", DependencyChartVersion: "0.2.0"},
		)
		Expect(merged.OperatorImage).To(BeEmpty())
		Expect(merged.OperatorImageRepository).To(Equal("localhost/operator"))
		Expect(merged.OperatorImageTag).To(Equal("ci"))
		Expect(merged.OperatorDigest).To(BeEmpty())
		Expect(merged.DependencyChart).To(Equal("oci://file/dependencies"))
		Expect(merged.DependencyChartVersion).To(Equal("0.2.0"))
	})
	It("UT-2492-016H [BR-PLATFORM-014]: preserves file-backed operator image selectors without a CLI image override", func() {
		merged := MergeDemoArtifactOverrides(
			DemoArtifactOverrides{OperatorImage: "operator@sha256:file", OperatorDigest: "sha256:file"},
			DemoArtifactOverrides{DependencyChartVersion: "0.2.0"},
		)

		Expect(merged.OperatorImage).To(Equal("operator@sha256:file"))
		Expect(merged.OperatorDigest).To(Equal("sha256:file"))
		Expect(merged.DependencyChartVersion).To(Equal("0.2.0"))
	})
	It("UT-2492-016I [BR-PLATFORM-014]: applies an explicit CLI operator image and digest over file selectors", func() {
		merged := MergeDemoArtifactOverrides(
			DemoArtifactOverrides{OperatorImage: "operator@sha256:file", OperatorDigest: "sha256:file"},
			DemoArtifactOverrides{OperatorImage: "localhost/operator:cli", OperatorDigest: "sha256:cli"},
		)

		Expect(merged.OperatorImage).To(Equal("localhost/operator:cli"))
		Expect(merged.OperatorDigest).To(Equal("sha256:cli"))
	})

	It("UT-2492-PROVENANCE-001 [BR-PLATFORM-014]: serializes exact demo artifact inputs", func() {
		data, err := BuildDemoArtifactResolutionJSON(DemoArtifactResolutionRecord{
			ReleaseLine: "1.6", OperatorVersion: "1.6.0-rc9", OperatorImage: "operator@sha256:op",
			OperatorChart: "oci://example/operator@sha256:chart", DependencyChart: "oci://example/bootstrap",
			KubernautVersion: "1.6.0-rc9", RelatedImages: map[string]string{"gateway": "gateway@sha256:gw"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("operator@sha256:op"))
		Expect(string(data)).To(ContainSubstring("gateway@sha256:gw"))
	})

	It("UT-2492-EXPOSURE-001 [BR-PLATFORM-014]: omits disabled Gateway host exposure in Console-first mode", func() {
		Expect(DemoExposureComponents(false)).To(Equal([]string{"datastorage", "apifrontend", "kubernautagent"}))
		Expect(DemoExposureComponents(true)).To(Equal([]string{"gateway", "datastorage", "apifrontend", "kubernautagent"}))
	})

	It("UT-2492-018 [BR-PLATFORM-014]: qualification manifest links every immutable artifact", func() {
		manifest, err := BuildQualificationManifest(QualificationManifestInput{OperatorImageDigest: "sha256:operator", Artifacts: []QualificationArtifact{{Name: "gateway", Digest: "sha256:gateway", SBOM: "gateway.sbom", Signature: "gateway.sig", Provenance: "gateway.intoto"}}, Results: []QualificationResult{{Lane: "fullpipeline", Passed: true}}})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(manifest)).To(ContainSubstring("sha256:operator"))
		Expect(string(manifest)).To(ContainSubstring("gateway.sbom"))
		Expect(string(manifest)).To(ContainSubstring("fullpipeline"))
	})

	It("UT-2492-020 [BR-PLATFORM-014]: teardown includes adapter and dependency cleanup", func() {
		cleanup := BuildOperatorCleanupPlan(OperatorCleanupInput{Adapters: []string{"gateway-e2e-nodeport"}, DependencyReleases: []string{"kubernaut-development-dependencies"}})
		Expect(cleanup).To(ConsistOf("delete service/gateway-e2e-nodeport", "helm uninstall kubernaut-development-dependencies"))
	})
})

// operatorOAuth2ProxyResolutionEnvName is the only environment input that
// controls oauth2-proxy operand resolution; the chart default comes from the
// operatorChartPath argument, which production lanes resolve through
// OperatorChartPathsFromEnvironment / resolveDemoOperatorDeploymentInputs.
const operatorOAuth2ProxyResolutionEnvName = "KUBERNAUT_OAUTH2_PROXY_IMAGE"

// writeOperatorChartValues writes a minimal operator chart values.yaml whose
// relatedImages carry the supplied OAUTH2_PROXY image, mirroring the wire
// shape of charts/kubernaut-operator/values.yaml in the operator checkout.
// It returns the operator source root; the chart itself lives at
// <root>/charts/kubernaut-operator, matching OperatorChartPathsFromEnvironment.
func writeOperatorChartValues(oauth2ProxyImage string) string {
	root := GinkgoT().TempDir()
	chartDir := filepath.Join(root, "charts", "kubernaut-operator")
	if err := os.MkdirAll(chartDir, 0o755); err != nil {
		Fail(err.Error())
	}
	values := fmt.Sprintf("relatedImages:\n  OAUTH2_PROXY: %s\n", oauth2ProxyImage)
	if err := os.WriteFile(filepath.Join(chartDir, "values.yaml"), []byte(values), 0o600); err != nil {
		Fail(err.Error())
	}
	return root
}

// operatorChartValuesPath returns the chart directory writeOperatorChartValues
// created under the supplied operator source root.
func operatorChartValuesPath(root string) string {
	return filepath.Join(root, "charts", "kubernaut-operator")
}

// The specs below mutate a process-wide environment variable; the
// BeforeEach/DeferCleanup save-and-restore is safe only because the suite
// runs as a single TestInfrastructure process (no Ginkgo -p).
var _ = Describe("operator operand oauth2-proxy image resolution (#2729)", func() {
	BeforeEach(func() {
		original, existed := os.LookupEnv(operatorOAuth2ProxyResolutionEnvName)
		Expect(os.Unsetenv(operatorOAuth2ProxyResolutionEnvName)).To(Succeed())
		DeferCleanup(func() {
			restoreEnvironment(operatorOAuth2ProxyResolutionEnvName, original, existed)
		})
		// UT-2729-009 asserts the default demo repository, so the optional
		// repository override must not leak in from a developer shell.
		repoOriginal, repoExisted := os.LookupEnv("KUBERNAUT_IMAGE_REPOSITORY")
		Expect(os.Unsetenv("KUBERNAUT_IMAGE_REPOSITORY")).To(Succeed())
		DeferCleanup(func() {
			restoreEnvironment("KUBERNAUT_IMAGE_REPOSITORY", repoOriginal, repoExisted)
		})
	})

	It("UT-2729-001 [BR-PLATFORM-014]: falls back to the pinned operator chart default digest when no chart is configured", func() {
		images, err := OperatorOperandImagesFromBuiltImages(testOperatorOperandBuiltImages(), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(images["oauth2-proxy"]).To(Equal("quay.io/oauth2-proxy/oauth2-proxy@sha256:8498b0d0ef0a7b29686414000a08aee467f02d0299c9ed1e006a8f33fc017916"))
	})

	It("UT-2729-002 [BR-PLATFORM-014]: lets the qualification environment override the oauth2-proxy operand", func() {
		Expect(os.Setenv(operatorOAuth2ProxyResolutionEnvName, "localhost/oauth2-proxy:qualification")).To(Succeed())
		root := writeOperatorChartValues("quay.io/oauth2-proxy/oauth2-proxy@sha256:chartdefault")

		images, err := OperatorOperandImagesFromBuiltImages(testOperatorOperandBuiltImages(), operatorChartValuesPath(root))

		Expect(err).NotTo(HaveOccurred())
		Expect(images["oauth2-proxy"]).To(Equal("localhost/oauth2-proxy:qualification"))
	})

	It("UT-2729-003 [BR-PLATFORM-014]: derives the default from the operator chart under qualification", func() {
		root := writeOperatorChartValues("quay.io/oauth2-proxy/oauth2-proxy@sha256:chartdefault")

		images, err := OperatorOperandImagesFromBuiltImages(testOperatorOperandBuiltImages(), operatorChartValuesPath(root))

		Expect(err).NotTo(HaveOccurred())
		Expect(images["oauth2-proxy"]).To(Equal("quay.io/oauth2-proxy/oauth2-proxy@sha256:chartdefault"))
	})

	It("UT-2729-004 [BR-PLATFORM-014]: keeps the pinned default for oci chart references", func() {
		images, err := OperatorOperandImagesFromBuiltImages(testOperatorOperandBuiltImages(), "oci://quay.io/kubernaut-ai/kubernaut-operator@sha256:8c28efdef6c2f13650146487e1254df8cf6dafc579046ac73d9d24da64987814")

		Expect(err).NotTo(HaveOccurred())
		Expect(images["oauth2-proxy"]).To(Equal("quay.io/oauth2-proxy/oauth2-proxy@sha256:8498b0d0ef0a7b29686414000a08aee467f02d0299c9ed1e006a8f33fc017916"))
	})

	It("UT-2729-005 [BR-PLATFORM-014]: fails closed when the configured chart has no values.yaml", func() {
		chartDir := filepath.Join(GinkgoT().TempDir(), "kubernaut-operator")
		Expect(os.MkdirAll(chartDir, 0o755)).To(Succeed())

		_, err := OperatorOperandImagesFromBuiltImages(testOperatorOperandBuiltImages(), chartDir)

		Expect(err).To(MatchError(ContainSubstring("read operator chart values")))
	})

	It("UT-2729-006 [BR-PLATFORM-014]: fails closed when the chart omits the OAUTH2_PROXY default", func() {
		chartDir := filepath.Join(GinkgoT().TempDir(), "kubernaut-operator")
		Expect(os.MkdirAll(chartDir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(chartDir, "values.yaml"), []byte("relatedImages:\n  CONSOLE: quay.io/kubernaut-ai/kubernaut-console@sha256:console\n"), 0o600)).To(Succeed())

		_, err := OperatorOperandImagesFromBuiltImages(testOperatorOperandBuiltImages(), chartDir)

		Expect(err).To(MatchError(ContainSubstring("does not define relatedImages.OAUTH2_PROXY")))
	})

	It("UT-2729-007 [BR-PLATFORM-014]: fails closed on malformed chart values", func() {
		chartDir := filepath.Join(GinkgoT().TempDir(), "kubernaut-operator")
		Expect(os.MkdirAll(chartDir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(chartDir, "values.yaml"), []byte("relatedImages: [not-a-map\n"), 0o600)).To(Succeed())

		_, err := OperatorOperandImagesFromBuiltImages(testOperatorOperandBuiltImages(), chartDir)

		Expect(err).To(MatchError(ContainSubstring("parse operator chart values")))
	})

	It("UT-2729-008 [BR-PLATFORM-014]: treats a whitespace-only override as unset", func() {
		Expect(os.Setenv(operatorOAuth2ProxyResolutionEnvName, "   ")).To(Succeed())
		root := writeOperatorChartValues("quay.io/oauth2-proxy/oauth2-proxy@sha256:chartdefault")

		images, err := OperatorOperandImagesFromBuiltImages(testOperatorOperandBuiltImages(), operatorChartValuesPath(root))

		Expect(err).NotTo(HaveOccurred())
		Expect(images["oauth2-proxy"]).To(Equal("quay.io/oauth2-proxy/oauth2-proxy@sha256:chartdefault"))
	})

	It("UT-2729-010 [BR-PLATFORM-014]: rejects a packaged chart archive instead of failing on values.yaml", func() {
		archive := filepath.Join(GinkgoT().TempDir(), "kubernaut-operator-1.6.0.tgz")
		Expect(os.WriteFile(archive, []byte("packaged chart archive"), 0o600)).To(Succeed())

		_, err := OperatorOperandImagesFromBuiltImages(testOperatorOperandBuiltImages(), archive)

		Expect(err).To(MatchError(ContainSubstring("packaged chart archive")))
	})

	It("UT-2729-009 [BR-PLATFORM-014]: wires the demo lane's resolved chart into the operand map", func() {
		// This exercises the helper the demo lane calls with its resolved
		// chart (buildDemoOperatorDeploymentConfig → operatorOperandImagesForDemo);
		// an explicit local chart must contribute its own oauth2-proxy default
		// rather than the floor.
		root := writeOperatorChartValues("quay.io/oauth2-proxy/oauth2-proxy@sha256:demochart")
		built := testOperatorOperandBuiltImages()
		built["gateway"] = "localhost/gateway:demo-tag"

		images, err := operatorOperandImagesForDemo(DemoHelmOptions{}, "demo-tag", operatorChartValuesPath(root))

		Expect(err).NotTo(HaveOccurred())
		Expect(images["oauth2-proxy"]).To(Equal("quay.io/oauth2-proxy/oauth2-proxy@sha256:demochart"))
		Expect(images["gateway"]).To(Equal("quay.io/kubernaut-ai/gateway:demo-tag"))
	})
})

// testOperatorOperandBuiltImages carries the stage-matched image artifacts
// every lane supplies; console, init-ubi-minimal and oauth2-proxy are the
// immutable profile inputs resolved by OperatorOperandImagesFromBuiltImages.
func testOperatorOperandBuiltImages() map[string]string {
	images := testOperatorOperandImages()
	delete(images, "console")
	delete(images, "init-ubi-minimal")
	delete(images, "oauth2-proxy")
	return images
}

func testOperatorOperandImages() map[string]string {
	return map[string]string{
		"gateway": "localhost/gateway@sha256:gateway", "datastorage": "localhost/datastorage@sha256:datastorage", "aianalysis": "localhost/aianalysis@sha256:aianalysis", "signalprocessing": "localhost/signalprocessing@sha256:signalprocessing", "remediationorchestrator": "localhost/remediationorchestrator@sha256:ro", "workflowexecution": "localhost/workflowexecution@sha256:we", "effectivenessmonitor": "localhost/effectivenessmonitor@sha256:em", "notification": "localhost/notification@sha256:notification", "kubernautagent": "localhost/kubernautagent@sha256:ka", "authwebhook": "localhost/authwebhook@sha256:authwebhook", "apifrontend": "localhost/apifrontend@sha256:af", "db-migrate": "localhost/db-migrate@sha256:migrate", "console": "quay.io/kubernaut-ai/kubernaut-console@sha256:console", "fleetmetadatacache": "localhost/fleetmetadatacache@sha256:fmc", "init-ubi-minimal": "registry.access.redhat.com/ubi10/ubi-minimal@sha256:init", "oauth2-proxy": "quay.io/oauth2-proxy/oauth2-proxy@sha256:oauth",
	}
}

func testOperatorCROptions() OperatorCROptions {
	return OperatorCROptions{
		AIAnalysisConfidenceThreshold: "0.85",
		Name:                          "kubernaut", Namespace: "kubernaut-system", PostgreSQLHost: "postgresql.kubernaut-system.svc.cluster.local", PostgreSQLSSLMode: "require", ValkeyHost: "valkey.kubernaut-system.svc.cluster.local", PostgreSQLSecret: "postgresql-secret", ValkeySecret: "valkey-secret", ValkeyTLS: &OperatorValkeyTLSOptions{Enabled: true, CASecretName: "valkey-ca", ClientCertSecretName: "valkey-tls-client"}, LLM: OperatorLLMOptions{Provider: "openai", Model: "mock-model", Endpoint: "http://mock-llm.kubernaut-system.svc.cluster.local:8080", CredentialsSecret: "llm-credentials-primary"}, TLS: OperatorTLSOptions{Mode: "manual", ManualInternalCASecret: "kubernaut-internal-ca"}, PolicyConfigMaps: OperatorPolicyOptions{AIAnalysis: "aianalysis-policy", SignalProcessing: "signalprocessing-policy"}, Monitoring: OperatorMonitoringOptions{PrometheusURL: "https://prometheus-svc.monitoring.svc.cluster.local:9090", AlertManagerURL: "https://alertmanager-svc.monitoring.svc.cluster.local:9093", TLSCASecretName: "monitoring-client-ca"}, GatewayEnabled: true, APIFrontendEnabled: true, IssuerURL: "https://idp.example.com/realms/kubernaut", Audience: "kubernaut-apifrontend",
	}
}
