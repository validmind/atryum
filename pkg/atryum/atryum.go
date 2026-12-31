// Package atryum exposes the atryum CLI and server as an importable library
// so downstream programs can build extended binaries: a thin main calls Main
// with Options (extra routes, embedded notices) instead of patching sources.
// The stock binary in cmd/atryum is exactly such a program.
package atryum

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/validmind/atryum/internal/api"
	"github.com/validmind/atryum/internal/auth"
	backendclient "github.com/validmind/atryum/internal/backend"
	"github.com/validmind/atryum/internal/config"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/invocation/policy"
	"github.com/validmind/atryum/internal/managedagents"
	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/netguard"
	"github.com/validmind/atryum/internal/publicurl"
	"github.com/validmind/atryum/internal/secrets"
	"github.com/validmind/atryum/internal/store"
	"github.com/validmind/atryum/internal/telemetry"
	"github.com/validmind/atryum/pkg/authz"
	"github.com/validmind/atryum/pkg/tenant"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Main dispatches os.Args to the run/setup/hooks/licenses commands and
// terminates the process on error. It is the entire body of the stock
// atryum binary; embedding programs call it from their own main.
func Main(opts ...Option) {
	o := buildOptions(opts)

	if len(os.Args) <= 1 || os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help" {
		fmt.Println(globalUsage())
		return
	}

	var err error
	switch os.Args[1] {
	case "run":
		if err := runServer(os.Args[2:], o); err != nil {
			exitWithError(err.Error())
		}
		return
	case "setup":
		err = runSetup(os.Args[2:])
	case "hooks":
		err = runHooks(os.Args[2:])
	case "login":
		err = runLogin(os.Args[2:], stdIO())
	case "logout":
		err = runLogout(os.Args[2:], stdIO())
	case "whoami":
		err = runWhoami(os.Args[2:], stdIO())
	case "agent":
		err = runAgent(os.Args[2:], stdIO())
	case "licenses":
		err = runLicenses(o)
	case "version", "--version", "-v":
		fmt.Println(versionString())
	default:
		err = fmt.Errorf("unknown command %q\n%s", os.Args[1], globalUsage())
	}
	if err != nil {
		log.Fatal(err)
	}
}

// checkAgentAuth is WithRequireAgentAuth's startup check.
func checkAgentAuth(cfg config.Config, issuerResolver bool) error {
	if cfg.AuthDebug.SkipVerify || truthyEnv("ATRYUM_AUTH_DEBUG_SKIP_VERIFY") {
		return errors.New("agent auth is required: auth_debug.skip_verify and ATRYUM_AUTH_DEBUG_SKIP_VERIFY are not allowed")
	}
	enabled := issuerResolver
	for _, a := range cfg.Auth {
		if !a.Enabled {
			continue
		}
		enabled = true
		// Keys fetched over plain HTTP could be swapped in transit, letting
		// anyone mint agent tokens. Loopback is allowed for local development.
		for _, u := range []string{a.Issuer, a.JWKSURL} {
			if u != "" && !secureOrLoopback(u) {
				return fmt.Errorf("agent auth is required: %q must be an https URL (plain http only on loopback)", u)
			}
		}
	}
	if !enabled {
		return errors.New("agent auth is required: configure at least one [[auth]] issuer with enabled = true")
	}
	return nil
}

// checkUnauthenticatedAgents refuses to start when the agent routes would
// take any caller's word for which agent it is (no agent authentication) and
// listen_addr is reachable beyond loopback, unless the operator opted in. It
// runs at startup because everything it needs is known then: agent API keys
// don't change the answer, since without an issuer a request that carries no
// key is still served anonymously.
func checkUnauthenticatedAgents(cfg config.Config, o options) error {
	if o.requireAgentAuth {
		// Every agent request then needs a verified identity (checkAgentAuth).
		return nil
	}
	skipVerify := cfg.AuthDebug.SkipVerify || truthyEnv("ATRYUM_AUTH_DEBUG_SKIP_VERIFY")
	issuer := o.issuerResolver != nil
	for _, a := range cfg.Auth {
		issuer = issuer || a.Enabled
	}
	if issuer && !skipVerify {
		return nil
	}
	why := "no [[auth]] issuer is enabled"
	if skipVerify {
		why = "auth_debug.skip_verify (or ATRYUM_AUTH_DEBUG_SKIP_VERIFY) turns agent authentication off"
	}
	addr := cfg.Server.ListenAddr
	switch {
	case loopbackOnly(addr):
		log.Printf("agent routes are unauthenticated (%s); listening on loopback only (%s)", why, addr)
		return nil
	case cfg.Server.AllowUnauthenticatedAgents || o.allowUnauthAgents:
		log.Printf("WARNING: allow_unauthenticated_agents is set and %s: anyone who can reach %s can call the agent routes as any agent", why, addr)
		return nil
	}
	return fmt.Errorf("refusing to start: %s, so anyone who can reach listen_addr %q could call the agent routes (/mcp/, /api/v1/invocations, /api/v1/agent/rules, /api/v1/external/*) as any agent. "+
		"Configure an [[auth]] issuer, listen on loopback only (listen_addr = \"127.0.0.1:8080\"), "+
		"or accept this by setting [server] allow_unauthenticated_agents = true (or ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS=true)", why, addr)
}

