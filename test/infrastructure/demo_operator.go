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
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	demoKeycloakIssuerURL        = "https://keycloak:8443/realms/kubernaut-demo"
	demoKeycloakConsoleLogoutURL = "https://keycloak:8443/realms/kubernaut-demo/protocol/openid-connect/logout?id_token_hint={id_token}"
	demoPostgreSQLImageDefault   = "docker.io/library/postgres:16.4@sha256:e62fbf9d3e2b49816a32c400ed2dba83e3b361e6833e624024309c35d334b412"
	demoValkeyImageDefault       = "docker.io/valkey/valkey:8.0.2@sha256:57bcc49c6ade1813ef25206c571b65b66bb0094235ff7fb767941622892297d9"
)

func demoKeycloakJWKSURL() string {
	return fmt.Sprintf("https://keycloak.%s.svc.cluster.local:8443/realms/kubernaut-demo/protocol/openid-connect/certs", idpNamespace)
}

// buildDemoOperatorCROptions is the one user-authored demo contract for both
// topologies. It deliberately leaves operator defaults out of the CR; only
// demo-specific BYO references, endpoints, exposure, and credentials are
// selected here (BR-PLATFORM-014, DD-TEST-015).
func buildDemoOperatorCROptions(opts DemoHelmOptions, fleetOpts *FleetDeployOptions) OperatorCROptions {
	reasoningEnabled, reasoningEffort, reasoningCapabilityOverride := resolveDemoReasoning(opts)
	var reasoning *OperatorLLMReasoning
	if reasoningEnabled || reasoningCapabilityOverride != "" {
		reasoning = &OperatorLLMReasoning{Enabled: reasoningEnabled, Effort: reasoningEffort, CapabilityOverride: reasoningCapabilityOverride}
	}
	crOptions := OperatorCROptions{
		Name: operatorCRName, Namespace: kubernautSystem,
		PostgreSQLHost: "postgresql." + kubernautSystem + ".svc.cluster.local", PostgreSQLSSLMode: "require",
		ValkeyHost:       "valkey." + kubernautSystem + ".svc.cluster.local",
		PostgreSQLSecret: demoPGSecretName, ValkeySecret: demoValkeySecretName,
		ValkeyTLS: &OperatorValkeyTLSOptions{Enabled: true, CASecretName: "valkey-ca", ClientCertSecretName: "valkey-tls-client"},
		LLM: OperatorLLMOptions{
			Provider: opts.LLMProvider, Model: opts.LLMModel, Endpoint: opts.LLMEndpoint,
			CredentialsSecret: demoLLMSecretName, VertexProject: opts.VertexProject,
			VertexLocation: opts.VertexLocation, Reasoning: reasoning,
		},
		TLS:                           OperatorTLSOptions{Mode: "manual"},
		PolicyConfigMaps:              OperatorPolicyOptions{AIAnalysis: "aianalysis-policy", SignalProcessing: "signalprocessing-policy"},
		AIAnalysisConfidenceThreshold: "0.85",
		Monitoring: OperatorMonitoringOptions{
			PrometheusURL:   "https://prometheus-svc." + monitoringNamespace + ".svc.cluster.local:9090",
			AlertManagerURL: "https://alertmanager-svc." + monitoringNamespace + ".svc.cluster.local:9093",
			TLSCASecretName: monitoringClientCASecretName,
		},
		GatewayEnabled: opts.Autonomous, APIFrontendEnabled: true, ConsoleEnabled: true,
		ConsoleAuthSecretName:    demoConsoleOIDCSecretName,
		ConsoleRedirectURL:       fmt.Sprintf("https://%s:%d/oauth2/callback", demoConsoleHost, DemoHostPort(demoConsolePort)),
		ConsoleProviderLogoutURL: demoKeycloakConsoleLogoutURL,
		IssuerURL:                demoKeycloakIssuerURL, JWKSURL: demoKeycloakJWKSURL(), Audience: "kubernaut-apifrontend",
		// #2703: the operator no longer renders user-facing bindings
		// (kubernaut-operator#682). The demo binds the operator-rendered
		// console-access role externally (BindDemoConsoleRBAC), so the
		// coarse-grained console gate's authorization check is enforced
		// instead of auth-only.
		ConsoleAccessAuthorizationCheckEnabled: pointerToBool(true),
	}
	if fleetOpts != nil {
		crOptions.Fleet = operatorFleetOptionsFromDeploy(fleetOpts)
		if backend := demoFleetScopeBackendForOperator(opts); backend != "" {
			crOptions.Fleet.ScopeBackend = backend
		}
		crOptions.DataStorage = OperatorDataStorageOptions{AuditSigningCertificateSecretName: operatorDataStorageSigningSecret}
		crOptions.Monitoring.PrometheusURL = "https://thanos-querier-svc." + monitoringNamespace + ".svc.cluster.local:9090"
	}
	return crOptions
}

