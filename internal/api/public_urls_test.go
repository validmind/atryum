package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/auth"
)

// connectCapture is a server service that records the app base URL the
// connect route hands StartConnect, which builds the upstream OAuth
// redirect_uri from it when public_base_url is unset.
type connectCapture struct {
	stubServerService
	appBaseURL *string
}

func (c connectCapture) StartConnect(_ context.Context, _ string, appBaseURL string) (OAuthConnectStartResponse, error) {
	*c.appBaseURL = appBaseURL
	return OAuthConnectStartResponse{}, nil
}

var resourceMetadataRe = regexp.MustCompile(`resource_metadata="([^"]*)"`)

// generatedURLs sends the same request shape (peer address, Host and
// headers) to every route that builds an absolute URL from the request and
// returns what each one built.
func generatedURLs(t *testing.T, configure func(*Handler), remoteAddr string, headers map[string]string) map[string]string {
	t.Helper()
	rig := newAuthTestRig(t, func(c *auth.Config) {
		c.AdminEnabled = true
		c.AdminClientID = "admin-client"
	})
	newReq := func(method, path string) *http.Request {
		r := httptest.NewRequest(method, path, nil)
		r.Host = "atryum.example"
		r.RemoteAddr = remoteAddr
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}
	got := map[string]string{}

	h := NewHandler(&stubService{}, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
	h.SetAuthValidator(rig.v)
	configure(h)
	routes := h.Routes()

	// Protected-resource metadata (RFC 9728): the resource MCP clients bind
	// their tokens to.
	rec := serve(t, routes, newReq(http.MethodGet, "/.well-known/oauth-protected-resource"))
	var doc auth.ProtectedResourceMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("protected-resource metadata: %d %s", rec.Code, rec.Body.String())
	}
	got["protected-resource metadata"] = doc.Resource

	// The 401 challenge on /mcp/ names the metadata document.
	rec = serve(t, routes, newReq(http.MethodPost, "/mcp/demo"))
	m := resourceMetadataRe.FindStringSubmatch(rec.Header().Get("WWW-Authenticate"))
	if m == nil {
		t.Fatalf("/mcp/ challenge: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	got["mcp challenge"] = m[1]

	// The console's OAuth redirect_uri.
	rec = serve(t, routes, newReq(http.MethodGet, "/api/v1/auth/config"))
	var cfg AuthConfigResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil || len(cfg.Providers) != 1 {
		t.Fatalf("auth config: %d %s", rec.Code, rec.Body.String())
	}
	got["console redirect_uri"] = cfg.Providers[0].RedirectURI

	// The challenge written when a multi-tenant embedder can't place the
	// request (auth.Challenge).
	tenantH := &Handler{authValidator: rig.v}
	configure(tenantH)
	tenantH.SetRequestTenant(func(*http.Request) (string, error) { return "", nil })
	rec = serve(t, tenantH.agentRuntimeHandler(http.NotFoundHandler()), newReq(http.MethodPost, "/mcp/demo"))
	m = resourceMetadataRe.FindStringSubmatch(rec.Header().Get("WWW-Authenticate"))
	if m == nil {
		t.Fatalf("tenant challenge: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	got["tenant challenge"] = m[1]

	// The upstream OAuth connect: the base its redirect_uri is built on.
	var appBase string
	ch := NewHandler(&stubService{}, connectCapture{appBaseURL: &appBase}, nil, nil, nil, nil, nil, nil, nil, nil)
	configure(ch)
	rec = serve(t, ch.Routes(), newReq(http.MethodPost, "/api/v1/servers/demo/connect"))
	if rec.Code != http.StatusOK {
		t.Fatalf("connect: %d %s", rec.Code, rec.Body.String())
	}
	got["upstream connect base"] = appBase
	return got
}

func wantURLsOn(t *testing.T, got map[string]string, base string) {
	t.Helper()
	want := map[string]string{
		"protected-resource metadata": base + "/mcp",
		"mcp challenge":               base + "/.well-known/oauth-protected-resource",
		"console redirect_uri":        base + "/ui/auth/callback",
		"tenant challenge":            base + "/.well-known/oauth-protected-resource",
		"upstream connect base":       base,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
	}
}

var spoofedForwarding = map[string]string{
	"X-Forwarded-Host":  "evil.example",
	"X-Forwarded-Proto": "https",
}

// A caller that isn't a trusted proxy can't move any URL Atryum generates to
// another origin with X-Forwarded-Host or X-Forwarded-Proto: with nothing
// trusted (the default), they are ignored.
func TestForwardedHeadersFromUntrustedPeerAreIgnored(t *testing.T) {
	got := generatedURLs(t, func(*Handler) {}, "203.0.113.7:4242", spoofedForwarding)
	wantURLsOn(t, got, "http://atryum.example")
	for k, v := range got {
		if strings.Contains(v, "evil.example") {
			t.Errorf("%s followed the forwarded host: %q", k, v)
		}
	}
}

// public_base_url is the address clients reach Atryum on: it wins over the
// request's Host and any forwarded headers.
func TestPublicBaseURLWinsOverForwardedHeaders(t *testing.T) {
	got := generatedURLs(t, func(h *Handler) { h.SetPublicBaseURL("https://atryum.example.com/") }, "203.0.113.7:4242", spoofedForwarding)
	wantURLsOn(t, got, "https://atryum.example.com")
}

// A trusted proxy's X-Forwarded-Host and X-Forwarded-Proto set the address
// in every generated URL; the last value counts, so one a client sent ahead
// of the proxy's own is not.
func TestForwardedHeadersFromTrustedProxyAreUsed(t *testing.T) {
	trust := func(h *Handler) { h.SetTrustedProxies([]netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}) }
	got := generatedURLs(t, trust, "10.20.3.4:5555", map[string]string{
		"X-Forwarded-Host":  "evil.example, atryum.example.com",
		"X-Forwarded-Proto": "http, https",
	})
	wantURLsOn(t, got, "https://atryum.example.com")

	// The same headers from outside the list change nothing.
	got = generatedURLs(t, trust, "10.21.0.1:5555", spoofedForwarding)
	wantURLsOn(t, got, "http://atryum.example")
}

// public_base_url wins over a trusted proxy's headers too.
func TestPublicBaseURLWinsOverTrustedProxy(t *testing.T) {
	got := generatedURLs(t, func(h *Handler) {
		h.SetTrustedProxies([]netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")})
		h.SetPublicBaseURL("https://atryum.example.com")
	}, "10.20.3.4:5555", spoofedForwarding)
	wantURLsOn(t, got, "https://atryum.example.com")
}
