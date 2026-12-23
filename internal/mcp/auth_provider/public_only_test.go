package authprovider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/netguard"
)

// Under netguard.PublicOnly (pkg/atryum's WithPublicUpstreamsOnly), the
// registered upstream's own host is not trusted for OAuth either: discovery,
// client registration and token exchange and refresh on a loopback upstream
// are refused before any request. Under the default rule the same flows
// reach it (TestDiscoveryReachesTheRegisteredHostOnAnotherPort).

// selfIssuingUpstream is an upstream on 127.0.0.1 that is its own
// authorization server, and counts the requests it gets.
func selfIssuingUpstream(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resource":"x","authorization_servers":["` + srv.URL + `"]}`))
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authorization_endpoint":"` + srv.URL + `/auth","token_endpoint":"` + srv.URL + `/token","registration_endpoint":"` + srv.URL + `/register"}`))
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"client_id":"registered","token_endpoint_auth_method":"none"}`))
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok","refresh_token":"r","token_type":"Bearer","expires_in":3600}`))
	})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); mux.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func assertPublicOnlyRefusal(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "refused to contact") || !strings.Contains(err.Error(), "only public addresses are reached") {
		t.Errorf("%s: want a public-only refusal, got %v", what, err)
	}
}

func TestPublicOnlyOAuthRefusesTheRegisteredHost(t *testing.T) {
	upstream, hits := selfIssuingUpstream(t)
	up := mcp.Upstream{Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL, Enabled: true}
	registry := NewRegistryFor(netguard.PublicOnly)

	// Discovery, through the catch-all provider the registry picks.
	discovery, err := registry.Detect(context.Background(), up)
	if err != nil {
		t.Fatal(err)
	}
	_, err = discovery.BuildConnectRequest(context.Background(), up, "http://atryum.test/cb", "state")
	assertPublicOnlyRefusal(t, "discovery", err)

	// Client registration.
	dcr, err := registry.Get("oauth_dcr")
	if err != nil {
		t.Fatal(err)
	}
	withEndpoints := up
	withEndpoints.OAuthAuthorizeURL, withEndpoints.OAuthTokenURL = upstream.URL+"/auth", upstream.URL+"/token"
	_, err = dcr.BuildConnectRequest(context.Background(), withEndpoints, "http://atryum.test/cb", "state")
	assertPublicOnlyRefusal(t, "registration", err)

	// Token exchange and refresh, by the client Atryum's upstream traffic uses.
	client := mcp.NewGuardedHTTPClient(netguard.PublicOnly)
	withEndpoints.OAuthClientID = "client"
	_, err = OAuthPKCEProvider{}.ExchangeAuthCode(context.Background(), client, withEndpoints, "code", "http://atryum.test/cb", ConnectSession{CodeVerifier: "verifier"})
	assertPublicOnlyRefusal(t, "token exchange", err)
	_, err = client.RefreshOAuthToken(context.Background(), withEndpoints, "refresh")
	assertPublicOnlyRefusal(t, "token refresh", err)

	if n := hits.Load(); n != 0 {
		t.Fatalf("the loopback upstream got %d request(s), want 0", n)
	}
}

// No regression: the default registry and client still reach a loopback
// upstream that is its own authorization server.
func TestDefaultOAuthReachesTheRegisteredHost(t *testing.T) {
	upstream, _ := selfIssuingUpstream(t)
	up := mcp.Upstream{Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL, Enabled: true,
		OAuthAuthorizeURL: upstream.URL + "/auth", OAuthTokenURL: upstream.URL + "/token"}
	dcr, err := NewRegistry().Get("oauth_dcr")
	if err != nil {
		t.Fatal(err)
	}
	cr, err := dcr.BuildConnectRequest(context.Background(), up, "http://atryum.test/cb", "state")
	if err != nil || !strings.Contains(cr.URL, "client_id=registered") {
		t.Fatalf("registration: url=%q err=%v", cr.URL, err)
	}
	up.OAuthClientID = "registered"
	tok, err := mcp.NewHTTPClient().RefreshOAuthToken(context.Background(), up, "refresh")
	if err != nil || tok.AccessToken != "tok" {
		t.Fatalf("refresh: %+v, %v", tok, err)
	}
}