// demoFleetScopeBackendForOperator selects the fleet scope-check backend for
// the operator this demo will install (#2758). Only one operator target is
// qualified as pre-kubernaut-operator#647 (fb8a3f0), which REQUIRES
// spec.fleet.scopeCheck.backend when fleet is enabled:
//   - the default RC27 release profile image (the #2758 repro, including the
//     released operator image).
//
// kubernaut-operator#647 removed the field from the CRD, and kubectl's
// strict decoding rejects a CR carrying it — so every other target (explicit
// operator image override, source checkouts — including the
// operatorRevision pin, which since the #2764 bump includes #647 — and other
// release versions) omits the field, fail-closed toward the post-#647 CRD
// contract.
func demoFleetScopeBackendForOperator(opts DemoHelmOptions) string {
	// Source checkout: the CRD comes from the checked-out source, so the
	// release-profile image below must not decide the CRD generation. Since
	// the #2764 operatorRevision bump past kubernaut-operator#647, every
	// qualified checkout target omits spec.fleet.scopeCheck; unvalidated
	// (ALLOW_NON_PINNED_DEV) checkouts stay fail-closed to omitting it too.
	explicitChartPaths := strings.TrimSpace(os.Getenv("KUBERNAUT_OPERATOR_CHART_PATH")) != "" && strings.TrimSpace(os.Getenv("KUBERNAUT_DEPENDENCY_CHART_PATH")) != ""
	if root := strings.TrimSpace(os.Getenv("KUBERNAUT_OPERATOR_ROOT")); root != "" && strings.TrimSpace(opts.OperatorArtifacts.OperatorChart) == "" && !explicitChartPaths {
		return ""
	}
	// Release-profile lanes: only the untouched default is qualified as
	// pre-#647 — the CRD ships with the chart, so an explicit chart
	// override vetoes even when the image stays the RC27 default.
	if hasOperatorImageOverride(opts.OperatorArtifacts) ||
		strings.TrimSpace(os.Getenv("KUBERNAUT_OPERATOR_IMAGE")) != "" ||
		strings.TrimSpace(opts.OperatorArtifacts.OperatorChart) != "" ||
		strings.TrimSpace(opts.OperatorArtifacts.OperatorChartDigest) != "" ||
		strings.TrimSpace(os.Getenv("KUBERNAUT_OPERATOR_CHART_PATH")) != "" {
		return ""
	}
	version := resolveDemoReleaseVersion(DemoArtifactResolutionInput{ReleaseLine: os.Getenv("KUBERNAUT_RELEASE_LINE"), Explicit: opts.OperatorArtifacts})
	operatorVersion := strings.TrimSpace(opts.OperatorArtifacts.OperatorVersion)
	if operatorVersion == "" {
		operatorVersion = version
	}
	if resolveDemoOperatorImage(opts.OperatorArtifacts, operatorVersion) == demoOperatorImageRC27 {
		return operatorFleetScopeBackendFMC
	}
	return ""
}

