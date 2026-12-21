package managedagents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/invocation"
)

// --- fakes ---

type fakeGateway struct {
	mu         sync.Mutex
	submitted  []invocation.ExternalSubmitRequest
	statusByID map[string]invocation.Status
	denyReason map[string]string
	executions []execCall
	nextID     int
}

type execCall struct {
	ID     string
	Update invocation.ExternalExecutionUpdate
}

func newFakeGateway() *fakeGateway {
	return &fakeGateway{statusByID: map[string]invocation.Status{}, denyReason: map[string]string{}}
}

func (g *fakeGateway) Submit(ctx context.Context, req invocation.ExternalSubmitRequest) (invocation.InvocationResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.submitted = append(g.submitted, req)
	g.nextID++
	id := "inv_test_" + itoa(g.nextID)
	status, ok := g.statusByID[*req.IdempotencyKey]
	if !ok {
		status = invocation.StatusPendingApproval
	}
	g.statusByID[id] = status
	if reason, ok := g.denyReason[*req.IdempotencyKey]; ok {
		g.denyReason[id] = reason
	}
	return invocation.InvocationResponse{InvocationID: id, Status: status}, nil
}

func (g *fakeGateway) Get(ctx context.Context, id string) (invocation.InvocationResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	resp := invocation.InvocationResponse{InvocationID: id, Status: g.statusByID[id]}
	if reason, ok := g.denyReason[id]; ok {
		resp.Approval = &invocation.Approval{Status: "auto_denied", Reason: &reason}
	}
	return resp, nil
}

func (g *fakeGateway) RecordExecution(ctx context.Context, id string, update invocation.ExternalExecutionUpdate) (invocation.InvocationResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.executions = append(g.executions, execCall{ID: id, Update: update})
	return invocation.InvocationResponse{InvocationID: id}, nil
}

func (g *fakeGateway) setStatusForKey(key string, status invocation.Status) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.statusByID[key] = status
}

func (g *fakeGateway) submitCount() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.submitted) }

type fakeClient struct {
	mu      sync.Mutex
	sent    []sentEvent
	history []RawEvent
	sendErr error
}

type sentEvent struct {
	SessionID string
	Events    []OutboundEvent
}

func (c *fakeClient) ListEventsSince(ctx context.Context, sessionID, after string) ([]RawEvent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]RawEvent(nil), c.history...), nil
}
func (c *fakeClient) ListAgents(ctx context.Context) ([]AgentInfo, error) {
	return nil, nil
}
func (c *fakeClient) GetAgent(ctx context.Context, agentID string) (AgentInfo, error) {
	return AgentInfo{ID: agentID, Version: 1}, nil
}
func (c *fakeClient) UpdateAgentMetadata(ctx context.Context, agentID string, version int, metadata map[string]*string) (AgentInfo, error) {
	return AgentInfo{ID: agentID, Version: version + 1}, nil
}
func (c *fakeClient) ListSessions(ctx context.Context, filter SessionListFilter) ([]SessionInfo, error) {
	return nil, nil
}
func (c *fakeClient) StreamEvents(ctx context.Context, sessionID string) (EventStream, error) {
	return nil, context.Canceled
}
func (c *fakeClient) SendEvents(ctx context.Context, sessionID string, events []OutboundEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sendErr != nil {
		return c.sendErr
	}
	c.sent = append(c.sent, sentEvent{SessionID: sessionID, Events: events})
	return nil
}
func (c *fakeClient) sentEvents() []sentEvent { c.mu.Lock(); defer c.mu.Unlock(); return c.sent }

type eofStreamClient struct{}

func (c eofStreamClient) ListEventsSince(ctx context.Context, sessionID, after string) ([]RawEvent, error) {
	return nil, nil
}
func (c eofStreamClient) ListAgents(ctx context.Context) ([]AgentInfo, error) { return nil, nil }
func (c eofStreamClient) GetAgent(ctx context.Context, agentID string) (AgentInfo, error) {
	return AgentInfo{ID: agentID, Version: 1}, nil
}
func (c eofStreamClient) UpdateAgentMetadata(ctx context.Context, agentID string, version int, metadata map[string]*string) (AgentInfo, error) {
	return AgentInfo{ID: agentID, Version: version + 1}, nil
}
func (c eofStreamClient) ListSessions(ctx context.Context, filter SessionListFilter) ([]SessionInfo, error) {
	return nil, nil
}
func (c eofStreamClient) StreamEvents(ctx context.Context, sessionID string) (EventStream, error) {
	return eofStream{}, nil
}
func (c eofStreamClient) SendEvents(ctx context.Context, sessionID string, events []OutboundEvent) error {
	return nil
}

