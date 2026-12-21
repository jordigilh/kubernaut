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

package launcher_test

import (
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// IT-AF-2903-BRIDGE: live/resync message_id parity (#2903,
// BR-INTERACTIVE-013 SC-3). A live-streamed part of a stored event must
// carry the same deterministic message_id the transcript as-of read will
// return for that event, so the console can stitch live and resynced
// renders by exact key (post-change sessions; forward-only bridge).
var _ = Describe("IT-AF-2903-BRIDGE: message_id bridge parity (#2903)", func() {
	turnTime := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	bridgeEvent := func() *adksession.Event {
		return &adksession.Event{
			LLMResponse: model.LLMResponse{Content: &genai.Content{
				Role: "model",
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "kubernaut_watch",
					Args: map[string]any{"rr_id": "rr-1"},
				}}},
			}},
			ID: "storage-assigned", Timestamp: turnTime, InvocationID: "inv-2903", Author: "model",
		}
	}

	It("inserts the deterministic message_id into bridge status metadata for streamed parts", func() {
		queue, ctx := partConverterBridgeCtx()
		evt := bridgeEvent()

		_, err := launcher.BuildStreamingPartConverterForTest()(ctx, evt, evt.Content.Parts[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(queue.events).To(HaveLen(1))

		statusEvent, ok := queue.events[0].(*a2a.TaskStatusUpdateEvent)
		Expect(ok).To(BeTrue(), "a FunctionCall part streams as a status update")
		Expect(statusEvent.Metadata).NotTo(BeNil())

		mid, ok := statusEvent.Metadata["message_id"].(string)
		Expect(ok).To(BeTrue(), "bridge status metadata must carry message_id")
		Expect(mid).To(Equal(sessiontranscript.MessageID("inv-2903", turnTime, 0)),
			"the live-streamed and resynced representations of the same stored event must share one key")
	})

	It("round-trips a caller-supplied message_id verbatim (spike pin, forward-only bridge)", func() {
		queue, ctx := partConverterBridgeCtx()
		bridge := launcher.EventBridgeFromContext(ctx)
		Expect(bridge).NotTo(BeNil())

		err := bridge.EmitStatusWithMeta(ctx, "working", map[string]any{
			"type":       "status",
			"message_id": "client-supplied-mid",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(queue.events).To(HaveLen(1))

		statusEvent, ok := queue.events[0].(*a2a.TaskStatusUpdateEvent)
		Expect(ok).To(BeTrue())
		Expect(statusEvent.Metadata).To(HaveKeyWithValue("message_id", "client-supplied-mid"),
			"caller-supplied message_id must survive the metadata merge verbatim")
	})

	It("assigns tie-group sequences identically to the transcript projection for multi-part and same-timestamp events (R1 parity)", func() {
		queue, ctx := partConverterBridgeCtx()

		// Event 1: two parts (preamble text before a function call, then the
		// function call itself). The runner appends the event before yielding
		// it, so the converter consumes sequences in store append order.
		first := &adksession.Event{
			LLMResponse: model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{
				{Text: "checking the deployment"},
				{FunctionCall: &genai.FunctionCall{Name: "kubernaut_watch", Args: map[string]any{"rr_id": "rr-1"}}},
			}}},
			Timestamp: turnTime, InvocationID: "inv-2903", Author: "model",
		}
		// Event 2: identical (invocation_id, timestamp) — a same-timestamp
		// tie within one invocation; its part continues the tie-group.
		second := &adksession.Event{
			LLMResponse: model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{
				{FunctionResponse: &genai.FunctionResponse{Name: "kubernaut_watch", Response: map[string]any{"status": "running"}}},
			}}},
			Timestamp: turnTime, InvocationID: "inv-2903", Author: "model",
		}

		convert := launcher.BuildStreamingPartConverterForTest()
		_, err := convert(ctx, first, first.Content.Parts[0])
		Expect(err).NotTo(HaveOccurred())
		_, err = convert(ctx, first, first.Content.Parts[1])
		Expect(err).NotTo(HaveOccurred())
		_, err = convert(ctx, second, second.Content.Parts[0])
		Expect(err).NotTo(HaveOccurred())

		// Part 0: preamble text routed to reasoning; parts 1-2: tool
		// call/result status events. All three carry the tie-group ids.
		Expect(queue.events).To(HaveLen(3))
		expected := []string{
			sessiontranscript.MessageID("inv-2903", turnTime, 0),
			sessiontranscript.MessageID("inv-2903", turnTime, 1),
			sessiontranscript.MessageID("inv-2903", turnTime, 2),
		}
		for i, event := range queue.events {
			statusEvent, ok := event.(*a2a.TaskStatusUpdateEvent)
			Expect(ok).To(BeTrue(), "event %d", i)
			Expect(statusEvent.Metadata).To(HaveKeyWithValue("message_id", expected[i]),
				"live emission %d must be bit-identical to the transcript projection's id", i)
		}
	})

	It("never consumes a sequence for partial events (stream-only, never stored)", func() {
		queue, ctx := partConverterBridgeCtx()

		partial := &adksession.Event{
			LLMResponse: model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{
				{Text: "partial chunk"},
			}}, Partial: true},
			Timestamp: turnTime, InvocationID: "inv-2903", Author: "model",
		}
		_, err := launcher.BuildStreamingPartConverterForTest()(ctx, partial, partial.Content.Parts[0])
		Expect(err).NotTo(HaveOccurred())

		// The partial stream emitted (reasoning), but carried no message_id
		// and consumed no tie-group sequence.
		if len(queue.events) > 0 {
			statusEvent, ok := queue.events[0].(*a2a.TaskStatusUpdateEvent)
			Expect(ok).To(BeTrue())
			Expect(statusEvent.Metadata).NotTo(HaveKey("message_id"),
				"a partial event is stream-only ephemera and must not claim a stored identity")
		}
	})
})
