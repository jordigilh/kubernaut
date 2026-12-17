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

package fmc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	ScopeCheckPath = "/api/v1/scope/check"
	// scopeCheckResponseHeadroom and scopeCheckRequestBudget (#2858): the
	// upstream HTTP client wraps a scope check in scopeCheckRetryCeiling
	// (2s), but that bound is CLIENT-side; the server-side request context
	// carries no deadline, so a late proof change could admit a fresh
	// recovery window the caller can no longer wait for. The handler bounds
	// the whole check with a trusted request deadline derived from the
	// ceiling minus response-writing headroom: the fenced read's re-read
	// cycle then clamps to the time the caller actually has left
	// (scopecache.rereadFencedStatus), and the typed unavailable response
	// reaches the caller before its timer.
	scopeCheckResponseHeadroom = 200 * time.Millisecond
	scopeCheckRequestBudget    = scopeCheckRetryCeiling - scopeCheckResponseHeadroom
	// ClustersPath lists known clusters, for real scope-check/cluster-list
	// data queries. DD-PLATFORM-010 (Issue #2169) moved HTTPClient.Ping's
	// target off this path -- see ReadyzPath -- because #1993/DD-AUTH-014
	// added TokenReview+SAR auth to the whole apiMux, including this path,
	// making it an expensive and semantically wrong health-check target.
	ClustersPath = "/api/v1/clusters"
	// HealthzPath is FMC's liveness endpoint. Served exclusively on the
	// dedicated health port (Issue #1683 3-port split) -- kubelet-only by
	// design (DD-FLEET-004); never registered on the API mux.
	HealthzPath = "/healthz"
	// ReadyzPath is FMC's cross-service readiness endpoint (DD-PLATFORM-010,
	// Issue #2169): registered as a second, unauthenticated top-level route
	// on the apiMux (outside authMiddleware.Handler's wrap), reusing the
	// exact same ReadyzHandler that also backs the kubelet probe on the
	// dedicated health port. HTTPClient.Ping targets this path instead of
	// ClustersPath so GW/RO's readiness gate (Issue #1553/ADR-068) no
	// longer pays a live TokenReview/SAR round-trip on every poll.
	ReadyzPath = "/readyz"
)

// Handler serves the FMC REST API for federated scope checks and cluster listing.
// ADR-068: GW/RO query this API instead of connecting to Valkey directly.
type Handler struct {
	checker   scope.ScopeChecker
	registry  registry.ClusterRegistry
	inventory inventory.Reader
	logger    logr.Logger
}

// NewHandler creates an FMC API handler with the given dependencies.
// The checker is typically a *scopecache.Client wrapping the Valkey backend.
func NewHandler(checker scope.ScopeChecker, reg registry.ClusterRegistry, logger logr.Logger) *Handler {
	return &Handler{
		checker:  checker,
		registry: reg,
		logger:   logger.WithName("fmc-api"),
	}
}

// NewHandlerWithInventory creates an FMC API handler that also serves the
// bounded managed-resource inventory projection (DD-FLEET-017 D2.1). The
// inventory routes are registered only when a reader is supplied, so a
// deployment that serves no projection keeps its previous route surface.
func NewHandlerWithInventory(checker scope.ScopeChecker, reg registry.ClusterRegistry, reader inventory.Reader, logger logr.Logger) *Handler {
	handler := NewHandler(checker, reg, logger)
	handler.inventory = reader
	return handler
}

// RegisterRoutes adds the FMC API routes to the given ServeMux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc(ScopeCheckPath, h.handleScopeCheck)
	mux.HandleFunc(ClustersPath, h.handleListClusters)
	if h.inventory != nil {
		mux.HandleFunc(InventoryPath, h.handleInventoryList)
		mux.HandleFunc(InventoryPath+"/", h.handleInventoryGet)
	}
}

// scopeCheckIdentityInvalid gates malformed scope-check inputs (extracted
// from handleScopeCheck). #2592 (SI-10): a missing or partial GVK is a
// permanent input defect and must be a 400, never a retryable 503 or a
// final managed=false. Group is optional (core API); version is mandatory.
func scopeCheckIdentityInvalid(resource scope.ResourceIdentity) bool {
	if resource.ClusterID == "" || resource.Kind == "" || resource.Name == "" ||
		len(validation.IsDNS1123Subdomain(resource.ClusterID)) != 0 ||
		len(validation.IsDNS1123Subdomain(resource.Name)) != 0 ||
		(resource.Namespace != "" && len(validation.IsDNS1123Label(resource.Namespace)) != 0) {
		return true
	}
	_, err := scope.GVKForIdentity(resource)
	return err != nil
}

