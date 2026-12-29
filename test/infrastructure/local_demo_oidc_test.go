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
	"fmt"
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
	// Unmatched scripts must fail loudly: a silent empty-string answer hides
	// wrong or misnamed kcadm invocations from every assertion.
	return "", fmt.Errorf("unexpected script: %s", script)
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

	It("UT-INFRA-DEMO-OIDC-006 [BR-PLATFORM-014]: local demo patch config maps the groups claim", func() {
		// The demo lane's tool RBAC binds by Group (e.g.
		// kubernaut-tool-sre-binding -> Group sre), so the apiserver must map
		// the JWT's groups claim or every Group-bound role is unreachable for
		// token-authenticated users. Prefix stays empty: the demo fixtures
		// bind the bare group names (sre, l3-audit, ...). Fleet/FMC lanes
		// keep the username-bound base contract (keycloakK8sAPIOIDCPatchConfig)
		// unchanged.
		cfg := localDemoOIDCPatchConfig()
		Expect(cfg.GroupsClaim).To(Equal("groups"),
			"the local demo lane must set --oidc-groups-claim so Group-bound tool RBAC works for token auth")
		Expect(cfg.GroupsPrefix).To(BeEmpty(),
			"the demo fixtures bind bare group names; a prefix would break Group sre et al.")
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
		// kcadm CSV fixtures are HEADER-LESS data rows (verified live against
		// the pinned keycloak:26.6.4 image, with and without --noquotes) —
		// a parser that drops the first row loses real data.
		// Link already present: auth + client lookup + scope-list GET; no PUT.
		// The list answer is a PRETTY-PRINTED JSON array — kcadm's real output
		// shape — and must still be recognized.
		present := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d"},
			{match: "default-client-scopes", stdout: "[\n  {\n    \"name\": \"profile\"\n  },\n  {\n    \"name\": \"k8s-api-audience\"\n  }\n]"},
		}}
		Expect(ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, present.asExecFunc())).To(Succeed())
		Expect(present.calls).To(HaveLen(3))
		for _, call := range present.calls {
			Expect(call).NotTo(ContainSubstring("update clients"), "existing link must not be re-PUT")
			Expect(call).To(ContainSubstring("--truststore /tmp/kcadm-trust.p12 --trustpass changeit"),
				"every kcadm invocation must carry the trust flags: the saved config does not persist the truststore")
		}

		// Link missing: scope lookup returns the id,name CSV of ALL realm
		// scopes (the client-scopes endpoint has no name filter); the
		// k8s-api-audience row must be selected by name.
		missing := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d"},
			// update BEFORE the list entry: the update script also contains
			// "default-client-scopes", and first-match must hit the PUT's
			// own empty answer.
			{match: "update clients", stdout: ""},
			{match: "default-client-scopes", stdout: `[{"name":"profile"}]`},
			{match: "client-scopes", stdout: "0f1e2d3c-4b5a-4968-8776-654321fedcba,other-scope\n1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d,k8s-api-audience"},
		}}
		Expect(ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, missing.asExecFunc())).To(Succeed())
		linkCall := ""
		for _, call := range missing.calls {
			if strings.Contains(call, "update clients") {
				linkCall = call
			}
		}
		// The link command's full shape is pinned structurally: the
		// realm-scoped path, the bodyless no-merge PUT (-n) immediately
		// followed by the per-call trust flags, never -s.
		Expect(linkCall).To(ContainSubstring("update clients/4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d/default-client-scopes/1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"))
		Expect(linkCall).To(ContainSubstring("-r kubernaut-demo -n --truststore /tmp/kcadm-trust.p12 --trustpass changeit"))
		Expect(linkCall).NotTo(ContainSubstring(" -s "), "the link must be bodyless; -s NAME=VALUE is not valid for this endpoint")

		// The wanted scope as the FIRST CSV row must be found: a header-
		// dropping parser would silently lose it (live-verified wire shape
		// has no header).
		firstRow := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d"},
			{match: "update clients", stdout: ""},
			{match: "default-client-scopes", stdout: `[{"name":"profile"}]`},
			{match: "client-scopes", stdout: "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d,k8s-api-audience\n0f1e2d3c-4b5a-4968-8776-654321fedcba,other-scope"},
		}}
		Expect(ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, firstRow.asExecFunc())).To(Succeed(),
			"a first-row k8s-api-audience scope must not be eaten by header stripping")
		Expect(strings.Join(firstRow.calls, "\n")).To(ContainSubstring("update clients/4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d/default-client-scopes/1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"))

		// A mis-named mid-flow script must fail loudly from that step, not
		// inherit an earlier response: here the scope lookup matches nothing.
		midFlow := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d"},
			{match: "default-client-scopes", stdout: `[{"name":"profile"}]`},
		}}
		err := ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, midFlow.asExecFunc())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unexpected script"))

		// Unparseable scope-list output must fall through to the link path:
		// the follow-up PUT on an existing mapping is an idempotent success,
		// and a genuinely missing scope still fails at the lookup.
		garbage := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d"},
			{match: "update clients", stdout: ""},
			{match: "default-client-scopes", stdout: "Warning: config deprecated\nnot json at all"},
			{match: "client-scopes", stdout: "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d,k8s-api-audience"},
		}}
		Expect(ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, garbage.asExecFunc())).To(Succeed(),
			"unparseable list output must converge via the idempotent PUT, not abort")
		Expect(strings.Join(garbage.calls, "\n")).To(ContainSubstring("update clients/4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d/default-client-scopes/1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"))

		// Whitespace-padded CSV (real kubectl-exec output ends with \n) must
		// parse to the same single row.
		padded := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "\n 4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d \n\n"},
			{match: "default-client-scopes", stdout: "[\n  {\n    \"name\": \"k8s-api-audience\"\n  }\n]"},
		}}
		Expect(ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, padded.asExecFunc())).To(Succeed())

		// Empty client lookup must fail the setup, not skip.
		badUUID := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: ""},
		}}
		err = ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, badUUID.asExecFunc())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("kubernaut-apifrontend"))

		// Substring membership is not proof: a decoy scope whose name merely
		// contains k8s-api-audience must NOT satisfy the check
		// — the link must still be added.
		decoy := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d"},
			{match: "update clients", stdout: ""},
			{match: "default-client-scopes", stdout: `[{"name":"k8s-api-audience-v2"},{"name":"profile"}]`},
			{match: "client-scopes", stdout: "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d,k8s-api-audience"},
		}}
		Expect(ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, decoy.asExecFunc())).To(Succeed())
		Expect(strings.Join(decoy.calls, "\n")).To(ContainSubstring("update clients/4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d/default-client-scopes/1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"),
			"a decoy k8s-api-audience-v2 scope must not satisfy the membership check")

		// The scope lookup's script shape is pinned: all-scopes id,name CSV,
		// never the undocumented -q name= filter.
		Expect(strings.Join(missing.calls, "\n")).To(ContainSubstring("--fields id,name"))
		Expect(strings.Join(missing.calls, "\n")).NotTo(ContainSubstring("-q name="))

		// A client row with an empty id must fail with its own message
		// (parser fail-closed contract; not a legal kcadm wire shape —
		// Keycloak client ids are always non-empty UUIDs).
		blankID := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: ","},
		}}
		err = ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, blankID.asExecFunc())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("empty id"))

		// A non-UUID single row (kcadm warning text) must fail, never flow
		// through as a client UUID.
		warnRow := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "no result"},
		}}
		err = ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, warnRow.asExecFunc())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("expected a client UUID"))

		// Ambiguous client lookup (2 rows) must fail, never pick silently.
		ambiguous := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "11111111-1111-4111-8111-111111111111\n22222222-2222-4222-8222-222222222222"},
		}}
		err = ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, ambiguous.asExecFunc())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("expected exactly one"))

		// Scope absent from the realm must fail the setup.
		noScope := &fakeKeycloakExec{responses: []fakeExecResponse{
			{match: "config credentials", stdout: "Logging in..."},
			{match: "-q clientId=kubernaut-apifrontend", stdout: "4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d"},
			{match: "default-client-scopes", stdout: `[{"name":"profile"}]`},
			{match: "client-scopes", stdout: "0f1e2d3c-4b5a-4968-8776-654321fedcba,other-scope"},
		}}
		err = ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, noScope.asExecFunc())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("k8s-api-audience"))

		// Exec failures at the auth, list, and link steps must abort with
		// wrapped errors (fail-closed observability).
		for _, tc := range []struct {
			name      string
			wantErr   string
			responses []fakeExecResponse
		}{
			{"auth", "keycloak admin authentication failed", []fakeExecResponse{{match: "config credentials", execErr: true}}},
			{"list", "listing default client scopes", []fakeExecResponse{
				{match: "config credentials", stdout: "Logging in..."},
				{match: "-q clientId=kubernaut-apifrontend", stdout: "4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d"},
				{match: "default-client-scopes", execErr: true},
			}},
			{"link", "linking k8s-api-audience", []fakeExecResponse{
				{match: "config credentials", stdout: "Logging in..."},
				{match: "-q clientId=kubernaut-apifrontend", stdout: "4a5b6c7d-8e9f-4a1b-9c2d-3e4f5a6b7c8d"},
				// update must be matched before the list: the update script
				// also contains "default-client-scopes".
				{match: "update clients", execErr: true},
				{match: "default-client-scopes", stdout: `[{"name":"profile"}]`},
				{match: "client-scopes", stdout: "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d,k8s-api-audience"},
			}},
		} {
			fake := &fakeKeycloakExec{responses: tc.responses}
			err := ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, fake.asExecFunc())
			ExpectWithOffset(1, err).To(HaveOccurred(), tc.name+" step failure must abort the reconcile")
			ExpectWithOffset(1, err.Error()).To(ContainSubstring(tc.wantErr), tc.name+" failure must name its step")
		}

		// A wrong or misnamed script must be caught by the fake: an
		// unexpected invocation is an error, not empty output.
		unexpected := &fakeKeycloakExec{responses: []fakeExecResponse{}}
		err = ensureApifrontendK8sAPIAudienceWith(context.Background(), "kubeconfig", io.Discard, unexpected.asExecFunc())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unexpected script"))
	})

	It("UT-INFRA-DEMO-OIDC-004 [BR-PLATFORM-014]: kcadm auth verifies the server certificate and uses bootstrap admin env", func() {
		auth := kcadmAuthScript()
		Expect(auth).To(HavePrefix("rm -f /tmp/kcadm-trust.p12; "), "a stale truststore must not block re-auth: keytool fails on an existing alias")
		Expect(auth).To(ContainSubstring("keytool -importcert"), "the pod's served cert must back kcadm's truststore")
		Expect(auth).To(ContainSubstring("--truststore /tmp/kcadm-trust.p12"))
		Expect(auth).To(ContainSubstring("--trustpass changeit"), "kcadm 26.6.4 accepts --trustpass, not --truststorepassword")
		Expect(auth).NotTo(ContainSubstring("--truststorepassword"), "wrong flag name would fail every run")
		Expect(auth).NotTo(ContainSubstring("--insecure"), "certificate verification must stay enabled for the admin credential exchange")
		Expect(auth).To(ContainSubstring("KC_BOOTSTRAP_ADMIN_USERNAME"))
		Expect(auth).To(ContainSubstring("KC_BOOTSTRAP_ADMIN_PASSWORD"))
		Expect(auth).To(ContainSubstring("--realm master"))
		Expect(auth).NotTo(ContainSubstring("admin\""), "credentials must come from the deployment env, not literals")

		lookup := kcadmLookupClientScript("kubernaut-apifrontend")
		Expect(lookup).To(ContainSubstring("-r kubernaut-demo"))
		Expect(lookup).To(ContainSubstring("--truststore /tmp/kcadm-trust.p12 --trustpass changeit"),
			"lookup commands must verify TLS per call; the saved config does not persist the truststore")
		listScript := kcadmListClientScopesScript("client-uuid")
		Expect(listScript).To(ContainSubstring("--truststore /tmp/kcadm-trust.p12 --trustpass changeit"))
		linkScript := kcadmLinkScopeScript("client-uuid", "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d")
		Expect(linkScript).To(ContainSubstring("--truststore /tmp/kcadm-trust.p12 --trustpass changeit"))
	})

	It("UT-INFRA-DEMO-OIDC-005 [BR-PLATFORM-014]: local demo patches the apiserver after OIDC infrastructure is ready", func() {
		source, err := os.ReadFile(filepath.Join(getProjectRoot(), "hack", "setup-demo-infra", "main.go"))
		Expect(err).NotTo(HaveOccurred())
		text := string(source)
		// Ordering is asserted within setupLocalDemoInfrastructure's body only:
		// file-wide strings.Index would flip on a comment or log line that
		// merely names one of the calls.
		fnStart := strings.Index(text, "func setupLocalDemoInfrastructure(")
		Expect(fnStart).To(BeNumerically(">=", 0), "setupLocalDemoInfrastructure must exist")
		body := text[fnStart:]
		oidcIndex := strings.Index(body, "infrastructure.SetupOIDCInfrastructure(")
		patchIndex := strings.Index(body, "infrastructure.PatchLocalDemoAPIServerForOIDC(")
		monitoringIndex := strings.Index(body, "infrastructure.SetupDemoMonitoringInfrastructure(")
		Expect(oidcIndex).To(BeNumerically(">=", 0), "local demo must configure OIDC infrastructure")
		Expect(patchIndex).To(BeNumerically(">=", 0), "local demo must patch the apiserver for OIDC")
		Expect(monitoringIndex).To(BeNumerically(">=", 0))
		Expect(patchIndex).To(BeNumerically(">", oidcIndex), "apiserver patch requires Keycloak ready first")
		Expect(patchIndex).To(BeNumerically("<", monitoringIndex), "monitoring setup must not race the apiserver restart")
	})
})
