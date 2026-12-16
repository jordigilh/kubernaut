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

package auth_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"

	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/pkg/shared/auth"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

// securityEventMessage is the message every security_event record is logged under.
const securityEventMessage = "security_event"

type requestIDLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *requestIDLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *requestIDLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Issue #2820 (owner decision Q2, BR-SECURITY-016): security_event records
// log the per-request id as request_id. correlation_id on a log line is the
// RemediationRequest name (DD-METRICS-002 v1.7), and an auth decision runs
// before any RR is known, so these records carry no correlation_id. The
// record is written by a real pkg/log logger, so the spec decodes the bytes
// the production encoder writes, then parses them back with
// ParseSecurityEventRecord the way the test-side consumers do.
var _ = Describe("Auth middleware security_event request_id [Issue #2820, Q2]", func() {
	const (
		testUser  = "system:serviceaccount:kubernaut-system:caller"
		testToken = "secret-bearer-token-value"
	)

	var buf *requestIDLogBuffer

	newMiddleware := func() *auth.Middleware {
		buf = &requestIDLogBuffer{}
		securityLogger := kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
			ServiceName: kubelog.ServiceDataStorage,
			Output:      buf,
		}, zap.NewAtomicLevelAt(zap.InfoLevel))
		return auth.NewMiddleware(
			&auth.MockAuthenticator{ValidUsers: map[string]string{testToken: testUser}},
			&auth.MockAuthorizer{AllowedUsers: map[string]bool{testUser: true}},
			auth.MiddlewareConfig{
				Namespace:           "kubernaut-system",
				Resource:            "services",
				ResourceName:        "data-storage-service",
				Verb:                "create",
				SecurityEventLogger: securityLogger,
			}, logr.Discard())
	}

	// securityEventLine returns the one security_event line, asserting it
	// was emitted before any absence check (§5.3).
	securityEventLine := func() (string, map[string]any) {
		GinkgoHelper()
		var lines []string
		for _, line := range logschema.Lines(buf.String()) {
			if entry, err := logschema.Decode(line); err == nil && entry["message"] == securityEventMessage {
				lines = append(lines, line)
			}
		}
		Expect(lines).To(HaveLen(1), "expected one security_event line, got:\n%s", buf.String())
		entry, err := logschema.Decode(lines[0])
		Expect(err).NotTo(HaveOccurred())
		return lines[0], entry
	}

	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

	It("UT-AUTH-2820-001: the X-Request-ID header is logged as request_id, with no correlation_id key", func() {
		mw := newMiddleware()
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/audit/events", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("X-Request-ID", "req-2820-header")
		mw.Handler(http.HandlerFunc(ok)).ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusOK))

		line, entry := securityEventLine()
		Expect(entry).To(HaveKeyWithValue("request_id", "req-2820-header"))
		Expect(entry).To(HaveKeyWithValue("event_action", "grant"))
		Expect(entry).NotTo(HaveKey("correlation_id"))
		Expect(logschema.CheckLine(line, kubelog.ServiceDataStorage)).To(Succeed())

		record, err := auth.ParseSecurityEventRecord(entry)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.RequestID).To(Equal("req-2820-header"),
			"the test-side parser reads the same key the middleware writes")
	})

	It("UT-AUTH-2820-001: without a header, chi's RequestID is logged as request_id", func() {
		mw := newMiddleware()
		var chiRequestID string
		router := chi.NewRouter()
		router.Use(chimiddleware.RequestID)
		router.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				chiRequestID = chimiddleware.GetReqID(r.Context())
				next.ServeHTTP(w, r)
			})
		})
		router.Handle("/api/v1/audit/events", mw.Handler(http.HandlerFunc(ok)))

		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/audit/events", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		router.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(chiRequestID).NotTo(BeEmpty())

		_, entry := securityEventLine()
		Expect(entry).To(HaveKeyWithValue("request_id", chiRequestID))
		Expect(entry).NotTo(HaveKey("correlation_id"))
		record, err := auth.ParseSecurityEventRecord(entry)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.RequestID).To(Equal(chiRequestID))
	})
})
