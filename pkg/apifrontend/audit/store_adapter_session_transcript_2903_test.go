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

package audit

import (
	"context"

	"github.com/go-logr/logr"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// #2903 CodeRabbit review: an explicitly recorded event_count=0 (an
// over-budget or empty read) must survive into the stored payload as a
// present zero — distinguishable from an unrecorded count — and the typed
// payload must pass the same embedded-spec validation BufferedAuditStore
// applies before buffering (#2749 lineage).
var _ = Describe("IT-AF-2903-AUDIT [BR-INTERACTIVE-013, AU-2/AU-3]: the session-transcript read event's stored payload", func() {
	It("preserves an explicit zero event_count and survives the real persist-path validation", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())

		adapter.Emit(context.Background(), &Event{
			Type:   EventConsoleSessionTranscriptRead,
			UserID: "alice@corp",
			Detail: map[string]string{
				"result_state":        "unavailable",
				"session_fingerprint": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"event_count":         "0",
				"truncated":           "false",
			},
		})

		Expect(store.stored).To(HaveLen(1))
		stored := store.stored[0]
		Expect(stored.EventType).To(Equal("apifrontend.console.session_transcript_read"))

		payload, ok := stored.EventData.GetApifrontendConsoleSessionTranscriptReadPayload()
		Expect(ok).To(BeTrue(), "the typed payload discriminator must resolve")
		count, countSet := payload.EventCount.Get()
		Expect(countSet).To(BeTrue(),
			"an explicitly recorded zero count must be PRESENT in the stored payload, not omitted")
		Expect(count).To(Equal(int64(0)))
		Expect(payload.ResultState).To(Equal(ogenclient.ApifrontendConsoleSessionTranscriptReadPayloadResultStateUnavailable))
	})
})
