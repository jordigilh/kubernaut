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
	"net/url"
	"reflect"
	"strings"
)

// [BR-PLATFORM-014]: the persistent demo realm survives setup
// reruns on the keycloak-data PVC while --import-realm runs IGNORE_EXISTING,
// so fixture grant changes never reach a retained realm — a realm
// initialized before the offline_access grant existed keeps failing console
// login with invalid_scope once the operator's oauth2-proxy requests offline_access. This reconciler converges the live
// realm to the authored fixture over the Keycloak Admin REST API (the same
// TLS-aware NodePort lane waitForKeycloakReady proves live), preserving all
// other retained state (signing keys, client secrets, credentials). It is
// fail-closed: drift it cannot express (missing live client/user/role) or a
// rejected mutation is an error, never a silent skip.
//
// Convergence scope, precisely: (1) clientScope entries converge by NAME and,
// for scopes present live with a declared fixture body, by BODY over the
// stable comparison key set — fixture-declared fields compare exactly,
// mappers compare name-keyed per declared field/config key, and
// server-populated noise (ids, server-added config defaults, mapper order)
// is ignored (DD-TEST-021). (2) per-client scope
// links and (3) per-user realm roles converge to exact set equality for
// fields the fixture DECLARES; undeclared fields keep Keycloak's
// import-time defaults.

// realmReconcileScope is one fixture clientScope entry: its name (the diff
// key) and its full representation (the POST body when the live realm lacks
// it). Raw is the realm-import shape, which is the ClientScopeRepresentation
// wire shape for the create endpoint.
type realmReconcileScope struct {
	Name string
	Raw  json.RawMessage
}

type realmReconcileClient struct {
	ClientID             string   `json:"clientId"`
	DefaultClientScopes  []string `json:"defaultClientScopes"`
	OptionalClientScopes []string `json:"optionalClientScopes"`
}

type realmReconcileUser struct {
	Username   string   `json:"username"`
	RealmRoles []string `json:"realmRoles"`
}

type realmReconcileFixture struct {
	ClientScopes []realmReconcileScope
	Clients      []realmReconcileClient
	Users        []realmReconcileUser
}

// liveRealmClient is a live client's id plus its currently linked scope
// names, keyed by name because the plan diffs names; ids are resolved at
// apply time.
type liveRealmClient struct {
	ID             string
	DefaultScopes  map[string]struct{}
	OptionalScopes map[string]struct{}
}

type liveRealmUser struct {
	ID         string
	RealmRoles map[string]struct{}
}

type liveRealmState struct {
	ClientScopeIDs    map[string]string
	ClientScopeBodies map[string]json.RawMessage
	Clients           map[string]liveRealmClient
	Users             map[string]liveRealmUser
	RealmRoleIDs      map[string]string
}

type scopeLinkMutation struct {
	ClientID string
	Scope    string
	Default  bool
	Link     bool
}

type userRoleMutation struct {
	Username string
	Role     string
	Add      bool
}

// scopeBodyMutation PUTs a merged scope body (live base, fixture-declared
// overlay) to /client-scopes/{id} — the write path for non-mapper fields;
// scope-level PUT ignores protocolMappers (DD-TEST-021).
type scopeBodyMutation struct {
	Scope string
	Body  json.RawMessage
}

// scopeMapperMutation converges one mapper: Create=false PUTs to the
// protocol-mappers sub-resource with the live mapper id; Create=true POSTs
// the fixture mapper body and Keycloak assigns the id.
type scopeMapperMutation struct {
	Scope    string
	Mapper   string
	MapperID string
	Body     json.RawMessage
	Create   bool
}

type realmReconcilePlan struct {
	CreateClientScopes []realmReconcileScope
	UpdateScopeBodies  []scopeBodyMutation
	ScopeMappers       []scopeMapperMutation
	ScopeLinks         []scopeLinkMutation
	UserRoles          []userRoleMutation
}

func (p realmReconcilePlan) isEmpty() bool {
	return len(p.CreateClientScopes) == 0 && len(p.UpdateScopeBodies) == 0 && len(p.ScopeMappers) == 0 &&
		len(p.ScopeLinks) == 0 && len(p.UserRoles) == 0
}

func createScopeNames(plan realmReconcilePlan) []string {
	out := make([]string, 0, len(plan.CreateClientScopes))
	for _, scope := range plan.CreateClientScopes {
		out = append(out, scope.Name)
	}
	return out
}