// loopbackOnly reports whether a listen address accepts connections from
// this host only: a loopback IP (127.0.0.0/8, ::1) or the name localhost.
// An empty host listens on every interface.
func loopbackOnly(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// agentValidator builds the token validator from [[auth]] and, when set, the
// issuer resolver, whose issuers must be https (secureIssuers) and whose
// keys are fetched under the upstreams' address rule (upstreamRule).
func agentValidator(cfg config.Config, o options) (*auth.Validator, error) {
	v, err := auth.NewValidator(cfg.Auth, nil)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	if o.issuerResolver != nil {
		v = v.WithIssuerResolver(secureIssuers(o.issuerResolver)).WithResolvedIssuerNetwork(o.upstreamRule())
	}
	return v, nil
}

// secureIssuers refuses a resolved issuer whose keys would come over plain
// http, as checkAgentAuth does for [[auth]].
func secureIssuers(f IssuerResolver) IssuerResolver {
	return func(ctx context.Context, issuer string) (AuthConfig, bool, error) {
		c, ok, err := f(ctx, issuer)
		if err != nil || !ok {
			return AuthConfig{}, false, err
		}
		for _, u := range []string{c.Issuer, c.JWKSURL} {
			if u = strings.TrimSpace(u); u != "" && !secureOrLoopback(u) {
				return AuthConfig{}, false, fmt.Errorf("%q must be an https URL (plain http only on loopback)", u)
			}
		}
		return c, true, nil
	}
}

func secureOrLoopback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	if u.Hostname() == "localhost" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}

// Migrate applies atryum's migrations, then every WithMigrations set, to the
// database at databaseURL without starting the server. Embedding programs use
// it for a separate migrate step (for example a pre-upgrade job).
func Migrate(databaseURL string, opts ...Option) error {
	db, dialect, err := store.OpenDatabase(databaseURL, "")
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	return migrate(db, dialect, buildOptions(opts))
}

func migrate(db *sql.DB, dialect store.Dialect, o options) error {
	if err := store.InitDBWithDialect(db, dialect); err != nil {
		return fmt.Errorf("init db: %w", err)
	}
	for _, em := range o.extensionMigrations {
		if err := store.RunExtensionMigrationsWithDialect(db, dialect, em.namespace, em.definitions); err != nil {
			return fmt.Errorf("apply extension migrations: %w", err)
		}
	}
	return nil
}

// resolveInstanceIdentity returns atryum's stable per-deployment identity: the
// configured atryum_instance, falling back to public_base_url. It is the shared
// source for the managed-agents ownership tag and the OTEL deployment.environment
// attribute, so both name the same deployment.
func resolveInstanceIdentity(s config.ServerConfig) string {
	if s.AtryumInstance != "" {
		return s.AtryumInstance
	}
	return s.PublicBaseURL
}

