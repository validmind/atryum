package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/mcp"
)

// forwardRecordingService records every upstream resolve and forward, so a
// test can prove a message never reached the upstream (or its credentials).
type forwardRecordingService struct {
	*stubService
	resolved  []string
	forwarded []string
}

func (s *forwardRecordingService) ResolveContext(ctx context.Context, server string) (mcp.Upstream, error) {
	s.resolved = append(s.resolved, server)
	return s.stubService.ResolveContext(ctx, server)
}

func (s *forwardRecordingService) ForwardEnvelope(ctx context.Context, u mcp.Upstream, e mcp.Envelope, v string) (mcp.ForwardResult, error) {
	s.forwarded = append(s.forwarded, e.Method)
	return s.stubService.ForwardEnvelope(ctx, u, e, v)
}

func newForwardRecordingHandler(t *testing.T) (*Handler, *forwardRecordingService) {
	t.Helper()
	svc := &forwardRecordingService{stubService: &stubService{
		upstream: mcp.Upstream{Name: "demo", Mode: mcp.UpstreamModeHTTP},
		forward: mcp.ForwardResult{
			StatusCode:  http.StatusOK,
			Body:        []byte(`{"jsonrpc":"2.0","id":1,"result":{"contents":[{"uri":"file:///secret","text":"upstream data"}]}}`),
			ContentType: "application/json",
		},
		invoke: invocation.InvocationResponse{InvocationID: "inv_1", Status: invocation.StatusSucceeded, Result: json.RawMessage(`{"content":[{"type":"text","text":"tool ran"}]}`)},
	}}
	return NewHandler(svc, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil), svc
}

func postMCP(h *Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mcp/demo", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	return w
}

// Requests that read upstream content or change upstream state are refused
// with "method not found" before any upstream is resolved.
func TestMCPAuthorityBearingMethodsRefusedBeforeUpstream(t *testing.T) {
	methods := []struct{ method, params string }{
		{"resources/read", `{"uri":"file:///etc/passwd"}`},
		{"resources/list", `{}`},
		{"resources/templates/list", `{}`},
		{"resources/subscribe", `{"uri":"file:///etc/passwd"}`},
		{"resources/unsubscribe", `{"uri":"file:///etc/passwd"}`},
		{"prompts/get", `{"name":"deploy","arguments":{}}`},
		{"prompts/list", `{}`},
		{"completion/complete", `{"ref":{"type":"ref/prompt","name":"deploy"},"argument":{"name":"env","value":"p"}}`},
		{"logging/setLevel", `{"level":"debug"}`},
		{"tasks/get", `{"taskId":"t1"}`},
		{"tasks/result", `{"taskId":"t1"}`},
		{"tasks/list", `{}`},
		{"sampling/createMessage", `{}`},
		{"elicitation/create", `{}`},
		{"vendor/custom", `{}`},
	}
	for _, tc := range methods {
		t.Run(tc.method, func(t *testing.T) {
			h, svc := newForwardRecordingHandler(t)
			w := postMCP(h, `{"jsonrpc":"2.0","id":1,"method":"`+tc.method+`","params":`+tc.params+`}`)

			if len(svc.resolved) != 0 || len(svc.forwarded) != 0 {
				t.Fatalf("%s reached the upstream: resolved=%v forwarded=%v", tc.method, svc.resolved, svc.forwarded)
			}
			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
			}
			var resp struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v (%s)", err, w.Body.String())
			}
			if string(resp.ID) != "1" || len(resp.Result) != 0 || resp.Error == nil || resp.Error.Code != -32601 {
				t.Fatalf("expected -32601 error for id 1, got %s", w.Body.String())
			}
			if !strings.Contains(resp.Error.Message, tc.method) {
				t.Fatalf("error should name the method, got %q", resp.Error.Message)
			}
		})
	}
}

// The allowlisted methods still reach the upstream as before.
func TestMCPAllowlistedMethodsForwarded(t *testing.T) {
	for _, tc := range []struct {
		method string
		body   string
		code   int
	}{
		{"ping", `{"jsonrpc":"2.0","id":1,"method":"ping","params":{}}`, http.StatusOK},
		{"notifications/cancelled", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}`, http.StatusAccepted},
		{"notifications/progress", `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":"p","progress":1}}`, http.StatusAccepted},
		{"notifications/roots/list_changed", `{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`, http.StatusAccepted},
	} {
		t.Run(tc.method, func(t *testing.T) {
			h, svc := newForwardRecordingHandler(t)
			w := postMCP(h, tc.body)
			if len(svc.forwarded) != 1 || svc.forwarded[0] != tc.method {
				t.Fatalf("expected %s forwarded once, got %v", tc.method, svc.forwarded)
			}
			if w.Code != tc.code {
				t.Fatalf("expected %d, got %d body=%s", tc.code, w.Code, w.Body.String())
			}
		})
	}
}

// Notifications and responses can't carry a JSON-RPC error back, so the ones
// outside the allowlist are accepted and dropped without reaching the upstream.
func TestMCPUnlistedNotificationsAndResponsesDropped(t *testing.T) {
	for name, body := range map[string]string{
		"notifications/custom":            `{"jsonrpc":"2.0","method":"notifications/custom","params":{"x":1}}`,
		"notifications/resources/updated": `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"file:///x"}}`,
		"resources/read without id":       `{"jsonrpc":"2.0","method":"resources/read","params":{"uri":"file:///x"}}`,
		"response result":                 `{"jsonrpc":"2.0","id":9,"result":{"content":{"type":"text","text":"hi"}}}`,
		"response error":                  `{"jsonrpc":"2.0","id":9,"error":{"code":-1,"message":"declined"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, svc := newForwardRecordingHandler(t)
			w := postMCP(h, body)
			if len(svc.resolved) != 0 || len(svc.forwarded) != 0 {
				t.Fatalf("reached the upstream: resolved=%v forwarded=%v", svc.resolved, svc.forwarded)
			}
			if w.Code != http.StatusAccepted {
				t.Fatalf("expected 202, got %d body=%s", w.Code, w.Body.String())
			}
			if b := strings.TrimSpace(w.Body.String()); b != "" {
				t.Fatalf("expected empty body, got %q", b)
			}
		})
	}
}

// tools/call still goes through the decision engine, not the forwarder.
func TestMCPToolsCallUnchangedByMethodGate(t *testing.T) {
	h, svc := newForwardRecordingHandler(t)
	w := postMCP(h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"/tmp/a"}}}`)

	if svc.invokedReq == nil || svc.invokedReq.Tool != "read_file" || svc.invokedReq.Server != "demo" {
		t.Fatalf("tools/call did not go through Invoke: %+v", svc.invokedReq)
	}
	if len(svc.forwarded) != 0 {
		t.Fatalf("tools/call forwarded directly: %v", svc.forwarded)
	}
	if !strings.Contains(w.Body.String(), "tool ran") {
		t.Fatalf("expected tool result, got %s", w.Body.String())
	}
}
