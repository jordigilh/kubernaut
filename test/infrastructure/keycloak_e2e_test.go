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

package infrastructure

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Keycloak password grant", func() {
	It("UT-INFRA-FLEET-OIDC-002: requests the Fleet API Frontend user's Keycloak token with direct grant", func() {
		var received url.Values
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			Expect(err).NotTo(HaveOccurred())
			received, err = url.ParseQuery(string(body))
			Expect(err).NotTo(HaveOccurred())
			Expect(r.Header.Get("Content-Type")).To(Equal("application/x-www-form-urlencoded"))
			_, _ = w.Write([]byte(`{"access_token":"keycloak-token"}`))
		}))
		defer server.Close()

		token, err := GetKeycloakPasswordToken(context.Background(), KeycloakUserTokenConfig{
			TokenEndpoint: server.URL,
			ClientID:      "kubernaut-apifrontend",
			ClientSecret:  "e2e-apifrontend-secret",
			Username:      "sre-user",
			Password:      "password",
			Scopes:        []string{"openid", "email", "profile", "groups"},
			HTTPClient:    server.Client(),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(token).To(Equal("keycloak-token"))
		Expect(received.Get("grant_type")).To(Equal("password"))
		Expect(received.Get("client_id")).To(Equal("kubernaut-apifrontend"))
		Expect(received.Get("username")).To(Equal("sre-user"))
		Expect(received.Get("scope")).To(Equal("openid email profile groups"))
	})

	It("UT-INFRA-FLEET-OIDC-003: default Fleet API Frontend config uses Keycloak", func() {
		cfg := DefaultKeycloakAFA2AConfig(30557, "kubeconfig")
		Expect(cfg.TokenEndpoint).To(Equal("https://localhost:30557/realms/kubernaut-demo/protocol/openid-connect/token"))
		Expect(cfg.ClientID).To(Equal("kubernaut-apifrontend"))
		Expect(cfg.ClientSecret).To(Equal("e2e-apifrontend-secret"))
		Expect(strings.Join(cfg.Scopes, " ")).To(Equal("openid email profile groups"))
	})
})

var _ = Describe("Retry-safe API server OIDC configuration", func() {
	It("UT-INFRA-FLEET-OIDC-004: reuses only a complete config with the current issuer ClusterIP and CA", func() {
		cfg := OIDCPatchConfig{
			IssuerURL:      "https://keycloak:8443/realms/kubernaut-demo",
			ClientID:       "k8s-api",
			UsernameClaim:  "preferred_username",
			UsernamePrefix: "keycloak:",
		}
		manifest := `  hostAliases:
  - ip: "10.96.241.125"
    hostnames:
    - "keycloak"
    - --oidc-username-prefix=keycloak:
    - --oidc-username-claim=preferred_username
    - --oidc-client-id=k8s-api
    - --oidc-ca-file=/etc/kubernetes/pki/oidc-ca.crt
    - --oidc-issuer-url=https://keycloak:8443/realms/kubernaut-demo
`

		Expect(apiServerOIDCManifestMatches(manifest, cfg, "keycloak", "10.96.241.125")).To(BeTrue())
		Expect(apiServerOIDCManifestMatches(manifest, cfg, "keycloak", "10.96.241.126")).To(BeFalse())
		cfg.IssuerURL = "https://keycloak:8443/realms/other"
		Expect(apiServerOIDCManifestMatches(manifest, cfg, "keycloak", "10.96.241.125")).To(BeFalse())
	})

	It("UT-INFRA-FLEET-OIDC-006 [BR-PLATFORM-014]: the restart wait requires the groups-claim flag in the running process", func() {
		// Retained-cluster upgrade guard: the pre-restart apiserver already
		// carries oidc-issuer-url and keeps answering readyz, so when cfg
		// requests a groups claim the predicate must require it in the
		// process command line before readiness is accepted. grep -F matches
		// the claim literally (never a BRE pattern); single quotes keep it
		// one shell word.
		base := OIDCPatchConfig{
			IssuerURL:      "https://keycloak:8443/realms/kubernaut-demo",
			ClientID:       "k8s-api",
			UsernameClaim:  "preferred_username",
			UsernamePrefix: "keycloak:",
		}
		// Lanes without a groups claim keep the predicate byte-for-byte.
		Expect(apiServerProcessFlagCheckCommand(base)).To(Equal("pgrep -a kube-apiserver | grep -q oidc-issuer-url"))

		withGroups := base
		withGroups.GroupsClaim = "groups"
		Expect(apiServerProcessFlagCheckCommand(withGroups)).To(Equal("pgrep -a kube-apiserver | grep oidc-issuer-url | grep -qF -- --oidc-groups-claim='groups'"))

		// A claim containing a single quote must not terminate the quoted
		// shell word.
		quoted := base
		quoted.GroupsClaim = "gro'ups"
		Expect(apiServerProcessFlagCheckCommand(quoted)).To(ContainSubstring(`--oidc-groups-claim='gro'\''ups'`))
	})

	It("UT-INFRA-FLEET-OIDC-005 [BR-REL-006]: builds a validated in-cluster API probe", func() {
		command, err := buildInClusterAPIServerProbeCommand(" 10.96.0.1 ")

		Expect(err).NotTo(HaveOccurred())
		Expect(command).To(Equal("exec 3<>/dev/tcp/10.96.0.1/443"))

		_, err = buildInClusterAPIServerProbeCommand("10.96.0.1; touch /tmp/unexpected")
		Expect(err).To(HaveOccurred())
	})
})
