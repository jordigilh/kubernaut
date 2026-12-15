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

package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
)

// ─── #2833 history dispatch test doubles ─────────────────────────────────────

// erHistoryAuthorizerStub allows only the capabilities in the allowlist,
// recording every checked capability so the deny-by-default contract can
// be proven (ASVS V4.1: a live capability grant must not open a history
// route).
type erHistoryAuthorizerStub struct {
	allowlist map[string]bool
	checked   []string
}

func (a *erHistoryAuthorizerStub) Check(_ context.Context, _ string, _ []string, capability string) (bool, error) {
	a.checked = append(a.checked, capability)
	return a.allowlist[capability], nil
}

// erHistorySourceStub doubles the DS reconstruction seam.
type erHistorySourceStub struct {
	pages   []ds.ExecutionHistoryPage
	err     error
	queries []ds.ExecutionHistoryQuery
}

func (s *erHistorySourceStub) ListExecutionHistory(_ context.Context, opts ds.ExecutionHistoryQuery) (ds.ExecutionHistoryPage, error) {
	s.queries = append(s.queries, opts)
	if s.err != nil {
		return ds.ExecutionHistoryPage{}, s.err
	}
	expected := ""
	for i := range s.pages {
		if opts.Cursor == expected {
			return s.pages[i], nil
		}
		if s.pages[i].NextCursor == "" {
			break
		}
		expected = s.pages[i].NextCursor
	}
	return ds.ExecutionHistoryPage{Rows: []ds.ExecutionHistoryRow{}}, nil
}

func erHistoryRowFixture() ds.ExecutionHistoryRow {
	name := "we-alpha"
	observedAt := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	wasExecutionFailure := true
	return ds.ExecutionHistoryRow{
		Source:          "audit-reconstruction",
		ObservedAt:      observedAt,
		CorrelationID:   "rr-" + name,
		ExecutionName:   name,
		Namespace:       "kubernaut-system",
		WorkflowID:      "e68cd334-be72-507b-bb81-4ac21dd7bc01",
		WorkflowVersion: "1.0.7",
		WorkflowName:    "restart-unhealthy-pods",
		TargetResource:  "default/apps/v1/Deployment/web",
		LatestPhase:     "Completed",
		CreatedAt:       &observedAt,
		Failure: &ds.ExecutionHistoryFailureRecord{
			Reason:              "TaskFailed",
			WasExecutionFailure: &wasExecutionFailure,
		},
		MissingFields: []ds.ExecutionHistoryMissingDimension{
			{Dimension: "current_spec_hash", Reason: "requires live assessment"},
		},
		Completeness: "partial",
	}
}

func erHistoryWindowFixture() ds.ExecutionHistoryWindow {
	since := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	return ds.ExecutionHistoryWindow{
		Tier1Window:     "24h",
		Tier2Window:     "2160h",
		EffectiveWindow: "2160h",
		Applied:         true,
		EventsTruncated: true,
		Since:           &since,
		Until:           &until,
	}
}

func newExecutionHistoryHandler(authorizer *erHistoryAuthorizerStub, auditor *clusterAuditRecorder, history executionread.ExecutionHistorySource, effectiveness executionread.EffectivenessSource) http.Handler {
	svc, err := executionread.NewService(executionread.Dependencies{
		ExecutionHistory: history,
		Effectiveness:    effectiveness,
		Authorizer:       authorizer,
		Auditor:          auditor,
		Logger:           logr.Discard(),
		Namespace:        "kubernaut-system",
	})
	Expect(err).NotTo(HaveOccurred())
	return handler.NewConsoleExecutionHistoryHandler(svc, logr.Discard())
}

func allHistoryCapabilities() *erHistoryAuthorizerStub {
	return &erHistoryAuthorizerStub{allowlist: map[string]bool{
		executionread.HistoryListCapability: true,
		executionread.HistoryGetCapability:  true,
	}}
}

