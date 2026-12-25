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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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
// lane/test-infra auth plumbing, not production security. The access-token
// lifetime is unchanged. Note the offline-token semantics (CodeRabbit
// #2945): offline tokens are NOT limited to an active SSO session -- they
// are governed by Keycloak's offline-session rules and can outlive a
// browser logout. Accepted for this e2e/demo-only realm (console login
// already requires e2e-only client secrets); no production realm grants
// this scope.

type realmClientEntry struct {
	ClientID             string   `json:"clientId"`
	DefaultClientScopes  []string `json:"defaultClientScopes"`
	OptionalClientScopes []string `json:"optionalClientScopes"`
}

type realmClientScopesFixture struct {
	Clients      []realmClientEntry `json:"clients"`
	ClientScopes []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"clientScopes"`
}

func loadRealmClientScopesJSON() []byte {
	data, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "keycloak-realm-demo.json")) //nolint:gosec // G304: known project path
	Expect(err).NotTo(HaveOccurred())
	return data
}

func loadRealmClientScopesFixture() realmClientScopesFixture {
	var realm realmClientScopesFixture
	Expect(json.Unmarshal(loadRealmClientScopesJSON(), &realm)).To(Succeed())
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

// validateRealmScopeDescriptions enforces Keycloak's H2 255-char VARCHAR
// limit on every clientScope description in a realm document. The limit is
// enforced by Java's String.length(), i.e. UTF-16 code units (BMP characters
// count 1, astral-plane characters count 2); one oversized description
// aborts the whole realm import.
func validateRealmScopeDescriptions(realmJSON []byte) error {
	var realm struct {
		ClientScopes []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"clientScopes"`
	}
	if err := json.Unmarshal(realmJSON, &realm); err != nil {
		return fmt.Errorf("parsing realm document: %w", err)
	}
	for _, scope := range realm.ClientScopes {
		if units := utf16Length(scope.Description); units > 255 {
			return fmt.Errorf("client scope %q description is %d chars, over the 255-char limit",
				scope.Name, units)
		}
	}
	return nil
}

// utf16Length returns the length of s in UTF-16 code units, matching Java's
// String.length() and therefore H2's VARCHAR length semantics.
func utf16Length(s string) int {
	units := 0
	for _, r := range s {
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return units
}

// UT-INFRA-2941-003 [BR-PLATFORM-014]: every clientScope description must
// stay under Keycloak's H2 255-char DESCRIPTION column limit. Keycloak's
// import batches ALL clientScope upserts together, so one oversized
// description aborts the whole realm import and the Keycloak pod never
// becomes ready (receipt: PR #2945's first run — all four Keycloak-deploying
// E2E lanes failed at rollout with the 478-char offline_access description;
// the "groups" scope hit the same limit before, see the realm file comment).
var _ = Describe("Keycloak realm client scope descriptions (UT-INFRA-2941-003)", func() {
	It("keeps every clientScope description under the H2 255-char limit", func() {
		Expect(validateRealmScopeDescriptions(loadRealmClientScopesJSON())).To(Succeed())
	})

	// Boundary probes: H2's VARCHAR limit counts UTF-16 code units (Java
	// String.length), not UTF-8 bytes, so 255 'é' (510 bytes) passes and
	// 256 'é' fails reporting 256 chars, not bytes. Astral-plane
	// characters count 2 units each: 128 emoji = 256 units fails.
	It("counts UTF-16 code units, not bytes, at the limit boundary", func() {
		mk := func(description string) []byte {
			return []byte(`{"clientScopes":[{"name":"probe","description":` + strconv.Quote(description) + `}]}`)
		}

		Expect(validateRealmScopeDescriptions(mk(strings.Repeat("x", 255)))).To(Succeed())
		Expect(validateRealmScopeDescriptions(mk(strings.Repeat("é", 255)))).To(Succeed())

		err := validateRealmScopeDescriptions(mk(strings.Repeat("é", 256)))
		Expect(err).To(MatchError(ContainSubstring(`client scope "probe" description is 256 chars`)))

		Expect(validateRealmScopeDescriptions(mk(strings.Repeat("\U0001F600", 127)))).To(Succeed())

		err = validateRealmScopeDescriptions(mk(strings.Repeat("\U0001F600", 128)))
		Expect(err).To(MatchError(ContainSubstring(`client scope "probe" description is 256 chars`)))
	})
})

// UT-INFRA-2941-002 [BR-PLATFORM-014]: the kubernaut-console client must
// grant offline_access (default or optional), pairing with the operator's
// oauth2-proxy scope request (kubernaut-operator#723), or the proxy can
// never obtain an offline token and the console session hard-expires at
// the 60-minute access-token lifespan. The minted offline token is
// governed by Keycloak's offline-session rules, not the SSO session
// (CodeRabbit #2945 finding on offline-token semantics).
var _ = Describe("Keycloak console client offline_access (UT-INFRA-2941-002)", func() {
	It("grants offline_access to the kubernaut-console client", func() {
		realm := loadRealmClientScopesFixture()

		var console *realmClientEntry
		for i := range realm.Clients {
			if realm.Clients[i].ClientID == "kubernaut-console" {
				console = &realm.Clients[i]
			}
		}
		Expect(console).NotTo(BeNil(), "kubernaut-console client must exist in the demo realm")

		granted := append([]string{}, console.DefaultClientScopes...)
		granted = append(granted, console.OptionalClientScopes...)
		Expect(granted).To(ContainElement("offline_access"),
			"console client must grant offline_access so oauth2-proxy (operator #723) can obtain an offline token governed by Keycloak's offline-session rules")
	})
})

// UT-INFRA-2941-004 [BR-PLATFORM-014]: every realm user must hold the
// offline_access realm role. The scope grant alone is insufficient:
// Keycloak 26.6.4 realm-import creates users with NO default roles, and
// UserSessionManager.isOfflineTokenAllowed rejects token requests with
// scope=offline_access for users without the role -- HTTP 400 not_allowed
// "Offline tokens not allowed for the user or client", which would break
// console login entirely (worse than the 60-min expiry this PR fixes).
// Probe receipts, Keycloak 26.6.4 + this realm, 2026-12-25: imported
// sre-user holds zero realm roles; password grant with offline_access
// scope returns not_allowed; without the scope a normal refresh token
// mints fine. CodeRabbit #2945 full-review finding (verified true).
var _ = Describe("Keycloak realm user offline_access role (UT-INFRA-2941-004)", func() {
	It("grants the offline_access realm role to every realm user", func() {
		var realm struct {
			Users []struct {
				Username  string   `json:"username"`
				RealmRoles []string `json:"realmRoles"`
			} `json:"users"`
		}
		Expect(json.Unmarshal(loadRealmClientScopesJSON(), &realm)).To(Succeed())

		Expect(realm.Users).NotTo(BeEmpty())
		for _, user := range realm.Users {
			Expect(user.RealmRoles).To(ContainElement("offline_access"),
				"user %q lacks the offline_access realm role; Keycloak rejects offline-token issuance with not_allowed for role-less imported users",
				user.Username)
		}
	})
})
