package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/store"
)

// reviewEnv is the review API on a real service and SQLite store, with
// writes made atomic the way pkg/atryum wires them, behind the real operator
// auth: admin JWTs (or, with operatorToken, the operator token) and the
// machine key.
type reviewEnv struct {
	t       *testing.T
	svc     *invocation.Service
	rules   *store.RulesRepo
	users   *store.UsersRepo
	rig     *authTestRig
	handler http.Handler
}

// credential signs a request in as someone.
type credential func(e *reviewEnv, r *http.Request)

// adminJWT is an admin signed in with an IdP token; email "" leaves the
// claim out.
func adminJWT(subject, email string) credential {
	return func(e *reviewEnv, r *http.Request) {
		claims := defaultClaims()
		claims["sub"] = subject
		if email != "" {
			claims["email"] = email
		}
		claims["atryum_admin"] = true
		r.Header.Set("Authorization", "Bearer "+e.rig.sign(e.t, claims))
	}
}

func machineKey(e *reviewEnv, r *http.Request) {
	r.Header.Set("X-API-Key", "machine-key")
	r.Header.Set("X-API-Secret", "machine-secret")
}

func operatorToken(e *reviewEnv, r *http.Request) {
	r.Header.Set("Authorization", "Bearer "+testOperatorToken)
}

func newReviewEnv(t *testing.T, operatorTokenMode bool) *reviewEnv {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "review.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return newReviewEnvOn(t, db, store.DialectSQLite, operatorTokenMode)
}

// newPostgresReviewEnv is newReviewEnv on a throwaway schema of the
// PostgreSQL at ATRYUM_POSTGRES_TEST_DSN; it skips unless
// ATRYUM_POSTGRES_TESTS=1.
func newPostgresReviewEnv(t *testing.T) *reviewEnv {
	t.Helper()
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
	schema := fmt.Sprintf("atryum_review_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`)
		_ = admin.Close()
	})
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := store.OpenPostgres(dsn + sep + "search_path=" + schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return newReviewEnvOn(t, db, store.DialectPostgres, false)
}

func newReviewEnvOn(t *testing.T, db *sql.DB, dialect store.Dialect, operatorTokenMode bool) *reviewEnv {
	t.Helper()
	if err := store.InitDBWithDialect(db, dialect); err != nil {
		t.Fatal(err)
	}
	rules := store.NewRulesRepoWithDialect(db, dialect)
	svc := invocation.NewService(store.NewInvocationRepoWithDialect(db, dialect), store.NewEventRepoWithDialect(db, dialect), nil, nil, nil, 5*time.Second, rules, nil, nil, nil)
	svc.SetPlanStore(store.NewPlansRepoWithDialect(db, dialect), store.NewPlanEventsRepoWithDialect(db, dialect), nil, nil)
	svc.SetTx(func(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
		return store.InTx(ctx, db, fn)
	})
	h := NewHandler(svc, stubServerService{}, nil, rules, store.NewAgentsRepoWithDialect(db, dialect), nil, nil, nil, nil, nil)
	h.SetAPIKeyAuth(auth.APIKeyConfig{Key: "machine-key", Secret: "machine-secret"})
	env := &reviewEnv{t: t, svc: svc, rules: rules}
	if operatorTokenMode {
		h.RequireOperatorToken(testOperatorToken)
	} else {
		env.rig = newAuthTestRig(t, func(c *auth.Config) {
			c.AdminEnabled = true
			c.AdminClientID = "admin-client"
			c.AdminClaim = "atryum_admin"
			c.AdminClaimValue = "true"
		})
		env.users = store.NewUsersRepoWithDialect(db, dialect)
		h.SetAuthValidator(env.rig.v)
		h.SetIdentityStores(env.users, store.NewAgentMembersRepoWithDialect(db, dialect), store.NewAPIKeysRepoWithDialect(db, dialect))
		h.SetAuthz(nil, NewUserProvisioner(env.users))
	}
	env.handler = h.Routes()
	return env
}

func (e *reviewEnv) pendingInvocation() string {
	e.t.Helper()
	resp, err := e.svc.Submit(context.Background(), invocation.ExternalSubmitRequest{Source: "amp", Tool: "bash", Input: map[string]any{"cmd": "ls"}})
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.Status != invocation.StatusPendingApproval {
		e.t.Fatalf("status = %s, want pending_approval", resp.Status)
	}
	return resp.InvocationID
}

