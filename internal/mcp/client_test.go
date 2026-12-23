package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/config"
)

type fakeServerStore struct {
	upstreams []Upstream
}

func (s fakeServerStore) GetServer(_ context.Context, name string) (Upstream, error) {
	for _, upstream := range s.upstreams {
		if upstream.Name == name && upstream.Enabled {
			return upstream, nil
		}
	}
	return Upstream{}, sql.ErrNoRows
}

func (s fakeServerStore) GetServerByEndpointSlug(_ context.Context, slug string) (Upstream, error) {
	for _, upstream := range s.upstreams {
		endpointSlug := upstream.EndpointSlug
		if endpointSlug == "" {
			endpointSlug = EndpointSlug(upstream.Name)
		}
		if endpointSlug == slug && upstream.Enabled {
			return upstream, nil
		}
	}
	return Upstream{}, sql.ErrNoRows
}

func (s fakeServerStore) ListServers(_ context.Context, filter ServerFilter) ([]Upstream, int, error) {
	var out []Upstream
	for _, upstream := range s.upstreams {
		if filter.Enabled != nil && upstream.Enabled != *filter.Enabled {
			continue
		}
		out = append(out, upstream)
	}
	return out, len(out), nil
}

func (s fakeServerStore) CountServers(context.Context) (int, error) {
	return len(s.upstreams), nil
}

func (s fakeServerStore) CreateServer(context.Context, Upstream) error {
	return nil
}

func (s fakeServerStore) CreateServersIfEmpty(context.Context, []Upstream) error {
	return nil
}

func TestEndpointSlug(t *testing.T) {
	tests := map[string]string{
		"Slack Local":    "slack-local",
		"  GitHub MCP  ": "github-mcp",
		"Foo_Bar.v1~dev": "foo_bar.v1~dev",
		"!!!":            "",
		".":              "",
		"...":            "",
	}
	for input, want := range tests {
		if got := EndpointSlug(input); got != want {
			t.Fatalf("EndpointSlug(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestResolverResolvesServerByEndpointSlug(t *testing.T) {
	resolver := NewResolver(fakeServerStore{upstreams: []Upstream{{
		Name:         "Slack Local",
		EndpointSlug: "slack-local-2",
		Mode:         UpstreamModeHTTP,
		BaseURL:      "https://mcp.slack.test",
		Enabled:      true,
	}}}, config.Config{})

	upstream, err := resolver.ResolveContext(context.Background(), "slack-local-2")
	if err != nil {
		t.Fatalf("ResolveContext: %v", err)
	}
	if upstream.Name != "Slack Local" {
		t.Fatalf("resolved name = %q, want Slack Local", upstream.Name)
	}
}

func TestConnectionDebugLogsHTTPProbeWithoutSecrets(t *testing.T) {
	var logs bytes.Buffer
	prevWriter := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	}()

	const targetURL = "https://shortcut.example/mcp"
	client := NewHTTPClient()
	client.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"token expired"}}`)),
			Request:    r,
		}, nil
	})}
	client.debug = true
	result := client.TestConnection(context.Background(), Upstream{
		Name:        "shortcut",
		Mode:        UpstreamModeHTTP,
		BaseURL:     targetURL,
		AuthToken:   "secret-token",
		AuthHeaders: []AuthHeader{{Name: "X-Api-Key", Value: "super-secret"}},
		Enabled:     true,
	})

	if result.Ok {
		t.Fatalf("expected failed auth probe")
	}
	got := logs.String()
	for _, want := range []string{
		"connection test start server=shortcut",
		"target=" + targetURL,
		"auth=has_bearer=true auth_headers=X-Api-Key",
		"connection test http initialize server=shortcut",
		"connection test http response server=shortcut status=401",
		"connection test result server=shortcut",
		"message=\"upstream initialize using MCP 2025-11-25 failed: http 401: token expired\"",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected logs to contain %q, got:\n%s", want, got)
		}
	}
	for _, secret := range []string{"secret-token", "super-secret"} {
		if strings.Contains(got, secret) {
			t.Fatalf("expected logs to redact %q, got:\n%s", secret, got)
		}
	}
}

func TestRefreshOAuthTokenSendsRefreshGrant(t *testing.T) {
	var form url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s, want POST", r.Method)
		}
		if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			t.Fatalf("content-type = %q", got)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		form = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"access-new","refresh_token":"refresh-new","token_type":"Bearer","scope":"openid","expires_in":3600}`))
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	token, err := client.RefreshOAuthToken(context.Background(), Upstream{
		Name:              "shortcut",
		BaseURL:           server.URL + "/mcp",
		OAuthTokenURL:     server.URL,
		OAuthClientID:     "client-id",
		OAuthClientSecret: "client-secret",
	}, "refresh-old")
	if err != nil {
		t.Fatalf("RefreshOAuthToken: %v", err)
	}
	if token.AccessToken != "access-new" || token.RefreshToken != "refresh-new" {
		t.Fatalf("unexpected token: %#v", token)
	}
	if token.ExpiresAt == nil {
		t.Fatal("expected expires_at to be set")
	}
	want := map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": "refresh-old",
		"client_id":     "client-id",
		"client_secret": "client-secret",
	}
	for key, value := range want {
		if got := form.Get(key); got != value {
			t.Fatalf("form[%s] = %q, want %q; form=%v", key, got, value, form)
		}
	}
}

