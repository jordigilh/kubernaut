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

// DELETED-WFE RECONSTRUCTION JOURNEY (Issue #2833 Milestone D, AC 1 — the
// #194 HANDLER-01 WFE analog of the RR reconstruction family).
//
// Proves that EVERY field of the console projection is reconstructable from
// audit_events ALONE for a WorkflowExecution whose CR is gone. The journey
// is built WITH EVENTS, NOT WITH CRs: no Kubernetes controller runs in this
// suite, and the events are produced by the REAL producers —
//
//   - pkg/workflowexecution/audit/manager.go Record* methods (called with
//     real WorkflowExecution CR structs),
//   - pkg/effectivenessmonitor/audit/manager.go Record* methods (real
//     EffectivenessAssessment CR structs),
//   - pkg/remediationorchestrator/audit/manager.go Build*Event builders
//     (PhaseTransitionEventParams / BuildCompletionEvent, exactly what the
//     RO controller stores),
//
// which write through the production data path: pkg/audit.BufferedAuditStore
// -> OpenAPIClientAdapter -> POST /api/v1/audit/events/batch -> DS ingest ->
// real PostgreSQL. Fixture fidelity therefore holds by construction: no
// hand-written event_data payload appears anywhere. The only harness
// adjustment is transport metadata: event_timestamp values are rewritten to
// a deterministic in-window sequence so trajectory ordering and windowing
// are stable across runs (payloads are untouched).
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0: complete lifecycle reconstruction from audit traces
//
// Controls:
//   - SOC2 CC7.2: full reconstruction of a deleted WorkflowExecution from
//     audit_events alone
//   - FedRAMP AU-2: the journey's audit event population is the #2833 set
//     (phase transitions, terminal events, verification dimensions)
//   - FedRAMP AU-3: reconstructed record content — failure classification
//     (was_execution_failure false-is-recorded), timestamps
//     recorded-not-emitted, all verification dimensions, every
//     always-missing marker with its exact dimension:reason
//
// Test Plan scenario matrix (IT-RECON-2833-0xx):
//
//	IT-RECON-2833-010 full success journey of a deleted WFE reconstructs
//	                  every projection field from audit events alone (CC7.2)
//	IT-RECON-2833-011 the AF production chain (executionread.Service +
//	                  ConsoleExecutionHistoryHandler + ds.OgenClient) serves
//	                  the same reconstructed row with the history source
//	                  const (AC 1, BR-API-021)
//	IT-RECON-2833-020 cancelled journey reconstructs the exact phase
//	                  trajectory including the Cancelling/Cancelled pair
//	IT-RECON-2833-022 the REAL start-then-cancel shape (started recorded
//	                  at Pending; cancel claims previous=Running — no
//	                  bridging audit) reconstructs partial with the
//	                  phase_gap marker, never contradictory (H1,
//	                  #4906316305)
//	IT-RECON-2833-024 a same-second Cancelling/Cancelled commit burst
//	                  reconstructs in committed order despite the
//	                  event_id tie inversion (K2, #4906841708)
//	IT-RECON-2833-030 failed journey reconstructs the failure classification
//	                  verbatim; was_execution_failure=false is a recorded
//	                  classification, never an unknown (AU-3)
//
// Infrastructure: real PostgreSQL from suite_test.go (db, logger) plus an
// in-process DataStorage server over httptest (production chi dispatch).
package datastorage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	rrv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	wfev1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	afauth "github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	afds "github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	execread "github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	pkgaudit "github.com/jordigilh/kubernaut/pkg/audit"
	dsconfig "github.com/jordigilh/kubernaut/pkg/datastorage/config"
	emaudit "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/audit"
	emtypes "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/types"
	roaudit "github.com/jordigilh/kubernaut/pkg/remediationorchestrator/audit"
	"github.com/jordigilh/kubernaut/pkg/shared/auth"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	wfeaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"

	afhandler "github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server"
)

// recon2833SeededWindow is how far in the past the journey's deterministic
// event-timestamp sequence starts (in-window for every DS default tier).
const recon2833SeededWindow = 30 * time.Minute

// recon2833EventSpacing spaces consecutive seeded events 1 second apart:
// the JSON wire format encodes event_timestamp as RFC3339 second-precision
// date-time (ogen json/time.go EncodeDateTime, invoked from
// oas_json_gen.go's EventTimestamp.Encode — the PostgreSQL timestamptz
// column itself keeps microsecond precision), so sub-second spacing collapses
// into timestamp ties whose event_id tie-break reorders the chain and the
// mapper correctly fails the row closed as contradictory. One-second spacing
// keeps the chain order stable end-to-end.
const recon2833EventSpacing = time.Second

// targetResource2833 is the shared journey target resource (a scoped
// constant per the goconst policy).
const targetResource2833 = "prod/apps/v1/Deployment/payment-api"

// recon2833Harness is the real-producer journey harness: one DataStorage
// server (production chi dispatch over real PostgreSQL) plus the three
// production audit producers writing through the production store chain.
type recon2833Harness struct {
	ts      *httptest.Server
	srv     *server.Server
	client  *http.Client
	store   pkgaudit.AuditStore
	ordered *recon2833OrderedClient
	wfe     *wfeaudit.Manager
	em      *emaudit.Manager
	ro      *roaudit.Manager
}

// orderedBase returns the deterministic sequence base the harness's audit
// event timestamps are placed against (inside every DS default window).
func (h *recon2833Harness) orderedBase() time.Time {
	return h.ordered.base
}

// recon2833BearerTransport injects the suite's test bearer token on every request
// (the ServiceAccountTransport stand-in for the in-process harness).
type recon2833BearerTransport struct{ token string }

func (t recon2833BearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return http.DefaultTransport.RoundTrip(clone)
}

