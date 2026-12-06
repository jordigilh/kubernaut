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

package ds_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
)

// IT-AF-2766-DS-001..004 [BR-API-021]: the per-correlation DS
// effectiveness seam (#2766) pins the generated client's wire behavior
// against a real HTTP server — a 200 maps the nullable score and status, a
// 404 is an explicit absence (nil, nil, never an error), and any other
// failure surfaces as an error so the Console verification read can
// degrade honestly. This test exists because the 404-as-absence branch
// depends on the ogen client's non-convenient-errors mode; regenerating
// the client with different error semantics must break here rather than
// silently coercing absent DS data into runtime failures (review round 1,
// finding 2).
var _ = Describe("IT-AF-2766-DS: GetCorrelationEffectiveness wire behavior", func() {
	newClient := func(handler http.HandlerFunc) *ds.OgenClient {
		server := httptest.NewServer(handler)
		DeferCleanup(server.Close)
		client, err := ds.NewOgenClient(ds.OgenClientConfig{
			BaseURL: server.URL,
			Logger:  logr.Discard(),
		})
		Expect(err).NotTo(HaveOccurred())
		return client
	}

	It("IT-AF-2766-DS-001 [BR-API-021]: maps a 200 report with a nullable score and status, scoped by namespace", func() {
		var gotQuery string
		client := newClient(func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"correlation_id": "rr-alpha",
				"score": 0.85,
				"components": {
					"health_assessed": true, "health_score": 1.0,
					"alert_assessed": true, "alert_score": 1.0,
					"metrics_assessed": true, "metrics_score": 0.6
				},
				"assessment_status": "Full",
				"computed_at": "2026-12-03T09:30:00Z"
			}`))
		})

		report, err := client.GetCorrelationEffectiveness(context.Background(), "rr-alpha", "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())
		Expect(report).NotTo(BeNil())
		Expect(*report.Score).To(Equal(0.85))
		Expect(report.AssessmentStatus).To(Equal("Full"))
		Expect(report.ComputedAt).NotTo(BeNil())
		Expect(report.ComputedAt.UTC().Year()).To(Equal(2026))
		// The namespace scope must reach the DS as a query parameter so a
		// same-name request in another namespace cannot pollute the score
		// (#2766).
		Expect(gotQuery).To(ContainSubstring("namespace=kubernaut-system"))

		By("An empty namespace keeps the unfiltered (legacy) query")
		_, err = client.GetCorrelationEffectiveness(context.Background(), "rr-alpha", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gotQuery).NotTo(ContainSubstring("namespace="))
	})

	It("IT-AF-2766-DS-002 [BR-API-021]: a DS 404 is an explicit absence, never an error", func() {
		client := newClient(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"about:blank","title":"Not Found","status":404,"detail":"no effectiveness data"}`))
		})
		report, err := client.GetCorrelationEffectiveness(context.Background(), "rr-gone", "")
		Expect(err).NotTo(HaveOccurred(), "a DS 404 must surface as an explicit absence, not a runtime failure")
		Expect(report).To(BeNil())
	})

	It("IT-AF-2766-DS-004 [BR-API-021]: a 200 with a null score maps to a nil score", func() {
		client := newClient(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"correlation_id": "rr-alpha",
				"score": null,
				"components": {},
				"assessment_status": "no_data",
				"computed_at": "2026-12-03T09:30:00Z"
			}`))
		})

		report, err := client.GetCorrelationEffectiveness(context.Background(), "rr-alpha", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(report).NotTo(BeNil())
		Expect(report.Score).To(BeNil(), "a null DS score must stay null, never a coerced zero")
		Expect(report.AssessmentStatus).To(Equal("no_data"))
	})

	It("IT-AF-2766-DS-003 [BR-API-021]: a DS server failure surfaces as an error", func() {
		client := newClient(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"type":"https://kubernaut.ai/problems/effectiveness/query-error","title":"Internal Server Error","status":500}`))
		})

		report, err := client.GetCorrelationEffectiveness(context.Background(), "rr-alpha", "")
		Expect(err).To(HaveOccurred(), "a runtime DS failure must surface as an error so the read degrades to partial")
		Expect(report).To(BeNil())
	})
})