// demoOperatorNeedsLegacyCABundlePatch reports whether a demo operator image
// predates kubernaut-operator#701 and therefore cannot converge the
// AuthWebhook caBundle itself. The classifier is deliberately
// repository-name-based and fail-open toward the legacy patch: EVERY image
// reference under the release repository — the RC27 default digest, another
// release tag, OR an explicit override pointing into that repository (a dev
// tag or digest under quay.io/kubernaut-ai/kubernaut-operator-image) — is
// treated as a pre-#701 artifact, because image content cannot be
// introspected and the legacy patch writes the same ca.crt the operator
// would converge (safe either way; it only freezes rotation authority with
// the harness until the follow-up pin bump). The match is repository-bounded:
// a DIFFERENT repository whose name merely starts with the same text (e.g. a
// "-dev" registry repository), localhost/main-built images, and other
// third-party overrides take the convergence wait. Note that an override
// supplying only OperatorImageTag composes with the default release
// repository and therefore also routes to the legacy patch. Delete together
// with the legacy patch path once a post-#701 operator release is published
// and the demo pins are bumped (kubernaut#2764 follow-up).
func demoOperatorNeedsLegacyCABundlePatch(operatorImage string) bool {
	image := strings.TrimSpace(operatorImage)
	return image == demoOperatorImageRepository ||
		strings.HasPrefix(image, demoOperatorImageRepository+":") ||
		strings.HasPrefix(image, demoOperatorImageRepository+"@")
}

// BuildDemoConsoleIngressManifest creates the administrator-owned browser edge
// for the operator-created Console Service. The operator owns only the
// kubernaut-console Service and workloads; this Ingress remains demo-owned.
func BuildDemoConsoleIngressManifest(namespace string) string {
	return fmt.Sprintf(`apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: kubernaut-console
  namespace: %s
  labels:
    app.kubernetes.io/part-of: kubernaut-e2e
    kubernaut.ai/e2e-owner: upstream-2492
spec:
  ingressClassName: traefik
  tls:
  - hosts:
    - %s
    secretName: console-tls
  rules:
  - host: %s
    http:
      paths:
      - path: /
        pathType: Prefix
        backend:
          service:
            name: kubernaut-console
            port:
              name: http
`, namespace, demoConsoleHost, demoConsoleHost)
}

func prepareDemoOperatorFixtureFiles(opts DemoHelmOptions, fixtureDir string) (spPolicyFile, aaPolicyFile string, err error) {
	spPolicyFile = opts.SPPolicyFile
	if spPolicyFile == "" {
		spPolicyFile = filepath.Join(fixtureDir, "signal-processing.rego")
		if err := os.WriteFile(spPolicyFile, []byte(demoDefaultSPPolicyRego), 0o600); err != nil {
			return "", "", fmt.Errorf("write demo SignalProcessing policy: %w", err)
		}
	}
	aaPolicyFile = opts.AAPolicyFile
	if aaPolicyFile == "" {
		aaPolicyFile = filepath.Join(fixtureDir, "ai-analysis.rego")
		if err := os.WriteFile(aaPolicyFile, []byte(demoDefaultAAPolicyRego), 0o600); err != nil {
			return "", "", fmt.Errorf("write demo AIAnalysis policy: %w", err)
		}
	}
	return spPolicyFile, aaPolicyFile, nil
}

