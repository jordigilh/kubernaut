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

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// Shared harness for the #2950 cursor cells: one real-store service, the
// projection service over it, and the append/read/walk helpers every cell
// uses. Real InMemoryService delegate; no session-store mocks.
type cursorHarness struct {
	svc *session.CRDSessionService
	dec *session.ServiceDecorator
	ctx context.Context
}

// cursorBase is the shared fixture instant.
var cursorBase = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

func newCursorHarness() cursorHarness {
	scheme := newScheme()
	k8s := newFakeClient(scheme)
	svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, scheme, "test-ns",
		session.WithAPIReader(k8s))
	return cursorHarness{svc: svc, dec: session.NewServiceDecorator(svc), ctx: context.Background()}
}

// ownerUser is the single owning identity every cell uses (the read is
// ownership-checked; a second identity is a forbidden-caller case covered
// by the #2903 suite).
const ownerUser = "alice@corp"

// createSession creates a session owned by ownerUser.
func (h cursorHarness) createSession() string {
	createCtx := auth.WithUserIdentity(h.ctx, &auth.UserIdentity{Username: ownerUser, Groups: []string{"sre"}})
	createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-2950"})
	resp, err := h.dec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: ownerUser})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return resp.Session.ID()
}

// append stores one event with the given parts; zero parts stores a
// nil-Content (state-only) event. Parts may include nil slots.
func (h cursorHarness) append(sessionID, inv string, ts time.Time, parts ...*genai.Part) {
	getResp, err := h.svc.Get(h.ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: ownerUser, SessionID: sessionID})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	evt := adksession.NewEvent(h.ctx, inv)
	if len(parts) > 0 {
		evt.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: parts}}
	}
	evt.Timestamp = ts
	ExpectWithOffset(1, h.svc.AppendEvent(h.ctx, getResp.Session, evt)).To(Succeed())
}

// nilParts2 is the all-nil-parts shape: projects nothing, consumes two
// sequence slots (the #2908 nil-part numbering contract).
func nilParts2() []*genai.Part { return []*genai.Part{nil, nil} }

func text(s string) *genai.Part { return &genai.Part{Text: s} }

// transcript returns the projection service over the harness's real store.
func (h cursorHarness) transcript() *sessiontranscript.Service {
	stSvc, err := sessiontranscript.NewService(sessiontranscript.Dependencies{
		Source:     sessiontranscript.NewCRDSessionSource(h.svc),
		Authorizer: &allowAllAuthorizer2950{},
		Logger:     logr.Discard(),
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return stSvc
}

// read reads one transcript page over the real projection; a zero floor
// means no floor.
func (h cursorHarness) read(stSvc *sessiontranscript.Service, sessionID, cursor string, tail int, floor time.Time) sessiontranscript.Page {
	page, err := stSvc.Read(h.ctx, ownerUser, nil, sessiontranscript.Query{
		SessionID: sessionID, Tail: tail, Cursor: cursor, After: floor,
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return page
}

// ids maps a page's message_ids to their texts.
func ids(page sessiontranscript.Page) map[string]string {
	out := make(map[string]string, len(page.Events))
	for _, evt := range page.Events {
		out[evt.MessageID] = evt.Text
	}
	return out
}

// idOf looks up the message_id a full read assigned to one text.
func idOf(full map[string]string, txt string) string {
	for id, t := range full {
		if t == txt {
			return id
		}
	}
	return ""
}

// walk drives the backward walk to completion: pages must be disjoint,
// no truncated page may be empty (that is the stall state the window
// guard makes unreachable — fail loudly if it ever reappears; an empty
// COMPLETE page is the honest terminal state and ends the walk), and the
// loop must terminate. perPage (may be nil) observes each served page.
func (h cursorHarness) walk(stSvc *sessiontranscript.Service, sessionID string, tail int, floor time.Time, perPage func(sessiontranscript.Page)) map[string]string {
	walked := make(map[string]string)
	cursor := ""
	for pages := 0; ; {
		page := h.read(stSvc, sessionID, cursor, tail, floor)
		if page.Completeness == sessiontranscript.CompletenessTruncated {
			ExpectWithOffset(1, page.Events).NotTo(BeEmpty(),
				"a truncated page must carry a continuation key: an empty page is terminal, never truncated")
		}
		for id, txt := range ids(page) {
			ExpectWithOffset(1, walked).NotTo(HaveKey(id), "pages must be disjoint: id %q served twice", id)
			walked[id] = txt
		}
		if perPage != nil {
			perPage(page)
		}
		pages++
		ExpectWithOffset(1, pages).To(BeNumerically("<", 10), "the walk must terminate")
		if page.Completeness != sessiontranscript.CompletenessTruncated || len(page.Events) == 0 {
			return walked
		}
		cursor = page.Events[0].MessageID
	}
}

type allowAllAuthorizer2950 struct{}

func (*allowAllAuthorizer2950) Check(context.Context, string, []string, string) (bool, error) {
	return true, nil
}
