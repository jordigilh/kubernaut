package handler

import (
	"net/http"
	"net/http/httptest"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// UT-AF-2825-KIT-001/002 (#2825 D3, BR-API-021, AU-3): the shared Console
// projection writer's two fail-safe branches. Both branches are exercised
// against the writer itself (in-package, no handler_test fixtures): the
// budget branch is the wire-reachable one CodeRabbit's review asked to
// prove; the encoding branch is a DEFENSIVE branch — every production
// payload is a plain struct whose json.Marshal cannot fail — pinned here so
// the fallback shape cannot regress unnoticed.
var _ = Describe("console kit projection writer fallbacks (#2825 D3)", func() {
	DescribeTable("the fail-safe 503 fallback body carries the request id",
		func(value any, budget int64) {
			recorder := httptest.NewRecorder()
			state := writeConsoleProjectionJSON(consoleProjectionJSONParams{
				logger: logr.Discard(), w: recorder, status: http.StatusOK,
				value: value, state: inventory.StateSuccess,
				budget: budget, label: "kit", requestID: "req-2825-kit",
			})

			Expect(state).To(Equal(inventory.StateUnavailable), "a rejected write must downgrade the reported state")
			Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
			Expect(recorder.Header().Get("Content-Type")).To(Equal("application/json"))
			Expect(recorder.Body.String()).To(ContainSubstring(`"state":"unavailable"`))
			Expect(recorder.Body.String()).To(ContainSubstring(`"request_id":"req-2825-kit"`), "the fallback body must carry the request id (AU-3)")
			Expect(recorder.Body.String()).To(ContainSubstring(`"message":"Console projection unavailable"`))
		},
		Entry("UT-AF-2825-KIT-001 [BR-API-021, AU-3]: a serialized body over the budget is rejected before the first write", "12345", int64(4)),
		Entry("UT-AF-2825-KIT-002 [BR-API-021, AU-3]: an unmarshalable value fails safe with the same correlated envelope (defensive branch)", struct{ F func() }{}, int64(1<<20)),
	)
})