func buildDemoOperatorDeploymentConfig(ctx context.Context, kubeconfigPath, kindClusterName string, fleetOpts *FleetDeployOptions, opts DemoHelmOptions, fixtureDir string) (OperatorDeploymentConfig, error) {
	operatorChart, dependencyChart, operatorImage, version, operatorChartVersion, dependencyChartVersion, err := resolveDemoOperatorDeploymentInputs(ctx, opts)
	if err != nil {
		return OperatorDeploymentConfig{}, fmt.Errorf("resolve demo operator artifacts: %w", err)
	}
	relatedImages, err := operatorOperandImagesForDemo(opts, version, operatorChart)
	if err != nil {
		return OperatorDeploymentConfig{}, fmt.Errorf("resolve demo operand images: %w", err)
	}
	resolved, err := ResolveDemoOperatorArtifacts(DemoArtifactResolutionInput{ReleaseLine: os.Getenv("KUBERNAUT_RELEASE_LINE"), Explicit: opts.OperatorArtifacts})
	if err != nil {
		return OperatorDeploymentConfig{}, fmt.Errorf("resolve demo artifact provenance: %w", err)
	}
	releaseLine := strings.TrimSpace(os.Getenv("KUBERNAUT_RELEASE_LINE"))
	if releaseLine == "" {
		releaseLine = version
	}
	demoArtifacts := &DemoArtifactResolutionRecord{
		ReleaseLine: releaseLine, OperatorVersion: operatorChartVersion,
		OperatorRef: resolved.OperatorRef, OperatorImage: operatorImage, OperatorChart: operatorChart,
		DependencyChart: dependencyChart, DependencyChartVersion: dependencyChartVersion,
		KubernautVersion: resolved.KubernautVersion, RelatedImages: relatedImages,
	}
	spPolicyFile, aaPolicyFile, err := prepareDemoOperatorFixtureFiles(opts, fixtureDir)
	if err != nil {
		return OperatorDeploymentConfig{}, err
	}

	config := OperatorDeploymentConfig{
		ClusterName: kindClusterName,
		Namespace:   kubernautSystem, KubeconfigPath: kubeconfigPath, OperatorChartPath: operatorChart, OperatorChartVersion: operatorChartVersion, DependencyChartPath: dependencyChart, DependencyChartVersion: dependencyChartVersion,
		OperatorImage: operatorImage, RelatedImages: relatedImages,
		// #2764: the legacy-patch classifier is repository-name-based and
		// fail-open toward the patch (see demoOperatorNeedsLegacyCABundlePatch):
		// every image under the release repository — including explicit
		// overrides pointing into it — keeps the legacy harness patch;
		// localhost/main-built images, the bumped operatorRevision checkout,
		// and other third-party overrides converge.
		AuthWebhookCABundleLegacyPatch: demoOperatorNeedsLegacyCABundlePatch(operatorImage),
		PostgreSQLImage:                demoPostgreSQLImageDefault,
		ValkeyImage:                    demoValkeyImageDefault,
		CR:                             buildDemoOperatorCROptions(opts, fleetOpts), MonitoringNamespace: monitoringNamespace, Exposure: opts.Exposure, DiagnosticsDir: strings.TrimSpace(os.Getenv("KUBERNAUT_QUALIFICATION_DIR")),
		FixtureFiles:  OperatorFixtureFiles{LLMCredentials: opts.LLMCredentialsFile, AIAnalysisPolicy: aaPolicyFile, SignalProcessingPolicy: spPolicyFile},
		Provenance:    OperatorArtifactProvenance{Repository: operatorRepository, RequestedRef: opts.OperatorArtifacts.OperatorRef, ImageRef: operatorImage, Profile: "demo-v1.6"},
		DemoArtifacts: demoArtifacts,
	}
	if config.Provenance.RequestedRef == "" {
		config.Provenance.RequestedRef = version
	}
	if resolved.OperatorRef != "" {
		config.Provenance.RequestedRef = resolved.OperatorRef
		if len(resolved.OperatorRef) == 40 {
			config.Provenance.ResolvedSHA = resolved.OperatorRef
		}
	}
	if hostIngressCIDR, ingressErr := KindHostIngressCIDR(ctx, kindClusterName); ingressErr != nil {
		return OperatorDeploymentConfig{}, fmt.Errorf("resolve demo Kind host ingress CIDR: %w", ingressErr)
	} else {
		config.HostIngressCIDR = hostIngressCIDR
	}
	return config, nil
}

