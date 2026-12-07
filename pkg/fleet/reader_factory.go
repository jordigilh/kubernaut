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

package fleet

import (
	"context"
	"errors"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
)

// ReservedHubClusterID mirrors registry.ReservedHubClusterID: the cluster
// identity reserved for the hub cluster (issue #2792, DD-AF-022). Alias so
// fleet consumers share one reservation without every caller importing the
// registry package.
const ReservedHubClusterID = registry.ReservedHubClusterID

// ErrFleetDisabled reports a permanent configuration mismatch: a fleet-routed
// target/read on a deployment with no fleet reader factory configured
// (#2792, DD-AF-022). It is terminal for the owning request; transient
// factory errors (dead sessions, gateway blips) are a different class and
// must stay retryable.
var ErrFleetDisabled = errors.New("no fleet reader factory configured")

// ReaderFactory abstracts how client.Reader instances are obtained based on
// ClusterID. When ClusterID is empty, the local K8s client is returned.
// When non-empty, a remote MCP-backed reader for that cluster is returned.
//
// Used by GW (PrometheusAdapter), SP (K8sEnricher), and FMC (Syncer) for
// multi-cluster resource access via the MCP Gateway.
//
// BR-INTEGRATION-054, BR-INTEGRATION-065
type ReaderFactory interface {
	ReaderFor(ctx context.Context, clusterID string) (client.Reader, error)
}

// ReaderFactoryFunc adapts a plain function to the ReaderFactory interface.
// Useful for FMC's closure-based wiring where a full struct is unnecessary.
type ReaderFactoryFunc func(ctx context.Context, clusterID string) (client.Reader, error)

// ReaderFor implements ReaderFactory.
func (f ReaderFactoryFunc) ReaderFor(ctx context.Context, clusterID string) (client.Reader, error) {
	return f(ctx, clusterID)
}

type localReaderFactory struct {
	localClient client.Reader
}

// NewLocalReaderFactory creates a ReaderFactory for local-only deployments
// (MCP Gateway not configured). It returns the local client only for the
// empty ClusterID and the reserved hub-local sentinel; any other cluster
// identity fails closed — a local-only deployment must never silently answer
// a fleet cluster identity with the hub client (issue #2792, DD-AF-022).
func NewLocalReaderFactory(localClient client.Reader) ReaderFactory {
	return &localReaderFactory{localClient: localClient}
}

func (f *localReaderFactory) ReaderFor(_ context.Context, clusterID string) (client.Reader, error) {
	if clusterID == "" || clusterID == ReservedHubClusterID {
		return f.localClient, nil
	}
	return nil, fmt.Errorf("cluster %q is not available in local-only mode (no MCP Gateway configured); "+
		"only the hub cluster (empty or %q cluster id) is readable", clusterID, ReservedHubClusterID)
}
