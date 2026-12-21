package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Debug logging (ATRYUM_MCP_DEBUG) must never print a credential: OAuth
// access, refresh and ID tokens, client secrets, PKCE verifiers, API keys
// or Authorization header values. The helpers here keep log lines to safe
// metadata, or mask what looks like a secret in text that comes from an
// upstream (reply bodies, error text) before it is logged.

const redacted = "[redacted]"

// secretKeyPattern matches field, parameter and flag names that carry a
// credential: anything naming a token, secret, password, API key,
// authorization or a PKCE verifier/code. "token_type" and "token_url" are
// excluded by isSecretKey.
const secretKeyPattern = `[A-Za-z0-9_.-]*(?i:token|secret|passw(?:or)?d|api[_-]?key|apikey|authorization|code_verifier|credential|private[_-]?key)[A-Za-z0-9_.-]*`

var (
	// The closing quote is optional so a value cut off by maxLogMaskInput
	// is still masked.
	jsonSecretField = regexp.MustCompile(`"(` + secretKeyPattern + `)"(\s*:\s*)"(?:[^"\\]|\\.)*(?:"|$)`)
	formSecretField = regexp.MustCompile(`(^|[?&\s])(` + secretKeyPattern + `)=([^&\s"]+)`)
	// Header and YAML style: "X-Api-Key: v", "password: v",
	// "Authorization: Token v". The scheme word is kept.
	colonSecretField = regexp.MustCompile(`(^|[\s,;{(\["'])(` + secretKeyPattern + `)(\s*:[ \t]*)((?i:bearer|basic|token|digest|negotiate)[ \t]+)?("(?:[^"\\]|\\.)*"|'[^']*'|[^\s"',;]+)`)
	authScheme       = regexp.MustCompile(`(?i)\b(bearer|basic)\s+([A-Za-z0-9._~+/=-]{6,})`)
)

func isSecretKey(name string) bool {
	switch strings.ToLower(name) {
	case "token_type", "token_url", "oauth_token_url", "token_endpoint", "token_endpoint_auth_method", "token_endpoint_auth_methods_supported", "max_tokens", "input_tokens", "output_tokens":
		return false
	}
	return true
}

// RedactSecretsForLog masks credential values in s: JSON string fields and
// form or query parameters whose name looks like a secret, and the value
// after a Bearer or Basic scheme. Use it on any upstream text that goes
// into a log line.
func RedactSecretsForLog(s string) string {
	s = jsonSecretField.ReplaceAllStringFunc(s, func(m string) string {
		parts := jsonSecretField.FindStringSubmatch(m)
		if !isSecretKey(parts[1]) {
			return m
		}
		return `"` + parts[1] + `"` + parts[2] + `"` + redacted + `"`
	})
	s = formSecretField.ReplaceAllStringFunc(s, func(m string) string {
		parts := formSecretField.FindStringSubmatch(m)
		// has_secret=true and the like are metadata, not the secret.
		if !isSecretKey(parts[2]) || parts[3] == "true" || parts[3] == "false" || parts[3] == redacted {
			return m
		}
		return parts[1] + parts[2] + "=" + redacted
	})
	s = colonSecretField.ReplaceAllStringFunc(s, func(m string) string {
		parts := colonSecretField.FindStringSubmatch(m)
		value := strings.Trim(parts[5], `"'`)
		if !isSecretKey(parts[2]) || value == "true" || value == "false" || value == redacted {
			return m
		}
		return parts[1] + parts[2] + parts[3] + parts[4] + redacted
	})
	return redactAuthSchemes(s)
}

// maxLogMaskInput bounds how much upstream text truncateForLog reads, so a
// large reply costs no more than this to mask.
const maxLogMaskInput = 4096

