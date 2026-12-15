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
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/go-faster/jx"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	crfakebuilder "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/config"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// newExecutionHistoryDSServer stands up a DS-shaped backend serving the
// Milestone B GET /api/v1/remediation-history/executions wire contract:
// one reconstructed execution row ("we-wired") inside the tier-2 window,
// encoded with the same jx serializer the DS production handler uses.
// The second return value records every execution-history raw query the
// Console sends (the C5 scoped-detail wiring assertion reads it).
func newExecutionHistoryDSServer() (*httptest.Server, *[]string) {
	// lastQueries records every execution-history query the Console sends
	// (the C5 scoped-detail wiring assertion reads it).
	var lastQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/effectiveness/") {
			// The per-correlation effectiveness seam: DS 404 is the
			// explicit-absence signal (nil score + missing_fields marker).
			w.WriteHeader(http.StatusNotFound)
			return
		}
		Expect(r.URL.Path).To(Equal("/api/v1/remediation-history/executions"))
		lastQueries = append(lastQueries, r.URL.RawQuery)
		observedAt := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
		row := ogenclient.ExecutionHistoryProjection{
			Source:          ogenclient.ExecutionHistoryProjectionSourceAuditReconstruction,
			ObservedAt:      observedAt,
			CorrelationID:   "rr-wired",
			ExecutionName:   ogenclient.NewOptString("we-wired"),
			Namespace:       ogenclient.NewOptString(execTestNamespace),
			WorkflowID:      ogenclient.NewOptString("e68cd334-be72-507b-bb81-4ac21dd7bc01"),
			WorkflowVersion: ogenclient.NewOptString("1.0.7"),
			WorkflowName:    ogenclient.NewOptString("restart-unhealthy-pods"),
			TargetResource:  ogenclient.NewOptString("default/apps/v1/Deployment/web"),
			LatestPhase:     ogenclient.NewOptExecutionHistoryProjectionLatestPhase(ogenclient.ExecutionHistoryProjectionLatestPhaseCompleted),
			CreatedAt:       ogenclient.NewOptDateTime(observedAt),
			Completeness:    ogenclient.ExecutionHistoryProjectionCompletenessPartial,
			MissingFields: []ogenclient.ExecutionHistoryMissingField{
				{Dimension: "current_spec_hash", Reason: "requires live assessment"},
			},
		}
		verification := ogenclient.ExecutionHistoryVerification{}
		verification.Effectiveness = ogenclient.NewOptExecutionHistoryEffectiveness(ogenclient.ExecutionHistoryEffectiveness{
			// #2842: the row-qualified score rides the reconstruction row —
			// the Console exact read must surface it on the wire end to
			// end (no per-correlation score call happens).
			Score:            ogenclient.NewOptNilFloat64(0.815),
			AssessmentStatus: "Full",
			ComputedAt:       observedAt,
		})
		row.Verification = ogenclient.NewOptExecutionHistoryVerification(verification)
		since := observedAt.Add(-2160 * time.Hour)
		until := observedAt
		// F7 (#4905419873) made the gone-id outcome depend on the scan's
		// truncation evidence, so the stub must model the two real query
		// shapes it receives. The console LIST sends its own paging limit
		// (the handler default 50 here), while the detail scan
		// (findHistoryRow) always sends limit=ds.ExecutionHistoryMaxLimit
		// (200) with ONLY limit+cursor set. A cap cut is per DS query:
		// model the list's explicit page as truncated (the AU-11 echo pin
		// below) and the scan walk as complete — which is what makes the
		// gone-id a provable clean miss (404) rather than the F7
		// unprovable-absence unavailable.
		eventsTruncated := r.URL.Query().Get("limit") != "200"
		resp := ogenclient.ExecutionHistoryResponse{
			Rows: []ogenclient.ExecutionHistoryProjection{row},
			Window: ogenclient.ExecutionHistoryWindow{
				Tier1Window:     "24h",
				Tier2Window:     "2160h",
				EffectiveWindow: "2160h",
				Applied:         true,
				EventsTruncated: eventsTruncated,
				Since:           ogenclient.NewOptDateTime(since),
				Until:           ogenclient.NewOptDateTime(until),
			},
		}
		encoder := &jx.Encoder{}
		resp.Encode(encoder)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoder.Bytes())
	}))
	return srv, &lastQueries
}

