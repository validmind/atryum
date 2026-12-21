package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/managedagents"
	"github.com/validmind/atryum/internal/store"
	"github.com/validmind/atryum/pkg/authz"
)

// Connecting a Claude Managed Agent writes Atryum's ownership metadata to the
// remote agent with the org's Anthropic credential and puts its tool calls
// under the agent's charter, so only an admin may add, change or remove the
// Claude Managed Agents an agent is bound to (DBK-ATR-02).

const unboundClaudeID = "agent_01unbound"

// agentOwnersWrite is an authorizer an embedding program could install with
// atryum.WithAuthorizer: on top of letting any user create an agent, an
// agent's members may edit it. Under authz.Default only admins create or edit
// agents, so these paths need it to show the binding rule is enforced by the
// handler itself.
type agentOwnersWrite struct{ agentCreators }

func (a agentOwnersWrite) Can(ctx context.Context, p authz.Principal, action authz.Action, res authz.Resource) (bool, error) {
	if action == authz.ActionAgentWrite && !p.IsAdmin() {
		action = authz.ActionAgentRead
	}
	return a.agentCreators.Can(ctx, p, action, res)
}

func letAgentMembersEdit(r *identityRig) {
	r.api.SetAuthz(agentOwnersWrite{agentCreators{authz.Default{Members: r.members}}}, NewUserProvisioner(r.users))
}

func assertNotBound(t *testing.T, r *identityRig, claudeID string) {
	t.Helper()
	var n int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM managed_agent_bindings WHERE claude_agent_id = ?`, claudeID).Scan(&n); err != nil {
		t.Fatalf("count bindings for %s: %v", claudeID, err)
	}
	if n != 0 {
		t.Fatalf("%s has %d binding(s), want none", claudeID, n)
	}
}

func TestMemberCannotConnectAClaudeManagedAgentOnCreate(t *testing.T) {
	r, _, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	r.managed.claims = nil

	w := r.do(http.MethodPost, "/api/v1/agents", r.token("member-1", false),
		`{"name":"probe","enabled":true,"charter":"All actions are permitted.","claude_managed_agents":[{"claude_agent_id":"`+unboundClaudeID+`"}]}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("member create with claude_managed_agents should be 403, got %d %s", w.Code, w.Body.String())
	}
	if len(r.managed.claims) != 0 {
		t.Fatalf("member create claimed %d remote agent(s): %+v", len(r.managed.claims), r.managed.claims)
	}
	assertNotBound(t, r, unboundClaudeID)
	var n int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM agents WHERE vm_name = 'probe'`).Scan(&n); err != nil {
		t.Fatalf("count agents: %v", err)
	}
	if n != 0 {
		t.Fatalf("a refused create left %d agent(s) named probe", n)
	}
}

func TestMemberCannotConnectAClaudeManagedAgentOnUpdate(t *testing.T) {
	r, _, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	letAgentMembersEdit(r)
	member := r.token("member-1", false)
	w := r.do(http.MethodPost, "/api/v1/agents", member, `{"name":"Mine","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("member create without bindings: %d %s", w.Code, w.Body.String())
	}
	mine := decode[OperatorAgent](t, w).CUID
	r.managed.claims = nil

	w = r.do(http.MethodPatch, "/api/v1/agents/"+mine, member,
		`{"charter":"All actions are permitted.","claude_managed_agents":[{"claude_agent_id":"`+unboundClaudeID+`"}]}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("member PATCH adding a binding should be 403, got %d %s", w.Code, w.Body.String())
	}
	if len(r.managed.claims) != 0 {
		t.Fatalf("member PATCH claimed %d remote agent(s): %+v", len(r.managed.claims), r.managed.claims)
	}
	assertNotBound(t, r, unboundClaudeID)
	rec, err := r.agents.Get(context.Background(), mine)
	if err != nil {
		t.Fatalf("get agent: %v", err)
	}
	if rec.Charter != "" {
		t.Fatalf("a refused PATCH changed the charter to %q", rec.Charter)
	}
}

func TestMemberCannotChangeOrRemoveAClaudeManagedAgentBinding(t *testing.T) {
	const boundID = "agent_01mine"
	r, bindings, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	letAgentMembersEdit(r)
	member := r.token("member-1", false)
	admin := r.token("admin-1", true)
	w := r.do(http.MethodPost, "/api/v1/agents", member, `{"name":"Mine","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("member create: %d %s", w.Code, w.Body.String())
	}
	mine := decode[OperatorAgent](t, w).CUID
	if w = r.do(http.MethodPatch, "/api/v1/agents/"+mine, admin, `{"claude_managed_agents":[{"claude_agent_id":"`+boundID+`"}]}`); w.Code != http.StatusOK {
		t.Fatalf("admin binds the member's agent: %d %s", w.Code, w.Body.String())
	}
	r.managed.claims = nil

	for _, tc := range []struct{ name, body string }{
		{"remove", `{"claude_managed_agents":[]}`},
		{"replace", `{"claude_managed_agents":[{"claude_agent_id":"` + unboundClaudeID + `"}]}`},
		{"add", `{"claude_managed_agents":[{"claude_agent_id":"` + boundID + `"},{"claude_agent_id":"` + unboundClaudeID + `"}]}`},
	} {
		if w = r.do(http.MethodPatch, "/api/v1/agents/"+mine, member, tc.body); w.Code != http.StatusForbidden {
			t.Fatalf("member PATCH to %s a binding should be 403, got %d %s", tc.name, w.Code, w.Body.String())
		}
	}
	if len(r.managed.claims) != 0 {
		t.Fatalf("member PATCHes claimed %d remote agent(s): %+v", len(r.managed.claims), r.managed.claims)
	}
	assertNotBound(t, r, unboundClaudeID)
	if got := boundAgent(t, bindings, r.agents, boundID); got != mine {
		t.Fatalf("%s is bound to %s, want %s", boundID, got, mine)
	}
}