func runServer(args []string, o options) error {
	if hasHelpArg(args) {
		fmt.Println(runUsage())
		return nil
	}

	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", "", "path to TOML config")
	initServers := fs.Bool("init-servers", false, "test all enabled MCP servers on startup")
	if err := fs.Parse(args); err != nil {
		return errors.New(runUsage())
	}
	if len(fs.Args()) > 0 {
		return fmt.Errorf("unexpected arguments: %v\n%s", fs.Args(), runUsage())
	}
	// Route every log record through the slog handler before anything else is
	// logged, so a value with CR/LF can't start a line of its own. The level
	// from the config replaces this once it is loaded.
	if err := configureLogging(os.Stderr, "info"); err != nil {
		return err
	}

	resolvedConfigPath, err := resolveStartupConfigPath(*configPath)
	if err != nil {
		return fmt.Errorf("resolve config path: %w", err)
	}

	cfg, err := config.Load(resolvedConfigPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if o.databaseURL != "" {
		cfg.Server.DatabaseURL = o.databaseURL
	}
	trustedProxies, err := publicurl.ParseTrustedProxies(append(append([]string(nil), cfg.Server.TrustedProxies...), o.trustedProxies...))
	if err != nil {
		return fmt.Errorf("trusted proxies: %w", err)
	}
	if o.requireAgentAuth {
		if err := checkAgentAuth(cfg, o.issuerResolver != nil); err != nil {
			return err
		}
	}
	if err := checkUnauthenticatedAgents(cfg, o); err != nil {
		return err
	}
	if err := configureLogging(os.Stderr, cfg.Server.LogLevel); err != nil {
		return err
	}
	// OAuth discovery, registration and token requests also trust these
	// login hosts, each for the MCP server it is listed under (netguard).
	netguard.SetTrustedLoginHosts(cfg.Server.TrustedLoginHosts)
	if len(cfg.Server.TrustedLoginHosts) > 0 {
		log.Printf("oauth: trusted login hosts (mcp server=login host): %s", strconv.Quote(strings.Join(cfg.Server.TrustedLoginHosts, ", ")))
	}
	backendClient, err := backendclient.NewClient(cfg.Backend)
	if err != nil {
		return fmt.Errorf("backend config: %w", err)
	}
	if backendClient != nil {
		resp, err := backendClient.CheckConnection(context.Background())
		if err != nil {
			return fmt.Errorf("backend connection check: %w", err)
		}
		if backendClient.AuthMode() == "api_key" {
			log.Printf("backend connection verified with API credentials for org=%s (%s)", resp.OrgCUID, resp.OrgName)
		} else {
			log.Printf("backend connection verified for service=%s machine_user_cuid=%s", resp.ServiceName, resp.MachineUserCUID)
		}
	} else {
		log.Printf("backend connection check skipped (backend.base_url not configured)")
	}

	// OpenTelemetry: deployment.environment reuses atryum's existing instance
	// identity — atryum_instance, falling back to public_base_url (the same
	// identity the managed-agents bridge uses). An explicit [otel].environment
	// overrides it. Install the tracer provider; no-op when [otel].enabled=false.
	environment := resolveInstanceIdentity(cfg.Server)
	if cfg.OTEL.Environment != "" {
		environment = cfg.OTEL.Environment
	}
	if environment == "" {
		environment = "unknown"
	}
	shutdownOtel, err := telemetry.Setup(context.Background(), cfg.OTEL, environment)
	if err != nil {
		return fmt.Errorf("telemetry setup: %w", err)
	}
	defer func() { _ = shutdownOtel(context.Background()) }()
	if cfg.OTEL.Enabled {
		log.Printf("otel tracing enabled: environment=%q exporters=%d", environment, len(cfg.OTEL.Exporters))
	}
	invocation.SetContentCapture(cfg.OTEL.CaptureContent == nil || *cfg.OTEL.CaptureContent)

	db, dialect, err := store.OpenDatabase(cfg.Server.DatabaseURL, cfg.Server.DatabasePath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	if dialect == store.DialectPostgres {
		p := cfg.Server.DatabasePool
		store.ConfigurePool(db, store.DBPool{
			MaxOpenConns:    p.MaxOpenConns,
			MaxIdleConns:    p.MaxIdleConns,
			ConnMaxIdleTime: time.Duration(p.ConnMaxIdleTimeSeconds) * time.Second,
			ConnMaxLifetime: time.Duration(p.ConnMaxLifetimeSeconds) * time.Second,
		}.Over(o.dbPool))
	}

	secretCipher, err := secrets.New(cfg.Server.EncryptionKey)
	if err != nil {
		return fmt.Errorf("encryption key: %w", err)
	}
	store.SetSecretCipher(secretCipher)
	if secretCipher == nil {
		slog.Warn("stored upstream credentials are not encrypted; set ATRYUM_ENCRYPTION_KEY (openssl rand -base64 32) to encrypt them at rest")
	}

	if err := migrate(db, dialect, o); err != nil {
		return err
	}
	if o.requestTenant != nil {
		if dialect != store.DialectPostgres {
			// Only PostgreSQL's row-level security keeps tenants apart.
			return fmt.Errorf("WithRequestTenant needs PostgreSQL: SQLite holds one tenant")
		}
		if err := store.CheckRowSecurityBinds(context.Background(), db); err != nil {
			return fmt.Errorf("WithRequestTenant: %w", err)
		}
		store.RequireTenant() // see WithRequestTenant
	}
	// Startup work acts for the default tenant, by name: with RequireTenant
	// on, a context that names none can't query.
	defaultCtx := tenant.With(context.Background(), tenant.Default)
	for _, hook := range o.databaseHooks {
		hook(db, dialect == store.DialectPostgres)
	}

	invRepo := store.NewInvocationRepoWithDialect(db, dialect)
	eventRepo := store.NewEventRepoWithDialect(db, dialect)
	serverRepo := store.NewServerRepoWithDialect(db, dialect)
	oauthRepo := store.NewOAuthRepoWithDialect(db, dialect)
	rulesRepo := store.NewRulesRepoWithDialect(db, dialect)
	agentsRepo := store.NewAgentsRepoWithDialect(db, dialect)
	managedAgentBindingRepo := store.NewManagedAgentBindingRepoWithDialect(db, dialect)
	agentSyncSettingsRepo := store.NewAgentSyncSettingsRepoWithDialect(db, dialect)
	llmConfigsRepo := store.NewLLMConfigsRepoWithDialect(db, dialect)
	plansRepo := store.NewPlansRepoWithDialect(db, dialect)
	planEventsRepo := store.NewPlanEventsRepoWithDialect(db, dialect)
	usersRepo := store.NewUsersRepoWithDialect(db, dialect)
	agentMembersRepo := store.NewAgentMembersRepoWithDialect(db, dialect)
	apiKeysRepo := store.NewAPIKeysRepoWithDialect(db, dialect)

	// syncAgents is the shared sync function used both at startup and via the
	// operator API POST /api/v1/agents/sync endpoint.
	// org_cuid and agent_record_type_slug are read exclusively from the DB
	// (configured via the Settings UI).
	syncAgents := func(ctx context.Context) error {
		if backendClient == nil {
			return fmt.Errorf("backend not configured")
		}
		settings, _ := agentSyncSettingsRepo.Get(ctx)
		if settings.OrgCUID == "" || settings.AgentRecordTypeSlug == "" {
			return fmt.Errorf("agent sync requires org_cuid and agent_record_type_slug — configure them in the Settings UI")
		}
		agentsResp, err := backendClient.FetchAgents(ctx, settings.OrgCUID, settings.AgentRecordTypeSlug)
		if err != nil {
			return fmt.Errorf("fetch agents: %w", err)
		}
		log.Printf("agent sync: fetched %d agent(s) for org=%s (%s) record_type=%s", agentsResp.Total, agentsResp.OrgCUID, agentsResp.OrgName, settings.AgentRecordTypeSlug)
		syncedAt := time.Now().UTC()
		charterKey := settings.CharterFieldKey
		activeCUIDs := make([]string, 0, len(agentsResp.Results))
		for _, a := range agentsResp.Results {
			description, _ := a.CustomFields["description"].(string)
			// Pull the charter from the configured custom field. Tolerate both a
			// flat custom_fields map and one nested under "model".
			charter := ""
			if charterKey != "" {
				if v, ok := a.CustomFields[charterKey].(string); ok {
					charter = v
				} else if model, ok := a.CustomFields["model"].(map[string]any); ok {
					charter, _ = model[charterKey].(string)
				}
			}
			log.Printf("  agent cuid=%s name=%q description=%q charter_key=%q charter_len=%d", a.CUID, a.Name, description, charterKey, len(charter))
			if upsertErr := agentsRepo.Upsert(ctx, store.AgentRecord{
				ID:                 uuid.NewString(),
				VMOrganizationCUID: agentsResp.OrgCUID,
				VMOrganizationName: agentsResp.OrgName,
				VMCUID:             a.CUID,
				VMName:             a.Name,
				VMDescription:      description,
				Charter:            charter,
				Enabled:            true,
				SyncedAt:           syncedAt,
			}); upsertErr != nil {
				log.Printf("  agent sync upsert failed for cuid=%s: %v", a.CUID, upsertErr)
			} else {
				activeCUIDs = append(activeCUIDs, a.CUID)
			}
		}
		// Prune agents that are no longer present in ValidMind (archived or deleted).
		// Agents with managed agent bindings are never pruned: deleting them would
		// cascade-delete their binding configuration (ON DELETE CASCADE FK).
		boundCUIDs, err := agentsRepo.ListVMCUIDsWithBindings(ctx)
		if err != nil {
			log.Printf("agent sync: could not list agents with bindings, skipping stale prune: %v", err)
		} else {
			keepCUIDs := append(activeCUIDs, boundCUIDs...)
			if err := agentsRepo.DeleteSyncedStaleForOrg(ctx, agentsResp.OrgCUID, keepCUIDs); err != nil {
				log.Printf("agent sync: failed to prune stale agents for org=%s: %v", agentsResp.OrgCUID, err)
			}
		}
		return nil
	}

	// Attempt startup sync when DB settings are already configured.
	{
		startupSettings, _ := agentSyncSettingsRepo.Get(defaultCtx)
		if backendClient != nil && startupSettings.OrgCUID != "" && startupSettings.AgentRecordTypeSlug != "" {
			if err := syncAgents(defaultCtx); err != nil {
				log.Printf("agent sync failed: %v", err)
			}
		}
	}
	if err := mcp.CheckConfiguredUpstreams(cfg); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	client := o.upstreamClient()
	resolver := mcp.NewResolver(serverRepo, cfg).WithCredentials(store.NewRefreshingOAuthCredentialStore(oauthRepo, client))
	if o.upstreamCredentials != nil {
		resolver = resolver.WithCredentialProvider(upstreamCredentialProvider(o.upstreamCredentials))
	}
	if err := resolver.BootstrapIfEmpty(defaultCtx); err != nil {
		return fmt.Errorf("bootstrap servers: %w", err)
	}

	manualApproval := policy.ManualApprovalProvider{}
	policyRegistry := policy.NewRegistry(
		policy.AlwaysApproveProvider{},
		manualApproval,
		policy.AlwaysDenyProvider{},
	)
	providerID := cfg.Policy.Provider
	if providerID == "" {
		providerID = "manual_approval"
	}
	if err := policyRegistry.SetActive(providerID); err != nil {
		return fmt.Errorf("policy provider: %w", err)
	}
	log.Printf("policy provider: %s", policyRegistry.Active().DisplayName())

	// Wrap store and backend client in thin adapters that satisfy the
	// invocation package interfaces without creating import cycles.
	var invAgents invocation.AgentLookup
	if agentsRepo != nil {
		invAgents = &agentsLookupAdapter{repo: agentsRepo, managedBindings: managedAgentBindingRepo}
	}

	// Build the evaluator: always create a local evaluator backed by llmConfigsRepo.
	// When a ValidMind backend is configured, wrap both in a dispatchingEvaluator.
	localEvaluator := invocation.NewLocalEvaluatorClient(&llmConfigsLookupAdapter{repo: llmConfigsRepo})
	var invEvaluator invocation.EvaluatorClient
	if backendClient != nil {
		invEvaluator = &invocation.DispatchingEvaluator{
			VM:    &evaluatorAdapter{client: backendClient},
			Local: localEvaluator,
		}
	} else {
		invEvaluator = localEvaluator
	}

	service := invocation.NewService(invRepo, eventRepo, resolver, client, policyRegistry, time.Duration(cfg.Defaults.RequestTimeoutSeconds)*time.Second, rulesRepo, invAgents, invEvaluator, &syncSettingsAdapter{repo: agentSyncSettingsRepo})
	service.SetPlanStore(plansRepo, planEventsRepo, localEvaluator, planStatusPollOrigins(cfg.Server))
	service.SetPlanTTLBounds(cfg.Plans.DefaultTTLSeconds, cfg.Plans.MaxTTLSeconds)
	if backendClient != nil {
		service.SetInvocationSummarizer(&summaryAdapter{client: backendClient})
	}
	service.SetSessionStore(store.NewExternalSessionRepoWithDialect(db, dialect))
	service.SetTx(func(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
		return store.InTx(ctx, db, fn)
	})
	if dialect == store.DialectPostgres && (cfg.Server.DatabaseListen == nil || *cfg.Server.DatabaseListen) {
		listenCtx, stopListening := context.WithCancel(context.Background())
		defer stopListening()
		service.SetDecisionWaker(store.ListenForDecisions(listenCtx, cfg.Server.DatabaseURL))
	}
	if o.decider != nil {
		service.SetDecider(o.decider)
	}
	if o.eventHook != nil {
		service.SetEventHook(o.eventHook)
	}
	for _, receive := range o.resolveHooks {
		receive(func(ctx context.Context, tx *sql.Tx, invocationID string, approve bool, actor, reason string) error {
			if tx != nil {
				ctx = store.WithTx(ctx, tx)
			}
			return service.ResolvePending(ctx, invocationID, approve, actor, reason)
		})
	}
	serverOperator := api.NewServerOperatorService(serverRepo, oauthRepo, client, 5*time.Second, cfg.Server.PublicBaseURL)
	if *initServers {
		if err := initEnabledServerStatuses(defaultCtx, serverRepo, serverOperator); err != nil {
			return fmt.Errorf("init servers: %w", err)
		}
	}
	// Only wire up the sync function when a backend client is available; passing
	// nil causes the handler to skip the post-save sync trigger entirely.
	var syncAgentsFn func(ctx context.Context) error
	if backendClient != nil {
		syncAgentsFn = syncAgents
	}
	handler := api.NewHandler(service, serverOperator, policyRegistry, rulesRepo, agentsRepo, agentSyncSettingsRepo, llmConfigsRepo, syncAgentsFn, backendClient, localEvaluator)
	handler.SetManagedAgentBindings(managedAgentBindingRepo)
	warnIdentityConflicts(defaultCtx, agentsRepo, managedAgentBindingRepo)
	handler.SetIdentityStores(usersRepo, agentMembersRepo, apiKeysRepo)
	if o.requestTenant != nil {
		handler.SetRequestTenant(o.requestTenant)
	}
	if o.agentMiddleware != nil {
		handler.SetAgentMiddleware(o.agentMiddleware)
	}
	if o.agentAPIKeysEnabled() {
		handler.SetAgentKeyResolver(api.NewAgentKeyResolver(apiKeysRepo, agentsRepo))
	} else {
		log.Printf("agent API keys disabled on agent routes")
	}
	var authorizer authz.Authorizer = authz.Default{Members: agentMembersRepo}
	if o.authorizer != nil {
		authorizer = o.authorizer
	}
	userProvisioner := api.NewUserProvisioner(usersRepo)
	handler.SetAuthz(authorizer, userProvisioner)
	if o.decider != nil {
		handler.UseExternalDecider()
	}
	if o.stuckReports {
		handler.EnableStuckReports()
	}
	for _, register := range o.extraRoutes {
		handler.AddExtraRoutes(register)
	}
	for _, register := range o.authenticatedRoutes {
		handler.AddAuthenticatedRoutes(register)
	}

	authValidator, err := agentValidator(cfg, o)
	if err != nil {
		return err
	}
	if authValidator != nil {
		handler.SetAuthValidator(authValidator)
		userProvisioner.WithUserInfo(auth.NewUserInfoClient(authValidator, nil))
		log.Printf("inbound auth enabled (%d issuer(s), runtime issuers %t)", len(authValidator.Configs()), o.issuerResolver != nil)
	} else {
		log.Printf("inbound auth disabled (no [[auth]] section configured)")
	}
	handler.SetAPIKeyAuth(cfg.APIKey)
	// The absolute URLs Atryum hands out are built on public_base_url, or
	// else on the request, believing X-Forwarded-* only from these proxies.
	handler.SetPublicBaseURL(cfg.Server.PublicBaseURL)
	handler.SetTrustedProxies(trustedProxies)
	logPublicURLs(cfg.Server.PublicBaseURL, trustedProxies)
	handler.SetRequestBodyLimits(cfg.Server.MaxRequestBodyBytes, cfg.Server.MaxAPIRequestBodyBytes)
	ceiling, apiLimit := handler.RequestBodyLimits()
	for _, line := range bodyLimitLogLines(ceiling, apiLimit, cfg.Server.MaxAPIRequestBodyBytes) {
		log.Print(line)
	}
	if cfg.APIKey.Enabled() {
		log.Printf("api key auth enabled for /invocations/{agent_id} and /agent_ids")
	} else {
		log.Printf("api key auth NOT configured: /invocations/{agent_id} and /agent_ids will refuse all requests")
	}
	if o.requireAgentAuth {
		handler.RequireAgentIdentity()
	}
	authDebugSkipVerify := cfg.AuthDebug.SkipVerify || truthyEnv("ATRYUM_AUTH_DEBUG_SKIP_VERIFY")
	if authDebugSkipVerify {
		handler.SetAuthDebugSkipVerify(true)
		log.Printf("WARNING: inbound auth debug skip_verify enabled; /mcp/ Authorization header is ignored entirely")
	}
	// With no admin-enabled [[auth]] block, the UI and operator API are
	// guarded by an operator token unless operator_api_open opts out. An
	// external decider mounts no operator API, so it needs no token.
	adminAuthEnabled := authValidator != nil && authValidator.AdminEnabled()
	if !adminAuthEnabled && !authDebugSkipVerify && o.decider == nil {
		if cfg.Server.OperatorAPIOpen {
			log.Printf("WARNING: operator_api_open is set: the UI and operator API are open to anyone who can reach %s", cfg.Server.ListenAddr)
		} else {
			token, source, path, err := resolveOperatorToken(cfg.Server)
			if err != nil {
				return err
			}
			handler.RequireOperatorToken(token)
			logOperatorTokenNotice(cfg.Server, token, source, path)
		}
	}

	// Optional Claude Managed Agents events bridge. Enabled only when an
	// Anthropic API key is configured (TOML or env). It watches registered
	// sessions, streams their events into the invocations table, and gates
	// blocking tool calls through the normal approval rules.
	var managedSvc *managedagents.Service
	var managedAccounts []managedagents.Account
	for _, ma := range cfg.ManagedAgents {
		if ma.APIKey == "" {
			continue
		}
		if ma.Workspace == "" {
			return fmt.Errorf("managed_agents workspace label is required for account %q; use an Anthropic API key created in that workspace", emptyDefault(ma.Name, managedagents.DefaultAccountName))
		}
		acctCfg := managedagents.Config{
			Name:                    ma.Name,
			Workspace:               ma.Workspace,
			BaseURL:                 ma.BaseURL,
			APIKey:                  ma.APIKey,
			PollInterval:            time.Duration(ma.PollIntervalMillis) * time.Millisecond,
			ReconnectBackoff:        time.Duration(ma.ReconnectBackoffSeconds) * time.Second,
			RecentChatMessagesLimit: ma.RecentChatMessagesLimit,
			ClientName:              ma.ClientName,
			ClientVersion:           ma.ClientVersion,
		}
		managedAccounts = append(managedAccounts, managedagents.Account{
			Client: managedagents.NewAnthropicHTTPClient(acctCfg),
			Config: acctCfg,
		})
	}
	if len(managedAccounts) > 0 {
		managedSessionRepo := store.NewManagedAgentSessionRepoWithDialect(db, dialect)
		managedSvc, err = managedagents.NewService(
			service, // *invocation.Service satisfies InvocationGateway
			&managedSessionStoreAdapter{repo: managedSessionRepo},
			&managedAuditAdapter{inv: invRepo, events: eventRepo},
			managedAccounts,
		)
		if err != nil {
			return fmt.Errorf("configure managed agents bridge: %w", err)
		}
		managedSvc.SetInstanceName(resolveInstanceIdentity(cfg.Server))
		managedSvc.SetBindings(&managedBindingStoreAdapter{repo: managedAgentBindingRepo})
		if o.tenants != nil {
			managedSvc.SetTenants(o.tenants)
		}
		if err := managedSvc.Start(defaultCtx); err != nil {
			return fmt.Errorf("start managed agents bridge: %w", err)
		}
		handler.SetManagedAgents(managedSvc)
		log.Printf("claude managed agents bridge enabled (%d account(s))", len(managedAccounts))
	} else {
		log.Printf("claude managed agents bridge disabled (no [[managed_agents]] entry with api_key)")
	}

	// Wrap the router so every request opens a root span (no-op when otel is
	// disabled), except health probes. Invocation and judge spans nest under it
	// via request context.
	srv := &http.Server{
		Addr:              cfg.Server.ListenAddr,
		Handler:           tracedHandler(handler.Routes()),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("atryum listening on %s", cfg.Server.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			exitWithError(fmt.Sprintf("server failed: %v", err))
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	if managedSvc != nil {
		_ = managedSvc.Close()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	return nil
}

// bodyLimitLogLines are the startup lines for the request body limits in
// effect (ceiling, api), with a warning when the configured API limit
// (configuredAPI, 0 when unset) is above the ceiling: the ceiling is applied
// first, so the configured API limit then has no effect.
func bodyLimitLogLines(ceiling, api, configuredAPI int64) []string {
	lines := []string{fmt.Sprintf("request body limits: %d bytes on every route and the agent routes, %d bytes on the operator API", ceiling, api)}
	if configuredAPI > ceiling {
		lines = append(lines, fmt.Sprintf("WARNING: max_api_request_body_bytes (%d) is above max_request_body_bytes (%d); the ceiling applies", configuredAPI, ceiling))
	}
	return lines
}

// tracedHandler opens a root span per request, except for health probes:
// Kubernetes hits them every few seconds, and a trace per hit buries the
// invocations, judge calls and operator activity in the trace backend.
// /readyz is not an atryum route; Agent Authority mounts it via WithRoutes.
func tracedHandler(h http.Handler) http.Handler {
	return otelhttp.NewHandler(h, "atryum.http", otelhttp.WithFilter(func(r *http.Request) bool {
		return r.URL.Path != "/healthz" && r.URL.Path != "/readyz"
	}))
}

// planStatusPollOrigins lists the hosts this Atryum API answers on, for the
// plan-status fast pass: the configured public base URL plus the loopback
// variants of the listen port. A status poll addressed to any other host is
// referred to the adherence judge instead of being fast-passed.
func planStatusPollOrigins(server config.ServerConfig) []string {
	var origins []string
	if server.PublicBaseURL != "" {
		origins = append(origins, server.PublicBaseURL)
	}
	if _, port, err := net.SplitHostPort(server.ListenAddr); err == nil && port != "" {
		origins = append(origins,
			"http://localhost:"+port, "http://127.0.0.1:"+port, "http://[::1]:"+port)
	}
	return origins
}

// managedSessionStoreAdapter bridges store.ManagedAgentSessionRepo →
// managedagents.SessionStore, converting between the store row and the
// managedagents registration type.
type managedSessionStoreAdapter struct {
	repo *store.ManagedAgentSessionRepo
}

func (a *managedSessionStoreAdapter) Upsert(ctx context.Context, s managedagents.SessionRegistration) error {
	return a.repo.Upsert(ctx, store.ManagedAgentSession{
		SessionID:   s.SessionID,
		Account:     s.Account,
		AgentID:     s.AgentID,
		Description: s.Description,
		LastEventID: s.LastEventID,
		CreatedAt:   s.CreatedAt,
	})
}

func (a *managedSessionStoreAdapter) Get(ctx context.Context, sessionID string) (managedagents.SessionRegistration, error) {
	row, err := a.repo.Get(ctx, sessionID)
	if err != nil {
		return managedagents.SessionRegistration{}, err
	}
	return managedSessionToReg(row), nil
}

func (a *managedSessionStoreAdapter) List(ctx context.Context) ([]managedagents.SessionRegistration, error) {
	rows, err := a.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]managedagents.SessionRegistration, 0, len(rows))
	for _, row := range rows {
		out = append(out, managedSessionToReg(row))
	}
	return out, nil
}

func (a *managedSessionStoreAdapter) Delete(ctx context.Context, sessionID string) error {
	return a.repo.Delete(ctx, sessionID)
}

func (a *managedSessionStoreAdapter) UpdateCursor(ctx context.Context, sessionID, lastEventID string) error {
	return a.repo.UpdateCursor(ctx, sessionID, lastEventID)
}

func managedSessionToReg(row store.ManagedAgentSession) managedagents.SessionRegistration {
	return managedagents.SessionRegistration{
		SessionID:   row.SessionID,
		Account:     row.Account,
		AgentID:     row.AgentID,
		Description: row.Description,
		LastEventID: row.LastEventID,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
}

type managedBindingStoreAdapter struct {
	repo *store.ManagedAgentBindingRepo
}

func (a *managedBindingStoreAdapter) List(ctx context.Context) ([]managedagents.AgentBinding, error) {
	rows, err := a.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]managedagents.AgentBinding, 0, len(rows))
	for _, row := range rows {
		out = append(out, managedagents.AgentBinding{
			AgentCUID:       row.AgentCUID,
			Account:         row.Account,
			ClaudeAgentID:   row.ClaudeAgentID,
			ClaudeAgentName: row.ClaudeAgentName,
		})
	}
	return out, nil
}

// managedAuditAdapter bridges the invocation/event repos →
// managedagents.InvocationAuditStore for the synthetic per-session audit row.
// ponytail: these session audit rows bypass WithEventHook; they record session
// lifecycle, not tool calls (those go through Submit). Route them through the
// service if an embedder needs them in its record.
type managedAuditAdapter struct {
	inv    *store.InvocationRepo
	events *store.EventRepo
}

func (a *managedAuditAdapter) Create(ctx context.Context, inv invocation.Invocation) error {
	return a.inv.Create(ctx, inv)
}

func (a *managedAuditAdapter) GetByIdempotencyKey(ctx context.Context, agentID, key string) (invocation.Invocation, error) {
	return a.inv.GetByIdempotencyKey(ctx, agentID, key)
}

func (a *managedAuditAdapter) CreateEvent(ctx context.Context, evt invocation.Event) error {
	return a.events.Create(ctx, evt)
}

func (a *managedAuditAdapter) ListEvents(ctx context.Context, invocationID string, filter invocation.EventListFilter) ([]invocation.Event, int, error) {
	return a.events.ListByInvocation(ctx, invocationID, filter)
}

func initEnabledServerStatuses(ctx context.Context, repo *store.ServerRepo, serverOperator *api.ServerOperatorService) error {
	enabled := true
	const pageSize = 100
	var offset uint64
	for {
		servers, total, err := repo.ListServers(ctx, mcp.ServerFilter{Enabled: &enabled, Offset: offset, Limit: pageSize})
		if err != nil {
			return err
		}
		if len(servers) == 0 {
			break
		}
		for _, server := range servers {
			result, err := serverOperator.Test(ctx, server.Name)
			if err != nil {
				log.Printf("startup server init failed for %s: %v", server.Name, err)
				continue
			}
			log.Printf("startup server init %s: ok=%t connection=%s auth=%s", server.Name, result.Ok, result.ConnectionStatus, result.AuthStatus)
		}
		offset += uint64(len(servers))
		if int(offset) >= total {
			break
		}
	}
	return nil
}

func resolveStartupConfigPath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}

	if _, err := os.Stat("./atryum.toml"); err == nil {
		return "./atryum.toml", nil
	} else if !os.IsNotExist(err) {
		return "", err
	}

	userCfgPath, err := defaultUserConfigPath()
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(userCfgPath); err == nil {
		return userCfgPath, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}

	return "./atryum.toml", nil
}

