package invocation_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/publicerr"
	"github.com/validmind/atryum/internal/store"
)

// assertWholeTextPublic checks that err is marked for the agent with its
// whole text, so the agent-facing endpoints pass it on unchanged.
func assertWholeTextPublic(t *testing.T, err error) {
	t.Helper()
	msg, ok := publicerr.Message(err)
	if !ok || msg != err.Error() {
		t.Fatalf("err %q: agent sees %q (marked %t), want its whole text", err, msg, ok)
	}
}

// A report that lost a race to another outcome is told so, in the same words
// as before: the rejection is the agent's to see.
func TestLostReportRaceIsMarkedForTheAgent(t *testing.T) {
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
	lost := 0
	for _, err := range errs {
		if err == nil {
			continue
		}
		lost++
		if !errors.Is(err, invocation.ErrInvalidTransition) {
			t.Fatalf("err = %v, want ErrInvalidTransition", err)
		}
		assertWholeTextPublic(t, err)
	}
	if lost != 1 {
		t.Fatalf("%d reports lost, want 1 (errs %v)", lost, errs)
	}
}

// A cancel that lost a race to a decision is told the plan changed, in the
// same words as before.
func TestStalePlanCancelIsMarkedForTheAgent(t *testing.T) {
	env := newSQLiteCASEnv(t, "")
	plan := env.pendingPlan(t, "external", "deploy")
	held, release := env.gate.holdFirst(plan.PlanID)
	staleErr := make(chan error, 1)
	go func() {
		_, err := env.svc.CancelPlan(context.Background(), plan.PlanID)
		staleErr <- err
	}()
	<-held
	if _, err := env.svc.DenyPlan(context.Background(), plan.PlanID, "no", "alice"); err != nil {
		t.Fatal(err)
	}
	release()
	err := <-staleErr
	if !errors.Is(err, invocation.ErrPlanConflict) {
		t.Fatalf("stale cancel: err = %v, want ErrPlanConflict", err)
	}
	assertWholeTextPublic(t, err)
}
