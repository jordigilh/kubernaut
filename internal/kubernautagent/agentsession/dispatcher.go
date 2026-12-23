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

package agentsession

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	isv1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	kaaudit "github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// dispatchLeaseDuration is the coordination/v1 Lease duration used for
// dispatch-ownership (BR-AA-KA-065.3): long enough that a healthy,
// actively-renewed investigation is never mistaken for stale, short enough
// that a crashed replica's AgentSession is reclaimed within a bounded
// window (DD-AA-KA-001's "KA pod-restart mid-dispatch" recovery case).
const dispatchLeaseDuration = 15 * time.Minute

// dispatchLeaseRenewInterval is how often the owning replica refreshes its
// dispatch Lease while an investigation (or a deferred-interactive pending
// wait) is in flight.
const dispatchLeaseRenewInterval = dispatchLeaseDuration / 3

// agentEpochLeaseDuration is deliberately much shorter than the dispatch
// Lease. It is the failure detector's liveness window: a replacement KA can
// safely take over a dispatch Lease after the old process stops renewing its
// epoch Lease, without waiting for the 15-minute work Lease to expire.
const agentEpochLeaseDuration = 30 * time.Second

const agentEpochLeaseRenewInterval = agentEpochLeaseDuration / 3

const agentEpochLeaseLabel = "kubernaut.ai/agent-epoch"

const agentEpochLeaseValue = "true"

const epochAwareDispatchLeaseAnnotation = "kubernaut.ai/epoch-aware"

// defaultResyncInterval is how often a non-terminal AgentSession is
// re-Reconciled even with no new watch event (Reconcile's own
// ctrl.Result{RequeueAfter: ...}, #2231 / DD-AA-KA-001 Amendment -- the
// per-object successor to the retired ticker-driven resync's blanket List).
// Needed for two reasons a pure watch-driven Reconcile would not otherwise
// cover on its own: (1) it drives the stale dispatch-Lease reclaim path
// (isLeaseStale) for a long-Investigating AgentSession whose owning replica
// crashed -- without a periodic revisit, nothing re-examines an
// Investigating AgentSession once its initial Create/Update has been
// reconciled, and (2) it self-enforces an expired Spec.TimesOutAt deadline
// (isTimedOut) even when nothing else changes the object in the meantime.
const defaultResyncInterval = 30 * time.Second

// dispatchCleanupFinalizer is agentsessionv1.DispatchCleanupFinalizer,
// aliased locally for readability. See that constant's doc comment for the
// full rationale and the CI-confirmed failure mode (AF's structurally
// identical prior design, DD-AA-KA-001's "Post-merge correction" amendment)
// this replaces the old raw watch.Deleted handling to avoid.
const dispatchCleanupFinalizer = agentsessionv1.DispatchCleanupFinalizer

// listTimeout bounds the one-shot List/Get/Create/Update calls this
// Dispatcher makes outside of the long-lived Watch itself (resync's List,
// dispatch-Lease acquisition/reclaim). Mirrors renewDispatchLease's existing
// per-call timeout; see buildAgentSessionDispatcherClient's doc comment for
// why this can't just be a blanket rest.Config.Timeout on the client.
const listTimeout = 10 * time.Second

// InvestigationRunner abstracts the investigation entry point (mirrors
// internal/kubernautagent/server.InvestigationRunner without importing that
// package, to keep the dispatcher decoupled from the retired HTTP handler).
type InvestigationRunner interface {
	Investigate(ctx context.Context, signal katypes.SignalContext) (*katypes.InvestigationResult, error)
}

// Dispatcher is a controller-runtime Reconciler for AgentSession (#2231 /
// DD-AA-KA-001 Amendment: superseding this type's original raw
// crclient.WithWatch watch loop). Every actual API read/write inside
// Reconcile/reconcileDelete/tryDispatch/etc. still goes through Dispatcher's
// own client field -- the same uncached, direct client used since
// DD-AA-KA-001 (buildAgentSessionDispatcherClient,
// cmd/kubernautagent/agentsession_wiring.go) -- preserving the
// dispatch-Lease race's existing consistency semantics unchanged; only
// event *delivery* (watch -> workqueue -> Reconcile) moves onto a
// controller-runtime Manager's informer/cache, registered via
// SetupWithManager. Races other KA replicas for a per-AgentSession dispatch
// Lease, and launches exactly one investigation per AgentSession via the
// existing session.Manager.
type Dispatcher struct {
	client         crclient.WithWatch
	namespace      string
	holderIdentity string
	sessions       *session.Manager
	investigator   InvestigationRunner
	logger         logr.Logger
	resyncInterval time.Duration
	auditStore     kaaudit.AuditStore
	epochLeaseName string

	// dispatchedMu guards dispatched, the remediationID -> AgentSession
	// key/session identity map that lets OnTerminal/OnInteractiveUpgrade (registered
	// on session.Manager as hooks, DD-AA-KA-001 Amendment Gap 2) resolve
	// which CRD to write without threading an ObjectKey through
	// session.Manager itself, which has no CRD awareness. It also guards
	// pending (#2896 finding 2), the remediationID -> pendingPublication
	// map of terminal snapshots whose AgentSession status write has not
	// been acknowledged yet; see OnTerminal's doc comment. Neither map is
	// ever read or written while a network call is in flight under the
	// lock -- snapshot under the lock, I/O outside it.
	dispatchedMu sync.RWMutex
	dispatched   map[string]dispatchedEntry
	pending      map[string]pendingPublication
}

type dispatchedEntry struct {
	key       crclient.ObjectKey
	sessionID string
}

// pendingPublication is a terminal snapshot whose AgentSession status
// write was not acknowledged (transient failure, identity-guard skip, or
// unresolvable dispatch-Lease ownership check) and is kept pending until
// acknowledged or superseded (#2896 finding 2, BR-AA-KA-065.11). It is
// the same logical write re-delivered -- never a new writer -- so the
// unchanged terminal-phase and SessionID-identity guards inside
// writeTerminalStatus make the replay idempotent.
type pendingPublication struct {
	key           crclient.ObjectKey
	remediationID string
	sessionID     string
	snap          session.TerminalSnapshot
	attempts      int
	// delivering marks an in-flight deliver so concurrent Reconciles
	// (resync requeue AND watch events) do not run two delivers for the
	// same entry at once (OCR round 2). Set under dispatchedMu in
	// retryPendingPublications; cleared when the entry is rewritten by
	// bumpPendingPublicationAttempt (finalizing paths delete the entry
	// wholesale, flag included).
	delivering bool
	// nextAttemptAt spaces retries one resyncInterval apart (CodeRabbit
	// PR #2915 review): without it, a burst of watch events during a
	// transient failure could burn the whole bounded budget in seconds
	// and abandon a still-recoverable publication. A freshly parked
	// snapshot keeps the zero time, so its first retry is immediate.
	nextAttemptAt time.Time
}

// maxPendingPublicationAttempts bounds the retry budget of a pending
// terminal publication. Spacing (nextAttemptAt) allows at most one
// attempt per resync cycle, and a skipped spacing window costs one full
// cycle (the requeue that finds nextAttemptAt unelapsed skips), so the
// quiescent cadence is one attempt per ~2 resync cycles -- the budget
// spans at most ~20 x resyncInterval (~10 minutes in production), inside
// the 15-minute dispatchLeaseDuration, after which another replica may
// reclaim the Lease and start a new attempt this stale snapshot must not
// terminalize out from under. Event churn only ever delivers EARLIER
// than this bound, never later: an event-driven Reconcile past
// nextAttemptAt runs the attempt immediately.
const maxPendingPublicationAttempts = 10

// absentDispatchedEntrySentinel replaces the zero-value sessionID in
// supersede logs when the dispatched entry is absent entirely (already
// unregistered), so a postmortem log never reads as "the current attempt
// has an empty session ID".
const absentDispatchedEntrySentinel = "(none)"

// DispatcherOption configures optional Dispatcher behavior beyond
// NewDispatcher's required parameters (AGENTS.md Options-pattern
// convention, mirroring session.NewStore's StoreOption).
type DispatcherOption func(*Dispatcher)

// WithResyncInterval overrides defaultResyncInterval. Primarily for tests
// that need a resync fast enough to observe within a short Eventually
// window; production callers should rarely need this.
func WithResyncInterval(d time.Duration) DispatcherOption {
	return func(disp *Dispatcher) { disp.resyncInterval = d }
}

// WithAuditStore wires the best-effort recovery-boundary audit emitter. It is
// optional so unit tests and embedders that do not persist KA audit events keep
// the existing dispatcher behavior.
func WithAuditStore(store kaaudit.AuditStore) DispatcherOption {
	return func(disp *Dispatcher) { disp.auditStore = store }
}

