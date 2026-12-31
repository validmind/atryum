# Atryum architecture

This document describes Atryum's internal boundaries, control flow, and durable state.
For installation, configuration examples, endpoint details, and operator workflows, see
the [README](../README.md).

## System context

Atryum is a Go service that mediates tool calls. It exposes runtime endpoints to agent
harnesses, an MCP-compatible proxy, and review/operator APIs used by its UI. All ingress
paths share the same invocation service, rule evaluation, and audit store.

```mermaid
flowchart LR
    Hook[Agent harness or hook]
    MCP[MCP client]
    Claude[Claude Managed Agents API]
    Operator[Operator or UI client]

    subgraph Atryum[Atryum process]
        API[HTTP and MCP handlers]
        Watcher[Managed Agents watcher]
        Service[Invocation service]
        Rules[Rule evaluation]
        Store[(SQLite or PostgreSQL)]
        Upstream[MCP client]
    end

    Hook -->|submit, poll, report outcome| API
    MCP -->|MCP JSON-RPC| API
    Operator -->|review and configuration| API
    Watcher <-->|events and confirmations| Claude
    API --> Service
    Watcher --> Service
    Service --> Rules
    Rules --> Store
    Service --> Store
    Service --> Upstream
    Upstream -->|HTTP or stdio| Tools[Upstream MCP servers]
```

The diagram corresponds to `internal/api`, `internal/managedagents`,
`internal/invocation`, `internal/store`, and `internal/mcp`.

## Runtime ingress

The entry path determines who executes an approved tool. It does not change how rules
or audit records are evaluated.

| Path | Service operation | Executor | Completion source |
|---|---|---|---|
| Pre-tool hook: `POST /api/v1/external/invocations` | `Submit` | Calling harness | Harness reports through `PATCH /api/v1/external/invocations/{id}` |
| MCP proxy: `tools/call` on `/mcp/{server}` | `Invoke` | Atryum | Atryum records the upstream MCP result |
| Direct invocation: `POST /api/v1/invocations` | `Invoke` | Atryum | Atryum records the upstream MCP result |
| Managed Agents bridge | `Submit` and `RecordExecution` | Anthropic runtime | Watcher maps Anthropic events to invocation updates |

`Submit` intentionally leaves `upstream_name` empty because it makes a decision only.
`Invoke` resolves a configured MCP server before evaluating and executing the call.

Both operations accept an idempotency key (`idempotency_key` or the `Idempotency-Key`
header). Keys are unique per agent: the verified agent identity when auth is on, else
the `agent_id` a `Submit` caller declares, else one shared anonymous scope. A retry
with the same key and the same request (path, server, tool, and input compared as
JSON) returns the original invocation. The same key with a different request is
rejected with `409 Conflict` (`invocation.ErrIdempotencyConflict`) and reveals nothing
about the earlier call, and another agent's key never finds that agent's invocation.
Without verified identity, a key is only as private as the agent ID a caller claims.

A `Submit` call is saved as `received` before it is decided. If its decision never
commits (the process deciding it died), a retry with its key, 5 seconds or more after
the call was saved, decides it again. The decision is recorded only while the call is
still `received`, in the same transaction as its events, so racing retries, or the
first process finishing late, record one decision and every caller gets that one.
The decider (or rules and AI evaluation) may be asked more than once for such a call:
once 5 seconds have passed, every retry that arrives while a decision is still in
flight asks it again, though only one decision is recorded. `Invoke` calls are not
decided again. A retry's write waits for the dead process's open transaction on the
call until Postgres ends that transaction, so deployments running several replicas
on Postgres should set `idle_in_transaction_session_timeout` (or TCP keepalives) to
bound that wait.

A `Submit` caller may also send `cwd`: the working directory the harness ran the call
in (Claude Code's and Codex's hook input carry it under that name). Atryum doesn't
verify it. It is stored on the invocation (`invocations.cwd`) and handed to an
embedding program's decider as `ToolCall.Cwd`, so a relative path in the call's input
can be resolved. One longer than 1024 bytes is dropped. A proxied call has none.

