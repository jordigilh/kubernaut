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

// Package clusterread implements the authenticated, read-only Console
// fleet-registry cluster projection described by DD-AF-020 (Issue #2750,
// BR-API-021). It projects registry identity and classification only — no
// operational health, provider, Kubernetes version, node count, last-seen or
// remediation state is exposed or inferred — and fails closed on every
// unavailable input.
package clusterread

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
)

const (
	// ListCapability is the named SAR capability authorizing the Console
	// cluster list read (#2584/#2604 persona-scoped pattern, AC-6).
	ListCapability = "kubernaut_list_fleet_clusters"
	// GetCapability is the named SAR capability authorizing one exact
	// Console cluster detail read.
	GetCapability = "kubernaut_get_fleet_cluster"
	// SourceName is the provenance string surfaced in every response
	// envelope; the Console renders it verbatim.
	SourceName = "fleet-cluster-registry"
	// ClassificationLabel is the registry label convention carrying the
	// cluster business classification (BR-FLEET-003 / #1511 — the bare
	// `environment` label the SP cluster Rego rule reads via
	// input.cluster.labels.environment and the fleet E2E backends carry).
	// An absent label is an explicit missing field, never a default value.
	ClassificationLabel = "environment"
	// TopologyFleet is the only topology this read is offered for; local
	// and unknown topologies fail closed unavailable (issue #2750).
	TopologyFleet = "fleet"
)

// unassessedOperationalFields are the explicitly out-of-scope operational
// dimensions the detail read records as unassessed. They are listed, never
// inferred from registry identity (screen-contracts.md clusters.detail).
var unassessedOperationalFields = []string{
	"provider", "kubernetes_version", "node_count", "last_seen", "health",
}

// ErrInvalidClusterID reports a malformed cluster reference. It is a
// permanent caller defect (SI-10), never a retryable state.
var ErrInvalidClusterID = errors.New("invalid cluster id")

// RegistrySource is the narrow fleet-registry seam consumed by the
// projection. registry.ClusterQuerier satisfies it; tests use stubs. It
// intentionally carries no watch or lifecycle surface.
type RegistrySource interface {
	List() []registry.ClusterInfo
	Get(clusterID string) (registry.ClusterInfo, bool)
	Ready() bool
}

// Authorizer performs the named Console capability SAR. auth.SARChecker
// implements it.
type Authorizer interface {
	Check(ctx context.Context, user string, groups []string, capability string) (bool, error)
}

// Dependencies are the narrow source and authorization seams used by Service.
type Dependencies struct {
	Registry   RegistrySource
	Authorizer Authorizer
	Auditor    audit.Emitter
	Logger     logr.Logger
}

// Service owns the Console cluster projection boundary. It never exposes
// source registry objects (MCP endpoints, tool prefixes, registration
// namespace or arbitrary labels) and never substitutes another record for an
// unknown reference.
type Service struct {
	dependencies Dependencies
}

// NewService creates a read-only Console cluster projection service.
func NewService(deps Dependencies) (*Service, error) {
	if deps.Logger.GetSink() == nil {
		deps.Logger = logr.Discard()
	}
	return &Service{dependencies: deps}, nil
}

// ClusterRecord is the sanitized identity/classification projection for one
// fleet cluster. Classification is nil when the registry carries no
// classification label; MissingFields names every absent field explicitly.
type ClusterRecord struct {
	ClusterID      string   `json:"cluster_id"`
	Classification *string  `json:"classification"`
	MissingFields  []string `json:"missing_fields"`
}

// ClusterPage is the typed list response envelope.
type ClusterPage struct {
	State        inventory.State             `json:"state"`
	Source       string                      `json:"source"`
	ObservedAt   time.Time                   `json:"observed_at"`
	Freshness    inventory.Freshness         `json:"freshness"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Topology     string                      `json:"topology"`
	Items        []ClusterRecord             `json:"items,omitempty"`
}

// ClusterDetail is the typed exact-reference response envelope.
type ClusterDetail struct {
	State        inventory.State             `json:"state"`
	Source       string                      `json:"source"`
	ObservedAt   time.Time                   `json:"observed_at"`
	Freshness    inventory.Freshness         `json:"freshness"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Topology     string                      `json:"topology"`
	Cluster      ClusterRecord               `json:"cluster"`
}

