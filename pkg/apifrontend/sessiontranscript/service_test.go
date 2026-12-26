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

package sessiontranscript_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"strconv"
)

// --- narrow-seam stubs (external deps only; all business logic real) ---

type sourceStub struct {
	owner        string
	ownerErr     error
	events       []adksession.Event
	seqOffsets   map[string]int
	truncated    bool
	readErr      error
	resolveCalls int
	readCalls    int
	lastOwner    string
	lastCursor   string
}

func (s *sourceStub) ResolveOwner(context.Context, string) (string, error) {
	s.resolveCalls++
	return s.owner, s.ownerErr
}

func (s *sourceStub) ReadEvents(_ context.Context, _, owner string, _ time.Time, _ int, cursor string) ([]adksession.Event, map[string]int, bool, error) {
	s.readCalls++
	s.lastOwner = owner
	s.lastCursor = cursor
	return s.events, s.seqOffsets, s.truncated, s.readErr
}

type authorizerStub struct {
	allow      bool
	err        error
	capability string
}

func (a *authorizerStub) Check(_ context.Context, _ string, _ []string, capability string) (bool, error) {
	a.capability = capability
	return a.allow, a.err
}

type auditRecorder struct{ events []*audit.Event }

func (r *auditRecorder) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

// --- ADK event fixtures (ground-truth shapes, not wire fixtures) ---

var (
	turnTime = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
)

func textPartEvent(inv string, ts time.Time, author, text string, thought bool) adksession.Event {
	return adksession.Event{
		LLMResponse: model.LLMResponse{
			Content: &genai.Content{
				Role:  "model",
				Parts: []*genai.Part{{Text: text, Thought: thought}},
			},
		},
		ID: "storage-assigned-id", Timestamp: ts, InvocationID: inv, Author: author,
		Branch: "agent_1", IsolationScope: "internal-scope",
	}
}

func toolCallEvent(inv string, ts time.Time, name string, args map[string]any) adksession.Event {
	return adksession.Event{
		LLMResponse: model.LLMResponse{
			Content: &genai.Content{
				Role:  "model",
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: name, Args: args}}},
			},
		},
		ID: "storage-assigned-id", Timestamp: ts, InvocationID: inv, Author: "model",
	}
}

func toolResultEvent(inv string, ts time.Time, name string, response map[string]any) adksession.Event {
	return adksession.Event{
		LLMResponse: model.LLMResponse{
			Content: &genai.Content{
				Role:  "model",
				Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: name, Response: response}}},
			},
		},
		ID: "storage-assigned-id", Timestamp: ts, InvocationID: inv, Author: "model",
	}
}

func decisionEvent(inv string, ts time.Time) adksession.Event {
	args := map[string]any{
		"session_id": "sess-2903",
		"summary":    "Memory pressure; restart recommended",
		"rca": map[string]any{
			"causal_chain":     []any{"leak in worker", "OOM loop"},
			"tool_calls_count": float64(3),
		},
		"options": []any{map[string]any{
			"workflow_id": "wf-1", "name": "Restart deployment", "description": "Rollout restart", "recommended": true,
		}},
		"rr_id": "rr-alpha",
	}
	return toolCallEvent(inv, ts, "kubernaut_present_decision", args)
}

