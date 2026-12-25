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
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck
	. "github.com/onsi/gomega"    //nolint:revive,staticcheck
)

// Issue #2941: the console oauth2-proxy (kubernaut-operator#723/#725) now
// requests offline_access so its session refresh outlives the realm's
// 60-minute access token; this realm must grant that scope on the
// kubernaut-console client AND define the scope entry, or Keycloak rejects
// the login request with invalid_scope and long e2e suites hard-expire
// mid-run (nightly 51549313456: 36 cascading failures at ~68 min).
//
// Business requirement: BR-PLATFORM-014 (demo infra contract). This is
// lane/test-infra auth plumbing, not production security: granting
// offline_access only enables the standard OIDC refresh flow for an
// active session; no token lifetime is extended and no strictness is
// weakened.

type realmClientScopesFixture struct {
	Clients []struct {
		ClientID             string   `json:"clientId"`
		DefaultClientScopes  []string `json:"defaultClientScopes"`
		OptionalClientScopes []string `json:"optionalClientScopes"`
	} `json:"clients"`
	ClientScopes []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"clientScopes"`
}

func loadRealmClientScopesFixture() realmClientScopesFixture {
	data, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "keycloak-realm-demo.json")) //nolint:gosec // G304: known project path
	Expect(err).NotTo(HaveOccurred())
	var realm realmClientScopesFixture
	Expect(json.Unmarshal(data, &realm)).To(Succeed())
	return realm
}

// UT-INFRA-2941-001 [BR-PLATFORM-014]: every client scope referenced by any
// client (defaultClientScopes and optionalClientScopes) must resolve to an
// entry in the realm's clientScopes. Hand-authored realm imports do not
// auto-seed Keycloak's standard scopes (same reason the profile scope is
// explicit), so an undefined reference is dead config: Keycloak rejects the
// matching scope request with invalid_scope at login time.
var _ = Describe("Keycloak realm client scopes (UT-INFRA-2941-001)", func() {
	It("defines every client scope its clients reference", func() {
		realm := loadRealmClientScopesFixture()

		defined := make(map[string]struct{}, len(realm.ClientScopes))
		for _, scope := range realm.ClientScopes {
			defined[scope.Name] = struct{}{}
		}
		for _, client := range realm.Clients {
			referenced := make([]string, 0, len(client.DefaultClientScopes)+len(client.OptionalClientScopes))
			referenced = append(referenced, client.DefaultClientScopes...)
			referenced = append(referenced, client.OptionalClientScopes...)
			for _, scope := range referenced {
				Expect(defined).To(HaveKey(scope),
					"client %q references undefined client scope %q (invalid_scope at login)", client.ClientID, scope)
			}
		}
	})
})

// UT-INFRA-2941-003 [BR-PLATFORM-014]: every clientScope description must
// stay under Keycloak's H2 255-char DESCRIPTION column limit. Keycloak's
// import batches ALL clientScope upserts together, so one oversized
// description aborts the whole realm import and the Keycloak pod never
// becomes ready (receipt: PR #2945's first run — all four Keycloak-deploying
// E2E lanes failed at rollout with the 478-char offline_access description;
// the "groups" scope hit the same limit before, see the realm file comment).
var _ = Describe("Keycloak realm client scope descriptions (UT-INFRA-2941-003)", func() {
	It("keeps every clientScope description under the H2 255-char limit", func() {
		realm := loadRealmClientScopesFixture()

		for _, scope := range realm.ClientScopes {
			Expect(len(scope.Description)).To(BeNumerically("<=", 255),
				"clientScope %q description is %d chars; H2's DESCRIPTION column limit is 255 and one oversized description aborts the whole realm import",
				scope.Name, len(scope.Description))
		}
	})
})

// UT-INFRA-2941-002 [BR-PLATFORM-014]: the kubernaut-console client must
// grant offline_access (default or optional), pairing with the operator's
// oauth2-proxy scope request (kubernaut-operator#723), or the proxy can
// never obtain a refresh token and the console session hard-expires at the
// 60-minute access-token lifespan.
var _ = Describe("Keycloak console client offline_access (UT-INFRA-2941-002)", func() {
	It("grants offline_access to the kubernaut-console client", func() {
		realm := loadRealmClientScopesFixture()

		var console *struct {
			ClientID             string   `json:"clientId"`
			DefaultClientScopes  []string `json:"defaultClientScopes"`
			OptionalClientScopes []string `json:"optionalClientScopes"`
		}
		for i := range realm.Clients {
			if realm.Clients[i].ClientID == "kubernaut-console" {
				console = &realm.Clients[i]
			}
		}
		Expect(console).NotTo(BeNil(), "kubernaut-console client must exist in the demo realm")

		granted := append([]string{}, console.DefaultClientScopes...)
		granted = append(granted, console.OptionalClientScopes...)
		Expect(granted).To(ContainElement("offline_access"),
			"console client must grant offline_access so oauth2-proxy refresh (operator #723) mints a refresh token")
	})
})
