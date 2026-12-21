package authprovider

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/netguard"
)

// The upstream the admin registers is an httptest server on 127.0.0.1. The
// canary is another listener on the same machine, addressed as "localhost":
// a different host by name, on a loopback address. Discovery may only reach
// the registered host, so the canary must see no request at all.

type canary struct {
	server *httptest.Server
	hits   atomic.Int64
}

func newCanary(t *testing.T) *canary {
	t.Helper()
	c := &canary{}
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.hits.Add(1)
		t.Logf("canary hit: %s %s", r.Method, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authorization_endpoint":"http://localhost/auth","token_endpoint":"http://localhost/token","registration_endpoint":"http://localhost/register","authorization_servers":["http://localhost/"],"client_id":"x","access_token":"x"}`))
	}))
	t.Cleanup(c.server.Close)
	return c
}

// url addresses the canary by name ("localhost"), not by the registered IP.
func (c *canary) url(path string) string {
	return strings.Replace(c.server.URL, "127.0.0.1", "localhost", 1) + path
}

func assertNoHits(t *testing.T, c *canary) {
	t.Helper()
	if n := c.hits.Load(); n != 0 {
		t.Fatalf("canary on another internal host got %d request(s), want 0", n)
	}
}

func assertRefused(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("want an error saying the address was refused, got %v", err)
	}
}

func upstreamAdvertising(t *testing.T, authorizationServer string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resource":"x","authorization_servers":["` + authorizationServer + `"]}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestDiscoveryRefusesAuthorizationServerOnAnotherInternalHost(t *testing.T) {
	c := newCanary(t)
	upstream := upstreamAdvertising(t, c.url("/ssrf-canary"))

	_, err := DiscoverAuthorizationServer(context.Background(), upstream.URL)
	assertNoHits(t, c)
	assertRefused(t, err)

	// What the admin sees when they click Connect.
	_, err = OAuthMetadataProvider{}.BuildConnectRequest(context.Background(), mcp.Upstream{Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL}, "http://atryum.test/cb", "state")
	assertNoHits(t, c)
	assertRefused(t, err)
}

func TestDiscoveryRefusesResourceMetadataChallengeOnAnotherInternalHost(t *testing.T) {
	c := newCanary(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+c.url("/prm")+`"`)
		w.WriteHeader(401)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	upstream := httptest.NewServer(mux)
	defer upstream.Close()

	_, err := DiscoverAuthorizationServer(context.Background(), upstream.URL+"/mcp")
	assertNoHits(t, c)
	assertRefused(t, err)
}

func TestDiscoveryRefusesCloudMetadataAddress(t *testing.T) {
	upstream := upstreamAdvertising(t, "http://169.254.169.254/latest/meta-data")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	_, err := DiscoverAuthorizationServer(ctx, upstream.URL)
	assertRefused(t, err)
	if !strings.Contains(err.Error(), "cloud metadata") {
		t.Fatalf("want the metadata address named in the error, got %v", err)
	}
}

func TestDiscoveryDoesNotFollowRedirects(t *testing.T) {
	c := newCanary(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, c.url(r.URL.Path), http.StatusFound)
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()

	_, _ = DiscoverAuthorizationServer(context.Background(), upstream.URL+"/mcp")
	assertNoHits(t, c)
}

func TestDynamicClientRegistrationRefusesAnotherInternalHost(t *testing.T) {
	c := newCanary(t)
	var upstream *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authorization_endpoint":"` + upstream.URL + `/auth","token_endpoint":"` + upstream.URL + `/token","registration_endpoint":"` + c.url("/register") + `"}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	upstream = httptest.NewServer(mux)
	defer upstream.Close()

	_, err := OAuthDynamicClientProvider{}.BuildConnectRequest(context.Background(), mcp.Upstream{
		Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL,
		OAuthAuthorizeURL: upstream.URL + "/auth", OAuthTokenURL: upstream.URL + "/token",
	}, "http://atryum.test/cb", "state")
	assertNoHits(t, c)
	assertRefused(t, err)
}

