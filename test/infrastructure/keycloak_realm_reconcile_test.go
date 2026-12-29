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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck
	. "github.com/onsi/gomega"    //nolint:revive,staticcheck
)

// [BR-PLATFORM-014]: the persistent demo realm survives setup
// reruns (keycloak-data PVC) while --import-realm runs IGNORE_EXISTING, so
// fixture grant changes never reach a retained realm. These cells pin the
// reconciliation contract defined in docs/tests/2948/TEST_PLAN.md: for
// fields the fixture DECLARES, the live realm's per-client scope links and
// per-user realm roles converge to exact set equality (both directions);
// clientScope entries converge by name (created when missing); undeclared
// fields keep Keycloak's import-time defaults. Fail-closed on drift the
// plan cannot express, idempotent on a converged realm, wired into the
// persistent demo path only.

// realRealmFixture returns the parsed authored realm fixture, the same
// document deployKeycloakInNamespace imports.
func realRealmFixture() realmReconcileFixture {
	fixture, err := parseRealmReconcileFixture(loadRealmClientScopesJSON())
	Expect(err).NotTo(HaveOccurred())
	return fixture
}

// liveStateFromFixture minus offline_access simulates a realm initialized
// before the offline_access grant existed: no offline_access clientScope
// entry, no client scope links to it, no user realm roles for it. IDs are
// synthetic; the plan logic only needs names to compute the diff and ids
// are resolved at apply time.
func liveStateFromFixture(fixture realmReconcileFixture, dropScope string) liveRealmState {
	live := liveRealmState{
		ClientScopeIDs:    make(map[string]string, len(fixture.ClientScopes)),
		ClientScopeBodies: make(map[string]json.RawMessage, len(fixture.ClientScopes)),
		Clients:           make(map[string]liveRealmClient, len(fixture.Clients)),
		Users:             make(map[string]liveRealmUser, len(fixture.Users)),
		RealmRoleIDs:      map[string]string{"offline_access": "role-offline", "default-roles-kubernaut-demo": "role-default"},
	}
	for _, scope := range fixture.ClientScopes {
		if scope.Name == dropScope {
			continue
		}
		live.ClientScopeIDs[scope.Name] = "scope-" + scope.Name
		if len(scope.Raw) > 0 {
			// A converged realm's live body equals the fixture body: seed
			// the body map so body convergence sees a matching realm.
			live.ClientScopeBodies[scope.Name] = scope.Raw
		}
	}
	for _, client := range fixture.Clients {
		def, opt := make(map[string]struct{}), make(map[string]struct{})
		for _, s := range client.DefaultClientScopes {
			if s != dropScope {
				def[s] = struct{}{}
			}
		}
		for _, s := range client.OptionalClientScopes {
			if s != dropScope {
				opt[s] = struct{}{}
			}
		}
		live.Clients[client.ClientID] = liveRealmClient{ID: "client-" + client.ClientID, DefaultScopes: def, OptionalScopes: opt}
	}
	for _, user := range fixture.Users {
		roles := make(map[string]struct{}, len(user.RealmRoles))
		for _, r := range user.RealmRoles {
			if r != dropScope {
				roles[r] = struct{}{}
			}
		}
		live.Users[user.Username] = liveRealmUser{ID: "user-" + user.Username, RealmRoles: roles}
	}
	// Every role any fixture user declares must resolve in the live realm's
	// role list, or planRealmReconciliation errors spuriously — derive the
	// ids from the fixture itself rather than a hardcoded pair.
	for _, user := range fixture.Users {
		for _, r := range user.RealmRoles {
			if _, known := live.RealmRoleIDs[r]; !known {
				live.RealmRoleIDs[r] = "role-" + r
			}
		}
	}
	return live
}

