package config

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadServerDatabaseURL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "atryum.toml")
	if err := os.WriteFile(path, []byte(`[server]
listen_addr = ":9090"
public_base_url = "https://atryum.example.com"
database_path = "./atryum.db"
database_url = "postgresql://postgres:password@127.0.0.1:5432/postgres"
log_level = "debug"
database_listen = false

[server.database_pool]
max_open_conns = 40
conn_max_lifetime_seconds = 600

[backend]
base_url = "https://backend.example"
machine_key = "toml-key"
machine_secret = "toml-secret"
connection_timeout_seconds = 7
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.DatabaseURL != "postgresql://postgres:password@127.0.0.1:5432/postgres" {
		t.Fatalf("DatabaseURL = %q", cfg.Server.DatabaseURL)
	}
	if l := cfg.Server.DatabaseListen; l == nil || *l {
		t.Fatalf("DatabaseListen = %v, want false", l)
	}
	if p := cfg.Server.DatabasePool; p.MaxOpenConns != 40 || p.ConnMaxLifetimeSeconds != 600 || p.MaxIdleConns != 0 {
		t.Fatalf("DatabasePool = %+v", p)
	}
	if cfg.Server.PublicBaseURL != "https://atryum.example.com" {
		t.Fatalf("PublicBaseURL = %q", cfg.Server.PublicBaseURL)
	}
	if cfg.Backend.BaseURL != "https://backend.example" {
		t.Fatalf("Backend.BaseURL = %q", cfg.Backend.BaseURL)
	}
	if cfg.Backend.MachineKey != "toml-key" {
		t.Fatalf("Backend.MachineKey = %q", cfg.Backend.MachineKey)
	}
	if cfg.Backend.MachineSecret != "toml-secret" {
		t.Fatalf("Backend.MachineSecret = %q", cfg.Backend.MachineSecret)
	}
	if cfg.Backend.ConnectionTimeoutSecs != 7 {
		t.Fatalf("Backend.ConnectionTimeoutSecs = %d", cfg.Backend.ConnectionTimeoutSecs)
	}
}

func TestLoadMissingConfigUsesDefaultsAndEnv(t *testing.T) {
	t.Setenv("VM_API_KEY", "env-api-key")
	t.Setenv("VM_API_SECRET", "env-api-secret")

	cfg, err := Load(filepath.Join(t.TempDir(), "missing.toml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.ListenAddr != ":8080" {
		t.Fatalf("ListenAddr = %q", cfg.Server.ListenAddr)
	}
	if cfg.Server.DatabasePath != "./atryum.db" {
		t.Fatalf("DatabasePath = %q", cfg.Server.DatabasePath)
	}
	if cfg.Backend.BaseURL != "" {
		t.Fatalf("Backend.BaseURL = %q, want empty (no default)", cfg.Backend.BaseURL)
	}
	if cfg.Backend.APIKey != "env-api-key" {
		t.Fatalf("Backend.APIKey = %q", cfg.Backend.APIKey)
	}
	if cfg.Backend.APISecret != "env-api-secret" {
		t.Fatalf("Backend.APISecret = %q", cfg.Backend.APISecret)
	}
}

func TestLoadAuthAdminClaimValueAcceptsBool(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "atryum.toml")
	if err := os.WriteFile(path, []byte(`[[auth]]
enabled = true
issuer = "https://idp.example/"
audience = "atryum"
admin_enabled = true
admin_client_id = "admin-client"
admin_claim = "atryum_admin"
admin_claim_value = true
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Auth[0].Normalized().AdminClaimValue; got != "true" {
		t.Fatalf("AdminClaimValue = %q", got)
	}
}

func TestLoadManagedAgentsRecentChatMessagesLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "atryum.toml")
	if err := os.WriteFile(path, []byte(`[[managed_agents]]
name = "default"
workspace = "workspace"
api_key = "sk-test"
recent_chat_messages_limit = 42
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.ManagedAgents) != 1 {
		t.Fatalf("managed agents count = %d", len(cfg.ManagedAgents))
	}
	if cfg.ManagedAgents[0].RecentChatMessagesLimit != 42 {
		t.Fatalf("RecentChatMessagesLimit = %d", cfg.ManagedAgents[0].RecentChatMessagesLimit)
	}
}

func TestLoadPlansTTLBounds(t *testing.T) {
	dir := t.TempDir()

	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return path
	}

	cfg, err := Load(filepath.Join(dir, "missing.toml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Plans.DefaultTTLSeconds != 3600 || cfg.Plans.MaxTTLSeconds != 86400 {
		t.Fatalf("built-in plan TTL bounds = %+v", cfg.Plans)
	}

	cfg, err = Load(write("explicit.toml", "[plans]\ndefault_ttl_seconds = 300\nmax_ttl_seconds = 1200\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Plans.DefaultTTLSeconds != 300 || cfg.Plans.MaxTTLSeconds != 1200 {
		t.Fatalf("explicit plan TTL bounds = %+v", cfg.Plans)
	}

	// When only the ceiling is set below the built-in default, the default
	// follows it down instead of erroring on a value the operator never wrote.
	cfg, err = Load(write("low-max.toml", "[plans]\nmax_ttl_seconds = 600\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Plans.DefaultTTLSeconds != 600 || cfg.Plans.MaxTTLSeconds != 600 {
		t.Fatalf("low-max plan TTL bounds = %+v", cfg.Plans)
	}

	if _, err = Load(write("contradictory.toml", "[plans]\ndefault_ttl_seconds = 700\nmax_ttl_seconds = 600\n")); err == nil {
		t.Fatal("default above max must fail to load")
	}
	if _, err = Load(write("negative.toml", "[plans]\nmax_ttl_seconds = -1\n")); err == nil {
		t.Fatal("negative ttl must fail to load")
	}
}

func TestLoadRequestBodyLimits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "atryum.toml")
	if err := os.WriteFile(path, []byte(`[server]
max_request_body_bytes = 33554432
max_api_request_body_bytes = 2097152
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.MaxRequestBodyBytes != 32<<20 || cfg.Server.MaxAPIRequestBodyBytes != 2<<20 {
		t.Fatalf("TOML limits = %d, %d", cfg.Server.MaxRequestBodyBytes, cfg.Server.MaxAPIRequestBodyBytes)
	}

	t.Setenv("ATRYUM_MAX_REQUEST_BODY_BYTES", "67108864")
	t.Setenv("ATRYUM_MAX_API_REQUEST_BODY_BYTES", "4194304")
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.MaxRequestBodyBytes != 64<<20 || cfg.Server.MaxAPIRequestBodyBytes != 4<<20 {
		t.Fatalf("env limits = %d, %d", cfg.Server.MaxRequestBodyBytes, cfg.Server.MaxAPIRequestBodyBytes)
	}

	// Unset, both stay zero: the server then uses its defaults (10 MiB, 1 MiB).
	t.Setenv("ATRYUM_MAX_REQUEST_BODY_BYTES", "")
	t.Setenv("ATRYUM_MAX_API_REQUEST_BODY_BYTES", "")
	cfg, err = Load(filepath.Join(dir, "missing.toml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.MaxRequestBodyBytes != 0 || cfg.Server.MaxAPIRequestBodyBytes != 0 {
		t.Fatalf("unset limits = %d, %d", cfg.Server.MaxRequestBodyBytes, cfg.Server.MaxAPIRequestBodyBytes)
	}
}

func TestLoadRequestBodyLimitsWarnsOnBadEnv(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	t.Setenv("ATRYUM_MAX_REQUEST_BODY_BYTES", "10MiB")
	t.Setenv("ATRYUM_MAX_API_REQUEST_BODY_BYTES", "")
	cfg, err := Load(filepath.Join(t.TempDir(), "missing.toml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.MaxRequestBodyBytes != 0 {
		t.Fatalf("MaxRequestBodyBytes = %d, want 0 (default)", cfg.Server.MaxRequestBodyBytes)
	}
	if !strings.Contains(buf.String(), `WARNING: ignoring ATRYUM_MAX_REQUEST_BODY_BYTES="10MiB"`) {
		t.Fatalf("log = %q", buf.String())
	}
}

// Shortcut story 20357: [server] trusted_login_hosts, or
// ATRYUM_TRUSTED_LOGIN_HOSTS instead, is read normalized, and an entry that
// isn't a bare host fails Load.
func TestLoadTrustedLoginHosts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "atryum.toml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ATRYUM_TRUSTED_LOGIN_HOSTS", "")
	write("[server]\ntrusted_login_hosts = [\"mcp.internal.example-bank.com=SSO.internal.example-bank.com.\", \"mcp.internal.example-bank.com=idp.internal.example-bank.com\"]\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.Server.TrustedLoginHosts, " "); got != "mcp.internal.example-bank.com=sso.internal.example-bank.com mcp.internal.example-bank.com=idp.internal.example-bank.com" {
		t.Errorf("toml: %q", got)
	}

	t.Setenv("ATRYUM_TRUSTED_LOGIN_HOSTS", "mcp.internal.example-bank.com=login.internal.example-bank.com, 10.4.0.5=10.4.0.12")
	if cfg, err = Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.Server.TrustedLoginHosts, " "); got != "mcp.internal.example-bank.com=login.internal.example-bank.com 10.4.0.5=10.4.0.12" {
		t.Errorf("env: %q", got)
	}

	t.Setenv("ATRYUM_TRUSTED_LOGIN_HOSTS", "")
	write("[server]\ntrusted_login_hosts = [\"mcp.internal.example-bank.com=https://sso.internal.example-bank.com:8443\"]\n")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "trusted_login_hosts") {
		t.Errorf("a URL: want an error naming trusted_login_hosts, got %v", err)
	}

	// A bad env value names the env var, not a TOML key the file may not have.
	write("[server]\n")
	t.Setenv("ATRYUM_TRUSTED_LOGIN_HOSTS", "mcp.internal.example-bank.com=idp.internal.example-bank.com:443")
	_, err = Load(path)
	if err == nil || !strings.Contains(err.Error(), "ATRYUM_TRUSTED_LOGIN_HOSTS") || strings.Contains(err.Error(), "[server]") {
		t.Errorf("a bad env value: want an error naming ATRYUM_TRUSTED_LOGIN_HOSTS only, got %v", err)
	}

	// A bare entry fails with the form to use; a metadata address fails (F2).
	t.Setenv("ATRYUM_TRUSTED_LOGIN_HOSTS", "")
	write("[server]\ntrusted_login_hosts = [\"sso.internal.example-bank.com\"]\n")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "<mcp server host>=<login host>") {
		t.Errorf("a bare entry: want an error showing the form, got %v", err)
	}
	write("[server]\ntrusted_login_hosts = [\"mcp.internal.example-bank.com=169.254.169.254\"]\n")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "169.254.169.254") || !strings.Contains(err.Error(), "trusted_login_hosts") {
		t.Errorf("a metadata address: want an error naming the entry, got %v", err)
	}
}

