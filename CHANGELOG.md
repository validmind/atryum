# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- `[server] trusted_login_hosts` (or `ATRYUM_TRUSTED_LOGIN_HOSTS`,
  comma-separated) lists login (authorization server) hosts that OAuth
  discovery, client registration and token requests may reach besides an MCP
  server's own host. Use it when an internal MCP server signs people in on
  another internal host (`mcp.internal` with `sso.internal`), which the
  refusal of internal addresses below otherwise blocks with no workaround.
  Each entry is `<mcp server host>=<login host>`, such as
  `mcp.internal=sso.internal`: the login host is trusted only for requests
  made for that MCP server, never for the others. Each side is a host name or
  IP address, matched by name (case, trailing dot and IDN spelling don't
  matter) on any port, whatever it resolves to. An entry without an MCP
  server, a scheme, port, path or wildcard, or a cloud metadata address fails
  startup; a name that resolves to the metadata address is still refused.
  Under `WithPublicUpstreamsOnly` the list doesn't apply: every host must be
  public.
- Host names with non-ASCII letters now match in their ASCII (punycode) form,
  for the registered upstream host as for a listed login host: an upstream
  registered as `mcp.bücher.example` was refused on its own host, since
  Go's HTTP client dials `mcp.xn--bcher-kva.example`.

- Stored upstream credentials can be encrypted at rest. Set
  `ATRYUM_ENCRYPTION_KEY` (or `[server] encryption_key`) to a 32-byte base64 or
  hex key and auth tokens, env and header values, OAuth client secrets, and
  OAuth tokens are stored with AES-256-GCM, on SQLite and PostgreSQL. It is
  optional: with no key, values are stored as before and a startup warning says
  so. Existing plain-text values are read as they are and encrypted the next
  time they are saved. A server whose credentials can't be decrypted (no key,
  or the wrong one) is listed with a `credential_error` and an alert on the
  Servers page instead of failing the whole list.
  Once credentials are encrypted, don't roll back to a build without this
  feature: it can't read the encrypted env and header values, and fails to list
  servers.

### Changed

- A tool result is no longer marked failed because its text contains "not
  found". Only a JSON-RPC error, `isError: true` or an HTTP error status marks
  a tool call failed. A server that reports errors only in plain text now shows
  those calls as succeeded.

### Security

- Agent-facing endpoints now pass on an error's text only when Atryum made it
  for the agent. Before, any error that wasn't recognised as a database error
  reached the agent as it was, so a database error wrapped in a way that hid
  its type, a credential that couldn't be decrypted, or an upstream that
  couldn't be reached sent its text (table names, internal addresses) to the
  agent. Now every message Atryum writes for agents (a missing tool, an unknown
  server, a disabled agent, a reused idempotency key, a wrong status, plan and
  session rejections) arrives exactly as before, and anything else gets a
  generic message for its status (`bad request`, `forbidden`, `conflict`,
  `not found`, `internal error`) with the detail in Atryum's log. This covers
  `/api/v1/invocations`, `/api/v1/external/invocations` (submit and outcome
  reports), `/api/v1/external/sessions`, `/api/v1/external/plans` (submit and
  cancel), and the JSON-RPC errors of MCP `tools/list`, `tools/call` and the
  Atryum plan and rules tools. Upstream failures on `tools/list` are now
  generic too, except an upstream rejecting the credential, which says
  `the upstream rejected the credential (HTTP 401)` without the upstream's
  reply. The Claude Managed Agents bridge follows the same rule: when it
  can't start an approved call, Claude's deny carries the refusal's text only
  if it is a public error. For embedders: an error from `WithEventHook` is no
  longer shown to the agent, on any of these paths, including the Managed
  Agents bridge. An error from a `WithUpstreamCredentials` function that isn't
  an `UpstreamUnavailable` is no longer shown either, except when it comes as
  a call runs: it is then recorded on the call as its failure, and the agent
  gets it as the tool result. For a refusal the agent should read, return
  `atryum.PublicError(msg)` from the event hook (found even when wrapped), or
  an `UpstreamUnavailable` with a `Message` from the credential function.
  What a call records as its result, and returns to the agent, is not changed
  here.
- Disabling an agent now stops it however it connects. Before, only its `atr_`
  API keys were refused: an IdP token, a self-declared agent ID or a Claude
  Managed Agent bound to the agent kept making tool calls and submitting plans.
  Invoke, Submit and SubmitPlan now refuse a disabled agent with `403`, and so
  does the MCP proxy for the methods it forwards to the upstream as they are.
- A key an admin issued for an agent they don't belong to stops working when
  the admin is made a member, whether on the Users page or by their identity
  provider at sign-in. Key resolution now checks that the key's creator is
  still an admin or a member of the key's agent, which also covers a user
  disable or member removal whose key revocation failed part-way. The check
  applies only to users Atryum's own sign-in created: an embedding program
  that writes `users` rows itself (such as Agent Authority) keeps its keys
  working, and `agent_members` is not read for them.
- Debug logs (`ATRYUM_MCP_DEBUG=1`) never print OAuth token replies. The
  token exchange and refresh used to log the token endpoint's raw reply,
  access and refresh tokens included; they now log the status, reply size,
  token type, expiry, scope, which tokens came back, and the OAuth `error`
  code of a failed reply. Other debug lines are masked on a best-effort
  basis: every MCP debug line (and the OAuth discovery and registration
  lines, and the AI evaluation line that logs a session's earlier tool
  calls) masks values in common credential shapes: JSON fields, parameters
  and `Header: value` lines named like a token, secret, password or API key,
  and the value after `Bearer` or `Basic`, so an upstream error that echoes
  a header back doesn't reach the log. Upstream URLs are logged without a
  user-info password or secret-named query values (`api_key=`,
  `X-Amz-Signature=`), and stdio arguments without the value of a
  secret-named flag (`--api-key ...`, `--token=...`). Only the first 4 KB of
  an upstream reply is read for a debug line. Debug output can still contain
  tool inputs and outputs, so turn it on only while troubleshooting and treat
  its logs as sensitive.
- A stdio MCP server no longer gets Atryum's whole environment (pentest
  finding GEM-ATR-06). Before, every stdio server process inherited Atryum's
  environment, including the operator token, backend and Anthropic keys and
  the database URL. Now it gets only a short list of host variables with no
  credentials among them (`PATH`, `HOME`, `USER`, `TMPDIR`, the locale, CA
  certificate and XDG directory variables, and their Windows equivalents),
  plus the server's own `env`. To pass other host variables to one server, name
  them in `ATRYUM_PASSTHROUGH_ENV` (any case) in that server's `env`; Atryum's own
  settings (`ATRYUM_*`, `VM_*`, `ANTHROPIC_API_KEY`, `DATABASE_URL`) are always
  refused: saving such a server returns 400 naming them, and such an
  `[[upstreams]]` entry stops startup. Passthrough names that look like
  credentials (`*TOKEN*`, `*SECRET*`, `*KEY*`, `*PASSWORD*`, `AWS_*`, ...) are
  allowed but logged as a warning, by name only.
  **Upgrading:** a stdio server that read a value, such as an API key, from a
  variable set for Atryum now fails to start or authenticate. Set the value in
  the server's `env`, or list the variable in `ATRYUM_PASSTHROUGH_ENV`, and
  test the server. List names in full, separated by commas or spaces: a list
  holding a wildcard, or a name with anything but letters, digits and
  underscores (or starting with a digit), is refused.
