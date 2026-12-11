package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	investigationsessionv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	kinfra "github.com/jordigilh/kubernaut/test/infrastructure"
	"github.com/jordigilh/kubernaut/test/shared/helpers"
)

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "E2E Suite — AF + KA + DS Integration")
}

const (
	e2eNamespace                 = "kubernaut-system"
	trueFixture                  = "true"
	fleetAFEnvoyGatewayNamespace = "envoy-gateway-system"
	fleetAFAIGatewayNamespace    = "envoy-ai-gateway-system"
)

type afE2ELane string

const (
	afE2ELaneCombined afE2ELane = "combined"
	afE2ELaneLocal    afE2ELane = "local"
	afE2ELaneFleet    afE2ELane = "fleet"
)

var (
	e2eClusterName        = getEnvOrDefault("AF_E2E_CLUSTER_NAME", kinfra.AFDefaultClusterName)
	setupSucceeded        bool
	anyTestFailed         bool
	auditActorEmail       string
	fleetAFSetupAttempted bool
	kubeconfigPath        string
	k8sClient             client.Client
	clientset             *kubernetes.Clientset
)

func startAFBeforeSuiteStep(name string) time.Time {
	started := time.Now()
	_, _ = fmt.Fprintf(os.Stdout, "[AF E2E BeforeSuite] process=%d START %s at %s\n",
		GinkgoParallelProcess(), name, started.Format(time.RFC3339Nano))
	return started
}

func finishAFBeforeSuiteStep(name string, started time.Time) {
	finished := time.Now()
	_, _ = fmt.Fprintf(os.Stdout, "[AF E2E BeforeSuite] process=%d DONE %s duration=%s at %s\n",
		GinkgoParallelProcess(), name, finished.Sub(started).Round(time.Millisecond), finished.Format(time.RFC3339Nano))
}

func afE2ELaneFromEnv() afE2ELane {
	switch strings.TrimSpace(os.Getenv("AF_E2E_LANE")) {
	case string(afE2ELaneLocal):
		return afE2ELaneLocal
	case string(afE2ELaneFleet):
		return afE2ELaneFleet
	default:
		return afE2ELaneCombined
	}
}

// apifrontendE2EClusterNames returns every cluster that may contain partial
// lane state and therefore needs failure diagnostics or teardown.
func apifrontendE2EClusterNames(lane afE2ELane, fleetSetupAttempted bool) []string {
	if lane == afE2ELaneLocal {
		return []string{e2eClusterName}
	}
	if lane == afE2ELaneFleet {
		if fleetSetupAttempted {
			return []string{fleetAFClusterName}
		}
		return nil
	}

	clusters := []string{e2eClusterName}
	if fleetSetupAttempted {
		clusters = append(clusters, fleetAFClusterName)
	}
	return clusters
}

// apifrontendMustGatherExtraNamespaces adds Fleet's EAIGW controller namespaces
// to its bundle; those controller logs are outside the Helm release namespace.
func apifrontendMustGatherExtraNamespaces(clusterName string, fleetSetupAttempted bool) []string {
	if !fleetSetupAttempted || clusterName != fleetAFClusterName {
		return nil
	}
	return []string{fleetAFEnvoyGatewayNamespace, fleetAFAIGatewayNamespace, "kube-system"}
}

