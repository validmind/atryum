#!/usr/bin/env bash
#
# setup-realm.sh — provision the "atryum" Keycloak realm from scratch via the
# Admin REST API. Idempotent: re-running on an existing realm only patches the
# pieces that drift.
#
# Each step has a comment showing the equivalent admin-UI path, so this script
# doubles as executable documentation for the manual setup.
#
# This realm is for local demos only. It is not a production identity
# provider: the demo users have known passwords and the token lifespans are
# long. Use your organization's IdP for anything beyond a local demo.
#
# Usage:
#   KEYCLOAK_ADMIN_PASSWORD=... docker compose --profile dev up -d keycloak
#   KC_PASSWORD=... ./keycloak/setup-realm.sh
#
# Env overrides:
#   KC_URL       (default http://localhost:8089)
#   KC_ADMIN     (default admin)
#   KC_PASSWORD  (required, no default) — the Keycloak bootstrap admin password
#                                            (KEYCLOAK_ADMIN_PASSWORD in compose)
#   REALM        (default atryum)
#   ADMIN_ROLE   (default atryum-admin)  — realm role that grants the
#                                            atryum_admin claim
#   DEMO_ADMIN_USER
#                (default admin)         — realm user that gets ADMIN_ROLE
#   DEMO_ADMIN_PASSWORD
#                (default KC_PASSWORD)   — that user's password
#   ALLOW_ANONYMOUS_DCR
#                (default false)         — true lets any client register
#                                            itself without credentials
#   KC_SETUP_SKIP_IF_REALM_EXISTS
#                (default false)         — exit without reconciling settings
#                                            when REALM already exists
#   CLIENT_ID    (default atryum)         — the confidential client used by
#                                            agents doing client_credentials
#   ADMIN_CLIENT_ID
#                (default atryum-admin)   — the public SPA client used by
#                                            Atryum's admin UI
#   ADMIN_POST_LOGOUT_REDIRECT_URI_DEV
#                (default http://localhost:5174/ui/)
#   ADMIN_POST_LOGOUT_REDIRECT_URI_EMBEDDED
#                (default http://localhost:8080/ui/)
#   SCOPE_NAME   (default atryum:mcp)     — resource scope, also the audience
#   AUDIENCE     (default atryum)         — literal value placed in `aud` claim

set -euo pipefail

KC_URL="${KC_URL:-http://localhost:8089}"
KC_ADMIN="${KC_ADMIN:-admin}"
KC_PASSWORD="${KC_PASSWORD:-}"
REALM="${REALM:-atryum}"
ADMIN_ROLE="${ADMIN_ROLE:-atryum-admin}"
DEMO_ADMIN_USER="${DEMO_ADMIN_USER:-admin}"
DEMO_ADMIN_PASSWORD="${DEMO_ADMIN_PASSWORD:-${KC_PASSWORD}}"
ALLOW_ANONYMOUS_DCR="${ALLOW_ANONYMOUS_DCR:-false}"
KC_SETUP_SKIP_IF_REALM_EXISTS="${KC_SETUP_SKIP_IF_REALM_EXISTS:-false}"
CLIENT_ID="${CLIENT_ID:-atryum}"
ADMIN_CLIENT_ID="${ADMIN_CLIENT_ID:-atryum-admin}"
SCOPE_NAME="${SCOPE_NAME:-atryum:mcp}"
AUDIENCE="${AUDIENCE:-atryum}"
REDIRECT_URI="${REDIRECT_URI:-http://localhost:8080/*}"
ADMIN_REDIRECT_URI_DEV="${ADMIN_REDIRECT_URI_DEV:-http://localhost:5174/ui/auth/callback}"
ADMIN_REDIRECT_URI_EMBEDDED="${ADMIN_REDIRECT_URI_EMBEDDED:-http://localhost:8080/ui/auth/callback}"
ADMIN_POST_LOGOUT_REDIRECT_URI_DEV="${ADMIN_POST_LOGOUT_REDIRECT_URI_DEV:-http://localhost:5174/ui/}"
ADMIN_POST_LOGOUT_REDIRECT_URI_EMBEDDED="${ADMIN_POST_LOGOUT_REDIRECT_URI_EMBEDDED:-http://localhost:8080/ui/}"

