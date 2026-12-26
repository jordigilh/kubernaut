package session

import (
	"context"
	"sync/atomic"
)

// ContextStartedMetadataKey is the A2A result-metadata key carrying the
// fresh-start discriminator (#2947, BR-SESS-026). Presence with value
// ContextStartedValue on the final task event means the send created a new
// session; absence means it resumed one — only for sends that resolved a
// session. A send that failed before session resolution carries no
// create-versus-resume receipt (absence means neither).
const ContextStartedMetadataKey = "kubernaut_context_started"

// ContextStartedValue is the only value the discriminator carries; there is
// deliberately no "reattached" value — create-vs-resume is knowable only at
// Create time, so the stamp can underclaim (absent) but never overclaim.
const ContextStartedValue = "fresh_start"

// freshStartKey is the ctx key for the request-scoped fresh-start decision.
type freshStartKey struct{}

// FreshStartDecision is the mutable, request-scoped fresh-start marker
// (#2947): SessionInterceptor.Before injects it, CRDSessionService.Create
// marks it, SessionInterceptor.After reads it. Holder pattern per
// pkg/shared/auth/middleware.go WithFailureReasonCapture — a WithValue at
// Create could never reach After because context.Context is immutable.
// The flag is atomic: Create runs on the detached producer goroutine while
// After reads on the consumer goroutine for events enqueued pre-Create.
type FreshStartDecision struct {
	started atomic.Bool
}

// MarkStarted records that this send created a session. Nil-safe: a Create
// with no holder in ctx (e.g. MCP-bridge-driven) is a no-op.
func (d *FreshStartDecision) MarkStarted() {
	if d == nil {
		return
	}
	d.started.Store(true)
}

// Started reports whether a session was created during this send.
func (d *FreshStartDecision) Started() bool {
	return d != nil && d.started.Load()
}

// WithFreshStartDecision injects a fresh-start decision holder into ctx.
func WithFreshStartDecision(ctx context.Context) (context.Context, *FreshStartDecision) {
	d := &FreshStartDecision{}
	return context.WithValue(ctx, freshStartKey{}, d), d
}

// FreshStartDecisionFromContext returns the holder in ctx, or nil when absent.
func FreshStartDecisionFromContext(ctx context.Context) *FreshStartDecision {
	d, _ := ctx.Value(freshStartKey{}).(*FreshStartDecision)
	return d
}