- `WithPublicUpstreamsOnly` lets an embedding program guard every connection
  Atryum makes for an HTTP upstream. A program whose upstreams are registered
  by people it doesn't trust with its network (a hosted service where each
  customer's admin adds MCP servers by URL) could otherwise be made to call an
  internal address and hand its reply to an agent (SSRF). With the option,
  initialize, tools/list, tools/call, forwarded MCP methods, redirects, the
  server test, and OAuth discovery, client registration and token exchange
  and refresh reach only public addresses: the upstream's own host is not
  trusted, and cloud metadata addresses (including Azure's `168.63.129.16`)
  are always refused. Each address is
  checked when the connection is dialed, so DNS rebinding can't get around
  it, and these connections ignore HTTP proxy settings. A refused call fails
  before connecting, with an error naming the host and the reason, not the
  address it resolved to.
  Stdio upstreams aren't covered. Without the option, nothing changes.

- The container images run as a non-root user. The release image
  (`Dockerfile.prod`) runs as UID/GID 65532 (`atryum`), the development image
  (`Dockerfile`) as UID/GID 1000 (`node`). `/app` is owned by that user, so the
  default SQLite database (`./atryum.db`) and the operator token beside it are
  written as before.
  **Upgrading:** if you mount a volume or host directory at `/app` (or wherever
  `database_path` points) that an earlier, root-run image wrote to, make it
  writable by the new user once before starting the new image, for example
  `chown -R 65532:65532 <volume path>`, or Atryum fails to start (permission
  denied on its database or operator token file). A bind-mounted
  `atryum.toml` must be readable by UID 65532 (mode 0644, or owned by 65532).
  On Kubernetes, `runAsUser: 65532` and `fsGroup: 65532` match the image. The
  Kubernetes example (`examples/kubernetes`) now mounts its config Secret
  with mode 0444 instead of 0400, so the image's user can read it.
- Dependencies with known vulnerabilities that Atryum's code calls are
  upgraded: `golang.org/x/net` v0.64.0, `golang.org/x/text` v0.44.0,
  `go.opentelemetry.io/otel` (and `sdk`, `trace`, the OTLP trace exporters)
  v1.47.0, `google.golang.org/grpc` v1.83.2. Binaries and images are built
  with Go 1.27.5 (`go.mod` requires Go 1.27 and pins `toolchain go1.27.5`),
  which carries the standard-library fixes. `govulncheck ./...` now reports no
  called vulnerabilities and runs in CI on every Go change and weekly.
  **Upgrading:** a program that imports Atryum as a Go module needs `go 1.27.0`
  or later in its own `go.mod` once it moves to this version.
- Rules on a tool or server name now hold against other spellings of that
  name (pentest finding SON-ATR-04). A deny rule on `delete_file` also denies
  `DELETE_FILE`, `Delete_File` and the full-width `ｄｅｌｅｔｅ＿ｆｉｌｅ`, instead of
  the call reaching a later, looser rule. Names are compared after Unicode
  compatibility normalization (NFKC), dropping invisible characters, and lower
  case followed by full case folding, the same cleaning `args.*` conditions
  get. A respelled name never makes a decision looser. In `pkg/policy`,
  `Evaluate` tries the cleaned names in its cleaned passes and keeps the
  stricter answer; there allow rules match only the name as sent, and a
  notify rule matches a respelled name unless a stricter rule after it decides
  the call, so a respelled call is still notified. In Atryum's approval rules,
  `auto_deny` and `human_approval` rules match a respelled name, a
  `human_approval` rule only when what would decide without it doesn't deny:
  the next exactly matching rule, or, with none, the `always_deny` policy. An
  `ai_evaluation` rule reached only by a respelled name sends the call to a
  person instead of the model, under the same condition, and `auto_approve`
  rules match only the name as sent. The upstream still receives, and the
  invocation record still shows, the name as the agent sent it. New
  `policy.Name` gives embedders the same cleaning for rules of their own.
- The cleaning `args.*` conditions get now also folds case fully (`ß` and `ẞ`
  are `ss`, `ς` is `σ`) and drops Unicode's other default-ignorable
  characters: variation selectors and characters such as U+034F and U+3164.
  Like the rest of the cleaning, it can only make a decision stricter.
  `policy.Clean`, which trims judge explanations, drops those characters too.
- OAuth discovery for an HTTP upstream no longer reaches internal addresses
  that the upstream chose. An upstream could list an internal URL as its
  authorization server, protected-resource metadata, registration endpoint
  or token endpoint, and Atryum fetched it when the server was saved and on
  **Connect** (blind SSRF). Now the registered upstream's host (by name, any
  port) is trusted whatever it resolves to; any other host must resolve to a
  public address. Loopback, private, link-local, unique-local, shared
  (`100.64.0.0/10`), reserved, multicast and unspecified addresses are
  refused (a NAT64 or 6to4 address is judged by the IPv4 address it carries),
  and the cloud metadata addresses (`169.254.169.254`, `fd00:ec2::254`, Azure's
  `168.63.129.16`) are refused
  always, even as the upstream's own host. The address is checked when the
  connection is made, so DNS rebinding can't get around it. Discovery,
  client registration and token exchange and refresh don't follow redirects,
  and connect directly rather than through an HTTP proxy. Calls to the
  upstream follow redirects only within its own host, and never from
  `https` to `http`. **Connect** names the
  refused host in its error. An authorization server on another internal
  host than the upstream's is now refused, including a token URL set by hand,
  unless it is listed in `[server] trusted_login_hosts` (see Added).
- Errors from OAuth client registration and token exchange or refresh no
  longer carry the remote server's reply. A registration or token endpoint on
  an internal address of the registered host could otherwise be read back
  through the **Connect** error (up to 400 bytes). Errors now show the HTTP
  status and, when the reply is OAuth JSON, its `error` code (such as
  `invalid_grant`); `error_description` and other text are left out. When
  the endpoint can't be reached or answers with something that isn't HTTP,
  the error says only that it couldn't reach the registration or token
  endpoint. Set `ATRYUM_MCP_DEBUG=1` to log the reply on the server
  (credentials masked; for a token reply, only its metadata).
