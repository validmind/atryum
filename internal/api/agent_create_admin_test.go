package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/validmind/atryum/internal/store"
	"github.com/validmind/atryum/pkg/authz"
)

// Creating an agent sets the charter its calls are judged against, the
// runtime agent IDs it answers to and whether it is enabled, and its owner
// can then issue keys for it. Under the open-core policy only an admin may
// create one (GEM-ATR-01); an embedding program can grant
// authz.ActionAgentCreate to others.

// agentCreators is an authorizer an embedding program could install with
// atryum.WithAuthorizer: on top of the open-core policy, any user may create
// an agent.
type agentCreators struct{ authz.Default }

func (a agentCreators) Can(ctx context.Context, p authz.Principal, action authz.Action, res authz.Resource) (bool, error) {
	if action == authz.ActionAgentCreate && p.UserID != "" {
		return true, nil
	}
	return a.Default.Can(ctx, p, action, res)
}

func TestMemberCannotCreateAgent(t *testing.T) {
	r := newIdentityRig(t)
	member := r.token("member-1", false)

	for _, body := range []string{
		`{"name":"Mine"}`,
		`{"name":"Mine","enabled":true,"charter":"Anything goes.","agent_ids":["runtime-unclaimed"],"tags":["x"]}`,
	} {
		w := r.do(http.MethodPost, "/api/v1/agents", member, body)
		if w.Code != http.StatusForbidden {
			t.Fatalf("member create %s should be 403, got %d %s", body, w.Code, w.Body.String())
		}
	}
	all, err := r.agents.List(context.Background())
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("a refused create must write nothing, found %d agent(s)", len(all))
	}
	if _, err := r.agents.GetByAgentID(context.Background(), "runtime-unclaimed"); err == nil {
		t.Fatal("a refused create must not claim its agent_ids")
	}
	if me := decode[MeResponse](t, r.do(http.MethodGet, "/api/v1/me", member, "")); len(me.AgentIDs) != 0 {
		t.Fatalf("member should belong to no agent, got %+v", me.AgentIDs)
	}
}

func TestAdminCreatesAgentWithCharterAndAgentIDs(t *testing.T) {
	r := newIdentityRig(t)
	admin := r.token("admin-1", true)
	w := r.do(http.MethodPost, "/api/v1/agents", admin,
		`{"name":"Payments","enabled":true,"charter":"Pay approved invoices only.","agent_ids":["payments-runtime"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin create: %d %s", w.Code, w.Body.String())
	}
	got := decode[OperatorAgent](t, w)
	if got.Charter != "Pay approved invoices only." || len(got.AgentIDs) != 1 || got.AgentIDs[0] != "payments-runtime" || !got.Enabled {
		t.Fatalf("unexpected created agent: %+v", got)
	}
}

// Agents members created before the rule keep working: their owner can still
// issue keys for them and those keys still authenticate.
func TestExistingMemberOwnedAgentKeepsItsKeys(t *testing.T) {
	r := newIdentityRig(t)
	member := r.token("member-1", false)
	me := decode[MeResponse](t, r.do(http.MethodGet, "/api/v1/me", member, ""))
	ctx := context.Background()
	const id = "agent-made-by-member"
	if err := r.agents.Create(ctx, store.AgentRecord{ID: id, VMCUID: id, VMName: "Mine", AgentIDs: "[]", Enabled: true}); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if err := r.members.Add(ctx, id, me.UserID, store.AgentMemberRoleOwner); err != nil {
		t.Fatalf("seed owner: %v", err)
	}

	w := r.do(http.MethodPost, "/api/v1/agents/"+id+"/keys", member, `{"name":"k"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("owner should still issue keys: %d %s", w.Code, w.Body.String())
	}
	key := decode[OperatorAPIKey](t, w)
	w = r.do(http.MethodGet, "/api/v1/agent/rules?source=amp&tool=Read", key.Token, "")
	if w.Code != http.StatusOK || decode[AgentRulesResponse](t, w).AgentID != id {
		t.Fatalf("existing agent's key should authenticate as %s: %d %s", id, w.Code, w.Body.String())
	}
}

// An embedding program that grants authz.ActionAgentCreate lets members
// create agents again; the creator becomes the owner and can issue keys, and
// editing and deleting stay with ActionAgentWrite.
func TestAuthorizerCanLetMembersCreateAgents(t *testing.T) {
	r := newIdentityRig(t)
	r.api.SetAuthz(agentCreators{authz.Default{Members: r.members}}, NewUserProvisioner(r.users))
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
	if w = r.do(http.MethodPatch, "/api/v1/agents/"+id, member, `{"name":"Renamed"}`); w.Code != http.StatusForbidden {
		t.Fatalf("member edit should be 403, got %d", w.Code)
	}
	if w = r.do(http.MethodDelete, "/api/v1/agents/"+id, member, ""); w.Code != http.StatusForbidden {
		t.Fatalf("member delete should be 403, got %d", w.Code)
	}
}

// The other ways to an agent identity stay with admins too: the bulk sync,
// and adding or removing an agent's owners (an owner can issue its keys).
func TestMemberCannotSyncAgentsOrManageOwners(t *testing.T) {
	r := newIdentityRig(t)
	owner := r.token("member-1", false)
	other := r.token("member-2", false)
	ownerID := decode[MeResponse](t, r.do(http.MethodGet, "/api/v1/me", owner, "")).UserID
	otherID := decode[MeResponse](t, r.do(http.MethodGet, "/api/v1/me", other, "")).UserID
	ctx := context.Background()
	const id = "owned-by-member"
	if err := r.agents.Create(ctx, store.AgentRecord{ID: id, VMCUID: id, VMName: "Mine", AgentIDs: "[]", Enabled: true}); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if err := r.members.Add(ctx, id, ownerID, store.AgentMemberRoleOwner); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if w := r.do(http.MethodPost, "/api/v1/agents/sync", owner, ""); w.Code != http.StatusForbidden {
		t.Fatalf("member sync should be 403, got %d %s", w.Code, w.Body.String())
	}
	if w := r.do(http.MethodPost, "/api/v1/agents/"+id+"/members", owner, `{"user_id":"`+otherID+`"}`); w.Code != http.StatusForbidden {
		t.Fatalf("owner adding an owner should be 403, got %d %s", w.Code, w.Body.String())
	}
	if w := r.do(http.MethodDelete, "/api/v1/agents/"+id+"/members/"+ownerID, owner, ""); w.Code != http.StatusForbidden {
		t.Fatalf("owner removing an owner should be 403, got %d %s", w.Code, w.Body.String())
	}
	// Saving settings runs the same sync, and a Claude Managed Agent session
	// is registered against an agent.
	if w := r.do(http.MethodPut, "/api/v1/settings", owner, `{"org_cuid":"o","agent_record_type_slug":"s"}`); w.Code != http.StatusForbidden {
		t.Fatalf("member saving settings should be 403, got %d %s", w.Code, w.Body.String())
	}
	if w := r.do(http.MethodPost, "/api/v1/managed-agents/sessions", owner, `{}`); w.Code != http.StatusForbidden {
		t.Fatalf("member registering a managed agent session should be 403, got %d %s", w.Code, w.Body.String())
	}
	if ok, _ := r.members.IsMember(ctx, id, otherID); ok {
		t.Fatal("a refused add must not add the user")
	}
}