## Component boundaries

| Package | Responsibility | Must not own |
|---|---|---|
| `internal/api` | HTTP/MCP transport, authentication middleware, request/response mapping, embedded UI | Rule or invocation state transitions |
| `internal/invocation` | Invocation lifecycle, rule matching, AI evaluation dispatch, approval coordination | SQL or upstream transport details |
| `internal/store` | SQLite/PostgreSQL repositories, schema migrations, durable query semantics | Policy decisions |
| `internal/mcp` | Server resolution, MCP forwarding, upstream authentication and OAuth | Approval policy |
| `internal/auth` | Inbound OIDC/JWT and API-key validation, authenticated identity and principal context | Upstream MCP credentials |
| `pkg/authz` | Human principal, actions, and the pluggable `Authorizer` seam (default: admin/member + agent membership) | Authentication |
| `internal/managedagents` | Anthropic session discovery, event replay, confirmation delivery | Independent rule evaluation |

The React application in `ui/` is compiled into `internal/api/web/` for the production
binary. During development it can run separately, but it still uses the same review and
operator APIs.

## Decision pipeline

Rules are loaded in ascending `rule_order`. Matching uses server/source, tool, and the
resolved local agent record. A local agent record is derived from the authenticated
runtime identity; on the no-auth external path, the submitted `agent_id` is used.

```mermaid
flowchart TD
    Start[Invocation created with status received]
    Match[Find enabled matching rules in rule_order]
    Any{At least one rule matches?}
    Evaluate[Evaluate next matching rule]
    Action{Rule result}
    More{Another matching rule?}
    Policy[Evaluate configured default policy]
    Approve[Auto approve]
    Deny[Auto deny]
    Human[Enter pending_approval]

    Start --> Match --> Any
    Any -->|no| Policy
    Any -->|yes| Evaluate --> Action
    Action -->|approved| Approve
    Action -->|denied| Deny
    Action -->|human approval or no verdict| Human
    Action -->|next_rule| More
    More -->|yes| Evaluate
    More -->|no| Human
    Policy -->|auto| Approve
    Policy -->|never| Deny
    Policy -->|human or error| Human
```

`next_rule` is produced only by `ai_evaluation`. If every matching AI rule defers,
Atryum falls back to human approval. The global policy provider is used only when no
rule matches; it is not evaluated after a matching rule defers.

An `ai_evaluation` rule selects one configured evaluator. Standalone deployments use
a local LLM configuration stored in `llm_configs`. Evaluation errors escalate to human
review; missing charter context denies. Only an explicit `next_rule` moves on to
the next matching rule: a verdict Atryum doesn't recognise never does, since that
rule is often a broad approve. The local evaluator reads one as `denied`; any other
evaluator's goes to human review.

## Atryum-executed calls

`Invoke` owns the complete execution lifecycle. A human-gated HTTP request stays
open until its invocation row leaves
`pending_approval` or the caller's request context is cancelled (a client
disconnect or a client-side timeout). Atryum imposes no approval deadline of its
own: the configured `request_timeout_seconds` bounds upstream tool execution, not
the human wait.

Because the row is the source of truth, an approval or denial recorded by any
process releases the held request. With PostgreSQL, the transaction that
records the decision sends `NOTIFY atryum_invocation_decided` with the
invocation ID, and each process keeps one connection on `LISTEN` to wake its
held request at once. The listening connection is pinged after ten quiet
seconds and reconnects after an error, re-checking every held request when it
does. As the fallback, a held request also re-reads its row every two seconds
while the listener is connected and every 250 ms otherwise; SQLite has no
notifications, so there it always re-reads every 250 ms. The listener needs a
session-mode connection: PgBouncer in transaction mode accepts `LISTEN` but
never delivers notifications, leaving held requests on the two-second poll;
set `server.database_listen = false` there to skip the listener and poll every
250 ms. Decisions and the move to `executing` are
compare-and-set on the row's status, so a call is decided once and run once.
What is not implemented:

