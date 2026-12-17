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

// Package scopecache provides a Valkey-backed scope cache client for checking
// whether remote cluster resources are managed by Kubernaut.
// Used by GW and RO services for low-latency federated scope checking.
package scopecache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// RecordState describes whether a cache entry is a verified observation or
// merely missing/uncertain. A missing entry is not verified unmanaged.
type RecordState string

// #2858: bounded re-read policy for fenced reads. A proof change during a
// fenced read (registry watch rotation, readiness lag, a stale record) is
// re-read against the fresh partition state instead of erroring. The budget
// is deliberately short so one re-read cycle fits inside a single upstream
// FMC scope-check request (the HTTP client wraps the round trip in a 2s
// ceiling, pkg/fleet/fmc/http_client.go), and it is enforced on in-flight
// reads via a per-check deadline context, not just on retry admission.
// Persistent instability still fails
// closed with the retryable registration_changed result (FedRAMP AC-4);
// protocol defects (partition_invalid, cache_error) are never retried
// (SI-10, #2592's never-retry-a-defect mandate). Worst case under
// persistent instability, this multiplies with the upper bounded retries
// (FMC HTTP client 3 attempts, AF checkRRScopeWithRetry 3x750ms) to at
// most 27 fenced reads before failing closed — bounded further by the
// shared 2s HTTP ceiling, and the AF leg multiplies only on nil-error
// retryable results. Acceptable because transient rotations no longer
// surface upstream at all; the multiplication only occurs while the
// decision is already failing closed.
const (
	fencedReadMaxAttempts  = 3
	fencedReadRetryBackoff = 100 * time.Millisecond
	fencedReadRetryBudget  = time.Second
)

// ErrFencedProofChanged reports that a fenced read's record provenance no
// longer matches the partition proof (#2858: retryable within the bounded
// re-read loop; message kept identical for must-gather/log continuity).
var ErrFencedProofChanged = errors.New("scopecache: fenced-read proof changed")

// ErrNamespaceFencedProofChanged is the namespace-inheritance variant of
// ErrFencedProofChanged (#2858).
var ErrNamespaceFencedProofChanged = errors.New("scopecache: namespace fenced-read proof changed")

// ErrFencedProofRotated reports that the partition state shifted while the
// guarded recheck ran (e.g. registry watch rotation published a new fence or
// generation), so the read must be retried against the fresh partition
// state (#2858). It wraps the underlying ReadinessError.
var ErrFencedProofRotated = errors.New("scopecache: fenced-read partition rotated during guard")

const (
	RecordVerifiedPresent RecordState = "verified_present"
	RecordMissing         RecordState = "missing"
	RecordUncertain       RecordState = "uncertain"
)

// CachedObservation is the minimal presence-aware record needed by scope
// checks. It deliberately contains no resource body or arbitrary labels.
type CachedObservation struct {
	State      RecordState
	LabelState scope.LabelState
}

// ObservationReader is the required presence-aware cache-read boundary.
type ObservationReader interface {
	Read(ctx context.Context, key string) (CachedObservation, error)
}

// RegistrationUIDResolver supplies the current Kubernetes registration
// incarnation for a remote cluster. Without it, a status-store read cannot
// distinguish a deleted/recreated registration that reused the same name.
type RegistrationUIDResolver func(clusterID string) (string, bool)

// Client provides scope checking against the Fleet Metadata Cache in Valkey.
// Key format: kubernaut:managed:{clusterID}:{group}/{version}/{kind}:{namespace}/{name}
type Client struct {
	reader       ObservationReader
	statusStore  StatusStore
	registration registry.CurrentRegistrationGuard
	readiness    *FMCReadinessSnapshot
	// now reports the current time for the #2858 re-read policy (deadline
	// creation and retry admission). Production uses time.WithNowFn's
	// default, time.Now; tests inject a controlled clock so execution
	// stalls cannot flip admission decisions.
	now func() time.Time
}

