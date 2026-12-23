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

// Unit tests for the DS execution-history client's error discrimination
// (Issue #2833 CR remediation lane F2).
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0 / BR-API-021 (FedRAMP SI-10: caller-input
//     rejections stay 400s end-to-end, never masquerade as backend
//     failures)
//
// Test Plan scenario matrix (UT-AF-2833-*):
//
//	UT-AF-2833-024 a DS 400 caller-input rejection maps to the invalid-query sentinel; 5xx stays an ordinary error [CR F2]
package ds_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
)

var _ = Describe("BR-AUDIT-005/SI-10: DS execution-history client error discrimination (#2833 CR lane F2)", func() {
	newHistoryClient := func(status int, body string) *ds.OgenClient {
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		})
		srv := httptest.NewServer(mux)
		DeferCleanup(srv.Close)
		client, err := ds.NewOgenClient(ds.OgenClientConfig{
			BaseURL: srv.URL, Timeout: 5 * time.Second,
		})
		Expect(err).NotTo(HaveOccurred())
		return client
	}

	It("UT-AF-2833-024 [BR-AUDIT-005, SI-10, CR-F2]: a DS 400 caller-input rejection maps to the invalid-query sentinel; a server failure stays an ordinary error", func() {
		By("DS answers 400 problem+json (bad cursor syntax / window inversion)")
		client := newHistoryClient(http.StatusBadRequest,
			`{"type":"about:blank","title":"Invalid Parameter","status":400,"detail":"cursor is not valid base64url"}`)
		_, err := client.ListExecutionHistory(context.Background(), ds.ExecutionHistoryQuery{
			CorrelationID: "rr-alpha", Cursor: "not-a-server-cursor",
		})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ds.ErrInvalidExecutionHistoryQuery)).To(BeTrue(),
			"the Console seam must map a caller-input rejection to RFC 7807 400, not unavailable")

		By("DS answers 503 (transport/server failure) — the caller is not at fault")
		server := newHistoryClient(http.StatusServiceUnavailable,
			`{"type":"about:blank","title":"Service Unavailable","status":503,"detail":"upstream down"}`)
		_, err = server.ListExecutionHistory(context.Background(), ds.ExecutionHistoryQuery{})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ds.ErrInvalidExecutionHistoryQuery)).To(BeFalse(),
			"server failures must stay unavailable-class errors")
	})
})