func TestTokenExchangeRefusesTokenEndpointOnAnotherInternalHost(t *testing.T) {
	c := newCanary(t)
	upstream := upstreamAdvertising(t, "")

	_, err := OAuthPKCEProvider{}.ExchangeAuthCode(context.Background(), mcp.NewHTTPClient(), mcp.Upstream{
		Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL,
		OAuthAuthorizeURL: upstream.URL + "/auth", OAuthTokenURL: c.url("/token"), OAuthClientID: "client",
	}, "code", "http://atryum.test/cb", ConnectSession{CodeVerifier: "verifier"})
	assertNoHits(t, c)
	assertRefused(t, err)
}

// No regression: the registered host is trusted even on loopback, on any
// port. The authorization server here is another listener on 127.0.0.1.
func TestDiscoveryReachesTheRegisteredHostOnAnotherPort(t *testing.T) {
	var issuer *httptest.Server
	issuerMux := http.NewServeMux()
	issuerMux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authorization_endpoint":"` + issuer.URL + `/auth","token_endpoint":"` + issuer.URL + `/token","registration_endpoint":"` + issuer.URL + `/register"}`))
	})
	issuerMux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"client_id":"registered","token_endpoint_auth_method":"none"}`))
	})
	issuer = httptest.NewServer(issuerMux)
	defer issuer.Close()
	upstream := upstreamAdvertising(t, issuer.URL)

	metadata, err := DiscoverAuthorizationServer(context.Background(), upstream.URL)
	if err != nil {
		t.Fatalf("DiscoverAuthorizationServer: %v", err)
	}
	if metadata.TokenEndpoint != issuer.URL+"/token" {
		t.Fatalf("token endpoint = %q", metadata.TokenEndpoint)
	}
	cr, err := OAuthDynamicClientProvider{}.BuildConnectRequest(context.Background(), mcp.Upstream{
		Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL,
		OAuthAuthorizeURL: issuer.URL + "/auth", OAuthTokenURL: issuer.URL + "/token",
	}, "http://atryum.test/cb", "state")
	if err != nil || !strings.Contains(cr.URL, "client_id=registered") {
		t.Fatalf("registration on the registered host failed: url=%q err=%v", cr.URL, err)
	}
}

// SON-ATR-01: a registration endpoint must not be a read primitive. One on an
// internal host other than the registered one is refused before any request.
func TestDynamicClientRegistrationRefusesMetadataAndPrivateEndpoints(t *testing.T) {
	for _, endpoint := range []string{"http://169.254.169.254/latest/meta-data/iam", "http://10.0.0.1/register"} {
		var upstream *httptest.Server
		mux := http.NewServeMux()
		mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"authorization_endpoint":"` + upstream.URL + `/auth","token_endpoint":"` + upstream.URL + `/token","registration_endpoint":"` + endpoint + `"}`))
		})
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
		upstream = httptest.NewServer(mux)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := OAuthDynamicClientProvider{}.BuildConnectRequest(ctx, mcp.Upstream{
			Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL,
			OAuthAuthorizeURL: upstream.URL + "/auth", OAuthTokenURL: upstream.URL + "/token",
		}, "http://atryum.test/cb", "state")
		cancel()
		upstream.Close()
		assertRefused(t, err)
	}
}

const secretBody = "AKIA-SECRET-FROM-INTERNAL-SERVICE"