func defaultUserConfigPath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "atryum", "atryum.toml"), nil
}

func defaultUserDatabasePath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "atryum", "atryum.db"), nil
}

// agentsLookupAdapter bridges store.AgentsRepo → invocation.AgentLookup.
type agentsLookupAdapter struct {
	repo            *store.AgentsRepo
	managedBindings *store.ManagedAgentBindingRepo
}

// parseAgentIDs decodes the agents.agent_ids JSON array column. Malformed or
// empty input yields nil rather than an error: the column is Atryum-managed
// (never user-supplied free text at this layer), and a lookup miss here
// should widen matching to nothing extra, not fail the caller.
func parseAgentIDs(raw string) []string {
	if raw == "" {
		return nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil
	}
	return ids
}

// warnIdentityConflicts logs every identity one agent has as an alias while
// another has it bound as a Claude Managed Agent. The binding wins, so the
// alias does nothing; the API refuses new ones, and this finds those made
// before it did.
func warnIdentityConflicts(ctx context.Context, agents *store.AgentsRepo, bindings *store.ManagedAgentBindingRepo) {
	conflicts, err := store.IdentityConflicts(ctx, agents, bindings)
	if err != nil {
		slog.Warn("identity conflict check failed", "error", err)
		return
	}
	for _, c := range conflicts {
		bound := c.BindingAgent.VMName
		if bound == "" {
			bound = c.BindingAgent.ID
		}
		slog.Warn("agent ID claimed by two agents; its calls go to the agent it is bound to. Remove the alias.",
			"agent_id", c.Identity,
			"alias_of", c.AliasAgent.VMName, "alias_agent_cuid", c.AliasAgent.ID,
			"bound_to", bound, "bound_agent_cuid", c.BindingAgent.ID)
	}
}

