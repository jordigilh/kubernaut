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

package scopecache

import (
	"context"
	"crypto/sha1" // #nosec G401,G505 -- SHA-1 is the Valkey SCRIPT LOAD/EVALSHA identifier, not a security hash.
	"embed"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
)

//go:embed scripts/fmc_v2_atomic.lua
var atomicScriptFS embed.FS

const atomicScriptPath = "scripts/fmc_v2_atomic.lua"

// ScriptManager loads the one approved mutation script and executes all cache
// operations through its fixed EVALSHA digest.
type ScriptManager struct {
	client *redis.Client
	script string
	digest string

	// gate admits one loader into the SCRIPT LOAD critical section (#2870).
	// It is a buffered channel rather than a sync.Mutex so a queued caller
	// whose context has expired can reject fast with the typed unavailable
	// result instead of waiting for the holder's load to complete — a
	// deadline-expired fenced-read retry (including #2858's bounded
	// re-read) must be able to fail closed inside its own budget.
	gate chan struct{}

	// mu guards loaded. It is never held across a wire call and never held
	// while acquiring the gate (lock order: gate -> mu only).
	mu     sync.Mutex
	loaded bool
}

// atomicCommand prevents go-redis from replaying an EVALSHA whose reply was
// lost. The server may already have mutated the partition. Only eval's explicit
// definitive-NOSCRIPT recovery may issue the command a second time (#2593).
type atomicCommand struct{ *redis.Cmd }

func (*atomicCommand) NoRetry() bool { return true }

func (m *ScriptManager) execute(ctx context.Context, keys []string, args ...interface{}) ([]interface{}, error) {
	commandArgs := make([]interface{}, 0, 3+len(keys)+len(args))
	commandArgs = append(commandArgs, "evalsha", m.digest, len(keys))
	for _, key := range keys {
		commandArgs = append(commandArgs, key)
	}
	commandArgs = append(commandArgs, args...)
	command := &atomicCommand{Cmd: redis.NewCmd(ctx, commandArgs...)}
	if err := m.client.Process(ctx, command); err != nil {
		var serverError redis.Error
		if errors.As(err, &serverError) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: atomic script reply unavailable: %w", ErrAmbiguousWrite, err)
	}
	items, err := asScriptArray(command.Val())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAmbiguousWrite, err)
	}
	return items, nil
}

// NewScriptManager creates a Valkey script manager. Load must succeed before
// the service publishes readiness.
func NewScriptManager(client *redis.Client) (*ScriptManager, error) {
	if client == nil {
		return nil, errors.New("valkey client is required")
	}
	script, err := atomicScriptFS.ReadFile(atomicScriptPath)
	if err != nil {
		return nil, fmt.Errorf("read atomic cache script: %w", err)
	}
	digestBytes := sha1.Sum(script) //nolint:gosec // Redis EVALSHA uses SHA-1 as a protocol digest, not a security primitive
	return &ScriptManager{
		client: client,
		script: string(script),
		digest: fmt.Sprintf("%x", digestBytes[:]),
		gate:   make(chan struct{}, 1),
	}, nil
}

// Digest returns the embedded SHA-1 identifier used by EVALSHA.
func (m *ScriptManager) Digest() string { return m.digest }

// loadedState reports whether the embedded script was verified loaded. #2870
// semantics change: this no longer blocks behind an in-flight load — the
// pre-load value is returned immediately (a startup/recovery readiness poll
// observes the last completed load instead of waiting on a stalled one; the
// readiness residual is receipted on ValkeyStatusStore.ScriptReady).
func (m *ScriptManager) loadedState() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loaded
}

// acquireGate admits one loader into the SCRIPT LOAD critical section,
// rejecting fast (#2870) with the typed unavailable result when the caller's
// context is expired at entry or ends while queued — the caller never joins
// the load queue, so the server's eventual fail-closed result reaches the
// HTTP caller inside its own budget.
func (m *ScriptManager) acquireGate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: script load admission rejected: %w", ErrScriptUnavailable, err)
	}
	select {
	case m.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		// The context can also expire between the entry check and this
		// select with the gate slot free — the send branch may then win.
		// Benign: the bootstrap path's post-acquire check catches it, the
		// skip-if-loaded path returns honest nil, and the forced path fails
		// fast through loadLocked. Do not add a second check here.
		return fmt.Errorf("%w: script load admission rejected: %w", ErrScriptUnavailable, ctx.Err())
	}
}