func TestListToolsRetriesInitializeWithCompatibleProtocol(t *testing.T) {
	var protocols []string
	var sawToolsListSession bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			protocol := r.Header.Get("MCP-Protocol-Version")
			protocols = append(protocols, protocol)
			if protocol == MCPProtocolVersion2025 {
				writeTestRPC(w, req.ID, nil, map[string]any{"code": -32602, "message": "unsupported protocol version"})
				return
			}
			if protocol != MCPProtocolVersion2025_03_26 {
				writeTestRPC(w, req.ID, nil, map[string]any{"code": -32602, "message": "unsupported protocol version"})
				return
			}
			w.Header().Set("Mcp-Session-Id", "sid-1")
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": protocol, "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			if got := r.Header.Get("Mcp-Session-Id"); got != "sid-1" {
				t.Fatalf("initialized notification missing session id: %q", got)
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if got := r.Header.Get("Mcp-Session-Id"); got == "sid-1" {
				sawToolsListSession = true
			}
			if got := r.Header.Get("MCP-Protocol-Version"); got != MCPProtocolVersion2025_03_26 {
				t.Fatalf("tools/list used protocol %q, want %q", got, MCPProtocolVersion2025_03_26)
			}
			writeTestRPC(w, req.ID, map[string]any{"tools": []map[string]any{{"name": "stories.search"}}}, nil)
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	tools, err := client.ListTools(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL})
	if err != nil {
		t.Fatalf("ListTools returned error: %v; protocols=%#v", err, protocols)
	}
	if len(tools) != 1 || tools[0].Name != "stories.search" {
		t.Fatalf("unexpected tools: %#v", tools)
	}
	if !sawToolsListSession {
		t.Fatal("tools/list did not include the negotiated session id")
	}
	if len(protocols) != 3 {
		t.Fatalf("expected three initialize attempts, got %d: %#v", len(protocols), protocols)
	}
	if protocols[0] != MCPProtocolVersion2025 || protocols[1] != MCPProtocolVersion2025_06_18 || protocols[2] != MCPProtocolVersion2025_03_26 {
		t.Fatalf("unexpected protocol fallback order: %#v", protocols)
	}
}