type eofStream struct{}

func (s eofStream) Next(ctx context.Context) (RawEvent, error) { return RawEvent{}, io.EOF }
func (s eofStream) Close() error                               { return nil }

type fakeSessionStore struct {
	mu      sync.Mutex
	cursors map[string]string
}

func (s *fakeSessionStore) Upsert(ctx context.Context, r SessionRegistration) error { return nil }
func (s *fakeSessionStore) Get(ctx context.Context, id string) (SessionRegistration, error) {
	return SessionRegistration{SessionID: id}, nil
}
func (s *fakeSessionStore) List(ctx context.Context) ([]SessionRegistration, error) { return nil, nil }
func (s *fakeSessionStore) Delete(ctx context.Context, id string) error             { return nil }
func (s *fakeSessionStore) UpdateCursor(ctx context.Context, id, lastEventID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cursors == nil {
		s.cursors = map[string]string{}
	}
	s.cursors[id] = lastEventID
	return nil
}
func (s *fakeSessionStore) cursor(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cursors[id]
}

type fakeAudit struct {
	mu     sync.Mutex
	byKey  map[string]invocation.Invocation
	events []invocation.Event
}

func newFakeAudit() *fakeAudit {
	return &fakeAudit{byKey: map[string]invocation.Invocation{}}
}
func (a *fakeAudit) Create(ctx context.Context, inv invocation.Invocation) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if inv.IdempotencyKey != nil {
		a.byKey[*inv.IdempotencyKey] = inv
	}
	return nil
}

// GetByIdempotencyKey ignores agentID: these tests use one agent.
func (a *fakeAudit) GetByIdempotencyKey(ctx context.Context, _, key string) (invocation.Invocation, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if inv, ok := a.byKey[key]; ok {
		return inv, nil
	}
	return invocation.Invocation{}, errNotFound
}
func (a *fakeAudit) CreateEvent(ctx context.Context, evt invocation.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, evt)
	return nil
}
func (a *fakeAudit) ListEvents(ctx context.Context, invocationID string, filter invocation.EventListFilter) ([]invocation.Event, int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []invocation.Event
	for _, evt := range a.events {
		if evt.InvocationID == invocationID {
			out = append(out, evt)
		}
	}
	return out, len(out), nil
}
func (a *fakeAudit) eventCount() int { a.mu.Lock(); defer a.mu.Unlock(); return len(a.events) }

var errNotFound = &notFoundError{}

type notFoundError struct{}

func (e *notFoundError) Error() string { return "not found" }

// Is makes it read as the store's not-found error, sql.ErrNoRows.
func (e *notFoundError) Is(target error) bool { return target == sql.ErrNoRows }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// --- helpers ---

func newTestWatcher(g InvocationGateway, c AnthropicClient, a InvocationAuditStore) *watcher {
	cfg := Config{PollInterval: time.Millisecond}.withDefaults()
	svc, err := NewService(g, &fakeSessionStore{}, a, []Account{{Client: c, Config: cfg}})
	if err != nil {
		panic(err)
	}
	acct := svc.accounts[cfg.Name]
	return &watcher{svc: svc, acct: acct, reg: SessionRegistration{SessionID: "sess_1", Account: cfg.Name, AgentID: "agent-1"}, pending: map[string]pendingCall{}}
}

func newTestWatcherWithStore(g InvocationGateway, c AnthropicClient, a InvocationAuditStore, store *fakeSessionStore) *watcher {
	cfg := Config{PollInterval: time.Millisecond}.withDefaults()
	svc, err := NewService(g, store, a, []Account{{Client: c, Config: cfg}})
	if err != nil {
		panic(err)
	}
	acct := svc.accounts[cfg.Name]
	return &watcher{svc: svc, acct: acct, reg: SessionRegistration{SessionID: "sess_1", Account: cfg.Name, AgentID: "agent-1"}, pending: map[string]pendingCall{}}
}