// ClientOption customizes a status-store-backed Client.
type ClientOption func(*Client)

// WithNowFn overrides the clock the #2858 re-read policy uses for its
// deadline creation and retry-admission checks (tests only; production
// uses time.Now).
func WithNowFn(now func() time.Time) ClientOption {
	return func(c *Client) {
		if now != nil {
			c.now = now
		}
	}
}

// NewClient creates a scope cache client backed by actual observations.
func NewClient(reader ObservationReader) *Client {
	return &Client{reader: reader}
}

// NewClientWithStatusStore creates a scope client that reads only the fenced
// v2 materialized state for the current registration incarnation.
func NewClientWithStatusStore(statusStore StatusStore, registration registry.CurrentRegistrationGuard, readiness *FMCReadinessSnapshot, opts ...ClientOption) (*Client, error) {
	if statusStore == nil {
		return nil, fmt.Errorf("scopecache: status store is required")
	}
	if registration == nil {
		return nil, fmt.Errorf("scopecache: registration guard is required")
	}
	if readiness == nil {
		return nil, fmt.Errorf("scopecache: readiness snapshot is required")
	}
	client := &Client{statusStore: statusStore, registration: registration, readiness: readiness, now: time.Now}
	for _, opt := range opts {
		opt(client)
	}
	return client, nil
}

// Check evaluates a resource using the presence-aware cache contract. A
// resource cache miss, expiry, backend error, invalid label, or uncertain
// record never falls through to a managed namespace. Namespace inheritance is
// considered only after the resource itself is verified present and unlabeled.
// A cluster-scoped target resolves at level 1 (its own label); only the
// non-labelable pseudo-target stays unsupported (issue #2670).
func (c *Client) Check(ctx context.Context, resource scope.ResourceIdentity) (scope.ScopeResult, error) {
	if ctx.Err() != nil {
		return unavailableResult("scope_canceled"), ctx.Err()
	}
	// A cluster-level intent has no backing object to carry a label
	// (DD-GATEWAY-CLUSTER-SCOPE-SIGNALS). Must precede GVK validation because
	// the pseudo-target carries no apiVersion. Defense in depth: both fleet
	// entry points validate GVK before delegating.
	if resource.Kind == scope.PseudoKindClusterScope {
		return scope.ScopeResult{
			State: scope.ScopeUnsupported, Provenance: scope.ScopeSourceUnavailable,
			Reason: scope.ReasonClusterScopedTargetUnsupported,
		}, nil
	}
	gvk, err := scope.GVKForIdentity(resource)
	if err != nil {
		return scope.ScopeResult{ //nolint:nilerr // DD-FLEET-015: invalid GVK is a completed domain outcome
			State:      scope.ScopeInvalid,
			Provenance: scope.ScopeSourceUnavailable,
			Reason:     "invalid_resource_gvk",
		}, nil
	}
	if resource.Namespace != "" && scope.IsClusterScopedKind(resource.Kind) {
		return scope.ScopeResult{
			State: scope.ScopeInvalid, Provenance: scope.ScopeSourceUnavailable,
			Reason: scope.ReasonInvalidClusterScopedNamespace,
		}, nil
	}
	if resource.Namespace == "" && scope.IsKnownNamespacedKind(resource.Kind) {
		return scope.ScopeResult{
			State: scope.ScopeInvalid, Provenance: scope.ScopeSourceUnavailable,
			Reason: scope.ReasonNamespacedTargetWithoutNamespace,
		}, nil
	}
	if c.statusStore != nil {
		return c.checkFencedStatus(ctx, resource, gvk.Group, gvk.Version)
	}

	resourceKey, err := BuildKey(resource.ClusterID, gvk.Group, gvk.Version, gvk.Kind, resource.Namespace, resource.Name)
	if err != nil {
		return scope.ScopeResult{ //nolint:nilerr // DD-FLEET-015: invalid identity is a completed domain outcome
			State:      scope.ScopeInvalid,
			Provenance: scope.ScopeSourceUnavailable,
			Reason:     "invalid_resource_identity",
		}, nil
	}
	resourceRecord, err := c.readObservation(ctx, resourceKey)
	if err != nil {
		return unavailableResult("cache_error"), err
	}
	return c.checkResourceObservation(ctx, resource, resourceRecord)
}