// liveOnlyHistoryAuthorizer grants ONLY the live execution capabilities —
// the ratified negative case: live grants must not open history routes.
func liveOnlyHistoryAuthorizer() *erHistoryAuthorizerStub {
	return &erHistoryAuthorizerStub{allowlist: map[string]bool{
		executionread.ListCapability: true,
		executionread.GetCapability:  true,
	}}
}

// erHistoryMux routes requests through a pattern mux mirroring the
// production registration (literal /history patterns over the live
// family's {executionID} wildcard).
func erHistoryMux(handler http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/console/execution-history", handler)
	mux.Handle("GET /api/v1/console/execution-history/{executionID}", handler)
	return mux
}

// ─── IT-AF-2833: Console execution-history dispatch ─────────────────────────

var _ = Describe("BR-API-021/BR-AUDIT-005: Console execution-history dispatch (Issue #2833 Milestone C)", func() {
	var auditor *clusterAuditRecorder

	BeforeEach(func() {
		auditor = &clusterAuditRecorder{}
	})

	It("IT-AF-2833-101 [BR-AUTH-001]: an unauthenticated request is rejected 401 with one problem+json and no audit event", func() {
		handlerHTTP := newExecutionHistoryHandler(allHistoryCapabilities(), auditor, &erHistorySourceStub{}, nil)
		recorder := httptest.NewRecorder()
		erHistoryMux(handlerHTTP).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/execution-history", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusUnauthorized))
		Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		Expect(auditor.events).To(BeEmpty())
	})

	It("IT-AF-2833-102 [AC-6, ASVS V4.1]: a caller holding only the LIVE execution capabilities is denied 403 on both history routes (deny-by-default)", func() {
		authorizer := liveOnlyHistoryAuthorizer()
		source := &erHistorySourceStub{pages: []ds.ExecutionHistoryPage{{
			Rows:   []ds.ExecutionHistoryRow{erHistoryRowFixture()},
			Window: erHistoryWindowFixture(),
		}}}
		handlerHTTP := newExecutionHistoryHandler(authorizer, auditor, source, nil)
		mux := erHistoryMux(handlerHTTP)

		list := erGet(mux, "/api/v1/console/execution-history")
		Expect(list.Code).To(Equal(http.StatusForbidden))
		Expect(erBody(list)).To(HaveKeyWithValue("state", "forbidden"))

		get := erGet(mux, "/api/v1/console/execution-history/we-alpha")
		Expect(get.Code).To(Equal(http.StatusForbidden))

		Expect(authorizer.checked).To(ConsistOf(executionread.HistoryListCapability, executionread.HistoryGetCapability),
			"the history routes must check the history capabilities, and only those")
		Expect(source.queries).To(BeEmpty(), "a denied caller must never reach the DS reconstruction")
		Expect(auditor.events).To(HaveLen(2))
		for _, event := range auditor.events {
			Expect(event.Detail["result_state"]).To(Equal("forbidden"))
			Expect(event.Type).To(BeElementOf(audit.EventConsoleExecutionHistoryListRead, audit.EventConsoleExecutionHistoryGetRead),
				"the failure is audited under the DISTINCT history event types, never the live ones")
		}
	})

	It("IT-AF-2833-103 [BR-AUDIT-005, CC7.2]: the list route serves reconstructed rows with provenance, markers and the echoed window", func() {
		source := &erHistorySourceStub{pages: []ds.ExecutionHistoryPage{{
			Rows:   []ds.ExecutionHistoryRow{erHistoryRowFixture()},
			Window: erHistoryWindowFixture(),
		}}}
		mux := erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), auditor, source, nil))

		response := erGet(mux, "/api/v1/console/execution-history")
		Expect(response.Code).To(Equal(http.StatusOK))
		body := erBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("source", "workflow-execution-history"))
		Expect(body).To(HaveKeyWithValue("completeness", "partial"))
		rows, ok := body["executions"].([]any)
		Expect(ok).To(BeTrue())
		Expect(rows).To(HaveLen(1))
		row := rows[0].(map[string]any)
		Expect(row).To(HaveKeyWithValue("id", "we-alpha"))
		markers, ok := row["missing_fields"].([]any)
		Expect(ok).To(BeTrue())
		Expect(markers).To(ContainElement(ContainSubstring("current_spec_hash")))
		window := body["window"].(map[string]any)
		Expect(window).To(HaveKeyWithValue("applied", true))
		Expect(window).To(HaveKeyWithValue("effective_window", "2160h"))
		Expect(window).To(HaveKeyWithValue("events_truncated", true), "AU-11: the DS retrieval-cap signal is propagated")
		Expect(window).To(HaveKey("since"), "AU-11: the applied bounds are echoed")
	})

	It("IT-AF-2833-104 [SI-10]: the list route enforces the closed query-parameter set", func() {
		mux := erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), auditor, &erHistorySourceStub{}, nil))
		Expect(erGet(mux, "/api/v1/console/execution-history?phase=Completed").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/execution-history?tier1Window=banana").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/execution-history?limit=0").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/execution-history?limit=201").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/execution-history?tier1Window=3000h").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/execution-history?cursor=%21%21").Code).To(Equal(http.StatusBadRequest))
		// C7 (CodeRabbit console_executionhistory.go:214): presence decides —
		// an explicitly supplied zero window is malformed, never "use the
		// default" (which would silently widen a 0s lookback to 90 days).
		Expect(erGet(mux, "/api/v1/console/execution-history?tier1Window=0s").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/execution-history?tier2Window=0s").Code).To(Equal(http.StatusBadRequest))
		// A legal pair still passes the parse layer (the service validation
		// owns the tier-relationship rule).
		Expect(erGet(mux, "/api/v1/console/execution-history?tier1Window=30m&tier2Window=1h").Code).To(Equal(http.StatusOK))
	})

	It("IT-AF-2833-105 [SI-10]: a supplied-empty filter value is a malformed request, not an omitted filter", func() {
		mux := erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), auditor, &erHistorySourceStub{}, nil))
		for _, target := range []string{
			"/api/v1/console/execution-history?correlationId=",
			"/api/v1/console/execution-history?clusterId=",
			"/api/v1/console/execution-history?cursor=",
		} {
			response := erGet(mux, target)
			Expect(response.Code).To(Equal(http.StatusBadRequest), target)
			Expect(response.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		}
	})

	It("IT-AF-2833-106 [BR-AUDIT-005, #2842]: the exact route serves the reconstruction with the row-qualified effectiveness dimension and rejects any query parameter", func() {
		score := 0.815
		computedAt := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		row := erHistoryRowFixture()
		// #2842: the row-qualified score rides the DS row; a stub without
		// it exercises the AF defense-in-depth marker instead.
		row.Verification = &ds.ExecutionHistoryVerification{
			Effectiveness: &ds.ExecutionHistoryEffectiveness{
				Score:            &score,
				AssessmentStatus: "Full",
				ComputedAt:       computedAt,
			},
		}
		source := &erHistorySourceStub{pages: []ds.ExecutionHistoryPage{{
			Rows:   []ds.ExecutionHistoryRow{row},
			Window: erHistoryWindowFixture(),
		}}}
		mux := erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), auditor, source, nil))

		response := erGet(mux, "/api/v1/console/execution-history/we-alpha")
		Expect(response.Code).To(Equal(http.StatusOK))
		body := erBody(response)
		Expect(body).To(HaveKeyWithValue("execution_id", "we-alpha"))
		execution, ok := body["execution"].(map[string]any)
		Expect(ok).To(BeTrue())

		By("The row-qualified score is served on the verification dimension (F3/F4 seam closed by #2842)")
		verification := execution["verification"].(map[string]any)
		effectiveness := verification["effectiveness"].(map[string]any)
		Expect(effectiveness).To(HaveKeyWithValue("assessment_status", "Full"))
		Expect(effectiveness["score"]).To(Equal(0.815))
		for _, marker := range execution["missing_fields"].([]any) {
			Expect(marker.(string)).NotTo(HavePrefix("effectiveness:"),
				"an attached score never coexists with an absence marker")
		}

		By("A stub row WITHOUT the score keeps the explicit absence marker (defense-in-depth)")
		bareSource := &erHistorySourceStub{pages: []ds.ExecutionHistoryPage{{
			Rows:   []ds.ExecutionHistoryRow{erHistoryRowFixture()},
			Window: erHistoryWindowFixture(),
		}}}
		bareMux := erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), auditor, bareSource, nil))
		bare := erBody(erGet(bareMux, "/api/v1/console/execution-history/we-alpha"))
		bareExecution := bare["execution"].(map[string]any)
		Expect(bareExecution["missing_fields"]).To(ContainElement(
			ContainSubstring("effectiveness: no cluster-qualified effectiveness score was reconstructed")),
			"a row without a score carries the explicit absence marker")

		Expect(erGet(mux, "/api/v1/console/execution-history/we-alpha?x=1").Code).To(Equal(http.StatusBadRequest))

		By("C6: a supplied scope key with duplicate values is ambiguous input — 400, mirroring the list route")
		Expect(erGet(mux, "/api/v1/console/execution-history/we-alpha?correlationId=a&correlationId=b").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/execution-history/we-alpha?clusterId=c1&clusterId=c2").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/execution-history/we-alpha?namespace=n1&namespace=n2").Code).To(Equal(http.StatusBadRequest))

		By("A non-truncated window keeps the exact-identity not_found; a truncated window fails closed unavailable (CR-F7)")
		cleanWindow := erHistoryWindowFixture()
		cleanWindow.EventsTruncated = false
		cleanSource := &erHistorySourceStub{pages: []ds.ExecutionHistoryPage{{
			Rows:   []ds.ExecutionHistoryRow{erHistoryRowFixture()},
			Window: cleanWindow,
		}}}
		cleanMux := erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), auditor, cleanSource, nil))
		Expect(erGet(cleanMux, "/api/v1/console/execution-history/we-gone").Code).To(Equal(http.StatusNotFound))
		notFound := erBody(erGet(cleanMux, "/api/v1/console/execution-history/we-gone"))
		Expect(notFound).To(HaveKeyWithValue("state", "not_found"))

		truncatedGone := erGet(mux, "/api/v1/console/execution-history/we-gone")
		Expect(truncatedGone.Code).To(Equal(http.StatusServiceUnavailable),
			"a truncated scan cannot prove absence — unavailable, never a fabricated 404")
	})

	It("IT-AF-2833-107 [BR-AUDIT-005]: a contradictory-chain reconstruction is served as an explicit row error with state partial (never a best-effort row)", func() {
		row := erHistoryRowFixture()
		row.ErrorCode = "contradictory-events"
		row.ErrorDetail = "workflow.completed and workflow.failed both recorded"
		source := &erHistorySourceStub{pages: []ds.ExecutionHistoryPage{{
			Rows:   []ds.ExecutionHistoryRow{row},
			Window: erHistoryWindowFixture(),
		}}}
		mux := erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), auditor, source, nil))

		response := erGet(mux, "/api/v1/console/execution-history/we-alpha")
		Expect(response.Code).To(Equal(http.StatusOK))
		body := erBody(response)
		Expect(body).To(HaveKeyWithValue("state", "partial"))
		execution := body["execution"].(map[string]any)
		rowError := execution["error"].(map[string]any)
		Expect(rowError).To(HaveKeyWithValue("code", "contradictory-events"))
	})

	It("IT-AF-2833-108 [BR-AUDIT-005]: an unwired DS history source fails every read closed state-only unavailable", func() {
		mux := erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), auditor, nil, nil))
		list := erGet(mux, "/api/v1/console/execution-history")
		Expect(list.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(erBody(list)).To(HaveKeyWithValue("state", "unavailable"))
		get := erGet(mux, "/api/v1/console/execution-history/we-alpha")
		Expect(get.Code).To(Equal(http.StatusServiceUnavailable))
	})
})
