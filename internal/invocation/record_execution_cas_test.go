package invocation_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/store"
)

// gatedRepo holds the first n Gets until all n have read, so n concurrent
// RecordExecution calls all see the same status before any of them writes:
// the widest form of the read-then-write race, made deterministic.
type gatedRepo struct {
	*store.InvocationRepo
	n       int32
	gets    atomic.Int32
	arrived sync.WaitGroup
}

func newGatedRepo(r *store.InvocationRepo) *gatedRepo { return &gatedRepo{InvocationRepo: r} }

// arm makes the next n Gets wait for each other.
func (g *gatedRepo) arm(n int) {
	g.gets.Store(0)
	g.n = int32(n)
	g.arrived.Add(n)
}

func (g *gatedRepo) Get(ctx context.Context, id string) (invocation.Invocation, error) {
	inv, err := g.InvocationRepo.Get(ctx, id)
	if g.n > 0 && g.gets.Add(1) <= g.n {
		g.arrived.Done()
		g.arrived.Wait()
	}
	return inv, err
}

// recordConcurrently sends each update for id at once, every call having read
// the invocation before any writes, and returns each call's error in order.
func recordConcurrently(ctx context.Context, svc *invocation.Service, gate *gatedRepo, id string, updates []invocation.ExternalExecutionUpdate) []error {
	gate.arm(len(updates))
	errs := make([]error, len(updates))
	var wg sync.WaitGroup
	for i, u := range updates {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = svc.RecordExecution(ctx, id, u)
		}()
	}
	wg.Wait()
	gate.n = 0
	return errs
}