// NewDispatcher constructs a Dispatcher. namespace scopes the watch (""
// watches all namespaces the client's RBAC permits). holderIdentity
// identifies this KA replica in the dispatch Lease's HolderIdentity field.
func NewDispatcher(client crclient.WithWatch, namespace, holderIdentity string, sessions *session.Manager, investigator InvestigationRunner, logger logr.Logger, opts ...DispatcherOption) *Dispatcher {
	d := &Dispatcher{
		client:         client,
		namespace:      namespace,
		holderIdentity: holderIdentity,
		sessions:       sessions,
		investigator:   investigator,
		logger:         logger.WithName("agentsession-dispatcher"),
		resyncInterval: defaultResyncInterval,
		dispatched:     make(map[string]dispatchedEntry),
		pending:        make(map[string]pendingPublication),
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// RegisterEpoch creates the short-lived liveness Lease for this KA process
// epoch. Dispatch Leases refer to holderIdentity; this separate Lease lets a
// replacement process distinguish a live owner from a crashed owner before
// the longer dispatch Lease expires.
func (d *Dispatcher) RegisterEpoch(ctx context.Context) error {
	if d.namespace == "" {
		return fmt.Errorf("register agent epoch: namespace is required")
	}

	name := agentEpochLeaseName(d.holderIdentity)
	duration := int32(agentEpochLeaseDuration.Seconds())
	now := nowMicroTime()
	want := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: d.namespace,
			Labels:    map[string]string{agentEpochLeaseLabel: agentEpochLeaseValue},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &d.holderIdentity,
			LeaseDurationSeconds: &duration,
			AcquireTime:          now,
			RenewTime:            now,
		},
	}

	callCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	if err := d.client.Create(callCtx, want); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create agent epoch lease %q: %w", name, err)
		}
		existing := &coordinationv1.Lease{}
		if getErr := d.client.Get(callCtx, crclient.ObjectKeyFromObject(want), existing); getErr != nil {
			return fmt.Errorf("get agent epoch lease %q: %w", name, getErr)
		}
		existing.Labels = want.Labels
		existing.Spec = want.Spec
		if updateErr := d.client.Update(callCtx, existing); updateErr != nil {
			return fmt.Errorf("refresh agent epoch lease %q: %w", name, updateErr)
		}
	}
	d.epochLeaseName = name
	return nil
}

// StartEpochHeartbeat renews this process epoch until ctx is cancelled. A
// graceful shutdown releases only this epoch Lease; dispatch Lease cleanup is
// still governed by the normal investigation lifecycle and holder fencing.
func (d *Dispatcher) StartEpochHeartbeat(ctx context.Context) {
	if d.epochLeaseName == "" {
		return
	}
	go func() {
		ticker := time.NewTicker(agentEpochLeaseRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), listTimeout)
				d.releaseEpochLease(releaseCtx)
				releaseCancel()
				return
			case <-ticker.C:
				d.renewEpochOnce(ctx)
			}
		}
	}()
}

// ReconcileOrphanedAgentSessions performs the startup relist that a
// controller-runtime watch alone cannot provide as an explicit recovery
// boundary. Every existing non-terminal AgentSession is reconsidered; the
// dispatch Lease and epoch liveness checks still arbitrate live owners.
func (d *Dispatcher) ReconcileOrphanedAgentSessions(ctx context.Context) error {
	listCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()

	list := &agentsessionv1.AgentSessionList{}
	var opts []crclient.ListOption
	if d.namespace != "" {
		opts = append(opts, crclient.InNamespace(d.namespace))
	}
	if err := d.client.List(listCtx, list, opts...); err != nil {
		return fmt.Errorf("list agentsessions for startup recovery: %w", err)
	}
	for i := range list.Items {
		as := &list.Items[i]
		if isTerminalPhase(as.Status.Phase) {
			continue
		}
		if !as.GetDeletionTimestamp().IsZero() {
			if _, err := d.reconcileDelete(ctx, as); err != nil {
				return fmt.Errorf("reconcile deleted agentsession %s: %w", as.Name, err)
			}
			continue
		}
		d.considerAgentSession(ctx, as)
	}
	return nil
}

func agentEpochLeaseName(holderIdentity string) string {
	sum := sha256.Sum256([]byte(holderIdentity))
	return fmt.Sprintf("agent-epoch-%x", sum[:10])
}

