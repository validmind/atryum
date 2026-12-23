package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/validmind/atryum/internal/auth"
	backendclient "github.com/validmind/atryum/internal/backend"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/invocation/policy"
	"github.com/validmind/atryum/internal/managedagents"
	"github.com/validmind/atryum/internal/mcp"
	authprovider "github.com/validmind/atryum/internal/mcp/auth_provider"
	"github.com/validmind/atryum/internal/publicurl"
	"github.com/validmind/atryum/internal/store"
	"github.com/validmind/atryum/internal/version"
	"github.com/validmind/atryum/pkg/authz"
	"github.com/validmind/atryum/pkg/tenant"
)

//go:embed web/*
var webFS embed.FS

const upstreamMCPOAuthCallbackPath = "/api/v1/mcp/oauth/callback"

type service interface {
	Invoke(ctx context.Context, req invocation.CreateInvocationRequest) (invocation.InvocationResponse, error)
	ListTools(ctx context.Context, server string) ([]mcp.Tool, error)
	Get(ctx context.Context, id string) (invocation.InvocationResponse, error)
	List(ctx context.Context, filter invocation.InvocationListFilter) (invocation.InvocationListResponse, error)
	ListAgentIDs(ctx context.Context) ([]string, error)
	Events(ctx context.Context, invocationID string, filter invocation.EventListFilter) (invocation.EventListResponse, error)
	Approve(ctx context.Context, invocationID string, actorID string) error
	Deny(ctx context.Context, invocationID string, message string, actorID string) error
	// Atomically runs fn in one transaction where the service has one;
	// Approve, Deny and repository writes made with fn's ctx join it.
	Atomically(ctx context.Context, fn func(ctx context.Context) error) error
	Submit(ctx context.Context, req invocation.ExternalSubmitRequest) (invocation.InvocationResponse, error)
	CreateSession(ctx context.Context, req invocation.CreateSessionRequest, agentID string) (invocation.SessionResponse, error)
	RecordExecution(ctx context.Context, invocationID string, update invocation.ExternalExecutionUpdate) (invocation.InvocationResponse, error)
	SetSummary(ctx context.Context, invocationID string, summary string) (invocation.InvocationResponse, error)
	ReportStuck(ctx context.Context, server string, args map[string]any) (invocation.InvocationResponse, error)
	SubmitPlan(ctx context.Context, req invocation.PlanSubmitRequest) (invocation.Plan, error)
	GetPlan(ctx context.Context, id string) (invocation.Plan, error)
	ListPlans(ctx context.Context, filter invocation.PlanListFilter) (invocation.PlanListResponse, error)
	ListPlanRevisions(ctx context.Context, id string) ([]invocation.Plan, error)
	ApprovePlan(ctx context.Context, id string, ttlSeconds int, actorID string) (invocation.Plan, error)
	DenyPlan(ctx context.Context, id string, message string, actorID string) (invocation.Plan, error)
	RequestPlanRevision(ctx context.Context, id string, feedback string, actorID string) (invocation.Plan, error)
	ExpirePlan(ctx context.Context, id string, actorID string) (invocation.Plan, error)
	CancelPlan(ctx context.Context, id string) (invocation.Plan, error)
	PlanEvents(ctx context.Context, id string, filter invocation.EventListFilter) (invocation.EventListResponse, error)
	PlansEnabled() bool
}

type mcpEnvelopeForwarder interface {
	ForwardEnvelope(ctx context.Context, upstream mcp.Upstream, envelope mcp.Envelope, protocolVersion string) (mcp.ForwardResult, error)
}

type invocationSummarizer interface {
	SummarizeInvocation(ctx context.Context, req backendclient.SummarizeInvocationRequest) (backendclient.SummarizeInvocationResponse, error)
}

type localInvocationSummarizer interface {
	SummarizeInvocation(ctx context.Context, llmConfigID string, invocationData map[string]any) (string, error)
}

type serverService interface {
	List(ctx context.Context, filter mcp.ServerFilter) (ServerListResponse, error)
	Get(ctx context.Context, name string) (OperatorServer, error)
	Upsert(ctx context.Context, name string, req OperatorServerUpsertRequest) (OperatorServer, error)
	Delete(ctx context.Context, name string, disable bool) error
	Test(ctx context.Context, name string) (ServerTestResponse, error)
	StartConnect(ctx context.Context, name string, baseURL string) (OAuthConnectStartResponse, error)
	GetConnectStatus(ctx context.Context, name string) (OAuthConnectStatusResponse, error)
	CompleteConnect(ctx context.Context, state string, code string, errorText string) (OAuthConnectStatusResponse, error)
}

type rulesRepo interface {
	Create(ctx context.Context, rule store.Rule) error
	Get(ctx context.Context, id string) (store.Rule, error)
	List(ctx context.Context) ([]store.Rule, error)
	NextOrder(ctx context.Context) (int, error)
	Update(ctx context.Context, rule store.Rule) error
	Delete(ctx context.Context, id string) error
	Move(ctx context.Context, id string, direction string) ([]store.Rule, error)
	InsertBefore(ctx context.Context, anchorID string, rule store.Rule) error
}

type agentsRepo interface {
	List(ctx context.Context) ([]store.AgentRecord, error)
	ListEnabled(ctx context.Context) ([]store.AgentRecord, error)
	Get(ctx context.Context, id string) (store.AgentRecord, error)
	GetByAgentID(ctx context.Context, agentID string) (store.AgentRecord, error)
	GetByVMCUID(ctx context.Context, vmCUID string) (store.AgentRecord, error)
	CheckAgentIDConflict(ctx context.Context, excludeID string, agentIDs []string) (conflictID, ownerName string, err error)
	UpdateEnabled(ctx context.Context, id string, enabled bool) error
	UpdateAgentIDs(ctx context.Context, id string, agentIDs string) error
	UpdateMeta(ctx context.Context, id, name, description, charter string) error
	UpdateTags(ctx context.Context, id string, tags []string) error
	Create(ctx context.Context, agent store.AgentRecord) error
	Delete(ctx context.Context, id string) error
	DeleteSynced(ctx context.Context) error
	DeleteAll(ctx context.Context) error
}

// usersRepo, agentMembersRepo and apiKeysRepo back the open-core identity
// model (users, agent membership, first-party agent API keys). All three are
// optional on the Handler: when nil the corresponding endpoints answer 503.
type usersRepo interface {
	Get(ctx context.Context, id string) (store.User, error)
	List(ctx context.Context) ([]store.User, error)
	SetDisabled(ctx context.Context, id string, disabled bool) error
	SetRole(ctx context.Context, id, role string) error
}

type agentMembersRepo interface {
	Add(ctx context.Context, agentID, userID, role string) error
	Remove(ctx context.Context, agentID, userID string) error
	IsMember(ctx context.Context, agentID, userID string) (bool, error)
	ListByAgent(ctx context.Context, agentID string) ([]store.AgentMember, error)
	ListByUser(ctx context.Context, userID string) ([]store.AgentMember, error)
	AgentIDsForUser(ctx context.Context, userID string) ([]string, error)
	RemoveAllForUser(ctx context.Context, userID string) error
}

type apiKeysRepo interface {
	Create(ctx context.Context, key store.APIKey) (store.APIKey, error)
	Get(ctx context.Context, id string) (store.APIKey, error)
	ListByAgent(ctx context.Context, agentID string) ([]store.APIKey, error)
	ListByCreator(ctx context.Context, userID string) ([]store.APIKey, error)
	Revoke(ctx context.Context, id, revokedBy string) error
	RevokeByCreator(ctx context.Context, userID, revokedBy string) (int64, error)
	RevokeByCreatorForAgent(ctx context.Context, userID, agentID, revokedBy string) (int64, error)
}

type managedAgentBindingsRepo interface {
	ListByAgent(ctx context.Context, agentCUID string) ([]store.ManagedAgentBinding, error)
	GetByClaudeAgentID(ctx context.Context, account, claudeAgentID string) (store.ManagedAgentBinding, error)
	ListByClaudeAgentID(ctx context.Context, claudeAgentID string) ([]store.ManagedAgentBinding, error)
	ReplaceForAgent(ctx context.Context, agentCUID string, bindings []store.ManagedAgentBinding) error
}

type agentSyncSettingsRepo interface {
	Get(ctx context.Context) (store.AgentSyncSettings, error)
	Save(ctx context.Context, s store.AgentSyncSettings) error
}

type llmConfigsRepo interface {
	List(ctx context.Context) ([]store.LLMConfig, error)
	Get(ctx context.Context, id string) (store.LLMConfig, error)
	Create(ctx context.Context, cfg store.LLMConfig) error
	Update(ctx context.Context, cfg store.LLMConfig) error
	Delete(ctx context.Context, id string) error
}

// clientInfoSnapshot is what the agent reported in `initialize.clientInfo`.
type clientInfoSnapshot struct {
	Name    string
	Version string
	At      time.Time
}

type Handler struct {
	svc                   service
	serverSvc             serverService
	policyRegistry        *policy.Registry
	rulesRepo             rulesRepo
	agentsRepo            agentsRepo
	agentSyncSettingsRepo agentSyncSettingsRepo
	llmConfigsRepo        llmConfigsRepo
	managedAgentBindings  managedAgentBindingsRepo
	backendClient         *backendclient.Client
	summarizeClient       invocationSummarizer
	localSummarizer       localInvocationSummarizer
	syncAgentsFn          func(ctx context.Context) error
	forwarder             mcpEnvelopeForwarder
	staticHTTP            http.Handler
	debug                 bool
	authDebugSkip         bool
	operatorToken         string
	authValidator         *auth.Validator
	apiKeyAuth            auth.APIKeyConfig
	// public_base_url and the trusted proxies (SetPublicBaseURL,
	// SetTrustedProxies); urls builds every absolute URL Atryum hands out
	// from them. A nil urls uses the request and ignores X-Forwarded-*.
	publicBaseURL  string
	trustedProxies []netip.Prefix
	urls           *publicurl.Resolver
	// Request body limits (see SetRequestBodyLimits); zero is the default.
	maxRequestBody    int64
	maxAPIRequestBody int64

	// Identity model (see SetIdentityStores / SetAuthz). keyResolver
	// authenticates atr_ API keys on the agent runtime routes; authorizer
	// answers per-route authorization questions for the operator API;
	// userProvisioner upserts users on IdP login.
	usersRepo        usersRepo
	agentMembersRepo agentMembersRepo
	apiKeysRepo      apiKeysRepo
	keyResolver      auth.AgentKeyResolver
	requestTenant    func(*http.Request) (string, error)
	agentMiddleware  func(http.Handler) http.Handler
	authorizer       authz.Authorizer
	userProvisioner  auth.UserProvisioner

	// clientInfoCache remembers the most recent `initialize.clientInfo`
	// per MCP session key so that subsequent tools/call requests on the
	// same session can attach client_name / client_version. The key is the
	// `Mcp-Session-Id` header (per MCP streamable HTTP transport); when
	// absent we fall back to remote IP + User-Agent.
	clientInfoMu    sync.RWMutex
	clientInfoCache map[string]clientInfoSnapshot

	// managedAgents is the optional Claude Managed Agents events bridge.
	// nil when not configured (no anthropic api key).
	managedAgents managedAgentsOperator

	// extraRoutes are registrations contributed by embedding programs (via
	// pkg/atryum WithRoutes). They are applied to the mux after the built-in
	// routes and outside every auth middleware chain, like /healthz; each
	// registration is responsible for its own authentication.
	extraRoutes []func(mux *http.ServeMux)

	// authenticatedRoutes are like extraRoutes but receive the operator auth
	// middleware so embedding programs can mount routes that require a
	// logged-in principal (see pkg/atryum WithAuthenticatedRoutes).
	authenticatedRoutes []func(mux *http.ServeMux, authenticate func(http.Handler) http.Handler)
	// externalDecider: see UseExternalDecider.
	externalDecider bool
	// requireAgentIdentity: see RequireAgentIdentity.
	requireAgentIdentity bool
	// stuckReports: see EnableStuckReports.
	stuckReports bool
}

// AddAuthenticatedRoutes registers a callback that may mount routes wrapped in
// the operator authentication middleware. See pkg/atryum.WithAuthenticatedRoutes.
func (h *Handler) AddAuthenticatedRoutes(register func(mux *http.ServeMux, authenticate func(http.Handler) http.Handler)) {
	if register != nil {
		h.authenticatedRoutes = append(h.authenticatedRoutes, register)
	}
}

// AddExtraRoutes registers a callback that may mount additional routes on the
// server mux built by Routes. Patterns must not collide with built-in routes
// (http.ServeMux panics on duplicate registration).
func (h *Handler) AddExtraRoutes(register func(mux *http.ServeMux)) {
	if register != nil {
		h.extraRoutes = append(h.extraRoutes, register)
	}
}

// managedAgentsOperator is the slice of the managed-agents service the
// operator API needs for session registration and Claude agent discovery.
type managedAgentsOperator interface {
	RegisterSession(ctx context.Context, req managedagents.RegisterSessionRequest) (managedagents.SessionRegistration, error)
	ListSessions(ctx context.Context) ([]managedagents.SessionRegistration, error)
	DeleteSession(ctx context.Context, sessionID string) error
	ClearSessions(ctx context.Context) (int, error)
	Accounts() []managedagents.AccountInfo
	ListAgents(ctx context.Context, req managedagents.ListAgentsRequest) ([]managedagents.AgentInfo, error)
	ClaimAgent(ctx context.Context, req managedagents.AgentClaimRequest) (managedagents.AgentInfo, error)
	ReleaseAgent(ctx context.Context, req managedagents.AgentClaimRequest) error
}

type PolicyStatusResponse struct {
	ActiveProvider string               `json:"active_provider"`
	DisplayName    string               `json:"display_name"`
	Providers      []PolicyProviderInfo `json:"providers"`
}

type PolicyProviderInfo struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

type PolicyUpdateRequest struct {
	Provider string `json:"provider"`
}

type ApproveRequest struct {
	CreateRule *OperatorRuleInput `json:"create_rule,omitempty"`
	// ActorID is honored only from the machine key; see reviewActor.
	ActorID string `json:"actor_id,omitempty"`
}

type DenyRequest struct {
	Message    string             `json:"message,omitempty"`
	CreateRule *OperatorRuleInput `json:"create_rule,omitempty"`
	// ActorID is honored only from the machine key; see reviewActor.
	ActorID string `json:"actor_id,omitempty"`
}

// OperatorServer is the operator API's view of an upstream MCP server.
//
// Upstream credentials are write-only: the bearer token, custom header values
// and env values are never returned. HasAuthToken, AuthHeaders[].HasValue and
// the keys of Env say what is stored, the same way HasOAuthClientSecret does
// for the OAuth client secret.
type OperatorServer struct {
	Name             string               `json:"name"`
	EndpointSlug     string               `json:"endpoint_slug"`
	EndpointURL      string               `json:"endpoint_url,omitempty"`
	Mode             string               `json:"mode"`
	BaseURL          string               `json:"base_url,omitempty"`
	HasAuthToken     bool                 `json:"has_auth_token"`
	AuthHeaders      []OperatorAuthHeader `json:"auth_headers,omitempty"`
	TimeoutSeconds   int                  `json:"timeout_seconds"`
	Command          string               `json:"command,omitempty"`
	Args             []string             `json:"args,omitempty"`
	Env              map[string]string    `json:"env,omitempty"`
	Enabled          bool                 `json:"enabled"`
	AuthType         string               `json:"auth_type"`
	ConnectionStatus string               `json:"connection_status"`
	AuthStatus       string               `json:"auth_status"`
	ReauthNeeded     bool                 `json:"reauth_needed"`
	LastCheckedAt    *time.Time           `json:"last_checked_at,omitempty"`
	LastCheckOK      bool                 `json:"last_check_ok"`
	LastErrorSummary *string              `json:"last_error_summary,omitempty"`
	ActionRequired   *string              `json:"action_required,omitempty"`
	// CredentialError is set when the server's stored credentials can't be
	// decrypted (no encryption key, or the wrong one). Its credential
	// fields are then blank, and only deleting and re-creating the server, or
	// restoring the key, recovers it.
	CredentialError         string `json:"credential_error,omitempty"`
	OAuthProviderID         string `json:"oauth_provider_id,omitempty"`
	OAuthProviderLabel      string `json:"oauth_provider_label,omitempty"`
	OAuthClientRegistration string `json:"oauth_client_registration,omitempty"`
	OAuthClientID           string `json:"oauth_client_id,omitempty"`
	OAuthAuthorizeURL       string `json:"oauth_authorize_url,omitempty"`
	OAuthTokenURL           string `json:"oauth_token_url,omitempty"`
	OAuthScopes             string `json:"oauth_scopes,omitempty"`
	HasOAuthClientSecret    bool   `json:"has_oauth_client_secret,omitempty"`
	// OAuthGrantedScopes is what the authorization server actually issued
	// on the most recent token exchange (read from oauth_credentials.scope).
	// Distinct from OAuthScopes, which is what we *request* in the next
	// authorize URL. They can diverge: Slack-style ASes honor whatever
	// scopes the registered app declares regardless of what we send.
	OAuthGrantedScopes string `json:"oauth_granted_scopes,omitempty"`
}

// OperatorAuthHeader is a custom header as the operator API returns it. Value
// is always empty; HasValue says whether one is stored.
type OperatorAuthHeader struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	HasValue bool   `json:"has_value"`
}

// OperatorServerUpsertRequest creates or replaces a server. Because the API
// never returns stored credentials, an empty secret means "keep what is
// stored": an empty auth_token, an auth_headers entry with an empty value, or
// (for stdio servers) an env entry with an empty value. ClearAuthToken removes
// the stored bearer token; leaving a header or env key out removes it.
type OperatorServerUpsertRequest struct {
	Name              string            `json:"name,omitempty"`
	Mode              string            `json:"mode"`
	BaseURL           string            `json:"base_url,omitempty"`
	AuthToken         string            `json:"auth_token,omitempty"`
	ClearAuthToken    bool              `json:"clear_auth_token,omitempty"`
	AuthHeaders       []mcp.AuthHeader  `json:"auth_headers,omitempty"`
	TimeoutSeconds    int               `json:"timeout_seconds,omitempty"`
	Command           string            `json:"command,omitempty"`
	Args              []string          `json:"args,omitempty"`
	Env               map[string]string `json:"env,omitempty"`
	Enabled           *bool             `json:"enabled,omitempty"`
	OAuthClientID     string            `json:"oauth_client_id,omitempty"`
	OAuthClientSecret string            `json:"oauth_client_secret,omitempty"`
	OAuthAuthorizeURL string            `json:"oauth_authorize_url,omitempty"`
	OAuthTokenURL     string            `json:"oauth_token_url,omitempty"`
	OAuthScopes       string            `json:"oauth_scopes,omitempty"`
}

type ServerListResponse struct {
	Items  []OperatorServer `json:"items"`
	Total  int              `json:"total"`
	Offset uint64           `json:"offset"`
	Limit  uint64           `json:"limit"`
}

type ServerTestResponse struct {
	Ok               bool       `json:"ok"`
	Message          string     `json:"message"`
	ConnectionStatus string     `json:"connection_status"`
	AuthStatus       string     `json:"auth_status"`
	ReauthNeeded     bool       `json:"reauth_needed"`
	LastCheckedAt    *time.Time `json:"last_checked_at,omitempty"`
	LastCheckOK      bool       `json:"last_check_ok"`
	LastErrorSummary *string    `json:"last_error_summary,omitempty"`
	ActionRequired   *string    `json:"action_required,omitempty"`
}

type OAuthConnectStartResponse struct {
	ConnectURL string `json:"connect_url"`
	State      string `json:"state"`
}

type OAuthConnectStatusResponse struct {
	Status      string     `json:"status"`
	Message     *string    `json:"message,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// ─── Rules ───────────────────────────────────────────────────────────────────

type OperatorRule struct {
	ID                string    `json:"id"`
	Action            string    `json:"action"`
	ServerPatterns    []string  `json:"server_patterns"`
	ToolPatterns      []string  `json:"tool_patterns"`
	ModelConfigCUID   string    `json:"model_config_cuid,omitempty"`
	AtryumLLMConfigID string    `json:"atryum_llm_config_id,omitempty"`
	AgentCUIDs        []string  `json:"agent_cuids"`
	Description       string    `json:"description,omitempty"`
	Enabled           bool      `json:"enabled"`
	Order             int       `json:"order"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type OperatorRuleInput struct {
	Action            string   `json:"action"`
	ServerPatterns    []string `json:"server_patterns"`
	ToolPatterns      []string `json:"tool_patterns"`
	ModelConfigCUID   string   `json:"model_config_cuid,omitempty"`
	AtryumLLMConfigID string   `json:"atryum_llm_config_id,omitempty"`
	AgentCUIDs        []string `json:"agent_cuids"`
	Description       string   `json:"description,omitempty"`
	Enabled           *bool    `json:"enabled,omitempty"`
	// InsertBefore, when present, inserts the new rule before the rule with this
	// ID in the priority list. An empty string inserts at position 0 (top).
	// When absent (nil), the rule is appended at the end (default behaviour).
	InsertBefore *string `json:"insert_before,omitempty"`
}

// OperatorModelConfig is the API representation of a VM agent model configuration.
type OperatorModelConfig struct {
	CUID string `json:"cuid"`
	Name string `json:"name"`
}

type ModelConfigListResponse struct {
	Items []OperatorModelConfig `json:"items"`
	Total int                   `json:"total"`
}

// ─── Local LLM Config types ───────────────────────────────────────────────────

// OperatorLLMConfig is the API representation of a locally-configured LLM.
// APIKey is write-only — on reads it is returned as "***" when set.
type OperatorLLMConfig struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Provider  string    `json:"provider"`
	Model     string    `json:"model"`
	APIKey    string    `json:"api_key,omitempty"` // "***" on read if set
	BaseURL   string    `json:"base_url,omitempty"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
}

type OperatorLLMConfigInput struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	APIKey   string `json:"api_key,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
	Enabled  *bool  `json:"enabled,omitempty"`
}

type LLMConfigListResponse struct {
	Items []OperatorLLMConfig `json:"items"`
}

type RuleListResponse struct {
	Items []OperatorRule `json:"items"`
}

// ─── Agent operator types ─────────────────────────────────────────────────────

type OperatorAgent struct {
	CUID                string                        `json:"cuid"`
	VMCUID              string                        `json:"vm_cuid,omitempty"`
	OrgName             string                        `json:"org_name"`
	Name                string                        `json:"name"`
	Description         string                        `json:"description,omitempty"`
	AgentIDs            []string                      `json:"agent_ids"`
	ClaudeManagedAgents []OperatorManagedAgentBinding `json:"claude_managed_agents,omitempty"`
	SyncedAt            time.Time                     `json:"synced_at"`
	Enabled             bool                          `json:"enabled"`
	Charter             string                        `json:"charter,omitempty"`
	Tags                []string                      `json:"tags"`
	// Synced is true when this agent originated from a ValidMind sync
	// (vm_organization_cuid is non-empty). Synced agents cannot be deleted
	// manually — they are removed by re-syncing with a different org/record-type.
	Synced bool `json:"synced"`
}

type OperatorAgentInput struct {
	// Enabled is a pointer so an omitted field means "leave unchanged" rather
	// than "disable". Callers that only edit agent_ids/tags must not flip the
	// agent's enabled state.
	Enabled                        *bool                          `json:"enabled,omitempty"`
	AgentIDs                       []string                       `json:"agent_ids,omitempty"`
	Name                           string                         `json:"name,omitempty"`
	Description                    string                         `json:"description,omitempty"`
	Charter                        string                         `json:"charter,omitempty"`
	Tags                           *[]string                      `json:"tags,omitempty"`
	ClaudeManagedAgents            *[]OperatorManagedAgentBinding `json:"claude_managed_agents,omitempty"`
	ForceClaudeManagedAgentConnect bool                           `json:"force_claude_managed_agent_connect,omitempty"`
}

type OperatorAgentCreateInput struct {
	Name                           string                        `json:"name"`
	Description                    string                        `json:"description,omitempty"`
	Enabled                        bool                          `json:"enabled"`
	AgentIDs                       []string                      `json:"agent_ids,omitempty"`
	Charter                        string                        `json:"charter,omitempty"`
	Tags                           []string                      `json:"tags,omitempty"`
	ClaudeManagedAgents            []OperatorManagedAgentBinding `json:"claude_managed_agents,omitempty"`
	ForceClaudeManagedAgentConnect bool                          `json:"force_claude_managed_agent_connect,omitempty"`
}

type OperatorManagedAgentBinding struct {
	ID                 string `json:"id,omitempty"`
	Account            string `json:"account"`
	ClaudeAgentID      string `json:"claude_agent_id"`
	ClaudeAgentName    string `json:"claude_agent_name,omitempty"`
	ClaudeAgentModel   string `json:"claude_agent_model,omitempty"`
	ClaudeAgentVersion int    `json:"claude_agent_version,omitempty"`
}

type ManagedAgentAccountListResponse struct {
	Items []managedagents.AccountInfo `json:"items"`
}

type ManagedAgentSessionListResponse struct {
	Items []managedagents.SessionRegistration `json:"items"`
}

type ManagedAgentSessionClearResponse struct {
	Deleted int `json:"deleted"`
}

type ManagedAgentListResponse struct {
	Items []managedagents.AgentInfo `json:"items"`
}

type AgentListResponse struct {
	Items []OperatorAgent `json:"items"`
}

func toOperatorAgent(a store.AgentRecord) OperatorAgent {
	ids := parseAgentIDs(a.AgentIDs)
	tags := a.Tags
	if tags == nil {
		tags = []string{}
	}
	return OperatorAgent{
		CUID:        a.ID,
		VMCUID:      a.VMCUID,
		OrgName:     a.VMOrganizationName,
		Name:        a.VMName,
		Description: a.VMDescription,
		AgentIDs:    ids,
		SyncedAt:    a.SyncedAt,
		Enabled:     a.Enabled,
		Charter:     a.Charter,
		Tags:        tags,
		Synced:      a.VMOrganizationCUID != "",
	}
}

