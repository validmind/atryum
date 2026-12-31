package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/validmind/atryum/internal/config"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/store"
)

// The agent-facing endpoints on a real service and SQLite store. Every
// message an agent can get from them today is listed below, request by
// request, and must keep arriving byte for byte: only errors the service
// marks as meant for the agent keep their text, so a rejection left
// unmarked would turn generic here.

// fakeAgentLookup resolves runtime agent IDs to records.
type fakeAgentLookup map[string]invocation.AgentRecord

func (f fakeAgentLookup) GetByAgentID(_ context.Context, id string) (invocation.AgentRecord, error) {
	if rec, ok := f[id]; ok {
		return rec, nil
	}
	return invocation.AgentRecord{}, sql.ErrNoRows
}

func (f fakeAgentLookup) GetByVMCUID(context.Context, string) (invocation.AgentRecord, error) {
	return invocation.AgentRecord{}, sql.ErrNoRows
}

// fakeUpstreams answers tools/list and tools/call for the upstreams the test
// registers; failing upstreams answer with errs[name].
type fakeUpstreams struct{ errs map[string]error }

func (f fakeUpstreams) Invoke(_ context.Context, u mcp.Upstream, _ string, _ map[string]any, _ *string) (mcp.InvokeResult, error) {
	if err := f.errs[u.Name]; err != nil {
		return mcp.InvokeResult{}, err
	}
	return mcp.InvokeResult{Body: json.RawMessage(`{"content":[{"type":"text","text":"ok"}]}`)}, nil
}

func (f fakeUpstreams) ListTools(_ context.Context, u mcp.Upstream) ([]mcp.Tool, error) {
	if err := f.errs[u.Name]; err != nil {
		return nil, err
	}
	return []mcp.Tool{{Name: "t"}}, nil
}

func (f fakeUpstreams) ForwardEnvelope(context.Context, mcp.Upstream, mcp.Envelope, string) (mcp.ForwardResult, error) {
	return mcp.ForwardResult{}, errors.New("not forwarded")
}

const lockedMessage = "connect your account at https://atryum.example.com/connect first"

// errUpstreamDown is what the HTTP client returns when an upstream can't be
// reached: its text names the upstream's internal address.
var errUpstreamDown = &url.Error{Op: "Post", URL: "http://10.0.7.7:8080/mcp", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}

type agentMessageEnv struct {
	handler http.Handler
}