func TestListToolsDecodesSSEResponseAfterMissingSessionReinitialize(t *testing.T) {
	var toolsListCount int
	var sessions []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			sessionID := "sid-1"
			if len(sessions) > 0 {
				sessionID = "sid-2"
			}
			sessions = append(sessions, sessionID)
			w.Header().Set("Mcp-Session-Id", sessionID)
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": r.Header.Get("MCP-Protocol-Version"), "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			toolsListCount++
			if toolsListCount == 1 {
				writeTestRPC(w, req.ID, nil, map[string]any{"code": -32000, "message": "No session ID provided for non-initialization request"})
				return
			}
			if got := r.Header.Get("Mcp-Session-Id"); got != "sid-2" {
				t.Fatalf("retry tools/list used session %q, want sid-2", got)
			}
			writeTestRPCSSE(w, req.ID, map[string]any{"tools": []map[string]any{{"name": "stories.search"}}}, nil)
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	tools, err := client.ListTools(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL})
	if err != nil {
		t.Fatalf("ListTools returned error: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "stories.search" {
		t.Fatalf("unexpected tools: %#v", tools)
	}
	if toolsListCount != 2 {
		t.Fatalf("tools/list count = %d, want 2", toolsListCount)
	}
	if len(sessions) != 2 {
		t.Fatalf("initialize sessions = %#v, want two sessions", sessions)
	}
}

func TestInitializeDecodesSSEResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sid-sse")
			writeTestRPCSSE(w, req.ID, map[string]any{"protocolVersion": r.Header.Get("MCP-Protocol-Version"), "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			if got := r.Header.Get("Mcp-Session-Id"); got != "sid-sse" {
				t.Fatalf("initialized notification missing session id: %q", got)
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if got := r.Header.Get("Mcp-Session-Id"); got != "sid-sse" {
				t.Fatalf("tools/list missing session id: %q", got)
			}
			writeTestRPC(w, req.ID, map[string]any{"tools": []map[string]any{{"name": "stories.search"}}}, nil)
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	tools, err := client.ListTools(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL})
	if err != nil {
		t.Fatalf("ListTools returned error: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "stories.search" {
		t.Fatalf("unexpected tools: %#v", tools)
	}
}

func TestInitializeSSEHTTPErrorReportsRPCMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Method != "initialize" {
			t.Fatalf("unexpected method %q", req.Method)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusUnauthorized)
		writeTestRPCSSE(w, req.ID, nil, map[string]any{"code": -32000, "message": "unauthorized"})
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	result := client.TestConnection(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL, Enabled: true})
	if result.Ok {
		t.Fatalf("expected failed connection test")
	}
	if !strings.Contains(result.Message, "unauthorized") {
		t.Fatalf("expected clean upstream error message, got %q", result.Message)
	}
	if strings.Contains(result.Message, "data:") {
		t.Fatalf("expected SSE framing to be hidden, got %q", result.Message)
	}
}

func TestInitializeSSEHTTPErrorReportsNullIDRPCMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Method != "initialize" {
			t.Fatalf("unexpected method %q", req.Method)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusBadRequest)
		writeTestRPCSSE(w, json.RawMessage("null"), nil, map[string]any{"code": -32700, "message": "parse error"})
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	result := client.TestConnection(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL, Enabled: true})
	if result.Ok {
		t.Fatalf("expected failed connection test")
	}
	if !strings.Contains(result.Message, "parse error") {
		t.Fatalf("expected clean upstream error message, got %q", result.Message)
	}
	if strings.Contains(result.Message, "data:") {
		t.Fatalf("expected SSE framing to be hidden, got %q", result.Message)
	}
}

func TestListToolsAcceptsStringIDInSSEResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sid-string-id")
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": r.Header.Get("MCP-Protocol-Version"), "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeTestRPCSSE(w, json.RawMessage(`"1"`), map[string]any{"tools": []map[string]any{{"name": "stories.string_id"}}}, nil)
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	tools, err := client.ListTools(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL})
	if err != nil {
		t.Fatalf("ListTools returned error: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "stories.string_id" {
		t.Fatalf("unexpected tools: %#v", tools)
	}
}

func TestInvokeSkipsSSENotificationBeforeResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sid-notify")
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": r.Header.Get("MCP-Protocol-Version"), "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			writeTestSSEEvents(w,
				[]string{`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":0.5}}`},
				[]string{`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"actual result"}]}}`},
			)
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	result, err := client.Invoke(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL}, "stories.get", map[string]any{}, nil)
	if err != nil {
		t.Fatalf("Invoke returned error: %v", err)
	}
	if !strings.Contains(string(result.Body), "actual result") {
		t.Fatalf("expected final response body, got %s", string(result.Body))
	}
}

