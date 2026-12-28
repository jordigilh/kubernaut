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
// Convergence scope, precisely: (1) clientScope entries converge by NAME —
// a fixture scope missing from the live realm is created from its fixture
// JSON; the BODY of a scope that already exists live is not diffed or
// updated (body drift is out of scope for this reconciler; tracked in the
// follow-up registered on the issue). (2) per-client scope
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
	ClientScopeIDs map[string]string
	Clients        map[string]liveRealmClient
	Users          map[string]liveRealmUser
	RealmRoleIDs   map[string]string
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

type realmReconcilePlan struct {
	CreateClientScopes []realmReconcileScope
	ScopeLinks         []scopeLinkMutation
	UserRoles          []userRoleMutation
}

func (p realmReconcilePlan) isEmpty() bool {
	return len(p.CreateClientScopes) == 0 && len(p.ScopeLinks) == 0 && len(p.UserRoles) == 0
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
		fixture.ClientScopes = append(fixture.ClientScopes, realmReconcileScope{Name: named.Name, Raw: rawScope})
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
	parts := make([]string, 0, len(plan.CreateClientScopes)+len(plan.ScopeLinks)+len(plan.UserRoles))
	for _, scope := range plan.CreateClientScopes {
		parts = append(parts, "create client scope "+scope.Name)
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
		ClientScopeIDs: make(map[string]string),
		Clients:        make(map[string]liveRealmClient, len(cfg.Fixture.Clients)),
		Users:          make(map[string]liveRealmUser, len(cfg.Fixture.Users)),
		RealmRoleIDs:   make(map[string]string),
	}

	var scopes []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := cfg.adminAPI(ctx, http.MethodGet, "/client-scopes", "", nil, &scopes); err != nil {
		return live, fmt.Errorf("listing live client scopes: %w", err)
	}
	for _, scope := range scopes {
		live.ClientScopeIDs[scope.Name] = scope.ID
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
	var scopes []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := cfg.adminAPI(ctx, http.MethodGet, "/client-scopes", "", nil, &scopes); err != nil {
		return fmt.Errorf("re-listing live client scopes after creation: %w", err)
	}
	for _, scope := range scopes {
		live.ClientScopeIDs[scope.Name] = scope.ID
	}
	return nil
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