// newAgentMessageEnv wires the agent routes on a real service. full adds the
// session and plan stores; without them, sessions and plans are disabled.
func newAgentMessageEnv(t *testing.T, full bool) *agentMessageEnv {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := store.InitDBWithDialect(db, store.DialectSQLite); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Upstreams: []config.UpstreamConfig{
		{Name: "demo", Mode: "http", BaseURL: "https://mcp.example.com/mcp", Enabled: true},
		{Name: "locked", Mode: "http", BaseURL: "https://locked.example.com/mcp", Enabled: true},
		{Name: "down", Mode: "http", BaseURL: "http://10.0.7.7:8080/mcp", Enabled: true},
	}}
	resolver := mcp.NewResolver(nil, cfg).WithCredentialProvider(func(_ context.Context, u mcp.Upstream) (mcp.Upstream, error) {
		if u.Name == "locked" {
			return mcp.Upstream{}, &mcp.Unavailable{Message: lockedMessage}
		}
		return u, nil
	})
	agents := fakeAgentLookup{"off-agent": {ID: "agent-off", Disabled: true}}
	invRepo := store.NewInvocationRepoWithDialect(db, store.DialectSQLite)
	svc := invocation.NewService(invRepo, store.NewEventRepoWithDialect(db, store.DialectSQLite), resolver,
		fakeUpstreams{errs: map[string]error{"down": errUpstreamDown}}, nil, 5*time.Second, nil, agents, nil, nil)
	svc.SetTx(func(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
		return store.InTx(ctx, db, fn)
	})
	ctx := context.Background()
	if full {
		sessions := store.NewExternalSessionRepoWithDialect(db, store.DialectSQLite)
		svc.SetSessionStore(sessions)
		plans := store.NewPlansRepoWithDialect(db, store.DialectSQLite)
		svc.SetPlanStore(plans, store.NewPlanEventsRepoWithDialect(db, store.DialectSQLite), nil, nil)
		now := time.Now().UTC()
		for _, s := range []invocation.ExternalSession{
			{ID: "ses_unbound", AgentID: "", ExpiresAt: now.Add(time.Hour)},
			{ID: "ses_other", AgentID: "someone", ExpiresAt: now.Add(time.Hour)},
			{ID: "ses_expired", AgentID: "me", ExpiresAt: now.Add(-time.Hour)},
		} {
			if err := sessions.CreateSession(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range []invocation.Plan{
			{PlanID: "plan_denied", AgentID: "me", Goal: "g", Actions: []invocation.PlanAction{{Server: "demo", Tool: "t"}}, Status: invocation.PlanStatusDenied, Revision: 1, SubmittedAt: now},
			{PlanID: "plan_theirs", AgentID: "other", Goal: "g", Actions: []invocation.PlanAction{{Server: "demo", Tool: "t"}}, Status: invocation.PlanStatusPendingApproval, Revision: 1, SubmittedAt: now},
		} {
			if err := plans.Create(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
	}
	owner := "owner"
	key := "k-inv"
	for _, inv := range []invocation.Invocation{
		{InvocationID: "inv_owned", Tool: "t", Status: invocation.StatusApproved, AgentID: &owner, Input: json.RawMessage(`{}`), SubmittedAt: time.Now().UTC()},
		{InvocationID: "inv_proxied", Tool: "t", Upstream: "demo", Status: invocation.StatusApproved, Input: json.RawMessage(`{}`), SubmittedAt: time.Now().UTC()},
		{InvocationID: "inv_denied", Tool: "t", Status: invocation.StatusDenied, Input: json.RawMessage(`{}`), SubmittedAt: time.Now().UTC()},
		{InvocationID: "inv_keyed", Tool: "t", Upstream: "demo", Status: invocation.StatusSucceeded, IdempotencyKey: &key, Input: json.RawMessage(`{}`), SubmittedAt: time.Now().UTC()},
	} {
		if err := invRepo.Create(ctx, inv); err != nil {
			t.Fatal(err)
		}
	}
	h := NewHandler(svc, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
	return &agentMessageEnv{handler: h.Routes()}
}

// agentResponse is what an agent got back: the HTTP status and the error
// message, from a JSON error body or a JSON-RPC error.
type agentResponse struct {
	status  int
	rpcCode int
	message string
	raw     string
}

func (e *agentMessageEnv) do(t *testing.T, method, path, body string) agentResponse {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, req)
	got := agentResponse{status: w.Code, raw: w.Body.String()}
	var parsed struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &parsed); err != nil || len(parsed.Error) == 0 {
		return got
	}
	var detail struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(parsed.Error, &detail); err == nil {
		got.rpcCode = detail.Code
		got.message = detail.Message
	}
	return got
}

func mcpCall(id int, method string, params any) string {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return string(body)
}

func toolCall(id int, name string, args map[string]any) string {
	return mcpCall(id, "tools/call", map[string]any{"name": name, "arguments": args})
}

type agentMessageCase struct {
	name       string
	full       bool // with session and plan stores
	before     []string
	method     string
	path       string
	body       string
	wantStatus int
	wantRPC    int // JSON-RPC error code; 0 for a REST error body
	want       string
}

// agentMessageCases is the inventory: every message an agent can receive
// from the agent-facing endpoints today, each with a request that gets it.
// Messages only a race produces (a row another request moved first) are
// covered where they are created, in the invocation package.
func agentMessageCases() []agentMessageCase {
	long := strings.Repeat("a", 513)
	return []agentMessageCase{
		// POST /api/v1/invocations (Invoke)
		{name: "invoke: no server", method: "POST", path: "/api/v1/invocations", body: `{"tool":"t"}`, wantStatus: 400, want: "server is required"},
		{name: "invoke: no tool", method: "POST", path: "/api/v1/invocations", body: `{"server":"demo"}`, wantStatus: 400, want: "tool is required"},
		{name: "invoke: disabled agent", method: "POST", path: "/api/v1/invocations?agent_id=off-agent", body: `{"server":"demo","tool":"t"}`, wantStatus: 403, want: "agent is disabled: off-agent"},
		{name: "invoke: unknown server", method: "POST", path: "/api/v1/invocations", body: `{"server":"nope","tool":"t"}`, wantStatus: 400, want: `upstream "nope" not configured or disabled`},
		{name: "invoke: embedder says unavailable", method: "POST", path: "/api/v1/invocations", body: `{"server":"locked","tool":"t"}`, wantStatus: 400, want: lockedMessage},
		{name: "invoke: idempotency key reused", method: "POST", path: "/api/v1/invocations", body: `{"server":"demo","tool":"other","idempotency_key":"k-inv"}`, wantStatus: 409, want: "idempotency key was already used for a different request"},

		// POST /api/v1/external/invocations (Submit)
		{name: "submit: no tool", method: "POST", path: "/api/v1/external/invocations", body: `{}`, wantStatus: 400, want: "tool is required"},
		{name: "submit: agent_id too long", method: "POST", path: "/api/v1/external/invocations", body: `{"tool":"t","agent_id":"` + long + `"}`, wantStatus: 400, want: "agent_id is too long"},
		{name: "submit: disabled agent", method: "POST", path: "/api/v1/external/invocations", body: `{"tool":"t","agent_id":"off-agent"}`, wantStatus: 403, want: "agent is disabled: off-agent"},
		{name: "submit: idempotency key reused", method: "POST", path: "/api/v1/external/invocations", before: []string{`{"tool":"t","idempotency_key":"k-sub"}`}, body: `{"tool":"t2","idempotency_key":"k-sub"}`, wantStatus: 409, want: "idempotency key was already used for a different request"},
		{name: "submit: sessions disabled", method: "POST", path: "/api/v1/external/invocations", body: `{"tool":"t","session_id":"ses_x"}`, wantStatus: 400, want: "sessions not enabled"},
		{name: "submit: unknown session", full: true, method: "POST", path: "/api/v1/external/invocations", body: `{"tool":"t","agent_id":"me","session_id":"ses_x"}`, wantStatus: 400, want: "unknown session_id"},
		{name: "submit: unbound session", full: true, method: "POST", path: "/api/v1/external/invocations", body: `{"tool":"t","agent_id":"me","session_id":"ses_unbound"}`, wantStatus: 400, want: "session is not bound to an agent"},
		{name: "submit: another agent's session", full: true, method: "POST", path: "/api/v1/external/invocations", body: `{"tool":"t","agent_id":"me","session_id":"ses_other"}`, wantStatus: 400, want: "session_id does not belong to this agent"},
		{name: "submit: expired session", full: true, method: "POST", path: "/api/v1/external/invocations", body: `{"tool":"t","agent_id":"me","session_id":"ses_expired"}`, wantStatus: 400, want: "session_id expired"},

		// POST /api/v1/external/sessions (CreateSession)
		{name: "session: sessions disabled", method: "POST", path: "/api/v1/external/sessions", body: `{"agent_id":"me"}`, wantStatus: 400, want: "sessions not enabled"},
		{name: "session: no agent", full: true, method: "POST", path: "/api/v1/external/sessions", body: `{}`, wantStatus: 400, want: "session requires an agent binding"},
		{name: "session: agent_id too long", full: true, method: "POST", path: "/api/v1/external/sessions", body: `{"agent_id":"` + long + `"}`, wantStatus: 400, want: "agent_id is too long"},

		// PATCH /api/v1/external/invocations/{id} (RecordExecution)
		{name: "report: unknown invocation", method: "PATCH", path: "/api/v1/external/invocations/inv_missing", body: `{"execution_status":"completed"}`, wantStatus: 404, want: "not found"},
		{name: "report: another agent's invocation", method: "PATCH", path: "/api/v1/external/invocations/inv_owned?agent_id=intruder", body: `{"execution_status":"completed"}`, wantStatus: 403, want: "invocation inv_owned: invocation belongs to a different agent"},
		{name: "report: proxied invocation", method: "PATCH", path: "/api/v1/external/invocations/inv_proxied", body: `{"execution_status":"completed"}`, wantStatus: 403, want: "invocation inv_proxied: invocation is not an external submit; its outcome cannot be reported"},
		{name: "report: wrong status", method: "PATCH", path: "/api/v1/external/invocations/inv_denied", body: `{"execution_status":"completed"}`, wantStatus: 409, want: "invocation inv_denied cannot move to completed from denied: invalid execution status transition"},
		{name: "report: unknown status", method: "PATCH", path: "/api/v1/external/invocations/inv_denied", body: `{"execution_status":"bogus"}`, wantStatus: 400, want: `invalid execution_status "bogus" (expected running|completed|failed|cancelled)`},
		// GET /api/v1/external/invocations/{id} (lookup)
		{name: "poll: unknown invocation", method: "GET", path: "/api/v1/external/invocations/inv_missing", wantStatus: 404, want: "not found"},
		{name: "poll: another agent's invocation", method: "GET", path: "/api/v1/external/invocations/inv_owned?agent_id=intruder", wantStatus: 404, want: "not found"},

		// POST /api/v1/external/plans (SubmitPlan)
		{name: "plan: plans disabled", method: "POST", path: "/api/v1/external/plans", body: `{"agent_id":"me","goal":"g","actions":[{"tool":"t"}]}`, wantStatus: 400, want: "plan submission is not enabled"},
		{name: "plan: no agent", full: true, method: "POST", path: "/api/v1/external/plans", body: `{"goal":"g","actions":[{"tool":"t"}]}`, wantStatus: 400, want: "agent identity is required to submit a plan (authenticate or set agent_id)"},
		{name: "plan: disabled agent", full: true, method: "POST", path: "/api/v1/external/plans", body: `{"agent_id":"off-agent","goal":"g","actions":[{"tool":"t"}]}`, wantStatus: 403, want: "agent is disabled: off-agent"},
		{name: "plan: no goal", full: true, method: "POST", path: "/api/v1/external/plans", body: `{"agent_id":"me","actions":[{"tool":"t"}]}`, wantStatus: 400, want: "goal is required"},
		{name: "plan: no actions", full: true, method: "POST", path: "/api/v1/external/plans", body: `{"agent_id":"me","goal":"g"}`, wantStatus: 400, want: "at least one action is required"},
		{name: "plan: action without tool", full: true, method: "POST", path: "/api/v1/external/plans", body: `{"agent_id":"me","goal":"g","actions":[{"tool":"t"},{"tool":" "}]}`, wantStatus: 400, want: "actions[1].tool is required"},
		{name: "plan: revision of unknown plan", full: true, method: "POST", path: "/api/v1/external/plans", body: `{"agent_id":"me","goal":"g","actions":[{"tool":"t"}],"revision_of":"plan_missing"}`, wantStatus: 400, want: "revision_of plan plan_missing not found"},
		{name: "plan: revision of another agent's plan", full: true, method: "POST", path: "/api/v1/external/plans", body: `{"agent_id":"me","goal":"g","actions":[{"tool":"t"}],"revision_of":"plan_theirs"}`, wantStatus: 400, want: "revision_of plan plan_theirs belongs to a different agent"},
		{name: "plan: revision of a decided plan", full: true, method: "POST", path: "/api/v1/external/plans", body: `{"agent_id":"me","goal":"g","actions":[{"tool":"t"}],"revision_of":"plan_denied"}`, wantStatus: 400, want: "plan plan_denied cannot be revised from status denied"},
		// POST /api/v1/external/plans/{id}/cancel (CancelPlan) and GET (lookup)
		{name: "plan cancel: decided plan", full: true, method: "POST", path: "/api/v1/external/plans/plan_denied/cancel", wantStatus: 409, want: "plan plan_denied cannot be cancelled from status denied: plan was changed by another request"},
		{name: "plan cancel: unknown plan", full: true, method: "POST", path: "/api/v1/external/plans/plan_missing/cancel", wantStatus: 404, want: "not found"},
		{name: "plan cancel: plans disabled", method: "POST", path: "/api/v1/external/plans/plan_x/cancel", wantStatus: 500, want: "internal error"},
		{name: "plan poll: unknown plan", full: true, method: "GET", path: "/api/v1/external/plans/plan_missing", wantStatus: 404, want: "not found"},
		{name: "plan poll: another agent's plan", full: true, method: "GET", path: "/api/v1/external/plans/plan_theirs?agent_id=me", wantStatus: 404, want: "not found"},
		{name: "plan poll: plans disabled", method: "GET", path: "/api/v1/external/plans/plan_x", wantStatus: 500, want: "internal error"},

		// MCP JSON-RPC: tools/call (Invoke)
		{name: "mcp call: no tool", method: "POST", path: "/mcp/demo", body: toolCall(1, "", nil), wantStatus: 200, wantRPC: -32000, want: "tool is required"},
		{name: "mcp call: unknown server", method: "POST", path: "/mcp/nope", body: toolCall(2, "t", nil), wantStatus: 200, wantRPC: -32000, want: `upstream "nope" not configured or disabled`},
		{name: "mcp call: disabled agent", method: "POST", path: "/mcp/demo?agent_id=off-agent", body: toolCall(3, "t", nil), wantStatus: 200, wantRPC: -32000, want: "agent is disabled: off-agent"},
		{name: "mcp call: embedder says unavailable", method: "POST", path: "/mcp/locked", body: toolCall(4, "t", nil), wantStatus: 200, wantRPC: -32000, want: lockedMessage},
		// MCP JSON-RPC: tools/list (ListTools)
		{name: "mcp list: unknown server", method: "POST", path: "/mcp/nope", body: mcpCall(5, "tools/list", map[string]any{}), wantStatus: 200, wantRPC: -32000, want: `upstream "nope" not configured or disabled`},
		{name: "mcp list: embedder says unavailable", method: "POST", path: "/mcp/locked", body: mcpCall(6, "tools/list", map[string]any{}), wantStatus: 200, wantRPC: -32000, want: lockedMessage},
		// MCP JSON-RPC: plan tools (SubmitPlan, GetPlan)
		{name: "mcp plan submit: plans disabled", method: "POST", path: "/mcp/demo", body: toolCall(7, atryumPlanSubmitTool, map[string]any{"agent_id": "me", "goal": "g", "actions": []any{map[string]any{"tool": "t"}}}), wantStatus: 200, wantRPC: -32000, want: "plan submission is not enabled"},
		{name: "mcp plan submit: no actions", full: true, method: "POST", path: "/mcp/demo", body: toolCall(8, atryumPlanSubmitTool, map[string]any{"agent_id": "me", "goal": "g"}), wantStatus: 200, wantRPC: -32000, want: "at least one action is required"},
		{name: "mcp plan submit: decided parent", full: true, method: "POST", path: "/mcp/demo", body: toolCall(9, atryumPlanSubmitTool, map[string]any{"agent_id": "me", "goal": "g", "actions": []any{map[string]any{"tool": "t"}}, "revision_of": "plan_denied"}), wantStatus: 200, wantRPC: -32000, want: "plan plan_denied cannot be revised from status denied"},
		{name: "mcp plan get: plans disabled", method: "POST", path: "/mcp/demo", body: toolCall(10, atryumPlanGetTool, map[string]any{"plan_id": "plan_x"}), wantStatus: 200, wantRPC: -32000, want: "plan submission is not enabled"},
		{name: "mcp plan get: unknown plan", full: true, method: "POST", path: "/mcp/demo", body: toolCall(11, atryumPlanGetTool, map[string]any{"plan_id": "plan_missing"}), wantStatus: 200, wantRPC: -32000, want: "plan not found"},
	}
}

func TestAgentFacingMessagesArriveUnchanged(t *testing.T) {
	for _, tc := range agentMessageCases() {
		t.Run(tc.name, func(t *testing.T) {
			env := newAgentMessageEnv(t, tc.full)
			for _, b := range tc.before {
				if got := env.do(t, tc.method, tc.path, b); got.status != http.StatusOK {
					t.Fatalf("setup request = %d %s", got.status, got.raw)
				}
			}
			got := env.do(t, tc.method, tc.path, tc.body)
			if got.status != tc.wantStatus || got.rpcCode != tc.wantRPC || got.message != tc.want {
				t.Fatalf("%s %s\n got %d rpc=%d %q\nwant %d rpc=%d %q\nbody %s", tc.method, tc.path,
					got.status, got.rpcCode, got.message, tc.wantStatus, tc.wantRPC, tc.want, got.raw)
			}
		})
	}
}

// captureLog sends the standard logger's output to a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })
	return &buf
}

// An upstream that can't be reached is not the agent's to see: the agent
// gets a generic message and the address stays in the log.
func TestAgentFacingUpstreamErrorsAreGeneric(t *testing.T) {
	cases := []struct {
		name, path, body string
		wantStatus       int
		wantRPC          int
		want             string
	}{
		{"mcp list", "/mcp/down", mcpCall(1, "tools/list", map[string]any{}), 200, -32000, publicInternalMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			env := newAgentMessageEnv(t, false)
			got := env.do(t, http.MethodPost, tc.path, tc.body)
			if got.status != tc.wantStatus || got.rpcCode != tc.wantRPC || got.message != tc.want {
				t.Fatalf("got %d rpc=%d %q, want %d rpc=%d %q (body %s)", got.status, got.rpcCode, got.message, tc.wantStatus, tc.wantRPC, tc.want, got.raw)
			}
			if strings.Contains(got.raw, "10.0.7.7") {
				t.Fatalf("response names the upstream's address: %s", got.raw)
			}
			if !strings.Contains(logs.String(), "10.0.7.7") {
				t.Fatalf("log should keep the upstream error, got %q", logs.String())
			}
		})
	}
}

