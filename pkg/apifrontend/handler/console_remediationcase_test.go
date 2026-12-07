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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/remediationcase"
)

// ─── Handler-test doubles (narrow, local to this file) ──────────────────────

type rcRequestStub struct {
	requests []rrv1alpha1.RemediationRequest
}

func (s *rcRequestStub) ListRequests(_ context.Context, _ string) ([]rrv1alpha1.RemediationRequest, error) {
	return s.requests, nil
}

func (s *rcRequestStub) GetRequest(_ context.Context, _, name string) (*rrv1alpha1.RemediationRequest, error) {
	for i := range s.requests {
		if s.requests[i].Name == name {
			return &s.requests[i], nil
		}
	}
	return nil, nil
}

type rcSessionStub struct {
	sessions []isv1alpha1.InvestigationSession
}

func (s *rcSessionStub) ListSessions(_ context.Context, _, _ string) ([]isv1alpha1.InvestigationSession, error) {
	return s.sessions, nil
}
func (s *rcSessionStub) Ready(_ context.Context) bool { return true }

type rcAuditStub struct {
	page ds.CorrelationAuditPage
}

func (s *rcAuditStub) QueryCorrelationAuditEvents(_ context.Context, _ ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
	return s.page, nil
}

func rcRR(name string) *rrv1alpha1.RemediationRequest {
	return &rrv1alpha1.RemediationRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubernaut-system", UID: types.UID("rr-uid-" + name)},
		Spec: rrv1alpha1.RemediationRequestSpec{
			SignalName:     "HighMemoryUsage",
			Severity:       "critical",
			SignalType:     "alert",
			TargetType:     "kubernetes",
			TargetResource: rrv1alpha1.ResourceIdentifier{Kind: "Deployment", Name: "web-frontend", Namespace: "default"},
			FiringTime:     metav1.Time{Time: time.Now().UTC()},
			ReceivedTime:   metav1.Time{Time: time.Now().UTC()},
		},
		Status: rrv1alpha1.RemediationRequestStatus{OverallPhase: rrv1alpha1.PhaseExecuting},
	}
}

func rcSession(rr *rrv1alpha1.RemediationRequest, name string, phase isv1alpha1.SessionPhase) *isv1alpha1.InvestigationSession {
	return &isv1alpha1.InvestigationSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "kubernaut-system",
			UID:       types.UID("is-uid-" + name),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubernaut.ai/v1alpha1",
				Kind:       "RemediationRequest",
				Name:       rr.Name,
				UID:        rr.UID,
			}},
		},
		Spec: isv1alpha1.InvestigationSessionSpec{
			RemediationRequestRef: isv1alpha1.ObjectRef{Name: rr.Name, Namespace: rr.Namespace},
			UserIdentity:          isv1alpha1.SessionUser{Username: "alice"},
		},
		Status: isv1alpha1.InvestigationSessionStatus{Phase: phase, LeaseHolder: "lease-holder"},
	}
}

func newRemediationCaseHandler(authorizer *clusterAuthorizerStub, requests []rrv1alpha1.RemediationRequest, sessions []isv1alpha1.InvestigationSession, auditor *clusterAuditRecorder) http.Handler {
	svc, err := remediationcase.NewService(remediationcase.Dependencies{
		Requests:   &rcRequestStub{requests: requests},
		Sessions:   &rcSessionStub{sessions: sessions},
		Audit:      &rcAuditStub{page: ds.CorrelationAuditPage{PaginationKnown: true}},
		Authorizer: authorizer,
		Auditor:    auditor,
		Logger:     logr.Discard(),
		Namespace:  "kubernaut-system",
	})
	Expect(err).NotTo(HaveOccurred())
	return handler.NewConsoleRemediationCaseHandler(svc, logr.Discard())
}

// rcMux routes requests through a pattern mux so {rrID} path values are
// populated exactly as the production router does.
func rcMux(handler http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/console/remediation-cases", handler)
	mux.Handle("GET /api/v1/console/remediation-cases/{rrID}", handler)
	mux.Handle("GET /api/v1/console/remediation-cases/{rrID}/workspace", handler)
	return mux
}

