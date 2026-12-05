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

package audit_test

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// blockingOgenClient models a DataStorage endpoint that accepts the request
// and never answers: CreateAuditEvent parks on the caller's goroutine until
// the passed context is cancelled. This is the #2769 wedge shape — a token
// transport or DS write that hangs past every caller-visible bound.
type blockingOgenClient struct {
	unblock chan struct{}
	entered chan struct{}
}

func newBlockingOgenClient() *blockingOgenClient {
	return &blockingOgenClient{
		unblock: make(chan struct{}),
		entered: make(chan struct{}, 1),
	}
}

func (c *blockingOgenClient) CreateAuditEvent(ctx context.Context, _ *ogenclient.AuditEventRequest) (ogenclient.CreateAuditEventRes, error) {
	c.entered <- struct{}{}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.unblock:
		return &ogenclient.AuditEventResponse{}, nil
	}
}

// new2769Event builds a minimal valid audit event for the store under test.
func new2769Event() *audit.AuditEvent {
	event := audit.NewEvent(audit.EventTypeLLMRequest, "rr-2769-001")
	event.EventAction = audit.ActionAPIVersionGate
	event.EventOutcome = audit.OutcomeSuccess
	return event
}

// UT-KA-2769-001: a best-effort audit write must return to its caller within
// the store's configured bound even when the DataStorage endpoint never
// answers (BR-KA-267/#1949 inactivity-bound cascade; FedRAMP AU-9 fail-open;
// GA fail-open-safety dimension 12). Today StoreBestEffort blocks on the
// caller's goroutine while the per-RR session mutex is held (#2769).
var _ = Describe("#2769: bounded best-effort audit emission (BR-KA-267, AU-9)", func() {
	Describe("UT-KA-2769-001: StoreBestEffort returns within its bound when DS hangs", func() {
		It("must not park the caller past the store bound, and must surface the drop observably", func() {
			hanging := newBlockingOgenClient()
			store := audit.NewBoundedDSAuditStore(audit.NewDSAuditStore(hanging), 250*time.Millisecond)
			defer close(hanging.unblock)

			done := make(chan struct{})
			var storeErr error
			go func() {
				defer close(done)
				storeErr = store.StoreAudit(context.Background(), new2769Event())
			}()

			Eventually(hanging.entered, 2*time.Second, 10*time.Millisecond).Should(Receive(),
				"the inner DS write must have been attempted")

			select {
			case <-done:
				Expect(storeErr).To(HaveOccurred(),
					"the bounded store must report the dropped write, not silently succeed")
			case <-time.After(2 * time.Second):
				Fail("UT-KA-2769-001: StoreAudit parked past its bound while DS hung — the #2769 wedge")
			}
		})
	})

	Describe("UT-KA-2769-002: healthy DS writes pass through unchanged", func() {
		It("must deliver the event and return nil within the bound", func() {
			hanging := newBlockingOgenClient()
			store := audit.NewBoundedDSAuditStore(audit.NewDSAuditStore(hanging), 250*time.Millisecond)

			// Let the first in-flight write unblock promptly so the happy
			// path is exercised, then release the fixture.
			go func() {
				<-hanging.entered
				close(hanging.unblock)
			}()

			err := store.StoreAudit(context.Background(), new2769Event())
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("UT-KA-2769-003: StoreBestEffort detaches cancellation so the event still lands (ADR-038, AU-12)", func() {
		It("must not drop a cancelled caller's event, and direct StoreAudit still rejects the cancelled context", func() {
			recorder := &fakeOgenClient{}
			store := audit.NewBoundedDSAuditStore(audit.NewDSAuditStore(recorder), 250*time.Millisecond)

			By("StoreBestEffort with a cancelled caller context still emits (detached at the choke point)")
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			audit.StoreBestEffort(ctx, store, new2769Event(), logr.Discard())
			Expect(recorder.calls).To(HaveLen(1),
				"ADR-038: a cancelled caller must not suppress its audit event (AU-12: "+
					"disconnecting clients cannot evade the auth audit trail)")

			By("direct StoreAudit on a cancelled context is rejected before the inner write")
			Expect(store.StoreAudit(ctx, new2769Event())).To(MatchError(context.Canceled))
			Expect(recorder.calls).To(HaveLen(1),
				"the rejected direct write must not have reached the inner store")
		})
	})
})