// Reconcile is the controller-runtime entry point (#2231 / DD-AA-KA-001
// Amendment): replaces the retired raw-watch watchLoop/handleEvent/resync
// with the standard Get -> finalizer -> dispatch shape already proven by
// AF's AgentSessionTerminalCloseReconciler
// (internal/controller/apifrontend/agentsession_close.go).
// dispatchCleanupFinalizer defers actual deletion until reconcileDelete has
// stopped any in-memory investigation goroutine, closing the exact gap a
// raw watch.Deleted event left open: that event was delivered at-most-once
// outside controller-runtime's workqueue retry machinery, so a dropped
// delivery (confirmed live for AF's structurally-identical prior design,
// DD-AA-KA-001's "Post-merge correction" amendment) had no recovery short
// of the informer's next full relist (typically ~5-10 minutes) -- during
// which KA keeps investigating a remediation nothing will ever read the
// result of, bounded today only by session.Store's 60-minute maxSessionAge
// backstop.
//
// A not-found AgentSession is a benign no-op (fully deleted, finalizer
// already removed by a prior reconcile). tryDispatch/cancelOnTimeout are
// launched via goroutines here exactly as considerAgentSession always did
// pre-#2231: Reconcile itself must return quickly, since
// controller-runtime's default MaxConcurrentReconciles=1 would otherwise
// serialize every AgentSession's dispatch attempt behind this one worker --
// a throughput regression this change must not introduce.
func (d *Dispatcher) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	as := &agentsessionv1.AgentSession{}
	if err := d.client.Get(ctx, req.NamespacedName, as); err != nil {
		if apierrors.IsNotFound(err) {
			// #2896: a pending terminal publication targeting a fully
			// deleted CR is moot -- release it (and its dispatched entry)
			// rather than retrying forever.
			d.abandonPendingPublications(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get agentsession %s: %w", req.NamespacedName, err)
	}

	if !as.GetDeletionTimestamp().IsZero() {
		return d.reconcileDelete(ctx, as)
	}

	if !controllerutil.ContainsFinalizer(as, dispatchCleanupFinalizer) {
		controllerutil.AddFinalizer(as, dispatchCleanupFinalizer)
		if err := d.client.Update(ctx, as); err != nil {
			return ctrl.Result{}, fmt.Errorf("add %s finalizer: %w", dispatchCleanupFinalizer, err)
		}
	}

	// #2896: re-deliver any pending terminal publication for this CR
	// before the terminal early-return below -- a publication superseded
	// by another writer's terminal status must still be visited to clear.
	// Goroutine-launched like considerAgentSession's own work: Reconcile
	// must return quickly (see its doc comment). WithoutCancel: this
	// retry must survive the reconcile context (controller-runtime only
	// preserves it past Reconcile's return while ReconciliationTimeout is
	// unset; the retry's own calls carry bounded timeouts internally, same
	// idiom as dispatcher.go's releaseCtx and the investigator's audit
	// contexts).
	go d.retryPendingPublications(context.WithoutCancel(ctx), req.NamespacedName)

	d.considerAgentSession(ctx, as)
	if isTerminalPhase(as.Status.Phase) {
		// #2896 (OCR round 1): a pending publication can target a CR that
		// another writer just terminalized; the terminalizing write's own
		// watch event re-enters Reconcile, but do not rely on event
		// delivery alone -- keep the resync cadence alive while a
		// publication for this key is still pending.
		if d.hasPendingPublications(req.NamespacedName) {
			return ctrl.Result{RequeueAfter: d.resyncInterval}, nil
		}
		return ctrl.Result{}, nil
	}
	// Re-visit this non-terminal AgentSession even with no new watch event
	// -- see defaultResyncInterval's doc comment for why (stale
	// dispatch-Lease reclaim, self-enforced TimesOutAt expiry).
	return ctrl.Result{RequeueAfter: d.resyncInterval}, nil
}

// reconcileDelete stops any in-memory investigation goroutine for a
// DeletionTimestamp-set AgentSession (cancelOnDelete, unchanged), then
// removes dispatchCleanupFinalizer to let the actual delete proceed.
// Mirrors AgentSessionTerminalCloseReconciler.reconcileDelete's finalizer-
// removal shape; see Reconcile's doc comment for why this replaces the
// prior raw watch.Deleted handling. Re-Gets before removing the finalizer
// (see removeDispatchCleanupFinalizer) rather than reusing as directly: as
// may be stale by the time this runs, since cancelOnDelete's
// ForceCancelByRemediationID call can itself synchronously trigger a
// Status write on this exact object via the TerminalHook
// (OnTerminal -> writeTerminalStatus) before returning here.
//
// An AgentSession without the finalizer (e.g. one created by a pre-upgrade
// replica before this Reconciler first observed it) falls through
// untouched -- a narrow, self-healing transitional gap bounded to objects
// already in flight at upgrade time; session.Store's maxSessionAge backstop
// remains the safety net for that window, same as it always has been for
// any missed cleanup.
func (d *Dispatcher) reconcileDelete(ctx context.Context, as *agentsessionv1.AgentSession) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(as, dispatchCleanupFinalizer) {
		return ctrl.Result{}, nil
	}

	d.cancelOnDelete(as) //nolint:contextcheck // cancelOnDelete's own ForceCancelByRemediationID call is a pure in-memory map operation (see cancelOnDelete's doc comment) with no I/O to cancel; ctx is otherwise unused on this path

	// #2896: cancelOnDelete's force-cancel hook can itself synchronously
	// park a terminal publication against this deleting CR (its write
	// fails or no-ops amid finalizer churn); publication is moot once the
	// object is going away, so release it here.
	d.abandonPendingPublications(crclient.ObjectKeyFromObject(as))

	if err := d.removeDispatchCleanupFinalizer(ctx, crclient.ObjectKeyFromObject(as)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// removeDispatchCleanupFinalizer re-Gets key and removes
// dispatchCleanupFinalizer, retrying on Conflict (mirrors updateStatus's
// retry loop, status_writer.go). A confirmed-live race during #2231
// development (UT-AA-2170-DELETE-001): cancelOnDelete's synchronous
// ForceCancelByRemediationID call can itself trigger a Status write via
// the TerminalHook on this exact object before this function's own Update
// runs, bumping resourceVersion out from under a stale copy -- a plain
// single-shot Update (no re-Get, no retry) intermittently failed with
// Conflict as a result.
func (d *Dispatcher) removeDispatchCleanupFinalizer(ctx context.Context, key crclient.ObjectKey) error {
	for attempt := 0; attempt < maxStatusUpdateRetries; attempt++ {
		fresh := &agentsessionv1.AgentSession{}
		if err := d.client.Get(ctx, key, fresh); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("get agentsession %s before removing finalizer: %w", key, err)
		}
		if !controllerutil.RemoveFinalizer(fresh, dispatchCleanupFinalizer) {
			return nil
		}
		err := d.client.Update(ctx, fresh)
		if err == nil {
			return nil
		}
		if apierrors.IsConflict(err) {
			continue
		}
		return fmt.Errorf("remove %s finalizer: %w", dispatchCleanupFinalizer, err)
	}
	return fmt.Errorf("remove %s finalizer: retries exhausted for agentsession %s", dispatchCleanupFinalizer, key)
}

// SetupWithManager registers the Dispatcher as a controller-runtime
// Reconciler for AgentSession (#2231 / DD-AA-KA-001 Amendment). mgr's cache
// is used exclusively to drive reliable Reconcile dispatch (watch ->
// workqueue -> Reconcile, with automatic reconnect/relist and per-key
// retry-with-backoff on error, none of which a raw watch.Interface
// provided) -- never for reads; see Dispatcher's doc comment. The
// WithEventFilter namespace predicate is defense-in-depth, redundant with
// (but not solely reliant on) the Manager's own namespace-scoped
// cache.Options in production (cmd/kubernautagent/agentsession_wiring.go).
func (d *Dispatcher) SetupWithManager(mgr ctrl.Manager) error {
	bldr := ctrl.NewControllerManagedBy(mgr).
		Named("agentsession-dispatcher").
		For(&agentsessionv1.AgentSession{})
	if d.namespace != "" {
		ns := d.namespace
		bldr = bldr.WithEventFilter(predicate.NewPredicateFuncs(func(obj crclient.Object) bool {
			return obj.GetNamespace() == ns
		}))
	}
	return bldr.Complete(d)
}

// considerAgentSession is Reconcile's shared dispatch-decision logic: skip
// terminal AgentSessions, self-enforce an expired Spec.TimesOutAt deadline
// (#2170, DD-AA-KA-001 Amendment N) in preference to dispatching, and
// otherwise attempt normal dispatch.
func (d *Dispatcher) considerAgentSession(ctx context.Context, as *agentsessionv1.AgentSession) {
	// #2204 follow-up (2026-08-20, IT-AA CI RCA): unexplained silent-stall
	// RCA target -- an Integration(aianalysis) run observed an AgentSession
	// created and immediately requeued by AA (backstop ~25m away), then
	// zero further activity of any kind (no enrichment, no LLM call, no
	// dispatch-lease log) for the entire 90s test window, despite this
	// replica's Reconciler having started well before the AgentSession
	// existed. This entry-level log is the cheapest possible proof point:
	// if it is missing for a given AgentSession name in a future
	// occurrence, Reconcile itself never visited the object (a KA-side
	// observation gap); if present, the stall is further downstream (Lease
	// race, session.Manager capacity, or the investigation itself). Debug,
	// not Info: fires on every Reconcile call for every non-terminal
	// AgentSession, so at production's 30s requeue interval under real
	// fleet volume this would otherwise be noisy at Info.
	d.logger.V(1).Info("considering agentsession for dispatch",
		"agentSession", as.Name, "namespace", as.Namespace, "phase", as.Status.Phase)
	if isTerminalPhase(as.Status.Phase) {
		return
	}
	if isTimedOut(as) {
		go d.cancelOnTimeout(ctx, as)
		return
	}
	go d.tryDispatch(ctx, as)
}

// isTimedOut reports whether as has an authoritative Spec.TimesOutAt
// deadline (propagated from AA, itself propagated from RO's
// RemediationRequest.Status.TimeoutConfig.Analyzing, DD-TIMEOUT-002) that
// has already passed. AgentSessions with no TimesOutAt set are never
// considered timed out here -- AA's own checkInvestigationTimeout
// fallback-duration enforcement still applies independently in that case.
func isTimedOut(as *agentsessionv1.AgentSession) bool {
	return as.Spec.TimesOutAt != nil && metav1.Now().After(as.Spec.TimesOutAt.Time)
}

// cancelOnDelete stops the in-memory investigation goroutine (if any) for a
// deleted AgentSession, called from reconcileDelete once a DeletionTimestamp
// is observed. #2170: this is the only stop mechanism left now that HTTP
// polling's CancelSession RPC is gone -- without it, deleting the owning
// RR/AIAnalysis (which cascade-deletes the AgentSession, Kubernetes garbage-
// collecting the owner chain transitively) would leave KA investigating a
// remediation nothing will ever read the result of, forever burning
// LLM/tool budget. ErrSessionNotFound is expected and silent: most
// deletions arrive after the investigation has already reached a terminal
// phase and been cleaned up.
func (d *Dispatcher) cancelOnDelete(as *agentsessionv1.AgentSession) {
	if as.Spec.RemediationID == "" {
		return
	}
	if _, err := d.sessions.ForceCancelByRemediationID(as.Spec.RemediationID, ""); err != nil { //nolint:contextcheck // ForceCancelByRemediationID is a pure in-memory map operation (mirrors ForceCompleteByRemediationID, #1654) with no I/O to cancel; it intentionally takes no context
		if !errors.Is(err, session.ErrSessionNotFound) {
			d.logger.Error(err, "failed to cancel investigation on AgentSession deletion",
				"agentSession", as.Name, "namespace", as.Namespace, "remediationID", as.Spec.RemediationID)
		}
		return
	}
	d.logger.Info("AgentSession deleted, cancelled in-flight investigation",
		"agentSession", as.Name, "namespace", as.Namespace, "remediationID", as.Spec.RemediationID)
}

// timeoutCancelReason is the curated (SI-11) deadline-exceeded cause #2814
// threads into BOTH terminal writes cancelOnTimeout can produce: the direct
// Failed write below, and -- when this replica happens to be running the
// in-memory session -- the force-cancel TerminalHook's Cancelled write,
// which would otherwise land as a sparse status with no reason and force
// postmortems to reconstruct the cause from the owning RR plus agent logs
// (SOC2 CC7.2).
const timeoutCancelReason = "investigation exceeded its TimesOutAt deadline"

// cancelOnTimeout self-enforces an expired Spec.TimesOutAt deadline (#2170,
// DD-AA-KA-001 Amendment N): best-effort stops this replica's in-memory
// investigation goroutine if it happens to be the one running it, then
// attempts a direct terminal Failed Status write -- a no-op if the
// force-cancel's OnTerminal hook already landed a terminal Cancelled+reason
// write for this same deadline (#2814 addendum: whichever write this replica
// is positioned to make, the reason is recorded either way). #2815: the
// summary log distinguishes the applied write from the already-terminal
// no-op, so it never claims a phase the CR did not get. Unlike
// cancelOnDelete, the AgentSession CRD still exists here, so writing the
// terminal status directly (rather than routing through the
// dispatched-map/OnTerminal-hook machinery, which assumes an in-memory
// session this replica dispatched) is both simpler and correct even after a
// KA replica restart wipes the in-memory map that owned it.
func (d *Dispatcher) cancelOnTimeout(ctx context.Context, as *agentsessionv1.AgentSession) {
	// Evidence for the direct fallback (#2896 finding 1) comes from the
	// capture ForceCancelByRemediationID took under the cancellation lock --
	// see timeoutFallbackEvidence.
	lookupSessionID := as.Status.SessionID
	var cancelled []session.CancelledSession
	if as.Spec.RemediationID != "" {
		var err error
		cancelled, err = d.sessions.ForceCancelByRemediationID(as.Spec.RemediationID, timeoutCancelReason) //nolint:contextcheck // ForceCancelByRemediationID is a pure in-memory map operation (mirrors ForceCompleteByRemediationID, #1654) with no I/O to cancel; it intentionally takes no context
		if err != nil && !errors.Is(err, session.ErrSessionNotFound) {
			d.logger.Error(err, "failed to cancel in-memory investigation on TimesOutAt expiry",
				"agentSession", as.Name, "namespace", as.Namespace, "remediationID", as.Spec.RemediationID)
		}
	}
	evidence := d.timeoutFallbackEvidence(as, cancelled)

	key := crclient.ObjectKeyFromObject(as)
	applied, phase := d.updateStatus(ctx, key, func(fresh *agentsessionv1.AgentSession) bool {
		if isTerminalPhase(fresh.Status.Phase) {
			return false
		}
		now := metav1.Now()
		fresh.Status.Phase = agentsessionv1.AgentSessionPhaseFailed
		fresh.Status.CompletedAt = &now
		// The reason write is unconditional; the evidence copy is gated on a
		// second attempt-identity check against the freshly-fetched CR: a
		// dispatch-Lease recovery can have replaced this attempt (A) with a
		// new one (B) between the event snapshot and this fetch, and A's
		// classification must not land on B's record (CodeRabbit e14b0cf52
		// review, TOCTOU guard).
		fresh.Status.Error = timeoutCancelReason
		// #2885: machine-readable marker so AA attributes this failure as
		// a deadline timeout rather than a generic one (no cross-service
		// string coupling on the curated message).
		fresh.Status.Reason = agentsessionv1.AgentSessionReasonTimesOutExceeded
		if evidence != nil && fresh.Status.SessionID == lookupSessionID {
			fresh.Status.EvidenceStatus = mapEvidenceStatus(evidence)
		}
		return true
	})
	// #2815: the summary log must report the outcome that actually landed.
	// A no-op (the force-cancel hook's Cancelled write won the race, or the
	// CR was already terminal) logs the observed phase instead of claiming a
	// Failed write that never happened; when nothing landed (NotFound,
	// update failure, retries exhausted), updateStatus already logged the
	// error and no summary is emitted -- silence is truthful there.
	// Classification is isTerminalPhase, not phase != "" (#2896 review
	// finding 1): a SessionID-identity guard skip returns a non-empty
	// NON-terminal phase, and logging "already terminal" for it would
	// mislead a postmortem exactly the way #2815 originally fixed.
	switch {
	case applied:
		d.logger.Info("AgentSession exceeded TimesOutAt, marked Failed",
			"agentSession", as.Name, "namespace", as.Namespace, "timesOutAt", as.Spec.TimesOutAt)
	case isTerminalPhase(phase):
		d.logger.Info("AgentSession exceeded TimesOutAt, status already terminal",
			"agentSession", as.Name, "namespace", as.Namespace, "phase", phase, "timesOutAt", as.Spec.TimesOutAt)
	}
}

// timeoutFallbackEvidence resolves the evidence classification for
// cancelOnTimeout's direct Failed write (#2896 finding 1). The authoritative
// source is the capture ForceCancelByRemediationID takes under the
// cancellation lock: a pre-cancel lookup can miss a result the worker commits
// in the window before the cancel, and a post-cancel re-read can observe the
// worker's storePartialResult replacement. When this force-cancel captured
// nothing for this attempt (session already terminal here -- the
// owner-committed interleaving of UT-AA-2814-003 -- or no remediation ID),
// it falls back to the store lookup; no in-flight cancel can mutate a
// session this force-cancel did not stop. Attempt-identity match: the
// evidence is only used when the captured session IS this AgentSession's own
// attempt (Status.SessionID) -- never a previous attempt's result left
// behind after a dispatch-Lease recovery started a new session ID
// (misattribution guard). Cross-replica, no stored session exists here and
// nil is returned (documented limitation: nothing to preserve on a replica
// that never held the session).
func (d *Dispatcher) timeoutFallbackEvidence(as *agentsessionv1.AgentSession, cancelled []session.CancelledSession) *katypes.EvidenceStatus {
	lookupSessionID := as.Status.SessionID
	if lookupSessionID == "" || as.Spec.RemediationID == "" {
		return nil
	}
	// A matching snapshot is AUTHORITATIVE, nil result included: the
	// cancelled worker's post-cancel storePartialResult write can populate
	// a result that was not present at cancellation time, so a nil capture
	// must not fall through to the store (CodeRabbit review of 9c7456f26).
	for _, c := range cancelled {
		if c.SessionID == lookupSessionID {
			if c.Result == nil {
				return nil
			}
			return c.Result.EvidenceStatus
		}
	}
	// No matching snapshot (session already terminal here before this
	// force-cancel -- the owner-committed interleaving of UT-AA-2814-003 --
	// or no remediation ID): no in-flight cancel can mutate such a session,
	// so the store lookup is safe.
	if sess, err := d.sessions.GetSession(lookupSessionID); err == nil && sess != nil &&
		sess.Metadata["remediation_id"] == as.Spec.RemediationID && sess.Result != nil {
		return sess.Result.EvidenceStatus
	}
	return nil
}

func isTerminalPhase(p agentsessionv1.AgentSessionPhase) bool {
	switch p {
	case agentsessionv1.AgentSessionPhaseCompleted, agentsessionv1.AgentSessionPhaseFailed, agentsessionv1.AgentSessionPhaseCancelled:
		return true
	default:
		return false
	}
}

// tryDispatch attempts to win as's dispatch Lease and, on success, launches
// the investigation. A lost race (another replica already holds a fresh
// Lease) or an already-terminal Status observed on re-fetch are silent
// no-ops, not errors -- this is the expected, common outcome of every
// replica reacting to the same watch event (BR-AA-KA-065.3).
func (d *Dispatcher) tryDispatch(ctx context.Context, as *agentsessionv1.AgentSession) {
	won, recovered, err := d.acquireDispatchLease(ctx, as)
	if err != nil {
		d.logger.Error(err, "dispatch lease acquisition failed", "agentSession", as.Name, "namespace", as.Namespace)
		return
	}
	if !won {
		// #2204 follow-up: this is the expected, common outcome of every
		// replica reacting to the same event (see this function's doc
		// comment) -- V(1), not Error/Info, so it stays silent at
		// production's default verbosity. Its value is purely diagnostic:
		// without it, "lost the Lease race every single time this
		// AgentSession was considered" (a genuine stall, e.g. a Lease held
		// by a replica that itself never progresses) was previously
		// indistinguishable from "never considered at all" -- both produced
		// zero log output.
		d.logger.V(1).Info("dispatch lease race lost, another replica owns this agentsession",
			"agentSession", as.Name, "namespace", as.Namespace)
		return
	}

	getCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()

	fresh := &agentsessionv1.AgentSession{}
	if err := d.client.Get(getCtx, crclient.ObjectKeyFromObject(as), fresh); err != nil {
		d.logger.Error(err, "failed to re-fetch agentsession before dispatch", "agentSession", as.Name)
		return
	}
	if isTerminalPhase(fresh.Status.Phase) {
		// BR-AI-009 / DD-AA-KA-001 amendment Gap 6 follow-up (2026-08-20,
		// CI RCA): this tryDispatch call just won (Created or reclaimed) the
		// dispatch Lease above, but the fresh Get shows the AgentSession
		// already terminal -- a benign race where a concurrent tryDispatch
		// call for the same AgentSession (typically a redundant Reconcile
		// firing against a stale, pre-rejection snapshot) reached
		// acquireDispatchLease after the original attempt's own
		// deleteDispatchLease had already run, winning a brand-new Lease
		// for work that's already done. Without this, that Lease is
		// orphaned fresh (dispatchLeaseDuration=15m) and blocks any retry
		// under the same AgentSession name for up to 15 minutes, exactly
		// the failure mode Gap 6 originally fixed for the direct rejection
		// path -- confirmed via UT-AA-KA-065-025/026 CI flakes surfacing a
		// leftover Lease despite the rejection path's own cleanup.
		d.deleteDispatchLease(ctx, as.Name, as.Namespace)
		return
	}

	d.dispatch(ctx, fresh, recovered || fresh.Status.SessionID != "")
}

// dispatch launches the investigation for a won-Lease AgentSession: starts
// the dispatch-Lease renewal goroutine, performs KA's own dispatch-time
// InvestigationSession-existence check (DD-AA-KA-001 Amendment Gap 1 -- the
// sole source of truth for interactivity, never a Spec field), registers
// the remediationID->ObjectKey mapping the TerminalHook/InteractiveUpgradeHook
// need to resolve a CRD to write (Gap 2), and calls the appropriate
// session.Manager entry point (autonomous vs. BR-INTERACTIVE-010
// deferred-interactive).
func (d *Dispatcher) dispatch(ctx context.Context, as *agentsessionv1.AgentSession, recovered bool) {
	key := crclient.ObjectKeyFromObject(as)
	signal := MapSpecToSignal(as.Spec)

	interactive, isErr := d.hasInvestigationSession(ctx, as.Namespace, as.Spec.RemediationRequestRef.Name)
	if isErr != nil {
		d.logger.Error(isErr, "dispatch-time InvestigationSession-existence check failed, defaulting to autonomous dispatch",
			"agentSession", as.Name, "namespace", as.Namespace)
	}
	signal.Interactive = interactive

	sctx := session.SessionContext{
		IncidentID:    as.Spec.IncidentID,
		RemediationID: as.Spec.RemediationID,
		Signal:        signal,
	}
	// Register before Start so an immediate interactive upgrade can resolve
	// the AgentSession. The attempt ID is filled in as soon as Start returns;
	// terminal callbacks remain gated behind the dispatched channel below.
	d.registerDispatched(as.Spec.RemediationID, key, "")
	var stopRenew sync.Once
	done := make(chan struct{})
	//nolint:contextcheck // renewal must outlive ctx's cancellation (investigation may finish/be cancelled while the Lease still needs refreshing until stop()); renewOnce uses its own bounded context by design.
	go d.renewDispatchLease(dispatchLeaseName(as.Name), as.Namespace, done)
	stop := func() { stopRenew.Do(func() { close(done) }) }

	// dispatched gates investigateFn's actual work on writeDispatchedStatus
	// (below) having completed first. Without this, a fast-returning
	// investigator can race writeDispatchedStatus: the terminal write
	// (now delivered asynchronously via OnTerminal, but still driven by
	// this same goroutine's return) would land first (observing Phase=="",
	// writing Completed/Failed) and then writeDispatchedStatus's own Get
	// would see an already-terminal Phase and bail out via its
	// no-regression guard -- silently dropping SessionID/DispatchedAt from
	// the final, terminal Status forever, since nothing revisits a
	// terminal AgentSession.
	dispatched := make(chan struct{})
	investigateFn := func(bgCtx context.Context) (*katypes.InvestigationResult, error) {
		defer stop()
		select {
		case <-dispatched:
		case <-bgCtx.Done():
			return nil, bgCtx.Err()
		}
		return d.investigator.Investigate(bgCtx, signal)
	}

	var (
		sessionID string
		err       error
	)
	if interactive {
		sessionID, err = d.sessions.StartInteractiveSessionWithContext(ctx, investigateFn, sctx)
	} else {
		sessionID, err = d.sessions.StartInvestigationWithContext(ctx, investigateFn, sctx)
	}
	if err != nil {
		stop()
		close(dispatched)
		d.logger.Error(err, "failed to start investigation", "agentSession", as.Name)
		reason := ""
		if errors.Is(err, session.ErrMaxInvestigationsReached) {
			// BR-AI-009: a transient, self-resolving capacity rejection --
			// not a genuine investigation failure -- tagged so AA's
			// InvestigatingHandler can retry instead of permanently
			// failing the AIAnalysis (DD-AA-KA-001 amendment).
			reason = agentsessionv1.AgentSessionReasonCapacityExceeded
		}
		d.writeFailedStatus(ctx, key, fmt.Sprintf("failed to start investigation: %v", err), reason)
		d.unregisterDispatched(as.Spec.RemediationID, "")
		// BR-AI-009 / DD-AA-KA-001 amendment Gap 6 (2026-08-20): the
		// investigation never started (session.Manager rejected it before
		// accepting ownership), so this replica's dispatch Lease no longer
		// protects anything in-flight -- release it immediately. Without
		// this, AA's retry (DeleteForRetry + a fresh AgentSession under
		// the identical name) races this Lease while it is still fresh
		// (dispatchLeaseDuration=15m), and tryReclaimStaleLease's
		// isLeaseStale check silently treats the retry's tryDispatch as a
		// lost race, blocking it for up to 15 minutes. Confirmed live:
		// E2E-AA-065 (2026-08-20 CI run) -- retried AgentSessions' Status
		// stuck at Phase="" for the full 300s test window, zero further
		// dispatch attempts logged.
		d.deleteDispatchLease(ctx, as.Name, as.Namespace)
		return
	}

	if recovered {
		d.emitRecoveryAudit(ctx, as, sessionID)
	}
	d.setDispatchedSessionID(as.Spec.RemediationID, sessionID)
	d.writeDispatchedStatus(ctx, key, sessionID, interactive, recovered)
	close(dispatched)
}

func (d *Dispatcher) emitRecoveryAudit(ctx context.Context, as *agentsessionv1.AgentSession, newSessionID string) {
	if d.auditStore == nil {
		return
	}
	previousSessionID := as.Status.SessionID
	event := kaaudit.NewEvent(kaaudit.EventTypeSessionResumed, as.Spec.RemediationID,
		kaaudit.WithSessionID(newSessionID))
	event.EventAction = kaaudit.ActionSessionResumed
	event.EventOutcome = kaaudit.OutcomeSuccess
	event.Data["incident_id"] = as.Spec.IncidentID
	event.Data["recovery_reason"] = "orphaned_dispatch_lease"
	event.Data["previous_session_id"] = previousSessionID
	event.Data["new_session_id"] = newSessionID
	kaaudit.StoreBestEffort(ctx, d.auditStore, event, d.logger)
}

// hasInvestigationSession reports whether any InvestigationSession CRD
// exists for rrName in namespace -- KA's own dispatch-time check
// (DD-AA-KA-001 Amendment Gap 1), replacing the retired
// Spec.Interactive/AA-side pre-check. Lists client-side rather than via a
// field-selector MatchingFields query: this raw (no informer, no
// registered field index) client can't rely on the fake client's
// WithIndex machinery in tests, and per-namespace InvestigationSession
// volume is small (interactive sessions only), so a client-side filter is
// simpler and behaves identically against a real API server.
func (d *Dispatcher) hasInvestigationSession(ctx context.Context, namespace, rrName string) (bool, error) {
	if rrName == "" {
		return false, nil
	}
	listCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()

	list := &isv1.InvestigationSessionList{}
	var opts []crclient.ListOption
	if namespace != "" {
		opts = append(opts, crclient.InNamespace(namespace))
	}
	if err := d.client.List(listCtx, list, opts...); err != nil {
		return false, fmt.Errorf("list investigationsessions for rr %q: %w", rrName, err)
	}
	for i := range list.Items {
		if list.Items[i].Spec.RemediationRequestRef.Name == rrName {
			return true, nil
		}
	}
	return false, nil
}

// registerDispatched records the AgentSession key and internal attempt ID that
// OnTerminal/OnInteractiveUpgrade must resolve remediationID to.
func (d *Dispatcher) registerDispatched(remediationID string, key crclient.ObjectKey, sessionID string) {
	d.dispatchedMu.Lock()
	defer d.dispatchedMu.Unlock()
	d.dispatched[remediationID] = dispatchedEntry{key: key, sessionID: sessionID}
}

func (d *Dispatcher) setDispatchedSessionID(remediationID, sessionID string) {
	d.dispatchedMu.Lock()
	defer d.dispatchedMu.Unlock()
	entry, ok := d.dispatched[remediationID]
	if !ok {
		return
	}
	entry.sessionID = sessionID
	d.dispatched[remediationID] = entry
}

// lookupDispatched resolves remediationID to its AgentSession key and attempt.
func (d *Dispatcher) lookupDispatched(remediationID string) (dispatchedEntry, bool) {
	d.dispatchedMu.RLock()
	defer d.dispatchedMu.RUnlock()
	entry, ok := d.dispatched[remediationID]
	return entry, ok
}

// unregisterDispatched removes remediationID's mapping once its session
// has reached a genuine terminal outcome, bounding the map's size to
// non-terminal sessions plus a small trailing window.
func (d *Dispatcher) unregisterDispatched(remediationID, sessionID string) {
	d.dispatchedMu.Lock()
	defer d.dispatchedMu.Unlock()
	entry, ok := d.dispatched[remediationID]
	if !ok || entry.sessionID != sessionID {
		return
	}
	delete(d.dispatched, remediationID)
}

// dispatchLeaseFence is the #2922 write-time ownership gate: it re-runs the
// tri-state dispatch-Lease ownership check against this replica's
// holderIdentity, with the leaseFenceContextKey marker so the fence's Lease
// Get is distinguishable from the caller's qualification-time check (log
// attribution and test interception). A fence instance is bound to one
// AgentSession key and stateless beyond that, so a single value is reused
// across updateStatusFenced's per-attempt re-evaluations.
type dispatchLeaseFence struct {
	d   *Dispatcher
	key crclient.ObjectKey
}

func (f *dispatchLeaseFence) check(ctx context.Context) (owner bool, known bool) {
	return f.d.checkDispatchLeaseOwnership(withLeaseFenceMarker(ctx), f.key)
}

// OnTerminal implements session.TerminalHookFunc (registered on
// session.Manager at wiring time, cmd/kubernautagent/agentsession_wiring.go).
// It is the SOLE status-writing path for outcomes reached after dispatch
// (DD-AA-KA-001 Amendment Gap 2): whichever call site inside session.Manager
// actually won a session's terminal or InteractiveHold transition is the
// only one that ever fires this hook for that session, so an out-of-band
// MCP completion (CompleteUserDriving/ForceCompleteByRemediationID) can
// never be overwritten by a stale return value from the original dispatch
// goroutine.
//
// #2896 finding 2 (BR-AA-KA-065.11): the hook fires exactly once per
// winning transition, so this is the ONLY delivery of the terminal
// snapshot. Publication therefore stays PENDING until acknowledged or
// superseded: the dispatched entry is unregistered only when the write is
// acknowledged (applied) or the CR is observed already terminal (someone
// else's write superseded ours -- both writers carry the same Reason
// marker per the #2885 addendum, so either winner is equivalent
// downstream). A write that did not land -- transient failure, the CR's
// SessionID-identity guard skipping a stale attempt, or a dispatch-Lease
// ownership check that could not be resolved -- parks the snapshot in the
// pending map and leaves the entry registered; the reconcile-driven retry
// (retryPendingPublications) re-delivers it with every qualification
// re-established at consumption time. StatusUserDriving is an interactive
// hold, not terminal publication: it neither unregisters nor parks.
func (d *Dispatcher) OnTerminal(snap session.TerminalSnapshot) {
	entry, ok := d.lookupDispatched(snap.RemediationID)
	if !ok {
		d.logger.Info("terminal hook: no agentsession mapping for remediation id, skipping status write",
			"remediation_id", snap.RemediationID, "session_id", snap.SessionID)
		return
	}
	if entry.sessionID == "" || entry.sessionID != snap.SessionID {
		d.logger.Info("terminal hook: stale session attempt, skipping status write",
			"remediation_id", snap.RemediationID, "session_id", snap.SessionID,
			"current_session_id", entry.sessionID)
		return
	}
	owner, known := d.checkDispatchLeaseOwnership(context.Background(), entry.key)
	if known && !owner {
		d.logger.Info("terminal hook: dispatch Lease ownership changed, skipping status write",
			"remediation_id", snap.RemediationID, "session_id", snap.SessionID)
		return
	}
	if !known {
		if snap.Status == session.StatusUserDriving {
			// Interactive hold: no pending machinery applies (an
			// unresolvable lease skips its write exactly as pre-#2896).
			d.logger.Info("terminal hook: dispatch Lease ownership could not be resolved, skipping interactive-hold status write",
				"remediation_id", snap.RemediationID, "session_id", snap.SessionID)
			return
		}
		d.logger.Info("terminal hook: dispatch Lease ownership could not be resolved, keeping terminal publication pending",
			"remediation_id", snap.RemediationID, "session_id", snap.SessionID)
		d.parkPendingPublication(entry.key, snap)
		return
	}
	// #2922: write-time lease-identity fencing -- the qualification check
	// above and the write below are not atomic; the fence re-establishes
	// ownership inside the write's retry loop so a takeover in that window
	// no-ops the write (parked here, retried, superseded).
	fence := &dispatchLeaseFence{d: d, key: entry.key}
	applied, phase := d.writeTerminalStatusFenced(context.Background(), entry.key, snap, fence)
	if applied || isTerminalPhase(phase) {
		if snap.Status != session.StatusUserDriving {
			// CodeRabbit PR #2915 review: a UserDriving acknowledgement
			// must not clear a pending publication -- a concurrently
			// parked CANCELLATION snapshot for the same session (force-
			// cancel firing while this hook was mid-flight) is the only
			// publisher that CR has; UserDriving is an interactive hold
			// and owns no pending machinery, same as for park/unregister.
			d.unregisterDispatched(snap.RemediationID, snap.SessionID)
			d.clearPendingPublication(snap.RemediationID, snap.SessionID)
		}
		return
	}
	// Not acknowledged (nothing landed, or a non-terminal guard skip):
	// keep the entry registered and park the snapshot so the reconcile
	// retry can re-deliver it. Without this, an unregister here silently
	// drops the terminal outcome -- BR-AA-KA-065.11's exact prohibition.
	if snap.Status != session.StatusUserDriving {
		d.logger.Info("terminal status write not acknowledged, keeping publication pending until acknowledged or superseded",
			"remediation_id", snap.RemediationID, "session_id", snap.SessionID,
			"applied", applied, "observed_phase", phase)
		d.parkPendingPublication(entry.key, snap)
	}
}

// checkDispatchLeaseOwnership is the tri-state form of the pre-#2896
// isCurrentDispatchLeaseOwner gate: owner is meaningful only when known is
// true. A confirmed different holder (or a missing Lease) is a known
// not-owner outcome -- a supersede, not a failure. A Lease Get that errors
// after its bounded retries leaves ownership UNKNOWN: callers must keep
// the publication pending rather than treat the outcome as authoritative
// (the bool form conflated the two and silently dropped the snapshot).
func (d *Dispatcher) checkDispatchLeaseOwnership(ctx context.Context, key crclient.ObjectKey) (owner bool, known bool) {
	const attempts = 3
	backoff := 100 * time.Millisecond
	for attempt := 1; attempt <= attempts; attempt++ {
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		lease := &coordinationv1.Lease{}
		err := d.client.Get(checkCtx, crclient.ObjectKey{
			Name:      dispatchLeaseName(key.Name),
			Namespace: key.Namespace,
		}, lease)
		cancel()
		if err == nil {
			return lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity == d.holderIdentity, true
		}
		if apierrors.IsNotFound(err) {
			// No Lease exists: this holder's identity cannot be set on an
			// absent object, so not-ownership is confirmed, not unknown.
			return false, true
		}
		d.logger.Error(err, "failed to check dispatch Lease before terminal status write",
			"agentSession", key.Name, "namespace", key.Namespace, "attempt", attempt)
		if attempt < attempts {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, false
			case <-timer.C:
			}
			backoff *= 2
		}
	}
	return false, false
}