// scopeLinkNames renders the plan's scope links in a stable, assertable form.
func scopeLinkNames(plan realmReconcilePlan) []string {
	out := make([]string, 0, len(plan.ScopeLinks))
	for _, link := range plan.ScopeLinks {
		verb, kind := "link", "default"
		if !link.Link {
			verb = "unlink"
		}
		if !link.Default {
			kind = "optional"
		}
		out = append(out, fmt.Sprintf("%s %s %s:%s", verb, link.ClientID, link.Scope, kind))
	}
	sort.Strings(out)
	return out
}

func userRoleNames(plan realmReconcilePlan) []string {
	out := make([]string, 0, len(plan.UserRoles))
	for _, m := range plan.UserRoles {
		verb := "add"
		if !m.Add {
			verb = "remove"
		}
		out = append(out, fmt.Sprintf("%s %s %s", verb, m.Username, m.Role))
	}
	sort.Strings(out)
	return out
}

// UT-INFRA-2948-001 [BR-PLATFORM-014]: a live realm initialized before the
// offline_access grant existed (no offline_access scope entry, no client
// links, no user roles) must yield a plan that recreates all three — the
// exact state whose absence kills console login with invalid_scope once the
// operator's oauth2-proxy requests offline_access.
var _ = Describe("Realm reconciliation plan stale-forward (UT-INFRA-2948-001)", func() {
	It("plans scope creation, client scope links, and user role grants for a pre-grant realm", func() {
		fixture := realRealmFixture()
		live := liveStateFromFixture(fixture, "offline_access")

		plan, err := planRealmReconciliation(fixture, live)
		Expect(err).NotTo(HaveOccurred())

		Expect(createScopeNames(plan)).To(ConsistOf("offline_access"),
			"the missing offline_access clientScope entry must be recreated from the fixture")

		Expect(scopeLinkNames(plan)).To(ConsistOf(
			"link kubernaut-console offline_access:optional",
			"link kubernaut-fleet-read offline_access:optional",
			"link kubernaut-fleet-write offline_access:optional",
		), "every fixture client referencing offline_access must gain the link the stale realm lost")

		Expect(userRoleNames(plan)).To(ConsistOf(
			"add sre-user offline_access",
			"add approver-user offline_access",
			"add reader-user offline_access",
		), "every fixture user must regain the offline_access realm role (UT-INFRA-2941-004's not_allowed failure mode)")
	})
})

// UT-INFRA-2948-002 [BR-PLATFORM-014]: reconciliation of a DECLARED list is
// exact set equality, not add-only — a live realm holding a grant the
// fixture's declared list no longer contains must lose it, or a fixture
// revert never reaches a retained realm.
var _ = Describe("Realm reconciliation plan stale-reverse (UT-INFRA-2948-002)", func() {
	It("plans unlinks and role removals for grants the fixture no longer declares", func() {
		fixture := realmReconcileFixture{
			ClientScopes: []realmReconcileScope{{Name: "s1"}},
			Clients: []realmReconcileClient{{
				ClientID:            "c1",
				DefaultClientScopes: []string{"s1"},
				// Declared EMPTY: live's optional s1 link must be removed.
				OptionalClientScopes: []string{},
			}},
			Users: []realmReconcileUser{{Username: "u1", RealmRoles: []string{"r1"}}},
		}
		live := liveRealmState{
			ClientScopeIDs: map[string]string{"s1": "id-s1", "extra": "id-extra"},
			RealmRoleIDs:   map[string]string{"r1": "id-r1", "gone": "id-gone"},
			Clients: map[string]liveRealmClient{"c1": {
				ID:             "id-c1",
				DefaultScopes:  map[string]struct{}{"s1": {}, "extra": {}},
				OptionalScopes: map[string]struct{}{"s1": {}},
			}},
			Users: map[string]liveRealmUser{
				"u1": {ID: "id-u1", RealmRoles: map[string]struct{}{"r1": {}, "gone": {}}},
			},
		}

		plan, err := planRealmReconciliation(fixture, live)
		Expect(err).NotTo(HaveOccurred())

		Expect(scopeLinkNames(plan)).To(ConsistOf(
			"unlink c1 extra:default",
			"unlink c1 s1:optional",
		), "both the extra default link and the undeclared optional link must go")

		Expect(userRoleNames(plan)).To(ConsistOf("remove u1 gone"),
			"realm roles the fixture does not declare must be removed")
	})
})