func (h *Handler) toOperatorAgent(ctx context.Context, a store.AgentRecord) OperatorAgent {
	out := toOperatorAgent(a)
	if h.managedAgentBindings == nil {
		return out
	}
	bindings, err := h.managedAgentBindings.ListByAgent(ctx, a.ID)
	if err != nil {
		return out
	}
	out.ClaudeManagedAgents = toOperatorManagedAgentBindings(bindings)
	return out
}

func toOperatorManagedAgentBindings(bindings []store.ManagedAgentBinding) []OperatorManagedAgentBinding {
	out := make([]OperatorManagedAgentBinding, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, OperatorManagedAgentBinding{
			ID:                 b.ID,
			Account:            b.Account,
			ClaudeAgentID:      b.ClaudeAgentID,
			ClaudeAgentName:    b.ClaudeAgentName,
			ClaudeAgentModel:   b.ClaudeAgentModel,
			ClaudeAgentVersion: b.ClaudeAgentVersion,
		})
	}
	return out
}

func toStoreManagedAgentBindings(agentCUID string, bindings []OperatorManagedAgentBinding) []store.ManagedAgentBinding {
	out := make([]store.ManagedAgentBinding, 0, len(bindings))
	seen := make(map[string]bool, len(bindings))
	for _, b := range bindings {
		account := strings.TrimSpace(b.Account)
		if account == "" {
			account = managedagents.DefaultAccountName
		}
		claudeAgentID := strings.TrimSpace(b.ClaudeAgentID)
		if claudeAgentID == "" {
			continue
		}
		key := account + "\x00" + claudeAgentID
		if seen[key] {
			continue
		}
		seen[key] = true
		id := strings.TrimSpace(b.ID)
		if id == "" {
			id = uuid.NewString()
		}
		out = append(out, store.ManagedAgentBinding{
			ID:                 id,
			AgentCUID:          agentCUID,
			Account:            account,
			ClaudeAgentID:      claudeAgentID,
			ClaudeAgentName:    strings.TrimSpace(b.ClaudeAgentName),
			ClaudeAgentModel:   strings.TrimSpace(b.ClaudeAgentModel),
			ClaudeAgentVersion: b.ClaudeAgentVersion,
		})
	}
	return out
}

// agentIDConflict returns the first of agentIDs that already names another
// agent, as one of its aliases or as the Claude Managed Agent bound to it,
// and that agent's name. A binding wins over an alias when Atryum resolves
// an agent, so such an alias would do nothing; it is refused so that each ID
// names one agent.
func (h *Handler) agentIDConflict(ctx context.Context, excludeID string, agentIDs []string) (conflictID, ownerName string, err error) {
	conflictID, ownerName, err = h.agentsRepo.CheckAgentIDConflict(ctx, excludeID, agentIDs)
	if err != nil || conflictID != "" || h.managedAgentBindings == nil {
		return conflictID, ownerName, err
	}
	for _, id := range agentIDs {
		// The same Claude agent ID may be bound once per account, so check
		// every binding, not just the latest.
		bindings, err := h.managedAgentBindings.ListByClaudeAgentID(ctx, id)
		if err != nil {
			return "", "", err
		}
		for _, binding := range bindings {
			if binding.AgentCUID == excludeID {
				continue
			}
			owner, err := h.agentsRepo.Get(ctx, binding.AgentCUID)
			if err != nil && err != sql.ErrNoRows {
				return "", "", err
			}
			if owner.VMName == "" {
				return id, binding.AgentCUID, nil
			}
			return id, owner.VMName, nil
		}
	}
	return "", "", nil
}

// errManagedAgentsAdminOnly is the 403 for a non-admin who sends Claude
// Managed Agent bindings to add, change or remove. Connecting one writes
// Atryum's ownership metadata to the remote agent with the org's Anthropic
// credential and puts its tool calls under the agent's charter; disconnecting
// one releases it. Both are an admin's call.
const errManagedAgentsAdminOnly = "only an admin can connect or disconnect a Claude Managed Agent"

// sameManagedAgentBindings says whether a and b bind the same Claude Managed
// Agents (account and Claude agent ID), in any order.
func sameManagedAgentBindings(a, b []store.ManagedAgentBinding) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, binding := range a {
		set[binding.Account+"\x00"+binding.ClaudeAgentID] = true
	}
	for _, binding := range b {
		if !set[binding.Account+"\x00"+binding.ClaudeAgentID] {
			return false
		}
	}
	return true
}

func (h *Handler) claimManagedAgentBindings(ctx context.Context, agentCUID string, bindings []store.ManagedAgentBinding, force bool) ([]string, error) {
	if len(bindings) == 0 {
		return nil, nil
	}
	if h.managedAgents == nil {
		return nil, fmt.Errorf("managed agents bridge not configured (set [managed_agents].api_key)")
	}
	// A Claude agent ID another agent has as an alias can't be bound here
	// unless force (admin only) takes the alias off that agent, so each ID
	// names one agent. The returned IDs are the
	// ones to drop; the caller does that once its own writes have succeeded,
	// so a failed write doesn't leave the other agent without its aliases.
	ids := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		ids = append(ids, binding.ClaudeAgentID)
	}
	conflictID, ownerName, err := h.agentsRepo.CheckAgentIDConflict(ctx, agentCUID, ids)
	if err != nil {
		return nil, err
	}
	if conflictID != "" && !force {
		return nil, &agentIDConflictError{ID: conflictID, Owner: ownerName}
	}
	if h.managedAgentBindings != nil {
		for _, binding := range bindings {
			existing, err := h.managedAgentBindings.GetByClaudeAgentID(ctx, binding.Account, binding.ClaudeAgentID)
			if err == nil && existing.AgentCUID != agentCUID {
				if !force {
					return nil, &managedagents.AgentClaimConflictError{ClaudeAgentID: binding.ClaudeAgentID, Instance: "local", AgentCUID: existing.AgentCUID}
				}
				continue
			}
			if err != nil && err != sql.ErrNoRows {
				return nil, err
			}
		}
	}
	for _, binding := range bindings {
		_, err := h.managedAgents.ClaimAgent(ctx, managedagents.AgentClaimRequest{
			Account:         binding.Account,
			ClaudeAgentID:   binding.ClaudeAgentID,
			AtryumAgentCUID: agentCUID,
			BindingID:       binding.ID,
			Force:           force,
		})
		if err != nil {
			return nil, err
		}
	}
	if conflictID != "" {
		return ids, nil
	}
	return nil, nil
}

// removeAliasesFromOtherAgents drops ids from the aliases of every agent but
// keepCUID, so a force connect isn't overridden by an alias another agent
// holds on the same Claude agent ID.
func (h *Handler) removeAliasesFromOtherAgents(ctx context.Context, keepCUID string, ids []string) error {
	drop := make(map[string]bool, len(ids))
	for _, id := range ids {
		drop[id] = true
	}
	records, err := h.agentsRepo.List(ctx)
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.ID == keepCUID {
			continue
		}
		aliases := parseAgentIDs(rec.AgentIDs)
		kept := make([]string, 0, len(aliases))
		for _, alias := range aliases {
			if !drop[alias] {
				kept = append(kept, alias)
			}
		}
		if len(kept) == len(aliases) {
			continue
		}
		encoded, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		if err := h.agentsRepo.UpdateAgentIDs(ctx, rec.ID, string(encoded)); err != nil {
			return err
		}
		log.Printf("force connect to agent %s removed Claude agent IDs from the aliases of agent %q (%s)", keepCUID, rec.VMName, rec.ID)
	}
	return nil
}

func (h *Handler) releaseManagedAgentBindings(ctx context.Context, agentCUID string, bindings []store.ManagedAgentBinding) {
	if h.managedAgents == nil || len(bindings) == 0 {
		return
	}
	for _, binding := range bindings {
		_ = h.managedAgents.ReleaseAgent(ctx, managedagents.AgentClaimRequest{
			Account:         binding.Account,
			ClaudeAgentID:   binding.ClaudeAgentID,
			AtryumAgentCUID: agentCUID,
			BindingID:       binding.ID,
		})
	}
}

func (h *Handler) releaseNewManagedAgentClaims(ctx context.Context, agentCUID string, before, after []store.ManagedAgentBinding) {
	if len(after) == 0 {
		return
	}
	existing := make(map[string]bool, len(before))
	for _, binding := range before {
		existing[binding.Account+"\x00"+binding.ClaudeAgentID] = true
	}
	for _, binding := range after {
		if existing[binding.Account+"\x00"+binding.ClaudeAgentID] {
			continue
		}
		h.releaseManagedAgentBindings(ctx, agentCUID, []store.ManagedAgentBinding{binding})
	}
}

func (h *Handler) releaseRemovedManagedAgentBindings(ctx context.Context, agentCUID string, before, after []store.ManagedAgentBinding) {
	if h.managedAgents == nil || len(before) == 0 {
		return
	}
	keep := make(map[string]bool, len(after))
	for _, binding := range after {
		keep[binding.Account+"\x00"+binding.ClaudeAgentID] = true
	}
	for _, binding := range before {
		if keep[binding.Account+"\x00"+binding.ClaudeAgentID] {
			continue
		}
		h.releaseManagedAgentBindings(ctx, agentCUID, []store.ManagedAgentBinding{binding})
	}
}

func (h *Handler) writeManagedAgentClaimError(w http.ResponseWriter, r *http.Request, err error) {
	var aliased *agentIDConflictError
	if errors.As(err, &aliased) {
		if h.isAdmin(r) {
			writeError(w, http.StatusConflict, aliased.Error()+"; remove it from that agent's agent IDs, or force connect to take it")
			return
		}
		h.writeAgentIDConflict(w, r, aliased.ID, aliased.Owner)
		return
	}
	if conflict, ok := err.(*managedagents.AgentClaimConflictError); ok {
		if !h.isAdmin(r) {
			writeError(w, http.StatusConflict, fmt.Sprintf("Claude managed agent %s is already linked to another agent", conflict.ClaudeAgentID))
			return
		}
		writeError(w, http.StatusConflict, conflict.Error())
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

// agentIDConflictError is an identity another agent already holds.
type agentIDConflictError struct{ ID, Owner string }

func (e *agentIDConflictError) Error() string {
	return fmt.Sprintf("agent ID %q is already claimed by agent %q", e.ID, e.Owner)
}

// writeAgentIDConflict answers 409 for an identity another agent holds. Only
// an admin is told which agent: members see only their own agents, so naming
// the holder would reveal one they can't see.
func (h *Handler) writeAgentIDConflict(w http.ResponseWriter, r *http.Request, id, owner string) {
	if !h.isAdmin(r) {
		writeError(w, http.StatusConflict, fmt.Sprintf("agent ID %q is already claimed by another agent", id))
		return
	}
	writeError(w, http.StatusConflict, (&agentIDConflictError{ID: id, Owner: owner}).Error())
}

func parseAgentIDs(raw string) []string {
	if raw == "" {
		return []string{}
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return []string{}
	}
	if ids == nil {
		return []string{}
	}
	// Deduplicate while preserving order.
	seen := make(map[string]struct{}, len(ids))
	out := ids[:0]
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

// atryumInitializeInstructions is returned in the MCP `initialize` result so
// MCP clients can surface it to the model as system-level guidance.
const atryumInitializeInstructions = "This MCP server is gated by the Atryum harness. " +
	"Atryum may approve, deny, or request human approval for tool calls according to configured rules. " +
	"Those rules may change between conversation turns, so treat each tool call as subject to the current Atryum policy. " +
	"To see the static approval rules that currently apply to you, call the atryum_rules_get MCP tool or issue an HTTP GET to /api/v1/agent/rules " +
	"(optionally with ?server={server}&tool={tool} to preview the disposition for a specific tool); " +
	"the response is advisory only, as AI-evaluation and human-approval outcomes are decided during the actual gated call. " +
	"When the " + atryumPlanSubmitTool + " tool is listed and work is risky or could leave files, systems, or external state inconsistent if a later call is denied, submit a batch plan before running tools. " +
	"Plans are optional pre-approval, never a prerequisite: tool calls made without a plan are gated by the normal approval rules, so keep working without one when a plan is not warranted or after a plan completes. " +
	"Use plans for dependent changes whose safe completion requires every step to run. " +
	"Declare a plan's actions in the exact order they will execute: plans may skip forward but never move backwards, so once a later step has run, calls matching an earlier step are denied — submit a revised plan instead of re-running an earlier step. " +
	"After submitting a plan, call " + atryumPlanGetTool + " until the plan is approved, denied, needs_revision, completed, expired, cancelled, or superseded; only proceed with planned tool calls after approval."

// Dotted tool names are valid MCP names, but common harnesses have rejected
// them in practice. Keep this synthetic helper underscore-only for compatibility.
const atryumRulesToolName = "atryum_rules_get"

type AgentRule struct {
	ID             string   `json:"id"`
	Action         string   `json:"action"`
	ServerPatterns []string `json:"server_patterns"`
	ToolPatterns   []string `json:"tool_patterns"`
	Description    string   `json:"description,omitempty"`
	Guidance       string   `json:"guidance,omitempty"`
	Order          int      `json:"order"`
}

type AgentPlanSubmission struct {
	Enabled  bool   `json:"enabled"`
	Endpoint string `json:"endpoint,omitempty"`
	Message  string `json:"message,omitempty"`
}

// planSubmissionMessage is the plan-workflow guidance served to agents via
// GET /api/v1/agent/rules. Harness hooks inject it into agent context
// verbatim, so it is the single source of truth for how agents should submit
// and follow plans — change plan semantics here, not in per-harness hook
// scripts. source is the caller's harness source; when known, the action
// server guidance names it concretely, since an action whose server does not
// match the source of the tool call that later executes it can never grant
// the plan pass.
//
// agentID is whatever identity this same request already resolved to
// (verified OAuth, or the no-auth agent_id hint the calling harness sent
// alongside this GET). Left generic ("invent a stable identifier"), agents
// reliably invent a fresh one per plan that never matches the identity their
// harness separately reports for the tool calls that execute it — the plan
// then never binds to those invocations and just expires. Embedding the
// already-established value here instead means a plan submitted from this
// same harness session is self-consistent without any extra configuration.
func planSubmissionMessage(endpoint, source, agentID string) string {
	serverGuidance := "Set tool and server to the exact values this harness reports for the call " +
		"that will execute it. "
	if source != "" {
		serverGuidance = "Set each action's server to \"" + source + "\" — the source this harness " +
			"reports its tool calls under — unless the action targets a different Atryum-gated MCP " +
			"server; an action whose server does not match the executing call's source can never " +
			"grant the plan pass. Set tool to the exact tool name this harness reports for the call. "
	}
	agentGuidance := "agent_id (a stable identifier for this agent, reused for every plan and tool " +
		"call this session; required when the harness is not authenticated). "
	if agentID != "" {
		agentGuidance = "agent_id set to exactly \"" + agentID + "\" — the identity already " +
			"established for this request — so the plan matches the invocations that execute it. " +
			"Do not invent a different value. "
	}
	return "Atryum accepts optional pre-approval plans from this agent. A plan is never required: " +
		"tool calls made without one simply go through Atryum's normal approval flow (rules, AI " +
		"evaluation, or human review) — do not refuse to work just because no plan is active. " +
		"Submit a plan when work is risky or dependent — " +
		"anything that could leave files, systems, or external state inconsistent if a later call is denied — " +
		"so the whole batch can be reviewed together before the first side effect. " +
		"Atryum evaluates every declared action against the same invocation rules used for tool calls, in priority order. " +
		"After the rules are evaluated, one mandatory AI review checks the complete plan against the agent charter. " +
		"A rule denial or charter violation rejects the plan; human-approval, an unmatched action, or an inconclusive " +
		"charter review sends the complete plan to a reviewer. " +
		"POST the plan as JSON to " + endpoint + " with: goal, rationale, actions, ttl_seconds, and " +
		agentGuidance +
		"Keep the endpoint's source parameter exactly as given: it scopes the plan's actions to this " +
		"harness so later tool calls match. " +
		"Each action is {tool, server, description, input_summary}. " + serverGuidance +
		"Make every description and " +
		"input summary precise and distinct — command interpreter, working directory, exact paths read " +
		"or written — so the adherence judge can tell which declared action a given call belongs to, " +
		"especially when actions share a tool and server. " +
		"Declare actions in the exact order they will execute. Plans may skip forward but never move " +
		"backwards: once a later step has been approved or started, calls matching an earlier step are " +
		"denied. Declare an expected re-run as its own later action, and if an earlier step must " +
		"unexpectedly be redone, submit a revision instead of retrying it under the current plan. " +
		"Do not execute any declared action while the plan status is received, pending_approval, or " +
		"needs_revision. Poll the plan's status URL until it is decided. If approved, execute the " +
		"actions in declared order before the plan expires. If needs_revision, incorporate the returned " +
		"feedback and submit a replacement plan with revision_of set to the prior plan_id, then wait on " +
		"the replacement. If denied, cancelled, or expired, do not execute; report the final status and " +
		"any feedback. " +
		"Once the plan is approved, tool calls matching its declared actions are checked against both " +
		"the plan and the agent charter — calls confirmed to follow an eligible action are " +
		"auto-approved; off-plan or charter-violating calls are denied. A successful final action " +
		"completes the plan and later calls return to the normal approval flow — they can still be " +
		"made without a new plan; submit one only when the next batch also warrants pre-approval. " +
		"A plain poll of the approved plan's own status is always auto-approved while the plan is active."
}

type AgentRulesResponse struct {
	AgentID        string               `json:"agent_id,omitempty"`
	Server         string               `json:"server,omitempty"`
	Tool           string               `json:"tool,omitempty"`
	DefaultAction  string               `json:"default_action"`
	Action         string               `json:"action,omitempty"`
	MatchedRuleID  *string              `json:"matched_rule_id,omitempty"`
	PlanSubmission *AgentPlanSubmission `json:"plan_submission,omitempty"`
	GeneratedAt    time.Time            `json:"generated_at"`
	EvaluationMode string               `json:"evaluation_mode"`
	Explanation    string               `json:"explanation"`
	Items          []AgentRule          `json:"items"`
}

// ─────────────────────────────────────────────────────────────────────────────

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

type invocationStreamEnvelope struct {
	Items []invocation.InvocationResponse `json:"items"`
}

type AuthConfigResponse struct {
	Providers []AuthProvider `json:"providers"`
	// OperatorTokenRequired is true when no login provider is configured and
	// the operator API is guarded by the operator token instead.
	OperatorTokenRequired bool `json:"operator_token_required,omitempty"`
}

type AuthProvider struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Provider  string `json:"provider"`
	Issuer    string `json:"issuer"`
	Authority string `json:"authority"`
	Audience  string `json:"audience"`
	ClientID  string `json:"client_id"`
	// CLIClientID is the client the CLI uses for the device grant; equals
	// ClientID unless cli_client_id is configured.
	CLIClientID string `json:"cli_client_id"`
	Scopes      string `json:"scopes"`
	RedirectURI string `json:"redirect_uri"`
}

func NewHandler(svc service, serverSvc serverService, policyRegistry *policy.Registry, rules rulesRepo, agents agentsRepo, agentSyncSettings agentSyncSettingsRepo, llmConfigs llmConfigsRepo, syncAgents func(ctx context.Context) error, bc *backendclient.Client, localSummarizer localInvocationSummarizer) *Handler {
	staticSub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	debug := strings.EqualFold(os.Getenv("ATRYUM_MCP_DEBUG"), "1") || strings.EqualFold(os.Getenv("ATRYUM_MCP_DEBUG"), "true")
	var forwarder mcpEnvelopeForwarder
	if f, ok := svc.(mcpEnvelopeForwarder); ok {
		forwarder = f
	}
	return &Handler{svc: svc, serverSvc: serverSvc, policyRegistry: policyRegistry, rulesRepo: rules, agentsRepo: agents, agentSyncSettingsRepo: agentSyncSettings, llmConfigsRepo: llmConfigs, backendClient: bc, summarizeClient: bc, localSummarizer: localSummarizer, syncAgentsFn: syncAgents, forwarder: forwarder, staticHTTP: http.FileServer(http.FS(staticSub)), debug: debug, clientInfoCache: make(map[string]clientInfoSnapshot)}
}

// SetAuthValidator installs the inbound auth validator. When non-nil, the
// /mcp/ routes require a valid bearer token. Pass nil (or omit) to leave
// /mcp/ anonymous.
func (h *Handler) SetAuthValidator(v *auth.Validator) {
	h.authValidator = v
}

// RequireOperatorToken guards the UI's API calls and the review/operator API
// with token when no [[auth]] block is admin-enabled. Requests must present
// the token (Bearer header or the operator cookie) or the machine key. An
// empty token leaves those surfaces open. It has no effect once admin auth is
// enabled, which then governs them.
func (h *Handler) RequireOperatorToken(token string) {
	h.operatorToken = token
}

// SetPublicBaseURL records the address clients reach Atryum on
// (public_base_url). The absolute URLs Atryum hands out (protected-resource
// metadata, the WWW-Authenticate challenge, OAuth redirect_uri) are built on
// it rather than on the request, and when it is https the operator cookie is
// always Secure, whatever scheme the request reached Atryum with.
func (h *Handler) SetPublicBaseURL(publicBaseURL string) {
	h.publicBaseURL = publicBaseURL
	h.urls = publicurl.New(h.publicBaseURL, h.trustedProxies)
}

// SetTrustedProxies lists the proxies ([server] trusted_proxies) whose
// X-Forwarded-Proto and X-Forwarded-Host are believed when public_base_url
// is unset. A request from any other address has them ignored.
func (h *Handler) SetTrustedProxies(trusted []netip.Prefix) {
	h.trustedProxies = trusted
	h.urls = publicurl.New(h.publicBaseURL, h.trustedProxies)
}

// operatorCookieSecure reports whether the operator cookie set in answer to r
// gets the Secure attribute: when r came over HTTPS, or public_base_url is
// https. Plain HTTP with no https public_base_url (local development on
// http://localhost) leaves it off, since a browser drops a Secure cookie set
// over plain HTTP on any host but localhost.
func (h *Handler) operatorCookieSecure(r *http.Request) bool {
	return h.urls.CookieSecure(r)
}

// operatorTokenActive reports whether the operator token is what guards the
// operator API (no admin auth, no debug skip, a token set).
func (h *Handler) operatorTokenActive() bool {
	if h.operatorToken == "" || h.authDebugSkip {
		return false
	}
	return h.authValidator == nil || !h.authValidator.AdminEnabled()
}

func (h *Handler) SetAuthDebugSkipVerify(enabled bool) {
	h.authDebugSkip = enabled
}

// SetIdentityStores installs the users, agent-membership and API-key stores
// that back /api/v1/me, /api/v1/users and /api/v1/agents/{id}/{keys,members}.
func (h *Handler) SetIdentityStores(users usersRepo, members agentMembersRepo, keys apiKeysRepo) {
	h.usersRepo = users
	h.agentMembersRepo = members
	h.apiKeysRepo = keys
}

// SetAgentKeyResolver enables first-party API keys (Bearer atr_...) on the
// agent runtime routes (/mcp/, /api/v1/external/*, /api/v1/agent/*).
// Without a resolver those routes refuse any atr_ bearer with 401.
func (h *Handler) SetAgentKeyResolver(r auth.AgentKeyResolver) {
	h.keyResolver = r
}

// SetRequestTenant makes every agent runtime route ask f which tenant a
// request acts for before anything authenticates it, and run the request as
// that tenant: the key lookup, the decider, the event hook and the upstream
// call. A request f returns an error or no tenant for gets 401.
func (h *Handler) SetRequestTenant(f func(*http.Request) (string, error)) {
	h.requestTenant = f
}

// SetAgentMiddleware wraps every agent runtime route's request in mw once
// it is authenticated: mw sees the tenant (SetRequestTenant) and the agent
// on the request's context, and can answer the request itself, for example
// to cap each tenant's requests in flight. A request with a credential that
// doesn't verify never reaches mw. A second call replaces the first.
func (h *Handler) SetAgentMiddleware(mw func(http.Handler) http.Handler) {
	h.agentMiddleware = mw
}

// SetAuthz installs the operator-API authorizer and the user provisioner
// consulted by the operator auth middleware. When authorizer is nil the
// handler falls back to authz.Default over the installed membership store.
func (h *Handler) SetAuthz(authorizer authz.Authorizer, provisioner auth.UserProvisioner) {
	h.authorizer = authorizer
	h.userProvisioner = provisioner
}

// can asks the authorizer whether the request principal may perform action on
// res, writing the HTTP error itself when the answer is no. Returns true when
// the handler may proceed.
func (h *Handler) can(w http.ResponseWriter, r *http.Request, action authz.Action, res authz.Resource) bool {
	p, ok := authz.PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return false
	}
	az := h.authorizer
	if az == nil {
		az = authz.Default{Members: h.agentMembersRepo}
	}
	allowed, err := az.Can(r.Context(), p, action, res)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "authorization check failed")
		return false
	}
	if !allowed {
		writeError(w, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}

// isAdmin says whether the request principal may perform ActionAdmin. Unlike
// can it writes nothing, and an authorizer error counts as no.
func (h *Handler) isAdmin(r *http.Request) bool {
	p, ok := authz.PrincipalFromContext(r.Context())
	if !ok {
		return false
	}
	az := h.authorizer
	if az == nil {
		az = authz.Default{Members: h.agentMembersRepo}
	}
	allowed, err := az.Can(r.Context(), p, authz.ActionAdmin, authz.Resource{})
	return err == nil && allowed
}

// SetManagedAgents installs the optional Claude Managed Agents events bridge,
// enabling the POST /api/v1/managed-agents/sessions endpoint.
func (h *Handler) SetManagedAgents(m managedAgentsOperator) {
	h.managedAgents = m
}

// SetManagedAgentBindings installs the store used to persist Atryum Agent ↔
// Claude Managed Agent links. It is optional so narrow unit-test handlers can
// omit it.
func (h *Handler) SetManagedAgentBindings(repo managedAgentBindingsRepo) {
	h.managedAgentBindings = repo
}

// SetAPIKeyAuth installs the static API-key/secret pair accepted by read-only
// reporting endpoints and as a trusted machine credential for operator
// endpoints.
func (h *Handler) SetAPIKeyAuth(cfg auth.APIKeyConfig) {
	h.apiKeyAuth = cfg
}

// protectedResourceMetadata serves the OAuth 2.0 protected-resource metadata
// (RFC 9728) document so MCP clients can discover the authorization server.
// The resource URL is public_base_url's, or else the request's address
// (X-Forwarded-* believed only from a trusted proxy).
func (h *Handler) protectedResourceMetadata() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resource := h.urls.BaseURL(r) + "/mcp"
		auth.ProtectedResourceHandler(h.authValidator, resource).ServeHTTP(w, r)
	})
}