- Caller cancellation marks a still-pending (or approved but not yet running)
  invocation failed. The stored error text says "cancelled", but the persisted
  status is `failed`.
- An abrupt process exit drops the held request. Nothing resumes it on another
  process, so a later approval updates the row but does not execute the tool.

```mermaid
sequenceDiagram
    autonumber
    participant Caller
    participant API as API or MCP handler
    participant Service as invocation.Service
    participant Store as Invocation and event stores
    participant Operator as Operator or UI
    participant MCP as Upstream MCP server

    Caller->>API: Invoke tool
    API->>Service: Invoke(request)
    Service->>Store: Create invocation with status received
    Service->>Service: Evaluate rules or default policy
    Service->>Store: Append rule-evaluation and received audit events
    alt auto denied
        Service->>Store: Persist denied status and event
        Service-->>Caller: Denial
    else auto approved
        Service->>Store: Persist executing status and event
        Service->>MCP: Execute tool
        MCP-->>Service: Result or error
        Service->>Store: Persist terminal status and event
        Service-->>Caller: Result
    else human approval
        Service->>Store: Persist pending_approval status and event
        Note over Service: Re-read the invocation row until it is decided
        Operator->>API: Approve or deny
        API->>Service: Approve or Deny
        Service->>Store: Persist decision (compare-and-set) and event
        alt approved
            Service->>Store: Persist approved and executing events
            Service->>MCP: Execute tool
            MCP-->>Service: Result or error
            Service->>Store: Persist terminal status and event
        else denied
            Service->>Store: Persist denied status and event
        end
        Service-->>Caller: Result or denial
    end
```

The admin invocation stream is a polling SSE view: the handler queries the durable
invocation list every two seconds and emits when its signature changes. Database writes
do not directly publish to the stream.

## Decision-only calls

`Submit` persists and returns a decision without contacting an MCP server. An external
executor polls a pending invocation, runs the tool only after approval, and reports its
execution state.

```mermaid
stateDiagram-v2
    [*] --> received: Submit
    received --> approved: automatic approval
    received --> denied: automatic denial
    received --> pending_approval: human decision required
    pending_approval --> approved: admin approves
    pending_approval --> denied: admin denies
    approved --> executing: PATCH running
    executing --> executing: PATCH running
    approved --> succeeded: PATCH completed
    approved --> failed: PATCH failed
    approved --> cancelled: PATCH cancelled
    executing --> succeeded: PATCH completed
    executing --> failed: PATCH failed
    executing --> cancelled: PATCH cancelled
```

`RecordExecution` enforces these transitions (plus `pending_approval --> cancelled`, an
executor abandoning a call that was never approved). Each report is written only if the
invocation is still in the status it was read in, so of two reports that race, one is
recorded and the other gets `409 Conflict`: a finished invocation (succeeded, failed,
cancelled, denied) is never overwritten. Repeating the recorded outcome is an idempotent
`200`. Only invocations made by `Submit` accept reports; a `PATCH` for a call the gateway
proxied (`Invoke`, which has an upstream) gets `403 Forbidden`, since its result is the
upstream's reply. When inbound auth supplies an agent identity, the service also checks
that the invocation belongs to that agent (`403` otherwise). In no-auth mode, ownership
cannot be verified.

## Managed Agents bridge

Each configured account can run watchers for linked Anthropic sessions. A watcher
replays events from its persisted cursor, follows the live SSE stream, and reconnects
after failures. Tool calls still use `Submit`, so this bridge does not introduce a
second policy engine.

