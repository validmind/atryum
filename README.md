<h1 align="center"> <img width="173" height="51" alt="Atryum" src="https://github.com/user-attachments/assets/c87319f8-215e-4e29-bd0c-f3b1dd9852cd" /> 
    </h1>
    <p align="center">
        <p align="center">The control plane for agent actions.
        </p>
        <p align="center">Self-hosted and lightweight. Every tool your agents call passes through one place to be approved, denied, and logged.</p>
        <p align="center">
        </p>
    </p>
<h4 align="center"> <a href="https://atryum.org/documentation/1_quickstart.html" target="_blank"> QuickStart</a> | <a href="https://validmind.com/platform/agent-authority/">ValidMind Agent Authority</a> | <a href="https://atryum.org" target="_blank">Website</a></h4>
<h4 align="center">

  <img src="https://img.shields.io/badge/license-Apache%202.0-blue?style=flat-square" alt="License: Apache 2.0" />
<img src="https://img.shields.io/badge/version-0.0.5-green?style=flat-square" alt="Version 0.0.5" />
<img src="https://img.shields.io/badge/MCP%20spec-2025--11--25-orange?style=flat-square" alt="MCP spec 2025-11-25" />
    <a href="https://github.com/validmind/atryum" target="_blank">
        <img src="https://img.shields.io/github/stars/validmind/atryum.svg?style=social" alt="GitHub Stars">
    </a>

</h4>



# Atryum

Atryum is a permissions gateway for AI agents. It sits between an agent harness and the tools that harness wants to call, intercepts each tool invocation, evaluates it against configured rules, and either auto-approves, auto-denies, or routes it to a human for approval. Every decision and every outcome is recorded as a durable invocation with a full lifecycle event log.

Atryum can intercept raw tool calls from the harness, proxy mcp tool calls, or coordinate approvals in an agent orchestrator like Claude Managed Agents. 

<img width="2098" height="804" alt="image" src="https://github.com/user-attachments/assets/c414b421-b7e0-448e-b791-e751eb2af641" />

