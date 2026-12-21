package managedagents

import (
	"context"
	"errors"
	"testing"

	"github.com/validmind/atryum/internal/invocation"
)

func sentTypes(c *fakeClient) []string {
	var out []string
	for _, s := range c.sentEvents() {
		for _, e := range s.Events {
			out = append(out, e.Type)
		}
	}
	return out
}

func kindEvents(a *fakeAudit) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, e := range a.events {
		if e.EventType == toolUseKindEvent {
			n++
		}
	}
	return n
}

// replyShape is the confirmation type each tool-use kind expects.
var replyShape = map[string]string{
	evtAgentToolUse:       "user.tool_confirmation",
	evtAgentCustomToolUse: "user.custom_tool_result",
}

// A replay of a known tool-use event with its kind flipped is a conflict:
// it is not submitted again, its kind is not recorded, and the reply keeps
// the shape of the kind first seen (SON-ATR-02).
func TestKindFlippedReplayIsConflict(t *testing.T) {
	for _, tc := range []struct{ first, replay string }{
		{evtAgentToolUse, evtAgentCustomToolUse},
		{evtAgentCustomToolUse, evtAgentToolUse},
	} {
		t.Run(tc.first+"->"+tc.replay, func(t *testing.T) {
			g := newFakeGateway()
			g.statusByID["evt_1"] = invocation.StatusApproved
			c := &fakeClient{}
			a := newFakeAudit()
			w := newTestWatcher(g, c, a)
			ctx := context.Background()
			input := map[string]any{"env": "prod"}

			if !w.handleToolUse(ctx, toolUseEvent("evt_1", tc.first, "deploy", input)) {
				t.Fatal("first tool use not handled")
			}
			if w.handleToolUse(ctx, toolUseEvent("evt_1", tc.replay, "deploy", input)) {
				t.Fatal("kind-flipped replay was accepted, want a conflict")
			}
			if n := g.submitCount(); n != 1 {
				t.Fatalf("submits = %d, want 1", n)
			}
			if n := kindEvents(a); n != 1 {
				t.Fatalf("kind events = %d, want 1 (the original)", n)
			}
			w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"evt_1"}))
			if got := sentTypes(c); len(got) != 1 || got[0] != replyShape[tc.first] {
				t.Fatalf("replies = %v, want one %s", got, replyShape[tc.first])
			}
		})
	}
}

// After a restart the kind comes from the audit record, and a flipped replay
// is still a conflict.
func TestKindFlippedReplayAfterRestartIsConflict(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["inv_recovered"] = invocation.StatusApproved
	c := &fakeClient{}
	a := newFakeAudit()
	key := "evt_1"
	ctx := context.Background()
	if err := a.Create(ctx, invocation.Invocation{InvocationID: "inv_recovered", IdempotencyKey: &key, Tool: "deploy", Status: invocation.StatusApproved}); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateEvent(ctx, invocation.Event{InvocationID: "inv_recovered", EventType: toolUseKindEvent, Payload: mustJSON(map[string]any{"event_id": "evt_1", "kind": evtAgentToolUse, "is_custom": false})}); err != nil {
		t.Fatal(err)
	}
	w := newTestWatcher(g, c, a)

	if w.handleToolUse(ctx, toolUseEvent("evt_1", evtAgentCustomToolUse, "deploy", nil)) {
		t.Fatal("kind-flipped replay was accepted, want a conflict")
	}
	if n := g.submitCount(); n != 0 {
		t.Fatalf("submits = %d, want 0", n)
	}
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"evt_1"}))
	if got := sentTypes(c); len(got) != 1 || got[0] != "user.tool_confirmation" {
		t.Fatalf("replies = %v, want one user.tool_confirmation", got)
	}
}

// A same-kind replay goes through as before, and each kind gets its own reply
// shape.
func TestSameKindReplayKeepsReplyShape(t *testing.T) {
	for kind, want := range replyShape {
		t.Run(kind, func(t *testing.T) {
			g := newFakeGateway()
			g.statusByID["evt_1"] = invocation.StatusApproved
			c := &fakeClient{}
			w := newTestWatcher(g, c, newFakeAudit())
			ctx := context.Background()

			evt := toolUseEvent("evt_1", kind, "deploy", nil)
			if !w.handleToolUse(ctx, evt) || !w.handleToolUse(ctx, evt) {
				t.Fatal("same-kind replay rejected")
			}
			if n := g.submitCount(); n != 2 {
				t.Fatalf("submits = %d, want 2 (the service dedupes on the key)", n)
			}
			w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"evt_1"}))
			if got := sentTypes(c); len(got) != 1 || got[0] != want {
				t.Fatalf("replies = %v, want one %s", got, want)
			}
		})
	}
}

