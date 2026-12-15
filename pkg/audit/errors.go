/*
Copyright 2025 Jordi Gil.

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

package audit

import (
	"errors"
	"fmt"
	"net/http"
)

// ========================================
// AUDIT ERROR TYPES (GAP-11)
// 📋 Design Decision: DD-AUDIT-002 | BR-AUDIT-001
// Authority: ADR-032 "No Audit Loss"
// ========================================
//
// These error types enable differentiation between:
// - Client errors (4xx): Invalid request, should NOT retry
// - Server errors (5xx): Server failure, SHOULD retry
// - Network errors: Connection failure, SHOULD retry
//
// This supports the BufferedAuditStore retry logic:
// - 4xx errors → Don't retry, move to DLQ with "invalid" reason
// - 5xx errors → Retry with exponential backoff
// - Network errors → Retry with exponential backoff
//
// Defense-in-Depth Testing:
// - Unit tests: test/unit/audit/http_client_test.go
// - Unit tests: test/unit/audit/errors_test.go
// ========================================

// RetryableError interface allows checking if an error should trigger retry
type RetryableError interface {
	error
	IsRetryable() bool
}

// HTTPError represents an HTTP error from the Data Storage Service
type HTTPError struct {
	StatusCode int
	Message    string
}

// Error implements the error interface
func (e *HTTPError) Error() string {
	return fmt.Sprintf("Data Storage Service returned status %d: %s", e.StatusCode, e.Message)
}

// IsRetryable returns true for errors that may succeed on retry:
//   - 401/403 auth errors: transient when using file-based SA token rotation (#1056)
//   - 429 Too Many Requests: transient backpressure (CodeRabbit #2851) — retried
//     with the store's exponential backoff; the batch is retained if retries fail
//   - 404 Not Found: ROUTE-LEVEL, not event-level (CodeRabbit #2851,
//     comment 4932130471) — the batch endpoint is temporarily unavailable
//     (service discovery lag, route not yet registered, pod restarting);
//     like 5xx, a later retry can succeed once the route exists. Any 404
//     that decodes to a typed/problem response lands here; one that fails
//     to decode (e.g. a misconfigured gateway's HTML 404) still retries
//     via IsRetryable's fail-safe default for unknown errors. Quarantining
//     valid events on a route-level 404 would irrevocably lose them.
//   - 5xx server errors: transient infrastructure failures
//
// Other 4xx errors (400, 409, 422) are NOT retryable — they indicate invalid
// request data. 409 is a genuine event-id conflict (DD-AUDIT-010: the id is
// already bound to different logical content); the conflicting events are
// quarantined, never retried or counted as written (#2844).
func (e *HTTPError) IsRetryable() bool {
	if e.IsAuthError() {
		return true
	}
	if e.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if e.StatusCode == http.StatusNotFound {
		// Route-level failure (CodeRabbit #2851, 4932130471): retry like 5xx
		// so the batch is retained for a later flush instead of quarantined.
		return true
	}
	return e.StatusCode >= 500 && e.StatusCode < 600
}

// IsAuthError returns true for authentication/authorization errors (401, 403).
// These are classified separately from data errors (400, 422) because auth errors
// are transient when services use file-based SA token rotation (#1056).
//
// Note on 401 vs 403 retry semantics:
//   - 401: AuthTransport invalidates the token cache → next retry re-reads from disk → self-heals.
//   - 403: AuthTransport does NOT invalidate the cache (refresh won't fix a permissions issue).
//     Retries for 403 rely on RBAC propagation delays resolving between attempts. If the 403
//     persists, the batch is RETAINED in memory after MaxRetries like any other
//     exhausted-retries path (issue #2844: never silently dropped) and is disclosed via
//     failed_batch_count and the Close() error — distinguish an ongoing permissions problem
//     from audit loss by those signals.
func (e *HTTPError) IsAuthError() bool {
	return e.StatusCode == 401 || e.StatusCode == 403
}

// Is4xxError returns true for client errors (400-499)
func (e *HTTPError) Is4xxError() bool {
	return e.StatusCode >= 400 && e.StatusCode < 500
}

// IsPayloadTooLarge returns true for HTTP 413 (Payload Too Large).
//
// CodeRabbit #2851 (comment 4935323317): DataStorage derives its
// request-body cap from the OPERATOR-CONFIGURABLE maxBodySize (clamped
// 1–50 MiB). A 413 therefore means "too large for the CURRENT cap", not
// "invalid" — a later cap raise would admit the event. At the BATCH
// level 413 stays NON-retryable (retrying the whole batch would retain
// it at the lane head — the exact head-of-line wedge the quarantine
// design exists to prevent); bisection shrinks aggregate-size rejections
// until only genuinely-oversized SINGLETONS remain, and those are routed
// to the bounded deferred-413 retry lane (store.go: deferChunk413)
// instead of the forensic quarantine, so a cap change can still recover
// them without blocking later events.
func (e *HTTPError) IsPayloadTooLarge() bool {
	return e.StatusCode == http.StatusRequestEntityTooLarge
}

// IsPayloadTooLargeError reports whether err wraps an HTTPError with
// status 413 (see (*HTTPError).IsPayloadTooLarge for the semantics).
func IsPayloadTooLargeError(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.IsPayloadTooLarge()
}

// Is5xxError returns true for server errors (500-599)
func (e *HTTPError) Is5xxError() bool {
	return e.StatusCode >= 500 && e.StatusCode < 600
}

// NetworkError represents a network-level error (connection failure, timeout)
type NetworkError struct {
	Underlying error
}

// Error implements the error interface
func (e *NetworkError) Error() string {
	return fmt.Sprintf("network error: %v", e.Underlying)
}

// IsRetryable returns true - network errors should always be retried
func (e *NetworkError) IsRetryable() bool {
	return true
}

// Unwrap returns the underlying error
func (e *NetworkError) Unwrap() error {
	return e.Underlying
}

// MarshalError represents a JSON marshaling error
// Marshal errors are NOT retryable - they indicate code bugs or data issues
type MarshalError struct {
	Underlying error
}

// Error implements the error interface
func (e *MarshalError) Error() string {
	return fmt.Sprintf("failed to marshal audit event: %v", e.Underlying)
}

// IsRetryable returns false - marshal errors cannot be fixed by retry
func (e *MarshalError) IsRetryable() bool {
	return false
}

// Unwrap returns the underlying error
func (e *MarshalError) Unwrap() error {
	return e.Underlying
}

// NewHTTPError creates a new HTTPError with the given status code and message
func NewHTTPError(statusCode int, message string) *HTTPError {
	return &HTTPError{
		StatusCode: statusCode,
		Message:    message,
	}
}

// NewNetworkError creates a new NetworkError wrapping the underlying error
func NewNetworkError(err error) *NetworkError {
	return &NetworkError{
		Underlying: err,
	}
}

// NewMarshalError creates a new MarshalError wrapping the underlying error
func NewMarshalError(err error) *MarshalError {
	return &MarshalError{
		Underlying: err,
	}
}

// IsRetryable checks if an error should trigger retry
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}

	var retryable RetryableError
	if errors.As(err, &retryable) {
		return retryable.IsRetryable()
	}

	// Default: unknown errors are retryable (fail-safe)
	return true
}

// Is4xxError checks if an error is a 4xx HTTP error
func Is4xxError(err error) bool {
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Is4xxError()
	}
	return false
}

// Is5xxError checks if an error is a 5xx HTTP error
func Is5xxError(err error) bool {
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Is5xxError()
	}
	return false
}

// IsAuthError checks if an error is an authentication/authorization HTTP error (401/403).
// Supports wrapped errors via errors.As (#1056).
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.IsAuthError()
	}
	return false
}
