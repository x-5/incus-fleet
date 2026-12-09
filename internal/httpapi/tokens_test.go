package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/mickeyzzc/incus-fleet/internal/answerprofiles"
	"github.com/mickeyzzc/incus-fleet/internal/assets"
	"github.com/mickeyzzc/incus-fleet/internal/auth"
	"github.com/mickeyzzc/incus-fleet/internal/config"
	"github.com/mickeyzzc/incus-fleet/internal/mesh"
	"github.com/mickeyzzc/incus-fleet/internal/migrations"
	"github.com/mickeyzzc/incus-fleet/internal/plugin"
	"github.com/mickeyzzc/incus-fleet/internal/store"
	"github.com/mickeyzzc/incus-fleet/internal/testutil/incusfake"
)

// scopedAuthFixture wires one shared SQLite store for both the HTTP handlers
// and the authenticator's user and token stores.
func scopedAuthFixture(t *testing.T, source *incusfake.Server, mutate func(*Deps)) (*apiFixture, *auth.Authenticator, *auth.StoreAdapter) {
	t.Helper()

	if source == nil {
		source = &incusfake.Server{}
	}
	st, err := store.Open(context.Background(), "sqlite", ":memory:")
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	adapter := auth.NewStoreAdapter(st)
	authn := auth.New("secret", time.Hour,
		auth.WithUserStore(adapter),
		auth.WithTokenStore(adapter),
		auth.WithPasswordHasher(cheapTestHasher{}),
	)

	f := newAPIFixtureWithDeps(t, source, &incusfake.Server{}, authn, func(d *Deps) {
		d.Store = st
		d.Assets = assets.New(st, d.Instances)
		d.AnswerProfiles = answerprofiles.New(st)
		d.Migrations = migrations.New(d.Clusters, st, d.Logger, migrations.WithRunTimeout(30*time.Second))
		if mutate != nil {
			mutate(d)
		}
	})
	f.store = st

	return f, authn, adapter
}

type cheapTestHasher struct{}

func (cheapTestHasher) Hash(password string) (string, error) { return "hash:" + password, nil }
func (cheapTestHasher) Verify(password, hash string) bool    { return hash == "hash:"+password }