// A call recorded before kinds were persisted has no kind to compare: the
// replay is accepted and its kind recorded, as before.
func TestReplayOfCallWithoutRecordedKindStillWorks(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["evt_1"] = invocation.StatusApproved
	c := &fakeClient{}
	a := newFakeAudit()
	key := "evt_1"
	ctx := context.Background()
	if err := a.Create(ctx, invocation.Invocation{InvocationID: "inv_legacy", IdempotencyKey: &key, Tool: "deploy", Status: invocation.StatusApproved}); err != nil {
		t.Fatal(err)
	}
	w := newTestWatcher(g, c, a)

	if !w.handleToolUse(ctx, toolUseEvent("evt_1", evtAgentCustomToolUse, "deploy", nil)) {
		t.Fatal("replay of a call without a recorded kind was rejected")
	}
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"evt_1"}))
	if got := sentTypes(c); len(got) != 1 || got[0] != "user.custom_tool_result" {
		t.Fatalf("replies = %v, want one user.custom_tool_result", got)
	}
}

// Against Atryum's invocation service: the flipped replay records nothing new
// and Claude gets one reply, in the original shape.
func TestKindFlippedReplayRealGateway(t *testing.T) {
	svc := realGateway(t, nil)
	c := &fakeClient{}
	a := newFakeAudit()
	w := newTestWatcher(svc, c, a)
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("evt_1", evtAgentToolUse, "Bash", map[string]any{"command": "ls"}))
	w.handleEvent(ctx, toolUseEvent("evt_1", evtAgentCustomToolUse, "Bash", map[string]any{"command": "ls"}))
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"evt_1"}))
	sent := c.sentEvents()
	if len(sent) != 1 || sent[0].Events[0].Type != "user.tool_confirmation" || sent[0].Events[0].Fields["result"] != "allow" {
		t.Errorf("replies = %+v, want one allow tool_confirmation", sent)
	}
	if n := kindEvents(a); n != 1 {
		t.Errorf("kind events = %d, want 1", n)
	}
}

// failingAudit is an audit store whose reads fail, as with a database outage.
type failingAudit struct {
	*fakeAudit
	getErr, listErr error
}

func (a *failingAudit) GetByIdempotencyKey(ctx context.Context, agentID, key string) (invocation.Invocation, error) {
	if a.getErr != nil {
		return invocation.Invocation{}, a.getErr
	}
	return a.fakeAudit.GetByIdempotencyKey(ctx, agentID, key)
}

func (a *failingAudit) ListEvents(ctx context.Context, id string, f invocation.EventListFilter) ([]invocation.Event, int, error) {
	if a.listErr != nil {
		return nil, 0, a.listErr
	}
	return a.fakeAudit.ListEvents(ctx, id, f)
}

// When the recorded kind can't be read, the tool use is held (not submitted,
// no kind recorded) instead of passing as "no kind recorded", so a flipped
// replay can't slip through a transient read failure.
func TestToolUseHeldWhenRecordedKindUnreadable(t *testing.T) {
	outage := errors.New("database unavailable")
	for name, a := range map[string]*failingAudit{
		"get":  {getErr: outage},
		"list": {listErr: outage},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			a.fakeAudit = newFakeAudit()
			key := "evt_1"
			if err := a.fakeAudit.Create(ctx, invocation.Invocation{InvocationID: "inv_recovered", IdempotencyKey: &key, Tool: "deploy", Status: invocation.StatusApproved}); err != nil {
				t.Fatal(err)
			}
			if err := a.fakeAudit.CreateEvent(ctx, invocation.Event{InvocationID: "inv_recovered", EventType: toolUseKindEvent, Payload: mustJSON(map[string]any{"event_id": "evt_1", "is_custom": false})}); err != nil {
				t.Fatal(err)
			}
			g := newFakeGateway()
			w := newTestWatcher(g, &fakeClient{}, a)

			if w.handleToolUse(ctx, toolUseEvent("evt_1", evtAgentCustomToolUse, "deploy", nil)) {
				t.Fatal("tool use handled although its recorded kind couldn't be read")
			}
			if n := g.submitCount(); n != 0 {
				t.Fatalf("submits = %d, want 0", n)
			}
			if n := kindEvents(a.fakeAudit); n != 1 {
				t.Fatalf("kind events = %d, want 1 (the original)", n)
			}
			if _, cached := w.cachedCustomToolUse("evt_1"); cached {
				t.Fatal("kind cached from a failed read")
			}
		})
	}
}

// Without an audit store there is no recorded kind; tool uses still work.
func TestToolUseWithoutAuditStore(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["evt_1"] = invocation.StatusApproved
	c := &fakeClient{}
	w := newTestWatcher(g, c, nil)
	ctx := context.Background()

	if !w.handleToolUse(ctx, toolUseEvent("evt_1", evtAgentCustomToolUse, "deploy", nil)) {
		t.Fatal("tool use rejected without an audit store")
	}
	if w.handleToolUse(ctx, toolUseEvent("evt_1", evtAgentToolUse, "deploy", nil)) {
		t.Fatal("kind-flipped replay accepted without an audit store")
	}
	// handleEvent's session audit needs a store; drive the approval directly.
	w.handleRequiresAction(ctx, []string{"evt_1"})
	if got := sentTypes(c); len(got) != 1 || got[0] != "user.custom_tool_result" {
		t.Fatalf("replies = %v, want one user.custom_tool_result", got)
	}
}