func TestLoadTrustedProxies(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "atryum.toml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ATRYUM_TRUSTED_PROXIES", "")
	write("[server]\n")
	cfg, err := Load(path)
	if err != nil || len(cfg.Server.TrustedProxies) != 0 {
		t.Fatalf("default: %v %v, want none trusted", cfg.Server.TrustedProxies, err)
	}

	write("[server]\ntrusted_proxies = [\"10.20.0.0/16\", \"192.0.2.7\"]\n")
	if cfg, err = Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.Server.TrustedProxies, " "); got != "10.20.0.0/16 192.0.2.7/32" {
		t.Errorf("toml: %q", got)
	}

	t.Setenv("ATRYUM_TRUSTED_PROXIES", "10.30.0.0/16, 2001:db8::1")
	if cfg, err = Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.Server.TrustedProxies, " "); got != "10.30.0.0/16 2001:db8::1/128" {
		t.Errorf("env: %q", got)
	}

	t.Setenv("ATRYUM_TRUSTED_PROXIES", "")
	write("[server]\ntrusted_proxies = [\"lb.internal\"]\n")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "trusted_proxies") {
		t.Errorf("a host name: want an error naming trusted_proxies, got %v", err)
	}
	write("[server]\n")
	t.Setenv("ATRYUM_TRUSTED_PROXIES", "10.0.0.0/33")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "ATRYUM_TRUSTED_PROXIES") {
		t.Errorf("a bad env value: want an error naming ATRYUM_TRUSTED_PROXIES, got %v", err)
	}
}

func TestAllowUnauthenticatedAgents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "atryum.toml")
	if err := os.WriteFile(path, []byte("[server]\nallow_unauthenticated_agents = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		env  string
		file string
		want bool
	}{
		{"", "missing.toml", false},
		{"", path, true},
		{"false", path, false},
		{"true", "missing.toml", true},
		{"not-a-bool", path, true},
	} {
		t.Setenv("ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS", tc.env)
		file := tc.file
		if file == "missing.toml" {
			file = filepath.Join(t.TempDir(), file)
		}
		cfg, err := Load(file)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Server.AllowUnauthenticatedAgents != tc.want {
			t.Errorf("env %q, file %s: AllowUnauthenticatedAgents = %v, want %v", tc.env, tc.file, cfg.Server.AllowUnauthenticatedAgents, tc.want)
		}
	}
}
