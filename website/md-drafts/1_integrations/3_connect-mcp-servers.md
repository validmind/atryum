# Connect MCP servers

Register upstream MCP servers in Atryum, allowing your coding agents to reach external tools through Atryum's MCP proxy.

Register upstream Model Context Protocol (MCP) servers so tool invocations pass through Atryum before they reach the upstream server. Atryum evaluates each call against your rules, holds upstream credentials on your behalf, and forwards approved calls to the remote server.

Atryum supports two server modes:

- **stdio** — Run a local MCP server as a subprocess (for example, the demo `calc` server from the [Quickstart](../1_quickstart.md)).
- **HTTP** — Connect to a remote MCP server over the network. Atryum can authenticate on your behalf with a static bearer token or OAuth. Your coding agent never receives upstream credentials.

After you register a server, point your coding agent at Atryum's proxy.

:::
For agent setup, refer to [Connect agents](2_connect-agents.md#connect-other-coding-agents).
:::

## Add local MCP servers (stdio)

Use stdio mode for MCP servers that run locally as a subprocess — for example, packages installed with `npx` or a Python module.

1. In Atryum, click **Servers** in the left sidebar.

2. Click **New Server**.

3. Provide the server details:

    - **Name** — A short label for the server, used in MCP proxy URLs (`/mcp/<name>`) and rule scoping
    - **Mode** — Select `stdio`.
    - **Command** — The executable that starts the MCP server, such as `npx` or `python`
    - **Args (JSON array)** — Arguments passed to the command. For example: `["-y", "@coo-quack/calc-mcp@latest"]`
    - **Env (JSON object)** — Environment variables for the subprocess, such as the server's API token. Use `{}` when none are required. See [What a stdio server's environment holds](#what-a-stdio-servers-environment-holds).

4. Make sure that **Enabled** is checked, then click **Create Server**.

5. Click **Test** to confirm Atryum can reach the server.

    Confirm that the server's <span style="font-variant: small-caps;">connection</span> and <span style="font-variant: small-caps;">auth</span> columns show as <span style="font-variant: small-caps;">`ready`</span> — stdio servers do not use separate credentials, so no further action is needed.

:::
stdio servers do not use OAuth. You will not see a **Connect** button for this mode.
:::

### What a stdio server's environment holds

A stdio server runs as a separate program, often one you didn't write, so it does not get Atryum's own environment, which holds Atryum's secrets. It gets only:

- A few host variables a process needs to start and find its tools, with no credentials among them: `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TMPDIR`, `TMP`, `TEMP`, `LANG`, `LANGUAGE`, `LC_ALL`, `LC_CTYPE`, `TZ`, `XDG_CACHE_HOME`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `SSL_CERT_FILE`, `SSL_CERT_DIR` and `NODE_EXTRA_CA_CERTS` (and on Windows `SYSTEMROOT`, `WINDIR`, `COMSPEC`, `PATHEXT`, `USERPROFILE`, `APPDATA`, `LOCALAPPDATA` and `PROGRAMDATA`). This is enough for `npx` and `uvx` to find, download and run a package.
- Whatever you set in the server's **Env**, which wins over a host variable of the same name.
- Host variables you name in the server's `ATRYUM_PASSTHROUGH_ENV` setting (see below).

Put the values a server needs, such as its API token, in its **Env**:

```json
{"SHORTCUT_API_TOKEN": "<token>"}
```

To pass a variable from Atryum's host to one server without copying its value, for example a proxy setting, list its name in `ATRYUM_PASSTHROUGH_ENV` in that server's **Env**. Separate names with commas or spaces, and list each one in full: wildcards aren't supported, and a name may hold only letters, digits and underscores, starting with a letter or underscore. Saving a list that breaks either rule is refused.

```json
{"ATRYUM_PASSTHROUGH_ENV": "HTTPS_PROXY, NO_PROXY"}
```

Atryum reads this setting itself and does not pass it to the server. A name that isn't set on the host is skipped.

:::
A stdio server runs as the same operating system user as Atryum, so only run programs you trust. Limiting its environment stops a server from inheriting Atryum's secrets by accident; it does not contain a hostile program, which can still read Atryum's process by other means (for example, through `/proc` on Linux). For a server you don't trust, run it elsewhere and connect it over HTTP.
:::

:::
`ATRYUM_PASSTHROUGH_ENV` never passes Atryum's own settings: names starting with `ATRYUM_` or `VM_`, `ANTHROPIC_API_KEY` and `DATABASE_URL`. Saving a server that lists one fails with an error naming it, and an `[[upstreams]]` entry in the config file that lists one stops Atryum from starting. If a server needs one of these values, set it in that server's **Env**.
:::

Names that look like credentials, such as ones containing `TOKEN`, `SECRET`, `KEY` or `PASSWORD`, or starting with `AWS_`, are allowed, but Atryum logs a warning naming them (never their values) when the server is saved or the config is loaded. Check that you mean to hand that credential to the server.

:::
**Upgrading:** before this release, stdio servers got Atryum's whole environment. A server that relied on that, for example one that read its API key, `NODE_OPTIONS` or an `NPM_CONFIG_*` setting from a variable set for Atryum, now fails to start or to authenticate. Set the value in the server's **Env**, or name each variable in `ATRYUM_PASSTHROUGH_ENV` (each `NPM_CONFIG_*` setting by its full name), then click **Test**.
:::

## Add HTTP MCP servers with bearer tokens

Use HTTP mode with a **Bearer Token** when the upstream server accepts a static pre-shared token instead of OAuth.

1. In Atryum, click **Servers** in the left sidebar.

2. Click **New Server** (or select an existing HTTP server).

3. Provide the server details:

    - **Name** — A short label for the server, used in MCP proxy URLs (`/mcp/<name>`) and rule scoping.
    - **Mode** — Select `HTTP`.
    - **Base URL** — The upstream MCP server URL.
    - (Optional) **Timeout (seconds)** — Maximum time Atryum waits for upstream responses. Defaults to `30`.
    - **Bearer Token** — The upstream API token. Atryum stores this and sends it on your behalf.

4. Make sure that **Enabled** is checked, then click **Create Server** (or **Save** when editing an existing server).

5. Click **Test** to confirm Atryum can reach the server with the token.

6. Point your coding agent at Atryum's MCP proxy for this server: `http://<atryum-host-and-port>/mcp/<server_name>`.

:::
For agent setup, refer to [Connect agents](2_connect-agents.md#connect-other-coding-agents).
:::

## What reaches the upstream server

Only tool calls and a few housekeeping messages reach the upstream server. Atryum answers `initialize` and `tools/list` itself, and every `tools/call` goes through your rules before Atryum forwards it with the server's credentials.

| Message from the agent | What Atryum does |
| --- | --- |
| `tools/call` | Evaluates it against your rules, then forwards it if allowed. |
| `ping`, `notifications/cancelled`, `notifications/progress`, `notifications/roots/list_changed` | Forwards it. These read no upstream data and run nothing. |
| Any `resources/` or `prompts/` method, `completion/complete`, `logging/setLevel`, any `tasks/` method, or any other request | Returns JSON-RPC error `-32601` (method not found) without contacting the upstream. |
| Any other notification, or a response to a server request | Accepts it (`202`) and drops it. |

Resources and prompts can return upstream content that no rule has reviewed, so Atryum doesn't proxy them. Atryum's `initialize` result offers only tools, so MCP clients don't request resources or prompts through it.

If the upstream can't take a `ping` (a stdio server, or one Atryum can't reach), Atryum answers it itself. A disabled agent gets `403` for all of these, as it does for its tool calls.

## Add OAuth-protected MCP servers

Use HTTP mode when the upstream MCP server requires OAuth. Atryum holds the upstream token and forwards credentialed calls — your coding agent connects only to Atryum's MCP proxy.

1. In Atryum, click **Servers** in the left sidebar.

2. Click **New Server**.

3. Provide the server details:

    - **Name** — A short label for the server, used in MCP proxy URLs (`/mcp/<name>`) and rule scoping.
    - **Mode** — Select `HTTP`.
    - **Base URL** — The upstream MCP server URL.
    - (Optional) **Timeout (seconds)** — Maximum time Atryum waits for upstream responses. Defaults to `30`.
    - **Bearer Token** — Leave blank. OAuth servers authenticate through **Connect**, not a static token. ([Add HTTP MCP servers with bearer tokens](#add-http-mcp-servers-with-bearer-tokens))

4. Make sure that **Enabled** is checked, then click **Create Server**.

5. After you click **Create Server**, Atryum detects the authorization server and shows **Connect** (or **Reconnect** if credentials have expired). **Connect** is not available on server creation — it appears only after the server is saved.

    Click **Connect** and complete the browser authorization flow.

6. After authorization succeeds, confirm that the server's <span style="font-variant: small-caps;">connection</span> and <span style="font-variant: small-caps;">auth</span> columns both show as <span style="font-variant: small-caps;">`ready`</span>.

    A successful **Connect** sets both — you do not need to click **Test** separately.

7. Point your coding agent at Atryum's MCP proxy for this server: `http://<atryum-host-and-port>/mcp/<server_name>`.

:::
For agent setup, refer to [Connect agents](2_connect-agents.md#connect-other-coding-agents).
:::

### Where Atryum connects during OAuth

To find the authorization server, register a client and get tokens, Atryum follows the URLs that the MCP server publishes. It trusts the host in the **Base URL** you entered, and any login host listed for that server in `trusted_login_hosts`, on any port, even when it's an internal address. Every other host must resolve to a public address:

- Atryum doesn't connect to a URL on another host that resolves to a loopback, private (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7`), link-local, shared (`100.64.0.0/10`), reserved, multicast or unspecified address. A NAT64 or 6to4 address counts as the IPv4 address it carries.
- Atryum never connects to a cloud metadata or credential address, even as the server's own host or a listed login host: `169.254.169.254` (instance metadata on AWS, Google Cloud, Azure, Oracle Cloud and most others), AWS's `fd00:ec2::254`, `169.254.170.2` (ECS task credentials), `169.254.170.23` and `fd00:ec2::23` (EKS Pod Identity), Google Cloud's `fd20:ce::254`, Azure's `168.63.129.16` (WireServer), Alibaba Cloud's `100.100.100.200`, Oracle Cloud's `192.0.0.192` and `fd00:c1::a9fe:a9fe`, and Tencent Cloud's `169.254.0.23`.
- During discovery, client registration and token requests, Atryum doesn't follow redirects. Calls to the MCP server follow redirects only within the server's own host, and never from `https` to `http`.
- These requests connect directly, not through an HTTP proxy.

:::
Trust is by host name. Whoever controls the DNS for the server's host name can point it at an internal address, and Atryum then reaches any port there for discovery, client registration, token requests and same-host redirects on tool calls. Only add MCP servers whose host name you trust.
:::

When **Connect** fails for this reason, the error names the refused host and address. If your authorization server runs on an internal host other than the MCP server's, list it for that MCP server in the server config and restart Atryum:

```toml
[server]
trusted_login_hosts = ["mcp.internal.example.com=sso.internal.example.com"]
```

Or set `ATRYUM_TRUSTED_LOGIN_HOSTS=mcp.internal.example.com=sso.internal.example.com`, which overrides it. Separate several entries with commas. Each entry is `<mcp server host>=<login host>`, each a host name or IP address alone, with no scheme, port, path or wildcard. The login host is trusted by name, on any port, only for the MCP server it is listed with; other MCP servers can't reach it.


### Use manual OAuth registration

Use manual registration when the upstream server does not support Dynamic Client Registration — for example, [Slack](https://slack.com) or [GitHub](https://github.com) OAuth apps where you register a client out of band. This applies to OAuth-protected HTTP servers only — not bearer token setup.

1. Expand **Manual OAuth configuration (advanced)**.

2. Enter the OAuth client details from your provider:

    - **Client ID**
    - **Client Secret** — Leave blank when editing an existing server to keep the stored value.
    - (Optional) **Authorize URL** — Atryum auto-discovers this from the server URL when left blank.
    - (Optional) **Token URL** — Atryum auto-discovers this from the server URL when left blank.
    - Set your scopes:
        - Leave **Use default scopes** checked to use whatever scopes the OAuth app declared with the provider.
        - Uncheck **Use default scopes** to define custom scopes, then enter them in **Scopes (requested)**.

3. Register Atryum's redirect URI with your OAuth provider. Add `<your-atryum-base-url>/api/v1/mcp/oauth/callback` (for example, `https://atryum.example.com/api/v1/mcp/oauth/callback`) to the allowed redirect/callback URLs of the OAuth app. The provider rejects the **Connect** flow if this exact URL is not registered.

4. Make sure that **Enabled** is checked.

5. Click **Create Server** (or **Save** when editing an existing server), then click **Connect** (or **Reconnect**) to complete authorization.

When a server needs re-authentication, the auth status shows that action is required and the **Reconnect** button appears in the server detail panel.

:::
The upstream MCP OAuth callback path changed from `/api/v1/admin/oauth/callback` to `/api/v1/mcp/oauth/callback`. If you registered the old path with an external provider, update the redirect/callback URL to the new path, or the **Connect** flow will fail.
:::

:::
Leave **Bearer Token** blank when using the OAuth **Connect** flow. Atryum hides the bearer field once OAuth credentials are in place.
:::

## Edit or remove MCP servers

### Edit MCP servers

1. In Atryum, click **Servers** in the left sidebar.

2. Click the server you want to edit.

3. Update the fields as desired:

    - **Name** is read-only after creation — Atryum does not support renaming servers. To use a new proxy path (`/mcp/<name>`), create a new server and update your agent's MCP configuration. ([Connect agents](2_connect-agents.md#connect-via-mcp-proxy))

    - For stdio servers:

        - **Command**
        - **Args (JSON array)**
        - **Env (JSON object)** — see [What a stdio server's environment holds](#what-a-stdio-servers-environment-holds)

    - For HTTP servers:

        - **Base URL**
        - (Optional) **Timeout (seconds)**
        - **Bearer Token** — Enter a new value only when rotating credentials. Saving with an empty field clears the stored token. Hidden for OAuth-managed servers.
        - **Manual OAuth configuration (advanced)** — Update OAuth client fields when needed. Leave **Client Secret** blank to keep the stored value. ([Use manual OAuth registration](#use-manual-oauth-registration))

4. To turn the server on or off:

    - Check **Enabled** to turn the server on.
    - Uncheck **Enabled** to turn the server off.

    Disabled servers remain in the list but are not reachable through the MCP proxy. Check **Show disabled** above the table to include them.

5. Click **Save** to apply your edits.

6. Click **Test** to confirm Atryum can still reach the server.

    For OAuth HTTP servers, click **Reconnect** when credentials have expired or the <span style="font-variant: small-caps;">auth</span> column shows that action is required.

7. When **Base URL**, credentials, or the server name (via a new registration) change, update your agent's MCP proxy URL to match. ([Connect agents](2_connect-agents.md#connect-via-mcp-proxy))

### Remove MCP servers

:::
Deleting a server is permanent and cannot be undone.
:::

1. In Atryum, click **Servers** in the left sidebar.

2. Click the server you want to remove.

3. Click **Delete**, then select **OK** to confirm deletion.

4. Remove or update the MCP proxy entry in your agent's configuration so it no longer points at the deleted server. ([Connect agents](2_connect-agents.md#disconnect-or-remove-agents))

To stop routing calls without deleting the configuration, disable the server instead. ([Edit MCP servers](#edit-mcp-servers))