func newService(source sessiontranscript.Source, authorizer sessiontranscript.Authorizer, auditor audit.Emitter) *sessiontranscript.Service {
	svc, err := sessiontranscript.NewService(sessiontranscript.Dependencies{
		Source: source, Authorizer: authorizer, Auditor: auditor, Logger: logr.Discard(),
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return svc
}

var _ = Describe("BR-INTERACTIVE-013: Console session-transcript read (#2903)", func() {
	var (
		source     *sourceStub
		authorizer *authorizerStub
		auditor    *auditRecorder
		svc        *sessiontranscript.Service
	)

	BeforeEach(func() {
		source = &sourceStub{owner: "alice@corp"}
		authorizer = &authorizerStub{allow: true}
		auditor = &auditRecorder{}
		svc = newService(source, authorizer, auditor)
	})

	read := func(query sessiontranscript.Query) (sessiontranscript.Page, error) {
		return svc.Read(context.Background(), "alice@corp", []string{"sre"}, query)
	}

	Describe("UT-AF-2903-001: query validation (SI-10)", func() {
		It("rejects invalid session IDs and out-of-bounds tail", func() {
			for _, q := range []sessiontranscript.Query{
				{SessionID: ""},
				{SessionID: "sess 2903"},
				{SessionID: "sess/2903"},
				{SessionID: strings.Repeat("s", 254)},
				{SessionID: "sess-2903", Tail: -1},
				{SessionID: "sess-2903", Tail: 501},
			} {
				_, err := sessiontranscript.ValidateQuery(q)
				ExpectWithOffset(1, err).To(MatchError(sessiontranscript.ErrInvalidQuery), "query %+v", q)
			}
		})

		It("applies the default tail and accepts the documented bounds", func() {
			valid, err := sessiontranscript.ValidateQuery(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(valid.Tail).To(Equal(sessiontranscript.DefaultTailLimit), "omitted tail defaults to 200")

			valid, err = sessiontranscript.ValidateQuery(sessiontranscript.Query{SessionID: "sess-2903", Tail: 500})
			Expect(err).NotTo(HaveOccurred())
			Expect(valid.Tail).To(Equal(500))
		})
	})

	Describe("UT-AF-2903-002: SAR denial fails closed before the source", func() {
		It("returns forbidden with zero events and emits the read audit", func() {
			authorizer.allow = false
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(sessiontranscript.StateOf(err)).To(Equal(inventory.StateForbidden))
			Expect(page.Events).To(BeEmpty())
			Expect(source.resolveCalls).To(Equal(0), "a denied read must never query the session source")
			Expect(authorizer.capability).To(Equal(sessiontranscript.TranscriptReadCapability),
				"the narrow SAR verb must be checked (AC-6)")
			Expect(auditor.events).To(HaveLen(1))
			Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleSessionTranscriptRead))
		})
	})

	Describe("UT-AF-2903-003: authorizer infrastructure error fails closed unavailable", func() {
		It("never queries the source (seam-3 behavior)", func() {
			authorizer.err = errors.New("sar backend down")
			_, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(sessiontranscript.StateOf(err)).To(Equal(inventory.StateUnavailable),
				"an authorization infrastructure failure must fail closed, never degrade to allowed")
			Expect(source.resolveCalls).To(Equal(0), "ResolveOwner must not run on authorizer error")
			Expect(source.readCalls).To(Equal(0), "ReadEvents must not run on authorizer error")
			Expect(auditor.events).To(HaveLen(1))
		})
	})

	Describe("UT-AF-2903-004: ownership mismatch fails closed", func() {
		It("returns forbidden without reading another user's transcript", func() {
			source.owner = "bob@corp"
			_, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(sessiontranscript.StateOf(err)).To(Equal(inventory.StateForbidden))
			Expect(source.readCalls).To(Equal(0), "a non-owner must never trigger a transcript read")
			Expect(auditor.events).To(HaveLen(1))
		})
	})

	Describe("UT-AF-2903-005: missing session fails closed not_found", func() {
		It("wraps the store's not-found, never an empty success", func() {
			source.ownerErr = fmt.Errorf("get session: %w", adksession.ErrNotFound)
			_, err := read(sessiontranscript.Query{SessionID: "sess-gone"})
			Expect(sessiontranscript.StateOf(err)).To(Equal(inventory.StateNotFound))
		})

		It("maps a source read error to unavailable", func() {
			source.readErr = errors.New("store exploded")
			_, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(sessiontranscript.StateOf(err)).To(Equal(inventory.StateUnavailable))
		})
	})

	Describe("UT-AF-2903-006: console-typed projection", func() {
		BeforeEach(func() {
			source.events = []adksession.Event{
				textPartEvent("inv-1", turnTime, "user", "what is wrong with prod?", false),
				textPartEvent("inv-1", turnTime.Add(time.Second), "model", "analyzing", true),
				toolCallEvent("inv-1", turnTime.Add(2*time.Second), "kubernaut_watch", map[string]any{"rr_id": "rr-1"}),
				toolResultEvent("inv-1", turnTime.Add(3*time.Second), "kubernaut_watch", map[string]any{"status": "running"}),
				decisionEvent("inv-1", turnTime.Add(4*time.Second)),
			}
		})

		It("projects kinds, typed payloads and never leaks ADK internals", func() {
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.State).To(Equal(inventory.StateSuccess))
			Expect(page.APIVersion).To(Equal("console.kubernaut.ai/v1"))
			Expect(page.Kind).To(Equal("SessionTranscriptList"))
			Expect(page.SessionID).To(Equal("sess-2903"))
			Expect(page.Events).To(HaveLen(5))

			Expect(page.Events[0].Kind).To(Equal("message"))
			Expect(page.Events[0].Text).To(Equal("what is wrong with prod?"))
			Expect(page.Events[0].Author).To(Equal("user"))

			Expect(page.Events[1].Kind).To(Equal("reasoning"), "thought parts are a distinct kind (BR-AI-086 parity)")
			Expect(page.Events[1].Text).To(Equal("analyzing"))

			Expect(page.Events[2].Kind).To(Equal("tool_call"))
			Expect(page.Events[2].Payload.ToolName).To(Equal("kubernaut_watch"))
			Expect(page.Events[2].Payload.ToolArgs).To(HaveKeyWithValue("rr_id", "rr-1"))

			Expect(page.Events[3].Kind).To(Equal("tool_result"))
			Expect(page.Events[3].Payload.ToolName).To(Equal("kubernaut_watch"))
			Expect(page.Events[3].Payload.ToolResult).To(HaveKeyWithValue("status", "running"))

			Expect(page.Events[4].Kind).To(Equal("decision"))

			encoded, err := json.Marshal(page)
			Expect(err).NotTo(HaveOccurred())
			wire := string(encoded)
			Expect(wire).NotTo(ContainSubstring("storage-assigned-id"), "ADK event IDs never cross the wire")
			Expect(wire).NotTo(ContainSubstring("agent_1"), "branch never crosses the wire")
			Expect(wire).NotTo(ContainSubstring("internal-scope"), "isolation scope never crosses the wire")
			Expect(wire).NotTo(ContainSubstring("stateDelta"), "state deltas never cross the wire")
		})

		It("carries a deterministic, always-present message_id per event", func() {
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			for i, evt := range page.Events {
				Expect(evt.MessageID).NotTo(BeEmpty(), "event %d must always carry message_id", i)
				Expect(evt.InvocationID).To(Equal("inv-1"))
			}
			ids := map[string]int{}
			for _, evt := range page.Events {
				ids[evt.MessageID]++
			}
			for id, count := range ids {
				Expect(count).To(Equal(1), "message_id %s must be unique within the page", id)
			}
		})
	})

	Describe("UT-AF-2903-007: resolvable session with zero events after the floor", func() {
		It("serves state=empty, never an empty stand-in for a missing session", func() {
			source.events = nil
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.State).To(Equal(inventory.StateEmpty))
			Expect(page.Events).To(BeEmpty())
		})
	})

	Describe("UT-AF-2903-008: honest completeness", func() {
		It("marks truncated when the tail window cut floor-satisfying events", func() {
			source.truncated = true
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))
		})

		It("marks complete when nothing was cut", func() {
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Completeness).To(Equal(sessiontranscript.CompletenessComplete))
		})
	})

	Describe("UT-AF-2903-009: MessageID determinism (BR-INTERACTIVE-013 SC-2)", func() {
		It("is pure: same inputs yield the same id, distinct inputs distinct ids", func() {
			a := sessiontranscript.MessageID("inv-1", turnTime, 0)
			Expect(a).NotTo(BeEmpty())
			Expect(sessiontranscript.MessageID("inv-1", turnTime, 0)).To(Equal(a), "re-derivation must be identical")
			Expect(sessiontranscript.MessageID("inv-1", turnTime, 1)).NotTo(Equal(a), "sequence must discriminate")
			Expect(sessiontranscript.MessageID("inv-2", turnTime, 0)).NotTo(Equal(a), "invocation must discriminate")
			Expect(sessiontranscript.MessageID("inv-1", turnTime.Add(time.Nanosecond), 0)).NotTo(Equal(a), "timestamp must discriminate")
		})

		It("re-projection is stable across service instances (post-restart parity)", func() {
			source.events = []adksession.Event{textPartEvent("inv-1", turnTime, "model", "hello", false)}
			first, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())

			fresh := newService(source, authorizer, auditor) // a cold instance must derive identical ids
			second, err := fresh.Read(context.Background(), "alice@corp", []string{"sre"}, sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Events).To(HaveLen(1))
			Expect(second.Events[0].MessageID).To(Equal(first.Events[0].MessageID),
				"the composite is stateless: cold start, mid-turn and post-restart are indistinguishable")
		})

		It("pins the R1 tie-group rule: running sequence across parts within (invocation_id, timestamp), in append order", func() {
			// One multi-part event (preamble text + function call) and a
			// second event sharing the identical (invocation_id, timestamp):
			// sequences must run 0,1,2 across both events' parts.
			multiPart := adksession.Event{
				LLMResponse: model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{
					{Text: "checking the deployment"},
					{FunctionCall: &genai.FunctionCall{Name: "kubernaut_watch", Args: map[string]any{"rr_id": "rr-1"}}},
				}}},
				Timestamp: turnTime, InvocationID: "inv-1", Author: "model",
			}
			sameTieGroup := adksession.Event{
				LLMResponse: model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{
					{FunctionResponse: &genai.FunctionResponse{Name: "kubernaut_watch", Response: map[string]any{"status": "running"}}},
				}}},
				Timestamp: turnTime, InvocationID: "inv-1", Author: "model",
			}
			source.events = []adksession.Event{multiPart, sameTieGroup}

			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(3))
			Expect(page.Events[0].MessageID).To(Equal(sessiontranscript.MessageID("inv-1", turnTime, 0)))
			Expect(page.Events[1].MessageID).To(Equal(sessiontranscript.MessageID("inv-1", turnTime, 1)))
			Expect(page.Events[2].MessageID).To(Equal(sessiontranscript.MessageID("inv-1", turnTime, 2)),
				"the tie-group counter continues across a second event with the identical (invocation_id, timestamp)")
		})

		It("numbers a cut tie group from the group's full base: E1 carries one message_id at every tail size (round-3 parity)", func() {
			// Narrow read: the tail window dropped E0; SeqOffsets carries
			// its group-base advance so E1 keeps the live numbering.
			key := "inv-1\x1f" + strconv.FormatInt(turnTime.UTC().UnixNano(), 10)
			source.events = []adksession.Event{textPartEvent("inv-1", turnTime, "model", "second", false)}
			source.seqOffsets = map[string]int{key: 1}
			source.truncated = true
			narrow, err := read(sessiontranscript.Query{SessionID: "sess-2903", Tail: 1})
			Expect(err).NotTo(HaveOccurred())
			Expect(narrow.Events).To(HaveLen(1))

			// Wide read: the full tie group is in the window; E0 takes
			// sequence 0, E1 takes sequence 1.
			source.events = []adksession.Event{
				textPartEvent("inv-1", turnTime, "model", "first", false),
				textPartEvent("inv-1", turnTime, "model", "second", false),
			}
			source.seqOffsets = nil
			source.truncated = false
			wide, err := read(sessiontranscript.Query{SessionID: "sess-2903", Tail: 2})
			Expect(err).NotTo(HaveOccurred())
			Expect(wide.Events).To(HaveLen(2))

			Expect(narrow.Events[0].MessageID).To(Equal(wide.Events[1].MessageID),
				"E1 has one message_id in every read and matches the live bridge's group-base numbering")
			Expect(wide.Events[0].MessageID).To(Equal(sessiontranscript.MessageID("inv-1", turnTime, 0)))
			Expect(narrow.Events[0].MessageID).To(Equal(sessiontranscript.MessageID("inv-1", turnTime, 1)),
				"the cut head's base is consumed, not re-issued to the surviving sibling")
		})

		It("UT-AF-2903-009b: consumes a sequence slot for nil parts, matching the live bridge's index-based numbering (nil-part fix)", func() {
			// A stored event with [nil, A] must number A at sequence 1:
			// the live bridge derives seq = base + partIndexOf(full
			// slice) — nil slots shift indices — and GetTranscript's
			// offset basis is len(Content.Parts), nils included. The
			// projection must consume the slot too, or a tail cut of a
			// nil-bearing head event desynchronizes replay from live
			// (#2908 CodeRabbit round-3 nil-part finding).
			nilLead := adksession.Event{
				LLMResponse: model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{
					nil,
					{Text: "after a nil slot"},
				}}},
				Timestamp: turnTime, InvocationID: "inv-1", Author: "model",
			}
			source.events = []adksession.Event{nilLead}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1), "the nil part itself projects to nothing")
			Expect(page.Events[0].Text).To(Equal("after a nil slot"))
			Expect(page.Events[0].MessageID).To(Equal(sessiontranscript.MessageID("inv-1", turnTime, 1)),
				"the nil slot consumes sequence 0; the surviving part takes index 1, as the live bridge does")
		})

		It("UT-AF-2903-009b: keeps one message_id for the surviving part of a cut nil-bearing tie group (cross-tail nil parity)", func() {
			// The bot's counterexample shape: E0 = [nil, A] and E1 = [B]
			// share (invocation_id, timestamp). Full window: nil=0, A=1,
			// B=2. Narrow window (E0 cut, tail=1): the offset counts
			// E0's two slots, so B must still be 2 — one message_id at
			// every tail size.
			key := "inv-1\x1f" + strconv.FormatInt(turnTime.UTC().UnixNano(), 10)
			nilLead := adksession.Event{
				LLMResponse: model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{
					nil,
					{Text: "A"},
				}}},
				Timestamp: turnTime, InvocationID: "inv-1", Author: "model",
			}
			source.events = []adksession.Event{nilLead, textPartEvent("inv-1", turnTime, "model", "B", false)}
			wide, err := read(sessiontranscript.Query{SessionID: "sess-2903", Tail: 2})
			Expect(err).NotTo(HaveOccurred())
			Expect(wide.Events).To(HaveLen(2))
			Expect(wide.Events[0].MessageID).To(Equal(sessiontranscript.MessageID("inv-1", turnTime, 1)))
			Expect(wide.Events[1].MessageID).To(Equal(sessiontranscript.MessageID("inv-1", turnTime, 2)))

			source.events = []adksession.Event{textPartEvent("inv-1", turnTime, "model", "B", false)}
			source.seqOffsets = map[string]int{key: 2}
			source.truncated = true
			narrow, err := read(sessiontranscript.Query{SessionID: "sess-2903", Tail: 1})
			Expect(err).NotTo(HaveOccurred())
			Expect(narrow.Events).To(HaveLen(1))
			Expect(narrow.Events[0].MessageID).To(Equal(wide.Events[1].MessageID),
				"B carries one message_id at tail=1 and tail=2 despite the nil slot in the cut head")
		})
	})

	Describe("UT-AF-2903-010: decision projection and approval_ref only (SC-5)", func() {
		It("accepts the grounding guard's native callback types alongside JSON-decoded shapes", func() {
			// canonicalGroundedRCA (agent/phase_guard.go) backfills
			// rca.CausalChain as []string and rca.TotalToolCalls as int;
			// JSON-decoded model output carries []any/float64. Both must
			// project (#2903 CodeRabbit review).
			native := toolCallEvent("inv-1", turnTime, "kubernaut_present_decision", map[string]any{
				"session_id": "sess-2903",
				"summary":    "Memory pressure; restart recommended",
				"rca": map[string]any{
					"causal_chain":     []string{"native leak", "native OOM"},
					"tool_calls_count": 7,
				},
				"rr_id": "rr-native",
			})
			source.events = []adksession.Event{native}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))
			Expect(page.Events[0].Payload.CausalChain).To(Equal([]string{"native leak", "native OOM"}))
			Expect(page.Events[0].Payload.ToolCallsCount).To(Equal(7))
			Expect(page.Events[0].Payload.ApprovalRef).To(Equal("rr-native"))
		})

		It("clamps unusable tool_calls_count literals into a bounded range (ocr-gate round-11)", func() {
			// SI-10: model-emitted JSON is untrusted input. A huge or
			// negative count literal (JSON-decoded as float64) must clamp
			// into [0, maxProjectedCount] instead of wrapping to a
			// nonsense int; usable literals keep their exact value.
			huge := toolCallEvent("inv-huge", turnTime, "kubernaut_present_decision", map[string]any{
				"session_id": "sess-2903",
				"summary":    "count overflow probe",
				"rca": map[string]any{
					"tool_calls_count": 1e20,
				},
			})
			negative := toolCallEvent("inv-neg", turnTime.Add(time.Second), "kubernaut_present_decision", map[string]any{
				"session_id": "sess-2903",
				"summary":    "negative count probe",
				"rca": map[string]any{
					"tool_calls_count": float64(-5),
				},
			})
			source.events = []adksession.Event{huge, negative}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(2))
			Expect(page.Events[0].Payload.ToolCallsCount).To(Equal(16777216),
				"an unbounded float64 clamps to the bounded maximum instead of an implementation-specific int")
			Expect(page.Events[1].Payload.ToolCallsCount).To(Equal(0),
				"a negative literal clamps to zero, not a wrapped huge int")
		})

		It("applies the live stream's secret-redaction pass to every text field (replay/live parity)", func() {
			// The live bridge redacts credential shapes before every text
			// emission (sanitizeTextWithLimit -> security.RedactText,
			// event_bridge.go); the replay must not hand the authorized
			// owner stored text the live stream had redacted (#2903
			// CodeRabbit security finding).
			source.events = []adksession.Event{
				textPartEvent("inv-redact", turnTime, "model",
					"token is Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.signature", false),
			}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))
			Expect(page.Events[0].Text).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
				"the bearer token redacted live must not surface on replay")
			Expect(page.Events[0].Text).To(ContainSubstring("token is"),
				"non-secret text survives the redaction pass")
		})

		It("projects typed decision payloads with the durable reference marker, never the approval card", func() {
			source.events = []adksession.Event{decisionEvent("inv-1", turnTime)}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))
			decision := page.Events[0]
			Expect(decision.Kind).To(Equal("decision"))
			Expect(decision.Text).To(ContainSubstring("Memory pressure"), "text is the degraded rendering of the summary")
			Expect(decision.Payload.CausalChain).To(Equal([]string{"leak in worker", "OOM loop"}))
			Expect(decision.Payload.ToolCallsCount).To(Equal(3))
			Expect(decision.Payload.WorkflowOptions).To(HaveLen(1))
			Expect(decision.Payload.WorkflowOptions[0].Name).To(Equal("Restart deployment"))
			Expect(decision.Payload.ApprovalRef).To(Equal("rr-alpha"),
				"approval_ref is the durable reference derived from the stored present_decision function call")
			encoded, err := json.Marshal(decision)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).NotTo(ContainSubstring("review_token"), "the approval card never rides the transcript")
		})
	})

	Describe("UT-AF-2903-012: replay redaction hardening (round-3 security findings)", func() {
		It("masks a bearer credential split by a control character on replay", func() {
			// The live stream strips control characters before
			// security.RedactText (sanitizeStructuredText,
			// event_bridge.go), so "Bearer\x00 <token>" is masked live;
			// the replay must apply the same normalization or the
			// authorized owner receives the raw credential (#2908
			// CodeRabbit security MAJOR).
			source.events = []adksession.Event{
				textPartEvent("inv-ctrl", turnTime, "model",
					"token is Bearer\x00 eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.signature", false),
			}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))
			Expect(page.Events[0].Text).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
				"a credential split by a control character must not survive replay redaction")
			Expect(page.Events[0].Text).NotTo(ContainSubstring("\x00"),
				"control characters are stripped before redaction, as on the live stream")
			Expect(page.Events[0].Text).To(ContainSubstring("token is"),
				"non-secret text survives the normalization pass")
		})

		It("preserves newlines and tabs through the replay control-character pass", func() {
			source.events = []adksession.Event{
				textPartEvent("inv-nl", turnTime, "model", "line one\nline two\ttabbed", false),
			}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events[0].Text).To(Equal("line one\nline two\ttabbed"),
				"\\n and \\t are the two control runes the live pass keeps")
		})

		It("strips text consisting only of control characters to empty", func() {
			source.events = []adksession.Event{
				textPartEvent("inv-only-ctrl", turnTime, "model", "\x00\x01\x02", false),
			}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events[0].Text).To(BeEmpty())
		})

		It("redacts causal_chain entries on replay", func() {
			decision := toolCallEvent("inv-chain", turnTime, "kubernaut_present_decision", map[string]any{
				"session_id": "sess-2903",
				"summary":    "Memory pressure; restart recommended",
				"rca": map[string]any{
					"causal_chain": []any{
						"leak in worker",
						"cred Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.signature leaked into chain",
						"split Bearer\x00 eyJhbGciOiJIUzI1NiJ9.e30.sig2 across a control char",
					},
					"tool_calls_count": float64(3),
				},
				"rr_id": "rr-chain",
			})
			source.events = []adksession.Event{decision}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))
			for _, entry := range page.Events[0].Payload.CausalChain {
				Expect(entry).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
					"causal_chain is replayed payload text and must take the same redaction pass")
				Expect(entry).NotTo(ContainSubstring("\x00"),
					"control characters are stripped from causal_chain before redaction, as on the text path")
			}
			Expect(page.Events[0].Payload.CausalChain[0]).To(Equal("leak in worker"))
		})

		It("redacts workflow option descriptions on replay", func() {
			decision := toolCallEvent("inv-opt", turnTime, "kubernaut_present_decision", map[string]any{
				"session_id": "sess-2903",
				"summary":    "Memory pressure; restart recommended",
				"options": []any{map[string]any{
					"workflow_id": "wf-1", "name": "Restart deployment",
					"description": "restart with token Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.signature",
				}},
				"rr_id": "rr-opt",
			})
			source.events = []adksession.Event{decision}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))
			Expect(page.Events[0].Payload.WorkflowOptions).To(HaveLen(1))
			Expect(page.Events[0].Payload.WorkflowOptions[0].Description).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
				"option descriptions are replayed payload text and must take the same redaction pass")
			Expect(page.Events[0].Payload.WorkflowOptions[0].Name).To(Equal("Restart deployment"),
				"the option name is an identifier the console matches; it is never redacted")
		})

		It("never redacts approval_ref", func() {
			// The rr_id is deliberately credential-shaped: if redaction
			// were ever misapplied to approval_ref, RedactText would alter
			// this value — the exemption is pinned, not coincidental.
			decision := toolCallEvent("inv-ref", turnTime, "kubernaut_present_decision", map[string]any{
				"session_id": "sess-2903",
				"summary":    "Memory pressure; restart recommended",
				"rr_id":      "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.signature",
			})
			source.events = []adksession.Event{decision}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events[0].Payload.ApprovalRef).To(Equal("Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.signature"),
				"approval_ref is the durable console-matching identifier and passes through verbatim, never redacted")
		})

		It("omits the kubernaut_get_approval_request response from the payload (reference-only, CodeRabbit 5037493508)", func() {
			// The stored approval-read response carries the workflow,
			// parameters, recommended actions, evidence and review_token —
			// the approval payload and its action surface NEVER ride the
			// transcript (RAR-08, NAV-04, BR-INTERACTIVE-013 SC-5). The
			// tool_call renders by name only; the decision event's
			// approval_ref marker is the durable reference.
			approval := toolResultEvent("inv-approval", turnTime, "kubernaut_get_approval_request", map[string]any{
				"workflow":     "wf-approval-1",
				"parameters":   map[string]any{"cluster": "prod-east"},
				"review_token": "tok-secret-review-9f2c",
				"evidence":     []any{"runbook entry 42"},
			})
			source.events = []adksession.Event{approval}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))

			encoded, err := json.Marshal(page)
			Expect(err).NotTo(HaveOccurred())
			wire := string(encoded)
			Expect(wire).NotTo(ContainSubstring("wf-approval-1"), "the approval workflow never rides the transcript")
			Expect(wire).NotTo(ContainSubstring("tok-secret-review-9f2c"), "the review token never rides the transcript")
			Expect(wire).NotTo(ContainSubstring("runbook entry 42"), "the approval evidence never rides the transcript")

			evt := page.Events[0]
			Expect(evt.Kind).To(Equal("tool_result"))
			Expect(evt.Text).To(Equal("kubernaut_get_approval_request"), "the degraded text renders the tool name only")
			Expect(evt.Payload).To(BeNil(),
				"the approval-read response is reference-only: no tool_result payload is projected")
		})

		It("redacts credential-shaped strings inside replayed tool args and results (recursive payload walk)", func() {
			// The live stream never ships raw function call/response
			// content (part_converter summarizes or suppresses it), so
			// the replay must redact stored tool I/O strings (#2908 OCR
			// gate): a secret nested in a map or slice is masked, while
			// non-secret identifiers survive verbatim.
			call := toolCallEvent("inv-tool", turnTime, "kubernaut_watch", map[string]any{
				"rr_id": "rr-tool",
				"nested": map[string]any{
					"token": "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.signature",
					"list":  []any{"Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig2"},
				},
			})
			result := toolResultEvent("inv-tool", turnTime, "kubernaut_watch", map[string]any{
				"output": "used token Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig3",
			})
			source.events = []adksession.Event{call, result}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(2))

			encoded, err := json.Marshal(page.Events)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
				"credential-shaped strings inside replayed tool payloads must be redacted")
			Expect(page.Events[0].Payload.ToolArgs["rr_id"]).To(Equal("rr-tool"),
				"non-secret identifiers survive the payload redaction verbatim")
		})

		It("redacts credential-shaped and control-character MAP KEYS exactly like values (ocr-gate round-10)", func() {
			// Key/value parity: a tool echoing a credential or a
			// control-character payload as a map KEY must get the same
			// normalization a value gets — a raw key would hand the
			// owner stored tool I/O text the live stream would have
			// redacted. Nested map keys are covered too (nested maps
			// funnel through redactArgsMap).
			call := toolCallEvent("inv-keys", turnTime, "kubernaut_watch", map[string]any{
				"Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sigK": "value-one",
				"nested": map[string]any{
					"token\x00 Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sigN": "value-two",
				},
			})
			source.events = []adksession.Event{call}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))

			encoded, err := json.Marshal(page.Events)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
				"credential-shaped map keys inside replayed tool payloads must be redacted")
			Expect(string(encoded)).NotTo(ContainSubstring("\x00"),
				"control characters in map keys must be stripped like values")

			nested, ok := page.Events[0].Payload.ToolArgs["nested"].(map[string]any)
			Expect(ok).To(BeTrue(), "the nested map survives the key redaction")
			Expect(nested).To(HaveLen(1), "the redacted key keeps its entry")
			// Inspect the projected KEYS directly at EVERY level (ocr-gate
			// round-15): json.Marshal escapes NUL as \u0000, so a
			// NotTo(ContainSubstring) on the marshaled body cannot
			// discriminate a control character left in a key. Every key
			// must be control-free and credential-free.
			for _, m := range []map[string]any{page.Events[0].Payload.ToolArgs, nested} {
				for k := range m {
					Expect(k).NotTo(ContainSubstring("\x00"),
						"control characters in map keys must be stripped like values")
					Expect(k).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
						"credential-shaped map keys must be redacted like values")
				}
			}
			for _, v := range nested {
				Expect(v).To(Equal("value-two"), "the entry's value is preserved under the redacted key")
			}
		})

		It("redacts credential-shaped strings inside native Go containers (no JSON round-trip shapes)", func() {
			// #2908 CodeRabbit round-4 MAJOR: tool results written by Go
			// tool code without a JSON round-trip carry native containers
			// ([]string, []map[string]any, map[string]string, []byte).
			// The walk must reach every string in them — a native
			// container must never pass through unchanged.
			result := toolResultEvent("inv-native", turnTime, "kubernaut_watch", map[string]any{
				"plain_list":   []string{"Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig1"},
				"map_list":     []map[string]any{{"token": "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig2"}},
				"string_map":   map[string]string{"token": "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig3"},
				"nested_slice": [][]string{{"Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig4"}},
				"blob":         []byte("token Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig5"),
				"ok_id":        "rr-native",
			})
			source.events = []adksession.Event{result}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))

			encoded, err := json.Marshal(page.Events)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
				"credential-shaped strings inside every native container shape must be redacted")
			blob, ok := page.Events[0].Payload.ToolResult.(map[string]any)["blob"].(string)
			Expect(ok).To(BeTrue(),
				"[]byte payloads are treated as text for redaction, never passed through to base64-encode the secret")
			Expect(blob).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"))
			Expect(page.Events[0].Payload.ToolResult.(map[string]any)["ok_id"]).To(Equal("rr-native"),
				"non-secret identifiers inside native containers survive verbatim")
		})

		It("redacts base64-encoded secrets LONGER than the JSON-document guard (ocr-gate round-12)", func() {
			// The length guard exists to skip decoding multi-KB JSON
			// documents, but a flat cap let a >512-char credential-shaped
			// base64 string (a long JWT riding a string field) skip the
			// decoded-text redaction entirely while its raw form never
			// matches RedactText patterns. The guard is now scoped to
			// VALID JSON only, so a long base64 secret is still decoded
			// and redacted.
			longSecret := "Bearer " + strings.Repeat("eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.", 10) + "sigL"
			encodedSecret := base64.StdEncoding.EncodeToString([]byte(longSecret))
			Expect(len(encodedSecret)).To(BeNumerically(">", 512),
				"sanity: the encoded secret must exceed the old flat guard")

			result := toolResultEvent("inv-longb64", turnTime, "kubernaut_watch", map[string]any{
				"token_b64": encodedSecret,
				"ok_id":     "rr-longb64",
			})
			source.events = []adksession.Event{result}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))

			encoded, err := json.Marshal(page.Events)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).NotTo(ContainSubstring(encodedSecret),
				"a >512-char base64-encoded credential must not ride through verbatim")
			Expect(string(encoded)).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
				"the decoded secret text must be redacted too")
			Expect(page.Events[0].Payload.ToolResult.(map[string]any)["ok_id"]).To(Equal("rr-longb64"),
				"non-secret identifiers still survive verbatim")
		})

		It("redacts through structs, pointers, named byte slices and preserves typed nils (walk completeness)", func() {
			// OCR round-4: no composite shape may pass through unredacted —
			// native structs/pointers serialize their fields verbatim, named
			// byte-slice types (json.RawMessage-like) would base64-encode a
			// secret, and typed nil containers must keep marshaling as null
			// (not {} or []).
			type secretStruct struct{ Token string }
			type nestedBytes struct{ Token []byte }
			type namedText string
			type fixedHash [16]byte
			fixed := fixedHash{}
			copy(fixed[:], "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig8")
			result := toolResultEvent("inv-shapes", turnTime, "kubernaut_investigate", map[string]any{
				"ptr":       &secretStruct{Token: "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig6"},
				"raw":       json.RawMessage(`{"token":"Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig7"}`),
				"fixed":     fixed,
				"nested":    &nestedBytes{Token: []byte("Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig9")},
				"text_like": namedText("Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig10"),
				"iface":     error(secretErrorPayload{}),
				"big_int":   int64(1234567890123456789),
				"big_uint":  uint64(18446744073709551615),
				"nil_any":   []any(nil),
				"nil_bytes": []byte(nil),
				"nil_raw":   json.RawMessage(nil),
				"nil_map":   map[string]string(nil),
				"ok_id":     "rr-shapes",
			})
			source.events = []adksession.Event{result}
			page, err := read(sessiontranscript.Query{SessionID: "sess-2903"})
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Events).To(HaveLen(1))

			encoded, err := json.Marshal(page.Events)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(encoded)).NotTo(ContainSubstring("eyJhbGciOiJIUzI1NiIs"),
				"struct, pointer, named string/byte and nested-bytes shapes must not bypass the redaction walk")
			Expect(string(encoded)).To(ContainSubstring("1234567890123456789"),
				"large integers inside composites keep exact precision (no float64 round-trip loss)")
			Expect(string(encoded)).To(ContainSubstring("18446744073709551615"),
				"uint64-range integers keep exact precision too")
			Expect(page.Events[0].Payload.ToolResult.(map[string]any)["big_int"]).To(Equal(int64(1234567890123456789)))
			Expect(page.Events[0].Payload.ToolResult.(map[string]any)["nil_any"]).To(BeNil(),
				"a typed nil []any keeps marshaling as null, never []")
			Expect(page.Events[0].Payload.ToolResult.(map[string]any)["nil_map"]).To(BeNil(),
				"a typed nil container keeps marshaling as null, never {} or []")
			Expect(page.Events[0].Payload.ToolResult.(map[string]any)["nil_bytes"]).To(BeNil(),
				"a nil []byte keeps marshaling as null, never \"\"")
			Expect(page.Events[0].Payload.ToolResult.(map[string]any)["nil_raw"]).To(BeNil(),
				"a nil named byte-slice keeps marshaling as null")
			Expect(page.Events[0].Payload.ToolResult.(map[string]any)["ok_id"]).To(Equal("rr-shapes"))
		})
		It("pins the default tail limit the session-side seam mirror relies on", func() { // session.transcriptDefaultTail mirrors this constant for the
			// exported GetTranscript clamp (unimportable there — import
			// cycle). Changing the default here requires updating the
			// mirror; this pin forces that consciously.
			Expect(sessiontranscript.DefaultTailLimit).To(Equal(200))
		})
	})

	Describe("UT-AF-2903-011: read audit (AU-2/AU-3, CC7.2)", func() {
		It("emits exactly one attributed event with as-of marker and fingerprinted session", func() {
			source.events = []adksession.Event{textPartEvent("inv-audit", turnTime, "model", "hello", false)}
			_, err := read(sessiontranscript.Query{SessionID: "sess-2903", After: turnTime.Add(-time.Minute)})
			Expect(err).NotTo(HaveOccurred())
			Expect(auditor.events).To(HaveLen(1))
			event := auditor.events[0]
			Expect(event.Type).To(Equal(audit.EventConsoleSessionTranscriptRead))
			Expect(event.UserID).To(Equal("alice@corp"))
			Expect(event.Detail["result_state"]).To(Equal(string(inventory.StateSuccess)))
			Expect(event.Detail["as_of"]).NotTo(BeEmpty(), "the as-of marker is part of the read trail")
			Expect(event.Detail["event_count"]).To(Equal("1"))
			Expect(event.Detail["session_fingerprint"]).To(HavePrefix("sha256:"), "the session id is fingerprinted, never echoed raw")
			for _, v := range event.Detail {
				Expect(v).NotTo(ContainSubstring("sess-2903"), "the raw session id never appears in audit details")
			}
		})
	})
})

// secretErrorPayload is a non-empty interface value whose dynamic type
// carries secret-bearing text; the redaction walk must unwrap and redact
// it rather than passing the interface through verbatim (OCR round-4).
type secretErrorPayload struct{}

func (secretErrorPayload) Error() string {
	return "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.sig11"
}