- Request bodies have a size limit. Before, Atryum read and decoded a request
  body of any size, so one oversized MCP or API request could exhaust the
  gateway's memory and take it down for every agent and reviewer. A body over
  the limit is now refused with 413 before it is read into memory (on
  `/mcp/{server}`, as a JSON-RPC error). The ceiling, which is also the limit
  of the agent routes that carry tool arguments and results (`/mcp/{server}`,
  `/api/v1/invocations`, `/api/v1/external/invocations`), defaults to 10 MiB
  and is set with `[server] max_request_body_bytes` or
  `ATRYUM_MAX_REQUEST_BODY_BYTES`. The operator, review and agent-management
  API defaults to 1 MiB, set with `[server] max_api_request_body_bytes` or
  `ATRYUM_MAX_API_REQUEST_BODY_BYTES`.
  Approving or denying an invocation, approving, denying or revising a plan,
  and creating a session still accept an empty body, but a body they can't
  read now stops the request (413 over the limit, 400 if it isn't JSON)
  instead of carrying on without it, for example approving without the
  requested `create_rule`.
- Only an admin can connect a Claude Managed Agent to an Atryum agent.
  Before, any signed-in member could create an agent with
  `claude_managed_agents` and, if the remote agent wasn't connected yet,
  Atryum wrote its ownership metadata to it with the org's Anthropic key and
  answered its tool calls under the member's charter. A non-admin now gets
  403 on `POST /api/v1/agents` with `claude_managed_agents`. Where an
  embedding program's authorizer lets members edit agents, a member's
  `PATCH /api/v1/agents/{id}` that adds, replaces or removes any gets 403 too;
  one that omits the field, or sends back the agent's current Claude Managed
  Agents, still works and leaves them as they are, with no call to Anthropic.
- A Claude Managed Agents tool-use event replayed with its kind changed
  (`agent.tool_use` vs `agent.custom_tool_use`) is now a conflict, like a
  replay with a changed tool or input, and is ignored. Before, Atryum took it
  as the same call and answered Claude with the other kind's confirmation
  (`user.custom_tool_result` instead of `user.tool_confirmation`, or the
  reverse). The decision itself was never affected. The reply always uses the
  kind first recorded for the event; a call whose kind record is missing
  (its kind write failed after the call was submitted) has nothing to compare
  and is handled as before.
- Deleting an agent that has Claude Managed Agents connected is admin-only
  too, since it disconnects them. Where an embedding program's authorizer
  lets members delete agents, a member's `DELETE /api/v1/agents/{id}` on such
  an agent gets the same 403, before anything is changed. Agents with none
  connected are unchanged.
- A Claude Managed Agent's binding now decides which Atryum agent its calls
  belong to, ahead of any agent's aliases (`agent_ids`). Before, an alias on
  a bound Claude agent ID won, and the API's conflict checks, which run before
  the write, could let a member add such an alias while an admin's connect
  was in progress. The startup warning for an identity that is one agent's
  alias and another's binding now says the calls go to the bound agent.
- Creating an agent is admin-only (pentest finding GEM-ATR-01). Creating
  one sets the charter its calls are judged against, the runtime agent IDs it
  answers to and whether it is enabled, and makes the creator its owner, who
  can issue its API keys; any signed-in member could do all of that. Now
  `POST /api/v1/agents` checks the new `authz.ActionAgentCreate` before it
  reads the request, and `authz.Default` grants it to admins only, so a
  member gets 403 and nothing is written. Admins, no-auth deployments and the
  operator token are unchanged. Agents members created before keep their
  owners, and those owners can still issue and revoke keys for them; review
  them on the **Agents** page. The console hides **New Agent** and **Sync from ValidMind** (also admin-only) from members,
  and `atryum setup claude` and `atryum agent create` tell a member to have an
  admin create the agent and add them, then pick it with `--agent`. Embedding
  programs with their own authorizer (`atryum.WithAuthorizer`) decide
  `ActionAgentCreate` themselves: one that delegates to `authz.Default` gets
  admin-only creation, and one that allows actions it doesn't know about
  lets members keep creating agents.
- Replies from servers Atryum calls are size-capped: 10 MiB for MCP results
  (HTTP and stdio), LLM judge replies and ValidMind backend replies, 1 MiB for
  OAuth metadata, client registration and token replies. A reply over its cap
  fails that call instead of being read into memory whole.
- Atryum keeps only the first 64 KiB of a stdio server's stderr. Before, a
  server writing hundreds of MiB to stderr grew Atryum's memory by as much and
  put all of it into the call's error message. The rest is dropped, the message
  ends with `…[stderr truncated]`, and the server can keep writing.
- On stdio, Atryum takes only the reply whose id matches the request it sent;
  replies for other ids are skipped.
- An agent's poll of its own approved plan's status no longer gets past an
  auto-deny rule. The poll used to be approved before invocation rules were
  checked; now a matching auto-deny rule denies it like any other call.
- The status-poll shortcut (which approves a poll of the agent's own plan
  without asking the adherence judge) accepts a much narrower command, and
  sends everything else to the judge as before:
  - argv-style commands are checked one element at a time, and each element
    must be a plain word with no quotes, spaces, `$` or other shell syntax;
  - shell commands may use only plain words, single quotes, and double quotes
    with `$NAME` (in header values only); backslashes, globs, `~`, `${...}`
    and unterminated quotes are refused;
  - curl headers must be `Name: value` (no `@file`);
  - curl's verbose flag (`-v`, `--verbose`) is refused, as are `--trace*`,
    `-i`/`--include` and `-w`/`--write-out`;
  - a trailing `| jq` may only select fields (`.status`, `.actions[0].tool`),
    with `-r`/`-c`/`-M` at most: no builtins such as `env` or
    `input_filename`, no `$ENV`, `@sh` formats, `-n`, `-R`, `-f`,
    `--rawfile`, `--slurpfile` or file arguments.
- `PATCH /api/v1/external/invocations/{id}` records one outcome per
  invocation. Two reports sent at the same moment could both be written, so
  the second overwrote a finished invocation's status, result and completion
  time, or moved it back to `executing`, leaving contradictory events in the
  audit log. Now each report is written only if the invocation is still in
  the status it was read in: the loser gets `409 Conflict` and changes
  nothing. Repeating the recorded outcome still returns `200`. The endpoint
  also accepted reports for calls the gateway proxied itself (`/mcp/{server}`
  or `POST /api/v1/invocations`), so an agent could report a result for its
  own call that the upstream never returned. Those now get `403 Forbidden`;
  only invocations created by `POST /api/v1/external/invocations` accept
  reports.
- Agent-facing and unauthenticated endpoints no longer return raw database
  errors (such as `sql: no rows in result set`). An unknown record now
  answers 404 `not found` and any other store failure 500 `internal error`,
  with the detail written to Atryum's log instead. This covers the external
  plan endpoints (`/api/v1/external/plans/...`, where a path such as
  `{id}/events` is answered like an unknown plan), the external invocation
  and session endpoints, `/api/v1/invocations`, `/api/v1/agent/rules`, the
  `/agent_ids`, `/invocations/` and `/models/` machine-key endpoints, and the
  JSON-RPC errors of MCP `tools/list`, `tools/call` and the Atryum plan and
  rules tools. Validation messages (a missing goal or tool name) still
  reach the caller as before. The upstream OAuth callback
  (`/api/v1/mcp/oauth/callback`) shows a generic page on failure (404 for an
  unknown or expired sign-in, 500 for a store failure, 400 otherwise); the
  console still shows why a connect failed on the server.
- The operator sign-in cookie is `Secure` whenever the browser reaches
  Atryum over HTTPS: a TLS connection, a proxy's `X-Forwarded-Proto: https`
  (now also its first entry when a chain of proxies sends a list), or an
  `https://` `[server] public_base_url`. The last covers a proxy that
  terminates TLS and forwards plain HTTP without `X-Forwarded-Proto`, which
  left the cookie without `Secure` before. It stays `HttpOnly` and
  `SameSite=Strict`. With plain HTTP and no `https://` `public_base_url`
  (local development on `http://localhost`) the cookie is not `Secure`, as
  before. If you set an `https://` `public_base_url` but sign in over plain
  HTTP on another host name, the browser drops the cookie: sign in through
  the public URL.
- Demo Keycloak: no default admin password (set `KEYCLOAK_ADMIN_PASSWORD`;
  `just up` generates one), anonymous Dynamic Client Registration closed
  unless `KEYCLOAK_ALLOW_ANONYMOUS_DCR=true`, and the `atryum_admin` claim now
  comes from the `atryum-admin` realm role (demo user `admin`); set
  `admin_claim_value = "atryum-admin"`.

### Fixed

- The release image (`Dockerfile.prod`) starts under an arbitrary UID whose
  group is root (0), as OpenShift's restricted security policy assigns (for
  example `docker run --user 1000770000:0`). It failed before because `/app`,
  where Atryum writes its SQLite database and operator token file, was
  writable only by its owner. `/app` and `/home/atryum` now belong to group 0
  and are group-writable, and `HOME` is set to `/home/atryum`. The default
  user (UID 65532) is unchanged. A volume you mount at `/app` must be writable
  by group 0 for this (`chown -R 65532:0` and `chmod -R g=u` on it).
