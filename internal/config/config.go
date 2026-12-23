package config

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/netguard"
	"github.com/validmind/atryum/internal/publicurl"
)

type Config struct {
	Server    ServerConfig     `toml:"server"`
	Backend   BackendConfig    `toml:"backend"`
	Defaults  DefaultsConfig   `toml:"defaults"`
	Policy    PolicyConfig     `toml:"policy"`
	Upstreams []UpstreamConfig `toml:"upstreams"`
	// Auth holds zero or more inbound OAuth bearer-token validators
	// (e.g. one entry for Keycloak, one for Auth0). When empty, the agent-
	// facing /mcp/ routes remain anonymous.
	Auth      []auth.Config   `toml:"auth"`
	AuthDebug AuthDebugConfig `toml:"auth_debug"`
	// APIKey protects the read-only reporting endpoints
	// (GET /invocations/{agent_id}, GET /agent_ids). When key or secret is
	// empty, those endpoints refuse every request.
	APIKey auth.APIKeyConfig `toml:"api_key"`
	// ManagedAgents configures zero or more Claude Managed Agents events
	// bridges, one per Anthropic account/workspace. Declare each as a
	// repeated `[[managed_agents]]` table. An entry with an empty api_key is
	// skipped.
	ManagedAgents []ManagedAgentsConfig `toml:"managed_agents"`
	// OTEL configures OpenTelemetry trace export. Disabled by default.
	OTEL OTELConfig `toml:"otel"`
	// Plans bounds the lifetime of approved agent preapproval plans.
	Plans PlansConfig `toml:"plans"`
}

// OTELConfig configures OpenTelemetry trace export over OTLP. When Enabled is
// false the tracer provider is a no-op and instrumentation has zero cost.
type OTELConfig struct {
	Enabled bool `toml:"enabled"`
	// Environment sets the deployment.environment resource attribute (Datadog
	// reads it as the `env` tag). Empty → atryum's instance identity
	// (atryum_instance, else public_base_url).
	Environment string `toml:"environment"`
	// Exporters lists the OTLP/HTTP destinations. Multiple entries push the same
	// spans to several backends at once (e.g. Langfuse + Datadog). Vendor-neutral:
	// each carries a raw endpoint + headers, no per-vendor code.
	Exporters []OTLPExporterConfig `toml:"exporters"`
	// CaptureContent gates whether the judge's prompt and completion TEXT is
	// attached to gen_ai spans (nil → true). Token counts, model, latency and
	// verdict are always emitted; this only controls the message content, which
	// carries the charter chain and the agent's tool arguments. Set false to keep
	// that content out of the external telemetry backend.
	CaptureContent *bool `toml:"capture_content"`
}

// OTLPExporterConfig is one OTLP/HTTP trace destination. The endpoint's scheme
// decides transport security (http → plaintext, https → TLS).
type OTLPExporterConfig struct {
	// Name labels the exporter in logs and error messages only, e.g. "langfuse"
	// or "datadog".
	Name     string `toml:"name"`
	Endpoint string `toml:"endpoint"`
	// Headers are sent verbatim on every export, e.g. a Datadog "DD-API-KEY".
	Headers map[string]string `toml:"headers"`
	// PublicKey/SecretKey are a convenience for backends that authenticate with a
	// Basic-auth key pair (Langfuse): when both are set, Atryum sends
	// Authorization: Basic base64(public_key:secret_key). The key pair selects the
	// Langfuse project, so a different pair per deployment routes per environment.
	// An explicit Authorization header in Headers wins over these.
	PublicKey string `toml:"public_key"`
	SecretKey string `toml:"secret_key"`
}

// PlansConfig bounds how long an approved plan keeps granting its pass.
// MaxTTLSeconds is the deployment's hard ceiling: agent-requested TTLs and
// human per-plan overrides are both clamped to it. DefaultTTLSeconds applies
// when a submitted plan omits ttl_seconds. Zero means "use the built-in
// value" (default 3600, max 86400); negative values are rejected at startup.
type PlansConfig struct {
	DefaultTTLSeconds int `toml:"default_ttl_seconds"`
	MaxTTLSeconds     int `toml:"max_ttl_seconds"`
}