// recon2833OrderedClient rewrites event_timestamp to a deterministic
// in-window sequence before the production batch write, so ordering and
// windowing of the journey never depend on wall-clock jitter. Payload
// event_data is passed through untouched (fixture fidelity: payloads come
// from the real producers).
//
// Two knobs exist for the K2 tie spec (IT-RECON-2833-024, CR-4906841708):
//
//   - hold: when set, the next StoreBatch event reuses the current
//     sequence offset instead of advancing — a genuine same-second tie.
//     Consumed per event (the journey producers store one event per
//     batch, so batch and event granularity coincide today).
//   - overrideIDs: caller-supplied event IDs (DD-AUDIT-010's production
//     idempotency seam, helpers.SetEventID) consumed FIFO, letting the
//     spec arrange the (event_timestamp, event_id) retrieval tie-break to
//     invert the committed order. The IDs are drawn from the producer's
//     own formula (uuid.New); only their assignment is arranged.
type recon2833OrderedClient struct {
	inner       pkgaudit.DataStorageClient
	base        time.Time
	seq         int
	hold        bool
	overrideIDs []uuid.UUID
}

func (c *recon2833OrderedClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	for _, event := range events {
		if c.hold {
			c.hold = false
		} else {
			c.seq++
		}
		event.EventTimestamp = c.base.Add(time.Duration(c.seq) * recon2833EventSpacing)
		if len(c.overrideIDs) > 0 {
			pkgaudit.SetEventID(event, c.overrideIDs[0])
			c.overrideIDs = c.overrideIDs[1:]
		}
	}
	return c.inner.StoreBatch(ctx, events)
}

// recon2833SyncStore is the harness's synchronous AuditStore: every
// StoreAudit writes its event through the production OpenAPI batch endpoint
// immediately (a one-event batch — the identical wire format
// storeMandatoryAudit's StoreAudit+Flush intent produces), and Flush/Close
// are durable by construction.
//
// Why not the production BufferedAuditStore: its background writer selects
// randomly among the ready buffer and flushChan cases, so an explicit
// Flush() immediately after StoreAudit() can return BEFORE the writer has
// dequeued the just-enqueued event — the event then lands up to
// FlushInterval (1s) later via the ticker. Production tolerates that
// visibility window, but these specs query the reconstruction route within
// milliseconds of the last write. A synchronous store makes the harness
// deterministic without touching pkg/audit (the flush race itself is a
// production finding for the audit lane, reported in the milestone summary:
// ADR-032's storeMandatoryAudit write-verification contract has a
// ~FlushInterval hole).
type recon2833SyncStore struct {
	ordered *recon2833OrderedClient
}

func (s *recon2833SyncStore) StoreAudit(ctx context.Context, event *ogenclient.AuditEventRequest) error {
	return s.ordered.StoreBatch(ctx, []*ogenclient.AuditEventRequest{event})
}

func (s *recon2833SyncStore) Flush(context.Context) error { return nil }

func (s *recon2833SyncStore) Close() error { return nil }

// allowAllAuthorizer is the twin harness's SAR stand-in: authorization of
// the named history capabilities is proven against the real SAR middleware
// by the Milestone C ITs (IT-AF-2833-101..108 and the cmd/apifrontend wiring
// ITs); this harness exercises the read chain above that seam.
type allowAllAuthorizer struct{}

func (allowAllAuthorizer) Check(_ context.Context, _ string, _ []string, _ string) (bool, error) {
	return true, nil
}

func newRecon2833Harness() *recon2833Harness {
	GinkgoHelper()

	pgHost := os.Getenv("POSTGRES_HOST")
	if pgHost == "" {
		pgHost = localhost
	}
	pgPort := os.Getenv("POSTGRES_PORT")
	if pgPort == "" {
		pgPort = "15433"
	}
	dbConnStr := fmt.Sprintf(
		"host=%s port=%s user=slm_user password=test_password dbname=action_history sslmode=disable options='-c search_path=public'",
		pgHost, pgPort,
	)

	redisHost := os.Getenv("REDIS_HOST")
	if redisHost == "" {
		redisHost = localhost
	}
	redisPort := os.Getenv("REDIS_PORT")
	if redisPort == "" {
		redisPort = "16379"
	}

	const testToken = "it-recon-2833-token"
	const testUser = "system:serviceaccount:datastorage-test:it-recon-2833"

	appCfg := &dsconfig.Config{
		Server: dsconfig.ServerConfig{
			SignerCertDir: datastorageIntegrationSigningCertDirOrDie(),
		},
		Database: dsconfig.DatabaseConfig{
			MaxOpenConns:    5,
			MaxIdleConns:    2,
			ConnMaxLifetime: "1m",
			ConnMaxIdleTime: "1m",
		},
	}

	srv, err := server.NewServer(server.ServerDeps{
		DBConnStr: dbConnStr,
		RedisAddr: fmt.Sprintf("%s:%s", redisHost, redisPort),
		// C7 round 4 (#4915496495): the suite Redis is shared with specs that
		// assert on its DB-0 DLQ stream (IT-DLQ-FALLBACK); this server's
		// Shutdown drain must never touch it.
		RedisDB:       1,
		RedisPassword: "",
		Logger:        logger,
		AppConfig:     appCfg,
		ServerConfig: &server.Config{
			Port:         18099,
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 30 * time.Second,
			TLS:          datastorageIntegrationTLSConfig(),
		},
		DLQMaxLen: 100,
		Authenticator: &auth.MockAuthenticator{
			ValidUsers: map[string]string{
				testToken: testUser,
			},
		},
		Authorizer: &auth.MockAuthorizer{
			AllowedUsers: map[string]bool{
				testUser: true,
			},
		},
		AuthNamespace: "datastorage-test",
	})
	Expect(err).ToNot(HaveOccurred())
	ts := httptest.NewServer(srv.Handler())

	transport := recon2833BearerTransport{token: testToken}
	dsClient, err := pkgaudit.NewOpenAPIClientAdapterWithTransport(ts.URL, 10*time.Second, transport)
	Expect(err).ToNot(HaveOccurred())
	ordered := &recon2833OrderedClient{
		inner: dsClient,
		base:  time.Now().UTC().Add(-recon2833SeededWindow).Truncate(time.Second),
	}
	store := &recon2833SyncStore{ordered: ordered}

	return &recon2833Harness{
		ts:      ts,
		srv:     srv,
		client:  &http.Client{Transport: transport},
		store:   store,
		ordered: ordered,
		wfe:     wfeaudit.NewManager(store, logger),
		em:      emaudit.NewManager(store, logger),
		ro:      roaudit.NewManager("remediationorchestrator-controller"),
	}
}

