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
	"strings"
)

// demoRealmName is the Keycloak realm imported from
// keycloak-realm-demo.json by the demo lanes.
const demoRealmName = "kubernaut-demo"

// keycloakK8sAPIOIDCPatchConfig is the apiserver OIDC contract shared by
// the local demo, fleet remote, and FMC lanes: issuer
// https://keycloak:8443/realms/kubernaut-demo, k8s-api audience,
// preferred_username namespaced by keycloak: (BR-PLATFORM-014; issue #2951).
func keycloakK8sAPIOIDCPatchConfig() OIDCPatchConfig {
	return OIDCPatchConfig{
		IssuerURL:      "https://keycloak:8443/realms/kubernaut-demo",
		ClientID:       "k8s-api",
		UsernameClaim:  "preferred_username",
		UsernamePrefix: "keycloak:",
	}
}

// PatchLocalDemoAPIServerForOIDC patches the local demo hub's apiserver to
// authenticate Keycloak-issued JWTs (issue #2951). The issuer Service lives in
// idpNamespace; the kubernaut-system alias is ExternalName (no ClusterIP) and
// must not be used as the issuer namespace.
func PatchLocalDemoAPIServerForOIDC(ctx context.Context, clusterName, kubeconfigPath string, writer io.Writer) error {
	return patchAPIServerForOIDCConfig(ctx, clusterName, kubeconfigPath, keycloakK8sAPIOIDCPatchConfig(), idpNamespace, writer)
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

// kcadmAuthScript authenticates kcadm against the local Keycloak using the
// deployment's bootstrap admin env — credentials never appear as literals.
func kcadmAuthScript() string {
	return `/opt/keycloak/bin/kcadm.sh config credentials --server https://keycloak:8443 --realm master --user "$KC_BOOTSTRAP_ADMIN_USERNAME" --password "$KC_BOOTSTRAP_ADMIN_PASSWORD" --insecure`
}

// kcadmLookupClientScript resolves a client's UUID by clientId.
func kcadmLookupClientScript(clientID string) string {
	return fmt.Sprintf(`/opt/keycloak/bin/kcadm.sh get clients -r %s -q clientId=%s --fields id --format csv --noquotes`, demoRealmName, clientID)
}

// kcadmLookupScopeScript fetches id,name for ALL realm client scopes as CSV
// (header + rows): the client-scopes endpoint has no name filter, so the
// wanted scope is selected from the rows in Go (review #2951 F2).
func kcadmLookupScopeScript() string {
	return fmt.Sprintf(`/opt/keycloak/bin/kcadm.sh get client-scopes -r %s --fields id,name --format csv --noquotes`, demoRealmName)
}

// scopeListContainsScope answers whether kcadm's NDJSON list of a client's
// default scopes contains the exact scope name — kcadm prints one JSON
// object per line with all fields, so a substring check would false-positive
// on a decoy name or a description mention (review R2 #3).
func scopeListContainsScope(output, scopeName string) bool {
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var scope struct {
			Name string `json:"name"`
		}
		if json.Unmarshal([]byte(line), &scope) == nil && scope.Name == scopeName {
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

// parseKcadmCSVRows returns the data rows of kcadm's CSV output with the
// header row stripped (review #2951 F1: kcadm always prints the header).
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
	return rows[1:]
}

// kcadmListClientScopesScript lists a client's default client scopes as
// newline-delimited JSON (one object per line) — the format
// scopeListContainsScope parses; declared explicitly, never kcadm's default.
func kcadmListClientScopesScript(clientUUID string) string {
	return fmt.Sprintf(`/opt/keycloak/bin/kcadm.sh get clients/%s/default-client-scopes -r %s --format json --noquotes`, clientUUID, demoRealmName)
}

// kcadmLinkScopeScript attaches a client scope to a client's default scopes.
func kcadmLinkScopeScript(clientUUID, scopeUUID string) string {
	return fmt.Sprintf(`/opt/keycloak/bin/kcadm.sh update clients/%s/default-client-scopes/%s -r %s -s '{}'`, clientUUID, scopeUUID, demoRealmName)
}

// k8sAPIAudienceScope is the realm client scope whose mapper adds the k8s-api
// aud claim (plus preferred_username) that the apiserver OIDC authenticator
// requires (keycloak-realm-demo.json).
const k8sAPIAudienceScope = "k8s-api-audience"

// apifrontendDemoClientID is the direct-grant client whose password-grant
// tokens back the console deny-persona preflight (kubernaut-console#459).
const apifrontendDemoClientID = "kubernaut-apifrontend"

// ensureApifrontendK8sAPIAudience links the k8s-api-audience scope to the
// apifrontend client on retained demo realms, which never re-import the
// realm fixture (BR-PLATFORM-014 drift hazard). Fresh realms get the link
// from the fixture itself; this makes the state converge on both.
func ensureApifrontendK8sAPIAudience(ctx context.Context, kubeconfigPath string, writer io.Writer) error {
	return ensureApifrontendK8sAPIAudienceWith(ctx, kubeconfigPath, writer, keycloakPodScriptOutput)
}

// ensureApifrontendK8sAPIAudienceWith is the testable core of
// ensureApifrontendK8sAPIAudience: check the client's existing default
// scopes, add the link only when missing, and fail closed on empty lookups.
// kcadm stderr flows to writer so failed lookups are diagnosable in setup
// output (OCR R2 finding, review #2951 R2 #5 completed).
func ensureApifrontendK8sAPIAudienceWith(ctx context.Context, kubeconfigPath string, writer io.Writer, execFn keycloakExecFunc) error {
	if _, err := execFn(ctx, kubeconfigPath, kcadmAuthScript(), writer); err != nil {
		return fmt.Errorf("keycloak admin authentication failed: %w", err)
	}
	clientOut, err := execFn(ctx, kubeconfigPath, kcadmLookupClientScript(apifrontendDemoClientID), writer)
	if err != nil {
		return fmt.Errorf("lookup of client %s failed: %w", apifrontendDemoClientID, err)
	}
	clientRows := parseKcadmCSVRows(clientOut)
	switch {
	case len(clientRows) == 0:
		return fmt.Errorf("keycloak realm has no %s client; raw kcadm output: %q; the realm fixture may be stale", apifrontendDemoClientID, truncateForError(clientOut))
	case len(clientRows) > 1:
		return fmt.Errorf("lookup of client %s returned %d rows; expected exactly one; raw kcadm output: %q", apifrontendDemoClientID, len(clientRows), truncateForError(clientOut))
	case len(clientRows[0]) == 0 || clientRows[0][0] == "":
		return fmt.Errorf("lookup of client %s returned a client with an empty id; raw kcadm output: %q", apifrontendDemoClientID, truncateForError(clientOut))
	}
	clientUUID := clientRows[0][0]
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
	if scopeUUID == "" {
		return fmt.Errorf("keycloak realm has no %s client scope; the realm fixture is stale", k8sAPIAudienceScope)
	}
	if _, err := execFn(ctx, kubeconfigPath, kcadmLinkScopeScript(clientUUID, scopeUUID), writer); err != nil {
		return fmt.Errorf("linking %s to %s failed: %w", k8sAPIAudienceScope, apifrontendDemoClientID, err)
	}
	return nil
}
