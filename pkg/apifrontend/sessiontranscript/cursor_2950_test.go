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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// UT-AF-2950: the backward-paging cursor on the Console
// session-transcript read (#2950, BR-INTERACTIVE-013 amendment): query
// validation, seam plumbing and audit shape for the cursor parameter.
var _ = Describe("UT-AF-2950: transcript read backward-paging cursor (#2950)", func() {
	validCursor := sessiontranscript.MessageID("inv-1", turnTime, 0)

	It("UT-AF-2950-001 [SI-10]: ValidateQuery accepts a well-formed cursor and rejects malformed values", func() {
		valid, err := sessiontranscript.ValidateQuery(sessiontranscript.Query{
			SessionID: "sess-1", Cursor: validCursor,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(valid.Cursor).To(Equal(validCursor))
		Expect(valid.Tail).To(Equal(sessiontranscript.DefaultTailLimit), "the cursor composes with the default tail")

		for name, cursor := range map[string]string{
			"missing prefix":         "deadbeefdeadbeefdeadbeefdeadbeef",
			"truncated hex":          "st-deadbeef",
			"uppercase hex":          "st-DEADBEEFDEADBEEFDEADBEEFDEADBEEF",
			"non-hex body":           "st-zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
			"padded":                 validCursor + "00",
			"injection-bearing junk": "st-0000000000000000000000000000000' or '1'='1",
		} {
			_, err := sessiontranscript.ValidateQuery(sessiontranscript.Query{
				SessionID: "sess-1", Cursor: cursor,
			})
			Expect(err).To(MatchError(sessiontranscript.ErrInvalidQuery), "cursor %q (%s) must be rejected before any seam runs", cursor, name)
		}
	})

	It("UT-AF-2950-001b [SI-10]: cursor validation composes with after and tail", func() {
		valid, err := sessiontranscript.ValidateQuery(sessiontranscript.Query{
			SessionID: "sess-1",
			After:     time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC),
			Tail:      25,
			Cursor:    sessiontranscript.MessageID("inv-1", turnTime, 3),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(valid.Cursor).NotTo(BeEmpty())
	})

	It("UT-AF-2950-006 [AU-2/AU-3]: a cursor read emits exactly one audit event with the served outcome", func() {
		source := &sourceStub{owner: "alice@corp", events: []adksession.Event{
			textPartEvent("inv-1", turnTime, "model", "older turn", false),
		}}
		auditor := &auditRecorder{}
		svc := newService(source, &authorizerStub{allow: true}, auditor)

		page, err := svc.Read(context.Background(), "alice@corp", nil, sessiontranscript.Query{
			SessionID: "sess-1", Cursor: validCursor,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Events).To(HaveLen(1))
		Expect(auditor.events).To(HaveLen(1), "one audit event per cursor read, same shape as a non-cursor read")
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleSessionTranscriptRead))
		// The served outcome details: the audit must report the
		// actually-served result, not just any event. The cursor itself is
		// not a new detail (the DS payload schema has no cursor field; the
		// cursor is a query filter like tail).
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("success"))
		Expect(auditor.events[0].Detail["event_count"]).To(Equal("1"))
		Expect(auditor.events[0].Detail["session_fingerprint"]).To(HavePrefix("sha256:"))
		Expect(auditor.events[0].Detail["truncated"]).To(Equal("false"))
		Expect(auditor.events[0].Detail).NotTo(HaveKey("cursor"))
	})

	It("UT-AF-2950-006b [SI-10]: Read passes the validated cursor to the source seam", func() {
		source := &sourceStub{owner: "alice@corp"}
		svc := newService(source, &authorizerStub{allow: true}, &auditRecorder{})

		_, err := svc.Read(context.Background(), "alice@corp", nil, sessiontranscript.Query{
			SessionID: "sess-1", Cursor: validCursor,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(source.lastCursor).To(Equal(validCursor), "the cursor must reach the store seam verbatim")
	})
})
