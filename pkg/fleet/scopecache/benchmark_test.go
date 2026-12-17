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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-logr/logr"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	"github.com/jordigilh/kubernaut/pkg/fleet/scopecache"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	"github.com/jordigilh/kubernaut/test/testutil/redisfault"
	"github.com/redis/go-redis/v9"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// BENCH-FMC-2869-001 [BR-SCOPE-001, AC-4]: cross-cluster scope-check tail
// latency while a guarded namespace read holds the EAIGW registry lock.
//
// Issue #2869 asks whether the registry-lock contention receipted in PR
// #2860's review is observable in practice: the namespace inheritance read
// runs INSIDE EAIGWRegistry.WithCurrent's exclusive lock
// (pkg/fleet/registry/eaigw_registry.go), so a stalled namespace reply holds
// the registry write lock and — via Go's RWMutex writer priority — an
// unrelated cluster's check blocks at its first Snapshot. This benchmark
// measures that wait at the real wire against a real EAIGWRegistry.
//
// Methodology per AGENTS.md's native-benchmark exception: this file is run
// manually on demand (`go test -bench=BenchmarkFencedReadRegistryLock
// -benchmem -benchtime=... ./pkg/fleet/scopecache/`) and MUST NOT be wired
// into any CI job as a pass/fail gate. Absolute numbers are machine- and
// run-dependent; the decision-relevant quantity is the DELTA between the
// contention run's west-wait-ms/op metric and the baseline run's ns/op.
//
// The rotation-window multiplication (the #2858 bounded re-read running up to
// fencedReadMaxAttempts guarded windows inside a fencedReadRetryBudget of
// 1s) is bounded by those constants; this benchmark measures the per-window
// cost that the rotation window multiplies. Choreography per iteration:
//
//  1. arm a hold on east's NAMESPACE read (its 2nd read_verified reply);
//  2. east's check runs and blocks inside WithCurrent holding the registry
//     write lock — this is the guarded namespace read;
//  3. west's check starts; it must block at Snapshot behind the held lock;
//  4. after holdMs, the reply is released and both checks complete;
//  5. the blocked-assertion (west waited >= hold - slack) fails the
//     benchmark if west did not actually contend — a silently-non-blocking
//     run can never report "no contention".
//
// Controls: redis.Options.PoolSize is pinned so pool dynamics cannot
// dominate; the proxy's held reply only blocks the one east connection
// (west's contention is at the registry mutex, not the wire).

const (
	benchHoldDuration = 50 * time.Millisecond
	benchHoldSlack    = 10 * time.Millisecond
)

// benchBackend builds a managed Backend registration object.
func benchBackend(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "gateway.envoyproxy.io/v1alpha1",
		"kind":       "Backend",
		"metadata": map[string]interface{}{
			"name":      name,
			"uid":       "backend-" + name,
			"namespace": "registrations",
			"labels":    map[string]interface{}{registry.ManagedLabel: "true"},
		},
		"status": map[string]interface{}{"endpoint": "https://" + name + ".example"},
	}}
}

// benchRegistryAPI serves the LIST/WATCH pair the EAIGW registry session
// needs: one LIST with both registrations, and open-ended WATCH streams.
type benchRegistryAPI struct {
	items []unstructured.Unstructured
}

