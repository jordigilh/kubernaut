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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
)

// demoRealmName is the Keycloak realm imported from
// keycloak-realm-demo.json by the demo lanes.
const demoRealmName = "kubernaut-demo"

// keycloakK8sAPIOIDCPatchConfig is the apiserver OIDC contract shared by
// the local demo, fleet remote, and FMC lanes: issuer
// https://keycloak:8443/realms/kubernaut-demo, k8s-api audience,
// preferred_username namespaced by keycloak:.
func keycloakK8sAPIOIDCPatchConfig() OIDCPatchConfig {
	return OIDCPatchConfig{
		IssuerURL:      "https://keycloak:8443/realms/kubernaut-demo",
		ClientID:       "k8s-api",
		UsernameClaim:  "preferred_username",
		UsernamePrefix: "keycloak:",
	}
}

// localDemoOIDCPatchConfig is the local demo hub's apiserver OIDC contract:
// the shared Keycloak base plus the groups-claim mapping, because the demo
// lane's tool RBAC binds by Group (kubernaut-tool-*-binding -> Group sre,
// l3-audit, ...; test/fixtures/demo/rbac). Without --oidc-groups-claim the
// apiserver drops the JWT's groups and every Group-bound role is unreachable
// for token-authenticated users. Prefix stays empty: the demo fixtures bind
// bare group names. The fleet/FMC lanes keep the username-bound base
// contract unchanged.
func localDemoOIDCPatchConfig() OIDCPatchConfig {
	cfg := keycloakK8sAPIOIDCPatchConfig()
	cfg.GroupsClaim = "groups"
	return cfg
}

// PatchLocalDemoAPIServerForOIDC patches the local demo hub's apiserver to
// authenticate Keycloak-issued JWTs. The issuer Service lives in
// idpNamespace; the kubernaut-system alias is ExternalName (no ClusterIP) and
// must not be used as the issuer namespace.
func PatchLocalDemoAPIServerForOIDC(ctx context.Context, clusterName, kubeconfigPath string, writer io.Writer) error {
	return patchAPIServerForOIDCConfig(ctx, clusterName, kubeconfigPath, localDemoOIDCPatchConfig(), idpNamespace, writer)
}

// keycloakExecFunc runs one bash script inside the demo Keycloak pod and
// returns its stdout.
type keycloakExecFunc func(ctx context.Context, kubeconfigPath, script string, writer io.Writer) (string, error)

// keycloakPodScriptOutput execs a bash script in the demo Keycloak pod.
func keycloakPodScriptOutput(ctx context.Context, kubeconfigPath, script string, writer io.Writer) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"exec", "-n", idpNamespace, "deployment/keycloak", "--", "bash", "-c", script)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = writer
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("keycloak pod exec failed: %w", err)
	}
	return stdout.String(), nil
}

// kcadmAuthScript builds a Java truststore from the pod's mounted TLS cert
// (SAN includes "keycloak") and authenticates kcadm with certificate
// verification — no --insecure: an in-cluster interceptor must not be able
// to capture the bootstrap credentials.
// keytool stderr flows to writer (not /dev/null): a wrong or missing cert
// mount must be distinguishable from a rejected kcadm login in setup output.
// The rm -f makes re-runs self-healing: keytool fails on an existing alias
// (live-probed), so a stale truststore must never block auth.
func kcadmAuthScript() string {
	return `rm -f /tmp/kcadm-trust.p12; keytool -importcert -alias kcadm-keycloak -file /etc/keycloak-tls/tls.crt -keystore /tmp/kcadm-trust.p12 -storetype PKCS12 -storepass changeit -noprompt && ` +
		`/opt/keycloak/bin/kcadm.sh config credentials --server https://keycloak:8443 --realm master --user "$KC_BOOTSTRAP_ADMIN_USERNAME" --password "$KC_BOOTSTRAP_ADMIN_PASSWORD" --truststore /tmp/kcadm-trust.p12 --trustpass changeit`
}

// kcadmTLSVerifyFlags restores certificate verification on every kcadm
// invocation: the truststore is NOT persisted into ~/.keycloak/kcadm.config
// (verified live against keycloak:26.6.4 — the config stores only
// serverUrl/realm/token), so without these flags every post-auth command
// fails PKIX verification against the inter-service CA.
const kcadmTLSVerifyFlags = ` --truststore /tmp/kcadm-trust.p12 --trustpass changeit`

