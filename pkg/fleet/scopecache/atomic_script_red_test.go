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
	"time"

	"github.com/alicebob/miniredis/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/redis/go-redis/v9"

	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	"github.com/jordigilh/kubernaut/pkg/fleet/scopecache"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	"github.com/jordigilh/kubernaut/test/testutil/redisfault"
)

// Issue #2870: the shared ScriptManager's load critical section must admit
// callers deadline-aware. After a definitive NOSCRIPT reply, an admitted
// fenced-read retry (including #2858's bounded re-read) queues behind a
// concurrent SCRIPT LOAD before it can issue its own read; a caller whose
// context has expired — or whose deadline elapses while queued — must reject
// fast with the typed unavailable result instead of waiting for the holder's
// load to complete, so the server's eventual fail-closed result still reaches
// the HTTP caller inside its budget. The #2660 execution-uncertainty rule is
// untouched: reload still reissues only after a definitive NOSCRIPT reply,
// never after a lost reply.
//
// Controls: FedRAMP AC-4 (scope decisions stay fail-closed; the typed
// unavailable reaches the caller), SI-10 (terminal defect identities are not
// rewritten), SOC2 CC7.2 (deadline-aware admission keeps the recovery window
// observable instead of silently queueing).
//
// Every queued scenario names an explicit FIRST HOLDER goroutine (unbounded
// context) that acquires the load gate and stalls on the proxy-held
// script:load reply; the probe caller queues behind it (TP-2870 R1). Loaded
// starts as false unless a scenario states otherwise (TP-2870 §5.1).

// scriptGateFixture is a real miniredis behind the redisfault proxy with a
// status store whose script-load admission is observable at the real wire.
type scriptGateFixture struct {
	server    *miniredis.Miniredis
	proxy     *redisfault.Proxy
	store     *scopecache.ValkeyStatusStore
	admin     *redis.Client // direct to miniredis, bypassing the proxy
	proxyDone func()
}

func newScriptGateFixture() *scriptGateFixture {
	server, err := miniredis.Run()
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	DeferCleanup(server.Close)
	proxyCtx, proxyDone := context.WithCancel(context.Background())
	proxy, err := redisfault.New(proxyCtx, server.Addr())
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	admin := redis.NewClient(&redis.Options{Addr: server.Addr()})
	store, err := scopecache.NewValkeyStatusStoreAt(proxy.Addr())
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	f := &scriptGateFixture{
		server: server, proxy: proxy, store: store, admin: admin, proxyDone: proxyDone,
	}
	DeferCleanup(store.Close)
	DeferCleanup(proxy.Close)
	DeferCleanup(func() { _ = admin.Close() })
	DeferCleanup(proxyDone)
	return f
}

// startLoadHolder arms a one-shot script:load hold and runs LoadScript under
// an unbounded context: the holder acquires the load gate and stalls on the
// held reply, so queued probes exercise admission, not the holder's own wire
// failure shape.
func (f *scriptGateFixture) startLoadHolder() (release func(), captured <-chan struct{}, done chan error) {
	release, captured = f.proxy.HoldReply("script:load")
	done = make(chan error, 1)
	go func() { done <- f.store.LoadScript(context.Background()) }()
	return release, captured, done
}

// gatedProbeRequest is a minimal valid fenced-read request for probes that
// only need to reach eval's admission, mirroring IT-FMC-REVIEW-EMPTY-001's.
func gatedProbeRequest() scopecache.FencedReadRequest {
	return scopecache.FencedReadRequest{
		Partition:                scopecache.PartitionStateKey{ClusterID: "gate", RegistrationUID: "uid"},
		RegistrationUID:          "uid",
		ExpectedRegistryRevision: 1,
		WriterFence:              scopecache.WriterFence{HolderPodUID: "pod", HolderSessionUID: "session", LeaseEpoch: 1, Fence: 1},
		Generation:               1,
		Identity:                 scopecache.ResourceIdentity{ClusterID: "gate", Version: "v1", Kind: "Pod", Namespace: "ns", Name: "probe"},
	}
}

