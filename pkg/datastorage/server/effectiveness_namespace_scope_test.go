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

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/alicebob/miniredis/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/redis/go-redis/v9"

	"github.com/jordigilh/kubernaut/pkg/datastorage/dlq"
	dsmetrics "github.com/jordigilh/kubernaut/pkg/datastorage/metrics"
	"github.com/jordigilh/kubernaut/pkg/datastorage/repository"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
)

// ========================================
// CHARACTERIZATION TESTS: (*Server).queryEffectivenessEvents
// 📋 Business Requirement: BR-EM-001..BR-EM-004 (effectiveness scoring)
// 📋 Issue: #2766 — the optional namespace scope
//
// These tests pin the SQL shape of the effectiveness event query: with a
// namespace supplied, the query filters `AND namespace = $2` so a
// same-name remediation request in another namespace cannot pollute the
// score; without one, the historical cross-namespace query is preserved
// for existing callers. sqlmock regexp-matches the statement like
// remediation_history_repository_test.go.
// ========================================
var _ = Describe("(*Server).queryEffectivenessEvents namespace scope (#2766)", func() {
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

	It("UT-DS-2766-001 [BR-EM-001, #2766]: a supplied namespace filters the event query by namespace", func() {
		mock.ExpectQuery(`SELECT event_type, event_data FROM audit_events`).
			WithArgs("rr-demo", "kubernaut-system", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"event_type", "event_data"})).
			RowsWillBeClosed()

		_, err := srv.queryEffectivenessEvents(context.Background(), "rr-demo", "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.ExpectationsWereMet()).To(Succeed(), "the namespace must reach the SQL as a filter argument")
	})

	It("UT-DS-2766-002 [BR-EM-001, #2766]: an absent namespace keeps the historical unfiltered query", func() {
		mock.ExpectQuery(`SELECT event_type, event_data FROM audit_events`).
			WithArgs("rr-demo", sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"event_type", "event_data"})).
			RowsWillBeClosed()

		_, err := srv.queryEffectivenessEvents(context.Background(), "rr-demo", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.ExpectationsWereMet()).To(Succeed(), "no namespace argument may be added when none is supplied")
	})
})