// parkPendingPublication records snap as pending publication for its
// remediationID (#2896 finding 2). Storing (or overwriting) under the
// dispatchedMu lock is safe: the map holds only the snapshot; all I/O
// happens outside the lock in retryPendingPublications. A CR that is
// already gone cannot be re-published and would never be revisited by
// the reconcile-driven retry (its key produces no further events), so a
// NotFound here abandons the publication instead of parking it (OCR
// round 1: park-for-deleted-CR was a permanent leak of both maps).
func (d *Dispatcher) parkPendingPublication(key crclient.ObjectKey, snap session.TerminalSnapshot) {
	checkCtx, cancel := context.WithTimeout(context.Background(), listTimeout)
	defer cancel()
	if err := d.client.Get(checkCtx, key, &agentsessionv1.AgentSession{}); err != nil && apierrors.IsNotFound(err) {
		// Release both maps for this snapshot's identity directly: the
		// entry was never parked, so abandonPendingPublications (which
		// walks the pending map) cannot see it.
		d.dispatchedMu.Lock()
		d.clearPendingPublicationLocked(snap.RemediationID, snap.SessionID)
		d.unregisterDispatchedLocked(snap.RemediationID, snap.SessionID)
		d.dispatchedMu.Unlock()
		d.logger.Info("terminal publication abandoned: agentsession no longer exists",
			"remediation_id", snap.RemediationID, "session_id", snap.SessionID,
			"agentSession", key.Name, "namespace", key.Namespace)
		return
	}
	// Consume-time identity re-verification (OCR round 3): the dispatched
	// map is the authority for which attempt is current. A park whose
	// sessionID no longer matches is a stale copy racing a newer attempt's
	// registration -- discard it rather than clobbering the newer attempt's
	// own pending entry; a matching park overwrites (refreshes) its own
	// entry, which is always legitimate since OnTerminal fires once per
	// session.
	//
	// The overwrite resets attempts/nextAttemptAt to zero: the bounded
	// budget therefore relies on session.Manager's hook-fires-once-per-
	// winning-transition contract (DD-AA-KA-001 Gap 2) rather than any
	// map-level once enforcement -- a re-park is a NEW publication for a
	// new winning transition, which deserves a fresh budget.
	d.dispatchedMu.Lock()
	defer d.dispatchedMu.Unlock()
	entry, ok := d.dispatched[snap.RemediationID]
	if !ok || entry.sessionID != snap.SessionID {
		current := entry.sessionID
		if !ok {
			current = absentDispatchedEntrySentinel
		}
		d.logger.Info("stale terminal publication park discarded: a newer attempt owns the remediation",
			"remediation_id", snap.RemediationID, "pending_session_id", snap.SessionID,
			"current_session_id", current)
		return
	}
	d.pending[snap.RemediationID] = pendingPublication{
		key:           key,
		remediationID: snap.RemediationID,
		sessionID:     snap.SessionID,
		snap:          snap,
	}
}

