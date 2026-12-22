package atryum

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/invocation/policy"
	"github.com/validmind/atryum/internal/store"
)

// Disabling an agent stops every way it authenticates, not only its atr_
// keys: a JWT identity, a Claude Managed Agent bound to it, and a
// self-declared agent_id that resolves to it are all refused. Another,
// enabled agent is unaffected.
func TestDisabledAgentIsRefusedOnEveryIdentity(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "disabled.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.InitDB(db); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	ctx := context.Background()
	agents := store.NewAgentsRepo(db)
	bindings := store.NewManagedAgentBindingRepo(db)
	for _, a := range []store.AgentRecord{
		{ID: "payments", VMCUID: "payments", VMName: "Payments bot", AgentIDs: `["payments-cli"]`, Enabled: true},
		{ID: "helper", VMCUID: "helper", VMName: "Helper", AgentIDs: `["helper-cli"]`, Enabled: true},
	} {
		if err := agents.Create(ctx, a); err != nil {
			t.Fatalf("create %s: %v", a.ID, err)
		}
	}
	if err := bindings.ReplaceForAgent(ctx, "payments", []store.ManagedAgentBinding{
		{ID: "b1", AgentCUID: "payments", Account: "default", ClaudeAgentID: "agent_01payments"},
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := agents.UpdateEnabled(ctx, "payments", false); err != nil {
		t.Fatalf("disable: %v", err)
	}

	svc := invocation.NewService(
		store.NewInvocationRepo(db), store.NewEventRepo(db), nil, nil,
		policy.AlwaysApproveProvider{}, 5*time.Second, nil,
		&agentsLookupAdapter{repo: agents, managedBindings: bindings}, nil, nil,
	)
	svc.SetPlanStore(store.NewPlansRepo(db), store.NewPlanEventsRepo(db), nil, nil)
	submit := func(ctx context.Context, selfDeclared string) error {
		_, err := svc.Submit(ctx, invocation.ExternalSubmitRequest{Tool: "Bash", Input: map[string]any{"command": "ls"}, AgentID: selfDeclared})
		return err
	}
	jwt := func(agentID string) context.Context {
		return auth.WithIdentity(ctx, auth.Identity{AgentID: agentID, Issuer: "https://idp.example.com", Subject: "s", Method: auth.IdentityMethodJWT})
	}
	managed := func(agentID string) context.Context {
		return auth.WithIdentity(ctx, auth.Identity{AgentID: agentID, Method: auth.IdentityMethodManagedAgent})
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		self string
	}{
		{"JWT identity that is an alias of the disabled agent", jwt("payments-cli"), ""},
		{"Claude Managed Agent bound to the disabled agent", managed("agent_01payments"), ""},
		{"self-declared agent_id of the disabled agent", ctx, "payments-cli"},
	} {
		err := submit(tc.ctx, tc.self)
		if err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Fatalf("%s: Submit err = %v, want the agent refused as disabled", tc.name, err)
		}
		_, err = svc.SubmitPlan(tc.ctx, invocation.PlanSubmitRequest{AgentID: tc.self, Goal: "g", Actions: []invocation.PlanAction{{Server: "s", Tool: "t"}}})
		if err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Fatalf("%s: SubmitPlan err = %v, want the agent refused as disabled", tc.name, err)
		}
	}
	if err := submit(jwt("helper-cli"), ""); err != nil && strings.Contains(err.Error(), "disabled") {
		t.Fatalf("an enabled agent was refused: %v", err)
	}
}
