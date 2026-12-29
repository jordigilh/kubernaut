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
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck
	. "github.com/onsi/gomega"    //nolint:revive,staticcheck
)

// [BR-PLATFORM-014][DD-TEST-021]: the live GET's server-populated noise
// (scope/mapper ids, server-added mapper config defaults, mapper list
// reordering) is captured verbatim from the live 26.6.4 spike (see
// DD-TEST-021 Context) — fixture ground truth, not hand-idealized shapes.
//
// scopeDriftFixture: two mappers, description, attributes — the fixture
// representation the reconciler converges live bodies toward.
const scopeDriftFixtureScope = `{
  "name": "roles",
  "description": "fixture description",
  "protocol": "openid-connect",
  "attributes": {"include.in.token.scope": "false"},
  "protocolMappers": [
    {"name": "realm roles", "protocol": "openid-connect",
     "protocolMapper": "oidc-usermodel-realm-role-mapper", "consentRequired": false,
     "config": {"claim.name": "realm_access.roles", "multivalued": "true"}},
    {"name": "group roles", "protocol": "openid-connect",
     "protocolMapper": "oidc-group-membership-mapper", "consentRequired": false,
     "config": {"claim.name": "groups", "full.path": "false"}}
  ]
}`

// scopeDriftLiveScope: live GET shape for the same scope — description
// drifted, mapper[realm roles] config drifted on the declared key plus a
// server-added userinfo.token.claim, mapper[group roles] missing, scope and
// mapper ids server-populated.
const scopeDriftLiveScope = `{
  "id": "id-roles",
  "name": "roles",
  "description": "stale live description",
  "protocol": "openid-connect",
  "attributes": {"include.in.token.scope": "false"},
  "protocolMappers": [
    {"id": "id-m-realm-roles", "name": "realm roles", "protocol": "openid-connect",
     "protocolMapper": "oidc-usermodel-realm-role-mapper", "consentRequired": false,
     "config": {"claim.name": "realm_access.STALE", "userinfo.token.claim": "true"}}
  ]
}`

// scopeNoiseLiveScope: live GET shape equal to the fixture on every declared
// key, plus the three noise classes: ids, a server-added config default, and
// the mapper list reordered.
const scopeNoiseLiveScope = `{
  "id": "id-roles",
  "name": "roles",
  "description": "fixture description",
  "protocol": "openid-connect",
  "attributes": {"include.in.token.scope": "false"},
  "protocolMappers": [
    {"id": "id-m-group-roles", "name": "group roles", "protocol": "openid-connect",
     "protocolMapper": "oidc-group-membership-mapper", "consentRequired": false,
     "config": {"claim.name": "groups", "full.path": "false", "userinfo.token.claim": "false"}},
    {"id": "id-m-realm-roles", "name": "realm roles", "protocol": "openid-connect",
     "protocolMapper": "oidc-usermodel-realm-role-mapper", "consentRequired": false,
     "config": {"claim.name": "realm_access.roles", "multivalued": "true", "userinfo.token.claim": "true"}}
  ]
}`

func bodyDriftFixture() realmReconcileFixture {
	fixture, err := parseRealmReconcileFixture([]byte(`{"clientScopes":[` + scopeDriftFixtureScope + `]}`))
	Expect(err).NotTo(HaveOccurred())
	return fixture
}

func liveStateWithScopeBody(scopeRaw string) liveRealmState {
	var scope struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	Expect(json.Unmarshal([]byte(scopeRaw), &scope)).To(Succeed())
	return liveRealmState{
		ClientScopeIDs: map[string]string{scope.Name: scope.ID},
		ClientScopeBodies: map[string]json.RawMessage{
			scope.Name: json.RawMessage(scopeRaw),
		},
	}
}