func setupFleetAFInfrastructure(
	ctx context.Context,
	clusterName string,
	kubeconfigPath string,
	localClusterName string,
	apiFrontendImages map[string]string,
	writer io.Writer,
) error {
	fleetAFSetupAttempted = true

	fmcBuildStarted := startAFBeforeSuiteStep("build Fleet Metadata Cache image")
	fmcImage, err := kinfra.BuildImageForKind(ctx, kinfra.E2EImageConfig{
		ServiceName:    "fleetmetadatacache",
		ImageName:      "fleetmetadatacache",
		DockerfilePath: "docker/fleetmetadatacache.Dockerfile",
		EnableCoverage: os.Getenv("E2E_COVERAGE") == trueFixture,
	}, writer)
	if err != nil {
		finishAFBeforeSuiteStep("build Fleet Metadata Cache image", fmcBuildStarted)
		return fmt.Errorf("resolve fleet metadata cache image: %w", err)
	}
	finishAFBeforeSuiteStep("build Fleet Metadata Cache image", fmcBuildStarted)

	fleetInfraStarted := startAFBeforeSuiteStep("set up isolated Fleet-mode AF Kind infrastructure")
	if err := kinfra.SetupAPIFrontendFleetE2EInfrastructure(
		ctx, clusterName, kubeconfigPath, e2eNamespace, apiFrontendImages, fmcImage, writer,
	); err != nil {
		finishAFBeforeSuiteStep("set up isolated Fleet-mode AF Kind infrastructure", fleetInfraStarted)
		return fmt.Errorf("set up fleet AF infrastructure: %w", err)
	}
	finishAFBeforeSuiteStep("set up isolated Fleet-mode AF Kind infrastructure", fleetInfraStarted)

	fleetFixturesStarted := startAFBeforeSuiteStep("prepare Fleet AF fixtures and verify hub-only topology")
	if err := prepareFleetAFFixtures(ctx, kubeconfigPath); err != nil {
		finishAFBeforeSuiteStep("prepare Fleet AF fixtures and verify hub-only topology", fleetFixturesStarted)
		return fmt.Errorf("prepare fleet AF resource fixtures: %w", err)
	}
	By("IT-INFRA-AF-FLEET-2462-008: confirming the lean AF Fleet setup created no remote Kind cluster")
	if err := verifyFleetAFHubOnlyTopology(ctx, localClusterName, clusterName); err != nil {
		finishAFBeforeSuiteStep("prepare Fleet AF fixtures and verify hub-only topology", fleetFixturesStarted)
		return fmt.Errorf("verify fleet AF hub-only topology: %w", err)
	}
	finishAFBeforeSuiteStep("prepare Fleet AF fixtures and verify hub-only topology", fleetFixturesStarted)

	fleetSeverityStarted := startAFBeforeSuiteStep("configure Fleet AF mock-LLM and deploy Fleet Prometheus")
	if err := configureFleetAFMockLLM(ctx, kubeconfigPath, writer); err != nil {
		finishAFBeforeSuiteStep("configure Fleet AF mock-LLM and deploy Fleet Prometheus", fleetSeverityStarted)
		return fmt.Errorf("configure fleet AF mock-LLM scenarios: %w", err)
	}
	if err := kinfra.DeployPrometheusForSeverityTriage(ctx, e2eNamespace, "hub", kubeconfigPath, writer); err != nil {
		finishAFBeforeSuiteStep("configure Fleet AF mock-LLM and deploy Fleet Prometheus", fleetSeverityStarted)
		return fmt.Errorf("deploy fleet AF severity Prometheus: %w", err)
	}
	if err := kinfra.WaitForPrometheusReady(ctx, fleetAFPrometheusURL, 90*time.Second, writer); err != nil {
		finishAFBeforeSuiteStep("configure Fleet AF mock-LLM and deploy Fleet Prometheus", fleetSeverityStarted)
		return fmt.Errorf("wait for fleet AF Prometheus readiness: %w", err)
	}
	finishAFBeforeSuiteStep("configure Fleet AF mock-LLM and deploy Fleet Prometheus", fleetSeverityStarted)

	fleetMetricsStarted := startAFBeforeSuiteStep("inject Fleet AF severity and grounding metrics")
	for _, metric := range []struct {
		name       string
		value      float64
		namespace  string
		kind       string
		targetName string
	}{
		{name: "e2e_cpu_usage_percent", value: 95, namespace: "sev-tier1-ns", kind: "Deployment", targetName: "test-firing-target"},
		{name: "e2e_memory_usage_percent", value: 90, namespace: "sev-tier15-ns", kind: "Deployment", targetName: "test-pending-target"},
		{name: "e2e_disk_usage_percent", value: 80, namespace: "sev-tier2-ns", kind: "Deployment", targetName: "test-inactive-target"},
	} {
		if err := injectMetricForTier2(ctx, fleetAFPrometheusURL, metric.name, metric.value, map[string]string{
			"namespace": metric.namespace,
			"kind":      metric.kind,
			"name":      metric.targetName,
		}); err != nil {
			finishAFBeforeSuiteStep("inject Fleet AF severity and grounding metrics", fleetMetricsStarted)
			return fmt.Errorf("inject fleet AF %s severity metric: %w", metric.name, err)
		}
	}
	finishAFBeforeSuiteStep("inject Fleet AF severity and grounding metrics", fleetMetricsStarted)

	for _, rule := range []struct {
		name  string
		state kinfra.PrometheusRuleState
	}{
		{name: "HighCPU", state: kinfra.RuleStateFiring},
		{name: "HighMemory", state: kinfra.RuleStatePending},
		{name: "AFInvestigateGrounding", state: kinfra.RuleStateFiring},
		{name: "FleetSessionActiveGrounding", state: kinfra.RuleStateFiring},
		{name: "FleetUnregisteredClusterGrounding", state: kinfra.RuleStateFiring},
		{name: "StructuredDecisionGrounding", state: kinfra.RuleStateFiring},
	} {
		step := fmt.Sprintf("wait for Fleet Prometheus rule %s to become %s", rule.name, rule.state)
		ruleStarted := startAFBeforeSuiteStep(step)
		if err := waitForFleetAFPrometheusRule(ctx, rule.name, rule.state); err != nil {
			finishAFBeforeSuiteStep(step, ruleStarted)
			return fmt.Errorf("wait for fleet AF Prometheus rule %s to become %s: %w", rule.name, rule.state, err)
		}
		finishAFBeforeSuiteStep(step, ruleStarted)
	}
	return nil
}

var _ = ReportAfterEach(func(report SpecReport) {
	if report.Failed() {
		anyTestFailed = true
		for _, cluster := range apifrontendE2EClusterNames(afE2ELaneFromEnv(), fleetAFSetupAttempted || fleetAFEnabled) {
			if err := markAFFailure(cluster); err != nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: AF failure marker write failed for %s: %v\n", cluster, err)
			}
		}
	}
})