# Token lifespans (seconds). Demo-friendly defaults: 24h access tokens,
# 30-day sessions. Stock Keycloak defaults (5min access / 30min idle /
# 10hr max) are what causes OAuth-based MCP clients (opencode, Claude Code)
# to "expire fast" in dev. Override via env if you want different values.
ACCESS_TOKEN_LIFESPAN="${ACCESS_TOKEN_LIFESPAN:-86400}"
SSO_SESSION_IDLE_TIMEOUT="${SSO_SESSION_IDLE_TIMEOUT:-2592000}"
SSO_SESSION_MAX_LIFESPAN="${SSO_SESSION_MAX_LIFESPAN:-2592000}"
CLIENT_SESSION_IDLE_TIMEOUT="${CLIENT_SESSION_IDLE_TIMEOUT:-86400}"
CLIENT_SESSION_MAX_LIFESPAN="${CLIENT_SESSION_MAX_LIFESPAN:-2592000}"

need() { command -v "$1" >/dev/null 2>&1 || { echo "missing: $1" >&2; exit 1; }; }
need curl
need jq

log() { printf "\033[1;36m==>\033[0m %s\n" "$*"; }
warn() { printf "\033[1;33m!!\033[0m %s\n" "$*" >&2; }

if [ -z "$KC_PASSWORD" ]; then
  cat >&2 <<'EOF'
KC_PASSWORD is required: set it to the Keycloak admin password
(KEYCLOAK_ADMIN_PASSWORD when Keycloak runs from docker-compose.yml).
There is no default password.
EOF
  exit 1
fi

# Step 1 — UI: http://localhost:8089 → log in as KC_ADMIN / KC_PASSWORD
log "Acquiring admin token..."
TOKEN=$(curl -sS -X POST "${KC_URL}/realms/master/protocol/openid-connect/token" \
  --data-urlencode "client_id=admin-cli" \
  --data-urlencode "grant_type=password" \
  --data-urlencode "username=${KC_ADMIN}" \
  --data-urlencode "password=${KC_PASSWORD}" \
  | jq -r '.access_token // empty')
if [ -z "$TOKEN" ]; then
  cat >&2 <<'EOF'
Keycloak admin login failed. Check KC_ADMIN and KC_PASSWORD.
Keycloak creates its admin account only on first start; if its data volume
(keycloak_data) is older than the password you set, the old password still
applies. Remove that volume to start over:
  docker compose --profile dev down && docker volume rm <project>_keycloak_data
EOF
  exit 1
fi

api() {
  local method="$1" path="$2"; shift 2
  curl -sS -X "$method" \
    -H "Authorization: Bearer $TOKEN" \
    -H "Content-Type: application/json" \
    "${KC_URL}/admin/realms${path}" "$@"
}

# Step 2 — UI: top-left realm switcher → "Create realm" → name "atryum"
if api GET "/${REALM}" -o /dev/null -w "%{http_code}" | grep -q 200; then
  log "Realm '${REALM}' already exists."
  if [ "$KC_SETUP_SKIP_IF_REALM_EXISTS" = "true" ]; then
    log "Skipping setup because KC_SETUP_SKIP_IF_REALM_EXISTS=true."
    exit 0
  fi
else
  log "Creating realm '${REALM}'..."
  api POST "" -d "{\"realm\":\"${REALM}\",\"enabled\":true}" >/dev/null
fi

REALM_ID=$(api GET "/${REALM}" | jq -r .id)

# Step 2b — UI: Realm Settings → Sessions / Tokens
#   Tune token & session lifespans for demos. Stock Keycloak defaults
#   (accessTokenLifespan=300s) are why OAuth MCP clients felt like they
#   "expired" after 5 minutes. With these settings a single auth lasts
#   ~30 days, with the access token itself good for 24h before refresh.
log "Tuning realm token/session lifespans (access=${ACCESS_TOKEN_LIFESPAN}s, sso_max=${SSO_SESSION_MAX_LIFESPAN}s)..."
api PUT "/${REALM}" -d "$(cat <<EOF
{
  "realm": "${REALM}",
  "accessTokenLifespan": ${ACCESS_TOKEN_LIFESPAN},
  "accessTokenLifespanForImplicitFlow": ${ACCESS_TOKEN_LIFESPAN},
  "ssoSessionIdleTimeout": ${SSO_SESSION_IDLE_TIMEOUT},
  "ssoSessionMaxLifespan": ${SSO_SESSION_MAX_LIFESPAN},
  "ssoSessionIdleTimeoutRememberMe": ${SSO_SESSION_IDLE_TIMEOUT},
  "ssoSessionMaxLifespanRememberMe": ${SSO_SESSION_MAX_LIFESPAN},
  "clientSessionIdleTimeout": ${CLIENT_SESSION_IDLE_TIMEOUT},
  "clientSessionMaxLifespan": ${CLIENT_SESSION_MAX_LIFESPAN}
}
EOF
)" >/dev/null