func rcGet(handler http.Handler, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
	req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

var _ = Describe("BR-API-021: Console remediation-case dispatch (Issue #2757)", func() {
	var auditor *clusterAuditRecorder

	BeforeEach(func() {
		auditor = &clusterAuditRecorder{}
	})

	It("IT-AF-2757-ROUTER-LIST [BR-CRD-001]: serves the filtered, paged list projection for an authorized caller", func() {
		requests := []rrv1alpha1.RemediationRequest{*rcRR("rr-alpha"), *rcRR("rr-beta")}
		response := rcGet(rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: true}, requests, nil, auditor)), "/api/v1/console/remediation-cases?limit=1")
		Expect(response.Code).To(Equal(http.StatusOK))
		var page struct {
			State  string `json:"state"`
			Source string `json:"source"`
			Cases  []struct {
				ID string `json:"id"`
			} `json:"cases"`
			Paging struct {
				HasMore    bool   `json:"has_more"`
				NextCursor string `json:"next_cursor"`
			} `json:"paging"`
		}
		Expect(json.Unmarshal(response.Body.Bytes(), &page)).To(Succeed())
		Expect(page.State).To(Equal("success"))
		Expect(page.Source).To(Equal("remediation-request"))
		Expect(page.Cases).To(HaveLen(1))
		Expect(page.Paging.HasMore).To(BeTrue())
		Expect(page.Paging.NextCursor).To(Equal("v1:1"))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleRemediationCaseListRead))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("success"))
	})

	It("IT-AF-2757-ROUTER-LIST [SI-10]: rejects unknown and malformed list query parameters", func() {
		handlerHTTP := rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: true}, nil, nil, auditor))
		for _, query := range []string{"?cluster_id=prod-east", "?phase=everything", "?limit=0", "?limit=9999", "?limit=", "?cursor=bogus", "?phase=Executing&phase=Failed",
			"?phase=", "?kind=", "?name=", "?cursor="} {
			response := rcGet(handlerHTTP, "/api/v1/console/remediation-cases"+query)
			Expect(response.Code).To(Equal(http.StatusBadRequest), "query %s must be rejected", query)
			Expect(response.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		}
		Expect(auditor.events).To(HaveLen(11))
		for _, event := range auditor.events {
			Expect(event.Detail["result_state"]).To(Equal("unavailable"))
		}

		By("An absent limit still selects the default (distinct from an explicit empty one)")
		defaulted := rcGet(handlerHTTP, "/api/v1/console/remediation-cases")
		Expect(defaulted.Code).To(Equal(http.StatusOK))
		var page struct {
			Paging struct {
				Limit int `json:"limit"`
			} `json:"paging"`
		}
		Expect(json.Unmarshal(defaulted.Body.Bytes(), &page)).To(Succeed())
		Expect(page.Paging.Limit).To(Equal(remediationcase.DefaultLimit))
	})

	It("IT-AF-2757-ROUTER-CASE [BR-CRD-001]: serves the exact typed case read and rejects its query parameters", func() {
		requests := []rrv1alpha1.RemediationRequest{*rcRR("rr-alpha")}
		handlerHTTP := rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: true}, requests, nil, auditor))

		response := rcGet(handlerHTTP, "/api/v1/console/remediation-cases/rr-alpha")
		Expect(response.Code).To(Equal(http.StatusOK))
		var detail struct {
			State string `json:"state"`
			Case  struct {
				ID string `json:"id"`
			} `json:"case"`
		}
		Expect(json.Unmarshal(response.Body.Bytes(), &detail)).To(Succeed())
		Expect(detail.State).To(Equal("success"))
		Expect(detail.Case.ID).To(Equal("rr-alpha"))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleRemediationCaseGetRead))

		rejected := rcGet(handlerHTTP, "/api/v1/console/remediation-cases/rr-alpha?verbose=true")
		Expect(rejected.Code).To(Equal(http.StatusBadRequest))
	})

	It("IT-AF-2757-ROUTER-WS [BR-CRD-001, AC-6]: serves the verified workspace relationship and rejects its query parameters", func() {
		rr := rcRR("rr-alpha")
		sessions := []isv1alpha1.InvestigationSession{*rcSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive)}
		handlerHTTP := rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: true}, []rrv1alpha1.RemediationRequest{*rr}, sessions, auditor))

		response := rcGet(handlerHTTP, "/api/v1/console/remediation-cases/rr-alpha/workspace")
		Expect(response.Code).To(Equal(http.StatusOK))
		var detail struct {
			State        string `json:"state"`
			RRID         string `json:"rr_id"`
			Verification struct {
				Outcome string `json:"outcome"`
			} `json:"verification"`
			Workspace *struct {
				SessionName string `json:"session_name"`
				Phase       string `json:"phase"`
			} `json:"workspace"`
		}
		Expect(json.Unmarshal(response.Body.Bytes(), &detail)).To(Succeed())
		Expect(detail.State).To(Equal("success"))
		Expect(detail.RRID).To(Equal("rr-alpha"))
		Expect(detail.Verification.Outcome).To(Equal("verified"))
		Expect(detail.Workspace).NotTo(BeNil())
		Expect(detail.Workspace.SessionName).To(Equal("is-rr-alpha"))
		Expect(detail.Workspace.Phase).To(Equal("Active"))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleRemediationCaseWorkspaceRead))

		rejected := rcGet(handlerHTTP, "/api/v1/console/remediation-cases/rr-alpha/workspace?phase=Active")
		Expect(rejected.Code).To(Equal(http.StatusBadRequest))
	})

	It("IT-AF-2757-ROUTER-NEGFORGED [BR-CRD-001, AC-6]: forged rr_id / cross-case substitution attempts fail closed, never another case's data", func() {
		requests := []rrv1alpha1.RemediationRequest{*rcRR("rr-alpha")}
		handlerHTTP := rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: true}, requests, nil, auditor))

		By("An uppercase rr_id is a malformed reference (400)")
		uppercase := rcGet(handlerHTTP, "/api/v1/console/remediation-cases/rr-Beta")
		Expect(uppercase.Code).To(Equal(http.StatusBadRequest))
		Expect(uppercase.Body.String()).NotTo(ContainSubstring(`"rr-alpha"`))

		By("An encoded path separator is a malformed reference (400)")
		encoded := rcGet(handlerHTTP, "/api/v1/console/remediation-cases/rr-alpha%2Fworkspace")
		Expect(encoded.Code).To(Equal(http.StatusBadRequest))
		Expect(encoded.Body.String()).NotTo(ContainSubstring(`"rr-alpha"`))

		By("An unknown rr_id on the workspace route fails closed not_found (404)")
		unknown := rcGet(handlerHTTP, "/api/v1/console/remediation-cases/rr-unknown/workspace")
		Expect(unknown.Code).To(Equal(http.StatusNotFound))
		Expect(unknown.Body.String()).To(ContainSubstring(`"state":"not_found"`))
		Expect(unknown.Body.String()).NotTo(ContainSubstring(`"rr-alpha"`), "no other case's data may leak")
	})

	It("IT-AF-2757-ROUTER-CASE [SI-10, #2763 review]: a case literally named \"workspace\" dispatches to the case read, not the workspace route", func() {
		requests := []rrv1alpha1.RemediationRequest{*rcRR("workspace")}
		handlerHTTP := rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: true}, requests, nil, auditor))

		response := rcGet(handlerHTTP, "/api/v1/console/remediation-cases/workspace")
		Expect(response.Code).To(Equal(http.StatusOK))
		var detail struct {
			State string `json:"state"`
			Case  struct {
				ID string `json:"id"`
			} `json:"case"`
		}
		Expect(json.Unmarshal(response.Body.Bytes(), &detail)).To(Succeed())
		Expect(detail.State).To(Equal("success"))
		Expect(detail.Case.ID).To(Equal("workspace"), "the exact case read must win over the workspace-route suffix")
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleRemediationCaseGetRead), "the audit trail must record a case read, not a workspace read")

		By("The real workspace route still dispatches")
		workspace := rcGet(handlerHTTP, "/api/v1/console/remediation-cases/workspace/workspace")
		Expect(workspace.Code).To(Equal(http.StatusOK))
		Expect(workspace.Body.String()).To(ContainSubstring(`"rr_id":"workspace"`))
	})

	It("returns 401 problem+json before any projection when unauthenticated", func() {
		handlerHTTP := newRemediationCaseHandler(&clusterAuthorizerStub{allow: true}, nil, nil, auditor)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/console/remediation-cases", http.NoBody)
		recorder := httptest.NewRecorder()
		handlerHTTP.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusUnauthorized))
		Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		Expect(auditor.events).To(BeEmpty())
	})

	It("returns a typed 403 forbidden envelope when the capability is denied (AC-6)", func() {
		handlerHTTP := rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: false}, nil, nil, auditor))
		for _, path := range []string{
			"/api/v1/console/remediation-cases",
			"/api/v1/console/remediation-cases/rr-alpha",
			"/api/v1/console/remediation-cases/rr-alpha/workspace",
		} {
			response := rcGet(handlerHTTP, path)
			Expect(response.Code).To(Equal(http.StatusForbidden), path)
			Expect(response.Body.String()).To(ContainSubstring(`"state":"forbidden"`))
		}
		Expect(auditor.events).To(HaveLen(3))
		for _, event := range auditor.events {
			Expect(event.Detail["result_state"]).To(Equal("forbidden"))
		}
	})

	It("returns a typed 503 unavailable envelope when the request source is unwired", func() {
		svc, err := remediationcase.NewService(remediationcase.Dependencies{
			Authorizer: &clusterAuthorizerStub{allow: true},
			Auditor:    auditor,
			Logger:     logr.Discard(),
			Namespace:  "kubernaut-system",
		})
		Expect(err).NotTo(HaveOccurred())
		response := rcGet(rcMux(handler.NewConsoleRemediationCaseHandler(svc, logr.Discard())), "/api/v1/console/remediation-cases")
		Expect(response.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(response.Body.String()).To(ContainSubstring(`"state":"unavailable"`))
		Expect(response.Body.String()).NotTo(ContainSubstring(`"cases"`))
	})
})