func (c *Client) checkFencedStatus(ctx context.Context, resource scope.ResourceIdentity, group, version string) (scope.ScopeResult, error) {
	// #2858: one fenced read is usually enough. A proof change is re-read
	// against the fresh partition state (re-snapshot the registration,
	// re-derive the partition proof, re-run the fenced read) instead of
	// erroring. The first attempt runs under the caller's own deadline
	// only; the fencedReadRetryBudget clock starts at the first proof
	// change (rereadFencedStatus), so a healthy-but-slow single read keeps
	// the upstream ceiling unchanged while the whole re-read cycle still
	// fits inside one upstream FMC scope-check request (2s ceiling,
	// pkg/fleet/fmc/http_client.go).
	result, err := c.attemptFencedRead(ctx, resource, group, version)
	if err == nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// #2858 review (discussion 4956623790): the namespace
			// inheritance read runs INSIDE the guard callback, and go-redis
			// cannot interrupt a wire-blocked read on cancellation — a
			// caller that canceled while the namespace reply was held could
			// otherwise receive a COMPLETED positive decision constructed
			// after it went away. A canceled caller never receives a
			// positive authorization; fail closed with ctx.Err().
			return unavailableResult("registration_changed"), ctxErr
		}
		return result, nil
	}
	if !fencedProofChanged(err) {
		if callerInterrupted(err, ctx) {
			// The caller's own cancellation/deadline ended the read: surface
			// ctx.Err() alongside the interrupted attempt's typed result
			// instead of a misleading cache_error error identity (#2858).
			return result, ctx.Err()
		}
		return result, err
	}
	return c.rereadFencedStatus(ctx, resource, group, version, result, err)
}

// rereadFencedStatus runs the bounded re-read loop after the first attempt
// failed with a proof change. The budget is enforced on in-flight reads:
// retry attempts run under a derived deadline context covering both read
// sites, and when that internal deadline expires mid-attempt the previous
// retryable outcome stands (a budget expiration is instability, not a
// cache defect). Attempt-cap or deadline exhaustion returns the last
// retained attempt's typed result and error, so persistent instability
// still fails closed with the retryable registration_changed result.
// Caller cancellation surfaces ctx.Err() with the last typed result — both
// when the retained outcome is still proof-changed and when the
// cancellation lands mid-read (callerInterrupted); only the RESULT keeps
// the interrupted attempt's typed identity. Only budget-CAUSED failures
// reuse the previous outcome: an independent terminal error from a retry
// keeps its own identity even when it lands coincident with the deadline
// (internalBudgetExpired).
func (c *Client) rereadFencedStatus(ctx context.Context, resource scope.ResourceIdentity, group, version string, result scope.ScopeResult, err error) (scope.ScopeResult, error) {
	deadline := c.now().Add(fencedReadRetryBudget)
	budgetBound := true
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		// The caller's own deadline binds: its expiry is caller-side
		// cancellation, never the internal budget.
		deadline = ctxDeadline
		budgetBound = false
	}
	attemptCtx := ctx
	if budgetBound {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	for retry := 1; fencedProofChanged(err) && retry < fencedReadMaxAttempts; retry++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
		if !c.now().Add(fencedReadRetryBackoff).Before(deadline) {
			break
		}
		timer := time.NewTimer(fencedReadRetryBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, ctx.Err()
		case <-timer.C:
		}
		if !c.now().Before(deadline) {
			break
		}
		nextResult, nextErr := c.attemptFencedRead(attemptCtx, resource, group, version)
		if nextErr != nil && internalBudgetExpired(nextErr, attemptCtx, budgetBound, !c.now().Before(deadline)) {
			// The in-flight read failed because the internal deadline fired;
			// the previous retryable outcome is the honest fail-closed result
			// for persistent instability, not a cache_error.
			break
		}
		result, err = nextResult, nextErr
	}
	return settleFencedReread(ctx, result, err)
}