var _ = Describe("Script-manager deadline-aware admission (BR-SCOPE-001, #2870)", func() {
	It("UT-FMC-2870-001 [BR-SCOPE-001, AC-4]: a caller whose context is already expired rejects fast with the typed admission result and issues no SCRIPT LOAD", func() {
		f := newScriptGateFixture()

		expired, cancel := context.WithTimeout(context.Background(), -time.Second)
		defer cancel()
		err := f.store.LoadScript(expired)

		Expect(err).To(MatchError(ContainSubstring("script load admission rejected")),
			"the rejection is an admission decision, not a wire failure identity")
		Expect(errors.Is(err, scopecache.ErrScriptUnavailable)).To(BeTrue())
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
		Expect(f.proxy.Calls("script:load")).To(Equal(0), "an expired caller must not reach the wire")
	})

	It("UT-FMC-2870-002a [BR-SCOPE-001, AC-4]: a caller whose deadline elapses while queued behind a stalled load fails closed through Client.Check with ctx.Err()", func() {
		f := newScriptGateFixture()
		release, captured, holderDone := f.startLoadHolder()
		DeferCleanup(release)
		Eventually(captured, 5*time.Second).Should(BeClosed(), "the holder must stall on the held script:load reply")

		info := registry.ClusterInfo{ID: "cluster-a", RegistrationUID: "registration-a", ToolPrefix: "cluster-a__"}
		partition := scopecache.PartitionStateKey{ClusterID: info.ID, RegistrationUID: info.RegistrationUID}
		fence := scopecache.WriterFence{HolderPodUID: "pod-a", HolderSessionUID: "session-a", LeaseEpoch: 1, Fence: 1}
		readiness := cleanReadiness(partition, info, 1, fence, 1)
		guard := &staticRegistrationGuard{
			snapshot: registry.RegistrationSnapshot{Info: info, Revision: 1},
			found:    true,
		}
		client, err := scopecache.NewClientWithStatusStore(f.store, guard, readiness)
		Expect(err).ToNot(HaveOccurred())

		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		type checkOutcome struct {
			result scope.ScopeResult
			err    error
		}
		done := make(chan checkOutcome, 1)
		go func() {
			result, err := client.Check(ctx, scope.ResourceIdentity{
				ClusterID: info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
			})
			done <- checkOutcome{result: result, err: err}
		}()

		var outcome checkOutcome
		Eventually(done, 2*time.Second).Should(Receive(&outcome),
			"a deadline-expired caller must reject fast instead of queueing behind the stalled load")
		Expect(errors.Is(outcome.err, context.DeadlineExceeded)).To(BeTrue())
		Expect(outcome.result.State).To(Equal(scope.ScopeUnavailable))
		Expect(outcome.result.Reason).To(Equal("cache_error"))
		Expect(outcome.result.Retryable).To(BeTrue(), "the typed unavailable stays fail-closed and retryable")

		// The hold is still active: the probe never waited for the holder.
		Expect(f.proxy.Calls("script:load")).To(Equal(1), "only the holder issued a SCRIPT LOAD")
		release()
		Eventually(holderDone, 5*time.Second).Should(Receive(BeNil()), "the holder completes normally once released")
	})

	It("UT-FMC-2870-002b [BR-SCOPE-001, AC-4]: an internal re-read budget expiry while queued keeps the previous retryable proof-change outcome", func() {
		f := newScriptGateFixture()
		setupCtx := context.Background()
		Expect(f.store.LoadScript(setupCtx)).To(Succeed())

		var holderDone chan error
		release := func() {}
		sacrificialErrs := make(chan error, 1)
		guard := &rotatingRegistrationGuard{failFirst: 1}
		info := registry.ClusterInfo{ID: "cluster-a", RegistrationUID: "registration-a", ToolPrefix: "cluster-a__"}
		guard.snapshot = registry.RegistrationSnapshot{Info: info, Revision: 1}
		// The hook runs INSIDE the Check goroutine (attempt 1's guard call),
		// so it performs only plain-Go choreography and signals results over
		// channels — no Ginkgo assertions run off the spec goroutine.
		guard.onGuardCall = func() {
			if guard.calls != 1 {
				return
			}
			// Between attempt 1 (proof change) and attempt 2 (re-read),
			// make the manager's in-memory loaded flag false again and
			// park a first holder on a stalled bootstrap load, so the
			// re-read's own admission QUEUES on the gate with the internal
			// budget as its binding deadline.
			//
			// Why bootstrap and not the NOSCRIPT recovery: the proxy holds
			// a reply only AFTER the backend executed it, so a stalled
			// forced reload has already restored the server-side script and
			// a second caller's EVALSHA succeeds — a queue behind a forced
			// reload is not constructible at this wire. The forced path
			// shares acquireGate with the bootstrap path, whose queue
			// admission 002a/003/IT-001 prove.
			if err := f.admin.ScriptFlush(setupCtx).Err(); err != nil {
				sacrificialErrs <- err
				return
			}
			// Sacrificial recovery: hold its SCRIPT LOAD reply until its own
			// short deadline aborts the read, so loadLocked fails and resets
			// the in-memory loaded flag (a dropped reply would be retried by
			// go-redis; a held one fails deterministically on the deadline).
			sacRelease, _ := f.proxy.HoldReply("script:load")
			sacCtx, sacCancel := context.WithTimeout(setupCtx, 150*time.Millisecond)
			_, sacrificialErr := f.store.ReadVerified(sacCtx, gatedProbeRequest())
			sacCancel()
			sacrificialErrs <- sacrificialErr
			sacRelease()
			// First holder: a bootstrap load stalled on the held reply.
			var captured <-chan struct{}
			release, captured = f.proxy.HoldReply("script:load")
			holderDone = make(chan error, 1)
			go func() { holderDone <- f.store.LoadScript(context.Background()) }()
			select {
			case <-captured:
			case <-time.After(2 * time.Second):
				// Deliberately below the spec's 4s Eventually window: if
				// the holder never stalls, the Check goroutine exits the
				// hook and fails the spec through its outcome assertions
				// before cleanup reads this hook's writes (no unsynchronized
				// failure-path race).
			}
		}
		// The closure reads `release` at cleanup time, so the holder's hold
		// is released even though the hook reassigns it later (TP-2870 R5).
		DeferCleanup(func() {
			release()
			if holderDone != nil {
				select {
				case <-holderDone:
				case <-time.After(5 * time.Second):
				}
			}
		})

		partition := scopecache.PartitionStateKey{ClusterID: info.ID, RegistrationUID: info.RegistrationUID}
		fence := scopecache.WriterFence{HolderPodUID: "pod-a", HolderSessionUID: "session-a", LeaseEpoch: 1, Fence: 1}
		readiness := cleanReadiness(partition, info, 1, fence, 1)
		client, err := scopecache.NewClientWithStatusStore(f.store, guard, readiness)
		Expect(err).ToNot(HaveOccurred())

		// The caller's context stays LIVE; the fencedReadRetryBudget (1s)
		// is the binding deadline, so the expiry is budget-caused, never
		// caller-side.
		type checkOutcome struct {
			result scope.ScopeResult
			err    error
		}
		done := make(chan checkOutcome, 1)
		go func() {
			defer GinkgoRecover()
			result, err := client.Check(context.Background(), scope.ResourceIdentity{
				ClusterID: info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
			})
			done <- checkOutcome{result: result, err: err}
		}()

		var outcome checkOutcome
		Eventually(done, 4*time.Second).Should(Receive(&outcome),
			"the budget expiry must consume the queued admission rejection within the bounded re-read window")
		var sacrificialErr error
		Eventually(sacrificialErrs, 4*time.Second).Should(Receive(&sacrificialErr),
			"the sacrificial recovery must fail and reset the loaded flag")
		Expect(sacrificialErr).To(HaveOccurred())
		Expect(errors.Is(outcome.err, registry.ErrRegistrationChanged)).To(BeTrue(),
			"the budget expiry consumes the admission rejection; attempt 1's retryable outcome stands")
		Expect(outcome.result.State).To(Equal(scope.ScopeUnavailable))
		Expect(outcome.result.Reason).To(Equal("registration_changed"))
		Expect(outcome.result.Retryable).To(BeTrue())
		Expect(guard.calls).To(Equal(1), "attempt 2 never reached the guard — its read was rejected at admission")
		Expect(f.proxy.Calls("script:load")).To(Equal(3),
			"setup load, sacrificial recovery, and the holder's bootstrap load are the only SCRIPT LOADs; the queued re-read never issued one")
	})

	It("UT-FMC-2870-003 [BR-SCOPE-001, AC-4]: a caller canceled while queued behind a stalled load rejects fast with the typed admission result", func() {
		f := newScriptGateFixture()
		release, captured, holderDone := f.startLoadHolder()
		DeferCleanup(release)
		Eventually(captured, 5*time.Second).Should(BeClosed())

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- f.store.LoadScript(ctx) }()
		// Give the probe time to queue behind the holder, then cancel.
		time.Sleep(50 * time.Millisecond)
		cancel()

		var err error
		Eventually(done, 2*time.Second).Should(Receive(&err),
			"a canceled caller must reject fast instead of queueing behind the stalled load")
		Expect(errors.Is(err, scopecache.ErrScriptUnavailable)).To(BeTrue())
		Expect(errors.Is(err, context.Canceled)).To(BeTrue())
		Expect(f.proxy.Calls("script:load")).To(Equal(1), "only the holder issued a SCRIPT LOAD")

		release()
		Eventually(holderDone, 5*time.Second).Should(Receive(BeNil()))
	})

	It("UT-FMC-2870-004 [BR-SCOPE-001, AC-4, SI-10]: a stale-true loaded flag still forces the NOSCRIPT reload; ScriptReady stays non-blocking and mid-recovery reads complete against the restored script", func() {
		f := newScriptGateFixture()
		setupCtx := context.Background()
		// Start LOADED, then flush server-side: the in-memory flag is
		// stale-true and only a forced reload restores the script.
		Expect(f.store.LoadScript(setupCtx)).To(Succeed())
		Expect(f.store.ScriptReady()).To(BeTrue())
		Expect(f.admin.ScriptFlush(setupCtx).Err()).To(Succeed())

		release, captured := f.proxy.HoldReply("script:load")
		DeferCleanup(release)
		holderDone := make(chan error, 1)
		go func() {
			_, err := f.store.ReadVerified(context.Background(), gatedProbeRequest())
			holderDone <- err
		}()
		Eventually(captured, 5*time.Second).Should(BeClosed(),
			"the holder's NOSCRIPT recovery must stall on the held SCRIPT LOAD — the stale-true flag still forced the reload")

		// #2870 semantics change: ScriptReady no longer blocks behind an
		// in-flight load; the pre-load value is returned immediately.
		ready := make(chan bool, 1)
		go func() { ready <- f.store.ScriptReady() }()
		Eventually(ready, 500*time.Millisecond).Should(Receive(BeTrue()),
			"ScriptReady returns the stale-true value immediately while the forced reload is stalled")

		// A probe arriving while the recovery reply is still held reads
		// against the ALREADY-RESTORED server-side script: the proxy holds
		// replies only after backend execution, so no admission queue
		// forms behind a forced reload (queue admission itself is proven
		// on the bootstrap path by 002a/003/IT-001, which shares
		// acquireGate with the forced path).
		probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		probeDone := make(chan error, 1)
		go func() {
			_, err := f.store.ReadVerified(probeCtx, gatedProbeRequest())
			probeDone <- err
		}()
		Eventually(probeDone, 3*time.Second).Should(Receive(Succeed()),
			"a read arriving mid-recovery completes against the restored script instead of queueing or failing NOSCRIPT-after-recovery")
		Expect(f.proxy.Calls("script:load")).To(Equal(2),
			"setup load plus the holder's forced reload are the only SCRIPT LOADs — the probe issued none of its own")

		// The holder's recovery completes after release: the reload
		// restored the script, proving the definitive-NOSCRIPT rule.
		release()
		Eventually(holderDone, 5*time.Second).Should(Receive(Succeed()), "the forced reload restores the script after release")
	})

	It("UT-FMC-2870-005 [BR-SCOPE-001]: a caller queued behind a successful initial load skips the redundant SCRIPT LOAD", func() {
		f := newScriptGateFixture()
		// The skip lives on the EVAL admission path (LoadScript is the
		// forced recovery entry): the holder is a fenced read whose
		// bootstrap load stalls, and the probe is a second fenced read
		// queueing behind it.
		release, captured := f.proxy.HoldReply("script:load")
		DeferCleanup(release)
		holderDone := make(chan error, 1)
		go func() {
			_, err := f.store.ReadVerified(context.Background(), gatedProbeRequest())
			holderDone <- err
		}()
		Eventually(captured, 5*time.Second).Should(BeClosed(), "the holder's bootstrap load must stall on the held reply")

		probeDone := make(chan error, 1)
		go func() {
			_, err := f.store.ReadVerified(context.Background(), gatedProbeRequest())
			probeDone <- err
		}()
		release()
		Eventually(holderDone, 5*time.Second).Should(Receive(BeNil()))
		Eventually(probeDone, 5*time.Second).Should(Receive(BeNil()),
			"a caller queued behind a digest-verified load succeeds without reloading")
		Expect(f.proxy.Calls("script:load")).To(Equal(1),
			"the second admission must skip the redundant SCRIPT LOAD — the first load's digest was already verified")
	})

	It("UT-FMC-2870-007 [BR-SCOPE-001]: the held SCRIPT LOAD digest reply is delivered intact (wire fidelity of the script:load classification)", func() {
		f := newScriptGateFixture()
		release, captured, holderDone := f.startLoadHolder()
		DeferCleanup(release)
		Eventually(captured, 5*time.Second).Should(BeClosed(), "the SCRIPT LOAD reply must be captured by the script:load classification")
		Expect(f.proxy.Calls("script:load")).To(Equal(1))

		release()
		// loadLocked verifies the returned digest against the embedded
		// digest: a byte-corrupted delivery would fail the comparison.
		Eventually(holderDone, 5*time.Second).Should(Receive(BeNil()), "the held digest reply is delivered byte-intact after release")
		Expect(f.store.ScriptReady()).To(BeTrue())
		_, err := f.store.ReadVerified(context.Background(), gatedProbeRequest())
		Expect(err).ToNot(HaveOccurred(), "a follow-up read works over the delivered script")
	})

	It("UT-FMC-2870-008 [BR-SCOPE-001, AC-4]: the explicit recovery entry re-verifies the script even when the in-memory flag is stale-true", func() {
		f := newScriptGateFixture()
		setupCtx := context.Background()
		// Start LOADED, then flush server-side: a recovery LoadScript must
		// not trust the stale-true in-memory flag — it re-issues SCRIPT LOAD
		// and re-verifies the digest (CodeRabbit review, PR #2872: the
		// documented explicit recovery path must return a server-verified
		// result).
		Expect(f.store.LoadScript(setupCtx)).To(Succeed())
		Expect(f.admin.ScriptFlush(setupCtx).Err()).To(Succeed())
		Expect(f.store.ScriptReady()).To(BeTrue(), "the in-memory flag stays true after a server-side flush")

		Expect(f.store.LoadScript(setupCtx)).To(Succeed())
		Expect(f.proxy.Calls("script:load")).To(Equal(2),
			"the recovery entry must re-issue SCRIPT LOAD against the flushed server, not skip on the stale flag")
		// The server-side script is restored and verified.
		_, err := f.store.ReadVerified(setupCtx, gatedProbeRequest())
		Expect(err).ToNot(HaveOccurred())
	})

	It("IT-FMC-2870-001 [BR-SCOPE-001, AC-4]: a deadline-expired caller through the production ReadVerified entry fails closed typed instead of queueing", func() {
		f := newScriptGateFixture()
		release, captured, holderDone := f.startLoadHolder()
		DeferCleanup(release)
		Eventually(captured, 5*time.Second).Should(BeClosed())

		probeCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		probeDone := make(chan struct {
			result scopecache.FencedReadResult
			err    error
		}, 1)
		go func() {
			result, err := f.store.ReadVerified(probeCtx, gatedProbeRequest())
			probeDone <- struct {
				result scopecache.FencedReadResult
				err    error
			}{result: result, err: err}
		}()

		var outcome struct {
			result scopecache.FencedReadResult
			err    error
		}
		Eventually(probeDone, 2*time.Second).Should(Receive(&outcome),
			"the production read entry must reject fast instead of queueing behind the stalled load")
		var repairErr scopecache.RepairFailureError
		Expect(errors.As(outcome.err, &repairErr)).To(BeTrue())
		Expect(repairErr.Failure.Code).To(Equal(scopecache.RepairFailureScriptUnavailable))
		Expect(repairErr.Failure.Retryable).To(BeTrue())
		Expect(errors.Is(outcome.err, scopecache.ErrScriptUnavailable)).To(BeTrue())
		Expect(errors.Is(outcome.err, context.DeadlineExceeded)).To(BeTrue(),
			"the caller's deadline survives the store path so callers can classify the budget expiry")
		Expect(outcome.result.State).To(Equal(scopecache.ReadUncertain), "a rejected read never claims a verified observation")
		Expect(f.proxy.Calls("script:load")).To(Equal(1))

		release()
		Eventually(holderDone, 5*time.Second).Should(Receive(BeNil()))
	})
})