// UT-INFRA-2948-003 [BR-PLATFORM-014]: a converged realm yields an empty
// plan — rerunning setup on an up-to-date realm must be a no-op.
var _ = Describe("Realm reconciliation plan idempotence (UT-INFRA-2948-003)", func() {
	It("returns an empty plan when live state matches the fixture", func() {
		fixture := realRealmFixture()
		live := liveStateFromFixture(fixture, "")

		plan, err := planRealmReconciliation(fixture, live)
		Expect(err).NotTo(HaveOccurred())
		Expect(plan.isEmpty()).To(BeTrue(),
			"a realm matching the fixture must produce zero mutations; got %+v", plan)
	})
})

// UT-INFRA-2948-004 [BR-PLATFORM-014]: a fixture client, user, or realm role
// missing from the live realm is a hard error — silently skipping it would
// report a converged realm while console login still fails.
var _ = Describe("Realm reconciliation plan fail-closed (UT-INFRA-2948-004)", func() {
	It("errors when a fixture client is missing from the live realm", func() {
		fixture := realmReconcileFixture{
			Clients: []realmReconcileClient{{ClientID: "missing-client"}},
		}
		_, err := planRealmReconciliation(fixture, liveRealmState{})
		Expect(err).To(MatchError(ContainSubstring("missing-client")),
			"a missing live client must be named in the error")
	})

	It("errors when a fixture user is missing from the live realm", func() {
		fixture := realmReconcileFixture{
			Users: []realmReconcileUser{{Username: "missing-user"}},
		}
		_, err := planRealmReconciliation(fixture, liveRealmState{})
		Expect(err).To(MatchError(ContainSubstring("missing-user")),
			"a missing live user must be named in the error")
	})

	It("errors when a fixture user role is missing from the live realm's role list", func() {
		fixture := realmReconcileFixture{
			Users: []realmReconcileUser{{Username: "u1", RealmRoles: []string{"missing-role"}}},
		}
		live := liveRealmState{Users: map[string]liveRealmUser{"u1": {ID: "id-u1"}}}
		_, err := planRealmReconciliation(fixture, live)
		Expect(err).To(MatchError(ContainSubstring("missing-role")),
			"an unresolvable role must be named in the error, never silently skipped")
	})
})

// fakeKeycloakAdmin implements the Keycloak Admin REST surface the
// reconciler consumes, with wire-shape assertions (fixture ground-truth
// fidelity: request/response symmetry against the executor's requests).
type fakeKeycloakAdmin struct {
	mu            chan struct{}
	tokenRequests []string
	rolePosts     []string
	rejectUnlink  bool
	state         struct {
		scopes     []map[string]any
		clients    []map[string]any
		defLinks   map[string][]string // client id -> scope names
		optLinks   map[string][]string
		roles      []map[string]any
		users      []map[string]any
		userRoles  map[string][]string // user id -> role names
		linkMethod string              // records the HTTP verb used for links
	}
	// Body-convergence wire records (IT-INFRA-2956-005/006): the PUT bodies
	// sent to /client-scopes/{id} and the sub-resource targets hit for
	// mapper updates/creates; rejectMapperUpdate forces the fail-closed path.
	scopePUTBodies     []string
	mapperPUTTargets   []string
	mapperPOSTTargets  []string
	rejectMapperUpdate bool
}

func newFakeKeycloakAdmin() *fakeKeycloakAdmin {
	f := &fakeKeycloakAdmin{mu: make(chan struct{}, 1)}
	f.mu <- struct{}{}
	f.state.defLinks = map[string][]string{}
	f.state.optLinks = map[string][]string{}
	f.state.userRoles = map[string][]string{}
	return f
}

func (f *fakeKeycloakAdmin) withLock(fn func()) {
	<-f.mu
	defer func() { f.mu <- struct{}{} }()
	fn()
}