// settleFencedReread maps the re-read loop's final outcome per the #2858
// contract: a retained proof-change with a canceled caller surfaces
// ctx.Err(); a caller-caused mid-read interruption surfaces ctx.Err() with
// the interrupted attempt's typed result; everything else — cap exhaustion,
// terminal defects, completed outcomes — returns the last retained
// result and error unchanged.
func settleFencedReread(ctx context.Context, result scope.ScopeResult, err error) (scope.ScopeResult, error) {
	if err == nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// #2858 review (discussion 4956623790): a COMPLETED outcome
			// reached after the caller's context ended — e.g. a namespace
			// reply released at the wire after cancellation, which go-redis
			// cannot interrupt — must never deliver a positive decision to
			// a canceled caller. Fail closed with ctx.Err(); the internal
			// budget deadline is deliberately NOT consulted here, so a
			// completed decision at budget expiry still reaches a live
			// caller.
			return unavailableResult("registration_changed"), ctxErr
		}
		return result, nil
	}
	if fencedProofChanged(err) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
	}
	if callerInterrupted(err, ctx) {
		// The caller's own cancellation/deadline ended the read: surface
		// ctx.Err() alongside the interrupted attempt's typed result
		// instead of a misleading cache_error error identity (#2858).
		return result, ctx.Err()
	}
	return result, err
}

// internalBudgetExpired reports that a retry attempt failed because the
// per-check retry deadline fired: BOTH the attempt's error carries the
// deadline cancellation through the store path AND the derived attempt
// context itself has expired (#2858 review: a go-redis DialTimeout also
// surfaces as context.DeadlineExceeded while the recovery deadline is still
// live — that independent dial failure keeps its cache_error identity
// instead of being mistaken for budget expiry). deadlineElapsed reports,
// per the injected clock, that the recovery deadline has passed even if the
// context package's timer has not yet published Err() — go-redis's socket
// deadline can return a matching error first (#2858 review, discussion
// 4956587359). budgetBound is false when the caller's deadline was clamped
// to be the binding one, so its expiry is classified caller-side regardless
// of which timer fires first.
func internalBudgetExpired(err error, attemptCtx context.Context, budgetBound, deadlineElapsed bool) bool {
	return budgetBound &&
		errors.Is(err, context.DeadlineExceeded) &&
		(errors.Is(attemptCtx.Err(), context.DeadlineExceeded) || deadlineElapsed)
}

// callerInterrupted reports that an attempt failed because the CALLER'S
// context ended — cancellation or the caller's own deadline firing mid-read
// (#2858). The interruption cause survives the store path
// (RepairFailureError.cause), so the caller receives ctx.Err() alongside the
// interrupted attempt's typed result. An independent protocol error that
// lands coincident with caller cancellation carries no cancellation cause
// and keeps its terminal identity; an internal-budget expiry is excluded
// because the caller's context is still live when it fires.
func callerInterrupted(err error, caller context.Context) bool {
	if caller.Err() == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// A wire-blocked go-redis read cannot be interrupted by cancellation
	// alone (v9 removed asynchronous cancellation), so a caller-canceled
	// read that dies on the socket surfaces as a transport-class error
	// (EOF, reset, or net timeout) whose chain carries no context error —
	// those count as interruption too (#2858 review, discussion 4956124098;
	// same transport class as fmc.transientScopeTransport). Typed protocol
	// defects (readiness/script errors) keep their terminal identity.
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		func() bool {
			var netErr net.Error
			return errors.As(err, &netErr) && netErr.Timeout()
		}()
}

