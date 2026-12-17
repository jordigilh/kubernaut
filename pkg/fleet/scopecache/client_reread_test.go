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

package scopecache_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	"github.com/jordigilh/kubernaut/pkg/fleet/scopecache"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// Issue #2858: a proof change during a fenced read (registry watch rotation,
// readiness lag, or a stale record) is re-read against the fresh partition
// state instead of erroring, bounded by a small attempt cap and a short
// wall-clock deadline. Protocol defects (partition_invalid, cache_error) are
// never retried; persistent instability still fails closed with the
// retryable registration_changed result. Controls: FedRAMP AC-4 (scope
// decisions stay fail-closed), SOC2 CC7.2 (rotation storms no longer drown
// genuine anomaly signals), SI-10 (defects are not retried, #2592).

// rereadStatusStore serves echo records whose provenance matches the read
// request (like labelStatusStore), with hooks to inject the #2858 failure
// modes: a stale record on the first (or every) resource or namespace read,
// and a hard read error (cache_error).
type rereadStatusStore struct {
	noOpStatusStore
	label          scope.LabelState
	namespaceLabel scope.LabelState

	resourceReads           int
	namespaceReads          int
	readErr                 error
	mismatchFirstResource   bool
	mismatchResourceAlways  bool
	mismatchFirstNamespace  bool
	mismatchNamespaceAlways bool
	blockReadsFrom          int
	independentError        string
	// absentReason, when set, makes every resource read return a missing
	// record carrying that #2858 reason instead of an echo record.
	absentReason string
	// namespaceAbsentReason, when set, makes every NAMESPACE read return a
	// missing record carrying that #2858 reason (the resource read still
	// serves echo records, driving the inheritance path).
	namespaceAbsentReason string
	// deadlineErrFrom makes resource reads from this 1-based count return a
	// DeadlineExceeded-wrapped error immediately (dial-timeout shaped) rather
	// than blocking until the context expires.
	deadlineErrFrom int
	// onDeadlineErr fires from the deadline-shaped read branch, before the
	// error is returned — the hook point for clock-advance probes.
	onDeadlineErr           func()
	onBlockedReadEntry      func()
}

func (s *rereadStatusStore) ReadVerified(ctx context.Context, request scopecache.FencedReadRequest) (scopecache.FencedReadResult, error) {
	if s.readErr != nil {
		s.resourceReads++
		return scopecache.FencedReadResult{}, s.readErr
	}
	if s.blockReadsFrom > 0 && s.resourceReads+1 >= s.blockReadsFrom {
		// #2858 budget probe: the in-flight read stalls until its context
		// deadline fires, modeling a read slower than the retry budget. The
		// returned error preserves the deadline cause the way the real store
		// does now (RepairFailureError.cause), so internalBudgetExpired can
		// classify it by causation.
		s.resourceReads++
		if s.onBlockedReadEntry != nil {
			// Deterministic cancellation point (#2858): the hook fires once
			// the read is blocked, so cancellation/deadline trips cannot
			// land in a backoff or fixture-setup window.
			s.onBlockedReadEntry()
		}
		<-ctx.Done()
		if s.independentError != "" {
			// A protocol error whose round trip completed independent of
			// the cancellation: no deadline cause in the chain.
			return scopecache.FencedReadResult{}, errors.New(s.independentError)
		}
		return scopecache.FencedReadResult{}, fmt.Errorf("read_verified transport failed: %w", ctx.Err())
	}
	if s.deadlineErrFrom > 0 && s.resourceReads+1 >= s.deadlineErrFrom {
		// #2858 dial-timeout probe: go-redis surfaces a DialTimeout expiry as
		// context.DeadlineExceeded while the recovery deadline is still live.
		// Immediate return — the attempt context never expires.
		s.resourceReads++
		if s.onDeadlineErr != nil {
			s.onDeadlineErr()
		}
		return scopecache.FencedReadResult{}, fmt.Errorf("read_verified dial timeout: %w", context.DeadlineExceeded)
	}
	if s.absentReason != "" {
		s.resourceReads++
		return scopecache.FencedReadResult{State: scopecache.ReadMissing, MissingReason: s.absentReason}, nil
	}
	if s.namespaceAbsentReason != "" && request.Identity.Kind == "Namespace" {
		s.namespaceReads++
		return scopecache.FencedReadResult{State: scopecache.ReadMissing, MissingReason: s.namespaceAbsentReason}, nil
	}
	if request.Identity.Kind == "Namespace" {
		s.namespaceReads++
		label := s.namespaceLabel
		switch {
		case s.mismatchNamespaceAlways:
			return staleRecord(request, label), nil
		case s.mismatchFirstNamespace && s.namespaceReads == 1:
			return staleRecord(request, label), nil
		}
		return echoRecord(request, label), nil
	}
	s.resourceReads++
	switch {
	case s.mismatchResourceAlways:
		return staleRecord(request, s.label), nil
	case s.mismatchFirstResource && s.resourceReads == 1:
		return staleRecord(request, s.label), nil
	}
	return echoRecord(request, s.label), nil
}

