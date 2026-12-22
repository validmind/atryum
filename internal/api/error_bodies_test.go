package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// errStoreDown stands in for a store failure other than not-found; its text
// ("sql: connection is already closed") must never reach the caller.
var errStoreDown = fmt.Errorf("list plans: %w", sql.ErrConnDone)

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
	for _, leak := range []string{"sql:", "no rows", "connection is already closed", "list plans"} {
		if strings.Contains(body, leak) {
			t.Fatalf("response body leaks store detail %q: %s", leak, body)
		}
	}
}

// Agent-runtime and unauthenticated endpoints answer a store failure with a
// generic body: 404 for not-found, 500 otherwise. The detail is only logged.
func TestExternalEndpointsHideStoreErrors(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		body   string
		stub   func(*stubService)
		want   int
	}{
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
	stub := &stubService{planErr: errors.New("goal is required")}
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
