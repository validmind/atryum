package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/netguard"
)

// A token with an unknown kid asks for a JWKS fetch. These tests check that
// one key cache fetches at most once per minKeyRefreshInterval however many
// such tokens arrive, one fetch at a time, and still picks up a rotated key.

// fakeClock is a settable clock for Validator.now.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// rotatingJWKS serves idp's public key under a kid the test can change,
// counting every fetch. hold, when not nil, runs before each reply.
type rotatingJWKS struct {
	server *httptest.Server
	kid    atomic.Pointer[string]
	hits   atomic.Int64
	status atomic.Int64
	hold   func()
}

func newRotatingJWKS(t *testing.T, idp *testIdP, hold func()) *rotatingJWKS {
	t.Helper()
	j := &rotatingJWKS{hold: hold}
	j.setKid(idp.kid)
	j.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		j.hits.Add(1)
		if j.hold != nil {
			j.hold()
		}
		if code := j.status.Load(); code != 0 {
			http.Error(w, "unavailable", int(code))
			return
		}
		pub := idp.priv.PublicKey
		_ = json.NewEncoder(w).Encode(jwkSet{Keys: []jwk{{
			Kty: "RSA", Kid: *j.kid.Load(), Alg: "RS256", Use: "sig",
			N: base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	}))
	t.Cleanup(j.server.Close)
	return j
}

func (j *rotatingJWKS) setKid(kid string) { j.kid.Store(&kid) }

// resolvedValidator verifies runtimeIssuer's tokens against jwksURL, on clk.
func resolvedValidator(jwksURL string, clk *fakeClock) *Validator {
	v := (*Validator)(nil).WithIssuerResolver(resolverAt(jwksURL)).WithResolvedIssuerNetwork(netguard.RegisteredHost)
	v.now = clk.Now
	return v
}

func wantInvalidToken(t *testing.T, err error, what string) {
	t.Helper()
	var verr *ValidationError
	if !errors.As(err, &verr) || verr.Description != "invalid token" {
		t.Fatalf("%s: err = %v, want invalid token", what, err)
	}
}

func TestUnknownKidFetchesKeysAtMostOncePerInterval(t *testing.T) {
	idp := newTestIdP(t)
	jwks := newRotatingJWKS(t, idp, nil)
	clk := &fakeClock{t: time.Now()}
	v := resolvedValidator(jwks.server.URL+"/jwks.json", clk)
	ctx := context.Background()
	claims := runtimeClaims(runtimeIssuer)

	// The first unknown kid fetches; the next ones, inside the interval, don't.
	for i := range 5 {
		_, err := v.Validate(ctx, idp.signWithKid(t, claims, fmt.Sprintf("unknown-%d", i)))
		wantInvalidToken(t, err, "unknown kid")
	}
	if n := jwks.hits.Load(); n != 1 {
		t.Fatalf("5 unknown kids made %d fetches, want 1", n)
	}
	// The key already cached still verifies, without a fetch.
	if _, err := v.Validate(ctx, idp.sign(t, claims)); err != nil {
		t.Fatalf("known kid: %v", err)
	}
	if n := jwks.hits.Load(); n != 1 {
		t.Fatalf("known kid made a fetch: %d fetches, want 1", n)
	}

	// The issuer rotates its key. Inside the interval the new kid isn't
	// fetched yet; after it, the first token with it picks it up.
	jwks.setKid("test-key-2")
	rotated := idp.signWithKid(t, claims, "test-key-2")
	_, err := v.Validate(ctx, rotated)
	wantInvalidToken(t, err, "rotated kid inside the interval")
	if n := jwks.hits.Load(); n != 1 {
		t.Fatalf("rotated kid inside the interval made a fetch: %d fetches, want 1", n)
	}
	clk.Advance(minKeyRefreshInterval + time.Second)
	if _, err := v.Validate(ctx, rotated); err != nil {
		t.Fatalf("rotated kid after the interval: %v", err)
	}
	for range 5 {
		if _, err := v.Validate(ctx, rotated); err != nil {
			t.Fatalf("rotated kid again: %v", err)
		}
		_, err := v.Validate(ctx, idp.signWithKid(t, claims, "unknown-z"))
		wantInvalidToken(t, err, "unknown kid after rotation")
	}
	if n := jwks.hits.Load(); n != 2 {
		t.Fatalf("after rotation: %d fetches, want 2", n)
	}
}

// Requests that need a fetch while one is running wait for it instead of
// each fetching.
func TestConcurrentUnknownKidsShareOneFetch(t *testing.T) {
	idp := newTestIdP(t)
	release := make(chan struct{})
	jwks := newRotatingJWKS(t, idp, func() {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
	})
	clk := &fakeClock{t: time.Now()}
	v := resolvedValidator(jwks.server.URL+"/jwks.json", clk)
	token := idp.signWithKid(t, runtimeClaims(runtimeIssuer), "unknown")

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := v.Validate(context.Background(), token)
			errs <- err
		}()
	}
	// Let every request reach the cache while the first fetch is held.
	deadline := time.Now().Add(5 * time.Second)
	for jwks.hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		wantInvalidToken(t, err, "concurrent unknown kid")
	}
	if got := jwks.hits.Load(); got != 1 {
		t.Fatalf("%d concurrent unknown kids made %d fetches, want 1", n, got)
	}
}