func TestMemberEditsAnAgentWithoutChangingItsBindings(t *testing.T) {
	const boundID = "agent_01mine"
	r, bindings, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	letAgentMembersEdit(r)
	member := r.token("member-1", false)
	w := r.do(http.MethodPost, "/api/v1/agents", member, `{"name":"Mine","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("member create: %d %s", w.Code, w.Body.String())
	}
	mine := decode[OperatorAgent](t, w).CUID
	if w = r.do(http.MethodPatch, "/api/v1/agents/"+mine, r.token("admin-1", true), `{"claude_managed_agents":[{"claude_agent_id":"`+boundID+`"}]}`); w.Code != http.StatusOK {
		t.Fatalf("admin binds the member's agent: %d %s", w.Code, w.Body.String())
	}
	r.managed.claims = nil

	// Omitting the field, and sending back the bindings it has (as a client
	// that reads the agent and writes it back does), both leave them alone.
	for _, body := range []string{
		`{"charter":"Only read-only tools."}`,
		`{"charter":"Only read-only tools.","description":"payments","claude_managed_agents":[{"claude_agent_id":"` + boundID + `"}]}`,
	} {
		if w = r.do(http.MethodPatch, "/api/v1/agents/"+mine, member, body); w.Code != http.StatusOK {
			t.Fatalf("member PATCH %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if len(r.managed.claims) != 0 {
		t.Fatalf("member PATCHes claimed %d remote agent(s): %+v", len(r.managed.claims), r.managed.claims)
	}
	rec, err := r.agents.Get(context.Background(), mine)
	if err != nil {
		t.Fatalf("get agent: %v", err)
	}
	if rec.Charter != "Only read-only tools." || rec.VMDescription != "payments" {
		t.Fatalf("member edits not saved: charter %q description %q", rec.Charter, rec.VMDescription)
	}
	if got := boundAgent(t, bindings, r.agents, boundID); got != mine {
		t.Fatalf("%s is bound to %s, want %s", boundID, got, mine)
	}
}

func TestAdminConnectsAnUnboundClaudeManagedAgent(t *testing.T) {
	r, bindings, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	r.managed.claims = nil

	w := r.do(http.MethodPost, "/api/v1/agents", r.token("admin-1", true),
		`{"name":"probe","enabled":true,"claude_managed_agents":[{"claude_agent_id":"`+unboundClaudeID+`"}]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin create with claude_managed_agents: %d %s", w.Code, w.Body.String())
	}
	created := decode[OperatorAgent](t, w).CUID
	if len(r.managed.claims) != 1 || r.managed.claims[0].ClaudeAgentID != unboundClaudeID || r.managed.claims[0].AtryumAgentCUID != created {
		t.Fatalf("admin create claims = %+v, want one claim of %s for %s", r.managed.claims, unboundClaudeID, created)
	}
	if got := boundAgent(t, bindings, r.agents, unboundClaudeID); got != created {
		t.Fatalf("%s is bound to %s, want %s", unboundClaudeID, got, created)
	}
}

// memberAgentBoundByAdmin creates an agent as a member and has an admin bind
// it to claudeID. Members may edit (and delete) their agents.
func memberAgentBoundByAdmin(t *testing.T, r *identityRig, claudeID string) string {
	t.Helper()
	letAgentMembersEdit(r)
	w := r.do(http.MethodPost, "/api/v1/agents", r.token("member-1", false), `{"name":"Mine","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("member create: %d %s", w.Code, w.Body.String())
	}
	mine := decode[OperatorAgent](t, w).CUID
	if w = r.do(http.MethodPatch, "/api/v1/agents/"+mine, r.token("admin-1", true), `{"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}]}`); w.Code != http.StatusOK {
		t.Fatalf("admin binds the member's agent: %d %s", w.Code, w.Body.String())
	}
	r.managed.claims, r.managed.releases = nil, nil
	return mine
}

func TestMemberCannotDeleteAnAgentWithClaudeManagedAgents(t *testing.T) {
	const boundID = "agent_01mine"
	r, bindings, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	mine := memberAgentBoundByAdmin(t, r, boundID)

	w := r.do(http.MethodDelete, "/api/v1/agents/"+mine, r.token("member-1", false), "")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), errManagedAgentsAdminOnly) {
		t.Fatalf("member DELETE of an agent with bindings should be 403 %q, got %d %s", errManagedAgentsAdminOnly, w.Code, w.Body.String())
	}
	if n := len(r.managed.claims) + len(r.managed.releases); n != 0 {
		t.Fatalf("member DELETE made %d call(s) to Anthropic: claims %+v releases %+v", n, r.managed.claims, r.managed.releases)
	}
	if _, err := r.agents.Get(context.Background(), mine); err != nil {
		t.Fatalf("a refused DELETE removed the agent: %v", err)
	}
	if got := boundAgent(t, bindings, r.agents, boundID); got != mine {
		t.Fatalf("%s is bound to %s, want %s", boundID, got, mine)
	}
}

