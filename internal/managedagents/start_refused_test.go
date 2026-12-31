package managedagents

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/invocation/policy"
	"github.com/validmind/atryum/internal/publicerr"
	"github.com/validmind/atryum/internal/store"

	_ "modernc.org/sqlite"
)

// realGateway is Atryum's invocation service on SQLite, with transactions
// wired as pkg/atryum wires them and a decider that approves every call.
func realGateway(t *testing.T, hook invocation.EventHook) *invocation.Service {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if err := store.InitDB(db); err != nil {
		t.Fatal(err)
	}
	svc := invocation.NewService(store.NewInvocationRepo(db), store.NewEventRepo(db), nil, nil, policy.AlwaysApproveProvider{}, time.Second, nil, nil, nil, nil)
	svc.SetTx(func(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
		return store.InTx(ctx, db, fn)
	})
	svc.SetDecider(func(context.Context, invocation.ToolCall) (invocation.Decision, error) {
		return invocation.Decision{Verdict: invocation.VerdictAllow}, nil
	})
	svc.SetEventHook(hook)
	return svc
}

func results(c *fakeClient) []any {
	var out []any
	for _, s := range c.sentEvents() {
		for _, e := range s.Events {
			out = append(out, e.Fields["result"])
		}
	}
	return out
}

// An embedder that refuses the start (an expired lease) gets a deny sent to
// Claude, never an allow, and the call is recorded as cancelled, not running.
// A public error's text reaches Claude exactly, even when wrapped.
func TestRefusedStartSendsDenyNotAllow(t *testing.T) {
	svc := realGateway(t, func(_ context.Context, _ *sql.Tx, c invocation.Change) error {
		if c.Type == "invocation.executing" {
			return fmt.Errorf("lease check: %w", publicerr.New("blocked: lease expired"))
		}
		return nil
	})
	c := &fakeClient{}
	w := newTestWatcher(svc, c, newFakeAudit())
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", map[string]any{"command": "ls"}))
	w.mu.Lock()
	invID := w.pending["tool_evt_1"].InvocationID
	w.mu.Unlock()
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"tool_evt_1"}))

	sent := c.sentEvents()
	if got := results(c); len(got) != 1 || got[0] != "deny" {
		t.Fatalf("results sent to Claude = %v, want exactly one deny", got)
	}
	if msg, _ := sent[0].Events[0].Fields["deny_message"].(string); msg != notStartedReason+" blocked: lease expired" {
		t.Fatalf("deny_message = %q, want the public refusal reason", msg)
	}
	if got, err := svc.Get(ctx, invID); err != nil || got.Status != invocation.StatusCancelled {
		t.Fatalf("invocation status = %s (%v), want cancelled", got.Status, err)
	}
	// A replay of the same requires_action re-sends the deny, never an allow.
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"tool_evt_1"}))
	for _, r := range results(c) {
		if r != "deny" {
			t.Fatalf("results after replay = %v, want only denies", results(c))
		}
	}
}

// A refusal that isn't a public error (a plain hook error, a store failure)
// never reaches Claude or the cancelled record: Claude gets the generic
// reason, and the error goes to the log.
func TestRefusedStartHidesPrivateError(t *testing.T) {
	const secret = "dial tcp 10.0.3.7:5432: password=hunter2"
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	svc := realGateway(t, func(_ context.Context, _ *sql.Tx, c invocation.Change) error {
		if c.Type == "invocation.executing" {
			return errors.New("lease check failed: " + secret)
		}
		return nil
	})
	c := &fakeClient{}
	w := newTestWatcher(svc, c, newFakeAudit())
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", map[string]any{"command": "ls"}))
	w.mu.Lock()
	invID := w.pending["tool_evt_1"].InvocationID
	w.mu.Unlock()
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"tool_evt_1"}))

	sent := c.sentEvents()
	if got := results(c); len(got) != 1 || got[0] != "deny" {
		t.Fatalf("results sent to Claude = %v, want exactly one deny", got)
	}
	if msg, _ := sent[0].Events[0].Fields["deny_message"].(string); msg != notStartedReason {
		t.Fatalf("deny_message = %q, want only %q", msg, notStartedReason)
	}
	got, err := svc.Get(ctx, invID)
	if err != nil || got.Status != invocation.StatusCancelled {
		t.Fatalf("invocation status = %s (%v), want cancelled", got.Status, err)
	}
	if strings.Contains(string(got.Error), "hunter2") {
		t.Fatalf("cancelled record = %s, want no private error text", got.Error)
	}
	if !strings.Contains(logs.String(), "hunter2") {
		t.Fatalf("log = %q, want the full refusal error", logs.String())
	}
}