// normalize fills unset TTL bounds and rejects contradictory ones. When only
// max_ttl_seconds is set and it is lower than the built-in default, the
// default follows it down rather than erroring on a value the operator never
// wrote.
func (c *PlansConfig) normalize() error {
	if c.MaxTTLSeconds < 0 || c.DefaultTTLSeconds < 0 {
		return fmt.Errorf("plans: default_ttl_seconds and max_ttl_seconds must not be negative")
	}
	if c.MaxTTLSeconds == 0 {
		c.MaxTTLSeconds = 86400
	}
	if c.DefaultTTLSeconds == 0 {
		c.DefaultTTLSeconds = min(3600, c.MaxTTLSeconds)
	}
	if c.DefaultTTLSeconds > c.MaxTTLSeconds {
		return fmt.Errorf("plans: default_ttl_seconds (%d) exceeds max_ttl_seconds (%d)", c.DefaultTTLSeconds, c.MaxTTLSeconds)
	}
	return nil
}

// ManagedAgentsConfig configures one outbound connection to Anthropic's Claude
// Managed Agents "events and streaming" API. When APIKey is empty the entry is
// skipped. Name distinguishes entries when more than one is configured and is
// used by the session-registration API to target a specific account. Workspace
// is required whenever APIKey is set; it labels the Anthropic workspace this
// account belongs to for UI display and Atryum ownership metadata. Anthropic API
// keys are already scoped by Anthropic, so this value does not retarget a key to
// a different workspace.
type ManagedAgentsConfig struct {
	Name                    string `toml:"name"`
	Workspace               string `toml:"workspace"`
	BaseURL                 string `toml:"base_url"`
	APIKey                  string `toml:"api_key"`
	PollIntervalMillis      int    `toml:"poll_interval_millis"`
	ReconnectBackoffSeconds int    `toml:"reconnect_backoff_seconds"`
	RecentChatMessagesLimit int    `toml:"recent_chat_messages_limit"`
	ClientName              string `toml:"client_name"`
	ClientVersion           string `toml:"client_version"`
}

// applyManagedAgentsEnv lets ANTHROPIC_API_KEY / ATRYUM_MANAGED_AGENTS_API_KEY
// configure the bridge without TOML in the common single-account case. The env
// key is applied only when exactly zero or one entries are configured: with one
// entry it fills an empty api_key; with none it creates a default entry. When
// multiple entries are configured each must set its own api_key in TOML.
func (c *Config) applyManagedAgentsEnv() {
	envKey := os.Getenv("ATRYUM_MANAGED_AGENTS_API_KEY")
	if envKey == "" {
		envKey = os.Getenv("ANTHROPIC_API_KEY")
	}
	if envKey == "" {
		return
	}
	envWorkspace := os.Getenv("ATRYUM_MANAGED_AGENTS_WORKSPACE")
	switch len(c.ManagedAgents) {
	case 0:
		c.ManagedAgents = []ManagedAgentsConfig{{APIKey: envKey, Workspace: envWorkspace}}
	case 1:
		if c.ManagedAgents[0].APIKey == "" {
			c.ManagedAgents[0].APIKey = envKey
		}
		if c.ManagedAgents[0].Workspace == "" {
			c.ManagedAgents[0].Workspace = envWorkspace
		}
	}
}

// BackendConfig configures Atryum's startup connection check to the ValidMind
// backend. Environment variables override TOML when set.
type BackendConfig struct {
	BaseURL               string `toml:"base_url"`
	MachineKey            string `toml:"machine_key"`
	MachineSecret         string `toml:"machine_secret"`
	APIKey                string `toml:"api_key"`
	APISecret             string `toml:"api_secret"`
	ConnectionTimeoutSecs int    `toml:"connection_timeout_seconds"`
	// EvaluateTimeoutSecs is the HTTP timeout for /evaluate calls, which invoke
	// an LLM and can take much longer than a normal API round-trip. Defaults to
	// 120 seconds when unset or zero.
	EvaluateTimeoutSecs int `toml:"evaluate_timeout_seconds"`
}

