package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/validmind/atryum/internal/publicerr"
	"github.com/validmind/atryum/internal/store"
)

// errStoreDown stands in for a store failure other than not-found; its text
// ("sql: connection is already closed") must never reach the caller.
var errStoreDown = fmt.Errorf("list plans: %w", sql.ErrConnDone)

// driverErrors are store failures that carry no SQL state: what pgx returns
// when the connection to PostgreSQL drops or times out, and the store's own
// tenant guards. Their text names internal addresses and must stay in the log.
var driverErrors = []struct {
	name string
	err  error
}{
	{"connection reset", fmt.Errorf("insert invocation: failed to receive message: %w", &net.OpError{
		Op: "read", Net: "tcp",
		Source: &net.TCPAddr{IP: net.ParseIP("10.0.3.7"), Port: 51234},
		Addr:   &net.TCPAddr{IP: net.ParseIP("10.0.9.9"), Port: 5432},
		Err:    syscall.ECONNRESET,
	})},
	{"conn closed", fmt.Errorf("insert invocation: %w", errors.New("conn closed"))},
	{"timeout", fmt.Errorf("insert invocation: timeout: %w", context.DeadlineExceeded)},
	{"canceled", fmt.Errorf("insert invocation: %w", context.Canceled)},
	{"tenant mismatch", fmt.Errorf("insert invocation: %w: a transaction for tenant %q can't run a statement for tenant %q", store.ErrTenantMismatch, "a", "b")},
}

type erroringCallbackServerService struct {
	stubServerService
	err  error
	resp OAuthConnectStatusResponse
}

func (s erroringCallbackServerService) CompleteConnect(context.Context, string, string, string) (OAuthConnectStatusResponse, error) {
	return s.resp, s.err
}

func assertNoStoreDetail(t *testing.T, body string) {
	t.Helper()
	for _, leak := range []string{"sql:", "no rows", "connection is already closed", "list plans",
		"10.0.", "reset by peer", "conn closed", "deadline", "canceled", "tenant"} {
		if strings.Contains(body, leak) {
			t.Fatalf("response body leaks store detail %q: %s", leak, body)
		}
	}
}

type endpointCase struct {
	name   string
	method string
	path   string
	body   string
	stub   func(*stubService)
	want   int
}

// Agent-runtime and unauthenticated endpoints answer a store failure with a
// generic body: 404 for not-found, 500 otherwise. The detail is only logged.
func TestExternalEndpointsHideStoreErrors(t *testing.T) {
	cases := []endpointCase{
		{"plan events, unknown plan", http.MethodGet, "/api/v1/external/plans/plan_x/events", "", func(s *stubService) { s.planErr = sql.ErrNoRows }, http.StatusNotFound},
		{"plan poll, unknown plan", http.MethodGet, "/api/v1/external/plans/plan_x", "", func(s *stubService) { s.planErr = sql.ErrNoRows }, http.StatusNotFound},
		{"plan poll, store down", http.MethodGet, "/api/v1/external/plans/plan_x", "", func(s *stubService) { s.planErr = errStoreDown }, http.StatusInternalServerError},
		{"plan cancel, unknown plan", http.MethodPost, "/api/v1/external/plans/plan_x/cancel", "", func(s *stubService) { s.planErr = sql.ErrNoRows }, http.StatusNotFound},
		{"plan cancel, store down", http.MethodPost, "/api/v1/external/plans/plan_x/cancel", "", func(s *stubService) { s.planErr = errStoreDown }, http.StatusInternalServerError},
		{"plan submit, store down", http.MethodPost, "/api/v1/external/plans", `{"goal":"g","actions":[{"tool":"t"}]}`, func(s *stubService) { s.planErr = errStoreDown }, http.StatusInternalServerError},
		{"invocation poll, store down", http.MethodGet, "/api/v1/external/invocations/inv_x", "", func(s *stubService) { s.getErr = errStoreDown }, http.StatusInternalServerError},
		{"invocation poll, unknown", http.MethodGet, "/api/v1/external/invocations/inv_x", "", func(s *stubService) { s.getErr = sql.ErrNoRows }, http.StatusNotFound},
		{"execution report, store down", http.MethodPatch, "/api/v1/external/invocations/inv_x", `{"status":"succeeded"}`, func(s *stubService) { s.invErr = errStoreDown }, http.StatusInternalServerError},
		{"execution report, unknown", http.MethodPatch, "/api/v1/external/invocations/inv_x", `{"status":"succeeded"}`, func(s *stubService) { s.invErr = sql.ErrNoRows }, http.StatusNotFound},
		{"external submit, store down", http.MethodPost, "/api/v1/external/invocations", `{"server":"s","tool":"t"}`, func(s *stubService) { s.invErr = errStoreDown }, http.StatusInternalServerError},
		{"session create, store down", http.MethodPost, "/api/v1/external/sessions", `{}`, func(s *stubService) { s.invErr = errStoreDown }, http.StatusInternalServerError},
		{"invocation create, store down", http.MethodPost, "/api/v1/invocations", `{"server":"s","tool":"t"}`, func(s *stubService) { s.invErr = errStoreDown }, http.StatusInternalServerError},
	}
	// A dropped connection, a timeout or a tenant guard is a store failure
	// too, whichever endpoint meets it.
	for _, de := range driverErrors {
		cases = append(cases,
			endpointCase{"external submit, " + de.name, http.MethodPost, "/api/v1/external/invocations", `{"server":"s","tool":"t"}`, func(s *stubService) { s.invErr = de.err }, http.StatusInternalServerError},
			endpointCase{"invocation create, " + de.name, http.MethodPost, "/api/v1/invocations", `{"server":"s","tool":"t"}`, func(s *stubService) { s.invErr = de.err }, http.StatusInternalServerError},
			endpointCase{"plan submit, " + de.name, http.MethodPost, "/api/v1/external/plans", `{"goal":"g","actions":[{"tool":"t"}]}`, func(s *stubService) { s.planErr = de.err }, http.StatusInternalServerError},
			endpointCase{"execution report, " + de.name, http.MethodPatch, "/api/v1/external/invocations/inv_x", `{"status":"succeeded"}`, func(s *stubService) { s.invErr = de.err }, http.StatusInternalServerError},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubService{plan: newPlanStub()}
			tc.stub(stub)
			h := NewHandler(stub, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
			var body *strings.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			} else {
				body = strings.NewReader("")
			}
			req := httptest.NewRequest(tc.method, tc.path, body)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.Routes().ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("%s %s = %d, want %d (body %s)", tc.method, tc.path, w.Code, tc.want, w.Body.String())
			}
			assertNoStoreDetail(t, w.Body.String())
		})
	}
}

