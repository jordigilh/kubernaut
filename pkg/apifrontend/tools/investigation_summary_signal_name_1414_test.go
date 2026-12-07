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

package tools_test

import (
	"context"
	"encoding/json"
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	prom "github.com/jordigilh/kubernaut/pkg/apifrontend/prometheus"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/severity"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	gwtypes "github.com/jordigilh/kubernaut/pkg/gateway/types"
)

// Issue #1414 / BR-API-023: the Console Investigation Context banner needs
// the alert (signal) name. The investigation_summary DataPart must carry the
// RR's spec.signalName as a top-level signal_name field -- including on a
// fingerprint dedup hit, where it is the existing RR's value.
var _ = Describe("BR-API-023: investigation_summary signal_name (#1414)", func() {

	It("UT-AF-1414-001: KA genuine-RCA investigation_summary carries signal_name equal to the RR spec.signalName (BR-API-023, SI-4, AU-2)", func() {
		origTimeout := tools.AwaitSessionTimeout
		tools.AwaitSessionTimeout = 10 * time.Millisecond
		defer func() { tools.AwaitSessionTimeout = origTimeout }()

		rcaJSON, err := json.Marshal(map[string]any{
			"severity":     "critical",
			"confidence":   0.9,
			"causal_chain": []string{"Memory leak", "OOMKill"},
			"rca_summary":  "OOMKill caused by memory leak",
		})
		Expect(err).NotTo(HaveOccurred())

		eventCh := make(chan ka.InvestigationEvent, 1)
		eventCh <- ka.InvestigationEvent{Type: ka.EventTypeComplete, Data: rcaJSON}
		close(eventCh)

		mockMCP := &ka.MockMCPClient{
			StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
				return &ka.StartInvestigationResult{
					SessionID: "sess-1414-001",
					Status:    "started",
					Events:    eventCh,
					Closer:    func() {},
				}, nil
			},
		}
		mockProm := &mockPromClientForWiring{
			alerts: []prom.Alert{{
				State: "firing",
				Labels: map[string]string{
					"alertname": "KubePodCrashLooping",
					"severity":  "warning",
					"namespace": "prod",
					"kind":      "Deployment",
					"name":      "worker-1414",
					"cluster":   hubClusterID,
				},
			}},
		}
		triager := severity.NewTriager(mockProm, &noopLLMForWiring{}, severity.DefaultConfig(), logr.Discard(), withNoCrossGroupSiblings())

		queue := &bridgeQueue{}
		ctx := launcher.WithEventBridge(
			auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "alice", Groups: []string{"sre"}}),
			queue, "task-1414-001", "ctx-1414-001", nil,
		)

		tc := newTypedClientForInvestigate()
		result, err := tools.HandleInvestigationMCPWithRegistry(
			ctx, &tools.InvestigateConfig{
				MCPClient:    mockMCP,
				Client:       tc,
				Namespace:    "kubernaut-system",
				Triager:      triager,
				ScopeChecker: testAlwaysManagedScopeChecker(),
			}, tools.InvestigateMCPArgs{
				APIVersion: "apps/v1",
				Namespace:  "prod",
				Kind:       "Deployment",
				Name:       "worker-1414",
				ClusterID:  hubClusterID,
			},
			true, "alice",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RRID).NotTo(BeEmpty())

		var rr remediationv1.RemediationRequest
		Expect(tc.Get(ctx, crclient.ObjectKey{Namespace: "kubernaut-system", Name: result.RRID}, &rr)).To(Succeed())
		Expect(rr.Spec.SignalName).NotTo(BeEmpty(), "precondition: the created RR must carry a signal name")

		var dp *a2a.DataPart
		for _, evt := range queue.Events() {
			art, ok := evt.(*a2a.TaskArtifactUpdateEvent)
			if !ok || art.Artifact.Metadata["schema"] != investigationSummarySchema {
				continue
			}
			part, ok := art.Artifact.Parts[0].(a2a.DataPart)
			Expect(ok).To(BeTrue(), "investigation_summary artifact must carry a DataPart")
			dp = &part
		}
		Expect(dp).NotTo(BeNil(), "a genuine RCA must emit an investigation_summary artifact")
		Expect(dp.Data).To(HaveKeyWithValue("signal_name", rr.Spec.SignalName),
			"SI-4: investigation_summary must carry the RR spec.signalName for the Console banner (#1414)")
	})

	It("UT-AF-1414-003: kubernaut_investigate_alert never projects the caller alert name; on a dedup hit signal_name is the existing RR's, not the new alert (BR-API-023, SI-10)", func() {
		cfg := tools.InvestigateAlertConfig{
			Client:       newTypedFakeClient(),
			ControllerNS: "kubernaut-system",
			Triager:      defaultTestTriager("prod", "Deployment", "web"),
			ScopeChecker: testAlwaysManagedScopeChecker(),
		}
		alertArgs := func(alert string) *tools.InvestigateAlertArgs {
			return &tools.InvestigateAlertArgs{ClusterID: hubClusterID, AlertName: alert,
				APIVersion: "apps/v1", Kind: "Deployment", Name: "web", Namespace: "prod"}
		}

		// Create path: the new RR's spec.signalName is projected.
		firstQueue := &bridgeQueue{}
		firstCtx := launcher.WithEventBridge(context.Background(), firstQueue, "task-1414-003a", "ctx-1414-003a", nil)
		first, err := tools.HandleInvestigateAlert(firstCtx, cfg, alertArgs("KubePodCrashLooping"), "user-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(first.AlreadyExists).To(BeFalse())

		var rr remediationv1.RemediationRequest
		Expect(cfg.Client.Get(firstCtx, crclient.ObjectKey{Namespace: "kubernaut-system", Name: extractRRName(first.RRID)}, &rr)).To(Succeed())
		Expect(rr.Spec.SignalName).To(Equal("KubePodCrashLooping"))
		Expect(emitSummaryAndReadData(firstCtx, firstQueue, first.RRID)).To(HaveKeyWithValue("signal_name", rr.Spec.SignalName),
			"create path: signal_name must be the new RR's spec.signalName")

		// Dedup path: same resource, different alert -> same RR. signal_name
		// must be the existing RR's spec.signalName, not the caller's alert.
		secondQueue := &bridgeQueue{}
		secondCtx := launcher.WithEventBridge(context.Background(), secondQueue, "task-1414-003b", "ctx-1414-003b", nil)
		second, err := tools.HandleInvestigateAlert(secondCtx, cfg, alertArgs("KubeDeploymentReplicasMismatch"), "user-b")
		Expect(err).NotTo(HaveOccurred())
		Expect(second.AlreadyExists).To(BeTrue())
		Expect(second.RRID).To(Equal(first.RRID))
		Expect(emitSummaryAndReadData(secondCtx, secondQueue, second.RRID)).To(HaveKeyWithValue("signal_name", "KubePodCrashLooping"),
			"SI-10: on a dedup hit signal_name must be the existing RR's spec.signalName, never the caller's new alert")
	})

	It("UT-AF-1414-005: dedup branch returns SignalName from the existing RR, not the caller's signal name (BR-API-023, SI-10)", func() {
		existing := newTypedRRWithFingerprint("rr-deploy-web-existing", "Executing")
		existing.Spec.SignalName = "KubePodCrashLooping"
		existing.Spec.ClusterID = hubClusterID
		existing.Spec.SignalFingerprint = gwtypes.CalculateClusterAwareFingerprint(hubClusterID, gwtypes.ResourceIdentifier{
			Namespace: "prod", Kind: "Deployment", Name: "web", APIVersion: "apps/v1",
		})
		tc := newTypedFakeClient(existing)

		result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
			Client:       tc,
			ControllerNS: "prod",
			Triager:      defaultTestTriager("prod", "Deployment", "web"),
			ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{
			Namespace: "prod", Kind: "Deployment", Name: "web",
			Description: "dedup", APIVersion: "apps/v1", ClusterID: hubClusterID,
			SignalNameOverride: "KubeDeploymentReplicasMismatch",
		}, "user")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.AlreadyExists).To(BeTrue())
		Expect(result.SignalName).To(Equal("KubePodCrashLooping"),
			"dedup branch must read spec.signalName from the existing RR object, like ClusterID (#1409)")
	})
})

// emitSummaryAndReadData emits an investigation_summary through the request's
// EventBridge (the path every summary emitter uses) and returns the DataPart
// of the last artifact on the queue.
func emitSummaryAndReadData(ctx context.Context, queue *bridgeQueue, rrID string) map[string]any {
	Expect(launcher.EmitArtifactSafe(ctx, map[string]any{
		"session_id": "sess-1414-003", "summary": "x", "rca": map[string]any{"explanation": "y"}, "rr_id": rrID,
	}, "x", map[string]any{"type": "decision", "schema": investigationSummarySchema, "schema_version": "1.0"})).To(Succeed())
	var data map[string]any
	for _, evt := range queue.Events() {
		if art, ok := evt.(*a2a.TaskArtifactUpdateEvent); ok {
			dp, ok := art.Artifact.Parts[0].(a2a.DataPart)
			Expect(ok).To(BeTrue())
			data = dp.Data
		}
	}
	Expect(data).NotTo(BeNil())
	return data
}
