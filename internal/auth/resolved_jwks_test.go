package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/bodycap"
	"github.com/validmind/atryum/internal/netguard"
)

// A resolved issuer's JWKS URL is registered while Atryum runs, often by
// someone the deployment doesn't trust with its network, so its keys are
// fetched through netguard like an upstream's OAuth URLs. (Shortcut story
// 20404.)

// fakeNet makes names resolve through dns and dials of the addresses in
// routes land on a local server, counting every dial netguard lets through.
func fakeNet(t *testing.T, dns, routes map[string]string) *atomic.Int64 {
	t.Helper()
	var dials atomic.Int64
	restore := netguard.OverrideNetForTest(
		func(_ context.Context, host string) ([]net.IPAddr, error) {
			if ip, ok := dns[host]; ok {
				return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
			}
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		},
		func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			if to, ok := routes[addr]; ok {
				addr = to
			}
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, addr)
		})
	t.Cleanup(restore)
	return &dials
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// resolverAt answers for runtimeIssuer with jwksURL.
func resolverAt(jwksURL string) IssuerResolver {
	return func(_ context.Context, issuer string) (Config, bool, error) {
		if issuer != runtimeIssuer {
			return Config{}, false, nil
		}
		return Config{Enabled: true, Issuer: issuer, Audience: "atryum", JWKSURL: jwksURL}, true, nil
	}
}

func validateResolved(t *testing.T, idp *testIdP, rule netguard.Rule, jwksURL string) error {
	t.Helper()
	v := (*Validator)(nil).WithIssuerResolver(resolverAt(jwksURL)).WithResolvedIssuerNetwork(rule)
	_, err := v.Validate(context.Background(), idp.sign(t, runtimeClaims(runtimeIssuer)))
	return err
}

func TestResolvedIssuerJWKSIsGuarded(t *testing.T) {
	idp := newTestIdP(t)
	local := strings.TrimPrefix(idp.server.URL, "http://")
	_, port, _ := net.SplitHostPort(local)

	t.Run("a public JWKS URL works under both rules", func(t *testing.T) {
		fakeNet(t, map[string]string{"keys.example.com": "93.184.216.34"}, map[string]string{"93.184.216.34:" + port: local})
		for _, rule := range []netguard.Rule{netguard.RegisteredHost, netguard.PublicOnly} {
			if err := validateResolved(t, idp, rule, "http://keys.example.com:"+port+"/jwks.json"); err != nil {
				t.Errorf("rule %v: %v", rule, err)
			}
		}
	})

	t.Run("a cloud metadata address is refused under both rules", func(t *testing.T) {
		dials := fakeNet(t, map[string]string{"keys.internal.example-bank.com": "169.254.169.254"}, nil)
		// An unguarded fetch would go through http.DefaultTransport: record
		// any request that reaches it instead of sending it.
		var unguarded atomic.Int64
		prev := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			unguarded.Add(1)
			return nil, errors.New("unguarded request")
		})
		t.Cleanup(func() { http.DefaultTransport = prev })
		for _, rule := range []netguard.Rule{netguard.RegisteredHost, netguard.PublicOnly} {
			for _, u := range []string{"http://169.254.169.254/latest/meta-data/", "http://[fd00:ec2::254]/", "http://keys.internal.example-bank.com/jwks.json"} {
				if err := validateResolved(t, idp, rule, u); err == nil {
					t.Errorf("rule %v, %s: token accepted", rule, u)
				}
			}
		}
		if dials.Load() != 0 || unguarded.Load() != 0 {
			t.Errorf("dialed %d time(s) through the guard and sent %d unguarded request(s), want 0 and 0", dials.Load(), unguarded.Load())
		}
	})

	t.Run("a private address is refused under PublicOnly and trusted as the JWKS host otherwise", func(t *testing.T) {
		var hits atomic.Int64
		counted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			idp.server.Config.Handler.ServeHTTP(w, r)
		}))
		defer counted.Close()
		clocal := strings.TrimPrefix(counted.URL, "http://")
		_, cport, _ := net.SplitHostPort(clocal)
		fakeNet(t, map[string]string{"keys.internal.example-bank.com": "10.0.0.5"}, map[string]string{"10.0.0.5:" + cport: clocal})
		for _, u := range []string{"http://keys.internal.example-bank.com:" + cport + "/jwks.json", counted.URL + "/jwks.json"} {
			if err := validateResolved(t, idp, netguard.PublicOnly, u); err == nil {
				t.Errorf("PublicOnly, %s: token accepted", u)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("PublicOnly: JWKS server got %d request(s), want 0", hits.Load())
		}
		if err := validateResolved(t, idp, netguard.RegisteredHost, "http://keys.internal.example-bank.com:"+cport+"/jwks.json"); err != nil {
			t.Errorf("RegisteredHost, internal JWKS host: %v", err)
		}
	})

	t.Run("a redirect is not followed", func(t *testing.T) {
		redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			to := "http://169.254.169.254/latest/meta-data/"
			if r.URL.Path == "/to-keys" {
				to = idp.jwksURL()
			}
			http.Redirect(w, r, to, http.StatusFound)
		}))
		defer redirect.Close()
		rlocal := strings.TrimPrefix(redirect.URL, "http://")
		_, rport, _ := net.SplitHostPort(rlocal)
		dials := fakeNet(t, map[string]string{"keys.example.com": "93.184.216.34"}, map[string]string{"93.184.216.34:" + rport: rlocal})
		for _, rule := range []netguard.Rule{netguard.RegisteredHost, netguard.PublicOnly} {
			for _, path := range []string{"/jwks.json", "/to-keys"} {
				before := dials.Load()
				if err := validateResolved(t, idp, rule, "http://keys.example.com:"+rport+path); err == nil {
					t.Errorf("rule %v, redirect from %s: token accepted", rule, path)
				}
				if n := dials.Load() - before; n != 1 {
					t.Errorf("rule %v, redirect from %s: %d dials, want only the first request's", rule, path, n)
				}
			}
		}
	})

	t.Run("a static issuer is fetched as before", func(t *testing.T) {
		fakeNet(t, nil, nil)
		v := newValidatorForIdP(t, idp).WithIssuerResolver(resolverAt("http://169.254.169.254/")).WithResolvedIssuerNetwork(netguard.PublicOnly)
		if _, err := v.Validate(context.Background(), idp.sign(t, validClaims())); err != nil {
			t.Fatalf("static issuer on loopback: %v", err)
		}
	})
}