// hasPendingPublications reports whether any pending terminal publication
// targets key (cheap RLock probe; Reconcile uses it to keep the resync
// cadence alive for terminal CRs that still owe a pending publication).
func (d *Dispatcher) hasPendingPublications(key crclient.ObjectKey) bool {
	d.dispatchedMu.RLock()
	defer d.dispatchedMu.RUnlock()
	for _, p := range d.pending {
		if p.key == key {
			return true
		}
	}
	return false
}

// clearPendingPublication drops the pending publication for remediationID
// when it still carries the given attempt identity (same discipline as
// unregisterDispatched).
func (d *Dispatcher) clearPendingPublication(remediationID, sessionID string) {
	d.dispatchedMu.Lock()
	defer d.dispatchedMu.Unlock()
	d.clearPendingPublicationLocked(remediationID, sessionID)
}

func (d *Dispatcher) clearPendingPublicationLocked(remediationID, sessionID string) {
	if p, ok := d.pending[remediationID]; ok && p.sessionID == sessionID {
		delete(d.pending, remediationID)
	}
}

// unregisterDispatchedLocked is unregisterDispatched without lock
// acquisition, for callers already holding dispatchedMu.
func (d *Dispatcher) unregisterDispatchedLocked(remediationID, sessionID string) {
	if entry, ok := d.dispatched[remediationID]; ok && entry.sessionID == sessionID {
		delete(d.dispatched, remediationID)
	}
}