// truncateForLog shortens upstream text for a debug line and masks any
// credential in it (RedactSecretsForLog). Only the first maxLogMaskInput
// bytes are read, and max is capped at the same size.
func truncateForLog(b []byte, max int) string {
	b = bytes.TrimSpace(b)
	if max > maxLogMaskInput {
		max = maxLogMaskInput
	}
	if len(b) > maxLogMaskInput {
		b = b[:maxLogMaskInput]
	}
	s := RedactSecretsForLog(string(b))
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// TruncateForLog is truncateForLog for other packages' debug lines: it
// shortens upstream text to max bytes and masks any credential in it.
func TruncateForLog(b []byte, max int) string {
	return truncateForLog(b, max)
}

// redactAuthSchemes masks the credential after "Bearer " or "Basic ",
// unless what follows is the next key of a log line (token_type=Bearer
// expires_in=3600).
func redactAuthSchemes(s string) string {
	var out strings.Builder
	last := 0
	for _, m := range authScheme.FindAllStringSubmatchIndex(s, -1) {
		end := m[1]
		// An "=" inside the value (not base64 padding) makes it a
		// key=value pair, not a credential.
		if strings.Contains(strings.TrimRight(s[m[4]:m[5]], "="), "=") {
			continue
		}
		out.WriteString(s[last:m[0]])
		out.WriteString(s[m[2]:m[3]] + " " + redacted)
		last = end
	}
	out.WriteString(s[last:])
	return out.String()
}

// oauthTokenResponseSummary describes a token endpoint reply for the debug
// log without its tokens: size, token type, expiry, scope, which tokens are
// present, and the OAuth error code of a failed reply.
func oauthTokenResponseSummary(body []byte) string {
	var payload struct {
		AccessToken  string          `json:"access_token"`
		RefreshToken string          `json:"refresh_token"`
		IDToken      string          `json:"id_token"`
		TokenType    string          `json:"token_type"`
		Scope        string          `json:"scope"`
		ExpiresIn    json.RawMessage `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Sprintf("bytes=%d json=false", len(body))
	}
	expiresIn := strings.Trim(strings.TrimSpace(string(payload.ExpiresIn)), `"`)
	if len(expiresIn) > 20 {
		expiresIn = expiresIn[:20]
	}
	summary := fmt.Sprintf("bytes=%d token_type=%s expires_in=%s scope=%q has_access_token=%t has_refresh_token=%t has_id_token=%t",
		len(body), truncateString(payload.TokenType, 32), expiresIn, truncateString(payload.Scope, 200),
		payload.AccessToken != "", payload.RefreshToken != "", payload.IDToken != "")
	if code := OAuthErrorCode(body); code != "" {
		summary += " error=" + code
	}
	return summary
}

// redactURLForLog masks the password in a URL's user info and the value of
// every query parameter whose name looks like a secret. A URL that doesn't
// parse is masked whole.
func redactURLForLog(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return redacted
	}
	if u.User != nil {
		if _, ok := u.User.Password(); ok {
			u.User = url.UserPassword(u.User.Username(), "xxxxx")
		}
	}
	if u.RawQuery != "" {
		query := u.Query()
		for key := range query {
			if isSecretKeyName(key) {
				query[key] = []string{redacted}
			}
		}
		u.RawQuery = query.Encode()
	}
	return u.String()
}

var secretKeyName = regexp.MustCompile(`^` + secretKeyPattern + `$|^(?i:key|sig|signature|code|x-amz-signature|x-goog-signature)$`)

func isSecretKeyName(name string) bool {
	return secretKeyName.MatchString(name) && isSecretKey(name)
}

// redactArgsForLog masks the value of stdio arguments that look like
// credentials: the argument after a secret-named flag (--api-key VALUE),
// the value of --flag=VALUE and KEY=VALUE forms, and anything else that
// RedactSecretsForLog would mask.
func redactArgsForLog(args []string) []string {
	out := make([]string, len(args))
	maskNext := false
	for i, arg := range args {
		if maskNext {
			out[i] = redacted
			maskNext = false
			continue
		}
		if name, _, ok := strings.Cut(arg, "="); ok {
			if isSecretKeyName(strings.TrimLeft(name, "-")) {
				out[i] = name + "=" + redacted
				continue
			}
		} else if strings.HasPrefix(arg, "-") && isSecretKeyName(strings.TrimLeft(arg, "-")) {
			out[i] = arg
			maskNext = true
			continue
		}
		out[i] = RedactSecretsForLog(arg)
	}
	return out
}

func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
