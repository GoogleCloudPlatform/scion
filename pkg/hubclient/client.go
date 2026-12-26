// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package hubclient provides a Go client for the Scion Hub API.
package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	_ "github.com/GoogleCloudPlatform/scion/pkg/transportauth/cmdsource"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// Client is the interface for the Hub API client.
// This interface enables mocking for tests.
type Client interface {
	// Agents returns the agent operations interface.
	Agents() AgentService

	// ProjectAgents returns the agent operations interface scoped to a specific project.
	ProjectAgents(projectID string) AgentService

	// Projects returns the project operations interface.
	Projects() ProjectService

	// RuntimeBrokers returns the runtime broker operations interface.
	RuntimeBrokers() RuntimeBrokerService

	// Skills returns the skill operations interface.
	Skills() SkillService

	// SkillRegistries returns the skill registry operations interface.
	SkillRegistries() SkillRegistryService

	// Templates returns the template operations interface.
	Templates() TemplateService

	// HarnessConfigs returns the harness config operations interface.
	HarnessConfigs() HarnessConfigService

	// Workspace returns the workspace sync operations interface.
	Workspace() WorkspaceService

	// Users returns the user operations interface.
	Users() UserService

	// Env returns the environment variable operations interface.
	Env() EnvService

	// Secrets returns the secret operations interface.
	Secrets() SecretService

	// Auth returns the authentication operations interface.
	Auth() AuthService

	// Notifications returns the notification operations interface.
	Notifications() NotificationService

	// Tokens returns the user access token operations interface.
	Tokens() TokenService

	// MCPGrants returns the user MCP OAuth 2.1 connected-apps grant operations interface.
	MCPGrants() MCPGrantService

	// Subscriptions returns the notification subscription operations interface.
	Subscriptions() SubscriptionService

	// SubscriptionTemplates returns the subscription template operations interface.
	SubscriptionTemplates() SubscriptionTemplateService

	// ScheduledEvents returns the scheduled event operations interface scoped to a project.
	ScheduledEvents(projectID string) ScheduledEventService

	// Schedules returns the recurring schedule operations interface scoped to a project.
	Schedules(projectID string) ScheduleService

	// WebhookEndpoints returns the webhook endpoint operations interface scoped to a project.
	WebhookEndpoints(projectID string) WebhookEndpointService

	// Triggers returns the trigger definition operations interface scoped to a project.
	Triggers(projectID string) TriggerService

	// TriggerEvents returns the trigger event inspection interface scoped to a project.
	TriggerEvents(projectID string) TriggerEventService

	// RuleProposals returns the rule proposal operations interface scoped to a project.
	RuleProposals(projectID string) RuleProposalService

	// GCPServiceAccounts returns the GCP service account operations interface.
	// Scope is chosen per call, not pinned here -- hub-scoped accounts have no
	// project to pin to.
	GCPServiceAccounts() GCPServiceAccountService

	// Messages returns the user message inbox operations interface.
	Messages() MessageService

	// Conversations returns the conversation operations interface.
	Conversations() ConversationService

	// ThreadGroups returns the project-scoped chat thread group operations
	// interface (ptone/scion#4424).
	ThreadGroups() ThreadGroupService

	// AllowList returns the allow list management operations interface.
	AllowList() AllowListService

	// Invites returns the invite code management operations interface.
	Invites() InviteService

	// Messaging returns the cross-project messaging operations interface.
	Messaging() MessagingService

	// AdminSettings returns the hub administrative settings operations
	// interface (server configuration, project defaults, experiments).
	AdminSettings() AdminSettingsService

	// Pricing returns the administrative pricing configuration export/import
	// operations interface (/api/v1/admin/pricing/{export,import}).
	Pricing() PricingService

	// SystemOne returns the administrative System One provider instance
	// operations interface (/api/v1/admin/system-one/instances).
	SystemOne() SystemOneService

	// GitHubApp returns the administrative GitHub App operations interface.
	GitHubApp() GitHubAppService

	// Jira returns the administrative Jira Cloud integration operations interface.
	Jira() JiraService

	// SCIM returns the administrative SCIM 2.0 provisioning configuration and
	// bearer token management operations interface (/api/v1/admin/scim/*).
	SCIM() SCIMService

	// TriggerPresets returns the trigger rule preset schema and compilation service.
	TriggerPresets() TriggerPresetService

	// ProjectInjectedSkills returns an InjectedSkillsService scoped to a project.
	ProjectInjectedSkills(projectID string) InjectedSkillsService

	// UserInjectedSkills returns an InjectedSkillsService scoped to the current user.
	UserInjectedSkills() InjectedSkillsService

	// ProjectPreStartHooks returns a ProjectPreStartHookService scoped to a project.
	ProjectPreStartHooks(projectID string) ProjectPreStartHookService

	// ProjectVisitors returns a ProjectVisitorService scoped to a project.
	ProjectVisitors(projectID string) ProjectVisitorService

	// HubPreStartHooks returns the hub-scoped pre-start hook service.
	HubPreStartHooks() HubPreStartHookService

	// DiscoverSkillsDirectory calls POST /api/v1/skills/discover-directory and returns
	// the list of skills found at the given GitHub directory URL.
	DiscoverSkillsDirectory(ctx context.Context, req DiscoverSkillsDirectoryRequest) (*DiscoverSkillsDirectoryResponse, error)

	// Artifacts returns the artifact operations interface.
	Artifacts() ArtifactService

	// TestIdentities returns the hub test identity operations interface.
	TestIdentities() TestIdentityService

	// TestIdentityDelegations returns the workload issuer delegation
	// operations interface.
	TestIdentityDelegations() TestIdentityDelegationService

	// AgentDelegations returns the agent delegation grant operations
	// interface (.design/agent-delegation.md §18.6).
	AgentDelegations() AgentDelegationService

	// Decisions returns the agent self-service decision operations interface.
	Decisions() DecisionService

	// ProjectDecisions returns a project's Decisions as the calling user
	// sees them (Waiting on you and Made).
	ProjectDecisions(projectID string) ProjectDecisionService

	// ProjectMessagePolicies returns the message policy operations interface
	// scoped to a project (/api/v1/projects/{projectID}/message-policies).
	ProjectMessagePolicies(projectID string) MessagePolicyService

	// MyDecisions returns the calling user's Decisions roll-up across their
	// member projects (GET /api/v1/users/me/decisions).
	MyDecisions() MyDecisionService

	// CommandRequests returns the human-approved command request operations interface.
	CommandRequests() CommandRequestService

	// Usage returns the Track 1 token usage read operations interface.
	Usage() UsageService

	// Trajectories returns the Track 2 trajectory read operations interface.
	Trajectories() TrajectoryService

	// Experiments returns the resolved experiment flag read operations interface.
	Experiments() ExperimentService

	// Health checks API availability.
	Health(ctx context.Context) (*HealthResponse, error)

	// HealthSummary returns the admin health summary (GET
	// /api/v1/admin/health/summary), the data behind the health dashboard.
	// It needs hub.health.read and a user identity.
	HealthSummary(ctx context.Context) (*HealthSummary, error)
}