// echoRecord mirrors labelStatusStore: a verified record whose provenance
// matches the request, so the client's proof check passes.
func echoRecord(request scopecache.FencedReadRequest, label scope.LabelState) scopecache.FencedReadResult {
	ttl := scopecache.TTLPTTLValidation{Valid: true}
	return scopecache.FencedReadResult{
		State:                  scopecache.ReadVerified,
		ProvenRegistryRevision: request.ExpectedRegistryRevision,
		ProvenGeneration:       request.Generation,
		ProvenWriterFence:      request.WriterFence,
		Record: scopecache.ResourceRecord{
			Identity:   request.Identity,
			LabelState: label,
			Generation: request.Generation,
		},
		RecordValid: true,
		IndexValid:  true,
		StatusValid: true,
		RecordTTL:   ttl,
		IndexTTL:    ttl,
		StatusTTL:   ttl,
	}
}

// staleRecord carries a provenance from a rotated partition, so the guarded
// recheck detects the proof change (#2858's storm mechanism). Both the
// proven generation and the record generation shift together, mirroring the
// real store, which populates both from the same Lua generation field.
func staleRecord(request scopecache.FencedReadRequest, label scope.LabelState) scopecache.FencedReadResult {
	record := echoRecord(request, label)
	record.ProvenGeneration = request.Generation + 1
	record.Record.Generation = request.Generation + 1
	return record
}

// rotatingRegistrationGuard simulates registry rotation (#2858): the first
// failFirst WithCurrent calls fail with the ErrRegistrationChanged sentinel;
// onCurrent runs before every delegated callback (the rotation hook);
// cancelAtCall invokes cancelCtx during that call (cancellation UTs).
type rotatingRegistrationGuard struct {
	snapshot     registry.RegistrationSnapshot
	failFirst    int
	calls        int
	onCurrent    func()
	cancelAtCall int
	cancelCtx    func()
	onGuardCall  func()
}

func (g *rotatingRegistrationGuard) Snapshot(string) (registry.RegistrationSnapshot, bool) {
	return g.snapshot, true
}

func (g *rotatingRegistrationGuard) WithCurrent(ctx context.Context, clusterID, _ string, _ uint64, callback func(registry.ClusterInfo) error) error {
	g.calls++
	if g.onGuardCall != nil {
		// Deterministic cancellation point (#2858): fires inside the guard
		// call, before the retry loop admits another attempt.
		g.onGuardCall()
	}
	if g.cancelAtCall > 0 && g.calls == g.cancelAtCall && g.cancelCtx != nil {
		g.cancelCtx()
	}
	if g.calls <= g.failFirst {
		return fmt.Errorf("%w: cluster %q registration changed", registry.ErrRegistrationChanged, clusterID)
	}
	if g.onCurrent != nil {
		g.onCurrent()
	}
	return callback(g.snapshot.Info)
}

// mutableClock is a test clock the read-entry hooks advance (#2858 review,
// discussion 4956587359): the recovery deadline can be made to ELAPSE while
// the real context timer has not yet published Err(), pinning the
// timer-ordering race deterministically.
type mutableClock struct {
	now time.Time
}

func (m *mutableClock) current() time.Time { return m.now }
func (m *mutableClock) advanceTo(t time.Time) {
	if t.After(m.now) {
		m.now = t
	}
}

