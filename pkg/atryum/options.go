package atryum

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/netguard"
	"github.com/validmind/atryum/internal/store"
	"github.com/validmind/atryum/pkg/authz"
	"github.com/validmind/atryum/pkg/migrations"
	"github.com/validmind/atryum/pkg/tenant"
)

// The types an embedding program's decider and event hook work with. They
// are aliases, so the invocation service uses them without conversion.
type (
	// Decider decides every tool call; see WithDecider.
	Decider = invocation.Decider
	// ToolCall is the call a Decider is asked about.
	ToolCall = invocation.ToolCall
	// Decision is a Decider's result.
	Decision = invocation.Decision
	// Explanation is a Decider's account of a decision (Decision.Explanation,
	// Approval.Explanation), rendered for the agent whose call it was.
	// Everything in it reaches that agent.
	Explanation = invocation.Explanation
	// Evidence is a part of a call the decider quoted, and why.
	Evidence = invocation.Evidence
	// Verdict is allow, notify, deny or pending.
	Verdict = invocation.Verdict
	// EventHook receives every invocation change inside its transaction.
	EventHook = invocation.EventHook
	// Change is one invocation change: Atryum's event type, payload and the
	// invocation as written.
	Change = invocation.Change
	// Invocation is the invocation row as written.
	Invocation = invocation.Invocation
	// Approval is how an invocation was decided (Invocation.Approval).
	Approval = invocation.Approval
	// Auth is how the caller authenticated (ToolCall.Auth, Invocation.Auth):
	// issuer, method ("jwt", "api_key" or "no_auth") and API key id.
	Auth = invocation.Auth
	// Status is an invocation status.
	Status = invocation.Status
)

// ResolvePending approves or denies a call held for a person. Pass the
// transaction the embedder already holds to make the decision, its Atryum
// event and the event hook commit with the embedder's own writes (the
// embedder then commits, which releases the held call on whichever replica
// holds it); pass nil to let Atryum commit on its own. A call that is no
// longer pending (already decided, abandoned by its caller, or finished)
// returns an error wrapping ErrNotPending.
//
// The embedder's transaction must be on Atryum's database and schema, and must
// be rolled back after any error from ResolvePending; under REPEATABLE READ or
// SERIALIZABLE, losing a race with another resolve returns ErrNotPending and
// aborts the transaction. See invocation.Service.ResolvePending.
type ResolvePending func(ctx context.Context, tx *sql.Tx, invocationID string, approve bool, actor, reason string) error

// ErrNotPending is wrapped by ResolvePending when the call is no longer pending.
var ErrNotPending = invocation.ErrNotPending

// ErrIdempotencyConflict is returned (HTTP 409 on the API) when an agent
// reuses an idempotency key for a different request. Keys are scoped per
// agent, so another agent's key never conflicts.
var ErrIdempotencyConflict = invocation.ErrIdempotencyConflict

const (
	VerdictAllow   = invocation.VerdictAllow
	VerdictNotify  = invocation.VerdictNotify
	VerdictDeny    = invocation.VerdictDeny
	VerdictPending = invocation.VerdictPending
)

// options collects the extension points an embedding program can configure
// before handing control to Main.
type options struct {
	extraRoutes         []func(mux *http.ServeMux)
	authenticatedRoutes []func(mux *http.ServeMux, authenticate func(http.Handler) http.Handler)
	extensionMigrations []extensionMigrations
	databaseHooks       []func(db *sql.DB, usePostgres bool)
	authorizer          authz.Authorizer
	thirdPartyNotices   string
	agentAPIKeys        *bool // nil: on unless a decider is set
	decider             Decider
	eventHook           EventHook
	databaseURL         string
	requireAgentAuth    bool
	allowUnauthAgents   bool
	stuckReports        bool
	resolveHooks        []func(ResolvePending)
	dbPool              DBPool
	upstreamCredentials UpstreamCredentials
	requestTenant       RequestTenant
	agentMiddleware     func(http.Handler) http.Handler
	tenants             func(context.Context) ([]string, error)
	issuerResolver      IssuerResolver
	publicUpstreamsOnly bool
	trustedProxies      []string
}

type extensionMigrations struct {
	namespace   string
	definitions []migrations.Definition
}

// Option configures the atryum CLI when embedded in another program.
type Option func(*options)

