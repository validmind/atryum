package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/invocation"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Upgrading a database whose calls already ran some plan steps more than
// once (before steps were claimed) claims each step for one of them, leaves
// every existing value as it was, and refuses new claims on those steps.
func TestPlanStepClaimMigrationOnExistingDuplicates(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	checkPlanStepClaimUpgrade(t, db, DialectSQLite)
}

func TestPostgresPlanStepClaimMigrationOnExistingDuplicates(t *testing.T) {
	if os.Getenv("ATRYUM_POSTGRES_TESTS") != "1" {
		t.Skip("set ATRYUM_POSTGRES_TESTS=1 to run against local PostgreSQL")
	}
	dsn := os.Getenv("ATRYUM_POSTGRES_TEST_DSN")
	if dsn == "" {
		dsn = localPostgresTestDSN
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	schema := fmt.Sprintf("atryum_test_%d", time.Now().UnixNano())
	if _, err := db.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) })
	if _, err := db.Exec(`SET search_path TO ` + schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`SET app.tenant_id = 'default'`); err != nil {
		t.Fatal(err)
	}
	checkPlanStepClaimUpgrade(t, db, DialectPostgres)
}

func checkPlanStepClaimUpgrade(t *testing.T, db *sql.DB, dialect Dialect) {
	t.Helper()
	ctx := context.Background()
	if err := ensureMigrationsTable(db); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.Version >= 36 {
			break
		}
		if err := applyMigration(db, m, dialect); err != nil {
			t.Fatalf("migration %s: %v", m.Name, err)
		}
	}

	repo := NewInvocationRepoWithDialect(db, dialect)
	step := func(i int) *int { return &i }
	plan := func(id string) *string { return &id }
	now := time.Now().UTC()
	rows := []struct {
		id     string
		plan   *string
		step   *int
		status invocation.Status
	}{
		{"inv_a1", plan("plan_a"), step(0), invocation.StatusSucceeded},
		{"inv_a2", plan("plan_a"), step(0), invocation.StatusSucceeded}, // ran step 1 again
		{"inv_a3", plan("plan_a"), step(0), invocation.StatusDenied},
		{"inv_a4", plan("plan_a"), step(1), invocation.StatusFailed},
		{"inv_a5", plan("plan_a"), step(2), invocation.StatusPendingApproval},
		{"inv_a6", plan("plan_a"), nil, invocation.StatusSucceeded}, // a status poll
		{"inv_b1", plan("plan_b"), step(0), invocation.StatusExecuting},
		{"inv_b2", plan("plan_b"), step(0), invocation.StatusApproved},
		{"inv_c1", nil, nil, invocation.StatusSucceeded},
	}
	for i, r := range rows {
		if err := repo.Create(ctx, invocation.Invocation{
			InvocationID: r.id, Tool: "t", Upstream: "u", Status: r.status, Input: []byte(`{}`),
			SubmittedAt: now.Add(time.Duration(i) * time.Second), PlanID: r.plan, PlanStepIndex: r.step,
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := InitDBWithDialect(db, dialect); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if err := InitDBWithDialect(db, dialect); err != nil {
		t.Fatalf("upgrade again: %v", err)
	}

	claims := map[string]sql.NullInt64{}
	got, err := db.Query(`SELECT invocation_id, plan_step_index, plan_step_claim, status FROM invocations`)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	for got.Next() {
		var id, status string
		var idx, claim sql.NullInt64
		if err := got.Scan(&id, &idx, &claim, &status); err != nil {
			t.Fatal(err)
		}
		claims[id] = claim
		for _, r := range rows {
			if r.id != id {
				continue
			}
			if (r.step == nil) != !idx.Valid || (r.step != nil && int64(*r.step) != idx.Int64) || status != string(r.status) {
				t.Fatalf("%s changed: step %v status %s", id, idx, status)
			}
		}
	}
	if err := got.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"inv_a1": 0, "inv_a4": 1, "inv_b1": 0}
	for id, claim := range claims {
		w, ok := want[id]
		if ok != claim.Valid || (ok && claim.Int64 != w) {
			t.Fatalf("%s claim = %v, want %v (claimed %v)", id, claim, w, ok)
		}
	}

	if highest, found, err := repo.HighestClaimedPlanStep(ctx, "plan_a"); err != nil || !found || highest != 1 {
		t.Fatalf("highest claimed step of plan_a = %d, %v, %v; want 1", highest, found, err)
	}
	if _, found, err := repo.HighestClaimedPlanStep(ctx, "plan_none"); err != nil || found {
		t.Fatalf("highest claimed step of a plan with none = %v, %v; want none", found, err)
	}

	newInv := func(id string, idx int) invocation.Invocation {
		inv := invocation.Invocation{InvocationID: id, Tool: "t", Upstream: "u", Status: invocation.StatusReceived, Input: []byte(`{}`), SubmittedAt: now}
		if err := repo.Create(ctx, inv); err != nil {
			t.Fatal(err)
		}
		inv.PlanID, inv.PlanStepIndex = plan("plan_a"), step(idx)
		return inv
	}
	if err := repo.ClaimPlanStep(ctx, newInv("inv_new0", 0)); !errors.Is(err, invocation.ErrPlanStepTaken) {
		t.Fatalf("claiming a step that ran: %v, want ErrPlanStepTaken", err)
	}
	// A refused claim inside a transaction leaves it to be rolled back.
	taken := newInv("inv_new1", 1)
	err = InTx(ctx, db, func(ctx context.Context, _ *sql.Tx) error {
		return repo.ClaimPlanStep(ctx, taken)
	})
	if !errors.Is(err, invocation.ErrPlanStepTaken) {
		t.Fatalf("claiming a step that ran, in a transaction: %v, want ErrPlanStepTaken", err)
	}
	fresh := newInv("inv_new2", 2)
	if err := repo.ClaimPlanStep(ctx, fresh); err != nil {
		t.Fatalf("claiming a step that has not run: %v", err)
	}
	if err := repo.ClaimPlanStep(ctx, fresh); err != nil {
		t.Fatalf("claiming it again for the same call: %v", err)
	}
	if highest, _, _ := repo.HighestClaimedPlanStep(ctx, "plan_a"); highest != 2 {
		t.Fatalf("highest claimed step of plan_a = %d after claiming step 3, want 2", highest)
	}
}