// AuthDebugConfig contains local-only auth debugging switches.
type AuthDebugConfig struct {
	SkipVerify bool `toml:"skip_verify"`
}

// PolicyConfig selects the active approval policy provider at startup.
// Valid provider values: "always_approve", "manual_approval", "always_deny".
type PolicyConfig struct {
	Provider string `toml:"provider"`
}

type ServerConfig struct {
	ListenAddr     string `toml:"listen_addr"`
	PublicBaseURL  string `toml:"public_base_url"`
	AtryumInstance string `toml:"atryum_instance"`
	DatabasePath   string `toml:"database_path"`
	DatabaseURL    string `toml:"database_url"`
	LogLevel       string `toml:"log_level"`
	// DatabaseListen (default true) keeps a PostgreSQL LISTEN connection to
	// wake held calls; set false behind a transaction-mode pooler such as
	// PgBouncer, which never delivers notifications.
	DatabaseListen *bool `toml:"database_listen"`
	// DatabasePool sizes the PostgreSQL connection pool; unset fields take
	// store.DefaultDBPool.
	DatabasePool DatabasePoolConfig `toml:"database_pool"`
	// OperatorAPIOpen leaves the UI and the review/operator APIs open to
	// anyone who can reach the port when no [[auth]] block is admin-enabled.
	// Off by default: those surfaces then require the operator token.
	OperatorAPIOpen bool `toml:"operator_api_open"`
	// AllowUnauthenticatedAgents lets the agent routes run with no agent
	// authentication (no enabled [[auth]] issuer, or auth_debug.skip_verify)
	// while listen_addr is reachable beyond loopback. Without it Atryum
	// refuses to start that way, since every caller could then act as any
	// agent. ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS overrides it.
	AllowUnauthenticatedAgents bool `toml:"allow_unauthenticated_agents"`
	// OperatorToken is the operator token used when no [[auth]] block is
	// admin-enabled. When empty, Atryum generates one on first start and
	// keeps it in OperatorTokenFile.
	OperatorToken string `toml:"operator_token"`
	// OperatorTokenFile is where a generated operator token is kept (mode
	// 0600). Defaults to atryum-operator-token beside the SQLite database,
	// or in the working directory when database_url is set.
	OperatorTokenFile string `toml:"operator_token_file"`
	// EncryptionKey turns on encryption at rest for stored upstream
	// credentials (auth tokens, env and header values, OAuth secrets and
	// tokens): 32 bytes, base64 or hex (`openssl rand -base64 32`). Prefer
	// ATRYUM_ENCRYPTION_KEY, which overrides this. When neither is set,
	// credentials are stored in plain text.
	EncryptionKey string `toml:"encryption_key"`
	// TrustedLoginHosts are login (OAuth authorization server) hosts that
	// OAuth discovery, client registration and token requests may reach
	// besides an upstream's own host, for an internal MCP server whose login
	// server is on another internal host. Each entry is
	// "<mcp server host>=<login host>": the login host is trusted only for
	// that MCP server, by name on any port, never on the cloud metadata
	// address. ATRYUM_TRUSTED_LOGIN_HOSTS (comma-separated) overrides it.
	TrustedLoginHosts []string `toml:"trusted_login_hosts"`
	// TrustedProxies are the reverse proxies and load balancers in front of
	// Atryum, as CIDRs or addresses. A request whose peer address is in the
	// list has its X-Forwarded-Proto and X-Forwarded-Host believed when
	// Atryum builds an absolute URL and public_base_url is unset; from any
	// other address they are ignored. Empty (the default) trusts none.
	// ATRYUM_TRUSTED_PROXIES (comma-separated) overrides it.
	TrustedProxies []string `toml:"trusted_proxies"`
	// MaxRequestBodyBytes is the largest request body Atryum reads, on any
	// route; a larger one is refused with 413. It is also the limit of the
	// agent routes (/mcp/, /api/v1/invocations, /api/v1/external/invocations),
	// whose bodies carry tool arguments and results. Zero or less means the
	// default, 10 MiB. ATRYUM_MAX_REQUEST_BODY_BYTES overrides it.
	MaxRequestBodyBytes int64 `toml:"max_request_body_bytes"`
	// MaxAPIRequestBodyBytes is the smaller limit of the operator, review and
	// agent-management API (rules, servers, agents, settings, plans,
	// sessions). Zero or less means the default, 1 MiB; it never exceeds
	// MaxRequestBodyBytes. ATRYUM_MAX_API_REQUEST_BODY_BYTES overrides it.
	MaxAPIRequestBodyBytes int64 `toml:"max_api_request_body_bytes"`
}