// releaseGate releases the load critical section. It must be deferred
// immediately after a successful acquireGate and is never called on the
// rejection path.
func (m *ScriptManager) releaseGate() { <-m.gate }

// Load bootstraps the script on the eval admission path and verifies that
// Valkey returned the embedded digest. A caller admitted after another
// loader already verified the digest skips the redundant reload (#2870);
// cancellation is checked BEFORE the shortcut so an expired caller gets the
// typed admission rejection rather than a cached success (CodeRabbit review,
// PR #2872) — fail-closed admission keeps the rejection identity uniform.
// The store's explicit recovery entry (LoadScript) does NOT use this path;
// it forces a reload via reload. A successful Load on an already-loaded
// manager proves only PRIOR verification, not current server state — a
// direct caller must not treat repeated Load success as evidence that
// Valkey currently has the script (CodeRabbit review, PR #2872).
func (m *ScriptManager) Load(ctx context.Context) error {
	if err := m.acquireGate(ctx); err != nil {
		return err
	}
	defer m.releaseGate()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: script load admission rejected: %w", ErrScriptUnavailable, err)
	}
	if m.loadedState() {
		// Another loader verified the digest under this gate; skipping is
		// honest success for a live caller — zero wire work and no
		// unverified claim.
		return nil
	}
	return m.loadLocked(ctx)
}

// reload performs an unconditional server-verified load. It backs the
// definitive-NOSCRIPT recovery in eval and the store's explicit recovery
// entry (LoadScript): after a server-side SCRIPT FLUSH the in-memory loaded
// flag is stale-true, and only a forced reload restores the script (#2660:
// the eval-path reload reissues because the NOSCRIPT reply was definitive,
// never because a reply was lost). There is deliberately no post-acquire
// context check: a caller whose deadline expires after being admitted fails
// through loadLocked's own "script load failed" wrapping (still
// ErrScriptUnavailable-typed, with the context cause preserved by
// go-redis), and adding a rejection here would double-check a caller that
// already holds the gate slot. Note an availability-only side effect: a
// load that fails this way clears the in-memory loaded flag, so readiness
// flaps false even though Valkey may still hold the script — the next eval
// re-bootstraps and fails closed meanwhile.
func (m *ScriptManager) reload(ctx context.Context) error {
	if err := m.acquireGate(ctx); err != nil {
		return err
	}
	defer m.releaseGate()
	return m.loadLocked(ctx)
}

func (m *ScriptManager) loadLocked(ctx context.Context) error {
	digest, err := m.client.ScriptLoad(ctx, m.script).Result()
	if err != nil {
		m.mu.Lock()
		m.loaded = false
		m.mu.Unlock()
		return fmt.Errorf("%w: script load failed: %w", ErrScriptUnavailable, err)
	}
	if digest != m.digest {
		m.mu.Lock()
		m.loaded = false
		m.mu.Unlock()
		return fmt.Errorf("%w: script digest mismatch: got %s want %s", ErrScriptUnavailable, digest, m.digest)
	}
	m.mu.Lock()
	m.loaded = true
	m.mu.Unlock()
	return nil
}

func (m *ScriptManager) eval(ctx context.Context, keys []string, args ...interface{}) ([]interface{}, error) {
	if !m.loadedState() {
		if err := m.Load(ctx); err != nil {
			return nil, err
		}
	}
	result, err := m.execute(ctx, keys, args...)
	if err == nil || !isNoScript(err) {
		return result, err
	}
	if err := m.reload(ctx); err != nil {
		return nil, err
	}
	result, err = m.execute(ctx, keys, args...)
	if isNoScript(err) {
		return nil, fmt.Errorf("%w: NOSCRIPT after recovery", ErrScriptUnavailable)
	}
	return result, err
}

func asScriptArray(value interface{}) ([]interface{}, error) {
	items, ok := value.([]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected atomic script result %T", value)
	}
	return items, nil
}

func isNoScript(err error) bool {
	var serverError redis.Error
	if !errors.As(err, &serverError) {
		return false
	}
	message := strings.TrimSpace(serverError.Error())
	return message == "NOSCRIPT" || strings.HasPrefix(message, "NOSCRIPT ")
}
