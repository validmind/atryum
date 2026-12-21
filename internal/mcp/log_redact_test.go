package mcp

import (
	"strings"
	"testing"
)

func TestRedactSecretsForLog(t *testing.T) {
	cases := map[string]string{
		`{"access_token":"a1","token_type":"Bearer"}`:            "a1",
		`{"client_secret": "s3cr3t-val", "client_id":"x"}`:       "s3cr3t-val",
		`{"registration_access_token":"rat-val"}`:                "rat-val",
		`Authorization: Bearer eyJabc.def-ghi`:                   "eyJabc.def-ghi",
		`grant_type=refresh_token&refresh_token=rt-form-val&x=1`: "rt-form-val",
		`Authorization: Bearer ghp_underscore123`:                "ghp_underscore123",
		`{"apiKey":"camel-val"}`:                                 "camel-val",
	}
	for in, secret := range cases {
		got := RedactSecretsForLog(in)
		if strings.Contains(got, secret) {
			t.Errorf("RedactSecretsForLog(%q) = %q, still contains %q", in, got, secret)
		}
	}
	for _, keep := range []string{"token_type=Bearer expires_in=3600 has_secret=true", `{"token_type":"Bearer","client_id":"x"}`, "oauth_token_url=https://sso.example/token"} {
		if got := RedactSecretsForLog(keep); got != keep {
			t.Errorf("RedactSecretsForLog(%q) = %q, want it unchanged", keep, got)
		}
	}
	if got := RedactSecretsForLog(`{"token_type":"Bearer","client_id":"x"}`); !strings.Contains(got, `"client_id":"x"`) {
		t.Errorf("non-secret fields should stay: %q", got)
	}
}

func TestRedactSecretsForLogHeaderAndYAMLStyle(t *testing.T) {
	cases := map[string]string{
		"bad header X-Api-Key: xak-header-val":           "xak-header-val",
		"password: yaml-pw-val\nuser: bob":               "yaml-pw-val",
		`password: "quoted pw val"`:                      "quoted pw val",
		"Authorization: Token tok-scheme-val":            "tok-scheme-val",
		`{"header":"Authorization: Token tok-in-json"}`:  "tok-in-json",
		"client_secret:cs-nospace-val, next=1":           "cs-nospace-val",
		"Authorization: Bearer abc-bearer-header-val":    "abc-bearer-header-val",
		`{"pad":"x","api_key":"unterminated-secret-valu`: "unterminated-secret-valu",
	}
	for in, secret := range cases {
		got := RedactSecretsForLog(in)
		if strings.Contains(got, secret) {
			t.Errorf("RedactSecretsForLog(%q) = %q, still contains %q", in, got, secret)
		}
	}
	if got := RedactSecretsForLog("Authorization: Token tok-scheme-val"); got != "Authorization: Token [redacted]" {
		t.Errorf("scheme word should stay: %q", got)
	}
	for _, keep := range []string{"token_type: Bearer", "has_secret: true", "content_type: application/json", "token_url: https://sso.example/token"} {
		if got := RedactSecretsForLog(keep); got != keep {
			t.Errorf("RedactSecretsForLog(%q) = %q, want it unchanged", keep, got)
		}
	}
}