// client is the concrete implementation of Client.
type client struct {
	transport        *apiclient.Transport
	transportAuthSet bool

	agents                *agentService
	projects              *projectService
	runtimeBrokers        *runtimeBrokerService
	skills                *skillService
	skillRegistries       *skillRegistryService
	templates             *templateService
	harnessConfigs        *harnessConfigService
	workspace             *workspaceService
	users                 *userService
	env                   *envService
	secrets               *secretService
	authService           *authService
	tokens                *tokenService
	notifications         *notificationService
	subscriptions         *subscriptionService
	subscriptionTemplates *subscriptionTemplateService
	messages              *messageService
	conversations         *conversationService
	threadGroups          *threadGroupService
	allowList             *allowListService
	invites               *inviteService
	messaging             *messagingService
	adminSettings         *adminSettingsService
	pricing               *pricingService
	systemOne             *systemOneService
	githubApp             *githubAppService
	jira                  *jiraService
	scim                  *scimService
	triggerPresets        *triggerPresetService
	artifacts             *artifactService
	testIdentities        *testIdentityService
	testIdentityDelegs    *testIdentityDelegationService
	agentDelegations      *agentDelegationService
	decisions             *decisionService
	myDecisions           *myDecisionService
	commandRequests       *commandRequestService
	usage                 *usageService
	trajectories          *trajectoryService
	experiments           *experimentService

	// pluginName, when set (WithPluginName), is sent as
	// X-Scion-Plugin-Name on the broker attachment requests.
	pluginName string
}