// handleScopeCheck checks whether a resource on a remote cluster is managed.
//
//	GET /api/v1/scope/check?cluster={clusterID}&group={g}&version={v}&kind={k}&namespace={ns}&name={n}
//	-> 200 verified state/provenance; nonverified domain outcomes use 4xx/503
//	-> 400 if required params missing
//	-> 405 if not GET
func (h *Handler) handleScopeCheck(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}

	q := r.URL.Query()
	resource := scope.ResourceIdentity{
		ClusterID: q.Get("cluster"),
		Group:     q.Get("group"),
		Version:   q.Get("version"),
		Kind:      q.Get("kind"),
		Namespace: q.Get("namespace"),
		Name:      q.Get("name"),
	}

	if scopeCheckIdentityInvalid(resource) {
		h.writeScope(w, http.StatusBadRequest, scope.ScopeResult{State: scope.ScopeInvalid, Provenance: scope.ScopeSourceUnavailable})
		return
	}

	if _, known := h.registry.Get(resource.ClusterID); !known {
		// #2660 n5: unknown cluster and registry-not-ready are different
		// operational causes; keep them distinguishable in the log and the
		// internal Reason instead of one shared message.
		h.logger.V(1).Info("scope check rejected: unknown cluster",
			"reason", "cluster_unknown",
			"cluster", resource.ClusterID, "kind", resource.Kind, "name", resource.Name)
		// A cluster missing from the registry is an unavailable check, not a
		// completed managed=false determination — the two must stay
		// distinguishable on the wire (SC-7), mirroring the checker-error
		// lane below. Gateway/RO's HTTPClient retries with backoff and fails
		// safe if retries are exhausted.
		h.writeScope(w, http.StatusServiceUnavailable, scope.ScopeResult{
			State: scope.ScopeUnavailable, Provenance: scope.ScopeSourceUnavailable, Reason: "cluster_unknown",
		})
		return
	}
	if !h.registry.Ready() {
		h.logger.V(1).Info("scope check rejected: fleet registry not ready",
			"reason", "registry_not_ready",
			"cluster", resource.ClusterID, "kind", resource.Kind, "name", resource.Name)
		h.writeScope(w, http.StatusServiceUnavailable, scope.ScopeResult{
			State: scope.ScopeUnavailable, Provenance: scope.ScopeSourceUnavailable, Reason: "registry_not_ready",
		})
		return
	}

	// #2858: bound the whole check with the trusted request deadline so the
	// recovery budget is admitted and bounded by the time the caller has
	// left, not a fresh 1s window.
	ctx, cancel := context.WithTimeout(r.Context(), scopeCheckRequestBudget)
	defer cancel()
	result, err := h.checker.Check(ctx, resource)
	if err == nil {
		err = result.Validate()
	}
	if err != nil {
		h.logger.Error(err, "scope check failed",
			"cluster", resource.ClusterID, "kind", resource.Kind, "name", resource.Name)
		// Issue #54 fleet E2E RCA (CI run 30464667745): a checker error (e.g.
		// context canceled/deadline exceeded under FMC resource pressure) is
		// a failed *check*, not a completed check that determined "not
		// managed" -- those must not be wire-indistinguishable. 503 lets
		// HTTPClient (Gateway/RO) retry with backoff instead of the caller
		// silently, permanently treating a transient blip as a final
		// unmanaged determination. If retries are exhausted there,
		// HTTPClient still fails safe to managed=false (SC-7 unchanged).
		//
		// #2787: preserve the checker's typed Reason (e.g.
		// registration_unavailable, partition_unavailable) from the result
		// it returned alongside the error — the scopecache client returns
		// both — instead of discarding it into an empty unavailable.
		//
		// #2858 reason taxonomy note: a partition that becomes unavailable
		// mid-check (inside the registration guard) is re-read against the
		// fresh partition state, bounded by the fenced-read attempt cap.
		// When the rotation persists through the cap, the outcome is the
		// retryable registration_changed result (an instability signal,
		// not an operational state). A single rotation whose re-read finds
		// the partition gone still surfaces partition_unavailable with a
		// nil error on the completed-result path; site-1 unavailability
		// before any read keeps partition_unavailable.
		fallback := scope.ScopeResult{State: scope.ScopeUnavailable, Provenance: scope.ScopeSourceUnavailable}
		if result.State == scope.ScopeUnavailable && result.Reason != "" {
			fallback.Reason = result.Reason
		}
		h.writeScope(w, http.StatusServiceUnavailable, fallback)
		return
	}

	h.writeScope(w, scopeStatus(result.State), result)
}

