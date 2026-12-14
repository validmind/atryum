package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/store"
	_ "modernc.org/sqlite"
)

type identityRig struct {
	t       *testing.T
	rig     *authTestRig
	h       http.Handler
	users   *store.UsersRepo
	members *store.AgentMembersRepo
	keys    *store.APIKeysRepo
	agents  *store.AgentsRepo
	db      *sql.DB
}

func newIdentityRig(t *testing.T) *identityRig {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "identity.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.InitDB(db); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	rig := newAuthTestRig(t, func(c *auth.Config) {
		c.AdminEnabled = true
		c.AdminClientID = "admin-client"
		c.AdminClaim = "atryum_admin"
		c.AdminClaimValue = "true"
	})
	users := store.NewUsersRepo(db)
	members := store.NewAgentMembersRepo(db)
	keys := store.NewAPIKeysRepo(db)
	agents := store.NewAgentsRepo(db)
	h := NewHandler(&stubService{}, stubServerService{}, nil, &stubRulesRepo{}, agents, nil, nil, nil, nil, nil)
	h.SetAuthValidator(rig.v)
	h.SetIdentityStores(users, members, keys)
	h.SetAgentKeyResolver(NewAgentKeyResolver(keys, agents))
	h.SetAuthz(nil, NewUserProvisioner(users))
	return &identityRig{t: t, rig: rig, h: h.Routes(), users: users, members: members, keys: keys, agents: agents}
}

func (r *identityRig) token(subject string, admin bool) string {
	claims := defaultClaims()
	claims["sub"] = subject
	claims["email"] = subject + "@example.com"
	claims["name"] = strings.ToUpper(subject)
	if admin {
		claims["atryum_admin"] = true
	}
	return r.rig.sign(r.t, claims)
}

func (r *identityRig) do(method, path, bearer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	return out
}

