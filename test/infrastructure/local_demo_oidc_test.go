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
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeKeycloakExec records script invocations and answers them from a
// scripted table, standing in for kubectl-exec into the Keycloak pod.
type fakeKeycloakExec struct {
	responses []fakeExecResponse
	calls     []string
}

type fakeExecResponse struct {
	match   string
	stdout  string
	execErr bool
}

func (f *fakeKeycloakExec) exec(ctx context.Context, kubeconfigPath, script string, writer io.Writer) (string, error) {
	f.calls = append(f.calls, script)
	for _, r := range f.responses {
		if strings.Contains(script, r.match) {
			if r.execErr {
				return "", errFakeExecFailure
			}
			return r.stdout, nil
		}
	}
	return "", nil
}

// asExecFunc adapts the fake to the keycloakExecFunc signature.
func (f *fakeKeycloakExec) asExecFunc() keycloakExecFunc { return f.exec }


var errFakeExecFailure = &fakeExecError{}

type fakeExecError struct{}

func (*fakeExecError) Error() string { return "fake exec failure" }

// realmFixture parses test/infrastructure/keycloak-realm-demo.json.
func realmFixture() map[string]any {
	data, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "keycloak-realm-demo.json")) //nolint:gosec // G304: known project path
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	var realm map[string]any
	ExpectWithOffset(1, json.Unmarshal(data, &realm)).To(Succeed())
	return realm
}

func realmClient(realm map[string]any, clientID string) map[string]any {
	clients, ok := realm["clients"].([]any)
	ExpectWithOffset(1, ok).To(BeTrue(), "realm fixture must have a clients array")
	for _, c := range clients {
		client, ok := c.(map[string]any)
		ExpectWithOffset(1, ok).To(BeTrue())
		if client["clientId"] == clientID {
			return client
		}
	}
	Fail("realm fixture has no client " + clientID)
	return nil
}

var _ = Describe("Local demo apiserver OIDC", func() {
	It("UT-INFRA-DEMO-OIDC-001 [BR-PLATFORM-014]: local patch config equals the fleet OIDC contract", func() {
		cfg := keycloakK8sAPIOIDCPatchConfig()
		Expect(cfg.IssuerURL).To(Equal("https://keycloak:8443/realms/kubernaut-demo"))
		Expect(cfg.ClientID).To(Equal("k8s-api"))
		Expect(cfg.UsernameClaim).To(Equal("preferred_username"))
		Expect(cfg.UsernamePrefix).To(Equal("keycloak:"))
		Expect(cfg.GroupsClaim).To(BeEmpty())
		Expect(cfg.GroupsPrefix).To(BeEmpty())
	})

	It("UT-INFRA-DEMO-OIDC-002 [BR-PLATFORM-014]: apifrontend tokens carry the k8s-api audience scope", func() {
		realm := realmFixture()
		client := realmClient(realm, "kubernaut-apifrontend")
		scopes, ok := client["defaultClientScopes"].([]any)
		Expect(ok).To(BeTrue(), "kubernaut-apifrontend must declare defaultClientScopes")
		Expect(scopes).To(ContainElement("k8s-api-audience"),
			"password-grant tokens must include aud k8s-api for the local apiserver OIDC authenticator")
	})

	It("UT-INFRA-DEMO-OIDC-003 [BR-PLATFORM-014]: audience reconcile is check-then-add and no-ops when present", func() {
		// Link already present: only auth + client lookup + scope-list GET run; no POST.
		present := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "abc-client-uuid"},
			{match: "default-client-scopes", stdout: `["profile","k8s-api-audience"]`},
		}}
		Expect(ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", present.asExecFunc())).To(Succeed())
		Expect(present.calls).To(HaveLen(3))
		for _, call := range present.calls {
			Expect(call).NotTo(ContainSubstring("update clients"), "existing link must not be re-POSTed")
		}

		// Link missing: the scope is attached via update only after the list GET proves absence.
		missing := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "abc-client-uuid"},
			{match: "-q name=k8s-api-audience", stdout: "scope-uuid"},
			{match: "default-client-scopes", stdout: `["profile"]`},
		}}
		Expect(ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", missing.asExecFunc())).To(Succeed())
		Expect(strings.Join(missing.calls, "\n")).To(ContainSubstring("update clients/abc-client-uuid/default-client-scopes/scope-uuid"))

		// Empty UUID answers must fail the setup, not silently skip.
		badUUID := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "  "},
		}}
		err := ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", badUUID.asExecFunc())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("kubernaut-apifrontend"))
	})

	It("UT-INFRA-DEMO-OIDC-004 [BR-PLATFORM-014]: kcadm scripts authenticate via bootstrap admin env and the demo realm", func() {
		auth := kcadmAuthScript()
		Expect(auth).To(ContainSubstring("KC_BOOTSTRAP_ADMIN_USERNAME"))
		Expect(auth).To(ContainSubstring("KC_BOOTSTRAP_ADMIN_PASSWORD"))
		Expect(auth).To(ContainSubstring("--realm master"))
		Expect(auth).NotTo(ContainSubstring("admin\""), "credentials must come from the deployment env, not literals")

		lookup := kcadmLookupClientScript("kubernaut-apifrontend")
		Expect(lookup).To(ContainSubstring("-r kubernaut-demo"))
	})

	It("UT-INFRA-DEMO-OIDC-005 [BR-PLATFORM-014]: local demo patches the apiserver after OIDC infrastructure is ready", func() {
		source, err := os.ReadFile(filepath.Join(getProjectRoot(), "hack", "setup-demo-infra", "main.go"))
		Expect(err).NotTo(HaveOccurred())
		text := string(source)
		oidcIndex := strings.Index(text, "infrastructure.SetupOIDCInfrastructure(")
		patchIndex := strings.Index(text, "infrastructure.PatchLocalDemoAPIServerForOIDC(")
		monitoringIndex := strings.Index(text, "infrastructure.SetupDemoMonitoringInfrastructure(")
		Expect(oidcIndex).To(BeNumerically(">=", 0), "local demo must configure OIDC infrastructure")
		Expect(patchIndex).To(BeNumerically(">=", 0), "local demo must patch the apiserver for OIDC")
		Expect(monitoringIndex).To(BeNumerically(">=", 0))
		Expect(patchIndex).To(BeNumerically(">", oidcIndex), "apiserver patch requires Keycloak ready first")
		Expect(patchIndex).To(BeNumerically("<", monitoringIndex), "monitoring setup must not race the apiserver restart")
	})
})