```mermaid
sequenceDiagram
    autonumber
    participant Watcher
    participant Anthropic as Managed Agents API
    participant Service as invocation.Service
    participant Store

    Watcher->>Anthropic: List events after persisted cursor
    Anthropic-->>Watcher: Backlog
    Watcher->>Anthropic: Open live event stream
    Anthropic-->>Watcher: tool_use
    Watcher->>Store: Append raw session audit event
    Watcher->>Service: Submit external invocation
    Service->>Store: Persist decision
    Anthropic-->>Watcher: status_idle with requires_action
    loop until decided
        Watcher->>Service: Get invocation
        Service-->>Watcher: Current status
    end
    Watcher->>Anthropic: Send allow or deny event
    opt allowed
        Watcher->>Service: RecordExecution running
        Anthropic-->>Watcher: tool_result
        Watcher->>Service: RecordExecution completed or failed
    end
    Note over Watcher,Store: Each successfully handled event advances the persisted cursor
```

Tool-use submission is idempotent across replay because the Anthropic event ID is used
as the invocation idempotency key. Cursor advancement waits until the event handler has
completed successfully enough to avoid skipping a confirmation that must be retried.

## Durable model

The core tables are:

| Table | Architectural role |
|---|---|
| `invocations` | Current state and request/result material for each governed call |
| `invocation_events` | Ordered event history for an invocation, written with each state change |
| `approval_rules` | Ordered match criteria and decision action |
| `agents` | Mapping from runtime identities to named governance records |
| `users` | Just-in-time cache of humans seen at the operator API, keyed by issuer and subject; role and disabled flag |
| `agent_members` | Which users may operate which agents (join table) |
| `api_keys` | Hashed first-party agent credentials with creator, expiry, revocation, and last-use |
| `mcp_servers` | Runtime upstream definitions and connection state |
| `oauth_credentials` and `oauth_connect_sessions` | Upstream OAuth credentials and browser-flow state |
| `llm_configs` | Local AI-evaluation providers |
| `managed_agent_bindings`, `managed_agent_sessions` | Anthropic agent/session ownership and replay state |
| `external_sessions` | Atryum-minted harness sessions linking external invocations for cross-call evaluation context |

Schema changes are ordered migrations under `internal/store/migrations/` and are
applied at startup for both SQLite and PostgreSQL.

An invocation's row is the authoritative record of current state. Every change
to it is written in one transaction with its `invocation_events` row, so state
and history cannot disagree; an embedding program's event hook
(`pkg/atryum.WithEventHook`) runs inside that same transaction.

Plans follow the same rule. Every plan status change (a reviewer's approve,
deny or revise, an agent's cancel, a revision superseding its parent, expiry
and completion) is written only while the plan is still in the status it was
read in, together with its `plan_events` row. Of two changes that race, one is
recorded; the other writes nothing and the API answers `409 Conflict`
(`invocation.ErrPlanConflict`). Each declared plan step runs at most once: the
call that runs a step claims it (`invocations.plan_step_claim`, unique per
plan and step) in the transaction that approves it, before the tool runs. A
call for a step that has already run, or for an earlier step than one that
has, is refused without asking the adherence judge, and a second call that
races for the same step is refused when it tries to claim it. A person
approving a held call for a step another call has since run gets
`409 Conflict` (`invocation.ErrPlanStepTaken`). A step that failed counts as
run: retrying it needs a revised plan.

## Embedding

`pkg/atryum` runs this server as a library. Besides extra routes, migrations and
the database handle, an embedding program can set:

- `WithDecider`: every call on every path is decided by the program (allow,
  notify, deny, or pending with a review ID). Rules, plans and the default policy
  are skipped, a decider error denies, and only agent-facing routes are mounted.
- `WithEventHook`: called with the transaction for every invocation change, so
  the program's own records commit or roll back with it. A change that cannot
  be recorded before a tool runs stops the call (it is denied); once the tool
  has run, its outcome is recorded even if the caller has gone, and a failure
  to record it is logged rather than returned, so the agent is not invited to
  retry a call that already ran. The agent sees why a call was stopped only
  when the hook returns an `atryum.PublicError`.