// New creates a new Hub API client.
func New(baseURL string, opts ...Option) (Client, error) {
	c := &client{
		transport: apiclient.NewTransport(baseURL, apiclient.WithCLIVersion(version.Short())),
	}

	for _, opt := range opts {
		opt(c)
	}

	// Auto-detect transport auth from environment when not explicitly set.
	// FromEnvWithDefaultEndpoint() returns (nil, _, nil) when transport auth
	// is not configured, so this is zero-impact for non-IAP deployments, and
	// surfaces explicit SCION_TRANSPORT_* configuration errors fail-closed.
	if !c.transportAuthSet {
		src, mode, err := transportauth.FromEnvWithDefaultEndpoint(baseURL)
		if err != nil {
			return nil, fmt.Errorf("transport auth: %w", err)
		}
		if src != nil {
			if c.transport.HTTPClient == nil {
				c.transport.HTTPClient = &http.Client{}
			}
			if c.transport.HTTPClient.Transport == nil {
				c.transport.HTTPClient.Transport = http.DefaultTransport
			}
			c.transport.HTTPClient.Transport = transportauth.Wrap(
				c.transport.HTTPClient.Transport,
				src,
				mode,
			)
		}
	}

	// Initialize service implementations
	c.agents = &agentService{c: c}
	c.projects = &projectService{c: c}
	c.runtimeBrokers = &runtimeBrokerService{c: c}
	c.skills = &skillService{c: c}
	c.skillRegistries = &skillRegistryService{c: c}
	c.templates = &templateService{c: c}
	c.harnessConfigs = &harnessConfigService{c: c}
	c.workspace = &workspaceService{c: c}
	c.users = &userService{c: c}
	c.env = &envService{c: c}
	c.secrets = &secretService{c: c}
	c.authService = &authService{c: c}
	c.tokens = &tokenService{c: c}
	c.notifications = &notificationService{c: c}
	c.subscriptions = &subscriptionService{c: c}
	c.subscriptionTemplates = &subscriptionTemplateService{c: c}
	c.messages = &messageService{c: c}
	c.conversations = &conversationService{c: c}
	c.threadGroups = &threadGroupService{c: c}
	c.allowList = &allowListService{c: c}
	c.invites = &inviteService{c: c}
	c.messaging = &messagingService{c: c}
	c.adminSettings = &adminSettingsService{c: c}
	c.pricing = &pricingService{c: c}
	c.systemOne = &systemOneService{c: c}
	c.githubApp = &githubAppService{c: c}
	c.jira = &jiraService{c: c}
	c.scim = &scimService{c: c}
	c.triggerPresets = &triggerPresetService{c: c}
	c.artifacts = &artifactService{c: c}
	c.testIdentities = &testIdentityService{c: c}
	c.testIdentityDelegs = &testIdentityDelegationService{c: c}
	c.agentDelegations = &agentDelegationService{c: c}
	c.decisions = &decisionService{c: c}
	c.myDecisions = &myDecisionService{c: c}
	c.commandRequests = &commandRequestService{c: c}
	c.usage = &usageService{c: c}
	c.trajectories = &trajectoryService{c: c}
	c.experiments = &experimentService{c: c}

	return c, nil
}

// Experiments returns the resolved experiment flag read operations interface.
func (c *client) Experiments() ExperimentService {
	return c.experiments
}

// Agents returns the agent operations interface.
func (c *client) Agents() AgentService {
	return c.agents
}

// ProjectAgents returns the agent operations interface scoped to a specific project.
func (c *client) ProjectAgents(projectID string) AgentService {
	return &agentService{c: c, projectID: projectID}
}