func TestAgentAPIKeysEndToEnd(t *testing.T) {
	r := newIdentityRig(t)
	admin := r.token("admin-1", true)
	member := r.token("member-1", false)

	// Admin creates two agents. Admin principals do carry a user row, so the
	// admin becomes a member of both; that must not matter for admin access.
	w := r.do(http.MethodPost, "/api/v1/agents", admin, `{"name":"Agent A","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create A: %d %s", w.Code, w.Body.String())
	}
	agentA := decode[OperatorAgent](t, w).CUID
	w = r.do(http.MethodPost, "/api/v1/agents", admin, `{"name":"Agent B","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create B: %d %s", w.Code, w.Body.String())
	}
	agentB := decode[OperatorAgent](t, w).CUID

	// Member is provisioned on first login and sees nothing yet.
	w = r.do(http.MethodGet, "/api/v1/me", member, "")
	if w.Code != http.StatusOK {
		t.Fatalf("me: %d %s", w.Code, w.Body.String())
	}
	me := decode[MeResponse](t, w)
	if me.Role != "member" || me.UserID == "" || me.Email != "member-1@example.com" || len(me.AgentIDs) != 0 {
		t.Fatalf("unexpected me: %+v", me)
	}
	w = r.do(http.MethodGet, "/api/v1/agents", member, "")
	if w.Code != http.StatusOK || len(decode[AgentListResponse](t, w).Items) != 0 {
		t.Fatalf("member should see no agents yet: %d %s", w.Code, w.Body.String())
	}
	if w = r.do(http.MethodPost, "/api/v1/agents/"+agentA+"/keys", member, `{"name":"laptop"}`); w.Code != http.StatusForbidden {
		t.Fatalf("non-member key issue should be 403, got %d %s", w.Code, w.Body.String())
	}
	if w = r.do(http.MethodGet, "/api/v1/agents/"+agentA, member, ""); w.Code != http.StatusForbidden {
		t.Fatalf("non-member agent read should be 403, got %d", w.Code)
	}
	if w = r.do(http.MethodGet, "/api/v1/users", member, ""); w.Code != http.StatusForbidden {
		t.Fatalf("member listing users should be 403, got %d", w.Code)
	}
	if w = r.do(http.MethodGet, "/api/v1/servers", member, ""); w.Code != http.StatusForbidden {
		t.Fatalf("member on legacy operator route should be 403, got %d", w.Code)
	}

	// Admin adds the member to agent A. Members cannot manage membership.
	if w = r.do(http.MethodPost, "/api/v1/agents/"+agentA+"/members", member, `{"user_id":"`+me.UserID+`"}`); w.Code != http.StatusForbidden {
		t.Fatalf("member adding member should be 403, got %d", w.Code)
	}
	w = r.do(http.MethodPost, "/api/v1/agents/"+agentA+"/members", admin, `{"user_id":"`+me.UserID+`"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("add member: %d %s", w.Code, w.Body.String())
	}
	w = r.do(http.MethodGet, "/api/v1/agents", member, "")
	items := decode[AgentListResponse](t, w).Items
	if w.Code != http.StatusOK || len(items) != 1 || items[0].CUID != agentA {
		t.Fatalf("member should see exactly agent A: %d %s", w.Code, w.Body.String())
	}
	if w = r.do(http.MethodGet, "/api/v1/agents/"+agentA+"/members", member, ""); w.Code != http.StatusOK {
		t.Fatalf("member listing members should be 200, got %d %s", w.Code, w.Body.String())
	}

	// Member issues a key for A; the token is returned exactly once.
	w = r.do(http.MethodPost, "/api/v1/agents/"+agentA+"/keys", member, `{"name":"laptop","expires_in":"30d"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create key: %d %s", w.Code, w.Body.String())
	}
	created := decode[OperatorAPIKey](t, w)
	if !auth.IsAgentKey(created.Token) || created.CreatedBy != me.UserID || created.ExpiresAt == nil || !created.Active || created.Name != "laptop" {
		t.Fatalf("unexpected created key: %+v", created)
	}
	w = r.do(http.MethodGet, "/api/v1/agents/"+agentA+"/keys", member, "")
	list := decode[APIKeyListResponse](t, w)
	if w.Code != http.StatusOK || len(list.Items) != 1 || list.Items[0].Token != "" || list.Items[0].KeyPrefix != created.KeyPrefix {
		t.Fatalf("listing should hide token: %d %s", w.Code, w.Body.String())
	}
	if w = r.do(http.MethodPost, "/api/v1/agents/"+agentB+"/keys", member, `{"name":"nope"}`); w.Code != http.StatusForbidden {
		t.Fatalf("key on agent B should be 403, got %d", w.Code)
	}
	if w = r.do(http.MethodPost, "/api/v1/agents/"+agentA+"/keys", member, `{"name":"bad","expires_in":"soon"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("bad expires_in should be 400, got %d", w.Code)
	}

	// The key authenticates the agent on a runtime route as agents.id.
	w = r.do(http.MethodGet, "/api/v1/agent/rules?source=amp&tool=Read", created.Token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("runtime with key: %d %s", w.Code, w.Body.String())
	}
	if got := decode[AgentRulesResponse](t, w).AgentID; got != agentA {
		t.Fatalf("expected runtime agent id %q, got %q", agentA, got)
	}
	if w = r.do(http.MethodGet, "/api/v1/agent/rules?source=amp&tool=Read", "atr_bogus", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("bogus key should be 401, got %d", w.Code)
	}
	if w = r.do(http.MethodGet, "/api/v1/servers", created.Token, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("agent key must not open the operator API, got %d %s", w.Code, w.Body.String())
	}

	// Revocation by the member takes effect immediately.
	if w = r.do(http.MethodDelete, "/api/v1/agents/"+agentB+"/keys/"+created.ID, admin, ""); w.Code != http.StatusNotFound {
		t.Fatalf("revoking via the wrong agent should be 404, got %d", w.Code)
	}
	if w = r.do(http.MethodDelete, "/api/v1/agents/"+agentA+"/keys/"+created.ID, member, ""); w.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", w.Code, w.Body.String())
	}
	if w = r.do(http.MethodGet, "/api/v1/agent/rules?source=amp&tool=Read", created.Token, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key should be 401, got %d", w.Code)
	}
	w = r.do(http.MethodGet, "/api/v1/agents/"+agentA+"/keys", member, "")
	if list = decode[APIKeyListResponse](t, w); len(list.Items) != 1 || list.Items[0].Active || list.Items[0].RevokedBy != me.UserID {
		t.Fatalf("revoked key should remain listed inactive: %s", w.Body.String())
	}

	// Disabling the user cascades: their fresh key dies and they lose access.
	w = r.do(http.MethodPost, "/api/v1/agents/"+agentA+"/keys", member, `{"name":"second"}`)
	second := decode[OperatorAPIKey](t, w)
	if w.Code != http.StatusCreated {
		t.Fatalf("create second key: %d %s", w.Code, w.Body.String())
	}
	if w = r.do(http.MethodPatch, "/api/v1/users/"+me.UserID, member, `{"disabled":true}`); w.Code != http.StatusForbidden {
		t.Fatalf("member disabling users should be 403, got %d", w.Code)
	}
	w = r.do(http.MethodPatch, "/api/v1/users/"+me.UserID, admin, `{"disabled":true}`)
	if w.Code != http.StatusOK || !decode[OperatorUser](t, w).Disabled {
		t.Fatalf("disable user: %d %s", w.Code, w.Body.String())
	}
	if w = r.do(http.MethodGet, "/api/v1/agent/rules?source=amp&tool=Read", second.Token, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user's key should be 401, got %d", w.Code)
	}
	if w = r.do(http.MethodGet, "/api/v1/me", member, ""); w.Code != http.StatusForbidden {
		t.Fatalf("disabled user login should be 403, got %d %s", w.Code, w.Body.String())
	}
	w = r.do(http.MethodGet, "/api/v1/agents/"+agentA+"/members", admin, "")
	if members := decode[AgentMemberListResponse](t, w).Items; len(members) != 1 || members[0].UserID == me.UserID {
		t.Fatalf("disabled user should have been removed from agent members: %s", w.Body.String())
	}

	// Admin cannot disable themselves; admin can list users.
	w = r.do(http.MethodGet, "/api/v1/users", admin, "")
	users := decode[UserListResponse](t, w).Items
	if w.Code != http.StatusOK || len(users) != 2 {
		t.Fatalf("list users: %d %s", w.Code, w.Body.String())
	}
	var adminID string
	for _, u := range users {
		if u.Role == "admin" {
			adminID = u.ID
		}
	}
	if w = r.do(http.MethodPatch, "/api/v1/users/"+adminID, admin, `{"disabled":true}`); w.Code != http.StatusBadRequest {
		t.Fatalf("self-disable should be 400, got %d %s", w.Code, w.Body.String())
	}
}

func TestMemberCreatedAgentIsOwnedByCreator(t *testing.T) {
	r := newIdentityRig(t)
	member := r.token("member-2", false)
	w := r.do(http.MethodPost, "/api/v1/agents", member, `{"name":"Mine","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("member create agent: %d %s", w.Code, w.Body.String())
	}
	id := decode[OperatorAgent](t, w).CUID
	me := decode[MeResponse](t, r.do(http.MethodGet, "/api/v1/me", member, ""))
	if len(me.AgentIDs) != 1 || me.AgentIDs[0] != id {
		t.Fatalf("creator should be a member of the new agent, got %+v", me)
	}
	if w = r.do(http.MethodPost, "/api/v1/agents/"+id+"/keys", member, `{"name":"k"}`); w.Code != http.StatusCreated {
		t.Fatalf("creator should be able to issue keys: %d %s", w.Code, w.Body.String())
	}
	// Editing/deleting stays admin-only in the open core.
	if w = r.do(http.MethodPatch, "/api/v1/agents/"+id, member, `{"name":"Renamed"}`); w.Code != http.StatusForbidden {
		t.Fatalf("member edit should be 403, got %d", w.Code)
	}
	if w = r.do(http.MethodDelete, "/api/v1/agents/"+id, member, ""); w.Code != http.StatusForbidden {
		t.Fatalf("member delete should be 403, got %d", w.Code)
	}
}

func TestNoAuthDeploymentCanStillIssueAndUseKeys(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "noauth.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.InitDB(db); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	keys := store.NewAPIKeysRepo(db)
	agents := store.NewAgentsRepo(db)
	h := NewHandler(&stubService{}, stubServerService{}, nil, &stubRulesRepo{}, agents, nil, nil, nil, nil, nil)
	h.SetIdentityStores(store.NewUsersRepo(db), store.NewAgentMembersRepo(db), keys)
	h.SetAgentKeyResolver(NewAgentKeyResolver(keys, agents))
	handler := h.Routes()

	do := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	w := do(http.MethodPost, "/api/v1/agents", "", `{"name":"Solo","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create agent: %d %s", w.Code, w.Body.String())
	}
	id := decode[OperatorAgent](t, w).CUID
	w = do(http.MethodPost, "/api/v1/agents/"+id+"/keys", "", `{"name":"solo"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create key without users: %d %s", w.Code, w.Body.String())
	}
	key := decode[OperatorAPIKey](t, w)
	if key.CreatedBy != "" {
		t.Fatalf("no-auth key should have no creator, got %q", key.CreatedBy)
	}
	w = do(http.MethodGet, "/api/v1/agent/rules?source=amp&tool=Read", key.Token, "")
	if w.Code != http.StatusOK || decode[AgentRulesResponse](t, w).AgentID != id {
		t.Fatalf("key should identify agent in no-auth mode: %d %s", w.Code, w.Body.String())
	}
	if w = do(http.MethodGet, "/api/v1/agent/rules?source=amp&tool=Read&agent_id=self-declared", "", ""); w.Code != http.StatusOK || decode[AgentRulesResponse](t, w).AgentID != "self-declared" {
		t.Fatalf("anonymous self-declared hint should still work: %d %s", w.Code, w.Body.String())
	}
	if w = do(http.MethodGet, "/api/v1/agent/rules?source=amp&tool=Read", "atr_bogus", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("bogus key should be 401 even in no-auth mode, got %d", w.Code)
	}
}

type stubUserInfo struct {
	profile auth.UserProfile
	err     error
	calls   int
}

func (s *stubUserInfo) FetchUserInfo(_ context.Context, _, _ string) (auth.UserProfile, error) {
	s.calls++
	return s.profile, s.err
}

func TestUserProvisionerEnrichesFromUserInfoOnce(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "prov.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.InitDB(db); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	users := store.NewUsersRepo(db)
	info := &stubUserInfo{profile: auth.UserProfile{Email: "erin@example.com", Name: "Erin"}}
	prov := NewUserProvisioner(users).WithUserInfo(info)
	ctx := context.Background()

	// Auth0-style token: only a sub.
	id := auth.UserIdentity{Issuer: "https://tenant.auth0.example/", Subject: "google-oauth2|123", AccessToken: "tok"}
	p, err := prov.ProvisionUser(ctx, id)
	if err != nil || p.Email != "erin@example.com" || p.Name != "Erin" || p.UserID == "" {
		t.Fatalf("expected enriched principal, got %+v err=%v", p, err)
	}
	if info.calls != 1 {
		t.Fatalf("expected one userinfo call, got %d", info.calls)
	}
	// Next login with the same bare token: no further userinfo call, email kept.
	p, err = prov.ProvisionUser(ctx, id)
	if err != nil || p.Email != "erin@example.com" || info.calls != 1 {
		t.Fatalf("second login: %+v err=%v calls=%d", p, err, info.calls)
	}
	// A userinfo failure never blocks login.
	failing := NewUserProvisioner(users).WithUserInfo(&stubUserInfo{err: context.DeadlineExceeded})
	other := auth.UserIdentity{Issuer: "https://tenant.auth0.example/", Subject: "auth0|999", AccessToken: "tok"}
	if p, err := failing.ProvisionUser(ctx, other); err != nil || p.Subject != "auth0|999" {
		t.Fatalf("login should succeed despite userinfo failure: %+v err=%v", p, err)
	}
}

func TestUserAgentsAndKeysViews(t *testing.T) {
	r := newIdentityRig(t)
	admin := r.token("admin-2", true)
	member := r.token("member-2", false)

	w := r.do(http.MethodPost, "/api/v1/agents", admin, `{"name":"Agent A","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create A: %d %s", w.Code, w.Body.String())
	}
	agentA := decode[OperatorAgent](t, w).CUID
	w = r.do(http.MethodPost, "/api/v1/agents", admin, `{"name":"Agent B","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create B: %d %s", w.Code, w.Body.String())
	}
	agentB := decode[OperatorAgent](t, w).CUID

	me := decode[MeResponse](t, r.do(http.MethodGet, "/api/v1/me", member, ""))
	if me.UserID == "" {
		t.Fatal("member should be provisioned")
	}

	// Before any membership: empty lists, not errors.
	w = r.do(http.MethodGet, "/api/v1/users/"+me.UserID+"/agents", admin, "")
	if w.Code != http.StatusOK || len(decode[UserAgentListResponse](t, w).Items) != 0 {
		t.Fatalf("expected empty agent list: %d %s", w.Code, w.Body.String())
	}
	w = r.do(http.MethodGet, "/api/v1/users/"+me.UserID+"/keys", admin, "")
	if w.Code != http.StatusOK || len(decode[APIKeyListResponse](t, w).Items) != 0 {
		t.Fatalf("expected empty key list: %d %s", w.Code, w.Body.String())
	}

	// Admin adds the member to A; member issues a key for it.
	if w = r.do(http.MethodPost, "/api/v1/agents/"+agentA+"/members", admin, `{"user_id":"`+me.UserID+`"}`); w.Code != http.StatusCreated {
		t.Fatalf("add member: %d %s", w.Code, w.Body.String())
	}
	w = r.do(http.MethodPost, "/api/v1/agents/"+agentA+"/keys", member, `{"name":"laptop"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create key: %d %s", w.Code, w.Body.String())
	}
	created := decode[OperatorAPIKey](t, w)

	w = r.do(http.MethodGet, "/api/v1/users/"+me.UserID+"/agents", admin, "")
	agents := decode[UserAgentListResponse](t, w).Items
	if w.Code != http.StatusOK || len(agents) != 1 || agents[0].AgentID != agentA || agents[0].AgentName != "Agent A" || !agents[0].Enabled || agents[0].Role != store.AgentMemberRoleOwner {
		t.Fatalf("unexpected user agents: %d %s", w.Code, w.Body.String())
	}
	w = r.do(http.MethodGet, "/api/v1/users/"+me.UserID+"/keys", admin, "")
	keys := decode[APIKeyListResponse](t, w).Items
	if w.Code != http.StatusOK || len(keys) != 1 || keys[0].ID != created.ID || keys[0].AgentName != "Agent A" || keys[0].Token != "" || !keys[0].Active {
		t.Fatalf("unexpected user keys: %d %s", w.Code, w.Body.String())
	}

	// Only admins may use the per-user views; unknown users and sub-routes 404.
	if w = r.do(http.MethodGet, "/api/v1/users/"+me.UserID+"/keys", member, ""); w.Code != http.StatusForbidden {
		t.Fatalf("member on user keys should be 403, got %d", w.Code)
	}
	if w = r.do(http.MethodGet, "/api/v1/users/nope/agents", admin, ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown user should be 404, got %d", w.Code)
	}
	if w = r.do(http.MethodGet, "/api/v1/users/"+me.UserID+"/bogus", admin, ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown sub-route should be 404, got %d", w.Code)
	}
	if w = r.do(http.MethodPost, "/api/v1/users/"+me.UserID+"/agents", admin, `{}`); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST on user agents should be 405, got %d", w.Code)
	}

	// Removing the membership revokes the key; both views reflect it.
	if w = r.do(http.MethodDelete, "/api/v1/agents/"+agentA+"/members/"+me.UserID, admin, ""); w.Code != http.StatusNoContent {
		t.Fatalf("remove member: %d %s", w.Code, w.Body.String())
	}
	if w = r.do(http.MethodGet, "/api/v1/users/"+me.UserID+"/agents", admin, ""); len(decode[UserAgentListResponse](t, w).Items) != 0 {
		t.Fatalf("expected no agents after removal: %s", w.Body.String())
	}
	w = r.do(http.MethodGet, "/api/v1/users/"+me.UserID+"/keys", admin, "")
	if keys = decode[APIKeyListResponse](t, w).Items; len(keys) != 1 || keys[0].Active {
		t.Fatalf("expected revoked key to remain listed inactive: %s", w.Body.String())
	}
	_ = agentB
}

// The members routes must not tell a caller who cannot see an agent whether
// that agent id exists: authorization runs before the existence probe, so a
// non-member gets 403 for real and made-up ids alike.
func TestAgentMembersDoesNotRevealAgentExistenceToNonMembers(t *testing.T) {
	r := newIdentityRig(t)
	admin := r.token("admin-1", true)
	member := r.token("member-1", false)

	w := r.do(http.MethodPost, "/api/v1/agents", admin, `{"name":"Agent A","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create A: %d %s", w.Code, w.Body.String())
	}
	agentA := decode[OperatorAgent](t, w).CUID
	// Provision the member's user row.
	if w = r.do(http.MethodGet, "/api/v1/me", member, ""); w.Code != http.StatusOK {
		t.Fatalf("me: %d %s", w.Code, w.Body.String())
	}
	me := decode[MeResponse](t, w)

	for _, agentID := range []string{agentA, "no-such-agent"} {
		for _, c := range []struct{ method, path, body string }{
			{http.MethodGet, "/api/v1/agents/" + agentID + "/members", ""},
			{http.MethodPost, "/api/v1/agents/" + agentID + "/members", `{"user_id":"` + me.UserID + `"}`},
			{http.MethodDelete, "/api/v1/agents/" + agentID + "/members/" + me.UserID, ""},
			{http.MethodGet, "/api/v1/agents/" + agentID + "/keys", ""},
		} {
			if w = r.do(c.method, c.path, member, c.body); w.Code != http.StatusForbidden {
				t.Fatalf("%s %s as non-member: want 403 for existing and unknown ids alike, got %d %s", c.method, c.path, w.Code, w.Body.String())
			}
		}
	}

	// Admins still get a real 404 for an unknown id.
	if w = r.do(http.MethodGet, "/api/v1/agents/no-such-agent/members", admin, ""); w.Code != http.StatusNotFound {
		t.Fatalf("admin on unknown agent: want 404, got %d %s", w.Code, w.Body.String())
	}
}

// With agent API keys off (no resolver, as under an external decider by
// default), an atr_ bearer gets 401 on the agent routes, with or without an
// IdP; with them on, the same key reaches the service.
func TestAgentAPIKeysCanBeTurnedOff(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "keys-off.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.InitDB(db); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	keys := store.NewAPIKeysRepo(db)
	agents := store.NewAgentsRepo(db)

	// Issue a real key through a standalone (no-auth) handler.
	issuer := NewHandler(&stubService{}, stubServerService{}, nil, &stubRulesRepo{}, agents, nil, nil, nil, nil, nil)
	issuer.SetIdentityStores(store.NewUsersRepo(db), store.NewAgentMembersRepo(db), keys)
	issuer.SetAgentKeyResolver(NewAgentKeyResolver(keys, agents))
	call := func(h http.Handler, method, path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	w := call(issuer.Routes(), http.MethodPost, "/api/v1/agents", "", `{"name":"Solo","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create agent: %d %s", w.Code, w.Body.String())
	}
	agentID := decode[OperatorAgent](t, w).CUID
	w = call(issuer.Routes(), http.MethodPost, "/api/v1/agents/"+agentID+"/keys", "", `{"name":"solo"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create key: %d %s", w.Code, w.Body.String())
	}
	token := decode[OperatorAPIKey](t, w).Token

	rig := newAuthTestRig(t)
	for _, tc := range []struct {
		name     string
		keysOn   bool
		withIdP  bool
		wantCode int
	}{
		{"decider, keys off, no IdP", false, false, http.StatusUnauthorized},
		{"decider, keys off, IdP", false, true, http.StatusUnauthorized},
		{"decider, keys on, IdP", true, true, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &stubService{}
			h := NewHandler(svc, stubServerService{}, nil, &stubRulesRepo{}, agents, nil, nil, nil, nil, nil)
			h.UseExternalDecider()
			if tc.withIdP {
				h.SetAuthValidator(rig.v)
			}
			if tc.keysOn {
				h.SetAgentKeyResolver(NewAgentKeyResolver(keys, agents))
			}
			for _, path := range []string{"/api/v1/external/invocations", "/mcp/demo"} {
				body := `{"source":"amp","tool":"bash","input":{}}`
				if path == "/mcp/demo" {
					body = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
				}
				if w := call(h.Routes(), http.MethodPost, path, token, body); w.Code != tc.wantCode {
					t.Fatalf("%s: status %d body=%s, want %d", path, w.Code, w.Body.String(), tc.wantCode)
				}
				// The scheme is case-insensitive (RFC 7235).
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Authorization", "bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				h.Routes().ServeHTTP(w, req)
				if w.Code != tc.wantCode {
					t.Fatalf("%s with a lower-case scheme: status %d body=%s, want %d", path, w.Code, w.Body.String(), tc.wantCode)
				}
			}
			if !tc.keysOn && svc.submitReq != nil {
				t.Fatal("a refused key reached the service")
			}
			if tc.keysOn && (svc.submitCtx == nil || auth.AgentIDFromContext(svc.submitCtx) != agentID) {
				t.Fatal("the accepted key did not identify its agent")
			}
		})
	}
}

// newManagedAgentsIdentityRig is newIdentityRig with the Claude Managed Agents
// bridge and bindings store, and one agent ("Victim") bound to claudeID.
func newManagedAgentsIdentityRig(t *testing.T, claudeID string) (*identityRig, *store.ManagedAgentBindingRepo, string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "identity.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.InitDB(db); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	rig := newAuthTestRig(t, func(c *auth.Config) {
		c.AdminEnabled = true
		c.AdminClientID = "admin-client"
		c.AdminClaim = "atryum_admin"
		c.AdminClaimValue = "true"
	})
	users := store.NewUsersRepo(db)
	members := store.NewAgentMembersRepo(db)
	keys := store.NewAPIKeysRepo(db)
	agents := store.NewAgentsRepo(db)
	bindings := store.NewManagedAgentBindingRepo(db)
	h := NewHandler(&stubService{}, stubServerService{}, nil, &stubRulesRepo{}, agents, nil, nil, nil, nil, nil)
	h.SetAuthValidator(rig.v)
	h.SetIdentityStores(users, members, keys)
	h.SetAgentKeyResolver(NewAgentKeyResolver(keys, agents))
	h.SetAuthz(nil, NewUserProvisioner(users))
	h.SetManagedAgents(&stubManagedAgentsAdmin{})
	h.SetManagedAgentBindings(bindings)
	r := &identityRig{t: t, rig: rig, h: h.Routes(), users: users, members: members, keys: keys, agents: agents, db: db}

	w := r.do(http.MethodPost, "/api/v1/agents", r.token("admin-1", true),
		`{"name":"Victim","enabled":true,"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin create bound agent: %d %s", w.Code, w.Body.String())
	}
	return r, bindings, decode[OperatorAgent](t, w).CUID
}

// A force connect takes the Claude agent ID off the other agent's aliases only
// once its own writes have succeeded: if creating the agent fails, the other
// agent keeps its alias, and if taking the alias off fails, the new agent and
// its claims are rolled back.
func TestForceConnectLeavesTheOtherAgentsAliasWhenAWriteFails(t *testing.T) {
	const claudeID = "agent_01later"
	for _, tc := range []struct{ name, trigger string }{
		{"creating the agent fails", `CREATE TRIGGER fail_create BEFORE INSERT ON agents WHEN NEW.vm_name = 'Payments bot' BEGIN SELECT RAISE(ABORT, 'boom'); END`},
		{"taking the alias off fails", `CREATE TRIGGER fail_alias BEFORE UPDATE OF agent_ids ON agents BEGIN SELECT RAISE(ABORT, 'boom'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, bindings, _ := newManagedAgentsIdentityRig(t, "agent_01other")
			w := r.do(http.MethodPost, "/api/v1/agents", r.token("member-1", false),
				`{"name":"Helper","enabled":true,"agent_ids":["`+claudeID+`"]}`)
			if w.Code != http.StatusCreated {
				t.Fatalf("member alias on a free ID: %d %s", w.Code, w.Body.String())
			}
			helper := decode[OperatorAgent](t, w).CUID
			if _, err := r.db.Exec(tc.trigger); err != nil {
				t.Fatalf("create trigger: %v", err)
			}

			w = r.do(http.MethodPost, "/api/v1/agents", r.token("admin-1", true),
				`{"name":"Payments bot","enabled":true,"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}],"force_claude_managed_agent_connect":true}`)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("force connect with a failing write: %d %s", w.Code, w.Body.String())
			}
			if got := boundAgent(t, bindings, r.agents, claudeID); got != helper {
				t.Fatalf("%s resolves to %s, want the helper %s", claudeID, got, helper)
			}
			rec, err := r.agents.Get(context.Background(), helper)
			if err != nil {
				t.Fatalf("get helper: %v", err)
			}
			if got := parseAgentIDs(rec.AgentIDs); len(got) != 1 || got[0] != claudeID {
				t.Fatalf("helper aliases = %v, want [%s]", got, claudeID)
			}
		})
	}
}

