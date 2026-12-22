package invocation_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/config"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/invocation/policy"
	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/store"
)

// planGate holds the first Get of one plan until released, so a test can
// make a decision read the plan, let another change land, then write.
type planGate struct {
	mu     sync.Mutex
	planID string
	n      int // Gets to hold together (0: none)
	seen   int
	all    chan struct{} // closed once n Gets arrived
	held   chan struct{} // closed once the first held Get arrived
	open   chan struct{} // closed to let held Gets through (nil: when all arrived)
}

// holdTogether makes the next n Gets of planID wait for each other, so n
// concurrent decisions all read the same status before any writes.
func (g *planGate) holdTogether(planID string, n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.planID, g.n, g.seen = planID, n, 0
	g.all, g.held, g.open = make(chan struct{}), make(chan struct{}), nil
}

// holdFirst holds the next Get of planID until release is called.
func (g *planGate) holdFirst(planID string) (held <-chan struct{}, release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.planID, g.n, g.seen = planID, 1, 0
	g.all, g.held, g.open = make(chan struct{}), make(chan struct{}), make(chan struct{})
	open := g.open
	return g.held, func() { close(open) }
}

func (g *planGate) wait(id string) {
	g.mu.Lock()
	if g.n == 0 || id != g.planID || g.seen >= g.n {
		g.mu.Unlock()
		return
	}
	g.seen++
	if g.seen == 1 {
		close(g.held)
	}
	if g.seen == g.n {
		close(g.all)
	}
	all, open := g.all, g.open
	g.mu.Unlock()
	select {
	case <-all:
	case <-time.After(5 * time.Second):
	}
	if open != nil {
		select {
		case <-open:
		case <-time.After(5 * time.Second):
		}
	}
}

type gatedPlans struct {
	*store.PlansRepo
	gate *planGate
}

func (p gatedPlans) Get(ctx context.Context, id string) (invocation.Plan, error) {
	plan, err := p.PlansRepo.Get(ctx, id)
	p.gate.wait(id)
	return plan, err
}

// casJudge approves plans and answers adherence with verdict, counting calls.
// With together > 0 the first `together` adherence calls wait for each other.
type casJudge struct {
	calls    atomic.Int32
	verdict  atomic.Value // string
	mu       sync.Mutex
	together int
	arrived  int
	all      chan struct{}
}

func newCASJudge() *casJudge {
	j := &casJudge{}
	j.verdict.Store("follows_plan")
	return j
}

func (j *casJudge) waitTogether(n int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.together, j.arrived, j.all = n, 0, make(chan struct{})
}

func (j *casJudge) EvaluatePlan(context.Context, invocation.PlanEvaluateRequest) (invocation.PlanEvaluateResponse, error) {
	return invocation.PlanEvaluateResponse{Verdict: "approved"}, nil
}

func (j *casJudge) EvaluatePlanAdherence(context.Context, invocation.PlanAdherenceRequest) (invocation.PlanAdherenceResponse, error) {
	j.calls.Add(1)
	j.mu.Lock()
	var all chan struct{}
	if j.together > 0 && j.arrived < j.together {
		j.arrived++
		if j.arrived == j.together {
			close(j.all)
		}
		all = j.all
	}
	j.mu.Unlock()
	if all != nil {
		select {
		case <-all:
		case <-time.After(5 * time.Second):
		}
	}
	return invocation.PlanAdherenceResponse{Verdict: j.verdict.Load().(string), Reason: "test"}, nil
}

type casEnv struct {
	svc   *invocation.Service
	db    *sql.DB
	invs  *store.InvocationRepo
	judge *casJudge
	gate  *planGate
}

