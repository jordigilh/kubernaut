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

package handler_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
)

// IT-AF-2750-007: the served Console cluster projections satisfy the
// versioned OpenAPI schemas (Issue #2750, BR-API-021, FedRAMP SI-10). The
// spec is the single source of truth for the kubernaut-console adapter
// (kubernaut-console#112), so every servable response body — success,
// fail-closed state envelope, and problem+json — is validated against the
// committed schema, and undocumented fields are proven to be rejected.
var _ = Describe("IT-AF-2750-007: Console cluster read OpenAPI contract", func() {
	// undocumentedFieldValue keeps the repeated injected-field literal from
	// tripping goconst in the handler test package.
	const undocumentedFieldValue = "leaked"

	newClusterHandler := func(source *clusterRegistryStub) http.Handler {
		return clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: true}, source, &clusterAuditRecorder{}))
	}

	clusterSource := func() *clusterRegistryStub {
		return &clusterRegistryStub{ready: true, clusters: []registry.ClusterInfo{
			{ID: "prod-east", Labels: map[string]string{"environment": "production"}},
			{ID: "prod-west"},
		}}
	}

	It("serves a list page satisfying the ConsoleClusterListPage schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/clusters", "application/json", http.StatusOK)

		response := clusterGet(newClusterHandler(clusterSource()), "/api/v1/console/clusters")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("source", "fleet-cluster-registry"))
		Expect(body).To(HaveKeyWithValue("topology", "fleet"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served list must match the documented schema")

		// The projection is allowlisted (`additionalProperties: false`): a
		// field the contract does not declare is a violation, not an
		// extension.
		body["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("serves a detail record satisfying the ConsoleClusterDetail schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/clusters/{clusterID}", "application/json", http.StatusOK)

		response := clusterGet(newClusterHandler(clusterSource()), "/api/v1/console/clusters/prod-east")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		clusterRecord, ok := body["cluster"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(clusterRecord).To(HaveKeyWithValue("classification", "production"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served detail must match the documented schema")

		clusterRecord["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("serves schema-valid fail-closed state envelopes for forbidden, not_found and unavailable outcomes", func() {
		doc := loadConsoleOpenAPI()
		forbiddenSchema := consoleResponseSchema(doc, "/api/v1/console/clusters/{clusterID}", "application/json", http.StatusForbidden)
		notFoundSchema := consoleResponseSchema(doc, "/api/v1/console/clusters/{clusterID}", "application/json", http.StatusNotFound)
		unavailableSchema := consoleResponseSchema(doc, "/api/v1/console/clusters", "application/json", http.StatusServiceUnavailable)

		forbidden := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: false}, clusterSource(), &clusterAuditRecorder{})), "/api/v1/console/clusters/prod-east")
		Expect(forbidden.Code).To(Equal(http.StatusForbidden))
		forbiddenBody := decodeConsoleBody(forbidden)
		Expect(forbiddenBody).To(HaveKeyWithValue("state", "forbidden"))
		Expect(forbiddenSchema.VisitJSON(forbiddenBody)).To(Succeed(), "the forbidden envelope must match the documented schema")

		notFound := clusterGet(newClusterHandler(clusterSource()), "/api/v1/console/clusters/no-such-cluster")
		Expect(notFound.Code).To(Equal(http.StatusNotFound))
		notFoundBody := decodeConsoleBody(notFound)
		Expect(notFoundBody).To(HaveKeyWithValue("state", "not_found"))
		Expect(notFoundSchema.VisitJSON(notFoundBody)).To(Succeed(), "the not_found envelope must match the documented schema")

		unwired := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: true}, nil, &clusterAuditRecorder{})), "/api/v1/console/clusters")
		Expect(unwired.Code).To(Equal(http.StatusServiceUnavailable))
		unavailableBody := decodeConsoleBody(unwired)
		Expect(unavailableBody).To(HaveKeyWithValue("state", "unavailable"))
		Expect(unavailableSchema.VisitJSON(unavailableBody)).To(Succeed(), "the unavailable envelope must match the documented schema")
	})

	It("IT-AF-2792-001 [#2792, BR-API-021, AC-4, SI-10]: serves a fleet cluster named local as an ordinary fleet cluster on the exact cluster read", func() {
		// DD-AF-022 v2: the hub is the empty identity, so a gateway CRD
		// legitimately named "local" is an ordinary fleet cluster — its exact
		// read returns its record, with no hub aliasing and no reservation.
		colliding := &clusterRegistryStub{ready: true, clusters: []registry.ClusterInfo{
			{ID: "local", RegistrationUID: "uid-local"},
		}}
		response := clusterGet(newClusterHandler(colliding), "/api/v1/console/clusters/local")
		Expect(response.Code).To(Equal(http.StatusOK))
		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		clusterRecord, ok := body["cluster"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(clusterRecord).To(HaveKeyWithValue("cluster_id", "local"))
	})

	It("serves a schema-valid problem+json envelope for the parameterless list's 400", func() {
		doc := loadConsoleOpenAPI()
		problemSchema := consoleResponseSchema(doc, "/api/v1/console/clusters", "application/problem+json", http.StatusBadRequest)

		response := clusterGet(newClusterHandler(clusterSource()), "/api/v1/console/clusters?cluster_id=prod-east")
		Expect(response.Code).To(Equal(http.StatusBadRequest))
		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("type", "about:blank"))
		Expect(body).To(HaveKeyWithValue("title", "Invalid request"))
		Expect(problemSchema.VisitJSON(body)).To(Succeed(), "the 400 problem envelope must match the documented schema")

		body["undocumented_field"] = undocumentedFieldValue
		Expect(problemSchema.VisitJSON(body)).NotTo(Succeed())
	})

	It("documents the fail-closed statuses for both cluster operations", func() {
		doc := loadConsoleOpenAPI()
		for _, path := range []string{"/api/v1/console/clusters", "/api/v1/console/clusters/{clusterID}"} {
			item := doc.Paths.Find(path)
			Expect(item).NotTo(BeNil(), "path %s must be declared", path)
			Expect(item.Get).NotTo(BeNil())
			Expect(item.Get.Responses.Status(http.StatusForbidden)).NotTo(BeNil(), "403 must be documented for %s", path)
			Expect(item.Get.Responses.Status(http.StatusServiceUnavailable)).NotTo(BeNil(), "503 must be documented for %s", path)
		}
		detail := doc.Paths.Find("/api/v1/console/clusters/{clusterID}")
		Expect(detail.Get.Responses.Status(http.StatusNotFound)).NotTo(BeNil(), "the detail operation must document the fail-closed 404")
	})
})