- With `[otel] enabled = true`, health and readiness probes (`GET /healthz`, and
  `GET /readyz` where an embedding program mounts it) no longer create a trace
  per request. Probes are still answered as before; a trace list now shows only
  invocations, judge calls and operator API activity.
- A `Submit` call left `received` because the process deciding it died before
  the decision committed is decided by a retry with its idempotency key, 5
  seconds or more after it was saved, instead of answering `received` forever.
  The decision is recorded only while the call is still `received`, so retries
  racing on several replicas, or the first replica finishing late, record one
  decision and one set of events, and each caller gets that decision. A
  decider may be asked more than once for such a call; side effects it has
  outside Atryum's transaction can repeat: past the 5 seconds, every retry
  that arrives while a decision is in flight asks the decider again. `Invoke`
  calls are not decided again. With replicas on Postgres, set
  `idle_in_transaction_session_timeout` (or TCP keepalives) so a retry's write
  doesn't wait indefinitely on the dead replica's open transaction.
- With a decider, a denial is now recorded past request cancellation (for up
  to 30 seconds) and returned even when its write fails, as denials from rules
  already were. Before, a cancelled request left it unrecorded and a failed
  write returned an error.
- On the submit path, `invocation.rule_evaluated` events now commit with the
  decision they lead to (and reach an event hook with the decided
  invocation), not one by one before it.
- Replicas starting together on an empty Postgres database no longer fail on
  `duplicate key value violates unique constraint "mcp_servers_pkey"`: saving
  the configured `[[upstreams]]` runs in one read committed transaction under
  a per-tenant advisory lock, so one replica saves them and the others find
  them saved, whatever the database's default isolation level.

## [0.11.0] - 2026-11-22

### Added

- `POST /api/v1/external/invocations` accepts an optional `cwd`: the working
  directory the harness ran the call in, as the harness reports it. Atryum
  stores it on the invocation (migration 035, `invocations.cwd`) and hands it
  to an embedding program's decider as `ToolCall.Cwd`, so a decider can
  resolve a relative path in the call's input. It is not verified, and one
  longer than 1024 bytes is dropped.
- `atryum.WithAgentMiddleware` wraps every agent route's request (the routes
  `WithRequestTenant` covers) once Atryum has authenticated it. The
  middleware reads the tenant with `tenant.From` and may answer the request
  itself, so an embedding program serving many tenants can cap each one's
  requests in flight and keep one tenant's burst from holding every database
  connection. A request whose credential doesn't verify never reaches it.

### Changed

- With no admin-enabled `[[auth]]` block, the UI and the review/operator APIs
  now require an operator token instead of being open. Atryum generates the
  token on first start, saves it (mode 0600) to `atryum-operator-token`
  beside the SQLite database (`[server] operator_token_file` to move it), and
  logs a sign-in link on that first start only (later starts log just the
  token file path). The link stores the token in an HttpOnly, SameSite=Strict
  cookie; the UI also has a token sign-in screen, API clients send
  `Authorization: Bearer <token>`, and the CLI reads `ATRYUM_OPERATOR_TOKEN`.
  The `[api_key]` machine key is still accepted. Set `[server] operator_token`
  or `ATRYUM_OPERATOR_TOKEN` to choose the token, or
  `[server] operator_api_open = true` / `ATRYUM_OPERATOR_API_OPEN=true` to keep
  the previous open behaviour. Deployments with an admin-enabled `[[auth]]`
  block, `skip_verify`, or an external decider are unaffected.
- Upstream MCP server credentials are write-only in the operator API, like
  the OAuth client secret already was. Server responses carry
  `has_auth_token`, `auth_headers[].has_value` and `env` keys with blank
  values in place of the bearer token, custom header values and env values.
  The Servers page shows stored credentials as unchanged placeholders. A
  stored header value is matched by the header's name, so the page asks for
  the value again when a stored header is renamed instead of saving it
  without one.
- Saving a server keeps stored credentials the request leaves empty: a blank
  `auth_token`, an `auth_headers` entry with a blank value (matched by name),
  or, for a stdio server, an `env` entry with a blank value. Set
  `clear_auth_token: true` to remove the bearer token; leave a header or env
  key out to remove it. Before, an omitted `auth_token` cleared the token.
- Stored credentials stay with the destination they were saved for. A save
  that points an HTTP server's base URL at another host, or changes a stdio
  server's command or args, is refused while it leaves a stored value blank;
  enter the value again or remove it. Stored OAuth tokens are dropped when the
  host changes. A credential stored under one mode (HTTP or stdio) is not
  reused after the server switches mode.

## [0.10.0] - 2026-11-12

### Added

- `WithIssuerResolver` lets an embedding program add agent-token issuers while
  Atryum runs. A token whose `iss` no `[[auth]]` block names is looked up
  through it, with the request's tenant on the context, and verified against
  the config it returns as an `[[auth]]` block would be (enabled, matching
  audience, https issuer and JWKS URL), except that the JWKS URL is required:
  runtime issuers never use OIDC discovery. `[[auth]]` wins for its own issuers,
  an error from the resolver refuses the token (401), and a resolved issuer
  never allows operator login. Signing keys are cached per tenant, issuer and
  JWKS URL. With a resolver set, `WithRequireAgentAuth` no longer needs an
  `[[auth]]` issuer at startup. `AuthConfig` aliases the `[[auth]]` fields.

## [0.9.0] - 2026-11-10

### Added

- `WithUpstreamCredentials` lets an embedding program choose the credential
  for each upstream contact. Atryum asks it, with the verified caller (agent
  ID, issuer, auth method, key ID) and why it is calling (`list`, `call`,
  `forward`, or `execute` just before a call runs), on every path that
  resolves an HTTP upstream (never for a stdio server, which no token can
  reach, nor for a stuck report, which needs only the server's name), and
  again right before a call executes, so a call held for approval and
  released later uses the credential as it stands then. An error from it aborts that contact and reaches the caller (a
  `tools/list` gets JSON-RPC -32000, a call `invocation.failed`) instead of
  falling back to a stored token. With the option set, the stored OAuth
  credential overlay (`oauth_credentials`) is never applied. Without it,
  nothing changes.
- Upstream MCP sessions are keyed by the credential's `SessionKey`, so callers
  using different credentials never share an `Mcp-Session-Id`. A 401 from the
  upstream clears that credential's session and calls its `OnUnauthorized`
  before the error is returned, so the embedder can renew it.
- The credential function can return an `UpstreamUnavailable` for a caller who
  can't use a server yet. A `tools/list` is then answered with the tools it
  carries (for example one placeholder that explains and links) instead of an
  error, which a harness such as Claude Code swallows, leaving the server
  connected with no tools and no reason; an `initialize` adds its
  `Instructions`; any other contact fails with its `Message`. The upstream is
  never contacted. A new `UpstreamInitialize` purpose lets the function look
  the caller up when a session starts, without renewing or sending anything.
- A `401` from an upstream on a tool call or a tool listing now reads "the
  upstream rejected the credential (HTTP 401)" instead of "unexpected end of
  JSON input", which is what an empty 401 body used to decode as.
- `WithRequestTenant` lets one Atryum serve many tenants. Every agent route
  asks the embedding program which tenant a request acts for, before it
  authenticates anything, and runs the request as that tenant: the agent key
  lookup, the decider, the event hook and the upstream call. A key from
  another tenant is unknown, and a request the program can't place gets
  `401`, with the `WWW-Authenticate` challenge MCP clients follow to sign in
  when an IdP is configured. With it set, a query whose context names no
  tenant fails (`ErrNoTenant`) instead of acting for the default tenant. That
  includes the embedding program's own queries on Atryum's pool, and the
  routes no request tenant reaches: the operator API, UI and OAuth connect
  flow, and `/agent_ids`, `/invocations/` and `/models/` (`500`). It needs
  PostgreSQL and a login row-level security binds: Atryum refuses to start
  on SQLite, or as a superuser, a `BYPASSRLS` role or an owner of the
  tables. A hook that errors or panics is logged; one that returns "" for
  an unknown credential isn't.
- `WithTenants` lists the tenants for work no request starts: Claude Managed
  Agents sessions are resumed and discovered in every tenant, as that
  tenant. Without it, as before, only the default tenant's.
- `tenant.Lookup` reports whether a context names a tenant.

### Security

- The config file's `[[upstreams]]` belong to the default tenant. Before, a
  tenant with no server of a given name fell back to the config upstream of
  that name, with the config's credentials, and listed every config
  upstream when it had no servers of its own.

### Fixed

- Managed Agents watchers are keyed by tenant and session, so one tenant's
  session never replaces another tenant's watcher.
- The MCP client name and version Atryum remembers from `initialize` are
  keyed by tenant, so one tenant's client never labels another tenant's
  calls when both come from the same address and User-Agent.

## [0.8.0] - 2026-11-05

### Added

- Tenants, for programs that embed Atryum and serve more than one
  organization from one Postgres database. Every table has a `tenant_id`, and
  every primary, unique and foreign key starts with it, so names are unique
  per tenant and no row can point at another tenant's. Postgres row-level
  security shows a connection only the rows of the tenant it set in
  `app.tenant_id`. Atryum's pool sets it before each statement from the
  request's context (`tenant.With` in `pkg/tenant`; a context that names none
  acts for `default`). `atryum.OpenPostgres` opens such a pool for an
  embedder's own queries. Row-level security binds only a role that neither
  owns the tables nor has `BYPASSRLS`, so an embedder serving several tenants
  connects as one. A standalone Atryum, and every SQLite database, stays one
  tenant, `default`, and needs no change.