// DD-FLEET-015: status and enum are one authorization boundary.
func scopeStatus(state scope.ScopeState) int {
	switch state {
	case scope.ScopeVerifiedManaged, scope.ScopeVerifiedUnmanaged:
		return http.StatusOK
	case scope.ScopeInvalid, scope.ScopeUnsupported:
		return http.StatusUnprocessableEntity
	case scope.ScopeUnauthorized:
		return http.StatusForbidden
	default:
		return http.StatusServiceUnavailable
	}
}

func (h *Handler) writeScope(w http.ResponseWriter, status int, result scope.ScopeResult) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(scopeWireResponse{
		State: result.State, Provenance: result.Provenance, Reason: scopeWireReason(result),
	}); err != nil {
		h.logger.Error(err, "write scope response")
	}
}

// scopeWireResponse is the FMC scope-check wire body. scope.ScopeResult's
// Reason is json:"-" (internal), so the reason is carried explicitly here.
type scopeWireResponse struct {
	State      scope.ScopeState  `json:"state"`
	Provenance scope.ScopeSource `json:"provenance"`
	Reason     string            `json:"reason,omitempty"`
}

// scopeWireReason gates the reason to the unavailable lane: pre-#2787
// strict decoders reject unknown members, and an old client that
// decode-fails a PERMANENT 4xx would map it to a retryable protocol
// error, retrying a defect (#2592's never-retry-a-defect mandate).
// Remote permanent outcomes that lose their reason here are
// re-classified client-side by FederatedScopeChecker.remotePermanentReason.
func scopeWireReason(result scope.ScopeResult) string {
	if result.State == scope.ScopeUnavailable {
		return result.Reason
	}
	return ""
}

// ClusterListResponse is the JSON response for cluster listing.
type ClusterListResponse struct {
	Clusters []ClusterInfoResponse `json:"clusters"`
}

// ClusterInfoResponse represents a single cluster in the list response.
// ID-only (issue #1651): cluster display names are non-unique and unsafe
// for disambiguation, so only the unique ID is surfaced.
type ClusterInfoResponse struct {
	ID string `json:"id"`
}

// handleListClusters returns all clusters known to the FMC cluster registry.
//
//	GET /api/v1/clusters
//	-> 200 {"clusters": [{"id": "..."}, ...]}
//	-> 405 if not GET
func (h *Handler) handleListClusters(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}

	clusters := h.registry.List()
	resp := ClusterListResponse{
		Clusters: make([]ClusterInfoResponse, 0, len(clusters)),
	}
	for _, c := range clusters {
		resp.Clusters = append(resp.Clusters, ClusterInfoResponse{
			ID: c.ID,
		})
	}

	writeJSON(w, resp)
}

// handleInventoryList serves one bounded page of the managed-resource
// projection (DD-FLEET-017 D2.1).
//
//	GET /api/v1/inventory/managed-resources?cluster_id=...&limit=...&cursor=...
//	-> 200 success/empty page with freshness derived from the proof
//	-> 400 malformed cursor or filter (the only caller error)
//	-> 503 partial/unavailable state-only
//	-> 405 if not GET
func (h *Handler) handleInventoryList(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	query := r.URL.Query()
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			h.writeInventoryFailure(w, http.StatusBadRequest, "limit is not a number")
			return
		}
		limit = parsed
	}
	filters := inventory.Filters{
		ClusterID:  query.Get("cluster_id"),
		Namespace:  query.Get("namespace"),
		Group:      query.Get("group"),
		Version:    query.Get("version"),
		Kind:       query.Get("kind"),
		Name:       query.Get("name"),
		ResourceID: query.Get("resource_id"),
		Cursor:     query.Get("cursor"),
		Limit:      limit,
	}
	page, err := h.inventory.List(r.Context(), filters)
	h.writeInventoryPage(w, page, err)
}

