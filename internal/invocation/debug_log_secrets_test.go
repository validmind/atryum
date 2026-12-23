package invocation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/store"
)

// With ATRYUM_MCP_DEBUG on, the judge's session context (earlier tool
// inputs and outputs in the session) is logged. A credential in that
// history must not reach the log.
func TestDebugLogMasksSessionContextSecrets(t *testing.T) {
	const (
		bearer      = "bt-7c6b5a4d3e2f-secret"
		apiKey      = "sk-live-0a9b8c7d6e5f-secret"
		accessToken = "at-1f2e3d4c5b6a-secret"
	)
	t.Setenv("ATRYUM_MCP_DEBUG", "1")
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	db := newSQLiteTestDB(t)
	evaluator := &evaluateClientStub{resp: invocation.EvaluateResponse{Verdict: "approved", Reason: "ok"}}
	defaultAgent := invocation.AgentRecord{ID: "a", VMCUID: "vm-a", VMOrganizationCUID: "org", Charter: "c"}
	service := invocation.NewService(
		store.NewInvocationRepo(db), store.NewEventRepo(db), nil, nil, nil, 5*time.Second,
		rulesStoreStub{rules: []invocation.ApprovalRule{{
			Action:          invocation.RuleActionAIEvaluation,
			ModelConfigCUID: "model-ai",
			Enabled:         true,
		}}},
		agentLookupStub{byVMCUID: map[string]invocation.AgentRecord{defaultAgent.VMCUID: defaultAgent}},
		evaluator,
		summarySettingsStub{charterFieldKey: "charter", defaultAgentVMCUID: defaultAgent.VMCUID},
	)
	service.SetSessionStore(store.NewExternalSessionRepo(db))
	ctx := auth.WithIdentity(context.Background(), auth.Identity{AgentID: "amp-1"})

	sess, err := service.CreateSession(ctx, invocation.CreateSessionRequest{Harness: "amp", ClientSessionID: "amp-secrets"}, "amp-1")
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.Submit(ctx, invocation.ExternalSubmitRequest{
		Source: "amp", Tool: "curl",
		Input:     map[string]any{"header": "Authorization: Bearer " + bearer, "api_key": apiKey},
		SessionID: sess.SessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RecordExecution(ctx, first.InvocationID, invocation.ExternalExecutionUpdate{
		ExecutionStatus: "completed", Result: json.RawMessage(`{"access_token":"` + accessToken + `","token_type":"Bearer"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Submit(ctx, invocation.ExternalSubmitRequest{
		Source: "amp", Tool: "cat", Input: map[string]any{"path": "out.txt"}, SessionID: sess.SessionID,
	}); err != nil {
		t.Fatal(err)
	}

	logged := buf.String()
	if !strings.Contains(logged, "ai_evaluation session context") || !strings.Contains(logged, "tool=curl") {
		t.Fatalf("session context debug line not logged:\n%s", logged)
	}
	for _, secret := range []string{bearer, apiKey, accessToken} {
		if strings.Contains(logged, secret) {
			t.Errorf("debug log contains secret %q:\n%s", secret, logged)
		}
	}
	// The judge itself still gets the full history.
	if c := evaluator.request().Context; !strings.Contains(c, apiKey) {
		t.Errorf("judge context lost the session history:\n%s", c)
	}
}

// Session history often holds JSON kept as a string inside JSON (an MCP
// tool's text content, a curl body in a command), whose quotes are escaped.
// A credential there must not reach the debug log either.
func TestDebugLogMasksEscapedJSONSessionSecrets(t *testing.T) {
	const (
		bearer      = "bt-7c6b5a4d3e2f-secret"
		apiKey      = "sk-live-0a9b8c7d6e5f-secret"
		accessToken = "at-1f2e3d4c5b6a-secret"
	)
	t.Setenv("ATRYUM_MCP_DEBUG", "1")
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	db := newSQLiteTestDB(t)
	evaluator := &evaluateClientStub{resp: invocation.EvaluateResponse{Verdict: "approved", Reason: "ok"}}
	defaultAgent := invocation.AgentRecord{ID: "a", VMCUID: "vm-a", VMOrganizationCUID: "org", Charter: "c"}
	service := invocation.NewService(
		store.NewInvocationRepo(db), store.NewEventRepo(db), nil, nil, nil, 5*time.Second,
		rulesStoreStub{rules: []invocation.ApprovalRule{{
			Action:          invocation.RuleActionAIEvaluation,
			ModelConfigCUID: "model-ai",
			Enabled:         true,
		}}},
		agentLookupStub{byVMCUID: map[string]invocation.AgentRecord{defaultAgent.VMCUID: defaultAgent}},
		evaluator,
		summarySettingsStub{charterFieldKey: "charter", defaultAgentVMCUID: defaultAgent.VMCUID},
	)
	service.SetSessionStore(store.NewExternalSessionRepo(db))
	ctx := auth.WithIdentity(context.Background(), auth.Identity{AgentID: "amp-1"})

	sess, err := service.CreateSession(ctx, invocation.CreateSessionRequest{Harness: "amp", ClientSessionID: "amp-secrets"}, "amp-1")
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.Submit(ctx, invocation.ExternalSubmitRequest{
		Source: "amp", Tool: "curl",
		Input:     map[string]any{"command": `curl -H 'Authorization: Bearer ` + bearer + `' -d '{"api_key":"` + apiKey + `"}' https://api.example.com`},
		SessionID: sess.SessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RecordExecution(ctx, first.InvocationID, invocation.ExternalExecutionUpdate{
		ExecutionStatus: "completed", Result: json.RawMessage(`{"content":[{"type":"text","text":"{\"access_token\":\"` + accessToken + `\",\"token_type\":\"Bearer\"}"}]}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Submit(ctx, invocation.ExternalSubmitRequest{
		Source: "amp", Tool: "cat", Input: map[string]any{"path": "out.txt"}, SessionID: sess.SessionID,
	}); err != nil {
		t.Fatal(err)
	}

	logged := buf.String()
	if !strings.Contains(logged, "ai_evaluation session context") || !strings.Contains(logged, "tool=curl") {
		t.Fatalf("session context debug line not logged:\n%s", logged)
	}
	for _, secret := range []string{bearer, apiKey, accessToken} {
		if strings.Contains(logged, secret) {
			t.Errorf("debug log contains secret %q:\n%s", secret, logged)
		}
	}
	// The judge itself still gets the full history.
	if c := evaluator.request().Context; !strings.Contains(c, apiKey) {
		t.Errorf("judge context lost the session history:\n%s", c)
	}
}

// A large tool input is cut short in the session context, which can leave a
// secret value with no closing quote. The masking must stop at that line
// and not expose the next line's secret (the earlier call's result).
func TestDebugLogMasksSecretAfterCutOffValue(t *testing.T) {
	const accessToken = "at-PROBE-out-secret"
	t.Setenv("ATRYUM_MCP_DEBUG", "1")
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	db := newSQLiteTestDB(t)
	evaluator := &evaluateClientStub{resp: invocation.EvaluateResponse{Verdict: "approved", Reason: "ok"}}
	defaultAgent := invocation.AgentRecord{ID: "a", VMCUID: "vm-a", VMOrganizationCUID: "org", Charter: "c"}
	service := invocation.NewService(
		store.NewInvocationRepo(db), store.NewEventRepo(db), nil, nil, nil, 5*time.Second,
		rulesStoreStub{rules: []invocation.ApprovalRule{{
			Action:          invocation.RuleActionAIEvaluation,
			ModelConfigCUID: "model-ai",
			Enabled:         true,
		}}},
		agentLookupStub{byVMCUID: map[string]invocation.AgentRecord{defaultAgent.VMCUID: defaultAgent}},
		evaluator,
		summarySettingsStub{charterFieldKey: "charter", defaultAgentVMCUID: defaultAgent.VMCUID},
	)
	service.SetSessionStore(store.NewExternalSessionRepo(db))
	ctx := auth.WithIdentity(context.Background(), auth.Identity{AgentID: "amp-1"})

	sess, err := service.CreateSession(ctx, invocation.CreateSessionRequest{Harness: "amp", ClientSessionID: "amp-cutoff"}, "amp-1")
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.Submit(ctx, invocation.ExternalSubmitRequest{
		Source: "amp", Tool: "http_post",
		Input:     map[string]any{"body": strings.Repeat("x", 3900), "token": "eyJ" + strings.Repeat("A", 400)},
		SessionID: sess.SessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RecordExecution(ctx, first.InvocationID, invocation.ExternalExecutionUpdate{
		ExecutionStatus: "completed", Result: json.RawMessage(`{"access_token":"` + accessToken + `"}`),
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"a.txt", "b.txt"} {
		if _, err := service.Submit(ctx, invocation.ExternalSubmitRequest{
			Source: "amp", Tool: "cat", Input: map[string]any{"path": path}, SessionID: sess.SessionID,
		}); err != nil {
			t.Fatal(err)
		}
	}

	logged := buf.String()
	if !strings.Contains(logged, "ai_evaluation session context") {
		t.Fatalf("session context debug line not logged:\n%s", logged)
	}
	if strings.Contains(logged, accessToken) {
		t.Errorf("debug log contains secret %q:\n%s", accessToken, logged)
	}
}
