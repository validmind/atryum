package mcp

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/validmind/atryum/internal/bodycap"
	"github.com/validmind/atryum/internal/config"
	"github.com/validmind/atryum/internal/netguard"
	"github.com/validmind/atryum/internal/publicerr"
	"github.com/validmind/atryum/internal/version"
	"github.com/validmind/atryum/pkg/tenant"
)

type UpstreamMode string

const (
	UpstreamModeHTTP  UpstreamMode = "http"
	UpstreamModeStdio UpstreamMode = "stdio"
)

const (
	MCPProtocolVersion2024       = "2024-11-05"
	MCPProtocolVersion2025_03_26 = "2025-03-26"
	MCPProtocolVersion2025_06_18 = "2025-06-18"
	MCPProtocolVersion2025       = "2025-11-25"
	DefaultMCPProtocolVersion    = MCPProtocolVersion2025
)

type ServerConnectionStatus string
type ServerAuthStatus string
type ServerAuthType string

const (
	ConnectionStatusUnknown        ServerConnectionStatus = "unknown"
	ConnectionStatusReady          ServerConnectionStatus = "ready"
	ConnectionStatusUnreachable    ServerConnectionStatus = "unreachable"
	ConnectionStatusDegraded       ServerConnectionStatus = "degraded"
	ConnectionStatusDisabled       ServerConnectionStatus = "disabled"
	ConnectionStatusNeedsAttention ServerConnectionStatus = "needs_attention"

	AuthStatusUnknown            ServerAuthStatus = "unknown"
	AuthStatusReady              ServerAuthStatus = "ready"
	AuthStatusMissingCredentials ServerAuthStatus = "missing_credentials"
	AuthStatusInvalid            ServerAuthStatus = "invalid"
	AuthStatusReauthNeeded       ServerAuthStatus = "reauth_needed"
	AuthStatusNotApplicable      ServerAuthStatus = "not_applicable"

	AuthTypeNone   ServerAuthType = "none"
	AuthTypeBearer ServerAuthType = "bearer_token"
	AuthTypeEnv    ServerAuthType = "env_token"
	AuthTypeHosted ServerAuthType = "hosted_or_oauth"
)

type ServerStatus struct {
	AuthType         ServerAuthType         `json:"auth_type"`
	ConnectionStatus ServerConnectionStatus `json:"connection_status"`
	AuthStatus       ServerAuthStatus       `json:"auth_status"`
	ReauthNeeded     bool                   `json:"reauth_needed"`
	LastCheckedAt    *time.Time             `json:"last_checked_at,omitempty"`
	LastCheckOK      bool                   `json:"last_check_ok"`
	LastErrorSummary *string                `json:"last_error_summary,omitempty"`
	ActionRequired   *string                `json:"action_required,omitempty"`
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

type OAuthToken struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	Scope        string
	ExpiresAt    *time.Time
}

type AuthHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type Upstream struct {
	Name               string
	EndpointSlug       string
	Mode               UpstreamMode
	BaseURL            string
	AuthToken          string
	AuthHeaders        []AuthHeader
	Timeout            time.Duration
	Command            string
	Args               []string
	Env                map[string]string
	Enabled            bool
	Status             ServerStatus
	OAuthProviderID    string
	OAuthProviderLabel string
	OAuthAuthorizeURL  string
	OAuthTokenURL      string
	OAuthClientID      string
	OAuthClientSecret  string
	OAuthScopes        string
	// CredentialError is set, by a listing only, when this server's stored
	// credentials can't be decrypted. Its credential fields are then blank:
	// show the server, but never call the upstream with it.
	CredentialError string
	// OAuthClientRegistration records HOW the OAuth client_id was obtained,
	// independent of which strategy is now driving the live flow. After DCR
	// runs, OAuthProviderID flips to oauth_pkce / oauth_client_secret
	// because that's operationally what's happening — this field preserves
	// the registration provenance so the UI can label it correctly and we
	// can act on the distinction later (e.g. "re-register" buttons).
	OAuthClientRegistration ClientRegistration

	// SessionKey, when set, keys this upstream's cached MCP session (and its
	// initialize lock) instead of Name, so callers using different
	// credentials never share a session. Set by a CredentialProvider; never
	// persisted.
	SessionKey string
	// OnUnauthorized, when set, is called synchronously when the upstream
	// answers 401 to a request made with this upstream's credential, before
	// the error reaches the caller. Set by a CredentialProvider.
	OnUnauthorized func(ctx context.Context)
	// ResolvedByProvider records that a CredentialProvider produced this
	// upstream's credential, so execution asks the provider again.
	ResolvedByProvider bool
}

// sessionKey is the key of this upstream's cached MCP session.
func (u Upstream) sessionKey() string {
	if u.SessionKey != "" {
		return u.SessionKey
	}
	return u.Name
}

type ClientRegistration string

const (
	ClientRegistrationUnknown   ClientRegistration = ""
	ClientRegistrationPreshared ClientRegistration = "preshared"
	ClientRegistrationDynamic   ClientRegistration = "dynamic"
	ClientRegistrationCIMD      ClientRegistration = "cimd"
)

type Envelope struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

func (e Envelope) IsNotification() bool {
	return strings.TrimSpace(e.Method) != "" && len(e.ID) == 0
}

func (e Envelope) IsRequest() bool {
	return strings.TrimSpace(e.Method) != "" && len(e.ID) > 0
}