func (f *fakeKeycloakAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body := ""
	if r.Body != nil {
		buf, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		if err == nil {
			body = string(buf)
		}
	}
	path := r.URL.Path

	switch {
	case path == "/realms/master/protocol/openid-connect/token":
		f.withLock(func() { f.tokenRequests = append(f.tokenRequests, body) })
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"admin-token"}`))
		return
	case strings.HasPrefix(path, "/admin/realms/kubernaut-demo"):
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Header.Get("Authorization") != "Bearer admin-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	writeJSON := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}

	f.withLock(func() {
		switch {
		case path == "/admin/realms/kubernaut-demo/client-scopes" && r.Method == http.MethodGet:
			writeJSON(f.state.scopes)
		case path == "/admin/realms/kubernaut-demo/client-scopes" && r.Method == http.MethodPost:
			var scope map[string]any
			_ = json.Unmarshal([]byte(body), &scope)
			scope["id"] = "id-" + scope["name"].(string)
			f.state.scopes = append(f.state.scopes, scope)
			w.WriteHeader(http.StatusCreated)
		case strings.HasPrefix(path, "/admin/realms/kubernaut-demo/client-scopes/") && strings.Contains(path, "/protocol-mappers/models"):
			f.handleMapperModel(w, r, path, body)
		case strings.HasPrefix(path, "/admin/realms/kubernaut-demo/client-scopes/") && r.Method == http.MethodPut:
			f.handleScopeBodyPUT(w, path, body)
		case path == "/admin/realms/kubernaut-demo/clients" && r.Method == http.MethodGet:
			writeJSON(f.state.clients)
		case strings.Contains(path, "/default-client-scopes") || strings.Contains(path, "/optional-client-scopes"):
			f.handleScopeLink(w, r, path)
		case strings.Contains(path, "/role-mappings/realm"):
			f.handleRoleMapping(w, r, path, body)
		case path == "/admin/realms/kubernaut-demo/roles" && r.Method == http.MethodGet:
			writeJSON(f.state.roles)
		case path == "/admin/realms/kubernaut-demo/users" && r.Method == http.MethodGet:
			username := r.URL.Query().Get("username")
			for _, u := range f.state.users {
				if u["username"] == username {
					writeJSON([]map[string]any{u})
					return
				}
			}
			writeJSON([]map[string]any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func (f *fakeKeycloakAdmin) handleScopeLink(w http.ResponseWriter, r *http.Request, path string) {
	// /admin/realms/kubernaut-demo/clients/{cid}/{default,optional}-client-scopes[/{sid}]
	parts := strings.Split(strings.TrimPrefix(path, "/admin/realms/kubernaut-demo/clients/"), "/")
	clientID, kind := parts[0], parts[1]
	scopeName := ""
	if len(parts) > 2 {
		scopeName = strings.TrimPrefix(parts[2], "id-")
	}
	links := f.state.defLinks
	if strings.HasPrefix(kind, "optional") {
		links = f.state.optLinks
	}
	// Record only mutations: the verification re-fetch also hits this route
	// with GET and must not overwrite the recorded verb.
	if r.Method == http.MethodPut || r.Method == http.MethodDelete {
		f.state.linkMethod = r.Method
	}
	switch r.Method {
	case http.MethodGet:
		var out []map[string]any
		for _, s := range f.state.scopes {
			for _, name := range links[clientID] {
				if s["name"] == name {
					out = append(out, s)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	case http.MethodPut:
		links[clientID] = append(links[clientID], scopeName)
	case http.MethodDelete:
		if f.rejectUnlink {
			w.WriteHeader(http.StatusConflict)
			return
		}
		var next []string
		for _, name := range links[clientID] {
			if name != scopeName {
				next = append(next, name)
			}
		}
		links[clientID] = next
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeKeycloakAdmin) handleRoleMapping(w http.ResponseWriter, r *http.Request, path, body string) {
	// /admin/realms/kubernaut-demo/users/{uid}/role-mappings/realm
	parts := strings.Split(strings.TrimPrefix(path, "/admin/realms/kubernaut-demo/users/"), "/")
	userID := parts[0]
	switch r.Method {
	case http.MethodGet:
		var out []map[string]any
		for _, role := range f.state.roles {
			for _, name := range f.state.userRoles[userID] {
				if role["name"] == name {
					out = append(out, role)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	case http.MethodPost:
		f.rolePosts = append(f.rolePosts, body)
		var roles []map[string]any
		_ = json.Unmarshal([]byte(body), &roles)
		for _, role := range roles {
			f.state.userRoles[userID] = append(f.state.userRoles[userID], role["name"].(string))
		}
	case http.MethodDelete:
		var roles []map[string]any
		_ = json.Unmarshal([]byte(body), &roles)
		for _, role := range roles {
			var next []string
			for _, name := range f.state.userRoles[userID] {
				if name != role["name"].(string) {
					next = append(next, name)
				}
			}
			f.state.userRoles[userID] = next
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// seedStaleRealm loads the fake with a merge-base-shaped realm for the
// minimal fixture used by the executor cells.
func (f *fakeKeycloakAdmin) seedStaleRealm() {
	f.state.scopes = []map[string]any{{"id": "id-s1", "name": "s1"}}
	f.state.clients = []map[string]any{{"id": "id-c1", "clientId": "c1"}}
	f.state.defLinks["id-c1"] = []string{"s1"}
	f.state.optLinks["id-c1"] = []string{}
	f.state.roles = []map[string]any{
		{"id": "id-r1", "name": "r1"},
		{"id": "id-offline", "name": "offline_access"},
	}
	f.state.users = []map[string]any{{"id": "id-u1", "username": "u1"}}
	f.state.userRoles["id-u1"] = []string{"r1"}
}

func executorTestFixture() realmReconcileFixture {
	return realmReconcileFixture{
		ClientScopes: []realmReconcileScope{
			{Name: "s1"},
			{Name: "offline_access", Raw: json.RawMessage(`{"name":"offline_access","protocol":"openid-connect"}`)},
		},
		Clients: []realmReconcileClient{{
			ClientID:             "c1",
			DefaultClientScopes:  []string{"s1"},
			OptionalClientScopes: []string{"offline_access"},
		}},
		Users: []realmReconcileUser{{Username: "u1", RealmRoles: []string{"r1", "offline_access"}}},
	}
}

func executorConfig(serverURL string, fixture realmReconcileFixture) realmReconcileConfig {
	return realmReconcileConfig{
		TokenEndpoint: serverURL + "/realms/master/protocol/openid-connect/token",
		AdminAPIBase:  serverURL + "/admin/realms/kubernaut-demo",
		// Same constants the production wiring uses, so the executor cells
		// mirror the wire shape the demo lane actually sends.
		AdminUsername: keycloakBootstrapAdminUsername,
		AdminPassword: keycloakBootstrapAdminPassword,
		HTTPClient:    &http.Client{},
		Fixture:       fixture,
		Writer:        os.Stderr,
	}
}

// IT-INFRA-2948-005 [BR-PLATFORM-014]: the executor authenticates against the
// master realm, applies UT-001's plan over the Keycloak Admin REST wire
// shapes, and leaves the realm converged — request/response symmetry proven
// against the fake's ground-truth wire contract (PUT links, POST role-mapping
// bodies carrying id+name, admin-cli password grant).
var _ = Describe("Realm reconciliation executor (IT-INFRA-2948-005)", func() {
	It("converges a stale realm over the Admin REST API", func() {
		fake := newFakeKeycloakAdmin()
		fake.seedStaleRealm()
		server := httptest.NewServer(fake)
		defer server.Close()

		err := reconcileLiveKeycloakRealm(context.Background(), executorConfig(server.URL, executorTestFixture()))
		Expect(err).NotTo(HaveOccurred())

		fake.withLock(func() {
			// One token per phase: fetch, apply, verify.
			Expect(fake.tokenRequests).To(HaveLen(3))
			for _, tokenReq := range fake.tokenRequests {
				Expect(tokenReq).To(ContainSubstring("grant_type=password"))
				Expect(tokenReq).To(ContainSubstring("client_id=admin-cli"))
				Expect(tokenReq).To(ContainSubstring("username=admin"))
				Expect(tokenReq).To(ContainSubstring("password=admin"))
			}

			Expect(fake.state.linkMethod).To(Equal(http.MethodPut),
				"scope links must be PUTs on the client-scopes subresource, matching Keycloak Admin REST")

			scopeNames := make([]string, 0, len(fake.state.scopes))
			for _, s := range fake.state.scopes {
				scopeNames = append(scopeNames, s["name"].(string))
			}
			Expect(scopeNames).To(ContainElement("offline_access"),
				"the missing scope entry must have been created")

			Expect(fake.state.optLinks["id-c1"]).To(ContainElement("offline_access"),
				"the console client's optional offline_access link must exist after reconciliation")

			Expect(fake.state.userRoles["id-u1"]).To(ContainElement("offline_access"),
				"the user's offline_access realm role must exist after reconciliation")

			Expect(fake.rolePosts).To(HaveLen(1))
			var posted []map[string]any
			Expect(json.Unmarshal([]byte(fake.rolePosts[0]), &posted)).To(Succeed())
			Expect(posted).To(HaveLen(1))
			Expect(posted[0]).To(HaveKeyWithValue("name", "offline_access"))
			Expect(posted[0]).To(HaveKey("id"),
				"role-mapping POST bodies must carry the role id, matching Keycloak's role representation")
		})
	})

	It("is a no-op when the realm already matches the fixture", func() {
		fake := newFakeKeycloakAdmin()
		fake.seedStaleRealm()
		server := httptest.NewServer(fake)
		defer server.Close()
		cfg := executorConfig(server.URL, executorTestFixture())

		Expect(reconcileLiveKeycloakRealm(context.Background(), cfg)).To(Succeed())
		Expect(reconcileLiveKeycloakRealm(context.Background(), cfg)).To(Succeed(),
			"the second run over a converged realm must succeed without mutations")

		fake.withLock(func() {
			var offlineCount int
			for _, s := range fake.state.scopes {
				if s["name"] == "offline_access" {
					offlineCount++
				}
			}
			Expect(offlineCount).To(Equal(1),
				"a converged rerun must not duplicate the created scope entry")
			Expect(fake.state.optLinks["id-c1"]).To(ConsistOf("offline_access"),
				"a converged rerun must not duplicate the scope link")
		})
	})
})

// IT-INFRA-2948-006 [BR-PLATFORM-014]: reconciliation is fail-closed — when a
// mutation is rejected, the executor must error rather than report success on
// a realm that is still stale (never weaken strictness).
var _ = Describe("Realm reconciliation executor fail-closed (IT-INFRA-2948-006)", func() {
	It("errors when a post-apply drift persists", func() {
		fake := newFakeKeycloakAdmin()
		fake.seedStaleRealm()
		// Stale-reverse: the live realm holds an extra default link the
		// fixture does not declare; the fake rejects the unlink. The extra
		// scope entry must exist too — real Keycloak cannot link a scope
		// that does not exist, so the GET would never surface it.
		fake.withLock(func() {
			fake.state.scopes = append(fake.state.scopes, map[string]any{"id": "id-stale-extra", "name": "stale-extra"})
			fake.state.defLinks["id-c1"] = []string{"s1", "stale-extra"}
			fake.rejectUnlink = true
		})
		server := httptest.NewServer(fake)
		defer server.Close()

		err := reconcileLiveKeycloakRealm(context.Background(), executorConfig(server.URL, executorTestFixture()))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unlink"),
			"the error must name the drift that could not be applied")
	})
})

// UT-INFRA-2948-008 [BR-PLATFORM-014]: clients whose fixture entries DECLARE
// no scope lists (k8s-api declares neither
// defaultClientScopes nor optionalClientScopes) must not be converged at
// all — Keycloak's import assigns realm-default scopes to such clients, and
// exact-set equality would strip those defaults, mutating fresh installs.
var _ = Describe("Realm reconciliation plan declared-only convergence (UT-INFRA-2948-008)", func() {
	It("plans no mutations for a client whose scope lists the fixture does not declare", func() {
		fixture := realRealmFixture()
		live := liveStateFromFixture(fixture, "")

		// Simulate Keycloak's import-time default assignment on the
		// list-less fixture client (k8s-api): optional offline_access and
		// a realm-default default scope the fixture never declares.
		k8sAPI := live.Clients["k8s-api"]
		k8sAPI.OptionalScopes["offline_access"] = struct{}{}
		k8sAPI.DefaultScopes["profile"] = struct{}{}
		live.Clients["k8s-api"] = k8sAPI

		plan, err := planRealmReconciliation(fixture, live)
		Expect(err).NotTo(HaveOccurred())

		for _, link := range plan.ScopeLinks {
			Expect(link.ClientID).NotTo(Equal("k8s-api"),
				"undeclared scope lists must keep Keycloak's import-time defaults; got mutation %v", link)
		}
	})
})

// UT-INFRA-2948-007 (CHECKPOINT W wiring proof, source-assertion precedent
// UT-INFRA-2934-002): the reconciler must be invoked by the persistent demo
// entry point, after Keycloak is ready — an unwired reconciler leaves every
// retained realm stale, the exact failure this issue fixes.
var _ = Describe("Persistent realm reconciliation wiring (UT-INFRA-2948-007)", func() {
	It("DeployKeycloakInfra reconciles the live realm on the persistent path, after readiness", func() {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "keycloak_e2e.go")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())

		// Slice from DeployKeycloakInfra's declaration to the next top-level
		// declaration (or EOF) — formatting-robust, unlike a brace-matching
		// regex that can stop at an inner closing brace.
		src := string(data)
		start := strings.Index(src, "func DeployKeycloakInfra(")
		Expect(start).To(BeNumerically(">=", 0), "DeployKeycloakInfra must exist in keycloak_e2e.go")
		end := strings.Index(src[start:], "\nfunc ")
		if end < 0 {
			end = len(src)
		} else {
			end += start
		}
		fnBody := src[start:end]

		readyIdx := strings.Index(fnBody, "waitForKeycloakReady(ctx")
		Expect(readyIdx).To(BeNumerically(">=", 0))

		// The persistent gate must be STRUCTURAL, not a substring presence
		// check: brace-match the if persistent block and require the
		// reconcile call INSIDE it, with readiness awaited BEFORE it.
		persistentIdx := strings.Index(fnBody, "if persistent {")
		Expect(persistentIdx).To(BeNumerically(">=", 0),
			"reconciliation must be gated on the persistent flag; the ephemeral FMC/Ginkgo lanes never reconcile")
		depth, blockEnd := 1, -1
		for i := persistentIdx + len("if persistent {"); i < len(fnBody) && blockEnd < 0; i++ {
			switch fnBody[i] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					blockEnd = i
				}
			}
		}
		Expect(blockEnd).To(BeNumerically(">", persistentIdx),
			"the if persistent block must close inside DeployKeycloakInfra")

		reconcileIdx := strings.Index(fnBody, "reconcilePersistentDemoRealm(ctx")
		Expect(reconcileIdx).To(BeNumerically(">", persistentIdx),
			"the reconcile call must sit inside the if persistent block, not merely after its text appears")
		Expect(reconcileIdx).To(BeNumerically("<", blockEnd),
			"the reconcile call must sit inside the if persistent block — an ungated call would mutate ephemeral FMC/Ginkgo lanes")
		Expect(readyIdx).To(BeNumerically("<", persistentIdx),
			"readiness must be awaited before reconciliation — before readiness the reconciler queries a realm that cannot answer")
	})
})