func TestNewServiceRejectsDuplicateAccountNames(t *testing.T) {
	_, err := NewService(nil, nil, nil, []Account{
		{Config: Config{Name: "prod"}},
		{Config: Config{Name: "prod"}},
	})
	if err == nil {
		t.Fatal("expected duplicate explicit account name error")
	}

	_, err = NewService(nil, nil, nil, []Account{
		{Config: Config{}},
		{Config: Config{}},
	})
	if err == nil {
		t.Fatal("expected duplicate default account name error")
	}
}

func TestConfigDefaultsRecentChatMessagesLimit(t *testing.T) {
	cfg := Config{}.withDefaults()
	if cfg.RecentChatMessagesLimit != DefaultRecentChatMessagesLimit {
		t.Fatalf("RecentChatMessagesLimit = %d, want %d", cfg.RecentChatMessagesLimit, DefaultRecentChatMessagesLimit)
	}
}

func TestFollowDoesNotLeakCloseGoroutineAfterEOF(t *testing.T) {
	w := newTestWatcher(newFakeGateway(), eofStreamClient{}, newFakeAudit())
	ctx := context.Background()

	runtime.GC()
	before := runtime.NumGoroutine()
	for i := 0; i < 100; i++ {
		if err := w.follow(ctx); err != nil {
			t.Fatalf("follow %d: %v", i, err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= before+5 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("possible close goroutine leak: before=%d after=%d", before, runtime.NumGoroutine())
}

func toolUseEvent(id, eventType, name string, input map[string]any) RawEvent {
	body := map[string]any{"id": id, "type": eventType, "name": name, "input": input}
	raw, _ := json.Marshal(body)
	return RawEvent{ID: id, Type: eventType, Raw: raw, ProcessedAt: time.Now()}
}

func mcpToolUseEvent(id, server, name string, input map[string]any) RawEvent {
	body := map[string]any{"id": id, "type": evtAgentMCPToolUse, "mcp_server_name": server, "name": name, "input": input}
	raw, _ := json.Marshal(body)
	return RawEvent{ID: id, Type: evtAgentMCPToolUse, Raw: raw, ProcessedAt: time.Now()}
}

func toolResultEvent(id, eventType, toolUseID string, content any, isError bool) RawEvent {
	toolUseIDKey := "tool_use_id"
	switch eventType {
	case "agent.mcp_tool_result":
		toolUseIDKey = "mcp_tool_use_id"
	case "user.custom_tool_result":
		toolUseIDKey = "custom_tool_use_id"
	}
	body := map[string]any{"id": id, "type": eventType, toolUseIDKey: toolUseID, "content": content}
	if isError {
		body["is_error"] = true
	}
	raw, _ := json.Marshal(body)
	return RawEvent{ID: id, Type: eventType, Raw: raw, ProcessedAt: time.Now()}
}

func idleRequiresAction(id string, blockingIDs []string) RawEvent {
	body := map[string]any{"id": id, "type": evtSessionIdle, "stop_reason": map[string]any{"type": stopReasonRequiresAction, "event_ids": blockingIDs}}
	raw, _ := json.Marshal(body)
	return RawEvent{ID: id, Type: evtSessionIdle, Raw: raw, ProcessedAt: time.Now()}
}

func chatEvent(id, eventType, content string) RawEvent {
	body := map[string]any{"id": id, "type": eventType, "content": content}
	raw, _ := json.Marshal(body)
	return RawEvent{ID: id, Type: eventType, Raw: raw, ProcessedAt: time.Now()}
}

// --- tests ---

func TestToolUseApprovedSendsAllow(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["tool_evt_1"] = invocation.StatusPendingApproval
	c := &fakeClient{}
	a := newFakeAudit()
	w := newTestWatcher(g, c, a)
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", map[string]any{"command": "ls"}))
	if g.submitCount() != 1 {
		t.Fatalf("expected 1 submit, got %d", g.submitCount())
	}
	// Approve the pending invocation, then deliver requires_action.
	w.mu.Lock()
	invID := w.pending["tool_evt_1"].InvocationID
	w.mu.Unlock()
	g.setStatusForKey(invID, invocation.StatusApproved)

	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"tool_evt_1"}))

	sent := c.sentEvents()
	if len(sent) != 1 {
		t.Fatalf("expected 1 outbound event, got %d", len(sent))
	}
	evt := sent[0].Events[0]
	if evt.Type != "user.tool_confirmation" || evt.Fields["result"] != "allow" {
		t.Fatalf("expected allow tool_confirmation, got %+v", evt)
	}
	if evt.Fields["tool_use_id"] != "tool_evt_1" {
		t.Fatalf("wrong tool_use_id: %v", evt.Fields["tool_use_id"])
	}
}