// abandonPendingPublications releases every pending publication targeting
// key (the CR is deleted or being deleted -- publication is moot),
// unregistering its dispatched entry under the same attempt-identity
// guard. Called synchronously from Reconcile's NotFound branch and from
// reconcileDelete after cancelOnDelete, whose force-cancel hook can itself
// synchronously park a snapshot against a deleting CR.
func (d *Dispatcher) abandonPendingPublications(key crclient.ObjectKey) {
	d.dispatchedMu.Lock()
	defer d.dispatchedMu.Unlock()
	for rem, p := range d.pending {
		if p.key != key {
			continue
		}
		delete(d.pending, rem)
		d.unregisterDispatchedLocked(rem, p.sessionID)
		d.logger.Info("terminal publication abandoned: agentsession no longer exists",
			"remediation_id", rem, "session_id", p.sessionID,
			"agentSession", key.Name, "namespace", key.Namespace)
	}
}

// retryPendingPublications re-delivers every pending publication targeting
// key. It is launched per Reconcile (which requeues every non-terminal
// AgentSession at resyncInterval) -- the self-healing cadence #2896 rides
// rather than a new ticker goroutine. A per-entry in-flight flag marks the
// entry under the same lock as the copy, so overlapping Reconciles (resync
// requeue AND watch events) never run two delivers for one entry; entries
// are copied out under the lock and all I/O happens outside it, so a flaky
// CR never stalls other terminal hooks on this replica.
func (d *Dispatcher) retryPendingPublications(ctx context.Context, key crclient.ObjectKey) {
	d.dispatchedMu.Lock()
	var todo []pendingPublication
	for rem, p := range d.pending {
		if p.key != key || p.delivering || time.Now().Before(p.nextAttemptAt) {
			continue
		}
		p.delivering = true
		d.pending[rem] = p
		todo = append(todo, p)
	}
	d.dispatchedMu.Unlock()
	for _, p := range todo {
		d.deliverPendingPublication(ctx, p)
	}
}

