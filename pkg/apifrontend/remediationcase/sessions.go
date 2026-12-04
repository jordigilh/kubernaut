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

package remediationcase

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// DefaultSessionSyncTimeout bounds the per-read WaitForCacheSync attempt
// made when the one-shot healthy flag is false. It makes a slow-start
// deployment recover instead of permanently disabling the workspace read
// (the healthy flag is set by a one-shot 60s startup sync that never
// retries — a successful fallback sync also flips the flag so /readyz
// re-admits the pod). This is the single source of the default; callers
// may pass their own bound to NewManagerSessionSource.
const DefaultSessionSyncTimeout = 2 * time.Second

// ManagerSessionSource reads InvestigationSessions through the session
// controller manager's cached client, resolving candidates by the
// FieldIndexRRName index (registered unconditionally at manager
// construction). No direct apiserver field-selector dependency.
type ManagerSessionSource struct {
	reader      client.Reader
	healthy     func() bool
	waitForSync func(ctx context.Context) bool
	markHealthy func()
	syncTimeout time.Duration
}

// NewManagerSessionSource constructs the cached session source. reader is
// the manager's client; healthy reports the one-shot startup cache-sync
// flag; waitForSync is the manager cache's WaitForCacheSync; syncTimeout
// bounds the fresh sync attempt made when healthy is false (zero selects
// DefaultSessionSyncTimeout); markHealthy (optional, may be nil) flips the
// SHARED readiness flag when a bounded fallback sync succeeds — without
// it, a pod whose one-shot 60s startup sync missed (no retry) stays 503
// on /readyz, is dropped from Service endpoints, and the fallback could
// never serve traffic (#2763 re-review Major).
func NewManagerSessionSource(reader client.Reader, healthy func() bool, waitForSync func(ctx context.Context) bool, syncTimeout time.Duration, markHealthy func()) (*ManagerSessionSource, error) {
	if reader == nil {
		return nil, fmt.Errorf("investigation session reader is nil")
	}
	if healthy == nil {
		return nil, fmt.Errorf("investigation session healthy flag is nil")
	}
	if waitForSync == nil {
		return nil, fmt.Errorf("investigation session cache sync is nil")
	}
	if syncTimeout <= 0 {
		syncTimeout = DefaultSessionSyncTimeout
	}
	return &ManagerSessionSource{reader: reader, healthy: healthy, waitForSync: waitForSync, markHealthy: markHealthy, syncTimeout: syncTimeout}, nil
}

// ListSessions returns every InvestigationSession in the namespace whose
// spec.remediationRequestRef.name matches rrName, via the field index.
func (s *ManagerSessionSource) ListSessions(ctx context.Context, namespace, rrName string) ([]isv1alpha1.InvestigationSession, error) {
	var list isv1alpha1.InvestigationSessionList
	if err := s.reader.List(ctx, &list,
		client.InNamespace(namespace),
		client.MatchingFields{session.FieldIndexRRName: rrName},
	); err != nil {
		return nil, fmt.Errorf("failed to list InvestigationSessions for rr %s: %w", rrName, err)
	}
	return list.Items, nil
}

// Ready reports whether the session cache can serve reads: either the
// one-shot startup sync flagged it healthy, or a bounded fresh
// WaitForCacheSync succeeds (recoverable slow start). A successful
// fallback sync ALSO flips the shared readiness flag (when a setter is
// wired), so /readyz turns healthy and the pod rejoins Service endpoints
// — the fallback can actually serve the traffic it recovered for. A false
// healthy flag with a failed fresh sync fails the workspace read closed
// unavailable and leaves the flag untouched.
func (s *ManagerSessionSource) Ready(ctx context.Context) bool {
	if s.healthy() {
		return true
	}
	syncCtx, cancel := context.WithTimeout(ctx, s.syncTimeout)
	defer cancel()
	if s.waitForSync(syncCtx) {
		if s.markHealthy != nil {
			s.markHealthy()
		}
		return true
	}
	return false
}