func TestToolUseDeniedSendsDeny(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["tool_evt_1"] = invocation.StatusDenied
	g.denyReason["tool_evt_1"] = "matched approval rule (auto_deny)"
	c := &fakeClient{}
	w := newTestWatcher(g, c, newFakeAudit())
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentMCPToolUse, "delete_repo", nil))
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"tool_evt_1"}))

	sent := c.sentEvents()
	if len(sent) != 1 {
		t.Fatalf("expected 1 outbound event, got %d", len(sent))
	}
	evt := sent[0].Events[0]
	if evt.Type != "user.tool_confirmation" || evt.Fields["result"] != "deny" {
		t.Fatalf("expected deny tool_confirmation, got %+v", evt)
	}
	if evt.Fields["deny_message"] != "matched approval rule (auto_deny)" {
		t.Fatalf("wrong deny_message: %v", evt.Fields["deny_message"])
	}
}

func TestCustomToolApprovedSendsCustomResult(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["custom_evt_1"] = invocation.StatusApproved
	c := &fakeClient{}
	w := newTestWatcher(g, c, newFakeAudit())
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("custom_evt_1", evtAgentCustomToolUse, "deploy", map[string]any{"env": "prod"}))
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"custom_evt_1"}))

	sent := c.sentEvents()
	if len(sent) != 1 {
		t.Fatalf("expected 1 outbound event, got %d", len(sent))
	}
	evt := sent[0].Events[0]
	if evt.Type != "user.custom_tool_result" {
		t.Fatalf("expected custom_tool_result, got %+v", evt)
	}
	if evt.Fields["custom_tool_use_id"] != "custom_evt_1" {
		t.Fatalf("wrong custom_tool_use_id: %v", evt.Fields["custom_tool_use_id"])
	}
}

func TestRequiresActionRecoversPendingCallAfterRestart(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["inv_recovered"] = invocation.StatusApproved
	g.statusByID["inv_recovered_2"] = invocation.StatusApproved
	c := &fakeClient{}
	a := newFakeAudit()
	key := "custom_evt_1"
	if err := a.Create(context.Background(), invocation.Invocation{
		InvocationID:   "inv_recovered",
		IdempotencyKey: &key,
		Tool:           "deploy",
		Status:         invocation.StatusApproved,
	}); err != nil {
		t.Fatalf("seed audit: %v", err)
	}
	if err := a.CreateEvent(context.Background(), invocation.Event{
		InvocationID: "inv_recovered",
		EventType:    toolUseKindEvent,
		Payload:      mustJSON(map[string]any{"event_id": "custom_evt_1", "is_custom": true}),
	}); err != nil {
		t.Fatalf("seed kind event: %v", err)
	}
	key2 := "tool_evt_2"
	if err := a.Create(context.Background(), invocation.Invocation{
		InvocationID:   "inv_recovered_2",
		IdempotencyKey: &key2,
		Tool:           "Bash",
		Status:         invocation.StatusApproved,
	}); err != nil {
		t.Fatalf("seed audit 2: %v", err)
	}
	if err := a.CreateEvent(context.Background(), invocation.Event{
		InvocationID: "inv_recovered_2",
		EventType:    toolUseKindEvent,
		Payload:      mustJSON(map[string]any{"event_id": "tool_evt_2", "is_custom": false}),
	}); err != nil {
		t.Fatalf("seed kind event 2: %v", err)
	}
	w := newTestWatcher(g, c, a)
	ctx := context.Background()

	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"custom_evt_1", "tool_evt_2"}))

	sent := c.sentEvents()
	if len(sent) != 2 {
		t.Fatalf("expected 2 outbound events, got %d", len(sent))
	}
	foundCustom := false
	for _, sentEvent := range sent {
		evt := sentEvent.Events[0]
		if evt.Type == "user.custom_tool_result" && evt.Fields["custom_tool_use_id"] == "custom_evt_1" {
			foundCustom = true
		}
	}
	if !foundCustom {
		t.Fatalf("expected recovered custom_tool_result for custom_evt_1, got %+v", sent)
	}
}