func (a *agentsLookupAdapter) GetByAgentID(ctx context.Context, agentID string) (invocation.AgentRecord, error) {
	// Key-authenticated agents carry the agents.id itself as their identity
	// (the key row points at exactly one agent), so try the primary key
	// first.
	if rec, err := a.repo.Get(ctx, agentID); err == nil {
		return toInvocationAgentRecord(rec), nil
	}
	// A Claude Managed Agent binding comes before the legacy agent_ids alias
	// list: only an admin can bind a Claude agent, while an agent's members
	// can set its aliases, so an alias on a bound Claude agent ID must not
	// take over that agent's calls.
	if a.managedBindings != nil {
		binding, err := a.managedBindings.GetByClaudeAgentID(ctx, "", agentID)
		switch {
		case err == nil:
			if rec, err := a.repo.Get(ctx, binding.AgentCUID); err == nil {
				return toInvocationAgentRecord(rec), nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return invocation.AgentRecord{}, err
			}
		case !errors.Is(err, sql.ErrNoRows):
			return invocation.AgentRecord{}, err
		}
	}
	rec, err := a.repo.GetByAgentID(ctx, agentID)
	if err != nil {
		return invocation.AgentRecord{}, err
	}
	return toInvocationAgentRecord(rec), nil
}

func toInvocationAgentRecord(rec store.AgentRecord) invocation.AgentRecord {
	return invocation.AgentRecord{ID: rec.ID, VMCUID: rec.VMCUID, VMOrganizationCUID: rec.VMOrganizationCUID, Charter: rec.Charter, Tags: rec.Tags, AgentIDs: parseAgentIDs(rec.AgentIDs), Disabled: !rec.Enabled}
}

