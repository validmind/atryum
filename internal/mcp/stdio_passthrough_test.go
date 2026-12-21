package mcp

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/config"
)

// A TOML [[upstreams]] entry whose passthrough names Atryum's own settings
// stops startup, as other invalid config does, rather than seeding a server
// that silently drops the names.
func TestCheckConfiguredUpstreamsRefusesAtryumSettings(t *testing.T) {
	cfg := config.Config{Upstreams: []config.UpstreamConfig{
		{Name: "ok", Mode: "stdio", Command: "npx", Env: map[string]string{StdioPassthroughEnvKey: "HTTPS_PROXY"}},
		{Name: "bad", Mode: "stdio", Command: "npx", Enabled: false, Env: map[string]string{StdioPassthroughEnvKey: "HTTPS_PROXY ANTHROPIC_API_KEY"}},
	}}
	err := CheckConfiguredUpstreams(cfg)
	if err == nil || !strings.Contains(err.Error(), `"bad"`) || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Fatalf("err = %v, want a refusal naming the server and the variable", err)
	}
	if err := CheckConfiguredUpstreams(config.Config{Upstreams: cfg.Upstreams[:1]}); err != nil {
		t.Fatalf("allowed passthrough refused: %v", err)
	}
}

// Names that look like credentials are allowed, since an operator may mean
// it, but a warning names them (never their values).
func TestPassthroughWarnsOnSecretLookingNames(t *testing.T) {
	var logs bytes.Buffer
	prev, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(prevFlags) })
	t.Setenv("GITHUB_TOKEN", "value-must-not-be-logged")

	env := map[string]string{StdioPassthroughEnvKey: "GITHUB_TOKEN, AWS_PROFILE, db_password, OPENAI_API_KEY, CLIENT_SECRET, HTTPS_PROXY, LANGUAGE_MODEL"}
	if err := CheckStdioPassthrough("local", env); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	for _, name := range []string{"GITHUB_TOKEN", "AWS_PROFILE", "db_password", "OPENAI_API_KEY", "CLIENT_SECRET"} {
		if !strings.Contains(got, name) {
			t.Errorf("warning %q does not name %s", got, name)
		}
	}
	for _, name := range []string{"HTTPS_PROXY", "LANGUAGE_MODEL", "value-must-not-be-logged"} {
		if strings.Contains(got, name) {
			t.Errorf("warning %q names %s", got, name)
		}
	}
	if strings.Count(got, "\n") != 1 {
		t.Errorf("want one warning line, got %q", got)
	}
}
