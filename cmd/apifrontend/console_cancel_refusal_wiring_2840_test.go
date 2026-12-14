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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfakebuilder "sigs.k8s.io/controller-runtime/pkg/client/fake"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// #2840: wrong-identity refusal at the #2370 browser-safe console-cancel
// seam. IT-AF-2370-W01 proves the *right* identity reaches KA on the success
// path; this cell proves the refusal path: a different authenticated user
// (user-B) hitting the cancel route for an RR actively driven by user-A is
// rejected by KA's SEC-CRIT-01 active-driver check
// (internal/kubernautagent/mcp/tools/investigate_autonomous.go handleCancel)
// with the session untouched, and the refusal is audited.
//
// Business requirement mapping (matches the issue and the lane's existing
// BR citations):
//   - BR-INTERACTIVE-004/005 — driver ownership / session lifecycle, enforced
//     at the console route seam (the route the console actually calls).
//   - FedRAMP AC-6 (least privilege) — refusal evidence at the seam.
//   - SOC2 CC7.2 — the refusal is auditable and reconstructable by
//     correlation_id (remediation_id).
//   - OWASP ASVS 4.1.x/3.4.x — access control; the holder's identity is
//     never echoed to the rejected caller.
//
// The KA-side refusal semantics themselves (typed session_active emission,
// session release skipped) are proven by the KA suites (UT-KA-SESS-001,
// UT-KA-2370); this wiring cell proves the AF route propagates user-B's
// identity faithfully to that check and maps the typed refusal onto the
// browser-safe HTTP contract without state change.
var _ = Describe("#2840 Console investigation cancellation wrong-identity refusal (console cancel seam)", func() {
	const (
		rr2840Name = "rr-2840-refusal"
		is2840Name = "is-rr-2840-refusal"
	)

	It("IT-AF-2840-W01 [BR-INTERACTIVE-004/005]: a different authenticated user is refused session_active with no state change and audit evidence", func() {
		scheme := rrWiringScheme()

		rr := &rrv1alpha1.RemediationRequest{
			ObjectMeta: metav1.ObjectMeta{Name: rr2840Name, Namespace: consoleCancelWiringNamespace, UID: types.UID("rr-uid-2840")},
			Status:     rrv1alpha1.RemediationRequestStatus{OverallPhase: rrv1alpha1.PhaseExecuting},
		}
		activeSession := &isv1alpha1.InvestigationSession{
			ObjectMeta: metav1.ObjectMeta{
				Name:      is2840Name,
				Namespace: consoleCancelWiringNamespace,
				UID:       types.UID("is-uid-2840"),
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
		// The cancel seam needs client.WithWatch (Backends.k8sTypedClient),
		// so the #2757 rrIndexedSessionClient helper (client.Client) cannot
		// be reused; this mirrors its WithIndex registration verbatim. The
		// status subresource is registered so Status().Update() writes
		// behave as they do against a real apiserver (CodeRabbit #2841):
		// an erroneous finalization attempt must be visible as a phase
		// change, not absorbed by whole-object write semantics.
		typedClient := crfakebuilder.NewClientBuilder().WithScheme(scheme).WithObjects(rr, activeSession).
			WithStatusSubresource(&isv1alpha1.InvestigationSession{}).
			WithIndex(&isv1alpha1.InvestigationSession{}, session.FieldIndexRRName, func(object crclient.Object) []string {
				return []string{object.(*isv1alpha1.InvestigationSession).Spec.RemediationRequestRef.Name}
			}).
			Build()

		// The finalizer seam the production handler uses (#2370 CodeRabbit
		// F4): a real CRDSessionService over the same fake client. If the
		// refusal path finalized anything, the IS phase would move.
		sessionSvc := session.NewCRDSessionService(
			adksession.InMemoryService(),
			typedClient,
			scheme,
			consoleCancelWiringNamespace,
		)

		kaInvocations := 0
		kaClient := &ka.MockMCPClient{
			InvokeActionFn: func(ctx context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
				kaInvocations++
				// The route must propagate user-B's identity to KA's
				// SEC-CRIT-01 check — a dropped or wrong identity here is
				// the finding #2840 exists to catch.
				identity := auth.UserIdentityFromContext(ctx)
				if identity == nil {
					Fail("IT-AF-2840-W01: KA invocation carried no user identity on the refusal path")
				}
				Expect(identity.Username).To(Equal("bob@example.com"),
					"the refused caller's identity must reach KA's active-driver check")
				Expect(identity.Groups).To(ContainElement("sre"),
					"the refused caller's groups must reach KA")
				Expect(args.RRID).To(Equal(rr2840Name))
				Expect(args.Action).To(Equal("cancel"))
				// KA's SEC-CRIT-01 typed refusal: rr actively driven by
				// user-A (alice), caller is user-B (bob). The mock sits
				// at the ka.MCPClient interface — the post-parse seam —
				// so it returns the typed error the pooled client builds
				// from KA's "<code>: <message>" wire format; that
				// parsing is proven separately by UT-AF-2370-017.
				return nil, ka.NewToolError("session_active", "Investigation is being driven by another user (map[driver:alice@example.com])")
			},
		}

		auditor := &collectingAuditor{}
		params := testRouterBuildParams(&allowAllToolAuthorizer{})
		params.HDeps.Cfg.Session.Namespace = consoleCancelWiringNamespace
		params.HDeps.Backends.MCPClient = kaClient
		params.HDeps.Backends.k8sTypedClient = typedClient
		params.HDeps.Auditor = auditor
		healthy := newSessionReadiness()
		healthy.markHealthyIfRunning()
		params.HDeps.SessInfra = &sessionInfra{
			SessionService: sessionSvc,
			Healthy:        healthy,
			StopFunc:       func() {},
		}
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(),
					&auth.UserIdentity{Username: "bob@example.com", Groups: []string{"sre"}})))
			})
		}

		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
			"/api/v1/console/investigations/"+rr2840Name+"/cancel", http.NoBody))

		By("refusing the wrong-identity cancellation with 403 (AC-6, SEC-CRIT-01)")
		Expect(rec.Code).To(Equal(http.StatusForbidden))
		Expect(kaInvocations).To(Equal(1), "the refusal must come from KA's active-driver check, not an AF-side shortcut")
		Expect(rec.Body.String()).NotTo(ContainSubstring("alice@example.com"),
			"the active driver's identity must not be echoed to the rejected caller (OWASP ASVS 3.4.x)")

		By("leaving the RR and its active session unchanged (BR-INTERACTIVE-004/005)")
		rrAfter := &rrv1alpha1.RemediationRequest{}
		Expect(typedClient.Get(context.Background(), types.NamespacedName{Namespace: consoleCancelWiringNamespace, Name: rr2840Name}, rrAfter)).To(Succeed())
		Expect(rrAfter.Status.OverallPhase).To(Equal(rrv1alpha1.PhaseExecuting),
			"a refused cancel must not change the remediation request state")
		isAfter := &isv1alpha1.InvestigationSession{}
		Expect(typedClient.Get(context.Background(), types.NamespacedName{Namespace: consoleCancelWiringNamespace, Name: is2840Name}, isAfter)).To(Succeed())
		Expect(isAfter.Status.Phase).To(Equal(isv1alpha1.SessionPhaseActive),
			"a refused cancel must not finalize or phase-shift the active session")

		By("emitting audit evidence of the refusal (CC7.2, AU-2/AU-3)")
		events := auditor.Events()
		Expect(events).To(HaveLen(1))
		refusal := events[0]
		Expect(refusal.Type).To(Equal(audit.EventKAResultReceived))
		Expect(refusal.UserID).To(Equal("bob@example.com"), "the audit trail must attribute the refusal to the refused caller")
		Expect(refusal.Detail["rr_id"]).To(Equal(rr2840Name))
		Expect(refusal.Detail["status"]).To(Equal("rejected"))
		Expect(refusal.Detail["tool_outcome"]).To(Equal("failure"))
		Expect(refusal.CorrelationID).To(Equal(rr2840Name),
			"the refusal must reconstruct by remediation_id correlation (CC7.2)")
	})
})
