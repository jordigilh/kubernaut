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
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs register into whichever Ginkgo suite runs in this test binary
// (TestAuthStaticToken); RunSpecs may only be called once per binary.
var _ = Describe("retryDelay", func() {
	const fallback = 250 * time.Millisecond

	respWith := func(retryAfter string) *http.Response {
		resp := &http.Response{Header: http.Header{}}
		if retryAfter != "" {
			resp.Header.Set("Retry-After", retryAfter)
		}
		return resp
	}

	It("UT-AUTH-RETRY-001 [BR-E2E-001]: rejects a Retry-After that overflows time.Duration", func() {
		// 9223372037 seconds * time.Second wraps negative; a negative wait
		// makes time.After fire immediately, defeating the retry pacing.
		// The overflow value must fall back to the caller's delay.
		Expect(retryDelay(respWith("9223372037"), fallback)).To(Equal(fallback))
	})

	It("UT-AUTH-RETRY-002 [BR-E2E-001]: honors the boundary and normal Retry-After values", func() {
		Expect(retryDelay(respWith("9223372036"), fallback)).To(Equal(9223372036 * time.Second))
		Expect(retryDelay(respWith("1"), fallback)).To(Equal(time.Second))
	})

	It("UT-AUTH-RETRY-003 [BR-E2E-001]: absent, garbage, and non-positive headers fall back to the caller's delay", func() {
		Expect(retryDelay(respWith(""), fallback)).To(Equal(fallback))
		Expect(retryDelay(respWith("soon"), fallback)).To(Equal(fallback))
		Expect(retryDelay(respWith("0"), fallback)).To(Equal(fallback))
		Expect(retryDelay(respWith("-5"), fallback)).To(Equal(fallback))
	})
})