func TestRequiresActionDoesNotGuessToolKindWhenPersistedKindMissing(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["inv_recovered"] = invocation.StatusApproved
	c := &fakeClient{}
	a := newFakeAudit()
	key := "custom_evt_1"
	if err := a.Create(context.Background(), invocation.Invocation{
		InvocationID:   "inv_recovered",
		IdempotencyKey: &key,
		Tool:           "deploy",
		Status:         invocation.StatusApproved,
	}); err != nil {
		t.Fatalf("seed audit: %v", err)
	}
	w := newTestWatcher(g, c, a)

	w.handleEvent(context.Background(), idleRequiresAction("idle_1", []string{"custom_evt_1"}))

	if sent := c.sentEvents(); len(sent) != 0 {
		t.Fatalf("expected no guessed outbound events, got %+v", sent)
	}
}

func TestRequiresActionDoesNotAdvanceCursorWhenSendFails(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["tool_evt_1"] = invocation.StatusApproved
	c := &fakeClient{sendErr: errors.New("anthropic unavailable")}
	a := newFakeAudit()
	store := &fakeSessionStore{}
	w := newTestWatcherWithStore(g, c, a, store)
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", nil))
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"tool_evt_1"}))

	if got := store.cursor("sess_1"); got != "tool_evt_1" {
		t.Fatalf("cursor advanced past failed requires_action: got %q", got)
	}
	if sent := c.sentEvents(); len(sent) != 0 {
		t.Fatalf("expected no successful outbound events, got %+v", sent)
	}
}

func TestEveryEventAudited(t *testing.T) {
	g := newFakeGateway()
	a := newFakeAudit()
	w := newTestWatcher(g, &fakeClient{}, a)
	ctx := context.Background()

	w.handleEvent(ctx, RawEvent{ID: "e1", Type: "agent.message", Raw: json.RawMessage(`{"type":"agent.message"}`), ProcessedAt: time.Now()})
	w.handleEvent(ctx, RawEvent{ID: "e2", Type: "session.status_running", Raw: json.RawMessage(`{"type":"session.status_running"}`), ProcessedAt: time.Now()})

	if a.eventCount() != 2 {
		t.Fatalf("expected 2 audited events, got %d", a.eventCount())
	}
	if g.submitCount() != 0 {
		t.Fatalf("non-tool events should not create invocations, got %d", g.submitCount())
	}
}

func TestToolUseSubmitIncludesRecentChatContext(t *testing.T) {
	g := newFakeGateway()
	w := newTestWatcher(g, &fakeClient{}, newFakeAudit())
	ctx := context.Background()

	for i := 1; i <= 105; i++ {
		w.handleEvent(ctx, chatEvent("msg_"+itoa(i), "user.message", "chat-"+itoa(i)+".")) // oldest five should be trimmed
	}
	// Agent-authored messages must never enter judge context.
	w.handleEvent(ctx, chatEvent("agent_msg", "agent.message", "agent-secret-do-not-include"))
	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", map[string]any{"command": "pwd"}))

	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.submitted) != 1 {
		t.Fatalf("expected one submitted tool call, got %d", len(g.submitted))
	}
	context := g.submitted[0].SessionContext
	if strings.Contains(context, "agent-secret-do-not-include") {
		t.Fatalf("context contains agent-authored message: %s", context)
	}
	if strings.Contains(context, "chat-5.") {
		t.Fatalf("context contains trimmed message: %s", context)
	}
	if !strings.Contains(context, "chat-6.") || !strings.Contains(context, "chat-105.") {
		t.Fatalf("context missing expected recent messages: %s", context)
	}
	if got := strings.Count(context, "\n- "); got != 100 {
		t.Fatalf("context message count = %d, want 100", got)
	}
	if got := g.submitted[0].SessionContextMessages; got != 100 {
		t.Fatalf("SessionContextMessages = %d, want 100", got)
	}
}