# Step 3 — UI: Client Scopes → Create client scope
#   Name: atryum:mcp
#   Type: Default
#   Settings → "Include in token scope": ON
#     (without this, the JWT's `scope` claim won't contain "atryum:mcp" and
#      Atryum's required_scope check fails with "missing required scope")
log "Ensuring client scope '${SCOPE_NAME}'..."
SCOPE_ID=$(api GET "/${REALM}/client-scopes" \
  | jq -r --arg n "$SCOPE_NAME" '.[] | select(.name==$n) | .id' | head -1)

SCOPE_BODY=$(cat <<EOF
{
  "name": "${SCOPE_NAME}",
  "protocol": "openid-connect",
  "attributes": {
    "include.in.token.scope": "true",
    "display.on.consent.screen": "true"
  }
}
EOF
)

if [ -z "$SCOPE_ID" ]; then
  api POST "/${REALM}/client-scopes" -d "$SCOPE_BODY" >/dev/null
  SCOPE_ID=$(api GET "/${REALM}/client-scopes" \
    | jq -r --arg n "$SCOPE_NAME" '.[] | select(.name==$n) | .id' | head -1)
else
  # PUT requires id in the body
  api PUT "/${REALM}/client-scopes/${SCOPE_ID}" \
    -d "$(echo "$SCOPE_BODY" | jq --arg id "$SCOPE_ID" '. + {id:$id}')" >/dev/null
fi

# Step 3b — UI: Client Scopes → atryum:mcp → Mappers → Add → By configuration
#                → Audience
#   Name: aud-atryum
#   Included Custom Audience: atryum   (leave Included Client Audience empty)
#   Add to access token: ON
#     (without `included.custom.audience` set, tokens won't have
#      `aud:"atryum"` and Atryum rejects with "issuer/audience not allowed")
log "Ensuring audience mapper on '${SCOPE_NAME}'..."
MAPPER_ID=$(api GET "/${REALM}/client-scopes/${SCOPE_ID}/protocol-mappers/models" \
  | jq -r '.[] | select(.protocolMapper=="oidc-audience-mapper") | .id' | head -1)

MAPPER_BODY=$(cat <<EOF
{
  "name": "aud-${AUDIENCE}",
  "protocol": "openid-connect",
  "protocolMapper": "oidc-audience-mapper",
  "consentRequired": false,
  "config": {
    "included.custom.audience": "${AUDIENCE}",
    "access.token.claim": "true",
    "introspection.token.claim": "true",
    "id.token.claim": "false",
    "userinfo.token.claim": "false",
    "lightweight.claim": "false"
  }
}
EOF
)

if [ -z "$MAPPER_ID" ]; then
  api POST "/${REALM}/client-scopes/${SCOPE_ID}/protocol-mappers/models" \
    -d "$MAPPER_BODY" >/dev/null
else
  api PUT "/${REALM}/client-scopes/${SCOPE_ID}/protocol-mappers/models/${MAPPER_ID}" \
    -d "$(echo "$MAPPER_BODY" | jq --arg id "$MAPPER_ID" '. + {id:$id}')" >/dev/null
fi

# Step 3c — UI: Realm Settings → Client Scopes → Default → add "atryum:mcp"
#   (makes every client automatically get this scope as a default scope, so
#    its mappers and `scope` claim entry are emitted on every token)
log "Adding '${SCOPE_NAME}' to realm default scopes..."
api PUT "/${REALM}/default-default-client-scopes/${SCOPE_ID}" >/dev/null

# Step 4 — UI: Clients → Create client
#   Client ID: atryum
#   Client authentication: ON  (confidential)
#   Authentication flow: Service accounts roles → ON
#   Valid redirect URIs: http://localhost:8080/*
log "Ensuring confidential client '${CLIENT_ID}'..."
ATRYUM_UUID=$(api GET "/${REALM}/clients?clientId=${CLIENT_ID}" | jq -r '.[0].id // empty')