- `WithRequireAgentAuth`: refuse to start without an enabled `[[auth]]` issuer
  or with `skip_verify`, and reject agent requests without a verified identity.
  Agent API keys do not count as that issuer.
- `WithAllowUnauthenticatedAgents`: serve the agent routes without agent
  authentication on an address beyond loopback, as `[server]
  allow_unauthenticated_agents` does. Without agent authentication (no enabled
  `[[auth]]` issuer or issuer resolver, or `skip_verify`) Atryum otherwise
  refuses to start unless `listen_addr` is loopback only. Not needed with
  `WithRequireAgentAuth`.
- `WithAgentAPIKeys`: accept `atr_` agent API keys on the agent routes. On by
  default, off by default under `WithDecider` (the program keeps its own agent
  registry); when off, an `atr_` bearer gets 401. The decider and event hook see
  how each caller authenticated (`ToolCall.Auth`, `Invocation.Auth`).
- `WithDatabaseURL`: the database URL, overriding the config file.
- `WithPublicUpstreamsOnly`: every connection made for an HTTP upstream (MCP
  calls, redirects, the server test, OAuth discovery, client registration and
  token requests) reaches only public addresses, for a program whose
  upstreams are registered by people it doesn't trust with its network. The
  registered host isn't trusted, the cloud metadata address and a URL with no
  host are refused, and the address is checked when it is dialed, so DNS
  rebinding can't get around it. These connections ignore HTTP proxy
  settings. Stdio upstreams aren't covered.

