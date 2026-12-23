package atryum

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/validmind/atryum/internal/store"
)

// A Claude agent ID bound to one agent and listed as another agent's alias
// resolves to the agent it is bound to. Only an admin binds a Claude agent;
// an agent's members set its aliases.
func TestABindingWinsOverAnAliasWhenResolvingAnAgent(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "lookup.db"))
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
		{ID: "payments", VMCUID: "payments", VMName: "Payments bot", AgentIDs: `[]`},
		{ID: "helper", VMCUID: "helper", VMName: "Helper", AgentIDs: `["agent_01payments","helper-cli"]`},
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

	lookup := &agentsLookupAdapter{repo: agents, managedBindings: bindings}
	for _, tc := range []struct{ identity, want string }{
		{"agent_01payments", "payments"}, // bound to Payments bot, alias of Helper
		{"helper-cli", "helper"},         // alias only
		{"payments", "payments"},         // primary key
	} {
		rec, err := lookup.GetByAgentID(ctx, tc.identity)
		if err != nil {
			t.Fatalf("GetByAgentID(%s): %v", tc.identity, err)
		}
		if rec.ID != tc.want {
			t.Fatalf("GetByAgentID(%s) = %s, want %s", tc.identity, rec.ID, tc.want)
		}
	}
	if _, err := lookup.GetByAgentID(ctx, "agent_01nobody"); err == nil {
		t.Fatal("an unknown identity resolved")
	}
}