### Changed

- Migration 034 needs Postgres 15 or later (it uses `ON DELETE SET NULL` with
  a column list).
- A pool that skips Atryum's opener (a plain `sql.Open("pgx", ...)`) must set
  `app.tenant_id` before writing to Atryum's tables, or the insert fails: the
  column's default reads that setting. The `*sql.DB` handed over by
  `WithDatabase` already does. The connection under `database/sql`'s `Raw` is
  no longer a `*stdlib.Conn`; it still has `Conn() *pgx.Conn`.
- Atryum's connections keep the tenant as a session setting, so they need a
  session that stays one connection. A pooler in transaction mode, such as
  PgBouncer's, would carry one request's tenant into another's.

### Security

- Any signed-in user could take over another agent's Claude Managed Agent.
  `POST /api/v1/agents` is open to every user, and Atryum resolves an
  identity by an agent's aliases (`agent_ids`) before its Claude Managed
  Agent bindings, so an alias on a Claude agent ID bound to another agent took
  that agent's calls, which then ran under the alias holder's rules and
  charter. This happened whether the alias came first or the binding did.
  `force_claude_managed_agent_connect` likewise let any user move a binding
  off another agent. Now an alias on a Claude agent ID bound to another agent,
  and a binding of a Claude agent ID that is another agent's alias, are both
  refused (409, for admins too), and only an admin may force connect (403
  otherwise). An admin's force connect also removes the Claude agent ID from
  any other agent's aliases, so an alias can't lock admins out of binding it.
  The checks run before the write, not in one transaction, so two concurrent
  requests can still both pass; the startup warning below finds those.
- A 409 for an identity another agent holds names that agent only to an
  admin. Members see only their own agents, so they're told the ID is
  claimed by another agent.
- At startup Atryum logs a warning for each identity that one agent has as an
  alias while another has it bound, made before these checks existed. Its
  calls go to the alias holder until it's removed from one of them.

### Fixed

- Submits that arrive together for a new `client_session_id` now share one
  session. Before, each could miss the lookup and mint its own `ses_` row, so
  a parallel first tool call got a different `session_id` from its sibling
  and its judge history (and anything else keyed on `session_id`) was split.
  Sessions minted from `client_session_id` now get an ID derived from the
  agent binding and `client_session_id`, and a duplicate insert is a no-op.
- A tool call's arguments keep their numbers as the agent wrote them. The
  MCP proxy, `POST /api/v1/invocations`, `POST /api/v1/external/invocations`
  and the managed-agents bridge decoded arguments into `float64`, so an
  integer beyond 2^53 or a decimal with more digits than `float64` holds
  changed: a transfer to account `9007199254740993` reached the upstream
  tool, the decider, the stored invocation and its events as
  `9007199254740992`, and a hook's own check refused the call because the
  invocation no longer matched it. They are decoded with `UseNumber` now,
  so arguments hold `json.Number`. Rule conditions read an exact number as
  before (`2.50` is `2.5` for `eq` and `in`), and any other as written;
  `gt` and `lt` compare as `float64`, as before. The AI summary of an
  invocation gets the same digits, so it no longer names `…992`.
- `policy.ExactNumber` reports whether a `json.Number` survives `float64`,
  for an embedder that hashes or compares arguments: two calls that differ
  only in a digit `float64` can't hold must not count as the same call.

## [0.7.0] - 2026-10-28

### Added

- A denied agent is told why. `policy.Verdict` carries the judge's account of
  its decision — its reasoning, the charter clauses it relied on and the
  parts of the call it quoted with what each does — and `policy.Result`
  carries it to the caller as `Judge`, with `JudgeErr` set instead when the
  judge was asked and could not answer. `invocation.Explanation` puts the
  same account on a `Decision` and on an invocation's `Approval`
  (`explanation` on the API), and a `Decider` that fills it in has it
  rendered for the agent whose call it was, on a denial. The account says
  why a call was refused, never what would get it allowed: an agent works
  that out from its charter rather than being handed a route around the
  decision. Atryum's own AI evaluation has only a reason to give, which it
  already sent, so a structured account comes from a `Decider` that fills
  one in.
- An account is model-written text, drawn partly from arguments the calling
  agent chose, and it is rendered back into that agent's context, so it is
  treated as untrusted data. `Explanation.Bounded` trims it to
  `MaxEvidence`, `MaxClauses` and the length limits beside them, turns
  control characters and line breaks into spaces, and is applied to every
  decider's answer as it arrives. `invocation.DeniedText` renders it inside
  a marked block labelled information rather than instructions, so an
  account cannot pose as part of Atryum's own message, and cleans the one
  line reason above it the same way. Everything in an account reaches the
  agent, so a decider puts nothing in it the agent may not see.
- The bundled hooks (`examples/shared-agent-hook`, `examples/pi-extension`)
  print the text Atryum rendered for a refused call instead of composing
  their own, so an agent refused through a hook and one refused over the MCP
  proxy are told the same things in the same order.

### Changed

- **Breaking:** `policy.Judge` returns `(Verdict, error)` in place of
  `(Action, error)`. A judge that only decides becomes
  `return policy.Verdict{Action: a}, nil`; one that explains itself fills in
  the rest. `policy.Result.Basis` is unchanged, so anything reading the basis
  text keeps working. `Verdict` embeds `policy.Explanation`, which
  `invocation.Explanation` aliases, so an account passes from the rule
  engine to a decision without being copied field by field.
- Every path that denies a tool call renders its message through
  `invocation.DeniedText`, so every agent is told the same things in the
  same order. A call denied by an `auto_deny` approval rule now carries the
  reason it already recorded but previously kept to itself.