// While the issuer's JWKS is failing, the warn line saying why comes once
// per interval, not once per request.
func TestFailedJWKSFetchWarnsOncePerInterval(t *testing.T) {
	idp := newTestIdP(t)
	jwks := newRotatingJWKS(t, idp, nil)
	jwks.status.Store(http.StatusServiceUnavailable)
	clk := &fakeClock{t: time.Now()}
	v := resolvedValidator(jwks.server.URL+"/jwks.json", clk)

	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))

	token := idp.sign(t, runtimeClaims(runtimeIssuer))
	for range 5 {
		_, err := v.Validate(context.Background(), token)
		wantInvalidToken(t, err, "JWKS down")
	}
	if n := strings.Count(buf.String(), `msg="jwks fetch failed"`); n != 1 {
		t.Fatalf("5 requests logged %d fetch failures, want 1:\n%s", n, buf.String())
	}
	if n := jwks.hits.Load(); n != 1 {
		t.Fatalf("5 requests made %d fetches, want 1", n)
	}

	// After the interval the next request tries again; once the issuer is
	// back the token verifies.
	clk.Advance(minKeyRefreshInterval + time.Second)
	jwks.status.Store(0)
	if _, err := v.Validate(context.Background(), token); err != nil {
		t.Fatalf("JWKS back after the interval: %v", err)
	}
	if n := jwks.hits.Load(); n != 2 {
		t.Fatalf("after the interval: %d fetches, want 2", n)
	}
}

// A request waiting for another's fetch gives up when its own context ends,
// and the fetch itself outlives the request that started it: others may be
// waiting on it, and the attempt counts against the interval either way.
func TestFetchOutlivesItsRequestAndWaitersHonourTheirContext(t *testing.T) {
	idp := newTestIdP(t)
	release := make(chan struct{})
	jwks := newRotatingJWKS(t, idp, func() {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
	})
	c := newKeyCache(jwks.server.URL+"/jwks.json", jwks.server.Client(), time.Minute)

	// The first request starts the fetch, which the issuer holds.
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	first := make(chan error, 1)
	go func() {
		_, err := c.Get(ctx1, idp.kid)
		first <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for jwks.hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if jwks.hits.Load() == 0 {
		close(release)
		t.Fatal("the first request never fetched")
	}

	// A second request waits for that fetch, but only as long as its own
	// context lasts.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	start := time.Now()
	_, err := c.Get(ctx2, idp.kid)
	if took := time.Since(start); err == nil || took > time.Second {
		close(release)
		t.Fatalf("waiting request: err = %v after %v, want an error well under 1s", err, took)
	}

	// The first request goes away; its fetch carries on and succeeds.
	cancel1()
	time.Sleep(50 * time.Millisecond)
	close(release)
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("first request after its context was canceled: %v, want the fetch to finish", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first request never returned")
	}

	if key, err := c.Get(context.Background(), idp.kid); err != nil || key == nil {
		t.Fatalf("third request: key = %v, err = %v", key, err)
	}
	if n := jwks.hits.Load(); n != 1 {
		t.Fatalf("%d fetches, want 1", n)
	}
}
