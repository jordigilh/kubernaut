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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Internal-package specs: the read_verified reply decoder is unexported, and
// the legacy bare-reply shape (#2858 review, discussion 4956253448) cannot be
// produced by the current script — only the decoder can pin it.
var _ = Describe("read_verified missing-reason decoding (BR-SCOPE-001, #2858)", func() {
	DescribeTable("UT-FMC-2858-023 [BR-SCOPE-001, AC-4]: decodes the missing cause and keeps legacy bare replies mismatch-shaped",
		func(items []interface{}, expected string) {
			Expect(readMissingReason(items)).To(Equal(expected))
		},
		Entry("a reasoned missing reply carries its cause", []interface{}{"missing", "record_missing"}, MissingReasonRecordAbsent),
		Entry("a partition-level missing reply carries its cause", []interface{}{"missing", "partition"}, MissingReasonPartition),
		Entry("a legacy bare missing reply carries no reason (kept mismatch-shaped by the client)", []interface{}{"missing"}, ""),
		Entry("an empty reply carries no reason", []interface{}{}, ""),
	)
})