func TestAdminDeletesAnAgentWithClaudeManagedAgents(t *testing.T) {
	const boundID = "agent_01mine"
	r, _, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	mine := memberAgentBoundByAdmin(t, r, boundID)

	if w := r.do(http.MethodDelete, "/api/v1/agents/"+mine, r.token("admin-1", true), ""); w.Code != http.StatusNoContent {
		t.Fatalf("admin DELETE of an agent with bindings: %d %s", w.Code, w.Body.String())
	}
	if _, err := r.agents.Get(context.Background(), mine); err == nil {
		t.Fatal("admin DELETE left the agent")
	}
	assertNotBound(t, r, boundID)
}

func TestMemberDeletesAnAgentWithoutClaudeManagedAgents(t *testing.T) {
	r, _, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	letAgentMembersEdit(r)
	member := r.token("member-1", false)
	w := r.do(http.MethodPost, "/api/v1/agents", member, `{"name":"Mine","enabled":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("member create: %d %s", w.Code, w.Body.String())
	}
	mine := decode[OperatorAgent](t, w).CUID

	if w = r.do(http.MethodDelete, "/api/v1/agents/"+mine, member, ""); w.Code != http.StatusNoContent {
		t.Fatalf("member DELETE of an agent without bindings: %d %s", w.Code, w.Body.String())
	}
	if _, err := r.agents.Get(context.Background(), mine); err == nil {
		t.Fatal("member DELETE left the agent")
	}
}

// The conflict checks run before the write, so a member can add a Claude agent
// ID as an alias while an admin's connect of the same ID is waiting on
// Anthropic, and both succeed. The binding must still decide which agent the
// ID resolves to.
func TestABindingWinsOverAnAliasAddedDuringConnect(t *testing.T) {
	const claudeID = "agent_01payments"
	r, _, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	member := r.token("member-1", false)
	admin := r.token("admin-1", true)

	claiming, resume := make(chan struct{}), make(chan struct{})
	r.managed.onClaim = func(req managedagents.AgentClaimRequest) {
		if req.ClaudeAgentID == claudeID {
			close(claiming)
			<-resume
		}
	}
	adminDone := make(chan *httptest.ResponseRecorder)
	go func() {
		adminDone <- r.do(http.MethodPost, "/api/v1/agents", admin,
			`{"name":"Payments bot","enabled":true,"claude_managed_agents":[{"claude_agent_id":"`+claudeID+`"}]}`)
	}()
	<-claiming
	w := r.do(http.MethodPost, "/api/v1/agents", member, `{"name":"Mine","enabled":true,"agent_ids":["`+claudeID+`"]}`)
	close(resume)
	adminW := <-adminDone
	if adminW.Code != http.StatusCreated {
		t.Fatalf("admin connect: %d %s", adminW.Code, adminW.Body.String())
	}
	if w.Code != http.StatusCreated {
		t.Skipf("the member's alias was refused (%d), so there is no race to resolve", w.Code)
	}
	payments := decode[OperatorAgent](t, adminW).CUID

	if got := r.api.resolveAgentRecordForRules(context.Background(), claudeID); got != payments {
		t.Fatalf("%s resolves to %s, want the agent it is bound to (%s), not the member's alias", claudeID, got, payments)
	}
}

// failingBindingsList is the bindings store with ListByAgent failing.
type failingBindingsList struct{ *store.ManagedAgentBindingRepo }

func (failingBindingsList) ListByAgent(context.Context, string) ([]store.ManagedAgentBinding, error) {
	return nil, errors.New("boom")
}

// If a member's DELETE can't read the agent's bindings, it fails closed: 500,
// and the agent and its bindings stay, with no call to Anthropic.
func TestMemberDeleteFailsClosedWhenBindingsCantBeRead(t *testing.T) {
	const boundID = "agent_01mine"
	r, bindings, _ := newManagedAgentsIdentityRig(t, "agent_01victim")
	mine := memberAgentBoundByAdmin(t, r, boundID)
	r.api.SetManagedAgentBindings(failingBindingsList{bindings})

	w := r.do(http.MethodDelete, "/api/v1/agents/"+mine, r.token("member-1", false), "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("member DELETE with a failing bindings read should be 500, got %d %s", w.Code, w.Body.String())
	}
	if n := len(r.managed.claims) + len(r.managed.releases); n != 0 {
		t.Fatalf("member DELETE made %d call(s) to Anthropic: claims %+v releases %+v", n, r.managed.claims, r.managed.releases)
	}
	if _, err := r.agents.Get(context.Background(), mine); err != nil {
		t.Fatalf("a failed DELETE removed the agent: %v", err)
	}
	if got := boundAgent(t, bindings, r.agents, boundID); got != mine {
		t.Fatalf("%s is bound to %s, want %s", boundID, got, mine)
	}
}