func (a *agentsLookupAdapter) GetByVMCUID(ctx context.Context, vmCUID string) (invocation.AgentRecord, error) {
	rec, err := a.repo.GetByVMCUID(ctx, vmCUID)
	if err != nil {
		return invocation.AgentRecord{}, err
	}
	return toInvocationAgentRecord(rec), nil
}

// llmConfigsLookupAdapter bridges store.LLMConfigsRepo → invocation.LLMConfigProvider.
type llmConfigsLookupAdapter struct {
	repo *store.LLMConfigsRepo
}

func (a *llmConfigsLookupAdapter) GetLLMConfig(ctx context.Context, id string) (invocation.LocalLLMConfig, error) {
	cfg, err := a.repo.Get(ctx, id)
	if err != nil {
		return invocation.LocalLLMConfig{}, err
	}
	return toLocalLLMConfig(cfg), nil
}

// DefaultLLMConfig returns the first enabled LLM config, for evaluator calls
// that carry no rule-specific config ID (e.g. the plan adherence judge
// reviewing a human-approved plan).
func (a *llmConfigsLookupAdapter) DefaultLLMConfig(ctx context.Context) (invocation.LocalLLMConfig, error) {
	configs, err := a.repo.List(ctx)
	if err != nil {
		return invocation.LocalLLMConfig{}, err
	}
	for _, cfg := range configs {
		if cfg.Enabled {
			return toLocalLLMConfig(cfg), nil
		}
	}
	return invocation.LocalLLMConfig{}, fmt.Errorf("no enabled LLM config available")
}

