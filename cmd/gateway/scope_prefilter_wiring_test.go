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

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	gatewaypkg "github.com/jordigilh/kubernaut/pkg/gateway"
	"github.com/jordigilh/kubernaut/pkg/gateway/adapters"
	"github.com/jordigilh/kubernaut/pkg/gateway/metrics"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	"github.com/prometheus/client_golang/prometheus"
)

// unmanagedScopeChecker rejects every resource as outside Kubernaut's
// management scope (BR-SCOPE-002 deny-by-default for unlabeled targets).
type unmanagedScopeChecker struct{}

func (u *unmanagedScopeChecker) Check(_ context.Context, _ scope.ResourceIdentity) (scope.ScopeResult, error) {
	return scope.ScopeResult{State: scope.ScopeVerifiedUnmanaged, Provenance: scope.ScopeSourceNone}, nil
}

var _ scope.ScopeChecker = (*unmanagedScopeChecker)(nil)

// TestRegisterAdapters_WiresScopePrefilter is the CHECKPOINT W wiring
// evidence for Issue #2863 (IT-GW-2863-001): registerAdapters must inject the
// server's scope checker into the Prometheus adapter as a prefilter, so
// unmanaged alerts are rejected at parse time WITHOUT owner-chain resolution.
//
// Proof by discrimination: with the prefilter wired, a two-alert batch of
// unmanaged targets yields HTTP 207 with two per-alert "rejected" results
// (owner resolution never runs — the fake client has no pods and the real
// ownerchain resolver would fail closed on both alerts, collapsing the batch
// to a 400 parse error if the prefilter were missing).
func TestRegisterAdapters_WiresScopePrefilter(t *testing.T) {
	t.Setenv("KUBERNAUT_CONTROLLER_NAMESPACE", "kubernaut-system")

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubernaut-system"}},
	).Build()
	metricsInstance := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())

	srv, err := gatewaypkg.NewServerForTesting(gatewaypkg.ServerTestDeps{
		Config:          testServerConfigWithTLS(t),
		Logger:          logr.Discard(),
		MetricsInstance: metricsInstance,
		CtrlClient:      k8sClient,
		ScopeChecker:    &unmanagedScopeChecker{},
	})
	if err != nil {
		t.Fatalf("NewServerForTesting failed: %v", err)
	}

	apiRegistry := adapters.NewTestAPIResourceRegistry()

	if _, err := registerAdapters(context.Background(), srv, apiRegistry, testServerConfig(), logr.Discard()); err != nil {
		t.Fatalf("registerAdapters returned unexpected error: %v", err)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	payload := fmt.Sprintf(`{
		"status": "firing",
		"commonLabels": {},
		"alerts": [
			{
				"status": "firing",
				"labels": {
					"alertname": "KubePodCrashLooping",
					"severity": "critical",
					"namespace": "kubernaut-system",
					"pod": "kubernaut-agent-abc"
				},
				"startsAt": "%s"
			},
			{
				"status": "firing",
				"labels": {
					"alertname": "HighMemoryUsage",
					"severity": "warning",
					"namespace": "console-e2e-ns",
					"pod": "console-e2e-worker"
				},
				"startsAt": "%s"
			}
		]
	}`, now, now)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/signals/prometheus", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusMultiStatus {
		t.Fatalf("expected HTTP 207 for the batch, got %d (body: %s) — the scope prefilter is not wired into the Prometheus adapter (IT-GW-2863-001, #2863)", rec.Code, rec.Body.String())
	}

	var batchResp gatewaypkg.BatchProcessingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &batchResp); err != nil {
		t.Fatalf("failed to decode 207 body: %v", err)
	}
	if batchResp.Summary.Rejected != 2 {
		t.Fatalf("expected 2 rejected results, got %+v", batchResp.Summary)
	}
	for _, r := range batchResp.Results {
		if r.Status != string(gatewaypkg.StatusRejected) {
			t.Fatalf("expected every result to be rejected, got %+v", batchResp.Results)
		}
	}
}