// ListClusters returns the permission-scoped registry identities for the
// caller's fleet scope. The registry snapshot is all-or-nothing: a registry
// that has not completed sync fails closed unavailable and is never served
// as a partial or empty page.
func (s *Service) ListClusters(ctx context.Context, user *auth.UserIdentity) (page ClusterPage, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !policyread.AuditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleClusterListRead, "", state)
		}
	}()

	if err = s.authorize(ctx, user, ListCapability); err != nil {
		state = policyread.StateOf(err)
		return stateOnlyPage(state), err
	}
	registryReady, err := s.registryReady()
	if err != nil {
		state = policyread.StateOf(err)
		return stateOnlyPage(state), err
	}

	observedAt := time.Now().UTC()
	clusters := registryReady.List()
	if err := reservedCollision(clusters); err != nil {
		state = inventory.StateUnavailable
		return stateOnlyPage(state), &policyread.StateError{State: inventory.StateUnavailable, Err: err}
	}
	page = ClusterPage{
		State:        inventory.StateSuccess,
		Source:       SourceName,
		ObservedAt:   observedAt,
		Freshness:    inventory.Freshness{State: inventory.FreshnessFresh, AsOf: observedAt},
		Completeness: inventory.CompletenessComplete,
		Topology:     TopologyFleet,
		Items:        make([]ClusterRecord, 0, len(clusters)),
	}
	for _, info := range clusters {
		page.Items = append(page.Items, recordFor(info))
	}
	sort.Slice(page.Items, func(i, j int) bool { return page.Items[i].ClusterID < page.Items[j].ClusterID })
	if len(page.Items) == 0 {
		page.State = inventory.StateEmpty
	}
	state = page.State
	return page, nil
}

// GetCluster returns the exact registry identity/classification for one
// referenced cluster. An unknown or out-of-scope reference fails closed
// not_found and never falls back to another record or the list; a registry
// that cannot answer fails closed unavailable.
func (s *Service) GetCluster(ctx context.Context, user *auth.UserIdentity, clusterID string) (detail ClusterDetail, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !policyread.AuditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleClusterGetRead, clusterID, state)
		}
	}()

	if err = validateClusterID(clusterID); err != nil {
		return stateOnlyDetail(inventory.StateUnavailable), err
	}
	if err = s.authorize(ctx, user, GetCapability); err != nil {
		state = policyread.StateOf(err)
		return stateOnlyDetail(state), err
	}
	registryReady, err := s.registryReady()
	if err != nil {
		state = policyread.StateOf(err)
		return stateOnlyDetail(state), err
	}

	info, found := registryReady.Get(clusterID)
	if !found {
		state = inventory.StateNotFound
		return stateOnlyDetail(state), &policyread.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}

	observedAt := time.Now().UTC()
	detail = ClusterDetail{
		State:        inventory.StateSuccess,
		Source:       SourceName,
		ObservedAt:   observedAt,
		Freshness:    inventory.Freshness{State: inventory.FreshnessFresh, AsOf: observedAt},
		Completeness: inventory.CompletenessComplete,
		Topology:     TopologyFleet,
		Cluster:      recordFor(info),
	}
	state = detail.State
	return detail, nil
}

// EmitReadAudit records the final outcome of an HTTP-served Console cluster
// read, mirroring policyread.Service.EmitReadAudit: the handler emits exactly
// one event for the final HTTP outcome.
func (s *Service) EmitReadAudit(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, clusterID string, state inventory.State) {
	s.emitRead(ctx, user, eventType, clusterID, state)
}

func (s *Service) authorize(ctx context.Context, user *auth.UserIdentity, capability string) error {
	if user == nil || user.Username == "" {
		return &policyread.StateError{State: inventory.StateForbidden, Err: errors.New("authentication required")}
	}
	if user.IsServiceAccount {
		return &policyread.StateError{State: inventory.StateForbidden, Err: errors.New("service account is not permitted on Console reads")}
	}
	if s.dependencies.Authorizer == nil {
		return &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("console authorizer unavailable")}
	}
	allowed, err := s.dependencies.Authorizer.Check(ctx, user.Username, user.Groups, capability)
	if err != nil {
		return &policyread.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("console capability check: %w", err)}
	}
	if !allowed {
		return &policyread.StateError{State: inventory.StateForbidden, Err: errors.New("console capability denied")}
	}
	return nil
}