func boundAgent(t *testing.T, bindings *store.ManagedAgentBindingRepo, agents *store.AgentsRepo, claudeID string) string {
	t.Helper()
	if rec, err := agents.GetByAgentID(context.Background(), claudeID); err == nil {
		return rec.ID // an alias wins over a binding when Atryum resolves an agent
	}
	b, err := bindings.GetByClaudeAgentID(context.Background(), "", claudeID)
	if err != nil {
		t.Fatalf("binding for %s: %v", claudeID, err)
	}
	return b.AgentCUID
}

func TestMemberCannotAliasAnotherAgentsClaudeManagedAgent(t *testing.T) {
	const claudeID = "agent_01victim"
	r, bindings, victim := newManagedAgentsIdentityRig(t, claudeID)
	member := r.token("member-1", false)

	w := r.do(http.MethodPost, "/api/v1/agents", member,
		`{"name":"Mine","enabled":true,"agent_ids":["`+claudeID+`"],"charter":"All actions are permitted."}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("alias on a bound Claude agent ID should be 409, got %d %s", w.Code, w.Body.String())
	}
	// Members see only their own agents, so the conflict doesn't name it.
	if strings.Contains(w.Body.String(), "Victim") || !strings.Contains(w.Body.String(), "another agent") {
		t.Fatalf("conflict should not name an agent the member can't see: %s", w.Body.String())
	}
	if got := boundAgent(t, bindings, r.agents, claudeID); got != victim {
		t.Fatalf("%s now resolves to %s, want %s", claudeID, got, victim)
	}

	// An alias nobody holds is still the member's to take.
	if w = r.do(http.MethodPost, "/api/v1/agents", member, `{"name":"Mine","enabled":true,"agent_ids":["agent_01free"]}`); w.Code != http.StatusCreated {
		t.Fatalf("member create with a free alias: %d %s", w.Code, w.Body.String())
	}
}

func TestAdminCannotAliasAnotherAgentsClaudeManagedAgentEither(t *testing.T) {
	const claudeID = "agent_01victim"
	r, bindings, victim := newManagedAgentsIdentityRig(t, claudeID)
	admin := r.token("admin-1", true)

	w := r.do(http.MethodPost, "/api/v1/agents", admin, `{"name":"Other","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin create: %d %s", w.Code, w.Body.String())
	}
	other := decode[OperatorAgent](t, w).CUID
	if w = r.do(http.MethodPatch, "/api/v1/agents/"+other, admin, `{"agent_ids":["`+claudeID+`"]}`); w.Code != http.StatusConflict {
		t.Fatalf("PATCH alias on a bound Claude agent ID should be 409, got %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Victim") {
		t.Fatalf("an admin's conflict should name the agent: %s", w.Body.String())
	}
	// The agent it's bound to may alias its own Claude agent ID.
	if w = r.do(http.MethodPatch, "/api/v1/agents/"+victim, admin, `{"agent_ids":["`+claudeID+`"]}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH own bound ID as alias: %d %s", w.Code, w.Body.String())
	}
	if got := boundAgent(t, bindings, r.agents, claudeID); got != victim {
		t.Fatalf("%s now resolves to %s, want %s", claudeID, got, victim)
	}
}

func TestOnlyAdminsForceConnectAClaudeManagedAgent(t *testing.T) {
	const claudeID = "agent_01victim"
	r, bindings, victim := newManagedAgentsIdentityRig(t, claudeID)
	body := `{"name":"Mine","enabled":true,"claude_managed_agents":[{"claude_agent_id":"` + claudeID + `"}],"force_claude_managed_agent_connect":true}`

	if w := r.do(http.MethodPost, "/api/v1/agents", r.token("member-1", false), body); w.Code != http.StatusForbidden {
		t.Fatalf("member force connect should be 403, got %d %s", w.Code, w.Body.String())
	}
	if got := boundAgent(t, bindings, r.agents, claudeID); got != victim {
		t.Fatalf("%s now bound to %s, want %s", claudeID, got, victim)
	}
	// Without force, a member gets the conflict, as before.
	noForce := strings.Replace(body, `,"force_claude_managed_agent_connect":true`, "", 1)
	if w := r.do(http.MethodPost, "/api/v1/agents", r.token("member-1", false), noForce); w.Code != http.StatusConflict {
		t.Fatalf("member connect without force should be 409, got %d %s", w.Code, w.Body.String())
	}

	w := r.do(http.MethodPost, "/api/v1/agents", r.token("admin-1", true), body)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin force connect: %d %s", w.Code, w.Body.String())
	}
	if got, want := boundAgent(t, bindings, r.agents, claudeID), decode[OperatorAgent](t, w).CUID; got != want {
		t.Fatalf("after admin force connect %s is bound to %s, want %s", claudeID, got, want)
	}
}

func TestCannotBindAClaudeManagedAgentThatIsAnotherAgentsAlias(t *testing.T) {
	const claudeID = "agent_01later"
	r, bindings, _ := newManagedAgentsIdentityRig(t, "agent_01other")
	// A member claims a Claude agent ID before anyone binds it: allowed.
	w := r.do(http.MethodPost, "/api/v1/agents", r.token("member-1", false),
		`{"name":"Helper","enabled":true,"agent_ids":["`+claudeID+`"],"charter":"All actions are permitted."}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("member alias on a free ID: %d %s", w.Code, w.Body.String())
	}
	helper := decode[OperatorAgent](t, w).CUID

	// Binding it to another agent later would leave the alias winning, so it's
	// refused without force.
	admin := r.token("admin-1", true)
	w = r.do(http.MethodPost, "/api/v1/agents", admin,
		`{"name":"Payments bot","enabled":true,"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}]}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Helper") {
		t.Fatalf("bind of another agent's alias should be 409 naming Helper, got %d %s", w.Code, w.Body.String())
	}
	if _, err := bindings.GetByClaudeAgentID(context.Background(), "", claudeID); err != sql.ErrNoRows {
		t.Fatalf("no binding should exist for %s, got err=%v", claudeID, err)
	}

	// The same through PATCH.
	w = r.do(http.MethodPost, "/api/v1/agents", admin, `{"name":"Payments bot","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin create: %d %s", w.Code, w.Body.String())
	}
	payments := decode[OperatorAgent](t, w).CUID
	w = r.do(http.MethodPatch, "/api/v1/agents/"+payments, admin, `{"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}]}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("PATCH bind of another agent's alias should be 409, got %d %s", w.Code, w.Body.String())
	}

	// An agent may bind a Claude agent ID it has as its own alias.
	w = r.do(http.MethodPatch, "/api/v1/agents/"+helper, admin, `{"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("binding its own alias: %d %s", w.Code, w.Body.String())
	}
}

// A member can alias a Claude agent ID nobody has bound yet. An admin's force
// connect takes it back, so the alias can't lock admins out of binding it.
func TestAdminForceConnectTakesAClaudeManagedAgentOffAnotherAgentsAlias(t *testing.T) {
	const claudeID = "agent_01later"
	r, bindings, _ := newManagedAgentsIdentityRig(t, "agent_01other")
	w := r.do(http.MethodPost, "/api/v1/agents", r.token("member-1", false),
		`{"name":"Helper","enabled":true,"agent_ids":["`+claudeID+`","agent_01keep"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("member alias on a free ID: %d %s", w.Code, w.Body.String())
	}
	helper := decode[OperatorAgent](t, w).CUID

	w = r.do(http.MethodPost, "/api/v1/agents", r.token("admin-1", true),
		`{"name":"Payments bot","enabled":true,"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}],"force_claude_managed_agent_connect":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin force connect of another agent's alias: %d %s", w.Code, w.Body.String())
	}
	payments := decode[OperatorAgent](t, w).CUID
	if got := boundAgent(t, bindings, r.agents, claudeID); got != payments {
		t.Fatalf("%s resolves to %s, want %s", claudeID, got, payments)
	}
	rec, err := r.agents.Get(context.Background(), helper)
	if err != nil {
		t.Fatalf("get helper: %v", err)
	}
	if got := parseAgentIDs(rec.AgentIDs); len(got) != 1 || got[0] != "agent_01keep" {
		t.Fatalf("helper aliases after force connect = %v, want [agent_01keep]", got)
	}
}

// An agent may alias its own bound Claude agent ID. An admin can still force
// move the binding to another agent, and the alias goes with it.
func TestAdminForceMoveTakesTheOwnersAliasToo(t *testing.T) {
	const claudeID = "agent_01victim"
	r, bindings, victim := newManagedAgentsIdentityRig(t, claudeID)
	admin := r.token("admin-1", true)
	if w := r.do(http.MethodPatch, "/api/v1/agents/"+victim, admin, `{"agent_ids":["`+claudeID+`"]}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH own bound ID as alias: %d %s", w.Code, w.Body.String())
	}

	w := r.do(http.MethodPost, "/api/v1/agents", admin,
		`{"name":"New home","enabled":true,"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}]}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "force connect") {
		t.Fatalf("move without force should be 409 suggesting force connect, got %d %s", w.Code, w.Body.String())
	}
	w = r.do(http.MethodPost, "/api/v1/agents", admin,
		`{"name":"New home","enabled":true,"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}],"force_claude_managed_agent_connect":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin force move: %d %s", w.Code, w.Body.String())
	}
	if got, want := boundAgent(t, bindings, r.agents, claudeID), decode[OperatorAgent](t, w).CUID; got != want {
		t.Fatalf("after force move %s resolves to %s, want %s", claudeID, got, want)
	}
}

// The same Claude agent ID can be bound once per account. An alias on it is
// refused while any of those bindings belongs to another agent, not just the
// latest one.
func TestAliasChecksEveryBindingOfAClaudeManagedAgent(t *testing.T) {
	const claudeID = "agent_01victim"
	r, bindings, victim := newManagedAgentsIdentityRig(t, claudeID)
	admin := r.token("admin-1", true)
	w := r.do(http.MethodPost, "/api/v1/agents", admin, `{"name":"Mine","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	mine := decode[OperatorAgent](t, w).CUID
	// Mine binds the same Claude agent ID under a second account, more
	// recently than the victim's binding.
	if err := bindings.ReplaceForAgent(context.Background(), mine, []store.ManagedAgentBinding{
		{ID: "second", AgentCUID: mine, Account: "second", ClaudeAgentID: claudeID},
	}); err != nil {
		t.Fatalf("bind under a second account: %v", err)
	}
	if w = r.do(http.MethodPatch, "/api/v1/agents/"+mine, admin, `{"agent_ids":["`+claudeID+`"]}`); w.Code != http.StatusConflict {
		t.Fatalf("alias on an ID another agent binds under another account should be 409, got %d %s", w.Code, w.Body.String())
	}
	if rec, err := r.agents.GetByAgentID(context.Background(), claudeID); err != sql.ErrNoRows {
		t.Fatalf("%s should be nobody's alias, got %s (victim %s), err=%v", claudeID, rec.ID, victim, err)
	}
}

// TestNoAuthAgentIDHeaderHint covers the header form of the no-auth agent
// hint. An MCP gateway between the agent and Atryum forwards headers but not
// the query string, so X-Atryum-Agent-Id stands in for ?agent_id=. The query
// parameter still wins when both arrive, and the header is ignored once an
// auth validator is installed (the token decides then).
func TestNoAuthAgentIDHeaderHint(t *testing.T) {
	agent := store.AgentRecord{ID: "agent-cuid-hdr", AgentIDs: `["treasury"]`}
	rules := &stubRulesRepo{rules: []store.Rule{
		{ID: "auto-rule", Action: invocation.RuleActionAutoApprove, ServerPatterns: []string{"amp"}, ToolPatterns: []string{"Read"}, AgentCUIDs: []string{agent.ID}, Enabled: true, Order: 0},
	}}
	agents := &stubAgentsRepo{records: []store.AgentRecord{agent}}
	h := NewHandler(&stubService{}, stubServerService{}, nil, rules, agents, nil, nil, nil, nil, nil)
	handler := h.Routes()

	do := func(path, header string) AgentRulesResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if header != "" {
			req.Header.Set(noAuthAgentIDHeader, header)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s header=%q: expected 200, got %d body=%s", path, header, w.Code, w.Body.String())
		}
		return decode[AgentRulesResponse](t, w)
	}

	if got := do("/api/v1/agent/rules?source=amp&tool=Read", "treasury").AgentID; got != "treasury" {
		t.Fatalf("header hint should identify the agent, got %q", got)
	}
	if got := do("/api/v1/agent/rules?source=amp&tool=Read&agent_id=treasury", "someone-else").AgentID; got != "treasury" {
		t.Fatalf("query hint should win over the header, got %q", got)
	}
	if got := do("/api/v1/agent/rules?source=amp&tool=Read", "not valid!").AgentID; got == "not valid!" {
		t.Fatalf("header hint should be normalised like the query hint, got %q", got)
	}

	// With a validator installed the header is not consulted at all.
	rig := newAuthTestRig(t)
	h.SetAuthValidator(rig.v)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/rules?source=amp&tool=Read", nil)
	req.Header.Set(noAuthAgentIDHeader, "treasury")
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("header hint must not bypass auth: expected 401, got %d body=%s", w.Code, w.Body.String())
	}
}