// gatedDeadlineCtx is a test context whose deadline is a fixed instant
// derived from a controlled clock (so rereadFencedStatus clamps and the
// CALLER's deadline is the binding one, budgetBound=false) while Done/Err
// fire only when the test trips expire() — from the fake store's
// blocked-read-entry hook. Paired with the injected frozen clock, no
// wall-clock reading gates deadline creation or retry admission, so
// execution stalls cannot flip the test's outcome (#2858, CodeRabbit
// discussion_r4948609145).
type gatedDeadlineCtx struct {
	context.Context
	deadline time.Time
	once     sync.Once
	done     chan struct{}
	mu       sync.Mutex
	err      error
}

func newGatedDeadlineCtx(parent context.Context, deadline time.Time) *gatedDeadlineCtx {
	return &gatedDeadlineCtx{
		Context:  parent,
		deadline: deadline,
		done:     make(chan struct{}),
	}
}

func (c *gatedDeadlineCtx) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *gatedDeadlineCtx) Done() <-chan struct{}       { return c.done }
func (c *gatedDeadlineCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *gatedDeadlineCtx) expire() {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = context.DeadlineExceeded
		c.mu.Unlock()
		close(c.done)
	})
}

// fencedReReadFixture wires a status-store client with the #2858 test fakes
// on a clean partition proof (cleanReadiness).
type fencedReReadFixture struct {
	client    *scopecache.Client
	guard     *rotatingRegistrationGuard
	store     *rereadStatusStore
	readiness *scopecache.FMCReadinessSnapshot
	info      registry.ClusterInfo
	partition scopecache.PartitionStateKey
	fence     scopecache.WriterFence
}

func newFencedReReadFixture(store *rereadStatusStore, guard *rotatingRegistrationGuard) *fencedReReadFixture {
	return newFencedReReadFixtureWithOpts(store, guard)
}

func newFencedReReadFixtureWithOpts(store *rereadStatusStore, guard *rotatingRegistrationGuard, opts ...scopecache.ClientOption) *fencedReReadFixture {
	info := registry.ClusterInfo{ID: "cluster-a", RegistrationUID: "registration-a", ToolPrefix: "cluster-a__"}
	partition := scopecache.PartitionStateKey{ClusterID: info.ID, RegistrationUID: info.RegistrationUID}
	fence := scopecache.WriterFence{HolderPodUID: "pod-a", HolderSessionUID: "session-a", LeaseEpoch: 1, Fence: 1}
	readiness := cleanReadiness(partition, info, 1, fence, 1)
	guard.snapshot = registry.RegistrationSnapshot{Info: info, Revision: 1}
	client, err := scopecache.NewClientWithStatusStore(store, guard, readiness, opts...)
	ExpectWithOffset(2, err).ToNot(HaveOccurred())
	return &fencedReReadFixture{
		client: client, guard: guard, store: store, readiness: readiness,
		info: info, partition: partition, fence: fence,
	}
}

// rotatePartitionGeneration republishes the clean partition under a new
// generation while the guarded recheck runs, the readiness manifestation of
// a mid-check rotation.
func (f *fencedReReadFixture) rotatePartitionGeneration(generation uint64) {
	ExpectWithOffset(1, f.readiness.PublishPartitionClean(f.partition, scopecache.PartitionReadiness{
		Key:                  f.partition,
		RegistrationUID:      f.info.RegistrationUID,
		RegistrationRevision: 1,
		LeaseEpoch:           f.fence.LeaseEpoch,
		LeaseSessionUID:      f.fence.HolderSessionUID,
		WriterFence:          f.fence,
		LeaseHeartbeatAt:     time.Now().UTC(),
		LeaseHeartbeatValid:  true,
		Generation:           generation,
		State:                scopecache.PartitionClean,
		CleanCommit:          true,
		RecordValid:          true,
		IndexValid:           true,
		StatusValid:          true,
		RecordTTLValid:       true,
		IndexTTLValid:        true,
		StatusTTLValid:       true,
	})).To(Succeed())
}

