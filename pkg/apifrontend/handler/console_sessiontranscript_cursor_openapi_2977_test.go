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

// IT-AF-2977-OPENAPI: the pinned spec declares the same wire shape on the
// emitted SessionEvent.message_id and on the TranscriptCursor that echoes
// it back (#2977, DD-AF-026 amendment; FedRAMP SI-10). The walk contract —
// "continue with cursor set to the page's oldest message_id" — is only
// representable when every schema-permitted message_id satisfies the
// cursor pattern; pattern parity between the two schemas is the
// machine-checked form of that guarantee.
var _ = Describe("IT-AF-2977-OPENAPI: cursor/message_id shape parity", func() {
	It("IT-AF-2977-OPENAPI-001: SessionEvent.message_id carries the TranscriptCursor pattern", func() {
		doc := loadConsoleOpenAPI()
		cursor := doc.Components.Schemas["TranscriptCursor"].Value
		Expect(cursor.Pattern).To(Equal(`^st-[0-9a-f]{32}$`),
			"the cursor's pinned SI-10 shape must stay intact")
		messageID := doc.Components.Schemas["SessionEvent"].Value.Properties["message_id"].Value
		Expect(messageID.Pattern).To(Equal(cursor.Pattern),
			"every schema-permitted message_id must satisfy the cursor pattern or the resync walk strands mid-page")
	})
})