func finalizeDemoOperatorApplication(ctx context.Context, config OperatorDeploymentConfig, writer io.Writer) error {
	evidence, err := DeployOperatorManagedApplication(ctx, config, writer)
	if err != nil {
		return err
	}
	RememberOperatorExposure(config.KubeconfigPath, evidence)
	if config.CR.Fleet != nil && config.CR.Fleet.Enabled {
		if err := annotateDemoEffectivenessMonitorCertificateReload(ctx, config.KubeconfigPath, config.Namespace, writer); err != nil {
			return fmt.Errorf("annotate demo EffectivenessMonitor certificate reload: %w", err)
		}
	}
	if err := waitForServiceEndpointReady(ctx, config.Namespace, config.KubeconfigPath, "kubernaut-console", 60*time.Second, writer); err != nil {
		return fmt.Errorf("wait for operator Console Service: %w", err)
	}
	kubeClient, err := newKubeconfigControllerClient(config.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("create demo Kubernetes client: %w", err)
	}
	// Remove the legacy demo alias from retained clusters. It was required by
	// the pre-#572 operator-owned Ingress and is no longer part of the exposure
	// contract; only this exact, test-owned Service is targeted.
	if err := deleteLegacyDemoConsoleService(ctx, kubeClient, config.Namespace); err != nil {
		return fmt.Errorf("remove legacy demo Console Service alias: %w", err)
	}
	if err := applyDemoConsoleIngress(ctx, kubeClient, config.Namespace); err != nil {
		return fmt.Errorf("create demo Console Ingress: %w", err)
	}
	if err := waitForDataStorageHTTP(ctx, config.Namespace, config.KubeconfigPath, writer); err != nil {
		return fmt.Errorf("DataStorage did not become ready after operator reconciliation: %w", err)
	}
	if err := BindAFPersonaRBAC(ctx, config.KubeconfigPath, writer); err != nil {
		return fmt.Errorf("failed to bind AF persona RBAC: %w", err)
	}
	if err := BindDemoConsoleRBAC(ctx, config.KubeconfigPath, config.Namespace, "sre", writer); err != nil {
		return fmt.Errorf("failed to bind demo console RBAC: %w", err)
	}
	// Issue #2934: the console-remediation-reader deny persona
	// (reader-user) must pass the console-access login gate and hold the
	// remediation-case read capabilities in the local demo lane too, not
	// only in the fleet E2E lane. Console access is bound alone (not the
	// full three-role demo set) so the persona stays least-privileged
	// (AC-6): every other capability remains deny-by-default.
	if err := BindDemoConsoleAccessRBAC(ctx, config.KubeconfigPath, config.Namespace, "console-remediation-reader", writer); err != nil {
		return fmt.Errorf("failed to bind demo console access RBAC for the reader persona: %w", err)
	}
	if err := BindConsoleRemediationCaseReaderRBAC(ctx, config.KubeconfigPath, "console-remediation-reader", writer); err != nil {
		return fmt.Errorf("failed to bind Console remediation case reader RBAC (local demo lane): %w", err)
	}
	return nil
}

func deleteLegacyDemoConsoleService(ctx context.Context, kubeClient ctrlclient.Client, namespace string) error {
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "console", Namespace: namespace}}
	return ctrlclient.IgnoreNotFound(kubeClient.Delete(ctx, service))
}

func applyDemoConsoleIngress(ctx context.Context, kubeClient ctrlclient.Client, namespace string) error {
	var desired networkingv1.Ingress
	if err := yaml.Unmarshal([]byte(BuildDemoConsoleIngressManifest(namespace)), &desired); err != nil {
		return fmt.Errorf("parse demo Console Ingress manifest: %w", err)
	}

	var existing networkingv1.Ingress
	key := ctrlclient.ObjectKeyFromObject(&desired)
	if err := kubeClient.Get(ctx, key, &existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get demo Console Ingress: %w", err)
		}
		if err := kubeClient.Create(ctx, &desired); err != nil {
			return fmt.Errorf("create demo Console Ingress: %w", err)
		}
		return nil
	}

	existing.Spec = desired.Spec
	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	for key, value := range desired.Labels {
		existing.Labels[key] = value
	}
	if err := kubeClient.Update(ctx, &existing); err != nil {
		return fmt.Errorf("update demo Console Ingress: %w", err)
	}
	return nil
}

