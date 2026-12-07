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

// Package registry implements the ClusterRegistry interface for multi-cluster
// federation. It discovers managed clusters by watching MCP Gateway CRDs
// labeled with kubernaut.ai/managed=true. Concrete implementations exist for
// Envoy AI Gateway (EAIGWRegistry) and Kuadrant (KuadrantRegistry).
package registry

import (
	"context"
	"errors"
	"reflect"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ClusterInfo holds metadata about a discovered managed cluster.
type ClusterInfo struct {
	// ID is the unique identifier (CR name in the MCP Gateway).
	ID string
	// RegistrationUID is the Kubernetes metadata.uid of the gateway registration
	// object. It fences cache state across delete/recreate incarnations that
	// reuse the same registration name.
	RegistrationUID string
	// MCPEndpoint is the URL to reach the cluster's MCP server through the gateway.
	MCPEndpoint string
	// ToolPrefix is the prefix used by the MCP Gateway for this cluster's tools.
	// EAIGW uses "{name}__", Kuadrant reads it from MCPServerRegistration spec.prefix.
	ToolPrefix string
	// Labels from the MCP Gateway CRD resource.
	Labels map[string]string
	// Namespace where the MCP Gateway CRD was found.
	Namespace string
}

// ErrRegistrationChanged reports that the requested registration incarnation
// or revision is no longer current. Callers use errors.Is to classify the
// failure (e.g. the FMC repair lanes map it to stale_registration) instead of
// matching message text.
var ErrRegistrationChanged = errors.New("cluster registration changed")

// ReservedHubClusterID is the cluster identity reserved for Kubernaut's hub
// cluster in the Console read contract (DD-AF-018, policyread.LocalClusterID).
// Fleet cluster identities are gateway-MCP-CRD-derived names and must never
// collide with it: the gateway CRDs are managed by the external MCP Gateway
// and kubernaut does not control their admission, so the reservation is
// enforced fail-closed in this registry/read path (issue #2792, DD-AF-022).
// A registration named with the reserved ID is rejected and never enters the
// registry, so its data can never be served under the hub-local identity.
const ReservedHubClusterID = "local"

// ErrReservedClusterID reports a fleet cluster identity that collides with the
// reserved hub-local sentinel (issue #2792). It is a permanent registration
// defect (SI-10), never a retryable state.
var ErrReservedClusterID = errors.New("cluster id is reserved for the hub cluster")

// validateNotReservedClusterID rejects a fleet registration whose CR name is
// the reserved hub-local sentinel. Substrings are not reserved: only the exact
// identity is ambiguous with the hub.
func validateNotReservedClusterID(name string) error {
	if name == ReservedHubClusterID {
		return ErrReservedClusterID
	}
	return nil
}

// RegistrationSnapshot is an immutable view of one current registry entry and
// its per-registration revision (DD-FLEET-013).
type RegistrationSnapshot struct {
	Info     ClusterInfo
	Revision uint64
}

// RegistrySnapshot atomically captures authoritative membership and the global
// mutation generation. Generation fences publication, not individual read proofs.
type RegistrySnapshot struct {
	Generation    uint64
	Registrations []RegistrationSnapshot
}

type RegistrySnapshotter interface {
	SnapshotAll() RegistrySnapshot
}

func snapshotRegistrations(generation uint64, clusters map[string]ClusterInfo, revisions map[string]uint64) RegistrySnapshot {
	snapshot := RegistrySnapshot{Generation: generation, Registrations: make([]RegistrationSnapshot, 0, len(clusters))}
	for id, info := range clusters {
		info.Labels = cloneLabels(info.Labels)
		snapshot.Registrations = append(snapshot.Registrations, RegistrationSnapshot{Info: info, Revision: revisions[id]})
	}
	return snapshot
}

func cloneLabels(labels map[string]string) map[string]string {
	if labels == nil {
		return nil
	}
	cloned := make(map[string]string, len(labels))
	for key, value := range labels {
		cloned[key] = value
	}
	return cloned
}

// publishRegistrations preserves revisions of unchanged entries. The caller owns
// the registry lock and has checked the refresh mutation generation.
func publishRegistrations(current *map[string]ClusterInfo, refreshed map[string]ClusterInfo, revisions map[string]uint64, generation *uint64) {
	if !clusterMapEqual(*current, refreshed) {
		next := *generation + 1
		*generation = next
	}
	for id := range revisions {
		if _, exists := refreshed[id]; !exists {
			delete(revisions, id)
		}
	}
	for id, info := range refreshed {
		old, exists := (*current)[id]
		if !exists || !clusterInfoEqual(old, info) {
			revisions[id] = *generation
		}
	}
	*current = refreshed
}

// registryState is the mutable registry state addCluster mutates. It keeps
// addCluster's parameter list small and makes the lock ownership explicit.
type registryState struct {
	mu         *sync.RWMutex
	clusters   *map[string]ClusterInfo
	revisions  map[string]uint64
	generation *uint64
	stopped    *bool
}

// clusterAddResult reports one accepted watch event: whether the cluster
// changed, whether it already existed, and the resulting cluster count.
type clusterAddResult struct {
	Changed bool
	Existed bool
	Count   int
}

// addCluster records one accepted cluster event under the registry lock. Every
// accepted event fences refresh publication, including extracted-data no-ops;
// only a changed registration receives a new proof revision.
func addCluster(state registryState, info ClusterInfo) clusterAddResult {
	state.mu.Lock()
	defer state.mu.Unlock()
	current, existed := (*state.clusters)[info.ID]
	if *state.stopped {
		return clusterAddResult{Existed: existed, Count: len(*state.clusters)}
	}
	next := *state.generation + 1
	*state.generation = next
	if existed && clusterInfoEqual(current, info) {
		return clusterAddResult{Existed: true, Count: len(*state.clusters)}
	}
	(*state.clusters)[info.ID] = info
	state.revisions[info.ID] = *state.generation
	return clusterAddResult{Changed: true, Existed: existed, Count: len(*state.clusters)}
}

func emitAddedCluster(info ClusterInfo, existed bool, count int, metrics *Metrics, emit func(ClusterEvent)) {
	metrics.NilSafeSetClusters(float64(count))
	metrics.NilSafeIncReconcile()
	eventType := EventAdded
	if existed {
		eventType = EventUpdated
	}
	emit(ClusterEvent{Type: eventType, Cluster: info})
}

func clusterInfoEqual(left, right ClusterInfo) bool {
	return left.ID == right.ID &&
		left.RegistrationUID == right.RegistrationUID &&
		left.MCPEndpoint == right.MCPEndpoint &&
		left.ToolPrefix == right.ToolPrefix &&
		left.Namespace == right.Namespace &&
		reflect.DeepEqual(left.Labels, right.Labels)
}

func clusterMapEqual(left, right map[string]ClusterInfo) bool {
	if len(left) != len(right) {
		return false
	}
	for id, leftInfo := range left {
		rightInfo, ok := right[id]
		if !ok || !clusterInfoEqual(leftInfo, rightInfo) {
			return false
		}
	}
	return true
}

func objectUID(obj interface{}) string {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return ""
	}
	return string(u.GetUID())
}