// kcadmLookupClientScript resolves a client's UUID by clientId.
func kcadmLookupClientScript(clientID string) string {
	return fmt.Sprintf(`/opt/keycloak/bin/kcadm.sh get clients -r %s -q clientId=%s --fields id --format csv --noquotes%s`, demoRealmName, clientID, kcadmTLSVerifyFlags)
}

// kcadmLookupScopeScript fetches id,name for ALL realm client scopes as CSV
// rows: the client-scopes endpoint has no name filter, so the wanted scope
// is selected from the rows in Go. Keycloak 26.6.4 prints data rows only —
// no header, id column first (verified live against the pinned image, with
// and without --noquotes).
func kcadmLookupScopeScript() string {
	return fmt.Sprintf(`/opt/keycloak/bin/kcadm.sh get client-scopes -r %s --fields id,name --format csv --noquotes%s`, demoRealmName, kcadmTLSVerifyFlags)
}

// scopeListContainsScope answers whether kcadm's JSON list of a client's
// default scopes contains the exact scope name. The whole output is decoded
// as one JSON array — kcadm may pretty-print it, so line-by-line decoding is
// wrong: an already-linked scope would be missed and the
// link re-attempted. Unparseable output returns false; the follow-up PUT on
// an existing mapping is an idempotent success.
func scopeListContainsScope(output, scopeName string) bool {
	var scopes []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &scopes); err != nil {
		return false
	}
	for _, scope := range scopes {
		if scope.Name == scopeName {
			return true
		}
	}
	return false
}

// truncateForError bounds raw kcadm output embedded in error messages.
func truncateForError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return s[:200] + "...(truncated)"
	}
	return s
}

// keycloakUUIDPattern matches the 8-4-4-4-12 hex form Keycloak issues for
// client and client-scope ids.
var keycloakUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// isKeycloakUUID rejects kcadm warning text (e.g. "no result") that would
// otherwise flow through the exactly-one-row check as an id.
func isKeycloakUUID(s string) bool {
	return keycloakUUIDPattern.MatchString(s)
}

// parseKcadmCSVRows returns the data rows of kcadm's CSV output. Keycloak
// 26.6.4 prints no header row (verified live in the pinned image), so every
// line is a data row; the first row must never be dropped.
func parseKcadmCSVRows(output string) [][]string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	rows := make([][]string, 0, len(lines))
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			rows = append(rows, strings.Split(line, ","))
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return rows
}

// kcadmListClientScopesScript lists a client's default client scopes as a
// JSON document (compact or pretty) — the format scopeListContainsScope
// decodes as one array.
func kcadmListClientScopesScript(clientUUID string) string {
	return fmt.Sprintf(`/opt/keycloak/bin/kcadm.sh get clients/%s/default-client-scopes -r %s --format json%s`, clientUUID, demoRealmName, kcadmTLSVerifyFlags)
}

// kcadmLinkScopeScript attaches a client scope to a client's default scopes
// with a bodyless no-merge PUT: kcadm update defaults to GET+merge, but the
// single-scope endpoint exposes only PUT/DELETE, so the merge form fails and
// -s '{}' is not valid NAME=VALUE syntax.
func kcadmLinkScopeScript(clientUUID, scopeUUID string) string {
	return fmt.Sprintf(`/opt/keycloak/bin/kcadm.sh update clients/%s/default-client-scopes/%s -r %s -n%s`, clientUUID, scopeUUID, demoRealmName, kcadmTLSVerifyFlags)
}

// k8sAPIAudienceScope is the realm client scope whose mapper adds the k8s-api
// aud claim (plus preferred_username) that the apiserver OIDC authenticator
// requires (keycloak-realm-demo.json).
const k8sAPIAudienceScope = "k8s-api-audience"

// apifrontendDemoClientID is the direct-grant client whose password-grant
// tokens back the console deny-persona preflight.
const apifrontendDemoClientID = "kubernaut-apifrontend"

