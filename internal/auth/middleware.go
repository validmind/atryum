package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/validmind/atryum/pkg/authz"
)

// Middleware returns an http.Handler that requires a valid OAuth bearer token
// before invoking next. resourceMetadataPath is the absolute path of the
// protected-resource-metadata endpoint and is advertised in the
// WWW-Authenticate challenge per RFC 9728 so MCP clients can discover the
// authorization server. When v is nil, the middleware is a no-op (auth
// disabled).
func Middleware(v *Validator, resourceMetadataPath string) func(http.Handler) http.Handler {
	return MiddlewareWithOptions(v, resourceMetadataPath, MiddlewareOptions{})
}

type MiddlewareOptions struct {
	// SkipVerify is a local-only debug mode. When true, the middleware is a
	// complete pass-through: the Authorization header is ignored, no token is
	// required, and no identity is set on the request context.
	SkipVerify bool
	// DebugLogIdentity logs the extracted identity after successful validation.
	DebugLogIdentity bool
	// OperatorToken, when set, guards the operator API in a deployment with
	// no admin-enabled [[auth]] block: a request must present it (as a
	// Bearer token or the operator cookie) or the machine key. Empty keeps
	// the historical open behaviour. Ignored when admin auth is enabled.
	OperatorToken string
	// KeyResolver, when set, authenticates first-party API keys (bearer
	// tokens starting with AgentKeyPrefix). Keys work with or without an IdP
	// validator: in a no-auth deployment they are opportunistic (a request
	// with no bearer still passes anonymously, one presenting an atr_ key is
	// held to it); with a validator configured every request must carry
	// either a valid key or a valid JWT.
	KeyResolver AgentKeyResolver
}

func MiddlewareWithOptions(v *Validator, resourceMetadataPath string, opts MiddlewareOptions) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if opts.SkipVerify || (v == nil && opts.KeyResolver == nil) {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			metadataURL := absoluteURL(r, resourceMetadataPath)
			header := strings.TrimSpace(r.Header.Get("Authorization"))
			if header == "" {
				if v == nil {
					// No IdP configured: anonymous access is still allowed.
					next.ServeHTTP(w, r)
					return
				}
				scope := challengeScope(v, nil)
				if opts.DebugLogIdentity {
					logAuthFailure(r, "invalid_token", "missing bearer token", scope)
				}
				writeChallenge(w, http.StatusUnauthorized, "missing bearer token", "", metadataURL, scope)
				return
			}
			if !strings.HasPrefix(strings.ToLower(header), "bearer ") {
				if v == nil {
					next.ServeHTTP(w, r)
					return
				}
				writeChallenge(w, http.StatusUnauthorized, "invalid Authorization scheme", "invalid_request", metadataURL, challengeScope(v, nil))
				return
			}
			token := strings.TrimSpace(header[len("Bearer "):])

			// First-party API key path.
			if opts.KeyResolver != nil && IsAgentKey(token) {
				identity, err := opts.KeyResolver.ResolveAgentKey(r.Context(), token)
				if err != nil {
					logAuthFailure(r, "invalid_token", "invalid api key", "")
					writeChallenge(w, http.StatusUnauthorized, "invalid api key", "invalid_token", metadataURL, "")
					return
				}
				if opts.DebugLogIdentity {
					logAuthSuccess(r, identity)
				}
				next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), identity)))
				return
			}
			if v == nil {
				// A non-key bearer in a no-auth deployment: ignored, as before.
				next.ServeHTTP(w, r)
				return
			}

			// IdP JWT path.
			identity, err := v.Validate(r.Context(), token)
			if err != nil {
				ve, _ := err.(*ValidationError)
				scope := challengeScope(v, ve)
				switch {
				case ve != nil && ve.Result == ResultMissingScope:
					logAuthFailure(r, "insufficient_scope", ve.Description, scope)
					writeChallenge(w, http.StatusForbidden, ve.Description, "insufficient_scope", metadataURL, scope)
				case ve != nil:
					logAuthFailure(r, "invalid_token", ve.Description, scope)
					writeChallenge(w, http.StatusUnauthorized, ve.Description, "invalid_token", metadataURL, scope)
				default:
					logAuthFailure(r, "invalid_token", "invalid token", scope)
					writeChallenge(w, http.StatusUnauthorized, "invalid token", "invalid_token", metadataURL, scope)
				}
				return
			}
			if opts.DebugLogIdentity {
				logAuthSuccess(r, identity)
			}
			next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), identity)))
		})
	}
}