CLIENT_BODY=$(cat <<EOF
{
  "clientId": "${CLIENT_ID}",
  "enabled": true,
  "protocol": "openid-connect",
  "publicClient": false,
  "serviceAccountsEnabled": true,
  "standardFlowEnabled": true,
  "directAccessGrantsEnabled": false,
  "redirectUris": ["${REDIRECT_URI}"],
  "attributes": {
    "oauth2.device.authorization.grant.enabled": "false"
  }
}
EOF
)

if [ -z "$ATRYUM_UUID" ]; then
  api POST "/${REALM}/clients" -d "$CLIENT_BODY" >/dev/null
  ATRYUM_UUID=$(api GET "/${REALM}/clients?clientId=${CLIENT_ID}" | jq -r '.[0].id')
else
  api PUT "/${REALM}/clients/${ATRYUM_UUID}" \
    -d "$(echo "$CLIENT_BODY" | jq --arg id "$ATRYUM_UUID" '. + {id:$id}')" >/dev/null
fi

# Fetch and display the client secret (needed for client_credentials grant)
SECRET=$(api GET "/${REALM}/clients/${ATRYUM_UUID}/client-secret" | jq -r .value)

# Step 4b — UI: Clients → Create client
#   Client ID: atryum-admin
#   Client authentication: OFF  (public SPA + PKCE)
#   Authentication flow: Standard flow → ON
#   Valid redirect URIs:
#     http://localhost:5174/ui/auth/callback
#     http://localhost:8080/ui/auth/callback
#   Valid post logout redirect URIs:
#     http://localhost:5174/ui/
#     http://localhost:8080/ui/
#   Web origins:
#     http://localhost:5174
#     http://localhost:8080
#   Advanced → OAuth 2.0 Device Authorization Grant: ON
#     (used by `atryum login` / `atryum setup claude`)
#   Client scopes → Dedicated scope → Scope: "Full scope allowed": OFF
#     (see step 4d)
log "Ensuring public admin UI client '${ADMIN_CLIENT_ID}'..."
ADMIN_UUID=$(api GET "/${REALM}/clients?clientId=${ADMIN_CLIENT_ID}" | jq -r '.[0].id // empty')

ADMIN_CLIENT_BODY=$(cat <<EOF
{
  "clientId": "${ADMIN_CLIENT_ID}",
  "enabled": true,
  "protocol": "openid-connect",
  "publicClient": true,
  "serviceAccountsEnabled": false,
  "standardFlowEnabled": true,
  "implicitFlowEnabled": false,
  "directAccessGrantsEnabled": false,
  "fullScopeAllowed": false,
  "redirectUris": ["${ADMIN_REDIRECT_URI_DEV}", "${ADMIN_REDIRECT_URI_EMBEDDED}"],
  "webOrigins": ["http://localhost:5174", "http://localhost:8080"],
  "attributes": {
    "pkce.code.challenge.method": "S256",
    "oauth2.device.authorization.grant.enabled": "true",
    "post.logout.redirect.uris": "${ADMIN_POST_LOGOUT_REDIRECT_URI_DEV}##${ADMIN_POST_LOGOUT_REDIRECT_URI_EMBEDDED}"
  }
}
EOF
)

if [ -z "$ADMIN_UUID" ]; then
  api POST "/${REALM}/clients" -d "$ADMIN_CLIENT_BODY" >/dev/null
  ADMIN_UUID=$(api GET "/${REALM}/clients?clientId=${ADMIN_CLIENT_ID}" | jq -r '.[0].id')
else
  api PUT "/${REALM}/clients/${ADMIN_UUID}" \
    -d "$(echo "$ADMIN_CLIENT_BODY" | jq --arg id "$ADMIN_UUID" '. + {id:$id}')" >/dev/null
fi

# Step 4c — UI: Realm roles → Create role → name "atryum-admin"
#   Only users holding this role are Atryum admins. The setup script assigns
#   it to the demo admin user (step 6b) and to nobody else.
log "Ensuring realm role '${ADMIN_ROLE}'..."
if [ "$(api GET "/${REALM}/roles/${ADMIN_ROLE}" -o /dev/null -w "%{http_code}")" != "200" ]; then
  api POST "/${REALM}/roles" \
    -d "$(jq -n --arg n "$ADMIN_ROLE" '{name:$n, description:"Atryum admin (adds the atryum_admin claim)"}')" >/dev/null
