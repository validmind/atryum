package mcp

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// captureLog sends the standard logger (which debugf writes to) into a
// buffer for the rest of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &buf
}

func assertLogOmits(t *testing.T, logged string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(logged, secret) {
			t.Errorf("debug log contains secret %q:\n%s", secret, logged)
		}
	}
}

// With ATRYUM_MCP_DEBUG on, the token exchange and refresh used to log the
// token endpoint's raw JSON reply, access and refresh tokens included.
func TestDebugLogOmitsOAuthTokens(t *testing.T) {
	const (
		accessToken  = "at-9f8e7d6c5b4a-secret"
		refreshToken = "rt-1a2b3c4d5e6f-secret"
		idToken      = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ4In0.id-secret"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"` + accessToken + `","refresh_token":"` + refreshToken + `","id_token":"` + idToken + `","token_type":"Bearer","scope":"openid read","expires_in":3600}`))
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	client.debug = true
	upstream := Upstream{
		Name:              "shortcut",
		BaseURL:           server.URL + "/mcp",
		OAuthTokenURL:     server.URL,
		OAuthClientID:     "client-id",
		OAuthClientSecret: "client-secret-value",
	}

	logged := captureLog(t)
	if _, err := client.ExchangeOAuthCode(context.Background(), upstream, "auth-code-value", "https://atryum.example/callback", "verifier-value"); err != nil {
		t.Fatalf("ExchangeOAuthCode: %v", err)
	}
	if _, err := client.RefreshOAuthToken(context.Background(), upstream, "refresh-old-value"); err != nil {
		t.Fatalf("RefreshOAuthToken: %v", err)
	}

	out := logged.String()
	assertLogOmits(t, out, accessToken, refreshToken, idToken, "client-secret-value", "auth-code-value", "verifier-value", "refresh-old-value")
	// The safe metadata is still there to debug with.
	for _, want := range []string{"oauth token exchange response", "oauth token refresh response", "status=200", "token_type=Bearer", "expires_in=3600", `scope="openid read"`, "has_access_token=true", "has_refresh_token=true"} {
		if !strings.Contains(out, want) {
			t.Errorf("debug log missing %q:\n%s", want, out)
		}
	}
}

// A failed token reply keeps its OAuth error code in the log, not the rest.
func TestDebugLogOAuthTokenErrorKeepsOnlyTheCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"refresh token rt-leaked-in-description is revoked"}`))
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	client.debug = true
	logged := captureLog(t)
	_, _ = client.RefreshOAuthToken(context.Background(), Upstream{
		Name:          "shortcut",
		BaseURL:       server.URL + "/mcp",
		OAuthTokenURL: server.URL,
		OAuthClientID: "client-id",
	}, "refresh-old")

	out := logged.String()
	assertLogOmits(t, out, "rt-leaked-in-description")
	if !strings.Contains(out, "status=400") || !strings.Contains(out, "error=invalid_grant") {
		t.Errorf("debug log should keep the status and OAuth error code:\n%s", out)
	}
}

// An upstream reply that echoes credentials back (an error page that
// repeats the Authorization header, a JSON body with a token field) is
// redacted before it reaches the debug log.
func TestDebugLogRedactsCredentialsInUpstreamReplies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad header ` + r.Header.Get("Authorization") + `"},"api_key":"` + r.Header.Get("X-Api-Key") + `"}`))
	}))
	defer server.Close()

	client := NewHTTPClient()
	client.httpClient = server.Client()
	client.debug = true
	logged := captureLog(t)
	_ = client.TestConnection(context.Background(), Upstream{
		Name:        "shortcut",
		Mode:        UpstreamModeHTTP,
		BaseURL:     server.URL + "/mcp",
		AuthToken:   "bearer-secret-token",
		AuthHeaders: []AuthHeader{{Name: "X-Api-Key", Value: "header-secret-value"}},
		Enabled:     true,
	})

	out := logged.String()
	assertLogOmits(t, out, "bearer-secret-token", "header-secret-value")
	if !strings.Contains(out, "connection test http response") {
		t.Fatalf("expected the response line to still be logged:\n%s", out)
	}
}

// Keys put in an upstream URL's query string or user info, or passed to a
// stdio server as a flag, don't reach the debug log.
func TestDebugLogRedactsCredentialsInTargets(t *testing.T) {
	client := NewHTTPClient()
	client.debug = true
	logged := captureLog(t)
	_ = client.TestConnection(context.Background(), Upstream{
		Name:    "remote",
		Mode:    UpstreamModeHTTP,
		BaseURL: "https://user:url-password-secret@mcp.example.com/sse?api_key=query-secret-value&team=core",
		Enabled: false,
	})
	_ = client.TestConnection(context.Background(), Upstream{
		Name:    "local",
		Mode:    UpstreamModeStdio,
		Command: "npx",
		Args:    []string{"-y", "some-mcp", "--api-key", "flag-secret-value", "--token=inline-secret-value", "--region", "eu"},
		Enabled: false,
	})

	out := logged.String()
	assertLogOmits(t, out, "url-password-secret", "query-secret-value", "flag-secret-value", "inline-secret-value")
	for _, want := range []string{"mcp.example.com/sse", "team=core", "some-mcp", "--api-key", "--region eu"} {
		if !strings.Contains(out, want) {
			t.Errorf("debug log missing %q:\n%s", want, out)
		}
	}
}