type DatabasePoolConfig struct {
	MaxOpenConns           int `toml:"max_open_conns"`
	MaxIdleConns           int `toml:"max_idle_conns"`
	ConnMaxIdleTimeSeconds int `toml:"conn_max_idle_time_seconds"`
	ConnMaxLifetimeSeconds int `toml:"conn_max_lifetime_seconds"`
}

type DefaultsConfig struct {
	RequestTimeoutSeconds int `toml:"request_timeout_seconds"`
}

type UpstreamConfig struct {
	Name           string            `toml:"name"`
	Mode           string            `toml:"mode"`
	BaseURL        string            `toml:"base_url"`
	TimeoutSeconds int               `toml:"timeout_seconds"`
	Enabled        bool              `toml:"enabled"`
	AuthToken      string            `toml:"auth_token"`
	Command        string            `toml:"command"`
	Args           []string          `toml:"args"`
	Env            map[string]string `toml:"env"`
	// Optional pre-shared OAuth credentials. Only consulted on the
	// bootstrap path (empty DB) — once a row exists in mcp_servers these
	// are ignored and the admin form / DCR take over. Use for ASes that
	// don't support Dynamic Client Registration (Slack, GitHub OAuth
	// Apps, etc.) where the admin has registered a client out-of-band.
	OAuthClientID     string `toml:"oauth_client_id"`
	OAuthClientSecret string `toml:"oauth_client_secret"`
	OAuthAuthorizeURL string `toml:"oauth_authorize_url"`
	OAuthTokenURL     string `toml:"oauth_token_url"`
	OAuthScopes       string `toml:"oauth_scopes"`
}

