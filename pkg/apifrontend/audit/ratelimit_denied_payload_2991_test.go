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
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
)

// IT-AF-2991-004 (#2991, BR-AUDIT-005): wiring proof that the real pre-auth
// rate-limit middleware's Detail keys survive the store adapter's payload
// builder. This is the #2043 field-name-mismatch defect class: emitter and
// builder disagreed on key names and the tier silently vanished from the
// persisted AU-3 trail (CC7.2 reconstruction lost the "which tier denied
// this request" dimension).
var _ = Describe("IT-AF-2991-004: ratelimit.denied payload persists the emitter's keys", func() {
	It("persists limit_type and limit_value emitted by the pre-auth middleware", func() {
		store := &capturingStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard())
		limiter := ratelimit.NewIPLimiter(ratelimit.PerIPConfig{
			RequestsPerSecond: 1,
			Burst:             2,
			CleanupInterval:   time.Hour,
			MaxAge:            time.Hour,
		})
		defer limiter.Stop()
		handler := ratelimit.PreAuthMiddlewareWithConfig(ratelimit.PreAuthMiddlewareConfig{
			Limiter: limiter,
			Auditor: adapter,
		})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
		req.RemoteAddr = "192.168.1.4:1234"
		for i := 0; i < 3; i++ {
			handler.ServeHTTP(httptest.NewRecorder(), req)
		}

		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil(), "the denial must be persisted, not dropped")
		Expect(sharedaudit.ValidateAuditEventRequest(evt)).To(Succeed(),
			"the denial must pass the embedded audit schema validation")
		payload, ok := evt.EventData.GetApifrontendRatelimitDeniedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.LimitType).To(Equal("ip"),
			"#2991 (CC7.2): the persisted payload must answer 'which tier denied this request' from traces alone")
		limitValue, isSet := payload.LimitValue.Get()
		Expect(isSet).To(BeTrue(), "the configured limit must ride the persisted record (AU-3)")
		Expect(limitValue).To(Equal("2"))
	})
})