// bodyMutationNames renders the plan's scope-body updates assertably.
func bodyMutationNames(plan realmReconcilePlan) []string {
	out := make([]string, 0, len(plan.UpdateScopeBodies))
	for _, m := range plan.UpdateScopeBodies {
		out = append(out, "update body "+m.Scope)
	}
	sort.Strings(out)
	return out
}

// mapperMutationNames renders the plan's mapper mutations assertably.
func mapperMutationNames(plan realmReconcilePlan) []string {
	out := make([]string, 0, len(plan.ScopeMappers))
	for _, m := range plan.ScopeMappers {
		verb := "update mapper"
		if m.Create {
			verb = "create mapper"
		}
		out = append(out, verb+" "+m.Scope+"/"+m.Mapper)
	}
	sort.Strings(out)
	return out
}

// handleScopeBodyPUT serves PUT /client-scopes/{id}: record the body, replace
// the stored scope. Mirrors the live wire (DD-TEST-021) on storage — returns
// 204, stores the body's non-mapper fields, IGNORES protocolMappers (the
// stored mappers are preserved) — but is deliberately STRICTER than live on
// the request shape: a body carrying protocolMappers is rejected with 400,
// where live would silently ignore them. The reconciler strips mappers from
// the PUT body, so this path is unreachable in correct operation; reaching
// it means a regression routed mapper convergence through the scope PUT, and
// failing loudly beats live's silent non-convergence.
func (f *fakeKeycloakAdmin) handleScopeBodyPUT(w http.ResponseWriter, path, body string) {
	scopeID := strings.TrimPrefix(path, "/admin/realms/kubernaut-demo/client-scopes/")
	var updated map[string]any
	if err := json.Unmarshal([]byte(body), &updated); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for i, scope := range f.state.scopes {
		if scope["id"] == scopeID {
			// Reject BEFORE mutating state or recording the wire body: a
			// rejected PUT must leave both the stored scope and the
			// executor-asserted PUT log untouched so the failure is
			// unambiguous.
			if _, carriedMappers := updated["protocolMappers"]; carriedMappers {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"protocolMappers are ignored on scope PUT"}`))
				return
			}
			f.scopePUTBodies = append(f.scopePUTBodies, body)
			if mappers, ok := scope["protocolMappers"]; ok {
				updated["protocolMappers"] = mappers
			}
			f.state.scopes[i] = updated
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

// handleMapperModel serves the protocol-mappers sub-resource:
// POST /client-scopes/{id}/protocol-mappers/models (create) and
// PUT /client-scopes/{id}/protocol-mappers/models/{mid} (update).
func (f *fakeKeycloakAdmin) handleMapperModel(w http.ResponseWriter, r *http.Request, path, body string) {
	rest := strings.TrimPrefix(path, "/admin/realms/kubernaut-demo/client-scopes/")
	parts := strings.Split(rest, "/")
	scopeID := parts[0]
	var scope map[string]any
	for _, s := range f.state.scopes {
		if s["id"] == scopeID {
			scope = s
			break
		}
	}
	if scope == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	mappers, _ := scope["protocolMappers"].([]any)
	switch r.Method {
	case http.MethodPost:
		var mapper map[string]any
		if err := json.Unmarshal([]byte(body), &mapper); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		name, ok := mapper["name"].(string)
		if !ok || name == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"mapper body has no name"}`))
			return
		}
		mapper["id"] = "id-m-" + name
		scope["protocolMappers"] = append(mappers, mapper)
		f.mapperPOSTTargets = append(f.mapperPOSTTargets, scopeID)
		w.WriteHeader(http.StatusCreated)
	case http.MethodPut:
		if len(parts) < 4 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mapperID := parts[3]
		if f.rejectMapperUpdate {
			w.WriteHeader(http.StatusConflict)
			return
		}
		var mapper map[string]any
		if err := json.Unmarshal([]byte(body), &mapper); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for i, existing := range mappers {
			if m, ok := existing.(map[string]any); ok && m["id"] == mapperID {
				mappers[i] = mapper
				f.mapperPUTTargets = append(f.mapperPUTTargets, scopeID+"/"+mapperID)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeKeycloakAdmin) scopeByName(name string) map[string]any {
	for _, s := range f.state.scopes {
		if s["name"] == name {
			return s
		}
	}
	return nil
}

func (f *fakeKeycloakAdmin) mapperByName(scope map[string]any, name string) map[string]any {
	mappers, _ := scope["protocolMappers"].([]any)
	for _, m := range mappers {
		if mapper, ok := m.(map[string]any); ok && mapper["name"] == name {
			return mapper
		}
	}
	return nil
}

// seedBodyDriftRealm loads the fake with UT-2956-001's drifted live state:
// the roles scope at scopeDriftLiveScope plus the client/user/role
// scaffolding planRealmReconciliation requires.
func (f *fakeKeycloakAdmin) seedBodyDriftRealm() {
	var scope map[string]any
	Expect(json.Unmarshal([]byte(scopeDriftLiveScope), &scope)).To(Succeed())
	f.state.scopes = []map[string]any{scope}
	f.state.clients = []map[string]any{{"id": "id-c1", "clientId": "c1"}}
	f.state.roles = []map[string]any{{"id": "id-r1", "name": "r1"}}
	f.state.users = []map[string]any{{"id": "id-u1", "username": "u1"}}
	f.state.userRoles["id-u1"] = []string{"r1"}
}

// seedBodyConvergedRealm loads the fake with the noise-only live state:
// every fixture-declared field already converged (UT-2956-002's shape).
func (f *fakeKeycloakAdmin) seedBodyConvergedRealm() {
	var scope map[string]any
	Expect(json.Unmarshal([]byte(scopeNoiseLiveScope), &scope)).To(Succeed())
	f.state.scopes = []map[string]any{scope}
	f.state.clients = []map[string]any{{"id": "id-c1", "clientId": "c1"}}
	f.state.roles = []map[string]any{{"id": "id-r1", "name": "r1"}}
	f.state.users = []map[string]any{{"id": "id-u1", "username": "u1"}}
	f.state.userRoles["id-u1"] = []string{"r1"}
}

// UT-INFRA-2956-001 [BR-PLATFORM-014][DD-TEST-021]: stale-forward — a live
// scope body drifted on a non-mapper field, a matched mapper's declared
// config, and a missing fixture mapper must yield the three body mutation
// types with merged bodies (live base, fixture-declared overlay).
var _ = Describe("Realm body reconciliation plan stale-forward (UT-INFRA-2956-001)", func() {
	It("plans scope-body update, mapper update, and mapper create with merged bodies", func() {
		fixture := bodyDriftFixture()
		live := liveStateWithScopeBody(scopeDriftLiveScope)

		plan, err := planRealmReconciliation(fixture, live)
		Expect(err).NotTo(HaveOccurred())

		Expect(bodyMutationNames(plan)).To(ConsistOf("update body roles"),
			"the drifted description must converge via a scope-body PUT")

		Expect(mapperMutationNames(plan)).To(ConsistOf(
			"update mapper roles/realm roles",
			"create mapper roles/group roles",
		), "the drifted mapper config must update and the missing mapper must be created")

		Expect(plan.UpdateScopeBodies).To(HaveLen(1))
		var merged map[string]any
		Expect(json.Unmarshal(plan.UpdateScopeBodies[0].Body, &merged)).To(Succeed())
		Expect(merged).To(HaveKeyWithValue("description", "fixture description"),
			"the merged body overlays the fixture-declared value")
		Expect(merged).To(HaveKeyWithValue("id", "id-roles"),
			"the merged body preserves the live scope id — PUTting a body without it would be a different resource")
		Expect(merged).To(HaveKeyWithValue("name", "roles"),
			"the merged body preserves the scope name")
		Expect(merged).NotTo(HaveKey("protocolMappers"),
			"the scope-level PUT body must not carry protocolMappers — live Keycloak ignores them there (DD-TEST-021); mappers converge via their own sub-resource")

		var update scopeMapperMutation
		var create scopeMapperMutation
		for _, m := range plan.ScopeMappers {
			if m.Create {
				create = m
			} else {
				update = m
			}
		}
		Expect(update.MapperID).To(Equal("id-m-realm-roles"),
			"the mapper update targets the live mapper id")
		var mergedMapper map[string]any
		Expect(json.Unmarshal(update.Body, &mergedMapper)).To(Succeed())
		Expect(mergedMapper).To(HaveKeyWithValue("config", map[string]any{
			"claim.name": "realm_access.roles", "multivalued": "true", "userinfo.token.claim": "true",
		}), "the merged mapper config overlays fixture keys over the live config, preserving server-added defaults")
		Expect(mergedMapper).To(HaveKeyWithValue("id", "id-m-realm-roles"))

		var createdMapper map[string]any
		Expect(json.Unmarshal(create.Body, &createdMapper)).To(Succeed())
		Expect(createdMapper).To(HaveKeyWithValue("name", "group roles"))
		Expect(createdMapper).NotTo(HaveKey("id"),
			"the create body is the fixture mapper as-is; Keycloak assigns the mapper id")
	})
})

// UT-INFRA-2956-002 [BR-PLATFORM-014][DD-TEST-021]: representation noise —
// server ids, server-added mapper config defaults, and mapper reordering —
// must yield an empty plan; a naive body diff false-positives on every
// setup rerun and fails the demo bring-up for drift that does not exist.
var _ = Describe("Realm body reconciliation noise immunity (UT-INFRA-2956-002)", func() {
	It("returns an empty plan when live differs only by server-populated fields", func() {
		fixture := bodyDriftFixture()
		live := liveStateWithScopeBody(scopeNoiseLiveScope)

		plan, err := planRealmReconciliation(fixture, live)
		Expect(err).NotTo(HaveOccurred())
		Expect(plan.isEmpty()).To(BeTrue(),
			"server-populated noise must not produce mutations; got %+v", plan)
	})
})

// UT-INFRA-2956-003 [BR-PLATFORM-014][DD-TEST-021]: stale-reverse — a live
// mapper config VALUE differing on a fixture-declared key is drift; the
// subset comparison must not mask value changes.
var _ = Describe("Realm body reconciliation stale-reverse (UT-INFRA-2956-003)", func() {
	It("detects a fixture-declared config value that drifted live", func() {
		fixture := bodyDriftFixture()
		drifted := strings.Replace(scopeNoiseLiveScope, `"claim.name": "groups"`, `"claim.name": "other"`, 1)
		Expect(drifted).NotTo(Equal(scopeNoiseLiveScope), "guard: the drift edit must apply")
		live := liveStateWithScopeBody(drifted)

		plan, err := planRealmReconciliation(fixture, live)
		Expect(err).NotTo(HaveOccurred())
		Expect(mapperMutationNames(plan)).To(ConsistOf("update mapper roles/group roles"),
			"a changed declared config value must converge, not be masked by the subset rule")
	})
})

// UT-INFRA-2956-004 [BR-PLATFORM-014][DD-TEST-021]: declared-only — live
// mappers and live config keys the fixture does not declare keep Keycloak's
// defaults; body convergence must not strip them (same discipline as
// UT-INFRA-2948-008 for undeclared client scope lists).
var _ = Describe("Realm body reconciliation declared-only (UT-INFRA-2956-004)", func() {
	It("plans no mutations for live-only mappers and config keys", func() {
		fixture := bodyDriftFixture()
		extra := strings.Replace(scopeNoiseLiveScope,
			`"protocolMappers": [`,
			`"protocolMappers": [{"id": "id-m-extra", "name": "server added", "protocol": "openid-connect", "protocolMapper": "oidc-audience-mapper", "consentRequired": false, "config": {}},`, 1)
		live := liveStateWithScopeBody(extra)

		plan, err := planRealmReconciliation(fixture, live)
		Expect(err).NotTo(HaveOccurred())
		Expect(mapperMutationNames(plan)).To(BeEmpty(),
			"a live mapper absent from the fixture keeps Keycloak's default; got %+v", plan.ScopeMappers)
		Expect(bodyMutationNames(plan)).To(BeEmpty())
	})
})

// UT-INFRA-2956-007 [BR-PLATFORM-014][DD-TEST-021]: malformed shapes are
// errors on BOTH sides — fixture config that is not a JSON object, fixture
// protocolMappers that is not a list, and duplicate-name live mappers all
// fail closed; coercing any of them to "no drift" would silently skip or
// duplicate convergence.
var _ = Describe("Realm body reconciliation malformed-shape fail-closed (UT-INFRA-2956-007)", func() {
	It("errors when a fixture mapper declares a non-object config", func() {
		fixture, err := parseRealmReconcileFixture([]byte(`{"clientScopes":[{
			"name": "s", "protocolMappers": [
				{"name": "m", "protocol": "openid-connect", "protocolMapper": "x", "config": "not-an-object"}
			]}]}`))
		Expect(err).NotTo(HaveOccurred())
		live := liveStateWithScopeBody(`{"id":"id-s","name":"s","protocolMappers":[
			{"id":"id-m","name":"m","protocol":"openid-connect","protocolMapper":"x","config":{}}]}`)

		_, err = planRealmReconciliation(fixture, live)
		Expect(err).To(MatchError(ContainSubstring(`mapper "m"`)),
			"a malformed fixture config must be named in the error, never coerced to no-config")
	})

	It("errors when fixture protocolMappers is not a JSON list", func() {
		fixture, err := parseRealmReconcileFixture([]byte(`{"clientScopes":[{
			"name": "s", "protocolMappers": {"not": "a list"}}]}`))
		Expect(err).NotTo(HaveOccurred())
		live := liveStateWithScopeBody(`{"id":"id-s","name":"s","protocolMappers":[]}`)

		_, err = planRealmReconciliation(fixture, live)
		Expect(err).To(MatchError(ContainSubstring("protocolMappers")),
			"a malformed fixture protocolMappers must error, never silently skip mapper convergence")
	})

	It("errors when the live realm holds duplicate mapper names", func() {
		fixture, err := parseRealmReconcileFixture([]byte(`{"clientScopes":[{
			"name": "s", "protocolMappers": [
				{"name": "m", "protocol": "openid-connect", "protocolMapper": "x", "config": {}}
			]}]}`))
		Expect(err).NotTo(HaveOccurred())
		dup := `{"id":"id-s","name":"s","protocolMappers":[
			{"id":"id-m1","name":"m","protocol":"openid-connect","protocolMapper":"x","config":{}},
			{"id":"id-m2","name":"m","protocol":"openid-connect","protocolMapper":"x","config":{}}]}`
		live := liveStateWithScopeBody(dup)

		_, err = planRealmReconciliation(fixture, live)
		Expect(err).To(MatchError(ContainSubstring(`mapper "m"`)),
			"duplicate live mappers must error like duplicate scope names do; last-wins would PUT against the wrong mapper id")
	})

	It("errors when a fixture scope declares the same mapper name twice", func() {
		fixture, err := parseRealmReconcileFixture([]byte(`{"clientScopes":[{
			"name": "s", "protocolMappers": [
				{"name": "m", "protocol": "openid-connect", "protocolMapper": "x", "config": {}},
				{"name": "m", "protocol": "openid-connect", "protocolMapper": "y", "config": {}}
			]}]}`))
		Expect(err).NotTo(HaveOccurred())
		live := liveStateWithScopeBody(`{"id":"id-s","name":"s","protocolMappers":[
			{"id":"id-m","name":"m","protocol":"openid-connect","protocolMapper":"x","config":{}}]}`)

		_, err = planRealmReconciliation(fixture, live)
		Expect(err).To(MatchError(ContainSubstring("more than once")),
			"duplicate fixture mappers would emit two conflicting PUTs against one live mapper id; the plan must reject them")
	})

	It("errors when a fixture mapper with malformed config targets a MISSING live mapper", func() {
		fixture, err := parseRealmReconcileFixture([]byte(`{"clientScopes":[{
			"name": "s", "protocolMappers": [
				{"name": "m", "protocol": "openid-connect", "protocolMapper": "x", "config": "not-an-object"}
			]}]}`))
		Expect(err).NotTo(HaveOccurred())
		live := liveStateWithScopeBody(`{"id":"id-s","name":"s","protocolMappers":[]}`)

		_, err = planRealmReconciliation(fixture, live)
		Expect(err).To(MatchError(ContainSubstring(`mapper "m"`)),
			"the create path must fail closed at PLAN time on a malformed fixture config, not POST it and fail at apply")
	})

	It("errors when the fixture declares the same scope name twice", func() {
		_, err := parseRealmReconcileFixture([]byte(`{"clientScopes":[
			{"name": "s", "description": "A"},
			{"name": "s", "description": "B"}]}`))
		Expect(err).To(MatchError(ContainSubstring(`client scope "s" more than once`)),
			"duplicate fixture scopes make the planner converge each entry against the same live scope; the verify pass can never converge")
	})

	It("errors when the fixture declares the same client or user twice", func() {
		_, err := parseRealmReconcileFixture([]byte(`{"clients":[
			{"clientId": "c"}, {"clientId": "c"}]}`))
		Expect(err).To(MatchError(ContainSubstring(`client "c" more than once`)),
			"duplicate clients oscillate link convergence the same way duplicate scopes oscillate bodies")

		_, err = parseRealmReconcileFixture([]byte(`{"users":[
			{"username": "u"}, {"username": "u"}]}`))
		Expect(err).To(MatchError(ContainSubstring(`user "u" more than once`)),
			"duplicate users oscillate role convergence the same way duplicate scopes oscillate bodies")

		_, err = parseRealmReconcileFixture([]byte(`{"clients":[{"clientId": ""}]}`))
		Expect(err).To(MatchError(ContainSubstring("without a clientId")),
			"an empty clientId must fail at parse like an empty scope name does, not surface as a vague missing-client error at plan time")

		_, err = parseRealmReconcileFixture([]byte(`{"users":[{"username": ""}]}`))
		Expect(err).To(MatchError(ContainSubstring("without a username")),
			"an empty username must fail at parse like an empty scope name does, not surface as a vague missing-user error at plan time")
	})
})

// IT-INFRA-2956-005 [BR-PLATFORM-014][DD-TEST-021]: the executor converges
// UT-2956-001's body drift over the Keycloak Admin REST wire — scope-body
// PUT on /client-scopes/{id}, mapper PUT/POST on the protocol-mappers
// sub-resource (the only write path that converges mappers; scope-level PUT
// ignores them — live-verified, DD-TEST-021 Context).
var _ = Describe("Realm body reconciliation executor (IT-INFRA-2956-005)", func() {
	It("converges drifted scope and mapper bodies over the Admin REST API", func() {
		fake := newFakeKeycloakAdmin()
		fake.seedBodyDriftRealm()
		server := httptest.NewServer(fake)
		defer server.Close()

		fixture := bodyDriftFixture()
		fixture.Clients = []realmReconcileClient{{ClientID: "c1"}}
		fixture.Users = []realmReconcileUser{{Username: "u1", RealmRoles: []string{"r1"}}}

		Expect(reconcileLiveKeycloakRealm(context.Background(), executorConfig(server.URL, fixture))).To(Succeed())

		fake.withLock(func() {
			scope := fake.scopeByName("roles")
			Expect(scope).NotTo(BeNil(), "the roles scope must exist after reconciliation")
			Expect(scope["description"]).To(Equal("fixture description"),
				"the scope-body PUT must have converged the description")
			Expect(fake.scopePUTBodies).To(HaveLen(1),
				"exactly one scope-body PUT must have been sent")
			var putBody map[string]any
			Expect(json.Unmarshal([]byte(fake.scopePUTBodies[0]), &putBody)).To(Succeed())
			Expect(putBody).NotTo(HaveKey("protocolMappers"),
				"the wire PUT body must not carry protocolMappers; carrying them would be dead weight live silently ignores and the fake rejects")
			Expect(putBody).To(HaveKeyWithValue("id", "id-roles"),
				"the wire PUT body must address the live scope by its id")
			Expect(fake.mapperPUTTargets).To(ConsistOf("id-roles/id-m-realm-roles"),
				"the mapper update must target the protocol-mappers sub-resource with the live mapper id")
			Expect(fake.mapperPOSTTargets).To(ConsistOf("id-roles"),
				"the missing mapper must be created on the same sub-resource")

			mapper := fake.mapperByName(scope, "realm roles")
			Expect(mapper["config"]).To(HaveKeyWithValue("claim.name", "realm_access.roles"),
				"the mapper PUT must have converged the drifted config value")
			Expect(mapper["config"]).To(HaveKeyWithValue("userinfo.token.claim", "true"),
				"the merged body must preserve server-added config defaults")
			Expect(fake.mapperByName(scope, "group roles")).NotTo(BeNil(),
				"the missing fixture mapper must exist after reconciliation")
		})
	})

	It("is a no-op when bodies already match the fixture", func() {
		fake := newFakeKeycloakAdmin()
		fake.seedBodyConvergedRealm()
		server := httptest.NewServer(fake)
		defer server.Close()

		fixture := bodyDriftFixture()
		fixture.Clients = []realmReconcileClient{{ClientID: "c1"}}
		fixture.Users = []realmReconcileUser{{Username: "u1", RealmRoles: []string{"r1"}}}

		cfg := executorConfig(server.URL, fixture)
		Expect(reconcileLiveKeycloakRealm(context.Background(), cfg)).To(Succeed())
		Expect(reconcileLiveKeycloakRealm(context.Background(), cfg)).To(Succeed(),
			"a converged rerun must succeed without mutations")

		fake.withLock(func() {
			Expect(fake.scopePUTBodies).To(BeEmpty(),
				"a converged realm must not be PUT")
			Expect(fake.mapperPUTTargets).To(BeEmpty())
			Expect(fake.mapperPOSTTargets).To(BeEmpty())
		})
	})
})

// IT-INFRA-2956-006 [BR-PLATFORM-014][DD-TEST-021]: fail-closed — a rejected
// mapper PUT must error naming the scope and mapper, never report success on
// a still-stale realm.
var _ = Describe("Realm body reconciliation executor fail-closed (IT-INFRA-2956-006)", func() {
	It("errors naming scope and mapper when the mapper PUT is rejected", func() {
		fake := newFakeKeycloakAdmin()
		fake.seedBodyDriftRealm()
		fake.withLock(func() { fake.rejectMapperUpdate = true })
		server := httptest.NewServer(fake)
		defer server.Close()

		fixture := bodyDriftFixture()
		fixture.Clients = []realmReconcileClient{{ClientID: "c1"}}
		fixture.Users = []realmReconcileUser{{Username: "u1", RealmRoles: []string{"r1"}}}

		err := reconcileLiveKeycloakRealm(context.Background(), executorConfig(server.URL, fixture))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`on client scope "roles"`),
			"the error must name the drifted scope, not merely the mapper whose name contains it")
		Expect(err.Error()).To(ContainSubstring(`mapper "realm roles"`),
			"the error must name the drifted mapper")
	})
})