var _ = Describe("Fenced-read bounded re-read on proof change (BR-SCOPE-001, #2858)", func() {
	It("UT-FMC-2858-001 [BR-SCOPE-001, AC-4, CC7.2]: a registration rotation between the fenced read and its guard is absorbed by a fresh re-read", func() {
		fixture := newFencedReReadFixture(&rereadStatusStore{label: scope.LabelStateTrue}, &rotatingRegistrationGuard{failFirst: 1})

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(err).ToNot(HaveOccurred())
		Expect(result.State).To(Equal(scope.ScopeVerifiedManaged))
		Expect(result.Provenance).To(Equal(scope.ScopeSourceResourceLabel))
		Expect(result.Validate()).To(Succeed())
		Expect(fixture.guard.calls).To(Equal(2), "the first guarded recheck fails and the re-read re-checks against the fresh state")
		Expect(fixture.store.resourceReads).To(Equal(2))
	})

	It("UT-FMC-2858-002 [BR-SCOPE-001, AC-4]: persistent registration rotation fails closed after the bounded attempt cap", func() {
		fixture := newFencedReReadFixture(&rereadStatusStore{label: scope.LabelStateTrue}, &rotatingRegistrationGuard{failFirst: 99})

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, registry.ErrRegistrationChanged)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"))
		Expect(result.Retryable).To(BeTrue(), "persistent instability stays fail-closed and retryable")
		Expect(fixture.guard.calls).To(Equal(3), "bounded by the fenced-read attempt cap")
		Expect(fixture.store.resourceReads).To(Equal(3))
	})

	It("UT-FMC-2858-003 [BR-SCOPE-001, AC-4, CC7.2]: a partition generation rotating during the guarded recheck is absorbed by a fresh re-read", func() {
		rotated := false
		var fixture *fencedReReadFixture
		guard := &rotatingRegistrationGuard{}
		guard.onCurrent = func() {
			if !rotated {
				rotated = true
				fixture.rotatePartitionGeneration(2)
			}
		}
		fixture = newFencedReReadFixture(&rereadStatusStore{label: scope.LabelStateTrue}, guard)

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(err).ToNot(HaveOccurred())
		Expect(result.State).To(Equal(scope.ScopeVerifiedManaged))
		Expect(result.Provenance).To(Equal(scope.ScopeSourceResourceLabel))
		Expect(fixture.guard.calls).To(Equal(2), "the stale-fence recheck fails and the re-read derives the fresh generation proof")
	})

	It("UT-FMC-2858-004 [BR-SCOPE-001, AC-4]: a record with stale provenance is re-read and then verifies", func() {
		fixture := newFencedReReadFixture(&rereadStatusStore{label: scope.LabelStateTrue, mismatchFirstResource: true}, &rotatingRegistrationGuard{})

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(err).ToNot(HaveOccurred())
		Expect(result.State).To(Equal(scope.ScopeVerifiedManaged))
		Expect(fixture.store.resourceReads).To(Equal(2))
	})

	It("UT-FMC-2858-005 [BR-SCOPE-001, AC-4]: a persistently stale record fails closed after the bounded attempt cap", func() {
		fixture := newFencedReReadFixture(&rereadStatusStore{label: scope.LabelStateTrue, mismatchResourceAlways: true}, &rotatingRegistrationGuard{})

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, scopecache.ErrFencedProofChanged)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"))
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.store.resourceReads).To(Equal(3))
	})

	It("UT-FMC-2858-006 [BR-SCOPE-001, AC-4, CC7.2]: a persistently rotating partition fails closed after the bounded attempt cap", func() {
		var fixture *fencedReReadFixture
		generation := uint64(1)
		guard := &rotatingRegistrationGuard{}
		guard.onCurrent = func() {
			generation++
			fixture.rotatePartitionGeneration(generation)
		}
		fixture = newFencedReReadFixture(&rereadStatusStore{label: scope.LabelStateTrue}, guard)

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, scopecache.ErrFencedProofRotated)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"))
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.guard.calls).To(Equal(3))
	})

	It("UT-FMC-2858-007 [BR-SCOPE-001, SI-10]: protocol defects are never re-read", func() {
		By("cache_error: a status-store read failure is terminal")
		fixture := newFencedReReadFixture(&rereadStatusStore{readErr: errors.New("valkey connection reset")}, &rotatingRegistrationGuard{})
		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})
		Expect(err).To(HaveOccurred())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("cache_error"))
		Expect(fixture.store.resourceReads).To(Equal(1), "a cache error must not be retried")
		Expect(fixture.guard.calls).To(Equal(0))

		By("partition_invalid: an invalid readiness proof is terminal")
		invalid := newFencedReReadFixture(&rereadStatusStore{label: scope.LabelStateTrue}, &rotatingRegistrationGuard{})
		invalid.guard.snapshot = registry.RegistrationSnapshot{Info: invalid.info, Revision: 0}
		result, err = invalid.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: invalid.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})
		Expect(err).To(HaveOccurred())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("partition_invalid"))
		Expect(invalid.store.resourceReads).To(Equal(0), "an invalid proof fails before any read and must not be retried")
		Expect(invalid.guard.calls).To(Equal(0))
	})

	It("UT-FMC-2858-008 [BR-SCOPE-001, AC-4]: a namespace proof change is re-read; persistent mismatch fails closed as registration_changed", func() {
		By("persistent namespace mismatch fails closed with the retryable registration_changed result")
		persistent := newFencedReReadFixture(&rereadStatusStore{
			label: scope.LabelStateAbsent, namespaceLabel: scope.LabelStateTrue, mismatchNamespaceAlways: true,
		}, &rotatingRegistrationGuard{})
		result, err := persistent.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: persistent.info.ID, Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web",
		})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, scopecache.ErrNamespaceFencedProofChanged)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"))
		Expect(result.Retryable).To(BeTrue())
		Expect(persistent.store.namespaceReads).To(Equal(3))

		By("a transient namespace mismatch is absorbed by the re-read")
		transient := newFencedReReadFixture(&rereadStatusStore{
			label: scope.LabelStateAbsent, namespaceLabel: scope.LabelStateTrue, mismatchFirstNamespace: true,
		}, &rotatingRegistrationGuard{})
		result, err = transient.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: transient.info.ID, Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web",
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(result.State).To(Equal(scope.ScopeVerifiedManaged))
		Expect(result.Provenance).To(Equal(scope.ScopeSourceNamespaceLabel))
		Expect(transient.store.namespaceReads).To(Equal(2))
	})

	It("UT-FMC-2858-009 [BR-SCOPE-001, AC-4]: context cancellation stops the re-read loop and surfaces the cancellation", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// Deterministic: cancellation fires inside the first guard call, so
		// the loop's pre-admission check returns ctx.Err() with the last
		// typed result before another attempt is admitted. The backoff
		// select's ctx.Done branch is behaviorally identical (both return
		// the retained result with ctx.Err() and no further attempts).
		guard := &rotatingRegistrationGuard{failFirst: 99, onGuardCall: cancel}
		fixture := newFencedReReadFixture(&rereadStatusStore{label: scope.LabelStateTrue}, guard)

		result, err := fixture.client.Check(ctx, scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(errors.Is(err, context.Canceled)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"))
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.guard.calls).To(Equal(1), "cancellation must not start another attempt")
	})

	It("UT-FMC-2858-010 [BR-SCOPE-001, AC-4]: internal budget expiry mid-read preserves the last retryable outcome", func() {
		// The second read stalls past the internal 1s retry budget while the
		// caller's context stays alive: the budget is enforced on in-flight
		// reads and the first attempt's retryable registration_changed
		// outcome stands — a budget expiration is instability, not a
		// cache_error defect. The store preserves the deadline cause, so
		// only budget-CAUSED failures reuse the previous outcome.
		fixture := newFencedReReadFixture(
			&rereadStatusStore{label: scope.LabelStateTrue, blockReadsFrom: 2},
			&rotatingRegistrationGuard{failFirst: 1},
		)

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(errors.Is(err, registry.ErrRegistrationChanged)).To(BeTrue(), "the previous retryable error is preserved, not the deadline error")
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"), "internal budget expiry must not surface as cache_error")
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.guard.calls).To(Equal(1), "the stalled second read never reaches the guard")
		Expect(fixture.store.resourceReads).To(Equal(2), "the stalled second read was abandoned at the budget deadline")
	})

	It("UT-FMC-2858-013 [BR-SCOPE-001, SI-10]: a terminal protocol error coincident with budget expiry keeps its identity", func() {
		// CodeRabbit coincidence probe: the second read's round trip
		// completes with an INDEPENDENT protocol error just as the internal
		// deadline fires. The expired context proves elapsed time, not
		// causation — the terminal defect must surface, not the previous
		// retryable outcome.
		fixture := newFencedReReadFixture(
			&rereadStatusStore{label: scope.LabelStateTrue, blockReadsFrom: 2, independentError: "read_verified wrong type"},
			&rotatingRegistrationGuard{failFirst: 1},
		)

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(err).To(MatchError(ContainSubstring("read_verified wrong type")), "the independent protocol error is preserved")
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeFalse(), "the protocol error carries no deadline cause")
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("cache_error"), "a terminal defect is never masked as budget instability")
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.store.resourceReads).To(Equal(2))
	})

	It("UT-FMC-2858-011 [BR-SCOPE-001, AC-4]: caller cancellation during the final attempt surfaces ctx.Err()", func() {
		// Cancellation lands during the third (cap-final) guard call after
		// the guard's own context check, so the guard still returns the
		// proof-change error; the loop's post-settlement check must surface
		// the cancellation instead.
		ctx, cancel := context.WithCancel(context.Background())
		guard := &rotatingRegistrationGuard{failFirst: 99, cancelAtCall: 3, cancelCtx: cancel}
		fixture := newFencedReReadFixture(&rereadStatusStore{label: scope.LabelStateTrue}, guard)

		result, err := fixture.client.Check(ctx, scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(errors.Is(err, context.Canceled)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"), "the last typed result is preserved alongside the cancellation error")
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.guard.calls).To(Equal(3))
	})

	It("UT-FMC-2858-012 [BR-SCOPE-001, AC-4, SI-10]: a caller deadline tighter than the budget fails closed without the internal-expiry mapping", func() {
		// Discriminating probe for the reason-identity split: attempt 1
		// proof-changes (guard rotation) and attempt 2's read stalls until
		// the CALLER's deadline, which the retry deadline is clamped to
		// when it starts at the first proof change. The expiry is
		// caller-side by construction (budgetBound=false), so
		// internalBudgetExpired must not fire and the attempt's own
		// cache_error identity is preserved — without the budgetBound
		// guard this would map to 010's registration_changed. The gated
		// context trips the deadline from the blocked read's entry hook,
		// and the frozen clock removes the last wall-clock dependency:
		// deadline creation and retry admission both compare against the
		// controlled instant, so execution stalls cannot reject read 2.
		start := time.Now()
		ctx := newGatedDeadlineCtx(context.Background(), start.Add(500*time.Millisecond))
		defer ctx.expire()
		fixture := newFencedReReadFixtureWithOpts(
			&rereadStatusStore{label: scope.LabelStateTrue, blockReadsFrom: 2, onBlockedReadEntry: ctx.expire},
			&rotatingRegistrationGuard{failFirst: 1},
			scopecache.WithNowFn(func() time.Time { return start }),
		)

		result, err := fixture.client.Check(ctx, scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue(), "the caller's deadline expiry surfaces as ctx.Err()")
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("cache_error"), "a caller-deadline expiry keeps the attempt's typed identity, not the internal-budget mapping")
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.guard.calls).To(Equal(1))
		Expect(fixture.store.resourceReads).To(Equal(2), "the stalled second read was abandoned at the caller's deadline")
	})

	It("UT-FMC-2858-014 [BR-SCOPE-001, AC-4]: in-flight caller cancellation surfaces ctx.Err() with the typed result", func() {
		By("cancellation interrupting a retry read mid-flight")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		retryFixture := newFencedReReadFixture(
			&rereadStatusStore{label: scope.LabelStateTrue, blockReadsFrom: 2, onBlockedReadEntry: cancel},
			&rotatingRegistrationGuard{failFirst: 1},
		)

		result, err := retryFixture.client.Check(ctx, scope.ResourceIdentity{
			ClusterID: retryFixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(errors.Is(err, context.Canceled)).To(BeTrue(), "the caller's cancellation is surfaced as ctx.Err(), not a cache_error identity")
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("cache_error"), "the interrupted attempt's typed identity is preserved on the result")
		Expect(result.Retryable).To(BeTrue())
		Expect(retryFixture.guard.calls).To(Equal(1))
		Expect(retryFixture.store.resourceReads).To(Equal(2))

		By("cancellation interrupting the first attempt's read")
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		firstFixture := newFencedReReadFixture(
			&rereadStatusStore{label: scope.LabelStateTrue, blockReadsFrom: 1, onBlockedReadEntry: cancel2},
			&rotatingRegistrationGuard{},
		)

		result, err = firstFixture.client.Check(ctx2, scope.ResourceIdentity{
			ClusterID: firstFixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(errors.Is(err, context.Canceled)).To(BeTrue(), "first-attempt in-flight cancellation also surfaces ctx.Err()")
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("cache_error"))
		Expect(result.Retryable).To(BeTrue())
		Expect(firstFixture.store.resourceReads).To(Equal(1))
	})

	It("UT-FMC-2858-018 [BR-SCOPE-001, AC-4]: an absent record is a fail-closed cache miss, never a proof-change retry", func() {
		// CodeRabbit absence probe (discussion 4956068227): the script's
		// 'missing' reply for genuinely absent record/index keys is
		// distinguished from rotation-shaped mismatches. An ordinary miss must
		// return the existing fail-closed cache_miss outcome without
		// consuming re-read attempts or backoff.
		fixture := newFencedReReadFixture(
			&rereadStatusStore{absentReason: scopecache.MissingReasonRecordAbsent},
			&rotatingRegistrationGuard{},
		)

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "unobserved",
		})

		Expect(err).ToNot(HaveOccurred(), "a missing record is an expected operational state, not an error")
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal(scopecache.ReasonCacheMiss))
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.store.resourceReads).To(Equal(1), "an absent record must not be re-read")
		Expect(fixture.guard.calls).To(Equal(1), "the single guarded recheck maps the miss without retrying")
	})

	It("UT-FMC-2858-019 [BR-SCOPE-001, AC-4]: a partition-level missing read stays a retryable proof change", func() {
		// The discriminating sibling of UT-018: a 'missing' caused by a
		// partition-level proof mismatch (mid-window rotation re-committed the
		// status under a new fence/generation) keeps the retryable
		// registration_changed identity and the bounded re-read.
		fixture := newFencedReReadFixture(
			&rereadStatusStore{absentReason: scopecache.MissingReasonPartition},
			&rotatingRegistrationGuard{},
		)

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, scopecache.ErrFencedProofChanged)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"))
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.store.resourceReads).To(Equal(3), "genuine proof mismatches still re-read up to the attempt cap")
	})

	It("UT-FMC-2858-024 [BR-SCOPE-001, AC-4]: record-proof and index-mismatch missing causes stay retryable proof changes", func() {
		// CodeRabbit coverage correction (discussion 4956253448): UT-019 pins
		// the partition reason; a record surviving from another
		// fence/generation and an index/record inconsistency are the same
		// rotation-shaped family and must keep the bounded re-read too.
		By("record_proof: a stale-survivor record keeps the retryable identity")
		recordProof := newFencedReReadFixture(
			&rereadStatusStore{absentReason: scopecache.MissingReasonRecordProof},
			&rotatingRegistrationGuard{},
		)
		result, err := recordProof.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: recordProof.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, scopecache.ErrFencedProofChanged)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"))
		Expect(result.Retryable).To(BeTrue())
		Expect(recordProof.store.resourceReads).To(Equal(3), "a stale-survivor record still re-reads up to the attempt cap")

		By("index_mismatch: a zset score drift keeps the retryable identity")
		indexMismatch := newFencedReReadFixture(
			&rereadStatusStore{absentReason: scopecache.MissingReasonIndexMismatch},
			&rotatingRegistrationGuard{},
		)
		result, err = indexMismatch.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: indexMismatch.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, scopecache.ErrFencedProofChanged)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"))
		Expect(result.Retryable).To(BeTrue())
		Expect(indexMismatch.store.resourceReads).To(Equal(3), "an index/record inconsistency still re-reads up to the attempt cap")
	})

	It("UT-FMC-2858-026 [BR-SCOPE-001, AC-4]: a deadline-shaped error after the recovery deadline elapsed preserves the retryable outcome even before Err() publishes", func() {
		// CodeRabbit timer-ordering probe (discussion 4956587359): go-redis's
		// socket deadline can return a DeadlineExceeded-matching error BEFORE
		// the context package's timer publishes attemptCtx.Err(). The expiry
		// must be classified by the deadline having ELAPSED (per the injected
		// clock), not by Err() publication — while a deadline-shaped error
		// BEFORE the deadline (UT-020's dial timeout) keeps its cache_error
		// identity.
		start := time.Now()
		clock := &mutableClock{now: start}
		fixture := newFencedReReadFixtureWithOpts(
			&rereadStatusStore{
				label:           scope.LabelStateTrue,
				deadlineErrFrom: 2,
				onDeadlineErr:   func() { clock.advanceTo(start.Add(2 * time.Second)) },
			},
			&rotatingRegistrationGuard{failFirst: 1},
			scopecache.WithNowFn(clock.current),
		)

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(errors.Is(err, registry.ErrRegistrationChanged)).To(BeTrue(),
			"the recovery deadline has elapsed (clock past it), so the previous retryable outcome stands even though Err() never published")
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"), "budget expiry is never surfaced as cache_error")
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.store.resourceReads).To(Equal(2))
	})

	It("UT-FMC-2858-028 [BR-SCOPE-001, AC-4]: a proof-change namespace missing read retries; genuine namespace absence stays a cache miss", func() {
		// CodeRabbit namespace missing-cause probe (cfdeebb review, inline
		// comment at client.go:547): the namespace read previously returned
		// namespace_cache_miss for ANY non-verified state, so a
		// rotation-shaped 'missing' (partition/record_proof/index_mismatch)
		// never entered the bounded re-read — the resource path's
		// missing-cause distinction is now mirrored for namespace
		// inheritance.
		By("a partition-level namespace missing read is a retryable proof change")
		partitionMissing := newFencedReReadFixture(
			&rereadStatusStore{label: scope.LabelStateAbsent, namespaceAbsentReason: scopecache.MissingReasonPartition},
			&rotatingRegistrationGuard{},
		)
		result, err := partitionMissing.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: partitionMissing.info.ID, Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web",
		})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, scopecache.ErrNamespaceFencedProofChanged)).To(BeTrue())
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("registration_changed"), "the retryable proof-change family identity, as with the verified namespace mismatch path")
		Expect(result.Retryable).To(BeTrue())
		Expect(partitionMissing.store.namespaceReads).To(Equal(3), "proof-change namespace missing reads re-read up to the attempt cap")

		By("a genuinely absent namespace record stays the fail-closed cache miss")
		genuinelyAbsent := newFencedReReadFixture(
			&rereadStatusStore{label: scope.LabelStateAbsent, namespaceAbsentReason: scopecache.MissingReasonRecordAbsent},
			&rotatingRegistrationGuard{},
		)
		result, err = genuinelyAbsent.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: genuinelyAbsent.info.ID, Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web",
		})
		Expect(err).ToNot(HaveOccurred(), "a genuinely absent namespace record is an expected operational state")
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("namespace_cache_miss"))
		Expect(result.Retryable).To(BeTrue())
		Expect(genuinelyAbsent.store.namespaceReads).To(Equal(1), "genuine namespace absence must not be re-read")
	})

	It("UT-FMC-2858-020 [BR-SCOPE-001, SI-10]: a dial timeout with a live recovery deadline keeps its cache_error identity", func() {
		// CodeRabbit dial-timeout probe (discussion 4956068221): go-redis
		// surfaces a DialTimeout expiry as context.DeadlineExceeded while the
		// recovery context is still live. Only a deadline the recovery budget
		// itself caused may reuse the previous retryable outcome; an
		// independent dial failure keeps the attempt's cache_error identity.
		fixture := newFencedReReadFixture(
			&rereadStatusStore{label: scope.LabelStateTrue, deadlineErrFrom: 2},
			&rotatingRegistrationGuard{failFirst: 1},
		)

		result, err := fixture.client.Check(context.Background(), scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue(), "the dial timeout's deadline cause is preserved in the chain")
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("cache_error"), "a dial timeout is not budget expiry; the cache_error identity is kept")
		Expect(result.Retryable).To(BeTrue())
		Expect(fixture.store.resourceReads).To(Equal(2))
	})
})
