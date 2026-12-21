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
