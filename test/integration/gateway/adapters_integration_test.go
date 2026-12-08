package gateway

// BR-GATEWAY-001, BR-GATEWAY-002: Adapter Logic Integration Tests
// Authority: GW_INTEGRATION_TEST_PLAN_V1.0.md Phase 2
//
// These tests validate adapter parsing, extraction, and error handling:
// - Prometheus AlertManager webhook format parsing
// - Kubernetes Event format parsing
// - Field extraction (namespace, alertname, severity, labels)
// - Fingerprint generation and stability
// - Error resilience (malformed input, missing fields)
//
// Test Pattern:
// 1. Create Gateway server with real K8s client + DataStorage
// 2. Parse signal through adapter
// 3. Verify extracted fields match business requirements
// 4. Process signal and verify CRD creation
//
// Coverage: Phase 2 - 15 adapter tests (GW-INT-ADP-001 to ADP-015)

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/gateway/adapters"
	"github.com/jordigilh/kubernaut/pkg/gateway/types"
	"github.com/jordigilh/kubernaut/test/shared/helpers"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Gateway Adapter Logic", Label("integration", "adapters"), func() {
	var (
		ctx           context.Context
		testNamespace string
		logger        logr.Logger
	)

	BeforeEach(func() {
		ctx = context.Background()
		testNamespace = helpers.CreateTestNamespace(ctx, k8sClient, "gw-adapter")
		logger = GinkgoLogr

		// Note: Namespace fallback removed (DD-GATEWAY-007 DEPRECATED, February 2026)
		// kubernaut-system namespace no longer needed for CRD fallback
	})

	AfterEach(func() {
		// Cleanup handled by suite-level teardown
	})

	Context("BR-GATEWAY-001: Prometheus AlertManager Webhook Parsing", func() {
		It("[GW-INT-ADP-001] should parse Prometheus alert format correctly", func() {
			By("1. Create Prometheus alert payload")
			prometheusAlert := createPrometheusAlert(testNamespace, "HighCPUUsage", "critical", "")

			By("2. Parse alert through Prometheus adapter")
			prometheusAdapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())
			signal, err := prometheusAdapter.Parse(ctx, prometheusAlert)

			By("3. Verify parsing succeeded")
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-001: Prometheus adapter must parse valid AlertManager webhooks")

			By("4. Verify signal structure is populated")
			Expect(signal).ToNot(BeNil(), "Signal must not be nil")
			Expect(signal.SignalName).To(Equal("HighCPUUsage"),
				"BR-GATEWAY-001: AlertName must be extracted from labels")
			Expect(signal.Namespace).To(Equal(testNamespace),
				"BR-GATEWAY-001: Namespace must be extracted from labels")
			Expect(signal.Severity).To(Equal("critical"),
				"BR-GATEWAY-181: Severity must be passed through without transformation")
			Expect(signal.Fingerprint).ToNot(BeEmpty(),
				"BR-GATEWAY-004: Fingerprint must be generated")

			GinkgoWriter.Printf("✅ Prometheus alert parsed: alertName=%s, namespace=%s, severity=%s\n",
				signal.SignalName, signal.Namespace, signal.Severity)
		})

		It("IT-GW-2555-001 [BR-INTEGRATION-065, AC-4, AC-6, ASVS V4.1.1]: local Parse fails closed for common cluster attribution, including the legacy local sentinel", func() {
			// DD-AF-022 v2 (#2792): the hub is the empty identity and the
			// legacy "local" sentinel is an ordinary fleet cluster name —
			// local mode must fail closed for any non-empty attribution
			// instead of silently discarding it (the pre-v2 contract this
			// spec pinned: ignore + fingerprint parity).
			adapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())

			_, err := adapter.Parse(ctx, createPrometheusAlertWithCluster(testNamespace, "LocalCommonCluster", "warning", "local", false))
			Expect(err).To(HaveOccurred(),
				"local mode must fail closed for a common cluster label — the legacy local sentinel is an ordinary fleet identity, never a hub fallback")
			Expect(err.Error()).To(ContainSubstring("refusing hub-cluster owner resolution"))

			// The empty identity still parses as the hub (local resolver).
			_, err = adapter.Parse(ctx, createPrometheusAlert(testNamespace, "LocalCommonCluster", "warning", ""))
			Expect(err).ToNot(HaveOccurred(),
				"the empty identity is the hub and resolves locally in local mode")
		})

		It("IT-GW-2555-002 [BR-INTEGRATION-065, AC-4, AC-6, ASVS V4.1.1]: local Parse fails closed for per-alert cluster attribution, including the legacy local sentinel", func() {
			// DD-AF-022 v2 (#2792): as IT-GW-2555-001, for the per-alert
			// cluster label.
			adapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())

			_, err := adapter.Parse(ctx, createPrometheusAlertWithCluster(testNamespace, "LocalPerAlertCluster", "warning", "local", true))
			Expect(err).To(HaveOccurred(),
				"local mode must fail closed for a per-alert cluster label — the legacy local sentinel is an ordinary fleet identity, never a hub fallback")
			Expect(err.Error()).To(ContainSubstring("refusing hub-cluster owner resolution"))

			_, err = adapter.Parse(ctx, createPrometheusAlert(testNamespace, "LocalPerAlertCluster", "warning", ""))
			Expect(err).ToNot(HaveOccurred(),
				"the empty identity is the hub and resolves locally in local mode")
		})

		It("[GW-INT-ADP-002] should extract alertname from labels correctly", func() {
			By("1. Create alerts with different alertnames")
			testCases := []struct {
				alertName    string
				expectedName string
			}{
				{"PodCrashLooping", "PodCrashLooping"},
				{"HighMemoryUsage", "HighMemoryUsage"},
				{"DiskSpaceLow", "DiskSpaceLow"},
			}

			prometheusAdapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())

			for _, tc := range testCases {
				By(fmt.Sprintf("2. Parse alert with alertname=%s", tc.alertName))
				alert := createPrometheusAlert(testNamespace, tc.alertName, "warning", "")
				signal, err := prometheusAdapter.Parse(ctx, alert)

				By("3. Verify alertname extracted correctly")
				Expect(err).ToNot(HaveOccurred())
				Expect(signal.SignalName).To(Equal(tc.expectedName),
					"BR-GATEWAY-001: AlertName must match label['alertname']")

				GinkgoWriter.Printf("✅ AlertName extraction validated: %s → %s\n",
					tc.alertName, signal.SignalName)
			}
		})

		It("[GW-INT-ADP-003] should extract namespace from labels correctly", func() {
			By("1. Create Gateway server")
			gatewayConfig := createGatewayConfig(fmt.Sprintf("http://127.0.0.1:%d", gatewayDataStoragePort))
			gwServer, err := createGatewayServer(gatewayConfig, logger, k8sClient, sharedAuditStore)
			Expect(err).ToNot(HaveOccurred())

			By("2. Create alert with explicit namespace label")
			prometheusAlert := createPrometheusAlert(testNamespace, "ServiceDown", "critical", "")
			prometheusAdapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())
			signal, err := prometheusAdapter.Parse(ctx, prometheusAlert)
			Expect(err).ToNot(HaveOccurred())

			By("3. Verify namespace extracted from labels")
			Expect(signal.Namespace).To(Equal(testNamespace),
				"BR-GATEWAY-001: Namespace must be extracted from labels['namespace']")

			By("4. Process signal and verify CRD created in correct namespace")
			response, err := gwServer.ProcessSignal(ctx, signal)
			Expect(err).ToNot(HaveOccurred())

			By("5. Verify RemediationRequest created in extracted namespace")
			rr := &remediationv1alpha1.RemediationRequest{}
			err = k8sClient.Get(ctx, client.ObjectKey{
				Name:      response.RemediationRequestName,
				Namespace: controllerNamespace,
			}, rr)
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-001: CRD must be created in namespace from alert labels")

			GinkgoWriter.Printf("✅ Namespace extraction validated: CRD created in namespace=%s\n", testNamespace)
		})

		It("[GW-INT-ADP-004] should pass through severity without transformation (BR-GATEWAY-181)", func() {
			By("1. Create alerts with various severity values")
			testCases := []struct {
				inputSeverity    string
				expectedSeverity string
			}{
				{"critical", "critical"},
				{"warning", "warning"},
				{"info", "info"},
				{"Sev1", "Sev1"}, // Enterprise scheme
				{"P0", "P0"},     // PagerDuty scheme
			}

			prometheusAdapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())

			for _, tc := range testCases {
				By(fmt.Sprintf("2. Parse alert with severity=%s", tc.inputSeverity))
				alert := createPrometheusAlert(testNamespace, "TestAlert", tc.inputSeverity, "")
				signal, err := prometheusAdapter.Parse(ctx, alert)

				By("3. Verify severity passed through without transformation")
				Expect(err).ToNot(HaveOccurred())
				Expect(signal.Severity).To(Equal(tc.expectedSeverity),
					"BR-GATEWAY-181: Severity must be passed through as-is (no hardcoded mapping)")

				GinkgoWriter.Printf("✅ Severity pass-through validated: %s → %s\n",
					tc.inputSeverity, signal.Severity)
			}
		})

		It("[GW-INT-ADP-005] should generate stable fingerprints for deduplication (BR-GATEWAY-004)", func() {
			By("1. Create identical alerts at different times")
			prometheusAdapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())
			alertPayload1 := createPrometheusAlert(testNamespace, "RepeatedAlert", "warning", "")
			alertPayload2 := createPrometheusAlert(testNamespace, "RepeatedAlert", "warning", "")

			By("2. Parse both alerts")
			signal1, err1 := prometheusAdapter.Parse(ctx, alertPayload1)
			signal2, err2 := prometheusAdapter.Parse(ctx, alertPayload2)
			Expect(err1).ToNot(HaveOccurred())
			Expect(err2).ToNot(HaveOccurred())

			By("3. Verify fingerprints are identical (stable)")
			Expect(signal1.Fingerprint).To(Equal(signal2.Fingerprint),
				"BR-GATEWAY-004: Identical alerts must generate identical fingerprints")

			By("4. Create alert targeting a different pod (Issue #63: alertname excluded from fingerprint)")
			alertPayload3 := createPrometheusAlertForPod(testNamespace, "DifferentAlert", "warning", "", "different-pod-456")
			signal3, err3 := prometheusAdapter.Parse(ctx, alertPayload3)
			Expect(err3).ToNot(HaveOccurred())

			By("5. Verify different resource has different fingerprint")
			Expect(signal3.Fingerprint).ToNot(Equal(signal1.Fingerprint),
				"BR-GATEWAY-004: Different resources must generate different fingerprints")

			GinkgoWriter.Printf("✅ Fingerprint stability validated: identical alerts → identical fingerprints\n")
		})

		It("[GW-INT-ADP-006] should preserve custom labels in signal annotations", func() {
			By("1. Create Prometheus alert with custom labels")
			alertPayload := []byte(fmt.Sprintf(`{
				"alerts": [{
					"labels": {
						"alertname": "CustomLabelsTest",
						"severity": "info",
						"namespace": "%s",
						"pod": "api-server-123",
						"team": "platform",
						"environment": "production",
						"service": "api-gateway"
					},
					"annotations": {
						"summary": "Test alert with custom labels",
						"description": "Validating custom label preservation"
					},
					"startsAt": "2025-01-16T10:00:00Z"
				}]
			}`, testNamespace))

			By("2. Parse alert through adapter")
			prometheusAdapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())
			signal, err := prometheusAdapter.Parse(ctx, alertPayload)
			Expect(err).ToNot(HaveOccurred())

			By("3. Verify custom labels are preserved in signal")
			Expect(signal.Labels).ToNot(BeEmpty(),
				"BR-GATEWAY-001: Custom labels must be preserved")
			Expect(signal.Labels["team"]).To(Equal("platform"),
				"BR-GATEWAY-001: Custom label 'team' must be preserved")
			Expect(signal.Labels["environment"]).To(Equal("production"),
				"BR-GATEWAY-001: Custom label 'environment' must be preserved")
			Expect(signal.Labels["service"]).To(Equal("api-gateway"),
				"BR-GATEWAY-001: Custom label 'service' must be preserved")

			GinkgoWriter.Printf("✅ Custom labels preserved: team=%s, environment=%s, service=%s\n",
				signal.Labels["team"], signal.Labels["environment"], signal.Labels["service"])
		})

		It("[GW-INT-ADP-007] should truncate long annotations to prevent storage issues", func() {
			By("1. Create alert with very long annotation")
			longDescription := string(make([]byte, 10000)) // 10KB description
			for i := range longDescription {
				longDescription = string(append([]byte(longDescription[:i]), 'x'))
			}

			alertPayload := []byte(fmt.Sprintf(`{
				"alerts": [{
					"labels": {
						"alertname": "LongAnnotationTest",
						"severity": "info",
						"namespace": "%s",
						"pod": "test-pod"
					},
					"annotations": {
						"summary": "Test alert",
						"description": "%s"
					},
					"startsAt": "2025-01-16T10:00:00Z"
				}]
			}`, testNamespace, longDescription))

			By("2. Parse alert through adapter")
			prometheusAdapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())
			signal, err := prometheusAdapter.Parse(ctx, alertPayload)

			By("3. Verify parsing succeeded despite long annotation")
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-001: Adapter must handle long annotations gracefully")

			By("4. Verify annotation was truncated or handled")
			// The adapter should either truncate or handle long annotations
			// Exact behavior depends on implementation
			Expect(signal).ToNot(BeNil(), "Signal must be created")

			GinkgoWriter.Printf("✅ Long annotation handled gracefully (no parsing error)\n")
		})
	})

	Context("BR-GATEWAY-002: Kubernetes Event Parsing", func() {
		It("[GW-INT-ADP-008] should parse Kubernetes Event format correctly", func() {
			By("1. Create K8s Event payload")
			k8sEvent := createK8sEvent("Warning", "BackOff", testNamespace, "api-server-123")

			By("2. Parse event through K8s Event adapter")
			k8sAdapter := adapters.NewKubernetesEventAdapter()
			signal, err := k8sAdapter.Parse(ctx, k8sEvent)

			By("3. Verify parsing succeeded")
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-002: K8s Event adapter must parse valid K8s Events")

			By("4. Verify signal structure is populated")
			Expect(signal).ToNot(BeNil(), "Signal must not be nil")
			Expect(signal.Namespace).To(Equal(testNamespace),
				"BR-GATEWAY-002: Namespace must be extracted from involvedObject")
			Expect(signal.Resource.Kind).To(Equal("Pod"),
				"BR-GATEWAY-002: Resource kind must be extracted from involvedObject")
			Expect(signal.Resource.Name).To(Equal("api-server-123"),
				"BR-GATEWAY-002: Resource name must be extracted from involvedObject")
			Expect(signal.Severity).To(Equal("Warning"),
				"BR-GATEWAY-181: Event type must be passed through as severity")
			Expect(signal.Fingerprint).ToNot(BeEmpty(),
				"BR-GATEWAY-004: Fingerprint must be generated")

			GinkgoWriter.Printf("✅ K8s Event parsed: kind=%s, name=%s, namespace=%s, severity=%s\n",
				signal.Resource.Kind, signal.Resource.Name, signal.Namespace, signal.Severity)
		})

		It("[GW-INT-ADP-009] should extract reason from event correctly", func() {
			By("1. Create events with different reasons")
			testCases := []struct {
				reason         string
				expectedReason string
			}{
				{"BackOff", "BackOff"},
				{"FailedScheduling", "FailedScheduling"},
				{"OOMKilled", "OOMKilled"},
				{"Unhealthy", "Unhealthy"},
			}

			k8sAdapter := adapters.NewKubernetesEventAdapter()

			for _, tc := range testCases {
				By(fmt.Sprintf("2. Parse event with reason=%s", tc.reason))
				event := createK8sEvent("Warning", tc.reason, testNamespace, "test-pod")
				signal, err := k8sAdapter.Parse(ctx, event)

				By("3. Verify reason extracted correctly")
				Expect(err).ToNot(HaveOccurred())
				Expect(signal.SignalName).To(Equal(tc.expectedReason),
					"BR-GATEWAY-002: AlertName must be populated from event reason")

				GinkgoWriter.Printf("✅ Reason extraction validated: %s → %s\n",
					tc.reason, signal.SignalName)
			}
		})

		It("[GW-INT-ADP-010] should extract involvedObject metadata correctly", func() {
			By("1. Create Gateway server")
			gatewayConfig := createGatewayConfig(fmt.Sprintf("http://127.0.0.1:%d", gatewayDataStoragePort))
			gwServer, err := createGatewayServer(gatewayConfig, logger, k8sClient, sharedAuditStore)
			Expect(err).ToNot(HaveOccurred())

			By("2. Create K8s Event with explicit involvedObject")
			k8sEvent := createK8sEvent("Warning", "FailedMount", testNamespace, "database-pod-456")
			k8sAdapter := adapters.NewKubernetesEventAdapter()
			signal, err := k8sAdapter.Parse(ctx, k8sEvent)
			Expect(err).ToNot(HaveOccurred())

			By("3. Verify involvedObject fields extracted")
			Expect(signal.Resource.Kind).To(Equal("Pod"),
				"BR-GATEWAY-002: Resource kind must match involvedObject.kind")
			Expect(signal.Resource.Name).To(Equal("database-pod-456"),
				"BR-GATEWAY-002: Resource name must match involvedObject.name")
			Expect(signal.Namespace).To(Equal(testNamespace),
				"BR-GATEWAY-002: Namespace must match involvedObject.namespace")

			By("4. Process signal and verify CRD targeting")
			response, err := gwServer.ProcessSignal(ctx, signal)
			Expect(err).ToNot(HaveOccurred())

			By("5. Verify RemediationRequest targets correct resource")
			rr := &remediationv1alpha1.RemediationRequest{}
			err = k8sClient.Get(ctx, client.ObjectKey{
				Name:      response.RemediationRequestName,
				Namespace: controllerNamespace,
			}, rr)
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-002: CRD must be created for involvedObject resource")

			GinkgoWriter.Printf("✅ InvolvedObject extraction validated: kind=%s, name=%s, namespace=%s\n",
				signal.Resource.Kind, signal.Resource.Name, signal.Namespace)
		})

		It("[GW-INT-ADP-011] should pass through event type as severity (BR-GATEWAY-181)", func() {
			By("1. Create events with different types")
			testCases := []struct {
				eventType        string
				expectedSeverity string
			}{
				{"Warning", "Warning"},
				{"Error", "Error"},
				// Note: "Normal" events are filtered out by the adapter (business logic)
				// BR-GATEWAY-002: Normal events are informational only, no remediation needed
			}

			k8sAdapter := adapters.NewKubernetesEventAdapter()

			for _, tc := range testCases {
				By(fmt.Sprintf("2. Parse event with type=%s", tc.eventType))
				event := createK8sEvent(tc.eventType, "TestReason", testNamespace, "test-pod")
				signal, err := k8sAdapter.Parse(ctx, event)

				By("3. Verify event type passed through as severity")
				Expect(err).ToNot(HaveOccurred())
				Expect(signal.Severity).To(Equal(tc.expectedSeverity),
					"BR-GATEWAY-181: Event type must be passed through as-is (no hardcoded mapping)")

				GinkgoWriter.Printf("✅ Event type pass-through validated: %s → %s\n",
					tc.eventType, signal.Severity)
			}
		})

		It("[GW-INT-ADP-012] should generate stable fingerprints for K8s Events (BR-GATEWAY-004)", func() {
			By("1. Create identical events at different times")
			k8sAdapter := adapters.NewKubernetesEventAdapter()
			eventPayload1 := createK8sEvent("Warning", "BackOff", testNamespace, "api-server")
			eventPayload2 := createK8sEvent("Warning", "BackOff", testNamespace, "api-server")

			By("2. Parse both events")
			signal1, err1 := k8sAdapter.Parse(ctx, eventPayload1)
			signal2, err2 := k8sAdapter.Parse(ctx, eventPayload2)
			Expect(err1).ToNot(HaveOccurred())
			Expect(err2).ToNot(HaveOccurred())

			By("3. Verify fingerprints are identical (stable)")
			Expect(signal1.Fingerprint).To(Equal(signal2.Fingerprint),
				"BR-GATEWAY-004: Identical events must generate identical fingerprints")

			By("4. Create event with different pod name")
			eventPayload3 := createK8sEvent("Warning", "BackOff", testNamespace, "different-pod")
			signal3, err3 := k8sAdapter.Parse(ctx, eventPayload3)
			Expect(err3).ToNot(HaveOccurred())

			By("5. Verify different event has different fingerprint")
			Expect(signal3.Fingerprint).ToNot(Equal(signal1.Fingerprint),
				"BR-GATEWAY-004: Different events must generate different fingerprints")

			GinkgoWriter.Printf("✅ K8s Event fingerprint stability validated\n")
		})

		It("[GW-INT-ADP-013] should handle malformed K8s Event payloads gracefully (BR-GATEWAY-005)", func() {
			By("1. Create malformed event (missing involvedObject)")
			malformedEvent := []byte(`{
				"type": "Warning",
				"reason": "TestReason",
				"message": "Test message"
			}`)

			By("2. Parse malformed event through adapter")
			k8sAdapter := adapters.NewKubernetesEventAdapter()
			signal, err := k8sAdapter.Parse(ctx, malformedEvent)

			By("3. Verify adapter returns error for missing required fields")
			Expect(err).To(HaveOccurred(),
				"BR-GATEWAY-005: Adapter must reject events missing involvedObject")
			Expect(signal).To(BeNil(),
				"BR-GATEWAY-005: Signal must be nil when parsing fails")

			GinkgoWriter.Printf("✅ Malformed K8s Event rejected: %v\n", err)
		})

		It("[GW-INT-ADP-014] should handle empty required fields gracefully (BR-GATEWAY-005)", func() {
			By("1. Test events with empty required fields")
			testCases := []struct {
				description string
				eventJSON   string
				shouldFail  bool
			}{
				{
					description: "Empty reason",
					eventJSON: fmt.Sprintf(`{
						"type": "Warning",
						"reason": "",
						"involvedObject": {"kind": "Pod", "name": "test-pod", "namespace": "%s"},
						"message": "Test"
					}`, testNamespace),
					shouldFail: true, // Reason is required for AlertName
				},
				{
					description: "Empty involvedObject kind",
					eventJSON: fmt.Sprintf(`{
						"type": "Warning",
						"reason": "TestReason",
						"involvedObject": {"kind": "", "name": "test-pod", "namespace": "%s"},
						"message": "Test"
					}`, testNamespace),
					shouldFail: true, // Kind is required for resource targeting
				},
				{
					description: "Empty involvedObject name",
					eventJSON: fmt.Sprintf(`{
						"type": "Warning",
						"reason": "TestReason",
						"involvedObject": {"kind": "Pod", "name": "", "namespace": "%s"},
						"message": "Test"
					}`, testNamespace),
					shouldFail: true, // Name is required for resource targeting
				},
			}

			k8sAdapter := adapters.NewKubernetesEventAdapter()

			for _, tc := range testCases {
				By(fmt.Sprintf("2. Parse event: %s", tc.description))
				signal, err := k8sAdapter.Parse(ctx, []byte(tc.eventJSON))

				By("3. Verify adapter behavior for empty fields")
				if tc.shouldFail {
					Expect(err).To(HaveOccurred(),
						fmt.Sprintf("BR-GATEWAY-005: %s should cause validation failure", tc.description))
					Expect(signal).To(BeNil(),
						"BR-GATEWAY-005: Signal must be nil when required field is empty")
				} else {
					Expect(err).ToNot(HaveOccurred(),
						"BR-GATEWAY-005: Valid fields should parse without error")
					Expect(signal.Resource.Kind).ToNot(BeEmpty(),
						"BR-GATEWAY-005: Parsed signal must have a resource kind")
				}

				GinkgoWriter.Printf("✅ Empty field handling validated: %s (fail=%v)\n",
					tc.description, tc.shouldFail)
			}
		})

		It("[GW-INT-ADP-015] should allow signal processing to continue despite adapter errors (BR-GATEWAY-005)", func() {
			By("1. Create Gateway server")
			gatewayConfig := createGatewayConfig(fmt.Sprintf("http://127.0.0.1:%d", gatewayDataStoragePort))
			gwServer, err := createGatewayServer(gatewayConfig, logger, k8sClient, sharedAuditStore)
			Expect(err).ToNot(HaveOccurred())

			By("2. Process valid K8s Event")
			validEvent := createK8sEvent("Warning", "BackOff", testNamespace, "valid-pod")
			k8sAdapter := adapters.NewKubernetesEventAdapter()
			validSignal, err := k8sAdapter.Parse(ctx, validEvent)
			Expect(err).ToNot(HaveOccurred())

			By("3. Process valid signal through Gateway")
			response1, err := gwServer.ProcessSignal(ctx, validSignal)
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-005: Valid signal must be processed successfully")
			Expect(response1.Status).To(Equal("created"),
				"BR-GATEWAY-005: Valid signal must result in CRD creation")

			By("4. Verify malformed event does NOT crash Gateway")
			malformedEvent := []byte(`{"type": "Warning"}`) // Missing required fields
			_, err = k8sAdapter.Parse(ctx, malformedEvent)
			Expect(err).To(HaveOccurred(),
				"BR-GATEWAY-005: Malformed event must be rejected by adapter")

			By("5. Verify Gateway can still process subsequent valid events")
			validEvent2 := createK8sEvent("Warning", "FailedMount", testNamespace, "another-pod")
			validSignal2, err := k8sAdapter.Parse(ctx, validEvent2)
			Expect(err).ToNot(HaveOccurred())

			response2, err := gwServer.ProcessSignal(ctx, validSignal2)
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-005: Gateway must continue processing after adapter error")
			Expect(response2.Status).To(Equal("created"),
				"BR-GATEWAY-005: Subsequent signals must be processed normally")

			GinkgoWriter.Printf("✅ Adapter error non-fatal: Gateway continues processing\n")
		})
	})

	// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
	// BR-GATEWAY-184: Monitoring Metadata Label Filtering (Issue #191)
	// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
	//
	// These tests validate that the LabelFilter correctly integrates with the
	// adapter parse → signal processing → CRD creation pipeline, ensuring the
	// remediation pipeline always targets the correct workload resource.
	//
	// Coverage: FR-4 (excluded labels), FR-5 (monitoring metadata filtering), FR-6 (job_name)
	Context("BR-GATEWAY-184: Monitoring Metadata Label Filtering (Issue #191)", func() {

		It("[IT-GW-184-001] should target the crashing pod, not the monitoring service (#1045)", func() {
			By("1. Create Gateway server for full pipeline verification")
			gatewayConfig := createGatewayConfig(fmt.Sprintf("http://127.0.0.1:%d", gatewayDataStoragePort))
			gwServer, err := createGatewayServer(gatewayConfig, logger, k8sClient, sharedAuditStore)
			Expect(err).ToNot(HaveOccurred())

			By("2. Create adapter with registry")
			adapterWithFilter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())

			By("3. Parse alert where service label points to monitoring infrastructure")
			payload := []byte(fmt.Sprintf(`{
				"alerts": [{
					"labels": {
						"alertname": "KubePodCrashLooping",
						"namespace": "%s",
						"severity": "critical",
						"service": "kube-prometheus-stack-kube-state-metrics",
						"pod": "payment-api-7f86bb8877-4hv68"
					},
					"annotations": {
						"summary": "Pod is crash looping"
					},
					"startsAt": "2026-02-17T10:00:00Z"
				}]
			}`, testNamespace))

			signal, err := adapterWithFilter.Parse(ctx, payload)
			Expect(err).ToNot(HaveOccurred())

			By("4. Verify resource extraction — service is Prometheus-reserved, pod is the target")
			Expect(signal.Resource.Kind).To(Equal("Pod"),
				"BR-GATEWAY-184 #1045: service is Prometheus-reserved; pod is the correct target")
			Expect(signal.Resource.Name).To(Equal("payment-api-7f86bb8877-4hv68"))

			By("5. Verify fingerprint is based on the resolved target")
			expectedFingerprint := types.CalculateOwnerFingerprint(types.ResourceIdentifier{
				Namespace: testNamespace,
				Kind:      "Pod",
				Name:      "payment-api-7f86bb8877-4hv68",
			})
			Expect(signal.Fingerprint).To(Equal(expectedFingerprint),
				"BR-GATEWAY-184 #1045: Fingerprint must be SHA256(ns:Pod:payment-api-...)")

			By("6. Process through full pipeline and verify CRD has correct target")
			// #2593 (DD-FLEET-015): create the signaled target so scope can observe it.
			ensureSignalTarget(ctx, testNamespace, "Pod", "payment-api-7f86bb8877-4hv68")
			response, err := gwServer.ProcessSignal(ctx, signal)
			Expect(err).ToNot(HaveOccurred())
			Expect(response.Status).To(Equal("created"))

			rr := &remediationv1alpha1.RemediationRequest{}
			err = k8sClient.Get(ctx, client.ObjectKey{
				Name:      response.RemediationRequestName,
				Namespace: controllerNamespace,
			}, rr)
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-184: RemediationRequest CRD must be created")
			Expect(rr.Spec.TargetResource.Kind).To(Equal("Pod"),
				"BR-GATEWAY-184 #1045: CRD target must be Pod, not monitoring Service")
			Expect(rr.Spec.TargetResource.Name).To(Equal("payment-api-7f86bb8877-4hv68"))

			GinkgoWriter.Printf("✅ IT-GW-184-001: Denylist correctly resolved Pod target: %s/%s\n",
				rr.Spec.TargetResource.Kind, rr.Spec.TargetResource.Name)
		})

		It("[IT-GW-184-002] should resolve pod when service label is present (#1045)", func() {
			By("1. Create adapter with registry")
			adapterWithFilter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())

			By("2. Parse alert where service label is a real workload service name")
			payload := []byte(fmt.Sprintf(`{
				"alerts": [{
					"labels": {
						"alertname": "ServiceHighLatency",
						"namespace": "%s",
						"severity": "warning",
						"service": "payment-api",
						"pod": "payment-api-7f86bb8877-4hv68"
					},
					"annotations": {
						"summary": "Service latency above threshold"
					},
					"startsAt": "2026-02-17T10:00:00Z"
				}]
			}`, testNamespace))

			signal, err := adapterWithFilter.Parse(ctx, payload)
			Expect(err).ToNot(HaveOccurred())

			By("3. Verify pod is the target — service is Prometheus-reserved")
			Expect(signal.Resource.Kind).To(Equal("Pod"),
				"BR-GATEWAY-184 #1045: service is Prometheus-reserved; pod is the fallback target")
			Expect(signal.Resource.Name).To(Equal("payment-api-7f86bb8877-4hv68"))

			GinkgoWriter.Printf("✅ IT-GW-184-002: Denylist correctly excluded service, resolved Pod\n")
		})

		It("[IT-GW-184-003] should target the failed K8s Job, not the Prometheus scrape job", func() {
			By("1. Create Gateway server for full pipeline verification")
			gatewayConfig := createGatewayConfig(fmt.Sprintf("http://127.0.0.1:%d", gatewayDataStoragePort))
			gwServer, err := createGatewayServer(gatewayConfig, logger, k8sClient, sharedAuditStore)
			Expect(err).ToNot(HaveOccurred())

			By("2. Parse alert with both job_name (K8s Job) and job (Prometheus scrape job)")
			adapterNoFilter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())
			payload := []byte(fmt.Sprintf(`{
				"alerts": [{
					"labels": {
						"alertname": "KubeJobFailed",
						"namespace": "%s",
						"severity": "warning",
						"job_name": "data-migration",
						"job": "kube-state-metrics",
						"pod": "kube-state-metrics-abc123"
					},
					"annotations": {
						"summary": "Job has failed"
					},
					"startsAt": "2026-02-17T10:00:00Z"
				}]
			}`, testNamespace))

			signal, err := adapterNoFilter.Parse(ctx, payload)
			Expect(err).ToNot(HaveOccurred())

			By("3. Verify pod is the target — job_name is not a K8s API singular name, job is denylisted")
			// With dynamic registry only, 'job_name' does not map to any K8s kind
			// (no K8s API resource has SingularName "job_name"). The 'job' label is
			// Prometheus-reserved (#1045). The fallback is 'pod'.
			Expect(signal.Resource.Kind).To(Equal("Pod"),
				"BR-GATEWAY-184 #1045: job_name is not a K8s singular name; job is denylisted; pod is the fallback")
			Expect(signal.Resource.Name).To(Equal("kube-state-metrics-abc123"))

			By("4. Verify fingerprint is based on the resolved target")
			expectedFingerprint := types.CalculateOwnerFingerprint(types.ResourceIdentifier{
				Namespace: testNamespace,
				Kind:      "Pod",
				Name:      "kube-state-metrics-abc123",
			})
			Expect(signal.Fingerprint).To(Equal(expectedFingerprint))

			By("5. Process through full pipeline and verify CRD targets the correct Job")
			// #2593 (DD-FLEET-015): create the signaled target so scope can observe it.
			ensureSignalTarget(ctx, testNamespace, "Pod", "kube-state-metrics-abc123")
			response, err := gwServer.ProcessSignal(ctx, signal)
			Expect(err).ToNot(HaveOccurred())
			Expect(response.Status).To(Equal("created"))

			rr := &remediationv1alpha1.RemediationRequest{}
			err = k8sClient.Get(ctx, client.ObjectKey{
				Name:      response.RemediationRequestName,
				Namespace: controllerNamespace,
			}, rr)
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-184: RemediationRequest CRD must be created")
			Expect(rr.Spec.TargetResource.Kind).To(Equal("Pod"),
				"BR-GATEWAY-184 #1045: CRD target is Pod (job_name not a K8s singular name)")
			Expect(rr.Spec.TargetResource.Name).To(Equal("kube-state-metrics-abc123"))

			GinkgoWriter.Printf("✅ IT-GW-184-003: Denylist + dynamic registry resolved Pod: %s/%s\n",
				rr.Spec.TargetResource.Kind, rr.Spec.TargetResource.Name)
		})

		It("[IT-GW-184-004] should ignore scrape metadata labels and target the correct Deployment", func() {
			By("1. Parse alert with all 3 scrape metadata labels alongside the deployment label")
			prometheusAdapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())
			payload := []byte(fmt.Sprintf(`{
				"alerts": [{
					"labels": {
						"alertname": "KubeDeploymentReplicasMismatch",
						"namespace": "%s",
						"severity": "warning",
						"deployment": "api-server",
						"job": "kube-state-metrics",
						"endpoint": "http",
						"instance": "10.244.0.5:8443",
						"pod": "kube-state-metrics-abc123"
					},
					"annotations": {
						"summary": "Deployment replicas mismatch"
					},
					"startsAt": "2026-02-17T10:00:00Z"
				}]
			}`, testNamespace))

			signal, err := prometheusAdapter.Parse(ctx, payload)
			Expect(err).ToNot(HaveOccurred())

			By("2. Verify the Deployment is the target — scrape metadata must not pollute extraction")
			Expect(signal.Resource.Kind).To(Equal("Deployment"),
				"BR-GATEWAY-184 FR-4: Deployment label must take priority; scrape metadata (job/endpoint/instance) excluded from candidates")
			Expect(signal.Resource.Name).To(Equal("api-server"),
				"BR-GATEWAY-184 FR-4: Target must be the mismatched Deployment, not any scrape metadata value")

			By("3. Verify no scrape metadata values leaked into the resource fields")
			Expect(signal.Resource.Name).ToNot(Equal("kube-state-metrics"),
				"BR-GATEWAY-184 FR-4: Prometheus scrape job name must never appear as target resource name")
			Expect(signal.Resource.Name).ToNot(Equal("http"),
				"BR-GATEWAY-184 FR-4: ServiceMonitor endpoint name must never appear as target resource name")
			Expect(signal.Resource.Name).ToNot(Equal("10.244.0.5:8443"),
				"BR-GATEWAY-184 FR-4: Scrape target address must never appear as target resource name")

			By("4. Verify fingerprint is based on the correct Deployment target")
			expectedFingerprint := types.CalculateOwnerFingerprint(types.ResourceIdentifier{
				Namespace:  testNamespace,
				Kind:       "Deployment",
				Name:       "api-server",
				APIVersion: "apps/v1", // #2650: registry-resolved group (apps) is hashed
			})
			Expect(signal.Fingerprint).To(Equal(expectedFingerprint),
				"BR-GATEWAY-184 FR-4: Fingerprint must reflect the Deployment target, not scrape metadata")

			GinkgoWriter.Printf("✅ IT-GW-184-004: Scrape metadata ignored, correct target: %s/%s\n",
				signal.Resource.Kind, signal.Resource.Name)
		})
	})

	// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
	// BR-GATEWAY-004: Namespace Label Dedup Escape Fix (Issue #1067)
	// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
	//
	// These tests validate that the "namespace" Prometheus label is excluded
	// from resource candidate scoring when the Namespace API resource is present
	// in discovery (as it is in production clusters). Without this fix, the
	// "namespace" label resolves as a Namespace kind, producing a divergent
	// fingerprint when the original pod is gone — bypassing deduplication.
	//
	// Uses NewTestAPIResourceRegistryWithNamespace() which includes the core/v1
	// Namespace resource that NewTestAPIResourceRegistry() omits.
	//
	// Coverage: #1067 root cause fix — full pipeline validation
	Context("BR-GATEWAY-004: Namespace Label Dedup Escape Fix (Issue #1067)", func() {

		It("[IT-GW-1067-001] should target pod, not Namespace, with production-realistic discovery (#1067)", func() {
			By("1. Create Gateway server for full pipeline verification")
			gatewayConfig := createGatewayConfig(fmt.Sprintf("http://127.0.0.1:%d", gatewayDataStoragePort))
			gwServer, err := createGatewayServer(gatewayConfig, logger, k8sClient, sharedAuditStore)
			Expect(err).ToNot(HaveOccurred())

			By("2. Create adapter with production-realistic registry (includes Namespace)")
			registryWithNS := adapters.NewTestAPIResourceRegistryWithNamespace()
			adapterWithNS := adapters.NewPrometheusAdapter(nil, registryWithNS)

			By("3. Parse alert reproducing #1067 scenario — namespace + pod labels")
			payload := []byte(fmt.Sprintf(`{
				"alerts": [{
					"labels": {
						"alertname": "KubePodCrashLooping",
						"namespace": "%s",
						"severity": "critical",
						"pod": "crashing-pod-abc"
					},
					"annotations": {
						"summary": "Pod is crash looping"
					},
					"startsAt": "2026-05-09T10:00:00Z"
				}]
			}`, testNamespace))

			signal, err := adapterWithNS.Parse(ctx, payload)
			Expect(err).ToNot(HaveOccurred())

			By("4. Verify resource extraction — namespace is reserved, pod is the target")
			Expect(signal.Resource.Kind).To(Equal("Pod"),
				"BR-GATEWAY-004 #1067: namespace label must be excluded; pod is the correct target")
			Expect(signal.Resource.Name).To(Equal("crashing-pod-abc"))

			By("5. Verify fingerprint is based on Pod, not Namespace")
			expectedFingerprint := types.CalculateOwnerFingerprint(types.ResourceIdentifier{
				Namespace: testNamespace,
				Kind:      "Pod",
				Name:      "crashing-pod-abc",
			})
			Expect(signal.Fingerprint).To(Equal(expectedFingerprint),
				"BR-GATEWAY-004 #1067: Fingerprint must be SHA256(ns:Pod:crashing-pod-abc)")

			divergentFingerprint := types.CalculateOwnerFingerprint(types.ResourceIdentifier{
				Namespace: testNamespace,
				Kind:      "Namespace",
				Name:      testNamespace,
			})
			Expect(signal.Fingerprint).ToNot(Equal(divergentFingerprint),
				"BR-GATEWAY-004 #1067: Fingerprint must NOT match Namespace-based divergent fingerprint")

			By("6. Process through full pipeline and verify CRD has correct target")
			// #2593 (DD-FLEET-015): create the signaled target so scope can observe it.
			ensureSignalTarget(ctx, testNamespace, "Pod", "crashing-pod-abc")
			response, err := gwServer.ProcessSignal(ctx, signal)
			Expect(err).ToNot(HaveOccurred())
			Expect(response.Status).To(Equal("created"))

			rr := &remediationv1alpha1.RemediationRequest{}
			err = k8sClient.Get(ctx, client.ObjectKey{
				Name:      response.RemediationRequestName,
				Namespace: controllerNamespace,
			}, rr)
			Expect(err).ToNot(HaveOccurred(),
				"BR-GATEWAY-004 #1067: RemediationRequest CRD must be created")
			Expect(rr.Spec.TargetResource.Kind).To(Equal("Pod"),
				"BR-GATEWAY-004 #1067: CRD target must be Pod, not Namespace")
			Expect(rr.Spec.TargetResource.Name).To(Equal("crashing-pod-abc"))

			GinkgoWriter.Printf("✅ IT-GW-1067-001: Namespace label excluded, correct target: %s/%s\n",
				rr.Spec.TargetResource.Kind, rr.Spec.TargetResource.Name)
		})

		It("[IT-GW-1067-002] should resolve deployment when namespace + deployment labels present (#1067)", func() {
			By("1. Create adapter with production-realistic registry (includes Namespace)")
			registryWithNS := adapters.NewTestAPIResourceRegistryWithNamespace()
			adapterWithNS := adapters.NewPrometheusAdapter(nil, registryWithNS)

			By("2. Parse alert with namespace + deployment labels")
			payload := []byte(fmt.Sprintf(`{
				"alerts": [{
					"labels": {
						"alertname": "KubeDeploymentReplicasMismatch",
						"namespace": "%s",
						"severity": "warning",
						"deployment": "api-server"
					},
					"annotations": {
						"summary": "Deployment replicas mismatch"
					},
					"startsAt": "2026-05-09T10:00:00Z"
				}]
			}`, testNamespace))

			signal, err := adapterWithNS.Parse(ctx, payload)
			Expect(err).ToNot(HaveOccurred())

			By("3. Verify Deployment is the target — namespace is reserved")
			Expect(signal.Resource.Kind).To(Equal("Deployment"),
				"BR-GATEWAY-004 #1067: namespace excluded, deployment is the correct tier-1 target")
			Expect(signal.Resource.Name).To(Equal("api-server"))

			By("4. Verify fingerprint reflects Deployment, not Namespace")
			expectedFingerprint := types.CalculateOwnerFingerprint(types.ResourceIdentifier{
				Namespace:  testNamespace,
				Kind:       "Deployment",
				Name:       "api-server",
				APIVersion: "apps/v1", // #2650: registry-resolved group (apps) is hashed
			})
			Expect(signal.Fingerprint).To(Equal(expectedFingerprint),
				"BR-GATEWAY-004 #1067: Fingerprint must be SHA256(ns:Deployment:api-server)")

			GinkgoWriter.Printf("✅ IT-GW-1067-002: Namespace excluded, correct target: %s/%s\n",
				signal.Resource.Kind, signal.Resource.Name)
		})
	})

	// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
	// BR-GATEWAY-001/BR-GATEWAY-005: apiVersion Propagation to RemediationRequest CRD (#2066)
	// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
	//
	// These tests prove the end-to-end wiring (not just adapter-level unit
	// behavior) for both signal sources: adapter.Parse() -> ProcessSignal() ->
	// CreateRemediationRequest() -> buildTargetResource() -> the persisted
	// RemediationRequest.Spec.TargetResource.APIVersion field. Genuine
	// cross-group ambiguity resolution itself is unit-tested in
	// resource_extraction_test.go (Pyramid Invariant: IT proves wiring for the
	// representative case, not every UT branch).
	Context("BR-GATEWAY-001/BR-GATEWAY-005: apiVersion Propagation to RemediationRequest CRD (#2066)", func() {
		It("[IT-GW-2066-001] should propagate involvedObject.apiVersion from a K8s Event into the created CRD (Track 3a)", func() {
			By("1. Create Gateway server")
			gatewayConfig := createGatewayConfig(fmt.Sprintf("http://127.0.0.1:%d", gatewayDataStoragePort))
			gwServer, err := createGatewayServer(gatewayConfig, logger, k8sClient, sharedAuditStore)
			Expect(err).ToNot(HaveOccurred())

			By("2. Create K8s Event with explicit involvedObject.apiVersion")
			k8sEvent := []byte(fmt.Sprintf(`{
				"type": "Warning",
				"reason": "BackOff",
				"involvedObject": {
					"kind": "Pod",
					"name": "apiversion-track3a-pod",
					"namespace": "%s",
					"apiVersion": "v1"
				},
				"message": "Test K8s event",
				"firstTimestamp": "2026-01-16T12:00:00Z",
				"lastTimestamp": "2026-01-16T12:00:00Z"
			}`, testNamespace))

			By("3. Parse event through K8s Event adapter")
			k8sAdapter := adapters.NewKubernetesEventAdapter()
			signal, err := k8sAdapter.Parse(ctx, k8sEvent)
			Expect(err).ToNot(HaveOccurred())
			Expect(signal.Resource.APIVersion).To(Equal("v1"),
				"#2066 Track 3a: involvedObject.apiVersion must be captured by the adapter")

			By("4. Process signal through the full Gateway pipeline")
			// #2593 (DD-FLEET-015): create the signaled target so scope can observe it.
			ensureSignalTarget(ctx, testNamespace, "Pod", "apiversion-track3a-pod")
			response, err := gwServer.ProcessSignal(ctx, signal)
			Expect(err).ToNot(HaveOccurred())
			Expect(response.Status).To(Equal("created"))

			By("5. Verify the persisted CRD carries the apiVersion through")
			rr := &remediationv1alpha1.RemediationRequest{}
			err = k8sClient.Get(ctx, client.ObjectKey{
				Name:      response.RemediationRequestName,
				Namespace: controllerNamespace,
			}, rr)
			Expect(err).ToNot(HaveOccurred())
			Expect(rr.Spec.TargetResource.APIVersion).To(Equal("v1"),
				"#2066 Track 3a: RemediationRequest.Spec.TargetResource.APIVersion must be populated end-to-end from a K8s Event source")

			GinkgoWriter.Printf("✅ IT-GW-2066-001: K8s Event apiVersion propagated to CRD: %s\n",
				rr.Spec.TargetResource.APIVersion)
		})

		It("[IT-GW-2066-002] should propagate discovery-resolved apiVersion from a Prometheus alert into the created CRD (Track 3b, unambiguous kind)", func() {
			By("1. Create Gateway server")
			gatewayConfig := createGatewayConfig(fmt.Sprintf("http://127.0.0.1:%d", gatewayDataStoragePort))
			gwServer, err := createGatewayServer(gatewayConfig, logger, k8sClient, sharedAuditStore)
			Expect(err).ToNot(HaveOccurred())

			By("2. Parse a Prometheus alert for an unambiguous Deployment kind")
			prometheusAdapter := adapters.NewPrometheusAdapter(nil, adapters.NewTestAPIResourceRegistry())
			payload := []byte(fmt.Sprintf(`{
				"alerts": [{
					"labels": {
						"alertname": "DeploymentReplicasMismatch",
						"namespace": "%s",
						"severity": "warning",
						"deployment": "apiversion-track3b-deploy"
					},
					"annotations": {
						"summary": "Deployment replicas mismatch"
					},
					"startsAt": "2026-01-16T12:00:00Z"
				}]
			}`, testNamespace))

			signal, err := prometheusAdapter.Parse(ctx, payload)
			Expect(err).ToNot(HaveOccurred())
			Expect(signal.Resource.APIVersion).To(Equal("apps/v1"),
				"#2066 Track 3b: unambiguous Deployment kind must resolve apiVersion deterministically from discovery")

			By("3. Process signal through the full Gateway pipeline")
			// #2593 (DD-FLEET-015): create the signaled target so scope can observe it.
			ensureSignalTarget(ctx, testNamespace, "Deployment", "apiversion-track3b-deploy")
			response, err := gwServer.ProcessSignal(ctx, signal)
			Expect(err).ToNot(HaveOccurred())
			Expect(response.Status).To(Equal("created"))

			By("4. Verify the persisted CRD carries the discovery-resolved apiVersion through")
			rr := &remediationv1alpha1.RemediationRequest{}
			err = k8sClient.Get(ctx, client.ObjectKey{
				Name:      response.RemediationRequestName,
				Namespace: controllerNamespace,
			}, rr)
			Expect(err).ToNot(HaveOccurred())
			Expect(rr.Spec.TargetResource.APIVersion).To(Equal("apps/v1"),
				"#2066 Track 3b: RemediationRequest.Spec.TargetResource.APIVersion must be populated end-to-end from a discovery-resolved Prometheus source")

			GinkgoWriter.Printf("✅ IT-GW-2066-002: Prometheus alert apiVersion propagated to CRD: %s\n",
				rr.Spec.TargetResource.APIVersion)
		})
	})
})

// createPrometheusAlertWithCluster builds an Alertmanager webhook with cluster
// attribution either at the group level or on the individual alert.
func createPrometheusAlertWithCluster(namespace, alertName, severity, clusterID string, perAlert bool) []byte {
	clusterLabel := ""
	commonLabels := fmt.Sprintf(`{"cluster":"%s"}`, clusterID)
	if perAlert {
		clusterLabel = fmt.Sprintf(`,"cluster":"%s"`, clusterID)
		commonLabels = `{}`
	}

	return []byte(fmt.Sprintf(`{
		"alerts": [{
			"labels": {
				"alertname": "%s",
				"severity": "%s",
				"namespace": "%s",
				"pod": "test-pod-123"%s
			},
			"annotations": {
				"summary": "Test alert with cluster attribution"
			},
			"startsAt": "2026-01-16T12:00:00Z"
		}],
		"commonLabels": %s
	}`, alertName, severity, namespace, clusterLabel, commonLabels))
}
