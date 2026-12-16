package atryum

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/validmind/atryum/pkg/tenant"
)

// OpenPostgres refuses a login that row-level security doesn't bind (the
// tables' owner, a superuser) and accepts one that owns nothing;
// OpenPostgresUnchecked opens either.
func TestPostgresOpenPostgresChecksTheLogin(t *testing.T) {
	if os.Getenv("ATRYUM_POSTGRES_TESTS") != "1" {
		t.Skip("set ATRYUM_POSTGRES_TESTS=1 to run against local PostgreSQL")
	}
	dsn := os.Getenv("ATRYUM_POSTGRES_TEST_DSN")
	if dsn == "" {
		dsn = "postgresql://postgres:password@127.0.0.1:5432/postgres"
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	name := fmt.Sprintf("atryum_open_%d", time.Now().UnixNano())
	owner, app, pw := name+"_owner", name+"_app", rand.Text()
	for _, q := range []string{
		`CREATE ROLE ` + owner + ` LOGIN NOSUPERUSER PASSWORD '` + pw + `'`,
		`CREATE ROLE ` + app + ` LOGIN NOSUPERUSER PASSWORD '` + pw + `'`,
		`CREATE DATABASE ` + name + ` OWNER ` + owner,
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	defer func() {
		admin.Exec(`DROP DATABASE ` + name + ` WITH (FORCE)`)
		admin.Exec(`DROP ROLE ` + app)
		admin.Exec(`DROP ROLE ` + owner)
	}()

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	superURL := u.String()
	u.User = url.UserPassword(owner, pw)
	ownerURL := u.String()
	u.User = url.UserPassword(app, pw)
	appURL := u.String()

	if err := Migrate(ownerURL); err != nil {
		t.Fatalf("migrate as the owner: %v", err)
	}
	ownerDB, err := OpenPostgresUnchecked(ownerURL)
	if err != nil {
		t.Fatalf("OpenPostgresUnchecked as the owner: %v", err)
	}
	defer ownerDB.Close()
	if _, err := ownerDB.Exec(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO ` + app); err != nil {
		t.Fatal(err)
	}
	if err := ownerDB.Ping(); err != nil {
		t.Fatalf("the unchecked owner pool: %v", err)
	}

	for who, dsn := range map[string]string{"the tables' owner": ownerURL, "a superuser": superURL} {
		db, err := OpenPostgres(dsn)
		if err == nil {
			db.Close()
			t.Errorf("OpenPostgres as %s: opened, want refused", who)
			continue
		}
		if !strings.Contains(err.Error(), "bypasses row-level security") {
			t.Errorf("OpenPostgres as %s: %v, want a row-level security refusal", who, err)
		}
	}

	db, err := OpenPostgres(appURL)
	if err != nil {
		t.Fatalf("OpenPostgres as a login that owns nothing: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(tenant.With(context.Background(), "bank-a"), `SELECT count(*) FROM mcp_servers`).Scan(&n); err != nil {
		t.Fatalf("querying through the checked pool: %v", err)
	}
}