func seedAccount(t *testing.T, adapter *auth.StoreAdapter, id, username string, role auth.Role) {
	t.Helper()

	now := time.Now().UTC()
	user := &auth.User{
		ID:           id,
		Username:     username,
		Role:         role,
		PasswordHash: "hash:correct-horse-9",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := adapter.CreateUser(context.Background(), user); err != nil {
		t.Fatalf("CreateUser(%s) error = %v", username, err)
	}
}

func mintToken(t *testing.T, authn *auth.Authenticator, userID, username string, scopes ...auth.Scope) (*auth.APIToken, string) {
	t.Helper()

	token, secret, err := authn.CreateAPIToken(context.Background(), auth.CreateTokenRequest{
		Name:     "tok-" + username,
		UserID:   userID,
		Username: username,
		Scopes:   scopes,
	})
	if err != nil {
		t.Fatalf("CreateAPIToken() error = %v", err)
	}

	return token, secret
}

func TestCoreRoutesAcceptScopedAPITokens(t *testing.T) {
	source := &incusfake.Server{
		Instance:  testContainer("web"),
		Instances: []api.InstanceFull{{Instance: *testContainer("web")}},
	}
	f, authn, adapter := scopedAuthFixture(t, source, nil)
	seedAccount(t, adapter, "u-alice", "alice", auth.RoleAdmin)

	_, readClusters := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadClusters)
	_, writeClusters := mintToken(t, authn, "u-alice", "alice", auth.ScopeWriteClusters)
	_, readInstances := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadInstances)
	_, writeInstances := mintToken(t, authn, "u-alice", "alice", auth.ScopeWriteInstances)
	_, readAgents := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadAgents)
	_, writeAgents := mintToken(t, authn, "u-alice", "alice", auth.ScopeWriteAgents)
	_, readMetrics := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadMetrics)
	_, readAudit := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadAudit)
	_, readAssets := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadAssets)
	_, writeAssets := mintToken(t, authn, "u-alice", "alice", auth.ScopeWriteAssets)
	_, readMigrations := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadMigrations)
	_, writeMigrations := mintToken(t, authn, "u-alice", "alice", auth.ScopeWriteMigrations)
	_, readUsers := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadUsers)
	_, writeUsers := mintToken(t, authn, "u-alice", "alice", auth.ScopeWriteUsers)

	cases := []struct {
		name   string
		method string
		path   string
		body   any
		bearer string
		want   int
	}{
		// Clusters
		{"read clusters allowed", http.MethodGet, "/api/v1/clusters", nil, readClusters, http.StatusOK},
		{"read cluster detail allowed", http.MethodGet, "/api/v1/clusters/c1", nil, readClusters, http.StatusOK},
		{"read clusters cannot reconnect", http.MethodPost, "/api/v1/clusters/c1/reconnect", nil, readClusters, http.StatusForbidden},
		{"read clusters cannot list instances", http.MethodGet, "/api/v1/instances", nil, readClusters, http.StatusForbidden},
		{"write clusters implies read", http.MethodGet, "/api/v1/clusters", nil, writeClusters, http.StatusOK},
		{"write clusters can reconnect", http.MethodPost, "/api/v1/clusters/c1/reconnect", nil, writeClusters, http.StatusOK},

		// Instances and interactive console protection
		{"read instances allowed", http.MethodGet, "/api/v1/instances", nil, readInstances, http.StatusOK},
		{"read cluster instances allowed", http.MethodGet, "/api/v1/clusters/c1/instances", nil, readInstances, http.StatusOK},
		{"read instance detail allowed", http.MethodGet, "/api/v1/clusters/c1/instances/web", nil, readInstances, http.StatusOK},
		{"read instances cannot mutate state", http.MethodPost, "/api/v1/clusters/c1/instances/web/state", map[string]any{"action": "stop"}, readInstances, http.StatusForbidden},
		{"read instances cannot open exec", http.MethodGet, "/api/v1/clusters/c1/instances/web/exec", nil, readInstances, http.StatusForbidden},
		{"read instances cannot open console", http.MethodGet, "/api/v1/clusters/c1/instances/web/console", nil, readInstances, http.StatusForbidden},
		{"write instances implies read", http.MethodGet, "/api/v1/instances", nil, writeInstances, http.StatusOK},
		{"write instances can batch power", http.MethodPost, "/api/v1/batch/power", map[string]any{"targets": []map[string]string{{"cluster": "c1", "instance": "web"}}, "action": "stop"}, writeInstances, http.StatusOK},

		// Agents and tasks
		{"read agents allowed", http.MethodGet, "/api/v1/agents", nil, readAgents, http.StatusOK},
		{"read tasks allowed", http.MethodGet, "/api/v1/tasks", nil, readAgents, http.StatusOK},
		{"read agents cannot enqueue task", http.MethodPost, "/api/v1/tasks", map[string]any{"cluster": "c1", "member": "test-node", "type": "agent.snapshot"}, readAgents, http.StatusForbidden},
		{"write agents can enqueue task", http.MethodPost, "/api/v1/tasks", map[string]any{"cluster": "c1", "member": "test-node", "type": "agent.snapshot"}, writeAgents, http.StatusAccepted},

		// Metrics and logs
		{"read metrics reaches query handler", http.MethodGet, "/api/v1/metrics/query", nil, readMetrics, http.StatusServiceUnavailable},
		{"read metrics reaches logs handler", http.MethodGet, "/api/v1/logs/query?query=*", nil, readMetrics, http.StatusServiceUnavailable},
		{"read metrics allowed on cluster traffic", http.MethodGet, "/api/v1/clusters/c1/traffic", nil, readMetrics, http.StatusOK},
		{"read metrics allowed on instance metrics", http.MethodGet, "/api/v1/clusters/c1/instances/web/metrics", nil, readMetrics, http.StatusOK},
		{"read metrics cannot read audit", http.MethodGet, "/api/v1/audit", nil, readMetrics, http.StatusForbidden},

		// Audit
		{"read audit allowed", http.MethodGet, "/api/v1/audit", nil, readAudit, http.StatusOK},
		{"read audit export allowed", http.MethodGet, "/api/v1/audit/export", nil, readAudit, http.StatusOK},

		// Assets
		{"read keys allowed", http.MethodGet, "/api/v1/keys", nil, readAssets, http.StatusOK},
		{"read scripts allowed", http.MethodGet, "/api/v1/scripts", nil, readAssets, http.StatusOK},
		{"read answer profiles allowed", http.MethodGet, "/api/v1/answer-profiles", nil, readAssets, http.StatusOK},
		{"read assets cannot create key", http.MethodPost, "/api/v1/keys", map[string]any{"name": "k", "public_key": "ssh-ed25519 AAAA"}, readAssets, http.StatusForbidden},
		{"write assets can create key", http.MethodPost, "/api/v1/keys", map[string]any{"name": "k", "public_key": "ssh-ed25519 AAAA"}, writeAssets, http.StatusCreated},

		// Migrations
		{"read migrations allowed", http.MethodGet, "/api/v1/migrations", nil, readMigrations, http.StatusOK},
		{"read migrations cannot submit", http.MethodPost, "/api/v1/migrations", map[string]any{}, readMigrations, http.StatusForbidden},
		{"write migrations reaches handler", http.MethodPost, "/api/v1/migrations", map[string]any{}, writeMigrations, http.StatusBadRequest},

		// Users
		{"read users allowed", http.MethodGet, "/api/v1/users", nil, readUsers, http.StatusOK},
		{"read users cannot create user", http.MethodPost, "/api/v1/users", map[string]any{"username": "u2", "password": "correct-horse-9"}, readUsers, http.StatusForbidden},
		{"write users implies read", http.MethodGet, "/api/v1/users", nil, writeUsers, http.StatusOK},
		{"write users can create user", http.MethodPost, "/api/v1/users", map[string]any{"username": "api-created", "password": "correct-horse-9", "role": "viewer"}, writeUsers, http.StatusCreated},

		// Retired bootstrap token and unknown token are rejected
		{"retired bootstrap token rejected", http.MethodGet, "/api/v1/clusters", nil, "secret", http.StatusUnauthorized},
		{"unknown api token rejected", http.MethodGet, "/api/v1/clusters", nil, "fleet_pat_bogus", http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.request(t, tc.method, tc.path, tc.body, nil, tc.bearer)
			if rec.Code != tc.want {
				t.Fatalf("%s %s = %d body=%s, want %d", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
			}
		})
	}

	// Confirm the task enqueued by the API token recorded the principal's
	// username instead of falling back to "unknown".
	tasks, err := f.store.ListHostTasks(context.Background(), "c1", "test-node", 10)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ListHostTasks = %#v, %v", tasks, err)
	}
	if tasks[0].CreatedBy != "alice" {
		t.Fatalf("task CreatedBy = %q, want alice", tasks[0].CreatedBy)
	}
}

