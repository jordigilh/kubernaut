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

package auth

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"
)

// RetryOn429Transport is a test-only http.RoundTripper decorator that
// automatically retries requests receiving HTTP 429 (Too Many Requests).
//
// E2E suites run many tests against a rate-limited server; transient 429s
// from the per-IP token-bucket limiter are expected when Ginkgo randomises
// test order. This transport absorbs those transient rejections so that
// individual tests don't need retry logic.
//
// The production rate limiter configuration is intentionally NOT changed;
// this retry lives entirely in test infrastructure.
type RetryOn429Transport struct {
	base       http.RoundTripper
	maxRetries int
	baseDelay  time.Duration
}

// NewRetryOn429Transport wraps base with retry-on-429 behaviour.
// Defaults: up to 8 retries, starting with a 250ms delay (doubling each
// attempt, capped at 4s). Respects Retry-After header when present.
func NewRetryOn429Transport(base http.RoundTripper) *RetryOn429Transport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &RetryOn429Transport{
		base:       base,
		maxRetries: 8,
		baseDelay:  250 * time.Millisecond,
	}
}

// RoundTrip implements http.RoundTripper.
func (t *RetryOn429Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	delay := t.baseDelay
	const maxDelay = 4 * time.Second

	// Snapshot the request body so POST/PUT/PATCH retries can replay it.
	// Ogen-generated clients don't set GetBody, so the standard
	// GetBody-based reset doesn't work. We eagerly buffer the body
	// (test payloads are small) and install a synthetic GetBody.
	if err := installReplayableRequestBody(req); err != nil {
		return nil, err
	}

	for attempt := 0; ; attempt++ {
		resp, err := t.base.RoundTrip(req)
		if err != nil {
			return resp, err
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt >= t.maxRetries {
			return resp, nil
		}

		// Drain body so the connection can be reused.
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		if req.GetBody != nil {
			req.Body, err = req.GetBody()
			if err != nil {
				return nil, fmt.Errorf("retry429: reset request body: %w", err)
			}
		}

		wait := retryDelay(resp, delay)

		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(wait): // ✅ APPROVED EXCEPTION: rate-limiter backoff in test transport
		}

		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}

func installReplayableRequestBody(req *http.Request) error {
	if req.Body == nil || req.GetBody != nil {
		return nil
	}
	bodyBytes, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return fmt.Errorf("retry429: buffer request body: %w", err)
	}
	req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bodyBytes)), nil
	}
	return nil
}

// retry429MaxWait bounds both the doubling backoff and any honored
// Retry-After header: this transport absorbs transient rate-limiter
// rejections, it must never park a test on a multi-year time.After no
// matter what the server claims.
const retry429MaxWait = 4 * time.Second

func retryDelay(resp *http.Response, defaultDelay time.Duration) time.Duration {
	// ParseInt (not Atoi): the parse must behave identically on 32- and
	// 64-bit hosts so the boundary contract is platform-independent.
	secs, err := strconv.ParseInt(resp.Header.Get("Retry-After"), 10, 64)
	if err != nil || secs <= 0 {
		return defaultDelay
	}
	// Above MaxInt64/1e9 the nanosecond conversion wraps negative and
	// time.After fires immediately; fall back instead.
	if secs > math.MaxInt64/int64(time.Second) {
		return defaultDelay
	}
	wait := time.Duration(secs) * time.Second
	if wait > retry429MaxWait {
		wait = retry429MaxWait
	}
	return wait
}