func TestListToolsDecodesMultilineSSEData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sid-multiline")
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": r.Header.Get("MCP-Protocol-Version"), "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeTestSSEEvents(w, []string{
				`{"jsonrpc":"2.0",`,
				`"id":1,`,
				`"result":{"tools":[{"name":"stories.multiline"}]}}`,
			})
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	tools, err := client.ListTools(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL})
	if err != nil {
		t.Fatalf("ListTools returned error: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "stories.multiline" {
		t.Fatalf("unexpected tools: %#v", tools)
	}
}

func TestMissingSessionRPCErrorDetection(t *testing.T) {
	if !isMissingSessionRPCError(json.RawMessage(`{"code":-32000,"message":"No session ID provided for non-initialization request"}`)) {
		t.Fatal("expected missing session error to be detected")
	}
}

func TestListToolsSerializesConcurrentInitialize(t *testing.T) {
	var activeInitializes int32
	var maxActiveInitializes int32
	var initializeCount int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			active := atomic.AddInt32(&activeInitializes, 1)
			for {
				maxActive := atomic.LoadInt32(&maxActiveInitializes)
				if active <= maxActive || atomic.CompareAndSwapInt32(&maxActiveInitializes, maxActive, active) {
					break
				}
			}
			count := atomic.AddInt32(&initializeCount, 1)
			time.Sleep(20 * time.Millisecond)
			atomic.AddInt32(&activeInitializes, -1)
			w.Header().Set("Mcp-Session-Id", "sid-concurrent")
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": r.Header.Get("MCP-Protocol-Version"), "capabilities": map[string]any{}}, nil)
			if count > 1 {
				t.Fatalf("unexpected duplicate initialize %d", count)
			}
		case "notifications/initialized":
			if got := r.Header.Get("Mcp-Session-Id"); got != "sid-concurrent" {
				t.Fatalf("initialized notification missing session id: %q", got)
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if got := r.Header.Get("Mcp-Session-Id"); got != "sid-concurrent" {
				t.Fatalf("tools/list missing session id: %q", got)
			}
			writeTestRPC(w, req.ID, map[string]any{"tools": []map[string]any{{"name": "stories.search"}}}, nil)
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	upstream := Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.ListTools(context.Background(), upstream)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("ListTools returned error: %v", err)
		}
	}
	if got := atomic.LoadInt32(&initializeCount); got != 1 {
		t.Fatalf("initialize count = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&maxActiveInitializes); got != 1 {
		t.Fatalf("max active initializes = %d, want 1", got)
	}
}

func TestListToolsRecoversWhenUpstreamRequiresSessionAfterStatelessInitialize(t *testing.T) {
	var protocols []string
	var sawSessionlessList bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			protocol := r.Header.Get("MCP-Protocol-Version")
			protocols = append(protocols, protocol)
			if protocol == MCPProtocolVersion2025_03_26 {
				w.Header().Set("Mcp-Session-Id", "sid-2")
			}
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": protocol, "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") == "" {
				sawSessionlessList = true
				writeTestRPC(w, req.ID, nil, map[string]any{"code": -32000, "message": "No session ID provided for non-initialization request"})
				return
			}
			if got := r.Header.Get("MCP-Protocol-Version"); got != MCPProtocolVersion2025_03_26 {
				t.Fatalf("tools/list used protocol %q, want %q", got, MCPProtocolVersion2025_03_26)
			}
			writeTestRPC(w, req.ID, map[string]any{"tools": []map[string]any{{"name": "stories.get"}}}, nil)
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	tools, err := client.ListTools(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL})
	if err != nil {
		t.Fatalf("ListTools returned error: %v; protocols=%#v", err, protocols)
	}
	if len(tools) != 1 || tools[0].Name != "stories.get" {
		t.Fatalf("unexpected tools: %#v", tools)
	}
	if !sawSessionlessList {
		t.Fatal("test did not exercise sessionless tools/list failure")
	}
	want := []string{MCPProtocolVersion2025, MCPProtocolVersion2025, MCPProtocolVersion2025_06_18, MCPProtocolVersion2025_03_26}
	if len(protocols) != len(want) {
		t.Fatalf("expected initialize protocols %#v, got %#v", want, protocols)
	}
	for i := range want {
		if protocols[i] != want[i] {
			t.Fatalf("expected initialize protocols %#v, got %#v", want, protocols)
		}
	}
}

