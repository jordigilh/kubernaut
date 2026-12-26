package session_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	adksession "google.golang.org/adk/v2/session"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

var _ = Describe("FreshStartDecision (#2947, BR-SESS-026)", func() {
	var svc *session.CRDSessionService

	BeforeEach(func() {
		svc = session.NewCRDSessionService(adksession.InMemoryService(), nil, nil, "test-ns")
	})

	It("UT-AF-2947-004: Create marks the request-scoped fresh-start decision", func() {
		ctx, decision := session.WithFreshStartDecision(context.Background())
		Expect(decision.Started()).To(BeFalse(), "zero-value decision must default to not started")

		_, err := svc.Create(ctx, &adksession.CreateRequest{
			AppName: "kubernaut-apifrontend", UserID: "alice", SessionID: "ctx-created-2947",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(decision.Started()).To(BeTrue(),
			"Create is the fresh-start ground truth: it must mark the decision")
	})

	It("UT-AF-2947-004b: Create without a holder is a safe no-op (MCP-bridge-driven Create)", func() {
		_, err := svc.Create(context.Background(), &adksession.CreateRequest{
			AppName: "kubernaut-apifrontend", UserID: "bob", SessionID: "ctx-no-holder-2947",
		})
		Expect(err).NotTo(HaveOccurred(),
			"nil-holder branch must not panic or fabricate a decision")
		Expect(session.FreshStartDecisionFromContext(context.Background())).To(BeNil())
	})

	It("UT-AF-2947-004c: a rejected Create never marks the decision (no overclaim)", func() {
		ctx, decision := session.WithFreshStartDecision(context.Background())

		_, err := svc.Create(ctx, &adksession.CreateRequest{
			AppName: "kubernaut-apifrontend", UserID: "carol", SessionID: "Invalid_Session_ID!",
		})
		Expect(err).To(HaveOccurred(),
			"invalid session ID must be rejected before delegate Create")
		Expect(decision.Started()).To(BeFalse(),
			"a Create that never produced a session must not mark fresh start")
	})
})