// fencedProofChanged classifies the transient proof-change signals a bounded
// re-read can absorb (#2858): the registry guard's registration rotation and
// the three proof-mismatch/rotation manifestations inside the guarded
// recheck. Everything else — protocol defects (partition_invalid,
// cache_error), an unavailable partition, completed domain outcomes — is
// terminal for this check.
func fencedProofChanged(err error) bool {
	return errors.Is(err, registry.ErrRegistrationChanged) ||
		errors.Is(err, ErrFencedProofChanged) ||
		errors.Is(err, ErrNamespaceFencedProofChanged) ||
		errors.Is(err, ErrFencedProofRotated)
}

// attemptFencedRead runs one complete fenced-read attempt: snapshot the
// registration, derive the partition proof, read the record, and re-check
// the proof inside the registration guard.
func (c *Client) attemptFencedRead(ctx context.Context, resource scope.ResourceIdentity, group, version string) (scope.ScopeResult, error) {
	if c.registration == nil || c.readiness == nil || c.statusStore == nil {
		return unavailableResult("registration_unavailable"), fmt.Errorf("scopecache: fenced-read dependencies are incomplete")
	}
	snapshot, found := c.registration.Snapshot(resource.ClusterID)
	if !found || snapshot.Info.RegistrationUID == "" {
		return unavailableResult("registration_unavailable"), nil
	}
	partition := PartitionStateKey{ClusterID: resource.ClusterID, RegistrationUID: snapshot.Info.RegistrationUID}
	view := c.readiness.View()
	partitionReadiness, found := view.Partitions[partition]
	if !found {
		return unavailableResult("partition_unavailable"), nil
	}
	proof, err := c.readiness.PartitionReady(partition, snapshot.Info.RegistrationUID, snapshot.Revision,
		partitionReadiness.WriterFence, partitionReadiness.Generation)
	if err != nil {
		// #2660 m5: an invalid proof is a snapshot defect (keep the error);
		// an unavailable partition is an expected operational state carried
		// only in the ScopeResult. Either way callers must not convert this
		// into managed=false.
		return readinessScopeFailure(err)
	}
	request := FencedReadRequest{
		Partition:                partition,
		RegistrationUID:          snapshot.Info.RegistrationUID,
		ExpectedRegistryRevision: snapshot.Revision,
		WriterFence:              proof.WriterFence,
		Generation:               proof.Generation,
		Identity: ResourceIdentity{
			ClusterID: resource.ClusterID,
			Group:     group,
			Version:   version,
			Kind:      resource.Kind,
			Namespace: resource.Namespace,
			Name:      resource.Name,
		},
	}
	record, readErr := c.statusStore.ReadVerified(ctx, request)
	if readErr != nil {
		return unavailableResult("cache_error"), readErr
	}
	var result scope.ScopeResult
	callbackErr := c.registration.WithCurrent(ctx, resource.ClusterID, snapshot.Info.RegistrationUID, snapshot.Revision, func(_ registry.ClusterInfo) error {
		var proofErr error
		result, proofErr = c.recheckFencedRead(ctx, partition, snapshot, request, record, proof)
		return proofErr
	})
	if callbackErr != nil {
		var readinessErr ReadinessError
		if errors.As(callbackErr, &readinessErr) && readinessErr.Code == ReadinessInvalid {
			return unavailableResult("partition_invalid"), callbackErr
		}
		return unavailableResult("registration_changed"), callbackErr
	}
	return result, nil
}