// ensureApifrontendK8sAPIAudience links the k8s-api-audience scope to the
// apifrontend client on retained demo realms, which never re-import the
// realm fixture. Fresh realms get the link from the fixture import. The
// k8s-api-audience scope must exist when this runs: the persistent realm
// reconciler (reconcilePersistentDemoRealm, run inside DeployKeycloakInfra
// before this helper) creates missing scopes and their links from the
// fixture, so this check-then-add is the fail-closed verification of that
// convergence and never requires recreating the realm.
func ensureApifrontendK8sAPIAudience(ctx context.Context, kubeconfigPath string, writer io.Writer) error {
	return ensureApifrontendK8sAPIAudienceWith(ctx, kubeconfigPath, writer, keycloakPodScriptOutput)
}

// clientUUIDFromKcadm validates the exactly-one-row client lookup and
// returns the client UUID, failing closed on empty, ambiguous, blank, and
// non-UUID answers (kcadm warning text must never flow through as an id).
func clientUUIDFromKcadm(clientID, output string) (string, error) {
	rows := parseKcadmCSVRows(output)
	switch {
	case len(rows) == 0:
		return "", fmt.Errorf("keycloak realm has no %s client; raw kcadm output: %q; the realm fixture may be stale", clientID, truncateForError(output))
	case len(rows) > 1:
		return "", fmt.Errorf("lookup of client %s returned %d rows; expected exactly one; raw kcadm output: %q", clientID, len(rows), truncateForError(output))
	case len(rows[0]) == 0 || rows[0][0] == "":
		return "", fmt.Errorf("lookup of client %s returned a client with an empty id; raw kcadm output: %q", clientID, truncateForError(output))
	case !isKeycloakUUID(rows[0][0]):
		return "", fmt.Errorf("lookup of client %s expected a client UUID, got %q; raw kcadm output: %q", clientID, truncateForError(rows[0][0]), truncateForError(output))
	}
	return rows[0][0], nil
}

// ensureApifrontendK8sAPIAudienceWith is the testable core of
// ensureApifrontendK8sAPIAudience: check the client's existing default
// scopes, add the link only when missing, and fail closed on empty lookups.
// kcadm stderr flows to writer so failed lookups are diagnosable in setup
// output.
func ensureApifrontendK8sAPIAudienceWith(ctx context.Context, kubeconfigPath string, writer io.Writer, execFn keycloakExecFunc) error {
	if _, err := execFn(ctx, kubeconfigPath, kcadmAuthScript(), writer); err != nil {
		return fmt.Errorf("keycloak admin authentication failed: %w", err)
	}
	clientOut, err := execFn(ctx, kubeconfigPath, kcadmLookupClientScript(apifrontendDemoClientID), writer)
	if err != nil {
		return fmt.Errorf("lookup of client %s failed: %w", apifrontendDemoClientID, err)
	}
	clientUUID, err := clientUUIDFromKcadm(apifrontendDemoClientID, clientOut)
	if err != nil {
		return err
	}
	scopesOut, err := execFn(ctx, kubeconfigPath, kcadmListClientScopesScript(clientUUID), writer)
	if err != nil {
		return fmt.Errorf("listing default client scopes of %s failed: %w", apifrontendDemoClientID, err)
	}
	if scopeListContainsScope(scopesOut, k8sAPIAudienceScope) {
		return nil
	}
	scopeOut, err := execFn(ctx, kubeconfigPath, kcadmLookupScopeScript(), writer)
	if err != nil {
		return fmt.Errorf("lookup of client scope %s failed: %w", k8sAPIAudienceScope, err)
	}
	scopeUUID := ""
	for _, row := range parseKcadmCSVRows(scopeOut) {
		if len(row) >= 2 && row[1] == k8sAPIAudienceScope {
			scopeUUID = row[0]
		}
	}
	switch {
	case scopeUUID == "":
		return fmt.Errorf("keycloak realm has no %s client scope; the realm fixture is stale", k8sAPIAudienceScope)
	case !isKeycloakUUID(scopeUUID):
		return fmt.Errorf("lookup of client scope %s expected a scope UUID, got %q; raw kcadm output: %q", k8sAPIAudienceScope, truncateForError(scopeUUID), truncateForError(scopeOut))
	}
	if _, err := execFn(ctx, kubeconfigPath, kcadmLinkScopeScript(clientUUID, scopeUUID), writer); err != nil {
		return fmt.Errorf("linking %s to %s failed: %w", k8sAPIAudienceScope, apifrontendDemoClientID, err)
	}
	return nil
}