// parseRealmReconcileFixture extracts the three state classes the reconciler
// converges (clientScopes entries, client scope links, user realm roles) from
// the authored realm document.
func parseRealmReconcileFixture(data []byte) (realmReconcileFixture, error) {
	var raw struct {
		Clients      []realmReconcileClient `json:"clients"`
		ClientScopes []json.RawMessage      `json:"clientScopes"`
		Users        []realmReconcileUser   `json:"users"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return realmReconcileFixture{}, fmt.Errorf("parsing realm fixture for reconciliation: %w", err)
	}
	fixture := realmReconcileFixture{Clients: raw.Clients, Users: raw.Users}
	// Duplicate names are fail-closed at parse time for all three classes:
	// the planner indexes by name, so a duplicate makes each entry converge
	// against the same live object and the verify pass can never converge —
	// every rerun would fail with residual drift on an alternating body.
	seenScopes := make(map[string]struct{}, len(raw.ClientScopes))
	for _, rawScope := range raw.ClientScopes {
		var named struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rawScope, &named); err != nil {
			return realmReconcileFixture{}, fmt.Errorf("parsing client scope name in realm fixture: %w", err)
		}
		if named.Name == "" {
			return realmReconcileFixture{}, fmt.Errorf("realm fixture contains a client scope without a name")
		}
		if _, dup := seenScopes[named.Name]; dup {
			return realmReconcileFixture{}, fmt.Errorf("realm fixture declares client scope %q more than once", named.Name)
		}
		seenScopes[named.Name] = struct{}{}
		fixture.ClientScopes = append(fixture.ClientScopes, realmReconcileScope{Name: named.Name, Raw: rawScope})
	}
	seenClients := make(map[string]struct{}, len(raw.Clients))
	for _, client := range raw.Clients {
		if client.ClientID == "" {
			return realmReconcileFixture{}, fmt.Errorf("realm fixture contains a client without a clientId")
		}
		if _, dup := seenClients[client.ClientID]; dup {
			return realmReconcileFixture{}, fmt.Errorf("realm fixture declares client %q more than once", client.ClientID)
		}
		seenClients[client.ClientID] = struct{}{}
	}
	seenUsers := make(map[string]struct{}, len(raw.Users))
	for _, user := range raw.Users {
		if user.Username == "" {
			return realmReconcileFixture{}, fmt.Errorf("realm fixture contains a user without a username")
		}
		if _, dup := seenUsers[user.Username]; dup {
			return realmReconcileFixture{}, fmt.Errorf("realm fixture declares user %q more than once", user.Username)
		}
		seenUsers[user.Username] = struct{}{}
	}
	return fixture, nil
}

// planRealmReconciliation diffs the fixture against the live realm state and
// returns the exact mutations needed for convergence. It is pure: no I/O, no
// mutation. Missing live clients, users, or realm roles are errors — the
// reconciler must not silently skip fixture state it cannot locate.
func planRealmReconciliation(fixture realmReconcileFixture, live liveRealmState) (realmReconcilePlan, error) {
	var plan realmReconcilePlan

	// Scopes resolvable for linking: already live, or created by this plan.
	resolvable := make(map[string]bool, len(live.ClientScopeIDs)+len(fixture.ClientScopes))
	for name := range live.ClientScopeIDs {
		resolvable[name] = true
	}
	for _, scope := range fixture.ClientScopes {
		if _, ok := live.ClientScopeIDs[scope.Name]; !ok {
			plan.CreateClientScopes = append(plan.CreateClientScopes, scope)
		} else if len(scope.Raw) > 0 {
			// Present live with a declared fixture body: converge the body
			// (DD-TEST-021). A missing fetched body is fail-closed — the
			// plan cannot diff what it did not read.
			liveBody, ok := live.ClientScopeBodies[scope.Name]
			if !ok {
				return plan, fmt.Errorf("client scope %q exists live but its body was not fetched", scope.Name)
			}
			if err := plan.convergeScopeBody(scope.Name, scope.Raw, liveBody); err != nil {
				return plan, err
			}
		}
		resolvable[scope.Name] = true
	}

	for _, client := range fixture.Clients {
		liveClient, ok := live.Clients[client.ClientID]
		if !ok {
			return plan, fmt.Errorf("fixture client %q missing from the live realm", client.ClientID)
		}
		if err := plan.convergeClientLinks(client, liveClient, resolvable); err != nil {
			return plan, err
		}
	}

	for _, user := range fixture.Users {
		liveUser, ok := live.Users[user.Username]
		if !ok {
			return plan, fmt.Errorf("fixture user %q missing from the live realm", user.Username)
		}
		for _, role := range user.RealmRoles {
			if _, known := live.RealmRoleIDs[role]; !known {
				return plan, fmt.Errorf("fixture user %q references realm role %q missing from the live realm's role list", user.Username, role)
			}
		}
		plan.convergeUserRoles(user, liveUser)
	}
	return plan, nil
}

// convergeScopeBody diffs one fixture scope body against its live body over
// the stable comparison key set (DD-TEST-021) and appends mutations: every
// fixture-declared top-level field except protocolMappers compares exactly;
// mappers compare name-keyed, per fixture-declared field, with config
// compared per fixture-declared key. Server-populated noise (ids,
// server-added config keys, mapper order) is neither drift nor merged away —
// merged bodies keep the live base and overlay only fixture-declared values.
func (p *realmReconcilePlan) convergeScopeBody(scopeName string, fixtureRaw, liveRaw json.RawMessage) error {
	var fx, lv map[string]any
	if err := json.Unmarshal(fixtureRaw, &fx); err != nil {
		return fmt.Errorf("parsing fixture body for client scope %q: %w", scopeName, err)
	}
	if err := json.Unmarshal(liveRaw, &lv); err != nil {
		return fmt.Errorf("parsing live body for client scope %q: %w", scopeName, err)
	}
	if fx == nil || lv == nil {
		return fmt.Errorf("client scope %q body is not a JSON object", scopeName)
	}

	if scopeFieldsDrift(fx, lv) {
		// Base without mappers, overlaid by the fixture with mappers skipped:
		// scope-level PUT ignores protocolMappers on the live wire
		// (DD-TEST-021), and mappers converge via their own sub-resource —
		// the PUT body carries neither side's mapper list.
		body, err := json.Marshal(mergeObjects(withoutKey(lv, "protocolMappers"), fx, "protocolMappers", "id"))
		if err != nil {
			return fmt.Errorf("marshaling merged body for client scope %q: %w", scopeName, err)
		}
		p.UpdateScopeBodies = append(p.UpdateScopeBodies, scopeBodyMutation{Scope: scopeName, Body: body})
	}
	return p.convergeScopeMappers(scopeName, fx["protocolMappers"], lv["protocolMappers"])
}

// scopeFieldsDrift reports whether any fixture-declared non-mapper field
// differs from live (the fixture-declared subset rule: live-only fields are
// never drift). "id" is server-owned and skipped, mirroring mapper-level
// convergence.
func scopeFieldsDrift(fx, lv map[string]any) bool {
	for key, want := range fx {
		if key == "protocolMappers" || key == "id" {
			continue
		}
		if !reflect.DeepEqual(want, lv[key]) {
			return true
		}
	}
	return false
}

// convergeScopeMappers plans one scope's mapper mutations: name-keyed
// comparison over fixture-declared fields and config keys; a fixture mapper
// missing live is created from its fixture body. Malformed LIVE mapper
// shapes error (fail-closed symmetry with the fixture side: silently
// coercing them to "no mappers" would plan mass-creates and report
// convergence on a duplicated realm).
func (p *realmReconcilePlan) convergeScopeMappers(scopeName string, fxMappers, liveMappers any) error {
	liveByName, err := mappersByName(scopeName, liveMappers)
	if err != nil {
		return err
	}
	// Fixture-side shape validation, symmetric with the live side: a
	// malformed fixture protocolMappers value is an error, never a silent
	// "no mappers" coercion that would skip convergence.
	switch fxMappers.(type) {
	case nil, []any:
	default:
		return fmt.Errorf("fixture protocolMappers on client scope %q is not a JSON list", scopeName)
	}
	fixtureNames := make(map[string]struct{}, len(mapperList(fxMappers)))
	for _, rawMapper := range mapperList(fxMappers) {
		fxMapper, ok := rawMapper.(map[string]any)
		if !ok {
			return fmt.Errorf("client scope %q has a protocol mapper that is not a JSON object", scopeName)
		}
		name, _ := fxMapper["name"].(string)
		if name == "" {
			return fmt.Errorf("client scope %q has a protocol mapper without a name", scopeName)
		}
		if _, dup := fixtureNames[name]; dup {
			return fmt.Errorf("fixture client scope %q declares protocol mapper %q more than once", scopeName, name)
		}
		fixtureNames[name] = struct{}{}
		// Config-shape validation runs BEFORE the create/update branch: the
		// create path must fail closed at plan time on a malformed fixture
		// config, not POST it and fail at apply.
		if fxConfigRaw, has := fxMapper["config"]; has {
			if _, ok := fxConfigRaw.(map[string]any); !ok {
				return fmt.Errorf(
					"fixture mapper %q on client scope %q declares config that is not a JSON object", name, scopeName)
			}
		}
		liveMapper, ok := liveByName[name]
		if !ok {
			// Strip any fixture-declared id: Keycloak assigns the mapper id on
			// create, same server-ownership rule the update path enforces.
			body, err := json.Marshal(withoutKey(fxMapper, "id"))
			if err != nil {
				return fmt.Errorf("marshaling fixture mapper %q on client scope %q: %w", name, scopeName, err)
			}
			p.ScopeMappers = append(p.ScopeMappers, scopeMapperMutation{
				Scope: scopeName, Mapper: name, Body: body, Create: true,
			})
			continue
		}
		mutation, drift, err := mapperMutation(scopeName, name, fxMapper, liveMapper)
		if err != nil {
			return err
		}
		if drift {
			p.ScopeMappers = append(p.ScopeMappers, mutation)
		}
	}
	return nil
}

// mapperMutation compares one fixture mapper against its live counterpart and
// returns the merged-body update mutation when any fixture-declared field or
// config key drifted. Per-mapper "id" is server-owned and never compared.
func mapperMutation(scopeName, mapperName string, fxMapper, liveMapper map[string]any) (scopeMapperMutation, bool, error) {
	drift := false
	merged := mergeObjects(liveMapper, fxMapper, "id")
	for key, want := range fxMapper {
		if key == "id" || key == "config" {
			continue
		}
		if !reflect.DeepEqual(want, liveMapper[key]) {
			drift = true
		}
	}
	fxConfigRaw, fxHas := fxMapper["config"]
	if fxHas {
		// Fixture-side shape is validated before the create/update branch.
		liveConfigRaw, liveHas := liveMapper["config"]
		if liveHas {
			if _, ok := liveConfigRaw.(map[string]any); !ok {
				return scopeMapperMutation{}, false, fmt.Errorf(
					"live mapper %q on client scope %q has config that is not a JSON object", mapperName, scopeName)
			}
		}
		liveConfig, _ := liveMapper["config"].(map[string]any)
		fxConfig := fxConfigRaw.(map[string]any)
		merged["config"] = mergeObjects(liveConfig, fxConfig)
		for key, want := range fxConfig {
			if !reflect.DeepEqual(want, liveConfig[key]) {
				drift = true
			}
		}
	}
	if !drift {
		return scopeMapperMutation{}, false, nil
	}
	body, err := json.Marshal(merged)
	if err != nil {
		return scopeMapperMutation{}, false, fmt.Errorf("merging mapper %q on client scope %q: %w", mapperName, scopeName, err)
	}
	mapperID, _ := liveMapper["id"].(string)
	if mapperID == "" {
		return scopeMapperMutation{}, false, fmt.Errorf("live mapper %q on client scope %q has no id; cannot update it", mapperName, scopeName)
	}
	return scopeMapperMutation{Scope: scopeName, Mapper: mapperName, MapperID: mapperID, Body: body}, true, nil
}

// withoutKey returns a copy of m minus one key.
func withoutKey(m map[string]any, key string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k == key {
			continue
		}
		out[k] = v
	}
	return out
}

// mergeObjects copies base and overlays every key except the skipped ones,
// returning a fresh map: the merged-body semantics (live base preserved,
// fixture-declared values overlaid).
func mergeObjects(base, overlay map[string]any, skip ...string) map[string]any {
	skipSet := make(map[string]struct{}, len(skip))
	for _, key := range skip {
		skipSet[key] = struct{}{}
	}
	out := make(map[string]any, len(base)+len(overlay))
	for key, value := range base {
		out[key] = value
	}
	for key, value := range overlay {
		if _, skipped := skipSet[key]; skipped {
			continue
		}
		out[key] = value
	}
	return out
}

// mapperList normalizes a protocolMappers value into per-mapper objects.
func mapperList(v any) []any {
	list, _ := v.([]any)
	return list
}

// mappersByName indexes a protocolMappers list by mapper name; a malformed
// or nameless live mapper entry is an error, never a silent skip.
func mappersByName(scopeName string, v any) (map[string]map[string]any, error) {
	out := make(map[string]map[string]any)
	switch mappers := v.(type) {
	case nil:
		return out, nil
	case []any:
		for _, raw := range mappers {
			mapper, ok := raw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("live protocol mapper on client scope %q is not a JSON object", scopeName)
			}
			name, _ := mapper["name"].(string)
			if name == "" {
				return nil, fmt.Errorf("live protocol mapper on client scope %q has no name", scopeName)
			}
			if _, dup := out[name]; dup {
				return nil, fmt.Errorf("live protocol mapper %q appears more than once on client scope %q", name, scopeName)
			}
			out[name] = mapper
		}
	default:
		return nil, fmt.Errorf("live protocolMappers on client scope %q is not a JSON list", scopeName)
	}
	return out, nil
}

// convergeClientLinks adds link/unlink mutations for one client's default
// and optional scope sets. Only fields the fixture DECLARES are converged:
// a nil want (field absent from the fixture client) means Keycloak's
// import-time default assignment governs, so the live set is left alone —
// otherwise the reconciler would strip realm-default scopes from clients
// like k8s-api that declare no scope lists, mutating fresh installs.
// A declared list converges to exact equality.
func (p *realmReconcilePlan) convergeClientLinks(client realmReconcileClient, liveClient liveRealmClient, resolvable map[string]bool) error {
	converge := func(want []string, have map[string]struct{}, def bool) error {
		if want == nil {
			return nil
		}
		wantSet := make(map[string]struct{}, len(want))
		for _, scope := range want {
			wantSet[scope] = struct{}{}
			if !resolvable[scope] {
				return fmt.Errorf("client %q references client scope %q absent from both the live realm and the fixture", client.ClientID, scope)
			}
			if _, linked := have[scope]; !linked {
				p.ScopeLinks = append(p.ScopeLinks, scopeLinkMutation{ClientID: client.ClientID, Scope: scope, Default: def, Link: true})
			}
		}
		for scope := range have {
			if _, wanted := wantSet[scope]; !wanted {
				p.ScopeLinks = append(p.ScopeLinks, scopeLinkMutation{ClientID: client.ClientID, Scope: scope, Default: def, Link: false})
			}
		}
		return nil
	}
	if err := converge(client.DefaultClientScopes, liveClient.DefaultScopes, true); err != nil {
		return err
	}
	return converge(client.OptionalClientScopes, liveClient.OptionalScopes, false)
}

// convergeUserRoles adds add/remove role-mapping mutations for one user.
// A user whose fixture entry declares no realmRoles is left to Keycloak's
// defaults (same declared-only rule as client links). The caller has
// already verified every fixture role exists in the live realm's role list.
func (p *realmReconcilePlan) convergeUserRoles(user realmReconcileUser, liveUser liveRealmUser) {
	if user.RealmRoles == nil {
		return
	}
	wantRoles := make(map[string]struct{}, len(user.RealmRoles))
	for _, role := range user.RealmRoles {
		wantRoles[role] = struct{}{}
		if _, assigned := liveUser.RealmRoles[role]; !assigned {
			p.UserRoles = append(p.UserRoles, userRoleMutation{Username: user.Username, Role: role, Add: true})
		}
	}
	for role := range liveUser.RealmRoles {
		if _, wanted := wantRoles[role]; !wanted {
			p.UserRoles = append(p.UserRoles, userRoleMutation{Username: user.Username, Role: role, Add: false})
		}
	}
}

// describePlan renders a plan's mutations for error messages and setup logs.
func describePlan(plan realmReconcilePlan) string {
	parts := make([]string, 0,
		len(plan.CreateClientScopes)+len(plan.UpdateScopeBodies)+len(plan.ScopeMappers)+
			len(plan.ScopeLinks)+len(plan.UserRoles))
	for _, scope := range plan.CreateClientScopes {
		parts = append(parts, "create client scope "+scope.Name)
	}
	for _, body := range plan.UpdateScopeBodies {
		parts = append(parts, "update client scope "+body.Scope+" body")
	}
	for _, mapper := range plan.ScopeMappers {
		verb := "update mapper"
		if mapper.Create {
			verb = "create mapper"
		}
		parts = append(parts, fmt.Sprintf("%s %s on client scope %s", verb, mapper.Mapper, mapper.Scope))
	}
	for _, link := range plan.ScopeLinks {
		parts = append(parts, fmt.Sprintf("%s %s client scope %s:%s",
			linkKind(link.Link), link.ClientID, link.Scope, scopeLinkKind(link.Default)))
	}
	for _, role := range plan.UserRoles {
		parts = append(parts, fmt.Sprintf("%s realm role %s for user %s",
			roleKind(role.Add), role.Role, role.Username))
	}
	return strings.Join(parts, "; ")
}

// realmReconcileConfig carries everything reconcileLiveKeycloakRealm needs;
// the struct keeps the executor's signature under the 8-parameter
// anti-pattern limit. HTTPClient is required (the production wrapper passes
// the TLS-aware client; cells pass an httptest client).
type realmReconcileConfig struct {
	TokenEndpoint string
	AdminAPIBase  string
	AdminUsername string
	AdminPassword string
	HTTPClient    *http.Client
	Fixture       realmReconcileFixture
	Writer        io.Writer

	// token is the master-realm admin access token, set during
	// reconcileLiveKeycloakRealm; empty in the plan/diff unit cells.
	token string
}

func (cfg realmReconcileConfig) logf(format string, args ...any) {
	if cfg.Writer == nil {
		return
	}
	_, _ = fmt.Fprintf(cfg.Writer, format+"\n", args...)
}

// adminAPI wraps HTTP plumbing for one admin-API call with the bearer token.
func (cfg realmReconcileConfig) adminAPI(ctx context.Context, method, path, contentType string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, cfg.AdminAPIBase+path, body)
	if err != nil {
		return fmt.Errorf("building %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+cfg.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s %s returned %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body) //nolint:errcheck // drain for keep-alive; body unused
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decoding %s %s response: %w", method, path, err)
	}
	return nil
}

// fetchLiveRealmState reads the live realm's reconciliation-relevant state
// over the Admin REST API: client scopes, clients with their scope links,
// realm roles, and the fixture's users with their realm role mappings.
func (cfg realmReconcileConfig) fetchLiveRealmState(ctx context.Context) (liveRealmState, error) {
	live := liveRealmState{
		ClientScopeIDs:    make(map[string]string),
		ClientScopeBodies: make(map[string]json.RawMessage),
		Clients:           make(map[string]liveRealmClient, len(cfg.Fixture.Clients)),
		Users:             make(map[string]liveRealmUser, len(cfg.Fixture.Users)),
		RealmRoleIDs:      make(map[string]string),
	}

	// The list endpoint returns complete representations: capture the raw
	// bodies for scope-body convergence alongside the id index.
	var scopes []json.RawMessage
	if err := cfg.adminAPI(ctx, http.MethodGet, "/client-scopes", "", nil, &scopes); err != nil {
		return live, fmt.Errorf("listing live client scopes: %w", err)
	}
	if err := indexScopeEntries(scopes, live.ClientScopeIDs, live.ClientScopeBodies); err != nil {
		return live, fmt.Errorf("parsing live client scopes: %w", err)
	}

	var clients []struct {
		ID       string `json:"id"`
		ClientID string `json:"clientId"`
	}
	if err := cfg.adminAPI(ctx, http.MethodGet, "/clients", "", nil, &clients); err != nil {
		return live, fmt.Errorf("listing live clients: %w", err)
	}
	clientIDFor := make(map[string]string, len(clients))
	for _, client := range clients {
		clientIDFor[client.ClientID] = client.ID
	}
	for _, fixtureClient := range cfg.Fixture.Clients {
		id, ok := clientIDFor[fixtureClient.ClientID]
		if !ok {
			continue // planRealmReconciliation fails loudly on the missing client
		}
		defaults, optionals, err := cfg.fetchClientScopeLinks(ctx, fixtureClient.ClientID, id)
		if err != nil {
			return live, err
		}
		live.Clients[fixtureClient.ClientID] = liveRealmClient{
			ID:             id,
			DefaultScopes:  defaults,
			OptionalScopes: optionals,
		}
	}

	var roles []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := cfg.adminAPI(ctx, http.MethodGet, "/roles", "", nil, &roles); err != nil {
		return live, fmt.Errorf("listing live realm roles: %w", err)
	}
	for _, role := range roles {
		live.RealmRoleIDs[role.Name] = role.ID
	}

	for _, fixtureUser := range cfg.Fixture.Users {
		liveUser, err := cfg.fetchLiveUser(ctx, fixtureUser.Username)
		if err != nil {
			return live, err
		}
		if liveUser == nil {
			continue // planRealmReconciliation fails loudly on the missing user
		}
		live.Users[fixtureUser.Username] = *liveUser
	}
	return live, nil
}

// fetchClientScopeLinks reads one client's linked default and optional scope
// names from the Admin REST API.
func (cfg realmReconcileConfig) fetchClientScopeLinks(ctx context.Context, clientID, clientUUID string) (map[string]struct{}, map[string]struct{}, error) {
	defaults := make(map[string]struct{})
	optionals := make(map[string]struct{})
	for _, kind := range []struct {
		path string
		into map[string]struct{}
	}{
		{"/clients/" + clientUUID + "/" + scopeLinkKind(true) + "-client-scopes", defaults},
		{"/clients/" + clientUUID + "/" + scopeLinkKind(false) + "-client-scopes", optionals},
	} {
		var linked []struct {
			Name string `json:"name"`
		}
		if err := cfg.adminAPI(ctx, http.MethodGet, kind.path, "", nil, &linked); err != nil {
			return nil, nil, fmt.Errorf("listing client %q scope links: %w", clientID, err)
		}
		for _, scope := range linked {
			kind.into[scope.Name] = struct{}{}
		}
	}
	return defaults, optionals, nil
}

// fetchLiveUser reads one fixture user's live id and realm role mappings.
// A nil result means the user does not exist in the live realm.
func (cfg realmReconcileConfig) fetchLiveUser(ctx context.Context, username string) (*liveRealmUser, error) {
	var users []struct {
		ID string `json:"id"`
	}
	if err := cfg.adminAPI(ctx, http.MethodGet, "/users?username="+url.QueryEscape(username)+"&exact=true", "", nil, &users); err != nil {
		return nil, fmt.Errorf("looking up live user %q: %w", username, err)
	}
	if len(users) == 0 {
		return nil, nil
	}
	var mapped []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := cfg.adminAPI(ctx, http.MethodGet, "/users/"+users[0].ID+"/role-mappings/realm", "", nil, &mapped); err != nil {
		return nil, fmt.Errorf("listing realm roles for live user %q: %w", username, err)
	}
	roleNames := make(map[string]struct{}, len(mapped))
	for _, role := range mapped {
		roleNames[role.Name] = struct{}{}
	}
	return &liveRealmUser{ID: users[0].ID, RealmRoles: roleNames}, nil
}

// apply executes the plan's mutations over the Admin REST API.
func (cfg realmReconcileConfig) apply(ctx context.Context, plan realmReconcilePlan, live liveRealmState) error {
	if err := cfg.applyScopeCreations(ctx, plan, &live); err != nil {
		return err
	}
	if err := cfg.applyScopeBodyUpdates(ctx, plan, live); err != nil {
		return err
	}
	if err := cfg.applyScopeMappers(ctx, plan, live); err != nil {
		return err
	}
	if err := cfg.applyScopeLinks(ctx, plan, live); err != nil {
		return err
	}
	return cfg.applyUserRoles(ctx, plan, live)
}

// applyScopeCreations creates missing clientScope entries from the fixture
// JSON, then re-resolves scope ids so links to fresh scopes resolve.
func (cfg realmReconcileConfig) applyScopeCreations(ctx context.Context, plan realmReconcilePlan, live *liveRealmState) error {
	for _, scope := range plan.CreateClientScopes {
		if err := cfg.adminAPI(ctx, http.MethodPost, "/client-scopes", "application/json", strings.NewReader(string(scope.Raw)), nil); err != nil {
			return fmt.Errorf("creating client scope %q: %w", scope.Name, err)
		}
		cfg.logf("  ✅ created client scope %s", scope.Name)
	}
	if len(plan.CreateClientScopes) == 0 {
		return nil
	}
	var scopes []json.RawMessage
	if err := cfg.adminAPI(ctx, http.MethodGet, "/client-scopes", "", nil, &scopes); err != nil {
		return fmt.Errorf("re-listing live client scopes after creation: %w", err)
	}
	if err := indexScopeEntries(scopes, live.ClientScopeIDs, live.ClientScopeBodies); err != nil {
		return fmt.Errorf("parsing live client scopes after creation: %w", err)
	}
	return nil
}

// indexScopeEntries folds a /client-scopes listing into the id index and the
// body map, keeping the raw representation so body convergence never depends
// on a lossy re-encode. Nameless or duplicate-name entries error: last-wins
// indexing could pair one entry's id with another's body and PUT against the
// wrong resource.
func indexScopeEntries(entries []json.RawMessage, ids map[string]string, bodies map[string]json.RawMessage) error {
	seen := make(map[string]struct{}, len(entries))
	for _, raw := range entries {
		var scope struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &scope); err != nil {
			return fmt.Errorf("parsing client scope entry: %w", err)
		}
		if scope.Name == "" {
			return fmt.Errorf("live client scope entry %q has no name", scope.ID)
		}
		if _, dup := seen[scope.Name]; dup {
			return fmt.Errorf("live client scope %q appears more than once in the listing", scope.Name)
		}
		seen[scope.Name] = struct{}{}
		ids[scope.Name] = scope.ID
		bodies[scope.Name] = raw
	}
	return nil
}

// applyScopeBodyUpdates PUTs merged scope bodies (non-mapper fields; the
// mapper sub-resource handles mappers — DD-TEST-021).
func (cfg realmReconcileConfig) applyScopeBodyUpdates(ctx context.Context, plan realmReconcilePlan, live liveRealmState) error {
	for _, update := range plan.UpdateScopeBodies {
		scopeID, ok := live.ClientScopeIDs[update.Scope]
		if !ok {
			return fmt.Errorf("client scope %q has no live id; cannot update its body", update.Scope)
		}
		if err := cfg.adminAPI(ctx, http.MethodPut, "/client-scopes/"+scopeID, "application/json",
			strings.NewReader(string(update.Body)), nil); err != nil {
			return fmt.Errorf("updating client scope %q body: %w", update.Scope, err)
		}
		cfg.logf("  ✅ updated client scope %s body", update.Scope)
	}
	return nil
}

// applyScopeMappers converges protocol mappers over the protocol-mappers
// sub-resource: PUT updates a matched mapper, POST creates a missing one.
func (cfg realmReconcileConfig) applyScopeMappers(ctx context.Context, plan realmReconcilePlan, live liveRealmState) error {
	for _, m := range plan.ScopeMappers {
		scopeID, ok := live.ClientScopeIDs[m.Scope]
		if !ok {
			return fmt.Errorf("client scope %q has no live id; cannot %s mapper %q", m.Scope, mapperVerb(m.Create), m.Mapper)
		}
		if m.Create {
			if err := cfg.adminAPI(ctx, http.MethodPost, "/client-scopes/"+scopeID+"/protocol-mappers/models",
				"application/json", strings.NewReader(string(m.Body)), nil); err != nil {
				return fmt.Errorf("creating mapper %q on client scope %q: %w", m.Mapper, m.Scope, err)
			}
			cfg.logf("  ✅ created mapper %s on client scope %s", m.Mapper, m.Scope)
			continue
		}
		if err := cfg.adminAPI(ctx, http.MethodPut, "/client-scopes/"+scopeID+"/protocol-mappers/models/"+m.MapperID,
			"application/json", strings.NewReader(string(m.Body)), nil); err != nil {
			return fmt.Errorf("updating mapper %q on client scope %q: %w", m.Mapper, m.Scope, err)
		}
		cfg.logf("  ✅ updated mapper %s on client scope %s", m.Mapper, m.Scope)
	}
	return nil
}

func mapperVerb(create bool) string {
	if create {
		return "create"
	}
	return "update"
}

// applyScopeLinks links and unlinks client scope mappings.
func (cfg realmReconcileConfig) applyScopeLinks(ctx context.Context, plan realmReconcilePlan, live liveRealmState) error {
	for _, link := range plan.ScopeLinks {
		kind := scopeLinkKind(link.Default)
		liveClient, ok := live.Clients[link.ClientID]
		if !ok {
			return fmt.Errorf("client %q missing from the fetched live state; cannot %s its scope links", link.ClientID, linkKind(link.Link))
		}
		scopeID, ok := live.ClientScopeIDs[link.Scope]
		if !ok {
			return fmt.Errorf("client scope %q has no live id after creation; cannot %s it on client %q", link.Scope, linkKind(link.Link), link.ClientID)
		}
		method := http.MethodPut
		if !link.Link {
			method = http.MethodDelete
		}
		if err := cfg.adminAPI(ctx, method, "/clients/"+liveClient.ID+"/"+kind+"-client-scopes/"+scopeID, "", nil, nil); err != nil {
			return fmt.Errorf("%s %s client scope %q on client %q: %w", linkKind(link.Link), kind, link.Scope, link.ClientID, err)
		}
		cfg.logf("  ✅ %s %s client scope %s %s:%s", linkKind(link.Link), kind, link.Scope, link.ClientID, scopeID)
	}
	return nil
}

// applyUserRoles adds and removes user realm-role mappings.
func (cfg realmReconcileConfig) applyUserRoles(ctx context.Context, plan realmReconcilePlan, live liveRealmState) error {
	for _, role := range plan.UserRoles {
		liveUser, ok := live.Users[role.Username]
		if !ok {
			return fmt.Errorf("user %q missing from the fetched live state; cannot %s their realm roles", role.Username, roleKind(role.Add))
		}
		roleID, ok := live.RealmRoleIDs[role.Role]
		if !ok {
			return fmt.Errorf("realm role %q has no live id; cannot %s it for user %q", role.Role, roleKind(role.Add), role.Username)
		}
		body, err := json.Marshal([]map[string]string{{"id": roleID, "name": role.Role}})
		if err != nil {
			return fmt.Errorf("marshaling role mapping for %q: %w", role.Role, err)
		}
		method := http.MethodPost
		if !role.Add {
			method = http.MethodDelete
		}
		if err := cfg.adminAPI(ctx, method, "/users/"+liveUser.ID+"/role-mappings/realm", "application/json", strings.NewReader(string(body)), nil); err != nil {
			return fmt.Errorf("%s realm role %q for user %q: %w", roleKind(role.Add), role.Role, role.Username, err)
		}
		cfg.logf("  ✅ %s realm role %s for user %s", roleKind(role.Add), role.Role, role.Username)
	}
	return nil
}

func linkKind(link bool) string {
	if link {
		return "link"
	}
	return "unlink"
}

// scopeLinkKind maps the plan's Default flag onto the Admin REST path
// segment for the two link kinds.
func scopeLinkKind(def bool) string {
	if def {
		return "default"
	}
	return "optional"
}

func roleKind(add bool) string {
	if add {
		return "add"
	}
	return "remove"
}

// obtainAdminToken fetches a fresh master-realm admin token and returns an
// updated config carrying it. The data flow is explicit by construction: a
// future refactor moving token refresh into a helper cannot silently mutate
// a stale copy — the caller must use the returned config.
func obtainAdminToken(ctx context.Context, cfg realmReconcileConfig) (realmReconcileConfig, error) {
	token, err := GetKeycloakPasswordToken(ctx, KeycloakUserTokenConfig{
		HTTPClient:    cfg.HTTPClient,
		TokenEndpoint: cfg.TokenEndpoint,
		ClientID:      "admin-cli",
		Username:      cfg.AdminUsername,
		Password:      cfg.AdminPassword,
	})
	if err != nil {
		return cfg, fmt.Errorf("obtaining Keycloak admin token for realm reconciliation: %w", err)
	}
	cfg.token = token
	return cfg, nil
}

// reconcileLiveKeycloakRealm converges the live realm to the fixture: fetch
// state, plan the diff, apply it, then re-fetch and verify — any residual
// drift is an error (fail-closed, never weaken strictness).
func reconcileLiveKeycloakRealm(ctx context.Context, cfg realmReconcileConfig) error {
	// A fresh token per phase (fetch, apply, verify): the master realm's
	// access-token lifespan is short (60s default), so no token is reused
	// across phases. Each phase still uses ONE token for its whole duration;
	// a single very large phase could in principle outlive it, an accepted
	// bound at this reconciler's plan sizes (bounded by the fixture's
	// client/user count).
	var err error
	if cfg, err = obtainAdminToken(ctx, cfg); err != nil {
		return err
	}
	live, err := cfg.fetchLiveRealmState(ctx)
	if err != nil {
		return fmt.Errorf("reading live realm state: %w", err)
	}
	plan, err := planRealmReconciliation(cfg.Fixture, live)
	if err != nil {
		return fmt.Errorf("planning realm reconciliation: %w", err)
	}
	if plan.isEmpty() {
		cfg.logf("  ✅ live realm already matches the fixture (no reconciliation needed)")
		return nil
	}
	cfg.logf("  ⏳ reconciling persistent demo realm: %s", describePlan(plan))

	if cfg, err = obtainAdminToken(ctx, cfg); err != nil {
		return err
	}
	if err := cfg.apply(ctx, plan, live); err != nil {
		return fmt.Errorf("applying realm reconciliation: %w", err)
	}

	// Verify convergence by re-reading the live realm: a partially applied
	// plan must fail loudly, not report success on a still-stale realm.
	if cfg, err = obtainAdminToken(ctx, cfg); err != nil {
		return err
	}
	after, err := cfg.fetchLiveRealmState(ctx)
	if err != nil {
		return fmt.Errorf("re-reading live realm state after reconciliation: %w", err)
	}
	residual, err := planRealmReconciliation(cfg.Fixture, after)
	if err != nil {
		return fmt.Errorf("verifying realm reconciliation: %w", err)
	}
	if !residual.isEmpty() {
		return fmt.Errorf("realm still drifted after reconciliation: %s", describePlan(residual))
	}
	cfg.logf("  ✅ live realm reconciled to the fixture")
	return nil
}

// reconcilePersistentDemoRealm is the production wiring for the persistent
// demo path (DeployKeycloakInfra, BR-PLATFORM-014): it reconciles the
// retained kubernaut-demo realm against keycloakRealmDemoJSON after Keycloak
// is ready. hostPort is the NodePort host port (already DemoHostPort-mapped
// by callers).
func reconcilePersistentDemoRealm(ctx context.Context, hostPort int, kubeconfigPath string, writer io.Writer) error {
	fixture, err := parseRealmReconcileFixture([]byte(keycloakRealmDemoJSON))
	if err != nil {
		return fmt.Errorf("parsing realm fixture for live reconciliation: %w", err)
	}
	client, err := keycloakHTTPClient(nil, kubeconfigPath)
	if err != nil {
		return fmt.Errorf("building TLS-aware client for realm reconciliation: %w", err)
	}
	cfg := realmReconcileConfig{
		TokenEndpoint: fmt.Sprintf("https://localhost:%d/realms/master/protocol/openid-connect/token", hostPort),
		AdminAPIBase:  fmt.Sprintf("https://localhost:%d/admin/realms/kubernaut-demo", hostPort),
		AdminUsername: keycloakBootstrapAdminUsername,
		AdminPassword: keycloakBootstrapAdminPassword,
		HTTPClient:    client,
		Fixture:       fixture,
		Writer:        writer,
	}
	return reconcileLiveKeycloakRealm(ctx, cfg)
}
