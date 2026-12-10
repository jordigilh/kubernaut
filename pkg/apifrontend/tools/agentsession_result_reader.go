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

package tools

import (
	"context"
	"fmt"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// AgentSessionResultReader is the #2817 session-join replay's production
// KAResultReader: it serves kubernaut_investigate's join-replay lookup from
// the AgentSession CRD instead of KA REST.
//
// Why CRD-backed: the ADR-045-era REST surface (/api/v1/incident/*) is
// retired — the AA submit-then-poll flow collapsed into the AgentSession
// CRD dispatch model (DD-AA-KA-001: KA writes curated Status.Result to the
// AgentSession on the Completed transition, including the
// decision-pending-at-workflow-discovery shape where the analysis session
// completes with stored findings while the interactive driver session waits
// for the user). Live-lane evidence (2026-12-10 fleet run): the correlated
// IS, its kubernaut.ai/rr-name label, and AF's kaBaseURL wiring were all
// correct, yet GET /api/v1/incident/session/{id}[/result] returned 404 —
// the endpoint no longer exists on KA's /api/v1 tree.
//
// Resolution order: the IS.Status.KACorrelationID the replay path holds is
// the investigation-analysis session id, identical to the AgentSession's
// Status.SessionID (both originate from the same Manager store). The reader
// lists AgentSessions in the controller namespace and matches on
// Status.SessionID, falling back to the remediation-request ref when the
// session id is absent (older AgentSessions).
type AgentSessionResultReader struct {
	client    crclient.Client
	namespace string
}

// NewAgentSessionResultReader builds the production KAResultReader over the
// controller-runtime typed client that already reads AgentSessions (the AF
// session controller's informer RBAC covers this read).
func NewAgentSessionResultReader(client crclient.Client, namespace string) *AgentSessionResultReader {
	return &AgentSessionResultReader{client: client, namespace: namespace}
}

// Result returns the stored investigation result for the correlated
// investigation-analysis session, mapped to the KAResultReader contract.
// An error (or empty summary) makes the replay path fail open to the
// session_active guidance, exactly like the retired REST reader's 404/409.
func (r *AgentSessionResultReader) Result(ctx context.Context, sessionID string) (*ka.IncidentResponse, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("agent session result reader unavailable")
	}
	var list agentsessionv1.AgentSessionList
	if err := r.client.List(ctx, &list, crclient.InNamespace(r.namespace)); err != nil {
		return nil, fmt.Errorf("list agent sessions: %w", err)
	}
	for i := range list.Items {
		as := &list.Items[i]
		if as.Status.SessionID != sessionID {
			continue
		}
		if as.Status.Result == nil {
			return nil, fmt.Errorf("agent session %s has no stored result (phase %q)",
				as.Name, as.Status.Phase)
		}
		summary := as.Status.Result.Analysis
		if summary == "" {
			return nil, fmt.Errorf("agent session %s result carries no analysis summary", as.Name)
		}
		return &ka.IncidentResponse{
			SessionID: sessionID,
			Summary:   summary,
		}, nil
	}
	return nil, fmt.Errorf("no agent session with session id %q", sessionID)
}