fi
ADMIN_ROLE_JSON=$(api GET "/${REALM}/roles/${ADMIN_ROLE}" | jq -c '{id, name}')

# Step 4d — UI: Clients → atryum-admin → Client scopes → Dedicated scope
#   → Scope tab: "Full scope allowed": OFF, then "Assign role" → atryum-admin
#   (tokens for this client then carry only the atryum-admin realm role, so
#    the mapper below emits nothing else)
log "Limiting '${ADMIN_CLIENT_ID}' role scope to '${ADMIN_ROLE}'..."
api POST "/${REALM}/clients/${ADMIN_UUID}/scope-mappings/realm" \
  -d "[${ADMIN_ROLE_JSON}]" >/dev/null

# Step 4e — UI: Clients → atryum-admin → Client scopes → Dedicated scope
#              → Mappers → Add mapper → By configuration → User Realm Role
#   Name: atryum-admin-claim
#   Token claim name: atryum_admin
#   Multivalued: ON, Claim JSON type: String
#   Add to access token: ON
#   Only users with the atryum-admin role get the claim, as
#   "atryum_admin": ["atryum-admin"]. Atryum matches it with
#   admin_claim_value = "atryum-admin". (Earlier versions of this script
#   added a hardcoded atryum_admin=true claim, which made every user who
#   signed in an admin; it is replaced here.)
log "Ensuring role-based admin claim mapper on '${ADMIN_CLIENT_ID}'..."
ADMIN_MAPPER_ID=$(api GET "/${REALM}/clients/${ADMIN_UUID}/protocol-mappers/models" \
  | jq -r '.[] | select(.name=="atryum-admin-claim") | .id' | head -1)
if [ -n "$ADMIN_MAPPER_ID" ]; then
  api DELETE "/${REALM}/clients/${ADMIN_UUID}/protocol-mappers/models/${ADMIN_MAPPER_ID}" >/dev/null
fi

ADMIN_MAPPER_BODY='{
  "name": "atryum-admin-claim",
  "protocol": "openid-connect",
  "protocolMapper": "oidc-usermodel-realm-role-mapper",
  "consentRequired": false,
  "config": {
    "claim.name": "atryum_admin",
    "multivalued": "true",
    "jsonType.label": "String",
    "access.token.claim": "true",
    "id.token.claim": "false",
    "userinfo.token.claim": "false",
    "introspection.token.claim": "true"
  }
}'
api POST "/${REALM}/clients/${ADMIN_UUID}/protocol-mappers/models" \
  -d "$ADMIN_MAPPER_BODY" >/dev/null

# Step 5 — UI: Clients → Client Registration → Client Registration Policies
#   Anonymous Dynamic Client Registration (DCR) lets anyone who can reach
#   Keycloak create a client in this realm without credentials. It is closed
#   by default: the anonymous "Trusted Hosts" policy is kept with an empty
#   host list, so every anonymous registration is refused.
#
#   ALLOW_ANONYMOUS_DCR=true deletes that policy, which is what OAuth MCP
#   clients (Claude Code, Codex) need to self-register. Only do this on a
#   Keycloak that nobody else can reach.
CRP_TYPE="org.keycloak.services.clientregistration.policy.ClientRegistrationPolicy"
TRUSTED_ID=$(api GET "/${REALM}/components?type=${CRP_TYPE}" \
  | jq -r '.[] | select(.name=="Trusted Hosts" and .subType=="anonymous") | .id')
if [ "$ALLOW_ANONYMOUS_DCR" = "true" ]; then
  warn "ALLOW_ANONYMOUS_DCR=true: anyone who can reach ${KC_URL} can register clients in '${REALM}'."
  if [ -n "$TRUSTED_ID" ]; then
    api DELETE "/${REALM}/components/${TRUSTED_ID}" >/dev/null
  fi
else
  log "Closing anonymous DCR ('Trusted Hosts' policy with no trusted hosts)..."
  TRUSTED_BODY=$(jq -n --arg parent "$REALM_ID" --arg type "$CRP_TYPE" '{
    name: "Trusted Hosts",
    providerId: "trusted-hosts",
    providerType: $type,
    parentId: $parent,
    subType: "anonymous",
    config: {
      "trusted-hosts": [],
      "host-sending-registration-request-must-match": ["true"],
      "client-uris-must-match": ["true"]
    }
  }')
  if [ -n "$TRUSTED_ID" ]; then
    api PUT "/${REALM}/components/${TRUSTED_ID}" \
      -d "$(echo "$TRUSTED_BODY" | jq --arg id "$TRUSTED_ID" '. + {id:$id}')" >/dev/null
  else
    api POST "/${REALM}/components" -d "$TRUSTED_BODY" >/dev/null
  fi