func (f *benchRegistryAPI) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("labelSelector") != registry.ManagedLabel+"=true" {
		http.Error(w, "selector required", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Query().Get("watch") != "true" {
		list := unstructured.UnstructuredList{Items: append([]unstructured.Unstructured{}, f.items...)}
		list.SetAPIVersion("gateway.envoyproxy.io/v1alpha1")
		list.SetKind("BackendList")
		list.SetResourceVersion("10")
		if err := json.NewEncoder(w).Encode(&list); err != nil {
			return // client cancellation is observable at the caller
		}
		return
	}
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	<-r.Context().Done() // keep the WATCH stream open; no events needed
}

// benchWorld is the full contention measurement fixture.
type benchWorld struct {
	client      *scopecache.Client
	store       *scopecache.ValkeyStatusStore
	proxy       *redisfault.Proxy
	server      *miniredis.Miniredis
	api         *httptest.Server
	reg         registry.ClusterRegistry
	guard       registry.CurrentRegistrationGuard
	eastIdent   scope.ResourceIdentity
	westIdent   scope.ResourceIdentity
	registryCtx context.CancelFunc
	proxyDone   func()
}

func newBenchWorld(b *testing.B) *benchWorld {
	b.Helper()
	server, err := miniredis.Run()
	if err != nil {
		b.Fatalf("miniredis: %v", err)
	}
	server.SetTime(time.Unix(1_700_000_000, 0))
	proxyCtx, proxyDone := context.WithCancel(context.Background())
	proxy, err := redisfault.New(proxyCtx, server.Addr())
	if err != nil {
		b.Fatalf("redisfault proxy: %v", err)
	}
	store, err := scopecache.NewValkeyStatusStoreAt(proxy.Addr(), func(options *redis.Options) {
		options.PoolSize = 10 // pinned so pool dynamics cannot dominate
	})
	if err != nil {
		b.Fatalf("status store: %v", err)
	}
	if err := store.LoadScript(context.Background()); err != nil {
		b.Fatalf("load script: %v", err)
	}

	api := &benchRegistryAPI{items: []unstructured.Unstructured{*benchBackend("east"), *benchBackend("west")}}
	apiServer := httptest.NewServer(http.HandlerFunc(api.serve))
	dynamicClient, err := dynamic.NewForConfig(&rest.Config{Host: apiServer.URL})
	if err != nil {
		b.Fatalf("dynamic client: %v", err)
	}
	reg, err := registry.NewClusterRegistry(registry.GatewayEAIGW, dynamicClient, registry.RegistryConfig{Namespace: "registrations"}, nil, logr.Discard())
	if err != nil {
		b.Fatalf("cluster registry: %v", err)
	}
	registryCtx, registryCancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() { startErr <- reg.Start(registryCtx) }()
	guard := reg.(registry.CurrentRegistrationGuard)
	deadline := time.Now().Add(10 * time.Second)
	for {
		eastSnap, found := guard.Snapshot("east")
		_, westFound := guard.Snapshot("west")
		if found && westFound && eastSnap.Info.RegistrationUID != "" && reg.Ready() {
			break
		}
		select {
		case err := <-startErr:
			b.Fatalf("registry start: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			b.Fatalf("registry never became ready with both clusters")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Seed both partitions: east's resource is verified-absent with a
	// managed namespace (drives the guarded namespace read); west's
	// resource carries its own managed label (a single-read check).
	readiness, err := scopecache.NewFMCReadinessSnapshot(scopecache.LeasePolicyProcessWideRequired)
	if err != nil {
		b.Fatalf("readiness snapshot: %v", err)
	}
	setupCtx := context.Background()
	eastSnap, found := guard.Snapshot("east")
	if !found {
		b.Fatalf("cluster east missing from registry")
	}
	westSnap, westFound := guard.Snapshot("west")
	if !westFound {
		b.Fatalf("cluster west missing from registry")
	}
	// One writer lease serves both partitions (process-wide lease policy);
	// a second PublishWriterLease with the same transition reads as stale.
	benchFence := scopecache.WriterFence{HolderPodUID: "bench-pod", HolderSessionUID: "bench-session", LeaseEpoch: 1, Fence: 1}
	if err := readiness.ReconcileRegistry(registry.RegistrySnapshot{
		Generation: eastSnap.Revision,
		Registrations: []registry.RegistrationSnapshot{
			{Info: eastSnap.Info, Revision: eastSnap.Revision},
			{Info: westSnap.Info, Revision: westSnap.Revision},
		},
	}); err != nil {
		b.Fatalf("reconcile registry: %v", err)
	}
	lease := scopecache.LeaseView{
		Policy: scopecache.LeasePolicyProcessWideRequired, Active: true, Valid: true,
		Epoch: benchFence.LeaseEpoch, SessionUID: benchFence.HolderSessionUID, WriterFence: benchFence,
		HeartbeatAt: time.Now().UTC(), HeartbeatValid: true,
	}
	if err := readiness.PublishWriterLease(scopecache.WriterFence{}, lease); err != nil {
		b.Fatalf("publish lease: %v", err)
	}
	seedPartition := func(clusterID string, snap registry.RegistrationSnapshot, observations scopecache.ValidatedObservationSet) {
		b.Helper()
		partition := scopecache.PartitionStateKey{ClusterID: clusterID, RegistrationUID: snap.Info.RegistrationUID}
		fence := benchFence
		if err := readiness.BeginPartitionRepair(partition, snap.Info.RegistrationUID, snap.Revision, lease, 1); err != nil {
			b.Fatalf("begin partition repair for %s: %v", clusterID, err)
		}
		start, err := store.BeginRepair(setupCtx, scopecache.BeginRepairRequest{
			Partition: partition, RegistrationUID: snap.Info.RegistrationUID,
			ExpectedRegistryRevision: snap.Revision, WriterFence: fence,
		})
		if err != nil {
			b.Fatalf("begin repair for %s: %v", clusterID, err)
		}
		observations.PageCount = 1
		repair, err := store.Repair(setupCtx, scopecache.RepairRequest{
			Partition: partition, RegistrationUID: snap.Info.RegistrationUID,
			ExpectedRegistryRevision: snap.Revision, WriterFence: fence,
			Generation: start.Generation, Token: start.Token, Observations: observations,
		})
		if err != nil {
			b.Fatalf("repair for %s: %v", clusterID, err)
		}
		if _, err := store.CommitRepair(setupCtx, scopecache.RepairCommitRequest{
			Partition: partition, RegistrationUID: snap.Info.RegistrationUID,
			ExpectedRegistryRevision: snap.Revision, WriterFence: fence,
			Generation: start.Generation, Token: start.Token, ExpectedCount: len(observations.Items), Proof: repair,
		}); err != nil {
			b.Fatalf("commit repair for %s: %v", clusterID, err)
		}
		if err := readiness.PublishPartitionClean(partition, scopecache.PartitionReadiness{
			Key:                  partition,
			RegistrationUID:      snap.Info.RegistrationUID,
			RegistrationRevision: snap.Revision,
			LeaseEpoch:           fence.LeaseEpoch,
			LeaseSessionUID:      fence.HolderSessionUID,
			WriterFence:          fence,
			LeaseHeartbeatAt:     time.Now().UTC(),
			LeaseHeartbeatValid:  true,
			Generation:           1,
			State:                scopecache.PartitionClean,
			CleanCommit:          true,
			RecordValid:          true,
			IndexValid:           true,
			StatusValid:          true,
			RecordTTLValid:       true,
			IndexTTLValid:        true,
			StatusTTLValid:       true,
		}); err != nil {
			b.Fatalf("publish clean partition for %s: %v", clusterID, err)
		}
	}
	seedPartition("east", eastSnap, scopecache.ValidatedObservationSet{
		Complete: true, ItemCount: 2,
		Items: []scopecache.RepairObservation{
			{Identity: scopecache.ResourceIdentity{ClusterID: "east", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web"},
				APIVersion: "apps/v1", LabelsPresent: true, LabelState: scope.LabelStateAbsent, TTL: 30 * time.Second},
			{Identity: scopecache.ResourceIdentity{ClusterID: "east", Version: "v1", Kind: "Namespace", Name: "default"},
				APIVersion: "v1", LabelsPresent: true, LabelState: scope.LabelStateTrue, TTL: 30 * time.Second},
		},
	})
	seedPartition("west", westSnap, scopecache.ValidatedObservationSet{
		Complete: true, ItemCount: 1,
		Items: []scopecache.RepairObservation{
			{Identity: scopecache.ResourceIdentity{ClusterID: "west", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web"},
				APIVersion: "apps/v1", LabelsPresent: true, LabelState: scope.LabelStateTrue, TTL: 30 * time.Second},
		},
	})
	if err := readiness.PublishGlobal(scopecache.FMCGlobalReadiness{
		MCPInitialSync: true, RegistryInitialSync: true, RegistryWatchHealthy: true,
		ScriptReady: true, ValkeyReady: true, LeasePolicy: scopecache.LeasePolicyProcessWideRequired,
	}); err != nil {
		b.Fatalf("publish global readiness: %v", err)
	}

	client, err := scopecache.NewClientWithStatusStore(store, guard, readiness)
	if err != nil {
		b.Fatalf("scope cache client: %v", err)
	}
	b.Cleanup(func() {
		registryCancel()
		_ = store.Close()
		proxy.Close()
		apiServer.Close()
		server.Close()
		proxyDone()
	})
	return &benchWorld{
		client: client, store: store, proxy: proxy, server: server,
		api: apiServer, reg: reg, guard: guard, registryCtx: registryCancel, proxyDone: proxyDone,
		eastIdent: scope.ResourceIdentity{ClusterID: "east", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web"},
		westIdent: scope.ResourceIdentity{ClusterID: "west", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "web"},
	}
}

// runContentionCycle runs one east+west check cycle with east's namespace
// reply held for hold, returning west's wait and both checks' outcomes.
func (w *benchWorld) runContentionCycle(b *testing.B, hold time.Duration) (westWait time.Duration, eastResult scope.ScopeResult, eastErr error, westResult scope.ScopeResult, westErr error) {
	b.Helper()
	release, captured := w.proxy.HoldReplyNth("read_verified", 2)
	eastDone := make(chan struct {
		result scope.ScopeResult
		err    error
	}, 1)
	go func() {
		result, err := w.client.Check(context.Background(), w.eastIdent)
		eastDone <- struct {
			result scope.ScopeResult
			err    error
		}{result: result, err: err}
	}()
	select {
	case <-captured:
	case <-time.After(5 * time.Second):
		b.Fatalf("east's namespace read never reached the wire")
	}
	// west's wait is measured from BEFORE its goroutine is launched, so
	// scheduler launch lag counts toward the wait (a blocked west returns
	// at release time or later; a non-blocking west returns in ~0.3ms).
	// The gates therefore assume launch lag stays far below the hold —
	// a west launched more than hold-slack late could clear both gates
	// without contending; that requires >150x the measured baseline
	// scheduler delay on the same machine, acceptable for a manual-only
	// benchmark.
	westDone := make(chan struct {
		result scope.ScopeResult
		err    error
	}, 1)
	westStart := time.Now()
	go func() {
		result, err := w.client.Check(context.Background(), w.westIdent)
		westDone <- struct {
			result scope.ScopeResult
			err    error
		}{result: result, err: err}
	}()
	time.Sleep(hold)
	// Contention gate: while the hold is still active, west must NOT have
	// completed — a west that finished early never contended for the
	// registry lock, and reporting a wait from such a run would be an
	// artifact. This is the check that makes the measurement real.
	select {
	case <-westDone:
		b.Fatalf("invalid measurement: west completed before the hold was released — no contention to measure")
	default:
	}
	release()
	westOutcome := <-westDone
	westWait = time.Since(westStart) // captured before waiting for east so it measures only west's completion
	eastOutcome := <-eastDone
	return westWait, eastOutcome.result, eastOutcome.err, westOutcome.result, westOutcome.err
}

// BenchmarkFencedReadRegistryLockContention measures west's scope-check wait
// while east's guarded namespace read holds the EAIGW registry lock
// (BENCH-FMC-2869-001). Manual run only; report west-wait-ms/op and compare
// against BenchmarkFencedReadRegistryLockBaseline's ns/op.
func BenchmarkFencedReadRegistryLockContention(b *testing.B) {
	w := newBenchWorld(b)

	// Warmup + validity gate: one cycle must show west actually blocked.
	westWait, eastResult, eastErr, westResult, westErr := w.runContentionCycle(b, benchHoldDuration)
	if eastErr != nil || eastResult.State != scope.ScopeVerifiedManaged {
		b.Fatalf("east check must verify managed; got state=%s err=%v", eastResult.State, eastErr)
	}
	if westErr != nil || westResult.State != scope.ScopeVerifiedManaged {
		b.Fatalf("west check must verify managed; got state=%s err=%v", westResult.State, westErr)
	}
	if westWait < benchHoldDuration-benchHoldSlack {
		b.Fatalf("invalid measurement: west did not contend (waited %s < hold %s)", westWait, benchHoldDuration)
	}

	b.ResetTimer()
	totalWestWait := time.Duration(0)
	for i := 0; i < b.N; i++ {
		westWait, eastResult, eastErr, westResult, westErr = w.runContentionCycle(b, benchHoldDuration)
		if eastErr != nil || eastResult.State != scope.ScopeVerifiedManaged {
			b.Fatalf("iteration %d: east check failed: state=%s err=%v", i, eastResult.State, eastErr)
		}
		if westErr != nil || westResult.State != scope.ScopeVerifiedManaged {
			b.Fatalf("iteration %d: west check failed: state=%s err=%v", i, westResult.State, westErr)
		}
		if westWait < benchHoldDuration-benchHoldSlack {
			b.Fatalf("iteration %d: invalid measurement: west did not contend (waited %s)", i, westWait)
		}
		totalWestWait += westWait
	}
	b.ReportMetric(float64(totalWestWait)/float64(b.N)/float64(time.Millisecond), "west-wait-ms/op")
	b.ReportMetric(float64(benchHoldDuration)/float64(time.Millisecond), "hold-ms")
}

// BenchmarkFencedReadRegistryLockBaseline measures west's uncontended
// scope-check latency (BENCH-FMC-2869-001 baseline). The contention delta is
// west-wait-ms/op minus this ns/op. Manual run only.
func BenchmarkFencedReadRegistryLockBaseline(b *testing.B) {
	w := newBenchWorld(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result, err := w.client.Check(context.Background(), w.westIdent)
		if err != nil || result.State != scope.ScopeVerifiedManaged {
			b.Fatalf("west check failed: state=%s err=%v", result.State, err)
		}
	}
}