// deliverPendingPublication re-establishes every qualification at
// consumption time (#2896 adversarial-review findings 2, 5, 8), then
// re-delivers the snapshot through the same guarded writer. Any
// non-finalizing outcome consumes one attempt from the bounded budget;
// exhaustion releases both maps with an observable error log -- the
// fail-open endpoint (no silent infinite retry).
func (d *Dispatcher) deliverPendingPublication(ctx context.Context, p pendingPublication) {
	// Consume-time identity re-verification: a newer attempt for the same
	// remediationID (dispatch-Lease recovery) supersedes this snapshot.
	// The empty-sessionID window right after registerDispatched counts as
	// superseded too -- a fresh attempt is in flight whose ID is not yet
	// known, and it can never match a parked older ID. The pending-map
	// delete is identity-guarded: a NEWER snapshot (same remediationID,
	// different sessionID) can have been parked since this deliver's copy
	// was taken, and a stale deliver must not delete it (OCR round 2).
	d.dispatchedMu.Lock()
	entry, ok := d.dispatched[p.remediationID]
	if !ok || entry.sessionID == "" || entry.sessionID != p.sessionID {
		if cur, pok := d.pending[p.remediationID]; pok && cur.sessionID == p.sessionID {
			delete(d.pending, p.remediationID)
		}
		current := entry.sessionID
		if !ok {
			current = absentDispatchedEntrySentinel
		}
		d.dispatchedMu.Unlock()
		d.logger.Info("pending terminal publication superseded by a newer attempt, discarding",
			"remediation_id", p.remediationID, "pending_session_id", p.sessionID,
			"current_session_id", current)
		return
	}
	d.dispatchedMu.Unlock()

	// Residual (pre-existing window, unchanged by #2896): the identity
	// re-verification above and the write below are not atomic; a
	// dispatch-Lease recovery that re-registers under a new sessionID in
	// that window is invisible to this in-flight deliver, and the CR-side
	// SessionID guard inside writeTerminalStatus is the remaining
	// backstop (which a same-replica recovered overwrite legitimately
	// bypasses). Pre-#2896 OnTerminal had the identical window; the
	// retry machinery extends its duration but does not create it.

	// OCR round 3: bound this Get like every other retry-path call
	// (updateStatus and the lease check carry their own deadlines); the
	// retry ctx is WithoutCancel and would otherwise be unbounded.
	getCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	as := &agentsessionv1.AgentSession{}
	if err := d.client.Get(getCtx, p.key, as); err != nil {
		if apierrors.IsNotFound(err) {
			d.abandonPendingPublications(p.key)
			return
		}
		d.logger.Error(err, "failed to get agentsession for pending terminal publication retry",
			"agentSession", p.key.Name, "namespace", p.key.Namespace)
		d.bumpPendingPublicationAttempt(p)
		return
	}
	if isTerminalPhase(as.Status.Phase) {
		// Another writer (e.g. cancelOnTimeout's direct write) terminalized
		// the CR while this publication was pending: acknowledged by
		// successor, and by the #2885 same-Reason invariant either writer's
		// outcome is equivalent downstream.
		d.finalizePendingPublication(p, "pending terminal publication superseded by an existing terminal status",
			"phase", as.Status.Phase)
		return
	}
	owner, known := d.checkDispatchLeaseOwnership(ctx, p.key)
	if known && !owner {
		d.dispatchedMu.Lock()
		d.clearPendingPublicationLocked(p.remediationID, p.sessionID)
		d.dispatchedMu.Unlock()
		d.logger.Info("pending terminal publication superseded: dispatch Lease ownership changed",
			"remediation_id", p.remediationID, "session_id", p.sessionID,
			"agentSession", p.key.Name, "namespace", p.key.Namespace)
		return
	}
	if !known {
		d.bumpPendingPublicationAttempt(p)
		return
	}
	// #2922: write-time lease-identity fencing on the retry path too -- the
	// qualification check above and the write below are not atomic; the
	// fence re-establishes ownership inside the write's retry loop so a
	// takeover in that window no-ops the write (stays pending, next retry's
	// qualification check supersedes on the confirmed not-owner).
	fence := &dispatchLeaseFence{d: d, key: p.key}
	applied, phase := d.writeTerminalStatusFenced(ctx, p.key, p.snap, fence)
	if applied || isTerminalPhase(phase) {
		d.finalizePendingPublication(p, "pending terminal publication acknowledged",
			"applied", applied, "phase", phase)
		return
	}
	d.bumpPendingPublicationAttempt(p)
}

// finalizePendingPublication completes the pending-until-acknowledged
// handshake for p: clears the pending entry and unregisters the dispatched
// entry under one lock acquisition (identity-guarded), then logs the
// outcome with the caller's message and extra key-value pairs.
func (d *Dispatcher) finalizePendingPublication(p pendingPublication, msg string, kvs ...interface{}) {
	d.dispatchedMu.Lock()
	d.clearPendingPublicationLocked(p.remediationID, p.sessionID)
	d.unregisterDispatchedLocked(p.remediationID, p.sessionID)
	d.dispatchedMu.Unlock()
	d.logger.Info(msg,
		append([]interface{}{
			"remediation_id", p.remediationID, "session_id", p.sessionID,
			"agentSession", p.key.Name, "namespace", p.key.Namespace,
		}, kvs...)...)
}

// bumpPendingPublicationAttempt consumes one retry attempt for p and, at
// the budget's end, releases both maps with an observable error log. The
// rewrite clears the in-flight flag so the next resync cycle can deliver
// again (one attempt per cycle).
func (d *Dispatcher) bumpPendingPublicationAttempt(p pendingPublication) {
	d.dispatchedMu.Lock()
	defer d.dispatchedMu.Unlock()
	cur, ok := d.pending[p.remediationID]
	if !ok || cur.sessionID != p.sessionID {
		return
	}
	cur.attempts++
	cur.delivering = false
	// CodeRabbit PR #2915 review: space the next attempt one resync
	// interval out, so event bursts cannot exhaust the budget faster
	// than the resync cadence. The anchor is this attempt's completion;
	// a requeue arriving before the spacing elapses skips (one cycle),
	// so the quiescent cadence is ~2 cycles per attempt -- see
	// maxPendingPublicationAttempts.
	cur.nextAttemptAt = time.Now().Add(d.resyncInterval)
	if cur.attempts < maxPendingPublicationAttempts {
		d.pending[p.remediationID] = cur
		return
	}
	delete(d.pending, p.remediationID)
	d.unregisterDispatchedLocked(p.remediationID, p.sessionID)
	d.logger.Error(nil, "terminal publication retries exhausted, abandoning pending terminal status write",
		"remediation_id", p.remediationID, "session_id", p.sessionID,
		"agentSession", p.key.Name, "namespace", p.key.Namespace,
		"attempts", cur.attempts)
}

// OnInteractiveUpgrade implements session.InteractiveUpgradeHookFunc,
// recording a human driver's explicit takeover (UpgradeToInteractive,
// TransitionToUserDriving, ForceTransitionToUserDriving) on
// AgentSession.Status -- distinct from OnTerminal's StatusUserDriving case
// (an autonomous InteractiveHold with no acting user yet).
func (d *Dispatcher) OnInteractiveUpgrade(sessionID, remediationID, username string, groups []string) {
	entry, ok := d.lookupDispatched(remediationID)
	if !ok {
		d.logger.Info("interactive upgrade hook: no agentsession mapping for remediation id, skipping status write",
			"remediation_id", remediationID, "session_id", sessionID)
		return
	}
	if entry.sessionID != "" && entry.sessionID != sessionID {
		d.logger.Info("interactive upgrade hook: stale session attempt, skipping status write",
			"remediation_id", remediationID, "session_id", sessionID,
			"current_session_id", entry.sessionID)
		return
	}
	d.updateStatus(context.Background(), entry.key, func(as *agentsessionv1.AgentSession) bool {
		if isTerminalPhase(as.Status.Phase) {
			return false
		}
		if as.Status.SessionID != "" && as.Status.SessionID != sessionID {
			return false
		}
		as.Status.Interactive = true
		as.Status.ActingUser = username
		as.Status.ActingUserGroups = groups
		return true
	})
}

func dispatchLeaseName(agentSessionName string) string {
	name := "dispatch-" + agentSessionName
	if len(name) > 63 {
		name = name[:63]
	}
	// DNS-1123 subdomain (metadata.name) must start and end with an
	// alphanumeric character; a naive length cut can leave a trailing
	// separator (e.g. "...1787063336-26" chopped to "...1787063336-"),
	// which the API server rejects at Lease-Create time. That rejection is
	// swallowed as a per-tryDispatch error and retried every resync with
	// the same invalid name, permanently blocking dispatch for that
	// AgentSession -- confirmed live via a stuck-forever poll loop
	// (helios08 repro, 2026-08-18, IT-AA #2170). Trim any trailing
	// separators left by the cut.
	name = strings.TrimRight(name, "-.")
	return name
}

// acquireDispatchLease attempts to Create the dispatch Lease for as. On
// AlreadyExists, it attempts to reclaim a stale Lease (owning replica
// crashed without completing) rather than treating every AlreadyExists as
// a lost race.
func (d *Dispatcher) acquireDispatchLease(ctx context.Context, as *agentsessionv1.AgentSession) (bool, bool, error) {
	duration := int32(dispatchLeaseDuration.Seconds())
	now := nowMicroTime()
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dispatchLeaseName(as.Name),
			Namespace: as.Namespace,
			Annotations: map[string]string{
				epochAwareDispatchLeaseAnnotation: agentEpochLeaseValue,
			},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &d.holderIdentity,
			LeaseDurationSeconds: &duration,
			AcquireTime:          now,
			RenewTime:            now,
		},
	}

	createCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()

	err := d.client.Create(createCtx, lease)
	if err == nil {
		return true, as.Status.SessionID != "", nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return false, false, fmt.Errorf("create dispatch lease for agentsession %q: %w", as.Name, err)
	}
	return d.tryReclaimStaleLease(ctx, lease)
}