// SON-ATR-01: even on the registered host (trusted), what a registration or
// token endpoint answers must not be copied into the error the admin sees.
func TestRegistrationErrorDoesNotReflectTheResponseBody(t *testing.T) {
	var upstream *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authorization_endpoint":"` + upstream.URL + `/auth","token_endpoint":"` + upstream.URL + `/token","registration_endpoint":"` + upstream.URL + `/register"}`))
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client_metadata","error_description":"` + secretBody + `","leak":"` + secretBody + `"}`))
	})
	mux.HandleFunc("/register-text", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(secretBody))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	upstream = httptest.NewServer(mux)
	defer upstream.Close()

	_, err := OAuthDynamicClientProvider{}.BuildConnectRequest(context.Background(), mcp.Upstream{
		Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: upstream.URL,
		OAuthAuthorizeURL: upstream.URL + "/auth", OAuthTokenURL: upstream.URL + "/token",
	}, "http://atryum.test/cb", "state")
	if err == nil || strings.Contains(err.Error(), secretBody) {
		t.Fatalf("registration error must not carry the response body, got %v", err)
	}
	if !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "invalid_client_metadata") {
		t.Fatalf("want status and OAuth error code kept, got %v", err)
	}

	_, err = registerOAuthClient(context.Background(), netguard.RegisteredHost, netguard.HostOf(upstream.URL), upstream.URL+"/register-text", "http://atryum.test/cb", "")
	if err == nil || strings.Contains(err.Error(), secretBody) {
		t.Fatalf("plain-text body must not reach the error, got %v", err)
	}
}

func TestTokenErrorDoesNotReflectTheResponseBody(t *testing.T) {
	for _, body := range []string{
		secretBody,
		`{"error":"invalid_grant","error_description":"` + secretBody + `"}`,
		`{"error":"` + secretBody + `"}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(body))
		}))
		up := mcp.Upstream{Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: server.URL, OAuthTokenURL: server.URL + "/token", OAuthClientID: "client"}
		_, err := OAuthPKCEProvider{}.ExchangeAuthCode(context.Background(), mcp.NewHTTPClient(), up, "code", "http://atryum.test/cb", ConnectSession{CodeVerifier: "v"})
		if err == nil || strings.Contains(err.Error(), secretBody) {
			t.Fatalf("token exchange error must not carry the response body %q, got %v", body, err)
		}
		_, err = mcp.NewHTTPClient().RefreshOAuthToken(context.Background(), up, "refresh")
		if err == nil || strings.Contains(err.Error(), secretBody) {
			t.Fatalf("token refresh error must not carry the response body %q, got %v", body, err)
		}
		server.Close()
	}
}

// rawTCPListener answers every connection with one line that isn't HTTP, the
// way a Redis or SMTP port on the registered host would.
func rawTCPListener(t *testing.T, line string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = bufio.NewReader(conn).ReadString('\n')
				_, _ = conn.Write([]byte(line))
			}(conn)
		}
	}()
	return "http://" + ln.Addr().String()
}

// A reply that isn't HTTP must not reach the error either: Go's transport
// quotes part of it in its own error text.
func TestNonHTTPReplyDoesNotReachTheError(t *testing.T) {
	const secret = "SECRET-INTERNAL-VALUE"
	base := rawTCPListener(t, "-ERR "+secret+" unknown command\r\n")
	check := func(what string, err error) {
		t.Helper()
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("%s error must not carry the reply, got %v", what, err)
		}
	}

	_, err := OAuthDynamicClientProvider{}.BuildConnectRequest(context.Background(), mcp.Upstream{
		Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: base,
		OAuthAuthorizeURL: base + "/auth", OAuthTokenURL: base + "/token",
	}, "http://atryum.test/cb", "state")
	check("discovery", err)

	_, err = registerOAuthClient(context.Background(), netguard.RegisteredHost, netguard.HostOf(base), base+"/register", "http://atryum.test/cb", "")
	check("registration", err)

	up := mcp.Upstream{Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: base, OAuthTokenURL: base + "/token", OAuthClientID: "client"}
	_, err = OAuthPKCEProvider{}.ExchangeAuthCode(context.Background(), mcp.NewHTTPClient(), up, "code", "http://atryum.test/cb", ConnectSession{CodeVerifier: "v"})
	check("token exchange", err)

	_, err = mcp.NewHTTPClient().RefreshOAuthToken(context.Background(), up, "refresh")
	check("token refresh", err)
}
