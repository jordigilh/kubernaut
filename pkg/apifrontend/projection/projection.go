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

// Package projection owns the shared primitives of every Console read
// family (#2825): the safe wire-state error carrying one bounded
// classification, and the audit-boundary / request-id context helpers that
// keep exactly one attributed audit event per HTTP read (AU-3, CC7.2).
// It deliberately imports only the fleet inventory vocabulary — no
// family may import another family to reach these primitives, and the
// context key types exist ONLY here so a boundary set by one family is
// observed by every other. It is the single definition site of the
// context keys: families re-export or delegate, never re-declare.
package projection

import (
	"context"
	"errors"
	"fmt"

	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// StateError carries a safe wire state while retaining an internal cause
// for tests and handler classification. Handlers must serialize only
// State. Families alias this one concrete type (#2825): errors.As matches
// every family's state errors through the alias chain.
type StateError struct {
	State inventory.State
	Err   error
}

func (e *StateError) Error() string {
	if e == nil || e.Err == nil {
		return string(e.State)
	}
	return fmt.Sprintf("%s: %v", e.State, e.Err)
}

func (e *StateError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// StateOf returns a bounded read state for handler and test classification.
func StateOf(err error) inventory.State {
	var stateErr *StateError
	if errors.As(err, &stateErr) && stateErr != nil {
		return stateErr.State
	}
	return inventory.StateUnavailable
}

// ErrResponseBodyLimitExceeded indicates that a trusted HTTPS response was
// larger than the configured client-side decode budget. Shared by every
// family that pages the Kubernetes API server through a response-limited
// transport (policyread re-exports the same value for its existing callers).
var ErrResponseBodyLimitExceeded = errors.New("response body exceeds configured limit")

type auditBoundaryContextKey struct{}

// WithAuditBoundary marks a request as handler-audited. Service methods skip
// their internal deferred event so the handler can emit exactly one event for
// the final HTTP outcome.
func WithAuditBoundary(ctx context.Context) context.Context {
	return context.WithValue(ctx, auditBoundaryContextKey{}, true)
}

// AuditBoundaryRequested reports whether WithAuditBoundary marked the
// context handler-audited, so service methods skip their internal deferred
// event and the handler emits exactly one attributed event per HTTP read.
func AuditBoundaryRequested(ctx context.Context) bool {
	requested, _ := ctx.Value(auditBoundaryContextKey{}).(bool)
	return requested
}

type requestIDContextKey struct{}

// WithRequestID carries the authenticated HTTP request ID into projection
// audit events without coupling any package to the HTTP request type.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	if requestID == "" {
		return ctx
	}
	return context.WithValue(ctx, requestIDContextKey{}, requestID)
}

// RequestIDFromContext returns the request id carried by WithRequestID, or
// "" when absent — the attribution seam services read for audit events
// (AU-3).
func RequestIDFromContext(ctx context.Context) string {
	if value, ok := ctx.Value(requestIDContextKey{}).(string); ok {
		return value
	}
	return ""
}
