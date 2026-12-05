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

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/redis/go-redis/v9"

	"github.com/jordigilh/kubernaut/pkg/datastorage/dlq"
	dsmetrics "github.com/jordigilh/kubernaut/pkg/datastorage/metrics"
	"github.com/jordigilh/kubernaut/pkg/datastorage/repository"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
)

// ========================================
// CHARACTERIZATION TESTS: effectiveness event query namespace scope
// 📋 Business Requirement: BR-EM-001..BR-EM-004 (effectiveness scoring)
// 📋 Issue: #2766 — the optional namespace scope
//
// These tests pin the SQL of the effectiveness event query with ANCHORED
// full-statement patterns (so the namespace predicate itself is asserted,
// present or absent) and prove the cross-namespace regression end to end:
// a scoped query over a same-name request whose events live in ANOTHER
// namespace returns no rows, and the handler answers 404 — the local
// execution gets no score.
// ========================================
var _ = Describe("effectiveness event query namespace scope (#2766)", func() {
	var (
		mockDB      *sql.DB
		mock        sqlmock.Sqlmock
		srv         *Server
		miniRedis   *miniredis.Miniredis
		redisClient *redis.Client
	)

	BeforeEach(func() {
		var err error
		mockDB, mock, err = sqlmock.New()
		Expect(err).ToNot(HaveOccurred())

		logger := kubelog.NewLogger(kubelog.DefaultOptions())

		miniRedis = miniredis.RunT(GinkgoT())
		redisClient = redis.NewClient(&redis.Options{Addr: miniRedis.Addr()})
		dlqClient, dlqErr := dlq.NewClient(redisClient, logger, 1000)
		Expect(dlqErr).ToNot(HaveOccurred())

		srv = &Server{
			logger:          logger,
			db:              mockDB,
			auditEventsRepo: repository.NewAuditEventsRepository(mockDB, logger),
			dlqClient:       dlqClient,
			metrics:         dsmetrics.NewMetrics("", ""),
			maxBatchSize:    500,
		}
	})

	AfterEach(func() {
		_ = mockDB.Close()
		_ = redisClient.Close()
		miniRedis.Close()
	})

	// scopedEffectivenessSQL matches the complete scoped statement: the
	// namespace predicate is part of the anchored pattern, so its presence
	// (and position) is asserted, not just the query prefix.
	scopedEffectivenessSQL := `SELECT event_type, event_data FROM audit_events\s+` +
		`WHERE correlation_id = \$1\s+` +
		`AND event_category = 'effectiveness' AND namespace = \$2\s+` +
		`ORDER BY event_timestamp ASC, event_id ASC\s+` +
		`LIMIT \$3`

	// unscopedEffectivenessSQL matches the complete legacy statement: the
	// category predicate is directly followed by ORDER BY, proving NO
	// namespace predicate is present.
	unscopedEffectivenessSQL := `SELECT event_type, event_data FROM audit_events\s+` +
		`WHERE correlation_id = \$1\s+` +
		`AND event_category = 'effectiveness'\s+` +
		`ORDER BY event_timestamp ASC, event_id ASC\s+` +
		`LIMIT \$2`

	It("UT-DS-2766-001 [BR-EM-001, #2766]: a supplied namespace adds the namespace predicate to the SQL", func() {
		mock.ExpectQuery(scopedEffectivenessSQL).
			WithArgs("rr-demo", "kubernaut-system", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"event_type", "event_data"})).
			RowsWillBeClosed()

		_, err := srv.queryEffectivenessEvents(context.Background(), "rr-demo", "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.ExpectationsWereMet()).To(Succeed(), "the scoped statement must carry AND namespace = $2 with the namespace as its argument")
	})

	It("UT-DS-2766-002 [BR-EM-001, #2766]: an absent namespace keeps the historical statement with no namespace predicate", func() {
		mock.ExpectQuery(unscopedEffectivenessSQL).
			WithArgs("rr-demo", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"event_type", "event_data"})).
			RowsWillBeClosed()

		_, err := srv.queryEffectivenessEvents(context.Background(), "rr-demo", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.ExpectationsWereMet()).To(Succeed(), "the unscoped statement must not carry any namespace predicate")
	})

	It("UT-DS-2766-003 [BR-EM-001, #2766]: a same-name request whose events live in another namespace yields no score (404)", func() {
		// The cross-namespace regression (CodeRabbit #2776): rr-demo exists
		// in two namespaces and only the OTHER namespace's request has
		// effectiveness events. The scoped query (namespace = the LOCAL
		// request's namespace) matches no rows, and the handler answers
		// 404 — the local execution gets no effectiveness score.
		mock.ExpectQuery(scopedEffectivenessSQL).
			WithArgs("rr-demo", "kubernaut-system", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"event_type", "event_data"})).
			RowsWillBeClosed()

		// Route through chi so the correlation_id path parameter is
		// populated exactly as the production router does.
		router := chi.NewMux()
		router.Get("/api/v1/effectiveness/{correlation_id}", srv.handleGetEffectivenessScore)

		request := httptest.NewRequest(http.MethodGet, "/api/v1/effectiveness/rr-demo?namespace=kubernaut-system", http.NoBody)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)

		Expect(recorder.Code).To(Equal(http.StatusNotFound), "no events in the local namespace means no score for the local execution")
		var problem map[string]interface{}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &problem)).To(Succeed())
		Expect(problem).To(HaveKeyWithValue("status", float64(http.StatusNotFound)))
	})
})
