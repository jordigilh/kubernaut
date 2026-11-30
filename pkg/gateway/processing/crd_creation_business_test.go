/*
Copyright 2025 Jordi Gil.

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

package processing_test

import (
	"context"
	"encoding/json"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/gateway/config"
	"github.com/jordigilh/kubernaut/pkg/gateway/k8s"
	"github.com/jordigilh/kubernaut/pkg/gateway/metrics"
	"github.com/jordigilh/kubernaut/pkg/gateway/processing"
	"github.com/jordigilh/kubernaut/pkg/gateway/types"
	"github.com/jordigilh/kubernaut/pkg/shared/cancellation"
	"github.com/jordigilh/kubernaut/test/shared/mocks"
)

// goconst dedup: test-fixture literals deduplicated below.
const (
	testSignals = "test-signals"
)

// ============================================================================
// BUSINESS OUTCOME TESTS: CRD Creation with Correct Business Metadata
// ============================================================================
//
// PURPOSE: Validate BR-GATEWAY-004 - RemediationRequest CRD creation from signals
//
// BUSINESS VALUE:
// - Operations can identify WHAT failed (alertName in CRD metadata)
// - RO can prioritize remediation (severity classification)
// - RO can select correct workflow (resource kind, name, namespace)
// - Audit trail preserved (original payload, timestamps, fingerprint)
// - Resilience through retry logic (transient K8s API failures handled)
//
// NOT TESTING: Implementation details, internal data structures, K8s API internals
// ============================================================================

var _ = Describe("BR-GATEWAY-004: RemediationRequest CRD Creation Business Outcomes", func() {
	var (
		crdCreator      *processing.CRDCreator
		k8sClient       *k8s.Client
		ctx             context.Context
		testNamespace   string
		metricsInstance *metrics.Metrics
		retryConfig     *config.RetrySettings
	)

	BeforeEach(func() {
		ctx = context.Background()
		testNamespace = testSignals

		// Create test namespace and controller namespace (ADR-057)
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: testNamespace,
			},
		}
		controllerNS := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: "kubernaut-system",
			},
		}

		// Setup fake K8s client with RemediationRequest CRD
		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		_ = remediationv1alpha1.AddToScheme(scheme)

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(ns, controllerNS).
			Build()

		// Create real K8s client wrapper
		k8sClient = k8s.NewClient(fakeClient)

		// Create test-isolated metrics instance
		registry := prometheus.NewRegistry()
		metricsInstance = metrics.NewMetricsWithRegistry(registry)

		// Default retry configuration
		retryConfig = &config.RetrySettings{
			MaxAttempts:    3,
			InitialBackoff: 50 * time.Millisecond,
			MaxBackoff:     200 * time.Millisecond,
		}

		// Create CRD creator (ADR-057: CRDs created in controller namespace)
		crdCreator = processing.NewCRDCreator(
			k8sClient,
			logr.Discard(),
			metricsInstance,
			retryConfig,
			&mocks.NoopRetryObserver{},
			"kubernaut-system",
		)
	})

	Context("Business Metadata Population", func() {
		It("creates CRD with correct alertName for remediation identification", func() {
			// BUSINESS OUTCOME: Operations can identify WHAT failed
			// RO uses alertName to select appropriate workflow
			signal := &types.NormalizedSignal{
				SignalName:   "HighMemoryUsage",
				Fingerprint:  "test-fingerprint-abc123",
				Severity:     "critical",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind: "Pod",
					Name: "payment-api-789",
				},
			}

			rr, outcome, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).NotTo(HaveOccurred(),
				"CRD creation must succeed for valid signals")
			Expect(outcome).To(Equal(processing.CreateOutcomeCreated))
			Expect(rr.Spec.SignalName).To(Equal("HighMemoryUsage"),
				"AlertName must be correctly populated for remediation identification")
			Expect(rr.Name).To(ContainSubstring("rr-"),
				"CRD name must follow rr-{fingerprint-prefix}-{timestamp} pattern")
			Expect(rr.Finalizers).To(ContainElement(cancellation.RemediationRequestFinalizer),
				"the gateway must install the cancellation finalizer before RR creation")
		})

		It("creates CRD with correct severity for remediation prioritization", func() {
			// BUSINESS OUTCOME: RO prioritizes critical > warning > info
			// Severity determines urgency of remediation action
			signal := &types.NormalizedSignal{
				SignalName:   "PodCrashLooping",
				Fingerprint:  "crash-fingerprint-xyz789",
				Severity:     "critical", // CRITICAL = immediate remediation
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind: "Pod",
					Name: "payment-api-789",
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).NotTo(HaveOccurred())
			Expect(rr.Spec.Severity).To(Equal("critical"),
				"Severity must be preserved for RO prioritization")
			Expect(rr.Labels).NotTo(HaveKey("kubernaut.ai/severity"),
				"Issue #91: severity is in immutable spec field, not a mutable label")
		})

		It("creates CRD with correct resource identification for workflow selection", func() {
			// BUSINESS OUTCOME: RO selects workflow based on resource Kind
			// WorkflowExecution targets specific resource Name/Namespace
			signal := &types.NormalizedSignal{
				SignalName:   "DeploymentUnhealthy",
				Fingerprint:  "deploy-fingerprint-def456",
				Severity:     "warning",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind:      "Deployment",
					Name:      "payment-service",
					Namespace: testNamespace,
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).NotTo(HaveOccurred())
			Expect(rr.Spec.TargetResource.Kind).To(Equal("Deployment"),
				"Resource Kind required for workflow selection (Pod vs Deployment vs Node)")
			Expect(rr.Spec.TargetResource.Name).To(Equal("payment-service"),
				"Resource Name required for targeting specific instance")
			Expect(rr.Spec.TargetResource.Namespace).To(Equal(testNamespace),
				"Resource Namespace required for multi-tenant remediation")
		})

		It("creates CRD with fingerprint for deduplication tracking", func() {
			// BUSINESS OUTCOME: Gateway can track duplicate occurrences
			// DD-GATEWAY-011: Status.Deduplication uses fingerprint as key
			signal := &types.NormalizedSignal{
				SignalName:   "HighMemoryUsage",
				Fingerprint:  "dedup-test-fingerprint-unique",
				Severity:     "warning",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind: "Pod",
					Name: "test-pod",
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).NotTo(HaveOccurred())
			Expect(rr.Spec.SignalFingerprint).To(Equal("dedup-test-fingerprint-unique"),
				"Fingerprint enables deduplication tracking (BR-GATEWAY-185)")
			// Note: signal-fingerprint label removed — lookups use spec.signalFingerprint
			// field selector (BR-GATEWAY-185 v1.1). SHA256 fingerprints exceed 63-char label limit.
		})

		It("creates CRD with timestamp-based naming for unique occurrences", func() {
			// BUSINESS OUTCOME: Same problem can be remediated multiple times
			// DD-015: Timestamp ensures each occurrence creates unique CRD

			// Use MockClock for fast, deterministic testing (no time.Sleep needed)
			mockClock := processing.NewMockClock(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
			crdCreatorWithClock := processing.NewCRDCreatorWithClock(
				k8sClient,
				logr.Discard(),
				metricsInstance,
				retryConfig,
				&mocks.NoopRetryObserver{},
				"kubernaut-system",
				mockClock,
			)

			signal := &types.NormalizedSignal{
				SignalName:   "SameIssue",
				Fingerprint:  "same-fingerprint",
				Severity:     "critical",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind: "Pod",
					Name: "test-pod",
				},
			}

			// Create first occurrence
			rr1, _, err1 := crdCreatorWithClock.CreateRemediationRequest(ctx, signal)
			Expect(err1).NotTo(HaveOccurred())

			// Advance clock by 1 second (instant, no actual wait)
			mockClock.Advance(1 * time.Second)

			// Create second occurrence (same problem recurring)
			rr2, _, err2 := crdCreatorWithClock.CreateRemediationRequest(ctx, signal)
			Expect(err2).NotTo(HaveOccurred())

			// BUSINESS OUTCOME: Different CRD names enable tracking each remediation attempt
			Expect(rr1.Name).NotTo(Equal(rr2.Name),
				"UUID-based naming allows same problem to be remediated multiple times")
			// DD-AUDIT-CORRELATION-002: random 48-bit UUID suffix (#2718)
			Expect(rr1.Name).To(MatchRegexp(`^rr-same-fingerp-[0-9a-f]{12}$`),
				"CRD name follows rr-{fingerprint-prefix}-{uuid-suffix} pattern (12 hex chars)")
			Expect(rr2.Name).To(MatchRegexp(`^rr-same-fingerp-[0-9a-f]{12}$`),
				"Each occurrence gets unique UUID suffix in CRD name")
		})
	})

	Context("Business Correctness - Resource Validation", func() {
		It("rejects signals missing resource Kind (workflow selection requirement)", func() {
			// BUSINESS OUTCOME: V1.0 is Kubernetes-only
			// Missing Kind means RO cannot select appropriate workflow
			invalidSignal := &types.NormalizedSignal{
				SignalName:   "TestAlert",
				Fingerprint:  "test-fingerprint",
				Severity:     "critical",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind: "", // MISSING - cannot select workflow
					Name: "test-resource",
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, invalidSignal)

			Expect(err).To(HaveOccurred(),
				"Must reject signals without resource Kind - RO cannot select workflow")
			Expect(rr).To(BeNil(),
				"No CRD created for invalid signals")
			Expect(err.Error()).To(ContainSubstring("Kind"),
				"Error message must indicate which field is missing")
			Expect(err.Error()).To(ContainSubstring("V1.0 requires valid Kubernetes resource info"),
				"Error provides context: V1.0 is Kubernetes-only")
		})

		It("rejects signals missing resource Name (remediation target requirement)", func() {
			// BUSINESS OUTCOME: Cannot remediate without knowing WHICH instance
			// WorkflowExecution needs specific resource name for kubectl commands
			invalidSignal := &types.NormalizedSignal{
				SignalName:   "TestAlert",
				Fingerprint:  "test-fingerprint",
				Severity:     "critical",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind: "Pod",
					Name: "", // MISSING - cannot target specific resource
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, invalidSignal)

			Expect(err).To(HaveOccurred(),
				"Must reject signals without resource Name - cannot target remediation")
			Expect(rr).To(BeNil())
			Expect(err.Error()).To(ContainSubstring("Name"),
				"Error message must indicate resource Name is required")
		})

		It("accepts cluster-scoped resources without namespace (Node, ClusterRole)", func() {
			// BUSINESS OUTCOME: Cluster-scoped resources don't have namespaces
			// Node alerts must still be processed for remediation
			clusterScopedSignal := &types.NormalizedSignal{
				SignalName:   "NodeNotReady",
				Fingerprint:  "node-fingerprint-abc",
				Severity:     "critical",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind:      "Node",
					Name:      "worker-node-1",
					Namespace: "", // Cluster-scoped - no namespace
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, clusterScopedSignal)

			Expect(err).NotTo(HaveOccurred(),
				"Cluster-scoped resources without namespace must be accepted")
			Expect(rr.Spec.TargetResource.Kind).To(Equal("Node"))
			Expect(rr.Spec.TargetResource.Name).To(Equal("worker-node-1"))
			Expect(rr.Spec.TargetResource.Namespace).To(BeEmpty(),
				"Cluster-scoped resources correctly have empty namespace")
		})
	})

	Context("Business Auditing - Metadata Preservation", func() {
		It("preserves signal source type for audit trail", func() {
			// BUSINESS OUTCOME: Audit trail shows WHERE signal originated
			// Operations can filter by source: Prometheus vs K8s Events
			signal := &types.NormalizedSignal{
				SignalName:   "TestAlert",
				Fingerprint:  "audit-test",
				Severity:     "info",
				SourceType:   "alert", // Prometheus AlertManager source
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind: "Pod",
					Name: "test-pod",
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).NotTo(HaveOccurred())
			Expect(rr.Spec.SignalType).To(Equal("alert"),
				"Signal type preserved for audit trail and filtering")
			Expect(rr.Spec.SignalSource).To(Equal("alertmanager"),
				"Signal source preserved for troubleshooting")
			Expect(rr.Labels).NotTo(HaveKey("kubernaut.ai/signal-type"),
				"Issue #91: signal type is in immutable spec field, not a mutable label")
		})

		It("preserves temporal data for audit trail (firing and received times)", func() {
			// BUSINESS OUTCOME: Audit trail shows WHEN issue occurred
			// Time difference shows alert propagation latency
			firingTime := time.Now().Add(-5 * time.Minute) // Alert fired 5 minutes ago
			receivedTime := time.Now()                     // Received just now

			signal := &types.NormalizedSignal{
				SignalName:   "DelayedAlert",
				Fingerprint:  "time-test",
				Severity:     "warning",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				FiringTime:   firingTime,
				ReceivedTime: receivedTime,
				Resource: types.ResourceIdentifier{
					Kind: "Pod",
					Name: "test-pod",
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).NotTo(HaveOccurred())
			Expect(rr.Spec.FiringTime.Time).To(BeTemporally("~", firingTime, time.Second),
				"Firing time preserved - shows WHEN problem occurred")
			Expect(rr.Spec.ReceivedTime.Time).To(BeTemporally("~", receivedTime, time.Second),
				"Received time preserved - shows WHEN Gateway received signal")
			Expect(rr.Annotations["kubernaut.ai/created-at"]).NotTo(BeEmpty(),
				"Creation timestamp in annotation for audit trail")
		})
	})

	Context("Issue #96: ProviderData and OriginalPayload are plain JSON strings (no base64)", func() {
		It("stores ProviderData as parseable JSON, not base64-encoded bytes", func() {
			rawPayload := json.RawMessage(`{"alerts":[{"status":"firing","labels":{"alertname":"HighMemory"}}]}`)
			signal := &types.NormalizedSignal{
				SignalName:   "HighMemory",
				Fingerprint:  "issue96-fingerprint-001",
				Severity:     "warning",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    testNamespace,
				ReceivedTime: time.Now(),
				RawPayload:   rawPayload,
				Labels: map[string]string{
					"alertname": "HighMemory",
					"namespace": testNamespace,
				},
				Resource: types.ResourceIdentifier{
					Kind:      "Pod",
					Name:      "app-pod-1",
					Namespace: testNamespace,
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).NotTo(HaveOccurred())

			Expect(rr.Spec.ProviderData).NotTo(BeEmpty())
			var providerMap map[string]interface{}
			Expect(json.Unmarshal([]byte(rr.Spec.ProviderData), &providerMap)).To(Succeed(),
				"ProviderData must be parseable JSON, not base64-encoded bytes")

			Expect(rr.Spec.OriginalPayload).NotTo(BeEmpty())
			var payloadMap map[string]interface{}
			Expect(json.Unmarshal([]byte(rr.Spec.OriginalPayload), &payloadMap)).To(Succeed(),
				"OriginalPayload must be parseable JSON, not base64-encoded bytes")
			Expect(payloadMap).To(HaveKey("alerts"),
				"OriginalPayload must preserve the original alert structure")
		})
	})

	// ============================================================================
	// ADR-057: CRD Namespace Consolidation
	// Tests validate that CRDs are created in the controller namespace (security
	// boundary) while preserving the target resource namespace for downstream
	// controllers (enrichment, health checks, scope validation).
	// ============================================================================
	Context("ADR-057: CRD Namespace Consolidation", func() {
		It("UT-GW-057-001: signal from workload NS produces CRD in controller NS", func() {
			// BUSINESS OUTCOME: Security boundary enforced — CRDs land in controller
			// namespace, not in workload namespaces where untrusted users could create them
			signal := &types.NormalizedSignal{
				SignalName:   "HighMemoryUsage",
				Fingerprint:  "adr057-ns-test-fingerprint",
				Severity:     "critical",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    "production",
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind:      "Pod",
					Name:      "payment-api-789",
					Namespace: "production",
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).NotTo(HaveOccurred())
			Expect(rr.Namespace).To(Equal("kubernaut-system"),
				"CRD must be created in controller namespace per ADR-057, not signal namespace")
			Expect(rr.Namespace).NotTo(Equal("production"),
				"CRD must NOT be in the workload namespace")
		})

		It("UT-GW-057-002: target resource namespace preserved for downstream controllers", func() {
			// BUSINESS OUTCOME: Accuracy — downstream controllers (SP enricher, EM health
			// checker) need the original workload namespace to read the target resource
			signal := &types.NormalizedSignal{
				SignalName:   "HighCPU",
				Fingerprint:  "adr057-target-ns-test",
				Severity:     "warning",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    "staging",
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind:      "Deployment",
					Name:      "checkout-service",
					Namespace: "staging",
				},
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).NotTo(HaveOccurred())
			Expect(rr.Spec.TargetResource.Namespace).To(Equal("staging"),
				"Target resource namespace must be preserved from signal for downstream enrichment/health checks")
		})

		It("UT-GW-057-003: duplicate signal returns existing CRD from controller namespace", func() {
			// BUSINESS OUTCOME: Dedup correctness — a second signal with the same
			// fingerprint retrieves the existing CRD from the controller namespace,
			// not from the signal namespace
			signal := &types.NormalizedSignal{
				SignalName:   "HighMemoryUsage",
				Fingerprint:  "adr057-dedup-test",
				Severity:     "critical",
				SourceType:   "alert",
				Source:       "alertmanager",
				Namespace:    "production",
				ReceivedTime: time.Now(),
				Resource: types.ResourceIdentifier{
					Kind:      "Pod",
					Name:      "payment-api-789",
					Namespace: "production",
				},
			}

			rr1, _, err := crdCreator.CreateRemediationRequest(ctx, signal)
			Expect(err).NotTo(HaveOccurred())

			rr2, _, err := crdCreator.CreateRemediationRequest(ctx, signal)
			Expect(err).NotTo(HaveOccurred())
			Expect(rr2.Namespace).To(Equal("kubernaut-system"),
				"Existing CRD returned by dedup must be in controller namespace")
			Expect(rr2.Spec.SignalFingerprint).To(Equal(rr1.Spec.SignalFingerprint),
				"Dedup must return CRD with matching fingerprint")
		})
	})

})

// ============================================================================
// BUSINESS OUTCOME TESTS: Annotation Truncation for K8s Compliance
// ============================================================================
//
// BR-GATEWAY-009: Oversized annotations are truncated to fit K8s limits
//
// BUSINESS VALUE:
// - Prevents CRD creation failures from K8s size limits
// - Preserves as much data as possible within limits
// - Ensures signal metadata is always persisted
// ============================================================================

var _ = Describe("BR-GATEWAY-009: Oversized Annotations Truncation", func() {
	var (
		crdCreator      *processing.CRDCreator
		k8sClient       *k8s.Client
		ctx             context.Context
		testNamespace   string
		metricsInstance *metrics.Metrics
		retryConfig     *config.RetrySettings
	)

	BeforeEach(func() {
		ctx = context.Background()
		testNamespace = testSignals

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: testNamespace,
			},
		}

		scheme := runtime.NewScheme()
		_ = corev1.AddToScheme(scheme)
		_ = remediationv1alpha1.AddToScheme(scheme)

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(ns).
			Build()

		k8sClient = k8s.NewClient(fakeClient)

		registry := prometheus.NewRegistry()
		metricsInstance = metrics.NewMetricsWithRegistry(registry)

		retryConfig = &config.RetrySettings{
			MaxAttempts:    3,
			InitialBackoff: 50 * time.Millisecond,
			MaxBackoff:     200 * time.Millisecond,
		}

		crdCreator = processing.NewCRDCreator(
			k8sClient,
			logr.Discard(),
			metricsInstance,
			retryConfig,
			&mocks.NoopRetryObserver{},
			"kubernaut-system",
		)
	})

	Context("when signal contains oversized annotations", func() {
		It("successfully creates CRD without exceeding K8s limits", func() {
			// BUSINESS OUTCOME: CRD creation succeeds even with large payloads
			largePayload := make([]byte, 300000) // 300KB, exceeds 256KB limit
			for i := range largePayload {
				largePayload[i] = 'X'
			}

			signal := &types.NormalizedSignal{
				Fingerprint: "oversized-test-fingerprint",
				SignalName:  "LargePayloadAlert",
				Severity:    "critical",
				Namespace:   testNamespace,
				Resource: types.ResourceIdentifier{
					Kind:      "Pod",
					Name:      "large-payload-pod",
					Namespace: testNamespace,
				},
				Annotations: map[string]string{
					"large_annotation": string(largePayload),
				},
				FiringTime:   time.Now(),
				ReceivedTime: time.Now(),
				SourceType:   "alert",
				RawPayload:   largePayload,
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			// BUSINESS EXPECTATION: CRD created (no K8s size limit error)
			Expect(err).ToNot(HaveOccurred(),
				"CRD creation should succeed - annotations were truncated")
			Expect(rr).ToNot(BeNil(),
				"RemediationRequest must be returned")
			Expect(rr.Name).To(HavePrefix("rr-oversized-te"),
				"CRD preserves fingerprint for correlation")
		})
	})

	Context("when signal has nil annotations", func() {
		It("successfully creates CRD without annotations", func() {
			// BUSINESS OUTCOME: Signals without annotations are valid
			signal := &types.NormalizedSignal{
				Fingerprint: "no-annotations-fingerprint",
				SignalName:  "SimpleAlert",
				Severity:    "warning",
				Namespace:   testNamespace,
				Resource: types.ResourceIdentifier{
					Kind:      "Deployment",
					Name:      "simple-deploy",
					Namespace: testNamespace,
				},
				Annotations:  nil, // No annotations
				FiringTime:   time.Now(),
				ReceivedTime: time.Now(),
				SourceType:   "alert",
			}

			rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

			Expect(err).ToNot(HaveOccurred(),
				"CRD creation succeeds without annotations")
			Expect(rr.Name).ToNot(BeEmpty(), "CRD must have a generated name")
		})
	})
})

// ============================================================================
// BUSINESS OUTCOME TESTS: CRDCreator Initialization with Defaults
// ============================================================================
//
// BR-GATEWAY-019: CRD Name Generation - Safe Defaults
// Sub-requirement: CRDCreator must work with minimal configuration
//
// BUSINESS VALUE:
// - CRDCreator works even without all configuration
// - Safe defaults prevent nil pointer panics
// - Operator doesn't need to specify every config option
// ============================================================================

var _ = Describe("BR-GATEWAY-019: CRDCreator Safe Defaults", func() {
	Context("when initialized with nil retry config", func() {
		It("uses safe default retry settings", func() {
			// BUSINESS OUTCOME: Missing retry config doesn't cause failures
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: "test-defaults"},
			}

			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = remediationv1alpha1.AddToScheme(scheme)

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(ns).
				Build()

			k8sClient := k8s.NewClient(fakeClient)
			registry := prometheus.NewRegistry()
			metricsInstance := metrics.NewMetricsWithRegistry(registry)

			// Initialize with nil retry config - should use defaults
			crdCreator := processing.NewCRDCreator(
				k8sClient,
				logr.Discard(),
				metricsInstance,
				nil, // nil retry config
				&mocks.NoopRetryObserver{},
				"kubernaut-system",
			)

			Expect(crdCreator).NotTo(BeNil(),
				"CRDCreator uses default retry settings when nil is provided")
		})
	})

	// ============================================================================
	// EDGE CASE TESTS: CreateRemediationRequest Error Handling
	// ============================================================================
	//
	// PURPOSE: Validate CreateRemediationRequest handles edge cases correctly
	//
	// BUSINESS VALUE:
	// - Different source types → correct signalType field
	// - Empty labels/namespace → safe handling
	// ============================================================================

	var _ = Describe("CreateRemediationRequest Edge Cases", func() {
		var (
			crdCreator      *processing.CRDCreator
			k8sClient       *k8s.Client
			ctx             context.Context
			testNamespace   string
			metricsInstance *metrics.Metrics
			retryConfig     *config.RetrySettings
		)

		BeforeEach(func() {
			ctx = context.Background()
			testNamespace = testSignals

			// Create test namespace
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: testNamespace},
			}

			// Setup fake K8s client
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = remediationv1alpha1.AddToScheme(scheme)

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(ns).
				Build()

			k8sClient = k8s.NewClient(fakeClient)

			registry := prometheus.NewRegistry()
			metricsInstance = metrics.NewMetricsWithRegistry(registry)

			retryConfig = &config.RetrySettings{
				MaxAttempts:    3,
				InitialBackoff: 50 * time.Millisecond,
				MaxBackoff:     200 * time.Millisecond,
			}

			crdCreator = processing.NewCRDCreator(
				k8sClient,
				logr.Discard(),
				metricsInstance,
				retryConfig,
				&mocks.NoopRetryObserver{},
				"kubernaut-system",
			)
		})

		Context("when signal source type is alert (normalized from any adapter)", func() {
			It("correctly sets signalType for event-based signals", func() {
				// BUSINESS OUTCOME: Different source types tracked for observability
				signal := &types.NormalizedSignal{
					SignalName:   "PodEvicted",
					Fingerprint:  "k8s-event-fingerprint",
					Severity:     "warning",
					SourceType:   "alert", // Different source type
					Source:       "kube-apiserver",
					Namespace:    testNamespace,
					ReceivedTime: time.Now(),
					Resource: types.ResourceIdentifier{
						Kind: "Pod",
						Name: "evicted-pod",
					},
				}

				rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

				Expect(err).ToNot(HaveOccurred())
				Expect(rr.Spec.SignalType).To(Equal("alert"),
					"SignalType distinguishes alert sources (prometheus vs kubernetes-events)")
				Expect(rr.Labels).NotTo(HaveKey("kubernaut.ai/signal-type"),
					"Issue #91: signal type is in immutable spec field, not a mutable label")
			})
		})

		Context("when signal has empty labels", func() {
			It("creates CRD without signal labels", func() {
				// BUSINESS OUTCOME: Minimal signals without labels are valid
				signal := &types.NormalizedSignal{
					SignalName:   "MinimalAlert",
					Fingerprint:  "minimal-fingerprint",
					Severity:     "info",
					SourceType:   "alert",
					Source:       "alertmanager",
					Namespace:    testNamespace,
					ReceivedTime: time.Now(),
					Labels:       nil, // No labels
					Resource: types.ResourceIdentifier{
						Kind: "Pod",
						Name: "minimal-pod",
					},
				}

				rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

				Expect(err).ToNot(HaveOccurred())
				Expect(rr.Spec.SignalLabels).To(BeNil(),
					"Empty labels handled gracefully")
			})
		})

		Context("when signal has custom source type", func() {
			It("creates CRD with custom source type preserved", func() {
				// BUSINESS OUTCOME: Future extensibility for non-prometheus/k8s sources
				signal := &types.NormalizedSignal{
					SignalName:   "CustomSourceAlert",
					Fingerprint:  "custom-source-fingerprint",
					Severity:     "warning",
					SourceType:   "custom-monitoring-tool", // Custom source
					Source:       "my-custom-tool",
					Namespace:    testNamespace,
					ReceivedTime: time.Now(),
					Resource: types.ResourceIdentifier{
						Kind: "Deployment",
						Name: "custom-deploy",
					},
				}

				rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

				Expect(err).ToNot(HaveOccurred())
				Expect(rr.Spec.SignalType).To(Equal("custom-monitoring-tool"),
					"Custom source types preserved for extensibility")
				Expect(rr.Spec.SignalSource).To(Equal("my-custom-tool"),
					"Source identifier preserved")
			})

			Context("when signal has nil namespace (buildProviderData coverage)", func() {
				It("creates CRD with empty namespace in ProviderData", func() {
					// BUSINESS OUTCOME: Cluster-scoped resources without namespace handled
					signal := &types.NormalizedSignal{
						SignalName:   "ClusterScopedAlert",
						Fingerprint:  "cluster-scoped-fingerprint",
						Severity:     "warning",
						SourceType:   "alert",
						Source:       "alertmanager",
						Namespace:    "", // Empty namespace (cluster-scoped)
						ReceivedTime: time.Now(),
						Labels:       map[string]string{"cluster": "production"},
						Resource: types.ResourceIdentifier{
							Kind: "Node",
							Name: "worker-node-1",
						},
					}

					// Empty namespace means CRD creation happens in "" namespace; we're testing ProviderData
					rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

					Expect(err).ToNot(HaveOccurred())
					Expect(rr.Spec.ProviderData).ToNot(BeNil(),
						"ProviderData should be populated even with empty namespace")
					// ProviderData is JSON string - should contain empty namespace value
					var providerDataMap map[string]interface{}
					jsonErr := json.Unmarshal([]byte(rr.Spec.ProviderData), &providerDataMap)
					Expect(jsonErr).ToNot(HaveOccurred())
					Expect(providerDataMap).To(HaveKey("namespace"))
					Expect(providerDataMap).To(HaveKey("labels"))
				})
			})

			Context("when signal has nil labels (buildProviderData coverage)", func() {
				It("creates CRD with null labels in ProviderData", func() {
					// BUSINESS OUTCOME: Signals without labels are valid
					signal := &types.NormalizedSignal{
						SignalName:   "NoLabelsAlert",
						Fingerprint:  "no-labels-fingerprint",
						Severity:     "info",
						SourceType:   "alert",
						Source:       "kubelet",
						Namespace:    testNamespace,
						ReceivedTime: time.Now(),
						Labels:       nil, // Nil labels
						Resource: types.ResourceIdentifier{
							Kind: "Pod",
							Name: "no-labels-pod",
						},
					}

					rr, _, err := crdCreator.CreateRemediationRequest(ctx, signal)

					Expect(err).ToNot(HaveOccurred())
					Expect(rr.Spec.ProviderData).ToNot(BeNil(),
						"ProviderData should be populated even with nil labels")
					// ProviderData JSON string should handle nil labels gracefully
					var providerDataMap map[string]interface{}
					jsonErr := json.Unmarshal([]byte(rr.Spec.ProviderData), &providerDataMap)
					Expect(jsonErr).ToNot(HaveOccurred(),
						"ProviderData JSON should be valid even with nil labels")
				})
			})
		})
	})

})
