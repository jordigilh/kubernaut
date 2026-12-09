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

// IT-AF-2817-004 (#2817 wiring manifest row 1): the production MCP dispatch
// path must carry MCPBridgeConfig.KAResultReader into the kubernaut_investigate
// tool's InvestigateConfig, so a joining conversation on an active
// decision-pending session receives KA's stored findings (session_replay)
// through the real registered-tool dispatch -- not only in unit tests that
// construct InvestigateConfig by hand.
//
// FedRAMP: AC-6 (production dispatch path proven). SOC2: CC7.2.

import (
	"context"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

type replayWiringReader struct{ called bool }

func (r *replayWiringReader) Result(_ context.Context, _ string) (*ka.IncidentResponse, error) {
	r.called = true
	return &ka.IncidentResponse{
		SessionID: "inv-2817-wiring",
		Summary:   "Stored root cause: readiness probe failure after rollout; crashloop-rollback-v1 matches.",
	}, nil
}

var _ = Describe("MCP Bridge — session-join replay wiring (#2817) [BR-INTERACTIVE-004]", func() {
	var (
		h         http.Handler
		sessionID string
		reader    *replayWiringReader
	)

	const rrID = "rr-2817-wiring-001"

	BeforeEach(func() {
		reader = &replayWiringReader{}
		testUser := &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}

		rr := &remediationv1.RemediationRequest{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: rrID},
			Spec: remediationv1.RemediationRequestSpec{
				SignalName: "KubePodCrashLooping",
				TargetResource: remediationv1.ResourceIdentifier{
					Kind:      "Deployment",
					Name:      "web-2817",
					Namespace: "prod",
				},
			},
		}
		is := &isv1alpha1.InvestigationSession{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "is-2817-wiring",
				// Production ISes carry the RR-name label (session.LabelRRName)
				// the replay lookup selects on.
				Labels: map[string]string{session.LabelRRName: rrID},
			},
			Spec: isv1alpha1.InvestigationSessionSpec{
				RemediationRequestRef: isv1alpha1.ObjectRef{Namespace: "default", Name: rrID},
			},
			Status: isv1alpha1.InvestigationSessionStatus{KACorrelationID: "inv-2817-wiring"},
		}

		kamcp := &ka.MockMCPClient{
			InvokeActionFn: func(_ context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
				Expect(args.Action).To(Equal("status"))
				return &ka.InvokeActionResult{
					Status:   "status",
					Response: `{"rr_id":"` + rrID + `","mode":"interactive","driver":"alice"}`,
				}, nil
			},
		}

		cfg := handler.MCPConfig{
			ServerName:    "af-2817-wiring",
			ServerVersion: "0.0.1-test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:          newFakeDynamicClient(),
				TypedClient:        newBridgeTypedClient(rr, is),
				Namespace:          "default",
				KAMCPClient:        kamcp,
				KADedicatedClient:  kamcp,
				Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
				Logger:             logr.Discard(),
				Auditor:            &fakeAuditor{},
				Metrics:            newBridgeMetrics(),
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 10,
				InteractiveEnabled: true,
				KAResultReader:     reader,
			},
		}

		var err error
		h, err = handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())

		sessionID = mcpInitialize(h, testUser)

		_, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
			"rr_id": rrID,
		}, testUser)

		Expect(isErrorResult(body)).To(BeFalse(), "the wired tool must dispatch without error: %s", body)
		Expect(body).To(ContainSubstring("session_replay"),
			"the production dispatch path must surface the replay result, not session_active guidance")
		Expect(body).To(ContainSubstring("crashloop-rollback-v1"),
			"the stored KA finding must reach the joining conversation through the wired REST reader")
	})

	It("IT-AF-2817-004: the registered kubernaut_investigate tool reads KA's stored result through the bridge-wired KAResultReader on a session join", func() {
		Expect(reader.called).To(BeTrue(),
			"the wiring must actually call the REST reader; passing only through the mock MCP status probe proves nothing")
	})
})