func TestRedactURLForLogMasksSignedURLs(t *testing.T) {
	got := redactURLForLog("https://bucket.s3.amazonaws.com/obj?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=amzsigval123&X-Amz-Security-Token=amztok456")
	for _, secret := range []string{"amzsigval123", "amztok456"} {
		if strings.Contains(got, secret) {
			t.Errorf("redactURLForLog kept %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "X-Amz-Algorithm=AWS4-HMAC-SHA256") {
		t.Errorf("non-secret query params should stay: %s", got)
	}
}

func TestTruncateForLogCapsInputBeforeMasking(t *testing.T) {
	// Small bodies: same output as masking then truncating the whole text.
	for _, body := range []string{
		`  {"access_token":"a1","token_type":"Bearer"}  `,
		strings.Repeat("y", 700),
		`{"error":"bad","client_secret":"` + strings.Repeat("s", 900) + `"}`,
	} {
		want := RedactSecretsForLog(strings.TrimSpace(body))
		if len(want) > 600 {
			want = want[:600] + "…"
		}
		if got := truncateForLog([]byte(body), 600); got != want {
			t.Errorf("truncateForLog changed small-body output:\n got %q\nwant %q", got, want)
		}
	}

	// A large body is read only up to maxLogMaskInput bytes.
	huge := []byte(strings.Repeat("z", 1<<20) + `"api_key":"past-the-cap-secret"`)
	got := truncateForLog(huge, 600)
	if len(got) > 600+len("…") {
		t.Errorf("output not truncated: %d bytes", len(got))
	}
	if got := truncateForLog(huge, 1<<21); len(got) > maxLogMaskInput+len("…") {
		t.Errorf("max must be capped at maxLogMaskInput, got %d bytes", len(got))
	}

	// A secret cut off by the cap is still masked.
	pad := strings.Repeat("p", maxLogMaskInput-len(`{"pad":"","api_key":"`)-8)
	cut := []byte(`{"pad":"` + pad + `","api_key":"straddle-secret-value"}`)
	if got := truncateForLog(cut, maxLogMaskInput); strings.Contains(got, "straddle") {
		t.Errorf("secret cut at the cap leaked: %q", got[len(got)-60:])
	}
}

// JSON kept as a string inside JSON escapes its quotes (\"api_key\":\"v\"),
// once per level of nesting.
func TestRedactSecretsForLogEscapedJSON(t *testing.T) {
	cases := map[string]string{
		// MCP tool text content in session history.
		`{"content":[{"type":"text","text":"{\"access_token\":\"at-escaped-val\",\"token_type\":\"Bearer\"}"}]}`: "at-escaped-val",
		// An agent's command input.
		`{"command":"curl -d '{\"api_key\":\"k-curl-val\"}' https://api.example.com"}`: "k-curl-val",
		// An rpc error that quotes the upstream reply.
		`{"code":-32000,"message":"upstream said: {\"token\":\"tok-rpc-val\"}"}`: "tok-rpc-val",
		// Two levels deep.
		`{"a":"{\"b\":\"{\\\"client_secret\\\":\\\"cs-deep-val\\\"}\"}"}`: "cs-deep-val",
		// Cut off inside an escaped value.
		`{"text":"{\"refresh_token\":\"rt-cut-val`: "rt-cut-val",
		// YAML inside a JSON string.
		`{"config":"password: \"yaml-esc-pw\"\nuser: bob"}`: "yaml-esc-pw",
		// Python-style dicts.
		`{'access_token': 'py-dict-val', 'token_type': 'Bearer'}`: "py-dict-val",
		// PEM private keys.
		"key:\n-----BEGIN RSA PRIVATE KEY-----\nMIIEpemBodyLine1\nMIIEpemBodyLine2\n-----END RSA PRIVATE KEY-----\nnext": "MIIEpemBody",
		`{"pem":"-----BEGIN PRIVATE KEY-----\nMIIEescPem\n-----END PRIVATE KEY-----"}`:                                   "MIIEescPem",
		"-----BEGIN EC PRIVATE KEY-----\nMIIEcutPem":                                                                     "MIIEcutPem",
	}
	for in, secret := range cases {
		got := RedactSecretsForLog(in)
		if strings.Contains(got, secret) {
			t.Errorf("RedactSecretsForLog(%q) = %q, still contains %q", in, got, secret)
		}
	}

	// Structure around the masked value stays, so the line still reads as JSON.
	want := map[string]string{
		`{"message":"upstream said: {\"token\":\"tok-rpc-val\",\"token_type\":\"Bearer\"}"}`: `{"message":"upstream said: {\"token\":\"[redacted]\",\"token_type\":\"Bearer\"}"}`,
		`{"a":"{\"b\":\"{\\\"api_key\\\":\\\"v\\\\\\\"q\\\",\\\"id\\\":1}\"}"}`:              `{"a":"{\"b\":\"{\\\"api_key\\\":\\\"[redacted]\\\",\\\"id\\\":1}\"}"}`,
		`{"api_key":"a\"b\\","id":"x"}`:                                                      `{"api_key":"[redacted]","id":"x"}`,
		`{'secret': 'it\'s', 'id': 'x'}`:                                                     `{'secret': '[redacted]', 'id': 'x'}`,
		"a\n-----BEGIN PRIVATE KEY-----\nAAA\n-----END PRIVATE KEY-----\nb":                  "a\n[redacted]\nb",
	}
	for in, w := range want {
		if got := RedactSecretsForLog(in); got != w {
			t.Errorf("RedactSecretsForLog(%q)\n got %q\nwant %q", in, got, w)
		}
	}

	for _, keep := range []string{
		`{"text":"{\"token_type\":\"Bearer\",\"id\":\"x\"}"}`,
		`{"text":"{\"name\":\"bob\",\"note\":\"has a \\\"quote\\\"\"}"}`,
		`{'token_type': 'Bearer', 'id': 'x'}`,
		"-----BEGIN CERTIFICATE-----\nMIIBcert\n-----END CERTIFICATE-----",
	} {
		if got := RedactSecretsForLog(keep); got != keep {
			t.Errorf("RedactSecretsForLog(%q) = %q, want it unchanged", keep, got)
		}
	}
}

// A secret value with no closing quote (cut off, or broken JSON) ends at the
// line break: a raw newline is never inside a JSON string, so the value scan
// must not run on to the next key's quote and expose that key's value.
func TestRedactSecretsForLogStopsAtLineBreak(t *testing.T) {
	in := "{\"token\":\"abc\n{\"access_token\":\"LEAK1\"}"
	got := RedactSecretsForLog(in)
	if strings.Contains(got, "LEAK1") || strings.Contains(got, "abc") {
		t.Errorf("RedactSecretsForLog(%q) = %q, leaks a secret", in, got)
	}
	if !strings.Contains(got, "\n") {
		t.Errorf("RedactSecretsForLog(%q) = %q, lost the line break", in, got)
	}
}