// newCASEnv builds a service the way pkg/atryum wires one (plans, events and
// invocation writes joining one transaction), on db in dialect, with an
// upstream "bank" at upstreamURL ("" for none).
func newCASEnv(t *testing.T, db *sql.DB, dialect store.Dialect, upstreamURL string, judge *casJudge, gate *planGate) *casEnv {
	t.Helper()
	cfg := config.Config{}
	if upstreamURL != "" {
		cfg.Upstreams = []config.UpstreamConfig{{Name: "bank", Mode: "http", BaseURL: upstreamURL, Enabled: true, TimeoutSeconds: 5}}
	}
	resolver := mcp.NewResolver(store.NewServerRepoWithDialect(db, dialect), cfg)
	if err := resolver.BootstrapIfEmpty(context.Background()); err != nil {
		t.Fatal(err)
	}
	agents := agentLookupStub{byAgentID: map[string]invocation.AgentRecord{
		"agent-a": {ID: "agent-rec-a", Charter: "Only run planned commands."},
	}}
	invs := store.NewInvocationRepoWithDialect(db, dialect)
	svc := invocation.NewService(invs, store.NewEventRepoWithDialect(db, dialect), resolver, mcp.NewHTTPClient(), policy.AlwaysApproveProvider{}, 5*time.Second, nil, agents, nil, nil)
	svc.SetTx(func(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
		return store.InTx(ctx, db, fn)
	})
	svc.SetPlanStore(gatedPlans{store.NewPlansRepoWithDialect(db, dialect), gate}, store.NewPlanEventsRepoWithDialect(db, dialect), judge, []string{"localhost:8080"})
	return &casEnv{svc: svc, db: db, invs: invs, judge: judge, gate: gate}
}

func newSQLiteCASEnv(t *testing.T, upstreamURL string) *casEnv {
	return newCASEnv(t, newSQLiteTestDB(t), store.DialectSQLite, upstreamURL, newCASJudge(), &planGate{})
}

// postgresCASEnvs returns two replicas (separate pools) on one throwaway
// Postgres schema, sharing a judge and a plan gate.
func postgresCASEnvs(t *testing.T, upstreamURL string) (*casEnv, *casEnv) {
	t.Helper()
	return postgresCASEnvsAt(t, upstreamURL, "")
}

