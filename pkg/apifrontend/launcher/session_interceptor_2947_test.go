package launcher_test

import (
	"context"
	"time"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

var _ = Describe("SessionInterceptor fresh-start discriminator (#2947, BR-SESS-026)", func() {
	var (
		registry    *launcher.ActiveContextRegistry
		interceptor *launcher.SessionInterceptor
	)

	BeforeEach(func() {
		registry = launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute)
		logger := funcr.New(func(prefix, args string) {}, funcr.Options{})
		interceptor = launcher.NewSessionInterceptor(registry, logger)
	})

	It("UT-AF-2947-001: nil-holder After is a no-op; zero-value decision is not started", func() {
		task := &a2a.Task{ID: "task-1", ContextID: "ctx-1"}
		resp := &a2asrv.Response{Payload: task}

		err := interceptor.After(context.Background(), newTestCallContext(), resp)
		Expect(err).NotTo(HaveOccurred())
		Expect(task.Meta()).NotTo(HaveKey(session.ContextStartedMetadataKey),
			"no holder in ctx: After must not stamp")

		_, decision := session.WithFreshStartDecision(context.Background())
		Expect(decision.Started()).To(BeFalse(), "zero-value decision must default to not started")
	})

	It("UT-AF-2947-002: After stamps a copy of Event payloads when started, never non-Event payloads", func() {
		ctx, decision := session.WithFreshStartDecision(context.Background())
		decision.MarkStarted()

		task := &a2a.Task{ID: "task-1", ContextID: "ctx-1"}
		statusEvent := &a2a.TaskStatusUpdateEvent{TaskID: "task-1", ContextID: "ctx-1"}
		params := &a2a.MessageSendParams{Message: &a2a.Message{ContextID: "ctx-1"}}

		taskResp := &a2asrv.Response{Payload: task}
		Expect(interceptor.After(ctx, newTestCallContext(), taskResp)).To(Succeed())
		stampedTask, ok := taskResp.Payload.(a2a.Event)
		Expect(ok).To(BeTrue())
		Expect(stampedTask.Meta()[session.ContextStartedMetadataKey]).To(Equal(session.ContextStartedValue),
			"fresh start must be stamped on the Task result copy")

		statusResp := &a2asrv.Response{Payload: statusEvent}
		Expect(interceptor.After(ctx, newTestCallContext(), statusResp)).To(Succeed())
		stampedStatus, ok := statusResp.Payload.(a2a.Event)
		Expect(ok).To(BeTrue())
		Expect(stampedStatus.Meta()[session.ContextStartedMetadataKey]).To(Equal(session.ContextStartedValue),
			"fresh start must be stamped on streaming status-event copies")

		paramsResp := &a2asrv.Response{Payload: params}
		Expect(interceptor.After(ctx, newTestCallContext(), paramsResp)).To(Succeed())
		Expect(paramsResp.Payload).To(Equal(params),
			"non-Event payloads (request params, OnDeleteTask-style) must never be stamped")

		Expect(interceptor.After(ctx, newTestCallContext(), &a2asrv.Response{Payload: struct{}{}})).To(Succeed())
	})

	It("UT-AF-2947-002c: the shared original event is never mutated (resubscribe safety)", func() {
		// a2a-go broadcasts one event object to all subscribers; stamping it
		// would leak the key into resubscribe responses and race concurrent
		// serialization.
		ctx, decision := session.WithFreshStartDecision(context.Background())
		decision.MarkStarted()

		shared := &a2a.Task{ID: "task-shared", ContextID: "ctx-shared"}
		resp := &a2asrv.Response{Payload: shared}

		Expect(interceptor.After(ctx, newTestCallContext(), resp)).To(Succeed())
		Expect(shared.Meta()).NotTo(HaveKey(session.ContextStartedMetadataKey),
			"the shared event must stay unstamped for other subscribers")
		stamped, ok := resp.Payload.(a2a.Event)
		Expect(ok).To(BeTrue())
		Expect(stamped.Meta()[session.ContextStartedMetadataKey]).To(Equal(session.ContextStartedValue),
			"only this response's copy carries the stamp")
	})

	It("UT-AF-2947-002d: pre-existing metadata survives the deep copy", func() {
		// CodeRabbit #2949 Major prompt field: the copy must include the
		// event's existing metadata, not just the new key.
		ctx, decision := session.WithFreshStartDecision(context.Background())
		decision.MarkStarted()

		task := &a2a.Task{ID: "task-meta", ContextID: "ctx-meta"}
		task.SetMeta("message_id", "inv-2903-001")
		task.SetMeta("rr_id", "rr-meta-001")
		resp := &a2asrv.Response{Payload: task}

		Expect(interceptor.After(ctx, newTestCallContext(), resp)).To(Succeed())
		stamped, ok := resp.Payload.(a2a.Event)
		Expect(ok).To(BeTrue())
		Expect(stamped.Meta()["message_id"]).To(Equal("inv-2903-001"),
			"pre-existing metadata must survive the copy")
		Expect(stamped.Meta()["rr_id"]).To(Equal("rr-meta-001"),
			"all pre-existing keys must survive, not just the stamp")
		Expect(stamped.Meta()[session.ContextStartedMetadataKey]).To(Equal(session.ContextStartedValue))
		Expect(stamped.TaskInfo().TaskID).To(Equal(task.TaskInfo().TaskID),
			"the copy must preserve identity fields")
	})

	It("UT-AF-2947-003: Before injects a not-started holder for message/send; redirect behavior unchanged (BR-SESS-020 regression pin)", func() {
		registry.Set("bob", "ctx-active-session")

		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
			Username: "bob", Groups: []string{"sre"},
		})
		callCtx := newTestCallContext()
		msg := &a2a.Message{ContextID: ""}
		req := &a2asrv.Request{Payload: &a2a.MessageSendParams{Message: msg}}

		returnedCtx, err := interceptor.Before(ctx, callCtx, req)
		Expect(err).NotTo(HaveOccurred())

		decision := session.FreshStartDecisionFromContext(returnedCtx)
		Expect(decision).NotTo(BeNil(), "Before must inject the fresh-start decision holder")
		Expect(decision.Started()).To(BeFalse(), "injection time is pre-Create: decision must be false")

		Expect(msg.ContextID).To(Equal("ctx-active-session"),
			"BR-SESS-020: empty-contextId redirect must be unchanged")

		nonSendCtx, err := interceptor.Before(ctx, newTestCallContext(), &a2asrv.Request{Payload: struct{}{}})
		Expect(err).NotTo(HaveOccurred())
		Expect(session.FreshStartDecisionFromContext(nonSendCtx)).To(BeNil(),
			"non-message/send payloads must not receive a holder")
	})

	It("UT-AF-2947-002b: After does not stamp an unstamped (resumed) send even when a holder exists", func() {
		_, decision := session.WithFreshStartDecision(context.Background())
		Expect(decision.Started()).To(BeFalse())

		task := &a2a.Task{ID: "task-1", ContextID: "ctx-1"}
		ctx, _ := session.WithFreshStartDecision(context.Background())
		err := interceptor.After(ctx, newTestCallContext(), &a2asrv.Response{Payload: task})
		Expect(err).NotTo(HaveOccurred())
		Expect(task.Meta()).NotTo(HaveKey(session.ContextStartedMetadataKey),
			"holder never marked (resumed send): no stamp")
	})
})
