package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// paddedJSON returns a JSON object holding fields plus a "pad" string that
// brings it past size bytes, so a reply is valid and only too large.
func paddedJSON(fields string, size int) string {
	return "{" + fields + `,"pad":"` + strings.Repeat("x", size) + `"}`
}

// An MCP result past the cap fails the call instead of being read whole.
func TestInvokeRefusesAnOversizedResult(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Envelope
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			writeTestRPC(w, req.ID, map[string]any{"protocolVersion": r.Header.Get("MCP-Protocol-Version"), "capabilities": map[string]any{}}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":` + paddedJSON(`"content":[]`, 11<<20) + `}`))
		}
	}))
	defer server.Close()

	_, err := NewHTTPClient().Invoke(context.Background(), Upstream{Name: "big", Mode: UpstreamModeHTTP, BaseURL: server.URL}, "t", map[string]any{}, nil)
	if err == nil || !strings.Contains(err.Error(), "larger than the limit") {
		t.Fatalf("Invoke with an 11 MiB result: err = %v, want a size-limit error", err)
	}
}

// An OAuth token reply past the cap fails the exchange and the refresh.
func TestOAuthTokenReplyIsCapped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(paddedJSON(`"access_token":"a","token_type":"Bearer"`, 2<<20)))
	}))
	defer server.Close()
	upstream := Upstream{Name: "o", BaseURL: server.URL + "/mcp", OAuthTokenURL: server.URL, OAuthClientID: "c"}

	client := NewHTTPClient()
	if _, err := client.ExchangeOAuthCode(context.Background(), upstream, "code", "https://cb", "verifier"); err == nil || !strings.Contains(err.Error(), "larger than the limit") {
		t.Fatalf("ExchangeOAuthCode with a 2 MiB token reply: err = %v, want a size-limit error", err)
	}
	if _, err := client.RefreshOAuthToken(context.Background(), upstream, "r"); err == nil || !strings.Contains(err.Error(), "larger than the limit") {
		t.Fatalf("RefreshOAuthToken with a 2 MiB token reply: err = %v, want a size-limit error", err)
	}
}

// A stdio line past the cap fails instead of being buffered whole.
func TestReadRPCRefusesAnOversizedLine(t *testing.T) {
	line := `{"jsonrpc":"2.0","id":1,"result":` + paddedJSON(`"content":[]`, 11<<20) + "}\n"
	if _, err := readRPC(bufio.NewReader(strings.NewReader(line)), 1); err == nil {
		t.Fatal("readRPC accepted an 11 MiB line")
	}
}

// A stdio reply carrying another request's id is skipped, not taken as the
// answer to this one.
func TestReadRPCSkipsAReplyForAnotherRequest(t *testing.T) {
	lines := `{"jsonrpc":"2.0","id":7,"result":{"who":"other"}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/progress","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"result":{"who":"mine"}}` + "\n"
	resp, err := readRPC(bufio.NewReader(strings.NewReader(lines)), 3)
	if err != nil || !strings.Contains(string(resp.Result), "mine") {
		t.Fatalf("readRPC = %s, %v; want the reply with id 3", resp.Result, err)
	}
}

// Tool output that mentions "not found" is not a failure on that account:
// only isError (or an RPC error) marks one.
func TestLooksLikeToolErrorIgnoresNotFoundText(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"content":[{"type":"text","text":"3 users found, 0 not found"}]}`, false},
		{`{"content":[{"type":"text","text":"Not Found"}]}`, false},
		{`{"isError":true,"content":[{"type":"text","text":"boom"}]}`, true},
		{`{"content":[{"type":"text","text":"boom","isError":true}]}`, true},
	} {
		if got := looksLikeToolError([]byte(tc.body)); got != tc.want {
			t.Fatalf("looksLikeToolError(%s) = %v, want %v", tc.body, got, tc.want)
		}
	}
}