func TestScopedAPITokenExpiredAndWebSocketAndMesh(t *testing.T) {
	stub := incusfake.NewWebsocketStub()
	defer stub.Close()

	source := &incusfake.Server{
		Instance:  &api.Instance{Name: "web"},
		Operation: stub.Operation(),
	}
	m, err := mesh.New(mesh.Config{
		Enabled: true, NodeID: "app-a", Address: "127.0.0.1:0",
		ControlAddress: "127.0.0.1:0", DataDir: t.TempDir(), Secret: "secret",
		Peers: []mesh.Peer{{ID: "app-a", Address: "127.0.0.1:19510", ControlAddress: "127.0.0.1:19511"}},
	}, nil)
	if err != nil {
		t.Fatalf("mesh.New() error = %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })

	f, authn, adapter := scopedAuthFixture(t, source, func(d *Deps) {
		d.Mesh = m
	})
	seedAccount(t, adapter, "u-alice", "alice", auth.RoleAdmin)

	// Expired API token must be rejected with 401 token_expired.
	_, expiredSecret, err := authn.CreateAPIToken(context.Background(), auth.CreateTokenRequest{
		Name: "exp", UserID: "u-alice", Username: "alice",
		Scopes: []auth.Scope{auth.ScopeReadClusters},
		TTL:    time.Nanosecond,
	})
	if err != nil {
		t.Fatalf("CreateAPIToken() error = %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	rec := f.request(t, http.MethodGet, "/api/v1/clusters", nil, nil, expiredSecret)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "token_expired") {
		t.Fatalf("expired token = %d body=%s, want 401 token_expired", rec.Code, rec.Body.String())
	}

	// Mesh routes enforce read:clusters and write:clusters.
	_, readClusters := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadClusters)
	_, writeClusters := mintToken(t, authn, "u-alice", "alice", auth.ScopeWriteClusters)
	if got := f.request(t, http.MethodGet, "/api/v1/mesh/status", nil, nil, readClusters); got.Code != http.StatusOK {
		t.Fatalf("mesh status with read:clusters = %d body=%s", got.Code, got.Body.String())
	}
	if got := f.request(t, http.MethodPost, "/api/v1/mesh/join", map[string]any{}, nil, readClusters); got.Code != http.StatusForbidden {
		t.Fatalf("mesh join with read:clusters = %d, want 403", got.Code)
	}
	if got := f.request(t, http.MethodPost, "/api/v1/mesh/join", map[string]any{}, nil, writeClusters); got.Code != http.StatusBadRequest {
		t.Fatalf("mesh join with write:clusters = %d, want 400 (past auth)", got.Code)
	}

	// WebSocket console accepts an API token holding write:instances.
	_, writeInstances := mintToken(t, authn, "u-alice", "alice", auth.ScopeWriteInstances)
	server := f.wsServer(t)
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/v1/clusters/c1/instances/web/console"
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer " + writeInstances}})
	if err != nil {
		t.Fatalf("dial console with write:instances token: %v", err)
	}
	_ = conn.Close()
}

func TestAPITokenSelfManagement(t *testing.T) {
	f, authn, adapter := scopedAuthFixture(t, nil, nil)
	seedAccount(t, adapter, "u-alice", "alice", auth.RoleAdmin)
	seedAccount(t, adapter, "u-bob", "bob", auth.RoleViewer)

	aliceToken, aliceSecret := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadOwnTokens, auth.ScopeWriteClusters)
	bobToken, _ := mintToken(t, authn, "u-bob", "bob", auth.ScopeReadOwnTokens, auth.ScopeReadClusters)
	_, noSelfScope := mintToken(t, authn, "u-alice", "alice", auth.ScopeReadClusters)

	// Without read:own-tokens the token management endpoints are forbidden.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/tokens"},
		{http.MethodPost, "/api/v1/tokens"},
		{http.MethodDelete, "/api/v1/tokens/" + aliceToken.ID},
	} {
		rec := f.request(t, tc.method, tc.path, map[string]any{"name": "x", "scopes": []string{"read:clusters"}}, nil, noSelfScope)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("token without read:own-tokens %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// Even when owned by an admin user, an API token only lists its own user's tokens.
	list := f.request(t, http.MethodGet, "/api/v1/tokens", nil, nil, aliceSecret)
	if list.Code != http.StatusOK {
		t.Fatalf("token GET /tokens = %d body=%s", list.Code, list.Body.String())
	}
	var listed struct {
		Tokens []apiTokenResponse `json:"tokens"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, tok := range listed.Tokens {
		if tok.UserID != "u-alice" {
			t.Fatalf("token list leaked another user's token: %+v", tok)
		}
	}
	if len(listed.Tokens) != 2 {
		t.Fatalf("alice token count = %d, want 2", len(listed.Tokens))
	}

	// Narrowing scopes via write->read implication succeeds and binds to the caller.
	sub := f.request(t, http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "narrow", "scopes": []string{"read:clusters"},
	}, nil, aliceSecret)
	if sub.Code != http.StatusCreated {
		t.Fatalf("narrow mint = %d body=%s, want 201", sub.Code, sub.Body.String())
	}
	var minted createdTokenResponse
	if err := json.Unmarshal(sub.Body.Bytes(), &minted); err != nil {
		t.Fatalf("decode minted: %v", err)
	}
	if minted.UserID != "u-alice" || minted.Username != "alice" || minted.Token == "" {
		t.Fatalf("minted = %+v", minted)
	}

	// An API token cannot escalate beyond its own principal.Scopes.
	for _, scopes := range [][]string{{"write:users"}, {"read:instances"}, {"manage:plugins"}} {
		rec := f.request(t, http.MethodPost, "/api/v1/tokens", map[string]any{
			"name": "escalate", "scopes": scopes,
		}, nil, aliceSecret)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("escalate to %v = %d body=%s, want 403", scopes, rec.Code, rec.Body.String())
		}
	}

	// An API token cannot mint tokens for another account.
	forOther := f.request(t, http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "for-bob", "user_id": "u-bob", "scopes": []string{"read:clusters"},
	}, nil, aliceSecret)
	if forOther.Code != http.StatusForbidden {
		t.Fatalf("mint for other user = %d body=%s, want 403", forOther.Code, forOther.Body.String())
	}

	// Unknown scopes fail validation with 400.
	badScope := f.request(t, http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "bad", "scopes": []string{"bogus:scope"},
	}, nil, aliceSecret)
	if badScope.Code != http.StatusBadRequest {
		t.Fatalf("bogus scope = %d body=%s, want 400", badScope.Code, badScope.Body.String())
	}

	// Revoking another user's token returns 404 without deleting it.
	revokeBob := f.request(t, http.MethodDelete, "/api/v1/tokens/"+bobToken.ID, nil, nil, aliceSecret)
	if revokeBob.Code != http.StatusNotFound {
		t.Fatalf("revoke bob token = %d, want 404", revokeBob.Code)
	}

	// Revoking one of its own user's tokens succeeds.
	revokeOwn := f.request(t, http.MethodDelete, "/api/v1/tokens/"+minted.ID, nil, nil, aliceSecret)
	if revokeOwn.Code != http.StatusNoContent {
		t.Fatalf("revoke own token = %d body=%s, want 204", revokeOwn.Code, revokeOwn.Body.String())
	}
}

func TestPluginHandlersAcceptPrincipalIdentity(t *testing.T) {
	f, authn, adapter := scopedAuthFixture(t, nil, func(d *Deps) {
		reg := plugin.New(plugin.WithWiringStore(d.Store))
		for _, p := range plugin.BuiltinPlugins() {
			if err := reg.Register(p); err != nil {
				t.Fatalf("Register(%s) error = %v", p.Manifest().ID, err)
			}
		}
		if err := reg.Start(context.Background()); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		d.Plugins = config.PluginsConfig{Enabled: true}
		d.Registry = reg
	})
	seedAccount(t, adapter, "u-admin", "admin-user", auth.RoleAdmin)
	_, manageSecret := mintToken(t, authn, "u-admin", "admin-user", auth.ScopeManagePlugins, auth.ScopeReadPlugins)

	// Connect-only install mints a plugin token owned by the API token principal.
	install := f.request(t, http.MethodPost, "/api/v1/plugins/install",
		`{"id":"vm","upstream":"http://127.0.0.1:8428"}`, nil, manageSecret)
	if install.Code != http.StatusCreated {
		t.Fatalf("install with API token = %d body=%s, want 201", install.Code, install.Body.String())
	}

	// Updating plugin config records an audit entry attributed to the principal.
	cfgRec := f.request(t, http.MethodPut, "/api/v1/plugins/vm/config",
		`{"config":{"listen_port":"8428"}}`, nil, manageSecret)
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("put config with API token = %d body=%s, want 200", cfgRec.Code, cfgRec.Body.String())
	}

	// Seed an approved wiring key, then update it via API token and verify audit attribution.
	if err := f.store.UpsertPluginWiring(context.Background(), &store.PluginWiring{
		PluginID: "vm", Key: "metrics.query_url", Value: "http://127.0.0.1:8428",
		Enabled: true, Approved: true,
	}); err != nil {
		t.Fatalf("UpsertPluginWiring() error = %v", err)
	}
	wiringRec := f.request(t, http.MethodPut, "/api/v1/plugins/vm/wiring",
		`{"values":[{"key":"metrics.query_url","value":"http://127.0.0.1:8429","enabled":true}]}`, nil, manageSecret)
	if wiringRec.Code != http.StatusOK {
		t.Fatalf("put wiring with API token = %d body=%s, want 200", wiringRec.Code, wiringRec.Body.String())
	}

	audits, err := f.store.ListHostAudit(context.Background(), "", "", 10)
	if err != nil || len(audits) < 2 {
		t.Fatalf("ListHostAudit = %#v, %v", audits, err)
	}
	for _, entry := range audits {
		if entry.Actor != "admin-user" {
			t.Fatalf("audit %s Actor = %q, want admin-user", entry.Action, entry.Actor)
		}
	}
}

func TestCallerHelpersAndMissingContextGuards(t *testing.T) {
	// Exercise every fallback branch of callerActor.
	if got := callerActor(context.Background(), "fallback"); got != "fallback" {
		t.Fatalf("empty context actor = %q", got)
	}
	if got := callerActor(withSession(context.Background(), auth.Session{Username: "sess"}), "fallback"); got != "sess" {
		t.Fatalf("session actor = %q", got)
	}
	if got := callerActor(withPrincipal(context.Background(), auth.Principal{Username: "tokuser", PluginID: "vm", UserID: "u1"}), "fallback"); got != "tokuser" {
		t.Fatalf("principal username actor = %q", got)
	}
	if got := callerActor(withPrincipal(context.Background(), auth.Principal{PluginID: "vm", UserID: "u1"}), "fallback"); got != "plugin:vm" {
		t.Fatalf("principal plugin actor = %q", got)
	}
	if got := callerActor(withPrincipal(context.Background(), auth.Principal{UserID: "u1"}), "fallback"); got != "u1" {
		t.Fatalf("principal user id actor = %q", got)
	}
	if got := callerActor(withPrincipal(context.Background(), auth.Principal{}), "fallback"); got != "fallback" {
		t.Fatalf("empty principal actor = %q", got)
	}

	// Unknown session roles resolve to no scopes (fail-closed).
	if scopes := sessionScopes(auth.Session{Role: auth.Role("invalid")}); len(scopes) != 0 {
		t.Fatalf("invalid role scopes = %v, want empty", scopes)
	}

	// Direct handler invocations without middleware context fail closed.
	st, err := store.Open(context.Background(), "sqlite", ":memory:")
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	adapter := auth.NewStoreAdapter(st)
	authn := auth.New("secret", time.Hour, auth.WithUserStore(adapter), auth.WithTokenStore(adapter))
	apiHandler := New(Deps{Auth: authn, Store: st})

	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		method  string
		path    string
		body    string
	}{
		{"list without caller", apiHandler.listAPITokens, http.MethodGet, "/api/v1/tokens", ""},
		{"create without caller", apiHandler.createAPIToken, http.MethodPost, "/api/v1/tokens", `{"name":"x","scopes":["read:clusters"]}`},
		{"revoke without caller", apiHandler.revokeAPIToken, http.MethodDelete, "/api/v1/tokens/id", ""},
	} {
		rec := serveDirect(t, tc.handler, tc.method, tc.path, tc.body, map[string]string{"id": "id"})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401", tc.name, rec.Code)
		}
	}

	// Direct createUser call with a principal lacking write:users is rejected.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/users", strings.NewReader(`{"username":"x","password":"correct-horse-9"}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(withPrincipal(req.Context(), auth.Principal{UserID: "u1", Scopes: auth.Scopes{auth.ScopeReadUsers}}))
	rec := httptest.NewRecorder()
	apiHandler.createUser(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("createUser with read-only principal = %d, want 403", rec.Code)
	}
}
