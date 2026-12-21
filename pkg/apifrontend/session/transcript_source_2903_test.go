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

package session_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// IT-AF-2903-OWNER: the CRDSessionService owner-resolution and filtered
// transcript seams backing the Console session-transcript read (#2903,
// BR-INTERACTIVE-013, AC-6/CC7.2). Real InMemoryService delegate and fake
// client; no session-store mocks.
var _ = Describe("IT-AF-2903-OWNER: CRDSessionService transcript seams (#2903)", func() {
	var (
		svc *session.CRDSessionService
		dec *session.ServiceDecorator
		ctx context.Context
	)

	createSession := func(username string) string {
		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: username, Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-2903"})
		resp, err := dec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: username})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return resp.Session.ID()
	}

	BeforeEach(func() {
		scheme := newScheme()
		k8s := newFakeClient(scheme)
		svc = session.NewCRDSessionService(adksession.InMemoryService(), k8s, scheme, "test-ns")
		dec = session.NewServiceDecorator(svc)
		ctx = context.Background()
	})

	appendEvent := func(sessionID, username, inv string, ts time.Time) {
		getResp, err := svc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: username, SessionID: sessionID})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		evt := adksession.NewEvent(ctx, inv)
		evt.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "turn at " + ts.Format(time.RFC3339)}}}}
		evt.Timestamp = ts
		ExpectWithOffset(1, svc.AppendEvent(ctx, getResp.Session, evt)).To(Succeed())
	}

	It("IT-AF-2903-OWNER-001 [AC-6]: ResolveOwner returns the creating user's identity", func() {
		sessionID := createSession("alice@corp")
		owner, err := svc.ResolveOwner(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(owner).To(Equal("alice@corp"))
	})

	It("IT-AF-2903-OWNER-002 [fail-closed]: an unknown session wraps adksession.ErrNotFound", func() {
		_, err := svc.ResolveOwner(ctx, "sess-never-created")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"), "the owner seam must fail closed with the store's not-found")
	})

	It("IT-AF-2903-OWNER-003 [SI-10]: GetTranscript applies tail-then-floor and reports truncation", func() {
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		for i := 0; i < 5; i++ {
			appendEvent(sessionID, "alice@corp", "inv-1", base.Add(time.Duration(i)*time.Minute))
		}

		// Tail window first: the 3 most recent events are minutes 2,3,4.
		result, err := svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp", NumRecentEvents: 3,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(3))
		Expect(result.Truncated).To(BeTrue(), "the tail window cut 2 older events")

		// Floor composes INSIDE the window: tail=3, floor=minute 3 keeps
		// only minutes 3,4 (minute-2 event is inside the window but below
		// the floor).
		result, err = svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp",
			NumRecentEvents: 3, After: base.Add(3 * time.Minute),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(2), "tail-window-then-floor composition (execution-verified ordering)")

		// A window that cuts only floor-older events is not truncated.
		result, err = svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp",
			NumRecentEvents: 2, After: base.Add(4 * time.Minute),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1))
		Expect(result.Truncated).To(BeFalse(), "cut events below the floor do not mark the page truncated")
	})
})