// A validation error is the agent's to fix, so its text still reaches it.
func TestExternalEndpointsKeepValidationMessages(t *testing.T) {
	stub := &stubService{planErr: publicerr.New("goal is required")}
	h := NewHandler(stub, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/external/plans", strings.NewReader(`{"actions":[{"tool":"t"}]}`)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "goal is required") {
		t.Fatalf("validation error = %d %s, want 400 with its message", w.Code, w.Body.String())
	}
}

// MCP tool calls answer a store failure with a generic JSON-RPC error.
func TestMCPToolCallHidesStoreErrors(t *testing.T) {
	for _, call := range []string{
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"demo_tool","arguments":{"a":1}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/list"}`,
	} {
		stub := &stubService{invErr: errStoreDown, listErr: errStoreDown}
		h := NewHandler(stub, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/demo", strings.NewReader(call))
		req.Header.Set("Content-Type", "application/json")
		h.Routes().ServeHTTP(w, req)
		var resp struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error == nil {
			t.Fatalf("%s: want a JSON-RPC error, got %d %s", call, w.Code, w.Body.String())
		}
		assertNoStoreDetail(t, w.Body.String())
	}
}

// The upstream OAuth callback is reachable without credentials: an unknown
// state or a store failure gets a generic page.
func TestOAuthCallbackHidesStoreErrors(t *testing.T) {
	failed := "load server \"demo\": sql: no rows in result set"
	cases := []struct {
		name string
		svc  erroringCallbackServerService
		want int
	}{
		{"unknown state", erroringCallbackServerService{err: sql.ErrNoRows}, http.StatusNotFound},
		{"store down", erroringCallbackServerService{err: errStoreDown}, http.StatusInternalServerError},
		{"connect failed", erroringCallbackServerService{resp: OAuthConnectStatusResponse{Status: "failed", Message: &failed}}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHandler(&stubService{}, tc.svc, nil, nil, nil, nil, nil, nil, nil, nil)
			w := httptest.NewRecorder()
			h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, upstreamMCPOAuthCallbackPath+"?state=s&code=c", nil))
			if w.Code != tc.want {
				t.Fatalf("callback = %d, want %d (body %s)", w.Code, tc.want, w.Body.String())
			}
			assertNoStoreDetail(t, w.Body.String())
		})
	}
}

// A tool call that meets a dropped database connection gets the generic
// JSON-RPC error too.
func TestMCPToolCallHidesDriverErrors(t *testing.T) {
	for _, de := range driverErrors {
		t.Run(de.name, func(t *testing.T) {
			h := NewHandler(&stubService{invErr: de.err}, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/mcp/demo", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"demo_tool","arguments":{"a":1}}}`))
			req.Header.Set("Content-Type", "application/json")
			h.Routes().ServeHTTP(w, req)
			if !strings.Contains(w.Body.String(), publicInternalMessage) {
				t.Fatalf("tools/call = %s, want %q", w.Body.String(), publicInternalMessage)
			}
			assertNoStoreDetail(t, w.Body.String())
		})
	}
}

// An upstream MCP server that can't be reached is not the agent's to see:
// the error names the upstream's address, so the agent gets a generic
// JSON-RPC error and the detail is logged.
func TestMCPToolCallHidesUpstreamErrors(t *testing.T) {
	upstream := fmt.Errorf("call tool: %w", &url.Error{Op: "Post", URL: "https://mcp.example.com/mcp", Err: &net.OpError{
		Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED,
	}})
	h := NewHandler(&stubService{invErr: upstream}, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp/demo", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"demo_tool","arguments":{"a":1}}}`))
	req.Header.Set("Content-Type", "application/json")
	h.Routes().ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "mcp.example.com") || !strings.Contains(w.Body.String(), publicInternalMessage) {
		t.Fatalf("tools/call = %s, want %q without the upstream error", w.Body.String(), publicInternalMessage)
	}
}