func TestToolUseSubmitIncludesRecentToolContext(t *testing.T) {
	g := newFakeGateway()
	w := newTestWatcher(g, &fakeClient{}, newFakeAudit())
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("builtin_1", evtAgentToolUse, "Bash", map[string]any{"command": "pwd"}))
	w.handleEvent(ctx, toolResultEvent("builtin_result_1", "agent.tool_result", "builtin_1", "done", false))
	w.handleEvent(ctx, mcpToolUseEvent("mcp_1", "linear", "create_issue", map[string]any{"title": "bug"}))
	w.handleEvent(ctx, toolResultEvent("mcp_result_1", "agent.mcp_tool_result", "mcp_1", map[string]any{"url": "https://linear.app/issue/BUG-1"}, false))
	w.handleEvent(ctx, toolUseEvent("custom_1", evtAgentCustomToolUse, "deploy", map[string]any{"env": "staging"}))
	w.handleEvent(ctx, toolResultEvent("custom_result_1", "user.custom_tool_result", "custom_1", []map[string]any{{"type": "text", "text": "deployed"}}, false))
	w.handleEvent(ctx, toolUseEvent("next_1", evtAgentToolUse, "Read", map[string]any{"path": "README.md"}))

	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.submitted) != 4 {
		t.Fatalf("expected four submitted tool calls, got %d", len(g.submitted))
	}
	context := g.submitted[len(g.submitted)-1].SessionContext
	for _, want := range []string{
		"Recent tool calls/results",
		"call agent.tool_use id=builtin_1 tool=Bash input={\"command\":\"pwd\"}",
		"result agent.tool_result tool_use_id=builtin_1 tool=Bash is_error=false output=\"done\"",
		"call agent.mcp_tool_use id=mcp_1 server=linear tool=create_issue input={\"title\":\"bug\"}",
		"result agent.mcp_tool_result tool_use_id=mcp_1 server=linear tool=create_issue is_error=false output={\"url\":\"https://linear.app/issue/BUG-1\"}",
		"call agent.custom_tool_use id=custom_1 tool=deploy input={\"env\":\"staging\"}",
		"result user.custom_tool_result tool_use_id=custom_1 tool=deploy is_error=false output=[{\"text\":\"deployed\",\"type\":\"text\"}]",
	} {
		if !strings.Contains(context, want) {
			t.Fatalf("context missing %q:\n%s", want, context)
		}
	}
}

func TestToolUseSubmitHonorsRecentChatMessageLimit(t *testing.T) {
	g := newFakeGateway()
	cfg := Config{PollInterval: time.Millisecond, RecentChatMessagesLimit: 3}.withDefaults()
	svc, err := NewService(g, &fakeSessionStore{}, newFakeAudit(), []Account{{Client: &fakeClient{}, Config: cfg}})
	if err != nil {
		t.Fatal(err)
	}
	acct := svc.accounts[cfg.Name]
	w := &watcher{svc: svc, acct: acct, reg: SessionRegistration{SessionID: "sess_1", Account: cfg.Name, AgentID: "agent-1"}, pending: map[string]pendingCall{}}
	ctx := context.Background()

	for i := 1; i <= 5; i++ {
		w.handleEvent(ctx, chatEvent("msg_"+itoa(i), "user.message", "chat-"+itoa(i)+".")) // oldest two should be trimmed
	}
	w.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", nil))

	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.submitted) != 1 {
		t.Fatalf("expected one submitted tool call, got %d", len(g.submitted))
	}
	context := g.submitted[0].SessionContext
	if strings.Contains(context, "chat-2.") {
		t.Fatalf("context contains trimmed message: %s", context)
	}
	if !strings.Contains(context, "chat-3.") || !strings.Contains(context, "chat-5.") {
		t.Fatalf("context missing expected recent messages: %s", context)
	}
	if got := strings.Count(context, "\n- "); got != 3 {
		t.Fatalf("context message count = %d, want 3", got)
	}
	if got := g.submitted[0].SessionContextMessages; got != 3 {
		t.Fatalf("SessionContextMessages = %d, want 3", got)
	}
}