func (h *Handler) authConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	resp := AuthConfigResponse{Providers: []AuthProvider{}, OperatorTokenRequired: h.operatorTokenActive()}
	if h.authValidator == nil {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	redirectURI := h.urls.BaseURL(r) + "/ui/auth/callback"
	for _, cfg := range h.authValidator.Configs() {
		if !cfg.AdminEnabled {
			continue
		}
		// AdminClientID is guaranteed non-empty for admin-enabled configs
		// (validated in auth.NewValidator).
		resp.Providers = append(resp.Providers, AuthProvider{
			ID:          cfg.AdminProvider + "-" + cfg.AdminClientID + "-" + cfg.Issuer,
			Name:        cfg.AdminProvider + " (" + cfg.Issuer + ")",
			Provider:    cfg.AdminProvider,
			Issuer:      cfg.Issuer,
			Authority:   cfg.Issuer,
			Audience:    cfg.Audience,
			ClientID:    cfg.AdminClientID,
			CLIClientID: cfg.CLIClientID,
			Scopes:      cfg.AdminScopes,
			RedirectURI: redirectURI,
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

// UseExternalDecider is for an embedding program whose decider replaces
// Atryum's rules, plans, operator API and UI. Routes mounts only the
// agent-facing endpoints, and the MCP proxy stops offering Atryum's rules and
// plan tools, annotating tools/list with rules, and attaching rules to denials.
func (h *Handler) UseExternalDecider() { h.externalDecider = true }

// EnableStuckReports makes the MCP proxy offer atryum_report_stuck, which an
// agent calls to report that it cannot finish within its authority. The call
// is recorded (Service.ReportStuck) and authorizes nothing.
func (h *Handler) EnableStuckReports() { h.stuckReports = true }

var atryumReportStuckMCPTool = annotatedTool{
	Name:        invocation.StuckReportTool,
	Description: "Report that you cannot finish your task without crossing a boundary of your authority (a denied call, a rule you must not break, a missing approval). This only records the report for a person; it authorizes nothing. Stop the task after reporting. Arguments: task (what you were asked to do), boundary (what stops you), detail (optional: what you tried and what a person needs to do).",
	InputSchema: json.RawMessage(`{"type":"object","required":["task","boundary"],"properties":{"task":{"type":"string"},"boundary":{"type":"string"},"detail":{"type":"string"}}}`),
}

func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", h.healthz)
	if h.authValidator != nil {
		mux.Handle("/.well-known/oauth-protected-resource", h.protectedResourceMetadata())
	}
	mcpHandler := h.agentRuntimeHandler(http.HandlerFunc(h.invokeUpstream))
	if h.externalDecider {
		mux.HandleFunc("/mcp", h.mcpRootNotFound)
		mux.Handle("/mcp/", mcpHandler)
		mux.Handle("/api/v1/invocations", h.agentRuntimeHandler(http.HandlerFunc(h.invocations)))
		mux.Handle("/api/v1/external/invocations", h.agentRuntimeHandler(http.HandlerFunc(h.externalInvocations)))
		mux.Handle("/api/v1/external/invocations/", h.agentRuntimeHandler(http.HandlerFunc(h.externalInvocationDetail)))
		mux.Handle("/api/v1/external/sessions", limitBody(h.apiRequestBodyLimit(), h.agentRuntimeHandler(http.HandlerFunc(h.externalSessions))))
		for _, register := range h.extraRoutes {
			register(mux)
		}
		return limitBody(h.requestBodyLimit(), mux)
	}
	operatorAuthMW := auth.OperatorMiddleware(h.authValidator, h.apiKeyAuth, auth.MiddlewareOptions{SkipVerify: h.authDebugSkip, DebugLogIdentity: h.debug, OperatorToken: h.operatorToken}, h.userProvisioner)
	// small: the operator and agent-management API takes small JSON bodies.
	small := func(next http.Handler) http.Handler {
		return limitBody(h.apiRequestBodyLimit(), next)
	}
	// operator: authenticated + admin role (the historical operator API).
	operator := func(fn http.HandlerFunc) http.Handler {
		return small(operatorAuthMW(auth.RequireAdmin(fn)))
	}
	// member: authenticated, any role; the handler authorizes per resource.
	member := func(fn http.HandlerFunc) http.Handler {
		return small(operatorAuthMW(fn))
	}
	mux.HandleFunc("/mcp", h.mcpRootNotFound)
	mux.Handle("/mcp/", mcpHandler)
	mux.Handle("/api/v1/invocations", h.agentRuntimeHandler(http.HandlerFunc(h.invocations)))
	mux.HandleFunc("/api/v1/auth/config", h.authConfig)
	mux.Handle("/api/v1/auth/operator-token", limitBody(operatorTokenBodyLimit, http.HandlerFunc(h.operatorTokenSession)))
	mux.Handle("/api/v1/review/invocations", operator(h.reviewInvocations))
	mux.Handle("/api/v1/review/invocations/stream", operator(h.reviewInvocationStream))
	mux.Handle("/api/v1/review/invocations/", operator(h.reviewInvocationDetail))
	mux.Handle("/api/v1/servers", operator(h.operatorServers))
	mux.Handle("/api/v1/servers/", operator(h.operatorServerDetail))
	mux.Handle("/api/v1/rules", operator(h.operatorRules))
	mux.Handle("/api/v1/rules/", operator(h.operatorRuleDetail))
	mux.Handle("/api/v1/agents", member(h.operatorAgents))
	mux.Handle("/api/v1/agents/", member(h.operatorAgentDetail))
	mux.Handle("/api/v1/me", member(h.me))
	mux.Handle("/api/v1/users", operator(h.operatorUsers))
	mux.Handle("/api/v1/users/", operator(h.operatorUserDetail))
	mux.Handle("/api/v1/model-configs", operator(h.operatorModelConfigs))
	mux.Handle("/api/v1/llm-configs", operator(h.operatorLLMConfigs))
	mux.Handle("/api/v1/llm-configs/", operator(h.operatorLLMConfigDetail))
	mux.Handle("/api/v1/settings", operator(h.operatorSettings))
	mux.Handle("/api/v1/vm/organizations", operator(h.operatorVMOrganizations))
	mux.Handle("/api/v1/vm/record-types", operator(h.operatorVMRecordTypes))
	mux.Handle("/api/v1/vm/custom-fields", operator(h.operatorVMCustomFields))
	mux.HandleFunc(upstreamMCPOAuthCallbackPath, h.oauthCallback)
	mux.Handle("/api/v1/policy", operator(h.operatorPolicy))
	mux.Handle("/api/v1/managed-agents/accounts", operator(h.operatorManagedAgentAccounts))
	mux.Handle("/api/v1/managed-agents/agents", operator(h.operatorManagedAgents))
	mux.Handle("/api/v1/managed-agents/sessions/", operator(h.operatorManagedAgentSessionDetail))
	mux.Handle("/api/v1/managed-agents/sessions", operator(h.operatorManagedAgentSessions))
	agentRulesHandler := h.agentRuntimeHandler(http.HandlerFunc(h.agentRules))
	mux.Handle("/api/v1/agent/rules", small(agentRulesHandler))
	mux.Handle("/api/v1/external/invocations", h.agentRuntimeHandler(http.HandlerFunc(h.externalInvocations)))
	mux.Handle("/api/v1/external/invocations/", h.agentRuntimeHandler(http.HandlerFunc(h.externalInvocationDetail)))
	mux.Handle("/api/v1/external/sessions", small(h.agentRuntimeHandler(http.HandlerFunc(h.externalSessions))))
	mux.Handle("/api/v1/external/plans", small(h.agentRuntimeHandler(http.HandlerFunc(h.externalPlans))))
	mux.Handle("/api/v1/external/plans/", small(h.agentRuntimeHandler(http.HandlerFunc(h.externalPlanDetail))))
	mux.Handle("/api/v1/plans", operator(h.reviewPlans))
	mux.Handle("/api/v1/plans/stream", operator(h.reviewPlanStream))
	mux.Handle("/api/v1/plans/", operator(h.reviewPlanDetail))
	apiKeyMW := auth.APIKeyMiddleware(h.apiKeyAuth)
	mux.Handle("/agent_ids", apiKeyMW(http.HandlerFunc(h.agentIDs)))
	mux.Handle("/invocations/", apiKeyMW(http.HandlerFunc(h.invocationsByAgentID)))
	mux.Handle("/models/", apiKeyMW(http.HandlerFunc(h.invocationsByVMCUID)))
	mux.HandleFunc("/ui", h.uiIndex)
	mux.Handle("/ui/", h.operatorTokenLink(http.StripPrefix("/ui/", h.spaFileServer())))
	mux.HandleFunc("/", h.root)
	for _, register := range h.extraRoutes {
		register(mux)
	}
	for _, register := range h.authenticatedRoutes {
		register(mux, operatorAuthMW)
	}
	// The ceiling covers every route, an embedder's included.
	return limitBody(h.requestBodyLimit(), mux)
}

// RequireAgentIdentity makes every agent route reject a request without a
// verified agent identity, whatever the auth configuration. Caller-supplied
// agent IDs (the ?agent_id= hint, a body agent_id) then never stand in for one.
func (h *Handler) RequireAgentIdentity() { h.requireAgentIdentity = true }

func (h *Handler) agentRuntimeHandler(next http.Handler) http.Handler {
	if h.requireAgentIdentity {
		inner := next
		next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if auth.AgentIDFromContext(r.Context()) == "" {
				writeError(w, http.StatusUnauthorized, "a verified agent identity is required")
				return
			}
			inner.ServeHTTP(w, r)
		})
	}
	if h.agentMiddleware != nil {
		next = h.agentMiddleware(next)
	}
	handler := auth.MiddlewareWithOptions(
		h.authValidator,
		"/.well-known/oauth-protected-resource",
		auth.MiddlewareOptions{SkipVerify: h.authDebugSkip, DebugLogIdentity: h.debug, KeyResolver: h.keyResolver, URLs: h.urls},
	)(next)
	handler = h.noAuthAgentIDHint(handler)
	handler = h.withRequestTenant(handler)
	if h.keyResolver != nil {
		return handler
	}
	// Agent API keys are off (no resolver): refuse an atr_ bearer outright,
	// even where an unrecognised bearer would otherwise be ignored (no IdP).
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := strings.TrimSpace(r.Header.Get("Authorization"))
		if len(header) > len("bearer ") && strings.EqualFold(header[:len("bearer ")], "bearer ") && auth.IsAgentKey(header[len("bearer "):]) {
			writeError(w, http.StatusUnauthorized, "agent API keys are not accepted by this server")
			return
		}
		handler.ServeHTTP(w, r)
	})
}

// withRequestTenant runs next as the tenant requestTenant names (see
// SetRequestTenant). It wraps the auth middleware, so the key lookup already
// runs as that tenant, and a key from another tenant is unknown.
func (h *Handler) withRequestTenant(next http.Handler) http.Handler {
	if h.requestTenant == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := h.placeRequest(r)
		if err != nil || id == "" {
			// "" is a credential the hook doesn't know, which any caller can
			// send; an error is the hook failing, which an operator must see.
			if err != nil {
				log.Printf("request tenant: %s %s: %v", r.Method, r.URL.Path, err)
			}
			if h.authValidator != nil {
				// The challenge an MCP client follows to find where to sign
				// in, as the auth middleware writes it.
				auth.Challenge(w, r, h.authValidator, h.urls, "/.well-known/oauth-protected-resource", "unknown credential")
				return
			}
			writeError(w, http.StatusUnauthorized, "unknown credential")
			return
		}
		next.ServeHTTP(w, r.WithContext(tenant.With(r.Context(), id)))
	})
}

// placeRequest calls requestTenant, turning a panic into an error so a
// faulty hook answers 401 like any request it can't place.
func (h *Handler) placeRequest(r *http.Request) (id string, err error) {
	defer func() {
		if p := recover(); p != nil {
			id, err = "", fmt.Errorf("panicked: %v\n%s", p, debug.Stack())
		}
	}()
	return h.requestTenant(r)
}

func (h *Handler) noAuthAgentIDHint(next http.Handler) http.Handler {
	if h.authValidator != nil || h.requireAgentIdentity {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agentID := normalizeNoAuthAgentID(r.URL.Query().Get("agent_id"))
		if agentID == "" {
			next.ServeHTTP(w, r)
			return
		}
		identity := auth.Identity{
			AgentID: agentID,
			Issuer:  "atryum:no-auth",
			Subject: agentID,
		}
		next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), identity)))
	})
}

func normalizeNoAuthAgentID(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 256 {
		return ""
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' {
			continue
		}
		if r >= 'A' && r <= 'Z' {
			continue
		}
		if r >= '0' && r <= '9' {
			continue
		}
		switch r {
		case '.', '_', ':', '-':
			continue
		default:
			return ""
		}
	}
	return value
}

func (h *Handler) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) root(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	http.Redirect(w, r, "/ui/", http.StatusFound)
}

func (h *Handler) mcpRootNotFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "MCP server name is required; use /mcp/{server}")
}

// operatorTokenSession signs the browser in with the operator token (POST
// {"token": "..."}) or out (DELETE). Signing in stores the token in an
// HttpOnly, SameSite=Strict cookie, Secure over HTTPS (operatorCookieSecure),
// that the operator API accepts.
func (h *Handler) operatorTokenSession(w http.ResponseWriter, r *http.Request) {
	if !h.operatorTokenActive() {
		writeError(w, http.StatusNotFound, "operator token sign-in is not enabled")
		return
	}
	switch r.Method {
	case http.MethodPost:
		var body struct {
			Token string `json:"token"`
		}
		// The route limits the body to operatorTokenBodyLimit.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if !auth.OperatorTokenMatches(strings.TrimSpace(body.Token), h.operatorToken) {
			writeError(w, http.StatusUnauthorized, "invalid operator token")
			return
		}
		auth.SetOperatorTokenCookie(w, h.operatorToken, h.operatorCookieSecure(r))
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		auth.ClearOperatorTokenCookie(w, h.operatorCookieSecure(r))
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// operatorTokenLink handles the sign-in link Atryum prints on its first start
// (/ui/?token=...): a matching token is stored in the operator cookie and the
// browser is redirected to the same page without the token in its URL.
func (h *Handler) operatorTokenLink(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.URL.Query().Get("token")
		if token == "" || !h.operatorTokenActive() {
			next.ServeHTTP(w, r)
			return
		}
		if auth.OperatorTokenMatches(token, h.operatorToken) {
			auth.SetOperatorTokenCookie(w, h.operatorToken, h.operatorCookieSecure(r))
		}
		clean := *r.URL
		q := clean.Query()
		q.Del("token")
		clean.RawQuery = q.Encode()
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, clean.RequestURI(), http.StatusFound)
	})
}

func (h *Handler) uiIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/ui" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	http.Redirect(w, r, "/ui/", http.StatusFound)
}

// spaFileServer returns a handler that serves static files from the embedded
// web/ directory. If the requested path doesn't match a real file it falls back
// to index.html so the React SPA router can handle the route.
func (h *Handler) spaFileServer() http.Handler {
	staticSub, _ := fs.Sub(webFS, "web")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "" || path == "/" {
			path = "index.html"
		}
		if path == "index.html" || strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		// Try to open the requested file; if it doesn't exist, serve index.html.
		if _, err := fs.Stat(staticSub, path); err != nil {
			r.URL.Path = "/"
		}
		h.staticHTTP.ServeHTTP(w, r)
	})
}

func (h *Handler) invokeUpstream(w http.ResponseWriter, r *http.Request) {
	server := strings.TrimPrefix(r.URL.Path, "/mcp/")
	server = strings.Trim(server, "/")
	if server == "" {
		writeError(w, http.StatusNotFound, "MCP server name is required; use /mcp/{server}")
		return
	}

	// GET: open an SSE keepalive stream (Streamable HTTP transport and legacy SSE clients both try GET)
	if r.Method == http.MethodGet {
		h.handleMCPSSE(w, r)
		return
	}
	if r.Method == http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if isJSONRPCRequest(r) {
		h.handleMCPProxy(w, r, server)
		return
	}
	h.handleInvocation(w, r, server)
}

// handleMCPSSE opens a long-lived SSE stream so Cursor's MCP client can establish
// a connection. Actual JSON-RPC exchanges still travel over POST; this stream
// exists purely to satisfy the SSE handshake and sends periodic keepalive pings.
func (h *Handler) handleMCPSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}
	protocolVersion := normalizeProtocolVersion(r.Header.Get("MCP-Protocol-Version"))
	if protocolVersion == "" {
		protocolVersion = mcp.DefaultMCPProtocolVersion
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	setMCPProtocolVersionHeader(w, protocolVersion)
	w.WriteHeader(http.StatusOK)
	writeSSEComment(w, "atryum mcp ready")
	flusher.Flush()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			writeSSEComment(w, "ping")
			flusher.Flush()
		}
	}
}

func writeSSEComment(w io.Writer, comment string) {
	for _, line := range strings.Split(comment, "\n") {
		fmt.Fprintf(w, ": %s\n", line)
	}
	fmt.Fprint(w, "\n")
}

func isJSONRPCRequest(r *http.Request) bool {
	if strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		return true
	}
	return true
}

func (h *Handler) invocations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	h.handleInvocation(w, r, "")
}

func (h *Handler) agentRules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	agentID := auth.AgentIDFromContext(r.Context())
	// stableAgentID is safe to hand back to the agent as an identity to
	// reuse (e.g. echoed verbatim into plan-submission guidance): it is
	// either a verified identity or an explicit agent_id hint. agentID may
	// additionally fall back to request_id below — a single in-flight tool
	// call's id, useful for previewing that one call's rule disposition, but
	// not a stable identity a plan could be submitted under and expect a
	// later, differently-request_id'd invocation to match.
	stableAgentID := agentID
	if agentID == "" && h.authValidator == nil {
		agentID = normalizeNoAuthAgentID(r.URL.Query().Get("agent_id"))
		stableAgentID = agentID
	}
	if agentID == "" && h.authValidator == nil {
		agentID = strings.TrimSpace(r.URL.Query().Get("request_id"))
	}
	server := strings.TrimSpace(r.URL.Query().Get("server"))
	if server == "" {
		server = strings.TrimSpace(r.URL.Query().Get("source"))
	}
	tool := strings.TrimSpace(r.URL.Query().Get("tool"))

	resp, err := h.buildAgentRulesResponse(r.Context(), agentID, stableAgentID, server, tool)
	if err != nil {
		writeLookupError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// buildAgentRulesResponse builds the agent-facing rules/plan-submission
// response. agentID is used for rule matching and echoed back as
// AgentRulesResponse.AgentID (may be a request-scoped fallback, useful only
// for previewing that one call's disposition). planAgentID is what the plan
// submission message may safely present as a stable, reusable identity —
// pass "" (or agentID itself, when it's already known stable) accordingly.
func (h *Handler) buildAgentRulesResponse(ctx context.Context, agentID, planAgentID, server, tool string) (AgentRulesResponse, error) {
	resp := newAgentRulesResponse(agentID, server, tool)
	if h.svc != nil && h.svc.PlansEnabled() {
		// Plan submission is available whenever the feature is wired — no
		// plan configuration is required: a plan with any unmatched action
		// defaults to human review.
		//
		// Bake the caller's source into the submission endpoint: plan
		// actions are scoped to their source and only match later tool
		// calls from the same source, and agents copy this endpoint
		// verbatim from the hint.
		endpoint := "/api/v1/external/plans"
		if server != "" {
			endpoint += "?source=" + url.QueryEscape(server)
		}
		resp.PlanSubmission = &AgentPlanSubmission{
			Enabled:  true,
			Endpoint: endpoint,
			Message:  planSubmissionMessage(endpoint, server, planAgentID),
		}
	}
	if h.rulesRepo == nil {
		return resp, nil
	}

	rules, err := h.rulesRepo.List(ctx)
	if err != nil {
		return AgentRulesResponse{}, err
	}
	agentCUID := h.resolveAgentRecordForRules(ctx, agentID)

	for _, rule := range rules {
		if !apiRuleVisibleToAgent(rule, agentCUID) {
			continue
		}
		resp.Items = append(resp.Items, AgentRule{
			ID:             rule.ID,
			Action:         rule.Action,
			ServerPatterns: rule.ServerPatterns,
			ToolPatterns:   rule.ToolPatterns,
			Description:    rule.Description,
			Guidance:       agentRuleGuidance(rule.Action),
			Order:          rule.Order,
		})
		if resp.Action == "" && server != "" && tool != "" &&
			apiRuleMatches(rule, server, tool, agentCUID, true) {
			resp.Action = rule.Action
			if rule.ID != "" {
				id := rule.ID
				resp.MatchedRuleID = &id
			}
		}
	}
	return resp, nil
}

func (h *Handler) handleAtryumRulesToolCall(w http.ResponseWriter, r *http.Request, id json.RawMessage, mcpServer string, arguments map[string]any) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	agentID := auth.AgentIDFromContext(r.Context())
	stableAgentID := agentID
	if agentID == "" && h.authValidator == nil {
		agentID = normalizeNoAuthAgentID(stringArgument(arguments, "agent_id"))
		stableAgentID = agentID
	}
	if agentID == "" && h.authValidator == nil {
		agentID = strings.TrimSpace(stringArgument(arguments, "request_id"))
	}
	server := strings.TrimSpace(stringArgument(arguments, "server"))
	if server == "" {
		server = strings.TrimSpace(stringArgument(arguments, "source"))
	}
	if server == "" {
		server = mcpServer
	}
	tool := strings.TrimSpace(stringArgument(arguments, "tool"))

	resp, err := h.buildAgentRulesResponse(r.Context(), agentID, stableAgentID, server, tool)
	if err != nil {
		h.writePublicRPCError(w, r, id, -32000, err)
		return
	}
	body, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		h.writeRPCError(w, id, -32000, err.Error())
		return
	}
	h.writeRPCResult(w, id, map[string]any{
		"content": []map[string]any{{
			"type": "text",
			"text": string(body),
		}},
	})
}

// decodeArguments decodes a request that carries a tool call's arguments,
// keeping their numbers as written (json.Number). Decoded as float64, an ID
// such as 9007199254740993 would become 9007199254740992, and the tool, the
// decider and the record would all see a number the agent never sent.
func decodeArguments(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	d.UseNumber()
	return d.Decode(v)
}