Ready to install and try it? Follow the [quickstart](https://atryum.org/documentation/1_quickstart.html) for a 5 minute tour!

The install script (`install_atryum.sh`) checks the downloaded binary against the release's `SHA256SUMS` before making it executable, and stops if the checksum is missing or doesn't match. To check a binary you downloaded yourself, run `sha256sum -c SHA256SUMS --ignore-missing` (or `shasum -a 256 -c SHA256SUMS --ignore-missing` on macOS) in the folder that holds both.

--- 
## How agents reach Atryum

Atryum mediates three kinds of tool calls:

- **Pre-tool hooks from agent harnesses.** Managed harnesses (Claude Code, Cursor, amp, Pi) and autonomous ones (Microsoft Foundry, custom orchestrators) post their intended tool call to `POST /api/v1/external/invocations` (when the harness executes the tool itself) or `POST /api/v1/invocations` (when Atryum should execute it). The harness blocks on the response and only proceeds if Atryum returns an approved status. In the hook path Atryum never touches the tool — it just answers "may this call happen."
- **Direct MCP proxying.** Agents that speak MCP connect to `POST /mcp/{server}` as their MCP endpoint. Atryum implements the JSON-RPC surface (`initialize`, `notifications/initialized`, `tools/list`, `tools/call`) and proxies calls to the configured upstream — HTTP or stdio. Besides `tools/call`, only `ping`, `notifications/cancelled`, `notifications/progress` and `notifications/roots/list_changed` reach the upstream; other requests (`resources/*`, `prompts/*`, `completion/complete`, `logging/setLevel`, `tasks/*`, and any custom method) get JSON-RPC error `-32601` without contacting it, and other notifications are accepted and dropped. Because Atryum is the MCP client to the upstream, it holds the credentials (OAuth tokens, bearer tokens, custom headers) and the agent never sees them. The same approval engine runs on every `tools/call`.
- **Claude Managed Agents events bridge.** Anthropic's hosted harness runs the agent loop on its own infrastructure and never calls Atryum, so for those sessions Atryum dials *out*: it discovers linked Claude sessions, streams their [events](https://platform.claude.com/docs/en/managed-agents/events-and-streaming), records the raw session events on a synthetic audit invocation, and — when the session blocks on a tool call (`session.status_idle` / `requires_action`) — runs the normal approval rules and answers Claude with a `user.tool_confirmation` (or `user.custom_tool_result`). Each tool call is also recorded as its own invocation. This gates both built-in and MCP tools. Enable it by declaring one or more `[[managed_agents]]` accounts (each with a `name`, `workspace`, and `api_key`) and link Claude agents from the Agents UI. Manual session registration remains available at `POST /api/v1/managed-agents/sessions`. See `examples/managed-agents/`.

These paths converge on a single service so rules, audit, and the UI work identically regardless of how the call arrived.

## The rule engine

<img width="2192" height="927" alt="rules_example" src="https://github.com/user-attachments/assets/6453d060-8a69-4e70-966d-29d97d7e0fed" />


Rules live in the `approval_rules` table and are evaluated in priority order (lowest `rule_order` first). Each rule has:

- **Match dimensions** — server patterns, tool patterns, agent ID pattern (the authenticated identity from the harness's JWT), and agent record IDs. An empty list or `"*"` means "match any."
- **Action** — one of:
  - `auto_approve` — execute immediately, record as auto-approved.
  - `auto_deny` — refuse the call, record the reason.
  - `human_approval` — park in `pending_approval`; a human approves or denies via the UI/API.
- **Order** — first matching rule wins. If no rule matches, the configured default policy provider decides (`always_approve`, `manual_approval`, or `always_deny`; `manual_approval` is the recommended default — it fails closed).

## Invocation lifecycle

Every tool call is a durable invocation row with status transitions logged as `invocation_events`:


<img width="1769" height="647" alt="image" src="https://github.com/user-attachments/assets/40ae26d8-9ab9-420e-acfe-13d4cda52c7b" />


The approval record tracks status (auto_approved, auto_denied, approved, denied), reason, actor (for human decisions), and decision timestamp. The matched rule's ID is recorded alongside for audit. The actor is the signed-in reviewer (their email, else their user ID), for invocations and plans alike; a request's `actor_id` is honored only from the machine key (`[api_key]`), so a server-to-server proxy can name the reviewer it signed in. Decisions made with the operator token, or with auth turned off, record no actor.

External invocations (the hook path where the harness executes the tool itself) have additional `running`, `completed`, `failed`, `cancelled` execution states reported via `PATCH /api/v1/external/invocations/{id}`.

## Agent identity

Three pieces of identity travel with every invocation:

- **Authenticated agent ID** — the configured claim on the bearer token presented by the harness. By default Atryum uses `client_id`, then falls back to `azp`, then `sub`. Used for `agent_id_pattern` matching.
- **Agent record** — an optional local row in the `agents` table that maps one or more authenticated agent IDs to a named agent for organizational rule targeting.
- **Client info** — `clientInfo.name` and `clientInfo.version` from the MCP `initialize` handshake (e.g., `claude-code 1.2.3`, `cursor 0.42`, `amp 0.0.1234`). Captured even when auth is disabled, so anonymous traffic is still attributable to a harness.

Auth is OIDC-based and supports multiple authorization servers concurrently (Keycloak, Auth0, etc.) — see `[[auth]]` blocks. API-key-protected legacy endpoints (`/agent_ids`, `/invocations/{agent_id}`) exist for tooling that hasn't moved to bearer tokens yet.

**Agent API keys.** The recommended way to connect a harness or MCP client is a first-party Atryum API key. A key acts as exactly one agent record and remembers which user issued it, so every request is attributed, agent-scoped rules apply, and the key can be revoked (or dies automatically when its user is disabled or removed from the agent, or when an admin who issued it for an agent they don't belong to is made a member). Disabling an agent refuses it on every identity, not only its keys. Keys are presented as `Authorization: Bearer atr_...` on every agent runtime surface, work with or without an IdP configured, and are stored hashed. Issue them from the agent's **API keys** tab in the UI, with `atryum agent key create <agent>`, or with `atryum setup claude`, which signs in (OAuth device flow), creates the agent (admins only; members pass `--agent` to pick one they belong to), issues a key into `~/.atryum/agent-key`, and installs the Claude Code hooks pointed at it. Both the CLI and the hook refuse to send a key over plain `http://` to anything but a loopback host unless you opt in with `--allow-insecure-http`. To run several Claude Codes as different agents on one machine, give each its own `ATRYUM_HOME` and `CLAUDE_CONFIG_DIR` (for example `ATRYUM_HOME=~/.atryum-b CLAUDE_CONFIG_DIR=~/.claude-b atryum setup claude`, then launch `claude` with the same two variables): the key, hook script, and hook state all move under that home and the hooks land in that Claude config's `settings.json`. If Claude Code itself runs inside a [nono](https://nono.sh) sandbox, the hook needs a few extra filesystem grants to reach that key and its state directory; see `examples/nono-profile/`.

For local no-auth runtime calls, when no `[[auth]]` blocks are configured, callers may provide a best-effort agent identity with `?agent_id=` on `/mcp/{server}`, `/api/v1/invocations`, and `/api/v1/agent/rules`, or with `agent_id` in external invocation API payloads. For example: `http://localhost:8080/mcp/shortcut?agent_id=hunners-codex`. This ID is ignored as soon as inbound auth is configured.

**Unauthenticated agents are local-only by default.** Without agent authentication (no enabled `[[auth]]` issuer, or `[auth_debug] skip_verify` on), any caller that can reach the agent runtime surfaces can act as any agent, and an `atr_` key doesn't change that, because a request without one is still served. So Atryum starts that way only when `[server] listen_addr` is loopback only (`127.0.0.1`, any `127.x.x.x`, `[::1]` or `localhost`); on any other address, `:8080` included, it refuses to start with an error naming the setting. To serve unauthenticated agents beyond loopback anyway, for example a Docker demo, set `[server] allow_unauthenticated_agents = true` or `ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS=true`; Atryum then logs a warning at startup. `atryum setup demo` writes a config that listens on `127.0.0.1:8080`, and the Docker Compose `dev` profile sets the variable. Embedding programs opt in with `atryum.WithAllowUnauthenticatedAgents()`; one that passes `WithRequireAgentAuth()` is unaffected.

When inbound auth is configured, all agent runtime surfaces require OAuth bearer tokens: `/mcp/{server}`, `/api/v1/invocations`, `/api/v1/external/invocations`, `/api/v1/external/invocations/{id}`, and `/api/v1/agent/rules`. The Amp and Pi examples, plus the shared hook script installed for agent hooks, read `ATRYUM_ACCESS_TOKEN` and send it as `Authorization: Bearer ...` — the token is used as-is and never refreshed. For short-lived tokens, set `ATRYUM_TOKEN_COMMAND` instead: a shell command that mints a fresh token (raw, or OAuth token JSON with `access_token` plus optional `expires_in`) — typically a client credentials request against your identity provider's token endpoint. The integrations run it on the first request, cache the token, run it again shortly before expiry, and retry once with a freshly minted token after a `401`. If both are set, `ATRYUM_TOKEN_COMMAND` wins and `ATRYUM_ACCESS_TOKEN` is ignored.

The Settings UI can also select a default ValidMind agent record. AI Evaluation uses that record when an incoming runtime agent ID is missing or does not map to a synced agent, allowing local no-auth runs to evaluate against a known charter without adding TOML.

## UI and privileged API authentication

When no `[[auth]]` block has `admin_enabled = true`, the UI and the review/operator APIs are protected by an **operator token**. On first start Atryum generates a random token, saves it with mode `0600` to `atryum-operator-token` beside the SQLite database (or the path in `[server] operator_token_file`), and logs a sign-in link (`http://localhost:8080/ui/?token=...`). The link, and so the token, is logged on that first start only; later starts log just the path of the token file, so read the token from there if you need it again. Opening the link stores the token in an `HttpOnly`, `SameSite=Strict` cookie, which is also `Secure` when the browser reaches Atryum over HTTPS (TLS, `X-Forwarded-Proto: https`, or an `https://` `public_base_url`; set `public_base_url` when your proxy doesn't send `X-Forwarded-Proto`); the UI also accepts the token on its sign-in screen. API clients send it as `Authorization: Bearer <token>`, the CLI reads it from `ATRYUM_OPERATOR_TOKEN`, and the `[api_key]` machine key keeps working. To choose the token yourself, set `[server] operator_token` or `ATRYUM_OPERATOR_TOKEN`; it is then never logged. To keep the old open behaviour (for example behind your own authenticating proxy), set `[server] operator_api_open = true` or `ATRYUM_OPERATOR_API_OPEN=true`.

When one or more blocks are admin-enabled, Atryum requires a browser OIDC access token for review/operator API calls and accepts tokens from any admin-enabled issuer. The upstream MCP OAuth callback at `/api/v1/mcp/oauth/callback` remains public so external identity providers can complete browser redirects.

Admin auth reuses the same issuer/audience/JWKS validation as agent auth, then checks the admin claim configured on the matched `[[auth]]` block. This means different IdPs can use different admin claims at the same time.

Users are provisioned just-in-time on first login and keyed by issuer and subject. Email and name are read from the access token using the `email_claims` / `name_claims` lists (defaults cover OIDC, Okta, Keycloak and Entra claim names); when a token has neither, Atryum calls the issuer's OIDC `userinfo_endpoint` once with that token and stores the result, so Auth0 users show as their email rather than `google-oauth2|…`. Set `userinfo = false` on a block whose userinfo endpoint rejects API-audience tokens. Tokens carrying the admin claim make the user an **admin**; everyone else is a **member** who sees only the agents they belong to and can issue API keys for them. Admins manage membership from an agent's **Members** tab and can disable users from the **Users** page, which also opens a per-user view of the agents they belong to and every API key they have issued (`GET /api/v1/users/{id}/agents` and `/keys`), with membership removal and key revocation available from there. Authorization is a pluggable seam (`pkg/authz`): the open-core default is this flat admin/member model, and embedding programs can supply their own `Authorizer` and mount authenticated routes via `pkg/atryum` options.

Example:

```toml
[[auth]]
enabled = true
issuer = "https://your-tenant.us.auth0.com/"
audience = "https://api.example.com/atryum"
agent_id_claim = "client_id"

admin_enabled = true
admin_provider = "auth0"
admin_client_id = "atryum-admin-spa-client"
# Auth0 only allows the device grant on Native applications, so the CLI
# (`atryum login`, `atryum setup claude`) needs its own client there.
cli_client_id = "atryum-cli-native-client"
admin_scopes = "openid profile email offline_access"
admin_claim = "atryum_admin"
admin_claim_value = "true"
# Optional. Where to read the user's email/name from a verified token. Defaults
# cover standard OIDC claims plus Entra's upn/unique_name/preferred_username.
# Auth0 access tokens carry none of these; either leave userinfo on (default)
# so Atryum asks the issuer's userinfo endpoint once per user, or add a
# namespaced claim with an Action and list it here.
# email_claims = ["https://atryum.dev/email", "email"]
# name_claims  = ["https://atryum.dev/name", "name"]
# userinfo     = true

[[auth]]
enabled = true
issuer = "http://localhost:8089/realms/atryum"
audience = "atryum"
required_scope = "atryum:mcp"
agent_id_claim = "client_id"

admin_enabled = true
admin_provider = "keycloak"
admin_client_id = "atryum-admin"
admin_scopes = "openid profile email atryum:mcp"
admin_claim = "atryum_admin"
admin_claim_value = "atryum-admin"
```

The admin client must be a browser-safe public SPA client that supports authorization code with PKCE. The CLI signs in with the OAuth 2.0 device authorization grant using `cli_client_id`, which defaults to `admin_client_id`; Keycloak allows the device grant on the same public client, while Auth0 requires a separate **Native** application with the **Device Code** grant type enabled (and **Refresh Token** for `offline_access`). For Auth0, create a Single Page Application client; allow `http://localhost:5174/ui/auth/callback` for Vite development and `http://localhost:8080/ui/auth/callback` for the embedded UI, and allow the corresponding `http://localhost:5174/ui/` and `http://localhost:8080/ui/` logout URLs. For local Keycloak, run `KC_URL=http://localhost:8089 KC_PASSWORD=<keycloak admin password> ./keycloak/setup-realm.sh`; it provisions the `atryum-admin` public client, its callback and post-logout redirect URLs, an `atryum-admin` realm role that adds the `atryum_admin` access-token claim, a demo admin user (`admin`, which holds that role) and a member user (`user`).

> [!WARNING]
> The bundled Keycloak (`docker-compose.yml` and `keycloak/setup-realm.sh`) is a demo identity provider and is not safe for production use. Its demo users have known passwords and its tokens are long-lived. Keycloak needs `KEYCLOAK_ADMIN_PASSWORD` to start (`just up` generates one into `.env`), and anonymous Dynamic Client Registration stays closed unless you set `KEYCLOAK_ALLOW_ANONYMOUS_DCR=true`, which lets anyone who can reach Keycloak register clients. Use your organization's identity provider for any shared or production deployment.

The frontend fetches `/api/v1/auth/config`, shows a sign-in screen, redirects through the selected provider, attaches `Authorization: Bearer <access_token>` to protected API calls, and uses authenticated fetch-based SSE for `/api/v1/review/invocations/stream`. With one configured provider, the screen skips the provider selector; with several, it shows an identity-provider selector. It attempts silent token refresh before retrying an expiry-related `401` once. Signing out uses the provider's autodiscovered OIDC `end_session_endpoint` and returns to `/ui/`; providers without a usable end-session endpoint fall back to local logout. Browser console debug logs are emitted for refresh and logout attempts and outcomes under the `[admin-auth]` prefix; access token values are never logged.

## HTTP surface

Public (auth-protected when `[[auth]]` is configured):

- `POST /mcp/{server}` — MCP JSON-RPC. `tools/list` annotates each tool with its policy disposition for the calling agent; a synthetic `atryum_rules_get` tool lets an agent inspect its applicable invocation rules before deciding what to call, and when plans are enabled it also lists synthetic `atryum_plan_submit` and `atryum_plan_get` tools so the agent can submit and poll a batch plan before running tools. Submitted plans are evaluated action-by-action against the same ordered invocation rules, then receive one mandatory whole-plan AI review for charter compliance. Atryum's synthetic helper names use underscores because dotted MCP tool names are spec-compliant, but some common harness implementations reject them.
- `GET /mcp/{server}` — Streamable HTTP / legacy SSE channel for MCP clients that need a long-lived event stream.
- `POST /api/v1/invocations` — direct invocation (Atryum executes).
- `POST /api/v1/external/invocations`, `PATCH /api/v1/external/invocations/{id}` — hook path (harness executes, Atryum gates and records).
- `POST /api/v1/external/plans`, `GET /api/v1/external/plans/{id}` — agent-submitted preapproval plans for batches of intended tool calls. A plan's actions are scoped to its `source` and only match later tool calls from the same source; the submission may carry it as a `?source=` query parameter (the plan hint bakes it into the advertised endpoint) or a body field, body winning. Once a plan is approved, tool calls matching its declared actions are checked by an adherence judge against both the plan and the agent charter — calls confirmed to follow one or more eligible actions auto-approve; off-plan or charter-violating calls are denied. When several actions use the same tool and server, each eligible action is checked and the latest positive match is recorded for execution-order tracking. Steps may be skipped, but after a later step runs, earlier steps are denied. A successful final action marks the plan completed so later calls return to normal gating; a plain poll of the plan's own status always passes while it is active. An approved plan's pass otherwise expires after its `ttl_seconds`; the default and the hard ceiling are set by the `[plans]` TOML section (default 1h, ceiling 24h).
- `GET /api/v1/agent/rules` — agent-facing rule introspection.
- `GET /healthz` — liveness.

Operator APIs:

- `/api/v1/review/invocations`, `/{id}`, `/{id}/events`, `/{id}/approve`, `/{id}/deny`, `/{id}/summarize`, `/stream` (SSE)
- `/api/v1/plans`, `/{id}`, `/{id}/events`, `/{id}/approve`, `/{id}/deny`, `/{id}/revise`, `/{id}/expire`, `/stream` (SSE)
- `/api/v1/servers`, `/{name}`, `/{name}/test`, `/{name}/tools`, `/{name}/connect`, `/{name}/connect/status`
- `/api/v1/rules`, `/{id}` (including reorder/move)
- `/api/v1/agents`, `/{id}`, `/sync`, `/{id}/charter-preview`
- `/api/v1/model-configs`, `/api/v1/llm-configs`, `/api/v1/llm-configs/{id}`
- `/api/v1/settings`, `/api/v1/policy`
- `/api/v1/vm/organizations`, `/api/v1/vm/record-types`, `/api/v1/vm/custom-fields`
- `/api/v1/managed-agents/accounts`, `/api/v1/managed-agents/agents` — discover configured Anthropic accounts and Claude agents for UI linking
- `/api/v1/managed-agents/sessions`, `/{session_id}` — list, register, clear, or delete Claude Managed Agents sessions watched by the events bridge; manual registration remains a debugging escape hatch
- `/api/v1/mcp/oauth/callback` — public OAuth callback for upstream MCP server connect flows
- `/api/v1/auth/config` — public, non-secret OIDC metadata for the UI login screen

## Frontend

The local React UI lives under `ui/`. `just build-ui` builds it and copies the Vite output into `internal/api/web`, which is embedded into the Go binary and served at `/ui/`. It covers servers, rules, invocations (list + detail with live SSE updates), agent records, and settings.

The embedded invocation view subscribes to the review SSE stream, updates list/detail/event views live, surfaces stored input arguments, and renders MCP-style text content in a friendly view alongside raw JSON.

## Storage

SQLite by default, PostgreSQL optional via `server.database_url`. Both are first-class — migrations live in `internal/store/migrations/` and apply at startup. PostgreSQL needs version 15 or later and can hold many tenants in one database, kept apart by row-level security (see `pkg/tenant` and [Tenants](docs/architecture.md#tenants)). Core tables:

- `mcp_servers` — upstream connection settings and generic auth/connection status, including `connection_status`, `auth_status`, `reauth_needed`, `auth_type`, `last_checked_at`, `last_check_ok`, `last_error_summary`, and `action_required`.
- `oauth_credentials` and related OAuth client registration tables — tokens and client registrations held by Atryum on behalf of agents.
- `invocations` — durable per-call state, including matched rule, agent identity, harness clientInfo, approval record, and request/response/error payloads.
- `invocation_events` — append-only lifecycle events.
- `approval_rules` — the rule engine.
- `agents` — local agent records and their authenticated-ID mappings.
- `managed_agent_bindings` — local Atryum agent to Claude Managed Agent links used for session discovery.
- `managed_agent_sessions` — Claude Managed Agents sessions watched by the events bridge, with each one's event cursor for resume-after-restart.

## Config

A single TOML file configures process and bootstrap settings; runtime entities (servers, rules, agents) live in the database and are managed via the UI/API.

```toml
[server]
listen_addr     = ":8080"
public_base_url = "http://localhost:8080" # the address clients reach Atryum on; see "Behind a reverse proxy" below
trusted_proxies = []                      # proxies whose X-Forwarded-Proto/Host are believed; env ATRYUM_TRUSTED_PROXIES
atryum_instance = ""                      # stable metadata identity; defaults to public_base_url
database_path   = "./atryum.db"   # or set database_url for Postgres
database_url    = ""              # postgres://, postgresql://, sqlite://, file:, or a SQLite path
log_level       = "info"
allow_unauthenticated_agents = false # true: serve agent routes without [[auth]] beyond loopback
max_request_body_bytes     = 10485760 # 10 MiB: every route; the agent routes' limit
max_api_request_body_bytes = 1048576  # 1 MiB: operator, review and agent-management API

[defaults]
request_timeout_seconds = 30

[plans]                           # optional — approved-plan pass lifetime bounds
default_ttl_seconds = 3600        # used when a submitted plan omits ttl_seconds
max_ttl_seconds     = 86400       # hard ceiling; agent requests and human approval overrides are clamped to it

[backend]                         # optional ValidMind backend credential check
base_url = ""
machine_key = ""
machine_secret = ""
connection_timeout_seconds = 5

[[managed_agents]]                 # optional, repeatable — one per Anthropic account/workspace key
name     = "default"               # unique label; the session-registration "account" targets it
workspace = ""                     # required label when api_key is set; used for display/metadata
api_key  = ""                      # Anthropic API key created in that workspace; empty entries are skipped
recent_chat_messages_limit = 100   # recent chat messages supplied as LLM-as-judge context
                                   # env override (single account only): ATRYUM_MANAGED_AGENTS_API_KEY, then ANTHROPIC_API_KEY; workspace label via ATRYUM_MANAGED_AGENTS_WORKSPACE

[[auth]]                           # optional — repeatable per authorization server
issuer    = "https://keycloak.example/realms/agents"
audience  = "atryum"
# jwks_uri, agent_id_claim, etc.

[[upstreams]]                      # bootstrap-only: seeds mcp_servers on first run
name         = "local-reference"
base_url     = "http://localhost:9000"
enabled      = true
```

After first-run bootstrap, edit MCP servers through the UI/API; TOML `[[upstreams]]` is ignored once `mcp_servers` has rows. Disabled servers remain visible in the UI so disabling a server does not make it disappear.

`server.database_url` selects the storage provider by URL scheme. `postgres://` and `postgresql://` use PostgreSQL via pgx stdlib; `sqlite://`, `file:`, an empty URL, or a bare path use SQLite. Normal tests do not require PostgreSQL; run the optional store integration test with `ATRYUM_POSTGRES_TESTS=1 go test ./internal/store`.

**Behind a reverse proxy.** Atryum hands out absolute URLs: the OAuth protected-resource metadata at `/.well-known/oauth-protected-resource` and the `WWW-Authenticate` challenge that points MCP clients at it, the operator console's OAuth `redirect_uri`, and the `redirect_uri` of an upstream MCP server's OAuth connect. They are built on `[server] public_base_url` when it is set, whatever the request says. Set it to the address clients use, such as `https://atryum.example.com`, and point agents at that address: one that reaches Atryum on another (an in-cluster service name, say) is sent metadata naming `public_base_url`, which strict MCP clients may refuse. Set `public_base_url` too when Atryum is reachable directly (not only behind a proxy): without it, a direct client's `Host` header picks the URL it is sent back.

Without `public_base_url`, they take the scheme (TLS or not) and `Host` of each request. `X-Forwarded-Proto` and `X-Forwarded-Host` are believed only from a request that comes straight from an address in `[server] trusted_proxies` (CIDRs or addresses, such as `["10.20.0.0/16"]`; `ATRYUM_TRUSTED_PROXIES`, comma-separated, overrides it). From any other address they are ignored, since any client can send them. When a header holds a list, the last value counts: the one written by the proxy that connected to Atryum. The list is empty by default, so a proxy that terminates TLS without `public_base_url` or `trusted_proxies` makes these URLs `http://`. List only addresses clients can't reach Atryum from except through your proxies, and only proxies that set or overwrite `X-Forwarded-Host` and `X-Forwarded-Proto` themselves: one that passes the client's value through unchanged leaves that value last, so the client picks it. For such a proxy, set `public_base_url` instead. An embedding program can add to the list with `atryum.WithTrustedProxies`.

**Upgrading.** `public_base_url` used to drive only the cookie's `Secure` flag and the upstream-connect `redirect_uri`; now it also names the protected-resource metadata and the `WWW-Authenticate` challenge on `/mcp`. If yours is set, make sure it is the address agents reach Atryum on: a value copied from `atryum.example.toml` (`http://localhost:8080`) would send agents there after upgrading. If it is not set and Atryum sits behind a proxy that terminates TLS, set `public_base_url` or list the proxy in `trusted_proxies`: forwarded headers from unlisted peers are now ignored, so these URLs would come out as `http://` (startup logs that the headers are ignored).

**Encrypting stored credentials.** Upstream credentials (auth tokens, env and header values, OAuth client secrets, and OAuth access and refresh tokens) are stored in plain text unless you set an encryption key. Generate one with `openssl rand -base64 32` and set it as `ATRYUM_ENCRYPTION_KEY` (or `[server] encryption_key`, which the variable overrides); Atryum then encrypts those values with AES-256-GCM before they reach the database, on SQLite and PostgreSQL alike. The key is optional, so a first start needs no setup, and Atryum logs a warning while it is unset. Existing plain-text values keep working and are encrypted the next time they are saved (re-save a server, or reconnect OAuth). Keep the key with your secrets. Without it (or with the wrong one), the affected servers are still listed, flagged with a `credential_error` and shown in the UI, but they can't be used, tested or edited, and Atryum never sends a garbled credential upstream. To recover, restore the key, or delete the server and create it again. A server whose only encrypted secret is its OAuth token isn't flagged: it shows as needing a reconnect, and reconnecting recovers it without the key. Once credentials are encrypted, don't roll back to a build without this feature: it can't read the encrypted values and fails to list servers. Changing the key is not supported yet; to move to a new key, re-enter the credentials.

**Request body limits.** Atryum refuses a request body over its limit with `413 Request Entity Too Large` before reading it into memory: a declared `Content-Length` over the limit is refused without reading the body, and a chunked body is cut off one byte past it. On `/mcp/{server}` the 413 carries a JSON-RPC error (`code` -32600, `id` null); elsewhere it is the usual `{"error":{"message":...}}`. There are two limits, both in bytes:

- `[server] max_request_body_bytes` (default 10 MiB, `ATRYUM_MAX_REQUEST_BODY_BYTES`) is the ceiling for every route, including routes an embedding program adds. It is also the limit of the agent routes, `/mcp/{server}`, `POST /api/v1/invocations` and `POST`/`PATCH /api/v1/external/invocations`, because their bodies carry a tool call's arguments or, on the hook path's `PATCH`, its result. Raise it if your agents send or record larger tool payloads.
- `[server] max_api_request_body_bytes` (default 1 MiB, `ATRYUM_MAX_API_REQUEST_BODY_BYTES`) is the limit of the operator and review API (`/api/v1/review/...`, `/servers`, `/rules`, `/agents`, `/settings`, `/plans`, and the rest) and of the agent routes that take small documents: `/api/v1/external/plans`, `/api/v1/external/sessions` and `/api/v1/agent/rules`. It can't exceed the ceiling.

The operator-token sign-in (`POST /api/v1/auth/operator-token`) takes at most 4 KiB. A value of 0 or less keeps the default. Atryum logs the limits in effect at startup, warns when the API limit is above the ceiling, and warns about and ignores an environment value that isn't a whole number of bytes.

**Reply size limits.** Atryum also caps what it reads back from servers it calls, so a broken or hostile server can't exhaust its memory with an endless reply: 10 MiB for an MCP server's reply to a tool call or tool list (on HTTP or stdio), an LLM provider's reply to the judge and a ValidMind backend reply, and 1 MiB for OAuth metadata, client registration and token replies, and an agent-token issuer's OIDC discovery document and JWKS. A reply over its cap fails that one call with an error saying the reply is larger than the limit. From a stdio server's stderr, Atryum keeps only the first 64 KiB for error messages, ending with `…[stderr truncated]` when it dropped the rest; the server can keep writing. These caps are fixed.

When `backend.base_url` is empty, the ValidMind backend connection check is skipped for local standalone runs. When it is set, startup fails if credentials are missing or `GET /api/atryum/unstable/connection` is rejected. Environment variables override TOML: `VM_BASE_URL`, `VM_MACHINE_KEY`, `VM_MACHINE_SECRET`, and `VM_CONNECTION_TIMEOUT_SECONDS`.

## Running

Single-binary Go service.

```bash
go run ./cmd/atryum run -config atryum.toml
```

Docker Compose has two mutually-exclusive profiles (Postgres always runs):

```bash
docker compose --profile dev  up    # backend :8080 + Vite dev UI :5174/ui/
docker compose --profile prod up    # one binary, embedded UI :8080
```

The `dev` profile sets `ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS=true`, since its container listens beyond loopback; the `prod` profile starts only with an `[[auth]]` issuer in `atryum.toml` or that variable set (see [Agent identity](#agent-identity)). `docker compose up` alone starts only Postgres. Use `docker compose down -v` between profile switches if you hit port or network state weirdness.

The images run as a non-root user (UID 65532 for `Dockerfile.prod`, 1000 for `Dockerfile`) that owns `/app`, where the default SQLite database lives. A mounted `atryum.toml` must be readable by that user (mode 0644, or owned by it); a volume at `/app` written by an earlier, root-run image needs `chown -R 65532:65532` once, or Atryum fails to start (permission denied on its database or operator token file).

The release image also starts under an arbitrary UID whose group is root (0), as OpenShift's restricted security policy assigns: `/app` and the home directory (`/home/atryum`, which `HOME` points to) belong to group 0 and are group-writable, so `docker run --user 1000770000:0 validmind/atryum` works with no extra setup. A volume you mount at `/app` must be writable by group 0 too (`chown -R 65532:0 <path>` and `chmod -R g=u <path>`); OpenShift's persistent volumes usually are.

## Debugging

```bash
ATRYUM_MCP_DEBUG=1                                # concise MCP proxy activity
ATRYUM_AUTH_DEBUG_SKIP_VERIFY=1                   # local only — bypass inbound auth on agent runtime APIs
```

Or in TOML:

```toml
[auth_debug]
skip_verify = true
```

OAuth token replies are never logged: the debug line shows only metadata (status, size, token type, expiry, scope). Other debug lines are masked on a best-effort basis: common token, secret, API key and `Authorization` shapes in upstream replies, URLs, stdio arguments and logged session history are shown as `[redacted]`. Debug output can still contain tool inputs and outputs, so turn `ATRYUM_MCP_DEBUG` on only while troubleshooting and treat its logs as sensitive.

When `skip_verify` is on, no bearer is required, no claims are parsed, and no agent identity is set on the request. Local debugging only — do not enable in shared environments. Like running without `[[auth]]`, it needs a loopback `listen_addr` or `allow_unauthenticated_agents = true` to start.

## Server connection management

Runtime server resolution uses the `mcp_servers` table as the source of truth. Manage MCP server connections through the built-in UI at `/ui/` or the operator APIs under `/api/v1/servers`; do not treat TOML as the normal place to add or edit runtime MCP servers after bootstrap.

For HTTP-mode servers that use hosted OAuth, Atryum owns the browser connect flow. Admins enter the server URL, Atryum detects or assigns an auth provider where practical, and the UI shows provider/status plus `Connect` / `Reconnect`. OAuth tokens are stored separately, callback completion updates server auth status fields in the database, and missing or expired OAuth auth fails fast with actionable status fields. Current pragmatic provider support includes `github_hosted` for GitHub-style hosted HTTP servers plus a generic provider framework for future providers and discovery work.

`POST /api/v1/servers/{name}/test` updates server connection/auth status fields and returns the latest snapshot.

## How it differs from "just an MCP proxy"

A plain MCP proxy forwards JSON-RPC and maybe logs it. Atryum's value is what happens between receipt and forward:

- **Credentials never leave Atryum.** The agent gets the result; the upstream gets a credentialed call; the agent never holds the OAuth token.
- **Every call is a decision, not a pass-through.** Rules match on agent identity, server, and tool; the decision and its rationale are recorded.
- **The hook path covers what MCP doesn't.** Harness-local tools (file edits, shell, in-process functions) are mediated through the same rule engine via pre-tool hooks, so a single policy spans MCP and non-MCP tools.
- **Audit is the storage layer, not a side channel.** Invocations and their event streams are the canonical state; the UI, the SSE stream, and the per-agent listing are all just views over the same durable rows.