// WithRoutes registers additional HTTP routes on the server mux. The callback
// runs after the built-in routes are registered and outside every auth
// middleware chain (like /healthz): each extra route is responsible for its
// own authentication. Patterns must not collide with built-in routes.
func WithRoutes(register func(mux *http.ServeMux)) Option {
	return func(o *options) {
		if register != nil {
			o.extraRoutes = append(o.extraRoutes, register)
		}
	}
}

// WithAuthenticatedRoutes registers additional HTTP routes that sit behind
// atryum's operator authentication. The callback receives the mux and an
// `authenticate` wrapper: handlers wrapped with it run only for requests
// carrying a valid IdP token (or machine key), with the resulting
// authz.Principal available via authz.PrincipalFromContext. Authorization is
// the handler's job — use the Authorizer (WithAuthorizer) or
// auth.RequireAdmin-style checks. Patterns must not collide with built-in
// routes.
func WithAuthenticatedRoutes(register func(mux *http.ServeMux, authenticate func(http.Handler) http.Handler)) Option {
	return func(o *options) {
		if register != nil {
			o.authenticatedRoutes = append(o.authenticatedRoutes, register)
		}
	}
}

// WithAuthorizer replaces the open-core authorization policy (authz.Default:
// admins do anything, members act on agents they belong to) with the
// embedding program's own. The built-in handlers consult it for every
// agent-scoped action, so richer roles, groups or external policy apply to
// them without forking.
func WithAuthorizer(a authz.Authorizer) Option {
	return func(o *options) {
		if a != nil {
			o.authorizer = a
		}
	}
}

// WithMigrations registers schema migrations owned by the embedding program.
// They run at server startup after all built-in atryum migrations, in the
// order the options were passed, and are tracked per (namespace, version) in
// the extension_schema_migrations table — a sequence independent of atryum's
// own, so each extension numbers its migrations from 1 and new upstream
// migrations can never collide with them. The namespace identifies the
// extension (e.g. "authority") and must stay stable across releases.
func WithMigrations(namespace string, definitions []migrations.Definition) Option {
	return func(o *options) {
		o.extensionMigrations = append(o.extensionMigrations, extensionMigrations{
			namespace:   namespace,
			definitions: definitions,
		})
	}
}

// WithDatabase hands the embedding program the opened database once all
// migrations (built-in and extension) have been applied, before the server
// starts accepting requests. usePostgres distinguishes the SQL dialect, with
// false meaning SQLite (the same convention as migrations.Step).
func WithDatabase(hook func(db *sql.DB, usePostgres bool)) Option {
	return func(o *options) {
		if hook != nil {
			o.databaseHooks = append(o.databaseHooks, hook)
		}
	}
}

// WithDecider hands every tool call on every path (MCP proxy, direct
// invocation, harness hook, Managed Agents bridge) to d, which returns allow,
// notify, deny, or pending with a review ID. Atryum's own rules, plans and
// default policy are skipped, a decider error denies the call, and only the
// agent-facing routes are mounted: no operator API and no UI.
func WithDecider(d Decider) Option {
	return func(o *options) { o.decider = d }
}

// WithEventHook calls h inside the database transaction that changes an
// invocation, with that transaction, once per Atryum event written (and once
// as "invocation.created" for the insert). An error from h rolls the change
// back; on the paths that would run a tool, the call then fails without
// running it. The agent gets a generic error for it and its text is logged,
// unless h returns a PublicError (or wraps one), whose message the agent
// gets instead.
func WithEventHook(h EventHook) Option {
	return func(o *options) { o.eventHook = h }
}

// WithDatabaseURL sets the database URL, overriding server.database_url in
// the config file, so an embedding program keeps one database setting for the
// server and its own commands.
func WithDatabaseURL(url string) Option {
	return func(o *options) { o.databaseURL = url }
}

// WithTrustedProxies adds to [server] trusted_proxies: the load balancers
// and reverse proxies in front of Atryum, as CIDRs ("10.20.0.0/16") or
// single addresses. When public_base_url is unset, the absolute URLs Atryum
// hands out (the protected-resource metadata and the WWW-Authenticate
// challenge that points at it, OAuth redirect_uri) take their scheme and
// host from the request, and a request's X-Forwarded-Proto and
// X-Forwarded-Host are believed only when it comes straight from one of
// these addresses; from anyone else they are ignored, since any client can
// send them. Of a list, the last value counts (the one the proxy that
// connected to Atryum wrote). An entry that isn't a CIDR or an address
// stops Main with an error. List only addresses clients can't reach Atryum
// from except through those proxies.
func WithTrustedProxies(entries []string) Option {
	return func(o *options) { o.trustedProxies = append(o.trustedProxies, entries...) }
}

