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
	"testing"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	crfakebuilder "sigs.k8s.io/controller-runtime/pkg/client/fake"

	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
)

// consoleCancelWiringNamespace avoids adding to the package goconst
// budget for the shared test namespace literal.
const consoleCancelWiringNamespace = "kubernaut-system"

// IT-AF-2370-W01 [BR-API-022] (#2370, BR-INTERACTIVE-005): the browser-safe
// investigation-cancellation route is wired through the production
// construction (buildRouterConfig → buildConsoleInvestigationCancelHandler)
// from the wired seams — the pooled KA MCP client and the typed K8s reader —
// proving the Wiring Manifest row end to end (CHECKPOINT W).
func TestBuildRouterConfig_ConsoleInvestigationCancelHandler_Wired(t *testing.T) {
	t.Parallel()

	rr := &rrv1alpha1.RemediationRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "rr-2370-wired", Namespace: consoleCancelWiringNamespace},
		Status:     rrv1alpha1.RemediationRequestStatus{OverallPhase: rrv1alpha1.PhaseExecuting},
	}
	scheme := runtime.NewScheme()
	if err := rrv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("IT-AF-2370-W01: scheme setup: %v", err)
	}
	typedClient := crfakebuilder.NewClientBuilder().WithScheme(scheme).WithObjects(rr).Build()

	invoked := false
	kaClient := &ka.MockMCPClient{
		InvokeActionFn: func(ctx context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
			invoked = true
			// #2370 CodeRabbit nitpick: assert the identity the route
			// actually propagates to KA, not just that it was invoked.
			identity := auth.UserIdentityFromContext(ctx)
			if identity == nil {
				t.Error("IT-AF-2370-W01: KA invocation carried no user identity")
			} else {
				if identity.Username != "alice" {
					t.Errorf("IT-AF-2370-W01: expected alice's identity at KA, got %q", identity.Username)
				}
				if len(identity.Groups) == 0 || identity.Groups[0] != "sre" {
					t.Errorf("IT-AF-2370-W01: expected alice's groups to propagate to KA, got %v", identity.Groups)
				}
			}
			if args.RRID != "rr-2370-wired" || args.Action != "cancel" {
				t.Errorf("IT-AF-2370-W01: expected cancel of rr-2370-wired, got %s/%s", args.Action, args.RRID)
			}
			return &ka.InvokeActionResult{SessionID: "sess-2370-wired", Status: "cancelled"}, nil
		},
	}

	params := testRouterBuildParams(&allowAllToolAuthorizer{})
	params.HDeps.Cfg.Session.Namespace = consoleCancelWiringNamespace
	params.HDeps.Backends.MCPClient = kaClient
	params.HDeps.Backends.k8sTypedClient = typedClient
	params.AuthMiddleware = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice", Groups: []string{"sre"}})))
		})
	}

	routerCfg, router, err := buildRouterConfig(params)
	if err != nil {
		t.Fatalf("IT-AF-2370-W01: unexpected error: %v", err)
	}
	if routerCfg.ConsoleInvestigationCancelHandler == nil {
		t.Fatal("IT-AF-2370-W01: ConsoleInvestigationCancelHandler must be wired")
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/console/investigations/rr-2370-wired/cancel", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("IT-AF-2370-W01: expected 200 through the production router, got %d: %s", rec.Code, rec.Body.String())
	}
	if !invoked {
		t.Fatal("IT-AF-2370-W01: the wired KA MCP client must receive the cancel action")
	}
}

// IT-AF-2370-W02 [BR-API-022]: with the KA seam unwired, the route stays
// registered and fails closed (503) rather than silently vanishing — the
// nil-source contract shared with the Console read family.
func TestBuildRouterConfig_ConsoleInvestigationCancelHandler_FailsClosedWithoutSeams(t *testing.T) {
	t.Parallel()

	params := testRouterBuildParams(&allowAllToolAuthorizer{})
	params.HDeps.Cfg.Session.Namespace = consoleCancelWiringNamespace
	// Backends carries no MCPClient and no typed client (testBackendDeps
	// leaves both nil).

	h := buildConsoleInvestigationCancelHandler(params, logr.Discard())
	if h == nil {
		t.Fatal("IT-AF-2370-W02: the handler must be constructed even with nil seams")
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/console/investigations/rr-2370-seam/cancel", http.NoBody)
	req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/console/investigations/{rrID}/cancel", h)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("IT-AF-2370-W02: expected 503 fail-closed without seams, got %d", rec.Code)
	}
}
