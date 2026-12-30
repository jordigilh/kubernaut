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

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	crfakeclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfakebuilder "sigs.k8s.io/controller-runtime/pkg/client/fake"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/config"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/remediationcase"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// rrWiringFixture builds one RR and its ownerRef-linked InvestigationSession.
func rrWiringFixture() (*rrv1alpha1.RemediationRequest, *isv1alpha1.InvestigationSession) {
	rr := &rrv1alpha1.RemediationRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "rr-wired", Namespace: "kubernaut-system", UID: types.UID("rr-uid-wired")},
		Spec: rrv1alpha1.RemediationRequestSpec{
			SignalName:     "HighMemoryUsage",
			Severity:       "critical",
			SignalType:     "alert",
			TargetType:     "kubernetes",
			TargetResource: rrv1alpha1.ResourceIdentifier{Kind: "Deployment", Name: "web", Namespace: "default"},
		},
		Status: rrv1alpha1.RemediationRequestStatus{OverallPhase: rrv1alpha1.PhaseExecuting},
	}
	is := &isv1alpha1.InvestigationSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "is-rr-wired",
			Namespace: "kubernaut-system",
			UID:       types.UID("is-uid-wired"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubernaut.ai/v1alpha1",
				Kind:       "RemediationRequest",
				Name:       rr.Name,
				UID:        rr.UID,
			}},
		},
		Spec: isv1alpha1.InvestigationSessionSpec{
			RemediationRequestRef: isv1alpha1.ObjectRef{Name: rr.Name, Namespace: rr.Namespace},
		},
		Status: isv1alpha1.InvestigationSessionStatus{Phase: isv1alpha1.SessionPhaseActive},
	}
	return rr, is
}

func rrWiringScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	Expect(rrv1alpha1.AddToScheme(scheme)).To(Succeed())
	Expect(isv1alpha1.AddToScheme(scheme)).To(Succeed())
	return scheme
}

func rrIndexedSessionClient(scheme *runtime.Scheme, objects ...crfakeclient.Object) crfakeclient.Client {
	return crfakebuilder.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithIndex(&isv1alpha1.InvestigationSession{}, session.FieldIndexRRName, func(object crfakeclient.Object) []string {
			return []string{object.(*isv1alpha1.InvestigationSession).Spec.RemediationRequestRef.Name}
		}).
		Build()
}

