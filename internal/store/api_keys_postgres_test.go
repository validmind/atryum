package store

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"testing"
	"time"
)

// An embedder's database role may have no privileges on agent_members (Agent
// Authority revokes them). Its keys must still resolve: ResolveActive must not
// name agent_members in a statement for a creator the membership check
// doesn't apply to, since PostgreSQL refuses a statement that names a table
// the role can't read even when that part is never evaluated. An Atryum-login
// member's key on an agent they don't belong to is still refused.
func TestPostgresAPIKeysResolveActiveWithoutAgentMembersPrivileges(t *testing.T) {
	app := openTenantTestDB(t)
	ctx := context.Background()

	var dbName, role string
	if err := app.QueryRowContext(ctx, `SELECT current_database(), current_user`).Scan(&dbName, &role); err != nil {
		t.Fatal(err)
	}
	dsn := os.Getenv("ATRYUM_POSTGRES_TEST_DSN")
	if dsn == "" {
		dsn = localPostgresTestDSN
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + dbName
	owner, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ownerExec := func(q string) {
		t.Helper()
		if _, err := owner.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	agents := NewAgentsRepoWithDialect(app, DialectPostgres)
	for _, id := range []string{"agent-1", "agent-2"} {
		if err := agents.Create(ctx, AgentRecord{ID: id, VMCUID: id, VMName: id, Enabled: true}); err != nil {
			t.Fatalf("seed agent %s: %v", id, err)
		}
	}
	keys := NewAPIKeysRepoWithDialect(app, DialectPostgres)
	users := NewUsersRepoWithDialect(app, DialectPostgres)
	// Agent Authority's resolver rows: a users row with no role or login.
	if _, err := app.ExecContext(ctx, `INSERT INTO users (id, issuer, subject, email, name) VALUES ('p-1', 'agent-authority', 'p-1', 'p@example-bank.com', 'P')`); err != nil {
		t.Fatalf("embedder users row: %v", err)
	}
	dave, err := users.UpsertLogin(ctx, "https://idp.example", "sub-d", "d@example.com", "Dave", UserRoleAdmin)
	if err != nil {
		t.Fatalf("UpsertLogin: %v", err)
	}
	for _, k := range []APIKey{
		{AgentID: "agent-1", CreatedBy: "p-1", KeyHash: "h-embedder", KeyPrefix: "p1"},
		{AgentID: "agent-2", CreatedBy: dave.ID, KeyHash: "h-dave", KeyPrefix: "p2"},
	} {
		if _, err := keys.Create(ctx, k); err != nil {
			t.Fatalf("Create: %v", err)
		}
	}

	ownerExec(`REVOKE ALL PRIVILEGES ON agent_members FROM ` + role)
	if _, err := keys.ResolveActive(ctx, "h-embedder", time.Now()); err != nil {
		t.Fatalf("an embedder's key without agent_members privileges: %v, want it to resolve", err)
	}
	if _, err := keys.ResolveActive(ctx, "h-dave", time.Now()); err != nil {
		t.Fatalf("an Atryum-login admin's key without agent_members privileges: %v, want it to resolve", err)
	}

	ownerExec(`GRANT SELECT ON agent_members TO ` + role)
	if _, err := users.UpsertLogin(ctx, "https://idp.example", "sub-d", "d@example.com", "Dave", UserRoleMember); err != nil {
		t.Fatalf("UpsertLogin demote: %v", err)
	}
	if _, err := keys.ResolveActive(ctx, "h-dave", time.Now()); err != sql.ErrNoRows {
		t.Fatalf("a demoted Atryum-login user's key on an agent they don't belong to: %v, want sql.ErrNoRows", err)
	}
}
