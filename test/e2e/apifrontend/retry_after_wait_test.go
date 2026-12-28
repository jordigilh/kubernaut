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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs register into the apifrontend E2E suite's runner
// (RunSpecs may only be called once per binary); the cells themselves are
// pure and need no cluster.
var _ = Describe("retryAfterWait", func() {
	const fallback = 250 * time.Millisecond

	It("UT-AF-RETRY-001 [BR-E2E-001]: rejects a Retry-After that overflows time.Duration", func() {
		// 9223372037 seconds wraps negative; time.After would fire
		// immediately and defeat the retry pacing. Must fall back.
		Expect(retryAfterWait("9223372037", fallback)).To(Equal(fallback))
	})

	It("UT-AF-RETRY-002 [BR-E2E-001]: honors a sane Retry-After verbatim, caps the rest at the transport ceiling", func() {
		Expect(retryAfterWait("1", fallback)).To(Equal(time.Second))
		Expect(retryAfterWait("3600", fallback)).To(Equal(4 * time.Second))
		Expect(retryAfterWait("9223372036", fallback)).To(Equal(4 * time.Second))
	})

	It("UT-AF-RETRY-003 [BR-E2E-001]: absent, garbage, and non-positive values fall back", func() {
		Expect(retryAfterWait("", fallback)).To(Equal(fallback))
		Expect(retryAfterWait("soon", fallback)).To(Equal(fallback))
		Expect(retryAfterWait("0", fallback)).To(Equal(fallback))
		Expect(retryAfterWait("-5", fallback)).To(Equal(fallback))
	})
})