// recheckFencedRead re-establishes the partition proof inside the guarded
// critical section and maps a record that still matches it.
func (c *Client) recheckFencedRead(
	ctx context.Context,
	partition PartitionStateKey,
	snapshot registry.RegistrationSnapshot,
	request FencedReadRequest,
	record FencedReadResult,
	proof FencedReadProof,
) (scope.ScopeResult, error) {
	currentProof, proofErr := c.readiness.PartitionReady(partition, snapshot.Info.RegistrationUID, snapshot.Revision,
		proof.WriterFence, proof.Generation)
	if proofErr != nil {
		var readinessErr ReadinessError
		if errors.As(proofErr, &readinessErr) && readinessErr.Code == ReadinessInvalid {
			// Defensive: site 1 validated the identity before this callback, so
			// an invalid proof here can only mean the readiness snapshot was
			// corrupted between the two reads. A protocol defect is terminal
			// (never retried, #2592).
			return readinessScopeFailure(proofErr)
		}
		// #2858: the partition state shifted while the guarded recheck ran
		// (rotation published a new fence/generation or dropped the clean
		// state). Re-read against the fresh partition state instead of
		// erroring; the guard-error mapping below fails closed with the
		// retryable registration_changed result on persistent rotation.
		return unavailableResult("registration_changed"), fmt.Errorf("%w: %w", ErrFencedProofRotated, proofErr)
	}
	if record.State == ReadMissing && record.MissingReason == MissingReasonRecordAbsent {
		// #2858 review: an absent record under a servable, matching clean
		// partition proof is an expected fail-closed cache miss, not a proof
		// change — it must not consume re-read attempts or backoff. Genuine
		// mismatches (partition, record-proof, index) keep their retryable
		// proof-change identity and fall through to the checks below.
		return c.mapFencedRecord(ctx, request, record, currentProof)
	}
	if !readMatchesProof(record, currentProof) {
		return unavailableResult("registration_changed"), ErrFencedProofChanged
	}
	return c.mapFencedRecord(ctx, request, record, currentProof)
}

// readinessScopeFailure maps a readiness proof rejection to the fail-closed
// scope outcome (#2660 m5). ReadinessInvalid is a snapshot/protocol defect and
// keeps its error so it cannot be mistaken for a transient unavailable
// partition; ReadinessUnavailable is an expected operational state that is
// represented only in the ScopeResult.
func readinessScopeFailure(err error) (scope.ScopeResult, error) {
	var readinessErr ReadinessError
	if errors.As(err, &readinessErr) && readinessErr.Code == ReadinessInvalid {
		return unavailableResult("partition_invalid"), err
	}
	return unavailableResult("partition_unavailable"), nil
}

func (c *Client) mapFencedRecord(ctx context.Context, request FencedReadRequest, record FencedReadResult, proof FencedReadProof) (scope.ScopeResult, error) {
	if record.State != ReadVerified {
		return unavailableResult(ReasonCacheMiss), nil
	}
	switch record.Record.LabelState {
	case scope.LabelStateTrue:
		return verifiedResult(true, scope.ScopeSourceResourceLabel), nil
	case scope.LabelStateFalse:
		return verifiedResult(false, scope.ScopeSourceResourceLabel), nil
	case scope.LabelStateInvalid:
		return scope.ScopeResult{State: scope.ScopeInvalid, Provenance: scope.ScopeSourceUnavailable, Reason: scope.ReasonInvalidResourceLabel}, nil
	case scope.LabelStateAbsent:
		if request.Identity.Namespace == "" || scope.IsClusterScopedKind(request.Identity.Kind) {
			return verifiedResult(false, scope.ScopeSourceNone), nil
		}
		return c.mapNamespaceInheritance(ctx, request, proof)
	default:
		return unavailableResult("uncertain_record"), nil
	}
}