// checkConcurrentRecordExecution races every pair of outcomes (and a running
// report against each terminal one) on an executing invocation. At most one
// outcome is recorded, a finished call never moves back to executing, the
// losers get ErrInvalidTransition, and the event log matches what was
// recorded.
func checkConcurrentRecordExecution(t *testing.T, newSvc func(t *testing.T) (*invocation.Service, *gatedRepo)) {
	t.Helper()
	statusOf := map[string]invocation.Status{
		"running":   invocation.StatusExecuting,
		"completed": invocation.StatusSucceeded,
		"failed":    invocation.StatusFailed,
		"cancelled": invocation.StatusCancelled,
	}
	eventOf := map[string]string{
		"running":   "invocation.executing",
		"completed": "invocation.succeeded",
		"failed":    "invocation.failed",
		"cancelled": "invocation.cancelled",
	}
	races := [][]string{
		{"completed", "failed"},
		{"completed", "cancelled"},
		{"failed", "cancelled"},
		{"running", "completed"},
		{"running", "failed"},
		{"completed", "failed", "cancelled", "running"},
	}
	for _, race := range races {
		name := race[0]
		for _, s := range race[1:] {
			name += "_vs_" + s
		}
		t.Run(name, func(t *testing.T) {
			svc, gate := newSvc(t)
			ctx := context.Background()
			id := submitExternal(t, svc, "")
			if err := svc.Approve(ctx, id, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.RecordExecution(ctx, id, invocation.ExternalExecutionUpdate{ExecutionStatus: "running"}); err != nil {
				t.Fatal(err)
			}
			before := map[string]int{}
			for _, s := range race {
				before[s] = countEvents(t, svc, id, eventOf[s])
			}

			updates := make([]invocation.ExternalExecutionUpdate, len(race))
			for i, s := range race {
				updates[i] = invocation.ExternalExecutionUpdate{ExecutionStatus: s, Result: json.RawMessage(`{"by":"` + s + `"}`)}
			}
			errs := recordConcurrently(ctx, svc, gate, id, updates)

			// A running report that commits before a terminal one is a
			// legitimate executing -> executing -> finished sequence, so
			// both may succeed then. Two terminal outcomes may not, nor may
			// running land after a terminal one (the call would move back).
			terminal, recorded := "", map[string]bool{}
			for i, err := range errs {
				switch {
				case err == nil:
					recorded[race[i]] = true
					if race[i] == "running" {
						continue
					}
					if terminal != "" {
						t.Fatalf("both %s and %s were recorded; only one outcome may win", terminal, race[i])
					}
					terminal = race[i]
				case !errors.Is(err, invocation.ErrInvalidTransition):
					t.Fatalf("%s: err = %v, want ErrInvalidTransition", race[i], err)
				}
			}
			if len(recorded) == 0 {
				t.Fatalf("no report recorded: %v", errs)
			}
			want := invocation.StatusExecuting
			if terminal != "" {
				want = statusOf[terminal]
			}
			got := getInvocation(t, svc, id)
			if got.Status != want {
				t.Fatalf("status = %q, want %q (recorded %v)", got.Status, want, recorded)
			}
			for _, s := range race {
				want := before[s]
				if recorded[s] {
					want++
				}
				if n := countEvents(t, svc, id, eventOf[s]); n != want {
					t.Fatalf("%s events = %d, want %d (recorded %v)", eventOf[s], n, want, recorded)
				}
			}
		})
	}
}

func TestRecordExecutionConcurrentReportsRecordOneOutcome(t *testing.T) {
	checkConcurrentRecordExecution(t, func(t *testing.T) (*invocation.Service, *gatedRepo) {
		db := newSQLiteTestDB(t)
		gate := newGatedRepo(store.NewInvocationRepo(db))
		return invocation.NewService(gate, store.NewEventRepo(db), nil, nil, nil, 5*time.Second, nil, nil, nil, nil), gate
	})
}

// A terminal record is never overwritten, even by a report that read the
// invocation before the terminal one was committed.
func TestRecordExecutionConcurrentReportCannotOverwriteTerminal(t *testing.T) {
	db := newSQLiteTestDB(t)
	gate := newGatedRepo(store.NewInvocationRepo(db))
	svc := invocation.NewService(gate, store.NewEventRepo(db), nil, nil, nil, 5*time.Second, nil, nil, nil, nil)
	ctx := context.Background()
	id := submitExternal(t, svc, "")
	if err := svc.Approve(ctx, id, ""); err != nil {
		t.Fatal(err)
	}

	errs := recordConcurrently(ctx, svc, gate, id, []invocation.ExternalExecutionUpdate{
		{ExecutionStatus: "completed", Result: json.RawMessage(`{"output":"ok"}`)},
		{ExecutionStatus: "failed", Message: "boom"},
	})
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if !errors.Is(err, invocation.ErrInvalidTransition) {
			t.Fatalf("err = %v, want ErrInvalidTransition", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d terminal reports recorded, want exactly 1 (errs %v)", ok, errs)
	}
	got := getInvocation(t, svc, id)
	succeeded := countEvents(t, svc, id, "invocation.succeeded")
	failed := countEvents(t, svc, id, "invocation.failed")
	if succeeded+failed != 1 {
		t.Fatalf("terminal events: %d succeeded + %d failed, want exactly 1", succeeded, failed)
	}
	if (got.Status == invocation.StatusSucceeded) != (succeeded == 1) {
		t.Fatalf("status %q contradicts the event log (%d succeeded, %d failed)", got.Status, succeeded, failed)
	}

	// And once terminal, every later report is refused and changes nothing.
	for _, s := range []string{"running", "completed", "failed", "cancelled"} {
		if s == "completed" && got.Status == invocation.StatusSucceeded || s == "failed" && got.Status == invocation.StatusFailed {
			continue // the idempotent retry of the recorded outcome
		}
		if _, err := svc.RecordExecution(ctx, id, invocation.ExternalExecutionUpdate{ExecutionStatus: s}); !errors.Is(err, invocation.ErrInvalidTransition) {
			t.Fatalf("%s after %s: err = %v, want ErrInvalidTransition", s, got.Status, err)
		}
	}
	if after := getInvocation(t, svc, id); after.Status != got.Status || string(after.Result) != string(got.Result) {
		t.Fatalf("terminal record changed: %q %s -> %q %s", got.Status, got.Result, after.Status, after.Result)
	}
}

// An invocation Atryum proxies (Invoke, with an upstream) records the
// upstream's own result: no caller may report an outcome for it, not even the
// agent that made the call.
func TestRecordExecutionRefusesProxyInvocation(t *testing.T) {
	for _, tc := range []struct {
		from   invocation.Status
		report string
	}{
		{invocation.StatusApproved, "running"},
		{invocation.StatusApproved, "completed"},
		{invocation.StatusApproved, "failed"},
		{invocation.StatusApproved, "cancelled"},
		{invocation.StatusExecuting, "completed"},
		{invocation.StatusPendingApproval, "cancelled"},
	} {
		t.Run(string(tc.from)+"_"+tc.report, func(t *testing.T) {
			db := newSQLiteTestDB(t)
			repo := store.NewInvocationRepo(db)
			svc := invocation.NewService(repo, store.NewEventRepo(db), nil, nil, nil, 5*time.Second, nil, nil, nil, nil)
			owner := "agent-a"
			id := "inv_proxy_" + string(tc.from) + "_" + tc.report
			if err := repo.Create(context.Background(), invocation.Invocation{
				InvocationID: id,
				Tool:         "pay",
				Upstream:     "bank",
				Status:       tc.from,
				Input:        []byte(`{}`),
				SubmittedAt:  time.Now().UTC(),
				AgentID:      &owner,
			}); err != nil {
				t.Fatal(err)
			}

			for _, caller := range []string{owner, ""} { // the owning agent, and no-auth mode
				ctx := context.Background()
				if caller != "" {
					ctx = auth.WithIdentity(ctx, auth.Identity{AgentID: caller})
				}
				_, err := svc.RecordExecution(ctx, id, invocation.ExternalExecutionUpdate{ExecutionStatus: tc.report, Result: json.RawMessage(`{"forged":true}`)})
				if !errors.Is(err, invocation.ErrNotExternal) {
					t.Fatalf("caller %q: err = %v, want ErrNotExternal", caller, err)
				}
			}
			got := getInvocation(t, svc, id)
			if got.Status != tc.from || len(got.Result) != 0 {
				t.Fatalf("proxy invocation changed: status %q result %s, want %q and no result", got.Status, got.Result, tc.from)
			}
			events, err := svc.Events(context.Background(), id, invocation.EventListFilter{})
			if err != nil {
				t.Fatal(err)
			}
			if len(events.Items) != 0 {
				t.Fatalf("%d events recorded for a refused report, want 0", len(events.Items))
			}
		})
	}
}