fi

# Step 5b — UI: same screen → click "Allowed Client Scopes" (anonymous)
#   (only matters when ALLOW_ANONYMOUS_DCR=true)
#   Enable "Allow Default Scopes": ON
#   Allowed Client Scopes: openid, atryum:mcp, offline_access, profile, email
#     (openid and offline_access aren't realm-default scopes, so they're
#      blocked unless listed here — MCP SDKs request all five during DCR)
log "Updating 'Allowed Client Scopes' anonymous DCR policy..."
ALLOWED_ID=$(api GET "/${REALM}/components?type=org.keycloak.services.clientregistration.policy.ClientRegistrationPolicy" \
  | jq -r '.[] | select(.name=="Allowed Client Scopes" and .subType=="anonymous") | .id')

if [ -z "$ALLOWED_ID" ]; then
  warn "Allowed Client Scopes (anonymous) not found — skipping. DCR may fail."
else
  PARENT_ID=$(api GET "/${REALM}/components/${ALLOWED_ID}" | jq -r .parentId)
  api PUT "/${REALM}/components/${ALLOWED_ID}" -d "$(cat <<EOF
{
  "id": "${ALLOWED_ID}",
  "name": "Allowed Client Scopes",
  "providerId": "allowed-client-templates",
  "providerType": "org.keycloak.services.clientregistration.policy.ClientRegistrationPolicy",
  "parentId": "${PARENT_ID}",
  "subType": "anonymous",
  "config": {
    "allow-default-scopes": ["true"],
    "allowed-client-scopes": ["openid", "${SCOPE_NAME}", "profile", "email"]
  }
}
EOF
)" >/dev/null
fi

# Step 5c — Delete the realm's `offline_access` client scope.
# WHY: Claude Code's MCP SDK auto-appends `offline_access` to its
# authorization request whenever the AS advertises it in `scopes_supported`
# (see https://code.claude.com/docs/en/mcp#restrict-oauth-scopes). Keycloak's
# DCR doesn't auto-merge realm defaults when the SDK supplies a `scope`
# field, so the DCR-registered client never has `offline_access` assigned,
# and the auth endpoint rejects with `Invalid scopes: atryum:mcp
# offline_access`. Deleting the scope from the realm removes it from
# `scopes_supported`, so Claude Code no longer appends it and the auth
# request becomes `scope=atryum:mcp` — which works. Refresh tokens still
# work in their default (non-offline) form. Codex doesn't request
# offline_access at all, so this isn't needed for Codex but doesn't hurt.
# UI equivalent: Client Scopes → offline_access → "Delete".
log "Removing 'offline_access' client scope from realm..."
OFFLINE_ID=$(api GET "/${REALM}/client-scopes" \
  | jq -r '.[] | select(.name=="offline_access") | .id' | head -1)
if [ -n "$OFFLINE_ID" ]; then
  api DELETE "/${REALM}/client-scopes/${OFFLINE_ID}" >/dev/null
else
  log "  (already removed)"
fi

# Step 6 — UI: Users → Add user
#   A member: signs in to Atryum without admin rights (no atryum-admin role).
#   Username: user
#   Email: user@example.com (Email verified: ON to skip verify-email flow)
#   First name: Test, Last name: User
#   After save → Credentials tab → Set password: "password", Temporary: OFF
log "Ensuring default user 'user'..."
USER_BODY='{
  "username": "user",
  "enabled": true,
  "emailVerified": true,
  "email": "user@example.com",
  "firstName": "Test",
  "lastName": "User"
}'
USER_ID=$(api GET "/${REALM}/users?username=user&exact=true" | jq -r '.[0].id // empty')
if [ -z "$USER_ID" ]; then
  api POST "/${REALM}/users" \
    -d "$(echo "$USER_BODY" | jq '. + {credentials:[{type:"password",value:"password",temporary:false}]}')" >/dev/null
  USER_ID=$(api GET "/${REALM}/users?username=user&exact=true" | jq -r '.[0].id')
