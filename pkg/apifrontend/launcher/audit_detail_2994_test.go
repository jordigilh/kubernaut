package launcher

import (
	"context"
	"strconv"
	"time"

	"github.com/go-logr/logr"

	"github.com/a2aproject/a2a-go/a2a"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	afsession "github.com/jordigilh/kubernaut/pkg/apifrontend/session"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// BR-AUDIT-005 (#2994 Slice 1): triage.completed must carry
// triage_duration_ms — audit.buildTriageCompletedPayload reads it and the
// REQUIRED field persisted empty (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0
// V16.2.1/V16.2.4/V16.5.3).
var _ = Describe("triage.completed detail keys (#2994)", func() {
	It("UT-AF-2994-006: writes triage_duration_ms from the CreateContext start time", func() {
		spy := &auditSpy{}
		cb := buildAfterExecuteCallback(logr.Discard(), spy)

		ctx := afsession.WithCreateContext(context.Background(), &afsession.CreateContext{
			TaskID:          "task-2994-006",
			TriageStartedAt: time.Now().Add(-150 * time.Millisecond),
		})
		finalEvent := &a2a.TaskStatusUpdateEvent{TaskID: "task-2994-006"}
		execCtx := &stubExecutorContext{Context: ctx}
		Expect(cb(execCtx, finalEvent, nil)).To(Succeed())

		events := spy.eventsByType(audit.EventTriageCompleted)
		Expect(events).To(HaveLen(1))
		detail := events[0].Detail
		Expect(detail).To(HaveKey("triage_duration_ms"),
			"BR-AUDIT-005/AU-3: buildTriageCompletedPayload reads triage_duration_ms; without it the REQUIRED field persists empty")
		duration, err := strconv.Atoi(detail["triage_duration_ms"])
		Expect(err).NotTo(HaveOccurred())
		Expect(duration).To(BeNumerically(">=", 100))
	})

	It("UT-AF-2994-007: omits triage_duration_ms when no start time was captured", func() {
		spy := &auditSpy{}
		cb := buildAfterExecuteCallback(logr.Discard(), spy)

		execCtx := &stubExecutorContext{Context: context.Background()}
		finalEvent := &a2a.TaskStatusUpdateEvent{TaskID: "task-2994-007"}
		Expect(cb(execCtx, finalEvent, nil)).To(Succeed())

		events := spy.eventsByType(audit.EventTriageCompleted)
		Expect(events).To(HaveLen(1))
		Expect(events[0].Detail).NotTo(HaveKey("triage_duration_ms"),
			"never fabricate: a zero start time must omit the key rather than write 0")
	})
})