func EncodeAuthHeaders(headers []AuthHeader) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for _, header := range headers {
		name := strings.TrimSpace(header.Name)
		value := strings.TrimSpace(header.Value)
		if name == "" || value == "" {
			continue
		}
		out[name] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func DecodeAuthHeaders(env map[string]string) []AuthHeader {
	if len(env) == 0 {
		return nil
	}
	out := make([]AuthHeader, 0, len(env))
	for name, value := range env {
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" || value == "" {
			continue
		}
		out = append(out, AuthHeader{Name: name, Value: value})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type ServerStore interface {
	GetServer(ctx context.Context, name string) (Upstream, error)
	GetServerByEndpointSlug(ctx context.Context, slug string) (Upstream, error)
	ListServers(ctx context.Context, filter ServerFilter) ([]Upstream, int, error)
	CountServers(ctx context.Context) (int, error)
	CreateServer(ctx context.Context, upstream Upstream) error
	// CreateServersIfEmpty creates upstreams when the context's tenant has
	// no servers, as one step: replicas calling it together create them once.
	CreateServersIfEmpty(ctx context.Context, upstreams []Upstream) error
}

type ServerFilter struct {
	Offset  uint64
	Limit   uint64
	Enabled *bool
}

var endpointSlugInvalidChars = regexp.MustCompile(`[^a-z0-9._~-]+`)

func EndpointSlug(name string) string {
	slug := strings.ToLower(strings.TrimSpace(name))
	slug = endpointSlugInvalidChars.ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-")
	if strings.Trim(slug, ".") == "" {
		return ""
	}
	return slug
}

// CredentialStore returns the OAuth access token currently stored for a
// server. It is consulted on every ResolveContext so that proxied MCP
// requests (tools/list, tools/call, forward) get the live access token
// attached. The interface is intentionally narrow — the resolver does not
// need to know about refresh tokens or expiry; that's the credential
// store's problem. The upstream is passed so the store can refresh with the
// correct token endpoint/client credentials when needed.
type CredentialStore interface {
	GetCredential(ctx context.Context, upstream Upstream) (AccessTokenView, error)
}

type AccessTokenView struct {
	AccessToken string
}

type Resolver struct {
	store       ServerStore
	credentials CredentialStore
	provider    CredentialProvider
	bootstrap   map[string]Upstream
}

// CredentialProvider decides the credential for one upstream contact. It
// receives the resolved upstream (with the server row's own token and
// headers) and returns it with the credential to use. An error aborts the
// contact. When a provider is set, the CredentialStore overlay is never
// applied. The purpose and invocation are on the context (PurposeFromContext,
// InvocationIDFromContext).
type CredentialProvider func(ctx context.Context, upstream Upstream) (Upstream, error)

type Client struct {
	httpClient *http.Client
	network    netguard.Rule
	nextID     atomic.Int64
	debug      bool

	// MCP Streamable HTTP session IDs per upstream. The transport
	// (since spec rev 2025-03-26) lets a server require an `Mcp-Session-Id`
	// header on every non-initialize request. We initialize lazily, cache
	// the id, and clear it on 404 (server-side expiry) so the next call
	// re-inits. The protocol version is kept with the session because
	// fallback may initialize older servers with 2025-03-26 while Atryum's
	// default remains newer. Stateless upstreams (those that never return
	// the header) stay as empty strings.
	sessionMu        sync.Mutex
	sessionInitLocks map[string]*sync.Mutex
	sessions         map[string]string
	sessionProtocols map[string]string
}

type InvokeResult struct {
	StatusCode int
	Body       []byte
	Failed     bool
}

type ForwardResult struct {
	StatusCode      int
	Body            []byte
	ContentType     string
	ProtocolVersion string
	SessionExpired  bool
	SessionID       string
}

type ConnectionTestResult struct {
	Ok               bool
	Message          string
	ConnectionStatus ServerConnectionStatus
	AuthStatus       ServerAuthStatus
	ReauthNeeded     bool
	LastCheckOK      bool
	LastErrorSummary *string
	ActionRequired   *string
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

func NewResolver(store ServerStore, cfg config.Config) *Resolver {
	bootstrap := make(map[string]Upstream)
	for _, u := range cfg.Upstreams {
		upstream := fromConfig(u)
		if !upstream.Enabled {
			continue
		}
		bootstrap[upstream.Name] = upstream
	}
	return &Resolver{store: store, bootstrap: bootstrap}
}

// WithCredentials returns the resolver wired up with an OAuth credential
// store. When set, ResolveContext overlays the stored access token onto
// upstream.AuthToken so that downstream HTTP requests carry it as a
// Bearer header.
func (r *Resolver) WithCredentials(credentials CredentialStore) *Resolver {
	r.credentials = credentials
	return r
}

// WithCredentialProvider makes the resolver ask p for every upstream's
// credential, replacing the CredentialStore overlay entirely.
func (r *Resolver) WithCredentialProvider(p CredentialProvider) *Resolver {
	r.provider = p
	return r
}

// HasProvider reports whether a CredentialProvider is set.
func (r *Resolver) HasProvider() bool { return r.provider != nil }

// credential applies the provider when one is set, else the overlay. The
// provider is asked about HTTP upstreams only: a stdio server has no
// request to carry a token, so a provider that refuses a caller must not
// keep them from a local server that needs none.
func (r *Resolver) credential(ctx context.Context, upstream Upstream) (Upstream, error) {
	if r.provider == nil {
		return r.overlayCredential(ctx, upstream), nil
	}
	if upstream.BaseURL == "" {
		return upstream, nil
	}
	resolved, err := r.provider(ctx, upstream)
	if err != nil {
		return Upstream{}, err
	}
	resolved.ResolvedByProvider = true
	return resolved, nil
}

func NewHTTPClient() *Client {
	return NewGuardedHTTPClient(netguard.RegisteredHost)
}

// NewGuardedHTTPClient is NewHTTPClient whose connections follow rule:
// under netguard.PublicOnly, every MCP request to an upstream (initialize,
// tools/list, tools/call, forwarded methods, their redirects) and every
// OAuth token exchange and refresh reaches only public addresses, checked
// when each connection is dialed. Stdio upstreams make no connection and are
// unaffected.
func NewGuardedHTTPClient(rule netguard.Rule) *Client {
	debug := strings.EqualFold(os.Getenv("ATRYUM_MCP_DEBUG"), "1") || strings.EqualFold(os.Getenv("ATRYUM_MCP_DEBUG"), "true")
	return &Client{httpClient: &http.Client{Transport: rule.UpstreamTransport(), CheckRedirect: netguard.SameHostRedirects}, network: rule, debug: debug, sessionInitLocks: make(map[string]*sync.Mutex), sessions: make(map[string]string), sessionProtocols: make(map[string]string)}
}

// Network is the rule the client's connections follow.
func (c *Client) Network() netguard.Rule {
	if c == nil {
		return netguard.RegisteredHost
	}
	return c.network
}

func (r *Resolver) Resolve(name string) (Upstream, error) {
	return r.ResolveContext(context.Background(), name)
}

// ResolveContext finds the upstream (Lookup) with the credential to contact
// it: the provider's, when one is set, else the stored OAuth overlay.
func (r *Resolver) ResolveContext(ctx context.Context, name string) (Upstream, error) {
	upstream, err := r.Lookup(ctx, name)
	if err != nil {
		return Upstream{}, err
	}
	return r.credential(ctx, upstream)
}

// Lookup finds an enabled upstream by name or endpoint slug, as configured:
// no credential is resolved, so no provider is asked and no stored token
// applied. For paths that need the server and never contact it.
func (r *Resolver) Lookup(ctx context.Context, name string) (Upstream, error) {
	if r.store != nil {
		upstream, err := r.store.GetServer(ctx, name)
		if err == nil {
			return upstream, nil
		}
		if err != nil && err != sql.ErrNoRows {
			return Upstream{}, err
		}
		if slug := EndpointSlug(name); slug != "" {
			upstream, err := r.store.GetServerByEndpointSlug(ctx, slug)
			if err == nil {
				return upstream, nil
			}
			if err != nil && err != sql.ErrNoRows {
				return Upstream{}, err
			}
		}
	}
	configured := r.configured(ctx)
	upstream, ok := configured[name]
	if !ok || !upstream.Enabled {
		slug := EndpointSlug(name)
		for _, candidate := range configured {
			if candidate.Enabled && EndpointSlug(candidate.Name) == slug {
				return candidate, nil
			}
		}
		return Upstream{}, publicerr.Errorf("upstream %q not configured or disabled", name)
	}
	return upstream, nil
}

// overlayCredential injects the live OAuth access token (when one is
// stored) onto upstream.AuthToken so that applyAuthHeaders adds the
// Bearer header to forwarded MCP requests. The DB never persists the
// access token onto mcp_servers.auth_token — it lives in
// oauth_credentials and is replayed on each resolve.
func (r *Resolver) overlayCredential(ctx context.Context, upstream Upstream) Upstream {
	if r.credentials == nil {
		return upstream
	}
	cred, err := r.credentials.GetCredential(ctx, upstream)
	if err != nil || strings.TrimSpace(cred.AccessToken) == "" {
		return upstream
	}
	upstream.AuthToken = cred.AccessToken
	return upstream
}

func (r *Resolver) ListAll(ctx context.Context) ([]Upstream, error) {
	if r.store != nil {
		enabled := true
		upstreams, _, err := r.store.ListServers(ctx, ServerFilter{Enabled: &enabled})
		if err != nil {
			return nil, err
		}
		if len(upstreams) > 0 {
			out := upstreams[:0]
			for _, u := range upstreams {
				if u.CredentialError != "" {
					continue // its credentials are blank; calling it would go out unauthenticated
				}
				resolved, err := r.credential(ctx, u)
				if err != nil {
					continue // the caller has no credential for this one
				}
				out = append(out, resolved)
			}
			return out, nil
		}
	}
	var result []Upstream
	for _, u := range r.configured(ctx) {
		if u.Enabled {
			resolved, err := r.credential(ctx, u)
			if err != nil {
				continue
			}
			result = append(result, resolved)
		}
	}
	return result, nil
}

// configured is the config file's [[upstreams]], which belong to the
// default tenant: they carry the config's own credentials, so another
// tenant falls back to none of them.
func (r *Resolver) configured(ctx context.Context) map[string]Upstream {
	if tenant.From(ctx) != tenant.Default {
		return nil
	}
	return r.bootstrap
}

// BootstrapIfEmpty saves the configured [[upstreams]] when the database has
// no servers. Replicas starting together on an empty database can all call
// it: one saves them, the others find them saved.
func (r *Resolver) BootstrapIfEmpty(ctx context.Context) error {
	if r.store == nil {
		return nil
	}
	configured := r.configured(ctx)
	upstreams := make([]Upstream, 0, len(configured))
	for _, upstream := range configured {
		upstreams = append(upstreams, upstream)
	}
	return r.store.CreateServersIfEmpty(ctx, upstreams)
}

func (c *Client) Invoke(ctx context.Context, upstream Upstream, tool string, input map[string]any, requestID *string) (InvokeResult, error) {
	started := time.Now()
	defer func() {
		c.debugf("upstream invoke transport=%s server=%s tool=%s duration_ms=%d", upstream.Mode, upstream.Name, tool, time.Since(started).Milliseconds())
	}()
	switch upstream.Mode {
	case UpstreamModeStdio:
		return c.invokeStdio(ctx, upstream, tool, input)
	case UpstreamModeHTTP, "":
		return c.invokeHTTP(ctx, upstream, tool, input, requestID)
	default:
		return InvokeResult{}, fmt.Errorf("unsupported upstream mode %q", upstream.Mode)
	}
}

func (c *Client) ListTools(ctx context.Context, upstream Upstream) ([]Tool, error) {
	started := time.Now()
	defer func() {
		c.debugf("upstream tools.list transport=%s server=%s duration_ms=%d", upstream.Mode, upstream.Name, time.Since(started).Milliseconds())
	}()
	switch upstream.Mode {
	case UpstreamModeStdio:
		return c.listToolsStdio(ctx, upstream)
	case UpstreamModeHTTP, "":
		return c.listToolsHTTP(ctx, upstream)
	default:
		return nil, fmt.Errorf("unsupported upstream mode %q", upstream.Mode)
	}
}

func (c *Client) ForwardEnvelope(ctx context.Context, upstream Upstream, envelope Envelope, protocolVersion string) (ForwardResult, error) {
	started := time.Now()
	defer func() {
		c.debugf("upstream forward transport=%s server=%s method=%s duration_ms=%d", upstream.Mode, upstream.Name, envelope.Method, time.Since(started).Milliseconds())
	}()
	switch upstream.Mode {
	case UpstreamModeHTTP, "":
		return c.forwardEnvelopeHTTP(ctx, upstream, envelope, protocolVersion)
	case UpstreamModeStdio:
		return ForwardResult{}, fmt.Errorf("generic stdio forwarding is not implemented")
	default:
		return ForwardResult{}, fmt.Errorf("unsupported upstream mode %q", upstream.Mode)
	}
}

func (c *Client) ExchangeOAuthCode(ctx context.Context, upstream Upstream, code string, redirectURI string, codeVerifier string) (OAuthToken, error) {
	if strings.TrimSpace(upstream.OAuthTokenURL) == "" {
		return OAuthToken{}, fmt.Errorf("oauth_token_url is required")
	}
	if strings.TrimSpace(upstream.OAuthClientID) == "" {
		return OAuthToken{}, fmt.Errorf("oauth client id is required")
	}
	if strings.TrimSpace(upstream.OAuthClientSecret) == "" && strings.TrimSpace(codeVerifier) == "" {
		return OAuthToken{}, fmt.Errorf("oauth client secret or pkce code verifier is required")
	}
	values := url.Values{}
	values.Set("grant_type", "authorization_code")
	values.Set("code", code)
	values.Set("redirect_uri", redirectURI)
	values.Set("client_id", upstream.OAuthClientID)
	if strings.TrimSpace(upstream.OAuthClientSecret) != "" {
		values.Set("client_secret", upstream.OAuthClientSecret)
	}
	if strings.TrimSpace(codeVerifier) != "" {
		values.Set("code_verifier", codeVerifier)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream.OAuthTokenURL, strings.NewReader(values.Encode()))
	if err != nil {
		return OAuthToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	c.debugf("oauth token exchange server=%s token_url=%s client_id=%s has_secret=%t has_verifier=%t redirect_uri=%s", upstream.Name, redactURLForLog(upstream.OAuthTokenURL), upstream.OAuthClientID, strings.TrimSpace(upstream.OAuthClientSecret) != "", strings.TrimSpace(codeVerifier) != "", redirectURI)
	resp, err := c.oauthHTTPClient(upstream).Do(req)
	if err != nil {
		c.debugf("oauth token exchange transport error server=%s err=%v", upstream.Name, err)
		return OAuthToken{}, netguard.TransportError(err, "the token endpoint")
	}
	defer resp.Body.Close()
	bodyBytes, err := bodycap.ReadAll(resp.Body, bodycap.OAuth)
	if err != nil {
		return OAuthToken{}, fmt.Errorf("oauth token exchange: the token endpoint's %w", err)
	}
	c.debugf("oauth token exchange response server=%s status=%d %s", upstream.Name, resp.StatusCode, oauthTokenResponseSummary(bodyBytes))
	return parseOAuthTokenResponse(resp.StatusCode, bodyBytes, "oauth token exchange")
}

func (c *Client) RefreshOAuthToken(ctx context.Context, upstream Upstream, refreshToken string) (OAuthToken, error) {
	if strings.TrimSpace(upstream.OAuthTokenURL) == "" {
		return OAuthToken{}, fmt.Errorf("oauth_token_url is required")
	}
	if strings.TrimSpace(upstream.OAuthClientID) == "" {
		return OAuthToken{}, fmt.Errorf("oauth client id is required")
	}
	if strings.TrimSpace(refreshToken) == "" {
		return OAuthToken{}, fmt.Errorf("oauth refresh token is required")
	}
	values := url.Values{}
	values.Set("grant_type", "refresh_token")
	values.Set("refresh_token", refreshToken)
	values.Set("client_id", upstream.OAuthClientID)
	if strings.TrimSpace(upstream.OAuthClientSecret) != "" {
		values.Set("client_secret", upstream.OAuthClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream.OAuthTokenURL, strings.NewReader(values.Encode()))
	if err != nil {
		return OAuthToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	c.debugf("oauth token refresh server=%s token_url=%s client_id=%s has_secret=%t", upstream.Name, redactURLForLog(upstream.OAuthTokenURL), upstream.OAuthClientID, strings.TrimSpace(upstream.OAuthClientSecret) != "")
	resp, err := c.oauthHTTPClient(upstream).Do(req)
	if err != nil {
		c.debugf("oauth token refresh transport error server=%s err=%v", upstream.Name, err)
		return OAuthToken{}, netguard.TransportError(err, "the token endpoint")
	}
	defer resp.Body.Close()
	bodyBytes, err := bodycap.ReadAll(resp.Body, bodycap.OAuth)
	if err != nil {
		return OAuthToken{}, fmt.Errorf("oauth token refresh: the token endpoint's %w", err)
	}
	c.debugf("oauth token refresh response server=%s status=%d %s", upstream.Name, resp.StatusCode, oauthTokenResponseSummary(bodyBytes))
	return parseOAuthTokenResponse(resp.StatusCode, bodyBytes, "oauth token refresh")
}

// oauthTokenRequestTimeout bounds a single token-exchange or refresh call.
// The shared c.httpClient deliberately has no timeout (it carries
// streamable-HTTP tool calls whose duration is governed by the upstream's
// own timeout), but an authorization server that never answers must not
// hang the OAuth callback and leave the connect session pending forever.
const oauthTokenRequestTimeout = 30 * time.Second

// oauthHTTPClient returns the client for token exchange and refresh. The
// token URL is usually taken from the server's metadata, so the request
// may only reach the registered upstream's host or a public address, and
// redirects aren't followed (netguard). Under netguard.PublicOnly, the
// registered host isn't trusted either.
func (c *Client) oauthHTTPClient(upstream Upstream) *http.Client {
	return c.network.Client(netguard.HostOf(upstream.BaseURL), oauthTokenRequestTimeout)
}

var oauthErrorCodePattern = regexp.MustCompile(`^[a-z_]{1,64}$`)

// OAuthErrorCode returns the OAuth "error" code from a JSON error reply when
// it is a well-formed code (lowercase letters and underscores, at most 64),
// else "". It is the only part of a remote OAuth reply that errors shown to
// the admin may carry: anything more would let an upstream that points
// Atryum at an internal URL read that URL's answer back.
func OAuthErrorCode(body []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil || !oauthErrorCodePattern.MatchString(payload.Error) {
		return ""
	}
	return payload.Error
}

func parseOAuthTokenResponse(statusCode int, bodyBytes []byte, operation string) (OAuthToken, error) {
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		Scope        string `json:"scope"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
	}
	_ = json.Unmarshal(bodyBytes, &payload)
	if statusCode >= http.StatusBadRequest || payload.Error != "" || payload.AccessToken == "" {
		// The token URL may be an internal address on the registered host,
		// so the reply is not echoed back to the admin: only the status and
		// a well-formed OAuth error code (RFC 6749 §5.2). The full reply is in
		// the debug log (ATRYUM_MCP_DEBUG).
		if code := OAuthErrorCode(bodyBytes); code != "" {
			return OAuthToken{}, fmt.Errorf("%s failed (status %d): %s", operation, statusCode, code)
		}
		if len(bytes.TrimSpace(bodyBytes)) == 0 {
			return OAuthToken{}, fmt.Errorf("%s failed with status %d (empty body)", operation, statusCode)
		}
		return OAuthToken{}, fmt.Errorf("%s failed (status %d) without a usable access token or OAuth error code", operation, statusCode)
	}
	var expiresAt *time.Time
	if payload.ExpiresIn > 0 {
		t := time.Now().UTC().Add(time.Duration(payload.ExpiresIn) * time.Second)
		expiresAt = &t
	}
	return OAuthToken{AccessToken: payload.AccessToken, RefreshToken: payload.RefreshToken, TokenType: payload.TokenType, Scope: payload.Scope, ExpiresAt: expiresAt}, nil
}

func (c *Client) TestConnection(ctx context.Context, upstream Upstream) ConnectionTestResult {
	started := time.Now()
	c.debugf("connection test start server=%s transport=%s enabled=%t target=%s auth=%s timeout_ms=%d", upstream.Name, upstream.Mode, upstream.Enabled, debugTarget(upstream), debugAuthSummary(upstream), upstream.Timeout.Milliseconds())
	var result ConnectionTestResult
	if !upstream.Enabled {
		message := "server is disabled"
		action := "enable the server before using it"
		result = ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusDisabled, AuthStatus: upstream.Status.AuthStatus, ReauthNeeded: false, LastCheckOK: false, LastErrorSummary: stringPtr(message), ActionRequired: &action}
		c.debugConnectionTestResult(upstream, result, started)
		return result
	}
	switch upstream.Mode {
	case UpstreamModeHTTP:
		result = c.testHTTP(ctx, upstream)
	case UpstreamModeStdio:
		result = c.testStdio(ctx, upstream)
	default:
		message := fmt.Sprintf("unsupported mode %q", upstream.Mode)
		result = ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusNeedsAttention, AuthStatus: AuthStatusUnknown, ReauthNeeded: false, LastCheckOK: false, LastErrorSummary: stringPtr(message)}
	}
	c.debugConnectionTestResult(upstream, result, started)
	return result
}

func (c *Client) invokeHTTP(ctx context.Context, upstream Upstream, tool string, input map[string]any, requestID *string) (InvokeResult, error) {
	if err := c.ensureHTTPSession(ctx, upstream); err != nil {
		return InvokeResult{}, err
	}
	params := map[string]any{"name": tool, "arguments": input}
	if requestID != nil && *requestID != "" {
		params["_meta"] = map[string]any{"atryumRequestId": *requestID}
	}
	body, err := json.Marshal(Envelope{JSONRPC: "2.0", ID: json.RawMessage([]byte("1")), Method: "tools/call", Params: mustRawJSON(params)})
	if err != nil {
		return InvokeResult{}, err
	}
	result, err := c.doHTTPEnvelopeWithSessionRetry(ctx, upstream, body, DefaultMCPProtocolVersion)
	if err != nil {
		return InvokeResult{}, err
	}
	if err := unauthorizedErr(result); err != nil {
		return InvokeResult{}, err
	}
	rpcResp, err := decodeRPCResponse(result, json.RawMessage([]byte("1")))
	if err != nil {
		return InvokeResult{}, err
	}
	if len(rpcResp.Error) > 0 && string(rpcResp.Error) != "null" {
		if isMissingSessionRPCError(rpcResp.Error) {
			if c.debug {
				c.debugf("upstream http tools.call missing session server=%s session=%q status=%d error=%s", upstream.Name, result.SessionID, result.StatusCode, truncateForLog(rpcResp.Error, 600))
			}
			if retryErr := c.reinitializeRequiredHTTPSession(ctx, upstream, result.SessionID); retryErr != nil {
				c.debugf("upstream http tools.call session retry init failed server=%s session=%q err=%v", upstream.Name, result.SessionID, retryErr)
				return InvokeResult{}, retryErr
			}
			result, err = c.doHTTPEnvelopeWithSessionRetry(ctx, upstream, body, DefaultMCPProtocolVersion)
			if err != nil {
				c.debugf("upstream http tools.call session retry transport failed server=%s err=%v", upstream.Name, err)
				return InvokeResult{}, err
			}
			rpcResp, err = decodeRPCResponse(result, json.RawMessage([]byte("1")))
			if err != nil {
				c.debugf("upstream http tools.call session retry decode failed server=%s status=%d err=%v", upstream.Name, result.StatusCode, err)
				return InvokeResult{}, err
			}
		}
	}
	if len(rpcResp.Error) > 0 && string(rpcResp.Error) != "null" {
		if c.debug {
			c.debugf("upstream http tools.call rpc error server=%s status=%d error=%s", upstream.Name, result.StatusCode, truncateForLog(rpcResp.Error, 600))
		}
		return InvokeResult{StatusCode: result.StatusCode, Body: rpcResp.Error, Failed: true}, nil
	}
	bodyBytes := rpcResp.Result
	if len(bodyBytes) == 0 || string(bodyBytes) == "null" {
		bodyBytes = []byte(`{"content":[{"type":"text","text":"ok"}]}`)
	}
	failed := result.StatusCode >= http.StatusBadRequest || looksLikeToolError(bodyBytes)
	c.debugf("upstream http tools.call server=%s status=%d failed=%t", upstream.Name, result.StatusCode, failed)
	return InvokeResult{StatusCode: result.StatusCode, Body: bodyBytes, Failed: failed}, nil
}

func (c *Client) listToolsHTTP(ctx context.Context, upstream Upstream) ([]Tool, error) {
	if err := c.ensureHTTPSession(ctx, upstream); err != nil {
		return nil, err
	}
	body, err := json.Marshal(Envelope{JSONRPC: "2.0", ID: json.RawMessage([]byte("1")), Method: "tools/list", Params: mustRawJSON(map[string]any{})})
	if err != nil {
		return nil, err
	}
	result, err := c.doHTTPEnvelopeWithSessionRetry(ctx, upstream, body, DefaultMCPProtocolVersion)
	if err != nil {
		return nil, err
	}
	if err := unauthorizedErr(result); err != nil {
		return nil, err
	}
	rpcResp, err := decodeRPCResponse(result, json.RawMessage([]byte("1")))
	if err != nil {
		return nil, err
	}
	if len(rpcResp.Error) > 0 && string(rpcResp.Error) != "null" {
		if isMissingSessionRPCError(rpcResp.Error) {
			if retryErr := c.reinitializeRequiredHTTPSession(ctx, upstream, result.SessionID); retryErr != nil {
				return nil, retryErr
			}
			result, err = c.doHTTPEnvelopeWithSessionRetry(ctx, upstream, body, DefaultMCPProtocolVersion)
			if err != nil {
				return nil, err
			}
			rpcResp, err = decodeRPCResponse(result, json.RawMessage([]byte("1")))
			if err != nil {
				return nil, err
			}
		}
	}
	if len(rpcResp.Error) > 0 && string(rpcResp.Error) != "null" {
		return nil, fmt.Errorf("upstream tools/list error: %s", string(rpcResp.Error))
	}
	return decodeToolsListResult(rpcResp.Result)
}

func (c *Client) forwardEnvelopeHTTP(ctx context.Context, upstream Upstream, envelope Envelope, protocolVersion string) (ForwardResult, error) {
	// "initialize" requests carry no prior session; for everything else,
	// make sure we have one so spec-compliant upstreams don't reject us.
	if envelope.Method != "initialize" {
		if err := c.ensureHTTPSession(ctx, upstream); err != nil {
			return ForwardResult{}, err
		}
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return ForwardResult{}, err
	}
	return c.doHTTPEnvelopeWithSessionRetry(ctx, upstream, body, protocolVersion)
}

func (c *Client) doHTTPEnvelopeRaw(ctx context.Context, upstream Upstream, body []byte, protocolVersion, sessionID string) (*http.Response, error) {
	endpoint := strings.TrimRight(upstream.BaseURL, "/")
	// Redirects are followed only within the upstream's own host: one to
	// another host would carry the call, and any custom auth headers, to a
	// host the admin never registered.
	client := *c.httpClient
	client.CheckRedirect = netguard.SameHostRedirects
	if upstream.Timeout > 0 {
		client.Timeout = upstream.Timeout
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if strings.TrimSpace(protocolVersion) != "" {
		req.Header.Set("MCP-Protocol-Version", protocolVersion)
	}
	if strings.TrimSpace(sessionID) != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	applyAuthHeaders(req, upstream)
	return client.Do(req)
}

func (c *Client) doHTTPEnvelope(ctx context.Context, upstream Upstream, body []byte, protocolVersion string) (ForwardResult, error) {
	sessionID := c.getSession(sessionKey(ctx, upstream))
	effectiveProtocol := protocolVersion
	if sessionID != "" {
		if sessionProtocol := c.getSessionProtocol(sessionKey(ctx, upstream)); sessionProtocol != "" {
			effectiveProtocol = sessionProtocol
		}
	}
	resp, err := c.doHTTPEnvelopeRaw(ctx, upstream, body, effectiveProtocol, sessionID)
	if err != nil {
		return ForwardResult{}, err
	}
	defer resp.Body.Close()
	sessionExpired := false
	// Capture/clear session id based on response. 404 with an existing
	// session means the server forgot us; drop it so the next call inits.
	if newSession := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); newSession != "" {
		c.setSession(sessionKey(ctx, upstream), newSession, effectiveProtocol)
	} else if resp.StatusCode == http.StatusNotFound && sessionID != "" {
		c.clearSessionIfCurrent(sessionKey(ctx, upstream), sessionID)
		sessionExpired = true
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// The credential was rejected: drop its session so the next request
		// initializes again, and tell the credential's provider first.
		if sessionID != "" {
			c.clearSessionIfCurrent(sessionKey(ctx, upstream), sessionID)
		}
		if upstream.OnUnauthorized != nil {
			upstream.OnUnauthorized(ctx)
		}
	}
	contentType := resp.Header.Get("Content-Type")
	if sessionExpired {
		bodyBytes, err := bodycap.ReadAll(resp.Body, bodycap.Result)
		if err != nil {
			return ForwardResult{}, fmt.Errorf("upstream %q: %w", upstream.Name, err)
		}
		return ForwardResult{StatusCode: resp.StatusCode, Body: bodyBytes, ContentType: contentType, ProtocolVersion: resp.Header.Get("MCP-Protocol-Version"), SessionExpired: true, SessionID: sessionID}, nil
	}
	respBody := new(bytes.Buffer)
	if _, err = respBody.ReadFrom(bodycap.Reader(resp.Body, bodycap.Result)); err != nil {
		return ForwardResult{}, fmt.Errorf("upstream %q: %w", upstream.Name, err)
	}
	return ForwardResult{StatusCode: resp.StatusCode, Body: respBody.Bytes(), ContentType: contentType, ProtocolVersion: resp.Header.Get("MCP-Protocol-Version"), SessionID: sessionID}, nil
}

func (c *Client) doHTTPEnvelopeWithSessionRetry(ctx context.Context, upstream Upstream, body []byte, protocolVersion string) (ForwardResult, error) {
	result, err := c.doHTTPEnvelope(ctx, upstream, body, protocolVersion)
	if err != nil || !result.SessionExpired {
		return result, err
	}
	if err := c.reinitializeRequiredHTTPSession(ctx, upstream, result.SessionID); err != nil {
		return ForwardResult{}, err
	}
	return c.doHTTPEnvelope(ctx, upstream, body, protocolVersion)
}

// sessionKey names an upstream's cached session by tenant and credential
// (Upstream.sessionKey): two tenants' servers can share a name, and two
// callers with different credentials the same server, and neither pair may
// share a session.
func sessionKey(ctx context.Context, upstream Upstream) string {
	return tenant.From(ctx) + "\x00" + upstream.sessionKey()
}

func (c *Client) getSession(name string) string {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	return c.sessions[name]
}

func (c *Client) getSessionInitLock(name string) *sync.Mutex {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	lock := c.sessionInitLocks[name]
	if lock == nil {
		lock = &sync.Mutex{}
		c.sessionInitLocks[name] = lock
	}
	return lock
}

func (c *Client) getSessionProtocol(name string) string {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	return c.sessionProtocols[name]
}

func (c *Client) setSession(name, id, protocolVersion string) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	c.sessions[name] = id
	c.sessionProtocols[name] = protocolVersion
}

func (c *Client) clearSession(name string) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	delete(c.sessions, name)
	delete(c.sessionProtocols, name)
}

func (c *Client) clearSessionIfCurrent(name, id string) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.sessions[name] != id {
		return
	}
	delete(c.sessions, name)
	delete(c.sessionProtocols, name)
}

func httpProtocolCandidates() []string {
	return []string{
		DefaultMCPProtocolVersion,
		MCPProtocolVersion2025_06_18,
		MCPProtocolVersion2025_03_26,
		MCPProtocolVersion2024,
	}
}

// ensureHTTPSession initializes the upstream session if not yet established,
// returning silently if the upstream is stateless (doesn't emit
// Mcp-Session-Id). Required by spec-compliant servers (e.g. Shortcut) which
// reject non-initialize requests that arrive without a session id.
func (c *Client) ensureHTTPSession(ctx context.Context, upstream Upstream) error {
	return c.ensureHTTPSessionMode(ctx, upstream, false)
}

func (c *Client) reinitializeRequiredHTTPSession(ctx context.Context, upstream Upstream, failedSessionID string) error {
	initLock := c.getSessionInitLock(sessionKey(ctx, upstream))
	initLock.Lock()
	defer initLock.Unlock()

	currentSessionID := c.getSession(sessionKey(ctx, upstream))
	if failedSessionID != "" && currentSessionID != "" && currentSessionID != failedSessionID {
		c.debugf("upstream session reinit skipped server=%s failed_session=%q current_session=%q reason=session_already_replaced", upstream.Name, failedSessionID, currentSessionID)
		return nil
	}
	if failedSessionID == "" && currentSessionID != "" {
		c.debugf("upstream session reinit skipped server=%s current_session=%q reason=session_already_exists", upstream.Name, currentSessionID)
		return nil
	}
	if failedSessionID != "" {
		c.debugf("upstream session reinit clearing server=%s session=%q", upstream.Name, failedSessionID)
		c.clearSessionIfCurrent(sessionKey(ctx, upstream), failedSessionID)
	} else {
		c.debugf("upstream session reinit clearing server=%s session=(none)", upstream.Name)
		c.clearSession(sessionKey(ctx, upstream))
	}
	return c.initializeHTTPSessionCandidates(ctx, upstream, true)
}

func (c *Client) ensureHTTPSessionMode(ctx context.Context, upstream Upstream, requireSession bool) error {
	initLock := c.getSessionInitLock(sessionKey(ctx, upstream))
	initLock.Lock()
	defer initLock.Unlock()

	if c.getSession(sessionKey(ctx, upstream)) != "" {
		return nil
	}
	return c.initializeHTTPSessionCandidates(ctx, upstream, requireSession)
}

func (c *Client) initializeHTTPSessionCandidates(ctx context.Context, upstream Upstream, requireSession bool) error {
	var lastErr error
	for _, protocolVersion := range httpProtocolCandidates() {
		c.debugf("upstream session initialize attempt server=%s protocol=%s require_session=%t", upstream.Name, protocolVersion, requireSession)
		hadSession, err := c.initializeHTTPSession(ctx, upstream, protocolVersion)
		if err != nil {
			lastErr = err
			c.debugf("upstream session initialize failed server=%s protocol=%s err=%v", upstream.Name, protocolVersion, err)
			if isProtocolNegotiationError(err) {
				c.debugf("upstream session initialize trying fallback server=%s rejected_protocol=%s", upstream.Name, protocolVersion)
				continue
			}
			return err
		}
		if !requireSession || hadSession {
			c.debugf("upstream session initialize accepted server=%s protocol=%s had_session=%t", upstream.Name, protocolVersion, hadSession)
			return nil
		}
		lastErr = fmt.Errorf("upstream initialize using MCP %s did not return Mcp-Session-Id", protocolVersion)
		c.debugf("upstream session initialize rejected server=%s protocol=%s reason=missing_session_id", upstream.Name, protocolVersion)
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("upstream initialize failed")
}

func (c *Client) initializeHTTPSession(ctx context.Context, upstream Upstream, protocolVersion string) (bool, error) {
	c.debugf("connection test http initialize server=%s url=%s protocol=%s auth=%s", upstream.Name, redactURLForLog(upstream.BaseURL), protocolVersion, debugAuthSummary(upstream))
	initBody, err := json.Marshal(Envelope{
		JSONRPC: "2.0",
		ID:      json.RawMessage([]byte("1")),
		Method:  "initialize",
		Params: mustRawJSON(map[string]any{
			"protocolVersion": protocolVersion,
			"clientInfo":      map[string]any{"name": "atryum", "version": version.Version},
			"capabilities":    map[string]any{},
		}),
	})
	if err != nil {
		c.debugf("connection test http marshal error server=%s err=%v", upstream.Name, err)
		return false, err
	}
	// doHTTPEnvelope reads the Mcp-Session-Id response header and stores it.
	result, err := c.doHTTPEnvelope(ctx, upstream, initBody, protocolVersion)
	if err != nil {
		c.debugf("connection test http transport error server=%s err=%v", upstream.Name, err)
		return false, err
	}
	if c.debug {
		c.debugf("connection test http response server=%s status=%d content_type=%q protocol=%q body=%s", upstream.Name, result.StatusCode, result.ContentType, result.ProtocolVersion, truncateForLog(result.Body, 600))
	}
	if result.StatusCode >= http.StatusBadRequest {
		c.clearSession(sessionKey(ctx, upstream))
		err := fmt.Errorf("upstream initialize using MCP %s failed: http %d: %s", protocolVersion, result.StatusCode, extractForwardResultErrorDetail(result, json.RawMessage([]byte("1"))))
		if result.StatusCode == http.StatusUnauthorized {
			err = publicerr.Wrap(err, unauthorizedPublicMessage)
		}
		return false, err
	}
	resultBody, err := DecodeJSONRPCPayload(result, json.RawMessage([]byte("1")))
	if err != nil {
		c.clearSession(sessionKey(ctx, upstream))
		return false, fmt.Errorf("upstream initialize using MCP %s returned invalid JSON-RPC: %w", protocolVersion, err)
	}
	if len(bytes.TrimSpace(resultBody)) > 0 {
		var rpcResp rpcResponse
		if err := json.Unmarshal(resultBody, &rpcResp); err != nil {
			c.clearSession(sessionKey(ctx, upstream))
			return false, fmt.Errorf("upstream initialize using MCP %s returned invalid JSON-RPC: %w", protocolVersion, err)
		}
		if len(rpcResp.Error) > 0 && string(rpcResp.Error) != "null" {
			c.clearSession(sessionKey(ctx, upstream))
			return false, fmt.Errorf("upstream initialize using MCP %s error: %s", protocolVersion, rpcErrorDetail(rpcResp.Error))
		}
	}
	// Spec requires the client to send notifications/initialized after a
	// successful initialize. Stateless servers ignore it; stateful ones need
	// it to mark the session usable.
	hadSession := c.getSession(sessionKey(ctx, upstream)) != ""
	if hadSession {
		notifyBody, err := json.Marshal(Envelope{JSONRPC: "2.0", Method: "notifications/initialized", Params: mustRawJSON(map[string]any{})})
		if err == nil {
			_, _ = c.doHTTPEnvelope(ctx, upstream, notifyBody, protocolVersion)
		}
	}
	return hadSession, nil
}

// unauthorizedErr says plainly that the upstream rejected the credential. A
// 401 usually has no JSON-RPC body, so decoding it would only report
// "unexpected end of JSON input", which tells the caller nothing. An agent
// is told only that the credential was rejected (unauthorizedPublicMessage):
// the upstream's own reply stays in the error, for the operator and the log.
func unauthorizedErr(result ForwardResult) error {
	if result.StatusCode != http.StatusUnauthorized {
		return nil
	}
	err := fmt.Errorf("the upstream rejected the credential (HTTP 401): %s", extractForwardResultErrorDetail(result, json.RawMessage([]byte("1"))))
	return publicerr.Wrap(err, unauthorizedPublicMessage)
}

// unauthorizedPublicMessage is what an agent sees when the upstream rejects
// the credential Atryum sent it.
const unauthorizedPublicMessage = "the upstream rejected the credential (HTTP 401)"

func decodeRPCResponse(result ForwardResult, expectedID json.RawMessage) (rpcResponse, error) {
	body, err := DecodeJSONRPCPayload(result, expectedID)
	if err != nil {
		return rpcResponse{}, err
	}
	var rpcResp rpcResponse
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return rpcResponse{}, err
	}
	return rpcResp, nil
}

// DecodeJSONRPCPayload returns the JSON-RPC response payload from a raw
// upstream transport result. Plain JSON bodies are already one payload; SSE
// bodies are scanned for the response event matching expectedID, skipping
// notifications and joining multi-line data fields according to the SSE spec.
func DecodeJSONRPCPayload(result ForwardResult, expectedID json.RawMessage) ([]byte, error) {
	if strings.Contains(strings.ToLower(result.ContentType), "text/event-stream") {
		return extractSSEJSONRPCResponse(bytes.NewReader(result.Body), expectedID)
	}
	return result.Body, nil
}

func extractForwardResultErrorDetail(result ForwardResult, expectedID json.RawMessage) string {
	if body, err := DecodeJSONRPCPayload(result, expectedID); err == nil && len(bytes.TrimSpace(body)) > 0 {
		return extractErrorDetail(body)
	}
	return extractErrorDetail(result.Body)
}

func (c *Client) invokeStdio(ctx context.Context, upstream Upstream, tool string, input map[string]any) (InvokeResult, error) {
	if upstream.Command == "" {
		return InvokeResult{}, fmt.Errorf("stdio upstream %q missing command", upstream.Name)
	}
	cmd := exec.CommandContext(ctx, upstream.Command, upstream.Args...)
	cmd.Env = c.stdioEnv(upstream)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return InvokeResult{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return InvokeResult{}, err
	}
	stderr := new(lockedBuffer)
	cmd.Stderr = stderr
	cmd.WaitDelay = stdioWaitDelay
	if err := cmd.Start(); err != nil {
		return InvokeResult{}, err
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	reader := bufio.NewReader(stdout)
	initID := c.nextRPCID()
	if err := writeRPC(stdin, initID, "initialize", map[string]any{
		"protocolVersion": DefaultMCPProtocolVersion,
		"clientInfo":      map[string]any{"name": "atryum", "version": version.Version},
		"capabilities":    map[string]any{},
	}); err != nil {
		return InvokeResult{}, err
	}
	if _, err := readStdioRPC(cmd, reader, initID); err != nil {
		return InvokeResult{}, err
	}
	_ = writeRPC(stdin, c.nextRPCID(), "notifications/initialized", map[string]any{})
	callID := c.nextRPCID()
	if err := writeRPC(stdin, callID, "tools/call", map[string]any{
		"name":      tool,
		"arguments": input,
	}); err != nil {
		return InvokeResult{}, err
	}
	resp, err := readStdioRPC(cmd, reader, callID)
	if err != nil {
		if stderr.Len() > 0 && !errors.Is(err, bodycap.ErrTooLarge) {
			return InvokeResult{}, fmt.Errorf("stdio upstream error: %s", strings.TrimSpace(stderr.String()))
		}
		return InvokeResult{}, err
	}
	if len(resp.Error) > 0 && string(resp.Error) != "null" {
		return InvokeResult{StatusCode: http.StatusBadGateway, Body: resp.Error, Failed: true}, nil
	}
	body := resp.Result
	if len(body) == 0 {
		body = []byte(`{"ok":true}`)
	}
	return InvokeResult{StatusCode: http.StatusOK, Body: body, Failed: looksLikeToolError(body)}, nil
}

func (c *Client) listToolsStdio(ctx context.Context, upstream Upstream) ([]Tool, error) {
	if upstream.Command == "" {
		return nil, fmt.Errorf("stdio upstream %q missing command", upstream.Name)
	}
	cmd := exec.CommandContext(ctx, upstream.Command, upstream.Args...)
	cmd.Env = c.stdioEnv(upstream)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := new(lockedBuffer)
	cmd.Stderr = stderr
	cmd.WaitDelay = stdioWaitDelay
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()
	reader := bufio.NewReader(stdout)
	initID := c.nextRPCID()
	if err := writeRPC(stdin, initID, "initialize", map[string]any{
		"protocolVersion": DefaultMCPProtocolVersion,
		"clientInfo":      map[string]any{"name": "atryum", "version": version.Version},
		"capabilities":    map[string]any{},
	}); err != nil {
		return nil, err
	}
	if _, err := readStdioRPC(cmd, reader, initID); err != nil {
		return nil, err
	}
	_ = writeRPC(stdin, c.nextRPCID(), "notifications/initialized", map[string]any{})
	listID := c.nextRPCID()
	if err := writeRPC(stdin, listID, "tools/list", map[string]any{}); err != nil {
		return nil, err
	}
	resp, err := readStdioRPC(cmd, reader, listID)
	if err != nil {
		if stderr.Len() > 0 && !errors.Is(err, bodycap.ErrTooLarge) {
			return nil, fmt.Errorf("stdio upstream error: %s", strings.TrimSpace(stderr.String()))
		}
		return nil, err
	}
	if len(resp.Error) > 0 && string(resp.Error) != "null" {
		return nil, fmt.Errorf("tools/list error: %s", string(resp.Error))
	}
	return decodeToolsListResult(resp.Result)
}

func FromConfig(cfg config.UpstreamConfig) Upstream {
	return fromConfig(cfg)
}

func fromConfig(u config.UpstreamConfig) Upstream {
	mode := UpstreamModeHTTP
	if u.Mode != "" {
		mode = UpstreamMode(u.Mode)
	}
	upstream := Upstream{
		Name:              u.Name,
		Mode:              mode,
		BaseURL:           strings.TrimRight(u.BaseURL, "/"),
		AuthToken:         u.AuthToken,
		Timeout:           time.Duration(u.TimeoutSeconds) * time.Second,
		Command:           u.Command,
		Args:              append([]string(nil), u.Args...),
		Env:               cloneMap(u.Env),
		Enabled:           u.Enabled,
		OAuthClientID:     strings.TrimSpace(u.OAuthClientID),
		OAuthClientSecret: u.OAuthClientSecret,
		OAuthAuthorizeURL: strings.TrimSpace(u.OAuthAuthorizeURL),
		OAuthTokenURL:     strings.TrimSpace(u.OAuthTokenURL),
		OAuthScopes:       strings.TrimSpace(u.OAuthScopes),
	}
	if strings.TrimSpace(u.OAuthClientID) != "" {
		// Bootstrapped pre-shared client — record provenance so the UI
		// can label it and so subsequent saves don't re-flip provenance.
		upstream.OAuthClientRegistration = ClientRegistrationPreshared
	}
	upstream.Status = inferInitialStatus(upstream)
	return upstream
}

func inferInitialStatus(upstream Upstream) ServerStatus {
	authType := inferAuthType(upstream)
	authStatus := inferAuthStatus(upstream, authType)
	connectionStatus := ConnectionStatusUnknown
	if !upstream.Enabled {
		connectionStatus = ConnectionStatusDisabled
	}
	actionRequired := inferActionRequired(upstream, authStatus)
	return ServerStatus{
		AuthType:         authType,
		ConnectionStatus: connectionStatus,
		AuthStatus:       authStatus,
		ReauthNeeded:     authStatus == AuthStatusReauthNeeded,
		LastCheckOK:      false,
		ActionRequired:   actionRequired,
	}
}

func inferAuthType(upstream Upstream) ServerAuthType {
	if upstream.Mode == UpstreamModeHTTP {
		if strings.TrimSpace(upstream.OAuthAuthorizeURL) != "" && strings.TrimSpace(upstream.OAuthTokenURL) != "" {
			return AuthTypeHosted
		}
		if strings.TrimSpace(upstream.AuthToken) != "" {
			return AuthTypeBearer
		}
		return AuthTypeHosted
	}
	if hasCredentialEnv(upstream.Env) {
		return AuthTypeEnv
	}
	return AuthTypeNone
}

func inferAuthStatus(upstream Upstream, authType ServerAuthType) ServerAuthStatus {
	switch upstream.Mode {
	case UpstreamModeHTTP:
		if strings.TrimSpace(upstream.BaseURL) == "" {
			return AuthStatusUnknown
		}
		if strings.TrimSpace(upstream.OAuthAuthorizeURL) != "" && strings.TrimSpace(upstream.OAuthTokenURL) != "" {
			return AuthStatusMissingCredentials
		}
		if authType == AuthTypeBearer && strings.TrimSpace(upstream.AuthToken) == "" {
			return AuthStatusMissingCredentials
		}
		return AuthStatusUnknown
	case UpstreamModeStdio:
		if strings.TrimSpace(upstream.Command) == "" {
			return AuthStatusUnknown
		}
		if authType == AuthTypeEnv && !hasCredentialEnv(upstream.Env) {
			return AuthStatusMissingCredentials
		}
		return AuthStatusUnknown
	default:
		return AuthStatusUnknown
	}
}

func inferActionRequired(upstream Upstream, authStatus ServerAuthStatus) *string {
	if !upstream.Enabled {
		message := "enable the server to use it"
		return &message
	}
	if strings.TrimSpace(upstream.OAuthAuthorizeURL) != "" && strings.TrimSpace(upstream.OAuthTokenURL) != "" && authStatus != AuthStatusReady {
		message := "connect this server to complete OAuth"
		return &message
	}
	if authStatus == AuthStatusMissingCredentials {
		if upstream.Mode == UpstreamModeHTTP {
			message := "add credentials or verify the hosted server auth flow"
			return &message
		}
		message := "add required credential environment variables"
		return &message
	}
	return nil
}

func (c *Client) testHTTP(ctx context.Context, upstream Upstream) ConnectionTestResult {
	if strings.TrimSpace(upstream.BaseURL) == "" {
		message := "missing base_url"
		action := "set base_url for this server"
		c.debugf("connection test http validation server=%s err=%q action=%q", upstream.Name, message, action)
		return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusNeedsAttention, AuthStatus: AuthStatusUnknown, LastCheckOK: false, LastErrorSummary: &message, ActionRequired: &action}
	}
	if strings.TrimSpace(upstream.OAuthAuthorizeURL) != "" && strings.TrimSpace(upstream.AuthToken) == "" {
		message := "oauth connection required"
		action := "connect this server"
		c.debugf("connection test http validation server=%s err=%q action=%q oauth_authorize_url=%s oauth_token_url=%s", upstream.Name, message, action, redactURLForLog(upstream.OAuthAuthorizeURL), redactURLForLog(upstream.OAuthTokenURL))
		return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusNeedsAttention, AuthStatus: AuthStatusMissingCredentials, ReauthNeeded: false, LastCheckOK: false, LastErrorSummary: &message, ActionRequired: &action}
	}
	if err := c.ensureHTTPSession(ctx, upstream); err != nil {
		message := err.Error()
		switch {
		case strings.Contains(message, "http 401"), strings.Contains(message, "http 403"):
			action := "refresh or reconnect credentials"
			return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusNeedsAttention, AuthStatus: AuthStatusInvalid, ReauthNeeded: true, LastCheckOK: false, LastErrorSummary: &message, ActionRequired: &action}
		case strings.Contains(message, "http "):
			return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusDegraded, AuthStatus: AuthStatusUnknown, LastCheckOK: false, LastErrorSummary: &message}
		default:
			return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusUnreachable, AuthStatus: AuthStatusUnknown, LastCheckOK: false, LastErrorSummary: &message}
		}
	}
	message := "http initialize ok"
	return ConnectionTestResult{Ok: true, Message: message, ConnectionStatus: ConnectionStatusReady, AuthStatus: AuthStatusReady, ReauthNeeded: false, LastCheckOK: true}
}

func (c *Client) testStdio(ctx context.Context, upstream Upstream) ConnectionTestResult {
	if strings.TrimSpace(upstream.Command) == "" {
		message := "missing command"
		action := "set a command for this stdio server"
		c.debugf("connection test stdio validation server=%s err=%q action=%q", upstream.Name, message, action)
		return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusNeedsAttention, AuthStatus: AuthStatusUnknown, LastCheckOK: false, LastErrorSummary: &message, ActionRequired: &action}
	}
	if strings.Contains(strings.ToLower(upstream.Name), "shortcut") && !hasCredentialEnv(upstream.Env) && !hasPassthroughCredential(upstream.Env) {
		message := "missing credential environment variable"
		action := "add the required API token env var"
		c.debugf("connection test stdio validation server=%s err=%q action=%q env_keys=%s", upstream.Name, message, action, strings.Join(debugMapKeys(upstream.Env), ","))
		return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusNeedsAttention, AuthStatus: AuthStatusMissingCredentials, LastCheckOK: false, LastErrorSummary: &message, ActionRequired: &action}
	}
	c.debugf("connection test stdio initialize server=%s command=%q args=%s env_keys=%s", upstream.Name, upstream.Command, strings.Join(redactArgsForLog(upstream.Args), " "), strings.Join(debugMapKeys(upstream.Env), ","))
	cmd := exec.CommandContext(ctx, upstream.Command, upstream.Args...)
	cmd.Env = c.stdioEnv(upstream)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		message := err.Error()
		return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusUnreachable, AuthStatus: AuthStatusUnknown, LastCheckOK: false, LastErrorSummary: &message}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		message := err.Error()
		return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusUnreachable, AuthStatus: AuthStatusUnknown, LastCheckOK: false, LastErrorSummary: &message}
	}
	stderr := new(lockedBuffer)
	cmd.Stderr = stderr
	cmd.WaitDelay = stdioWaitDelay
	if err := cmd.Start(); err != nil {
		message := err.Error()
		return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusUnreachable, AuthStatus: AuthStatusUnknown, LastCheckOK: false, LastErrorSummary: &message}
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()
	reader := bufio.NewReader(stdout)
	initID := c.nextRPCID()
	if err := writeRPC(stdin, initID, "initialize", map[string]any{
		"protocolVersion": DefaultMCPProtocolVersion,
		"clientInfo":      map[string]any{"name": "atryum", "version": version.Version},
		"capabilities":    map[string]any{},
	}); err != nil {
		message := err.Error()
		return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusUnreachable, AuthStatus: AuthStatusUnknown, LastCheckOK: false, LastErrorSummary: &message}
	}
	if _, err := readStdioRPC(cmd, reader, initID); err != nil {
		message := err.Error()
		if stderr.Len() > 0 && !errors.Is(err, bodycap.ErrTooLarge) {
			message = strings.TrimSpace(stderr.String())
		}
		action := classifyActionRequired(message)
		authStatus, reauth := classifyAuthFailure(message)
		return ConnectionTestResult{Ok: false, Message: message, ConnectionStatus: ConnectionStatusNeedsAttention, AuthStatus: authStatus, ReauthNeeded: reauth, LastCheckOK: false, LastErrorSummary: &message, ActionRequired: action}
	}
	return ConnectionTestResult{Ok: true, Message: "stdio initialize ok", ConnectionStatus: ConnectionStatusReady, AuthStatus: AuthStatusReady, ReauthNeeded: false, LastCheckOK: true}
}

func extractSSEJSONRPCResponse(r io.Reader, expectedID json.RawMessage) ([]byte, error) {
	scanner := bufio.NewScanner(r)
	// A line holds a whole result plus its "data: " prefix.
	scanner.Buffer(make([]byte, 1024*1024), int(bodycap.Result)+64)
	var dataLines []string
	flush := func() ([]byte, bool) {
		if len(dataLines) == 0 {
			return nil, false
		}
		payload := []byte(strings.Join(dataLines, "\n"))
		dataLines = nil
		match := classifyJSONRPCResponsePayload(payload, expectedID)
		if match == jsonRPCResponseIDMatch || match == jsonRPCResponseNullIDError {
			return payload, true
		}
		return nil, false
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if payload, ok := flush(); ok {
				return payload, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			field = line
			value = ""
		} else if strings.HasPrefix(value, " ") {
			value = strings.TrimPrefix(value, " ")
		}
		if field == "data" {
			dataLines = append(dataLines, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if payload, ok := flush(); ok {
		return payload, nil
	}
	return nil, fmt.Errorf("no JSON-RPC response in SSE stream")
}

type jsonRPCResponseMatch int

const (
	jsonRPCResponseNoMatch jsonRPCResponseMatch = iota
	jsonRPCResponseIDMatch
	jsonRPCResponseNullIDError
)

func classifyJSONRPCResponsePayload(payload []byte, expectedID json.RawMessage) jsonRPCResponseMatch {
	var message map[string]json.RawMessage
	if err := json.Unmarshal(payload, &message); err != nil {
		return jsonRPCResponseNoMatch
	}
	id, hasID := message["id"]
	if !hasID {
		return jsonRPCResponseNoMatch
	}
	_, hasResult := message["result"]
	_, hasError := message["error"]
	if !hasResult && !hasError {
		return jsonRPCResponseNoMatch
	}
	if hasError && jsonRawIsNull(id) {
		return jsonRPCResponseNullIDError
	}
	if len(bytes.TrimSpace(expectedID)) == 0 {
		return jsonRPCResponseNoMatch
	}
	if jsonRPCIDsMatch(id, expectedID) {
		return jsonRPCResponseIDMatch
	}
	return jsonRPCResponseNoMatch
}

func jsonRPCIDsMatch(a, b json.RawMessage) bool {
	if jsonRawEqual(a, b) {
		return true
	}
	av, aok := jsonIDComparable(a)
	bv, bok := jsonIDComparable(b)
	return aok && bok && av == bv
}

func jsonRawIsNull(raw json.RawMessage) bool {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
	}
	return bytes.Equal(compact.Bytes(), []byte("null"))
}

func jsonIDComparable(raw json.RawMessage) (string, bool) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	switch v := value.(type) {
	case string:
		return v, true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	default:
		return "", false
	}
}

func jsonRawEqual(a, b json.RawMessage) bool {
	var compactA bytes.Buffer
	if err := json.Compact(&compactA, a); err != nil {
		return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
	}
	var compactB bytes.Buffer
	if err := json.Compact(&compactB, b); err != nil {
		return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
	}
	return bytes.Equal(compactA.Bytes(), compactB.Bytes())
}

func extractErrorDetail(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var rpcResp struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &rpcResp); err == nil && rpcResp.Error != nil && rpcResp.Error.Message != "" {
		return rpcResp.Error.Message
	}
	var plain struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &plain); err == nil && plain.Message != "" {
		return plain.Message
	}
	trimmed := strings.TrimSpace(string(body))
	if len(trimmed) > 200 {
		trimmed = trimmed[:200] + "..."
	}
	return trimmed
}

func rpcErrorDetail(body json.RawMessage) string {
	if len(body) == 0 || string(body) == "null" {
		return ""
	}
	var rpcErr struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &rpcErr); err == nil && strings.TrimSpace(rpcErr.Message) != "" {
		if rpcErr.Code != 0 {
			return fmt.Sprintf(`{"code":%d,"message":%q}`, rpcErr.Code, rpcErr.Message)
		}
		return rpcErr.Message
	}
	return strings.TrimSpace(string(body))
}

func isProtocolNegotiationError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "protocol")
}

func isMissingSessionRPCError(body json.RawMessage) bool {
	lower := strings.ToLower(rpcErrorDetail(body))
	return strings.Contains(lower, "session") && strings.Contains(lower, "no session")
}

func classifyAuthFailure(message string) (ServerAuthStatus, bool) {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "unauthorized"), strings.Contains(lower, "forbidden"), strings.Contains(lower, "invalid token"):
		return AuthStatusInvalid, true
	case strings.Contains(lower, "login"), strings.Contains(lower, "reauth"), strings.Contains(lower, "expired"):
		return AuthStatusReauthNeeded, true
	case strings.Contains(lower, "token"), strings.Contains(lower, "credential"), strings.Contains(lower, "api key"):
		return AuthStatusMissingCredentials, false
	default:
		return AuthStatusUnknown, false
	}
}

func classifyActionRequired(message string) *string {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "unauthorized"), strings.Contains(lower, "forbidden"), strings.Contains(lower, "invalid token"):
		action := "refresh or replace credentials"
		return &action
	case strings.Contains(lower, "expired"), strings.Contains(lower, "reauth"), strings.Contains(lower, "login"):
		action := "reauthenticate with the upstream service"
		return &action
	case strings.Contains(lower, "token"), strings.Contains(lower, "credential"), strings.Contains(lower, "api key"):
		action := "add required credentials"
		return &action
	default:
		return nil
	}
}

func applyAuthHeaders(req *http.Request, upstream Upstream) {
	if strings.TrimSpace(upstream.AuthToken) != "" {
		req.Header.Set("Authorization", "Bearer "+upstream.AuthToken)
	}
	for _, header := range upstream.AuthHeaders {
		name := strings.TrimSpace(header.Name)
		value := strings.TrimSpace(header.Value)
		if name == "" || value == "" {
			continue
		}
		req.Header.Set(name, value)
	}
}

// hasPassthroughCredential reports whether the passthrough list names a
// credential-looking variable the host has set, so a token the server gets
// from the host counts like one set in its env.
func hasPassthroughCredential(env map[string]string) bool {
	for _, name := range stdioPassthroughNames(env) {
		if !stdioSecretLookingName(name) || stdioRefusedPassthrough(name) {
			continue
		}
		if v, ok := os.LookupEnv(name); ok && v != "" {
			return true
		}
	}
	return false
}

func hasCredentialEnv(env map[string]string) bool {
	for key, value := range env {
		upper := strings.ToUpper(key)
		if value == "" {
			continue
		}
		if strings.Contains(upper, "TOKEN") || strings.Contains(upper, "KEY") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "PASSWORD") {
			return true
		}
	}
	return false
}

func stringPtr(v string) *string { return &v }

func writeRPC(w interface{ Write([]byte) (int, error) }, id int64, method string, params map[string]any) error {
	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	if strings.HasPrefix(method, "notifications/") {
		delete(msg, "id")
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// readRPC returns the stdio reply to request wantID. Lines that aren't JSON,
// notifications and replies carrying another id are skipped; an error with
// a null id (the server couldn't read the request) is returned as the reply.
// A line longer than bodycap.Result fails the call.
func readRPC(reader *bufio.Reader, wantID int64) (rpcResponse, error) {
	want := json.RawMessage(strconv.FormatInt(wantID, 10))
	for {
		line, err := readLine(reader, bodycap.Result)
		if err != nil {
			return rpcResponse{}, err
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		switch classifyJSONRPCResponsePayload(line, want) {
		case jsonRPCResponseIDMatch, jsonRPCResponseNullIDError:
		default:
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		return resp, nil
	}
}

// stdioStderrCap is how much of a stdio server's stderr is kept for error
// messages. The rest is read and dropped, so a noisy server can neither grow
// the gateway's memory nor put megabytes into a call's error.
const stdioStderrCap = 64 << 10

// stderrTruncatedNote ends the stderr text when some of it was dropped.
const stderrTruncatedNote = "…[stderr truncated]"

// lockedBuffer collects the first stdioStderrCap bytes of a stdio server's
// stderr. os/exec copies into it from its own goroutine until Wait, while an
// error path reads it before Wait.
type lockedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	truncated bool
}

// Write keeps what fits under the cap and drops the rest, but always reports
// the whole of p as written: an error would stop os/exec's copy and leave the
// server blocked on a full stderr pipe.
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	keep := p
	if room := stdioStderrCap - b.buf.Len(); len(keep) > room {
		keep = keep[:room]
		b.truncated = true
	}
	b.buf.Write(keep)
	return len(p), nil
}

func (b *lockedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

// String returns the kept stderr, ending with stderrTruncatedNote when some
// was dropped.
func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.truncated {
		return b.buf.String()
	}
	// The cut may split a UTF-8 character.
	return strings.ToValidUTF8(b.buf.String(), "") + "\n" + stderrTruncatedNote
}

// stdioWaitDelay bounds how long Wait waits for a stdio server's output pipes
// once the server has exited or been killed: a grandchild it started can hold
// them open long after.
const stdioWaitDelay = 2 * time.Second

// readStdioRPC is readRPC for a running stdio server. When the read fails, for
// an oversized reply above all, the server is killed: it may be blocked
// writing the rest of that reply into a pipe nobody reads, and would otherwise
// hold the call until its timeout.
func readStdioRPC(cmd *exec.Cmd, reader *bufio.Reader, wantID int64) (rpcResponse, error) {
	resp, err := readRPC(reader, wantID)
	if err != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return resp, err
}

// readLine reads one newline-terminated line of at most max bytes.
func readLine(reader *bufio.Reader, max int64) ([]byte, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if int64(len(line)+len(chunk)) > max {
			return nil, fmt.Errorf("stdio upstream: %w (%d bytes)", bodycap.ErrTooLarge, max)
		}
		line = append(line, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, err
	}
}

func looksLikeToolError(body []byte) bool {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	if isErr, ok := payload["isError"].(bool); ok && isErr {
		return true
	}
	if content, ok := payload["content"].([]any); ok {
		for _, item := range content {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if isErr, ok := obj["isError"].(bool); ok && isErr {
				return true
			}
		}
	}
	return false
}

func decodeToolsListResult(result json.RawMessage) ([]Tool, error) {
	var payload struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(result, &payload); err == nil && payload.Tools != nil {
		return payload.Tools, nil
	}
	var bare []Tool
	if err := json.Unmarshal(result, &bare); err == nil {
		return bare, nil
	}
	return nil, fmt.Errorf("unsupported tools/list result shape")
}

func (c *Client) nextRPCID() int64 {
	return c.nextID.Add(1)
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mustRawJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func (c *Client) debugf(format string, args ...any) {
	if !c.debug {
		return
	}
	// Error text and upstream replies can carry a credential back; mask
	// it in the whole line.
	log.Print("[mcp] " + RedactSecretsForLog(fmt.Sprintf(format, args...)))
}

func (c *Client) debugConnectionTestResult(upstream Upstream, result ConnectionTestResult, started time.Time) {
	c.debugf("connection test result server=%s transport=%s ok=%t connection_status=%s auth_status=%s reauth_needed=%t last_check_ok=%t action_required=%q message=%q duration_ms=%d", upstream.Name, upstream.Mode, result.Ok, result.ConnectionStatus, result.AuthStatus, result.ReauthNeeded, result.LastCheckOK, debugStringPtr(result.ActionRequired), result.Message, time.Since(started).Milliseconds())
}

func debugTarget(upstream Upstream) string {
	switch upstream.Mode {
	case UpstreamModeHTTP:
		return redactURLForLog(upstream.BaseURL)
	case UpstreamModeStdio:
		return strings.TrimSpace(strings.Join(append([]string{upstream.Command}, redactArgsForLog(upstream.Args)...), " "))
	default:
		return ""
	}
}

func debugAuthSummary(upstream Upstream) string {
	return fmt.Sprintf("has_bearer=%t auth_headers=%s env_credential=%t oauth_provider=%q oauth_client_id=%t oauth_secret=%t oauth_registration=%q",
		strings.TrimSpace(upstream.AuthToken) != "",
		strings.Join(debugAuthHeaderNames(upstream.AuthHeaders), ","),
		hasCredentialEnv(upstream.Env),
		upstream.OAuthProviderID,
		strings.TrimSpace(upstream.OAuthClientID) != "",
		strings.TrimSpace(upstream.OAuthClientSecret) != "",
		upstream.OAuthClientRegistration,
	)
}

func debugAuthHeaderNames(headers []AuthHeader) []string {
	names := make([]string, 0, len(headers))
	for _, header := range headers {
		name := strings.TrimSpace(header.Name)
		if name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func debugMapKeys(in map[string]string) []string {
	keys := make([]string, 0, len(in))
	for key := range in {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func debugStringPtr(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
