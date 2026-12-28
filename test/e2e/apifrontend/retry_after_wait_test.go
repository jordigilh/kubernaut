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

package e2e_test

import (
	"math"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs register into the apifrontend E2E suite's runner
// (RunSpecs may only be called once per binary); the cells themselves are
// pure and need no cluster.
var _ = Describe("retryAfterWait", func() {
	const fallback = 250 * time.Millisecond

	// Largest whole-second value this platform can parse whose conversion
	// also fits time.Duration; 32-bit hosts cap at MaxInt32 (the portability
	// contract OCR sig 5b2d001ec311024c).
	boundarySeconds := int64(math.MaxInt64 / int64(time.Second))
	if strconv.IntSize == 32 {
		boundarySeconds = math.MaxInt32
	}

	It("UT-AF-RETRY-001 [BR-E2E-001]: rejects a Retry-After that overflows time.Duration", func() {
		// 9223372037 seconds wraps negative on 64-bit; time.After would
		// fire immediately and defeat the retry pacing. On 32-bit hosts
		// Atoi rejects it out of int range. Both paths must fall back.
		Expect(retryAfterWait("9223372037", fallback)).To(Equal(fallback))
	})

	It("UT-AF-RETRY-002 [BR-E2E-001]: honors the platform boundary and normal values", func() {
		Expect(retryAfterWait(strconv.FormatInt(boundarySeconds, 10), fallback)).
			To(Equal(time.Duration(boundarySeconds) * time.Second))
		Expect(retryAfterWait("1", fallback)).To(Equal(time.Second))
	})

	It("UT-AF-RETRY-003 [BR-E2E-001]: absent, garbage, and non-positive values fall back", func() {
		Expect(retryAfterWait("", fallback)).To(Equal(fallback))
		Expect(retryAfterWait("soon", fallback)).To(Equal(fallback))
		Expect(retryAfterWait("0", fallback)).To(Equal(fallback))
		Expect(retryAfterWait("-5", fallback)).To(Equal(fallback))
	})
})
