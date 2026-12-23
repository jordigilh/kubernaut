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
	"strconv"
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

	// streamEvent builds the stored-event shape the streaming converter
	// receives from the runner: one event per call, parts passed explicitly
	// so multi-part fixtures stay visible, storage-assigned ID present
	// (never crossing the wire), and the (invocation_id, timestamp)
	// tie-group identity both seams derive the sequence from. Every call
	// gets a UNIQUE storage ID (ocr-gate round-12: real ADK storage
	// assigns unique event IDs; the old hardcoded shared ID let distinct
	// events collide into one sequencing context, masked only by the
	// fallback that round-12 fixed — A1's shallow-copy modified event
	// is the one legitimate shared-ID case, mirroring ADK's processor).
	eventSeq := 0
	streamEvent := func(inv string, ts time.Time, partial bool, parts ...*genai.Part) *adksession.Event {
		eventSeq++
		return &adksession.Event{
			LLMResponse: model.LLMResponse{
				Content: &genai.Content{Role: "model", Parts: parts},
				Partial: partial,
			},
			ID: "storage-assigned-" + strconv.Itoa(eventSeq), Timestamp: ts, InvocationID: inv, Author: "model",
		}
	}

	watchCallPart := func() *genai.Part {
		return &genai.Part{FunctionCall: &genai.FunctionCall{
			Name: "kubernaut_watch",
			Args: map[string]any{"rr_id": "rr-1"},
		}}
	}

	watchResultPart := func() *genai.Part {
		return &genai.Part{FunctionResponse: &genai.FunctionResponse{
			Name:     "kubernaut_watch",
			Response: map[string]any{"status": "running"},
		}}
	}

	messageIDs := func(events []a2a.Event) []string {
		ids := make([]string, 0, len(events))
		for _, event := range events {
			statusEvent, ok := event.(*a2a.TaskStatusUpdateEvent)
			Expect(ok).To(BeTrue(), "every bridge emission for a stored part is a status update")
			mid, ok := statusEvent.Metadata["message_id"].(string)
			Expect(ok).To(BeTrue(), "bridge status metadata must carry message_id")
			ids = append(ids, mid)
		}
		return ids
	}

	It("IT-AF-2903-BRIDGE-001: inserts the deterministic message_id into bridge status metadata for streamed parts", func() {
		queue, ctx := partConverterBridgeCtx()
		evt := streamEvent("inv-2903", turnTime, false, watchCallPart())

		_, err := launcher.BuildStreamingPartConverterForTest()(ctx, evt, evt.Content.Parts[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(queue.events).To(HaveLen(1))
		Expect(messageIDs(queue.events)).To(Equal([]string{
			sessiontranscript.MessageID("inv-2903", turnTime, 0),
		}), "the live-streamed and resynced representations of the same stored event must share one key")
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
		first := streamEvent("inv-2903", turnTime, false,
			&genai.Part{Text: "checking the deployment"},
			watchCallPart(),
		)
		// Event 2: identical (invocation_id, timestamp) — a same-timestamp
		// tie within one invocation; its part continues the tie-group.
		second := streamEvent("inv-2903", turnTime, false, watchResultPart())

		convert := launcher.BuildStreamingPartConverterForTest()
		for _, part := range first.Content.Parts {
			_, err := convert(ctx, first, part)
			Expect(err).NotTo(HaveOccurred())
		}
		_, err := convert(ctx, second, second.Content.Parts[0])
		Expect(err).NotTo(HaveOccurred())

		// Part 0: preamble text routed to reasoning; parts 1-2: tool
		// call/result status events. All three carry the tie-group ids,
		// bit-identical to the transcript projection's ids.
		Expect(queue.events).To(HaveLen(3))
		Expect(messageIDs(queue.events)).To(Equal([]string{
			sessiontranscript.MessageID("inv-2903", turnTime, 0),
			sessiontranscript.MessageID("inv-2903", turnTime, 1),
			sessiontranscript.MessageID("inv-2903", turnTime, 2),
		}))
	})

	It("IT-AF-2903-BRIDGE-002 [adversarial A1]: input-required part reordering cannot desynchronize message_id from the projection", func() {
		// ADK's inputRequiredProcessor (adka2a/v2/input_required.go) converts
		// a long-running part (kubernaut_present_decision is IsLongRunning)
		// FIRST with the ORIGINAL event, then hands the processor a MODIFIED
		// event sharing the remaining part POINTERS for the second batch.
		// Converter call order therefore diverges from Content.Parts order;
		// the sequencer must derive ids from the original part indices so
		// the live ids stay bit-identical to the transcript projection's
		// store-order numbering: text part = index 0, decision call = 1.
		queue, ctx := partConverterBridgeCtx()
		decisionCall := &genai.Part{FunctionCall: &genai.FunctionCall{
			Name: "kubernaut_present_decision",
			Args: map[string]any{
				"session_id": "sess-2903", "summary": "Restart deployment",
				"rca":   map[string]any{"causal_chain": []any{"leak"}, "tool_calls_count": float64(1)},
				"rr_id": "rr-alpha",
			},
		}}
		original := streamEvent("inv-2903", turnTime, false,
			&genai.Part{Text: "presenting the decision"},
			decisionCall,
		)

		convert := launcher.BuildStreamingPartConverterForTest()

		// Batch 1: the input-required (long-running) part, converted FIRST
		// with the original event (input_required.go:80-84).
		_, err := convert(ctx, original, decisionCall)
		Expect(err).NotTo(HaveOccurred())

		// Batch 2: the processor's modified event — a shallow copy sharing
		// the same ID and the remaining part pointer (input_required.go:94-101).
		modified := *original
		modifiedContent := *original.Content
		modifiedContent.Parts = original.Content.Parts[:1]
		modified.Content = &modifiedContent
		textPart := modified.Content.Parts[0]
		returned, err := convert(ctx, &modified, textPart)
		Expect(err).NotTo(HaveOccurred())

		// Only the decision call emits through the bridge (an artifact);
		// the preamble text is returned as a TextPart for the ADK executor's
		// artifact path — it carries no bridge emission, so there is no live
		// id to desynchronize (the resynced message kind renders at the
		// seam, the accepted artifact-path gap).
		Expect(returned).NotTo(BeNil(), "the plain-text part returns as the executor artifact")
		Expect(queue.events).To(HaveLen(1))
		artifact, ok := queue.events[0].(*a2a.TaskArtifactUpdateEvent)
		Expect(ok).To(BeTrue())
		Expect(artifact.Artifact.Metadata["message_id"]).To(Equal(sessiontranscript.MessageID("inv-2903", turnTime, 1)),
			"the decision call (original part index 1) keeps its store-order id despite converting first")
	})

	It("never consumes a sequence for partial events (stream-only, never stored)", func() {
		queue, ctx := partConverterBridgeCtx()

		partial := streamEvent("inv-partial", turnTime, true, &genai.Part{Text: "partial chunk"})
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

	It("derives DISTINCT ids when one event holds the same part pointer in two slots (ocr-gate round-9)", func() {
		// Defensive-shape probe: ADK never duplicates a part pointer within
		// one event today, but a reused pointer would otherwise derive the
		// SAME message_id for both converter calls (first-match index) —
		// a dropped message under console dedup. The slot-queue guard
		// hands each conversion its own slot index so every derived id is
		// unique and matches the projection's per-slot numbering.
		queue, ctx := partConverterBridgeCtx()
		shared := watchCallPart() // SAME pointer in both slots
		evt := streamEvent("inv-dup", turnTime, false, shared, shared)

		convert := launcher.BuildStreamingPartConverterForTest()
		for _, part := range evt.Content.Parts {
			_, err := convert(ctx, evt, part)
			Expect(err).NotTo(HaveOccurred())
		}

		ids := messageIDs(queue.events)
		Expect(ids).To(HaveLen(2), "both slots emitted")
		Expect(ids[0]).NotTo(Equal(ids[1]),
			"the duplicate pointer must not derive one message_id for two slots")
	})

	It("assigns each slot's projection index when a pointer repeats between other parts (ocr-gate round-10)", func() {
		// [P, X, P]: the round-9 consumed-counter would collide the second
		// P with X's index (base+1 twice). The slot-queue assignment hands
		// conversions their slot indices in order — base+0, base+1, base+2 —
		// matching the transcript projection's per-slot numbering exactly,
		// so no two emissions share a message_id.
		queue, ctx := partConverterBridgeCtx()
		p := watchCallPart()
		x := watchResultPart()
		evt := streamEvent("inv-pxp", turnTime, false, p, x, p)

		convert := launcher.BuildStreamingPartConverterForTest()
		for _, part := range evt.Content.Parts {
			_, err := convert(ctx, evt, part)
			Expect(err).NotTo(HaveOccurred())
		}

		ids := messageIDs(queue.events)
		Expect(ids).To(HaveLen(3), "all three slots emitted")
		Expect(ids).To(ConsistOf(
			sessiontranscript.MessageID("inv-pxp", turnTime, 0),
			sessiontranscript.MessageID("inv-pxp", turnTime, 1),
			sessiontranscript.MessageID("inv-pxp", turnTime, 2),
		), "each slot keeps its own projection index; no two emissions share an id")
	})

	It("reuses ONE recorded fresh id for repeat conversions of an unknown pointer (ocr-gate round-10)", func() {
		// A pointer absent from the event's first-sight snapshot (or
		// converted more times than it has slots) must never collide with
		// a stored slot id: the first such conversion draws a fresh
		// tie-group sequence and RECORDS it, so repeats reuse the same id
		// instead of re-deriving the event's base (a dropped-message
		// collision under console dedup).
		queue, ctx := partConverterBridgeCtx()
		known := watchCallPart()
		evt := streamEvent("inv-unknown", turnTime, false, known)
		convert := launcher.BuildStreamingPartConverterForTest()

		// Convert the known slot first so the event's base is claimed.
		_, err := convert(ctx, evt, known)
		Expect(err).NotTo(HaveOccurred())

		stranger := &genai.Part{Text: "not in the snapshot"}
		for i := 0; i < 2; i++ {
			_, err := convert(ctx, evt, stranger)
			Expect(err).NotTo(HaveOccurred())
		}

		ids := messageIDs(queue.events)
		Expect(ids).To(HaveLen(3), "known slot plus two stranger conversions emitted")
		Expect(ids[1]).To(Equal(ids[2]),
			"repeat conversions of the same unknown pointer reuse the one recorded fresh id")
		Expect(ids[1]).NotTo(Equal(ids[0]),
			"the fresh id never collides with the event's stored slot id")
	})

	It("keeps fallback ids distinct from the NEXT event's base in the same tie-group (ocr-gate round-12)", func() {
		// The old fallback drew its fresh sequence from groupBase — which
		// is exactly the base the NEXT event in the same (invocationID,
		// timestamp) tie-group uses for its first slot, so the two
		// emissions shared a message_id (a dropped message under console
		// dedup). Fallbacks now draw NEGATIVE sequences: the projection's
		// seqs are always >= 0, so a fallback can never collide with any
		// stored id in the tie-group.
		queue, ctx := partConverterBridgeCtx()
		convert := launcher.BuildStreamingPartConverterForTest()

		// Event 1 (tie-group inv-tw): one known slot plus an unknown
		// pointer drawing a fallback sequence.
		first := streamEvent("inv-tw", turnTime, false, watchCallPart())
		_, err := convert(ctx, first, first.Content.Parts[0])
		Expect(err).NotTo(HaveOccurred())
		stranger := &genai.Part{Text: "not in the snapshot"}
		_, err = convert(ctx, first, stranger)
		Expect(err).NotTo(HaveOccurred())

		// Event 2, SAME invocationID + timestamp (tie-group): its first
		// slot's id is exactly where the old fallback collided.
		second := streamEvent("inv-tw", turnTime, false, watchCallPart())
		_, err = convert(ctx, second, second.Content.Parts[0])
		Expect(err).NotTo(HaveOccurred())

		ids := messageIDs(queue.events)
		Expect(ids).To(HaveLen(3))
		Expect(ids[1]).NotTo(Equal(ids[2]),
			"the fallback id must not collide with the next event's first stored slot id")
		Expect(ids).To(ConsistOf(ids[0], ids[1], ids[2]))
	})

	It("stamps the deterministic message_id into the final-text artifact TextPart (ocr-gate round-14)", func() {
		// Final definitive text (no function calls, not partial) returns
		// as the executor's artifact TextPart — the projection assigns
		// that stored event a message_id, so the returned part must carry
		// the same key or a live final answer can never stitch with its
		// resynced render.
		queue, ctx := partConverterBridgeCtx()
		convert := launcher.BuildStreamingPartConverterForTest()
		evt := streamEvent("inv-final", turnTime, false, &genai.Part{Text: "final answer with no tool calls"})

		returned, err := convert(ctx, evt, evt.Content.Parts[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(queue.events).To(BeEmpty(), "final text emits no bridge event; it returns as the executor artifact")

		text, ok := returned.(a2a.TextPart)
		Expect(ok).To(BeTrue(), "the final text returns as a TextPart artifact")
		Expect(text.Meta()["message_id"]).To(Equal(sessiontranscript.MessageID("inv-final", turnTime, 0)),
			"the artifact part carries the same message_id the as-of read returns for this event")
	})
})