func executionHistoryRouterParams(dsServerURL string) routerBuildParams {
	params := testRouterBuildParams(&dualToolConsoleAuthorizer{})
	params.HDeps.Cfg = &config.Config{}
	params.HDeps.Cfg.Session.Namespace = execTestNamespace
	ogenDS, err := ds.NewOgenClient(ds.OgenClientConfig{BaseURL: dsServerURL})
	Expect(err).NotTo(HaveOccurred())
	params.HDeps.Backends.DSClient = ogenDS
	params.AuthMiddleware = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
		})
	}
	return params
}

// IT-AF-2833-WIRING: the #2833 Console execution-history sibling routes are
// wired into the production router construction (buildRouterConfig — the
// same entry point run() calls) and serve real reconstruction rows through
// the full production chain: router middleware -> dispatch -> service ->
// ds.OgenClient -> DS wire contract (BR-API-021, BR-AUDIT-005 v2.0,
// BR-CRD-001 wiring manifest, AC-6).
var _ = Describe("BR-API-021/BR-AUDIT-005: Console execution-history production wiring (Issue #2833 Milestone C)", func() {
	It("IT-AF-2833-WIRING-ROUTER [BR-CRD-001]: buildRouterConfig registers the history routes and serves the reconstruction through the production ds.OgenClient", func() {
		dsServer, dsQueries := newExecutionHistoryDSServer()
		defer dsServer.Close()

		routerCfg, router, err := buildRouterConfig(executionHistoryRouterParams(dsServer.URL))
		Expect(err).NotTo(HaveOccurred())
		Expect(routerCfg.ConsoleExecutionHistoryHandler).NotTo(BeNil(), "the history routes must be wired into the production router config")

		By("List: reconstructed row served with provenance, markers and the echoed window")
		listRecorder := httptest.NewRecorder()
		router.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/execution-history", http.NoBody))
		Expect(listRecorder.Code).To(Equal(http.StatusOK))
		listBody := listRecorder.Body.String()
		Expect(listBody).To(ContainSubstring(`"source":"workflow-execution-history"`))
		Expect(listBody).To(ContainSubstring(`"id":"we-wired"`))
		Expect(listBody).To(ContainSubstring("current_spec_hash: requires live assessment"))
		Expect(listBody).To(ContainSubstring(`"effective_window":"2160h"`))
		Expect(listBody).To(ContainSubstring(`"applied":true`))
		Expect(listBody).To(ContainSubstring(`"events_truncated":true`), "the #2833 R1 retrieval-cap signal rides the AF window echo (AU-11)")

		By("Exact: the reconstruction resolves by id with the row-qualified effectiveness score on the wire (#2842)")
		getRecorder := httptest.NewRecorder()
		router.ServeHTTP(getRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/execution-history/we-wired", http.NoBody))
		Expect(getRecorder.Code).To(Equal(http.StatusOK))
		getBody := getRecorder.Body.String()
		Expect(getBody).To(ContainSubstring(`"execution_id":"we-wired"`))
		Expect(getBody).To(ContainSubstring(`"phase":"Completed"`))
		Expect(getBody).To(ContainSubstring(`"effectiveness":{"score":0.815,"assessment_status":"Full"`),
			"the row-qualified score reaches the Console wire end to end")
		Expect(getBody).NotTo(ContainSubstring("effectiveness:"), "no absence marker coexists with the attached score")

		By("Scoped exact read: the qualified row address reaches the keyed DS query (C5-L4/L5 wiring)")
		scopedRecorder := httptest.NewRecorder()
		router.ServeHTTP(scopedRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/execution-history/we-wired?correlationId=rr-wired", http.NoBody))
		Expect(scopedRecorder.Code).To(Equal(http.StatusOK))
		Expect(scopedRecorder.Body.String()).To(ContainSubstring(`"execution_id":"we-wired"`))
		Expect(*dsQueries).To(ContainElement(ContainSubstring("executionId=we-wired")),
			"the #2842 keyed param flows through the production dispatch into the DS query")
		Expect(*dsQueries).To(ContainElement(ContainSubstring("correlationId=rr-wired")),
			"the correlation scope flows through the production dispatch into the keyed DS query")

		By("An unsupported query parameter on the exact read is rejected 400 (closed parameter set)")
		rejectedRecorder := httptest.NewRecorder()
		router.ServeHTTP(rejectedRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/execution-history/we-wired?unexpected=1", http.NoBody))
		Expect(rejectedRecorder.Code).To(Equal(http.StatusBadRequest))

		By("Not-found fails closed through the production dispatch")
		goneRecorder := httptest.NewRecorder()
		router.ServeHTTP(goneRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/execution-history/we-gone", http.NoBody))
		Expect(goneRecorder.Code).To(Equal(http.StatusNotFound))
		Expect(goneRecorder.Body.String()).To(ContainSubstring(`"state":"not_found"`))
	})

	It("IT-AF-2833-WIRING-NILDS [BR-CRD-001]: a DS-less deployment keeps the history routes registered and fails closed unavailable", func() {
		params := testRouterBuildParams(&dualToolConsoleAuthorizer{})
		params.HDeps.Cfg = &config.Config{}
		params.HDeps.Cfg.Session.Namespace = execTestNamespace
		params.HDeps.Backends.DSClient = nil
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
			})
		}
		routerCfg, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())
		Expect(routerCfg.ConsoleExecutionHistoryHandler).NotTo(BeNil(), "nil-DS is a valid construction — the routes stay registered")

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/execution-history", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(recorder.Body.String()).To(ContainSubstring(`"state":"unavailable"`))
	})

	It("IT-AF-2833-WIRING-LIVEROUTES [BR-CRD-001]: the live execution routes keep their own wiring, dispatch and source const (no behavior change)", func() {
		dsServer, _ := newExecutionHistoryDSServer()
		defer dsServer.Close()
		params := executionHistoryRouterParams(dsServer.URL)
		// Wire the K8s CRD source for the live family so the dispatcher's
		// live-verification branch is exercised end to end: the live chain
		// resolves the exact fixture chain and serves the LIVE source
		// const through the SAME three-segment dispatcher registration
		// that carries the history siblings (#2833 review round 1, MINOR 4 —
		// the router change is this commit's riskiest surface).
		execution, rr, ea := execWiringFixture()
		client := crfakebuilder.NewClientBuilder().WithScheme(execWiringScheme()).WithObjects(execution, rr, ea).Build()
		params.HDeps.Backends.k8sPolicyClient = client
		buildExecutionReadDeps(params.HDeps.Backends, logr.Discard())
		Expect(params.HDeps.Backends.ExecutionHistorySource).NotTo(BeNil())

		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		By("Live verification dispatch through the shared dispatcher")
		verificationRecorder := httptest.NewRecorder()
		router.ServeHTTP(verificationRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/executions/we-wired/verification", http.NoBody))
		Expect(verificationRecorder.Code).To(Equal(http.StatusOK))
		verificationBody := verificationRecorder.Body.String()
		Expect(verificationBody).To(ContainSubstring(`"source":"workflow-execution"`), "the live verification read keeps the live source const")
		Expect(verificationBody).To(ContainSubstring(`"execution_id":"we-wired"`))

		By("The live list keeps its own fail-closed state with the LIVE source const")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/executions", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		listBody := recorder.Body.String()
		Expect(listBody).To(ContainSubstring(`"source":"workflow-execution"`))
		Expect(listBody).To(ContainSubstring(`"id":"we-wired"`))

		By("The history exact route keeps serving the reconstruction (its literal pattern wins over the live wildcard patterns)")
		nameRecorder := httptest.NewRecorder()
		router.ServeHTTP(nameRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/execution-history/we-wired", http.NoBody))
		Expect(nameRecorder.Code).To(Equal(http.StatusOK))
		Expect(nameRecorder.Body.String()).To(ContainSubstring(`"source":"workflow-execution-history"`))
	})
})