// Close tears the harness down: the sync store, the test listener, and the
// production Server (whose internal audit store needs Shutdown — C7 M19).
// C7 round 3 (#4914389316): the shutdown error is RETURNED, never silently
// discarded — callers delete their seeded rows before asserting it, so a
// DLQ-drain or audit-flush failure is both observable and teardown-safe.
func (h *recon2833Harness) Close() error {
	if h.store != nil {
		_ = h.store.Close()
	}
	if h.ts != nil {
		h.ts.Close()
	}
	if h.srv != nil {
		return h.srv.Shutdown(context.Background())
	}
	return nil
}

// authedGetRecon2833 GETs the DS route with the harness bearer token.
func (h *recon2833Harness) authedGetRecon2833(path string) *http.Response {
	GinkgoHelper()
	req, err := http.NewRequest(http.MethodGet, h.ts.URL+path, nil)
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	req.Header.Set("Authorization", "Bearer it-recon-2833-token")
	resp, err := h.client.Do(req)
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	return resp
}

// historyRowsFor GETs the DS execution-history route in correlation mode and
// returns the decoded response.
func (h *recon2833Harness) historyRowsFor(correlationID string) ogenclient.ExecutionHistoryResponse {
	GinkgoHelper()
	resp := h.authedGetRecon2833("/api/v1/remediation-history/executions?correlationId=" + correlationID)
	defer resp.Body.Close()
	ExpectWithOffset(1, resp.StatusCode).To(Equal(http.StatusOK))
	raw, err := io.ReadAll(resp.Body)
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	var body ogenclient.ExecutionHistoryResponse
	ExpectWithOffset(1, json.Unmarshal(raw, &body)).To(Succeed())
	return body
}

// storeROEvent stores one RO builder-produced event through the same
// production store seam the RO controller uses (StoreAudit; with the
// harness's synchronous store every write is durable on return).
func (h *recon2833Harness) storeROEvent(ctx context.Context, event *ogenclient.AuditEventRequest) {
	GinkgoHelper()
	Expect(event).ToNot(BeNil())
	Expect(h.store.StoreAudit(ctx, event)).To(Succeed())
	Expect(h.store.Flush(ctx)).To(Succeed())
}

// recon2833WFE builds a real WorkflowExecution CR struct for the producers.
func recon2833WFE(name, correlation, namespace, cluster, target string, createdAt time.Time) *wfev1.WorkflowExecution {
	return &wfev1.WorkflowExecution{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			UID:               k8stypes.UID(uuid.New().String()),
			CreationTimestamp: metav1.NewTime(createdAt),
		},
		Spec: wfev1.WorkflowExecutionSpec{
			RemediationRequestRef: corev1.ObjectReference{
				Name: correlation,
				UID:  k8stypes.UID(uuid.New().String()),
			},
			WorkflowRef: wfev1.WorkflowRef{WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
				WorkflowID:      "e68cd334-be72-507b-bb81-4ac21dd7bc01",
				WorkflowName:    "Restart Deployment",
				ActionType:      "RestartPod",
				Version:         "1.0.7",
				ExecutionBundle: "ghcr.io/kubernaut/kubectl-actions:v1.28",
				ExecutionEngine: "tekton",
			}},
			TargetResource: target,
			ClusterID:      cluster,
		},
	}
}

// recon2833EA builds a real EffectivenessAssessment CR struct for the EM
// producer (required spec fields satisfied).
func recon2833EA(name, correlation, namespace, cluster string, createdAt time.Time) *eav1.EffectivenessAssessment {
	target := eav1.TargetResource{Kind: "Deployment", Name: "payment-api", Namespace: namespace}
	return &eav1.EffectivenessAssessment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			UID:               k8stypes.UID(uuid.New().String()),
			CreationTimestamp: metav1.NewTime(createdAt),
		},
		Spec: eav1.EffectivenessAssessmentSpec{
			CorrelationID:           correlation,
			RemediationRequestPhase: string(rrv1.PhaseVerifying),
			SignalTarget:            target,
			RemediationTarget:       target,
			Config:                  eav1.EAConfig{StabilizationWindow: metav1.Duration{Duration: time.Minute}},
			SignalName:              "HighCPUUsage",
			ClusterID:               cluster,
		},
	}
}

