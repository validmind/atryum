package atryum

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/config"
)

func TestCheckAgentAuth(t *testing.T) {
	issuer := auth.Config{Enabled: true, Issuer: "https://idp", Audience: "aa"}
	for name, tc := range map[string]struct {
		cfg    config.Config
		env    string
		wantOK bool
	}{
		"no [[auth]]":            {cfg: config.Config{}},
		"disabled issuer":        {cfg: config.Config{Auth: []auth.Config{{Issuer: "https://idp", Audience: "aa"}}}},
		"enabled issuer":         {cfg: config.Config{Auth: []auth.Config{issuer}}, wantOK: true},
		"skip_verify in config":  {cfg: config.Config{Auth: []auth.Config{issuer}, AuthDebug: config.AuthDebugConfig{SkipVerify: true}}},
		"skip_verify in the env": {cfg: config.Config{Auth: []auth.Config{issuer}}, env: "1"},
		"plain http issuer":      {cfg: config.Config{Auth: []auth.Config{{Enabled: true, Issuer: "http://idp.bank", Audience: "aa"}}}},
		"plain http jwks":        {cfg: config.Config{Auth: []auth.Config{{Enabled: true, Issuer: "https://idp", Audience: "aa", JWKSURL: "http://idp.bank/jwks"}}}},
		"not a web url":          {cfg: config.Config{Auth: []auth.Config{{Enabled: true, Issuer: "ftp://idp", Audience: "aa"}}}},
		"http on loopback":       {cfg: config.Config{Auth: []auth.Config{{Enabled: true, Issuer: "http://127.0.0.1:9091", Audience: "aa", JWKSURL: "http://localhost:9091/jwks"}}}, wantOK: true},
		"http on ipv6 loopback":  {cfg: config.Config{Auth: []auth.Config{{Enabled: true, Issuer: "http://[::1]:9091", Audience: "aa"}}}, wantOK: true},
		"http on a lookalike":    {cfg: config.Config{Auth: []auth.Config{{Enabled: true, Issuer: "http://127.0.0.1.evil.example", Audience: "aa"}}}},
	} {
		t.Setenv("ATRYUM_AUTH_DEBUG_SKIP_VERIFY", tc.env)
		if name == "no [[auth]]" {
			if err := checkAgentAuth(tc.cfg, true); err != nil {
				t.Errorf("no [[auth]], issuer resolver: err = %v", err)
			}
		}
		if err := checkAgentAuth(tc.cfg, false); (err == nil) != tc.wantOK {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// Agent API keys default on for standalone Atryum and off under a decider;
// WithAgentAPIKeys overrides either way.
func TestAgentAPIKeysDefault(t *testing.T) {
	decider := WithDecider(func(context.Context, ToolCall) (Decision, error) { return Decision{}, nil })
	for name, tc := range map[string]struct {
		opts []Option
		want bool
	}{
		"standalone":             {nil, true},
		"standalone, off":        {[]Option{WithAgentAPIKeys(false)}, false},
		"decider":                {[]Option{decider}, false},
		"decider, opted in":      {[]Option{decider, WithAgentAPIKeys(true)}, true},
		"opted in, then decider": {[]Option{WithAgentAPIKeys(true), decider}, true},
	} {
		if got := buildOptions(tc.opts).agentAPIKeysEnabled(); got != tc.want {
			t.Errorf("%s: agentAPIKeysEnabled = %v, want %v", name, got, tc.want)
		}
	}
}

// A resolved issuer must serve its keys over https, as [[auth]] must.
func TestSecureIssuers(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg    AuthConfig
		wantOK bool
	}{
		"https":           {AuthConfig{Issuer: "https://idp", JWKSURL: "https://idp/jwks"}, true},
		"loopback http":   {AuthConfig{Issuer: "http://127.0.0.1:9091"}, true},
		"plain http":      {AuthConfig{Issuer: "http://idp.bank"}, false},
		"plain http jwks": {AuthConfig{Issuer: "https://idp", JWKSURL: "http://idp.bank/jwks"}, false},
	} {
		f := secureIssuers(func(context.Context, string) (AuthConfig, bool, error) { return tc.cfg, true, nil })
		_, ok, err := f(context.Background(), tc.cfg.Issuer)
		if ok != tc.wantOK || (err == nil) != tc.wantOK {
			t.Errorf("%s: ok = %v, err = %v", name, ok, err)
		}
	}
}

// Main wires the resolver through secureIssuers: a resolved issuer on plain
// http (off loopback) is refused before any key is fetched.
func TestAgentValidatorRefusesHTTPIssuers(t *testing.T) {
	for name, cfg := range map[string]AuthConfig{
		"http issuer": {Enabled: true, Issuer: "http://idp.bank", Audience: "aa", JWKSURL: "https://idp.bank/jwks"},
		"http jwks":   {Enabled: true, Issuer: "https://idp.bank", Audience: "aa", JWKSURL: "http://idp.bank/jwks"},
	} {
		o := buildOptions([]Option{WithIssuerResolver(func(context.Context, string) (AuthConfig, bool, error) { return cfg, true, nil })})
		v, err := agentValidator(config.Config{}, o)
		if err != nil {
			t.Fatalf("%s: agentValidator: %v", name, err)
		}
		token, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": cfg.Issuer, "aud": "aa"}).SignedString([]byte("k"))
		_, err = v.Validate(context.Background(), token)
		var ve *auth.ValidationError
		if !errors.As(err, &ve) || ve.Description != "cannot resolve issuer" {
			t.Errorf("%s: err = %v, want the resolver refusal", name, err)
		}
	}
}

// Main fetches a resolved issuer's keys under the upstreams' address rule:
// with WithPublicUpstreamsOnly a JWKS URL on loopback is never requested;
// without it, the JWKS URL's own host is trusted (an internal IdP).
// (Shortcut story 20404.)
func TestAgentValidatorFetchesResolvedKeysUnderTheUpstreamRule(t *testing.T) {
	var hits atomic.Int64
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	defer jwks.Close()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "https://idp.bank", "aud": "aa", "exp": time.Now().Add(time.Minute).Unix()})
	tok.Header["kid"] = "k1"
	token, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	resolver := WithIssuerResolver(func(context.Context, string) (AuthConfig, bool, error) {
		return AuthConfig{Enabled: true, Issuer: "https://idp.bank", Audience: "aa", JWKSURL: jwks.URL + "/jwks"}, true, nil
	})
	for name, tc := range map[string]struct {
		opts     []Option
		wantHits int64
	}{
		"public upstreams only": {opts: []Option{resolver, WithPublicUpstreamsOnly()}, wantHits: 0},
		"default":               {opts: []Option{resolver}, wantHits: 1},
	} {
		hits.Store(0)
		v, err := agentValidator(config.Config{}, buildOptions(tc.opts))
		if err != nil {
			t.Fatalf("%s: agentValidator: %v", name, err)
		}
		if _, err := v.Validate(context.Background(), token); err == nil {
			t.Errorf("%s: token with an unknown kid accepted", name)
		}
		if hits.Load() != tc.wantHits {
			t.Errorf("%s: JWKS requested %d time(s), want %d", name, hits.Load(), tc.wantHits)
		}
	}
}
