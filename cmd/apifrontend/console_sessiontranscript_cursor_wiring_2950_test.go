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

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// IT-AF-2950-WIRING: the backward-paging cursor dispatches through the
// production router from the real session-infra seams (#2950,
// BR-INTERACTIVE-013 amendment). Proves the full chain — auth middleware,
// route registration, handler construction, GetTranscript cursor
// resolution — with a real session in the process-bound store.
var _ = Describe("#2950 Console session-transcript cursor wiring", func() {
	It("IT-AF-2950-WIRING-001 [BR-INTERACTIVE-013 SC-4a]: a cursor read through the production router serves the exact older page and fails closed not_found for unresolvable cursors", func() {
		scheme := rrWiringScheme()
		sessionSvc := session.NewCRDSessionService(
			adksession.InMemoryService(),
			fake.NewClientBuilder().WithScheme(scheme).Build(),
			scheme,
			"kubernaut-system",
		)

		auditor := &collectingAuditor{}
		params := testRouterBuildParams(&allowAllToolAuthorizer{})
		healthy := newSessionReadiness()
		healthy.markHealthyIfRunning()
		params.HDeps.SessInfra = &sessionInfra{
			SessionService: sessionSvc,
			Healthy:        healthy,
			StopFunc:       func() {},
		}
		params.HDeps.Auditor = auditor
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(),
					&auth.UserIdentity{Username: "alice@example.com", Groups: []string{"sre"}})))
			})
		}

		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		// Seed a real session with three turns (distinct timestamps).
		createCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "alice@example.com", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-2950w"})
		dec := session.NewServiceDecorator(sessionSvc)
		createResp, err := dec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@example.com"})
		Expect(err).NotTo(HaveOccurred())
		sessionID := createResp.Session.ID()

		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendTurn := func(ts time.Time) {
			getResp, err := sessionSvc.Get(createCtx, &adksession.GetRequest{
				AppName: "kubernaut", UserID: "alice@example.com", SessionID: sessionID})
			Expect(err).NotTo(HaveOccurred())
			evt := adksession.NewEvent(createCtx, "inv-1")
			evt.LLMResponse = model.LLMResponse{Content: &genai.Content{
				Role: "model", Parts: []*genai.Part{{Text: "turn " + ts.Format(time.RFC3339)}}}}
			evt.Timestamp = ts
			Expect(sessionSvc.AppendEvent(createCtx, getResp.Session, evt)).To(Succeed())
		}
		appendTurn(base)
		appendTurn(base.Add(time.Minute))
		appendTurn(base.Add(2 * time.Minute))

		// Cursor = the middle turn's message_id: the page below must be
		// exactly the first turn, complete.
		cursor := sessiontranscript.MessageID("inv-1", base.Add(time.Minute), 0)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"/api/v1/console/sessions/"+sessionID+"/events?cursor="+cursor+"&tail=1", http.NoBody))
		Expect(rec.Code).To(Equal(http.StatusOK))
		var page map[string]any
		Expect(json.Unmarshal(rec.Body.Bytes(), &page)).To(Succeed())
		Expect(page).To(HaveKeyWithValue("state", "success"))
		Expect(page).To(HaveKeyWithValue("completeness", "complete"))
		events := page["events"].([]any)
		Expect(events).To(HaveLen(1), "the cursor page serves the exact older turn through the production wiring")
		first := events[0].(map[string]any)
		Expect(first).To(HaveKeyWithValue("text", "turn "+base.Format(time.RFC3339)))

		// A fabricated cursor fails closed not_found, never an empty page.
		fabricated := sessiontranscript.MessageID("inv-none", base, 9)
		rec404 := httptest.NewRecorder()
		router.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet,
			"/api/v1/console/sessions/"+sessionID+"/events?cursor="+fabricated, http.NoBody))
		Expect(rec404.Code).To(Equal(http.StatusNotFound))
		var envelope map[string]any
		Expect(json.Unmarshal(rec404.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope).To(HaveKeyWithValue("state", "not_found"))
	})
})