// seedRecon2833SuccessJourney writes the complete deleted-WFE success
// lifecycle with the REAL producers: WFE selection -> started -> completed;
// RO lifecycle transition (RR phase vocabulary constants); EM scheduled +
// health/alert/metrics + hash + EA phase transition + assessment completed;
// RO lifecycle completion with the CRD outcome constant.
func seedRecon2833SuccessJourney(h *recon2833Harness, correlation, execName, eaName, namespace, cluster string, base time.Time) {
	GinkgoHelper()
	ctx := context.Background()
	target := namespace + "/apps/v1/Deployment/payment-api"

	wfe := recon2833WFE(execName, correlation, namespace, cluster, target, base)
	Expect(h.wfe.RecordWorkflowSelectionCompleted(ctx, wfe, wfe.Spec.WorkflowRef.WorkflowName)).To(Succeed())

	wfe.Status.Phase = wfev1.PhaseRunning
	wfe.Status.ExecutionRef = &corev1.LocalObjectReference{Name: "pipelinerun-" + execName}
	wfe.Status.StartTime = &metav1.Time{Time: base.Add(1 * time.Minute)}
	Expect(h.wfe.RecordExecutionWorkflowStarted(ctx, wfe, wfe.Status.ExecutionRef.Name, "kubernaut-exec")).To(Succeed())

	wfe.Status.Phase = wfev1.PhaseCompleted
	wfe.Status.CompletionTime = &metav1.Time{Time: base.Add(3 * time.Minute)}
	wfe.Status.Duration = &metav1.Duration{Duration: 3 * time.Minute}
	Expect(h.wfe.RecordWorkflowCompleted(ctx, wfe)).To(Succeed())

	transitioned, err := h.ro.BuildPhaseTransitionEvent(roaudit.PhaseTransitionEventParams{
		CorrelationID: correlation,
		Namespace:     namespace,
		RRName:        correlation,
		ClusterName:   cluster,
		FromPhase:     string(rrv1.PhaseExecuting),
		ToPhase:       string(rrv1.PhaseVerifying),
		RRUID:         uuid.New().String(),
		RequestID:     uuid.New().String(),
	})
	Expect(err).ToNot(HaveOccurred())
	h.storeROEvent(ctx, transitioned)

	ea := recon2833EA(eaName, correlation, namespace, cluster, base.Add(4*time.Minute))
	ea.Status.ValidityDeadline = &metav1.Time{Time: base.Add(6 * time.Hour)}
	Expect(h.em.RecordAssessmentScheduled(ctx, ea, 6*time.Hour)).To(Succeed())

	health := 0.9
	Expect(h.em.RecordComponentAssessed(ctx, ea, "health", emtypes.ComponentResult{
		Component: emtypes.ComponentHealth, Assessed: true, Score: &health})).To(Succeed())
	alert := 0.8
	Expect(h.em.RecordAlertAssessed(ctx, ea, emtypes.ComponentResult{
		Component: emtypes.ComponentAlert, Assessed: true, Score: &alert}, emaudit.AlertAssessedData{
		AlertResolved: true, ActiveCount: 0})).To(Succeed())
	metrics := 0.7
	Expect(h.em.RecordComponentAssessed(ctx, ea, "metrics", emtypes.ComponentResult{
		Component: emtypes.ComponentMetrics, Assessed: true, Score: &metrics})).To(Succeed())
	match := true
	Expect(h.em.RecordHashComputed(ctx, ea, emtypes.ComponentResult{
		Component: emtypes.ComponentHash, Assessed: true}, emaudit.HashComputedData{
		PreHash: "sha256:pre-" + correlation, PostHash: "sha256:post-" + correlation, Match: &match})).To(Succeed())

	ea.Status.Phase = eav1.PhaseCompleted
	ea.Status.CompletedAt = &metav1.Time{Time: base.Add(7 * time.Minute)}
	Expect(h.em.RecordPhaseTransitioned(ctx, ea, eav1.PhaseAssessing)).To(Succeed())
	Expect(h.em.RecordAssessmentCompleted(ctx, ea, eav1.AssessmentReasonFull)).To(Succeed())

	completed, err := h.ro.BuildCompletionEvent(correlation, namespace, correlation, cluster, rrv1.OutcomeRemediated, 420_000)
	Expect(err).ToNot(HaveOccurred())
	h.storeROEvent(ctx, completed)
}

// newRecon2833AFChain builds the AF production read chain over the same
// live DS server: executionread.Service + ConsoleExecutionHistoryHandler on
// a ServeMux, with the SAR seam stubbed (proven by Milestone C ITs) and the
// identity middleware the production router injects.
func newRecon2833AFChain(h *recon2833Harness) http.Handler {
	GinkgoHelper()
	ogenDS, err := afds.NewOgenClient(afds.OgenClientConfig{
		BaseURL:   h.ts.URL,
		Transport: recon2833BearerTransport{token: "it-recon-2833-token"},
		Timeout:   10 * time.Second,
		Logger:    logr.Discard(),
	})
	Expect(err).ToNot(HaveOccurred())

	service, err := execread.NewService(execread.Dependencies{
		ExecutionHistory: ogenDS,
		Authorizer:       allowAllAuthorizer{},
		Logger:           logr.Discard(),
	})
	Expect(err).ToNot(HaveOccurred())

	handler := afhandler.NewConsoleExecutionHistoryHandler(service, logr.Discard())
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/console/execution-history", handler)
	mux.Handle("GET /api/v1/console/execution-history/{executionID}", handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next := r.WithContext(afauth.WithUserIdentity(r.Context(), &afauth.UserIdentity{Username: "recon-2833-user"}))
		mux.ServeHTTP(w, next)
	})
}