Errors an agent sees are allowlisted. At the agent-facing endpoints
(`/api/v1/invocations`, `/api/v1/external/invocations`, sessions and plans, and
the MCP JSON-RPC errors of `tools/list`, `tools/call` and the Atryum tools), an
error's text reaches the agent only when the service created it as meant for
the agent (`internal/publicerr`: a missing field, an unknown server, a disabled
agent, a wrong status), an embedder marked it with `atryum.PublicError` (an
event hook's reason for refusing a call, found even when wrapped), or it is an
`UpstreamUnavailable` from the credential function, whose `Message` is for the
caller. Anything else, including any other error from `WithEventHook` or the
credential function and any store or upstream failure, reaches the agent as a
generic message for the status the handler chose (`bad request`, `forbidden`,
`conflict`; `not found` for an unknown record; `internal error` for a store
failure and on JSON-RPC), and its detail is logged. An upstream that rejects
Atryum's credential is told to the agent as
`the upstream rejected the credential (HTTP 401)`, without the upstream's reply.
The Claude Managed Agents bridge does the same when it can't start an approved
call: Claude's deny adds the refusal's text only for a public error. One
exception: a credential-function error that comes as a call runs is recorded on
the invocation as its failure, and the agent gets it as the tool result. What a
call records as its result is outside this allowlist.

### Tenants

On PostgreSQL one database can hold many tenants' data. Every table has a
`tenant_id` that leads each primary, unique and foreign key, so names are unique
per tenant and no row can point at another tenant's. Row-level security shows a
connection only the rows of the tenant in its `app.tenant_id` setting.

- Put the tenant on the context with `tenant.With(ctx, id)` (`pkg/tenant`). Atryum's
  pool sets `app.tenant_id` from the context before each statement or
  transaction, and a transaction refuses a statement for another tenant. A
  context with no tenant acts for `default`, which is all a single-tenant
  Atryum ever uses, unless the embedding program sets `WithRequestTenant`:
  then it is an error (`ErrNoTenant`), so work that lost its tenant stops.
- To serve many tenants, an embedding program sets `WithRequestTenant`. Every
  agent route asks it which tenant a request acts for before anything
  authenticates it, so the agent key lookup already runs as that tenant and
  another tenant's key is unknown. `WithTenants` lists the tenants for work
  no request starts (Managed Agents sessions).
- `[[auth]]` issuers are read at startup. To add a tenant's agent-token issuer
  while Atryum runs, set `WithIssuerResolver`: a token whose `iss` no
  `[[auth]]` block names is looked up through it, for the request's tenant.
  `[[auth]]` wins for its own issuers, a resolver error refuses the token, and
  signing keys are cached per tenant and JWKS URL. The JWKS URL is fetched
  through the address guard, under the upstreams' rule: no redirects, a 1 MiB
  cap, never a cloud metadata address, and with `WithPublicUpstreamsOnly`
  public addresses only. No two tenants may share an
  issuer and audience, since a token carries nothing else to tell them apart:
  the embedding program refuses to register a duplicate.
- The config file's `[[upstreams]]` belong to `default`. Another tenant uses
  only the servers stored for it.
- Open any pool of your own on Atryum's tables with `atryum.OpenPostgres`, which
  does the same. A plain pool sets no tenant, so it reads no rows and its
  inserts fail. `OpenPostgres` refuses a login that row-level security
  doesn't bind (below); for work meant to run as the owner, such as a
  migration or an administration command, use `atryum.OpenPostgresUnchecked`.
- Row-level security is forced on the tenant tables, so it binds their owner
  too, but never a superuser or a role with `BYPASSRLS`. Serve as a separate
  application role that owns nothing: with `WithRequestTenant` set, Atryum
  refuses to start as a superuser, a `BYPASSRLS` role or an owner of the
  tables, or as a member of one, and `atryum.OpenPostgres` refuses the same
  logins.
- Forcing it binds code that runs as the owner too: a `SECURITY DEFINER`
  function, a view or a trigger owned by the tables' owner sees only the
  tenant in the calling session's `app.tenant_id`, not every tenant. A
  function that looks something up across tenants (which tenant an agent key
  belongs to, for example) finds nothing outside the caller's tenant unless a
  policy of its own admits it.
- Migrate as the owner. Each tenant table has a policy for its owner that
  admits every row while the session setting `app.migrating` is on, and the
  migration runner turns it on inside each migration's transaction (Atryum's
  and `WithMigrations`'), so a migration reaches every tenant. Outside a
  migration the owner sees only the tenant it set, and nothing when it sets
  none, so `psql` as the owner shows no rows and `pg_dump` as the owner fails;
  back up as a superuser or a `BYPASSRLS` role.
- Needs PostgreSQL 15 or later. The tenant is a session setting, so don't put a
  transaction-mode pooler (PgBouncer in transaction mode) between Atryum and
  the database.

SQLite holds one tenant, `default`.

## Path arguments

A rule decides from the text of a call; the file is opened by an upstream MCP
server, often on another machine. `pkg/policy` cleans a path's spelling before
matching (case, escapes, file URLs, `//`, `..`, and Windows prefixes, drives,
trailing dots and streams), but text alone cannot say where a Windows short name
(`PROGRA~1`), a share (`\\host\C$`), a variable (`%SystemRoot%`, `$HOME`), a
relative path or a link leads. Three layers cover that, each catching what the
one before cannot:

| Layer | Owner | Catches |
| --- | --- | --- |
| Allow rules on paths, everything else to a person | Rule author | Any spelling the allow rule doesn't name, including `..` out of the folder |
| A firm rule on `facts.ambiguous_path`, set from `policy.AmbiguousPath` | Embedder | Short names, shares, devices, variables, `~`, drive-relative and climbing relative paths, `/proc` links, even inside an allowed folder |
| Confinement in the upstream server | Operator | Symlinks, junctions, hard links and mounts |

Deployment requirements for upstream servers whose tools take paths or run
commands:

- **Check the real path.** Resolve it after opening (`realpath`, or `openat2`
  with `RESOLVE_BENEATH`, on Linux; `GetFinalPathNameByHandle` on Windows) and
  refuse anything outside the server's configured roots. A check on the text
  before opening is not enough: a link swapped in between check and open wins.
- **Run with least privilege.** A container or VM with only the workspace
  mounted, or a dedicated account (an AppContainer or restricted ACLs on
  Windows) that cannot read what a policy miss would expose.
- **Don't rule on shell text.** `cat $(echo L2V0Yy9wYXNzd2Q= | base64 -d)`
  names no path a rule can see. Route shell tools to a judge or a person, or
  allow only specific commands.

## Configuration and ownership

`atryum.toml` owns process bootstrap concerns: listening, database selection, inbound
auth, optional external service credentials, default policy, and initial upstreams.
After the first successful bootstrap, MCP server definitions, rules, agents, evaluator
settings, and connection state are database-owned and managed through the operator APIs.

This separation prevents runtime changes from being overwritten by a restart. In
particular, `[[upstreams]]` seeds an empty `mcp_servers` table; it is not continuous
configuration reconciliation.

## Authentication boundaries

Inbound and upstream authentication are separate trust boundaries:

- Agent runtime auth accepts two bearer shapes. A token starting with `atr_` is an
  Atryum API key: it is hashed and resolved against `api_keys` (joined to the creator's
  `users.disabled_at`, and, for a creator Atryum's own login provisioned
  (`users.last_login_at` set), requiring them to still be an admin or a member of the
  key's agent), and identifies the agent as the `agents.id` the key points at. Users rows
  an embedder writes itself have no `last_login_at`; their keys skip the role and
  membership check, and `agent_members` is read in a separate statement only when the
  check applies, so an embedder's database role needs no privileges on it.
  Any other bearer is an IdP JWT whose configured agent identity claim is used. Either
  way the invocation service receives the same trusted identity for rule targeting and
  ownership checks, and records the issuer, method (`jwt`, `api_key`, or `no_auth` for a
  self-declared agent ID; `managed_agent` for the Managed Agents bridge) and key id on
  the invocation. Keys also work with no IdP
  configured; presenting one opts the request into key authentication. An embedder can
  turn keys off (`WithAgentAPIKeys(false)`, the default under `WithDecider`).
- Operator API auth authenticates any user from an `admin_enabled = true` provider,
  provisions a `users` row on first sight, and attaches an `authz.Principal` (admin when
  the configured admin claim is present, member otherwise). Authorization is decided per
  route through `authz.Authorizer`: legacy operator routes require admin; agents, their
  keys and members are authorized by membership. Disabling a user revokes the keys they
  issued; removing a member revokes their keys on that agent. Because key resolution
  re-checks the creator's role and membership, a demoted admin's cross-agent keys stop
  at once and a cascade that fails part-way leaves no key usable.
- A disabled agent (`agents.enabled = false`) is refused by the invocation service on
  Invoke, Submit and SubmitPlan for every identity that resolves to it (key, JWT,
  self-declared ID, Managed Agent binding) with `invocation.ErrAgentDisabled` (HTTP 403).
  The MCP proxy refuses the methods it forwards to the upstream as they are (anything but
  `initialize`, `tools/list` and `tools/call`) the same way.
  The default-agent fallback is not consulted, so disabling the default agent doesn't
  refuse unregistered callers.
- The open core owns authentication and this minimal identity model. Embedding programs
  layer richer roles and groups on top by replacing the `Authorizer`
  (`pkg/atryum.WithAuthorizer`), mounting routes behind the operator auth chain
  (`WithAuthenticatedRoutes`), and adding namespaced migrations that reference
  `users.id`; the open core never references extension tables.
- Upstream MCP authentication is owned by `internal/mcp/auth_provider`; credentials and
  OAuth tokens are never returned to the agent caller.
- No-auth mode is a local deployment option. Identity supplied by a caller in this mode
  is attribution, not a cryptographic ownership guarantee.