// tryReclaimStaleLease reclaims lease.Name/Namespace when the current Lease's
// renew deadline has passed or its epoch heartbeat is no longer live. A benign
// lost-race (fresh Lease held by another replica, or the Lease was deleted
// between Create and Get) returns (false, false, nil), not an error.
func (d *Dispatcher) tryReclaimStaleLease(ctx context.Context, want *coordinationv1.Lease) (bool, bool, error) {
	getCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()

	existing := &coordinationv1.Lease{}
	if err := d.client.Get(getCtx, crclient.ObjectKeyFromObject(want), existing); err != nil {
		if apierrors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("get dispatch lease %q: %w", want.Name, err)
	}
	reclaim, err := d.dispatchLeaseNeedsReclaim(ctx, existing)
	if err != nil {
		return false, false, err
	}
	if !reclaim {
		return false, false, nil
	}

	existing.Spec.HolderIdentity = want.Spec.HolderIdentity
	existing.Spec.AcquireTime = want.Spec.AcquireTime
	existing.Spec.RenewTime = want.Spec.RenewTime
	existing.Spec.LeaseDurationSeconds = want.Spec.LeaseDurationSeconds
	existing.Annotations = want.Annotations

	updateCtx, cancel2 := context.WithTimeout(ctx, listTimeout)
	defer cancel2()
	if err := d.client.Update(updateCtx, existing); err != nil {
		if apierrors.IsConflict(err) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("reclaim stale dispatch lease %q: %w", want.Name, err)
	}
	d.logger.Info("reclaimed stale dispatch lease", "lease", want.Name, "namespace", want.Namespace)
	return true, true, nil
}

func (d *Dispatcher) dispatchLeaseNeedsReclaim(ctx context.Context, lease *coordinationv1.Lease) (bool, error) {
	stale := isLeaseStale(lease)
	sameHolder := lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity == d.holderIdentity
	epochAware := d.epochLeaseName != "" && lease.Annotations[epochAwareDispatchLeaseAnnotation] == agentEpochLeaseValue
	if sameHolder && !stale {
		if !epochAware {
			return false, nil
		}
		_, err := d.isLeaseOwnerLive(ctx, lease.Spec.HolderIdentity)
		if err != nil {
			return false, err
		}
		return false, nil
	}
	if stale || !epochAware {
		return stale, nil
	}
	live, err := d.isLeaseOwnerLive(ctx, lease.Spec.HolderIdentity)
	if err != nil {
		return false, err
	}
	return !live, nil
}

// deleteDispatchLease removes the dispatch Lease for agentSessionName so a
// subsequent dispatch attempt (a resync re-considering the same
// AgentSession, or a brand-new AgentSession created under the identical
// name by an AA retry) can immediately acquire a fresh Lease rather than
// waiting out isLeaseStale's dispatchLeaseDuration window (BR-AI-009,
// DD-AA-KA-001 amendment Gap 6). Idempotent and best-effort: NotFound is
// expected (nothing to clean up) and any other error is logged, not fatal
// -- worst case the caller falls back to the pre-existing stale-Lease
// reclaim path once dispatchLeaseDuration elapses.
func (d *Dispatcher) deleteDispatchLease(ctx context.Context, agentSessionName, namespace string) {
	deleteCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()

	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dispatchLeaseName(agentSessionName),
			Namespace: namespace,
		},
	}
	current := &coordinationv1.Lease{}
	if err := d.client.Get(deleteCtx, crclient.ObjectKeyFromObject(lease), current); err != nil {
		if !apierrors.IsNotFound(err) {
			d.logger.Error(err, "failed to get dispatch lease before delete",
				"agentSession", agentSessionName, "namespace", namespace)
		}
		return
	}
	if current.Spec.HolderIdentity == nil || *current.Spec.HolderIdentity != d.holderIdentity {
		d.logger.V(1).Info("skipping dispatch lease delete after ownership changed",
			"agentSession", agentSessionName, "namespace", namespace)
		return
	}
	deleteOptions := &crclient.DeleteOptions{Preconditions: &metav1.Preconditions{
		ResourceVersion: &current.ResourceVersion,
		UID:             &current.UID,
	}}
	if err := d.client.Delete(deleteCtx, current, deleteOptions); err != nil && !apierrors.IsNotFound(err) {
		d.logger.Error(err, "failed to delete dispatch lease after rejected dispatch",
			"agentSession", agentSessionName, "namespace", namespace)
	}
}

func isLeaseStale(l *coordinationv1.Lease) bool {
	if l.Spec.RenewTime == nil || l.Spec.LeaseDurationSeconds == nil {
		return true
	}
	deadline := l.Spec.RenewTime.Add(time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second)
	return time.Now().After(deadline)
}

func (d *Dispatcher) isLeaseOwnerLive(ctx context.Context, holder *string) (bool, error) {
	if holder == nil || *holder == "" {
		return false, nil
	}
	listCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	list := &coordinationv1.LeaseList{}
	opts := []crclient.ListOption{crclient.MatchingLabels{agentEpochLeaseLabel: agentEpochLeaseValue}}
	if d.namespace != "" {
		opts = append(opts, crclient.InNamespace(d.namespace))
	}
	if err := d.client.List(listCtx, list, opts...); err != nil {
		return false, fmt.Errorf("list agent epoch leases: %w", err)
	}
	for i := range list.Items {
		epoch := &list.Items[i]
		if epoch.Spec.HolderIdentity != nil && *epoch.Spec.HolderIdentity == *holder && !isLeaseStale(epoch) {
			return true, nil
		}
	}
	return false, nil
}

// renewDispatchLease refreshes the dispatch Lease's RenewTime on a fixed
// interval until done is closed (investigation finished, or dispatch
// failed to start). Best-effort: a renewal failure is logged, not fatal --
// the next tick retries, and worst case the Lease goes stale and is
// reclaimed by another replica (a safe outcome, not data loss, since a
// terminal Status write always precedes stop() being deferred-called; a
// duplicate reclaim of an actually-still-running investigation is bounded
// by dispatchLeaseDuration and logged on both sides for operator visibility).
func (d *Dispatcher) renewDispatchLease(name, namespace string, done <-chan struct{}) {
	ticker := time.NewTicker(dispatchLeaseRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if !d.renewOnce(name, namespace) {
				return
			}
		}
	}
}

func (d *Dispatcher) renewOnce(name, namespace string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	lease := &coordinationv1.Lease{}
	if err := d.client.Get(ctx, crclient.ObjectKey{Name: name, Namespace: namespace}, lease); err != nil {
		d.logger.Error(err, "dispatch lease renewal: get failed", "lease", name, "namespace", namespace)
		return !apierrors.IsNotFound(err)
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != d.holderIdentity {
		d.logger.Info("dispatch lease renewal stopped after ownership changed", "lease", name, "namespace", namespace)
		return false
	}
	if d.epochLeaseName != "" && lease.Annotations[epochAwareDispatchLeaseAnnotation] == agentEpochLeaseValue {
		live, err := d.isLeaseOwnerLive(ctx, lease.Spec.HolderIdentity)
		if err != nil {
			d.logger.Error(err, "dispatch lease renewal: epoch liveness check failed, retrying next tick", "lease", name, "namespace", namespace)
			return true
		}
		if !live {
			d.logger.Info("dispatch lease renewal stopped after epoch ownership became stale", "lease", name, "namespace", namespace)
			return false
		}
	}
	lease.Spec.RenewTime = nowMicroTime()
	if err := d.client.Update(ctx, lease); err != nil {
		d.logger.Error(err, "dispatch lease renewal: update failed", "lease", name, "namespace", namespace)
		return !apierrors.IsConflict(err) && !apierrors.IsNotFound(err)
	}
	return true
}

func (d *Dispatcher) renewEpochOnce(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, listTimeout)
	defer cancel()
	lease := &coordinationv1.Lease{}
	if err := d.client.Get(ctx, crclient.ObjectKey{Name: d.epochLeaseName, Namespace: d.namespace}, lease); err != nil {
		d.logger.Error(err, "agent epoch Lease renewal: get failed", "lease", d.epochLeaseName, "namespace", d.namespace)
		return
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != d.holderIdentity {
		d.logger.Info("agent epoch Lease renewal stopped after ownership changed", "lease", d.epochLeaseName, "namespace", d.namespace)
		return
	}
	lease.Spec.RenewTime = nowMicroTime()
	if err := d.client.Update(ctx, lease); err != nil {
		d.logger.Error(err, "agent epoch Lease renewal: update failed", "lease", d.epochLeaseName, "namespace", d.namespace)
	}
}

func (d *Dispatcher) releaseEpochLease(ctx context.Context) {
	if d.epochLeaseName == "" {
		return
	}
	lease := &coordinationv1.Lease{}
	if err := d.client.Get(ctx, crclient.ObjectKey{Name: d.epochLeaseName, Namespace: d.namespace}, lease); err != nil {
		return
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != d.holderIdentity {
		return
	}
	deleteOptions := &crclient.DeleteOptions{Preconditions: &metav1.Preconditions{
		ResourceVersion: &lease.ResourceVersion,
		UID:             &lease.UID,
	}}
	if err := d.client.Delete(ctx, lease, deleteOptions); err != nil && !apierrors.IsNotFound(err) {
		d.logger.Error(err, "agent epoch Lease release failed", "lease", d.epochLeaseName, "namespace", d.namespace)
	}
}

func nowMicroTime() *metav1.MicroTime {
	t := metav1.NewMicroTime(time.Now())
	return &t
}