var _ = Describe("BR-API-021: Console remediation-case router wiring", func() {
	It("IT-AF-2757-ROUTER [BR-API-021]: registers all three routes in the authenticated middleware tier", func() {
		consoleHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		router, err := handler.NewRouter(handler.RouterConfig{
			MetricsRegistry: metrics.NewRegistry(),
			A2AHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			MCPHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			PublicRoutes: handler.PublicRouteConfig{
				AgentCardHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				BackendContract:  handler.BackendContractConfig{Incarnation: testBackendIncarnation},
			},
			AuthMiddleware:                func(next http.Handler) http.Handler { return next },
			ReadyChecker:                  func() bool { return true },
			ConsoleRemediationCaseHandler: consoleHandler,
		})
		Expect(err).NotTo(HaveOccurred())

		for _, path := range []string{
			"/api/v1/console/remediation-cases",
			"/api/v1/console/remediation-cases/rr-alpha",
			"/api/v1/console/remediation-cases/rr-alpha/workspace",
		} {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, http.NoBody))
			Expect(recorder.Code).To(Equal(http.StatusNoContent), "route %s should dispatch", path)
		}
	})

	It("IT-AF-2757-ROUTER [BR-API-021]: keeps the remediation-case routes behind the configured authentication middleware", func() {
		// The middleware rejects WITHOUT calling next, so a route that
		// bypassed the chain would reach the projection handler and trip
		// the counter — a pass-through middleware could not detect an
		// auth bypass on the exact routes (#2763 round-3 finding 7).
		projectionReached := 0
		consoleHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			projectionReached++
			w.WriteHeader(http.StatusOK)
		})
		router, err := handler.NewRouter(handler.RouterConfig{
			MetricsRegistry: metrics.NewRegistry(),
			A2AHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			MCPHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			PublicRoutes: handler.PublicRouteConfig{
				AgentCardHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				BackendContract:  handler.BackendContractConfig{Incarnation: testBackendIncarnation},
			},
			AuthMiddleware: func(http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusUnauthorized)
				})
			},
			ReadyChecker:                  func() bool { return true },
			ConsoleRemediationCaseHandler: consoleHandler,
		})
		Expect(err).NotTo(HaveOccurred())

		for _, path := range []string{
			"/api/v1/console/remediation-cases",
			"/api/v1/console/remediation-cases/rr-alpha",
			"/api/v1/console/remediation-cases/rr-alpha/workspace",
		} {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, http.NoBody))
			Expect(recorder.Code).To(Equal(http.StatusUnauthorized), "the auth middleware must gate %s", path)
		}
		Expect(projectionReached).To(Equal(0), "no remediation-case route may reach the projection handler without passing the auth chain")
	})
})