func (e *reviewEnv) pendingPlan() string {
	e.t.Helper()
	plan, err := e.svc.SubmitPlan(context.Background(), invocation.PlanSubmitRequest{AgentID: "agent-a", Goal: "g", Actions: []invocation.PlanAction{{Server: "s", Tool: "t"}}})
	if err != nil {
		e.t.Fatal(err)
	}
	if plan.Status != invocation.PlanStatusPendingApproval {
		e.t.Fatalf("plan status = %s, want pending_approval", plan.Status)
	}
	return plan.PlanID
}

func (e *reviewEnv) post(as credential, path, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	as(e, req)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *reviewEnv) ruleCount() int {
	e.t.Helper()
	rules, err := e.rules.List(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return len(rules)
}

var reviewerJWT = adminJWT("alice", "alice@example-bank.com")

func eventActor(t *testing.T, items []invocation.EventResponse, eventType string) string {
	t.Helper()
	for _, evt := range items {
		if evt.Type != eventType {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatal(err)
		}
		actor, _ := payload["actor_id"].(string)
		return actor
	}
	t.Fatalf("no %s event in %+v", eventType, items)
	return ""
}

// userID is the user row the signed-in subject was provisioned as.
func (e *reviewEnv) userID(subject string) string {
	e.t.Helper()
	u, err := e.users.GetByIssuerSubject(context.Background(), "https://idp.test", subject)
	if err != nil {
		e.t.Fatalf("user %s: %v", subject, err)
	}
	return u.ID
}

// reviewerCase is who decides, what the body claims, and who must be
// recorded (want; "user:<subject>" for a reviewer known only by user ID).
type reviewerCase struct {
	name          string
	operatorToken bool
	as            credential
	body          string
	want          string
}

func (e *reviewEnv) expected(want string) string {
	if subject, ok := strings.CutPrefix(want, "user:"); ok {
		return e.userID(subject)
	}
	return want
}

// The recorded reviewer of an invocation decision is the signed-in caller;
// only the machine key may name someone else, as a proxy for its own
// signed-in reviewers.
func TestInvocationDecisionRecordsVerifiedReviewer(t *testing.T) {
	for _, decision := range []string{"approve", "deny"} {
		for _, tc := range []reviewerCase{
			{name: "JWT reviewer naming someone else", as: reviewerJWT, body: `{"actor_id":"mallory@example-bank.com"}`, want: "alice@example-bank.com"},
			{name: "JWT reviewer naming no one", as: reviewerJWT, want: "alice@example-bank.com"},
			{name: "JWT reviewer without an email", as: adminJWT("bob", ""), body: `{"actor_id":"mallory@example-bank.com"}`, want: "user:bob"},
			{name: "operator token naming someone", operatorToken: true, as: operatorToken, body: `{"actor_id":"mallory@example-bank.com"}`, want: ""},
			{name: "machine-key proxy forwarding its reviewer", as: machineKey, body: `{"actor_id":"carol@example-bank.com"}`, want: "carol@example-bank.com"},
		} {
			t.Run(decision+"/"+tc.name, func(t *testing.T) {
				env := newReviewEnv(t, tc.operatorToken)
				id := env.pendingInvocation()
				rec := env.post(tc.as, "/api/v1/review/invocations/"+id+"/"+decision, tc.body)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
				}
				want := env.expected(tc.want)
				got, err := env.svc.Get(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				gotActor := ""
				if got.Approval != nil && got.Approval.ActorID != nil {
					gotActor = *got.Approval.ActorID
				}
				if gotActor != want {
					t.Fatalf("approval actor = %q, want %q", gotActor, want)
				}
				events, err := env.svc.Events(context.Background(), id, invocation.EventListFilter{Limit: 50})
				if err != nil {
					t.Fatal(err)
				}
				eventType := "invocation.approved"
				if decision == "deny" {
					eventType = "invocation.denied"
				}
				if actor := eventActor(t, events.Items, eventType); actor != want {
					t.Fatalf("%s event actor = %q, want %q", eventType, actor, want)
				}
			})
		}
	}
}

// A decision that is refused (the call was already decided) keeps no rule
// the reviewer asked to create with it; one that goes through keeps it.
func TestInvocationDecisionRuleIsKeptOnlyWithTheDecision(t *testing.T) {
	checkDecisionRuleIsKeptOnlyWithTheDecision(t, func(t *testing.T) *reviewEnv { return newReviewEnv(t, false) })
}

func TestPostgresInvocationDecisionRuleIsKeptOnlyWithTheDecision(t *testing.T) {
	checkDecisionRuleIsKeptOnlyWithTheDecision(t, newPostgresReviewEnv)
}

func checkDecisionRuleIsKeptOnlyWithTheDecision(t *testing.T, newEnv func(*testing.T) *reviewEnv) {
	for _, decision := range []string{"approve", "deny"} {
		t.Run(decision, func(t *testing.T) {
			env := newEnv(t)
			id := env.pendingInvocation()
			path := "/api/v1/review/invocations/" + id + "/" + decision
			action := invocation.RuleActionAutoApprove
			if decision == "deny" {
				action = invocation.RuleActionAutoDeny
			}
			body := `{"create_rule":{"action":"` + action + `","tool_patterns":["bash"]}}`

			if rec := env.post(reviewerJWT, path, body); rec.Code != http.StatusOK {
				t.Fatalf("first decision: status = %d, body %s", rec.Code, rec.Body.String())
			}
			if n := env.ruleCount(); n != 1 {
				t.Fatalf("rules after the first decision = %d, want 1", n)
			}
			if rec := env.post(reviewerJWT, path, body); rec.Code != http.StatusBadRequest {
				t.Fatalf("second decision: status = %d, want 400; body %s", rec.Code, rec.Body.String())
			}
			if n := env.ruleCount(); n != 1 {
				t.Fatalf("rules after a refused decision = %d, want still 1", n)
			}
		})
	}
}

// Plan decisions record who made them, on the plan's approval and on the
// plan event.
func TestPlanDecisionRecordsVerifiedReviewer(t *testing.T) {
	for _, tc := range []struct {
		decision, body, event string
	}{
		{"approve", `{"actor_id":"mallory@example-bank.com"}`, "plan.approved"},
		{"deny", `{"message":"no","actor_id":"mallory@example-bank.com"}`, "plan.denied"},
		{"revise", `{"feedback":"add a dry run","actor_id":"mallory@example-bank.com"}`, "plan.needs_revision"},
	} {
		for _, who := range []reviewerCase{
			{name: "JWT reviewer", as: reviewerJWT, body: tc.body, want: "alice@example-bank.com"},
			{name: "machine-key proxy", as: machineKey, body: strings.Replace(tc.body, "mallory", "carol", 1), want: "carol@example-bank.com"},
		} {
			t.Run(tc.decision+"/"+who.name, func(t *testing.T) {
				env := newReviewEnv(t, false)
				id := env.pendingPlan()
				rec := env.post(who.as, "/api/v1/plans/"+id+"/"+tc.decision, who.body)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
				}
				plan, err := env.svc.GetPlan(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				if plan.Approval == nil || plan.Approval.ActorID == nil || *plan.Approval.ActorID != who.want {
					t.Fatalf("plan approval = %+v, want actor %q", plan.Approval, who.want)
				}
				events, err := env.svc.PlanEvents(context.Background(), id, invocation.EventListFilter{Limit: 50})
				if err != nil {
					t.Fatal(err)
				}
				if actor := eventActor(t, events.Items, tc.event); actor != who.want {
					t.Fatalf("%s event actor = %q, want %q", tc.event, actor, who.want)
				}
			})
		}
	}
}

// Expiring an approved plan keeps who approved it on the plan and records
// who revoked it on the event.
func TestPlanExpireRecordsWhoRevokedIt(t *testing.T) {
	env := newReviewEnv(t, false)
	id := env.pendingPlan()
	if rec := env.post(reviewerJWT, "/api/v1/plans/"+id+"/approve", ``); rec.Code != http.StatusOK {
		t.Fatalf("approve: status = %d, body %s", rec.Code, rec.Body.String())
	}
	if rec := env.post(adminJWT("bob", ""), "/api/v1/plans/"+id+"/expire", `{"actor_id":"mallory@example-bank.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("expire: status = %d, body %s", rec.Code, rec.Body.String())
	}
	plan, err := env.svc.GetPlan(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Approval == nil || plan.Approval.ActorID == nil || *plan.Approval.ActorID != "alice@example-bank.com" {
		t.Fatalf("plan approval = %+v, want the approver kept", plan.Approval)
	}
	events, err := env.svc.PlanEvents(context.Background(), id, invocation.EventListFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if actor, want := eventActor(t, events.Items, "plan.expired"), env.userID("bob"); actor != want {
		t.Fatalf("plan.expired event actor = %q, want %q", actor, want)
	}
}