func TestWatcherHydratesRecentChatFromAuditOnStartup(t *testing.T) {
	g := newFakeGateway()
	a := newFakeAudit()
	w := newTestWatcher(g, &fakeClient{}, a)
	ctx := context.Background()

	if err := w.ensureAudit(ctx); err != nil {
		t.Fatalf("ensure audit: %v", err)
	}
	for i := 1; i <= 105; i++ {
		w.svc.appendSessionEvent(ctx, w.auditID, w.reg.SessionID, chatEvent("msg_"+itoa(i), "user.message", "chat-"+itoa(i)+"."))
	}
	w.svc.appendSessionEvent(ctx, w.auditID, w.reg.SessionID, toolUseEvent("old_tool", evtAgentToolUse, "Bash", map[string]any{"command": "pwd"}))
	w.svc.appendSessionEvent(ctx, w.auditID, w.reg.SessionID, toolResultEvent("old_result", "agent.tool_result", "old_tool", "done", false))

	restarted := newTestWatcher(g, &fakeClient{}, a)
	restarted.hydrateRecentChat(ctx)
	restarted.handleEvent(ctx, toolUseEvent("tool_evt_1", evtAgentToolUse, "Bash", nil))

	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.submitted) != 1 {
		t.Fatalf("expected one submitted tool call, got %d", len(g.submitted))
	}
	context := g.submitted[0].SessionContext
	if strings.Contains(context, "chat-5.") {
		t.Fatalf("context contains trimmed message: %s", context)
	}
	if !strings.Contains(context, "chat-6.") || !strings.Contains(context, "chat-105.") {
		t.Fatalf("context missing expected hydrated messages: %s", context)
	}
	if got := g.submitted[0].SessionContextMessages; got != 100 {
		t.Fatalf("SessionContextMessages = %d, want 100", got)
	}
	if !strings.Contains(context, "call agent.tool_use id=old_tool tool=Bash input={\"command\":\"pwd\"}") {
		t.Fatalf("context missing hydrated tool call: %s", context)
	}
	if !strings.Contains(context, "result agent.tool_result tool_use_id=old_tool tool=Bash is_error=false output=\"done\"") {
		t.Fatalf("context missing hydrated tool result: %s", context)
	}
}

func TestToolUsePersistsKindForRecovery(t *testing.T) {
	g := newFakeGateway()
	a := newFakeAudit()
	w := newTestWatcher(g, &fakeClient{}, a)

	w.handleEvent(context.Background(), toolUseEvent("custom_evt_1", evtAgentCustomToolUse, "deploy", nil))

	invID := ""
	w.mu.Lock()
	if pc, ok := w.pending["custom_evt_1"]; ok {
		invID = pc.InvocationID
	}
	w.mu.Unlock()
	if invID == "" {
		t.Fatal("expected pending invocation")
	}
	events, _, err := a.ListEvents(context.Background(), invID, invocation.EventListFilter{})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	isCustom, ok := findPersistedToolUseKind(events, "custom_evt_1")
	if !ok || !isCustom {
		t.Fatalf("expected persisted custom tool kind, ok=%v isCustom=%v events=%+v", ok, isCustom, events)
	}
}

func TestMultipleBlockingIDsResolved(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["t1"] = invocation.StatusApproved
	g.statusByID["t2"] = invocation.StatusApproved
	c := &fakeClient{}
	w := newTestWatcher(g, c, newFakeAudit())
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("t1", evtAgentToolUse, "Read", nil))
	w.handleEvent(ctx, toolUseEvent("t2", evtAgentToolUse, "Write", nil))
	w.handleEvent(ctx, idleRequiresAction("idle_1", []string{"t1", "t2"}))

	if len(c.sentEvents()) != 2 {
		t.Fatalf("expected 2 confirmations, got %d", len(c.sentEvents()))
	}
}

func TestToolResultRecordsExecution(t *testing.T) {
	g := newFakeGateway()
	g.statusByID["t1"] = invocation.StatusApproved
	c := &fakeClient{}
	w := newTestWatcher(g, c, newFakeAudit())
	ctx := context.Background()

	w.handleEvent(ctx, toolUseEvent("t1", evtAgentToolUse, "Bash", nil))
	resultBody, _ := json.Marshal(map[string]any{"id": "r1", "type": "agent.tool_result", "tool_use_id": "t1", "content": "done"})
	w.handleEvent(ctx, RawEvent{ID: "r1", Type: "agent.tool_result", Raw: resultBody, ProcessedAt: time.Now()})

	g.mu.Lock()
	defer g.mu.Unlock()
	foundCompleted := false
	for _, e := range g.executions {
		if e.Update.ExecutionStatus == "completed" {
			foundCompleted = true
		}
	}
	if !foundCompleted {
		t.Fatalf("expected a completed RecordExecution, got %+v", g.executions)
	}
}