// mapNamespaceInheritance resolves an absent resource label through the
// namespace record under the same partition proof (#2858: the namespace read
// runs inside the registry guard callback; its missing-cause distinction
// mirrors the resource path's).
func (c *Client) mapNamespaceInheritance(ctx context.Context, request FencedReadRequest, proof FencedReadProof) (scope.ScopeResult, error) {
	namespaceRequest := request
	namespaceRequest.Identity = ResourceIdentity{
		ClusterID: request.Identity.ClusterID,
		Version:   "v1",
		Kind:      "Namespace",
		Name:      request.Identity.Namespace,
	}
	namespaceRecord, err := c.statusStore.ReadVerified(ctx, namespaceRequest)
	if err != nil {
		return unavailableResult("namespace_cache_error"), err
	}
	if namespaceRecord.State != ReadVerified {
		// #2858 review: mirror the resource path's missing-cause
		// distinction — a 'missing' caused by a partition, record-proof,
		// or index mismatch (or a legacy bare reply) is a retryable
		// proof change so the bounded re-read covers namespace
		// inheritance too; only a genuinely absent namespace record
		// (record_missing) is the expected fail-closed cache miss.
		if namespaceRecord.State != ReadMissing || namespaceRecord.MissingReason != MissingReasonRecordAbsent {
			return unavailableResult("namespace_proof_mismatch"), ErrNamespaceFencedProofChanged
		}
		return unavailableResult("namespace_cache_miss"), nil
	}
	if !readMatchesProof(namespaceRecord, proof) {
		return unavailableResult("namespace_proof_mismatch"), ErrNamespaceFencedProofChanged
	}
	switch namespaceRecord.Record.LabelState {
	case scope.LabelStateTrue:
		return verifiedResult(true, scope.ScopeSourceNamespaceLabel), nil
	case scope.LabelStateFalse:
		return verifiedResult(false, scope.ScopeSourceNamespaceLabel), nil
	case scope.LabelStateAbsent:
		return verifiedResult(false, scope.ScopeSourceNone), nil
	case scope.LabelStateInvalid:
		return scope.ScopeResult{State: scope.ScopeInvalid, Provenance: scope.ScopeSourceUnavailable, Reason: "invalid_namespace_label"}, nil
	default:
		return unavailableResult("uncertain_namespace_record"), nil
	}
}

func readMatchesProof(result FencedReadResult, proof FencedReadProof) bool {
	return result.State == ReadVerified &&
		result.ProvenRegistryRevision == proof.RegistrationRevision &&
		result.ProvenGeneration == proof.Generation &&
		result.ProvenWriterFence == proof.WriterFence &&
		result.Record.Generation == proof.Generation &&
		result.RecordValid == proof.RecordValid &&
		result.IndexValid == proof.IndexValid &&
		result.StatusValid == proof.StatusValid &&
		result.RecordTTL.Valid == proof.RecordTTLValid &&
		result.IndexTTL.Valid == proof.IndexTTLValid &&
		result.StatusTTL.Valid == proof.StatusTTLValid
}

func (c *Client) checkResourceObservation(ctx context.Context, resource scope.ResourceIdentity, record CachedObservation) (scope.ScopeResult, error) {
	if record.State != RecordVerifiedPresent {
		if record.State == RecordMissing {
			return unavailableResult(ReasonCacheMiss), nil
		}
		return unavailableResult("uncertain_record"), nil
	}
	switch record.LabelState {
	case scope.LabelStateTrue:
		return verifiedResult(true, scope.ScopeSourceResourceLabel), nil
	case scope.LabelStateFalse:
		return verifiedResult(false, scope.ScopeSourceResourceLabel), nil
	case scope.LabelStateInvalid:
		return scope.ScopeResult{
			State:      scope.ScopeInvalid,
			Provenance: scope.ScopeSourceUnavailable,
			Reason:     scope.ReasonInvalidResourceLabel,
		}, nil
	case scope.LabelStateAbsent:
		// Continue below: only a verified-present, unlabeled resource can
		// inherit a separately verified namespace label.
	default:
		return unavailableResult("uncertain_record"), nil
	}

	return c.checkNamespaceObservation(ctx, resource)
}