func TestListToolsRetriesAfterSessionExpired404(t *testing.T) {
	var initializeCount int32
	var expiredOnce atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			count := atomic.AddInt32(&initializeCount, 1)
			sessionID := "sid-1"
			if count == 2 {
				sessionID = "sid-2"
			}
			w.Header().Set("Mcp-Session-Id", sessionID)
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": r.Header.Get("MCP-Protocol-Version"), "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			switch r.Header.Get("Mcp-Session-Id") {
			case "sid-1":
				if !expiredOnce.CompareAndSwap(false, true) {
					t.Fatal("expired session used more than once")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"message":"session expired"}}`))
			case "sid-2":
				writeTestRPC(w, req.ID, map[string]any{"tools": []map[string]any{{"name": "stories.retry"}}}, nil)
			default:
				t.Fatalf("unexpected tools/list session id %q", r.Header.Get("Mcp-Session-Id"))
			}
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	tools, err := client.ListTools(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL})
	if err != nil {
		t.Fatalf("ListTools returned error: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "stories.retry" {
		t.Fatalf("unexpected tools: %#v", tools)
	}
	if got := atomic.LoadInt32(&initializeCount); got != 2 {
		t.Fatalf("initialize count = %d, want 2", got)
	}
	if !expiredOnce.Load() {
		t.Fatal("test did not exercise expired session 404")
	}
}

func TestReinitializeSkipsWhenNewerSessionExists(t *testing.T) {
	var initializeCount int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Method == "initialize" {
			atomic.AddInt32(&initializeCount, 1)
		}
		writeTestRPC(w, req.ID, map[string]any{"protocolVersion": r.Header.Get("MCP-Protocol-Version"), "capabilities": map[string]any{}}, nil)
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	upstream := Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL}
	key := sessionKey(context.Background(), upstream)
	client.setSession(key, "sid-fresh", MCPProtocolVersion2025_03_26)

	err := client.reinitializeRequiredHTTPSession(context.Background(), upstream, "sid-stale")
	if err != nil {
		t.Fatalf("reinitializeRequiredHTTPSession returned error: %v", err)
	}
	if got := atomic.LoadInt32(&initializeCount); got != 0 {
		t.Fatalf("initialize count = %d, want 0", got)
	}
	if got := client.getSession(key); got != "sid-fresh" {
		t.Fatalf("session = %q, want sid-fresh", got)
	}
}

func TestConnectionUsesProtocolFallback(t *testing.T) {
	var protocols []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		switch req.Method {
		case "initialize":
			protocol := r.Header.Get("MCP-Protocol-Version")
			protocols = append(protocols, protocol)
			if protocol != MCPProtocolVersion2025_03_26 {
				writeTestRPC(w, req.ID, nil, map[string]any{"code": -32602, "message": "unsupported protocol version"})
				return
			}
			w.Header().Set("Mcp-Session-Id", "sid-test")
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": protocol, "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			if got := r.Header.Get("Mcp-Session-Id"); got != "sid-test" {
				t.Fatalf("initialized notification missing session id: %q", got)
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Fatalf("unexpected method %q", req.Method)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	result := client.TestConnection(context.Background(), Upstream{Name: "shortcut", Mode: UpstreamModeHTTP, BaseURL: server.URL, Enabled: true})
	if !result.Ok {
		t.Fatalf("TestConnection returned not ok: %#v; protocols=%#v", result, protocols)
	}
	want := []string{MCPProtocolVersion2025, MCPProtocolVersion2025_06_18, MCPProtocolVersion2025_03_26}
	if len(protocols) != len(want) {
		t.Fatalf("expected initialize protocols %#v, got %#v", want, protocols)
	}
	for i := range want {
		if protocols[i] != want[i] {
			t.Fatalf("expected initialize protocols %#v, got %#v", want, protocols)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func writeTestRPC(w http.ResponseWriter, id json.RawMessage, result any, rpcErr any) {
	w.Header().Set("Content-Type", "application/json")
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		panic(err)
	}
}

func writeTestRPCSSE(w http.ResponseWriter, id json.RawMessage, result any, rpcErr any) {
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	payload, err := json.Marshal(resp)
	if err != nil {
		panic(err)
	}
	writeTestSSEEvents(w, []string{string(payload)})
}

func writeTestSSEEvents(w http.ResponseWriter, events ...[]string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, lines := range events {
		_, _ = w.Write([]byte("event: message\n"))
		for _, line := range lines {
			_, _ = w.Write([]byte("data: " + line + "\n"))
		}
		_, _ = w.Write([]byte("\n"))
	}
}

func TestResolverListAllSkipsServersWithUndecryptableCredentials(t *testing.T) {
	resolver := NewResolver(fakeServerStore{upstreams: []Upstream{
		{Name: "good", Mode: UpstreamModeHTTP, BaseURL: "https://good.test", AuthToken: "tok", Enabled: true},
		{Name: "locked", Mode: UpstreamModeHTTP, BaseURL: "https://locked.test", Enabled: true, CredentialError: "no key"},
	}}, config.Config{})
	got, err := resolver.ListAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "good" {
		t.Fatalf("ListAll = %+v, want only the server with usable credentials", got)
	}
}

// The token refresh endpoint comes from upstream metadata: it may only be the
// registered host or a public address. The canary is another listener on the
// same machine, addressed as "localhost" while the upstream is 127.0.0.1.
func TestRefreshOAuthTokenRefusesAnotherInternalHost(t *testing.T) {
	var hits atomic.Int64
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"access_token":"x"}`))
	}))
	defer canary.Close()
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()

	_, err := NewHTTPClient().RefreshOAuthToken(context.Background(), Upstream{
		Name:          "probe",
		BaseURL:       upstream.URL,
		OAuthTokenURL: strings.Replace(canary.URL, "127.0.0.1", "localhost", 1) + "/token",
		OAuthClientID: "client-id",
	}, "refresh-old")
	if n := hits.Load(); n != 0 {
		t.Fatalf("canary got %d request(s), want 0", n)
	}
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("want a refusal, got %v", err)
	}
}