var _ = Describe("BR-AUDIT-005: deleted-WFE reconstruction journey (#2833 Milestone D)",
	Label("integration", "execution-history", "reconstruction-journey"), func() {
		var (
			h      *recon2833Harness
			seeded []string
		)

		BeforeEach(func() {
			GinkgoHelper()
			seeded = nil
			h = newRecon2833Harness()
		})

		AfterEach(func() {
			// C7 round 3 (#4914389316): delete the seeded rows BEFORE asserting
			// the harness close error — a failed shutdown must be observable
			// without stranding fixtures for later specs (the sibling
			// teardown's ordering).
			closeErr := h.Close()
			// The specs share the public schema with the sibling suites:
			// remove exactly the audit events this spec's producers wrote.
			for _, correlationID := range seeded {
				_, err := db.ExecContext(context.Background(),
					"DELETE FROM audit_events WHERE correlation_id = $1", correlationID)
				Expect(err).ToNot(HaveOccurred())
			}
			Expect(closeErr).NotTo(HaveOccurred())
		})

		track := func(correlation string) string {
			seeded = append(seeded, correlation)
			return correlation
		}

		It("IT-RECON-2833-010 [BR-AUDIT-005, CC7.2, AU-2, AU-3]: every projection field of a deleted WorkflowExecution reconstructs from audit events alone", func() {
			GinkgoHelper()
			testID := generateTestID()
			correlation := track("rr-recon-" + testID[len("test-"):])
			execName := "wfe-recon-" + testID[len("test-"):]
			eaName := "ea-recon-" + testID[len("test-"):]
			base := h.orderedBase()

			// THE DELETED STATE: no WorkflowExecution/EA/RR CR exists
			// anywhere — the lifecycle below lived and was cleaned up;
			// only the audit trail remains (CC7.2).
			seedRecon2833SuccessJourney(h, correlation, execName, eaName, "prod", "cluster-a", base)

			body := h.historyRowsFor(correlation)
			Expect(body.Rows).To(HaveLen(1))
			row := body.Rows[0]

			By("Provenance and identity reconstruct from the events alone")
			Expect(string(row.Source)).To(Equal("audit-reconstruction"))
			Expect(row.CorrelationID).To(Equal(correlation))
			Expect(row.ExecutionName.Value).To(Equal(execName))
			Expect(row.Namespace.Value).To(Equal("prod"))
			Expect(row.ClusterID.Value).To(Equal("cluster-a"))
			Expect(row.WorkflowID.Value).To(Equal("e68cd334-be72-507b-bb81-4ac21dd7bc01"))
			Expect(row.WorkflowName.Value).To(Equal("Restart Deployment"))
			Expect(row.WorkflowVersion.Value).To(Equal("1.0.7"))
			Expect(row.TargetResource.Value).To(Equal("prod/apps/v1/Deployment/payment-api"))

			By("The phase trajectory reconstructs verbatim, in event order (AU-3)")
			Expect(string(row.LatestPhase.Value)).To(Equal(wfev1.PhaseCompleted))
			Expect(row.PhaseHistory).To(HaveLen(2))
			Expect(string(row.PhaseHistory[0].Phase)).To(Equal(wfev1.PhaseRunning))
			Expect(string(row.PhaseHistory[1].Phase)).To(Equal(wfev1.PhaseCompleted))
			// review round 1 finding 3: PhaseEntry.timestamp is a REQUIRED
			// schema field (data-storage-v1.yaml) — assert its presence on
			// the wire, not just the phase vocabulary. Values are proven by
			// the -040 full-row boundary compare.
			Expect(row.PhaseHistory[0].Timestamp).NotTo(BeZero(), "phase_history entries must carry their recorded event timestamps (required field)")
			Expect(row.PhaseHistory[1].Timestamp).NotTo(BeZero())
			// review round 1 finding 3: absence of failure on a success row
			// is itself a reconstructable fact.
			Expect(row.Failure.IsSet()).To(BeFalse(), "no failure dimension on a success journey — absence is reconstructable, never fabricated")

			By("Timestamps are the RECORDED values carried by the events, never re-emitted clocks")
			Expect(row.CreatedAt.IsSet()).To(BeTrue(), "created_at survives CR cleanup via the terminal payloads")
			Expect(row.CreatedAt.Value).To(BeTemporally("==", base))
			Expect(row.CompletedAt.Value).To(BeTemporally("==", base.Add(3*time.Minute)))
			Expect(row.Duration.Value).To(Equal("3m0s"))

			By("started_at reconstructs from the terminal payload — the real-producer gap is fixed")
			// FIXED (Milestone D finding; mapper commit 'fix(datastorage):
			// fold started_at from terminal evidence (real-producer gap
			// found by Milestone D, #2833)'): foldTerminalEvidence now folds
			// the recorded StartedAt from workflow.completed/failed payloads
			// — the ONLY payloads that carry it (manager.go:663-664; the
			// execution.started builder leaves StartedAt unset,
			// manager.go:483-518) — in addition to the execution.started
			// source. The console projection field list is complete (AC-1).
			Expect(row.StartedAt.IsSet()).To(BeTrue(), "started_at must reconstruct from the terminal payload")
			Expect(row.StartedAt.Value).To(BeTemporally("==", base.Add(1*time.Minute)))

			By("Every verification dimension reconstructs (AU-3)")
			Expect(row.Verification.IsSet()).To(BeTrue())
			v := row.Verification.Value
			Expect(string(v.EaPhase.Value)).To(Equal(eav1.PhaseCompleted))
			Expect(v.AssessmentReason.Value).To(Equal(eav1.AssessmentReasonFull))
			Expect(v.AssessmentCompletedAt.Value).To(BeTemporally("==", base.Add(7*time.Minute)))
			Expect(v.ValidityDeadline.Value).To(BeTemporally("==", base.Add(6*time.Hour)))
			Expect(v.ComponentAssessments).To(HaveLen(3))
			// review round 1 finding 3: assert the seeded component contents,
			// not just the count (0.9 health / 0.8 alert / 0.7 metrics, all
			// assessed — see seedFullChain).
			scores := map[string]float64{}
			for i := range v.ComponentAssessments {
				ca := v.ComponentAssessments[i]
				Expect(ca.Assessed.Value).To(BeTrue(), "every seeded component was assessed")
				Expect(ca.Score.Set).To(BeTrue())
				Expect(ca.Score.Null).To(BeFalse(), "scored components carry a recorded value, not null")
				scores[string(ca.Component)] = ca.Score.Value
			}
			Expect(scores).To(HaveLen(3))
			Expect(scores["health"]).To(BeNumerically("==", 0.9))
			Expect(scores["alert"]).To(BeNumerically("==", 0.8))
			Expect(scores["metrics"]).To(BeNumerically("==", 0.7))
			Expect(v.Hash.Value.PreRemediationSpecHash.Value).To(Equal("sha256:pre-" + correlation))
			Expect(v.Hash.Value.PostRemediationSpecHash.Value).To(Equal("sha256:post-" + correlation))
			Expect(v.Hash.Value.HashMatch.Value).To(BeTrue())
			Expect(v.RrApplication.Value.OverallPhase.Value).To(Equal(string(rrv1.PhaseVerifying)))
			Expect(v.RrApplication.Value.CrdOutcome.Value).To(Equal(rrv1.OutcomeRemediated))
			Expect(v.Signal.Value.Name.Value).To(Equal("HighCPUUsage"))
			Expect(v.Signal.Value.AlertResolved.Value).To(BeTrue())
			Expect(v.Signal.Value.ActiveCount.Value).To(Equal(int32(0)),
				"review round 1 finding 3: the seeded active_count (0) is part of the reconstructable signal dimension")

			By("The markers are exactly the always-missing pair — the started_at gap is closed")
			Expect(row.MissingFields).To(HaveLen(2))
			// review round 1 finding 4: set form (their order is an
			// implementation detail, not the contract).
			markerDims := map[string]string{}
			for i := range row.MissingFields {
				markerDims[row.MissingFields[i].Dimension] = row.MissingFields[i].Reason
			}
			Expect(markerDims).To(Equal(map[string]string{
				"current_spec_hash": "requires live assessment",
				"signal_target":     "no audit event carries it",
			}))
			// Flipped with the mapper fix (terminal started_at fold): with no
			// pinned gap left, every recordable dimension reconstructs and
			// the row is honestly complete (CC7.2).
			Expect(string(row.Completeness)).To(Equal("complete"))
			Expect(row.Error.IsSet()).To(BeFalse(), "the reconstructed chain is fully consistent")
			Expect(body.Window.Applied).To(BeFalse())
		})

		It("IT-RECON-2833-011 [BR-AUDIT-005, CC7.2]: the AF production chain serves the same reconstructed row with the history source const", func() {
			GinkgoHelper()
			testID := generateTestID()
			correlation := track("rr-recon-" + testID[len("test-"):])
			execName := "wfe-recon-" + testID[len("test-"):]
			eaName := "ea-recon-" + testID[len("test-"):]
			base := h.orderedBase()
			seedRecon2833SuccessJourney(h, correlation, execName, eaName, "prod", "cluster-a", base)

			chain := newRecon2833AFChain(h)

			By("List: the AF chain serves the deleted execution's row with the history source const")
			listRecorder := httptest.NewRecorder()
			chain.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet,
				"/api/v1/console/execution-history?correlationId="+correlation, nil))
			Expect(listRecorder.Code).To(Equal(http.StatusOK))
			var listBody execread.ExecutionHistoryListPage
			Expect(json.Unmarshal(listRecorder.Body.Bytes(), &listBody)).To(Succeed())
			Expect(listBody.Source).To(Equal(execread.HistorySourceName))
			Expect(listBody.Executions).To(HaveLen(1))
			served := listBody.Executions[0]
			Expect(served.ID).To(Equal(execName))
			Expect(served.Phase).To(Equal(wfev1.PhaseCompleted))
			Expect(served.PhaseHistory).To(HaveLen(2))
			Expect(served.PhaseHistory[0].Phase).To(Equal(wfev1.PhaseRunning))
			Expect(served.PhaseHistory[1].Phase).To(Equal(wfev1.PhaseCompleted))
			Expect(served.CreatedAt).ToNot(BeNil())
			Expect(served.CreatedAt.Equal(base)).To(BeTrue())
			Expect(served.Verification).ToNot(BeNil())
			Expect(served.Verification.Lifecycle).ToNot(BeNil())
			Expect(served.Verification.Lifecycle.Phase).To(Equal(eav1.PhaseCompleted))
			Expect(served.Verification.Lifecycle.AssessmentReason).To(Equal(eav1.AssessmentReasonFull))
			Expect(served.Verification.Application).ToNot(BeNil())
			Expect(served.Verification.Application.Outcome).To(Equal(rrv1.OutcomeRemediated))
			Expect(served.MissingFields).To(ContainElement("current_spec_hash: requires live assessment"))

			By("Exact: the detail read resolves the deleted execution by id with the same reconstruction")
			getRecorder := httptest.NewRecorder()
			chain.ServeHTTP(getRecorder, httptest.NewRequest(http.MethodGet,
				"/api/v1/console/execution-history/"+execName, nil))
			Expect(getRecorder.Code).To(Equal(http.StatusOK))
			var detail execread.ExecutionHistoryDetail
			Expect(json.Unmarshal(getRecorder.Body.Bytes(), &detail)).To(Succeed())
			Expect(detail.Source).To(Equal(execread.HistorySourceName))
			Expect(detail.ExecutionID).To(Equal(execName))
			Expect(detail.Execution).ToNot(BeNil())
			Expect(detail.Execution.Phase).To(Equal(wfev1.PhaseCompleted))
			Expect(detail.Execution.CorrelationID).To(Equal(correlation))
		})

		It("IT-RECON-2833-020 [BR-AUDIT-005, CC7.2, AU-3]: the cancelled journey reconstructs the exact trajectory including the Cancelling/Cancelled pair", func() {
			GinkgoHelper()
			ctx := context.Background()
			testID := generateTestID()
			correlation := track("rr-recon-" + testID[len("test-"):])
			execName := "wfe-recon-" + testID[len("test-"):]
			base := h.orderedBase()

			target := targetResource2833
			wfe := recon2833WFE(execName, correlation, "prod", "cluster-a", target, base)
			Expect(h.wfe.RecordWorkflowSelectionCompleted(ctx, wfe, wfe.Spec.WorkflowRef.WorkflowName)).To(Succeed())
			wfe.Status.Phase = wfev1.PhaseRunning
			wfe.Status.ExecutionRef = &corev1.LocalObjectReference{Name: "pipelinerun-" + execName}
			wfe.Status.StartTime = &metav1.Time{Time: base.Add(1 * time.Minute)}
			Expect(h.wfe.RecordExecutionWorkflowStarted(ctx, wfe, wfe.Status.ExecutionRef.Name, "kubernaut-exec")).To(Succeed())

			// The cancellation handshake has NO dedicated events (Milestone
			// A): the pair travels as phase.transitioned events — the CR
			// phase vocabulary, verbatim.
			wfe.Status.Phase = wfev1.PhaseCancelling
			Expect(h.wfe.RecordPhaseTransitioned(ctx, wfe, wfev1.PhaseRunning)).To(Succeed())
			wfe.Status.Phase = wfev1.PhaseCancelled
			Expect(h.wfe.RecordPhaseTransitioned(ctx, wfe, wfev1.PhaseCancelling)).To(Succeed())

			body := h.historyRowsFor(correlation)
			Expect(body.Rows).To(HaveLen(1))
			row := body.Rows[0]

			By("The trajectory preserves the exact order and both previous_phase links")
			Expect(row.PhaseHistory).To(HaveLen(3))
			Expect(string(row.PhaseHistory[0].Phase)).To(Equal(wfev1.PhaseRunning))
			Expect(string(row.PhaseHistory[1].Phase)).To(Equal(wfev1.PhaseCancelling))
			Expect(string(row.PhaseHistory[1].PreviousPhase.Value)).To(Equal(wfev1.PhaseRunning))
			Expect(string(row.PhaseHistory[2].Phase)).To(Equal(wfev1.PhaseCancelled))
			Expect(string(row.PhaseHistory[2].PreviousPhase.Value)).To(Equal(wfev1.PhaseCancelling))
			Expect(string(row.LatestPhase.Value)).To(Equal(wfev1.PhaseCancelled))

			By("No terminal event means no fabricated terminal state, and the markers say why")
			Expect(row.CompletedAt.IsSet()).To(BeFalse())
			Expect(row.Duration.IsSet()).To(BeFalse())
			Expect(string(row.Completeness)).To(Equal("partial"),
				"a cancelled chain with no verification events is honestly partial")
			dims := map[string]string{}
			for _, mf := range row.MissingFields {
				dims[mf.Dimension] = mf.Reason
			}
			Expect(dims).To(SatisfyAll(
				HaveKeyWithValue("ea_phase", "no effectiveness audit event recorded"),
				HaveKeyWithValue("rr_application", "no orchestrator lifecycle event recorded"),
				HaveKeyWithValue("current_spec_hash", "requires live assessment"),
				HaveKeyWithValue("signal_target", "no audit event carries it"),
			))
			Expect(row.Error.IsSet()).To(BeFalse(), "a clean cancellation is no contradiction")
		})

		It("IT-RECON-2833-022 [BR-AUDIT-005, CC7.2, AU-3, CR-H1-6305]: the REAL start-then-cancel shape reconstructs partial with an explicit phase_gap marker, never contradictory", func() {
			GinkgoHelper()
			ctx := context.Background()
			testID := generateTestID()
			correlation := track("rr-recon-" + testID[len("test-"):])
			execName := "wfe-recon-" + testID[len("test-"):]
			base := h.orderedBase()

			// THE REAL PRODUCTION SHAPE (H1, #4906316305) — minus the
			// Running pre-seed the older journeys use. Fixture-infidelity
			// finding recorded per the C3 plan: the pre-existing journeys
			// (seedRecon2833SuccessJourney's started step below at the
			// :409-era seed, and IT-020/IT-030 at :696/:750) pre-seed
			// Status.Phase=Running BEFORE RecordExecutionWorkflowStarted,
			// which is NOT what production does — the pending lane emits
			// the audit at workflowexecution_pending.go:1104 while the WFE
			// is still Pending, before the Running commit at :1120-1125,
			// and no audit event bridges Pending→Running
			// (emitPhaseTransition is a K8s-event breadcrumb only). Under
			// the pre-H1 binary previous-mismatch rule every real
			// start-then-cancel WFE failed closed; those journeys stayed
			// green only because of the pre-seed. They are left as-is (they
			// pin the seams they pin); THIS spec pins the true shape.
			target := targetResource2833
			wfe := recon2833WFE(execName, correlation, "prod", "cluster-a", target, base)
			Expect(h.wfe.RecordWorkflowSelectionCompleted(ctx, wfe, wfe.Spec.WorkflowRef.WorkflowName)).To(Succeed())

			// Started while Pending: the real producer's empty-phase default
			// lands the payload phase Pending (audit/manager.go
			// buildExecutionStartedPayloadChecked) — no ExecutionRef or
			// StartTime yet, exactly the pending lane's state.
			Expect(h.wfe.RecordExecutionWorkflowStarted(ctx, wfe, "pipelinerun-"+execName, "kubernaut-exec")).To(Succeed())

			// The cancel lane commits Cancelling and records previous=Running
			// (the CRD's durable phase — cancellation.go:532), so the mapper
			// sees recorded Pending vs claimed previous Running.
			wfe.Status.Phase = wfev1.PhaseCancelling
			Expect(h.wfe.RecordPhaseTransitioned(ctx, wfe, wfev1.PhaseRunning)).To(Succeed())

			body := h.historyRowsFor(correlation)
			Expect(body.Rows).To(HaveLen(1))
			row := body.Rows[0]

			By("The row reconstructs — degraded, not destroyed")
			Expect(row.Error.IsSet()).To(BeFalse(),
				"a normal start-then-cancel is an explainable discontinuity (legal Pending→Running path + legal Running→Cancelling edge), not a contradiction")
			Expect(string(row.LatestPhase.Value)).To(Equal(wfev1.PhaseCancelling))
			Expect(row.PhaseHistory).To(HaveLen(2))
			Expect(string(row.PhaseHistory[0].Phase)).To(Equal(wfev1.PhasePending),
				"the real producer emits the started payload at Pending")
			Expect(string(row.PhaseHistory[1].Phase)).To(Equal(wfev1.PhaseCancelling))
			Expect(string(row.PhaseHistory[1].PreviousPhase.Value)).To(Equal(wfev1.PhaseRunning),
				"the cancel commit's recorded previous_phase travels verbatim")

			By("The gap is explicit and additive; completeness is partial (AU-3)")
			gap := ""
			for _, mf := range row.MissingFields {
				if mf.Dimension == "phase_gap" {
					gap = mf.Reason
				}
			}
			Expect(gap).To(Equal("intervening Pending→Running transition(s) absent from the audit trail"))
			Expect(string(row.Completeness)).To(Equal("partial"))
		})

		It("IT-RECON-2833-024 [BR-AUDIT-005, CC7.2, AU-3, CR-K2-4906841708]: a same-second Cancelling/Cancelled commit burst reconstructs in committed order despite the event_id tie inversion", func() {
			GinkgoHelper()
			ctx := context.Background()
			testID := generateTestID()
			correlation := track("rr-recon-" + testID[len("test-"):])
			execName := "wfe-recon-" + testID[len("test-"):]
			base := h.orderedBase()

			target := targetResource2833
			wfe := recon2833WFE(execName, correlation, "prod", "cluster-a", target, base)
			Expect(h.wfe.RecordWorkflowSelectionCompleted(ctx, wfe, wfe.Spec.WorkflowRef.WorkflowName)).To(Succeed())
			wfe.Status.Phase = wfev1.PhaseRunning
			wfe.Status.ExecutionRef = &corev1.LocalObjectReference{Name: "pipelinerun-" + execName}
			wfe.Status.StartTime = &metav1.Time{Time: base.Add(1 * time.Minute)}
			Expect(h.wfe.RecordExecutionWorkflowStarted(ctx, wfe, wfe.Status.ExecutionRef.Name, "kubernaut-exec")).To(Succeed())

			// The K2 premise (CR-4906841708): the A3-flush shape commits
			// Running→Cancelling and Cancelling→Cancelled within the SAME
			// second. Retrieval orders ties by (event_timestamp DESC,
			// event_id DESC) and event_id is uuid v4 — random w.r.t.
			// commit order — so the tie can arrive inverted. Both IDs here
			// are drawn from the producer's own formula (uuid.New, the
			// value storage generates per insert when unset); the harness
			// pins them via DD-AUDIT-010's caller-supplied idempotency
			// seam (helpers.SetEventID) and arranges the assignment so the
			// SECOND-committed event carries the byte-wise LARGER id —
			// the tie then retrieves inverted deterministically.
			firstID, secondID := uuid.New(), uuid.New()
			if bytes.Compare(firstID[:], secondID[:]) > 0 {
				firstID, secondID = secondID, firstID
			}
			h.ordered.overrideIDs = []uuid.UUID{firstID, secondID}

			wfe.Status.Phase = wfev1.PhaseCancelling
			Expect(h.wfe.RecordPhaseTransitioned(ctx, wfe, wfev1.PhaseRunning)).To(Succeed())
			// Hold the offset: the acknowledgement commit lands on the
			// same second as the request commit — a genuine tie.
			h.ordered.hold = true
			wfe.Status.Phase = wfev1.PhaseCancelled
			Expect(h.wfe.RecordPhaseTransitioned(ctx, wfe, wfev1.PhaseCancelling)).To(Succeed())

			body := h.historyRowsFor(correlation)
			Expect(body.Rows).To(HaveLen(1))
			row := body.Rows[0]

			By("The chain-linkage tie-break restores the committed order")
			Expect(row.Error.IsSet()).To(BeFalse(),
				"a same-second cancel burst is a valid commit sequence, not a post-terminal contradiction")
			Expect(row.PhaseHistory).To(HaveLen(3))
			Expect(string(row.PhaseHistory[1].Phase)).To(Equal(wfev1.PhaseCancelling),
				"Running→Cancelling precedes Cancelling→Cancelled despite the inverted retrieval tie")
			Expect(string(row.PhaseHistory[1].PreviousPhase.Value)).To(Equal(wfev1.PhaseRunning))
			Expect(string(row.PhaseHistory[2].Phase)).To(Equal(wfev1.PhaseCancelled))
			Expect(string(row.PhaseHistory[2].PreviousPhase.Value)).To(Equal(wfev1.PhaseCancelling))
			Expect(string(row.LatestPhase.Value)).To(Equal(wfev1.PhaseCancelled))
			for _, mf := range row.MissingFields {
				Expect(mf.Dimension).ToNot(Equal("phase_gap"),
					"the reordered chain is continuous — no gap marker")
			}
		})

		It("IT-RECON-2833-030 [BR-AUDIT-005, CC7.2, AU-3]: the failed journey reconstructs the failure classification verbatim; was_execution_failure=false is recorded, never unknown", func() {
			GinkgoHelper()
			ctx := context.Background()
			testID := generateTestID()
			correlation := track("rr-recon-" + testID[len("test-"):])
			execName := "wfe-recon-" + testID[len("test-"):]
			base := h.orderedBase()

			target := targetResource2833
			wfe := recon2833WFE(execName, correlation, "prod", "cluster-a", target, base)
			wfe.Status.Phase = wfev1.PhaseRunning
			wfe.Status.ExecutionRef = &corev1.LocalObjectReference{Name: "pipelinerun-" + execName}
			wfe.Status.StartTime = &metav1.Time{Time: base.Add(1 * time.Minute)}
			Expect(h.wfe.RecordExecutionWorkflowStarted(ctx, wfe, wfe.Status.ExecutionRef.Name, "kubernaut-exec")).To(Succeed())

			// A PRE-EXECUTION failure: the workflow never ran. The producer
			// serializes was_execution_failure=false as a recorded
			// classification (DD-CONTRACT-001 v1.3 via #2833).
			wfe.Status.Phase = wfev1.PhaseFailed
			wfe.Status.CompletionTime = &metav1.Time{Time: base.Add(2 * time.Minute)}
			wfe.Status.Duration = &metav1.Duration{Duration: 2 * time.Minute}
			wfe.Status.FailureDetails = &wfev1.FailureDetails{
				FailedTaskName:      "resolve-config",
				FailedStepName:      "validate-parameters",
				Reason:              wfev1.FailureReasonConfigurationError,
				Message:             "invalid parameter DEPLOYMENT_NAME: empty value",
				FailedAt:            metav1.NewTime(base.Add(2 * time.Minute)),
				WasExecutionFailure: false,
			}
			Expect(h.wfe.RecordWorkflowFailed(ctx, wfe)).To(Succeed())

			body := h.historyRowsFor(correlation)
			Expect(body.Rows).To(HaveLen(1))
			row := body.Rows[0]

			By("The failure classification travels verbatim from the CRD vocabulary")
			Expect(row.Failure.IsSet()).To(BeTrue())
			failure := row.Failure.Value
			Expect(string(failure.Reason.Value)).To(Equal(wfev1.FailureReasonConfigurationError))
			Expect(failure.FailedTaskName.Value).To(Equal("resolve-config"))
			Expect(failure.FailedStepName.Value).To(Equal("validate-parameters"))
			Expect(failure.FailureMessage.Value).To(Equal("invalid parameter DEPLOYMENT_NAME: empty value"))

			By("was_execution_failure=false is a RECORDED classification, not an unknown (AU-3)")
			Expect(failure.WasExecutionFailure.IsSet()).To(BeTrue(),
				"the producer always serializes the flag when a failure is recorded")
			Expect(failure.WasExecutionFailure.Value).To(BeFalse())

			By("The terminal phase and recorded terminal timing reconstruct")
			Expect(string(row.LatestPhase.Value)).To(Equal(wfev1.PhaseFailed))
			Expect(row.PhaseHistory).To(HaveLen(2))
			Expect(string(row.PhaseHistory[1].Phase)).To(Equal(wfev1.PhaseFailed))
			Expect(row.CompletedAt.Value).To(BeTemporally("==", base.Add(2*time.Minute)))
		})
	})