func toLocalLLMConfig(cfg store.LLMConfig) invocation.LocalLLMConfig {
	return invocation.LocalLLMConfig{
		ID:       cfg.ID,
		Provider: string(cfg.Provider),
		Model:    cfg.Model,
		APIKey:   cfg.APIKey,
		BaseURL:  cfg.BaseURL,
	}
}

// syncSettingsAdapter bridges store.AgentSyncSettingsRepo → invocation.SyncSettingsProvider.
// CharterFieldKey is read from the DB on every call so that changes saved
// via the Settings UI take effect immediately without a restart.
type syncSettingsAdapter struct {
	repo *store.AgentSyncSettingsRepo
}

func (a *syncSettingsAdapter) CharterFieldKey(ctx context.Context) string {
	s, _ := a.repo.Get(ctx)
	return s.CharterFieldKey
}

func (a *syncSettingsAdapter) DefaultAgentVMCUID(ctx context.Context) string {
	s, _ := a.repo.Get(ctx)
	return s.DefaultAgentVMCUID
}

func (a *syncSettingsAdapter) SummarySettings(ctx context.Context) (string, string) {
	s, _ := a.repo.Get(ctx)
	return s.OrgCUID, s.SummaryModelConfigCUID
}

// evaluatorAdapter bridges backendclient.Client → invocation.EvaluatorClient.
type evaluatorAdapter struct {
	client *backendclient.Client
}