else
  # Patch profile fields and reset the password (idempotent on re-run).
  api PUT "/${REALM}/users/${USER_ID}" \
    -d "$(echo "$USER_BODY" | jq --arg id "$USER_ID" '. + {id:$id}')" >/dev/null
  api PUT "/${REALM}/users/${USER_ID}/reset-password" \
    -d '{"type":"password","value":"password","temporary":false}' >/dev/null
fi

# Step 6a — keep the member user out of the admin role (idempotent)
api DELETE "/${REALM}/users/${USER_ID}/role-mappings/realm" -d "[${ADMIN_ROLE_JSON}]" >/dev/null

# Step 6b — UI: Users → Add user "admin" → Credentials → Set password
#   (Temporary: OFF) → Role mapping → Assign role → atryum-admin
log "Ensuring demo admin user '${DEMO_ADMIN_USER}' with role '${ADMIN_ROLE}'..."
DEMO_ADMIN_BODY=$(jq -n --arg u "$DEMO_ADMIN_USER" '{
  username: $u, enabled: true, emailVerified: true,
  email: ($u + "@example.com"), firstName: "Demo", lastName: "Admin"
}')
DEMO_ADMIN_ID=$(api GET "/${REALM}/users?username=${DEMO_ADMIN_USER}&exact=true" | jq -r '.[0].id // empty')
if [ -z "$DEMO_ADMIN_ID" ]; then
  api POST "/${REALM}/users" -d "$DEMO_ADMIN_BODY" >/dev/null
  DEMO_ADMIN_ID=$(api GET "/${REALM}/users?username=${DEMO_ADMIN_USER}&exact=true" | jq -r '.[0].id')
else
  api PUT "/${REALM}/users/${DEMO_ADMIN_ID}" \
    -d "$(echo "$DEMO_ADMIN_BODY" | jq --arg id "$DEMO_ADMIN_ID" '. + {id:$id}')" >/dev/null
fi
api PUT "/${REALM}/users/${DEMO_ADMIN_ID}/reset-password" \
  -d "$(jq -n --arg p "$DEMO_ADMIN_PASSWORD" '{type:"password", value:$p, temporary:false}')" >/dev/null
api POST "/${REALM}/users/${DEMO_ADMIN_ID}/role-mappings/realm" -d "[${ADMIN_ROLE_JSON}]" >/dev/null

if [ "$ALLOW_ANONYMOUS_DCR" = "true" ]; then
  DCR_LINE="MCP clients can self-register (anonymous DCR is ON) at:
    ${KC_URL}/realms/${REALM}/clients-registrations/openid-connect"
else
  DCR_LINE="Anonymous Dynamic Client Registration is OFF. Set ALLOW_ANONYMOUS_DCR=true
  (KEYCLOAK_ALLOW_ANONYMOUS_DCR=true in compose) to let MCP clients self-register."
fi

printf "\n\033[1;32m✔ Realm '%s' is set up.\033[0m\n" "${REALM}"
cat <<EOF

  Demo identity provider only: not safe for production use.

  Issuer:        ${KC_URL}/realms/${REALM}
  Confidential client:
    client_id:     ${CLIENT_ID}
    client_secret: ${SECRET}
    grant:         client_credentials  (scope=${SCOPE_NAME})

  Admin UI public client:
    client_id:     ${ADMIN_CLIENT_ID}
    grant:         authorization_code + PKCE
    claim:         atryum_admin=["${ADMIN_ROLE}"] for users with realm role '${ADMIN_ROLE}'

  ${DCR_LINE}

  Demo users (for browser-based authorization-code flows):
    admin:  username ${DEMO_ADMIN_USER}, password from DEMO_ADMIN_PASSWORD
            (defaults to the Keycloak admin password); has '${ADMIN_ROLE}'
    member: username user, password password

  Atryum config (atryum.toml):
    [[auth]]
    issuer         = "http://keycloak:8089/realms/${REALM}"   # use docker hostname
    audience       = "${AUDIENCE}"
    required_scope = "${SCOPE_NAME}"
    agent_id_claim = "client_id"
    admin_enabled  = true
    admin_provider = "keycloak"
    admin_client_id = "${ADMIN_CLIENT_ID}"
    admin_scopes = "openid profile email ${SCOPE_NAME}"
    admin_claim = "atryum_admin"
    admin_claim_value = "${ADMIN_ROLE}"

EOF