- **Breaking:** a `Judge` that answers `""`, or anything other than allow,
  deny, human or the new `policy.ActionNext`, now sends the call to a person
  ("… → judge gave no verdict, a person decides") instead of moving on to the
  level's next matching rule. A judge that means to defer returns
  `ActionNext`; an embedder whose judge returned `""` to defer must return
  `ActionNext` instead.

### Security

- A judge reply that couldn't be read no longer reaches the next matching
  rule, which is often a broad allow: behind `payments over 10000 → judge`
  then `payments → allow`, a large payment whose judge reply was cut off or
  malformed was allowed. The agent writes the arguments the judge reads, so
  it could steer the reply there. In `pkg/policy` (above) and in the
  standalone service, where a verdict from the ValidMind backend's judge
  other than `next_rule` that Atryum doesn't recognise now goes to human
  approval instead of the next rule.

## [0.6.0] - 2026-10-23

### Fixed

- `policy.Evaluate` now also decides two cleaned-up copies of each call (one
  with spelling settled, one with paths cleaned too) and keeps the strictest
  answer, so a deny or hold rule on an argument is no longer evaded by
  another spelling of the same value: `//etc/passwd`, `/tmp/../etc/passwd`,
  `/ETC/passwd`, `%2Fetc%2Fpasswd`, `file:///etc/passwd`, extra spaces,
  zero-width characters or full-width letters. Windows paths are cleaned the
  way Windows opens them: `C:\..\Windows`, `\\?\C:\Windows`, `C:\Windows.\`,
  `SAM::$DATA` and `SAM:stream` all match a rule on `C:\Windows\`. A shell
  command is never only read as a path, so `rm  -rf ../x` still matches a
  rule on `rm -rf`. A second key that only differs in case (`"PATH"` beside
  `"path"`) can't hide the argument, two rules with the same ID are still
  two rules, and facts are compared as the embedder set them. Cleaning can only make a
  decision stricter, never more permissive; the call that runs is the one the
  agent sent, and a judge is asked at most once per rule. Short names
  (`PROGRA~1`), shares, environment variables and links still name a file
  in ways text alone can't tell: prefer allow rules on paths, and see
  `policy.AmbiguousPath` below.

## [0.5.0] - 2026-10-23

### Added

- `policy.AmbiguousPath`, for `facts.ambiguous_path`: true when a call's
  arguments hold a path only the machine running the tool can resolve: a
  variable (`%SystemRoot%`, `$HOME`), a leading `~`, a Windows short name
  (`PROGRA~1`), a share or device (`\\host\C$`, `\\.\pipe`), a drive-relative
  path, a relative path that climbs out (`../../etc`) or a `/proc` link. A firm
  rule on it sends such calls to a person. The `pkg/policy` package doc and
  the new "Path arguments" section of `docs/architecture.md` describe allow
  rules on paths and what upstream servers must check themselves.
- Per-user access views in the Users UI: clicking a user (or the new
  **Agents** / **Keys** links on their row) opens `/ui/users/{id}/agents`
  and `/ui/users/{id}/keys`, listing the agents that user is a member of
  and every API key they have issued across agents, with membership
  removal and key revocation in place. Backed by two new admin endpoints,
  `GET /api/v1/users/{id}/agents` and `GET /api/v1/users/{id}/keys`; the
  latter returns the usual key rows plus an `agent_name` field.
- Several Claude Codes on one machine can now act as different Atryum
  agents. `ATRYUM_HOME` is the single root for everything the Claude hook
  touches: `atryum setup claude` and `atryum hooks install claude-code`
  install the hook script under `$ATRYUM_HOME/hooks/`, reference it by
  absolute path, and bake `ATRYUM_STATE_DIR=$ATRYUM_HOME/agent-hook-state`
  into the hook commands whenever the home is not the stock `~/.atryum`.
  The `claude-code` hook target honours `CLAUDE_CONFIG_DIR` for the
  `settings.json` it writes, and without `--agent` the default agent and
  key names gain the home's basename so two instances do not share an agent
  record. One env pair per instance is enough:
  `ATRYUM_HOME=~/.atryum-b CLAUDE_CONFIG_DIR=~/.claude-b atryum setup claude`,
  then launch Claude Code with the same two variables. The shared hook also
  falls back to `$ATRYUM_HOME/agent-hook-state` when only `ATRYUM_HOME` is
  set. Default installs are unchanged.
- `pkg/atryum.WithDecider`: an embedding program decides every tool call on
  every path (MCP proxy, direct invocation, harness hook, Managed Agents
  bridge) as allow, notify, deny, or pending with a review ID. Atryum's rules,
  plans, default policy, operator API and UI are then not used; a decider error
  denies the call.
- `pkg/atryum.WithAgentAPIKeys(enabled)`: turns agent API keys (`atr_…`) on
  or off for the agent routes. They stay on by default, and are off by
  default under `WithDecider`, whose embedder keeps its own agent registry;
  when off, an `atr_` bearer gets 401 on `/mcp/`, `/api/v1/invocations` and
  `/api/v1/external/*`.
- `pkg/atryum.WithEventHook`: called inside the transaction that changes an
  invocation, with that transaction, so an embedding program can append its
  own records atomically.
- `pkg/atryum.Migrate` applies the built-in and extension migrations without
  starting the server.
- `pkg/atryum.WithDatabaseURL` sets the database URL for an embedding
  program, overriding `server.database_url`.
- `pkg/atryum.WithRequireAgentAuth`: the server refuses to start without an
  enabled `[[auth]]` issuer or with `auth_debug.skip_verify` (or
  `ATRYUM_AUTH_DEBUG_SKIP_VERIFY`) set, or with an issuer or JWKS URL that
  is not HTTPS (plain HTTP is allowed only on loopback), and agent routes
  reject any request without a verified agent identity.
- `pkg/policy`: a two-level rule engine (firm and agent rules, first match per
  level, strictest level wins, judge rules that fall back to a person; a level
  whose matching rules are all judges with no verdict is `human`, never a
  pass to the other level) and a secret-literal detector, `ContainsSecret`,
  for `facts.contains_secret`.
- `pkg/atryum.WithStuckReports`: the MCP proxy offers `atryum_report_stuck`
  (`task`, `boundary`, optional `detail`, capped at 1, 1 and 4 KB). It
  authorizes nothing; it records an invocation of that tool in the new status
  `reported`, which the event hook sees once, as `invocation.stuck_reported`,
  and acknowledges the agent. The server in the MCP path must be configured.
- `pkg/atryum.WithDBPool` and `[server.database_pool]` size the PostgreSQL
  connection pool, which now defaults to 20 open and 10 idle connections,
  idle ones closed after 5 minutes and each replaced after 30 (it was
  unbounded).
- `server.database_listen = false` turns off the PostgreSQL decision listener
  (for PgBouncer in transaction mode, which never delivers notifications);
  held calls then re-read their row every 250 ms.
- `pkg/atryum.WithResolvePending` hands an embedding program a
  `ResolvePending(ctx, tx, invocationID, approve, actor, reason)` that approves
  or denies a held call through Atryum's own compare-and-set path, inside the
  embedder's transaction (or Atryum's own when `tx` is nil): the event row,
  the event hook and the Postgres wake-up all commit with it. A call no longer
  pending returns an error wrapping `atryum.ErrNotPending`.

### Fixed

- The shared agent hook (Claude Code, Codex, Cursor) no longer waits
  without limit for a held call. Claude Code and Codex kill a hook after
  600 seconds by default and then let the call run, so a call left
  pending past that ran unapproved. The hook now denies it after
  `ATRYUM_HOLD_WAIT_MS` (default 540000, nine minutes), counted from its
  start.

- `GET /api/v1/agent/rules` and the MCP `tools/list` policy annotations
  now resolve API-key-authenticated agents by their `agents.id`, the same
  lookup order the enforcement path uses. Before, a key-authenticated
  agent's UUID never matched the `agent_ids` alias list, so the advisory
  response silently fell back to the sync default agent's rules (or none)
  while enforcement used the right ones.
- `atryum hooks install` now always replaces previously installed Atryum
  hook entries. Running it after `atryum setup claude` used to leave the
  env-prefixed entries in place and add bare copies beside them, firing the
  hook twice per event with the second copy hitting Atryum unauthenticated.
- Roles set in the Users UI (or via `PATCH /api/v1/users/{id}`) are kept
  across logins. A new `users.role_source` column (migration 031) records
  `manual` once an operator sets a role; `UpsertLogin` only refreshes role
  from the IdP admin claim while it is still `idp`. The API exposes
  `role_source` on user rows.
- `/api/v1/agents/{id}/members` authorizes before probing the agents table,
  so a non-member gets 403 for unknown and existing ids alike instead of an
  enumeration oracle (the keys route already did this).
- `atryum setup claude --help` prints the `setup claude` usage with its
  `--url`/`--agent`/`-y` options; it used to be caught by the generic
  `setup` help scan and print the parent usage instead.
- `docker-compose.yml` publishes Postgres on `127.0.0.1:5432` rather than
  all interfaces; the credentials in that file are static, so a `0.0.0.0`
  bind exposed the whole database to anyone who could reach the host.
- Upstream OAuth discovery now tries the RFC 8414 / RFC 9728 *path-inserted*
  well-known URLs (`https://host/.well-known/oauth-authorization-server/<path>`
  and `.../oauth-protected-resource/<path>`) before the path-appended and
  host-root forms, and the `WWW-Authenticate` challenge probe falls back to
  a POST when the server answers GET with 405. Hosted MCP servers that only
  publish metadata at the path-inserted URL (for example LaunchDarkly's
  `https://mcp.launchdarkly.com/mcp/launchdarkly`) previously failed with
  "could not determine an OAuth strategy for this server" and can now be
  connected via Dynamic Client Registration without a manual authorize URL
  or client id.
- The upstream OAuth callback now marks the connect session **failed** (and
  logs `[mcp-auth] complete_connect failed …`) on every error path, not
  only a rejected token exchange. Previously a failure while loading the
  server, resolving the auth provider, or storing the credential returned a
  bare error page that closed itself, and the Servers UI kept polling a
  session stuck on `pending`, showing "Connecting…" forever. OAuth token
  exchange and refresh requests also get a 30 s timeout instead of sharing
  the untimed upstream HTTP client.
- The MCP proxy now answers JSON-RPC `ping` itself whenever the request
  cannot be forwarded to the upstream (stdio servers, no forwarder, or an
  upstream resolve/transport failure), returning the empty result the MCP
  spec requires instead of `-32601 method not found`. Harnesses that use
  `ping` as a health check (for example the Orchestrator) no longer show
  the Atryum integration as "error" while tools sync and invoke fine.
  HTTP upstreams still see `ping` passed through unchanged.

- The **you** badge on the Users page now sits beside the user's email
  instead of stacking under their name.

### Security

- The shared agent hook no longer writes Atryum API keys (`atr_…`) to its
  on-disk token cache. The key already lives wherever `ATRYUM_TOKEN_COMMAND`
  reads it from, so the cache was a second plaintext copy for no gain. Other
  token kinds are still cached as before.
- `atryum setup claude` and the shared hook refuse to send a bearer token
  over plain `http://` to a non-loopback host. Loopback http stays allowed
  for local development; pass `--allow-insecure-http` to `setup claude`
  (which bakes `ATRYUM_ALLOW_INSECURE_HTTP=1` into the hook commands) or set
  that variable yourself to accept a trusted private network.

### Changed

- How the caller authenticated is recorded on each invocation (migration
  033: `auth_issuer`, `auth_method`, `auth_key_id`) and passed to an
  embedder's decider as `ToolCall.Auth` and event hook as
  `Change.Invocation.Auth`: the issuer, the method (`jwt`, `api_key`,
  `managed_agent` for a session the Managed Agents bridge registered, or
  `no_auth` for a self-declared agent ID) and the API key's or session's id.
  Stuck reports record the reporting caller's.
- The migration runner checks each recorded migration's name as well as its
  number, and refuses to start on a database whose `schema_migrations`
  records a version under another name (one migrated by a build whose
  migrations were numbered differently, such as a development branch
  rebased onto new migrations), with an error that says to recreate it.
  Every released version kept its name, so released databases are
  unaffected.
- **Security:** idempotency keys are now unique per agent (migration 032) and
  bound to the request. Before, a key returned whatever invocation held it,
  so another agent sending the same key received that invocation's status,
  approval and result, and a retry with a different tool or input silently
  got the old call. Now another agent's key never finds that invocation; the
  same agent reusing a key for a different request (path, server, tool or
  input) gets `409 Conflict` (`invocation.ErrIdempotencyConflict`); an
  identical retry still returns the original invocation. Numbers in the
  input compare exactly, and concurrent identical requests make one
  invocation. On PostgreSQL migration 032 builds its index without
  `CONCURRENTLY`, so writes to `invocations` wait during the build; on a
  large table, create `idx_invocations_agent_idempotency_key` concurrently by
  hand first (see the migration).

- Each invocation state change and its `invocation_events` row are now written
  in one transaction, closing the gap where either could commit without the
  other.
- A human-gated MCP call now waits on its database row instead of an in-process
  channel, so an approval or denial recorded by another Atryum process releases
  it. Decisions and the move to executing are compare-and-set, so a call is
  decided and run once.
- With PostgreSQL, a held MCP call wakes as soon as any Atryum process records
  its decision (`LISTEN`/`NOTIFY` on `atryum_invocation_decided`) and polls its
  row every two seconds only as a fallback while the listener is connected
  (250 ms otherwise, and always on SQLite). The listener pings its connection
  after ten quiet seconds and reconnects after errors. It needs a session-mode
  connection: PgBouncer in transaction mode never delivers notifications.
- An executor cancelling a call (`RecordExecution` with `cancelled`) moves the
  row compare-and-set from the status it read, so a decision recorded in
  between is not overwritten.
- The Managed Agents bridge records an approved call as running before it
  tells Claude to run it. If recording is refused (for example by an
  embedder's event hook) or fails, Claude gets a deny with the reason, the
  call is recorded as cancelled, and a warning is logged; before, Claude was
  allowed first and the refusal only debug-logged, so the call ran anyway.

## [0.4.0] - 2026-07-27

### Added

- Agents can now carry free-form tags: editable for every agent (including
  ValidMind-synced ones) from the Agents UI or the `tags` field on the
  agent create/update API, and preserved across re-syncs (tags are
  Atryum-native and are never reset by a sync). Tags are forwarded on every
  AI-judged evaluation as `agent_tags`, laying the groundwork for the
  commercial Global Charters feature; the FOSS charter-preview call
  intentionally continues to omit tags, since it hits a hierarchy-only
  backend endpoint with no concept of organization-wide charters.

### Changed

- **Breaking:** privileged HTTP API paths have been renamed and reorganized
  under a flatter, non-"admin" prefix. Existing integrations, scripts, or
  reverse-proxy rules that reference the old paths must be updated:
  - `/api/v1/admin/invocations...` → `/api/v1/review/invocations...`
    (also gains a `/{id}/summarize` action)
  - `/api/v1/admin/servers...` → `/api/v1/servers...` (also gains a
    `/{name}/tools` action)
  - `/api/v1/admin/rules...` → `/api/v1/rules...`
  - `/api/v1/admin/agents...` → `/api/v1/agents...` (also gains `/sync` and
    `/{id}/charter-preview`)
  - `/api/v1/admin/settings`, `/api/v1/admin/policy` → `/api/v1/settings`,
    `/api/v1/policy`
  - `/api/v1/admin/managed-agents/...` → `/api/v1/managed-agents/...`
    (session management also gains list/clear/delete, not just register)
  - `/api/v1/admin-auth/config` → `/api/v1/auth/config`
  - Plan approval now has its own top-level surface:
    `/api/v1/plans`, `/{id}`, `/{id}/events`, `/{id}/approve`, `/{id}/deny`,
    `/{id}/revise`, `/{id}/expire`, `/stream`
  - New `/api/v1/model-configs`, `/api/v1/llm-configs`,
    `/api/v1/llm-configs/{id}`, and `/api/v1/vm/organizations`,
    `/api/v1/vm/record-types`, `/api/v1/vm/custom-fields` surfaces
  - The "Admin authentication" docs section and terminology are now
    "UI and privileged API authentication"; behavior is unchanged.

### Fixed

- Generated integration docs (`connect-agents.html`) are back in sync with
  their markdown source, which had documented post-logout URL setup and the
  sign-out flow without the HTML being rebuilt.

## [0.3.0] - 2026-07-24

### Added

- Atryum can now be embedded as a Go library by downstream programs: import
  `github.com/validmind/atryum/pkg/atryum` and call `atryum.Main(...)` from
  another binary's `main` package, with `WithRoutes`, `WithMigrations`, and
  `WithDatabase` extension points.
- Agent plan preapproval: agents can submit an entire plan for approval
  before executing its individual tool calls. Each planned action is
  evaluated against the existing invocation rules, and a shared LLM judge
  reviews the whole plan for charter compliance once.
- Server-side session get-or-create, keyed by agent binding and the
  caller's own client session ID. Harnesses (the shared Claude Code/Cursor/
  Codex hook, amp, pi) now just send their own session/thread ID on every
  tool call — Atryum resolves or creates the matching session itself, so
  no harness needs to mint, cache, or retry session creation anymore.
- Harnesses can poll a rules endpoint every 5 minutes to fetch their
  current approval rules, so agents can read their own rules and reduce
  denied calls; the MCP rules tool is available again as well.
- Charter preview for agents in the admin UI: synced agents show the
  charter hierarchy assembled from the ValidMind backend, local agents
  show their own stored charter.
- Logout button in the UI.
- Copy-to-clipboard button on the MCP Endpoint field.
- CI workflow publishing the production Atryum image to Docker Hub.
- Initial architecture documentation.

### Fixed

- `ClearSessions` now stops each session's background watcher immediately
  after that session's own delete succeeds, instead of deleting everything
  first and cancelling watchers in a second pass — a delete failing partway
  through could previously leave already-deleted sessions with a watcher
  still running (and still able to approve/deny tool calls) until the
  process restarted. The reported cleared-count is also now the honest
  partial count rather than always `0` on error.
- A rule whose stored server/tool/agent scope had become corrupted (bad
  manual edit, partial write, disk corruption) could silently start
  matching everything it wasn't scoped to; corrupted rule data now blocks
  the rule load and falls back to human review instead.
- A database error while loading rules during an external tool-call
  submission is now logged and recorded in the invocation's audit trail,
  instead of failing silently.
- `Invoke` no longer falls through to the permissive global policy when
  approval-rule loading fails (e.g. a brief database hiccup) — a rule-load
  failure now safely requires human approval and is logged, matching how
  `Submit` already behaved.
- AI-decided invocations (hard denials and auto-approvals) now persist
  their `matched_rule_id`, so the invocation audit view no longer mislabels
  a still-present rule as "Deleted Rule". The UI also distinguishes a rule
  that is simply not in the loaded list ("Unknown rule") from one that is
  genuinely unrecorded or deleted.
- Doc generation (`just docs`) no longer chops off the first character of
  3-space-indented numbered-list continuation lines.

### Security

- Fixed an issue where an external executor could mark a tool invocation
  as completed, failed, or cancelled before it was approved — bypassing
  human approval and forging the audit record. Execution outcomes can now
  only be reported for approved invocations, executors may only report on
  their own invocations, and recorded outcomes can no longer be
  overwritten; retrying an already-recorded outcome is a safe no-op.

## [0.2.0] - 2026-07-14

### Added

- Invocation Audit section in the FOSS UI, with audit event instrumentation
  showing AI evaluation reasons, failed states, and clear handling of
  no-match and deleted-rule cases.
- Grounding eval suite for the LLM-as-judge, runnable against any
  OpenAI-compatible endpoint.
- Session context for the judge, reconstructed from Atryum-tracked tool
  calls, with trust fencing, a byte cap, and expiry.
- Pagination for the Invocations list UI.
- Auto-sync of agent charters from ValidMind, with stale-record
  reconciliation on every sync.
- `insert_before` support: rules created from "Always approve/deny" insert
  at the top of the rule list and immediately apply their disposition to the
  triggering invocation.
- `rule_evaluated` audit events for human-fallback dispositions, keyed by
  rule ID.
- Release builds run from a pristine clone of the release tag, with the
  tag's commit stamped into the binaries as VCS provenance, and GitHub
  release notes are drawn from this changelog.
- `atryum version` command (also `--version`). Release builds report the
  release tag and VCS revision; the same version is announced in MCP
  handshake metadata (`serverInfo`/`clientInfo`) instead of a hardcoded
  `0.1.0`.

### Changed

- Rule creation from "Always approve/deny" now opens a pre-filled modal
  instead of a bare form.
- Shared agent hooks moved to the session model.
- Charter sync uses a JOIN instead of a subquery when listing ValidMind
  CUIDs with bindings.
- Token harness refreshed.

### Fixed

- SSE updates no longer fail to refresh the invocation list after
  pagination.
- Rule-creation success callback branches on the saved rule's action rather
  than the original menu item.
- Disposition check matches what Atryum actually emits (`human`, not
  `human_approval`); human disposition copy corrected for direct
  human-approval rules.
- MCP server endpoints reject spaces.
- `ADD COLUMN` store migrations are idempotent.
- Charter sync guards `DeleteSyncedStaleForOrg` against an empty org CUID.

### Security

- External session routes are gated behind authentication, and
  `RecordExecution` enforces session ownership.
- Empty agent bindings are rejected on session mint and use.
- Judge session context is trust-fenced, byte-capped, and expiring;
  tool-use caches are bounded.

## [0.1.0] - 2026-06-30

## [0.0.4] - 2026-06-14

## [0.0.3] - 2026-06-05

[Unreleased]: https://github.com/validmind/atryum/compare/v0.11.0...HEAD
[0.11.0]: https://github.com/validmind/atryum/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/validmind/atryum/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/validmind/atryum/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/validmind/atryum/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/validmind/atryum/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/validmind/atryum/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/validmind/atryum/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/validmind/atryum/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/validmind/atryum/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/validmind/atryum/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/validmind/atryum/compare/v0.0.4...v0.1.0
[0.0.4]: https://github.com/validmind/atryum/compare/v0.0.3...v0.0.4
[0.0.3]: https://github.com/validmind/atryum/releases/tag/v0.0.3
