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

package fleet

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// E2E-AF-2750: Console fleet-registry cluster read contract (DD-AF-020,
// BR-API-021, Issue #2750). Proves the live journey the kubernaut-console
// Clusters screen (kubernaut-console#112) consumes: the real AF binary,
// authenticated as the Keycloak sre-user, reading the real fleet cluster
// registry through GET /api/v1/console/clusters.
//
// Authority: Issue #2750, DD-AF-020
// FedRAMP: AC-4 (fleet-only information flow), AC-6 (scoped capability),
// AU-3 (typed audit attribution), SI-10 (input validation)
// SOC2: CC7.2
//
// Prerequisite: the harness-owned console cluster-reader capabilities are
// bound to the sre group (infrastructure.BindConsoleClusterReaderRBAC via
// make bind-fleet-af-rbac), mirroring the persona-role qualification model
// (#2702) while the operator-rendered console-reader bundle does not yet
// carry the #2750 capability names.

type consoleClusterRecord struct {
	ClusterID      string   `json:"cluster_id"`
	Classification *string  `json:"classification"`
	MissingFields  []string `json:"missing_fields"`
}

type consoleClusterListPage struct {
	State        string                 `json:"state"`
	Source       string                 `json:"source"`
	ObservedAt   string                 `json:"observed_at"`
	Freshness    map[string]string      `json:"freshness"`
	Completeness string                 `json:"completeness"`
	Topology     string                 `json:"topology"`
	Items        []consoleClusterRecord `json:"items"`
}

type consoleClusterDetail struct {
	State   string               `json:"state"`
	Source  string               `json:"source"`
	Cluster consoleClusterRecord `json:"cluster"`
}

type consoleStateEnvelope struct {
	State   string `json:"state"`
	Message string `json:"message"`
}

// consoleClusterGet performs one authenticated Console cluster read against
// the live AF. A nil token performs the unauthenticated probe. The response
// body is fully read and closed before returning.
func consoleClusterGet(path string, token string) (int, http.Header, []byte) {
	req, err := http.NewRequest(http.MethodGet, afBaseURL+path, http.NoBody)
	Expect(err).NotTo(HaveOccurred())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := afHTTPClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
	body, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	return resp.StatusCode, resp.Header, body
}

// waitForConsoleClusterList polls the list read until the fleet registry is
// ready (a not-ready registry fails closed 503; that is a distinct, tested
// state, not a retry of this journey's success assertion).
func waitForConsoleClusterList(token string) consoleClusterListPage {
	deadline := time.Now().Add(2 * time.Minute)
	var lastBody []byte
	for time.Now().Before(deadline) {
		status, _, body := consoleClusterGet("/api/v1/console/clusters", token)
		lastBody = body
		if status == http.StatusOK {
			var page consoleClusterListPage
			Expect(json.Unmarshal(body, &page)).To(Succeed())
			return page
		}
		time.Sleep(3 * time.Second)
	}
	Fail("Console cluster list never became ready; last body: " + string(lastBody))
	return consoleClusterListPage{}
}