// WithRequireAgentAuth makes agent authentication mandatory: the server
// refuses to start unless an [[auth]] issuer is enabled, refuses to start
// with auth_debug.skip_verify or ATRYUM_AUTH_DEBUG_SKIP_VERIFY set, and agent
// routes reject a request that carries no verified agent identity. A
// caller-supplied agent_id is then never used for an HTTP caller. Agent API
// keys (see WithAgentAPIKeys) do not count as the required issuer.
func WithRequireAgentAuth() Option {
	return func(o *options) { o.requireAgentAuth = true }
}

// WithAllowUnauthenticatedAgents lets the agent routes run without agent
// authentication on an address reachable beyond loopback, as
// [server] allow_unauthenticated_agents does. Without agent authentication
// (no enabled [[auth]] issuer, no WithIssuerResolver, or auth_debug.skip_verify),
// every caller can act as any agent, so Atryum otherwise refuses to start
// unless listen_addr is loopback only. An embedder that passes
// WithRequireAgentAuth never needs it.
func WithAllowUnauthenticatedAgents() Option {
	return func(o *options) { o.allowUnauthAgents = true }
}

// WithAgentAPIKeys turns Atryum's agent API keys (Bearer atr_..., issued
// through the operator API) on or off for the agent routes (/mcp/,
// /api/v1/invocations, /api/v1/external/*). They are on by default, and off by
// default under WithDecider, whose embedder registers agents itself and would
// not know a key's agents.id. When off, an atr_ bearer gets 401 on those
// routes. Keys never satisfy WithRequireAgentAuth's need for an [[auth]]
// issuer at startup.
func WithAgentAPIKeys(enabled bool) Option {
	return func(o *options) { o.agentAPIKeys = &enabled }
}

// agentAPIKeysEnabled resolves WithAgentAPIKeys against its default.
func (o options) agentAPIKeysEnabled() bool {
	if o.agentAPIKeys != nil {
		return *o.agentAPIKeys
	}
	return o.decider == nil
}

// WithStuckReports makes the MCP proxy offer the atryum_report_stuck tool
// (arguments task and boundary, up to 1 KB each, and an optional detail up to
// 4 KB), which an agent calls to report that it cannot finish within its
// authority. It authorizes nothing: the report is recorded as an invocation of
// that tool in status "reported", the event hook sees only
// "invocation.stuck_reported" (no "invocation.created"), and the agent gets a
// short acknowledgement. The server in the MCP path must be a configured one.
func WithStuckReports() Option {
	return func(o *options) { o.stuckReports = true }
}

// DBPool sizes the PostgreSQL connection pool; see WithDBPool.
type DBPool = store.DBPool

// OpenPostgres opens a Postgres pool like the one WithDatabase hands over:
// each connection acts for the tenant on the call's context (package
// tenant). A pool that reads or writes atryum's tables needs it, since
// row-level security shows a connection that set no tenant nothing.
//
// It connects once and refuses a login that row-level security doesn't
// bind, the same check Main runs with WithRequestTenant: a superuser, a role
// with BYPASSRLS, or an owner of a table with row-level security, directly
// or through membership. Through such a login every tenant reads every
// other's rows. Connect as a login that owns nothing, or, for work that is
// meant to run as the owner (migrations, administration), use
// OpenPostgresUnchecked.
func OpenPostgres(dsn string) (*sql.DB, error) {
	db, err := store.OpenPostgres(dsn)
	if err != nil {
		return nil, err
	}
	// The check reads only catalogs; naming a tenant keeps it working once
	// WithRequestTenant makes a context without one an error.
	if err := store.CheckRowSecurityBinds(tenant.With(context.Background(), tenant.Default), db); err != nil {
		db.Close()
		return nil, fmt.Errorf("atryum.OpenPostgres: %w", err)
	}
	return db, nil
}

// OpenPostgresUnchecked is OpenPostgres without the login check, for a pool
// that runs as the tables' owner on purpose: a migration or an
// administration command. Row-level security is forced on atryum's tables,
// so an owner that isn't a superuser and doesn't have BYPASSRLS still sees
// only the tenant on the call's context; a superuser or a BYPASSRLS role sees
// every tenant. Don't serve requests through it.
func OpenPostgresUnchecked(dsn string) (*sql.DB, error) { return store.OpenPostgres(dsn) }

