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

// Integration tests proving real authentication/authorization through the
// production K8s TokenReview + SubjectAccessReview middleware (Issue #2854).
//
// The rest of this suite historically wired mock auth implementations
// (issue #2854); these specs pin the replacement contract: an
// in-process DataStorage server (production chi router, server_routes.go)
// whose auth seam is the SAME production implementation cmd/datastorage
// builds (auth.NewK8sAuthenticator + auth.NewK8sAuthorizer, DD-AUTH-014)
// backed by a real kube-apiserver (envtest) with real RBAC.
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0: authenticated access to the audit surface
//   - BR-SECURITY-016: security events for rejected requests (FedRAMP AU-2)
//
// Controls:
//   - FedRAMP AC-6: least privilege — deny-by-default via real SAR
//   - SOC2 CC7.2: monitoring of access anomalies (denied-access audit trail)
//   - OWASP ASVS V4.1.1/V4.1.2/V4.1.3 (V4.1–V4.3): endpoint access controls
//
// Test scenario matrix (IT-DS-2854-*):
//
//	IT-DS-2854-010 a real SA token bound to the get/create/update RBAC on
//	               services/data-storage-service passes the production
//	               middleware (positive path, through real TokenReview+SAR)
//	IT-DS-2854-020 a real SA with NO RBAC binding is denied 403 by the real
//	               SAR authorizer (AC-6 deny-by-default, ASVS V4.1.3)
//	IT-DS-2854-030 a garbage bearer token is rejected 401 by the real
//	               TokenReview authenticator (ASVS V4.1.1)
//
// Infrastructure: real PostgreSQL + Redis from suite_test.go, plus the
// per-process envtest kube-apiserver provisioned by
// startDatastorageRealAuthHarness (real_auth_harness_test.go).
package datastorage

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	dsconfig "github.com/jordigilh/kubernaut/pkg/datastorage/config"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server"
	"github.com/jordigilh/kubernaut/pkg/shared/auth"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Suite-level real-auth state (Issue #2854). Populated per parallel process
// by startDatastorageRealAuthHarness in real_auth_harness_test.go: a real
// kube-apiserver (envtest), the production authenticator/authorizer pair
// (auth.NewK8sAuthenticator / auth.NewK8sAuthorizer), an authorized SA
// bearer token, and a denied SA bearer token (real principal, no RBAC
// binding — deny-by-default).
var (
	dsAuthEnv          *envtest.Environment
	suiteAuthenticator auth.Authenticator
	suiteAuthorizer    auth.Authorizer
	// suiteAuthToken is a real TokenRequest bearer token for an SA bound to
	// the suite's get/create/update ClusterRole on services/data-storage-service.
	suiteAuthToken string
	// dsDeniedSAToken is a real TokenRequest bearer token for an SA with NO
	// RBAC binding: TokenReview authenticates it, SAR denies it (AC-6).
	dsDeniedSAToken string
)

// dsAuthNamespace mirrors the AuthNamespace the suite's in-process servers
// pass to the production middleware (SAR namespace for
// services/data-storage-service).
const dsAuthNamespace = "datastorage-test"

var _ = Describe("IT-DS-2854: real K8s authentication/authorization (Issue #2854)",
	Ordered,
	Label("integration", "auth"), func() {
		var ts *httptest.Server
		var srv *server.Server

		BeforeEach(func() {
			GinkgoHelper()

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

			// Issue #2854: the auth seam is the production pair built by
			// cmd/datastorage/main.go's buildK8sAuthDeps — no mocks. RED until
			// startDatastorageRealAuthHarness provisions them.
			var err error
			srv, err = server.NewServer(server.ServerDeps{
				DBConnStr: dbConnStr,
				RedisAddr: fmt.Sprintf("%s:%s", redisHost, redisPort),
				RedisDB:   1,
				Logger:    logger,
				AppConfig: appCfg,
				ServerConfig: &server.Config{
					Port:         18096,
					ReadTimeout:  30 * time.Second,
					WriteTimeout: 30 * time.Second,
					TLS:          datastorageIntegrationTLSConfig(),
				},
				DLQMaxLen:     100,
				Authenticator: suiteAuthenticator,
				Authorizer:    suiteAuthorizer,
				AuthNamespace: dsAuthNamespace,
			})
			Expect(err).ToNot(HaveOccurred(),
				"server construction with real auth deps must succeed (is the real-auth harness provisioned?)")
			ts = httptest.NewServer(srv.Handler())
		})

		AfterEach(func() {
			if ts != nil {
				ts.Close()
			}
			if srv != nil {
				Expect(srv.Shutdown(context.Background())).To(Succeed())
			}
		})

		// doGet exercises the production dispatch path (chi router +
		// registerAPIV1AuthMiddleware base "get" SAR check) with the given
		// bearer token.
		doGet := func(token, path string) *http.Response {
			GinkgoHelper()
			req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			return resp
		}

		It("IT-DS-2854-010 [BR-AUDIT-005, AC-6]: a real SA token bound to the suite RBAC passes the production middleware (TokenReview + SAR)", func() {
			resp := doGet(suiteAuthToken, "/api/v1/audit/events?correlation_id="+uuid.New().String())
			defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
			// The middleware contract under test: real TokenReview accepted
			// the token AND real SAR granted get on services/data-storage-service,
			// and the handler served the query. 200 (including the empty-result
			// shape) is the only acceptable outcome: a 401/403 means the real
			// middleware rejected the principal, and a 500 means a TokenReview/
			// SAR outage or backend failure — none may pass silently.
			Expect(resp.StatusCode).To(Equal(http.StatusOK),
				"authorized real principal must pass the real auth middleware and reach the handler (a 500 would mean a TokenReview/SAR outage or backend failure)")
		})

		It("IT-DS-2854-020 [AC-6, ASVS V4.1.3]: a real SA with no RBAC binding is denied 403 by the real SAR authorizer (deny-by-default)", func() {
			resp := doGet(dsDeniedSAToken, "/api/v1/audit/events?correlation_id="+uuid.New().String())
			defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden),
				"real denied principal must be rejected by the production SAR middleware, not a stub's canned answer")
		})

		It("IT-DS-2854-030 [ASVS V4.1.1, BR-SECURITY-016]: a garbage bearer token is rejected 401 by the real TokenReview authenticator", func() {
			resp := doGet("not-a-real-kubernetes-token", "/api/v1/audit/events?correlation_id="+uuid.New().String())
			defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized),
				"invalid credentials must be rejected by the production TokenReview middleware")
		})
	})
