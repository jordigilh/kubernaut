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

package handler_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// IT-AF-2983-OPENAPI: the pinned spec declares on every emitted console
// cursor field the wire shape its derivation guarantees, so any served
// value is a representable cursor for its route's request param and the
// paging walk cannot strand mid-list (FedRAMP SI-10). Same shape-parity
// class as the SessionEvent.message_id pin; shape validation is not
// parsing — the values stay fully opaque.
var _ = Describe("IT-AF-2983-OPENAPI: emitted console cursor shape parity", func() {
	canonicalIDPattern := `^r-[0-9a-f]{64}$`
	offsetCursorPattern := `^v1:[1-9][0-9]*$`

	It("IT-AF-2983-OPENAPI-001: ManagedResourcePage.next_cursor carries the canonical resource-ID shape (BR-SCOPE-001)", func() {
		doc := loadConsoleOpenAPI()
		nextCursor := doc.Components.Schemas["ManagedResourcePage"].Value.Properties["next_cursor"].Value
		Expect(nextCursor.Pattern).To(Equal(canonicalIDPattern),
			"AssemblePage emits the last item's canonical ID, so every served next_cursor is r- + 64 lowercase hex")
	})

	It("IT-AF-2983-OPENAPI-002: PolicyScopePage.nextCursor carries the canonical resource-ID shape (BR-SCOPE-001)", func() {
		doc := loadConsoleOpenAPI()
		nextCursor := doc.Components.Schemas["PolicyScopePage"].Value.Properties["nextCursor"].Value
		Expect(nextCursor.Pattern).To(Equal(canonicalIDPattern),
			"the policy-scope walk emits the last item's canonical ID, so every served nextCursor is r- + 64 lowercase hex")
	})

	It("IT-AF-2983-OPENAPI-003: WorkflowCatalogPage.nextCursor carries the v1 offset-cursor shape (BR-WORKFLOW-006)", func() {
		doc := loadConsoleOpenAPI()
		nextCursor := doc.Components.Schemas["WorkflowCatalogPage"].Value.Properties["nextCursor"].Value
		Expect(nextCursor.Pattern).To(Equal(offsetCursorPattern),
			"encodeCursor emits v1: with a strictly positive offset, matching the patterned remediation-case and execution siblings")
	})
})