// postgresCASEnvsAt is postgresCASEnvs on connections whose default
// transaction isolation is isolation ("" keeps the server's default).
func postgresCASEnvsAt(t *testing.T, upstreamURL, isolation string) (*casEnv, *casEnv) {
	t.Helper()
	dsn, _ := postgresReplicas(t, upstreamURL)
	if isolation != "" {
		dsn += "&default_transaction_isolation=" + url.QueryEscape(isolation)
	}
	judge, gate := newCASJudge(), &planGate{}
	open := func() *casEnv {
		db, err := store.OpenPostgres(dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		if err := store.InitDBWithDialect(db, store.DialectPostgres); err != nil {
			t.Fatal(err)
		}
		return newCASEnv(t, db, store.DialectPostgres, upstreamURL, judge, gate)
	}
	return open(), open()
}

func (e *casEnv) pendingPlan(t *testing.T, server string, tools ...string) invocation.Plan {
	t.Helper()
	actions := make([]invocation.PlanAction, 0, len(tools))
	for _, tool := range tools {
		actions = append(actions, invocation.PlanAction{Server: server, Tool: tool, InputSummary: "run " + tool})
	}
	plan, err := e.svc.SubmitPlan(context.Background(), invocation.PlanSubmitRequest{AgentID: "agent-a", Source: server, Goal: "do the work", Actions: actions})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Status != invocation.PlanStatusPendingApproval {
		t.Fatalf("submitted plan status = %s, want pending_approval", plan.Status)
	}
	return plan
}

func (e *casEnv) approvedPlan(t *testing.T, server string, tools ...string) invocation.Plan {
	t.Helper()
	plan := e.pendingPlan(t, server, tools...)
	plan, err := e.svc.ApprovePlan(context.Background(), plan.PlanID, 0, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func (e *casEnv) submit(t *testing.T, tool string) invocation.InvocationResponse {
	t.Helper()
	resp, err := e.svc.Submit(context.Background(), invocation.ExternalSubmitRequest{Source: "external", Tool: tool, AgentID: "agent-a", Input: map[string]any{"cmd": tool}})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func planEventTypes(t *testing.T, svc *invocation.Service, planID string) []string {
	t.Helper()
	evts, err := svc.PlanEvents(context.Background(), planID, invocation.EventListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evts.Items {
		out = append(out, e.Type)
	}
	return out
}

func countPlanEvents(types []string, names ...string) int {
	n := 0
	for _, ty := range types {
		for _, name := range names {
			if ty == name {
				n++
			}
		}
	}
	return n
}

type planDecision struct {
	name  string
	event string
	want  invocation.PlanStatus
	run   func(svc *invocation.Service, id string) (invocation.Plan, error)
}

var (
	approveDecision = planDecision{"approve", "plan.approved", invocation.PlanStatusApproved, func(svc *invocation.Service, id string) (invocation.Plan, error) {
		return svc.ApprovePlan(context.Background(), id, 0, "alice")
	}}
	denyDecision = planDecision{"deny", "plan.denied", invocation.PlanStatusDenied, func(svc *invocation.Service, id string) (invocation.Plan, error) {
		return svc.DenyPlan(context.Background(), id, "no", "bob")
	}}
	reviseDecision = planDecision{"revise", "plan.needs_revision", invocation.PlanStatusNeedsRevision, func(svc *invocation.Service, id string) (invocation.Plan, error) {
		return svc.RequestPlanRevision(context.Background(), id, "split it", "carol")
	}}
	cancelDecision = planDecision{"cancel", "plan.cancelled", invocation.PlanStatusCancelled, func(svc *invocation.Service, id string) (invocation.Plan, error) {
		return svc.CancelPlan(context.Background(), id)
	}}
	expireDecision = planDecision{"expire", "plan.expired", invocation.PlanStatusExpired, func(svc *invocation.Service, id string) (invocation.Plan, error) {
		return svc.ExpirePlan(context.Background(), id, "dave")
	}}
)

// raceDecisions runs a on ea and b on eb at once, both having read the plan
// before either writes, and checks exactly one wins: the loser gets
// ErrPlanConflict, the plan is in the winner's status, and the plan's events
// record only the winner's decision.
func raceDecisions(t *testing.T, ea, eb *casEnv, planID string, a, b planDecision) {
	t.Helper()
	ea.gate.holdTogether(planID, 2)
	type result struct {
		plan invocation.Plan
		err  error
	}
	var ra, rb result
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); ra.plan, ra.err = a.run(ea.svc, planID) }()
	go func() { defer wg.Done(); rb.plan, rb.err = b.run(eb.svc, planID) }()
	wg.Wait()

	if (ra.err == nil) == (rb.err == nil) {
		t.Fatalf("%s vs %s: errors %v / %v, want exactly one decision to win", a.name, b.name, ra.err, rb.err)
	}
	winner, loserErr := a, rb.err
	if ra.err != nil {
		winner, loserErr = b, ra.err
	}
	if !errors.Is(loserErr, invocation.ErrPlanConflict) {
		t.Fatalf("losing decision error = %v, want ErrPlanConflict", loserErr)
	}
	got, err := ea.svc.GetPlan(context.Background(), planID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != winner.want {
		t.Fatalf("plan status = %s, want the winner's %s", got.Status, winner.want)
	}
	types := planEventTypes(t, ea.svc, planID)
	names := []string{a.event}
	if b.event != a.event {
		names = append(names, b.event)
	}
	if n := countPlanEvents(types, names...); n != 1 {
		t.Fatalf("plan events %v: %d decision events for %s/%s, want 1", types, n, a.event, b.event)
	}
	if countPlanEvents(types, winner.event) != 1 {
		t.Fatalf("plan events %v: want the winner's %s", types, winner.event)
	}
}

func TestPlanDecisionsRaceOneWins(t *testing.T) {
	for _, pair := range [][2]planDecision{
		{approveDecision, denyDecision},
		{denyDecision, approveDecision},
		{approveDecision, reviseDecision},
		{approveDecision, cancelDecision},
		{approveDecision, approveDecision},
	} {
		t.Run(pair[0].name+"_vs_"+pair[1].name, func(t *testing.T) {
			env := newSQLiteCASEnv(t, "")
			plan := env.pendingPlan(t, "external", "deploy")
			raceDecisions(t, env, env, plan.PlanID, pair[0], pair[1])
		})
	}
	t.Run("expire_vs_cancel", func(t *testing.T) {
		env := newSQLiteCASEnv(t, "")
		plan := env.approvedPlan(t, "external", "deploy")
		raceDecisions(t, env, env, plan.PlanID, expireDecision, cancelDecision)
	})
}

// A decision that read the plan before another change landed is refused,
// not written over it.
func TestStalePlanDecisionIsRefused(t *testing.T) {
	supersede := planDecision{"supersede", "plan.superseded", invocation.PlanStatusSuperseded, func(svc *invocation.Service, id string) (invocation.Plan, error) {
		return svc.SubmitPlan(context.Background(), invocation.PlanSubmitRequest{AgentID: "agent-a", Source: "external", Goal: "redo", RevisionOf: id, Actions: []invocation.PlanAction{{Tool: "deploy"}}})
	}}
	cases := []struct {
		stale, first planDecision
		approved     bool
	}{
		{approveDecision, cancelDecision, false},
		{approveDecision, denyDecision, false},
		{approveDecision, supersede, false},
		{denyDecision, approveDecision, false},
		{reviseDecision, cancelDecision, false},
		{expireDecision, cancelDecision, true},
		{cancelDecision, expireDecision, true},
	}
	for _, c := range cases {
		t.Run(c.stale.name+"_after_"+c.first.name, func(t *testing.T) {
			env := newSQLiteCASEnv(t, "")
			plan := env.pendingPlan(t, "external", "deploy")
			if c.approved {
				plan = env.approvedPlan(t, "external", "deploy")
			}
			held, release := env.gate.holdFirst(plan.PlanID)
			staleErr := make(chan error, 1)
			go func() {
				_, err := c.stale.run(env.svc, plan.PlanID)
				staleErr <- err
			}()
			<-held
			if _, err := c.first.run(env.svc, plan.PlanID); err != nil {
				t.Fatalf("%s: %v", c.first.name, err)
			}
			release()
			if err := <-staleErr; !errors.Is(err, invocation.ErrPlanConflict) {
				t.Fatalf("stale %s after %s: err = %v, want ErrPlanConflict", c.stale.name, c.first.name, err)
			}
			got, err := env.svc.GetPlan(context.Background(), plan.PlanID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != c.first.want {
				t.Fatalf("plan status = %s, want %s kept", got.Status, c.first.want)
			}
			if n := countPlanEvents(planEventTypes(t, env.svc, plan.PlanID), c.stale.event); n != 0 && c.stale.event != c.first.event {
				t.Fatalf("stale %s left %d %s events", c.stale.name, n, c.stale.event)
			}
		})
	}
}

// A plan step that has run is refused when it is asked for again, before the
// adherence judge is consulted.
func TestRepeatedPlanStepRefusedWithoutJudge(t *testing.T) {
	env := newSQLiteCASEnv(t, "")
	env.approvedPlan(t, "external", "inspect", "deploy")
	if resp := env.submit(t, "inspect"); resp.Status != invocation.StatusApproved {
		t.Fatalf("first inspect = %s, want approved", resp.Status)
	}
	before := env.judge.calls.Load()
	resp := env.submit(t, "inspect")
	if resp.Status != invocation.StatusDenied {
		t.Fatalf("repeated inspect = %s, want denied", resp.Status)
	}
	if resp.Approval == nil || resp.Approval.Reason == nil || !strings.Contains(*resp.Approval.Reason, "step 1 has already run") {
		t.Fatalf("repeated inspect approval = %+v, want the step-already-ran reason", resp.Approval)
	}
	if after := env.judge.calls.Load(); after != before {
		t.Fatalf("judge called %d more times for a repeated step, want 0", after-before)
	}
	// The plan's other step still runs.
	if resp := env.submit(t, "deploy"); resp.Status != invocation.StatusApproved {
		t.Fatalf("deploy = %s, want approved", resp.Status)
	}
}

// checkConcurrentStepRunsOnce sends the same plan step from two callers at
// once, both judged before either records its decision: one is approved and
// the other refused.
func checkConcurrentStepRunsOnce(t *testing.T, ea, eb *casEnv) {
	t.Helper()
	ea.approvedPlan(t, "external", "deploy")
	ea.judge.waitTogether(2)
	var ra, rb invocation.InvocationResponse
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); ra = ea.submit(t, "deploy") }()
	go func() { defer wg.Done(); rb = eb.submit(t, "deploy") }()
	wg.Wait()
	approved := 0
	for _, r := range []invocation.InvocationResponse{ra, rb} {
		switch r.Status {
		case invocation.StatusApproved:
			approved++
		case invocation.StatusDenied:
		default:
			t.Fatalf("status = %s, want approved or denied", r.Status)
		}
	}
	if approved != 1 {
		t.Fatalf("%d of 2 concurrent runs of one plan step approved (%s, %s), want 1", approved, ra.Status, rb.Status)
	}
	for _, r := range []invocation.InvocationResponse{ra, rb} {
		got, err := ea.svc.Get(context.Background(), r.InvocationID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != r.Status {
			t.Fatalf("call %s stored as %s, answered %s", r.InvocationID, got.Status, r.Status)
		}
	}
}

func TestConcurrentFinalPlanStepRunsOnce(t *testing.T) {
	env := newSQLiteCASEnv(t, "")
	checkConcurrentStepRunsOnce(t, env, env)
}

// On the proxy path the upstream is called once for a step two callers
// send at once.
func TestConcurrentProxiedPlanStepCallsUpstreamOnce(t *testing.T) {
	upstream, calls := fakeMCP(t)
	env := newSQLiteCASEnv(t, upstream.URL)
	env.approvedPlan(t, "bank", "pay")
	env.judge.waitTogether(2)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	resps := make([]invocation.InvocationResponse, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := auth.WithIdentity(context.Background(), auth.Identity{AgentID: "agent-a", Issuer: "atryum:no-auth", Subject: "agent-a"})
			resps[i], errs[i] = env.svc.Invoke(ctx, invocation.CreateInvocationRequest{Server: "bank", Tool: "pay", Input: map[string]any{"amount": 1}})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("upstream called %d times for one plan step (%s, %s), want 1", n, resps[0].Status, resps[1].Status)
	}
}

// A person approving a held call for a step that has since run is refused.
func TestHumanApprovalOfAlreadyRunPlanStepRefused(t *testing.T) {
	env := newSQLiteCASEnv(t, "")
	env.approvedPlan(t, "external", "deploy")
	env.judge.verdict.Store("uncertain")
	held := env.submit(t, "deploy")
	if held.Status != invocation.StatusPendingApproval {
		t.Fatalf("held call = %s, want pending_approval", held.Status)
	}
	env.judge.verdict.Store("follows_plan")
	if resp := env.submit(t, "deploy"); resp.Status != invocation.StatusApproved {
		t.Fatalf("second call = %s, want approved", resp.Status)
	}
	err := env.svc.ResolvePending(context.Background(), held.InvocationID, true, "alice", "")
	if !errors.Is(err, invocation.ErrPlanStepTaken) {
		t.Fatalf("approving the held call: err = %v, want ErrPlanStepTaken", err)
	}
	got, err := env.svc.Get(context.Background(), held.InvocationID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != invocation.StatusPendingApproval {
		t.Fatalf("held call = %s after the refused approval, want pending_approval", got.Status)
	}
}

// More than 500 calls tied to a plan do not hide the step that ran.
func TestPlanStepOrderSeesPastFiveHundredCalls(t *testing.T) {
	env := newSQLiteCASEnv(t, "")
	plan := env.approvedPlan(t, "external", "inspect", "deploy")
	if resp := env.submit(t, "deploy"); resp.Status != invocation.StatusApproved {
		t.Fatalf("deploy = %s, want approved", resp.Status)
	}
	ctx := context.Background()
	later := time.Now().UTC().Add(time.Minute)
	for i := range 501 {
		planID := plan.PlanID
		agentID := "agent-a"
		if err := env.invs.Create(ctx, invocation.Invocation{
			InvocationID: fmt.Sprintf("inv_poll_%d", i), Tool: "status", Status: invocation.StatusSucceeded,
			Input: []byte(`{}`), SubmittedAt: later.Add(time.Duration(i) * time.Millisecond), PlanID: &planID, AgentID: &agentID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	resp := env.submit(t, "inspect")
	if resp.Status != invocation.StatusDenied {
		t.Fatalf("inspect after deploy and 501 later calls = %s, want denied", resp.Status)
	}
}

func TestPostgresPlanDecisionsRaceOneWins(t *testing.T) {
	a, b := postgresCASEnvs(t, "")
	for _, pair := range [][2]planDecision{{approveDecision, denyDecision}, {approveDecision, cancelDecision}, {approveDecision, approveDecision}} {
		plan := a.pendingPlan(t, "external", "deploy")
		raceDecisions(t, a, b, plan.PlanID, pair[0], pair[1])
	}
}

// Whatever the database's default isolation level, the call that loses the
// race for a step is denied, not failed.
func TestPostgresConcurrentPlanStepRunsOnce(t *testing.T) {
	for _, isolation := range []string{"read committed", "repeatable read", "serializable"} {
		t.Run(isolation, func(t *testing.T) {
			a, b := postgresCASEnvsAt(t, "", isolation)
			checkConcurrentStepRunsOnce(t, a, b)
		})
	}
}