// UserProvisioner turns a verified IdP identity into the stored principal,
// creating the users row on first sight (just-in-time provisioning). It
// returns ErrUserDisabled when the user exists but has been disabled.
type UserProvisioner interface {
	ProvisionUser(ctx context.Context, id UserIdentity) (authz.Principal, error)
}

// ErrUserDisabled is returned by a UserProvisioner for a disabled user.
var ErrUserDisabled = errors.New("user is disabled")

// OperatorMiddleware returns an HTTP middleware that authenticates operator
// API requests and attaches an authz.Principal to the request context. It
// accepts three credential paths:
//
//  1. Machine-key path: matching X-API-Key and X-API-Secret headers (checked
//     against apiKeyCfg) admit the request as a trusted machine caller with
//     an admin principal. This lets server-to-server callers (e.g. the
//     ValidMind backend proxy) reuse their static credentials.
//
//  2. Bearer-token path: an IdP JWT from a login-enabled issuer. The user is
//     provisioned/refreshed via provisioner (when non-nil) and the resulting
//     principal — admin or member — is attached. Authorization is the
//     handler's job (see RequireAdmin and authz.Authorizer); this middleware
//     only rejects invalid tokens and disabled users.
//
//  3. No login-enabled issuer, with opts.OperatorToken set: the request must
//     present the operator token (Bearer header or operator cookie) or the
//     machine key, and then carries an admin principal.
//
//  4. Auth disabled (v nil or no login-enabled issuer, and no operator token;
//     or SkipVerify): every request carries a synthetic admin principal so
//     downstream checks stay uniform.
func OperatorMiddleware(v *Validator, apiKeyCfg APIKeyConfig, opts MiddlewareOptions, provisioner UserProvisioner) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if opts.SkipVerify {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := authz.Principal{Role: authz.RoleAdmin, Method: authz.MethodNone}
				next.ServeHTTP(w, r.WithContext(authz.WithPrincipal(r.Context(), p)))
			})
		}
		if v == nil || !v.AdminEnabled() {
			if opts.OperatorToken == "" {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					p := authz.Principal{Role: authz.RoleAdmin, Method: authz.MethodNone}
					next.ServeHTTP(w, r.WithContext(authz.WithPrincipal(r.Context(), p)))
				})
			}
			return operatorTokenGuard(apiKeyCfg, opts, next)
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Machine-key fast path: if the caller sends matching API key/secret
			// headers, admit as a trusted machine caller without requiring a JWT.
			if apiKeyCfg.Enabled() {
				gotKey := strings.TrimSpace(r.Header.Get(apiKeyHeader))
				gotSecret := strings.TrimSpace(r.Header.Get(apiSecretHeader))
				if gotKey != "" || gotSecret != "" {
					keyOK := subtle.ConstantTimeCompare([]byte(gotKey), []byte(apiKeyCfg.Key)) == 1
					secretOK := subtle.ConstantTimeCompare([]byte(gotSecret), []byte(apiKeyCfg.Secret)) == 1
					if keyOK && secretOK {
						if opts.DebugLogIdentity {
							log.Printf("[auth] valid_admin_machine_key method=%s path=%s remote=%s", r.Method, r.URL.Path, r.RemoteAddr)
						}
						p := authz.Principal{Role: authz.RoleAdmin, Method: authz.MethodMachineKey}
						next.ServeHTTP(w, r.WithContext(authz.WithPrincipal(r.Context(), p)))
						return
					}
					// Keys were present but wrong — reject immediately; don't
					// fall through to Bearer so we don't leak which path failed.
					logAuthFailure(r, "invalid_token", "invalid api key credentials", "")
					writeAPIKeyError(w, http.StatusUnauthorized, "invalid api key credentials")
					return
				}
			}

			// Bearer-token path for human UI/CLI logins.
			header := strings.TrimSpace(r.Header.Get("Authorization"))
			if header == "" {
				logAuthFailure(r, "invalid_token", "missing bearer token", "")
				writeChallenge(w, http.StatusUnauthorized, "missing bearer token", "", "", "")
				return
			}
			if !strings.HasPrefix(strings.ToLower(header), "bearer ") {
				logAuthFailure(r, "invalid_request", "invalid Authorization scheme", "")
				writeChallenge(w, http.StatusUnauthorized, "invalid Authorization scheme", "invalid_request", "", "")
				return
			}
			token := strings.TrimSpace(header[len("Bearer "):])
			user, err := v.ValidateUser(r.Context(), token)
			if err != nil {
				ve, _ := err.(*ValidationError)
				if ve != nil {
					logAuthFailure(r, "invalid_token", ve.Description, "")
					writeChallenge(w, http.StatusUnauthorized, ve.Description, "invalid_token", "", "")
				} else {
					logAuthFailure(r, "invalid_token", "invalid token", "")
					writeChallenge(w, http.StatusUnauthorized, "invalid token", "invalid_token", "", "")
				}
				return
			}
			principal := authz.Principal{
				Issuer:  user.Issuer,
				Subject: user.Subject,
				Email:   user.Email,
				Name:    user.Name,
				Role:    authz.RoleMember,
				Method:  authz.MethodJWT,
			}
			if user.Admin {
				principal.Role = authz.RoleAdmin
			}
			if provisioner != nil {
				stored, err := provisioner.ProvisionUser(r.Context(), user)
				switch {
				case errors.Is(err, ErrUserDisabled):
					logAuthFailure(r, "access_denied", "user is disabled", "")
					writeChallenge(w, http.StatusForbidden, "user is disabled", "access_denied", "", "")
					return
				case err != nil:
					log.Printf("[auth] provision_user_failed method=%s path=%s issuer=%q subject=%q err=%v", r.Method, r.URL.Path, user.Issuer, user.Subject, err)
					writeAPIKeyError(w, http.StatusInternalServerError, "failed to provision user")
					return
				}
				principal = stored
			}
			if opts.DebugLogIdentity {
				log.Printf("[auth] valid_user_token method=%s path=%s remote=%s issuer=%q subject=%q email=%q role=%s", r.Method, r.URL.Path, r.RemoteAddr, principal.Issuer, principal.Subject, principal.Email, principal.Role)
			}
			next.ServeHTTP(w, r.WithContext(authz.WithPrincipal(r.Context(), principal)))
		})
	}
}