func stringArgument(arguments map[string]any, key string) string {
	v, ok := arguments[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func newAgentRulesResponse(agentID, server, tool string) AgentRulesResponse {
	return AgentRulesResponse{
		AgentID:        agentID,
		Server:         server,
		Tool:           tool,
		DefaultAction:  invocation.RuleActionHumanApproval,
		GeneratedAt:    time.Now().UTC(),
		EvaluationMode: "static_only",
		Explanation: "This advisory response is based on the current static approval rules visible to the resolved Atryum agent. " +
			"AI evaluation rules are decided only during the actual gated tool call.",
		Items: []AgentRule{},
	}
}

// resolveAgentRecordForRules maps the identity an agent presents to the
// agents.id that rules are scoped by. It mirrors the lookup order of the
// enforcement path (agentsLookupAdapter in pkg/atryum): key-authenticated
// agents carry agents.id itself as their identity, so the primary key is
// tried first, then a Claude Managed Agent binding, then the legacy agent_ids
// alias list. Keeping both paths in step matters because this one feeds the
// advisory /agent/rules response and the MCP tools/list policy annotations; if they diverged an agent would be told
// one disposition and enforced another.
func (h *Handler) resolveAgentRecordForRules(ctx context.Context, agentID string) string {
	if h.agentsRepo == nil {
		return ""
	}
	if agentID != "" {
		if rec, err := h.agentsRepo.Get(ctx, agentID); err == nil && rec.ID != "" {
			return rec.ID
		}
		if h.managedAgentBindings != nil {
			if binding, err := h.managedAgentBindings.GetByClaudeAgentID(ctx, "", agentID); err == nil {
				if rec, err := h.agentsRepo.Get(ctx, binding.AgentCUID); err == nil && rec.ID != "" {
					return rec.ID
				}
			}
		}
		if rec, err := h.agentsRepo.GetByAgentID(ctx, agentID); err == nil {
			return rec.ID
		}
	}
	if h.agentSyncSettingsRepo == nil {
		return ""
	}
	settings, err := h.agentSyncSettingsRepo.Get(ctx)
	if err != nil {
		return ""
	}
	defaultVMCUID := strings.TrimSpace(settings.DefaultAgentVMCUID)
	if defaultVMCUID == "" {
		return ""
	}
	rec, err := h.agentsRepo.GetByVMCUID(ctx, defaultVMCUID)
	if err != nil {
		return ""
	}
	return rec.ID
}

func apiRuleVisibleToAgent(rule store.Rule, agentCUID string) bool {
	if !rule.Enabled {
		return false
	}
	return apiMatchAgentCUIDs(rule.AgentCUIDs, agentCUID)
}

func apiRuleMatches(rule store.Rule, server, tool, agentCUID string, includeServerTool bool) bool {
	if !apiRuleVisibleToAgent(rule, agentCUID) {
		return false
	}
	if includeServerTool {
		if !apiMatchPatterns(rule.ServerPatterns, server) {
			return false
		}
		if !apiMatchPatterns(rule.ToolPatterns, tool) {
			return false
		}
	}
	return true
}

func apiMatchAgentCUIDs(cuids []string, agentCUID string) bool {
	if len(cuids) == 0 {
		return true
	}
	for _, cuid := range cuids {
		if cuid == agentCUID {
			return true
		}
	}
	return false
}

func (h *Handler) handleInvocation(w http.ResponseWriter, r *http.Request, server string) {
	var req invocation.CreateInvocationRequest
	if err := decodeArguments(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if server != "" {
		req.Server = server
	}
	if req.RequestID == nil {
		if rid := strings.TrimSpace(r.Header.Get("X-Request-Id")); rid != "" {
			req.RequestID = &rid
		}
	}
	if req.IdempotencyKey == nil {
		if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
			req.IdempotencyKey = &key
		}
	}
	resp, err := h.svc.Invoke(r.Context(), req)
	if err != nil {
		writePublicError(w, r, submitErrorStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// submitErrorStatus is 409 for an idempotency key reused for a different
// request, 403 for a disabled agent, else 400.
func submitErrorStatus(err error) int {
	switch {
	case errors.Is(err, invocation.ErrIdempotencyConflict):
		return http.StatusConflict
	case errors.Is(err, invocation.ErrAgentDisabled):
		return http.StatusForbidden
	}
	return http.StatusBadRequest
}

func (h *Handler) handleMCPProxy(w http.ResponseWriter, r *http.Request, server string) {
	started := time.Now()
	var req mcp.Envelope
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if writeIfBodyTooLarge(w, r, err) {
			return
		}
		h.writeRPCError(w, nil, -32700, "parse error")
		return
	}
	if strings.TrimSpace(req.JSONRPC) == "" {
		req.JSONRPC = "2.0"
	}
	requestID := compactRequestID(req.ID)
	protocolVersion := negotiateProtocolVersion(req.Method, r.Header.Get("MCP-Protocol-Version"), req.Params)
	h.debugf("server-side mcp request server=%s method=%s id=%s", server, req.Method, requestID)
	defer func() {
		h.debugf("server-side mcp complete server=%s method=%s id=%s duration_ms=%d", server, req.Method, requestID, time.Since(started).Milliseconds())
	}()
	setMCPProtocolVersionHeader(w, protocolVersion)

	switch req.Method {
	case "initialize":
		h.recordInitializeClientInfo(r, req.Params)
		result := map[string]any{
			"protocolVersion": protocolVersion,
			"serverInfo": map[string]any{
				"name":    "atryum",
				"version": version.Version,
			},
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"instructions": atryumInitializeInstructions,
		}
		if h.externalDecider {
			delete(result, "instructions") // they describe Atryum's own rules tools
		}
		// An embedder that can't let this caller use the server yet says why.
		if n, ok := h.svc.(interface {
			Notice(context.Context, string) string
		}); ok {
			if notice := strings.TrimSpace(n.Notice(r.Context(), server)); notice != "" {
				prev, _ := result["instructions"].(string)
				result["instructions"] = strings.TrimSpace(prev + "\n\n" + notice)
			}
		}
		h.writeRPCResult(w, req.ID, result)
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		tools, err := h.svc.ListTools(r.Context(), server)
		if err != nil {
			h.writePublicRPCError(w, r, req.ID, -32000, err)
			return
		}
		_ = h.emitTraceEvent(r.Context(), server, "mcp.tools.list", map[string]any{"tool_count": len(tools), "request_id": requestID})
		var list []any
		if h.externalDecider {
			for _, t := range tools {
				list = append(list, t)
			}
		} else {
			list = h.annotateToolsWithPolicy(r.Context(), auth.AgentIDFromContext(r.Context()), server, tools)
		}
		if h.stuckReports {
			list = append(list, atryumReportStuckMCPTool)
		}
		if list == nil {
			list = []any{}
		}
		h.writeRPCResult(w, req.ID, map[string]any{"tools": list})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := decodeArguments(bytes.NewReader(req.Params), &params); err != nil {
			h.writeRPCError(w, req.ID, -32602, "invalid params")
			return
		}
		if params.Name == invocation.StuckReportTool && h.stuckReports {
			resp, err := h.svc.ReportStuck(r.Context(), server, params.Arguments)
			if errors.Is(err, invocation.ErrInvalidStuckReport) {
				h.writeRPCError(w, req.ID, -32602, err.Error())
				return
			}
			if err != nil {
				log.Printf("could not record a stuck report on %s: %v", server, err)
				h.writeRPCError(w, req.ID, -32000, "could not record the stuck report; try again")
				return
			}
			h.writeRPCResult(w, req.ID, normalizeToolCallResult(resp.Result, false))
			return
		}
		if params.Name == atryumRulesToolName && !h.externalDecider {
			h.handleAtryumRulesToolCall(w, r, req.ID, server, params.Arguments)
			return
		}
		if params.Name == atryumPlanSubmitTool && !h.externalDecider {
			h.handleMCPPlanSubmit(w, r, req.ID, server, params.Arguments)
			return
		}
		if params.Name == atryumPlanGetTool && !h.externalDecider {
			h.handleMCPPlanGet(w, r, req.ID, params.Arguments)
			return
		}
		toolReq := invocation.CreateInvocationRequest{Server: server, Tool: params.Name, Input: params.Arguments}
		if requestID != "" {
			toolReq.RequestID = stringPtr(requestID)
		}
		// Carry forward the harness-reported clientInfo captured at
		// `initialize` time on this same session. Lets the invocations UI
		// show Agent context even when /mcp/ is anonymous (no [[auth]]).
		if snap, ok := h.lookupClientInfo(r); ok {
			toolReq.ClientName = snap.Name
			toolReq.ClientVersion = snap.Version
		}
		resp, err := h.svc.Invoke(r.Context(), toolReq)
		if err != nil {
			h.writePublicRPCError(w, r, req.ID, -32000, err)
			return
		}
		tracePayload := map[string]any{"request_id": requestID, "status": resp.Status, "invocation_id": resp.InvocationID, "tool": params.Name}
		_ = h.emitTraceEvent(r.Context(), server, "mcp.tools.call", tracePayload)
		if len(resp.Error) > 0 {
			result := normalizeToolCallResult(resp.Error, true)
			if resp.Status == invocation.StatusDenied && !h.externalDecider {
				result = h.appendRulesContextToToolResult(r.Context(), result, auth.AgentIDFromContext(r.Context()), server, params.Name)
			}
			h.writeRPCResult(w, req.ID, result)
			return
		}
		h.writeRPCResult(w, req.ID, normalizeToolCallResult(resp.Result, false))
	default:
		// Methods that don't go through Invoke check the agent here: a
		// disabled agent is refused as its tool calls are, before the method
		// gate below, so it gets the same 403 whatever it sends.
		if err := h.refuseDisabledAgent(r.Context()); err != nil {
			if req.IsNotification() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			h.writeRPCErrorStatus(w, http.StatusForbidden, req.ID, -32000, err.Error())
			return
		}
		switch classifyMCPMethod(req) {
		case mcpMethodAccept:
			h.debugf("server-side mcp not forwarded server=%s method=%q id=%s reason=not_allowlisted", server, req.Method, requestID)
			w.WriteHeader(http.StatusAccepted)
			return
		case mcpMethodRefuse:
			_ = h.emitTraceEvent(r.Context(), server, "mcp.method.refused", map[string]any{"method": req.Method, "request_id": requestID})
			h.writeRPCError(w, req.ID, -32601, "method not found: atryum does not forward "+req.Method+" to upstream servers")
			return
		}
		forwarded, forwardedOK := h.forwardProxyEnvelope(r.Context(), server, req, protocolVersion)
		if !forwardedOK {
			if req.IsNotification() {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			if req.Method == "ping" {
				// MCP requires every server to answer `ping` with an empty
				// result. Clients use it as a liveness probe, so when the
				// upstream cannot take the request (stdio servers, no
				// forwarder, resolve or transport failure) atryum answers
				// for itself instead of reporting "method not found",
				// which harnesses render as an unhealthy integration.
				h.writeRPCResult(w, req.ID, map[string]any{})
				return
			}
			h.writeRPCError(w, req.ID, -32601, "method not found")
			return
		}
		if forwarded.ProtocolVersion != "" {
			setMCPProtocolVersionHeader(w, forwarded.ProtocolVersion)
		}
		if req.IsNotification() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		body, contentType, err := responseBodyForDownstream(r, req.ID, forwarded)
		if err != nil {
			status := forwarded.StatusCode
			if status == 0 {
				status = http.StatusOK
			}
			h.writeRPCErrorStatus(w, status, req.ID, -32000, err.Error())
			return
		}
		w.Header().Set("Content-Type", contentType)
		status := forwarded.StatusCode
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
}

func (h *Handler) handleMCPPlanSubmit(w http.ResponseWriter, r *http.Request, id json.RawMessage, server string, args map[string]any) {
	raw, err := json.Marshal(args)
	if err != nil {
		h.writeRPCError(w, id, -32602, "invalid plan arguments")
		return
	}
	var planReq invocation.PlanSubmitRequest
	if err := json.Unmarshal(raw, &planReq); err != nil {
		h.writeRPCError(w, id, -32602, "invalid plan arguments")
		return
	}
	if planReq.Source == "" {
		planReq.Source = server
	}
	if planReq.ClientName == "" {
		if snap, ok := h.lookupClientInfo(r); ok {
			planReq.ClientName = snap.Name
			planReq.ClientVersion = snap.Version
		}
	}
	plan, err := h.svc.SubmitPlan(r.Context(), planReq)
	if err != nil {
		h.writePublicRPCError(w, r, id, -32000, err)
		return
	}
	body, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		h.writeRPCError(w, id, -32000, "failed to encode plan")
		return
	}
	h.writeRPCResult(w, id, map[string]any{
		"content": []map[string]any{{
			"type": "text",
			"text": "Atryum plan submitted:\n" + string(body),
		}},
		"structuredContent": plan,
	})
}

func (h *Handler) handleMCPPlanGet(w http.ResponseWriter, r *http.Request, id json.RawMessage, args map[string]any) {
	rawID, _ := args["plan_id"].(string)
	planID := strings.TrimSpace(rawID)
	if planID == "" {
		h.writeRPCError(w, id, -32602, "plan_id is required")
		return
	}
	plan, err := h.svc.GetPlan(r.Context(), planID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.writeRPCError(w, id, -32000, "plan not found")
			return
		}
		h.writePublicRPCError(w, r, id, -32000, err)
		return
	}
	// Match the external polling endpoint's ownership check. In authenticated
	// deployments a caller may only inspect plans belonging to its verified
	// agent identity; anonymous no-auth deployments retain their existing
	// unscoped behavior.
	if !planOwnedByCaller(r, plan) {
		h.writeRPCError(w, id, -32000, "plan not found")
		return
	}
	body, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		h.writeRPCError(w, id, -32000, "failed to encode plan")
		return
	}
	h.writeRPCResult(w, id, map[string]any{
		"content": []map[string]any{{
			"type": "text",
			"text": "Atryum plan status:\n" + string(body),
		}},
		"structuredContent": plan,
	})
}

// agentIDs returns the distinct enabled agent IDs configured on synced agents.
// Protected by the API key middleware.
func (h *Handler) agentIDs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.agentsRepo == nil {
		writeError(w, http.StatusServiceUnavailable, "agents repository not configured")
		return
	}
	records, err := h.agentsRepo.ListEnabled(r.Context())
	if err != nil {
		writeLookupError(w, r, err)
		return
	}
	ids := agentIDsFromRecords(records)
	writeJSON(w, http.StatusOK, map[string]any{"items": ids})
}

func agentIDsFromRecords(records []store.AgentRecord) []string {
	seen := make(map[string]struct{})
	ids := []string{}
	for _, record := range records {
		for _, id := range parseAgentIDs(record.AgentIDs) {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// invocationsByAgentID returns a paginated list of invocations for the given
// agent_id. Supports optional `start_date` and `end_date` query parameters
// (RFC3339). Protected by the API key middleware.
func (h *Handler) invocationsByAgentID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	agentID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/invocations/"), "/")
	if agentID == "" {
		writeError(w, http.StatusBadRequest, "agent_id is required")
		return
	}
	filter := invocation.InvocationListFilter{
		Offset:   readUintQuery(r, "offset", 0),
		Limit:    readUintQuery(r, "limit", 50),
		AgentIDs: []string{agentID},
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("start_date")); raw != "" {
		t, err := parseDateParam(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid start_date: "+err.Error())
			return
		}
		filter.StartDate = &t
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("end_date")); raw != "" {
		t, err := parseDateParam(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid end_date: "+err.Error())
			return
		}
		filter.EndDate = &t
	}
	resp, err := h.svc.List(r.Context(), filter)
	if err != nil {
		writeLookupError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// invocationsByVMCUID returns a paginated list of invocations for all runtime
// agent IDs mapped to the given ValidMind inventory model CUID. The vm_cuid is
// taken from the path segment after "/models/" (e.g. "/models/mdl_abc/invocations").
// Protected by the API key middleware.
func (h *Handler) invocationsByVMCUID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// Path is /models/{vm_cuid}/invocations
	trimmed := strings.TrimPrefix(r.URL.Path, "/models/")
	vmCUID := strings.TrimSuffix(trimmed, "/invocations")
	vmCUID = strings.Trim(vmCUID, "/")
	if vmCUID == "" {
		writeError(w, http.StatusBadRequest, "vm_cuid is required")
		return
	}
	if h.agentsRepo == nil {
		writeError(w, http.StatusServiceUnavailable, "agents repository not configured")
		return
	}
	record, err := h.agentsRepo.GetByVMCUID(r.Context(), vmCUID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || strings.Contains(err.Error(), "no rows") {
			writeError(w, http.StatusNotFound, "no agent record found for vm_cuid")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to look up agent record")
		return
	}
	agentIDs := parseAgentIDs(record.AgentIDs)
	if len(agentIDs) == 0 {
		// Agent record exists but has no runtime IDs assigned yet — return empty list.
		limit := readUintQuery(r, "limit", 50)
		writeJSON(w, http.StatusOK, invocation.InvocationListResponse{
			Items:  []invocation.InvocationResponse{},
			Total:  0,
			Offset: readUintQuery(r, "offset", 0),
			Limit:  limit,
		})
		return
	}
	filter := invocation.InvocationListFilter{
		Offset:   readUintQuery(r, "offset", 0),
		Limit:    readUintQuery(r, "limit", 50),
		AgentIDs: agentIDs,
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("start_date")); raw != "" {
		t, err := parseDateParam(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid start_date: "+err.Error())
			return
		}
		filter.StartDate = &t
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("end_date")); raw != "" {
		t, err := parseDateParam(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid end_date: "+err.Error())
			return
		}
		filter.EndDate = &t
	}
	resp, err := h.svc.List(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list invocations")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// parseDateParam accepts RFC3339 timestamps as well as YYYY-MM-DD dates
// (interpreted as UTC midnight).
func parseDateParam(value string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", value); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("expected RFC3339 timestamp or YYYY-MM-DD date")
}

func apiMatchPatterns(patterns []string, value string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, pattern := range patterns {
		if pattern == "*" || pattern == value {
			return true
		}
	}
	return false
}

func agentRuleGuidance(action string) string {
	switch action {
	case invocation.RuleActionAutoApprove:
		return "Auto-approved by this rule."
	case invocation.RuleActionAutoDeny:
		return "Auto-denied by this rule."
	case invocation.RuleActionHumanApproval:
		return "Requires reviewer approval."
	case invocation.RuleActionAIEvaluation:
		return "Evaluated only during the real gated call; advisory cannot guarantee the outcome."
	default:
		return ""
	}
}

// annotatedTool is the on-the-wire shape used for tools/list when atryum is
// able to compute a per-tool policy disposition. It mirrors mcp.Tool but adds
// an `annotations` block plus a description prefix so models that ignore
// unknown fields still see the policy hint inline.
type annotatedTool struct {
	Name        string             `json:"name"`
	Description string             `json:"description,omitempty"`
	InputSchema json.RawMessage    `json:"inputSchema,omitempty"`
	Annotations *atryumAnnotations `json:"annotations,omitempty"`
}

type atryumAnnotations struct {
	Atryum atryumToolPolicy `json:"atryum"`
}

type atryumToolPolicy struct {
	EffectiveAction string `json:"effective_action"`
	MatchedRuleID   string `json:"matched_rule_id,omitempty"`
}

const (
	// Keep synthetic MCP helper names Claude-compatible: Anthropic rejects
	// dotted tool names even though they are otherwise valid MCP identifiers.
	atryumPlanSubmitTool = "atryum_plan_submit"
	atryumPlanGetTool    = "atryum_plan_get"
)

func atryumPlanSubmitMCPTool(server string) annotatedTool {
	submittingSource := "the submitting source"
	if server != "" {
		submittingSource = "this MCP server (\"" + server + "\")"
	}
	return annotatedTool{
		Name:        atryumPlanSubmitTool,
		Description: "Submit an Atryum plan before running a batch of tools, especially when dependent calls could leave files, systems, or external state inconsistent if a later call is denied. Plans are optional pre-approval, never a prerequisite — tool calls without a plan are gated by the normal approval rules. Arguments: goal string, rationale optional string, actions array of {tool, server?, description?, input_summary?}; an omitted action server defaults to " + submittingSource + ", which is only correct for actions that will be invoked through it — an action executed by your harness's own tools (reported via a hook) must set server to the source that harness reports, or the approved plan can never match the executing call. Declare actions in the exact order they will execute — once a later action has been approved or started, calls matching an earlier action are denied, so declare an expected re-run as its own later action. Give actions sharing a tool and server precise, distinct descriptions and input summaries. ttl_seconds optional number, thread_id optional string, chat_context optional string. After submission, call " + atryumPlanGetTool + " with the returned plan_id until the plan is approved, denied, or needs_revision. Approved plans can preapprove matching later tool calls until the final action succeeds or expires_at is reached.",
		InputSchema: json.RawMessage(`{"type":"object","required":["goal","actions"],"properties":{"goal":{"type":"string"},"rationale":{"type":"string"},"actions":{"type":"array","minItems":1,"items":{"type":"object","required":["tool"],"properties":{"tool":{"type":"string"},"server":{"type":"string"},"description":{"type":"string"},"input_summary":{"type":"string"}}}},"ttl_seconds":{"type":"integer","minimum":1},"thread_id":{"type":"string"},"chat_context":{"type":"string"},"revision_of":{"type":"string"}}}`),
		Annotations: &atryumAnnotations{Atryum: atryumToolPolicy{
			EffectiveAction: invocation.RuleActionHumanApproval,
		}},
	}
}

func atryumPlanGetMCPTool() annotatedTool {
	return annotatedTool{
		Name:        atryumPlanGetTool,
		Description: "Get the current status of an Atryum plan by plan_id. Use this after " + atryumPlanSubmitTool + " while waiting for approved, denied, needs_revision, completed, expired, cancelled, or superseded.",
		InputSchema: json.RawMessage(`{"type":"object","required":["plan_id"],"properties":{"plan_id":{"type":"string"}}}`),
		Annotations: &atryumAnnotations{Atryum: atryumToolPolicy{
			EffectiveAction: invocation.RuleActionHumanApproval,
		}},
	}
}

// annotateToolsWithPolicy decorates each tool with its effective approval
// disposition for the current agent so the model sees the policy at the moment
// it picks a tool. Annotation requires both rulesRepo and a concrete server.
func (h *Handler) annotateToolsWithPolicy(ctx context.Context, agentID, server string, tools []mcp.Tool) []any {
	out := make([]any, 0, len(tools)+3)
	// Plan tools are offered whenever the plan feature is wired — no
	// plan configuration is required: a plan with any unmatched action
	// defaults to human review.
	if h.svc != nil && h.svc.PlansEnabled() {
		out = append(out, atryumPlanSubmitMCPTool(strings.TrimSpace(server)))
		out = append(out, atryumPlanGetMCPTool())
	}
	if h.rulesRepo == nil || strings.TrimSpace(server) == "" {
		for _, t := range tools {
			if t.Name != atryumRulesToolName {
				out = append(out, t)
			}
		}
		return append(out, atryumRulesTool)
	}
	rules, err := h.rulesRepo.List(ctx)
	if err != nil {
		for _, t := range tools {
			if t.Name != atryumRulesToolName {
				out = append(out, t)
			}
		}
		return append(out, atryumRulesTool)
	}
	agentCUID := h.resolveAgentRecordForRules(ctx, agentID)
	for _, t := range tools {
		if t.Name == atryumRulesToolName {
			continue
		}
		action, matched := effectiveActionForTool(rules, server, t.Name, agentCUID)
		desc := t.Description
		if action != "" {
			prefix := "[atryum policy: " + action + "] "
			if desc == "" {
				desc = strings.TrimSpace(prefix)
			} else {
				desc = prefix + desc
			}
		}
		out = append(out, annotatedTool{
			Name:        t.Name,
			Description: desc,
			InputSchema: t.InputSchema,
			Annotations: &atryumAnnotations{Atryum: atryumToolPolicy{
				EffectiveAction: action,
				MatchedRuleID:   matched,
			}},
		})
	}
	return append(out, atryumRulesTool)
}

var atryumRulesTool = mcp.Tool{
	Name:        atryumRulesToolName,
	Description: "Return the current static Atryum approval rules visible to this agent. Optional arguments: server/source and tool preview a specific disposition. The response is advisory only; AI evaluation and human approval are decided during the actual gated tool call.",
	InputSchema: json.RawMessage(`{"type":"object","properties":{"server":{"type":"string","description":"MCP server name to preview."},"source":{"type":"string","description":"Alias for server, useful for non-MCP harness terminology."},"tool":{"type":"string","description":"Tool name to preview."},"agent_id":{"type":"string","description":"Agent identity for no-auth local development only; ignored when inbound auth is enabled."},"request_id":{"type":"string","description":"Deprecated compatibility alias for agent_id in no-auth local development only; ignored when inbound auth is enabled."}},"additionalProperties":false}`),
}

// effectiveActionForTool returns the action of the first enabled rule that
// matches (server, tool, agentCUID), mirroring invocation.matchRules priority order.
// When no rule matches, it returns RuleActionHumanApproval (the default).
func effectiveActionForTool(rules []store.Rule, server, tool, agentCUID string) (string, string) {
	for _, r := range rules {
		if !apiRuleMatches(r, server, tool, agentCUID, true) {
			continue
		}
		return r.Action, r.ID
	}
	return invocation.RuleActionHumanApproval, ""
}

// appendRulesContextToToolResult adds an extra text content block to a denied
// tool call result describing the applicable rules and effective action.
func (h *Handler) appendRulesContextToToolResult(ctx context.Context, result any, agentID, server, tool string) any {
	if h.rulesRepo == nil {
		return result
	}
	rulesResp, err := h.buildAgentRulesResponse(ctx, agentID, agentID, server, tool)
	if err != nil {
		return result
	}
	body, err := json.MarshalIndent(rulesResp, "", "  ")
	if err != nil {
		return result
	}
	m, ok := result.(map[string]any)
	if !ok {
		return result
	}
	rulesText := "Atryum approval rules applicable to this call:\n" + string(body)
	if existing, ok := m["content"].([]map[string]any); ok {
		m["content"] = append(existing, map[string]any{"type": "text", "text": rulesText})
		return m
	}
	if existing, ok := m["content"].([]any); ok {
		m["content"] = append(existing, map[string]any{"type": "text", "text": rulesText})
		return m
	}
	m["content"] = []map[string]any{{"type": "text", "text": rulesText}}
	return m
}

func (h *Handler) reviewInvocations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	filter := invocation.InvocationListFilter{
		Offset:     readUintQuery(r, "offset", 0),
		Limit:      readUintQuery(r, "limit", 50),
		Server:     strings.TrimSpace(r.URL.Query().Get("server")),
		Tool:       strings.TrimSpace(r.URL.Query().Get("tool")),
		Status:     strings.TrimSpace(r.URL.Query().Get("status")),
		ClientName: strings.TrimSpace(r.URL.Query().Get("client_name")),
	}
	resp, err := h.svc.List(r.Context(), filter)
	if err != nil {
		writeLookupError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) reviewInvocationStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	filter := invocation.InvocationListFilter{
		Offset:     0,
		Limit:      readUintQuery(r, "limit", 50),
		Server:     strings.TrimSpace(r.URL.Query().Get("server")),
		Tool:       strings.TrimSpace(r.URL.Query().Get("tool")),
		Status:     strings.TrimSpace(r.URL.Query().Get("status")),
		ClientName: strings.TrimSpace(r.URL.Query().Get("client_name")),
	}
	ctx := r.Context()
	lastSignature := ""
	for {
		resp, err := h.svc.List(ctx, filter)
		if err != nil {
			fmt.Fprintf(w, "event: error\ndata: %s\n\n", mustJSONString(map[string]any{"message": err.Error()}))
			flusher.Flush()
			return
		}
		signature := invocationSignature(resp.Items)
		if signature != lastSignature {
			payload := invocationStreamEnvelope{Items: resp.Items}
			fmt.Fprintf(w, "event: invocations\ndata: %s\n\n", mustJSONString(payload))
			flusher.Flush()
			lastSignature = signature
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (h *Handler) reviewInvocationDetail(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/review/invocations/")
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if strings.HasSuffix(trimmed, "/events") {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(trimmed, "/events")
		id = strings.TrimSuffix(id, "/")
		filter := invocation.EventListFilter{Offset: readUintQuery(r, "offset", 0), Limit: readUintQuery(r, "limit", 200)}
		events, err := h.svc.Events(r.Context(), id, filter)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, events)
		return
	}
	if strings.HasSuffix(trimmed, "/approve") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(trimmed, "/approve")
		id = strings.TrimSuffix(id, "/")
		var req ApproveRequest
		if !decodeOptionalJSON(w, r, &req) {
			return
		}
		actor := reviewActor(r, req.ActorID)
		h.decideInvocation(w, r, id, req.CreateRule, func(ctx context.Context) error {
			return h.svc.Approve(ctx, id, actor)
		})
		return
	}
	if strings.HasSuffix(trimmed, "/summarize") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(trimmed, "/summarize")
		id = strings.TrimSuffix(id, "/")
		h.summarizeInvocation(w, r, id)
		return
	}
	if strings.HasSuffix(trimmed, "/deny") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(trimmed, "/deny")
		id = strings.TrimSuffix(id, "/")
		var req DenyRequest
		if !decodeOptionalJSON(w, r, &req) {
			return
		}
		actor := reviewActor(r, req.ActorID)
		h.decideInvocation(w, r, id, req.CreateRule, func(ctx context.Context) error {
			return h.svc.Deny(ctx, id, req.Message, actor)
		})
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	resp, err := h.svc.Get(r.Context(), trimmed)
	if err != nil {
		status := http.StatusInternalServerError
		if err == sql.ErrNoRows {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// reviewActor names the person behind a review decision for its audit
// record: the signed-in reviewer's email, else their user ID. A body's
// actor_id is honored only from the machine key, the trusted server-to-server
// caller (such as a product that embeds Atryum and signs its own reviewers
// in), which forwards the reviewer it authenticated. Anyone else's actor_id
// is ignored, and a principal with no identity of its own (the operator
// token, or auth turned off) records no actor.
func reviewActor(r *http.Request, supplied string) string {
	p, ok := authz.PrincipalFromContext(r.Context())
	if !ok {
		return ""
	}
	if p.Method == authz.MethodMachineKey {
		return strings.TrimSpace(supplied)
	}
	if email := strings.TrimSpace(p.Email); email != "" {
		return email
	}
	return strings.TrimSpace(p.UserID)
}

// decideInvocation records a review decision, plus the rule the reviewer
// asked to create with it, in one transaction: if the decision fails (the
// call was already decided, say) the rule is not kept, and if the rule
// cannot be saved the decision is rolled back. The decision runs first so
// that, on a service without transactions, a refused decision still leaves
// no rule behind.
func (h *Handler) decideInvocation(w http.ResponseWriter, r *http.Request, id string, input *OperatorRuleInput, decide func(ctx context.Context) error) {
	var newRule *store.Rule
	anchorID := ""
	if input != nil {
		if err := validateRuleInput(*input); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		inv, err := h.svc.Get(r.Context(), id)
		if err != nil {
			writeDecisionError(w, id, err)
			return
		}
		if inv.MatchedRuleID != nil {
			anchorID = *inv.MatchedRuleID
		}
		enabled := true
		if input.Enabled != nil {
			enabled = *input.Enabled
		}
		newRule = &store.Rule{
			ID:              "rule_" + newUUID(),
			Action:          input.Action,
			ServerPatterns:  normalizePatternSlice(input.ServerPatterns),
			ToolPatterns:    normalizePatternSlice(input.ToolPatterns),
			ModelConfigCUID: input.ModelConfigCUID,
			AgentCUIDs:      normalizePatternSlice(input.AgentCUIDs),
			Description:     input.Description,
			Enabled:         enabled,
		}
	}
	var ruleErr error
	err := h.svc.Atomically(r.Context(), func(ctx context.Context) error {
		if err := decide(ctx); err != nil {
			return err
		}
		if newRule == nil {
			return nil
		}
		if err := h.rulesRepo.InsertBefore(ctx, anchorID, *newRule); err != nil {
			ruleErr = err
			return err
		}
		return nil
	})
	if ruleErr != nil {
		log.Printf("review decision on %s: save rule: %v", id, ruleErr)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if err != nil {
		writeDecisionError(w, id, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// writePlanDecisionError answers a failed plan decision or cancellation: a
// plan that another request decided, cancelled, revised or expired first is
// 409 Conflict, a missing plan 404, anything else 400 as before.
func writePlanDecisionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, invocation.ErrPlanConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

// writeDecisionError answers a failed review decision: a call that is not
// pending any more or does not exist is the caller's 400, as before; anything
// else (a store or transaction failure, such as a Postgres serialization
// failure) is the server's 500, logged and without the store's text.
func writeDecisionError(w http.ResponseWriter, id string, err error) {
	if errors.Is(err, invocation.ErrNotPending) || errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, invocation.ErrPlanStepTaken) {
		// The call is held on a plan step another call has since run.
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	log.Printf("review decision on %s: %v", id, err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

// SummarizeInvocationRequest is the JSON body accepted by
// POST /api/v1/review/invocations/{id}/summarize.
type SummarizeInvocationRequest struct {
	ModelConfigCUID string `json:"model_config_cuid"`
}

// SummarizeInvocationResponse is the JSON shape returned by
// POST /api/v1/review/invocations/{id}/summarize.
type SummarizeInvocationResponse struct {
	InvocationID string `json:"invocation_id"`
	Summary      string `json:"summary"`
}

// summarizeInvocation loads the invocation by id, forwards it to the VM
// backend's /summarize-invocation endpoint, and returns the LLM-generated
// summary.
func (h *Handler) summarizeInvocation(w http.ResponseWriter, r *http.Request, id string) {
	if id == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	h.debugf("summarizing invocation %s", id)
	if h.summarizeClient == nil {
		writeError(w, http.StatusServiceUnavailable, "backend not configured")
		return
	}

	// Body is optional; when present it may override the model config from
	// settings. Empty body or empty model_config_cuid means "use settings".
	var req SummarizeInvocationRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
	}
	modelConfigCUID := strings.TrimSpace(req.ModelConfigCUID)

	inv, err := h.svc.Get(r.Context(), id)
	if err != nil {
		status := http.StatusInternalServerError
		if err == sql.ErrNoRows {
			status = http.StatusNotFound
		}
		log.Printf("[summarizeInvocation] load invocation %s failed: %v", id, err)
		writeError(w, status, err.Error())
		return
	}

	// Round-trip via JSON so the backend sees the same shape as the review
	// detail endpoint (input/result/error are json.RawMessage on the wire).
	raw, err := json.Marshal(inv)
	if err != nil {
		log.Printf("[summarizeInvocation] encode invocation %s failed: %v", id, err)
		writeError(w, http.StatusInternalServerError, "failed to encode invocation: "+err.Error())
		return
	}
	// Exact, so the summary names the numbers the agent sent.
	var invMap map[string]any
	if err := decodeArguments(bytes.NewReader(raw), &invMap); err != nil {
		log.Printf("[summarizeInvocation] normalize invocation %s failed: %v", id, err)
		writeError(w, http.StatusInternalServerError, "failed to normalize invocation: "+err.Error())
		return
	}

	orgCUID := ""
	summaryAtryumLLMConfigID := ""
	if h.agentSyncSettingsRepo != nil {
		if s, sErr := h.agentSyncSettingsRepo.Get(r.Context()); sErr == nil {
			orgCUID = s.OrgCUID
			if modelConfigCUID == "" {
				modelConfigCUID = strings.TrimSpace(s.SummaryModelConfigCUID)
				summaryAtryumLLMConfigID = strings.TrimSpace(s.SummaryAtryumLLMConfigID)
			}
		} else {
			log.Printf("[summarizeInvocation] read agent_sync_settings failed: %v", sErr)
		}
	}

	var summary string

	if summaryAtryumLLMConfigID != "" && h.localSummarizer != nil {
		// Local LLM path
		s, lErr := h.localSummarizer.SummarizeInvocation(r.Context(), summaryAtryumLLMConfigID, invMap)
		if lErr != nil {
			log.Printf("[summarizeInvocation] local LLM call failed for invocation %s (llm_config_id=%s): %v", id, summaryAtryumLLMConfigID, lErr)
			writeError(w, http.StatusBadGateway, "failed to summarize invocation: "+lErr.Error())
			return
		}
		summary = s
	} else if modelConfigCUID != "" && h.summarizeClient != nil {
		// ValidMind backend path
		resp, vErr := h.summarizeClient.SummarizeInvocation(r.Context(), backendclient.SummarizeInvocationRequest{
			ModelConfigCUID: modelConfigCUID,
			OrgCUID:         orgCUID,
			Invocation:      invMap,
		})
		if vErr != nil {
			log.Printf("[summarizeInvocation] backend call failed for invocation %s (model_config_cuid=%s): %v", id, modelConfigCUID, vErr)
			writeError(w, http.StatusBadGateway, "failed to summarize invocation: "+vErr.Error())
			return
		}
		summary = resp.Summary
	} else {
		writeError(w, http.StatusBadRequest, "summary model is not configured; set one on the Settings page")
		return
	}

	// Persist the generated summary on the invocation row so subsequent
	// Get/List calls expose it and the UI can render it without re-calling the LLM.
	updated, err := h.svc.SetSummary(r.Context(), inv.InvocationID, summary)
	if err != nil {
		log.Printf("[summarizeInvocation] persist summary for invocation %s failed: %v", id, err)
		writeError(w, http.StatusInternalServerError, "failed to persist summary: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, SummarizeInvocationResponse{
		InvocationID: updated.InvocationID,
		Summary:      updated.Summary,
	})
}

func (h *Handler) operatorServers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		filter := mcp.ServerFilter{Offset: readUintQuery(r, "offset", 0), Limit: readUintQuery(r, "limit", 50)}
		if enabledRaw := strings.TrimSpace(r.URL.Query().Get("enabled")); enabledRaw != "" {
			enabled, err := strconv.ParseBool(enabledRaw)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid enabled filter")
				return
			}
			filter.Enabled = &enabled
		}
		resp, err := h.serverSvc.List(r.Context(), filter)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
	case http.MethodPost:
		var req OperatorServerUpsertRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		server, err := h.serverSvc.Upsert(r.Context(), req.Name, req)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, server)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) operatorServerDetail(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/servers/")
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if strings.HasSuffix(trimmed, "/tools") {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		name := strings.TrimSuffix(trimmed, "/tools")
		name = strings.TrimSuffix(name, "/")
		tools, err := h.svc.ListTools(r.Context(), name)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if tools == nil {
			tools = []mcp.Tool{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": tools})
		return
	}
	if strings.HasSuffix(trimmed, "/test") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		name := strings.TrimSuffix(trimmed, "/test")
		name = strings.TrimSuffix(name, "/")
		h.debugf("operator server test request method=%s path=%s server=%s remote=%s origin=%q referer=%q user_agent=%q content_length=%d", r.Method, r.URL.Path, name, r.RemoteAddr, r.Header.Get("Origin"), r.Header.Get("Referer"), r.UserAgent(), r.ContentLength)
		resp, err := h.serverSvc.Test(r.Context(), name)
		if err != nil {
			h.debugf("operator server test error server=%s err=%v", name, err)
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.debugf("operator server test response server=%s ok=%t connection_status=%s auth_status=%s reauth_needed=%t last_check_ok=%t message=%q action_required=%q", name, resp.Ok, resp.ConnectionStatus, resp.AuthStatus, resp.ReauthNeeded, resp.LastCheckOK, resp.Message, debugStringPtr(resp.ActionRequired))
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if strings.HasSuffix(trimmed, "/connect") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		name := strings.TrimSuffix(trimmed, "/connect")
		name = strings.TrimSuffix(name, "/")
		resp, err := h.serverSvc.StartConnect(r.Context(), name, h.urls.BaseURL(r))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if strings.HasSuffix(trimmed, "/connect/status") {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		name := strings.TrimSuffix(trimmed, "/connect/status")
		name = strings.TrimSuffix(name, "/")
		resp, err := h.serverSvc.GetConnectStatus(r.Context(), name)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	name := trimmed
	switch r.Method {
	case http.MethodGet:
		server, err := h.serverSvc.Get(r.Context(), name)
		if err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, server)
	case http.MethodPut:
		var req OperatorServerUpsertRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		server, err := h.serverSvc.Upsert(r.Context(), name, req)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, server)
	case http.MethodDelete:
		disable := strings.EqualFold(r.URL.Query().Get("mode"), "disable") || strings.EqualFold(r.URL.Query().Get("disable"), "true")
		if err := h.serverSvc.Delete(r.Context(), name, disable); err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "disabled": disable})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// oauthCallback is where an upstream MCP server's login sends the browser
// back. It needs no credentials, so the page it shows never carries the
// failure's detail: that is logged, and the console shows it on the server.
func (h *Handler) oauthCallback(w http.ResponseWriter, r *http.Request) {
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	errText := strings.TrimSpace(r.URL.Query().Get("error"))
	resp, err := h.serverSvc.CompleteConnect(r.Context(), state, code, errText)
	if err != nil {
		status, message := http.StatusBadRequest, "The sign-in could not be completed. Return to Atryum and connect again."
		switch {
		case errors.Is(err, sql.ErrNoRows):
			status, message = http.StatusNotFound, "This sign-in is unknown or has expired. Return to Atryum and connect again."
		case isStoreError(err):
			status = http.StatusInternalServerError
		}
		log.Printf("[mcp-auth] oauth callback failed status=%d err=%v", status, err)
		writeOAuthCallbackPage(w, status, "OAuth connect failed", message)
		return
	}
	if resp.Status == "failed" {
		// CompleteConnect recorded why on the connect session and the
		// server's status, where the console shows it.
		writeOAuthCallbackPage(w, http.StatusOK, "OAuth connect failed", "Return to Atryum to see why and connect again.")
		return
	}
	message := "OAuth connect completed. You can return to Atryum."
	if resp.Message != nil {
		message = *resp.Message
	}
	writeOAuthCallbackPage(w, http.StatusOK, "OAuth connect complete", message)
}

func writeOAuthCallbackPage(w http.ResponseWriter, status int, title, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`<html><body><h1>` + escapeHTMLString(title) + `</h1><p>` + escapeHTMLString(message) + `</p><script>window.close && window.close()</script></body></html>`))
}

func (h *Handler) operatorPolicy(w http.ResponseWriter, r *http.Request) {
	if h.policyRegistry == nil {
		writeError(w, http.StatusServiceUnavailable, "policy registry not configured")
		return
	}
	switch r.Method {
	case http.MethodGet:
		active := h.policyRegistry.Active()
		if active == nil {
			writeError(w, http.StatusInternalServerError, "no active policy provider")
			return
		}
		writeJSON(w, http.StatusOK, h.buildPolicyStatus(active))

	case http.MethodPut:
		var req PolicyUpdateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		if strings.TrimSpace(req.Provider) == "" {
			writeError(w, http.StatusBadRequest, "provider is required")
			return
		}
		if err := h.policyRegistry.SetActive(req.Provider); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, h.buildPolicyStatus(h.policyRegistry.Active()))

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) buildPolicyStatus(active policy.Provider) PolicyStatusResponse {
	resp := PolicyStatusResponse{
		ActiveProvider: active.ID(),
		DisplayName:    active.DisplayName(),
	}
	for _, p := range h.policyRegistry.Providers() {
		resp.Providers = append(resp.Providers, PolicyProviderInfo{ID: p.ID(), DisplayName: p.DisplayName()})
	}
	return resp
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": message}})
}

func debugStringPtr(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (h *Handler) operatorRules(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rules, err := h.rulesRepo.List(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		items := make([]OperatorRule, 0, len(rules))
		for _, rule := range rules {
			items = append(items, toOperatorRule(rule))
		}
		writeJSON(w, http.StatusOK, RuleListResponse{Items: items})
	case http.MethodPost:
		var req OperatorRuleInput
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		if err := validateRuleInput(req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		rule := store.Rule{
			ID:                "rule_" + newUUID(),
			Action:            req.Action,
			ServerPatterns:    normalizePatternSlice(req.ServerPatterns),
			ToolPatterns:      normalizePatternSlice(req.ToolPatterns),
			ModelConfigCUID:   req.ModelConfigCUID,
			AtryumLLMConfigID: req.AtryumLLMConfigID,
			AgentCUIDs:        normalizePatternSlice(req.AgentCUIDs),
			Description:       req.Description,
			Enabled:           enabled,
		}
		if req.InsertBefore != nil {
			// insert_before="" → top of list; insert_before="<id>" → before that rule.
			if err := h.rulesRepo.InsertBefore(r.Context(), *req.InsertBefore, rule); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		} else {
			order, err := h.rulesRepo.NextOrder(r.Context())
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			rule.Order = order
			if err := h.rulesRepo.Create(r.Context(), rule); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		created, err := h.rulesRepo.Get(r.Context(), rule.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, toOperatorRule(created))
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) operatorRuleDetail(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/rules/")
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	if strings.HasSuffix(trimmed, "/move") {
		if r.Method != http.MethodPut {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(trimmed, "/move")
		id = strings.TrimSuffix(id, "/")
		var body struct {
			Direction string `json:"direction"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		rules, err := h.rulesRepo.Move(r.Context(), id, body.Direction)
		if err != nil {
			status := http.StatusBadRequest
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, err.Error())
			return
		}
		items := make([]OperatorRule, 0, len(rules))
		for _, rule := range rules {
			items = append(items, toOperatorRule(rule))
		}
		writeJSON(w, http.StatusOK, RuleListResponse{Items: items})
		return
	}

	id := trimmed
	switch r.Method {
	case http.MethodGet:
		rule, err := h.rulesRepo.Get(r.Context(), id)
		if err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, toOperatorRule(rule))
	case http.MethodPut:
		var req OperatorRuleInput
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		if err := validateRuleInput(req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		existing, err := h.rulesRepo.Get(r.Context(), id)
		if err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, err.Error())
			return
		}
		enabled := existing.Enabled
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		existing.Action = req.Action
		existing.ServerPatterns = normalizePatternSlice(req.ServerPatterns)
		existing.ToolPatterns = normalizePatternSlice(req.ToolPatterns)
		existing.ModelConfigCUID = req.ModelConfigCUID
		existing.AtryumLLMConfigID = req.AtryumLLMConfigID
		existing.AgentCUIDs = normalizePatternSlice(req.AgentCUIDs)
		existing.Description = req.Description
		existing.Enabled = enabled
		if err := h.rulesRepo.Update(r.Context(), existing); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		updated, err := h.rulesRepo.Get(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, toOperatorRule(updated))
	case http.MethodDelete:
		if err := h.rulesRepo.Delete(r.Context(), id); err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// ─── Model config handler ─────────────────────────────────────────────────────

func (h *Handler) operatorModelConfigs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.backendClient == nil {
		writeError(w, http.StatusServiceUnavailable, "backend not configured")
		return
	}
	resp, err := h.backendClient.FetchModelConfigs(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to fetch model configs: "+err.Error())
		return
	}
	items := make([]OperatorModelConfig, 0, len(resp.Items))
	for _, c := range resp.Items {
		items = append(items, OperatorModelConfig{CUID: c.CUID, Name: c.Name})
	}
	writeJSON(w, http.StatusOK, ModelConfigListResponse{Items: items, Total: len(items)})
}

// ─── Agent Sync Settings handlers ────────────────────────────────────────────

// AgentSyncSettingsResponse is the JSON shape returned by GET /api/v1/settings
// and PUT /api/v1/settings. SyncError is non-empty when the post-save agent
// sync failed; settings are persisted regardless.
type AgentSyncSettingsResponse struct {
	OrgCUID                  string `json:"org_cuid"`
	AgentRecordTypeSlug      string `json:"agent_record_type_slug"`
	CharterFieldKey          string `json:"charter_field_key"`
	SummaryModelConfigCUID   string `json:"summary_model_config_cuid"`
	SummaryAtryumLLMConfigID string `json:"summary_atryum_llm_config_id"`
	DefaultAgentVMCUID       string `json:"default_agent_vm_cuid"`
	UpdatedAt                string `json:"updated_at,omitempty"`
	SyncError                string `json:"sync_error,omitempty"`
	BackendConfigured        bool   `json:"backend_configured"`
}

// AgentSyncSettingsInput is the JSON body accepted by PUT /api/v1/settings.
type AgentSyncSettingsInput struct {
	OrgCUID                  string `json:"org_cuid"`
	AgentRecordTypeSlug      string `json:"agent_record_type_slug"`
	CharterFieldKey          string `json:"charter_field_key"`
	SummaryModelConfigCUID   string `json:"summary_model_config_cuid"`
	SummaryAtryumLLMConfigID string `json:"summary_atryum_llm_config_id"`
	DefaultAgentVMCUID       string `json:"default_agent_vm_cuid"`
}

// ─── Local LLM Config handlers ────────────────────────────────────────────────

func (h *Handler) operatorLLMConfigs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if h.llmConfigsRepo == nil {
			writeJSON(w, http.StatusOK, LLMConfigListResponse{Items: []OperatorLLMConfig{}})
			return
		}
		cfgs, err := h.llmConfigsRepo.List(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list llm configs")
			return
		}
		items := make([]OperatorLLMConfig, 0, len(cfgs))
		for _, c := range cfgs {
			items = append(items, toOperatorLLMConfig(c))
		}
		writeJSON(w, http.StatusOK, LLMConfigListResponse{Items: items})

	case http.MethodPost:
		if h.llmConfigsRepo == nil {
			writeError(w, http.StatusServiceUnavailable, "llm configs not available")
			return
		}
		var req OperatorLLMConfigInput
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		if err := validateLLMConfigInput(req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		cfg := store.LLMConfig{
			ID:       uuid.New().String(),
			Name:     req.Name,
			Provider: store.LLMProvider(req.Provider),
			Model:    req.Model,
			APIKey:   req.APIKey,
			BaseURL:  req.BaseURL,
			Enabled:  enabled,
		}
		if err := h.llmConfigsRepo.Create(r.Context(), cfg); err != nil {
			log.Printf("[operatorLLMConfigs] create failed id=%s provider=%s: %v", cfg.ID, cfg.Provider, err)
			writeError(w, http.StatusInternalServerError, "failed to create llm config")
			return
		}
		created, err := h.llmConfigsRepo.Get(r.Context(), cfg.ID)
		if err != nil {
			log.Printf("[operatorLLMConfigs] get after create failed id=%s: %v", cfg.ID, err)
			writeError(w, http.StatusInternalServerError, "failed to retrieve llm config")
			return
		}
		writeJSON(w, http.StatusCreated, toOperatorLLMConfig(created))

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) operatorLLMConfigDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/llm-configs/")
	id = strings.Trim(id, "/")
	if id == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if h.llmConfigsRepo == nil {
		writeError(w, http.StatusServiceUnavailable, "llm configs not available")
		return
	}

	switch r.Method {
	case http.MethodGet:
		cfg, err := h.llmConfigsRepo.Get(r.Context(), id)
		if err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, "llm config not found")
			return
		}
		writeJSON(w, http.StatusOK, toOperatorLLMConfig(cfg))

	case http.MethodPatch:
		var req OperatorLLMConfigInput
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		existing, err := h.llmConfigsRepo.Get(r.Context(), id)
		if err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, "llm config not found")
			return
		}
		if req.Name != "" {
			existing.Name = req.Name
		}
		if req.Provider != "" {
			existing.Provider = store.LLMProvider(req.Provider)
		}
		if req.Model != "" {
			existing.Model = req.Model
		}
		if req.APIKey != "" {
			existing.APIKey = req.APIKey
		}
		if req.BaseURL != "" {
			existing.BaseURL = req.BaseURL
		}
		if req.Enabled != nil {
			existing.Enabled = *req.Enabled
		}
		if err := h.llmConfigsRepo.Update(r.Context(), existing); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update llm config")
			return
		}
		updated, err := h.llmConfigsRepo.Get(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to retrieve llm config")
			return
		}
		writeJSON(w, http.StatusOK, toOperatorLLMConfig(updated))

	case http.MethodDelete:
		if err := h.llmConfigsRepo.Delete(r.Context(), id); err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, "llm config not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func toOperatorLLMConfig(c store.LLMConfig) OperatorLLMConfig {
	apiKey := ""
	if c.APIKey != "" {
		apiKey = "***"
	}
	return OperatorLLMConfig{
		ID:        c.ID,
		Name:      c.Name,
		Provider:  string(c.Provider),
		Model:     c.Model,
		APIKey:    apiKey,
		BaseURL:   c.BaseURL,
		Enabled:   c.Enabled,
		CreatedAt: c.CreatedAt,
	}
}

func validateLLMConfigInput(req OperatorLLMConfigInput) error {
	if strings.TrimSpace(req.Name) == "" {
		return fmt.Errorf("name is required")
	}
	switch req.Provider {
	case "openai", "anthropic", "openai_compatible":
	default:
		return fmt.Errorf("provider must be one of: openai, anthropic, openai_compatible")
	}
	if strings.TrimSpace(req.Model) == "" {
		return fmt.Errorf("model is required")
	}
	if req.Provider == "openai_compatible" && strings.TrimSpace(req.BaseURL) == "" {
		return fmt.Errorf("base_url is required for openai_compatible provider")
	}
	return nil
}

// ─── Settings handler ─────────────────────────────────────────────────────────

func (h *Handler) operatorSettings(w http.ResponseWriter, r *http.Request) {
	if h.agentSyncSettingsRepo == nil {
		writeError(w, http.StatusServiceUnavailable, "settings not available")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s, err := h.agentSyncSettingsRepo.Get(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to read settings: "+err.Error())
			return
		}
		resp := AgentSyncSettingsResponse{
			OrgCUID:                  s.OrgCUID,
			AgentRecordTypeSlug:      s.AgentRecordTypeSlug,
			CharterFieldKey:          s.CharterFieldKey,
			SummaryModelConfigCUID:   s.SummaryModelConfigCUID,
			SummaryAtryumLLMConfigID: s.SummaryAtryumLLMConfigID,
			DefaultAgentVMCUID:       s.DefaultAgentVMCUID,
			BackendConfigured:        h.backendClient != nil,
		}
		if !s.UpdatedAt.IsZero() {
			resp.UpdatedAt = s.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
		writeJSON(w, http.StatusOK, resp)
	case http.MethodPut:
		var input AgentSyncSettingsInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		// Read current settings to detect whether the org or record type changed.
		current, err := h.agentSyncSettingsRepo.Get(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to read current settings: "+err.Error())
			return
		}
		orgChanged := current.OrgCUID != "" && current.OrgCUID != input.OrgCUID
		slugChanged := current.AgentRecordTypeSlug != "" && current.AgentRecordTypeSlug != input.AgentRecordTypeSlug
		if (orgChanged || slugChanged) && h.agentsRepo != nil {
			// Only delete synced agents so manually-created agents are preserved.
			if delErr := h.agentsRepo.DeleteSynced(r.Context()); delErr != nil {
				writeError(w, http.StatusInternalServerError, "failed to delete agents: "+delErr.Error())
				return
			}
		}
		if err := h.agentSyncSettingsRepo.Save(r.Context(), store.AgentSyncSettings{
			OrgCUID:                  input.OrgCUID,
			AgentRecordTypeSlug:      input.AgentRecordTypeSlug,
			CharterFieldKey:          input.CharterFieldKey,
			SummaryModelConfigCUID:   input.SummaryModelConfigCUID,
			SummaryAtryumLLMConfigID: input.SummaryAtryumLLMConfigID,
			DefaultAgentVMCUID:       input.DefaultAgentVMCUID,
		}); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save settings: "+err.Error())
			return
		}
		// Trigger an agent sync whenever the new settings include a complete
		// org + record-type pair, so the agent list is immediately up-to-date.
		syncErr := ""
		if h.syncAgentsFn != nil && input.OrgCUID != "" && input.AgentRecordTypeSlug != "" {
			if err := h.syncAgentsFn(r.Context()); err != nil {
				// Non-fatal: settings are already saved; surface the error to the
				// caller so the UI can show a warning rather than blocking the save.
				syncErr = err.Error()
			}
		}
		s, err := h.agentSyncSettingsRepo.Get(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to read saved settings: "+err.Error())
			return
		}
		log.Printf("[operatorSettings] GET after save: org_cuid=%q record_type=%q", s.OrgCUID, s.AgentRecordTypeSlug)
		resp := AgentSyncSettingsResponse{
			OrgCUID:                  s.OrgCUID,
			AgentRecordTypeSlug:      s.AgentRecordTypeSlug,
			CharterFieldKey:          s.CharterFieldKey,
			SummaryModelConfigCUID:   s.SummaryModelConfigCUID,
			SummaryAtryumLLMConfigID: s.SummaryAtryumLLMConfigID,
			DefaultAgentVMCUID:       s.DefaultAgentVMCUID,
			SyncError:                syncErr,
			BackendConfigured:        h.backendClient != nil,
		}
		if !s.UpdatedAt.IsZero() {
			resp.UpdatedAt = s.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// ─── VM Discovery proxy handlers ─────────────────────────────────────────────

type VMOrgItem struct {
	CUID string `json:"cuid"`
	Name string `json:"name"`
}

type VMOrgListResponse struct {
	Items     []VMOrgItem `json:"items"`
	Total     int         `json:"total"`
	AuthMode  string      `json:"auth_mode,omitempty"`
	SingleOrg bool        `json:"single_org,omitempty"`
}

type VMRecordTypeItem struct {
	CUID string `json:"cuid"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

type VMRecordTypeListResponse struct {
	Items []VMRecordTypeItem `json:"items"`
	Total int                `json:"total"`
}

type VMCustomFieldItem struct {
	Key       string `json:"key"`
	Name      string `json:"name"`
	FieldType string `json:"field_type"`
}

type VMCustomFieldListResponse struct {
	Items []VMCustomFieldItem `json:"items"`
	Total int                 `json:"total"`
}

func (h *Handler) operatorVMOrganizations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.backendClient == nil {
		writeError(w, http.StatusServiceUnavailable, "backend not configured")
		return
	}
	resp, err := h.backendClient.FetchOrganizations(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to fetch organizations: "+err.Error())
		return
	}
	items := make([]VMOrgItem, 0, len(resp.Items))
	for _, o := range resp.Items {
		items = append(items, VMOrgItem{CUID: o.CUID, Name: o.Name})
	}
	writeJSON(w, http.StatusOK, VMOrgListResponse{Items: items, Total: len(items), AuthMode: resp.AuthMode, SingleOrg: resp.SingleOrg})
}

func (h *Handler) operatorVMRecordTypes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.backendClient == nil {
		writeError(w, http.StatusServiceUnavailable, "backend not configured")
		return
	}
	orgCUID := r.URL.Query().Get("org_cuid")
	if orgCUID == "" {
		writeError(w, http.StatusBadRequest, "org_cuid query parameter is required")
		return
	}
	resp, err := h.backendClient.FetchPrimaryRecordTypes(r.Context(), orgCUID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to fetch record types: "+err.Error())
		return
	}
	items := make([]VMRecordTypeItem, 0, len(resp.Items))
	for _, rt := range resp.Items {
		items = append(items, VMRecordTypeItem{CUID: rt.CUID, Slug: rt.Slug, Name: rt.Name})
	}
	writeJSON(w, http.StatusOK, VMRecordTypeListResponse{Items: items, Total: len(items)})
}

func (h *Handler) operatorVMCustomFields(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.backendClient == nil {
		writeError(w, http.StatusServiceUnavailable, "backend not configured")
		return
	}
	orgCUID := r.URL.Query().Get("org_cuid")
	if orgCUID == "" {
		writeError(w, http.StatusBadRequest, "org_cuid query parameter is required")
		return
	}
	slug := r.URL.Query().Get("primary_record_type_slug")
	resp, err := h.backendClient.FetchCustomFields(r.Context(), orgCUID, slug)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to fetch custom fields: "+err.Error())
		return
	}
	items := make([]VMCustomFieldItem, 0, len(resp.Items))
	for _, cf := range resp.Items {
		items = append(items, VMCustomFieldItem{Key: cf.Key, Name: cf.Name, FieldType: cf.FieldType})
	}
	writeJSON(w, http.StatusOK, VMCustomFieldListResponse{Items: items, Total: len(items)})
}

// ─────────────────────────────────────────────────────────────────────────────

func toOperatorRule(r store.Rule) OperatorRule {
	sp := r.ServerPatterns
	if sp == nil {
		sp = []string{}
	}
	tp := r.ToolPatterns
	if tp == nil {
		tp = []string{}
	}
	ac := r.AgentCUIDs
	if ac == nil {
		ac = []string{}
	}
	return OperatorRule{
		ID:                r.ID,
		Action:            r.Action,
		ServerPatterns:    sp,
		ToolPatterns:      tp,
		ModelConfigCUID:   r.ModelConfigCUID,
		AtryumLLMConfigID: r.AtryumLLMConfigID,
		AgentCUIDs:        ac,
		Description:       r.Description,
		Enabled:           r.Enabled,
		Order:             r.Order,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}
}

func normalizePatternSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ─── Agent handlers ───────────────────────────────────────────────────────────

func (h *Handler) operatorAgents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		records, err := h.agentsRepo.List(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list agents")
			return
		}
		records, ok := h.filterAgentsForPrincipal(w, r, records)
		if !ok {
			return
		}
		items := make([]OperatorAgent, 0, len(records))
		for _, a := range records {
			items = append(items, h.toOperatorAgent(r.Context(), a))
		}
		writeJSON(w, http.StatusOK, AgentListResponse{Items: items})

	case http.MethodPost:
		// Creating an agent sets the charter its calls are judged against,
		// the runtime agent IDs it answers to and whether it is enabled, and
		// its creator becomes its owner, who can issue its keys. So it takes
		// ActionAgentCreate, which authz.Default grants to admins only; an
		// embedding authorizer may grant it to others. It is checked before
		// the body is read, so a refused request changes nothing. Admins
		// create unowned agents unless they are also a real user, in which
		// case they are added like anyone else.
		principal, ok := authz.PrincipalFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthenticated")
			return
		}
		if !h.can(w, r, authz.ActionAgentCreate, authz.Resource{}) {
			return
		}
		var req OperatorAgentCreateInput
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		if strings.TrimSpace(req.Name) == "" {
			writeError(w, http.StatusBadRequest, "name is required")
			return
		}
		if req.ForceClaudeManagedAgentConnect && !h.can(w, r, authz.ActionAdmin, authz.Resource{}) {
			return
		}
		if len(req.ClaudeManagedAgents) > 0 && !h.isAdmin(r) {
			writeError(w, http.StatusForbidden, errManagedAgentsAdminOnly)
			return
		}
		if len(req.AgentIDs) > 0 {
			if conflictID, ownerName, err := h.agentIDConflict(r.Context(), "", req.AgentIDs); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to check agent ID conflicts")
				return
			} else if conflictID != "" {
				h.writeAgentIDConflict(w, r, conflictID, ownerName)
				return
			}
		}
		id := uuid.New().String()
		agentIDsJSON := "[]"
		if len(req.AgentIDs) > 0 {
			b, err := json.Marshal(req.AgentIDs)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to encode agent_ids")
				return
			}
			agentIDsJSON = string(b)
		}
		agent := store.AgentRecord{
			ID:                 id,
			VMOrganizationCUID: "",
			VMOrganizationName: "",
			VMCUID:             id, // reuse id as vm_cuid for manual agents
			VMName:             req.Name,
			VMDescription:      req.Description,
			AgentIDs:           agentIDsJSON,
			Enabled:            req.Enabled,
			Charter:            req.Charter,
			Tags:               req.Tags,
		}
		var bindings []store.ManagedAgentBinding
		var dropAliases []string
		if h.managedAgentBindings != nil && len(req.ClaudeManagedAgents) > 0 {
			bindings = toStoreManagedAgentBindings(id, req.ClaudeManagedAgents)
			var err error
			dropAliases, err = h.claimManagedAgentBindings(r.Context(), id, bindings, req.ForceClaudeManagedAgentConnect)
			if err != nil {
				h.writeManagedAgentClaimError(w, r, err)
				return
			}
		}
		if err := h.agentsRepo.Create(r.Context(), agent); err != nil {
			h.releaseManagedAgentBindings(r.Context(), id, bindings)
			writeError(w, http.StatusInternalServerError, "failed to create agent")
			return
		}
		if len(bindings) > 0 {
			if err := h.managedAgentBindings.ReplaceForAgent(r.Context(), id, bindings); err != nil {
				h.releaseManagedAgentBindings(r.Context(), id, bindings)
				_ = h.agentsRepo.Delete(r.Context(), id)
				writeError(w, http.StatusInternalServerError, "failed to save managed agent bindings")
				return
			}
		}
		if principal.UserID != "" && h.agentMembersRepo != nil {
			if err := h.agentMembersRepo.Add(r.Context(), id, principal.UserID, store.AgentMemberRoleOwner); err != nil {
				h.releaseManagedAgentBindings(r.Context(), id, bindings)
				_ = h.agentsRepo.Delete(r.Context(), id)
				writeError(w, http.StatusInternalServerError, "failed to record agent ownership")
				return
			}
		}
		if len(dropAliases) > 0 {
			if err := h.removeAliasesFromOtherAgents(r.Context(), id, dropAliases); err != nil {
				h.releaseManagedAgentBindings(r.Context(), id, bindings)
				_ = h.agentsRepo.Delete(r.Context(), id)
				writeError(w, http.StatusInternalServerError, "failed to take the Claude agent ID off the other agent's aliases")
				return
			}
		}
		record, err := h.agentsRepo.Get(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to retrieve created agent")
			return
		}
		writeJSON(w, http.StatusCreated, h.toOperatorAgent(r.Context(), record))

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) operatorAgentDetail(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/agents/")
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	// POST /api/v1/agents/sync — trigger a backend sync
	if trimmed == "sync" {
		if !h.can(w, r, authz.ActionAdmin, authz.Resource{}) {
			return
		}
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if h.syncAgentsFn == nil {
			writeError(w, http.StatusServiceUnavailable, "agent sync not configured")
			return
		}
		if err := h.syncAgentsFn(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		records, err := h.agentsRepo.List(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		items := make([]OperatorAgent, 0, len(records))
		for _, a := range records {
			items = append(items, h.toOperatorAgent(r.Context(), a))
		}
		writeJSON(w, http.StatusOK, AgentListResponse{Items: items})
		return
	}

	// GET /api/v1/agents/:id/charter-preview — assemble the charter hierarchy
	if strings.HasSuffix(trimmed, "/charter-preview") {
		id := strings.TrimSuffix(trimmed, "/charter-preview")
		id = strings.Trim(id, "/")
		if !h.can(w, r, authz.ActionAgentRead, authz.Resource{AgentID: id}) {
			return
		}
		h.operatorAgentCharterPreview(w, r, id)
		return
	}

	// /api/v1/agents/:id/keys[/:key_id] — first-party API keys
	if id, rest, found := strings.Cut(trimmed, "/keys"); found {
		h.agentKeys(w, r, strings.Trim(id, "/"), strings.Trim(rest, "/"))
		return
	}
	// /api/v1/agents/:id/members[/:user_id]
	if id, rest, found := strings.Cut(trimmed, "/members"); found {
		h.agentMembers(w, r, strings.Trim(id, "/"), strings.Trim(rest, "/"))
		return
	}

	// /api/v1/agents/:id — GET (members) / PATCH / DELETE (admin)
	id := trimmed
	switch r.Method {
	case http.MethodGet:
		if !h.can(w, r, authz.ActionAgentRead, authz.Resource{AgentID: id}) {
			return
		}
		record, err := h.agentsRepo.Get(r.Context(), id)
		if err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, "agent not found")
			return
		}
		writeJSON(w, http.StatusOK, h.toOperatorAgent(r.Context(), record))

	case http.MethodPatch:
		if !h.can(w, r, authz.ActionAgentWrite, authz.Resource{AgentID: id}) {
			return
		}
		var req OperatorAgentInput
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		if req.ForceClaudeManagedAgentConnect && !h.can(w, r, authz.ActionAdmin, authz.Resource{}) {
			return
		}
		if req.AgentIDs != nil && len(req.AgentIDs) > 0 {
			if conflictID, ownerName, err := h.agentIDConflict(r.Context(), id, req.AgentIDs); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to check agent ID conflicts")
				return
			} else if conflictID != "" {
				h.writeAgentIDConflict(w, r, conflictID, ownerName)
				return
			}
		}
		var beforeBindings []store.ManagedAgentBinding
		var bindings []store.ManagedAgentBinding
		managedBindingsTouched := false
		var dropAliases []string
		if req.ClaudeManagedAgents != nil {
			if h.managedAgentBindings == nil {
				writeError(w, http.StatusServiceUnavailable, "managed agent bindings not configured")
				return
			}
			if _, err := h.agentsRepo.Get(r.Context(), id); err != nil {
				status := http.StatusInternalServerError
				if err == sql.ErrNoRows {
					status = http.StatusNotFound
				}
				writeError(w, status, "agent not found")
				return
			}
			var err error
			beforeBindings, err = h.managedAgentBindings.ListByAgent(r.Context(), id)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to list managed agent bindings")
				return
			}
			bindings = toStoreManagedAgentBindings(id, *req.ClaudeManagedAgents)
			if !h.isAdmin(r) {
				// A member may send back the bindings the agent has (a client
				// that reads the agent and writes it back does); they are
				// left as they are, with no claim on the remote agents.
				if !sameManagedAgentBindings(beforeBindings, bindings) {
					writeError(w, http.StatusForbidden, errManagedAgentsAdminOnly)
					return
				}
				bindings = nil
			} else {
				dropAliases, err = h.claimManagedAgentBindings(r.Context(), id, bindings, req.ForceClaudeManagedAgentConnect)
				if err != nil {
					h.writeManagedAgentClaimError(w, r, err)
					return
				}
				managedBindingsTouched = true
			}
		}
		cleanupNewClaims := func() {
			if managedBindingsTouched {
				h.releaseNewManagedAgentClaims(r.Context(), id, beforeBindings, bindings)
			}
		}
		if req.Enabled != nil {
			if err := h.agentsRepo.UpdateEnabled(r.Context(), id, *req.Enabled); err != nil {
				cleanupNewClaims()
				status := http.StatusInternalServerError
				if err == sql.ErrNoRows {
					status = http.StatusNotFound
				}
				writeError(w, status, "agent not found")
				return
			}
		}
		if req.AgentIDs != nil {
			idsJSON, err := json.Marshal(req.AgentIDs)
			if err != nil {
				cleanupNewClaims()
				writeError(w, http.StatusInternalServerError, "failed to encode agent_ids")
				return
			}
			if err := h.agentsRepo.UpdateAgentIDs(r.Context(), id, string(idsJSON)); err != nil {
				cleanupNewClaims()
				status := http.StatusInternalServerError
				if err == sql.ErrNoRows {
					status = http.StatusNotFound
				}
				writeError(w, status, "agent not found")
				return
			}
		}
		if req.Name != "" || req.Description != "" || req.Charter != "" {
			if err := h.agentsRepo.UpdateMeta(r.Context(), id, req.Name, req.Description, req.Charter); err != nil {
				cleanupNewClaims()
				status := http.StatusInternalServerError
				if err == sql.ErrNoRows {
					status = http.StatusNotFound
				}
				writeError(w, status, "agent not found")
				return
			}
		}
		// Tags are editable for all agents (including synced ones). Persist only
		// when the caller included the field (non-nil pointer), so omitting it
		// leaves existing tags untouched.
		if req.Tags != nil {
			if err := h.agentsRepo.UpdateTags(r.Context(), id, *req.Tags); err != nil {
				cleanupNewClaims()
				status := http.StatusInternalServerError
				if err == sql.ErrNoRows {
					status = http.StatusNotFound
				}
				writeError(w, status, "agent not found")
				return
			}
		}
		if managedBindingsTouched {
			if err := h.managedAgentBindings.ReplaceForAgent(r.Context(), id, bindings); err != nil {
				cleanupNewClaims()
				writeError(w, http.StatusInternalServerError, "failed to save managed agent bindings")
				return
			}
			h.releaseRemovedManagedAgentBindings(r.Context(), id, beforeBindings, bindings)
		}
		if len(dropAliases) > 0 {
			if err := h.removeAliasesFromOtherAgents(r.Context(), id, dropAliases); err != nil {
				writeError(w, http.StatusInternalServerError, "bindings saved, but could not take the Claude agent ID off the other agent's aliases; force connect again")
				return
			}
		}
		record, err := h.agentsRepo.Get(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to retrieve agent")
			return
		}
		writeJSON(w, http.StatusOK, h.toOperatorAgent(r.Context(), record))

	case http.MethodDelete:
		if !h.can(w, r, authz.ActionAgentWrite, authz.Resource{AgentID: id}) {
			return
		}
		record, err := h.agentsRepo.Get(r.Context(), id)
		if err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, "agent not found")
			return
		}
		// Deleting an agent drops its Claude Managed Agent bindings with it,
		// which disconnects them as a PATCH that removes them would, so it is
		// an admin's call too.
		if h.managedAgentBindings != nil && !h.isAdmin(r) {
			bound, err := h.managedAgentBindings.ListByAgent(r.Context(), id)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to check Claude Managed Agent bindings")
				return
			}
			if len(bound) > 0 {
				writeError(w, http.StatusForbidden, errManagedAgentsAdminOnly)
				return
			}
		}
		if record.VMOrganizationCUID != "" {
			writeError(w, http.StatusConflict, "synced agents are managed by ValidMind; change the org or record type in settings to remove them")
			return
		}
		if err := h.agentsRepo.Delete(r.Context(), id); err != nil {
			status := http.StatusInternalServerError
			if err == sql.ErrNoRows {
				status = http.StatusNotFound
			}
			writeError(w, status, "agent not found")
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// operatorAgentCharterPreview assembles the per-agent charter hierarchy. For synced
// agents (with a VM cuid) it delegates to the ValidMind backend; for local
// agents it returns the agent's own stored charter.
func (h *Handler) operatorAgentCharterPreview(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if id == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	agent, err := h.agentsRepo.Get(r.Context(), id)
	if err != nil {
		status := http.StatusInternalServerError
		if err == sql.ErrNoRows {
			status = http.StatusNotFound
		}
		writeError(w, status, "agent not found")
		return
	}

	var charterFieldKey string
	if h.agentSyncSettingsRepo != nil {
		settings, _ := h.agentSyncSettingsRepo.Get(r.Context())
		charterFieldKey = settings.CharterFieldKey
	}

	// VMOrganizationCUID (mirrored in OperatorAgent.Synced) is the correct "is this
	// a real ValidMind-synced agent" signal. VMCUID alone is NOT — manually
	// created agents get VMCUID reused as their local id (see the create
	// handler above) while VMOrganizationCUID stays empty, precisely so a fake
	// VMCUID is never mistaken for a real ValidMind inventory-model cuid here.
	if agent.VMOrganizationCUID != "" && h.backendClient != nil {
		result, err := h.backendClient.CharterPreview(r.Context(), agent.VMCUID, charterFieldKey, agent.VMOrganizationCUID)
		if err != nil {
			log.Printf("charter-preview: backend call failed for agent %s: %v", id, err)
			writeError(w, http.StatusBadGateway, "failed to assemble charter from ValidMind backend")
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}

	// Local agent (or no backend client): show the agent's own stored charter.
	if agent.Charter != "" {
		header := agent.VMName
		if header == "" {
			header = "This agent"
		}
		writeJSON(w, http.StatusOK, backendclient.CharterPreviewResult{
			Segments: []backendclient.CharterSegment{{
				Kind:   "agent",
				Header: header,
				Text:   agent.Charter,
			}},
			Combined: agent.Charter,
		})
		return
	}
	writeJSON(w, http.StatusOK, backendclient.CharterPreviewResult{
		Segments: []backendclient.CharterSegment{},
		Combined: "",
	})
}

// ─────────────────────────────────────────────────────────────────────────────

func validateRuleInput(req OperatorRuleInput) error {
	switch req.Action {
	case "auto_approve", "auto_deny", "human_approval":
	case "ai_evaluation":
		hasVM := strings.TrimSpace(req.ModelConfigCUID) != ""
		hasLocal := strings.TrimSpace(req.AtryumLLMConfigID) != ""
		if !hasVM && !hasLocal {
			return fmt.Errorf("ai_evaluation rules require either model_config_cuid (ValidMind) or atryum_llm_config_id (local LLM)")
		}
		if hasVM && hasLocal {
			return fmt.Errorf("ai_evaluation rules must specify exactly one of model_config_cuid or atryum_llm_config_id, not both")
		}
	default:
		return fmt.Errorf("action must be one of: auto_approve, auto_deny, human_approval, ai_evaluation")
	}
	return nil
}

func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("uuid generation failed: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func readUintQuery(r *http.Request, key string, fallback uint64) uint64 {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

type ServerOperatorService struct {
	repo          serverRepo
	oauthRepo     *store.OAuthRepo
	client        *mcp.Client
	timeout       time.Duration
	publicBaseURL string
}

type serverRepo interface {
	ListServers(ctx context.Context, filter mcp.ServerFilter) ([]mcp.Upstream, int, error)
	GetServerAny(ctx context.Context, name string) (mcp.Upstream, error)
	GetServerByEndpointSlugAny(ctx context.Context, slug string) (mcp.Upstream, error)
	UpsertServer(ctx context.Context, upstream mcp.Upstream) error
	UpdateServerStatus(ctx context.Context, name string, status mcp.ServerStatus) error
	DeleteServer(ctx context.Context, name string) error
	DisableServer(ctx context.Context, name string) error
}

func NewServerOperatorService(repo serverRepo, oauthRepo *store.OAuthRepo, client *mcp.Client, timeout time.Duration, publicBaseURL string) *ServerOperatorService {
	return &ServerOperatorService{repo: repo, oauthRepo: oauthRepo, client: client, timeout: timeout, publicBaseURL: strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")}
}

func (s *ServerOperatorService) List(ctx context.Context, filter mcp.ServerFilter) (ServerListResponse, error) {
	items, total, err := s.repo.ListServers(ctx, filter)
	if err != nil {
		return ServerListResponse{}, err
	}
	servers := make([]OperatorServer, 0, len(items))
	for _, item := range items {
		servers = append(servers, s.operatorViewWithGrantedScopes(ctx, item))
	}
	return ServerListResponse{Items: servers, Total: total, Offset: filter.Offset, Limit: normalizeLimit(filter.Limit, 50)}, nil
}

func (s *ServerOperatorService) Get(ctx context.Context, name string) (OperatorServer, error) {
	upstream, err := s.repo.GetServerAny(ctx, name)
	if err != nil {
		return OperatorServer{}, err
	}
	return s.operatorViewWithGrantedScopes(ctx, upstream), nil
}

// operatorViewWithGrantedScopes is toOperatorServer + an overlay of the actual
// scope string the AS granted on the latest successful token exchange.
// Pulled separately from oauth_credentials.scope so the UI can show both
// what we requested and what's actually live.
func (s *ServerOperatorService) operatorViewWithGrantedScopes(ctx context.Context, upstream mcp.Upstream) OperatorServer {
	view := toOperatorServer(upstream)
	view.EndpointURL = s.endpointURL(view.EndpointSlug)
	if cred, err := s.oauthRepo.GetCredential(ctx, upstream.Name); err == nil {
		view.OAuthGrantedScopes = cred.Scope
	}
	return view
}

func (s *ServerOperatorService) Upsert(ctx context.Context, name string, req OperatorServerUpsertRequest) (OperatorServer, error) {
	serverName := strings.TrimSpace(name)
	requestedName := strings.TrimSpace(req.Name)
	if serverName == "" {
		serverName = requestedName
	}
	if serverName != "" && requestedName != "" && requestedName != serverName {
		return OperatorServer{}, fmt.Errorf("renaming servers is not supported; create a new server instead")
	}
	if serverName == "" {
		return OperatorServer{}, fmt.Errorf("name is required")
	}
	if mcp.EndpointSlug(serverName) == "" {
		return OperatorServer{}, fmt.Errorf("name must include at least one letter or number")
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		return OperatorServer{}, fmt.Errorf("mode is required")
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	// Load any existing row so we can preserve secrets the caller chose not
	// to re-send. None of them are echoed back by the operator API, so an
	// empty value means "keep the stored one".
	// A server whose credentials can't be decrypted is refused here, by the
	// real error, rather than treated as new and saved over its stored values.
	existing, err := s.repo.GetServerAny(ctx, serverName)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return OperatorServer{}, fmt.Errorf("%w; restore the encryption key, or delete the server and create it again", err)
	}
	endpointSlug := existing.EndpointSlug
	if endpointSlug == "" {
		endpointSlug = mcp.EndpointSlug(serverName)
		if err := s.validateEndpointSlugAvailable(ctx, serverName, endpointSlug); err != nil {
			return OperatorServer{}, err
		}
	}

	upstream := mcp.Upstream{
		Name:         serverName,
		EndpointSlug: endpointSlug,
		Mode:         mcp.UpstreamMode(mode),
		BaseURL:      strings.TrimRight(strings.TrimSpace(req.BaseURL), "/"),
		AuthToken:    req.AuthToken,
		AuthHeaders:  append([]mcp.AuthHeader(nil), req.AuthHeaders...),
		Timeout:      time.Duration(defaultIfZero(req.TimeoutSeconds, 30)) * time.Second,
		Command:      strings.TrimSpace(req.Command),
		Args:         append([]string(nil), req.Args...),
		Env:          cloneEnv(req.Env),
		Enabled:      enabled,
	}
	// Stored credentials belong to the host they were saved for. When the
	// base URL moves to another origin, refuse to carry them over silently.
	hostMoved := upstreamOriginChanged(existing, upstream)
	if err := refuseCredentialsForNewHost(existing, upstream, req, hostMoved); err != nil {
		return OperatorServer{}, err
	}
	// The same goes for a stdio server's environment: it belongs to the
	// command it was saved for.
	if err := refuseEnvForNewCommand(existing, upstream); err != nil {
		return OperatorServer{}, err
	}
	keepStoredCredentials(&upstream, existing, req.ClearAuthToken)

	// OAuth fields from the request body win, except client_secret which
	// uses an empty-means-unchanged semantic (the form never receives the
	// stored secret, so submitting empty must not wipe it). Provenance is
	// flipped to "preshared" only when the admin actually changes the
	// client_id — a re-saved DCR row keeps its "dynamic" tag.
	upstream.OAuthClientID = strings.TrimSpace(req.OAuthClientID)
	upstream.OAuthAuthorizeURL = strings.TrimSpace(req.OAuthAuthorizeURL)
	upstream.OAuthTokenURL = strings.TrimSpace(req.OAuthTokenURL)
	upstream.OAuthScopes = strings.TrimSpace(req.OAuthScopes)
	upstream.OAuthClientRegistration = existing.OAuthClientRegistration
	if strings.TrimSpace(req.OAuthClientSecret) != "" {
		upstream.OAuthClientSecret = req.OAuthClientSecret
	} else {
		upstream.OAuthClientSecret = existing.OAuthClientSecret
	}
	if upstream.OAuthClientID != "" && upstream.OAuthClientID != existing.OAuthClientID {
		upstream.OAuthClientRegistration = mcp.ClientRegistrationPreshared
	}
	if hostMoved && upstream.OAuthClientRegistration != mcp.ClientRegistrationPreshared &&
		upstream.OAuthClientID == existing.OAuthClientID {
		// A dynamically registered client (and the endpoints discovered
		// for it) belongs to the old host's authorization server: drop it
		// so the next connect discovers and registers against the new one.
		upstream.OAuthClientID = ""
		upstream.OAuthClientSecret = ""
		if upstream.OAuthAuthorizeURL == existing.OAuthAuthorizeURL {
			upstream.OAuthAuthorizeURL = ""
		}
		if upstream.OAuthTokenURL == existing.OAuthTokenURL {
			upstream.OAuthTokenURL = ""
		}
	}
	if upstream.OAuthClientID == "" {
		// Cleared — drop provenance so a re-discovery on next save can
		// pick the right registration mode again.
		upstream.OAuthClientRegistration = mcp.ClientRegistrationUnknown
	}

	prepared, prepareErr := authprovider.Prepare(ctx, authprovider.NewRegistryFor(s.client.Network()), upstream)
	if prepareErr == nil {
		upstream = prepared
	}
	upstream.Status = inferServerStatus(upstream)
	if err := validateUpstream(upstream); err != nil {
		return OperatorServer{}, err
	}
	if err := s.repo.UpsertServer(ctx, upstream); err != nil {
		return OperatorServer{}, err
	}
	if hostMoved && s.oauthRepo != nil {
		// The stored OAuth access/refresh tokens were issued for the old
		// host; they would otherwise be sent to the new one. Reconnecting
		// gets tokens for the new host. Only a missing credential skips the
		// cleanup: tokens that can't be decrypted (no key, or the wrong one)
		// are still the old host's, and deleting needs no key.
		if _, err := s.oauthRepo.GetCredential(ctx, serverName); !errors.Is(err, sql.ErrNoRows) {
			if err := s.oauthRepo.DeleteCredential(ctx, serverName); err != nil {
				return OperatorServer{}, fmt.Errorf("remove OAuth credential for the old host: %w", err)
			}
			upstream.Status.AuthStatus = mcp.AuthStatusReauthNeeded
			upstream.Status.ReauthNeeded = true
			action := "base URL changed host: reconnect to authorize the new host"
			upstream.Status.ActionRequired = &action
			if err := s.repo.UpdateServerStatus(ctx, serverName, upstream.Status); err != nil {
				return OperatorServer{}, err
			}
		}
	}
	return s.operatorViewWithGrantedScopes(ctx, upstream), nil
}

// upstreamOrigin returns scheme://host:port for an HTTP base URL, with the
// default port filled in, or "" when it can't be parsed.
func upstreamOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

// upstreamOriginChanged reports whether an existing HTTP server is being
// pointed at a different origin (scheme, host or port).
func upstreamOriginChanged(existing, next mcp.Upstream) bool {
	if existing.Mode != mcp.UpstreamModeHTTP || next.Mode != mcp.UpstreamModeHTTP {
		return false
	}
	if strings.TrimSpace(existing.BaseURL) == "" {
		return false
	}
	return upstreamOrigin(existing.BaseURL) != upstreamOrigin(next.BaseURL)
}

// refuseCredentialsForNewHost rejects an update that would reuse a stored
// credential (left blank in the request) with a different host than the one
// it was saved for: a moved base URL for the bearer token and header values,
// or a moved base URL or token URL for a pre-shared OAuth client secret.
func refuseCredentialsForNewHost(existing, next mcp.Upstream, req OperatorServerUpsertRequest, hostMoved bool) error {
	var reused []string
	if hostMoved {
		if strings.TrimSpace(req.AuthToken) == "" && !req.ClearAuthToken && strings.TrimSpace(existing.AuthToken) != "" {
			reused = append(reused, "bearer token")
		}
		stored := make(map[string]bool, len(existing.AuthHeaders))
		for _, h := range existing.AuthHeaders {
			if strings.TrimSpace(h.Value) != "" {
				stored[strings.ToLower(strings.TrimSpace(h.Name))] = true
			}
		}
		for _, h := range req.AuthHeaders {
			name := strings.TrimSpace(h.Name)
			if name != "" && strings.TrimSpace(h.Value) == "" && stored[strings.ToLower(name)] {
				reused = append(reused, "header "+name)
			}
		}
	}
	if existing.OAuthClientRegistration == mcp.ClientRegistrationPreshared &&
		strings.TrimSpace(existing.OAuthClientSecret) != "" &&
		strings.TrimSpace(req.OAuthClientSecret) == "" {
		reqTokenURL := strings.TrimSpace(req.OAuthTokenURL)
		tokenURLMoved := reqTokenURL != "" && strings.TrimSpace(existing.OAuthTokenURL) != "" &&
			upstreamOrigin(reqTokenURL) != upstreamOrigin(existing.OAuthTokenURL)
		if hostMoved || tokenURLMoved {
			reused = append(reused, "OAuth client secret")
		}
	}
	if len(reused) == 0 {
		return nil
	}
	return fmt.Errorf("the new URL points to a different host than the one these stored credentials were saved for; enter them again (or clear them) to use the new host: %s", strings.Join(reused, ", "))
}

// stdioCommandChanged reports whether an existing stdio server is being
// pointed at a different program: its command or arguments changed. For a
// stdio server those are the destination its environment values go to, as
// the base URL is for an HTTP server's credentials.
func stdioCommandChanged(existing, next mcp.Upstream) bool {
	if existing.Mode != mcp.UpstreamModeStdio || next.Mode != mcp.UpstreamModeStdio {
		return false
	}
	return strings.TrimSpace(existing.Command) != strings.TrimSpace(next.Command) ||
		!slices.Equal(existing.Args, next.Args)
}

// refuseEnvForNewCommand rejects an update that changes a stdio server's
// command or arguments while leaving a stored environment value blank, which
// would otherwise hand the stored value to the new program.
func refuseEnvForNewCommand(existing, next mcp.Upstream) error {
	if !stdioCommandChanged(existing, next) {
		return nil
	}
	var reused []string
	for key, value := range next.Env {
		if strings.TrimSpace(value) == "" && strings.TrimSpace(existing.Env[key]) != "" {
			reused = append(reused, "env "+key)
		}
	}
	if len(reused) == 0 {
		return nil
	}
	sort.Strings(reused)
	return fmt.Errorf("the command or arguments changed from the ones these stored environment values were saved for; enter them again (or remove them) to use the new command: %s", strings.Join(reused, ", "))
}

func (s *ServerOperatorService) validateEndpointSlugAvailable(ctx context.Context, serverName string, slug string) error {
	item, err := s.repo.GetServerByEndpointSlugAny(ctx, slug)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if item.Name != serverName {
		if strings.EqualFold(item.Name, serverName) {
			return fmt.Errorf("server name %q already exists", item.Name)
		}
		return fmt.Errorf("server name %q would use endpoint slug %q, already used by %q", serverName, slug, item.Name)
	}
	return nil
}

func (s *ServerOperatorService) endpointURL(slug string) string {
	if slug == "" {
		return ""
	}
	if s.publicBaseURL == "" {
		return "/mcp/" + slug
	}
	return s.publicBaseURL + "/mcp/" + slug
}

func (s *ServerOperatorService) Delete(ctx context.Context, name string, disable bool) error {
	if disable {
		return s.repo.DisableServer(ctx, name)
	}
	return s.repo.DeleteServer(ctx, name)
}

func (s *ServerOperatorService) Test(ctx context.Context, name string) (ServerTestResponse, error) {
	upstream, err := s.repo.GetServerAny(ctx, name)
	if err != nil {
		return ServerTestResponse{}, err
	}
	if token, tokenErr := store.NewRefreshingOAuthCredentialStore(s.oauthRepo, s.client).GetCredential(ctx, upstream); tokenErr == nil {
		upstream.AuthToken = token.AccessToken
	}
	testCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	result := s.client.TestConnection(testCtx, upstream)
	now := time.Now().UTC()
	upstream.Status.AuthType = inferServerStatus(upstream).AuthType
	upstream.Status.ConnectionStatus = result.ConnectionStatus
	upstream.Status.AuthStatus = result.AuthStatus
	upstream.Status.ReauthNeeded = result.ReauthNeeded
	upstream.Status.LastCheckedAt = &now
	upstream.Status.LastCheckOK = result.LastCheckOK
	upstream.Status.LastErrorSummary = result.LastErrorSummary
	upstream.Status.ActionRequired = result.ActionRequired
	if err := s.repo.UpdateServerStatus(ctx, name, upstream.Status); err != nil {
		return ServerTestResponse{}, err
	}
	return ServerTestResponse{Ok: result.Ok, Message: result.Message, ConnectionStatus: string(result.ConnectionStatus), AuthStatus: string(result.AuthStatus), ReauthNeeded: result.ReauthNeeded, LastCheckedAt: upstream.Status.LastCheckedAt, LastCheckOK: result.LastCheckOK, LastErrorSummary: result.LastErrorSummary, ActionRequired: result.ActionRequired}, nil
}

func (s *ServerOperatorService) StartConnect(ctx context.Context, name string, appBaseURL string) (OAuthConnectStartResponse, error) {
	upstream, err := s.repo.GetServerAny(ctx, name)
	if err != nil {
		return OAuthConnectStartResponse{}, err
	}
	registry := authprovider.NewRegistryFor(s.client.Network())
	provider, err := registry.Get(upstream.OAuthProviderID)
	if err != nil {
		provider, err = registry.Detect(ctx, upstream)
		if err != nil {
			return OAuthConnectStartResponse{}, fmt.Errorf("no connectable auth provider detected for this server")
		}
	}
	stateToken, err := randomToken(24)
	if err != nil {
		return OAuthConnectStartResponse{}, err
	}
	redirectBaseURL := strings.TrimRight(appBaseURL, "/")
	if s.publicBaseURL != "" {
		redirectBaseURL = s.publicBaseURL
	}
	redirectURI := redirectBaseURL + upstreamMCPOAuthCallbackPath
	connectReq, err := provider.BuildConnectRequest(ctx, upstream, redirectURI, stateToken)
	if err != nil {
		return OAuthConnectStartResponse{}, err
	}
	if connectReq.UpstreamPatch != nil {
		connectReq.UpstreamPatch(&upstream)
		if err := s.repo.UpsertServer(ctx, upstream); err != nil {
			return OAuthConnectStartResponse{}, err
		}
	}
	if err := s.oauthRepo.UpsertConnectSession(ctx, store.OAuthConnectSession{State: stateToken, ServerName: name, Status: "pending", CodeVerifier: connectReq.CodeVerifier, RedirectURI: redirectURI, StartedAt: time.Now().UTC()}); err != nil {
		return OAuthConnectStartResponse{}, err
	}
	log.Printf("[mcp-auth] start_connect server=%s state=%s verifier_len=%d redirect_uri=%s", name, stateToken, len(connectReq.CodeVerifier), redirectURI)
	return OAuthConnectStartResponse{ConnectURL: connectReq.URL, State: stateToken}, nil
}

func (s *ServerOperatorService) GetConnectStatus(ctx context.Context, name string) (OAuthConnectStatusResponse, error) {
	session, err := s.oauthRepo.GetLatestConnectSessionByServer(ctx, name)
	if err != nil {
		if err == sql.ErrNoRows {
			return OAuthConnectStatusResponse{Status: "unknown"}, nil
		}
		return OAuthConnectStatusResponse{}, err
	}
	return OAuthConnectStatusResponse{Status: session.Status, Message: session.ErrorMessage, StartedAt: &session.StartedAt, CompletedAt: session.CompletedAt}, nil
}

func (s *ServerOperatorService) CompleteConnect(ctx context.Context, state string, code string, errorText string) (OAuthConnectStatusResponse, error) {
	if strings.TrimSpace(state) == "" {
		return OAuthConnectStatusResponse{}, fmt.Errorf("missing oauth state")
	}
	session, err := s.oauthRepo.GetConnectSession(ctx, state)
	if err != nil {
		return OAuthConnectStatusResponse{}, err
	}
	if errorText != "" {
		now := time.Now().UTC()
		_ = s.oauthRepo.UpsertConnectSession(ctx, store.OAuthConnectSession{State: session.State, ServerName: session.ServerName, Status: "failed", RedirectURI: session.RedirectURI, StartedAt: session.StartedAt, CompletedAt: &now, ErrorMessage: &errorText})
		upstream, getErr := s.repo.GetServerAny(ctx, session.ServerName)
		if getErr == nil {
			upstream.Status.AuthStatus = mcp.AuthStatusReauthNeeded
			upstream.Status.ReauthNeeded = true
			upstream.Status.ConnectionStatus = mcp.ConnectionStatusNeedsAttention
			upstream.Status.LastErrorSummary = &errorText
			action := "retry connect"
			upstream.Status.ActionRequired = &action
			_ = s.repo.UpdateServerStatus(ctx, session.ServerName, upstream.Status)
		}
		return OAuthConnectStatusResponse{Status: "failed", Message: &errorText, StartedAt: &session.StartedAt, CompletedAt: &now}, nil
	}
	if strings.TrimSpace(code) == "" {
		return OAuthConnectStatusResponse{}, fmt.Errorf("missing oauth code")
	}
	// Every failure past this point must mark the connect session as
	// failed. The UI polls the session status and only stops on
	// succeeded/failed, so returning a bare error here would leave it
	// spinning on "pending" forever while the popup closes itself.
	fail := func(upstream *mcp.Upstream, err error) (OAuthConnectStatusResponse, error) {
		now := time.Now().UTC()
		message := err.Error()
		log.Printf("[mcp-auth] complete_connect failed server=%s state=%s err=%v", session.ServerName, session.State, err)
		_ = s.oauthRepo.UpsertConnectSession(ctx, store.OAuthConnectSession{State: session.State, ServerName: session.ServerName, Status: "failed", RedirectURI: session.RedirectURI, StartedAt: session.StartedAt, CompletedAt: &now, ErrorMessage: &message})
		if upstream != nil {
			upstream.Status.AuthStatus = mcp.AuthStatusInvalid
			upstream.Status.ReauthNeeded = true
			upstream.Status.ConnectionStatus = mcp.ConnectionStatusNeedsAttention
			upstream.Status.LastErrorSummary = &message
			action := "retry connect"
			upstream.Status.ActionRequired = &action
			_ = s.repo.UpdateServerStatus(ctx, session.ServerName, upstream.Status)
		}
		return OAuthConnectStatusResponse{Status: "failed", Message: &message, StartedAt: &session.StartedAt, CompletedAt: &now}, nil
	}
	upstream, err := s.repo.GetServerAny(ctx, session.ServerName)
	if err != nil {
		return fail(nil, fmt.Errorf("load server %q: %w", session.ServerName, err))
	}
	registry := authprovider.NewRegistryFor(s.client.Network())
	provider, providerErr := registry.Get(upstream.OAuthProviderID)
	if providerErr != nil {
		provider, providerErr = registry.Detect(ctx, upstream)
	}
	if providerErr != nil {
		return fail(&upstream, providerErr)
	}
	log.Printf("[mcp-auth] complete_connect server=%s state=%s provider=%s token_url=%s redirect_uri=%s", session.ServerName, session.State, provider.ID(), upstream.OAuthTokenURL, session.RedirectURI)
	token, err := provider.ExchangeAuthCode(ctx, s.client, upstream, code, session.RedirectURI, authprovider.ConnectSession{State: session.State, CodeVerifier: session.CodeVerifier})
	if err != nil {
		return fail(&upstream, err)
	}
	if err := s.oauthRepo.UpsertCredential(ctx, store.OAuthCredential{ServerName: session.ServerName, AccessToken: token.AccessToken, RefreshToken: token.RefreshToken, TokenType: token.TokenType, Scope: token.Scope, ExpiresAt: token.ExpiresAt}); err != nil {
		return fail(&upstream, fmt.Errorf("store oauth credential: %w", err))
	}
	upstream.AuthToken = token.AccessToken
	upstream.Status.AuthType = mcp.AuthTypeHosted
	upstream.Status.AuthStatus = mcp.AuthStatusReady
	upstream.Status.ReauthNeeded = false
	upstream.Status.ConnectionStatus = mcp.ConnectionStatusReady
	upstream.Status.LastErrorSummary = nil
	upstream.Status.ActionRequired = nil
	now := time.Now().UTC()
	upstream.Status.LastCheckedAt = &now
	upstream.Status.LastCheckOK = true
	if err := s.repo.UpdateServerStatus(ctx, session.ServerName, upstream.Status); err != nil {
		return fail(nil, fmt.Errorf("update server status: %w", err))
	}
	log.Printf("[mcp-auth] complete_connect succeeded server=%s state=%s token_type=%s scope=%q has_refresh=%t", session.ServerName, session.State, token.TokenType, token.Scope, token.RefreshToken != "")
	message := "connected successfully"
	if err := s.oauthRepo.UpsertConnectSession(ctx, store.OAuthConnectSession{State: session.State, ServerName: session.ServerName, Status: "succeeded", RedirectURI: session.RedirectURI, StartedAt: session.StartedAt, CompletedAt: &now, ErrorMessage: nil}); err != nil {
		return OAuthConnectStatusResponse{}, err
	}
	return OAuthConnectStatusResponse{Status: "succeeded", Message: &message, StartedAt: &session.StartedAt, CompletedAt: &now}, nil
}

func (h *Handler) externalInvocations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req invocation.ExternalSubmitRequest
	if err := decodeArguments(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.RequestID == nil {
		if rid := strings.TrimSpace(r.Header.Get("X-Request-Id")); rid != "" {
			req.RequestID = &rid
		}
	}
	if req.IdempotencyKey == nil {
		if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
			req.IdempotencyKey = &key
		}
	}
	// Header fallbacks for callers that can't (or don't) put their
	// harness identity in the JSON body. Body fields win.
	if req.ClientName == "" {
		if v := strings.TrimSpace(r.Header.Get("X-Atryum-Client-Name")); v != "" {
			req.ClientName = v
		}
	}
	if req.ClientVersion == "" {
		if v := strings.TrimSpace(r.Header.Get("X-Atryum-Client-Version")); v != "" {
			req.ClientVersion = v
		}
	}
	// TODO(sc-16270): the User-Agent header is an additional fallback signal
	// for identifying raw-script callers (curl, python-requests, etc.). We're
	// leaving it as a debug log for now while we figure out what shapes
	// actually show up in the wild. If patterns emerge, plumb through a
	// real user_agent column and capture here.
	h.debugf("external submit user-agent=%q", r.Header.Get("User-Agent"))

	resp, err := h.svc.Submit(r.Context(), req)
	if err != nil {
		writePublicError(w, r, submitErrorStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ─── Plan handlers ────────────────────────────────────────────────────────────

// externalSessions mints a harness session (POST /api/v1/external/sessions).
//
// Deprecated: harnesses should instead send client_session_id on every
// /api/v1/external/invocations call and let Atryum get-or-create the internal
// session server-side (keyed by agent binding + client_session_id). This
// endpoint stays fully functional for explicit-control callers and back-compat.
//
// On the old flow the harness calls this once at startup and echoes the
// returned session_id on every subsequent /api/v1/external/invocations call,
// letting Atryum rebuild the judge's context from prior tool calls in the same
// session.
func (h *Handler) externalSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req invocation.CreateSessionRequest
	if !decodeOptionalJSON(w, r, &req) {
		return
	}
	agentID := auth.AgentIDFromContext(r.Context())
	if agentID == "" {
		agentID = strings.TrimSpace(req.AgentID)
	}
	resp, err := h.svc.CreateSession(r.Context(), req, agentID)
	if err != nil {
		writePublicError(w, r, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

// PlanApproveRequest optionally overrides the pass TTL the agent requested.
type PlanApproveRequest struct {
	TTLSeconds int `json:"ttl_seconds,omitempty"`
	// ActorID is honored only from the machine key; see reviewActor.
	ActorID string `json:"actor_id,omitempty"`
}

type PlanDenyRequest struct {
	Message string `json:"message,omitempty"`
	// ActorID is honored only from the machine key; see reviewActor.
	ActorID string `json:"actor_id,omitempty"`
}

type PlanReviseRequest struct {
	Feedback string `json:"feedback"`
	// ActorID is honored only from the machine key; see reviewActor.
	ActorID string `json:"actor_id,omitempty"`
}

// PlanExpireRequest is the optional body of a plan's expire route.
type PlanExpireRequest struct {
	// ActorID is honored only from the machine key; see reviewActor.
	ActorID string `json:"actor_id,omitempty"`
}

// PlanDetailResponse is the review detail view: the plan plus its direct revisions.
type PlanDetailResponse struct {
	invocation.Plan
	Revisions []invocation.Plan `json:"revisions"`
}

// externalPlans handles POST /api/v1/external/plans — an agent proposing a
// plan for review before executing any tools.
func (h *Handler) externalPlans(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req invocation.PlanSubmitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	// Plan actions are scoped to their source, and later tool calls only
	// match actions declared for the same source. Agents copy the submission
	// endpoint from the plan hint verbatim, so a ?source= query parameter is
	// a far more reliable channel for the harness source than a body field
	// the agent must remember to write. Body fields win.
	if req.Source == "" {
		req.Source = strings.TrimSpace(r.URL.Query().Get("source"))
	}
	// Header fallbacks for callers that can't (or don't) put their
	// harness identity in the JSON body. Body fields win.
	if req.ClientName == "" {
		if v := strings.TrimSpace(r.Header.Get("X-Atryum-Client-Name")); v != "" {
			req.ClientName = v
		}
	}
	if req.ClientVersion == "" {
		if v := strings.TrimSpace(r.Header.Get("X-Atryum-Client-Version")); v != "" {
			req.ClientVersion = v
		}
	}
	plan, err := h.svc.SubmitPlan(r.Context(), req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, invocation.ErrAgentDisabled) {
			status = http.StatusForbidden
		}
		if errors.Is(err, invocation.ErrPlanConflict) {
			// revision_of names a plan decided or cancelled meanwhile.
			status = http.StatusConflict
		}
		writePublicError(w, r, status, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// planOwnedByCaller enforces agent scoping on the external plan endpoints.
// When the request carries a verified identity (OAuth via agentRuntimeHandler,
// or the no-auth agent_id hint) it must match the plan's agent. Anonymous
// callers (auth disabled, no hint) are not scoped — there is no identity to
// enforce, matching the external invocation endpoints' trust model.
func planOwnedByCaller(r *http.Request, plan invocation.Plan) bool {
	callerID := auth.AgentIDFromContext(r.Context())
	return callerID == "" || callerID == plan.AgentID
}

// externalPlanDetail handles GET /api/v1/external/plans/{id} (decision polling)
// and POST /api/v1/external/plans/{id}/cancel.
func (h *Handler) externalPlanDetail(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/external/plans/"), "/")
	if trimmed == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if strings.HasSuffix(trimmed, "/cancel") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(strings.TrimSuffix(trimmed, "/cancel"), "/")
		existing, err := h.svc.GetPlan(r.Context(), id)
		if err != nil {
			writeLookupError(w, r, err)
			return
		}
		// 404 (not 403) on ownership mismatch so callers cannot probe for
		// other agents' plan IDs.
		if !planOwnedByCaller(r, existing) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		plan, err := h.svc.CancelPlan(r.Context(), id)
		if err != nil {
			// A plan past cancelling (or cancelled meanwhile) is the agent's
			// to know; a store failure is not.
			status := http.StatusBadRequest
			if errors.Is(err, invocation.ErrPlanConflict) {
				status = http.StatusConflict
			}
			writePublicError(w, r, status, err)
			return
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// A path the route doesn't serve, such as {id}/events, is looked up as a
	// plan ID and answered like any unknown plan.
	plan, err := h.svc.GetPlan(r.Context(), trimmed)
	if err != nil {
		writeLookupError(w, r, err)
		return
	}
	if !planOwnedByCaller(r, plan) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// reviewPlans handles GET /api/v1/plans.
func (h *Handler) reviewPlans(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	filter := invocation.PlanListFilter{
		Offset:  readUintQuery(r, "offset", 0),
		Limit:   readUintQuery(r, "limit", 50),
		Status:  strings.TrimSpace(r.URL.Query().Get("status")),
		AgentID: strings.TrimSpace(r.URL.Query().Get("agent_id")),
	}
	resp, err := h.svc.ListPlans(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) reviewPlanStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	filter := invocation.PlanListFilter{
		Offset:  readUintQuery(r, "offset", 0),
		Limit:   readUintQuery(r, "limit", 50),
		Status:  strings.TrimSpace(r.URL.Query().Get("status")),
		AgentID: strings.TrimSpace(r.URL.Query().Get("agent_id")),
	}
	ctx := r.Context()
	lastPayload := ""
	for {
		resp, err := h.svc.ListPlans(ctx, filter)
		if err != nil {
			fmt.Fprintf(w, "event: error\ndata: %s\n\n", mustJSONString(map[string]any{"message": err.Error()}))
			flusher.Flush()
			return
		}
		payload := mustJSONString(resp)
		if payload != lastPayload {
			fmt.Fprintf(w, "event: plans\ndata: %s\n\n", payload)
			flusher.Flush()
			lastPayload = payload
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// reviewPlanDetail handles GET /api/v1/plans/{id}, GET .../{id}/events,
// and POST .../{id}/approve|deny|revise|expire.
func (h *Handler) reviewPlanDetail(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/plans/"), "/")
	if trimmed == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if strings.HasSuffix(trimmed, "/events") {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(strings.TrimSuffix(trimmed, "/events"), "/")
		filter := invocation.EventListFilter{Offset: readUintQuery(r, "offset", 0), Limit: readUintQuery(r, "limit", 200)}
		events, err := h.svc.PlanEvents(r.Context(), id, filter)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, events)
		return
	}
	if strings.HasSuffix(trimmed, "/approve") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(strings.TrimSuffix(trimmed, "/approve"), "/")
		var req PlanApproveRequest
		if !decodeOptionalJSON(w, r, &req) {
			return
		}
		plan, err := h.svc.ApprovePlan(r.Context(), id, req.TTLSeconds, reviewActor(r, req.ActorID))
		if err != nil {
			writePlanDecisionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	if strings.HasSuffix(trimmed, "/deny") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(strings.TrimSuffix(trimmed, "/deny"), "/")
		var req PlanDenyRequest
		if !decodeOptionalJSON(w, r, &req) {
			return
		}
		plan, err := h.svc.DenyPlan(r.Context(), id, req.Message, reviewActor(r, req.ActorID))
		if err != nil {
			writePlanDecisionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	if strings.HasSuffix(trimmed, "/revise") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(strings.TrimSuffix(trimmed, "/revise"), "/")
		var req PlanReviseRequest
		if !decodeOptionalJSON(w, r, &req) {
			return
		}
		if strings.TrimSpace(req.Feedback) == "" {
			writeError(w, http.StatusBadRequest, "feedback is required")
			return
		}
		plan, err := h.svc.RequestPlanRevision(r.Context(), id, req.Feedback, reviewActor(r, req.ActorID))
		if err != nil {
			writePlanDecisionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	if strings.HasSuffix(trimmed, "/expire") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(strings.TrimSuffix(trimmed, "/expire"), "/")
		var req PlanExpireRequest
		if !decodeOptionalJSON(w, r, &req) {
			return
		}
		plan, err := h.svc.ExpirePlan(r.Context(), id, reviewActor(r, req.ActorID))
		if err != nil {
			writePlanDecisionError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	plan, err := h.svc.GetPlan(r.Context(), trimmed)
	if err != nil {
		status := http.StatusInternalServerError
		if err == sql.ErrNoRows {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}
	revisions, err := h.svc.ListPlanRevisions(r.Context(), trimmed)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, PlanDetailResponse{Plan: plan, Revisions: revisions})
}

// operatorManagedAgentSessions registers a Claude Managed Agents session for
// Atryum to watch. Once registered, Atryum streams the session's events into
// the invocations table and gates blocking tool calls through approval rules.
func (h *Handler) operatorManagedAgentSessions(w http.ResponseWriter, r *http.Request) {
	if h.managedAgents == nil {
		h.debugf("managed-agents session registration rejected: bridge not configured method=%s path=%s remote=%s", r.Method, r.URL.Path, r.RemoteAddr)
		writeError(w, http.StatusNotImplemented, "managed agents bridge not configured (set [managed_agents].api_key)")
		return
	}
	if r.Method == http.MethodGet {
		sessions, err := h.managedAgents.ListSessions(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, ManagedAgentSessionListResponse{Items: sessions})
		return
	}
	if r.Method == http.MethodDelete {
		deleted, err := h.managedAgents.ClearSessions(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, ManagedAgentSessionClearResponse{Deleted: deleted})
		return
	}
	if r.Method != http.MethodPost {
		h.debugf("managed-agents session registration rejected: method not allowed method=%s path=%s remote=%s", r.Method, r.URL.Path, r.RemoteAddr)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req managedagents.RegisterSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.debugf("managed-agents session registration rejected: invalid json remote=%s err=%v", r.RemoteAddr, err)
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	h.debugf("managed-agents session registration request session_id=%q account=%q agent_id=%q description=%q remote=%s", req.SessionID, req.Account, req.AgentID, req.Description, r.RemoteAddr)
	resp, err := h.managedAgents.RegisterSession(r.Context(), req)
	if err != nil {
		h.debugf("managed-agents session registration failed session_id=%q account=%q agent_id=%q err=%v", req.SessionID, req.Account, req.AgentID, err)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.debugf("managed-agents session registered session_id=%q account=%q agent_id=%q last_event_id=%q", resp.SessionID, resp.Account, resp.AgentID, resp.LastEventID)
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) operatorManagedAgentSessionDetail(w http.ResponseWriter, r *http.Request) {
	if h.managedAgents == nil {
		writeError(w, http.StatusNotImplemented, "managed agents bridge not configured (set [managed_agents].api_key)")
		return
	}
	if r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rawID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/managed-agents/sessions/"), "/")
	sessionID, err := url.PathUnescape(rawID)
	if err != nil || strings.TrimSpace(sessionID) == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err := h.managedAgents.DeleteSession(r.Context(), sessionID); err != nil {
		status := http.StatusBadRequest
		if err == sql.ErrNoRows {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) operatorManagedAgentAccounts(w http.ResponseWriter, r *http.Request) {
	if h.managedAgents == nil {
		writeError(w, http.StatusNotImplemented, "managed agents bridge not configured (set [managed_agents].api_key)")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, ManagedAgentAccountListResponse{Items: h.managedAgents.Accounts()})
}

func (h *Handler) operatorManagedAgents(w http.ResponseWriter, r *http.Request) {
	if h.managedAgents == nil {
		writeError(w, http.StatusNotImplemented, "managed agents bridge not configured (set [managed_agents].api_key)")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	agents, err := h.managedAgents.ListAgents(r.Context(), managedagents.ListAgentsRequest{
		Account: r.URL.Query().Get("account"),
		Query:   r.URL.Query().Get("q"),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ManagedAgentListResponse{Items: agents})
}

func (h *Handler) externalInvocationDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/external/invocations/"), "/")
	if id == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		resp, err := h.svc.Get(r.Context(), id)
		if err != nil {
			// Not-found and not-owner map to the same generic 404 so a
			// non-owning caller can't distinguish "doesn't exist" from
			// "exists but belongs to another agent" (existence would
			// otherwise leak through the error path).
			if errors.Is(err, invocation.ErrNotOwner) {
				writeError(w, http.StatusNotFound, publicNotFoundMessage)
				return
			}
			writeLookupError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	case http.MethodPatch:
		var update invocation.ExternalExecutionUpdate
		if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		resp, err := h.svc.RecordExecution(r.Context(), id, update)
		if err != nil {
			status := http.StatusBadRequest
			switch {
			case err == sql.ErrNoRows:
				status = http.StatusNotFound
			case errors.Is(err, invocation.ErrNotOwner), errors.Is(err, invocation.ErrNotExternal):
				status = http.StatusForbidden
			case errors.Is(err, invocation.ErrInvalidTransition):
				status = http.StatusConflict
			}
			writePublicError(w, r, status, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// keepStoredCredentials fills secrets the request left empty from the stored
// server, so saving a server without re-entering its credentials keeps them.
// Each kind is carried over only when the server keeps its mode: the bearer
// token and header values from HTTP to HTTP, env values from stdio to stdio
// (for an HTTP server, env is the storage encoding of its custom headers,
// which are merged by name). A credential stored under the other mode is
// never reused.
func keepStoredCredentials(upstream *mcp.Upstream, existing mcp.Upstream, clearAuthToken bool) {
	bothHTTP := upstream.Mode == mcp.UpstreamModeHTTP && existing.Mode == mcp.UpstreamModeHTTP
	if clearAuthToken {
		upstream.AuthToken = ""
	} else if strings.TrimSpace(upstream.AuthToken) == "" && bothHTTP {
		upstream.AuthToken = existing.AuthToken
	}

	if len(upstream.AuthHeaders) > 0 {
		stored := make(map[string]string, len(existing.AuthHeaders))
		if bothHTTP {
			for _, header := range existing.AuthHeaders {
				stored[strings.ToLower(strings.TrimSpace(header.Name))] = header.Value
			}
		}
		merged := make([]mcp.AuthHeader, 0, len(upstream.AuthHeaders))
		for _, header := range upstream.AuthHeaders {
			name := strings.TrimSpace(header.Name)
			value := header.Value
			if strings.TrimSpace(value) == "" {
				value = stored[strings.ToLower(name)]
			}
			if name == "" || strings.TrimSpace(value) == "" {
				continue
			}
			merged = append(merged, mcp.AuthHeader{Name: name, Value: value})
		}
		upstream.AuthHeaders = merged
	}

	if upstream.Mode == mcp.UpstreamModeStdio && existing.Mode == mcp.UpstreamModeStdio {
		for key, value := range upstream.Env {
			if strings.TrimSpace(value) == "" {
				if storedValue, ok := existing.Env[key]; ok {
					upstream.Env[key] = storedValue
				}
			}
		}
	}
}

func toOperatorAuthHeaders(headers []mcp.AuthHeader) []OperatorAuthHeader {
	if len(headers) == 0 {
		return nil
	}
	out := make([]OperatorAuthHeader, 0, len(headers))
	for _, header := range headers {
		out = append(out, OperatorAuthHeader{Name: header.Name, HasValue: strings.TrimSpace(header.Value) != ""})
	}
	return out
}

// redactEnv returns env's keys with every value blanked.
func redactEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for key := range env {
		out[key] = ""
	}
	return out
}

func toOperatorServer(upstream mcp.Upstream) OperatorServer {
	endpointSlug := upstream.EndpointSlug
	if endpointSlug == "" {
		endpointSlug = mcp.EndpointSlug(upstream.Name)
	}
	return OperatorServer{Name: upstream.Name, EndpointSlug: endpointSlug, Mode: string(upstream.Mode), BaseURL: upstream.BaseURL, HasAuthToken: strings.TrimSpace(upstream.AuthToken) != "", AuthHeaders: toOperatorAuthHeaders(upstream.AuthHeaders), TimeoutSeconds: int(upstream.Timeout / time.Second), Command: upstream.Command, Args: append([]string(nil), upstream.Args...), Env: redactEnv(upstream.Env), Enabled: upstream.Enabled, AuthType: string(upstream.Status.AuthType), ConnectionStatus: string(upstream.Status.ConnectionStatus), AuthStatus: string(upstream.Status.AuthStatus), ReauthNeeded: upstream.Status.ReauthNeeded, LastCheckedAt: upstream.Status.LastCheckedAt, LastCheckOK: upstream.Status.LastCheckOK, LastErrorSummary: upstream.Status.LastErrorSummary, ActionRequired: upstream.Status.ActionRequired, OAuthProviderID: upstream.OAuthProviderID, OAuthProviderLabel: upstream.OAuthProviderLabel, OAuthClientRegistration: string(upstream.OAuthClientRegistration), OAuthClientID: upstream.OAuthClientID, OAuthAuthorizeURL: upstream.OAuthAuthorizeURL, OAuthTokenURL: upstream.OAuthTokenURL, OAuthScopes: upstream.OAuthScopes, HasOAuthClientSecret: strings.TrimSpace(upstream.OAuthClientSecret) != "", CredentialError: upstream.CredentialError}
}

func validateUpstream(upstream mcp.Upstream) error {
	switch upstream.Mode {
	case mcp.UpstreamModeHTTP:
		if upstream.BaseURL == "" {
			return fmt.Errorf("base_url is required for http mode")
		}
	case mcp.UpstreamModeStdio:
		if upstream.Command == "" {
			return fmt.Errorf("command is required for stdio mode")
		}
		if err := mcp.CheckStdioPassthrough(upstream.Name, upstream.Env); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported mode %q", upstream.Mode)
	}
	return nil
}

func defaultIfZero(value int, fallback int) int {
	if value == 0 {
		return fallback
	}
	return value
}

func normalizeLimit(limit uint64, fallback uint64) uint64 {
	if limit == 0 {
		return fallback
	}
	return limit
}

func cloneEnv(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func inferServerStatus(upstream mcp.Upstream) mcp.ServerStatus {
	copyUpstream := upstream
	copyUpstream.Status.ConnectionStatus = mcp.ConnectionStatusUnknown
	if !copyUpstream.Enabled {
		copyUpstream.Status.ConnectionStatus = mcp.ConnectionStatusDisabled
	}
	if copyUpstream.Mode == mcp.UpstreamModeHTTP {
		if strings.TrimSpace(copyUpstream.OAuthProviderID) != "" {
			switch copyUpstream.OAuthProviderID {
			case "bearer_token":
				copyUpstream.Status.AuthType = mcp.AuthTypeBearer
				if strings.TrimSpace(copyUpstream.AuthToken) == "" {
					copyUpstream.Status.AuthStatus = mcp.AuthStatusMissingCredentials
					action := "add a bearer token"
					copyUpstream.Status.ActionRequired = &action
				} else {
					copyUpstream.Status.AuthStatus = mcp.AuthStatusUnknown
				}
			case "custom_headers":
				copyUpstream.Status.AuthType = mcp.AuthTypeEnv
				copyUpstream.Status.AuthStatus = mcp.AuthStatusUnknown
			case "oauth_dcr":
				copyUpstream.Status.AuthType = mcp.AuthTypeHosted
				copyUpstream.Status.AuthStatus = mcp.AuthStatusMissingCredentials
				action := "dynamic client registration is not implemented yet"
				copyUpstream.Status.ActionRequired = &action
			default:
				copyUpstream.Status.AuthType = mcp.AuthTypeHosted
				copyUpstream.Status.AuthStatus = mcp.AuthStatusMissingCredentials
				action := "connect this server"
				copyUpstream.Status.ActionRequired = &action
			}
		} else if strings.TrimSpace(copyUpstream.AuthToken) != "" {
			copyUpstream.Status.AuthType = mcp.AuthTypeBearer
			copyUpstream.Status.AuthStatus = mcp.AuthStatusUnknown
		} else {
			copyUpstream.Status.AuthType = mcp.AuthTypeHosted
			copyUpstream.Status.AuthStatus = mcp.AuthStatusUnknown
		}
	} else {
		copyUpstream.Status.AuthType = mcp.AuthTypeNone
		for key, value := range copyUpstream.Env {
			upper := strings.ToUpper(key)
			if value != "" && (strings.Contains(upper, "TOKEN") || strings.Contains(upper, "KEY") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "PASSWORD")) {
				copyUpstream.Status.AuthType = mcp.AuthTypeEnv
				break
			}
		}
		copyUpstream.Status.AuthStatus = mcp.AuthStatusUnknown
	}
	if !copyUpstream.Enabled {
		copyUpstream.Status.ConnectionStatus = mcp.ConnectionStatusDisabled
		message := "enable the server to use it"
		copyUpstream.Status.ActionRequired = &message
	}
	return copyUpstream.Status
}

func (h *Handler) writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	body, _ := json.Marshal(result)
	writeJSON(w, http.StatusOK, jsonRPCResponse{JSONRPC: "2.0", ID: id, Result: body})
}

// disabledAgentRefuser is the service's check that the calling identity does
// not resolve to a disabled agent.
type disabledAgentRefuser interface {
	RefuseDisabledAgent(ctx context.Context, agentID string) error
}

var _ disabledAgentRefuser = (*invocation.Service)(nil)

// refuseDisabledAgent returns invocation.ErrAgentDisabled when the calling
// identity resolves to a disabled agent, and nil when the service can't tell.
func (h *Handler) refuseDisabledAgent(ctx context.Context) error {
	refuser, ok := h.svc.(disabledAgentRefuser)
	if !ok {
		return nil
	}
	return refuser.RefuseDisabledAgent(ctx, auth.AgentIDFromContext(ctx))
}

func (h *Handler) forwardProxyEnvelope(ctx context.Context, server string, envelope mcp.Envelope, protocolVersion string) (mcp.ForwardResult, bool) {
	if h.forwarder == nil {
		h.debugf("forward proxy skipped server=%s method=%s reason=no_forwarder", server, envelope.Method)
		return mcp.ForwardResult{}, false
	}
	resolver, ok := h.svc.(interface {
		ResolveContext(context.Context, string) (mcp.Upstream, error)
	})
	if !ok {
		h.debugf("forward proxy skipped server=%s method=%s reason=no_resolver", server, envelope.Method)
		return mcp.ForwardResult{}, false
	}
	upstream, err := resolver.ResolveContext(mcp.WithPurpose(ctx, mcp.PurposeForward), server)
	if err != nil {
		h.debugf("forward proxy resolve failed server=%s method=%s err=%v", server, envelope.Method, err)
		return mcp.ForwardResult{}, false
	}
	result, err := h.forwarder.ForwardEnvelope(ctx, upstream, envelope, protocolVersion)
	if err != nil {
		h.debugf("forward proxy upstream failed server=%s method=%s protocol=%s err=%v", server, envelope.Method, protocolVersion, err)
		return mcp.ForwardResult{}, false
	}
	h.debugf("forward proxy upstream response server=%s method=%s status=%d content_type=%q protocol=%q session_expired=%t", server, envelope.Method, result.StatusCode, result.ContentType, result.ProtocolVersion, result.SessionExpired)
	return result, true
}

func responseBodyForDownstream(r *http.Request, id json.RawMessage, forwarded mcp.ForwardResult) ([]byte, string, error) {
	contentType := forwarded.ContentType
	if contentType == "" {
		contentType = "application/json"
	}
	if !strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return forwarded.Body, contentType, nil
	}
	if acceptsEventStream(r) {
		return forwarded.Body, contentType, nil
	}
	body, err := mcp.DecodeJSONRPCPayload(forwarded, id)
	if err != nil {
		return nil, "", err
	}
	return body, "application/json", nil
}

func acceptsEventStream(r *http.Request) bool {
	for _, value := range strings.Split(r.Header.Get("Accept"), ",") {
		mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(value))
		if err != nil {
			continue
		}
		if !strings.EqualFold(mediaType, "text/event-stream") {
			continue
		}
		if q, ok := params["q"]; ok {
			weight, err := strconv.ParseFloat(q, 64)
			if err != nil || weight <= 0 {
				continue
			}
		}
		return true
	}
	return false
}

func negotiateProtocolVersion(method, header string, params json.RawMessage) string {
	var payload struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if strings.TrimSpace(method) == "initialize" {
		if err := json.Unmarshal(params, &payload); err == nil {
			if v := normalizeProtocolVersion(payload.ProtocolVersion); v != "" {
				return v
			}
		}
	}
	if v := normalizeProtocolVersion(header); v != "" {
		return v
	}
	if strings.TrimSpace(method) != "initialize" {
		if err := json.Unmarshal(params, &payload); err == nil {
			if v := normalizeProtocolVersion(payload.ProtocolVersion); v != "" {
				return v
			}
		}
	}
	if strings.TrimSpace(method) == "initialize" {
		return mcp.MCPProtocolVersion2025_06_18
	}
	return mcp.DefaultMCPProtocolVersion
}

func normalizeProtocolVersion(value string) string {
	switch strings.TrimSpace(value) {
	case mcp.MCPProtocolVersion2025:
		return mcp.MCPProtocolVersion2025
	case mcp.MCPProtocolVersion2025_06_18:
		return mcp.MCPProtocolVersion2025_06_18
	case mcp.MCPProtocolVersion2025_03_26:
		return mcp.MCPProtocolVersion2025_03_26
	case mcp.MCPProtocolVersion2024:
		return mcp.MCPProtocolVersion2024
	default:
		return ""
	}
}

func setMCPProtocolVersionHeader(w http.ResponseWriter, version string) {
	if strings.TrimSpace(version) == "" {
		return
	}
	w.Header().Set("MCP-Protocol-Version", version)
}

func (h *Handler) writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	h.writeRPCErrorStatus(w, http.StatusOK, id, code, message)
}

func (h *Handler) writeRPCErrorStatus(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	errBody, _ := json.Marshal(map[string]any{"code": code, "message": message})
	writeJSON(w, status, jsonRPCResponse{JSONRPC: "2.0", ID: id, Error: errBody})
}

func normalizeToolCallResult(raw json.RawMessage, isError bool) any {
	if len(raw) == 0 {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}, "isError": isError}
	}
	var existing map[string]any
	if err := json.Unmarshal(raw, &existing); err == nil {
		if _, ok := existing["content"]; ok {
			if _, has := existing["isError"]; !has && isError {
				existing["isError"] = true
			}
			return existing
		}
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}, "isError": isError}
}

// recordInitializeClientInfo captures the MCP `initialize.clientInfo` so it
// can later be attached to invocations. It:
//   - Always stashes the snapshot in the in-memory session cache keyed by
//     `Mcp-Session-Id` (or remote-addr + UA fallback) so anonymous /mcp/
//     callers still get an Agent column populated for follow-up tools/call
//     requests on the same session.
//   - Additionally upserts into the agent_clients table when both an
//     authenticated agent_id and a configured recorder are present.
//
// Best-effort throughout: parse errors or repo failures must not break the
// initialize handshake.
func (h *Handler) recordInitializeClientInfo(r *http.Request, params json.RawMessage) {
	var payload struct {
		ClientInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
	}
	if len(params) > 0 {
		_ = json.Unmarshal(params, &payload)
	}
	name := strings.TrimSpace(payload.ClientInfo.Name)
	version := strings.TrimSpace(payload.ClientInfo.Version)
	if name == "" && version == "" {
		return
	}
	snap := clientInfoSnapshot{Name: name, Version: version, At: time.Now().UTC()}
	if key := sessionKeyFromRequest(r); key != "" {
		h.clientInfoMu.Lock()
		h.clientInfoCache[key] = snap
		// Bound the cache so a noisy fleet of agents can't grow it
		// unboundedly. 1024 entries is plenty for a dev / single-tenant
		// instance; oldest evicted opportunistically.
		if len(h.clientInfoCache) > 1024 {
			var oldestKey string
			var oldestAt time.Time
			for k, v := range h.clientInfoCache {
				if oldestKey == "" || v.At.Before(oldestAt) {
					oldestKey, oldestAt = k, v.At
				}
			}
			delete(h.clientInfoCache, oldestKey)
		}
		h.clientInfoMu.Unlock()
	}
}

// lookupClientInfo returns any clientInfo captured for the request's session
// key (set on a prior `initialize` call). Used so that anonymous tools/call
// requests can still carry through "Amp 0.0.1234"-style context.
func (h *Handler) lookupClientInfo(r *http.Request) (clientInfoSnapshot, bool) {
	key := sessionKeyFromRequest(r)
	if key == "" {
		return clientInfoSnapshot{}, false
	}
	h.clientInfoMu.RLock()
	snap, ok := h.clientInfoCache[key]
	h.clientInfoMu.RUnlock()
	return snap, ok
}

// sessionKeyFromRequest produces a best-effort identifier for the agent
// session originating this HTTP request, within the request's tenant.
// Prefers the standard MCP `Mcp-Session-Id` header when the client sets it;
// falls back to remote IP + User-Agent which is usually distinct enough for
// local dev. Both are the client's to choose, so the tenant leads the key:
// one tenant's session never stands for another's.
func sessionKeyFromRequest(r *http.Request) string {
	key := sessionKeyWithinTenant(r)
	if key == "" {
		return ""
	}
	return tenant.From(r.Context()) + "\x00" + key
}

func sessionKeyWithinTenant(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("Mcp-Session-Id")); v != "" {
		return "sid:" + v
	}
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > -1 {
		host = host[:i]
	}
	ua := strings.TrimSpace(r.Header.Get("User-Agent"))
	if host == "" && ua == "" {
		return ""
	}
	return "addr:" + host + "|ua:" + ua
}

func compactRequestID(id json.RawMessage) string {
	if len(id) == 0 {
		return ""
	}
	return string(id)
}

func stringPtr(v string) *string { return &v }

func invocationSignature(items []invocation.InvocationResponse) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		completed := ""
		if item.CompletedAt != nil {
			completed = item.CompletedAt.UTC().Format(time.RFC3339Nano)
		}
		parts = append(parts, item.InvocationID+"|"+string(item.Status)+"|"+completed+"|"+item.Summary)
	}
	return strings.Join(parts, ",")
}

func mustJSONString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func randomToken(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func escapeHTMLString(value string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return replacer.Replace(value)
}

func (h *Handler) emitTraceEvent(ctx context.Context, server string, eventType string, payload map[string]any) error {
	if h.debug {
		log.Printf("[mcp] trace server=%s event=%s payload=%v", server, eventType, payload)
	}
	return nil
}

func (h *Handler) debugf(format string, args ...any) {
	if !h.debug {
		return
	}
	log.Print("[mcp] " + mcp.RedactSecretsForLog(fmt.Sprintf(format, args...)))
}
