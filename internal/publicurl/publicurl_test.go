package publicurl

import (
	"crypto/tls"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func mustProxies(t *testing.T, entries ...string) []netip.Prefix {
	t.Helper()
	p, err := ParseTrustedProxies(entries)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseTrustedProxies(t *testing.T) {
	got := mustProxies(t, "10.20.0.0/16, 192.0.2.7", " ", "2001:db8::/32", "::ffff:10.0.0.0/104", "10.1.2.3/8")
	want := []string{"10.20.0.0/16", "192.0.2.7/32", "2001:db8::/32", "10.0.0.0/8", "10.0.0.0/8"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Errorf("entry %d = %s, want %s", i, got[i], want[i])
		}
	}
	for _, bad := range []string{"proxy.internal", "10.0.0.0/33", "::ffff:0:0/80", "*"} {
		if _, err := ParseTrustedProxies([]string{bad}); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestBaseURL(t *testing.T) {
	trusted := mustProxies(t, "10.20.0.0/16", "::1")
	cases := []struct {
		name    string
		public  string
		trusted []netip.Prefix
		remote  string
		tls     bool
		headers map[string]string
		want    string
	}{
		{"request address", "", nil, "203.0.113.1:1", false, nil, "http://atryum.example"},
		{"tls", "", nil, "203.0.113.1:1", true, nil, "https://atryum.example"},
		{"untrusted forwarded headers ignored", "", nil, "203.0.113.1:1", false, map[string]string{"X-Forwarded-Host": "evil.example", "X-Forwarded-Proto": "https"}, "http://atryum.example"},
		{"peer outside the list ignored", "", trusted, "10.21.0.1:1", false, map[string]string{"X-Forwarded-Host": "evil.example", "X-Forwarded-Proto": "https"}, "http://atryum.example"},
		{"trusted proxy", "", trusted, "10.20.9.9:1", false, map[string]string{"X-Forwarded-Host": "atryum.example.com:8443", "X-Forwarded-Proto": "https"}, "https://atryum.example.com:8443"},
		{"trusted ipv6 loopback proxy", "", trusted, "[::1]:1", false, map[string]string{"X-Forwarded-Host": "atryum.example.com"}, "http://atryum.example.com"},
		{"trusted ipv4-mapped peer", "", trusted, "[::ffff:10.20.0.5]:1", false, map[string]string{"X-Forwarded-Proto": "https"}, "https://atryum.example"},
		{"last entry counts", "", trusted, "10.20.9.9:1", false, map[string]string{"X-Forwarded-Host": "evil.example, atryum.example.com", "X-Forwarded-Proto": "https, http"}, "http://atryum.example.com"},
		{"invalid forwarded values ignored", "", trusted, "10.20.9.9:1", false, map[string]string{"X-Forwarded-Host": "evil.example/path", "X-Forwarded-Proto": "javascript"}, "http://atryum.example"},
		{"forwarded host with userinfo ignored", "", trusted, "10.20.9.9:1", false, map[string]string{"X-Forwarded-Host": "user@evil.example"}, "http://atryum.example"},
		{"public base wins", "https://atryum.example.com/base/", trusted, "10.20.9.9:1", false, map[string]string{"X-Forwarded-Host": "evil.example"}, "https://atryum.example.com/base"},
		{"unusable public base ignored", "atryum.example.com", nil, "203.0.113.1:1", false, nil, "http://atryum.example"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/x", nil)
			r.Host = "atryum.example"
			r.RemoteAddr = tc.remote
			if tc.tls {
				r.TLS = &tls.ConnectionState{}
			}
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			res := New(tc.public, tc.trusted)
			if got := res.BaseURL(r); got != tc.want {
				t.Fatalf("BaseURL = %q, want %q", got, tc.want)
			}
			if got := res.URL(r, "/.well-known/oauth-protected-resource"); got != tc.want+"/.well-known/oauth-protected-resource" {
				t.Fatalf("URL = %q", got)
			}
		})
	}
}

func TestNilResolverUsesTheRequestOnly(t *testing.T) {
	var res *Resolver
	r := httptest.NewRequest("GET", "/x", nil)
	r.Host = "atryum.example"
	r.Header.Set("X-Forwarded-Host", "evil.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	if got := res.BaseURL(r); got != "http://atryum.example" {
		t.Fatalf("BaseURL = %q", got)
	}
	if res.IsHTTPS(r) {
		t.Fatal("IsHTTPS believed an untrusted X-Forwarded-Proto")
	}
	if !res.CookieSecure(r) {
		t.Fatal("CookieSecure: X-Forwarded-Proto https may only add Secure")
	}
	if got := res.URL(r, ""); got != "" {
		t.Fatalf("URL of empty path = %q", got)
	}
	if got := res.URL(r, "https://other.example/x"); got != "https://other.example/x" {
		t.Fatalf("absolute path = %q", got)
	}
}

func TestIsHTTPS(t *testing.T) {
	trusted := mustProxies(t, "10.20.0.0/16")
	r := httptest.NewRequest("GET", "/x", nil)
	r.RemoteAddr = "10.20.0.1:1"
	r.Header.Set("X-Forwarded-Proto", "https")
	if !New("", trusted).IsHTTPS(r) {
		t.Fatal("trusted proxy's https not believed")
	}
	if New("", nil).IsHTTPS(r) {
		t.Fatal("untrusted https believed")
	}
	plain := httptest.NewRequest("GET", "/x", nil)
	if !New("https://atryum.example.com", nil).IsHTTPS(plain) {
		t.Fatal("https public base should mean https")
	}
}