// CurrentRegistrationGuard provides the short critical section used by cache
// repair and commit operations. The callback runs only while the requested
// registration UID and revision are still current.
type CurrentRegistrationGuard interface {
	Snapshot(clusterID string) (RegistrationSnapshot, bool)
	WithCurrent(context.Context, string, string, uint64, func(ClusterInfo) error) error
}

// ClusterEvent represents a change in the cluster registry.
type ClusterEvent struct {
	Type    EventType
	Cluster ClusterInfo
}

// EventType classifies cluster registry events.
type EventType string

const (
	EventAdded   EventType = "Added"
	EventUpdated EventType = "Updated"
	EventDeleted EventType = "Deleted"
)

// ToolPrefixResolver resolves the gateway-specific tool prefix for a cluster.
// Implementations typically wrap a ClusterRegistry and return ClusterInfo.ToolPrefix.
// When nil or returning empty, callers fall back to the EAIGW "{clusterID}__" convention.
type ToolPrefixResolver interface {
	ToolPrefixFor(clusterID string) string
}

// ClusterQuerier provides read-only access to discovered managed clusters.
// Split out from ClusterRegistry for ISP (GO-ANTIPATTERN-AUDIT-2026-07-01
// Wave 0b) — most consumers (tools, config resolvers) only ever query the
// registry and never manage its watcher lifecycle.
type ClusterQuerier interface {
	// List returns all currently known managed clusters.
	List() []ClusterInfo
	// Get returns info for a specific cluster by ID, or false if not found.
	Get(clusterID string) (ClusterInfo, bool)
	// WatchClusters returns a channel that receives cluster change events.
	// The channel is closed when the registry stops.
	WatchClusters() <-chan ClusterEvent
	// Ready reports whether the registry has completed at least one successful sync.
	Ready() bool
}

// ClusterRegistryLifecycle manages the registry's background watcher. Split
// out from ClusterRegistry for ISP (GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 0b)
// — only the owning binary (e.g. cmd/fleetmetadatacache) starts/stops the
// watcher; every other consumer only needs ClusterQuerier.
type ClusterRegistryLifecycle interface {
	// Start begins watching for MCP Gateway CRDs.
	Start(ctx context.Context) error
	// Stop halts the watcher and closes subscriber channels.
	Stop()
}

// ClusterRegistry provides access to discovered managed clusters and
// manages the underlying watcher lifecycle. Kept as a named union — rather
// than inlining the two interfaces at call sites — so existing implementers
// (EAIGWRegistry, KuadrantRegistry) and mocks (which already implement
// every method) need no changes (GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 0b;
// see docs/architecture/audits for rationale).
type ClusterRegistry interface {
	ClusterQuerier
	ClusterRegistryLifecycle
}