// WithDBPool sizes the PostgreSQL connection pool. Each set (non-zero) field
// overrides server.database_pool in the config file, which overrides the
// defaults: 20 open and 10 idle connections, idle ones closed after 5
// minutes, every one replaced after 30. SQLite always uses one connection.
func WithDBPool(p DBPool) Option {
	return func(o *options) { o.dbPool = p }
}

// WithResolvePending hands the embedding program a ResolvePending once the
// invocation service is built, before the server accepts requests.
func WithResolvePending(receive func(ResolvePending)) Option {
	return func(o *options) {
		if receive != nil {
			o.resolveHooks = append(o.resolveHooks, receive)
		}
	}
}

// WithThirdPartyNotices sets the text printed by the `licenses` command.
// The stock atryum binary passes its embedded notices bundle; embedding
// programs should pass a bundle covering their full dependency tree.
func WithThirdPartyNotices(text string) Option {
	return func(o *options) {
		if text != "" {
			o.thirdPartyNotices = text
		}
	}
}

func buildOptions(opts []Option) options {
	o := options{
		thirdPartyNotices: "Third-party notices were not embedded in this build.\n",
	}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// RequestTenant names the tenant an agent request acts for, from what the
// request carries (its bearer, for example), before Atryum authenticates it.
// It returns "" for a credential it doesn't know, which any caller can send,
// and an error when it fails (a database it can't reach): both get 401, and
// an error or a panic is logged.
type RequestTenant func(r *http.Request) (string, error)

// WithRequestTenant lets one Atryum serve many tenants. Every agent route
// (/mcp/, /api/v1/invocations, /api/v1/external/*, /api/v1/agent/*) asks f
// first and runs the request as that tenant (pkg/tenant), so row-level
// security scopes the key lookup and everything after it; a request f
// can't place gets 401. It also makes a missing tenant an error: once
// migrations have run, a query whose context names no tenant fails instead
// of acting for tenant.Default, so work that loses its tenant stops rather
// than reading or writing the default tenant's rows. Atryum's own startup
// and background work name tenant.Default, or each tenant (WithTenants).
//
// A JWT's tenant usually comes from its issuer: with an IdP configured
// ([[auth]]), f may read the issuer from the unverified token, since Atryum
// verifies the token against that issuer next and a forged one fails.
// Without one, Atryum verifies only agent keys, so place requests by them.
//
// It needs PostgreSQL, whose row-level security keeps tenants apart, and a
// login that security binds: Main refuses to start on SQLite, or as a
// superuser, a role with BYPASSRLS, or an owner of the tables (or a member
// of one). Migrate as the owner and serve as another login.
//
// The missing-tenant error binds every query on Atryum's pool, the
// embedding program's included: a WithDatabase hook, a WithRoutes or
// WithAuthenticatedRoutes handler, and the program's own startup and
// background work must name their tenant (tenant.With). Routes no request
// tenant reaches fail too: Atryum's operator API, UI and OAuth connect
// flow, and /agent_ids, /invocations/ and /models/, which answer 500. Mount
// them only for one tenant (WithDecider leaves them out).
func WithRequestTenant(f RequestTenant) Option {
	return func(o *options) { o.requestTenant = f }
}

// WithAgentMiddleware wraps every agent route's request (the routes
// WithRequestTenant covers) in mw, once Atryum has authenticated it. mw
// reads the tenant with tenant.From and may answer the request itself: an
// embedding program that serves many tenants caps each one's requests in
// flight with it, so one tenant's burst can't hold every database
// connection. A request whose credential doesn't verify never reaches mw,
// so a caller can't use up a tenant's share by naming it. With
// WithRequireAgentAuth, only requests with a verified agent identity reach
// it. Without WithRequestTenant, every request runs as tenant.Default. A
// second WithAgentMiddleware replaces the first.
func WithAgentMiddleware(mw func(http.Handler) http.Handler) Option {
	return func(o *options) { o.agentMiddleware = mw }
}

// WithTenants tells Atryum which tenants exist, for the work no request
// starts: Claude Managed Agents sessions are resumed and discovered in each
// tenant f lists, as that tenant. Without it, that work covers only
// tenant.Default. f runs with a context that names tenant.Default.
func WithTenants(f func(ctx context.Context) ([]string, error)) Option {
	return func(o *options) { o.tenants = f }
}

// AuthConfig is one agent-token issuer: the fields of an [[auth]] block.
type AuthConfig = auth.Config

// IssuerResolver returns the config for an agent-token issuer that isn't in
// [[auth]], for the tenant ctx acts for (tenant.From), and ok=false for an
// issuer that tenant doesn't have. See WithIssuerResolver.
type IssuerResolver = auth.IssuerResolver

// WithIssuerResolver lets agent-token issuers be added while Atryum runs.
// A token whose iss no [[auth]] block names is looked up through f, and
// verified against the config f returns as an [[auth]] block would be:
// Enabled must be true, the token's audience must match, JWKSURL must be set
// (no OIDC discovery for runtime issuers), and the Issuer and JWKSURL must be
// https (plain http only on loopback). The issuer never
// allows operator login (AdminEnabled is ignored); that stays on [[auth]].
//
// The JWKS URL is fetched through Atryum's address guard, as an upstream's
// OAuth URLs are: no redirect is followed, no proxy is used, the reply is
// capped at 1 MiB, the cloud metadata and credential addresses are never
// reached, and under WithPublicUpstreamsOnly only public addresses are
// (otherwise the JWKS URL's own host is trusted, for an internal IdP).
//
// [[auth]] wins for its own issuers: f is never asked about them. An error
// from f refuses the token (401) and is logged. f runs on every agent
// request with such a token, so a slow lookup should cache; the signing
// keys are cached per tenant, issuer and JWKS URL.
//
// Under WithRequestTenant, ctx names the request's tenant, and f must
// answer for that tenant alone so one tenant's issuer never verifies
// another's tokens. Atryum tells tenants apart only by the token's issuer
// and audience, so no two tenants may share both: the embedder must refuse
// to register an issuer and audience another tenant already has, or either
// tenant's agent tokens verify in the other. With f set, WithRequireAgentAuth no longer needs an
// [[auth]] issuer at startup.
func WithIssuerResolver(f IssuerResolver) Option {
	return func(o *options) { o.issuerResolver = f }
}

// WithPublicUpstreamsOnly makes Atryum reach upstream MCP servers, and their
// OAuth servers, only on public addresses. It is for an embedding program
// whose upstreams are registered by people it doesn't trust with its own
// network, such as a hosted service where each customer's admin adds MCP
// servers by URL: without it, an upstream URL on an internal address makes
// Atryum call that address and hand the reply to the agent.
//
// It covers every connection Atryum makes for an HTTP upstream: initialize,
// tools/list, tools/call and forwarded MCP methods (JSON and streamed
// replies alike), redirects, the server test, and OAuth discovery, client
// registration and token exchange and refresh, and the JWKS URLs of issuers
// from WithIssuerResolver. Each connection must go to a
// public address: loopback, private, link-local, unique-local, shared
// (100.64.0.0/10), reserved, multicast and unspecified addresses are
// refused, as is the cloud metadata address, and a NAT64 or 6to4 address is
// judged by the IPv4 address it carries. The upstream's own host is not
// trusted, whatever it resolves to. The address is checked when the
// connection is dialed, on the IP actually dialed, so a name that resolves
// to a public address when it is saved and to an internal one later (DNS
// rebinding) is still refused. These connections ignore HTTP proxy
// settings (HTTP_PROXY, HTTPS_PROXY), since the check must see the address
// connected to. Redirects of MCP calls are followed only within the
// upstream's host, and OAuth requests follow none.
//
// A refused call fails before any connection is made, with an error naming
// the host, the address and why ("refused to contact ... only public
// addresses are reached"); it carries nothing from the address.
//
// Stdio upstreams start a local process rather than connect, and are not
// covered: an embedder applying this rule shouldn't let untrusted admins
// register them. Without this option, Atryum trusts the host an admin
// registered on any address but cloud metadata, and checks only the OAuth
// URLs an upstream advertises.
func WithPublicUpstreamsOnly() Option {
	return func(o *options) { o.publicUpstreamsOnly = true }
}

// upstreamClient builds the client Atryum contacts upstreams with.
func (o options) upstreamClient() *mcp.Client {
	if o.publicUpstreamsOnly {
		return mcp.NewGuardedHTTPClient(netguard.PublicOnly)
	}
	return mcp.NewHTTPClient()
}

// upstreamRule is the address rule for URLs people other than the operator
// registered: upstreams' OAuth URLs and resolved issuers' JWKS URLs.
func (o options) upstreamRule() netguard.Rule {
	if o.publicUpstreamsOnly {
		return netguard.PublicOnly
	}
	return netguard.RegisteredHost
}