// RequireAdmin is a route-level guard for operator endpoints that have no
// finer-grained authorization yet: it admits admin principals (including the
// machine-key and auth-disabled synthetic ones) and returns 403 otherwise. A
// request with no principal at all is refused with 401 — that means the
// route was mounted without OperatorMiddleware, which is a wiring bug, and
// failing closed is the safer default.
func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := authz.PrincipalFromContext(r.Context())
		if !ok {
			writeAPIKeyError(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		if !p.IsAdmin() {
			writeAPIKeyError(w, http.StatusForbidden, "admin role required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func logAuthFailure(r *http.Request, code string, description string, scope string) {
	if scope != "" {
		log.Printf("[auth] %s method=%s path=%s remote=%s scope=%q description=%q", code, r.Method, r.URL.Path, r.RemoteAddr, scope, description)
		return
	}
	log.Printf("[auth] %s method=%s path=%s remote=%s description=%q", code, r.Method, r.URL.Path, r.RemoteAddr, description)
}

func logAuthSuccess(r *http.Request, identity Identity) {
	log.Printf("[auth] valid_token method=%s path=%s remote=%s agent_id=%q issuer=%q subject=%q scope=%q", r.Method, r.URL.Path, r.RemoteAddr, identity.AgentID, identity.Issuer, identity.Subject, identity.Scope)
}

func absoluteURL(r *http.Request, path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		scheme = proto
	}
	host := r.Host
	if forwardedHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); forwardedHost != "" {
		host = forwardedHost
	}
	if host == "" {
		return path
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return scheme + "://" + host + path
}

// challengeScope returns the scope to advertise in the WWW-Authenticate
// `scope=` parameter. When the validator already matched a specific config
// (i.e. the ValidationError carries a RequiredScope), that scope is used.
// Otherwise the function only returns a scope when every configured
// authorization server agrees on the same non-empty required_scope; if any
// configured issuer has no required scope (or scopes disagree), we omit
// `scope=` rather than mislead the client into requesting a scope that is
// not required for one of the configured issuers.
func challengeScope(v *Validator, ve *ValidationError) string {
	if ve != nil && ve.RequiredScope != "" {
		return ve.RequiredScope
	}
	if v == nil {
		return ""
	}
	configs := v.Configs()
	if len(configs) == 0 {
		return ""
	}
	common := configs[0].RequiredScope
	if common == "" {
		return ""
	}
	for _, c := range configs[1:] {
		if c.RequiredScope != common {
			return ""
		}
	}
	return common
}

// Challenge answers 401 as the middleware does for a request it can't
// authenticate: WWW-Authenticate names the protected-resource metadata
// (RFC 9728), so an MCP client can find the authorization server and sign
// in. A request with no bearer gets no error code, as in the middleware.
func Challenge(w http.ResponseWriter, r *http.Request, v *Validator, resourceMetadataPath, description string) {
	code := "invalid_token"
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		code = ""
	}
	writeChallenge(w, http.StatusUnauthorized, description, code, absoluteURL(r, resourceMetadataPath), challengeScope(v, nil))
}

func writeChallenge(w http.ResponseWriter, status int, description string, errorCode string, resourceMetadataURL string, scope string) {
	parts := []string{`Bearer realm="atryum"`}
	if errorCode != "" {
		parts = append(parts, fmt.Sprintf(`error=%q`, errorCode))
	}
	if description != "" {
		parts = append(parts, fmt.Sprintf(`error_description=%q`, description))
	}
	if scope != "" {
		parts = append(parts, fmt.Sprintf(`scope=%q`, scope))
	}
	if resourceMetadataURL != "" {
		parts = append(parts, fmt.Sprintf(`resource_metadata=%q`, resourceMetadataURL))
	}
	w.Header().Set("WWW-Authenticate", strings.Join(parts, ", "))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":             errorCodeOrDefault(errorCode, status),
		"error_description": description,
	})
}