var _ = SynchronizedBeforeSuite(
	func() []byte {
		suiteSetupStarted := startAFBeforeSuiteStep("master synchronized setup")
		beforeSuiteWriter := os.Stdout
		laneValue := strings.TrimSpace(os.Getenv("AF_E2E_LANE"))
		Expect(laneValue).To(BeElementOf("", string(afE2ELaneLocal), string(afE2ELaneFleet)),
			"AF_E2E_LANE must be empty, local, or fleet")
		lane := afE2ELaneFromEnv()

		configStarted := startAFBeforeSuiteStep("resolve local cluster configuration")
		homeDir, err := os.UserHomeDir()
		Expect(err).NotTo(HaveOccurred())
		kubeconfigPath = getEnvOrDefault("AF_E2E_KUBECONFIG", filepath.Join(homeDir, ".kube", e2eClusterName+"-config"))
		finishAFBeforeSuiteStep("resolve local cluster configuration", configStarted)

		// Helper-only specs use httptest and do not need a Kind cluster.
		helperTestsOnly := os.Getenv("AF_E2E_HELPER_TESTS_ONLY") == trueFixture
		if os.Getenv("AF_E2E_SKIP_INFRA") == trueFixture || helperTestsOnly {
			if helperTestsOnly {
				_, _ = fmt.Fprintln(beforeSuiteWriter, "Skipping cluster setup (AF_E2E_HELPER_TESTS_ONLY=true)")
			} else {
				_, _ = fmt.Fprintln(beforeSuiteWriter, "Skipping infra deployment (AF_E2E_SKIP_INFRA=true)")
			}
			setupSucceeded = true
			if !helperTestsOnly {
				auditActorEmail = "audit-observer-" + uuid.NewString() + "@kubernaut.invalid"
				identityCtx, identityCancel := context.WithTimeout(context.Background(), 2*time.Minute)
				identityErr := prepareAuditOIDCActor(identityCtx, kubeconfigPath, auditActorEmail, beforeSuiteWriter)
				identityCancel()
				Expect(identityErr).NotTo(HaveOccurred(), "prepare unique OIDC audit actor before specs")
				fixturesStarted := startAFBeforeSuiteStep("prepare retained local severity fixtures")
				severityFixtureClient, severityFixtureErr := newFleetAFSetupClient(kubeconfigPath)
				Expect(severityFixtureErr).NotTo(HaveOccurred(), "severity fixture Kubernetes client must be available")
				Expect(prepareSeverityAFFixtures(context.Background(), severityFixtureClient)).To(Succeed(),
					"retained local severity triage fixtures must be ready")
				Expect(kinfra.EnsureManagedNamespace(context.Background(), severityFixtureClient, "af-session-active-e2e")).
					To(Succeed(), "retained session_active namespace must exist and be labeled managed")
				helpers.EnsureTestPods(context.Background(), severityFixtureClient, "af-session-active-e2e", "af-session-active-target")
				Expect(kinfra.EnsureManagedNamespace(context.Background(), severityFixtureClient, "af-progressive-e2e")).
					To(Succeed(), "retained progressive namespace must exist and be labeled managed")
				helpers.EnsureTestPods(context.Background(), severityFixtureClient, "af-progressive-e2e", "af-progressive-target")
				Expect(kinfra.EnsureManagedNamespace(context.Background(), severityFixtureClient, "af-structured-artifact-e2e")).
					To(Succeed(), "retained structured-artifact namespace must exist and be labeled managed")
				helpers.EnsureTestPods(context.Background(), severityFixtureClient, "af-structured-artifact-e2e", "af-structured-artifact-target")
				finishAFBeforeSuiteStep("prepare retained local severity fixtures", fixturesStarted)
				rulesStarted := startAFBeforeSuiteStep("remove Fleet-only Prometheus rules from retained local cluster")
				Expect(kinfra.RemoveFleetOnlyPrometheusRules(context.Background(), e2eNamespace, kubeconfigPath, beforeSuiteWriter)).To(Succeed(),
					"retained standalone Prometheus must exclude Fleet-only markers")
				finishAFBeforeSuiteStep("remove Fleet-only Prometheus rules from retained local cluster", rulesStarted)
				mockLLMStarted := startAFBeforeSuiteStep("configure retained local severity mock-LLM")
				Expect(configureSeverityAFMockLLM(context.Background(), kubeconfigPath, beforeSuiteWriter)).To(Succeed(),
					"retained local mock-LLM must include severity scenarios")
				finishAFBeforeSuiteStep("configure retained local severity mock-LLM", mockLLMStarted)
				promURL := e2eHostURL("http", 9190)
				metricsStarted := startAFBeforeSuiteStep("inject retained local severity metrics")
				Expect(kinfra.AFInjectOTLPMetrics(context.Background(), promURL, "e2e_cpu_usage_percent", 95, map[string]string{
					"namespace": "sev-tier1-ns", "kind": "Deployment", "name": "test-firing-target",
				})).To(Succeed(), "retained local CPU severity metric must be injected")
				Expect(kinfra.AFInjectOTLPMetrics(context.Background(), promURL, "e2e_memory_usage_percent", 90, map[string]string{
					"namespace": "sev-tier15-ns", "kind": "Deployment", "name": "test-pending-target",
				})).To(Succeed(), "retained local memory severity metric must be injected")
				finishAFBeforeSuiteStep("inject retained local severity metrics", metricsStarted)
				cpuRuleStarted := startAFBeforeSuiteStep("wait for retained local HighCPU alert to fire")
				Expect(kinfra.WaitForPrometheusRuleState(context.Background(), promURL, "HighCPU", kinfra.RuleStateFiring, 30*time.Second)).To(Succeed(),
					"retained local HighCPU alert must be firing")
				finishAFBeforeSuiteStep("wait for retained local HighCPU alert to fire", cpuRuleStarted)
				memoryRuleStarted := startAFBeforeSuiteStep("wait for retained local HighMemory alert to become pending")
				Expect(kinfra.WaitForPrometheusRuleState(context.Background(), promURL, "HighMemory", kinfra.RuleStatePending, 30*time.Second)).To(Succeed(),
					"retained local HighMemory alert must be pending")
				finishAFBeforeSuiteStep("wait for retained local HighMemory alert to become pending", memoryRuleStarted)
			}
			fleetKubeconfigPath := os.Getenv("AF_E2E_FLEET_KUBECONFIG")
			fleetCertDir := os.Getenv("AF_E2E_FLEET_CERT_DIR")
			if fleetKubeconfigPath != "" && fleetCertDir == "" {
				fleetCertDir = filepath.Join(os.TempDir(), "apifrontend-e2e-certs", getEnvOrDefault("AF_E2E_FLEET_CLUSTER_NAME", fleetAFDefaultClusterName))
			}
			if fleetKubeconfigPath != "" {
				mockLLMStarted := startAFBeforeSuiteStep("configure retained Fleet AF mock-LLM")
				Expect(configureFleetAFMockLLM(context.Background(), fleetKubeconfigPath, beforeSuiteWriter)).To(Succeed(),
					"retained Fleet AF mock-LLM must include cluster-attributed test scenarios")
				finishAFBeforeSuiteStep("configure retained Fleet AF mock-LLM", mockLLMStarted)
			}
			setup, marshalErr := json.Marshal(afE2ESuiteSetup{
				LocalKubeconfigPath: kubeconfigPath,
				AuditActorEmail:     auditActorEmail,
				LocalCertDir:        getEnvOrDefault("AF_E2E_CERT_DIR", filepath.Join(os.TempDir(), "apifrontend-e2e-certs", e2eClusterName)),
				FleetKubeconfigPath: fleetKubeconfigPath,
				FleetCertDir:        fleetCertDir,
				FleetClusterName:    fleetAFClusterName,
				LocalHostPortOffset: e2eHostPort(0),
			})
			Expect(marshalErr).NotTo(HaveOccurred())
			finishAFBeforeSuiteStep("master synchronized setup", suiteSetupStarted)
			return setup
		}

		if lane == afE2ELaneFleet {
			portsStarted := startAFBeforeSuiteStep("resolve Fleet-only AF cluster configuration")
			fleetClusterName := fleetAFClusterName
			fleetAFSetupAttempted = true
			fleetKubeconfigPath := getEnvOrDefault("AF_E2E_FLEET_KUBECONFIG", filepath.Join(homeDir, ".kube", fleetClusterName+"-config"))
			fleetCertDir := filepath.Join(os.TempDir(), "apifrontend-e2e-certs", fleetClusterName)
			Expect(os.Setenv("AF_E2E_HOST_PORT_OFFSET", "0")).To(Succeed(), "Fleet-only AF host ports must use their Kind config defaults")
			finishAFBeforeSuiteStep("resolve Fleet-only AF cluster configuration", portsStarted)

			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
			defer cancel()

			imagesStarted := startAFBeforeSuiteStep("build AF images for Fleet-only lane")
			apiFrontendImages, err := kinfra.BuildAPIFrontendE2EImages(ctx, beforeSuiteWriter)
			if err != nil {
				finishAFBeforeSuiteStep("build AF images for Fleet-only lane", imagesStarted)
			}
			Expect(err).NotTo(HaveOccurred(), "Fleet AF image set must be available")
			finishAFBeforeSuiteStep("build AF images for Fleet-only lane", imagesStarted)

			fleetSetupStarted := startAFBeforeSuiteStep("provision Fleet-only AF cluster and hub-only Fleet core")
			fleetSetupErr := setupFleetAFInfrastructure(ctx, fleetClusterName, fleetKubeconfigPath, "", apiFrontendImages, beforeSuiteWriter)
			if fleetSetupErr != nil {
				finishAFBeforeSuiteStep("provision Fleet-only AF cluster and hub-only Fleet core", fleetSetupStarted)
			}
			Expect(fleetSetupErr).To(Succeed(),
				"Fleet AF infrastructure and hub-only fixtures must be ready")
			finishAFBeforeSuiteStep("provision Fleet-only AF cluster and hub-only Fleet core", fleetSetupStarted)

			kubeconfigPath = fleetKubeconfigPath
			Expect(os.Setenv("KUBECONFIG", fleetKubeconfigPath)).To(Succeed(), "Fleet AF must be the default kubeconfig in its CI lane")
			Expect(os.Setenv("AF_E2E_CERT_DIR", fleetCertDir)).To(Succeed())
			Expect(os.Setenv("CERT_DIR", fleetCertDir)).To(Succeed())
			Expect(os.Setenv("AF_E2E_CA_CERT", filepath.Join(fleetCertDir, "ca.crt"))).To(Succeed())
			setupSucceeded = true

			setup, marshalErr := json.Marshal(afE2ESuiteSetup{
				LocalKubeconfigPath: kubeconfigPath,
				LocalCertDir:        fleetCertDir,
				FleetKubeconfigPath: fleetKubeconfigPath,
				FleetCertDir:        fleetCertDir,
				FleetClusterName:    fleetClusterName,
				LocalHostPortOffset: 0,
			})
			Expect(marshalErr).NotTo(HaveOccurred())
			finishAFBeforeSuiteStep("master synchronized setup", suiteSetupStarted)
			return setup
		}

		portsStarted := startAFBeforeSuiteStep("resolve AF cluster configuration")
		localHostPortOffset := 0
		if lane == afE2ELaneCombined {
			localHostPortOffset, err = fleetAFIsolatedLocalPortOffset()
			Expect(err).NotTo(HaveOccurred(), "local AF host ports must be offset from the Fleet cluster")
		} else if rawOffset := strings.TrimSpace(os.Getenv("AF_E2E_HOST_PORT_OFFSET")); rawOffset != "" {
			localHostPortOffset, err = strconv.Atoi(rawOffset)
			Expect(err).NotTo(HaveOccurred(), "local AF host-port offset must be an integer")
			Expect(localHostPortOffset).To(BeNumerically(">=", 0), "local AF host-port offset must be non-negative")
		}
		Expect(os.Setenv("AF_E2E_HOST_PORT_OFFSET", strconv.Itoa(localHostPortOffset))).To(Succeed())

		localCertDir := getEnvOrDefault("AF_E2E_CERT_DIR", filepath.Join(os.TempDir(), "apifrontend-e2e-certs", e2eClusterName))
		fleetClusterName := ""
		fleetKubeconfigPath := ""
		fleetCertDir := ""
		if lane == afE2ELaneCombined {
			fleetClusterName = fleetAFClusterName
			Expect(fleetClusterName).NotTo(Equal(e2eClusterName), "local and Fleet AF suites require distinct Kind clusters")
			fleetKubeconfigPath = getEnvOrDefault("AF_E2E_FLEET_KUBECONFIG", filepath.Join(homeDir, ".kube", fleetClusterName+"-config"))
			Expect(fleetKubeconfigPath).NotTo(Equal(kubeconfigPath), "local and Fleet AF clusters require distinct kubeconfigs")
			fleetCertDir = filepath.Join(os.TempDir(), "apifrontend-e2e-certs", fleetClusterName)
		}
		Expect(os.Setenv("AF_E2E_CERT_DIR", localCertDir)).To(Succeed())
		finishAFBeforeSuiteStep("resolve AF cluster configuration", portsStarted)

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
		defer cancel()

		localInfraStarted := startAFBeforeSuiteStep("build shared AF images and set up local-mode Kind infrastructure")
		apiFrontendImages, err := kinfra.SetupAPIFrontendE2EInfrastructure(ctx, e2eClusterName, kubeconfigPath, e2eNamespace, beforeSuiteWriter)
		if err != nil {
			finishAFBeforeSuiteStep("build shared AF images and set up local-mode Kind infrastructure", localInfraStarted)
		}
		Expect(err).NotTo(HaveOccurred(), "E2E infrastructure setup failed")
		finishAFBeforeSuiteStep("build shared AF images and set up local-mode Kind infrastructure", localInfraStarted)

		if os.Getenv("AF_E2E_SKIP_PROMETHEUS") != trueFixture {
			_, _ = fmt.Fprintln(beforeSuiteWriter, "\nDeploying Prometheus for severity triage testing...")
			// The standalone AF lane is single-cluster and has no Gateway
			// registration identity; fleet attribution is covered separately by
			// test/e2e/fleet.
			promDeployStarted := startAFBeforeSuiteStep("deploy local severity-triage Prometheus")
			err = kinfra.DeployPrometheusForSeverityTriage(ctx, e2eNamespace, "", kubeconfigPath, beforeSuiteWriter)
			Expect(err).NotTo(HaveOccurred(), "Prometheus deployment must succeed for severity triage tests")
			finishAFBeforeSuiteStep("deploy local severity-triage Prometheus", promDeployStarted)

			promURL := e2eHostURL("http", 9190)

			_, _ = fmt.Fprintln(beforeSuiteWriter, "  Waiting for Prometheus readiness...")
			promReadyStarted := startAFBeforeSuiteStep("wait for local Prometheus readiness")
			Expect(kinfra.WaitForPrometheusReady(ctx, promURL, 90*time.Second, beforeSuiteWriter)).
				To(Succeed(), "Prometheus must become ready within 90s")
			finishAFBeforeSuiteStep("wait for local Prometheus readiness", promReadyStarted)
			fixturesStarted := startAFBeforeSuiteStep("prepare local severity fixtures and configure local severity rules")
			severityFixtureClient, severityFixtureErr := newFleetAFSetupClient(kubeconfigPath)
			Expect(severityFixtureErr).NotTo(HaveOccurred(), "severity fixture Kubernetes client must be available")
			Expect(prepareSeverityAFFixtures(ctx, severityFixtureClient)).To(Succeed(),
				"local severity triage fixtures must be ready")
			Expect(kinfra.RemoveFleetOnlyPrometheusRules(ctx, e2eNamespace, kubeconfigPath, beforeSuiteWriter)).To(Succeed(),
				"standalone local Prometheus must exclude Fleet-only markers")
			Expect(configureSeverityAFMockLLM(ctx, kubeconfigPath, beforeSuiteWriter)).To(Succeed(),
				"local mock-LLM must include severity scenarios")
			finishAFBeforeSuiteStep("prepare local severity fixtures and configure local severity rules", fixturesStarted)

			_, _ = fmt.Fprintln(beforeSuiteWriter, "  Injecting OTLP metrics for severity triage alerts...")
			// #1839: dedicated namespaces (not "default") so these fixtures
			// cannot accidentally backstop an unrelated test that shares the
			// "default" namespace but forgot to configure its own grounding
			// (see apifrontend_prometheus_e2e.go's SeverityTriageAlertRulesYAML).
			metricsStarted := startAFBeforeSuiteStep("inject local severity-triage OTLP metrics")
			Expect(kinfra.AFInjectOTLPMetrics(ctx, promURL, "e2e_cpu_usage_percent", 95, map[string]string{
				"namespace": "sev-tier1-ns", "kind": "Deployment", "name": "test-firing-target",
			})).To(Succeed(), "CPU metric injection must succeed")
			Expect(kinfra.AFInjectOTLPMetrics(ctx, promURL, "e2e_memory_usage_percent", 90, map[string]string{
				"namespace": "sev-tier15-ns", "kind": "Deployment", "name": "test-pending-target",
			})).To(Succeed(), "Memory metric injection must succeed")
			finishAFBeforeSuiteStep("inject local severity-triage OTLP metrics", metricsStarted)

			// NOTE: e2e_disk_usage_percent is NOT injected here — injected at test
			// time in TC-E2E-SEV-03 to exploit the rule evaluation timing window.
			_, _ = fmt.Fprintln(beforeSuiteWriter, "  Waiting for HighCPU alert to fire...")
			cpuRuleStarted := startAFBeforeSuiteStep("wait for local HighCPU alert to fire")
			Expect(kinfra.WaitForPrometheusRuleState(ctx, promURL, "HighCPU", kinfra.RuleStateFiring, 120*time.Second)).
				To(Succeed(), "HighCPU alert must reach firing state within 120s")
			finishAFBeforeSuiteStep("wait for local HighCPU alert to fire", cpuRuleStarted)
		}

		if lane == afE2ELaneCombined {
			_, _ = fmt.Fprintln(beforeSuiteWriter, "\nSetting up the isolated Fleet-mode AF E2E cluster...")
			Expect(setupFleetAFInfrastructure(ctx, fleetClusterName, fleetKubeconfigPath, e2eClusterName, apiFrontendImages, beforeSuiteWriter)).To(Succeed(),
				"Fleet AF infrastructure and hub-only fixtures must be ready")
			Expect(os.Setenv("KUBECONFIG", kubeconfigPath)).To(Succeed(), "restore the local AF cluster as the default kubeconfig")
		}

		// Acquire persona tokens once before Ginkgo fans specs out across worker processes.
		auditActorEmail = "audit-observer-" + uuid.NewString() + "@kubernaut.invalid"
		Expect(prepareAuditOIDCActor(ctx, kubeconfigPath, auditActorEmail, beforeSuiteWriter)).To(Succeed(), "prepare unique OIDC audit actor before specs")
		// This avoids concurrent cold logins through the single DEX NodePort during the suite.
		dexURL = e2eHostURL("https", 5556) + "/dex"
		clientID = "kubernaut-apifrontend"
		clientSecret = "e2e-client-secret"
		personaTokens := make(map[string]string, len(e2ePersonas))
		tokensStarted := startAFBeforeSuiteStep("prewarm DEX persona tokens")
		for role := range e2ePersonas {
			token, tokenErr := fetchDEXTokenForPersona(role)
			Expect(tokenErr).NotTo(HaveOccurred(), "prewarm DEX token for persona %s before parallel E2E specs", role)
			personaTokens[role] = token
		}
		for role := range dedicatedE2EPersonas {
			token, tokenErr := fetchDEXTokenForDedicatedPersona(role)
			Expect(tokenErr).NotTo(HaveOccurred(), "prewarm DEX token for dedicated persona %s before parallel E2E specs", role)
			personaTokens[role] = token
		}
		finishAFBeforeSuiteStep("prewarm DEX persona tokens", tokensStarted)

		_, _ = fmt.Fprintln(beforeSuiteWriter, "\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
		_, _ = fmt.Fprintln(beforeSuiteWriter, "E2E Infrastructure Ready")
		_, _ = fmt.Fprintln(beforeSuiteWriter, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
		setupSucceeded = true
		Expect(os.Setenv("AF_E2E_CERT_DIR", localCertDir)).To(Succeed())
		Expect(os.Setenv("CERT_DIR", localCertDir)).To(Succeed())
		Expect(os.Setenv("AF_E2E_CA_CERT", filepath.Join(localCertDir, "ca.crt"))).To(Succeed())
		fleetSetup := afE2ESuiteSetup{
			LocalKubeconfigPath: kubeconfigPath,
			LocalCertDir:        localCertDir,
			LocalHostPortOffset: localHostPortOffset,
			PersonaTokens:       personaTokens,
			AuditActorEmail:     auditActorEmail,
		}
		if lane == afE2ELaneCombined {
			fleetSetup.FleetKubeconfigPath = fleetKubeconfigPath
			fleetSetup.FleetCertDir = fleetCertDir
			fleetSetup.FleetClusterName = fleetClusterName
		}
		setup, marshalErr := json.Marshal(fleetSetup)
		Expect(marshalErr).NotTo(HaveOccurred())
		finishAFBeforeSuiteStep("master synchronized setup", suiteSetupStarted)
		return setup
	},
	func(data []byte) {
		workerSetupStarted := startAFBeforeSuiteStep("worker synchronized setup")
		decodeStarted := startAFBeforeSuiteStep("decode synchronized setup and initialize worker configuration")
		var setup afE2ESuiteSetup
		Expect(json.Unmarshal(data, &setup)).To(Succeed(), "suite setup context must decode")
		kubeconfigPath = setup.LocalKubeconfigPath
		auditActorEmail = setup.AuditActorEmail
		Expect(os.Setenv("KUBECONFIG", kubeconfigPath)).To(Succeed())
		Expect(os.Setenv("AF_E2E_HOST_PORT_OFFSET", strconv.Itoa(setup.LocalHostPortOffset))).To(Succeed())
		baseURL = e2eHostURL("https", 18443)
		caCertPath = filepath.Join(setup.LocalCertDir, "ca.crt")
		dexURL = e2eHostURL("https", 5556) + "/dex"
		clientID = "kubernaut-apifrontend"
		clientSecret = "e2e-client-secret"
		username = "e2e-user@kubernaut.ai"
		password = "password"
		Expect(seedDEXPersonaTokenCache(setup.PersonaTokens)).To(Succeed(),
			"synchronized DEX persona tokens must seed this Ginkgo worker")
		finishAFBeforeSuiteStep("decode synchronized setup and initialize worker configuration", decodeStarted)
		if os.Getenv("AF_E2E_HELPER_TESTS_ONLY") != trueFixture {
			httpClient = newTLSClient(caCertPath)
		} else {
			finishAFBeforeSuiteStep("worker synchronized setup", workerSetupStarted)
			return
		}

		clientsStarted := startAFBeforeSuiteStep("build local Kubernetes clients from kubeconfig")
		By("Building Kubernetes clients from kubeconfig")
		restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
		Expect(err).NotTo(HaveOccurred(), "failed to build REST config from kubeconfig")

		crScheme := k8sscheme.Scheme
		Expect(remediationv1alpha1.AddToScheme(crScheme)).To(Succeed())
		Expect(investigationsessionv1alpha1.AddToScheme(crScheme)).To(Succeed())

		k8sClient, err = client.New(restCfg, client.Options{Scheme: crScheme})
		Expect(err).NotTo(HaveOccurred(), "failed to create controller-runtime client")
		clientset, err = kubernetes.NewForConfig(restCfg)
		Expect(err).NotTo(HaveOccurred(), "failed to create kubernetes clientset")
		finishAFBeforeSuiteStep("build local Kubernetes clients from kubeconfig", clientsStarted)

		if setup.FleetClusterName != "" {
			fleetAFClusterName = setup.FleetClusterName
		}
		fleetAFKubeconfigPath = setup.FleetKubeconfigPath
		fleetAFEnabled = fleetAFKubeconfigPath != ""
		fleetAFSetupAttempted = fleetAFEnabled
		if fleetAFEnabled {
			fleetClientStarted := startAFBeforeSuiteStep("build Fleet Kubernetes clients and wait for Fleet AF TLS health")
			fleetAFBaseURL = "https://localhost:18443"
			fleetAFHTTPClient = newTLSClientForKubeconfig(filepath.Join(setup.FleetCertDir, "ca.crt"), fleetAFKubeconfigPath)

			fleetRESTConfig, fleetConfigErr := clientcmd.BuildConfigFromFlags("", fleetAFKubeconfigPath)
			Expect(fleetConfigErr).NotTo(HaveOccurred(), "failed to build Fleet REST config")
			fleetScheme := k8sscheme.Scheme
			Expect(remediationv1alpha1.AddToScheme(fleetScheme)).To(Succeed())
			Expect(investigationsessionv1alpha1.AddToScheme(fleetScheme)).To(Succeed())
			fleetAFK8sClient, err = client.New(fleetRESTConfig, client.Options{Scheme: fleetScheme})
			Expect(err).NotTo(HaveOccurred(), "failed to create Fleet Kubernetes client")

			Eventually(func() error {
				healthCtx, healthCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer healthCancel()
				req, requestErr := http.NewRequestWithContext(healthCtx, http.MethodGet, fleetAFBaseURL+"/healthz", nil)
				if requestErr != nil {
					return requestErr
				}
				resp, requestErr := fleetAFHTTPClient.Do(req)
				if requestErr != nil {
					return requestErr
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					return fmt.Errorf("fleet AF healthz returned %d", resp.StatusCode)
				}
				return nil
			}, 60*time.Second, 2*time.Second).Should(Succeed(), "Fleet-mode AF must be healthy over TLS")
			finishAFBeforeSuiteStep("build Fleet Kubernetes clients and wait for Fleet AF TLS health", fleetClientStarted)
		}

		// #2022/#2025/ADR-053: the mock-LLM's generic investigate fixture
		// (af_investigate, see the test-owned APIFrontend Mock LLM fixture)
		// targets this namespace, which — unlike sev-tier1-ns et al. — was
		// never actually created as a real Namespace object (only referenced
		// as a string in RR specs and Prometheus alert labels). AF's scope
		// check now fail-closes to unmanaged when neither the target resource
		// nor its namespace exists/is labeled, so this namespace must exist
		// and carry the managed label for kubernaut_investigate to proceed
		// past scope validation, matching a real Kubernaut deployment's
		// setup. The progressive, structured-artifact, and session_active
		// scenarios use dedicated fixtures below.
		fixturesStarted := startAFBeforeSuiteStep("ensure local managed namespaces and APIF test pods")
		Expect(kinfra.EnsureManagedNamespace(context.Background(), k8sClient, "af-investigate-e2e")).
			To(Succeed(), "af-investigate-e2e namespace must exist and be labeled managed")
		helpers.EnsureTestPods(context.Background(), k8sClient, "af-investigate-e2e", "af-investigate-target")
		Expect(kinfra.EnsureManagedNamespace(context.Background(), k8sClient, "af-progressive-e2e")).
			To(Succeed(), "af-progressive-e2e namespace must exist and be labeled managed")
		helpers.EnsureTestPods(context.Background(), k8sClient, "af-progressive-e2e", "af-progressive-target")
		Expect(kinfra.EnsureManagedNamespace(context.Background(), k8sClient, "af-structured-artifact-e2e")).
			To(Succeed(), "af-structured-artifact-e2e namespace must exist and be labeled managed")
		helpers.EnsureTestPods(context.Background(), k8sClient, "af-structured-artifact-e2e", "af-structured-artifact-target")

		// #1922 deliberately holds a single-driver session open while another
		// caller contends for it. Keep that lease on a dedicated target so it
		// cannot contaminate the independent progressive RCA contracts (#1407/
		// #1408) when Ginkgo schedules top-level specs concurrently.
		Expect(kinfra.EnsureManagedNamespace(context.Background(), k8sClient, "af-session-active-e2e")).
			To(Succeed(), "af-session-active-e2e namespace must exist and be labeled managed")
		helpers.EnsureTestPods(context.Background(), k8sClient, "af-session-active-e2e", "af-session-active-target")

		// structured_decision_e2e_test.go's groundSession helper uses its own
		// dedicated namespace/target (StructuredDecisionGrounding alert,
		// apifrontend_prometheus_e2e.go) rather than reusing af-investigate-e2e
		// above, to avoid fixture contention with concurrent specs under
		// Ginkgo --procs>1 (CI run 31320575553, E2E-AF-1395-001).
		Expect(kinfra.EnsureManagedNamespace(context.Background(), k8sClient, "af-structured-decision-e2e")).
			To(Succeed(), "af-structured-decision-e2e namespace must exist and be labeled managed")
		helpers.EnsureTestPods(context.Background(), k8sClient, "af-structured-decision-e2e",
			"structured-decision-target", "structured-decision-target-2",
			"structured-decision-target-3", "structured-decision-target-4")
		// #2817 (B1): E2E-AF-2817-020's dedicated managed fixture —
		// disambiguated from every other investigate scenario's target so
		// per-spec contention cannot strike under Ginkgo --procs>1.
		Expect(kinfra.EnsureManagedNamespace(context.Background(), k8sClient, "af-console-journey-e2e")).
			To(Succeed(), "af-console-journey-e2e namespace must exist and be labeled managed")
		helpers.EnsureTestPods(context.Background(), k8sClient, "af-console-journey-e2e", "console-journey-target")
		finishAFBeforeSuiteStep("ensure local managed namespaces and APIF test pods", fixturesStarted)

		healthURL := e2eHostURL("http", 18081)
		httpHealthStarted := startAFBeforeSuiteStep("wait for local AF HTTP health")
		Eventually(func() error {
			resp, err := http.Get(healthURL + "/healthz") //nolint:gosec,noctx // E2E health probe
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("healthz returned %d", resp.StatusCode)
			}
			return nil
		}, 60*time.Second, 2*time.Second).Should(Succeed(), "AF should become healthy on HTTP")
		finishAFBeforeSuiteStep("wait for local AF HTTP health", httpHealthStarted)

		tlsHealthStarted := startAFBeforeSuiteStep("wait for local AF TLS health")
		Eventually(func() error {
			resp, err := httpClient.Get(baseURL + "/healthz")
			if err != nil {
				return fmt.Errorf("TLS healthz failed: %w", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("TLS healthz returned %d", resp.StatusCode)
			}
			return nil
		}, 30*time.Second, 2*time.Second).Should(Succeed(), "AF should be reachable over TLS ("+baseURL+")")
		finishAFBeforeSuiteStep("wait for local AF TLS health", tlsHealthStarted)
		finishAFBeforeSuiteStep("worker synchronized setup", workerSetupStarted)
	},
)

var _ = SynchronizedAfterSuite(
	func() {},
	func() {
		_, _ = fmt.Fprintln(GinkgoWriter, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
		_, _ = fmt.Fprintln(GinkgoWriter, "AF E2E Test Suite - Teardown")
		_, _ = fmt.Fprintln(GinkgoWriter, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")

		setupFailed := !setupSucceeded
		lane := afE2ELaneFromEnv()
		clusters := apifrontendE2EClusterNames(lane, fleetAFSetupAttempted)
		anyFailure := setupFailed || anyTestFailed
		for _, cluster := range clusters {
			_, markerErr := os.Stat(afFailureMarkerPath(cluster))
			if markerErr != nil && !os.IsNotExist(markerErr) {
				_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: AF failure marker read failed: %v\n", markerErr)
			}
			clusterFailure := kinfra.ResolveAnyFailure(cluster, setupFailed, anyTestFailed || markerErr == nil, GinkgoWriter)
			defer func() {
				if err := os.Remove(afFailureMarkerPath(cluster)); err != nil && !os.IsNotExist(err) {
					_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: AF failure marker cleanup failed: %v\n", err)
				}
			}()
			anyFailure = anyFailure || clusterFailure
		}

		if anyFailure {
			_, _ = fmt.Fprintln(GinkgoWriter, "⚠️  Failure detected — collecting must-gather diagnostics BEFORE teardown")
			var existingClusters []string
			for _, cluster := range clusters {
				if kindClusterExists(context.Background(), cluster) {
					existingClusters = append(existingClusters, cluster)
				}
			}
			if len(existingClusters) == 0 {
				_, _ = fmt.Fprintln(GinkgoWriter, "  No Kind clusters were created; skipping must-gather build")
			} else {
				// DD-TESTING-003: production must-gather image on the "kind" network.
				mustGatherImage, buildErr := kinfra.BuildMustGatherImageForE2E(context.Background(), GinkgoWriter)
				if buildErr != nil {
					_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: Failed to build must-gather image (non-fatal): %v\n", buildErr)
				} else {
					for _, cluster := range existingClusters {
						mustGatherOutputDir := filepath.Join(os.TempDir(), "kubernaut-must-gather", "apifrontend", cluster)
						gatherCtx, gatherCancel := context.WithTimeout(context.Background(), 3*time.Minute)
						opts := kinfra.RunMustGatherImageOptions{
							ClusterName:     cluster,
							Image:           mustGatherImage,
							OutputDir:       mustGatherOutputDir,
							Namespace:       e2eNamespace,
							UsePodman:       true,
							ExtraNamespaces: apifrontendMustGatherExtraNamespaces(cluster, fleetAFSetupAttempted),
						}
						kubeconfig := getEnvOrDefault("AF_E2E_KUBECONFIG", os.Getenv("HOME")+"/.kube/"+cluster+"-config")
						// Match BeforeSuite even if setup fails before workers receive
						// their synchronized AF_E2E_KUBECONFIG.
						if cluster == fleetAFClusterName {
							kubeconfig = getEnvOrDefault("AF_E2E_FLEET_KUBECONFIG", os.Getenv("HOME")+"/.kube/"+cluster+"-config")
						}
						cleanup, prepareErr := kinfra.PrepareMustGatherDataStorage(gatherCtx, &opts, kubeconfig, kinfra.InterServiceCAPath(kubeconfig))
						if prepareErr != nil {
							_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: DS collector transport preparation failed (other diagnostics continue): %v\n", prepareErr)
						}
						ownedDiagnostics := filepath.Join(os.TempDir(), "kubernaut-must-gather", "fleet-api", cluster+"-control-plane")
						if info, err := os.Stat(ownedDiagnostics); err == nil && info.IsDir() {
							opts.FleetDiagnosticsDir = ownedDiagnostics
						}
						if err := kinfra.RunMustGatherImage(gatherCtx, opts, GinkgoWriter); err != nil {
							_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: Failed to collect must-gather from %s (non-fatal): %v\n", cluster, err)
						}
						if err := cleanup(); err != nil {
							_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: DS collector credential cleanup failed: %v\n", err)
						}
						gatherCancel()
					}
				}
			}
		}

		coverageClusterName := e2eClusterName
		if lane == afE2ELaneFleet {
			coverageClusterName = fleetAFClusterName
		}
		if kindClusterExists(context.Background(), coverageClusterName) {
			_, _ = fmt.Fprintln(GinkgoWriter, "\nCollecting E2E binary coverage data (DD-TEST-007)...")
			if err := kinfra.CollectAFE2EBinaryCoverage(coverageClusterName, GinkgoWriter); err != nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: Coverage collection failed (non-fatal): %v\n", err)
			}
		}

		if os.Getenv("AF_E2E_SKIP_TEARDOWN") == trueFixture {
			_, _ = fmt.Fprintln(GinkgoWriter, "Skipping teardown (AF_E2E_SKIP_TEARDOWN=true)")
			return
		}
		if os.Getenv("AF_E2E_SKIP_INFRA") == trueFixture {
			return
		}

		for _, cluster := range clusters {
			if !kindClusterExists(context.Background(), cluster) {
				continue
			}
			if err := kinfra.DeleteCluster(cluster, "apifrontend", anyFailure, GinkgoWriter); err != nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: Cluster %s deletion failed: %v\n", cluster, err)
			}
		}
	},
)
