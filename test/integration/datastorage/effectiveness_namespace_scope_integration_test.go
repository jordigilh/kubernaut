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

package datastorage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	dsconfig "github.com/jordigilh/kubernaut/pkg/datastorage/config"
	"github.com/jordigilh/kubernaut/pkg/datastorage/repository"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server"
	"github.com/jordigilh/kubernaut/pkg/shared/auth"
)

// ========================================
// IT-DS-2766-004: database-backed cross-namespace effectiveness regression
// 📋 Issue: #2766 — the optional namespace scope
//
// Stores a REAL effectiveness event for a same-name request whose events
// live in another namespace (audit_events.namespace = payments), then
// exercises the production Handler() over the real PostgreSQL: the
// local-namespace scoped query returns 404 (the local execution gets no
// score) while the control query scoped to the foreign namespace returns
// 200 — proving the namespace predicate alone excludes the foreign event.
// The sqlmock characterization (pkg/datastorage/server/
// effectiveness_namespace_scope_test.go) pins the SQL shape; this test
// pins the behavior against a real database.
// ========================================
var _ = Describe("IT-DS-2766-004: effectiveness namespace scope over a real database (#2766)", func() {
	var ts *httptest.Server

	BeforeEach(func() {
		pgHost := os.Getenv("POSTGRES_HOST")
		if pgHost == "" {
			pgHost = localhost
		}
		pgPort := os.Getenv("POSTGRES_PORT")
		if pgPort == "" {
			pgPort = "15433"
		}
		dbConnStr := fmt.Sprintf(
			"host=%s port=%s user=slm_user password=test_password dbname=action_history sslmode=disable options='-c search_path=public'",
			pgHost, pgPort,
		)

		redisHost := os.Getenv("REDIS_HOST")
		if redisHost == "" {
			redisHost = localhost
		}
		redisPort := os.Getenv("REDIS_PORT")
		if redisPort == "" {
			redisPort = "16379"
		}
		redisAddr := fmt.Sprintf("%s:%s", redisHost, redisPort)

		const testToken = "it-2766-token"
		const testUser = "system:serviceaccount:datastorage-test:it-2766"

		appCfg := &dsconfig.Config{
			Server: dsconfig.ServerConfig{
				SignerCertDir: datastorageIntegrationSigningCertDirOrDie(),
			},
			Database: dsconfig.DatabaseConfig{
				MaxOpenConns:    5,
				MaxIdleConns:    2,
				ConnMaxLifetime: "1m",
				ConnMaxIdleTime: "1m",
			},
		}

		srv, err := server.NewServer(server.ServerDeps{
			DBConnStr:     dbConnStr,
			RedisAddr:     redisAddr,
			RedisPassword: "",
			Logger:        logr.Discard(),
			AppConfig:     appCfg,
			ServerConfig: &server.Config{
				Port:         18097,
				ReadTimeout:  30 * time.Second,
				WriteTimeout: 30 * time.Second,
				TLS:          datastorageIntegrationTLSConfig(),
			},
			DLQMaxLen: 100,
			Authenticator: &auth.MockAuthenticator{
				ValidUsers: map[string]string{
					testToken: testUser,
				},
			},
			Authorizer: &auth.MockAuthorizer{
				AllowedUsers: map[string]bool{
					testUser: true,
				},
			},
			AuthNamespace: "datastorage-test",
		})
		Expect(err).ToNot(HaveOccurred())

		ts = httptest.NewServer(srv.Handler())
	})

	AfterEach(func() {
		if ts != nil {
			ts.Close()
		}
	})

	authedGet := func(url string) *http.Response {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		ExpectWithOffset(1, err).ToNot(HaveOccurred())
		req.Header.Set("Authorization", "Bearer it-2766-token")
		resp, err := http.DefaultClient.Do(req)
		ExpectWithOffset(1, err).ToNot(HaveOccurred())
		return resp
	}

	It("IT-DS-2766-004 [BR-EM-001, #2766]: a same-name request's foreign-namespace events never reach the local execution's score", func() {
		corrID := fmt.Sprintf("rr-2766-ns-%s", uuid.New().String()[:8])
		auditRepo := repository.NewAuditEventsRepository(db.DB, logger)
		// The ONLY stored event for this correlation lives in the payments
		// namespace — the same-name request in another namespace. The
		// event type uses the EM's dotted wire vocabulary
		// (effectiveness.health.assessed): the response builder's appliers
		// key on exactly that type, so the control query must yield a
		// score-bearing report, not just a 200 (CodeRabbit #2776).
		evt := &repository.AuditEvent{
			EventID:           uuid.New(),
			EventType:         "effectiveness.health.assessed",
			Version:           "1.0",
			EventCategory:     "effectiveness",
			EventAction:       "assess",
			EventOutcome:      "success",
			CorrelationID:     corrID,
			ResourceNamespace: "payments",
			ResourceType:      "deployment",
			ResourceID:        "rr-2766-ns-test-deploy",
			ActorID:           "system",
			ActorType:         "service",
			RetentionDays:     30,
			EventData:         map[string]interface{}{"score": 0.9, "assessed": true, "event_type": "effectiveness.health.assessed"},
		}
		_, err := auditRepo.Create(context.Background(), evt)
		Expect(err).ToNot(HaveOccurred(), "the foreign-namespace event must be stored")

		By("The local-namespace scoped query returns 404 — the local execution gets no score")
		local := authedGet(fmt.Sprintf("%s/api/v1/effectiveness/%s?namespace=kubernaut-system", ts.URL, corrID))
		defer local.Body.Close()
		Expect(local.StatusCode).To(Equal(http.StatusNotFound),
			"the payments-namespace event must not aggregate into the kubernaut-system request's score")

		By("The control query scoped to the foreign namespace returns 200 with the score-bearing report")
		control := authedGet(fmt.Sprintf("%s/api/v1/effectiveness/%s?namespace=payments", ts.URL, corrID))
		defer control.Body.Close()
		Expect(control.StatusCode).To(Equal(http.StatusOK),
			"the foreign event exists and is findable under its own namespace scope — the predicate alone excludes it from the local read")
		var report struct {
			Score            *float64               `json:"score"`
			Components       map[string]interface{} `json:"components"`
			AssessmentStatus string                 `json:"assessment_status"`
		}
		Expect(json.NewDecoder(control.Body).Decode(&report)).To(Succeed())
		Expect(report.Score).NotTo(BeNil(), "the control query must yield the stored event's score, not a null-scored report")
		Expect(*report.Score).To(Equal(0.9))
		Expect(report.Components).To(HaveKeyWithValue("health_assessed", true))
	})
})