// Projects returns the project operations interface.
func (c *client) Projects() ProjectService {
	return c.projects
}

// RuntimeBrokers returns the runtime broker operations interface.
func (c *client) RuntimeBrokers() RuntimeBrokerService {
	return c.runtimeBrokers
}

// Skills returns the skill operations interface.
func (c *client) Skills() SkillService {
	return c.skills
}

// SkillRegistries returns the skill registry operations interface.
func (c *client) SkillRegistries() SkillRegistryService {
	return c.skillRegistries
}

// Templates returns the template operations interface.
func (c *client) Templates() TemplateService {
	return c.templates
}

// HarnessConfigs returns the harness config operations interface.
func (c *client) HarnessConfigs() HarnessConfigService {
	return c.harnessConfigs
}

// Workspace returns the workspace sync operations interface.
func (c *client) Workspace() WorkspaceService {
	return c.workspace
}

// Users returns the user operations interface.
func (c *client) Users() UserService {
	return c.users
}

// Env returns the environment variable operations interface.
func (c *client) Env() EnvService {
	return c.env
}

// Secrets returns the secret operations interface.
func (c *client) Secrets() SecretService {
	return c.secrets
}

// Auth returns the authentication operations interface.
func (c *client) Auth() AuthService {
	return c.authService
}

// Tokens returns the user access token operations interface.
func (c *client) Tokens() TokenService {
	return c.tokens
}

// MCPGrants returns the user MCP OAuth 2.1 connected-apps grant operations interface.
func (c *client) MCPGrants() MCPGrantService {
	return &mcpGrantService{c: c}
}

// Notifications returns the notification operations interface.
func (c *client) Notifications() NotificationService {
	return c.notifications
}

// Subscriptions returns the notification subscription operations interface.
func (c *client) Subscriptions() SubscriptionService {
	return c.subscriptions
}

// SubscriptionTemplates returns the subscription template operations interface.
func (c *client) SubscriptionTemplates() SubscriptionTemplateService {
	return c.subscriptionTemplates
}

// ScheduledEvents returns the scheduled event operations interface scoped to a project.
func (c *client) ScheduledEvents(projectID string) ScheduledEventService {
	return &scheduledEventService{c: c, projectID: projectID}
}

// Schedules returns the recurring schedule operations interface scoped to a project.
func (c *client) Schedules(projectID string) ScheduleService {
	return &scheduleService{c: c, projectID: projectID}
}

// WebhookEndpoints returns the webhook endpoint operations interface scoped to a project.
func (c *client) WebhookEndpoints(projectID string) WebhookEndpointService {
	return &webhookEndpointService{c: c, projectID: projectID}
}

// Triggers returns the trigger definition operations interface scoped to a project.
func (c *client) Triggers(projectID string) TriggerService {
	return &triggerService{c: c, projectID: projectID}
}

// TriggerEvents returns the trigger event inspection interface scoped to a project.
func (c *client) TriggerEvents(projectID string) TriggerEventService {
	return &triggerEventService{c: c, projectID: projectID}
}

// RuleProposals returns the rule proposal operations interface scoped to a project.
func (c *client) RuleProposals(projectID string) RuleProposalService {
	return &ruleProposalService{c: c, projectID: projectID}
}

// GCPServiceAccounts returns the GCP service account operations interface.
//
// No-arg, matching Templates() and HarnessConfigs(). It used to take a project
// ID and hand back a service pinned to it, which made hub-scoped accounts
// unreachable through this client at any address -- they belong to no project.
// Scope now travels with the individual call.
func (c *client) GCPServiceAccounts() GCPServiceAccountService {
	return &gcpServiceAccountService{c: c}
}

// Messages returns the user message inbox operations interface.
func (c *client) Messages() MessageService {
	return c.messages
}

// Conversations returns the conversation operations interface.
func (c *client) Conversations() ConversationService {
	return c.conversations
}

// ThreadGroups returns the project-scoped chat thread group operations interface.
func (c *client) ThreadGroups() ThreadGroupService {
	return c.threadGroups
}