func (e *evaluatorAdapter) EvaluateToolCall(ctx context.Context, req invocation.EvaluateRequest) (invocation.EvaluateResponse, error) {
	resp, err := e.client.EvaluateToolCall(ctx, backendclient.EvaluateRequest{
		ModelConfigCUID: req.ModelConfigCUID,
		OrgCUID:         req.OrgCUID,
		AgentVMCUID:     req.AgentVMCUID,
		AgentTags:       req.AgentTags,
		CharterFieldKey: req.CharterFieldKey,
		ServerName:      req.ServerName,
		ToolName:        req.ToolName,
		ToolArgs:        req.ToolArgs,
		Context:         req.Context,
	})
	if err != nil {
		return invocation.EvaluateResponse{}, err
	}
	out := invocation.EvaluateResponse{
		Verdict:    resp.Verdict,
		Reason:     resp.Reason,
		Confidence: resp.Confidence,
		Model:      resp.Model,
		LatencyMS:  resp.LatencyMS,
		Prompt:     resp.Prompt,
		Completion: resp.Completion,
	}
	if resp.Usage != nil {
		out.Usage = &invocation.TokenUsage{
			InputTokens:  resp.Usage.InputTokens,
			OutputTokens: resp.Usage.OutputTokens,
		}
	}
	return out, nil
}

// summaryAdapter bridges backendclient.Client → invocation.SummaryClient.
type summaryAdapter struct {
	client *backendclient.Client
}

func (s *summaryAdapter) SummarizeInvocation(ctx context.Context, req invocation.SummaryRequest) (invocation.SummaryResponse, error) {
	resp, err := s.client.SummarizeInvocation(ctx, backendclient.SummarizeInvocationRequest{
		ModelConfigCUID: req.ModelConfigCUID,
		OrgCUID:         req.OrgCUID,
		Invocation:      req.Invocation,
	})
	if err != nil {
		return invocation.SummaryResponse{}, err
	}
	return invocation.SummaryResponse{Summary: resp.Summary}, nil
}

func truthyEnv(name string) bool {
	value := os.Getenv(name)
	return value == "1" || value == "true" || value == "TRUE" || value == "yes" || value == "YES"
}

// configureLogging sends slog, and through slog.SetDefault the log package,
// to a text handler on w. That handler is what keeps agent- and
// upstream-controlled values (tool names, arguments, session ids, upstream
// replies) from forging log lines: it quotes any message or attribute that
// holds CR, LF or another control character, so one record is always one
// line. Log through slog or log.Printf, never straight to os.Stderr.
func configureLogging(w io.Writer, logLevel string) error {
	level, err := parseLogLevel(logLevel)
	if err != nil {
		return err
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})))
	return nil
}

// exitWithError reports a fatal `atryum run` error at level ERROR and exits 1.
// log.Fatal would print it at INFO, since slog.SetDefault bridges the log
// package at that level, and an operator filtering on level=ERROR would miss
// a startup failure.
func exitWithError(msg string) {
	slog.Error(msg)
	os.Exit(1)
}

func parseLogLevel(logLevel string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(logLevel)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid server.log_level %q", logLevel)
	}
}

func emptyDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// logPublicURLs says where the absolute URLs Atryum hands out come from.
func logPublicURLs(publicBaseURL string, trusted []netip.Prefix) {
	proxies := make([]string, len(trusted))
	for i, p := range trusted {
		proxies[i] = p.String()
	}
	switch {
	case strings.TrimSpace(publicBaseURL) != "" && !publicurl.Usable(publicBaseURL):
		log.Printf("WARNING: public_base_url %q is not an http(s) URL with a host; generated URLs use each request's address instead", publicBaseURL)
	case strings.TrimSpace(publicBaseURL) != "":
		log.Printf("public URLs: built on public_base_url")
		return
	}
	if len(proxies) == 0 {
		log.Printf("public URLs: built on each request's scheme and Host; X-Forwarded-Proto and X-Forwarded-Host are ignored (no trusted_proxies)")
		return
	}
	log.Printf("public URLs: built on each request's scheme and Host, or X-Forwarded-Proto and X-Forwarded-Host from trusted proxies %s", strings.Join(proxies, ", "))
}