// handleInventoryGet serves one exact managed resource by opaque ID.
//
//	GET /api/v1/inventory/managed-resources/{resourceID}?cluster_id=...
//	-> 200 canonical resource
//	-> 400 malformed ID or cluster filter
//	-> 404 absent, invisible, or cross-cluster
//	-> 503 unproven partition or identity mismatch
//	-> 405 if not GET
func (h *Handler) handleInventoryGet(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	resourceID := strings.TrimPrefix(r.URL.Path, InventoryPath+"/")
	if resourceID == "" || strings.Contains(resourceID, "/") {
		h.writeInventoryFailure(w, http.StatusNotFound, "inventory resource not found")
		return
	}
	clusterID := r.URL.Query().Get("cluster_id")
	if err := inventory.ValidateResourceID(resourceID); err != nil {
		h.writeInventoryFailure(w, http.StatusBadRequest, "resource_id is not a valid opaque ID")
		return
	}
	if _, err := (inventory.Filters{ClusterID: clusterID}).Normalize(); err != nil {
		h.writeInventoryFailure(w, http.StatusBadRequest, "cluster_id is required")
		return
	}
	resource, err := h.inventory.Get(r.Context(), clusterID, resourceID)
	switch {
	case errors.Is(err, inventory.ErrInvalidFilter):
		h.writeInventoryFailure(w, http.StatusBadRequest, "invalid inventory filter")
		return
	case errors.Is(err, inventory.ErrNotFound):
		h.writeInventoryFailure(w, http.StatusNotFound, "inventory resource not found")
		return
	case err != nil:
		h.logger.Error(err, "inventory exact read failed", "cluster", clusterID)
		h.writeInventoryJSON(w, http.StatusServiceUnavailable, inventory.StateOnly(inventory.StateUnavailable))
		return
	}
	if err := resource.Validate(); err != nil {
		h.logger.Error(err, "inventory exact read returned an invalid resource", "cluster", clusterID)
		h.writeInventoryJSON(w, http.StatusServiceUnavailable, inventory.StateOnly(inventory.StateUnavailable))
		return
	}
	h.writeInventoryJSON(w, http.StatusOK, resource)
}

// writeInventoryPage maps a page and its error to the DD-FLEET-017 §6 wire
// contract. A page is never written without passing Page.Validate: a decoded
// page that breaks the contract is replaced by a state-only failure.
func (h *Handler) writeInventoryPage(w http.ResponseWriter, page inventory.Page, err error) {
	if errors.Is(err, inventory.ErrInvalidFilter) {
		h.writeInventoryFailure(w, http.StatusBadRequest, "invalid inventory filter")
		return
	}
	if errors.Is(err, inventory.ErrNotFound) {
		h.writeInventoryJSON(w, http.StatusNotFound, inventory.StateOnly(inventory.StateNotFound))
		return
	}
	if err != nil {
		h.logger.V(1).Info("inventory projection is not complete", "state", page.State, "reason", err.Error())
	}
	if page.Validate() != nil {
		h.writeInventoryJSON(w, http.StatusServiceUnavailable, inventory.StateOnly(inventory.StateUnavailable))
		return
	}
	h.writeInventoryJSON(w, inventoryWireStatus(page.State), page)
}

// inventoryWireStatus mirrors the existing FMC status mapping: only a
// malformed caller input is a 4xx, every unproven state is a state-only 503.
func inventoryWireStatus(state inventory.State) int {
	switch state {
	case inventory.StateSuccess, inventory.StateEmpty:
		return http.StatusOK
	case inventory.StateForbidden:
		return http.StatusForbidden
	case inventory.StateNotFound:
		return http.StatusNotFound
	default:
		return http.StatusServiceUnavailable
	}
}

// inventoryError is the bounded failure envelope for a 4xx inventory request.
// The shared inventory.State enum has no caller-error value, so an invalid
// request is reported without pretending to be a page.
type inventoryError struct {
	Error string `json:"error"`
}

func (h *Handler) writeInventoryFailure(w http.ResponseWriter, status int, message string) {
	h.writeInventoryJSON(w, status, inventoryError{Error: message})
}

func (h *Handler) writeInventoryJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		h.logger.Error(err, "write inventory response")
	}
}

// Pinger checks connectivity to a backend store.
type Pinger interface {
	Ping(ctx context.Context) error
}

// readyzPingTimeout bounds how long ReadyzHandler waits on the backend Ping
// before reporting 503. The incoming request context (a Kubernetes kubelet
// probe, or a direct client call) carries no deadline of its own, and
// Issue #1683 moved /readyz onto pkg/shared/health.NewHealthServer, whose
// WriteTimeout (10s) will forcibly reset the TCP connection if the handler
// is still blocked when it fires -- turning a detectable dependency outage
// (503) into an opaque "connection reset by peer" for the caller. Bounding
// the ping here keeps the probe's own failure mode observable (SI-4: no
// silent hang, matching "no silent false-healthy") regardless of server
// timeout configuration.
const readyzPingTimeout = 3 * time.Second

// ReadyzHandler returns an http.HandlerFunc that checks startup readiness
// and backend connectivity. Used for the Kubernetes readiness probe.
func ReadyzHandler(ready func() bool, pinger Pinger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), readyzPingTimeout)
		defer cancel()
		if err := pinger.Ping(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("valkey unreachable"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}
}

// requireGET returns 405 and false if the request is not GET.
func requireGET(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	return true
}

// writeJSON writes a 200 OK JSON response. All current call sites in this
// package are success paths; non-2xx responses use http.Error/WriteHeader
// directly (see requireGET, the readiness check above).
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(v)
}
