package atryum

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/api"
	"github.com/validmind/atryum/internal/config"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/store"
)

// eventHookEndpoints are the agent-facing requests that create an invocation,
// so a WithEventHook function can refuse them: the harness hook's submit, the
// direct invocation, and an MCP tools/call.
var eventHookEndpoints = []struct {
	name, path, body string
	generic          string // what the agent gets for an unmarked error
}{
	{"submit", "/api/v1/external/invocations", `{"tool":"Bash","input":{"command":"ls"}}`, "bad request"},
	{"invoke", "/api/v1/invocations", `{"server":"demo","tool":"t"}`, "bad request"},
	{"mcp tools/call", "/mcp/demo", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{}}}`, "internal error"},
}

// agentErrorFromHook serves req on a real service and SQLite store whose
// event hook returns hookErr, and returns the error message the agent got
// and what Atryum logged.
func agentErrorFromHook(t *testing.T, hookErr error, path, body string) (msg, raw, logged string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "hook.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := store.InitDBWithDialect(db, store.DialectSQLite); err != nil {
		t.Fatal(err)
	}
	resolver := mcp.NewResolver(nil, config.Config{Upstreams: []config.UpstreamConfig{
		{Name: "demo", Mode: "http", BaseURL: "https://mcp.example.com/mcp", Enabled: true},
	}})
	svc := invocation.NewService(store.NewInvocationRepoWithDialect(db, store.DialectSQLite),
		store.NewEventRepoWithDialect(db, store.DialectSQLite), resolver, mcp.NewHTTPClient(), nil, 5*time.Second, nil, nil, nil, nil)
	svc.SetTx(func(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
		return store.InTx(ctx, db, fn)
	})
	var o options
	WithEventHook(func(context.Context, *sql.Tx, Change) error { return hookErr })(&o)
	svc.SetEventHook(o.eventHook)

	var logs bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	api.NewHandler(svc, nil, nil, nil, nil, nil, nil, nil, nil, nil).Routes().ServeHTTP(w, req)
	raw = w.Body.String()
	// A REST error body and a JSON-RPC error both carry error.message.
	var resp struct {
		Error struct{ Message string } `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response %d %s: %v", w.Code, raw, err)
	}
	msg = resp.Error.Message
	return msg, raw, logs.String()
}

// An event hook that refuses a call with a PublicError, even wrapped, tells
// the agent exactly its message.
func TestEventHookPublicErrorReachesTheAgent(t *testing.T) {
	const reason = "blocked: the lease on this resource has expired"
	for _, hookErr := range []error{PublicError(reason), fmt.Errorf("lease check: %w", PublicError(reason))} {
		for _, e := range eventHookEndpoints {
			t.Run(e.name+"/"+hookErr.Error(), func(t *testing.T) {
				if msg, raw, _ := agentErrorFromHook(t, hookErr, e.path, e.body); msg != reason {
					t.Fatalf("agent got %q, want %q (body %s)", msg, reason, raw)
				}
			})
		}
	}
}

// Any other error from an event hook reaches the agent as a generic message;
// its text stays in the log.
func TestEventHookPlainErrorIsGeneric(t *testing.T) {
	const detail = "lease store at 10.0.9.9:6379: connection refused"
	for _, e := range eventHookEndpoints {
		t.Run(e.name, func(t *testing.T) {
			msg, raw, logged := agentErrorFromHook(t, errors.New(detail), e.path, e.body)
			if msg != e.generic || strings.Contains(raw, "10.0.9.9") {
				t.Fatalf("agent got %q, want %q (body %s)", msg, e.generic, raw)
			}
			if !strings.Contains(logged, detail) {
				t.Fatalf("log should keep the hook's error, got %q", logged)
			}
		})
	}
}