// errWithDSN is an error nothing marks for the agent whose text carries a
// secret, as a driver's connection error can.
var errWithDSN = errors.New("connect: postgres://atryum:s3cret@db.internal:5432/atryum failed")

// errStoreWrappedWithV is a PostgreSQL error wrapped with %v rather than %w:
// the chain is broken, so nothing can recognise it as a store error, and its
// text names the table's constraint.
var errStoreWrappedWithV = fmt.Errorf("insert invocation: %v", &pgconn.PgError{
	Severity: "ERROR", Code: "23505", Message: `duplicate key value violates unique constraint "invocations_pkey"`,
})

// An error the service didn't mark for the agent reaches it as a generic
// message, whatever its text, and the log keeps the detail.
func TestAgentFacingUnmarkedErrorsAreGeneric(t *testing.T) {
	type site struct {
		name, method, path, body string
		stub                     func(*stubService, error)
		wantStatus, wantRPC      int
		want                     string
	}
	sites := []site{
		{"invoke", "POST", "/api/v1/invocations", `{"server":"s","tool":"t"}`, func(s *stubService, err error) { s.invErr = err }, 400, 0, "bad request"},
		{"submit", "POST", "/api/v1/external/invocations", `{"tool":"t"}`, func(s *stubService, err error) { s.invErr = err }, 400, 0, "bad request"},
		{"session", "POST", "/api/v1/external/sessions", `{}`, func(s *stubService, err error) { s.invErr = err }, 400, 0, "bad request"},
		{"report", "PATCH", "/api/v1/external/invocations/inv_x", `{"execution_status":"completed"}`, func(s *stubService, err error) { s.invErr = err }, 400, 0, "bad request"},
		{"plan submit", "POST", "/api/v1/external/plans", `{"goal":"g","actions":[{"tool":"t"}]}`, func(s *stubService, err error) { s.planErr = err }, 400, 0, "bad request"},
		{"plan cancel", "POST", "/api/v1/external/plans/plan_x/cancel", ``, func(s *stubService, err error) { s.cancelErr = err }, 400, 0, "bad request"},
		{"mcp call", "POST", "/mcp/demo", toolCall(1, "demo_tool", map[string]any{}), func(s *stubService, err error) { s.invErr = err }, 200, -32000, publicInternalMessage},
		{"mcp list", "POST", "/mcp/demo", mcpCall(2, "tools/list", map[string]any{}), func(s *stubService, err error) { s.listErr = err }, 200, -32000, publicInternalMessage},
		{"mcp plan submit", "POST", "/mcp/demo", toolCall(3, atryumPlanSubmitTool, map[string]any{"goal": "g"}), func(s *stubService, err error) { s.planErr = err }, 200, -32000, publicInternalMessage},
	}
	for _, e := range []struct {
		name   string
		err    error
		secret string
	}{
		{"store error wrapped with %v", errStoreWrappedWithV, "invocations_pkey"},
		{"unmarked error with a DSN", errWithDSN, "s3cret"},
	} {
		for _, s := range sites {
			t.Run(e.name+"/"+s.name, func(t *testing.T) {
				logs := captureLog(t)
				stub := &stubService{plan: newPlanStub()}
				s.stub(stub, e.err)
				h := NewHandler(stub, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
				env := &agentMessageEnv{handler: h.Routes()}
				got := env.do(t, s.method, s.path, s.body)
				if got.status != s.wantStatus || got.rpcCode != s.wantRPC || got.message != s.want {
					t.Fatalf("got %d rpc=%d %q, want %d rpc=%d %q (body %s)", got.status, got.rpcCode, got.message, s.wantStatus, s.wantRPC, s.want, got.raw)
				}
				if strings.Contains(got.raw, e.secret) {
					t.Fatalf("response carries the error's detail: %s", got.raw)
				}
				if !strings.Contains(logs.String(), e.secret) {
					t.Fatalf("log should keep the error's detail, got %q", logs.String())
				}
			})
		}
	}
}

// An upstream that rejects Atryum's credential is one case an agent is told
// about, in neutral words: the upstream's own reply stays in the log.
func TestAgentFacingUpstreamCredentialRejectionIsNeutral(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_token","error_description":"token for svc-atryum@10.1.2.3 expired"}`))
	}))
	t.Cleanup(upstream.Close)
	logs := captureLog(t)
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.InitDBWithDialect(db, store.DialectSQLite); err != nil {
		t.Fatal(err)
	}
	resolver := mcp.NewResolver(nil, config.Config{Upstreams: []config.UpstreamConfig{{Name: "demo", Mode: "http", BaseURL: upstream.URL, Enabled: true}}})
	svc := invocation.NewService(store.NewInvocationRepo(db), store.NewEventRepo(db), resolver, mcp.NewHTTPClient(), nil, 5*time.Second, nil, nil, nil, nil)
	env := &agentMessageEnv{handler: NewHandler(svc, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil).Routes()}

	got := env.do(t, http.MethodPost, "/mcp/demo", mcpCall(1, "tools/list", map[string]any{}))
	if want := "the upstream rejected the credential (HTTP 401)"; got.rpcCode != -32000 || got.message != want {
		t.Fatalf("tools/list = rpc %d %q, want -32000 %q (body %s)", got.rpcCode, got.message, want, got.raw)
	}
	if strings.Contains(got.raw, "10.1.2.3") {
		t.Fatalf("upstream reply reached the agent: %s", got.raw)
	}
	if !strings.Contains(logs.String(), "10.1.2.3") {
		t.Fatalf("log should keep the upstream reply, got %q", logs.String())
	}
}