// Requests to the upstream follow redirects only within its own host: a
// redirect elsewhere would carry the request (and custom auth headers) to a
// host the admin never registered.
func TestUpstreamRequestDoesNotFollowRedirectToAnotherHost(t *testing.T) {
	var hits atomic.Int64
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Logf("canary hit: %s %s X-Api-Key=%q Authorization=%q", r.Method, r.URL.Path, r.Header.Get("X-Api-Key"), r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer canary.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(canary.URL, "127.0.0.1", "localhost", 1)+"/mcp", http.StatusTemporaryRedirect)
	}))
	defer upstream.Close()

	client := NewHTTPClient()
	for _, timeout := range []time.Duration{0, 5 * time.Second} {
		_, err := client.ForwardEnvelope(context.Background(), Upstream{
			Name: "probe", Mode: UpstreamModeHTTP, BaseURL: upstream.URL, Timeout: timeout, AuthToken: "bearer-secret",
			AuthHeaders: []AuthHeader{{Name: "X-Api-Key", Value: "secret"}},
		}, Envelope{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize"}, MCPProtocolVersion2025)
		if n := hits.Load(); n != 0 {
			t.Fatalf("timeout=%s: canary got %d request(s), want 0", timeout, n)
		}
		if err == nil || !strings.Contains(err.Error(), "another host") {
			t.Fatalf("timeout=%s: want a refused redirect, got %v", timeout, err)
		}
	}
}

// No regression: a redirect within the upstream's own host is followed.
func TestUpstreamRequestFollowsRedirectOnTheSameHost(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp/" {
			http.Redirect(w, r, "/mcp/", http.StatusTemporaryRedirect)
			return
		}
		var req Envelope
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeTestRPC(w, req.ID, map[string]any{"protocolVersion": MCPProtocolVersion2025, "capabilities": map[string]any{}}, nil)
	}))
	defer upstream.Close()

	result, err := NewHTTPClient().ForwardEnvelope(context.Background(), Upstream{
		Name: "probe", Mode: UpstreamModeHTTP, BaseURL: upstream.URL + "/mcp",
	}, Envelope{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize"}, MCPProtocolVersion2025)
	if err != nil || result.StatusCode != http.StatusOK {
		t.Fatalf("same-host redirect: status=%d err=%v", result.StatusCode, err)
	}
}

// An https upstream that redirects to plain http, even on its own host, gets
// no request over http: the call body, the bearer token and custom auth
// headers would otherwise travel in clear text. Every path to an HTTP
// upstream goes through the same client: initialize, tools/list, tools/call,
// forwarded methods and the server test.
func TestUpstreamRequestDoesNotFollowRedirectFromHTTPSToHTTP(t *testing.T) {
	var hits atomic.Int64
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Logf("plain http hit: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer plain.Close()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/mcp", http.StatusTemporaryRedirect) // same host (127.0.0.1), plain http
	}))
	defer upstream.Close()

	client := NewHTTPClient()
	client.httpClient.Transport = upstream.Client().Transport // trust the test certificate
	for _, timeout := range []time.Duration{0, 5 * time.Second} {
		up := Upstream{
			Name: "probe", Mode: UpstreamModeHTTP, Enabled: true, BaseURL: upstream.URL + "/mcp", Timeout: timeout,
			AuthToken:   "bearer-secret",
			AuthHeaders: []AuthHeader{{Name: "X-Api-Key", Value: "header-secret"}},
		}
		calls := map[string]func() error{
			"initialize": func() error {
				_, err := client.ForwardEnvelope(context.Background(), up, Envelope{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize"}, MCPProtocolVersion2025)
				return err
			},
			"forwarded method": func() error {
				_, err := client.ForwardEnvelope(context.Background(), up, Envelope{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "resources/list"}, MCPProtocolVersion2025)
				return err
			},
			"tools/list": func() error {
				_, err := client.ListTools(context.Background(), up)
				return err
			},
			"tools/call": func() error {
				_, err := client.Invoke(context.Background(), up, "echo", map[string]any{"x": 1}, nil)
				return err
			},
			"server test": func() error {
				if res := client.TestConnection(context.Background(), up); !res.Ok {
					return errors.New(res.Message)
				}
				return nil
			},
		}
		for name, call := range calls {
			err := call()
			if n := hits.Load(); n != 0 {
				t.Fatalf("%s timeout=%s: plain http server got %d request(s), want 0", name, timeout, n)
			}
			if err == nil || !strings.Contains(err.Error(), "refused redirect from https to http") {
				t.Fatalf("%s timeout=%s: want a refused redirect, got %v", name, timeout, err)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("%s timeout=%s: error carries a credential: %v", name, timeout, err)
			}
		}
	}
}

// A redirect that stays on https and on the upstream's host still works.
func TestUpstreamRequestFollowsHTTPSRedirectOnTheSameHost(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp/" {
			http.Redirect(w, r, "/mcp/", http.StatusTemporaryRedirect)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer bearer-secret" {
			t.Errorf("Authorization after same-host redirect = %q", got)
		}
		var req Envelope
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeTestRPC(w, req.ID, map[string]any{"protocolVersion": MCPProtocolVersion2025, "capabilities": map[string]any{}}, nil)
	}))
	defer upstream.Close()

	client := NewHTTPClient()
	client.httpClient.Transport = upstream.Client().Transport
	result, err := client.ForwardEnvelope(context.Background(), Upstream{
		Name: "probe", Mode: UpstreamModeHTTP, BaseURL: upstream.URL + "/mcp", AuthToken: "bearer-secret",
	}, Envelope{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize"}, MCPProtocolVersion2025)
	if err != nil || result.StatusCode != http.StatusOK {
		t.Fatalf("same-host https redirect: status=%d err=%v", result.StatusCode, err)
	}
}