func errorCodeOrDefault(code string, status int) string {
	if code != "" {
		return code
	}
	if status == http.StatusForbidden {
		return "insufficient_scope"
	}
	return "invalid_token"
}

// OperatorTokenCookie is the cookie that carries the operator token for the
// browser UI. It is HttpOnly and SameSite=Strict, so page scripts cannot read
// it and other sites cannot send it.
const OperatorTokenCookie = "atryum_operator_token"

// OperatorTokenMatches reports whether candidate equals token, in constant
// time. An empty token never matches.
func OperatorTokenMatches(candidate, token string) bool {
	if token == "" || candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(token)) == 1
}

// SetOperatorTokenCookie stores token in the operator cookie. secure sets
// the Secure attribute; the caller passes true whenever the browser reaches
// Atryum over HTTPS (see RequestIsHTTPS), so the cookie never rides a
// cleartext connection.
func SetOperatorTokenCookie(w http.ResponseWriter, token string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     OperatorTokenCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

// ClearOperatorTokenCookie removes the operator cookie.
func ClearOperatorTokenCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     OperatorTokenCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

// RequestIsHTTPS reports whether r arrived over TLS, directly or per the
// X-Forwarded-Proto of the proxy in front ("https", or a list whose first
// entry, the client-facing hop, is "https").
func RequestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// operatorTokenGuard admits a request that presents the machine key, the
// operator token as a Bearer token, or the operator cookie.
func operatorTokenGuard(apiKeyCfg APIKeyConfig, opts MiddlewareOptions, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		admit := func(method authz.Method) {
			if opts.DebugLogIdentity {
				log.Printf("[auth] valid_operator_credential method=%s path=%s remote=%s via=%s", r.Method, r.URL.Path, r.RemoteAddr, method)
			}
			p := authz.Principal{Role: authz.RoleAdmin, Method: method}
			next.ServeHTTP(w, r.WithContext(authz.WithPrincipal(r.Context(), p)))
		}

		gotKey := strings.TrimSpace(r.Header.Get(apiKeyHeader))
		gotSecret := strings.TrimSpace(r.Header.Get(apiSecretHeader))
		if gotKey != "" || gotSecret != "" {
			if apiKeyCfg.Enabled() &&
				subtle.ConstantTimeCompare([]byte(gotKey), []byte(apiKeyCfg.Key)) == 1 &&
				subtle.ConstantTimeCompare([]byte(gotSecret), []byte(apiKeyCfg.Secret)) == 1 {
				admit(authz.MethodMachineKey)
				return
			}
			logAuthFailure(r, "invalid_token", "invalid api key credentials", "")
			writeAPIKeyError(w, http.StatusUnauthorized, "invalid api key credentials")
			return
		}

		if header := strings.TrimSpace(r.Header.Get("Authorization")); header != "" {
			if strings.HasPrefix(strings.ToLower(header), "bearer ") &&
				OperatorTokenMatches(strings.TrimSpace(header[len("Bearer "):]), opts.OperatorToken) {
				admit(authz.MethodOperatorToken)
				return
			}
			logAuthFailure(r, "invalid_token", "invalid operator token", "")
			writeAPIKeyError(w, http.StatusUnauthorized, "invalid operator token")
			return
		}

		if cookie, err := r.Cookie(OperatorTokenCookie); err == nil && OperatorTokenMatches(cookie.Value, opts.OperatorToken) {
			admit(authz.MethodOperatorToken)
			return
		}

		logAuthFailure(r, "invalid_token", "missing operator token", "")
		writeAPIKeyError(w, http.StatusUnauthorized, "operator token required")
	})
}