func printDemoOperatorApplicationReady(config OperatorDeploymentConfig, remoteKubeconfigPath string, opts DemoHelmOptions, writer io.Writer) {
	reasoningEnabled, reasoningEffort, reasoningCapabilityOverride := resolveDemoReasoning(opts)
	_, _ = fmt.Fprintln(writer, "\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintln(writer, "✅ Kubernaut operator demo is ready")
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintf(writer, "  Operator image:     %s\n", config.OperatorImage)
	_, _ = fmt.Fprintf(writer, "  LLM reasoning:      enabled=%t", reasoningEnabled)
	if reasoningEffort == "" {
		_, _ = fmt.Fprintln(writer, " effort=(provider default)")
	} else {
		_, _ = fmt.Fprintf(writer, " effort=%s\n", reasoningEffort)
	}
	if reasoningCapabilityOverride != "" {
		_, _ = fmt.Fprintf(writer, "  Capability override: %s\n", reasoningCapabilityOverride)
	}
	_, _ = fmt.Fprintf(writer, "  Trust the demo CA before browser login: %s\n", InterServiceCAPath(config.KubeconfigPath))
	_, _ = fmt.Fprintf(writer, "    Browse to: https://%s:%d\n", demoConsoleHost, DemoHostPort(demoConsolePort))
	_, _ = fmt.Fprintln(writer, "    Login: sre-user / password")
	if opts.Mode == DemoModeFleet {
		_, _ = fmt.Fprintf(writer, "    HUB_KUBECONFIG=%s\n    SPOKE_KUBECONFIG=%s\n", config.KubeconfigPath, remoteKubeconfigPath)
	} else {
		_, _ = fmt.Fprintf(writer, "    KUBECONFIG=%s\n", config.KubeconfigPath)
	}
	_, _ = fmt.Fprintln(writer, "  Teardown ownership:")
	_, _ = fmt.Fprintf(writer, "    kubectl delete kubernaut %s -n %s --ignore-not-found\n", operatorCRName, config.Namespace)
	_, _ = fmt.Fprintf(writer, "    kubectl delete ingress kubernaut-console -n %s --ignore-not-found\n", config.Namespace)
	_, _ = fmt.Fprintf(writer, "    kubectl delete clusterrole,clusterrolebinding -l kubernaut.ai/demo-rbac=2703 --ignore-not-found\n")
	_, _ = fmt.Fprint(writer, "    kubectl get clusterrole,clusterrolebinding -o name | grep kubernaut-tool- | xargs kubectl delete --ignore-not-found\n")
	_, _ = fmt.Fprintf(writer, "    kubectl delete service console -n %s --ignore-not-found\n", config.Namespace)
	_, _ = fmt.Fprintf(writer, "    helm uninstall kubernaut-development-dependencies -n %s --wait\n", config.Namespace)
	_, _ = fmt.Fprintln(writer, "    helm uninstall kubernaut-operator -n kubernaut-operator-system --wait")
	_, _ = fmt.Fprintf(writer, "    kind delete cluster --name %s\n", config.ClusterName)
}

// InstallDemoOperatorApplication deploys the demo through the operator
// bootstrap chart and a user-owned Kubernaut CR. It never installs the
// upstream application chart and does not build images on the normal path.
func InstallDemoOperatorApplication(ctx context.Context, kubeconfigPath, remoteKubeconfigPath, kindClusterName string, fleetOpts *FleetDeployOptions, opts DemoHelmOptions, writer io.Writer) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	if err := loadDemoImagesToKind(ctx, kindClusterName, opts, writer); err != nil {
		return err
	}
	if err := loadPreCRDemoImageArchivesToKind(ctx, kindClusterName, writer); err != nil {
		return fmt.Errorf("load pre-CR demo images: %w", err)
	}
	fixtureDir, err := os.MkdirTemp("", "operator-demo-fixtures-*")
	if err != nil {
		return fmt.Errorf("create demo fixture directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(fixtureDir) }()
	config, err := buildDemoOperatorDeploymentConfig(ctx, kubeconfigPath, kindClusterName, fleetOpts, opts, fixtureDir)
	if err != nil {
		return err
	}
	if err := EnsureOperatorDataStorageClientRBAC(ctx, kubeconfigPath, writer); err != nil {
		return fmt.Errorf("prepare operator demo RBAC: %w", err)
	}
	if fleetOpts != nil {
		if err := EnsureDemoDataStorageSigningCertificate(ctx, kubeconfigPath, config.Namespace, writer); err != nil {
			return fmt.Errorf("prepare demo DataStorage signing Certificate: %w", err)
		}
	}
	if fleetOpts != nil {
		if err := EnsureOperatorApplicationTLSForDemo(ctx, kubeconfigPath, config.Namespace, true, writer); err != nil {
			return fmt.Errorf("prepare manual operator service TLS: %w", err)
		}
	} else if err := EnsureOperatorApplicationTLS(ctx, kubeconfigPath, config.Namespace, false, writer); err != nil {
		return fmt.Errorf("prepare manual operator service TLS: %w", err)
	}
	if err := finalizeDemoOperatorApplication(ctx, config, writer); err != nil {
		return err
	}
	printDemoOperatorApplicationReady(config, remoteKubeconfigPath, opts, writer)
	return nil
}
