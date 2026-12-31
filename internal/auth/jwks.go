package auth

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/validmind/atryum/internal/bodycap"
	"github.com/validmind/atryum/internal/netguard"
)

// jwk is a minimal JWK as defined in RFC 7517. We only need RSA public-key
// fields here.
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type jwkSet struct {
	Keys []jwk `json:"keys"`
}

// minKeyRefreshInterval is the least time between two fetches of one key
// cache's JWKS. A token with an unknown kid asks for a fetch, so without it
// every such token would cost a request to the issuer before its signature
// is even checked. Within the interval an unknown kid fails without a fetch;
// a rotated key is picked up by the first token after it.
const minKeyRefreshInterval = 30 * time.Second

// keyFetchTimeout bounds one JWKS fetch. The fetch doesn't stop when the
// request that started it goes away, since other requests may be waiting on
// it and the attempt counts against minKeyRefreshInterval either way.
const keyFetchTimeout = 10 * time.Second

// keyCache fetches and caches a JWKS document. It refreshes once per ttl.
// On verification failure for an unknown kid it forces a refresh so newly
// rotated keys are picked up promptly, but never more than once per
// minRefresh, and only one fetch runs at a time: requests that need a fetch
// while one is running wait for it and use its result.
type keyCache struct {
	url    string
	client *http.Client
	ttl    time.Duration
	// minRefresh is the least time between fetches (minKeyRefreshInterval).
	minRefresh time.Duration
	now        func() time.Time
	// issuer is only used to say whose keys a failed fetch was for.
	issuer string

	// fetching holds a token while a fetch runs (single flight).
	fetching chan struct{}

	mu        sync.RWMutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
	// triedAt and tryErr are the last fetch attempt's time and result.
	triedAt time.Time
	tryErr  error
}

func newKeyCache(url string, client *http.Client, ttl time.Duration) *keyCache {
	if client == nil {
		client = http.DefaultClient
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &keyCache{
		url: url, client: client, ttl: ttl,
		minRefresh: minKeyRefreshInterval, now: time.Now,
		fetching: make(chan struct{}, 1),
		keys:     map[string]*rsa.PublicKey{},
	}
}

// Get returns the RSA public key for the given key ID, refreshing the cache
// from the JWKS URL when the kid is unknown or the cache has expired, at
// most once per minRefresh.
func (c *keyCache) Get(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	c.mu.RLock()
	key, ok := c.keys[kid]
	stale := c.now().Sub(c.fetchedAt) > c.ttl
	c.mu.RUnlock()
	if ok && !stale {
		return key, nil
	}
	fetched, err := c.refreshIfDue(ctx)
	if err != nil {
		// The caller only learns "invalid token"; the operator needs the
		// reason (a refused address, a redirect, a too-large reply). Only
		// the request that made the fetch logs it, so this line comes at
		// most once per minRefresh per cache.
		if fetched {
			slog.Warn("jwks fetch failed",
				"issuer_host", netguard.HostOf(c.issuer),
				"jwks_host", netguard.HostOf(c.url),
				"reason", jwksFailureReason(err),
				"cached_key_used", ok)
		}
		// If the cached key is still usable, fall back to it rather than
		// failing every request when the IdP is briefly unreachable.
		if ok {
			return key, nil
		}
		return nil, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if k, ok := c.keys[kid]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("jwks: signing key %q not found", kid)
}

// refreshIfDue fetches the JWKS unless the last attempt was less than
// minRefresh ago, in which case it returns that attempt's error. One fetch
// runs at a time; a request that finds one running waits for it (or for its
// own context) and then sees its attempt. fetched says whether this call
// made the fetch.
func (c *keyCache) refreshIfDue(ctx context.Context) (fetched bool, err error) {
	select {
	case c.fetching <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-c.fetching }()

	c.mu.RLock()
	triedAt, tryErr := c.triedAt, c.tryErr
	c.mu.RUnlock()
	if !triedAt.IsZero() && c.now().Sub(triedAt) < c.minRefresh {
		return false, tryErr
	}

	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keyFetchTimeout)
	defer cancel()
	err = c.refresh(fetchCtx)
	c.mu.Lock()
	c.triedAt, c.tryErr = c.now(), err
	c.mu.Unlock()
	return true, err
}

func (c *keyCache) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return fmt.Errorf("jwks request: %w", err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("jwks fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &jwksStatusError{code: resp.StatusCode}
	}
	body, err := bodycap.ReadAll(resp.Body, bodycap.OAuth)
	if err != nil {
		return fmt.Errorf("jwks read: %w", err)
	}
	var set jwkSet
	if err := json.Unmarshal(body, &set); err != nil {
		return fmt.Errorf("jwks decode: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if !strings.EqualFold(k.Kty, "RSA") {
			continue
		}
		pub, err := rsaPublicKeyFromJWK(k)
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}
	c.mu.Lock()
	c.keys = keys
	c.fetchedAt = c.now()
	c.mu.Unlock()
	return nil
}

// jwksStatusError is a JWKS reply other than 200. A 3xx means a redirect
// the client didn't follow.
type jwksStatusError struct{ code int }

func (e *jwksStatusError) Error() string { return fmt.Sprintf("jwks fetch: status %d", e.code) }

// jwksFailureReason says why a JWKS fetch failed, for the log: never the
// URL's path or query, nor key material.
func jwksFailureReason(err error) string {
	var refused *netguard.RefusedError
	var status *jwksStatusError
	var syntax *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &refused):
		reason, _, _ := strings.Cut(refused.Reason, " (embedded in ")
		return "refused address: " + reason
	case errors.As(err, &status) && status.code >= 300 && status.code < 400:
		return fmt.Sprintf("redirect not followed: HTTP status %d", status.code)
	case errors.As(err, &status):
		return fmt.Sprintf("HTTP status %d", status.code)
	case errors.Is(err, bodycap.ErrTooLarge):
		return "reply too large"
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return "timed out or canceled"
	case errors.As(err, &syntax) || errors.As(err, &typeErr):
		return "reply is not a JSON key set"
	default:
		var netErr interface{ Timeout() bool }
		if errors.As(err, &netErr) && netErr.Timeout() {
			return "timed out"
		}
		return "connection failed"
	}
}

func rsaPublicKeyFromJWK(k jwk) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		return nil, fmt.Errorf("decode n: %w", err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil {
		return nil, fmt.Errorf("decode e: %w", err)
	}
	if len(eBytes) == 0 {
		return nil, fmt.Errorf("empty exponent")
	}
	if len(eBytes) > 8 {
		return nil, fmt.Errorf("invalid exponent")
	}
	// Pad eBytes to 8 bytes for binary.BigEndian.Uint64.
	padded := make([]byte, 8)
	copy(padded[8-len(eBytes):], eBytes)
	e := binary.BigEndian.Uint64(padded)
	if e == 0 || e > (1<<31-1) {
		return nil, fmt.Errorf("invalid exponent")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: int(e)}, nil
}