var _ = Describe("BR-API-021/BR-CRD-001: Console remediation-case production wiring (Issue #2757)", func() {
	It("IT-AF-2757-WIRING-LIST [BR-CRD-001]: buildRemediationCaseDeps builds the RR source from the bounded typed client", func() {
		scheme := rrWiringScheme()
		fakeClient := crfakebuilder.NewClientBuilder().WithScheme(scheme).Build()
		deps := &backendDeps{k8sPolicyClient: fakeClient}

		buildRemediationCaseDeps(deps, logr.Discard())

		Expect(deps.RemediationCaseRequestSource).NotTo(BeNil(), "the Console remediation-case routes must have a production source")
		requests, err := deps.RemediationCaseRequestSource.ListRequests(context.Background(), "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())
		Expect(requests).To(BeEmpty())
	})

	It("IT-AF-2757-WIRING-LIST [BR-CRD-001]: fails closed (nil source) when the bounded typed client is unavailable", func() {
		deps := &backendDeps{}
		buildRemediationCaseDeps(deps, logr.Discard())
		Expect(deps.RemediationCaseRequestSource).To(BeNil(), "no fallback reader may widen the remediation-case read")
	})

	It("IT-AF-2757-WIRING-{LIST,CASE,WS} [BR-CRD-001]: buildRouterConfig serves all three routes through the production construction", func() {
		rr, is := rrWiringFixture()
		scheme := rrWiringScheme()
		rrClient := crfakebuilder.NewClientBuilder().WithScheme(scheme).WithObjects(rr).Build()
		sessionClient := rrIndexedSessionClient(scheme, is)

		params := testRouterBuildParams(&dualToolConsoleAuthorizer{})
		Expect(params.HDeps.Backends).NotTo(BeNil())
		params.HDeps.Cfg = &config.Config{}
		params.HDeps.Cfg.Session.Namespace = "kubernaut-system"
		params.HDeps.Backends.k8sPolicyClient = rrClient
		buildRemediationCaseDeps(params.HDeps.Backends, logr.Discard())
		Expect(params.HDeps.Backends.RemediationCaseRequestSource).NotTo(BeNil())

		healthy := newSessionReadiness()
		healthy.markHealthyIfRunning()
		params.HDeps.SessInfra = &sessionInfra{
			Healthy:     healthy,
			StopFunc:    func() {},
			CacheReader: sessionClient,
			CacheSync:   func(context.Context) bool { return true },
		}
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
			})
		}
		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		By("List read")
		listRecorder := httptest.NewRecorder()
		router.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/remediation-cases", http.NoBody))
		Expect(listRecorder.Code).To(Equal(http.StatusOK))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"state":"success"`))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"id":"rr-wired"`))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"source":"remediation-request"`))

		By("Case read")
		caseRecorder := httptest.NewRecorder()
		router.ServeHTTP(caseRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/remediation-cases/rr-wired", http.NoBody))
		Expect(caseRecorder.Code).To(Equal(http.StatusOK))
		Expect(caseRecorder.Body.String()).To(ContainSubstring(`"signal_name":"HighMemoryUsage"`))

		By("Workspace read (cached session client seam, FieldIndexRRName, readiness gate)")
		wsRecorder := httptest.NewRecorder()
		router.ServeHTTP(wsRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/remediation-cases/rr-wired/workspace", http.NoBody))
		Expect(wsRecorder.Code).To(Equal(http.StatusOK))
		Expect(wsRecorder.Body.String()).To(ContainSubstring(`"rr_id":"rr-wired"`))
		Expect(wsRecorder.Body.String()).To(ContainSubstring(`"session_name":"is-rr-wired"`))
		Expect(wsRecorder.Body.String()).To(ContainSubstring(`"outcome":"verified"`))
	})

	It("IT-AF-2757-WIRING-WS [BR-CRD-001]: the session seam stays unwired when sessionInfra carries no cached reader", func() {
		// The request source must resolve rr-wired so the read actually
		// reaches the session-reader gate (an unwired request source would
		// fail closed earlier and mask the seam under test — #2763 review
		// finding 5).
		rr, _ := rrWiringFixture()
		scheme := rrWiringScheme()
		rrClient := crfakebuilder.NewClientBuilder().WithScheme(scheme).WithObjects(rr).Build()
		params := testRouterBuildParams(&dualToolConsoleAuthorizer{})
		params.HDeps.Cfg = &config.Config{}
		params.HDeps.Cfg.Session.Namespace = "kubernaut-system"
		params.HDeps.Backends.k8sPolicyClient = rrClient
		buildRemediationCaseDeps(params.HDeps.Backends, logr.Discard())
		Expect(params.HDeps.Backends.RemediationCaseRequestSource).NotTo(BeNil(), "the request source must be wired so the read passes the request gate")
		Expect(params.HDeps.SessInfra.CacheReader).To(BeNil(), "the test fixture models a seam-less session infra")

		handlerHTTP, err := buildConsoleRemediationCaseHandler(params, logr.Discard())
		Expect(err).NotTo(HaveOccurred())
		Expect(handlerHTTP).NotTo(BeNil())
		mux := http.NewServeMux()
		mux.Handle("GET /api/v1/console/remediation-cases", handlerHTTP)
		mux.Handle("GET /api/v1/console/remediation-cases/{rrID}", handlerHTTP)
		mux.Handle("GET /api/v1/console/remediation-cases/{rrID}/workspace", handlerHTTP)

		By("The case read succeeds through the wired request source")
		caseReq := httptest.NewRequest(http.MethodGet, "/api/v1/console/remediation-cases/rr-wired", http.NoBody)
		caseReq = caseReq.WithContext(auth.WithUserIdentity(caseReq.Context(), &auth.UserIdentity{Username: "alice"}))
		caseRecorder := httptest.NewRecorder()
		mux.ServeHTTP(caseRecorder, caseReq)
		Expect(caseRecorder.Code).To(Equal(http.StatusOK), "the request gate passes: the RR resolves")

		By("The workspace read fails closed at the session-reader gate")
		req := httptest.NewRequest(http.MethodGet, "/api/v1/console/remediation-cases/rr-wired/workspace", http.NoBody)
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(recorder.Body.String()).To(ContainSubstring(`"state":"unavailable"`))
	})

	It("IT-AF-2757-WIRING-WS [BR-CRD-001]: newSessionInfra populates the manager's cached client and cache sync as the workspace seams", func() {
		// A full production manager needs a live apiserver for discovery
		// (newSessionControllerManager's field-index registration resolves
		// rest mappings at construction), so the extraction seam is proven
		// with a manager double whose GetClient/GetCache return REAL
		// values: the indexed fake cached client and a counting sync. The
		// double satisfies ctrl.Manager by embedding it, so newSessionInfra
		// compiles against the production interface and any signature
		// drift breaks this test, not silently passes it.
		scheme := rrWiringScheme()
		rr, is := rrWiringFixture()
		syncCalls := 0
		reader := rrIndexedSessionClient(scheme, is)
		mgr := &seamManagerStub{reader: reader, waitForSync: func(context.Context) bool {
			syncCalls++
			return true
		}}
		healthy := newSessionReadiness()
		infra := newSessionInfra(mgr, newSessionInfraParams{
			SessionService: nil,
			Scheme:         scheme,
			Healthy:        healthy,
			StopFunc:       func() {},
		})

		By("The manager's client and WaitForCacheSync are exposed verbatim")
		Expect(infra.CacheReader).NotTo(BeNil())
		Expect(infra.CacheReader).To(BeIdenticalTo(reader), "CacheReader must be the manager's client, not a wrapper")
		Expect(infra.CacheSync).NotTo(BeNil())
		Expect(infra.CacheSync(context.Background())).To(BeTrue())
		Expect(syncCalls).To(Equal(1), "CacheSync must be the manager cache's WaitForCacheSync")

		By("The populated seam serves the production workspace read path")
		// The readiness-flag setter mirrors the production wiring in
		// buildConsoleRemediationCaseHandler (sessInfra.Healthy.markHealthyIfRunning), so
		// a late successful fallback sync flips the same /readyz flag
		// (#2763 re-review Major).
		source, err := remediationcase.NewManagerSessionSource(infra.CacheReader, infra.Healthy.isReady, infra.CacheSync, remediationcase.DefaultSessionSyncTimeout, func() { infra.Healthy.markHealthyIfRunning() })
		Expect(err).NotTo(HaveOccurred())
		sessions, err := source.ListSessions(context.Background(), "kubernaut-system", rr.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(sessions).To(HaveLen(1), "the seam resolves InvestigationSessions via FieldIndexRRName")

		By("A late fallback sync flips the shared /readyz flag")
		Expect(healthy.isReady()).To(BeFalse(), "fixture starts unhealthy (one-shot startup sync missed)")
		Expect(source.Ready(context.Background())).To(BeTrue())
		Expect(healthy.isReady()).To(BeTrue(), "the fallback must re-admit the pod by flipping the readiness flag")
		Expect(syncCalls).To(Equal(2), "one CacheSync probe above plus one fallback sync")

		By("The readiness gate consults the healthy flag first, then the fresh sync")
		Expect(source.Ready(context.Background())).To(BeTrue())
		Expect(syncCalls).To(Equal(2), "a healthy cache must not re-sync")
	})

	It("IT-AF-2757-WIRING-WS [BR-CRD-001]: the background cache-sync retry recovers readiness without any workspace read (#2763 round-3)", func() {
		// A not-ready pod is removed from Service endpoints by /readyz and
		// receives no traffic, so the in-read fallback sync can never
		// fire. The background retry loop must re-admit the pod on its
		// own — proven here with NO request-path involvement at all.
		healthy := newSessionReadiness()
		syncAttempts := 0
		retryCache := &seamCacheStub{waitForSync: func(context.Context) bool {
			syncAttempts++
			return syncAttempts >= 2 // first retry fails, second succeeds
		}}

		retryCtx, retryCancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			sessionCacheSyncRetryEvery(retryCtx, retryCache, healthy, 5*time.Millisecond, 10*time.Millisecond, logr.Discard())
		}()

		Eventually(healthy.isReady, 5*time.Second, 5*time.Millisecond).Should(BeTrue(),
			"the background retry must flip the shared /readyz flag with no request in flight")
		Expect(syncAttempts).To(Equal(2), "the loop retries a failed sync instead of giving up")
		retryCancel()
		Eventually(done, 5*time.Second).Should(BeClosed(), "the retry loop stops on manager shutdown")

		By("The fast path: an already-healthy flag stops the loop without any sync")
		healthyFast := newSessionReadiness()
		healthyFast.markHealthyIfRunning()
		fastCache := &seamCacheStub{waitForSync: func(context.Context) bool {
			Fail("an already-healthy cache must never be re-synced by the retry loop")
			return true
		}}
		fastCtx, fastCancel := context.WithCancel(context.Background())
		go sessionCacheSyncRetryEvery(fastCtx, fastCache, healthyFast, 5*time.Millisecond, 10*time.Millisecond, logr.Discard())
		time.Sleep(30 * time.Millisecond)
		fastCancel()

		By("Exit race: a sync that succeeds in the same instant the manager exits must not flip readiness")
		healthyRace := newSessionReadiness()
		raceCtx, raceCancel := context.WithCancel(context.Background())
		raceCache := &seamCacheStub{waitForSync: func(ctx context.Context) bool {
			// The sync returns true exactly as the manager exits: the
			// exit goroutine's terminal stop() lands while the sync is
			// still returning — the CAS setter must fail on the stopped
			// state and never mark the dead manager ready.
			raceCancel()
			healthyRace.stop()
			<-ctx.Done()
			return true
		}}
		go sessionCacheSyncRetryEvery(raceCtx, raceCache, healthyRace, 5*time.Millisecond, 10*time.Millisecond, logr.Discard())
		Consistently(healthyRace.isReady, 100*time.Millisecond, 5*time.Millisecond).Should(BeFalse(),
			"a sync racing manager shutdown must never mark the pod ready")
		raceCancel()

		By("A self-exited manager rejects the in-read markHealthy closure (G1)")
		stoppedReadiness := newSessionReadiness()
		stoppedReadiness.stop() // the exit goroutine's terminal write
		Expect(stoppedReadiness.markHealthyIfRunning()).To(BeFalse(),
			"the guarded setter no-ops on a stopped manager")
		Expect(stoppedReadiness.isReady()).To(BeFalse(),
			"the in-read fallback can never re-admit a dead manager")
	})
})

// seamCacheStub doubles the manager cache for the seam-population proof:
// only WaitForCacheSync is exercised; the rest of cache.Cache is embedded
// (nil) and never called.
type seamCacheStub struct {
	cache.Cache
	waitForSync func(ctx context.Context) bool
}

func (c *seamCacheStub) WaitForCacheSync(ctx context.Context) bool { return c.waitForSync(ctx) }

// seamManagerStub doubles ctrl.Manager for the seam-population proof:
// GetClient and GetCache return the production-typed values the extraction
// function must copy through; the rest of ctrl.Manager is embedded (nil)
// and never called.
type seamManagerStub struct {
	ctrl.Manager
	reader      crfakeclient.Client
	waitForSync func(ctx context.Context) bool
}

func (m *seamManagerStub) GetClient() crfakeclient.Client { return m.reader }

func (m *seamManagerStub) GetCache() cache.Cache { return &seamCacheStub{waitForSync: m.waitForSync} }

var _ = Describe("IT-AF-2757-ROLESDOC: console-roles documentation", func() {
	It("documents both new capabilities in the hand-written console-roles section only", func() {
		content, err := os.ReadFile("../../docs/user/ROLES_AND_CAPABILITIES.md")
		Expect(err).NotTo(HaveOccurred())
		text := string(content)

		Expect(text).To(ContainSubstring("kubernaut_list_remediation_cases"))
		Expect(text).To(ContainSubstring("kubernaut_get_remediation_case"))

		// The capabilities are console SAR capabilities, not agent/MCP
		// tools: since DD-TEST-023 they appear in the generated
		// roles matrix with the console-read surface qualifier — the
		// presence checks are scoped to the generated section so a
		// handwritten footer entry can never satisfy them (same
		// scoping discipline as the sibling ROLESDOC cells).
		consoleRolesSection := text[textIndex(text, consoleRolesMarker):textIndex(text, "## Composing your own role")]
		Expect(consoleRolesSection).To(ContainSubstring("kubernaut_list_remediation_cases"))
		Expect(consoleRolesSection).To(ContainSubstring("kubernaut_get_remediation_case"))

		generatedMatrixSection := text[:textIndex(text, consoleRolesMarker)]
		for _, capability := range []string{
			"kubernaut_list_remediation_cases", "kubernaut_get_remediation_case",
		} {
			// Row-anchored (tool + surface qualifier) so a handwritten
			// footer entry or resourceNames-block mention cannot satisfy
			// the cell.
			Expect(generatedMatrixSection).To(ContainSubstring("`" + capability + "` | *(console read adapter only)* |"),
				"DD-TEST-023: read-adapter capabilities are grantable console-read surface and MUST appear in the generated matrix with the surface qualifier")
		}
	})
})

// consoleRolesMarker bounds the hand-written console-roles section of the
// generated roles doc; the doc-pinning ITs (2757/2881/2886) slice on it.
const consoleRolesMarker = "## Operator-rendered console roles"

func textIndex(text, marker string) int {
	index := len(text)
	for i := 0; i+len(marker) <= len(text); i++ {
		if text[i:i+len(marker)] == marker {
			return i
		}
	}
	return index
}