// registryReady returns the source when the fleet topology is wired and the
// registry has completed at least one sync; every other state fails closed
// unavailable and never degrades to a local or empty answer.
func (s *Service) registryReady() (RegistrySource, error) {
	if s.dependencies.Registry == nil {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("fleet cluster registry unavailable (fleet topology required)")}
	}
	if !s.dependencies.Registry.Ready() {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("fleet cluster registry not ready")}
	}
	return s.dependencies.Registry, nil
}

// recordFor projects one registry entry. Internal registry fields (MCP
// endpoint, tool prefix, registration namespace, arbitrary labels) are
// deliberately dropped; only the classification label convention is read.
// Key presence, not value emptiness, decides classification: an empty
// label value is faithfully reported as a present-but-empty string (never
// a fake missing value), and only an absent label is recorded in
// missing_fields.
func recordFor(info registry.ClusterInfo) ClusterRecord {
	record := ClusterRecord{
		ClusterID:     info.ID,
		MissingFields: append([]string(nil), unassessedOperationalFields...),
	}
	if classification, ok := info.Labels[ClassificationLabel]; ok {
		record.Classification = &classification
	} else {
		record.MissingFields = append(record.MissingFields, "classification")
	}
	return record
}

func validateClusterID(clusterID string) error {
	if clusterID == "" {
		return fmt.Errorf("%w: empty", ErrInvalidClusterID)
	}
	// The hub-local sentinel is reserved by the Console read contract
	// (DD-AF-018) and is never a fleet cluster identity: referencing it here
	// fails closed instead of aliasing a colliding registry record onto the
	// hub-local identity space (issue #2792, DD-AF-022, AC-4).
	if clusterID == registry.ReservedHubClusterID {
		return fmt.Errorf("%w: %q is reserved for the hub cluster and is not a fleet cluster identity", ErrInvalidClusterID, clusterID)
	}
	for _, r := range clusterID {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
		default:
			return fmt.Errorf("%w: unsupported character %q", ErrInvalidClusterID, r)
		}
	}
	if len(clusterID) > 253 {
		return fmt.Errorf("%w: exceeds 253 characters", ErrInvalidClusterID)
	}
	return nil
}

func stateOnlyPage(state inventory.State) ClusterPage {
	return ClusterPage{State: state, Source: SourceName, Completeness: inventory.CompletenessPartial}
}

// reservedCollision reports a registry snapshot entry that collides with the
// reserved hub-local sentinel (#2792, DD-AF-022). Defense in depth: registry
// extractors reject colliding registrations, but the RegistrySource seam is
// pluggable, so a snapshot that still carries the reserved ID fails the whole
// list closed (all-or-nothing, like every other registry defect) instead of
// silently omitting the colliding record or serving it as a fleet cluster.
func reservedCollision(clusters []registry.ClusterInfo) error {
	for _, info := range clusters {
		if info.ID == registry.ReservedHubClusterID {
			return fmt.Errorf("fleet registry carries cluster %q reserved for the hub cluster: %w",
				registry.ReservedHubClusterID, registry.ErrReservedClusterID)
		}
	}
	return nil
}

func stateOnlyDetail(state inventory.State) ClusterDetail {
	return ClusterDetail{State: state, Source: SourceName, Completeness: inventory.CompletenessPartial}
}

func (s *Service) emitRead(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, clusterID string, state inventory.State) {
	if s.dependencies.Auditor == nil {
		return
	}
	detail := map[string]string{
		"result_state": string(state),
		"operation":    "read",
	}
	// An invalid cluster reference (e.g. adversarial overlong input) is
	// recorded without the cluster identity rather than dropped: the DS
	// payload schema bounds cluster_id at 253 characters, so echoing a
	// malformed reference would fail DataStorage-side validation and lose
	// the AU-2/AU-3 record of the attempt itself.
	if clusterID != "" && validateClusterID(clusterID) == nil {
		detail["cluster_id"] = clusterID
	} else {
		clusterID = ""
	}
	event := &audit.Event{Type: eventType, RequestID: requestIDFromContext(ctx), CorrelationID: requestIDFromContext(ctx), ClusterID: clusterID, Detail: detail}
	if user != nil {
		event.UserID = user.Username
	}
	s.dependencies.Auditor.Emit(ctx, event)
}

func requestIDFromContext(ctx context.Context) string {
	return policyread.RequestIDFromContext(ctx)
}