// A JWKS reply over bodycap.OAuth fails with ErrTooLarge rather than being
// cut off and decoded.
func TestJWKSReplyIsCapped(t *testing.T) {
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[],"pad":"`))
		_, _ = w.Write([]byte(strings.Repeat("a", int(bodycap.OAuth))))
		_, _ = w.Write([]byte(`"}`))
	}))
	defer big.Close()
	err := newKeyCache(big.URL, nil, time.Minute).refresh(context.Background())
	if !errors.Is(err, bodycap.ErrTooLarge) {
		t.Fatalf("refresh = %v, want ErrTooLarge", err)
	}
	if _, err := discoverJWKSURL(context.Background(), big.Client(), big.URL); !errors.Is(err, bodycap.ErrTooLarge) {
		t.Fatalf("discovery = %v, want ErrTooLarge", err)
	}
}

// A failed JWKS fetch for a resolved issuer tells the caller only "invalid
// token", but logs why at warn so the operator can fix it: never the token,
// the URL's path or query, or key material.
func TestFailedJWKSFetchLogsTheReason(t *testing.T) {
	idp := newTestIdP(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, idp.jwksURL(), http.StatusFound)
		case "/big":
			_, _ = w.Write([]byte(`{"keys":[],"pad":"`))
			_, _ = w.Write([]byte(strings.Repeat("a", int(bodycap.OAuth))))
			_, _ = w.Write([]byte(`"}`))
		default:
			http.Error(w, "down", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	slocal := strings.TrimPrefix(srv.URL, "http://")
	_, port, _ := net.SplitHostPort(slocal)
	fakeNet(t, map[string]string{
		"keys.example.com":               "93.184.216.34",
		"keys.internal.example-bank.com": "10.0.0.5",
	}, map[string]string{"93.184.216.34:" + port: slocal})

	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, tc := range []struct {
		name, url, reason string
	}{
		{"refused address", "http://keys.internal.example-bank.com:" + port + "/jwks.json?secret=s3cr3t", `reason="refused address: private address"`},
		{"redirect", "http://keys.example.com:" + port + "/redirect?secret=s3cr3t", `reason="redirect not followed: HTTP status 302"`},
		{"too large", "http://keys.example.com:" + port + "/big?secret=s3cr3t", `reason="reply too large"`},
		{"HTTP status", "http://keys.example.com:" + port + "/down?secret=s3cr3t", `reason="HTTP status 500"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			token := idp.sign(t, runtimeClaims(runtimeIssuer))
			v := (*Validator)(nil).WithIssuerResolver(resolverAt(tc.url)).WithResolvedIssuerNetwork(netguard.PublicOnly)
			_, err := v.Validate(context.Background(), token)
			var verr *ValidationError
			if !errors.As(err, &verr) || verr.Description != "invalid token" {
				t.Fatalf("err = %v, want invalid token", err)
			}
			out := buf.String()
			for _, want := range []string{"level=WARN", `msg="jwks fetch failed"`, "issuer_host=" + netguard.HostOf(runtimeIssuer), tc.reason} {
				if !strings.Contains(out, want) {
					t.Errorf("log %q lacks %q", out, want)
				}
			}
			for _, leak := range []string{token, "s3cr3t", "/jwks.json", "/redirect", "/big", "/down"} {
				if strings.Contains(out, leak) {
					t.Errorf("log %q carries %q", out, leak)
				}
			}
		})
	}
}