func (c *Client) checkNamespaceObservation(ctx context.Context, resource scope.ResourceIdentity) (scope.ScopeResult, error) {
	if resource.Namespace == "" || scope.IsClusterScopedKind(resource.Kind) {
		return verifiedResult(false, scope.ScopeSourceNone), nil
	}

	nsKey, err := BuildKey(resource.ClusterID, "", "v1", "Namespace", "", resource.Namespace)
	if err != nil {
		return scope.ScopeResult{
			State:      scope.ScopeInvalid,
			Provenance: scope.ScopeSourceUnavailable,
			Reason:     "invalid_namespace_identity",
		}, err
	}
	nsRecord, err := c.readObservation(ctx, nsKey)
	if err != nil {
		return unavailableResult("namespace_cache_error"), err
	}
	if nsRecord.State != RecordVerifiedPresent {
		if nsRecord.State == RecordMissing {
			return unavailableResult("namespace_cache_miss"), nil
		}
		return unavailableResult("uncertain_namespace_record"), nil
	}
	switch nsRecord.LabelState {
	case scope.LabelStateTrue:
		return verifiedResult(true, scope.ScopeSourceNamespaceLabel), nil
	case scope.LabelStateFalse:
		return verifiedResult(false, scope.ScopeSourceNamespaceLabel), nil
	case scope.LabelStateAbsent:
		return verifiedResult(false, scope.ScopeSourceNone), nil
	case scope.LabelStateInvalid:
		return scope.ScopeResult{
			State:      scope.ScopeInvalid,
			Provenance: scope.ScopeSourceUnavailable,
			Reason:     "invalid_namespace_label",
		}, nil
	default:
		return unavailableResult("uncertain_namespace_record"), nil
	}
}

func (c *Client) readObservation(ctx context.Context, key string) (CachedObservation, error) {
	if c.reader == nil {
		return CachedObservation{State: RecordUncertain}, fmt.Errorf("scopecache: cache reader is nil")
	}
	return c.reader.Read(ctx, key)
}

func verifiedResult(managed bool, provenance scope.ScopeSource) scope.ScopeResult {
	state := scope.ScopeVerifiedUnmanaged
	if managed {
		state = scope.ScopeVerifiedManaged
	}
	return scope.ScopeResult{
		State:      state,
		Provenance: provenance,
	}
}

// ReasonCacheMiss marks a target with no verified cache record. A missing
// record is never a verified unmanaged decision.
const ReasonCacheMiss = "cache_miss"

func unavailableResult(reason string) scope.ScopeResult {
	return scope.ScopeResult{
		State:      scope.ScopeUnavailable,
		Provenance: scope.ScopeSourceUnavailable,
		Reason:     reason,
		Retryable:  true,
	}
}

// Compile-time verification that Client satisfies scope.ScopeChecker.
var _ scope.ScopeChecker = (*Client)(nil)

// ErrEmptyClusterID is returned when clusterID is empty.
var ErrEmptyClusterID = errors.New("scopecache: clusterID must not be empty")

// ErrEmptyKind is returned when kind is empty.
var ErrEmptyKind = errors.New("scopecache: kind must not be empty")

// ErrEmptyVersion is returned when version is empty (#2592: the strict-GVK
// contract forbids building a cache key for a Kind-only identity).
var ErrEmptyVersion = errors.New("scopecache: version must not be empty")

// ErrEmptyName is returned when name is empty.
var ErrEmptyName = errors.New("scopecache: name must not be empty")

// BuildKey constructs the Valkey key for a managed resource entry.
// Returns an error if required parameters (clusterID, kind, name) are empty.
func BuildKey(clusterID, group, version, kind, namespace, name string) (string, error) {
	if clusterID == "" {
		return "", ErrEmptyClusterID
	}
	if kind == "" {
		return "", ErrEmptyKind
	}
	if name == "" {
		return "", ErrEmptyName
	}
	if version == "" {
		return "", ErrEmptyVersion
	}
	gvr := fmt.Sprintf("%s/%s/%s", group, version, kind)
	nsName := fmt.Sprintf("%s/%s", namespace, name)
	return fmt.Sprintf("kubernaut:managed:%s:%s:%s", clusterID, gvr, nsName), nil
}
