package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/mcp"
	storemigrations "github.com/validmind/atryum/pkg/migrations"
	"github.com/validmind/atryum/pkg/tenant"
)

// ownerMigratedDB makes a database owned by a login that isn't a superuser,
// migrates it as that login, and returns the owner's URL and a superuser
// connection to the same database.
func ownerMigratedDB(t *testing.T) (ownerURL string, super *sql.DB) {
	t.Helper()
	if os.Getenv("ATRYUM_POSTGRES_TESTS") != "1" {
		t.Skip("set ATRYUM_POSTGRES_TESTS=1 to run against local PostgreSQL")
	}
	dsn := os.Getenv("ATRYUM_POSTGRES_TEST_DSN")
	if dsn == "" {
		dsn = localPostgresTestDSN
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })

	name := fmt.Sprintf("atryum_force_%d", time.Now().UnixNano())
	pw := rand.Text()
	for _, q := range []string{
		`CREATE ROLE ` + name + ` LOGIN NOSUPERUSER PASSWORD '` + pw + `'`,
		`CREATE DATABASE ` + name + ` OWNER ` + name,
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		admin.Exec(`DROP DATABASE ` + name + ` WITH (FORCE)`)
		admin.Exec(`DROP ROLE ` + name)
	})

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	super, err = sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { super.Close() })

	u.User = url.UserPassword(name, pw)
	ownerURL = u.String()
	owner, _, err := OpenDatabase(ownerURL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := InitDBWithDialect(owner, DialectPostgres); err != nil {
		t.Fatalf("migrate as the owner: %v", err)
	}
	return ownerURL, super
}

// Row-level security is forced, so the tables' owner, through Atryum's pool,
// sees only the tenant on the call's context, and with no tenant set at all
// sees nothing.
func TestPostgresForcedRowSecurityBindsOwner(t *testing.T) {
	ownerURL, super := ownerMigratedDB(t)

	// Every table with a tenant_id column, including any added after the
	// migration that forces row-level security, has it enabled and forced.
	var unforced []string
	rows, err := super.Query(`SELECT c.relname FROM pg_class c
		WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r'
		  AND (c.relrowsecurity AND NOT c.relforcerowsecurity
		    OR EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped)
		       AND NOT (c.relrowsecurity AND c.relforcerowsecurity))
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		unforced = append(unforced, n)
	}
	rows.Close()
	if len(unforced) > 0 {
		t.Errorf("row-level security isn't forced on %v", unforced)
	}

	owner, _, err := OpenDatabase(ownerURL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	servers := NewServerRepoWithDialect(owner, DialectPostgres)
	a := tenant.With(context.Background(), "bank-a")
	b := tenant.With(context.Background(), "bank-b")
	if err := servers.CreateServer(a, mcp.Upstream{Name: "payments", Mode: mcp.UpstreamModeHTTP, BaseURL: "https://a.example/mcp", Enabled: true}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	if _, err := servers.GetServer(a, "payments"); err != nil {
		t.Fatalf("bank-a reading its own server: %v", err)
	}
	if got, err := servers.GetServer(b, "payments"); err == nil {
		t.Fatalf("the owner, acting for bank-b, read bank-a's server %q", got.BaseURL)
	}

	// A plain connection as the owner sets no tenant and sees no rows.
	plain, err := sql.Open("pgx", ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	var n int
	if err := plain.QueryRow(`SELECT count(*) FROM mcp_servers`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the owner with no tenant set counts %d servers, %v; want 0", n, err)
	}
}

// A migration runs as the owner and reaches every tenant's rows, through the
// owner's migrate policy, which the runner turns on in the migration's
// transaction only. A login that isn't the owner gains nothing by setting
// app.migrating itself.
func TestPostgresMigrationReachesEveryTenant(t *testing.T) {
	ownerURL, super := ownerMigratedDB(t)

	owner, _, err := OpenDatabase(ownerURL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	servers := NewServerRepoWithDialect(owner, DialectPostgres)
	for _, id := range []string{"bank-a", "bank-b"} {
		if err := servers.CreateServer(tenant.With(context.Background(), id), mcp.Upstream{Name: "payments", Mode: mcp.UpstreamModeHTTP, BaseURL: "https://" + id + ".example/mcp", Enabled: true}); err != nil {
			t.Fatalf("CreateServer %s: %v", id, err)
		}
	}

	backfill := []storemigrations.Definition{{Version: 1, Name: "disable_all", Steps: []storemigrations.Step{
		storemigrations.Raw("disable every server", `UPDATE mcp_servers SET enabled = 0`),
	}}}
	if err := RunExtensionMigrationsWithDialect(owner, DialectPostgres, "forcetest", backfill); err != nil {
		t.Fatalf("extension migration as the owner: %v", err)
	}
	var enabled int
	if err := super.QueryRow(`SELECT count(*) FROM mcp_servers WHERE enabled <> 0`).Scan(&enabled); err != nil || enabled != 0 {
		t.Fatalf("%d servers still enabled after the migration, %v; want 0 (it should reach both tenants)", enabled, err)
	}

	// Outside a migration the owner is bound again.
	if got, err := servers.GetServer(tenant.With(context.Background(), "bank-c"), "payments"); err == nil {
		t.Fatalf("after the migration, bank-c read %q", got.BaseURL)
	}

	// A login that isn't the owner: app.migrating doesn't open the policy.
	var dbName string
	if err := super.QueryRow(`SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatal(err)
	}
	app, pw := dbName+"_app", rand.Text()
	for _, q := range []string{
		`CREATE ROLE ` + app + ` LOGIN PASSWORD '` + pw + `'`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO ` + app,
	} {
		if _, err := super.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	defer func() {
		super.Exec(`DROP OWNED BY ` + app)
		super.Exec(`DROP ROLE ` + app)
	}()
	u, _ := url.Parse(ownerURL)
	u.User = url.UserPassword(app, pw)
	appDB, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer appDB.Close()
	conn, err := appDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var n int
	if _, err := conn.ExecContext(context.Background(), `SELECT set_config('app.migrating', 'on', false)`); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(context.Background(), `SELECT count(*) FROM mcp_servers`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a login that isn't the owner, with app.migrating on, counts %d servers, %v; want 0", n, err)
	}
}
