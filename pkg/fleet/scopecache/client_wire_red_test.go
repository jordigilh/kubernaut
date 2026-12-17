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

	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	"github.com/jordigilh/kubernaut/pkg/fleet/scopecache"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	"github.com/jordigilh/kubernaut/test/testutil/redisfault"
)

// CodeRabbit real-wire probe (discussion 4956124098): go-redis v9.24.1 cannot
// interrupt an already-blocked socket read on context cancellation (v9 removed
// asynchronous cancellation), so a caller that cancels while a read_verified
// reply is held at the wire receives a transport-class failure whose chain
// carries no context error. The client must still surface ctx.Err() alongside
// the interrupted attempt's typed result — the UT fakes in client_reread_test
// return ctx.Err() directly and cannot prove this.

var _ = Describe("Fenced-read cancellation at the real Valkey wire (BR-SCOPE-001, #2858)", func() {
	It("UT-FMC-2858-021 [BR-SCOPE-001, AC-4]: caller cancellation during a wire-blocked read surfaces ctx.Err(), not a bare transport cache_error", func() {
		server, err := miniredis.Run()
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(server.Close)

		proxyCtx, proxyDone := context.WithCancel(context.Background())
		proxy, err := redisfault.New(proxyCtx, server.Addr())
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(proxy.Close)

		store, err := scopecache.NewValkeyStatusStoreAt(proxy.Addr())
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(store.Close)

		release, captured := proxy.HoldReply("read_verified")
		DeferCleanup(release)

		info := registry.ClusterInfo{ID: "cluster-a", RegistrationUID: "registration-a", ToolPrefix: "cluster-a__"}
		partition := scopecache.PartitionStateKey{ClusterID: info.ID, RegistrationUID: info.RegistrationUID}
		fence := scopecache.WriterFence{HolderPodUID: "pod-a", HolderSessionUID: "session-a", LeaseEpoch: 1, Fence: 1}
		readiness := cleanReadiness(partition, info, 1, fence, 1)
		guard := &staticRegistrationGuard{
			snapshot: registry.RegistrationSnapshot{Info: info, Revision: 1},
			found:    true,
		}
		client, err := scopecache.NewClientWithStatusStore(store, guard, readiness)
		Expect(err).ToNot(HaveOccurred())

		ctx, cancel := context.WithCancel(context.Background())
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
		Eventually(captured, 5*time.Second).Should(BeClosed(), "attempt 1's fenced read must execute and block on the held reply")

		// Cancel while the socket read is blocked, then break the connection
		// the way a socket timeout or reset does: the read returns a
		// transport-class error whose chain carries no context error, so only
		// the client's post-attempt caller-context check can surface the
		// cancellation.
		cancel()
		proxy.Close()

		var outcome checkOutcome
		Eventually(done, 10*time.Second).Should(Receive(&outcome))
		Expect(errors.Is(outcome.err, context.Canceled)).To(BeTrue(),
			"a caller-canceled wire-blocked read must surface ctx.Err(), not a bare transport cache_error")
		Expect(outcome.result.State).To(Equal(scope.ScopeUnavailable))
		Expect(outcome.result.Retryable).To(BeTrue())
		proxyDone()
	})

	It("UT-FMC-2858-022 [BR-SCOPE-001, SI-10]: an independent protocol error coincident with caller cancellation keeps its terminal identity", func() {
		// Sibling discrimination probe for UT-021: the transport-shaped
		// interruption is classified by causation, not by timing. A terminal
		// protocol defect whose round trip completed independently of the
		// cancellation must never be rewritten to ctx.Err() merely because
		// the caller's context ended — only transport-class failures
		// (EOF/reset/timeout/ctx errors) count as interruption.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fixture := newFencedReReadFixture(
			&rereadStatusStore{
				blockReadsFrom:     1,
				independentError:   "read_verified wrong type",
				onBlockedReadEntry: cancel,
			},
			&rotatingRegistrationGuard{},
		)

		result, err := fixture.client.Check(ctx, scope.ResourceIdentity{
			ClusterID: fixture.info.ID, Version: "v1", Kind: "Node", Name: "worker-1",
		})

		Expect(errors.Is(err, context.Canceled)).To(BeFalse(), "a terminal protocol error keeps its identity despite the canceled caller")
		Expect(err).To(MatchError(ContainSubstring("read_verified wrong type")))
		Expect(result.State).To(Equal(scope.ScopeUnavailable))
		Expect(result.Reason).To(Equal("cache_error"))
		Expect(fixture.store.resourceReads).To(Equal(1), "a terminal defect is never re-read")
	})

	It("UT-FMC-2858-027 [BR-SCOPE-001, AC-4]: caller cancellation during the wire-blocked NAMESPACE read fails closed when the reply is released", func() {
		// CodeRabbit namespace probe (discussion 4956623790): the namespace
		// inheritance read runs INSIDE the guard callback, and go-redis
		// cannot interrupt a wire-blocked read on cancellation. Cancelling
		// while the namespace reply is held, then RELEASING the reply
		// normally (the proxy stays open — no socket death), must never
		// deliver the completed positive decision to the canceled caller:
		// Check returns ctx.Err() with a fail-closed result.
		server, err := miniredis.Run()
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(server.Close)
		server.SetTime(time.Unix(1_700_000_000, 0))

		proxyCtx, proxyDone := context.WithCancel(context.Background())
		proxy, err := redisfault.New(proxyCtx, server.Addr())
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(proxy.Close)

		store, err := scopecache.NewValkeyStatusStoreAt(proxy.Addr())
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(store.Close)
		setupCtx := context.Background()
		Expect(store.LoadScript(setupCtx)).To(Succeed())

		// Commit a verified-absent resource record (triggers namespace
		// inheritance) and a verified-true namespace record, mirroring the
		// IT-FMC-CACHE-004 repair choreography at the real wire.
		partition := scopecache.PartitionStateKey{ClusterID: "cluster-a", RegistrationUID: "registration-a"}
		fence := scopecache.WriterFence{HolderPodUID: "pod-a", HolderSessionUID: "session-a", LeaseEpoch: 1, Fence: 1}
		start, err := store.BeginRepair(setupCtx, scopecache.BeginRepairRequest{
			Partition:                partition,
			RegistrationUID:          partition.RegistrationUID,
			ExpectedRegistryRevision: 4,
			WriterFence:              fence,
		})
		Expect(err).ToNot(HaveOccurred())
		resource := scopecache.ResourceIdentity{ClusterID: "cluster-a", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web"}
		namespace := scopecache.ResourceIdentity{ClusterID: "cluster-a", Version: "v1", Kind: "Namespace", Name: "default"}
		observations := scopecache.ValidatedObservationSet{
			Items: []scopecache.RepairObservation{
				{Identity: resource, APIVersion: "apps/v1", LabelsPresent: true, LabelState: scope.LabelStateAbsent, TTL: 30 * time.Second},
				{Identity: namespace, APIVersion: "v1", LabelsPresent: true, LabelState: scope.LabelStateTrue, TTL: 30 * time.Second},
			},
			Complete:  true,
			PageCount: 1,
			ItemCount: 2,
		}
		repair, err := store.Repair(setupCtx, scopecache.RepairRequest{
			Partition:                partition,
			RegistrationUID:          partition.RegistrationUID,
			ExpectedRegistryRevision: 4,
			WriterFence:              fence,
			Generation:               start.Generation,
			Token:                    start.Token,
			Observations:             observations,
		})
		Expect(err).ToNot(HaveOccurred())
		commit, err := store.CommitRepair(setupCtx, scopecache.RepairCommitRequest{
			Partition:                partition,
			RegistrationUID:          partition.RegistrationUID,
			ExpectedRegistryRevision: 4,
			WriterFence:              fence,
			Generation:               start.Generation,
			Token:                    start.Token,
			ExpectedCount:            2,
			Proof:                    repair,
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(commit.CleanCommit).To(BeTrue())

		// Wire the client against the committed proof.
		info := registry.ClusterInfo{ID: "cluster-a", RegistrationUID: "registration-a", ToolPrefix: "cluster-a__"}
		readiness := cleanReadiness(partition, info, 4, fence, start.Generation)
		guard := &staticRegistrationGuard{
			snapshot: registry.RegistrationSnapshot{Info: info, Revision: 4},
			found:    true,
		}
		client, err := scopecache.NewClientWithStatusStore(store, guard, readiness)
		Expect(err).ToNot(HaveOccurred())

		// Hold the SECOND read_verified reply — the namespace inheritance
		// read; the resource read completes and its guard recheck passes.
		release, captured := proxy.HoldReplyNth("read_verified", 2)
		DeferCleanup(release)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type checkOutcome struct {
			result scope.ScopeResult
			err    error
		}
		done := make(chan checkOutcome, 1)
		go func() {
			result, err := client.Check(ctx, scope.ResourceIdentity{
				ClusterID: "cluster-a", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web",
			})
			done <- checkOutcome{result: result, err: err}
		}()
		Eventually(captured, 5*time.Second).Should(BeClosed(), "the namespace read must execute and block on the held reply")

		// Cancel while the namespace socket read is blocked, then release
		// the reply WITHOUT closing the proxy: the read completes
		// normally, mapFencedRecord derives a verified-managed decision —
		// which must never reach the canceled caller.
		cancel()
		release()

		var outcome checkOutcome
		Eventually(done, 10*time.Second).Should(Receive(&outcome))
		Expect(errors.Is(outcome.err, context.Canceled)).To(BeTrue(),
			"a positive decision completed after cancellation must fail closed with ctx.Err(), never be delivered")
		Expect(outcome.result.State).To(Equal(scope.ScopeUnavailable))
		Expect(outcome.result.Retryable).To(BeTrue())
		proxyDone()
	})
})