// AllowList returns the allow list management operations interface.
func (c *client) AllowList() AllowListService {
	return c.allowList
}

// Invites returns the invite code management operations interface.
func (c *client) Invites() InviteService {
	return c.invites
}

// AdminSettings returns the hub administrative settings operations interface.
func (c *client) AdminSettings() AdminSettingsService {
	return c.adminSettings
}

// Pricing returns the administrative pricing configuration export/import
// operations interface.
func (c *client) Pricing() PricingService {
	return c.pricing
}

// SystemOne returns the administrative System One provider instance operations interface.
func (c *client) SystemOne() SystemOneService {
	return c.systemOne
}

// GitHubApp returns the administrative GitHub App operations interface.
func (c *client) GitHubApp() GitHubAppService {
	return c.githubApp
}

// Jira returns the administrative Jira Cloud integration operations interface.
func (c *client) Jira() JiraService {
	return c.jira
}

// SCIM returns the administrative SCIM 2.0 provisioning operations interface.
func (c *client) SCIM() SCIMService {
	return c.scim
}

// TriggerPresets returns the trigger rule preset schema and compilation service.
func (c *client) TriggerPresets() TriggerPresetService {
	return c.triggerPresets
}

// Messaging returns the cross-project messaging operations interface.
func (c *client) Messaging() MessagingService {
	return c.messaging
}

// Artifacts returns the artifact operations interface.
func (c *client) Artifacts() ArtifactService {
	return c.artifacts
}

// TestIdentities returns the hub test identity operations interface.
func (c *client) TestIdentities() TestIdentityService {
	return c.testIdentities
}

func (c *client) TestIdentityDelegations() TestIdentityDelegationService {
	return c.testIdentityDelegs
}

// AgentDelegations returns the agent delegation grant operations interface.
func (c *client) AgentDelegations() AgentDelegationService {
	return c.agentDelegations
}

// Decisions returns the agent self-service decision operations interface.
func (c *client) Decisions() DecisionService {
	return c.decisions
}

// MyDecisions returns the calling user's cross-project Decisions roll-up service.
func (c *client) MyDecisions() MyDecisionService {
	return c.myDecisions
}

// CommandRequests returns the command request operations interface.
func (c *client) CommandRequests() CommandRequestService {
	return c.commandRequests
}

func (c *client) Usage() UsageService {
	return c.usage
}

// Trajectories returns the Track 2 trajectory read operations interface.
func (c *client) Trajectories() TrajectoryService {
	return c.trajectories
}

// get performs an HTTP GET request.
func (c *client) get(ctx context.Context, path string, headers http.Header) (*http.Response, error) {
	return c.getWithQuery(ctx, path, nil, headers)
}

// getWithQuery performs an HTTP GET request with query parameters.
func (c *client) getWithQuery(ctx context.Context, path string, query url.Values, headers http.Header) (*http.Response, error) {
	return c.transport.GetWithQuery(ctx, path, query, headers)
}

// post performs an HTTP POST request.
func (c *client) post(ctx context.Context, path string, body interface{}, headers http.Header) (*http.Response, error) {
	return c.transport.Post(ctx, path, body, headers)
}

// postNoRetry performs an HTTP POST request exactly once: it bypasses the
// transport's configured retry policy (including a client built with
// WithRetry) and does not follow redirects. Used by operations — currently
// only agent keys injection — for which the generic transport retry/redirect
// behavior would risk sending a non-idempotent request more than once. See
// apiclient.Transport.DoNoRetry.
func (c *client) postNoRetry(ctx context.Context, path string, body interface{}, headers http.Header) (*http.Response, error) {
	return c.transport.PostNoRetry(ctx, path, body, headers)
}

// put performs an HTTP PUT request.
func (c *client) put(ctx context.Context, path string, body interface{}, headers http.Header) (*http.Response, error) {
	return c.transport.Put(ctx, path, body, headers)
}

// patch performs an HTTP PATCH request.
func (c *client) patch(ctx context.Context, path string, body interface{}, headers http.Header) (*http.Response, error) {
	return c.transport.Patch(ctx, path, body, headers)
}

