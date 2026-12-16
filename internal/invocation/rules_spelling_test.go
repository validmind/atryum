package invocation_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/config"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/invocation/policy"
	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/store"
)

// An auto_deny rule on a tool name denies a call that spells the name
// differently (case, full-width forms) instead of letting it reach a later
// auto_approve rule, through the real proxy path. An allowed call reaches the
// upstream with the name exactly as the agent sent it.
func TestInvokeDeniesToolNameSpellings(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Params.Name != "" {
			mu.Lock()
			seen = append(seen, body.Params.Name)
			mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}}})
	}))
	defer upstream.Close()

	db := newSQLiteTestDB(t)
	cfg := config.Config{
		Defaults:  config.DefaultsConfig{RequestTimeoutSeconds: 5},
		Upstreams: []config.UpstreamConfig{{Name: "demo", Mode: "http", BaseURL: upstream.URL, Enabled: true, TimeoutSeconds: 5}},
	}
	resolver := mcp.NewResolver(store.NewServerRepo(db), cfg)
	if err := resolver.BootstrapIfEmpty(context.Background()); err != nil {
		t.Fatal(err)
	}
	rules := []invocation.ApprovalRule{
		{ID: "rule_no_delete", Action: invocation.RuleActionAutoDeny, ServerPatterns: []string{"*"}, ToolPatterns: []string{"delete_file"}, Enabled: true},
		{ID: "rule_rest", Action: invocation.RuleActionAutoApprove, ServerPatterns: []string{"*"}, ToolPatterns: []string{"*"}, Enabled: true},
	}
	for _, r := range rules {
		if err := store.NewRulesRepo(db).Create(context.Background(), store.Rule{
			ID: r.ID, Action: r.Action, ServerPatterns: r.ServerPatterns, ToolPatterns: r.ToolPatterns, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	svc := invocation.NewService(
		store.NewInvocationRepo(db), store.NewEventRepo(db), resolver,
		mcp.NewHTTPClient(), policy.AlwaysApproveProvider{},
		5*time.Second, stubRulesStore{rules: rules}, nil, nil, nil,
	)

	for _, tc := range []struct {
		tool string
		want invocation.Status
	}{
		{"delete_file", invocation.StatusDenied},
		{"DELETE_FILE", invocation.StatusDenied},
		{"Delete_File", invocation.StatusDenied},
		{"ｄｅｌｅｔｅ＿ｆｉｌｅ", invocation.StatusDenied},
		{"Read_File", invocation.StatusSucceeded},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			resp, err := svc.Invoke(context.Background(), invocation.CreateInvocationRequest{Server: "demo", Tool: tc.tool, Input: map[string]any{"path": "/x"}})
			if err != nil {
				t.Fatalf("Invoke: %v", err)
			}
			if resp.Status != tc.want {
				t.Fatalf("Invoke(%q) = %s, want %s", tc.tool, resp.Status, tc.want)
			}
			got, err := svc.Get(context.Background(), resp.InvocationID)
			if err != nil {
				t.Fatal(err)
			}
			if got.ToolName != tc.tool {
				t.Errorf("recorded tool %q, want the name as sent %q", got.ToolName, tc.tool)
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "Read_File" {
		t.Errorf("upstream saw %q, want only the allowed call, named as sent: [Read_File]", seen)
	}
}

// newSpellingService is a service over one "github" upstream with rules and a
// default policy, for the respelled-name tests below.
func newSpellingService(t *testing.T, rules []invocation.ApprovalRule, fallback policy.Provider) *invocation.Service {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}}})
	}))
	t.Cleanup(upstream.Close)
	db := newSQLiteTestDB(t)
	resolver := mcp.NewResolver(store.NewServerRepo(db), config.Config{
		Defaults:  config.DefaultsConfig{RequestTimeoutSeconds: 5},
		Upstreams: []config.UpstreamConfig{{Name: "github", Mode: "http", BaseURL: upstream.URL, Enabled: true, TimeoutSeconds: 5}},
	})
	if err := resolver.BootstrapIfEmpty(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if err := store.NewRulesRepo(db).Create(context.Background(), store.Rule{
			ID: r.ID, Action: r.Action, ServerPatterns: r.ServerPatterns, ToolPatterns: r.ToolPatterns, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return invocation.NewService(
		store.NewInvocationRepo(db), store.NewEventRepo(db), resolver,
		mcp.NewHTTPClient(), fallback, 5*time.Second, stubRulesStore{rules: rules}, nil, nil, nil,
	)
}

// In the recommended layout (hold a tool for a person, approve the rest of a
// server, deny everything else), a respelled name is held for a person, not
// auto-approved by the server rule.
func TestInvokeHoldsRespelledNameInRecommendedLayout(t *testing.T) {
	svc := newSpellingService(t, []invocation.ApprovalRule{
		{ID: "rule_hold_delete", Action: invocation.RuleActionHumanApproval, ToolPatterns: []string{"delete_file"}, Enabled: true},
		{ID: "rule_github", Action: invocation.RuleActionAutoApprove, ServerPatterns: []string{"github"}, Enabled: true},
		{ID: "rule_deny_rest", Action: invocation.RuleActionAutoDeny, ServerPatterns: []string{"*"}, ToolPatterns: []string{"*"}, Enabled: true},
	}, policy.AlwaysApproveProvider{})
	// Held calls wait for a person: deny it once it shows up pending. A call
	// auto-approved instead returns before this finds anything pending.
	go denyNextInvocation(t, svc, 100*time.Millisecond)
	resp, err := svc.Invoke(context.Background(), invocation.CreateInvocationRequest{Server: "github", Tool: "DELETE_FILE", Input: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != invocation.StatusDenied || resp.Approval == nil || resp.Approval.Status == "auto_approved" || resp.Approval.Status == "auto_denied" {
		t.Fatalf("Invoke(DELETE_FILE) = %s %+v, want held for a person (then denied by them)", resp.Status, resp.Approval)
	}
}

// A respelled name that only a human_approval rule matches is still denied
// by a denying default policy, as the name no rule matches would be.
func TestInvokeRespelledNameKeepsDenyingDefaultPolicy(t *testing.T) {
	svc := newSpellingService(t, []invocation.ApprovalRule{
		{ID: "rule_hold_delete", Action: invocation.RuleActionHumanApproval, ToolPatterns: []string{"delete_file"}, Enabled: true},
	}, policy.AlwaysDenyProvider{})
	go denyNextInvocation(t, svc, 100*time.Millisecond) // only finds something if the call is wrongly held
	resp, err := svc.Invoke(context.Background(), invocation.CreateInvocationRequest{Server: "github", Tool: "DELETE_FILE", Input: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != invocation.StatusDenied || resp.Approval == nil || resp.Approval.Status != "auto_denied" {
		t.Fatalf("Invoke(DELETE_FILE) = %s %+v, want auto_denied by the default policy", resp.Status, resp.Approval)
	}
}