// Without a hook, an approved call is recorded running before Claude is
// told to run it, and then allowed as before.
func TestApprovedCallRecordedRunningBeforeAllow(t *testing.T) {
	c := &fakeClient{}
	var sentBeforeRunning = -1
	svc := realGateway(t, func(_ context.Context, _ *sql.Tx, ch invocation.Change) error {
		if ch.Type == "invocation.executing" {
			sentBeforeRunning = len(c.sentEvents())
		}
		return nil
	})
	w := newTestWatcher(svc, c, newFakeAudit())
	ctx := context.Background()
	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", nil))
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"tool_evt_1"}))
	if sentBeforeRunning != 0 {
		t.Fatalf("%d events were sent before running was recorded", sentBeforeRunning)
	}
	if got := results(c); len(got) != 1 || got[0] != "allow" {
		t.Fatalf("results sent to Claude = %v, want one allow", got)
	}
}

// When the allow fails to send after running was recorded, the replay sends
// it again without recording running twice.
func TestReplayResendsAllowForRunningCall(t *testing.T) {
	var executing int
	svc := realGateway(t, func(_ context.Context, _ *sql.Tx, ch invocation.Change) error {
		if ch.Type == "invocation.executing" {
			executing++
		}
		return nil
	})
	c := &fakeClient{sendErr: errors.New("anthropic unavailable")}
	w := newTestWatcher(svc, c, newFakeAudit())
	ctx := context.Background()
	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", nil))
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"tool_evt_1"}))
	if len(c.sentEvents()) != 0 || executing != 1 {
		t.Fatalf("sent=%d executing=%d, want 0 and 1", len(c.sentEvents()), executing)
	}
	c.mu.Lock()
	c.sendErr = nil
	c.mu.Unlock()
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"tool_evt_1"}))
	if got := results(c); len(got) != 1 || got[0] != "allow" || executing != 1 {
		t.Fatalf("results=%v executing=%d, want one allow and running recorded once", got, executing)
	}
}

// Calls from a registered Managed Agents session are recorded, and shown to
// the decider, as managed_agent with the bridge's own account and session.
func TestManagedAgentCallsCarryBridgeAuth(t *testing.T) {
	svc := realGateway(t, nil)
	var seen invocation.Auth
	svc.SetDecider(func(_ context.Context, c invocation.ToolCall) (invocation.Decision, error) {
		seen = c.Auth
		return invocation.Decision{Verdict: invocation.VerdictAllow}, nil
	})
	w := newTestWatcher(svc, &fakeClient{}, newFakeAudit())
	w.acct.cfg.Workspace = "bank-prod"
	ctx := context.Background()
	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", map[string]any{"command": "ls"}))
	w.mu.Lock()
	invID := w.pending["tool_evt_1"].InvocationID
	w.mu.Unlock()

	want := invocation.Auth{Issuer: "anthropic:bank-prod", Method: "managed_agent", KeyID: "sess_1"}
	if seen != want {
		t.Fatalf("decider saw %+v, want %+v", seen, want)
	}
	if got, err := svc.Get(ctx, invID); err != nil || got.AgentID == nil || *got.AgentID != "agent-1" {
		t.Fatalf("invocation agent = %v (%v), want agent-1", got.AgentID, err)
	}
}