// patchNoRetry performs an HTTP PATCH request exactly once via DoNoRetry.
func (c *client) patchNoRetry(ctx context.Context, path string, body interface{}, headers http.Header) (*http.Response, error) {
	return c.transport.PatchNoRetry(ctx, path, body, headers)
}

// delete performs an HTTP DELETE request.
func (c *client) delete(ctx context.Context, path string, headers http.Header) (*http.Response, error) {
	return c.transport.Delete(ctx, path, headers)
}

// deleteNoRetry performs an HTTP DELETE request exactly once via DoNoRetry.
func (c *client) deleteNoRetry(ctx context.Context, path string, headers http.Header) (*http.Response, error) {
	return c.transport.DeleteNoRetry(ctx, path, headers)
}

// isProxyIntercepted reports whether a 2xx response looks like a proxy
// intercept (non-JSON content type). GFE on Cloud Run returns "text/plain".
func isProxyIntercepted(resp *http.Response) bool {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	ct := resp.Header.Get("Content-Type")
	// If Content-Type is absent, pass through to DecodeResponse (which will
	// succeed if the body is valid JSON, or fail with its own error).
	// Compare case-insensitively per RFC 9110 §8.3.1.
	return ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json")
}

// HintProxyError returns err unchanged in most cases. If the error message
// matches the pattern produced by apiclient.DecodeResponse when a proxy
// intercepts a health endpoint and returns a non-JSON body, it appends a
// diagnostic hint suggesting a Cloud Run / GFE configuration issue. An
// error wrapping apiclient.ErrNoContent (an empty body from a call that
// needs one) gets the same hint, as an empty-body decode failure did before
// apiclient.DecodeRequired.
//
// Note: the trigger ("failed to decode response") fires for any JSON decode
// failure, including a genuinely malformed response from the hub server
// itself. In that (rare) scenario the proxy hint is a false positive. The
// design accepted this trade-off: real servers set application/json and
// decode correctly; a second decode failure after the Content-Type fallback
// strongly suggests the proxy intercepted /health as well as /healthz.
func HintProxyError(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "failed to decode response") || errors.Is(err, apiclient.ErrNoContent) {
		return fmt.Errorf("%w\nHint: a reverse proxy may be intercepting "+
			"/healthz and /health — check your Cloud Run or GFE configuration", err)
	}
	return err
}

// Health checks API availability.
func (c *client) Health(ctx context.Context) (*HealthResponse, error) {
	resp, err := c.get(ctx, "/healthz", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 404 || isProxyIntercepted(resp) {
		_ = resp.Body.Close()
		resp, err = c.get(ctx, "/health", nil)
		if err != nil {
			return nil, err
		}
	}
	// Health is a reachability probe; several callers ignore the body, so a
	// 204 still counts as reachable.
	return apiclient.DecodeResponse[HealthResponse](resp)
}

// HealthResponse is the response from health check.
type HealthResponse struct {
	Status          string            `json:"status"`
	Version         string            `json:"version"`
	ScionVersion    string            `json:"scionVersion"`
	Uptime          string            `json:"uptime"`
	StorageProvider string            `json:"storage_provider,omitempty"`
	Checks          map[string]string `json:"checks,omitempty"`

	// Composite sub-component health (present in combo mode).
	Web    json.RawMessage `json:"web,omitempty"`
	Hub    json.RawMessage `json:"hub,omitempty"`
	Broker json.RawMessage `json:"broker,omitempty"`
}

// Option configures a Hub client.
type Option func(*client)

// WithBearerToken sets Bearer token authentication.
func WithBearerToken(token string) Option {
	return func(c *client) {
		c.transport.Auth = &apiclient.BearerAuth{Token: token}
	}
}

// WithAuthenticator sets a custom authenticator.
func WithAuthenticator(auth apiclient.Authenticator) Option {
	return func(c *client) {
		c.transport.Auth = auth
	}
}

// WithHTTPClient sets a custom HTTP client.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *client) {
		c.transport.HTTPClient = hc
	}
}