var _ = Describe("E2E-AF-2750 [AC-4, AC-6, AU-3, SI-10, CC7.2]: Console fleet-registry cluster read contract (BR-API-021)", Label("fleet"), func() {
	It("E2E-AF-2750-001: serves the permission-scoped registry identity/classification projection to an authorized console user", func() {
		token := getAFA2AToken()

		page := waitForConsoleClusterList(token)

		By("Returning complete provenance the console renders verbatim")
		Expect(page.State).To(Equal("success"))
		Expect(page.Source).To(Equal("fleet-cluster-registry"))
		Expect(page.Topology).To(Equal("fleet"))
		Expect(page.Completeness).To(Equal("complete"))
		Expect(page.Freshness).To(HaveKeyWithValue("state", "fresh"))
		Expect(page.ObservedAt).NotTo(BeEmpty())

		By("Projecting registered cluster identities only — no endpoints, prefixes or raw labels")
		// Scan the raw response body (before any typed decoding can drop
		// fields) for internal registry values the contract forbids.
		_, _, rawBody := consoleClusterGet("/api/v1/console/clusters", token)
		raw := string(rawBody)
		Expect(raw).NotTo(ContainSubstring("svc.cluster.local"), "internal endpoints must never be exposed")
		Expect(raw).NotTo(ContainSubstring("mcp_endpoint"), "endpoint fields must never be exposed")
		Expect(raw).NotTo(ContainSubstring("tool_prefix"), "tool prefix fields must never be exposed")
		Expect(raw).NotTo(ContainSubstring("registration_uid"), "registration UIDs must never be exposed")

		Expect(page.Items).NotTo(BeEmpty())
		ids := make([]string, 0, len(page.Items))
		for _, record := range page.Items {
			ids = append(ids, record.ClusterID)
			Expect(record.MissingFields).NotTo(BeEmpty(), "every record must surface missing fields explicitly")
		}
		Expect(ids).To(ContainElement("prod-east"), "the registered prod-east cluster must be projected")
		Expect(ids).To(ContainElement("prod-west"), "the registered prod-west cluster must be projected")

		By("Surfacing an absent classification explicitly, never coerced")
		var unclassified *consoleClusterRecord
		for i, record := range page.Items {
			if record.Classification == nil {
				unclassified = &page.Items[i]
				break
			}
		}
		Expect(unclassified).NotTo(BeNil(), "prod-east/prod-west carry no environment label, so at least one record must be explicitly unclassified")
		Expect(unclassified.MissingFields).To(ContainElement("classification"))
	})

	It("E2E-AF-2750-002: serves the exact detail record with explicitly-unassessed operational metadata", func() {
		token := getAFA2AToken()
		page := waitForConsoleClusterList(token)
		Expect(page.Items).NotTo(BeEmpty())
		// The registry's iteration order is not deterministic, so the test
		// must hold for any first record — classified or explicitly
		// unclassified.
		target := page.Items[0].ClusterID

		status, _, body := consoleClusterGet("/api/v1/console/clusters/"+target, token)
		Expect(status).To(Equal(http.StatusOK))
		var detail consoleClusterDetail
		Expect(json.Unmarshal(body, &detail)).To(Succeed())
		Expect(detail.State).To(Equal("success"))
		Expect(detail.Source).To(Equal("fleet-cluster-registry"))
		Expect(detail.Cluster.ClusterID).To(Equal(target))
		Expect(detail.Cluster.MissingFields).To(ContainElements("provider", "kubernetes_version", "node_count", "last_seen", "health"))
		if detail.Cluster.Classification == nil {
			Expect(detail.Cluster.MissingFields).To(ContainElement("classification"), "an unclassified record must list classification as missing")
		}
	})

	It("E2E-AF-2750-003: fails a detail read closed for an unknown reference with no fallback record", func() {
		token := getAFA2AToken()
		waitForConsoleClusterList(token)

		status, _, body := consoleClusterGet("/api/v1/console/clusters/no-such-cluster-2750", token)
		Expect(status).To(Equal(http.StatusNotFound))
		var envelope consoleStateEnvelope
		Expect(json.Unmarshal(body, &envelope)).To(Succeed())
		Expect(envelope.State).To(Equal("not_found"))
		Expect(string(body)).NotTo(ContainSubstring("prod-east"), "an unknown reference must not leak a real record")
	})

	It("E2E-AF-2750-004: rejects an unauthenticated read before any projection", func() {
		status, _, _ := consoleClusterGet("/api/v1/console/clusters", "")
		Expect(status).To(Equal(http.StatusUnauthorized))
	})

	It("E2E-AF-2750-005 [SI-10]: rejects query parameters on the parameterless list read", func() {
		token := getAFA2AToken()
		status, header, _ := consoleClusterGet("/api/v1/console/clusters?cluster_id=prod-east", token)
		Expect(status).To(Equal(http.StatusBadRequest))
		Expect(header.Get("Content-Type")).To(ContainSubstring("application/problem+json"))
	})
})
