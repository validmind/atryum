package authprovider

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/netguard"
)

// Shortcut story 20357: an internal MCP server whose login server is on
// another internal host. The upstream is registered on 127.0.0.1; its
// authorization server is another listener addressed as "localhost": a
// different host by name, on a loopback address. Listed in
// trusted_login_hosts, it is reached for discovery, registration and the
// token exchange; not listed, it is refused before any request.

func loginServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	var srv *httptest.Server
	base := func() string { return strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) }
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issuer":"` + base() + `","authorization_endpoint":"` + base() + `/auth","token_endpoint":"` + base() + `/token","registration_endpoint":"` + base() + `/register"}`))
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"client_id":"registered","token_endpoint_auth_method":"none"}`))
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`))
	})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); mux.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func listLoginHosts(t *testing.T, v string) {
	t.Helper()
	hosts, err := netguard.ParseHosts(v)
	if err != nil {
		t.Fatal(err)
	}
	netguard.SetTrustedLoginHosts(hosts)
	t.Cleanup(func() { netguard.SetTrustedLoginHosts(nil) })
}

func TestDiscoveryReachesAListedLoginHost(t *testing.T) {
	login, _ := loginServer(t)
	loginURL := strings.Replace(login.URL, "127.0.0.1", "localhost", 1)
	upstream := upstreamAdvertising(t, loginURL)
	listLoginHosts(t, "127.0.0.1=LOCALHOST.")

	metadata, err := DiscoverAuthorizationServer(context.Background(), upstream.URL)
	if err != nil {
		t.Fatalf("DiscoverAuthorizationServer: %v", err)
	}
	if metadata.TokenEndpoint != loginURL+"/token" {
		t.Fatalf("token endpoint = %q", metadata.TokenEndpoint)
	}
	up := mcp.Upstream{Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL,
		OAuthAuthorizeURL: loginURL + "/auth", OAuthTokenURL: loginURL + "/token"}
	cr, err := OAuthDynamicClientProvider{}.BuildConnectRequest(context.Background(), up, "http://atryum.test/cb", "state")
	if err != nil || !strings.Contains(cr.URL, "client_id=registered") {
		t.Fatalf("registration on the listed login host failed: url=%q err=%v", cr.URL, err)
	}
	up.OAuthClientID = "registered"
	tok, err := OAuthPKCEProvider{}.ExchangeAuthCode(context.Background(), mcp.NewHTTPClient(), up, "code", "http://atryum.test/cb", ConnectSession{CodeVerifier: "verifier"})
	if err != nil || tok.AccessToken != "tok" {
		t.Fatalf("token exchange on the listed login host: %+v, %v", tok, err)
	}
}

func TestDiscoveryRefusesAnUnlistedLoginHost(t *testing.T) {
	login, hits := loginServer(t)
	upstream := upstreamAdvertising(t, strings.Replace(login.URL, "127.0.0.1", "localhost", 1))
	listLoginHosts(t, "127.0.0.1=sso.internal.example-bank.com")

	_, err := DiscoverAuthorizationServer(context.Background(), upstream.URL)
	assertRefused(t, err)
	if n := hits.Load(); n != 0 {
		t.Fatalf("unlisted login host got %d request(s), want 0", n)
	}
}

// A login host listed for another MCP server isn't trusted for this one.
func TestDiscoveryRefusesALoginHostListedForAnotherServer(t *testing.T) {
	login, hits := loginServer(t)
	upstream := upstreamAdvertising(t, strings.Replace(login.URL, "127.0.0.1", "localhost", 1))
	listLoginHosts(t, "mcp-other.internal.example-bank.com=localhost")

	_, err := DiscoverAuthorizationServer(context.Background(), upstream.URL)
	assertRefused(t, err)
	if n := hits.Load(); n != 0 {
		t.Fatalf("login host listed for another server got %d request(s), want 0", n)
	}
}

// A listed login host is still behind TransportError: a token endpoint there
// that answers something other than HTTP shows only "could not reach", never
// the reply's text.
func TestTokenExchangeOnAListedLoginHostHidesTransportErrors(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("-ERR SECRET-REDIS-REPLY\r\n"))
			_ = c.Close()
		}
	}()
	tokenURL := "http://localhost:" + strings.TrimPrefix(ln.Addr().String(), "127.0.0.1:") + "/token"
	upstream := upstreamAdvertising(t, "")
	listLoginHosts(t, "127.0.0.1=localhost")

	_, err = OAuthPKCEProvider{}.ExchangeAuthCode(context.Background(), mcp.NewHTTPClient(), mcp.Upstream{
		Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL,
		OAuthAuthorizeURL: upstream.URL + "/auth", OAuthTokenURL: tokenURL, OAuthClientID: "client",
	}, "code", "http://atryum.test/cb", ConnectSession{CodeVerifier: "verifier"})
	if err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "could not reach the token endpoint") {
		t.Fatalf("want only \"could not reach the token endpoint\", got %v", err)
	}
}
