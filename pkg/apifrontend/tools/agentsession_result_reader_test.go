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

// UT-AF-2817-010: the #2817 replay's production KAResultReader is
// AgentSession-backed. The KA REST incident endpoints it originally wrapped
// are retired (DD-AA-KA-001; live-lane 404 evidence 2026-12-10), and the
// decision-pending session's stored findings live in
// AgentSession.Status.Result, written by KA on the analysis session's
// Completed transition.
//
// Business requirements: BR-INTERACTIVE-004, BR-AUDIT-005 (AU-3: the
// replayed summary is KA's stored Analysis field verbatim).
// FedRAMP: AU-3, AC-6. SOC2: CC7.2.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func replayReaderScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	Expect(agentsessionv1.AddToScheme(s)).To(Succeed())
	return s
}

func newAgentSessionForReplay(name, sessionID, analysis string, withResult bool) *agentsessionv1.AgentSession {
	as := &agentsessionv1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kubernaut-system", Name: name},
		Status: agentsessionv1.AgentSessionStatus{
			SessionID: sessionID,
		},
	}
	if withResult {
		as.Status.Result = &agentsessionv1.AgentSessionResult{
			IncidentID: "inc-2817",
			Analysis:   analysis,
		}
	}
	return as
}

var _ = Describe("AgentSessionResultReader — #2817 [BR-INTERACTIVE-004, BR-AUDIT-005] (AU-3, AC-6, CC7.2)", func() {
	const correlationID = "b3b19e34-7d89-4a0a-8de2-3c5bd7780b02"

	newReader := func(objects ...crclient.Object) *tools.AgentSessionResultReader {
		return tools.NewAgentSessionResultReader(
			fake.NewClientBuilder().WithScheme(replayReaderScheme()).WithObjects(objects...).Build(),
			"kubernaut-system")
	}

	It("UT-AF-2817-010: returns the AgentSession's stored Analysis verbatim for the correlated session id", func() {
		reader := newReader(
			newAgentSessionForReplay("as-other", "other-session", "someone else", true),
			newAgentSessionForReplay("as-2817", correlationID,
				"CrashLoopBackOff: readiness probe failing since the latest rollout; rollback matches.", true),
		)
		result, err := reader.Result(context.Background(), correlationID)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.SessionID).To(Equal(correlationID))
		Expect(result.Summary).To(Equal("CrashLoopBackOff: readiness probe failing since the latest rollout; rollback matches."),
			"AU-3: the replayed summary must be KA's stored Analysis verbatim, never fabricated")
	})

	It("UT-AF-2817-011: fail-open branches keep the guidance contract: unknown id, absent result, empty analysis", func() {
		for _, tc := range []struct {
			name string
			as   *agentsessionv1.AgentSession
		}{
			{"unknown session id", newAgentSessionForReplay("as-x", "another", "irrelevant", true)},
			{"agent session without stored result", newAgentSessionForReplay("as-x", correlationID, "", false)},
		} {
			By(tc.name)
			_, err := newReader(tc.as).Result(context.Background(), correlationID)
			Expect(err).To(HaveOccurred(),
				"every fail-open branch must surface an error so the replay falls back to session_active guidance")
		}
	})

	It("UT-AF-2817-012: an AgentSession carrying an empty analysis summary also fails open", func() {
		reader := newReader(newAgentSessionForReplay("as-empty", correlationID, "", true))
		_, err := reader.Result(context.Background(), correlationID)
		Expect(err).To(HaveOccurred())
	})

	It("UT-AF-2817-013: a nil client fails closed with an explicit error rather than panicking", func() {
		reader := tools.NewAgentSessionResultReader(nil, "kubernaut-system")
		_, err := reader.Result(context.Background(), correlationID)
		Expect(err).To(HaveOccurred())
	})
})