func TestToolResultRecoversPendingCallAfterRestart(t *testing.T) {
	g := newFakeGateway()
	c := &fakeClient{}
	a := newFakeAudit()
	key := "t1"
	if err := a.Create(context.Background(), invocation.Invocation{
		InvocationID:   "inv_recovered",
		IdempotencyKey: &key,
		Tool:           "Bash",
		Status:         invocation.StatusExecuting,
	}); err != nil {
		t.Fatalf("seed audit: %v", err)
	}
	w := newTestWatcher(g, c, a)
	ctx := context.Background()

	resultBody, _ := json.Marshal(map[string]any{"id": "r1", "type": "agent.tool_result", "tool_use_id": "t1", "content": "done"})
	w.handleEvent(ctx, RawEvent{ID: "r1", Type: "agent.tool_result", Raw: resultBody, ProcessedAt: time.Now()})

	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.executions) != 1 {
		t.Fatalf("expected 1 recovered execution update, got %+v", g.executions)
	}
	if g.executions[0].ID != "inv_recovered" || g.executions[0].Update.ExecutionStatus != "completed" {
		t.Fatalf("unexpected recovered execution update: %+v", g.executions[0])
	}
}

func TestDuplicateToolUseUsesIdempotencyKey(t *testing.T) {
	g := newFakeGateway()
	c := &fakeClient{}
	w := newTestWatcher(g, c, newFakeAudit())
	ctx := context.Background()

	evt := toolUseEvent("t1", evtAgentToolUse, "Bash", nil)
	w.handleEvent(ctx, evt)
	w.handleEvent(ctx, evt) // replay after reconnect

	// Both submits carry the same idempotency key; the real service dedupes.
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, req := range g.submitted {
		if req.IdempotencyKey == nil || *req.IdempotencyKey != "t1" {
			t.Fatalf("expected idempotency key t1, got %v", req.IdempotencyKey)
		}
	}
}

func TestToolUseCachesAreBounded(t *testing.T) {
	w := newTestWatcher(nil, nil, nil)
	w.acct.cfg.RecentChatMessagesLimit = 5
	limit := w.acct.cfg.RecentChatMessagesLimit

	for i := 0; i < limit*4; i++ {
		id := fmt.Sprintf("tu_%d", i)
		w.recordToolUseContext(toolUse{EventID: id, ToolName: "bash", Kind: "builtin"})
		w.mu.Lock()
		if w.toolUseCustom == nil {
			w.toolUseCustom = make(map[string]bool)
		}
		w.toolUseCustom[id] = false
		w.mu.Unlock()
	}

	w.mu.Lock()
	if len(w.toolUseInfo) > limit {
		t.Fatalf("toolUseInfo grew to %d entries, want <= %d", len(w.toolUseInfo), limit)
	}
	if len(w.toolUseCustom) > limit {
		t.Fatalf("toolUseCustom grew to %d entries, want <= %d", len(w.toolUseCustom), limit)
	}
	if len(w.toolUseOrder) > limit {
		t.Fatalf("toolUseOrder grew to %d entries, want <= %d", len(w.toolUseOrder), limit)
	}
	// The most recent entries survive eviction.
	newest := fmt.Sprintf("tu_%d", limit*4-1)
	if _, ok := w.toolUseInfo[newest]; !ok {
		t.Fatalf("newest tool use %s evicted, want retained", newest)
	}
	w.mu.Unlock()

	// A result consumes its toolUseInfo entry immediately.
	w.recordToolResultContext(toolResult{ToolUseID: newest, Kind: "builtin"})
	w.mu.Lock()
	if _, ok := w.toolUseInfo[newest]; ok {
		t.Fatalf("toolUseInfo entry %s not deleted after its result was recorded", newest)
	}
	w.mu.Unlock()
}

// A managed agent's tool input keeps its numbers as written.
func TestParseToolUseKeepsExactNumbers(t *testing.T) {
	raw := json.RawMessage(`{"id":"tool_evt_1","type":"agent.tool_use","name":"transfer","input":{"to_account":9007199254740993}}`)
	tu, ok := parseToolUse(RawEvent{ID: "tool_evt_1", Type: evtAgentToolUse, Raw: raw})
	if !ok {
		t.Fatal("not a tool use")
	}
	if got, _ := json.Marshal(tu.Input); string(got) != `{"to_account":9007199254740993}` {
		t.Fatalf("input = %s", got)
	}
}