func Load(path string) (Config, error) {
	cfg := Config{
		Server: ServerConfig{
			ListenAddr:   ":8080",
			DatabasePath: "./atryum.db",
			LogLevel:     "info",
		},
		Backend: BackendConfig{
			ConnectionTimeoutSecs: 5,
		},
		Defaults: DefaultsConfig{
			RequestTimeoutSeconds: 30,
		},
	}
	_, err := toml.DecodeFile(path, &cfg)
	if err != nil && !os.IsNotExist(err) {
		return cfg, err
	}
	cfg.Backend.ApplyEnv()
	cfg.Server.applyOperatorEnv()
	if err := cfg.Server.applyTrustedLoginHosts(); err != nil {
		return cfg, err
	}
	if err := cfg.Server.applyTrustedProxies(); err != nil {
		return cfg, err
	}
	cfg.applyManagedAgentsEnv()
	if err := cfg.Plans.normalize(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// applyTrustedLoginHosts lets ATRYUM_TRUSTED_LOGIN_HOSTS override
// trusted_login_hosts, and normalizes the list (netguard.ParseHosts).
func (c *ServerConfig) applyTrustedLoginHosts() error {
	raw, source := strings.Join(c.TrustedLoginHosts, ","), "[server] trusted_login_hosts"
	if value := strings.TrimSpace(os.Getenv("ATRYUM_TRUSTED_LOGIN_HOSTS")); value != "" {
		raw, source = value, "ATRYUM_TRUSTED_LOGIN_HOSTS"
	}
	hosts, err := netguard.ParseHosts(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	c.TrustedLoginHosts = hosts
	return nil
}

// applyTrustedProxies lets ATRYUM_TRUSTED_PROXIES override trusted_proxies,
// and checks every entry is a CIDR or an IP address.
func (c *ServerConfig) applyTrustedProxies() error {
	entries, source := c.TrustedProxies, "[server] trusted_proxies"
	if value := strings.TrimSpace(os.Getenv("ATRYUM_TRUSTED_PROXIES")); value != "" {
		entries, source = []string{value}, "ATRYUM_TRUSTED_PROXIES"
	}
	prefixes, err := publicurl.ParseTrustedProxies(entries)
	if err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	c.TrustedProxies = make([]string, len(prefixes))
	for i, p := range prefixes {
		c.TrustedProxies[i] = p.String()
	}
	return nil
}

// applyOperatorEnv lets ATRYUM_ENCRYPTION_KEY, ATRYUM_OPERATOR_TOKEN,
// ATRYUM_OPERATOR_API_OPEN, ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS and the
// ATRYUM_MAX_*_BODY_BYTES limits override the TOML values.
func (c *ServerConfig) applyOperatorEnv() {
	if value := strings.TrimSpace(os.Getenv("ATRYUM_ENCRYPTION_KEY")); value != "" {
		c.EncryptionKey = value
	}
	if value := strings.TrimSpace(os.Getenv("ATRYUM_OPERATOR_TOKEN")); value != "" {
		c.OperatorToken = value
	}
	if value := strings.TrimSpace(os.Getenv("ATRYUM_OPERATOR_API_OPEN")); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil {
			c.OperatorAPIOpen = parsed
		}
	}
	if value := strings.TrimSpace(os.Getenv("ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS")); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil {
			c.AllowUnauthenticatedAgents = parsed
		} else {
			log.Printf("WARNING: ignoring ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS=%q: not true or false", value)
		}
	}
	if value := strings.TrimSpace(os.Getenv("ATRYUM_MAX_REQUEST_BODY_BYTES")); value != "" {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			c.MaxRequestBodyBytes = parsed
		} else {
			log.Printf("WARNING: ignoring ATRYUM_MAX_REQUEST_BODY_BYTES=%q: not a whole number of bytes", value)
		}
	}
	if value := strings.TrimSpace(os.Getenv("ATRYUM_MAX_API_REQUEST_BODY_BYTES")); value != "" {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			c.MaxAPIRequestBodyBytes = parsed
		} else {
			log.Printf("WARNING: ignoring ATRYUM_MAX_API_REQUEST_BODY_BYTES=%q: not a whole number of bytes", value)
		}
	}
}

func (c *BackendConfig) ApplyEnv() {
	if value := os.Getenv("VM_BASE_URL"); value != "" {
		c.BaseURL = value
	}
	if value := os.Getenv("VM_MACHINE_KEY"); value != "" {
		c.MachineKey = value
	}
	if value := os.Getenv("VM_MACHINE_SECRET"); value != "" {
		c.MachineSecret = value
	}
	if value := os.Getenv("VM_API_KEY"); value != "" {
		c.APIKey = value
	}
	if value := os.Getenv("VM_API_SECRET"); value != "" {
		c.APISecret = value
	}
	if value := os.Getenv("VM_CONNECTION_TIMEOUT_SECONDS"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			c.ConnectionTimeoutSecs = parsed
		}
	}
	if c.ConnectionTimeoutSecs <= 0 {
		c.ConnectionTimeoutSecs = 5
	}
	if value := os.Getenv("VM_EVALUATE_TIMEOUT_SECONDS"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			c.EvaluateTimeoutSecs = parsed
		}
	}
	if c.EvaluateTimeoutSecs <= 0 {
		c.EvaluateTimeoutSecs = 120
	}
}