// WithResponseObserver registers a callback invoked with each HTTP response
// received from the Hub (e.g., to inspect version skew headers).
func WithResponseObserver(fn func(*http.Response)) Option {
	return func(c *client) {
		c.transport.ResponseObserver = fn
	}
}

// WithCLIVersion overrides the X-Scion-CLI-Version header sent on Hub
// requests. Passing "" omits the header (used by minimal profile-credential
// requests).
func WithCLIVersion(v string) Option {
	return func(c *client) {
		c.transport.CLIVersion = strings.TrimSpace(v)
	}
}

// WithTimeout sets the request timeout.
func WithTimeout(d time.Duration) Option {
	return func(c *client) {
		if c.transport.HTTPClient == nil {
			c.transport.HTTPClient = &http.Client{}
		}
		c.transport.HTTPClient.Timeout = d
	}
}

// WithRetry configures retry behavior: up to maxRetries further attempts
// after a transport error or a 5xx response for idempotent HTTP methods
// (GET, HEAD, PUT, DELETE, OPTIONS; see apiclient.Transport.Do). Retries
// are off by default. Non-idempotent methods (such as POST and PATCH) and
// calls using the no-retry send are never retried.
func WithRetry(maxRetries int, wait time.Duration) Option {
	return func(c *client) {
		c.transport.MaxRetries = maxRetries
		c.transport.RetryWait = wait
	}
}

// WithDevToken sets a development token for authentication.
// This is equivalent to WithBearerToken but makes the intent clearer.
func WithDevToken(token string) Option {
	return func(c *client) {
		c.transport.Auth = &apiclient.BearerAuth{Token: token}
	}
}

// WithAutoDevAuth attempts to load a development token automatically.
// It checks in order:
// 1. SCION_DEV_TOKEN environment variable
// 2. SCION_DEV_TOKEN_FILE environment variable (path to token file)
// 3. Default token file (~/.scion/dev-token)
// If no token is found, authentication is not configured.
func WithAutoDevAuth() Option {
	return func(c *client) {
		token, source := apiclient.ResolveDevTokenWithSource()
		if token != "" {
			c.transport.Auth = &apiclient.BearerAuth{Token: token}
			if util.DebugEnabled() {
				// Truncate token for display
				displayToken := token
				if len(displayToken) > 20 {
					displayToken = displayToken[:20] + "..."
				}
				util.Debugf("Dev auth token: %s (source: %s)", displayToken, source)
			}
		} else {
			util.Debugf("No dev auth token found")
		}
	}
}

// WithAgentToken sets agent token authentication using the X-Scion-Agent-Token header.
// Use this when authenticating as an agent (not a user) to the Hub API. The
// agent's run id (SCION_LAUNCH_ID), when set, is sent with it.
func WithAgentToken(token string) Option {
	return func(c *client) {
		c.transport.Auth = &apiclient.AgentTokenAuth{Token: token, RunID: os.Getenv("SCION_LAUNCH_ID")}
	}
}

// WithHMACAuth sets HMAC-based broker authentication.
// This is used by Runtime Brokers to authenticate with the Hub using
// the shared secret established during the join process.
func WithHMACAuth(brokerID string, secretKey []byte) Option {
	return func(c *client) {
		c.transport.Auth = &apiclient.HMACAuth{
			BrokerID:  brokerID,
			SecretKey: secretKey,
		}
	}
}

// WithTransportAuth wraps the client's HTTP transport with transport-layer
// OIDC authentication. When src is nil, auto-detection in New() is suppressed
// but no wrapping is applied (opt-out).
func WithTransportAuth(src transportauth.TokenSource, mode transportauth.HeaderMode) Option {
	return func(c *client) {
		c.transportAuthSet = true
		if src == nil {
			return
		}
		if c.transport.HTTPClient == nil {
			c.transport.HTTPClient = &http.Client{}
		}
		if c.transport.HTTPClient.Transport == nil {
			c.transport.HTTPClient.Transport = http.DefaultTransport
		}
		c.transport.HTTPClient.Transport = transportauth.Wrap(
			c.transport.HTTPClient.Transport,
			src,
			mode,
		)
	}
}
