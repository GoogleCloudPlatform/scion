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

// Package hub provides the Scion Hub API server.
package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/agentinterrupt"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gitidentity"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/dispatchmetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
	gcputil "github.com/GoogleCloudPlatform/scion/pkg/util/gcp"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"k8s.io/apimachinery/pkg/util/validation"
)

// HTTPRuntimeBrokerClient is an HTTP-based implementation of RuntimeBrokerClient.
// It communicates with remote runtime brokers via their REST API.
type HTTPRuntimeBrokerClient struct {
	transport *brokerHTTPTransport
}

// NewHTTPRuntimeBrokerClient creates a new HTTP runtime broker client.
func NewHTTPRuntimeBrokerClient() *HTTPRuntimeBrokerClient {
	return &HTTPRuntimeBrokerClient{transport: newBrokerHTTPTransport(false, nil)}
}

// NewHTTPRuntimeBrokerClientWithDebug creates a new HTTP runtime broker client with debug logging.
func NewHTTPRuntimeBrokerClientWithDebug(debug bool) *HTTPRuntimeBrokerClient {
	return &HTTPRuntimeBrokerClient{transport: newBrokerHTTPTransport(debug, nil)}
}

func (c *HTTPRuntimeBrokerClient) CreateAgent(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, error) {
	return c.transport.CreateAgent(ctx, brokerID, brokerEndpoint, req)
}

func (c *HTTPRuntimeBrokerClient) StartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, error) {
	return c.transport.StartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
}

func (c *HTTPRuntimeBrokerClient) StopAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	return c.transport.StopAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}

func (c *HTTPRuntimeBrokerClient) RestartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, error) {
	return c.transport.RestartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
}

func (c *HTTPRuntimeBrokerClient) ResetAuthAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, token, transportToken string) error {
	return c.transport.ResetAuthAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, token, transportToken)
}

func (c *HTTPRuntimeBrokerClient) DeleteAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, opts DeleteAgentOptions) error {
	return c.transport.DeleteAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, opts)
}

func (c *HTTPRuntimeBrokerClient) MessageAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error {
	return c.transport.MessageAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, message, interrupt, structuredMsg)
}

func (c *HTTPRuntimeBrokerClient) InterruptAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, cancelStatusRelay bool) error {
	return c.transport.InterruptAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, cancelStatusRelay)
}

// AgentInterruptDispatcher is the optional interface implemented by
// AgentDispatcher implementations that support message-free interrupt dispatch.
type AgentInterruptDispatcher interface {
	DispatchAgentInterrupt(ctx context.Context, agent *store.Agent, cancelStatusRelay bool) error
}

type interruptBrokerClient interface {
	InterruptAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, cancelStatusRelay bool) error
}

// ExecuteKeys dispatches a typed keys request to a runtime broker's dedicated
// keys route directly over HTTP (no HMAC signing). It implements
// agentkeys.BrokerClient.
func (c *HTTPRuntimeBrokerClient) ExecuteKeys(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, req agentkeys.BrokerRequest) (agentkeys.BrokerResult, error) {
	return c.transport.ExecuteKeys(ctx, brokerID, brokerEndpoint, agentSlug, req)
}

// DispatchArtifactAppReference dispatches a typed app-reference request to a
// runtime broker directly over HTTP. Implements artifactapps.AppReferenceBrokerClient.
func (c *HTTPRuntimeBrokerClient) DispatchArtifactAppReference(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, ref artifactapps.AppReferenceDelivery) (artifactapps.DeliveryOutcome, error) {
	return c.transport.DispatchArtifactAppReference(ctx, brokerID, brokerEndpoint, agentSlug, ref)
}

// HasPromptResponse is the response from the has-prompt action.
type HasPromptResponse struct {
	HasPrompt bool `json:"hasPrompt"`
}

func (c *HTTPRuntimeBrokerClient) CheckAgentPrompt(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string) (bool, error) {
	return c.transport.CheckAgentPrompt(ctx, brokerID, brokerEndpoint, agentID, projectID)
}

// CreateAgentWithGather creates an agent and handles 202 env-gather responses.
func (c *HTTPRuntimeBrokerClient) CreateAgentWithGather(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	return c.transport.CreateAgentWithGather(ctx, brokerID, brokerEndpoint, req)
}

// StartAgentWithGather starts an agent and handles 202 env-gather responses.
func (c *HTTPRuntimeBrokerClient) StartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	return c.transport.StartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
}

// RestartAgentWithGather restarts an agent and handles 202 env-gather responses.
func (c *HTTPRuntimeBrokerClient) RestartAgentWithGather(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, resolvedEnv map[string]string, extras StartExtras) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	return c.transport.RestartAgentWithGather(ctx, brokerID, brokerEndpoint, agentID, projectID, resolvedEnv, extras)
}

func (c *HTTPRuntimeBrokerClient) GetAgentLogs(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, tail int) (string, error) {
	return c.transport.GetAgentLogs(ctx, brokerID, brokerEndpoint, agentID, projectID, tail)
}

func (c *HTTPRuntimeBrokerClient) ExecAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, command []string, timeout int) (string, int, error) {
	return c.transport.ExecAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, command, timeout)
}

func (c *HTTPRuntimeBrokerClient) CleanupProject(ctx context.Context, brokerID, brokerEndpoint, projectSlug, projectID string) error {
	return c.transport.CleanupProject(ctx, brokerID, brokerEndpoint, projectSlug, projectID)
}

// GetClient returns the underlying RuntimeBrokerClient.
func (d *HTTPAgentDispatcher) GetClient() RuntimeBrokerClient {
	return d.client
}

// AgentTokenGenerator generates JWT tokens for agents.
type AgentTokenGenerator interface {
	// AuthorizeAgentToken computes the grant for a token for the stored
	// agent record, bounded by its delegation chain. Every dispatcher mint
	// site uses it. It has no side effects.
	AuthorizeAgentToken(ctx context.Context, agent *store.Agent) (AgentTokenGrant, error)
	// SignAgentToken signs grant for runID and returns the token with the
	// credential to record. It records nothing: the caller records the
	// credential, and hands out the token only once that succeeded.
	SignAgentToken(grant AgentTokenGrant, runID string) (string, *store.AgentCredential, error)
}

// GitHubAppTokenMinter mints GitHub App installation tokens for projects.
type GitHubAppTokenMinter interface {
	// MintGitHubAppTokenForProject mints a GitHub App installation token for the given project.
	// Returns the token, expiry (ISO 8601 string), and any error.
	// If the project has no installation or the app is not configured, returns ("", "", nil).
	MintGitHubAppTokenForProject(ctx context.Context, project *store.Project) (token string, expiry string, err error)

	// AuthorizeGitHubTokenSourceProject decides whether agent may receive a
	// token minted with sourceProject's installation (the
	// scion.dev/github-token-source-project label). It returns nil only when
	// the agent's authoritative source user may create agents in
	// sourceProject, i.e. could already get that token by starting an agent
	// there directly. Any error refuses.
	AuthorizeGitHubTokenSourceProject(ctx context.Context, agent *store.Agent, sourceProject *store.Project) error

	// IsGitHubAppConfigured reports whether the minter currently has a GitHub
	// App configured (e.g. a non-zero AppID). Checked live so runtime
	// configuration changes take effect without restarting the Hub.
	IsGitHubAppConfigured() bool
}

// isGitHubAppMinterConfigured reports whether m is wired and currently backed
// by a configured GitHub App.
func isGitHubAppMinterConfigured(m GitHubAppTokenMinter) bool {
	return m != nil && m.IsGitHubAppConfigured()
}

// githubTokenSourceProjectLabel names another project whose GitHub App
// installation an agent's token is minted from when its own project has
// none (e.g. template-sync agents loading from an external repo).
const githubTokenSourceProjectLabel = "scion.dev/github-token-source-project"

// resolveGitHubMintProject returns the project whose GitHub App
// installation mints agent's token: the agent's own project when it has an
// installation; otherwise the project named by githubTokenSourceProjectLabel,
// but only when minter authorizes that source for this agent. It returns nil
// when there is nothing to mint with. The label is free-form agent input, so
// an unauthorized source is ignored (fail closed) and logged. Whichever
// project is returned, MintGitHubAppTokenForProject still re-verifies that
// project's own installation association before minting.
//
// Every token delivery leg that starts from an agent resolves its source
// here: agent create, the start/restart token step, and the
// agent token-refresh endpoint. A refresh therefore names exactly the
// project a create would, and never more.
func resolveGitHubMintProject(ctx context.Context, st store.Store, minter GitHubAppTokenMinter, log *slog.Logger, agent *store.Agent, project *store.Project) *store.Project {
	if agent == nil || project == nil || minter == nil {
		return nil
	}
	if project.GitHubInstallationID != nil {
		return project
	}
	sourceProjectID := agent.Labels[githubTokenSourceProjectLabel]
	if sourceProjectID == "" {
		return nil
	}
	source, err := st.GetProject(ctx, sourceProjectID)
	if err != nil || source == nil || source.GitHubInstallationID == nil {
		return nil
	}
	if err := minter.AuthorizeGitHubTokenSourceProject(ctx, agent, source); err != nil {
		log.Warn("ignoring GitHub token source project label: agent's source user may not start agents in that project",
			"agent_id", agent.ID, "project_id", agent.ProjectID, "source_project_id", sourceProjectID, "error", err)
		return nil
	}
	log.Debug("using source project for GitHub App token",
		"agent_id", agent.ID, "source_project_id", sourceProjectID,
		"installation_id", *source.GitHubInstallationID)
	return source
}

// githubMintProject is resolveGitHubMintProject with the dispatcher's store,
// minter and logger.
func (d *HTTPAgentDispatcher) githubMintProject(ctx context.Context, agent *store.Agent, project *store.Project) *store.Project {
	return resolveGitHubMintProject(ctx, d.store, d.githubAppMinter, d.log, agent, project)
}

// HTTPAgentDispatcher dispatches agent operations to remote runtime brokers via HTTP.
// It looks up the runtime broker endpoint from the store and uses HTTPRuntimeBrokerClient
// to make the actual API calls.
type HTTPAgentDispatcher struct {
	store             store.Store
	client            RuntimeBrokerClient
	tokenGenerator    AgentTokenGenerator
	secretBackend     secret.SecretBackend
	authzService      *AuthzService          // Optional authz service for progeny secret verification
	githubAppMinter   GitHubAppTokenMinter   // Optional GitHub App token minter
	jiraCredentials   JiraCredentialProvider // Optional Jira Cloud credential delivery provider
	hubEndpoint       string                 // Hub endpoint URL for agents to call back
	agentEndpoint     string                 // Optional override of hubEndpoint for SCION_HUB_ENDPOINT only
	hubName           atomic.Pointer[string] // Hub name (lowercase DNS label) for agent log labeling
	hubID             string                 // Hub instance ID for hub-scoped queries
	transportMinter   TransportTokenMinter   // Optional transport token minter for OIDC dispatch
	transportAudience string                 // OIDC audience for transport tokens
	transportMode     string                 // Transport auth mode (iap, cloudrun_invoker)
	debug             bool
	log               *slog.Logger
	// withheldWarn rate limits the Warn of a start-time user secret
	// withheld by authorization, per (agent, secret, cause). Set by the
	// constructors; nil logs every occurrence.
	withheldWarn *hookRefusalLimiter
	// ownerChainWarn rate limits the Warn of the owner material chain
	// rule (authz_owner_material_chain.go), per (agent, site, reason). Set
	// by the constructors; nil logs every line.
	ownerChainWarn *hookRefusalLimiter
	// storageLayout is the hub's projectfs Layout source for
	// storageLayoutPrecheck (SetStorageLayout); nil disables the check.
	storageLayout func() (projectfs.Layout, error)
	// initFirewall returns the hub's operator-authoritative egress firewall
	// policy sealed onto every broker dispatch (SetInitFirewall); nil means
	// no hub policy.
	initFirewall func() firewallpolicy.Policy
	// workspaceStorage returns the hub's current storage backend
	// (SetWorkspaceStorage); buildCreateRequestFor asks for the signed-URL
	// workspace download only when it is GCS. Nil means no storage.
	workspaceStorage func() storage.Storage
	// hostedMode makes every create, provision, start and restart
	// dispatch check the agent's member-written config
	// (hostedConfigPrecheck, SetHostedMode).
	hostedMode bool
	// hostedHarnessConfigCheck checks the hub harness config a hosted
	// dispatch names (SetHostedHarnessConfigCheck); nil checks nothing.
	hostedHarnessConfigCheck func(ctx context.Context, harnessConfigID, runtimeKind string) error
	// hostedTemplateCheck checks the bundled harness configs of the hub
	// template a hosted dispatch uses (SetHostedTemplateCheck).
	hostedTemplateCheck func(ctx context.Context, templateID, runtimeKind string) error
	// hostedWorkspaceResolver resolves a hub-managed project's expected
	// workspace path for hosted dispatch validation (SetHostedWorkspaceResolver).
	hostedWorkspaceResolver func(project *store.Project) (projectfs.Resolved, error)

	// attachmentIssuer issues the attachment delivery capabilities of a
	// message on every dispatch attempt (ptone/scion#4596). Nil issues none.
	attachmentIssuer AttachmentIssuer

	// Cross-node dispatch deps (B4-2). When events + commandBus are non-nil
	// and client.StartAgent/StopAgent/RestartAgent returns ErrLifecycleDeferred,
	// the dispatcher writes durable intent + signals the owning node + waits
	// for the terminal phase transition. Nil = cross-node dispatch disabled
	// (single-node / SQLite mode: all brokers are local).
	events          EventPublisher
	commandBus      CommandBus
	dispatchMetrics dispatchmetrics.Recorder

	// imageRegistryProvider returns the image registry prefix for
	// rewriting bare image names before dispatching an agent to a broker,
	// for that broker and the agent's profile ("" = no rewrite). It is
	// read at each dispatch, so a saved image_registry change (or its
	// clear) applies to the next agent. Nil = no rewrite.
	imageRegistryProvider func(brokerID, profile string) string

	// imageTagProvider returns the image_tag the hub applies to an agent
	// dispatched to a broker with a profile ("" = none; see
	// Server.imageTagStateOf). Read at each dispatch. Nil = none.
	imageTagProvider func(brokerID, profile string) string

	// imageDigestsProvider returns the deploy-time bundled scion-* digest
	// map when hub.image_digest_pinning is enabled and a valid manifest is
	// loaded (ptone/scion#6858 Phase 4). Read at each dispatch. Nil = none.
	imageDigestsProvider func() map[string]string

	// Resource hash repair callbacks sync a resource's DB manifest from GCS
	// when a hash mismatch is detected during dispatch. Nil = no repair.
	harnessConfigRepairer func(ctx context.Context, ref HarnessConfigRepairRef) error
	templateRepairer      func(ctx context.Context, ref TemplateRepairRef) error
	skillPreResolver      func(ctx context.Context, agent *store.Agent) *ResolveSkillsResponse

	// creatorSkillPreResolver is skillPreResolver's start/restart counterpart:
	// it resolves as the agent's recorded creator regardless of who is
	// dispatching the start/restart, so a re-provision reached through either
	// verb resolves the same set for a given agent no matter which permitted
	// principal triggers it (ptone/scion#1994). Nil = no creator-based
	// resolution (start/restart carry no PreResolvedSkills, same as before).
	creatorSkillPreResolver func(ctx context.Context, agent *store.Agent) *ResolveSkillsResponse

	// skillRefLister returns the agent's merged skill references (inline
	// and Hub template skills), from which the provision credential keys
	// are derived (ghCredentialKeysForSkills). Nil = no references, so no
	// provision credentials are sent.
	skillRefLister func(ctx context.Context, agent *store.Agent) []api.SkillReference

	// requiredStandingCheck refuses a start or restart of an agent that is
	// not in good standing (ptone/scion#3433). It is required in
	// production: Server.SetDispatcher installs it whenever a dispatcher is
	// attached to the hub server, and any error it returns refuses the
	// dispatch. A nil check exists only for store-only unit tests that
	// drive a dispatcher without a hub server.
	requiredStandingCheck func(ctx context.Context, agent *store.Agent) error

	// lifecycleCounters returns the hub's lifecycle counters, for the
	// stale-echo count of a synchronous answer (WP1 slice 3). Nil: none.
	lifecycleCounters func() telemetryemit.LifecycleCounters

	// shutdownGate refuses every dispatch once the hub has begun shutting
	// down (ErrHubShuttingDown, ptone/scion#5054). It runs where each
	// dispatch resolves its broker (getBrokerEndpoint,
	// getProvisioningBrokerEndpoint). Server.SetDispatcher installs it;
	// nil = no gate (store-only unit tests).
	shutdownGate func() error

	// hubAgentDefaultsProvider returns the hub's operational agent_defaults at
	// dispatch time. A callback rather than a snapshot because the settings
	// propagation goroutine rewrites them while the hub runs; the Server's
	// accessor reads under its lock. Nil = no hub defaults (local dispatcher,
	// tests) and the wire field is omitted.
	hubAgentDefaultsProvider func() opsettings.AgentDefaultsSettings

	// agentLimitsProvider returns the hub's active agent_limits ceilings at
	// dispatch time (empty when the agent_policy.limit_ceilings experiment is
	// off or no ceilings are configured).
	agentLimitsProvider func() opsettings.AgentLimitsSettings

	// budgetCeilingProvider returns the shared-budget resource ceiling a
	// dispatch of the agent carries to its Runtime Broker (nil when the
	// agent is not charged against a shared budget), or an error when the
	// ceiling cannot be established (the dispatch is then refused, see
	// resourceCeilingBrokerPrecheck). Set by SetBudgetCeilingProvider; nil
	// sends no ceiling.
	budgetCeilingProvider func(ctx context.Context, agent *store.Agent) (*api.ResourceCeiling, error)

	// homeStorageProvider returns the hub's active live home_storage override
	// at dispatch time (empty when unconfigured or when homes="nfs" and
	// hub.k8s_nfs_home is off).
	homeStorageProvider func() opsettings.HomeStorageSettings

	// hubTelemetryProvider returns the hub's settings telemetry config at
	// dispatch time (see dispatchTelemetry). Nil = no hub telemetry default.
	hubTelemetryProvider func() *api.TelemetryConfig

	// telemetryEnforcedProvider reports whether hub-level telemetry
	// enforcement is active at dispatch time (see dispatchTelemetry).
	telemetryEnforcedProvider func() bool

	// templateJobConfigProvider returns a Hub template's job config: its
	// AgentConfig snapshot (derived once and persisted when the row has
	// none) with environment keys stripped (Server.templateJobConfigByID).
	// Nil = read the row's stored snapshot only (store-only unit tests).
	templateJobConfigProvider func(ctx context.Context, templateID string) *api.ScionConfig

	// asyncLaunchSettings returns the async agent launch settings. Nil =
	// every create is synchronous (tests, local dispatcher).
	asyncLaunchSettings func() AsyncLaunchSettings

	// autoExposePortsDefaultProvider returns the hub's auto-expose-ports
	// default (nil = unset) at dispatch time, for the broker's lowest env
	// tier. A callback for the same reason as hubAgentDefaultsProvider. Nil
	// provider = no default sent.
	autoExposePortsDefaultProvider func() *bool

	// dispatchExperimentsProvider returns the enabled hub experiments that
	// change broker or agent behaviour, read once on every create, start
	// and restart dispatch. Nil provider = none sent.
	dispatchExperimentsProvider func() []string
	// gitHubWebHost returns the GitHub host personal git tokens may go to
	// (SetGitHubWebHostProvider); nil means github.com.
	gitHubWebHost func() string
	// conduitPolicyProvider returns the agent conduit policy value, "" for none.
	conduitPolicyProvider func() string
	// agentSecretsEnabledProvider reports whether the hub.agent_secrets
	// experiment is enabled, read at each dispatch. Nil means disabled.
	agentSecretsEnabledProvider func() bool
	// preserveRefreshedAuthOnResumeEnabledProvider reports whether the
	// hub.preserve_refreshed_auth_on_resume experiment is enabled, read at
	// each dispatch. Nil means disabled.
	preserveRefreshedAuthOnResumeEnabledProvider func() bool
	// authSecretRefreshWritebackEnabledProvider reports whether the
	// hub.auth_secret_refresh_writeback experiment is enabled, read at
	// each dispatch. Nil means disabled.
	authSecretRefreshWritebackEnabledProvider func() bool
	// projectSSHKeyEnabledProvider reports whether the git.project_ssh_key
	// experiment is enabled, read at each dispatch. Nil means disabled.
	projectSSHKeyEnabledProvider func() bool
	// scmMultiProviderEnabledProvider reports whether the scm.multi_provider
	// experiment is enabled, read at each dispatch. Nil means disabled.
	scmMultiProviderEnabledProvider func() bool
	// applicationsEnabledProvider reports whether project.applications and
	// project.template_bundles are both enabled, read at each dispatch.
	applicationsEnabledProvider func() bool
	// allowedCloneHosts is the optional operator allow-list of Git clone hosts
	// (server.hub.allowed_clone_hosts) enforced before broker dispatch.
	allowedCloneHosts []string
}

// NewHTTPAgentDispatcher creates a new HTTP-based agent dispatcher.
func NewHTTPAgentDispatcher(s store.Store, debug bool, log *slog.Logger) *HTTPAgentDispatcher {
	if log == nil {
		log = slog.Default()
	}
	return &HTTPAgentDispatcher{
		store:          s,
		client:         NewHTTPRuntimeBrokerClientWithDebug(debug),
		debug:          debug,
		log:            log,
		withheldWarn:   newUserSecretWithheldLimiter(),
		ownerChainWarn: newOwnerMaterialChainLimiter(),
	}
}

// NewHTTPAgentDispatcherWithClient creates a new HTTP-based agent dispatcher with a custom client.
func NewHTTPAgentDispatcherWithClient(s store.Store, client RuntimeBrokerClient, debug bool, log *slog.Logger) *HTTPAgentDispatcher {
	if log == nil {
		log = slog.Default()
	}
	return &HTTPAgentDispatcher{
		store:          s,
		client:         client,
		debug:          debug,
		log:            log,
		withheldWarn:   newUserSecretWithheldLimiter(),
		ownerChainWarn: newOwnerMaterialChainLimiter(),
	}
}

// SetTokenGenerator sets the token generator for agent authentication.
func (d *HTTPAgentDispatcher) SetTokenGenerator(gen AgentTokenGenerator) {
	d.tokenGenerator = gen
}

// SetAllowedCloneHosts sets the optional operator allow-list of Git clone hosts
// enforced on per-agent and shared-workspace broker dispatches.
func (d *HTTPAgentDispatcher) SetAllowedCloneHosts(hosts []string) {
	d.allowedCloneHosts = hosts
}

// recordDroppedScopeWarnings attaches any user-facing dropped-scope warning to
// ctx and logs demoted dropped scopes (such as project:skill:write,
// ptone/scion#9452) at Hub debug level.
func (d *HTTPAgentDispatcher) recordDroppedScopeWarnings(ctx context.Context, agent *store.Agent, grant *AgentTokenGrant) {
	if w := droppedScopesWarning(agent, grant); w != "" {
		addDispatchWarnings(ctx, w)
	}
	if demoted := debugOnlyDroppedScopesFromGrant(grant); len(demoted) > 0 && d.log != nil {
		agentID, agentSlug := "", ""
		if agent != nil {
			agentID = agent.ID
			agentSlug = agent.Slug
		}
		names := make([]string, len(demoted))
		for i, s := range demoted {
			names[i] = string(s)
		}
		d.log.DebugContext(ctx, "agent token issued without ceiling-optional scopes",
			"agent_id", agentID,
			"agent_slug", agentSlug,
			"dropped_scopes", names,
		)
	}
}

// SetHubEndpoint sets the Hub endpoint URL that agents will use to call back.
func (d *HTTPAgentDispatcher) SetHubEndpoint(endpoint string) {
	d.hubEndpoint = endpoint
}

// SetAgentEndpoint sets an optional override of the Hub endpoint used only
// for the SCION_HUB_ENDPOINT value injected into dispatched agents. It takes
// precedence over the value set by SetHubEndpoint at every agent-injection
// site (create, start, restart), but has no effect on anything else the
// dispatcher or the wider Hub does with the regular hub endpoint. An empty
// value (the default) leaves injection using the value set by SetHubEndpoint.
func (d *HTTPAgentDispatcher) SetAgentEndpoint(endpoint string) {
	d.agentEndpoint = endpoint
}

// effectiveAgentHubEndpoint returns the Hub endpoint value to stamp into an
// agent's SCION_HUB_ENDPOINT: the agent-endpoint override when configured,
// otherwise the regular hub endpoint.
func (d *HTTPAgentDispatcher) effectiveAgentHubEndpoint() string {
	if d.agentEndpoint != "" {
		return d.agentEndpoint
	}
	return d.hubEndpoint
}

// SetHubName sets the hub name (a lowercase DNS label) for agent log labeling.
// When set, agents receive SCION_HUB_NAME so their Cloud Logging entries
// carry a "hub" label matching the hub-scoped log query filter. Safe for
// concurrent use while dispatches are in flight.
func (d *HTTPAgentDispatcher) SetHubName(name string) {
	if name == "" {
		d.hubName.Store(nil)
		return
	}
	d.hubName.Store(&name)
}

func (d *HTTPAgentDispatcher) currentHubName() string {
	if p := d.hubName.Load(); p != nil {
		return *p
	}
	return ""
}

// envHubExperiments lists, comma-separated, the dispatch experiments the
// agent itself acts on (agentExperimentNames). sciontool reads it; its
// absence (an older hub, or none on) keeps every such feature off.
const envHubExperiments = "SCION_HUB_EXPERIMENTS"

// agentExperimentNames is the allow-list of dispatch experiments sent to
// the agent in envHubExperiments. Any other entry of the dispatch set stays
// between hub and broker. hub.conduit_deliver tells sciontool to register
// the deliver-message control route (design v2.22 §1.5); hub.exec_schedules
// tells it to register exec-start and exec-status; hub.command_requests
// tells shell execution containers to register exec-start and exec-status;
// hub.artifacts_apps tells non-shell agent containers to register exec-start
// and exec-status for deterministic app action handlers (ptone/scion#12474).
var agentExperimentNames = []string{conduitExperiment, conduitDeliverExperiment, execSchedulesExperiment, commandRequestsExperiment, artifactsAppsExperiment, experiments.SessionStartStallDetection}

// applyAgentExperiments sets envHubExperiments to the allow-listed entries
// of dispatched, or removes it when there are none. The hub owns the
// variable: a value from config or storage env is replaced or dropped.
func applyAgentExperiments(env map[string]string, cls *map[string]api.EnvKind, dispatched []string) {
	var names []string
	for _, name := range dispatched {
		if slices.Contains(agentExperimentNames, name) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		delete(env, envHubExperiments)
		if *cls != nil {
			delete(*cls, envHubExperiments)
		}
		return
	}
	env[envHubExperiments] = strings.Join(names, ",")
	classifyEnv(cls, envHubExperiments, api.EnvKindPlain)
}

// applyConduitPolicy sets or removes conduit.EnvPolicy. The hub owns
// the variable so a project or template cannot relax the policy.
func (d *HTTPAgentDispatcher) applyConduitPolicy(env map[string]string, cls *map[string]api.EnvKind) {
	policy := ""
	if d.conduitPolicyProvider != nil {
		policy = d.conduitPolicyProvider()
	}
	if policy == "" {
		delete(env, conduit.EnvPolicy)
		delete(*cls, conduit.EnvPolicy)
		return
	}
	env[conduit.EnvPolicy] = policy
	classifyEnv(cls, conduit.EnvPolicy, api.EnvKindPlain)
}

// SetSecretBackend sets the secret backend for resolving secrets.
func (d *HTTPAgentDispatcher) SetSecretBackend(b secret.SecretBackend) {
	d.secretBackend = b
}

// SetHubID sets the hub instance ID for hub-scoped queries.
func (d *HTTPAgentDispatcher) SetHubID(id string) {
	d.hubID = id
}

// SetAuthzService sets the authorization service for progeny secret verification.
func (d *HTTPAgentDispatcher) SetAuthzService(a *AuthzService) {
	d.authzService = a
}

// SetTransportMinter sets the transport token minter, audience, and mode for
// injecting transport-layer OIDC tokens into agent dispatch payloads.
func (d *HTTPAgentDispatcher) SetTransportMinter(minter TransportTokenMinter, audience, mode string) {
	d.transportMinter = minter
	d.transportAudience = audience
	d.transportMode = mode
}

// SetGitHubAppMinter sets the GitHub App token minter for resolving
// GitHub App installation tokens during agent credential resolution.
func (d *HTTPAgentDispatcher) SetGitHubAppMinter(m GitHubAppTokenMinter) {
	d.githubAppMinter = m
}

// SetCrossNodeDeps wires the event publisher and command bus needed for
// cross-node lifecycle dispatch (B4-2). When both are set and a lifecycle
// op returns ErrLifecycleDeferred, the dispatcher writes durable intent,
// signals the owning node, and waits for the terminal phase.
func (d *HTTPAgentDispatcher) SetCrossNodeDeps(events EventPublisher, bus CommandBus) {
	d.events = events
	d.commandBus = bus
}

// SetDispatchMetrics wires the dispatch metrics recorder (B5-2).
func (d *HTTPAgentDispatcher) SetDispatchMetrics(rec dispatchmetrics.Recorder) {
	d.dispatchMetrics = rec
}

// SetHarnessConfigRepairer registers a callback that syncs a harness-config's
// DB manifest from storage when a hash mismatch is detected during dispatch.
func (d *HTTPAgentDispatcher) SetHarnessConfigRepairer(fn func(ctx context.Context, ref HarnessConfigRepairRef) error) {
	d.harnessConfigRepairer = fn
}

// SetHubAgentDefaultsProvider registers the accessor for the hub's operational
// agent_defaults, read on every dispatch so a settings change takes effect
// without a restart. Mirrors SetHarnessConfigRepairer.
func (d *HTTPAgentDispatcher) SetHubAgentDefaultsProvider(fn func() opsettings.AgentDefaultsSettings) {
	d.hubAgentDefaultsProvider = fn
}

// SetAgentLimitsProvider registers the accessor for the hub's active
// agent_limits ceilings, read on every create, start, and restart dispatch.
func (d *HTTPAgentDispatcher) SetAgentLimitsProvider(fn func() opsettings.AgentLimitsSettings) {
	d.agentLimitsProvider = fn
}

// SetBudgetCeilingProvider registers the accessor for the shared-budget
// resource ceiling of a dispatch (ptone/scion#12807), read on every create,
// provision, start and restart dispatch.
func (d *HTTPAgentDispatcher) SetBudgetCeilingProvider(fn func(ctx context.Context, agent *store.Agent) (*api.ResourceCeiling, error)) {
	d.budgetCeilingProvider = fn
}

// SetHomeStorageProvider registers the accessor for the hub's active live
// home_storage override, read on every create, start, and restart dispatch.
func (d *HTTPAgentDispatcher) SetHomeStorageProvider(fn func() opsettings.HomeStorageSettings) {
	d.homeStorageProvider = fn
}

// SetHubTelemetryProvider registers the accessor for the hub's settings
// telemetry config, read on every create, start and restart dispatch.
func (d *HTTPAgentDispatcher) SetHubTelemetryProvider(fn func() *api.TelemetryConfig) {
	d.hubTelemetryProvider = fn
}

// SetTelemetryEnforcedProvider registers the accessor for whether hub-level
// telemetry enforcement is active, read on every create, start and restart dispatch.
func (d *HTTPAgentDispatcher) SetTelemetryEnforcedProvider(fn func() bool) {
	d.telemetryEnforcedProvider = fn
}

// SetTemplateJobConfigProvider registers the accessor for a Hub template's
// job config (its stripped AgentConfig snapshot), read for the template's
// required secrets at create and provision dispatch.
func (d *HTTPAgentDispatcher) SetTemplateJobConfigProvider(fn func(ctx context.Context, templateID string) *api.ScionConfig) {
	d.templateJobConfigProvider = fn
}

// SetAutoExposePortsDefaultProvider registers the accessor for the hub's
// auto-expose-ports default, read on every create, start and restart dispatch
// so a settings change reaches an agent at its next start.
func (d *HTTPAgentDispatcher) SetAutoExposePortsDefaultProvider(fn func() *bool) {
	d.autoExposePortsDefaultProvider = fn
}

// SetDispatchExperimentsProvider registers the accessor for the enabled
// hub experiments sent with each create, start and restart dispatch, so an
// admin toggle applies at the agent's next dispatch. Brokers receive the
// whole set; the agent gets only its allow-listed entries
// (applyAgentExperiments).
func (d *HTTPAgentDispatcher) SetDispatchExperimentsProvider(fn func() []string) {
	d.dispatchExperimentsProvider = fn
}

// SetAgentSecretsEnabledProvider registers the accessor reporting whether
// the hub.agent_secrets experiment is enabled at dispatch time.
func (d *HTTPAgentDispatcher) SetAgentSecretsEnabledProvider(fn func() bool) {
	d.agentSecretsEnabledProvider = fn
}

// agentSecretsEnabled reports whether hub.agent_secrets is enabled for this
// dispatcher.
func (d *HTTPAgentDispatcher) agentSecretsEnabled() bool {
	if d.agentSecretsEnabledProvider == nil {
		return false
	}
	return d.agentSecretsEnabledProvider()
}

// SetPreserveRefreshedAuthOnResumeEnabledProvider registers the accessor
// reporting whether hub.preserve_refreshed_auth_on_resume is enabled at
// dispatch time.
func (d *HTTPAgentDispatcher) SetPreserveRefreshedAuthOnResumeEnabledProvider(fn func() bool) {
	d.preserveRefreshedAuthOnResumeEnabledProvider = fn
}

// preserveRefreshedAuthOnResumeEnabled reports whether
// hub.preserve_refreshed_auth_on_resume is enabled for this dispatcher.
func (d *HTTPAgentDispatcher) preserveRefreshedAuthOnResumeEnabled() bool {
	if d.preserveRefreshedAuthOnResumeEnabledProvider == nil {
		return false
	}
	return d.preserveRefreshedAuthOnResumeEnabledProvider()
}

// shouldPreserveRefreshedAuthOnResume reports whether file secrets on this
// dispatch should carry PreserveIfNewer=true: only on resume dispatches when
// hub.preserve_refreshed_auth_on_resume is enabled and the target agent is not
// a shell execution container.
func (d *HTTPAgentDispatcher) shouldPreserveRefreshedAuthOnResume(agent *store.Agent, resume bool) bool {
	return resume && d.preserveRefreshedAuthOnResumeEnabled() && !isShellAgent(agent)
}

// SetAuthSecretRefreshWritebackEnabledProvider registers the accessor reporting
// whether hub.auth_secret_refresh_writeback is enabled at dispatch time.
func (d *HTTPAgentDispatcher) SetAuthSecretRefreshWritebackEnabledProvider(fn func() bool) {
	d.authSecretRefreshWritebackEnabledProvider = fn
}

// authSecretRefreshWritebackEnabled reports whether
// hub.auth_secret_refresh_writeback is enabled for this dispatcher.
func (d *HTTPAgentDispatcher) authSecretRefreshWritebackEnabled() bool {
	if d.authSecretRefreshWritebackEnabledProvider == nil {
		return false
	}
	return d.authSecretRefreshWritebackEnabledProvider()
}

// shouldEnableAuthRefreshWriteback reports whether file secrets opted in via
// allow_auth_refresh may carry RefreshWriteback=true for this agent: only when
// hub.auth_secret_refresh_writeback is enabled and the target agent is not a
// shell execution container.
func (d *HTTPAgentDispatcher) shouldEnableAuthRefreshWriteback(agent *store.Agent) bool {
	return d.authSecretRefreshWritebackEnabled() && !isShellAgent(agent)
}

// applyAuthRefreshWriteback gates RefreshWriteback on resolved file secrets.
// When enable is false (experiment off or shell agent), RefreshWriteback is
// cleared on every secret. Non-file secrets never carry RefreshWriteback.
func applyAuthRefreshWriteback(secrets []ResolvedSecret, enable bool) []ResolvedSecret {
	if len(secrets) == 0 {
		return secrets
	}
	var cloned []ResolvedSecret
	for i, s := range secrets {
		want := enable && s.RefreshWriteback && s.Type == store.SecretTypeFile &&
			(s.Source == store.ScopeProject || s.Source == store.ScopeUser)
		if s.RefreshWriteback == want {
			continue
		}
		if cloned == nil {
			cloned = append([]ResolvedSecret(nil), secrets...)
		}
		cloned[i].RefreshWriteback = want
	}
	if cloned != nil {
		return cloned
	}
	return secrets
}

// applyPreserveIfNewerForResume returns secrets with PreserveIfNewer=true on
// file-type entries when preserve is true. Non-file secrets and non-resume /
// shell / experiment-off dispatches leave the slice unchanged.
func applyPreserveIfNewerForResume(secrets []ResolvedSecret, preserve bool) []ResolvedSecret {
	if !preserve || len(secrets) == 0 {
		return secrets
	}
	var cloned []ResolvedSecret
	for i, s := range secrets {
		if s.Type != store.SecretTypeFile {
			continue
		}
		if cloned == nil {
			cloned = append([]ResolvedSecret(nil), secrets...)
		}
		cloned[i].PreserveIfNewer = true
	}
	if cloned != nil {
		return cloned
	}
	return secrets
}

// SetProjectSSHKeyEnabledProvider registers the accessor reporting whether the
// git.project_ssh_key experiment is enabled at dispatch time.
func (d *HTTPAgentDispatcher) SetProjectSSHKeyEnabledProvider(fn func() bool) {
	d.projectSSHKeyEnabledProvider = fn
}

// projectSSHKeyEnabled reports whether git.project_ssh_key is enabled for this
// dispatcher.
func (d *HTTPAgentDispatcher) projectSSHKeyEnabled() bool {
	if d.projectSSHKeyEnabledProvider == nil {
		return false
	}
	return d.projectSSHKeyEnabledProvider()
}

// SetSCMMultiProviderEnabledProvider registers the accessor reporting whether
// the scm.multi_provider experiment is enabled at dispatch time.
func (d *HTTPAgentDispatcher) SetSCMMultiProviderEnabledProvider(fn func() bool) {
	d.scmMultiProviderEnabledProvider = fn
}

// scmMultiProviderEnabled reports whether scm.multi_provider is enabled for
// this dispatcher.
func (d *HTTPAgentDispatcher) scmMultiProviderEnabled() bool {
	if d.scmMultiProviderEnabledProvider == nil {
		return false
	}
	return d.scmMultiProviderEnabledProvider()
}

// SetApplicationsEnabledProvider registers the accessor reporting whether
// Scion Applications are enabled on this Hub.
func (d *HTTPAgentDispatcher) SetApplicationsEnabledProvider(fn func() bool) {
	d.applicationsEnabledProvider = fn
}

func (d *HTTPAgentDispatcher) applicationsEnabled() bool {
	if d.applicationsEnabledProvider == nil {
		return false
	}
	return d.applicationsEnabledProvider()
}

// SetConduitPolicyProvider sets the source of the agent conduit policy.
func (d *HTTPAgentDispatcher) SetConduitPolicyProvider(fn func() string) {
	d.conduitPolicyProvider = fn
}

// dispatchExperiments returns the enabled dispatch experiments, or nil.
func (d *HTTPAgentDispatcher) dispatchExperiments() []string {
	if d.dispatchExperimentsProvider == nil {
		return nil
	}
	return d.dispatchExperimentsProvider()
}

// autoExposePortsDefault returns the hub auto-expose default, or nil when no
// provider is registered or the hub has none.
func (d *HTTPAgentDispatcher) autoExposePortsDefault() *bool {
	if d.autoExposePortsDefaultProvider == nil {
		return nil
	}
	return d.autoExposePortsDefaultProvider()
}

// SetImageRegistryProvider registers the accessor for the image registry
// prefix used to rewrite bare image names before dispatching to a broker
// (per broker and profile). It is read at each dispatch.
func (d *HTTPAgentDispatcher) SetImageRegistryProvider(fn func(brokerID, profile string) string) {
	d.imageRegistryProvider = fn
}

// ImageRegistryFor returns the registry prefix this dispatcher rewrites
// bare image names to when sending an agent with profile to brokerID
// ("" = no rewrite).
func (d *HTTPAgentDispatcher) ImageRegistryFor(brokerID, profile string) string {
	if d.imageRegistryProvider == nil {
		return ""
	}
	return d.imageRegistryProvider(brokerID, profile)
}

// SetImageTagProvider registers the accessor for the image_tag applied to
// an agent dispatched to a broker with a profile (ptone/scion#6625). It is
// read at each dispatch.
func (d *HTTPAgentDispatcher) SetImageTagProvider(fn func(brokerID, profile string) string) {
	d.imageTagProvider = fn
}

// ImageTagFor returns the image_tag this dispatcher applies when sending an
// agent with profile to brokerID ("" = none).
func (d *HTTPAgentDispatcher) ImageTagFor(brokerID, profile string) string {
	if d.imageTagProvider == nil {
		return ""
	}
	return d.imageTagProvider(brokerID, profile)
}

// SetImageDigestsProvider registers the accessor for the deploy-time image
// digest pinning map (ptone/scion#6858 Phase 4). It is read at each dispatch.
func (d *HTTPAgentDispatcher) SetImageDigestsProvider(fn func() map[string]string) {
	d.imageDigestsProvider = fn
}

// ImageDigests returns the deploy-time image digest pinning map this
// dispatcher applies when hub.image_digest_pinning is enabled (nil = none).
func (d *HTTPAgentDispatcher) ImageDigests() map[string]string {
	if d.imageDigestsProvider == nil {
		return nil
	}
	return d.imageDigestsProvider()
}

// SetTemplateRepairer registers a callback that syncs a template's DB manifest
// from storage when a hash mismatch is detected during dispatch.
func (d *HTTPAgentDispatcher) SetTemplateRepairer(fn func(ctx context.Context, ref TemplateRepairRef) error) {
	d.templateRepairer = fn
}

// SetSkillPreResolver registers the callback that resolves an agent's
// Hub-registry skill references as its creator at dispatch (#1784). The result
// is attached to every create request as PreResolvedSkills.
func (d *HTTPAgentDispatcher) SetSkillPreResolver(fn func(ctx context.Context, agent *store.Agent) *ResolveSkillsResponse) {
	d.skillPreResolver = fn
}

// SetCreatorSkillPreResolver registers the callback that resolves an agent's
// Hub-registry skill references as its recorded creator, independent of the
// principal dispatching the current call (ptone/scion#1994). Start and
// restart use this so their PreResolvedSkills matches what the agent's
// creator would get, regardless of who starts/restarts the agent.
func (d *HTTPAgentDispatcher) SetCreatorSkillPreResolver(fn func(ctx context.Context, agent *store.Agent) *ResolveSkillsResponse) {
	d.creatorSkillPreResolver = fn
}

// SetLifecycleCounters registers the accessor of the hub's lifecycle
// counters, read at each synchronous answer (WP1 slice 3 stale-echo
// count). Server.SetDispatcher installs it.
func (d *HTTPAgentDispatcher) SetLifecycleCounters(fn func() telemetryemit.LifecycleCounters) {
	d.lifecycleCounters = fn
}

// lifecycleCountersOrNop returns the hub's lifecycle counters, or
// NopCounters without an accessor.
func (d *HTTPAgentDispatcher) lifecycleCountersOrNop() telemetryemit.LifecycleCounters {
	if d.lifecycleCounters == nil {
		return telemetryemit.NopCounters{}
	}
	return d.lifecycleCounters()
}

// SetSkillRefLister registers the callback that returns an agent's merged
// skill references. The provision credentials sent to the broker are limited
// to the keys its gh:// references can use (resolveProvisionCredentials).
func (d *HTTPAgentDispatcher) SetSkillRefLister(fn func(ctx context.Context, agent *store.Agent) []api.SkillReference) {
	d.skillRefLister = fn
}

// SetRequiredStandingCheck registers the check DispatchAgentStart and
// DispatchAgentRestart run before any broker call: a non-nil error refuses
// the dispatch (ptone/scion#3433). Required in production; Server.SetDispatcher
// installs it. A dispatcher without it exists only in store-only unit tests.
func (d *HTTPAgentDispatcher) SetRequiredStandingCheck(fn func(ctx context.Context, agent *store.Agent) error) {
	d.requiredStandingCheck = fn
}

// SetShutdownGate registers the check every dispatch runs when it
// resolves its broker: a non-nil error refuses the dispatch before any
// broker call (ptone/scion#5054). Server.SetDispatcher installs the hub's
// (Server.dispatchShutdownGate).
func (d *HTTPAgentDispatcher) SetShutdownGate(fn func() error) {
	d.shutdownGate = fn
}

// checkShutdownGate runs the installed shutdown gate.
func (d *HTTPAgentDispatcher) checkShutdownGate() error {
	if d.shutdownGate == nil {
		return nil
	}
	return d.shutdownGate()
}

// dispatchStandingError runs the installed standing check.
func (d *HTTPAgentDispatcher) dispatchStandingError(ctx context.Context, agent *store.Agent) error {
	if d.requiredStandingCheck == nil {
		return nil
	}
	if err := d.requiredStandingCheck(ctx, agent); err != nil {
		return fmt.Errorf("%w: %v", ErrAgentNotInStanding, err)
	}
	return nil
}

// isHashMismatchError reports whether err is a broker hash-mismatch error
// from resource hydration (template or harness-config).
func isHashMismatchError(err error) bool {
	return err != nil && strings.Contains(brokerErrorMatchText(err), "hash mismatch for file")
}

// brokerErrorMatchText returns the text a broker error is matched against:
// err's own text plus, when err carries a broker HTTP error, the broker's
// body, which brokerStatusError.Error() leaves out. For matching only;
// never for a response or a stored message.
func brokerErrorMatchText(err error) string {
	text := err.Error()
	var se *brokerStatusError
	if errors.As(err, &se) {
		text += " " + se.Body
	}
	return text
}

// repairHashMismatch attempts to sync the affected resource's DB manifest from
// storage. It inspects the error prefix to determine whether a template or
// harness-config needs repair. Returns nil on success so the caller can retry.
func (d *HTTPAgentDispatcher) repairHashMismatch(ctx context.Context, agent *store.Agent, dispatchErr error) error {
	if agent.AppliedConfig == nil {
		return fmt.Errorf("no applied config")
	}

	msg := brokerErrorMatchText(dispatchErr)

	// Route to the correct repairer based on the hydration error prefix.
	if strings.Contains(msg, "Failed to hydrate template:") {
		return d.repairTemplate(ctx, agent)
	}
	if strings.Contains(msg, "Failed to hydrate harness-config:") {
		return d.repairHarnessConfig(ctx, agent)
	}

	// Prefix not recognized — try both (harness-config first, then template).
	if err := d.repairHarnessConfig(ctx, agent); err == nil {
		return nil
	}
	return d.repairTemplate(ctx, agent)
}

func (d *HTTPAgentDispatcher) repairHarnessConfig(ctx context.Context, agent *store.Agent) error {
	if d.harnessConfigRepairer == nil || agent.AppliedConfig == nil ||
		(agent.AppliedConfig.HarnessConfig == "" && agent.AppliedConfig.HarnessConfigID == "") {
		return fmt.Errorf("no repairer or harness config")
	}
	name := agent.AppliedConfig.HarnessConfig
	// Prefer the stamped record ID; the name is only a fallback, resolved in
	// dispatch scope order (harnessConfigLookupScopes) (ptone/scion#2898).
	ref := HarnessConfigRepairRef{
		ID:        agent.AppliedConfig.HarnessConfigID,
		Name:      name,
		ProjectID: agent.ProjectID,
	}
	d.log.Warn("hash mismatch detected, attempting harness-config DB→storage repair",
		"agent", agent.Slug, "harnessConfig", name, "harnessConfigId", ref.ID)
	if err := d.harnessConfigRepairer(ctx, ref); err != nil {
		d.log.Warn("harness-config repair failed", "harnessConfig", name, "harnessConfigId", ref.ID, "error", err)
		return err
	}
	d.log.Info("harness-config repair succeeded, retrying dispatch",
		"agent", agent.Slug, "harnessConfig", name, "harnessConfigId", ref.ID)
	return nil
}

func (d *HTTPAgentDispatcher) repairTemplate(ctx context.Context, agent *store.Agent) error {
	if d.templateRepairer == nil {
		return fmt.Errorf("no template repairer")
	}
	// Prefer the stamped record ID; the agent's template reference is only a
	// fallback, resolved in the agent's project, then owner's user, then global scope.
	ref := TemplateRepairRef{Name: agent.Template, ProjectID: agent.ProjectID, UserID: agent.OwnerID}
	if agent.AppliedConfig != nil {
		ref.ID = agent.AppliedConfig.TemplateID
	}
	if ref.ID == "" && ref.Name == "" {
		return fmt.Errorf("no template reference")
	}
	d.log.Warn("hash mismatch detected, attempting template DB→storage repair",
		"agent", agent.Slug, "template", ref.Name, "templateId", ref.ID)
	if err := d.templateRepairer(ctx, ref); err != nil {
		d.log.Warn("template repair failed", "template", ref.Name, "templateId", ref.ID, "error", err)
		return err
	}
	d.log.Info("template repair succeeded, retrying dispatch",
		"agent", agent.Slug, "template", ref.Name, "templateId", ref.ID)
	return nil
}

// getBrokerEndpoint retrieves the endpoint URL for a runtime broker.
// Returns an empty string without error when no endpoint is configured,
// which is normal for brokers that connect via WebSocket control channel.
// The HybridBrokerClient will route through the control channel when
// available; only the HTTP fallback path requires a non-empty endpoint.
func (d *HTTPAgentDispatcher) getBrokerEndpoint(ctx context.Context, brokerID string) (string, error) {
	if !isShutdownDrainDispatch(ctx) {
		if err := d.checkShutdownGate(); err != nil {
			return "", err
		}
	}
	broker, err := d.store.GetRuntimeBroker(ctx, brokerID)
	if err != nil {
		return "", fmt.Errorf("failed to get runtime broker: %w", err)
	}

	return broker.Endpoint, nil
}

// getProvisioningBrokerEndpoint is getBrokerEndpoint for dispatches that
// (re-)provision or start an agent (create, provision, finalize-env, start,
// restart). It additionally fails closed when the agent's project is
// empty-per-agent and the broker does not advertise the
// emptyPerAgentWorkspace capability (design #2703 D3), so an old broker never
// receives the mode. A project lookup error also fails closed; only a
// missing project skips the check. Stop, delete and other non-provisioning
// dispatches keep using getBrokerEndpoint.
func (d *HTTPAgentDispatcher) getProvisioningBrokerEndpoint(ctx context.Context, agent *store.Agent) (string, error) {
	return d.getProvisioningBrokerEndpointFor(ctx, agent, "")
}

// getProvisioningBrokerEndpointFor is getProvisioningBrokerEndpoint, mapping a
// broker-record read failure to *brokerRecordReadError(verb) when verb is
// non-empty (keeping the underlying store error in the server log only).
func (d *HTTPAgentDispatcher) getProvisioningBrokerEndpointFor(ctx context.Context, agent *store.Agent, verb string) (string, error) {
	if err := d.checkShutdownGate(); err != nil {
		return "", err
	}
	broker, err := d.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil {
		if verb != "" {
			d.log.WarnContext(ctx, "failed to read the agent's runtime broker; nothing sent",
				"agent_id", agent.ID, "broker_id", agent.RuntimeBrokerID, "action", verb, "error", err)
			return "", &brokerRecordReadError{verb: verb, err: err}
		}
		return "", fmt.Errorf("failed to get runtime broker: %w", err)
	}
	if agent.ProjectID != "" {
		project, err := d.store.GetProject(ctx, agent.ProjectID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			// A deleted project cannot be empty-per-agent; nothing to gate.
		case err != nil:
			// Fail closed: a transient lookup error must not skip the gate
			// (design #2703 D3).
			return "", fmt.Errorf("failed to load project for capability check: %w", err)
		default:
			if err := checkEmptyPerAgentBrokerCapability(project, broker); err != nil {
				return "", err
			}
			if err := checkWorktreePerAgentCloudRun(project, broker, "", agent); err != nil {
				return "", err
			}
		}
		if err := d.checkAppBrokerCapability(ctx, agent.ProjectID, broker); err != nil {
			return "", err
		}
	}
	return broker.Endpoint, nil
}

// secretResolutionPolicy says what buildCreateRequest does when the secret
// backend returns a resolution error, or when the stored environment
// settings read (resolveEnvFromStorage) fails. Never on absence: an agent
// with no secrets or no stored settings resolves to an empty set without
// error.
type secretResolutionPolicy int

const (
	// failOnSecretResolutionError fails the request with a
	// *secretResolutionError (Source names secrets or env settings):
	// create, create-with-gather and finalize-env, which start the agent.
	failOnSecretResolutionError secretResolutionPolicy = iota
	// continueOnSecretResolutionError logs the error and builds the request
	// without secrets (or without the stored env settings): provision and
	// reprovision only (see dispatchProvision).
	continueOnSecretResolutionError
)

// buildCreateRequest is buildCreateRequestFor with
// failOnSecretResolutionError. It is kept as a helper for tests; production
// call sites use buildCreateRequestFor and name their policy explicitly.
func (d *HTTPAgentDispatcher) buildCreateRequest(ctx context.Context, agent *store.Agent, callerName string) (*RemoteCreateAgentRequest, error) {
	return d.buildCreateRequestFor(ctx, agent, callerName, failOnSecretResolutionError)
}

// buildCreateRequestFor builds a RemoteCreateAgentRequest from the agent's
// store record. This is shared between DispatchAgentCreate and
// DispatchAgentProvision. secrets says whether a secret resolution error, or
// a stored environment settings read error, fails the request.
func (d *HTTPAgentDispatcher) buildCreateRequestFor(ctx context.Context, agent *store.Agent, callerName string, secrets secretResolutionPolicy) (*RemoteCreateAgentRequest, error) {
	buildRequestStart := time.Now()
	if isShellAgent(agent) && agent.AppliedConfig == nil {
		return nil, fmt.Errorf("%s: execution container has unreadable applied config", callerName)
	}
	projectInfo, err := d.resolveDispatchProjectInfo(ctx, agent)
	if err != nil {
		return nil, err
	}

	// Build the remote create request
	//
	// Name carries agent.Slug, not agent.Name: the broker's create/replay
	// path (handlers.go's createAgent, and everything downstream of it,
	// including GetAgentDir) addresses the agent's on-disk directory using
	// this Name field directly, exactly like the Slug that start, stop,
	// restart and delete already send. Slug is immutable post-create and is
	// validated at creation time; Name is a freely PATCHable display field
	// (see applyAgentUpdate) that must never reach a path computation on its
	// own, including for a row whose Name and Slug have diverged.
	req := &RemoteCreateAgentRequest{
		RequestID:     api.NewUUID(),
		ID:            agent.ID,
		Slug:          agent.Slug,
		Name:          agent.Slug,
		ProjectID:     agent.ProjectID,
		UserID:        agent.OwnerID,
		HubEndpoint:   d.effectiveAgentHubEndpoint(),
		ProjectPath:   projectInfo.projectPath,
		ProjectSlug:   projectInfo.projectSlug,
		SharedDirs:    projectInfo.sharedDirs,
		WorkspaceMode: projectInfo.workspaceMode,
		// A resume after a re-link reaches the broker as a create: the
		// earlier agent row went with the earlier project (ptone/scion#4476).
		PreviousProjectIDs: d.previousProjectIDs(ctx, projectInfo),
		HubVersion:         hubBuildToken(),
		HubCapabilities:    api.CurrentHubCapabilities(),
	}
	req.projectGitRemote = projectInfo.gitRemote
	// The single setter of the expected runtime target on create-shaped
	// requests: any non-NULL pin. A stale pin sends the old target, which the
	// receiving Runtime Broker refuses before any side effect.
	if agent.IsPinned() {
		req.ExpectedRuntimeTargetID = agent.PinnedRuntimeTargetID
	}
	req.Persistence = dispatchPersistence(agent)
	req.HomeFiles = createHomeFilesFromContext(ctx)
	req.GitHubTokenInstallationOnly = usesInstallationGitHubToken(agent)

	// Propagate attach mode from applied config
	if agent.AppliedConfig != nil {
		req.Attach = agent.AppliedConfig.Attach
	}
	if appSnap, appErr := d.resolveAppSnapshotForDispatch(ctx, agent); appErr != nil {
		return nil, appErr
	} else {
		req.AppSnapshot = appSnap
	}

	// Propagate creator name for SCION_CREATOR env var
	if agent.AppliedConfig != nil && agent.AppliedConfig.CreatorName != "" {
		req.CreatorName = agent.AppliedConfig.CreatorName
	}

	// Pass workspace storage path for GCS bootstrap (non-git workspaces),
	// with the bucket it was uploaded to so the broker needs no bucket
	// setting of its own (ptone/scion#3422).
	if agent.AppliedConfig != nil && agent.AppliedConfig.WorkspaceStoragePath != "" {
		req.WorkspaceStoragePath = agent.AppliedConfig.WorkspaceStoragePath
		req.WorkspaceStorageBucket = agent.AppliedConfig.WorkspaceStorageBucket
		// A remote object-storage hub serves the broker-self workspace download,
		// so the broker fetches per-file signed URLs from it and needs no storage
		// credential of its own. The URLs are never in this request: the
		// broker asks for them when it downloads. The bucket is still sent
		// for brokers that predate the field.
		if d.workspaceStorageSupportsSignedURLs() {
			req.WorkspaceDownloadMode = api.WorkspaceDownloadModeSignedURLs
		}
	}

	if d.debug {
		d.log.Debug(callerName,
			"agent_id", agent.ID,
			"agentName", agent.Name,
			"hubEndpoint", d.effectiveAgentHubEndpoint(),
			"hasTokenGenerator", d.tokenGenerator != nil,
		)
	}

	// Authorize the agent token if a token generator is available. A
	// denial stops the dispatch before any broker request. The token is
	// signed and recorded later, with the run it is issued for (beginRun,
	// or issueAgentTokenForCurrentRun for a provision).
	if d.tokenGenerator != nil {
		grant, err := authorizeAgentTokenAt(ctx, d.tokenGenerator, d.store, agent, mintSiteCreate)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", callerName, err)
		}
		req.tokenGrant = grant
		d.recordDroppedScopeWarnings(ctx, agent, grant)
	} else if d.debug {
		d.log.Debug("No token generator configured - agent will not have Hub credentials")
	}

	// An agent written before ExplicitTimezone existed may still carry TZ in
	// its env records; adopt it as a pin before the env is copied below.
	adoptLegacyTZ(agent.AppliedConfig)

	// Read once, so the broker and the agent see the same set.
	experiments := d.dispatchExperiments()
	// image_tag and image_digests, resolved once for both the explicit image
	// and the hub defaults (ptone/scion#6625, ptone/scion#6858 Phase 4).
	imageTag := d.dispatchImageTag(agent)
	imageDigests := d.dispatchImageDigests()

	// Telemetry for this dispatch: always the separate tiers, never inline
	// telemetry (see dispatch_telemetry.go).
	tel := d.dispatchTelemetry(agent, projectInfo.telemetryPolicy)

	// Add configuration if available
	if agent.AppliedConfig != nil {
		// effectiveDispatchWorkspace applies the "a linked local provider
		// clears an absolute workspace" rule -- see its doc comment. GitClone
		// and Branch are threaded through workspaceSpecFor instead (#1931),
		// so create and start dispatch from the single shared builder and
		// cannot drift from each other; GitClone is kept regardless of
		// whether the workspace was cleared: all hub-linked projects with a
		// git remote use clone-based provisioning (HTTPS + GitHub token)
		// rather than worktree-based, ensuring a consistent workspace
		// strategy regardless of whether the broker happens to have the
		// repo locally.
		workspace := effectiveDispatchWorkspace(agent.AppliedConfig.Workspace, projectInfo.projectPath)
		wsSpec := workspaceSpecFor(agent, projectInfo)
		if err := checkDispatchCloneURLs(wsSpec, d.allowedCloneHosts); err != nil {
			return nil, fmt.Errorf("%s: %w", callerName, err)
		}
		var remoteGCPIdentity *RemoteGCPIdentityConfig
		if gcpID := agent.AppliedConfig.GCPIdentity; gcpID != nil {
			remoteGCPIdentity = &RemoteGCPIdentityConfig{
				MetadataMode:        gcpID.MetadataMode,
				SAEmail:             gcpID.ServiceAccountEmail,
				ProjectID:           gcpID.ProjectID,
				RequireLocalRuntime: gcpID.RequireLocalRuntime,
				// Only this dispatch's own decision (markCloudRunNative),
				// never a stored or client value.
				NativeCloudRun: cloudRunNativeFrom(ctx),
			}
		} else if isShellAgent(agent) {
			// Execution containers without an explicit GCP identity fail
			// closed to "block" so runtimes like Kubernetes never fall back
			// to node-identity passthrough (ptone/scion#8812 §14).
			remoteGCPIdentity = &RemoteGCPIdentityConfig{
				MetadataMode:   store.GCPMetadataModeBlock,
				NativeCloudRun: cloudRunNativeFrom(ctx),
			}
		}
		// Only the user's explicit image travels as Config.Image (the
		// broker's top tier); a template-derived AppliedConfig.Image does
		// not — see explicitDispatchImage (ptone/scion#1799).
		image := d.dispatchImageForBrokerWithDigests(agent, imageTag, imageDigests)
		// Only an explicit or configured-default auth method travels as
		// Config.HarnessAuth (the broker's top tier); a broker-auto-detected
		// AppliedConfig.HarnessAuth is display-only — see
		// explicitDispatchHarnessAuth (ptone/scion#12337).
		harnessAuth := explicitDispatchHarnessAuth(agent.AppliedConfig, projectInfo.defaultHarnessAuth, d.hubAgentDefaults().DefaultHarnessAuth)
		req.Config = &RemoteAgentConfig{
			Template:                  agent.Template,
			Image:                     image,
			HarnessConfig:             agent.AppliedConfig.HarnessConfig,
			HarnessAuth:               harnessAuth,
			Task:                      agent.AppliedConfig.Task,
			Workspace:                 workspace,
			Profile:                   agent.AppliedConfig.Profile,
			Branch:                    wsSpec.Branch,
			TemplateID:                agent.AppliedConfig.TemplateID,
			TemplateHash:              agent.AppliedConfig.TemplateHash,
			HarnessConfigID:           agent.AppliedConfig.HarnessConfigID,
			HarnessConfigHash:         agent.AppliedConfig.HarnessConfigHash,
			GitClone:                  wsSpec.GitClone,
			SharedWorkspace:           projectInfo.sharedWorkspace,
			SharedWorkspaceClone:      wsSpec.SharedWorkspaceClone,
			GCPIdentity:               remoteGCPIdentity,
			ProjectPreStartHookScript: agent.AppliedConfig.ProjectPreStartHookScript,
		}

		// Hub operational agent_defaults (limits/resources) travel in their
		// own low-rank slot, NOT in InlineConfig: InlineConfig lands in the
		// override position at provision.go's merge and would let a hub-wide
		// floor outrank a template's explicit max_turns. The broker applies
		// these below the template and above its own settings.yaml defaults.
		// The limit/resource fields are empty in file mode — see
		// remoteHubAgentDefaults.
		//
		// The auto-expose default rides the same slot (never AppliedConfig.Env
		// or InlineConfig.Env, both of which outrank template and
		// harness-config env at the broker) and lands at buildAgentEnv's
		// lowest tier.
		ceiling, err := d.dispatchResourceCeiling(ctx, agent)
		if err != nil {
			return nil, err
		}
		req.Config.HubAgentDefaults = withDispatchResourceCeiling(withDispatchHomeStorage(
			withDispatchImageDigests(
				withDispatchLimitCeilings(
					withDispatchMappedKSA(
						withDispatchCreateKSA(
							withDispatchImageTag(remoteHubAgentDefaults(d.hubAgentDefaults(), d.autoExposePortsDefault(), experiments, tel.wireTelemetry()), imageTag),
							d.shouldCreateKSA(ctx, agent, experiments),
						),
						d.dispatchMappedKSA(ctx, agent, nil),
					),
					d.agentLimitCeilings(),
				),
				imageDigests,
			),
			d.homeStorageOverride(),
		), ceiling)
		req.Config.TelemetryPolicy = tel.telemetryPolicy()

		req.ResolvedEnv = agent.AppliedConfig.Env
		// Classify config-level env vars as plain. Env-type secrets that
		// were pre-merged into AppliedConfig.Env will be reclassified as
		// secret-fetchable when resolveSecrets injects them below.
		classifyEnvKeys(&req.EnvClassifications, agent.AppliedConfig.Env, api.EnvKindPlain)

		// Thread through the full inline ScionConfig for broker-side
		// provisioning, with its telemetry rebuilt for this broker (a copy;
		// the agent record is not modified).
		req.InlineConfig = tel.inlineConfig(agent.AppliedConfig.InlineConfig)
		// An inline (requested or project-stamped) Unlimited count limit
		// on a broker that cannot apply it: say so (ptone/scion#5605).
		d.warnUnlimitedUnsupported(ctx, agent, req.InlineConfig)

		if d.debug {
			d.log.Debug("buildCreateRequest: config sent to broker",
				"template", agent.Template,
				"image", image,
				"appliedImage", agent.AppliedConfig.Image,
				"harnessConfig", agent.AppliedConfig.HarnessConfig,
				"profile", agent.AppliedConfig.Profile,
				"templateID", agent.AppliedConfig.TemplateID,
				"projectPath", req.ProjectPath,
				"hasInlineConfig", agent.AppliedConfig.InlineConfig != nil,
			)
		}
	}

	// Clone req.ResolvedEnv to avoid mutating the shared agent.AppliedConfig.Env
	// map, which is a direct reference and may be read concurrently.
	if req.ResolvedEnv != nil {
		req.ResolvedEnv = maps.Clone(req.ResolvedEnv)
	}
	if req.ResolvedEnv == nil {
		req.ResolvedEnv = make(map[string]string)
	}

	// An agent without credentials gets the launch material start gives it
	// (noauth_delivery.go): the credential names are read before any stored
	// setting, and the saved config env keys noAuthKeepsConfigEnv withholds
	// are dropped. A read error fails create, create-with-gather and
	// finalize-env like a stored env settings read error. Provision and
	// reprovision continue as they do on a stored env settings read error:
	// without the stored settings, and with only the requester's saved
	// config env keys (and the git token), since no name can be judged.
	noAuth := launchesWithoutCredentials(agent)
	var noAuthCredNames credentialEnvNames
	noAuthNamesUnread := false
	if noAuth {
		names, nerr := d.noAuthCredentialEnvNames(ctx, agent)
		if nerr != nil && secrets == failOnSecretResolutionError {
			d.log.WarnContext(ctx, callerName+": failed to read harness credential names; agent not created",
				"agent_id", agent.ID, "error", nerr)
			return nil, &secretResolutionError{Verb: "created", Source: resolutionSourceEnvSettings, Err: nerr}
		}
		if nerr != nil {
			// continueOnSecretResolutionError (provision, reprovision).
			d.log.WarnContext(ctx, callerName+": failed to read harness credential names; provisioning without stored settings",
				"agent_id", agent.ID, "error", nerr)
			noAuthNamesUnread = true
		}
		noAuthCredNames = names
		for k := range req.ResolvedEnv {
			keep := noAuthKeepsConfigEnv(k, requesterSetEnvKey(agent, k), noAuthCredNames)
			if noAuthNamesUnread {
				keep = k == noAuthGitTokenKey || requesterSetEnvKey(agent, k)
			}
			if !keep {
				delete(req.ResolvedEnv, k)
				delete(req.EnvClassifications, k)
			}
		}
	}
	tel.injectRequesterEnabled(req.ResolvedEnv, &req.EnvClassifications)
	injectModelEnv(req.ResolvedEnv, agent.AppliedConfig)
	if _, ok := req.ResolvedEnv["SCION_MODEL"]; ok {
		classifyEnv(&req.EnvClassifications, "SCION_MODEL", api.EnvKindPlain)
	}
	injectThinkingLevelEnv(req.ResolvedEnv, agent.AppliedConfig)
	if _, ok := req.ResolvedEnv["SCION_THINKING_LEVEL"]; ok {
		classifyEnv(&req.EnvClassifications, "SCION_THINKING_LEVEL", api.EnvKindPlain)
	}

	// Inject hub name so agents can label their Cloud Logging entries with the
	// hub identity, matching the hub-scoped log query filter (labels.hub).
	if hubName := d.currentHubName(); hubName != "" {
		req.ResolvedEnv["SCION_HUB_NAME"] = hubName
		classifyEnv(&req.EnvClassifications, "SCION_HUB_NAME", api.EnvKindPlain)
	}

	// Resolve env vars from Hub storage (user/project/broker scopes) and merge.
	// Storage env vars fill in keys not already set (with a non-empty value)
	// by explicit config env vars. Empty-value config entries are passthrough
	// markers and should be overridden by storage values.
	//
	// A read error (not an absence) fails create, create-with-gather and
	// finalize-env here, before secrets, the GitHub App token mint, the
	// caller's beginRun and any broker request, exactly like a secret
	// resolution error below; provision and reprovision continue without
	// the stored settings. The hub log names only the fixed reason and scope
	// kind, never the backend error, a key or a value.
	envFromStorage, envFromStoragePlain, envFromStorageSource, err := d.resolveEnvFromStorageWithSource(ctx, agent)
	if err != nil && secrets == failOnSecretResolutionError {
		d.log.WarnContext(ctx, callerName+": failed to read stored env settings; agent not created",
			"agent_id", agent.ID, "scope", envReadScope(err))
		return nil, &secretResolutionError{Verb: "created", Source: resolutionSourceEnvSettings, Err: err}
	}
	if err != nil {
		// continueOnSecretResolutionError (provision, reprovision).
		d.log.WarnContext(ctx, callerName+": failed to read stored env settings; provisioning without them",
			"agent_id", agent.ID, "scope", envReadScope(err))
	} else if len(envFromStorage) > 0 {
		if req.ResolvedEnv == nil {
			req.ResolvedEnv = make(map[string]string)
		}
		for k, v := range envFromStorage {
			if k == agentTZEnvKey {
				continue // the resolver owns TZ
			}
			if noAuth {
				fromProjectOrOwner := noAuthStoredScopeAllowed(envFromStorageSource[k])
				keep := noAuthKeepsStoredEnv(k, !envFromStoragePlain[k], fromProjectOrOwner, noAuthCredNames)
				if noAuthNamesUnread {
					// No other setting can be judged
					// without the credential names: only
					// the git token, from the project or
					// the owner, is kept.
					keep = k == noAuthGitTokenKey && fromProjectOrOwner
				}
				if !keep {
					continue
				}
			}
			if existing, exists := req.ResolvedEnv[k]; !exists || existing == "" {
				req.ResolvedEnv[k] = v
				if envFromStoragePlain[k] {
					classifyEnv(&req.EnvClassifications, k, api.EnvKindPlain)
				} else {
					classifyEnv(&req.EnvClassifications, k, api.EnvKindSecretFetchable)
				}
			}
		}
	}

	// TZ comes only from the agent TZ resolver (pin > storage env > hub
	// default > none). Any other TZ in the env built so far is dropped; the
	// storage merge above and the env secrets below skip the key. It runs after
	// the stored env settings read, so when the whole store is down that
	// read's error is the one reported.
	//
	// A storage read error never lets a lower rung stand in: create,
	// create-with-gather and finalize-env fail like the stored env settings
	// read error above; provision and reprovision send no TZ (they do not
	// start the container, and the start resolves TZ again and fails closed).
	tz, err := d.resolveAgentTZ(ctx, agent, false)
	if err != nil && secrets == failOnSecretResolutionError {
		d.log.WarnContext(ctx, callerName+": failed to read stored TZ settings; agent not created",
			"agent_id", agent.ID, "scope", tzReadScope(err))
		return nil, &secretResolutionError{Verb: "created", Source: resolutionSourceEnvSettings, Err: err}
	}
	if err != nil {
		// continueOnSecretResolutionError (provision, reprovision).
		d.log.WarnContext(ctx, callerName+": failed to read stored TZ settings; provisioning without TZ",
			"agent_id", agent.ID, "scope", tzReadScope(err))
		tz = agentTZ{Source: TZSourceNone}
	}
	setResolvedAgentTZ(req.ResolvedEnv, &req.EnvClassifications, tz)

	// Apply structured git identity (template/inline > project > default)
	// without overwriting explicit GIT_AUTHOR_* / GIT_COMMITTER_* env vars.
	if giErr := d.applyResolvedGitIdentity(ctx, agent, projectInfo.gitIdentity, req.ResolvedEnv, &req.EnvClassifications); giErr != nil {
		if secrets == failOnSecretResolutionError {
			return nil, fmt.Errorf("%s: %w", callerName, giErr)
		}
		d.log.WarnContext(ctx, callerName+": failed to resolve git identity; provisioning without override",
			"agent_id", agent.ID, "error", giErr)
	}

	// Include the template's secret declarations for broker env-gather,
	// from the template's job config (its stripped AgentConfig snapshot,
	// ptone/scion#4222), not the row's API-written Config.
	if agent.AppliedConfig != nil && agent.AppliedConfig.TemplateID != "" {
		if jc := d.templateJobConfig(ctx, agent.AppliedConfig.TemplateID); jc != nil && len(jc.Secrets) > 0 {
			req.RequiredSecrets = make([]api.RequiredSecret, len(jc.Secrets))
			for i, s := range jc.Secrets {
				req.RequiredSecrets[i] = api.RequiredSecret{
					Key:         s.Key,
					Description: s.Description,
					Type:        s.Type,
					Target:      s.Target,
				}
			}
		}
	}

	// Resolve Hub-registry skills as the agent's creator. The broker's own
	// identity cannot read non-public skills (#1784).
	if d.skillPreResolver != nil {
		req.PreResolvedSkills = d.skillPreResolver(ctx, agent)
	}

	// Propagate no-auth intent from the agent's applied config.
	// NoAuth suppresses LLM-auth secrets (API keys, credential files) but must
	// NOT suppress git-related credentials (GITHUB_TOKEN) which are needed for
	// repository clone/pull operations regardless of LLM auth status. The
	// token is picked as start picks it (pickNoAuthGitToken: project first,
	// then the owner's) and written over any existing value.
	if noAuth {
		req.NoAuth = true
		req.ResolvedSecrets = nil
		if d.debug {
			d.log.Debug("NoAuth enabled: skipping secret resolution", "agent_id", agent.ID)
		}

		// Exempt git credentials from NoAuth suppression. GITHUB_TOKEN is
		// stored in the project secrets table but is unrelated to LLM auth —
		// it enables repository clone/pull in clone-per-agent workspaces.
		// Without this, NoAuth blanket-suppresses all secrets including
		// GITHUB_TOKEN, causing git clone failures (#1165).
		// Defense in depth: deliverGitHubToken also strips non-installation GitHub tokens downstream.
		if !usesInstallationGitHubToken(agent) && agent.ProjectID != "" && d.secretBackend != nil {
			var tok noAuthGitToken
			if d.authzService != nil {
				// Use the same metadata-first selection route as start/restart
				// so non-deliverable rows (e.g. on_demand) are never value-read
				// and higher-precedence on_demand rows shadow lower scopes
				// identically on create and start.
				candidates, _, selErr := d.selectDeliverySecrets(ctx, newDeliverySelector(d.authzService, agent, PurposeDispatch), agent)
				if selErr != nil {
					if d.debug {
						d.log.Debug("NoAuth: failed to select GITHUB_TOKEN", "agent_id", agent.ID, "error", selErr)
					}
				} else {
					tok = pickNoAuthGitTokenFrom(candidates)
				}
			} else {
				// Fallback when AuthzService is nil (unit tests without authz).
				projectValue := ""
				if !isShellAgent(agent) {
					projectValue = d.noAuthCreateGitToken(ctx, agent, secret.ScopeProject, agent.ProjectID)
				}
				userValue := ""
				if projectValue == "" && agent.OwnerID != "" && d.ownerCloneTokenAllowed(ctx, agent) {
					userValue = d.noAuthCreateGitToken(ctx, agent, secret.ScopeUser, agent.OwnerID)
				}
				tok = pickNoAuthGitToken(projectValue, userValue)
			}
			applyNoAuthGitToken(req.ResolvedEnv, &req.EnvClassifications, tok)
			req.noAuthProjectToken = tok.projectBound()
		}
	}

	// Resolve type-aware secrets from all applicable scopes
	if !noAuth {
		resolvedSecrets, asNeededKeys, err := d.resolveSecrets(ctx, agent)
		if err != nil && secrets == failOnSecretResolutionError {
			// Fail before the GitHub App token mint below and before the
			// caller's beginRun or any broker request: nothing is issued,
			// nothing needs revoking, nothing reaches the broker. Only the
			// fixed message leaves the hub; the backend error is logged here.
			d.log.WarnContext(ctx, callerName+": failed to resolve secrets; agent not created",
				"agent_id", agent.ID, "error", err)
			return nil, &secretResolutionError{Verb: "created", Err: err}
		}
		resolvedSecrets = d.dropTZTargetedSecrets(ctx, agent, resolvedSecrets)
		asNeededKeys = withoutTZKey(asNeededKeys)
		if err != nil {
			// continueOnSecretResolutionError (provision, reprovision).
			d.log.ErrorContext(ctx, callerName+": failed to resolve secrets; provisioning without injected secrets",
				"agent_id", agent.ID, "error", err)
		} else if len(resolvedSecrets) > 0 {
			req.ResolvedSecrets = resolvedSecrets
			if d.debug {
				d.log.Debug("Resolved secrets for agent", "count", len(resolvedSecrets))
			}

			// Inject environment-type secrets into ResolvedEnv so the broker
			// receives them as plain env vars for auth resolution. This mirrors
			// DispatchAgentStart which merges env-type secrets into resolvedEnv
			// before dispatching. Without this, the broker's auth pipeline
			// relies solely on buildAuthEnvOverlay in run.go, which may not
			// see secrets if they are only in ResolvedSecrets.
			if req.ResolvedEnv == nil {
				req.ResolvedEnv = make(map[string]string)
			}
			for _, s := range resolvedSecrets {
				if (s.Type == "environment" || s.Type == "") && s.Target != "" {
					if existing, exists := req.ResolvedEnv[s.Target]; !exists || existing == "" {
						req.ResolvedEnv[s.Target] = s.Value
						// From secret store → secret-fetchable.
						classifyEnv(&req.EnvClassifications, s.Target, api.EnvKindSecretFetchable)
					}
				}
			}
		}
		// Populate as_needed env-type secret targets so the broker's
		// autodetect can consider them when selecting auth type (#1447).
		if len(asNeededKeys) > 0 {
			req.AvailableAsNeededKeys = asNeededKeys
		}
	}

	// The GCP identity mode is hub-authoritative: set after every fill-absent
	// merge above (config env, storage env, environment-type secrets), so no
	// stored value of these names can decide it. req.Config.GCPIdentity (set
	// above from agent.AppliedConfig.GCPIdentity) is what the broker trusts
	// first; this env carries the same decision for the case where that
	// struct is nil. See applyHubGCPMetadataModeEnv.
	// The request is sealed here (sealCreateRequest) and again by the send
	// wrapper, which is the step that guarantees no later merge on any path
	// reaches the broker.
	sealCreateRequest(ctx, req)
	d.warnGCPTelemetryBlockedWithoutCredentials(ctx, agent, tel, req.ResolvedEnv, req.ResolvedSecrets)

	// GitHub token delivery (Stage 2 §5.1a): single auditable policy deciding
	// whether user PATs / GH_* aliases are dropped in favor of the GitHub App
	// installation token (GitHubTokenPreference == "installation") or keep the
	// default user-preferred precedence.
	// Defense in depth: the noAuth fetch above is already skipped for installation-only agents.
	if usesInstallationGitHubToken(agent) {
		req.noAuthProjectToken = ""
	}
	injReq := CredentialInjectionRequest{
		Agent:                 agent,
		Operation:             "buildCreateRequest",
		ResolvedEnv:           req.ResolvedEnv,
		EnvClassifications:    req.EnvClassifications,
		ResolvedSecrets:       req.ResolvedSecrets,
		AvailableAsNeededKeys: req.AvailableAsNeededKeys,
		InlineConfig:          req.InlineConfig,
	}
	injRes := d.runCredentialInjectors(ctx, &injReq)
	req.ResolvedEnv = injReq.ResolvedEnv
	req.EnvClassifications = injReq.EnvClassifications
	req.ResolvedSecrets = injReq.ResolvedSecrets
	req.AvailableAsNeededKeys = injReq.AvailableAsNeededKeys
	req.InlineConfig = injReq.InlineConfig
	req.projectBoundTokens = injRes.ProjectBoundTokens()
	req.GitHubInstallationID = githubInstallationIDFromInjection(injRes)

	// A personal git token goes only to a recorded remote on the GitHub
	// host (personal_git_token.go). This runs after secret resolution and
	// the App mint, when the token git will see is known.
	d.restrictCreateRequestTokenRemote(req)

	// Project-scoped SSH git key (design §3.9.3): populated only when
	// git.project_ssh_key is on, the clone URL is a bound SSH remote, verified
	// read succeeds, host keys are resolvable, and the broker advertises
	// GitSSHKey. Under D11, an SSH clone never receives an HTTPS token remote.
	if req.Config != nil {
		gitSSH, err := d.resolveDispatchGitSSH(ctx, agent, projectInfo.gitRemote, req.Config.GitClone, req.Config.SharedWorkspaceClone)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", callerName, err)
		}
		if gitSSH != nil {
			req.GitSSH = gitSSH
			if req.Config.GitClone != nil && isSSHCloneURL(req.Config.GitClone.URL) {
				req.Config.GitClone = withoutTokenRemote(req.Config.GitClone)
			}
			if req.Config.SharedWorkspaceClone != nil && isSSHCloneURL(req.Config.SharedWorkspaceClone.URL) {
				req.Config.SharedWorkspaceClone = withoutTokenRemote(req.Config.SharedWorkspaceClone)
			}
		}
	}

	// Collect project-scope secrets for provision-time credential resolution.
	// These are NOT merged into ResolvedEnv and will not appear in the container env.
	// NOT gated on noAuth: provisionCredentials serve skill resolution (gh://
	// convention tokens like GH_{OWNER}), not harness auth. Suppressing them under
	// noAuth starves the GitHubSkillResolver of credentials for private repos.
	if creds := d.resolveProvisionCredentials(ctx, agent, "buildCreateRequest"); len(creds) > 0 {
		req.ProvisionCredentials = creds
	}

	// Log a summary of env resolution sources
	if d.debug {
		configEnvCount := 0
		if agent.AppliedConfig != nil {
			configEnvCount = len(agent.AppliedConfig.Env)
		}
		d.log.Debug("buildCreateRequest: env resolution summary",
			"configEnvCount", configEnvCount,
			"storageEnvCount", len(envFromStorage),
			"resolvedSecretsCount", len(req.ResolvedSecrets),
			"availableAsNeededCount", len(req.AvailableAsNeededKeys),
			"totalResolvedEnvCount", len(req.ResolvedEnv),
			"provisionCredentialsCount", len(req.ProvisionCredentials),
		)
	}

	// Transport token minting for platform-layer auth (IAP / Cloud Run invoker)
	if d.transportMinter != nil && d.transportAudience != "" {
		tToken, tExpiry, tErr := d.transportMinter.MintIDToken(ctx, d.transportAudience)
		if tErr != nil {
			if d.debug {
				d.log.Warn("buildCreateRequest: failed to mint transport token", "error", tErr)
			}
		} else if tToken != "" {
			if req.ResolvedEnv == nil {
				req.ResolvedEnv = make(map[string]string)
			}
			req.ResolvedEnv["SCION_TRANSPORT_TOKEN"] = tToken
			// Bootstrap: IN argv. No diversion exists. Google-signed OIDC, 1h,
			// lifetime NOT boundable (GenerateIdTokenRequest has no Lifetime field).
			classifyEnv(&req.EnvClassifications, "SCION_TRANSPORT_TOKEN", api.EnvKindSecretBootstrap)
			req.ResolvedEnv["SCION_TRANSPORT_AUDIENCE"] = d.transportAudience
			classifyEnv(&req.EnvClassifications, "SCION_TRANSPORT_AUDIENCE", api.EnvKindPlain)
			req.ResolvedEnv["SCION_TRANSPORT_TOKEN_EXPIRY"] = tExpiry.UTC().Format(time.RFC3339)
			classifyEnv(&req.EnvClassifications, "SCION_TRANSPORT_TOKEN_EXPIRY", api.EnvKindPlain)
		}
		// The mode is set even when the mint failed, so the agent knows a
		// proxy guards the hub and can adopt a transport token delivered
		// later by a token refresh or reset-auth.
		if d.transportMode != "" {
			if req.ResolvedEnv == nil {
				req.ResolvedEnv = make(map[string]string)
			}
			req.ResolvedEnv["SCION_TRANSPORT_MODE"] = d.transportMode
			classifyEnv(&req.EnvClassifications, "SCION_TRANSPORT_MODE", api.EnvKindPlain)
		}
	}

	if req.ResolvedEnv == nil {
		req.ResolvedEnv = make(map[string]string)
	}
	applyAgentExperiments(req.ResolvedEnv, &req.EnvClassifications, experiments)
	d.applyConduitPolicy(req.ResolvedEnv, &req.EnvClassifications)

	resolvedSkillsCount := 0
	if req.PreResolvedSkills != nil {
		resolvedSkillsCount = len(req.PreResolvedSkills.Resolved)
	}
	d.log.Info("buildCreateRequest complete",
		"agent_id", agent.ID, "caller", callerName,
		"elapsed_ms", time.Since(buildRequestStart).Milliseconds(),
		"resolvedSecretsCount", len(req.ResolvedSecrets),
		"availableAsNeededCount", len(req.AvailableAsNeededKeys),
		"resolvedSkillsCount", resolvedSkillsCount)
	return req, nil
}

// effectiveDispatchWorkspace applies the rule buildCreateRequest has always
// used for the wire request's Workspace field, factored out so the Hub's
// reincarnate eligibility gate (handleReincarnateAgent) can evaluate the
// same effective value instead of the raw AppliedConfig.Workspace (design
// §3.4 Amendment A23.1, review p1b-r1 R1): when the target broker has a
// registered local provider path for the project (linkedProjectPath, from
// resolveDispatchProjectInfo's ProjectProvider.LocalPath lookup), the broker
// derives its own workspace location from that path, so an absolute
// AppliedConfig.Workspace is never actually sent — it is cleared here,
// exactly as it always was inline in buildCreateRequest. A relative
// workspace is kept: the broker joins it with its own project root.
//
// Without this, the Hub's gate and the broker's actual dispatched request
// could disagree — a shared-workspace project linked to a broker via a
// ProjectProvider looks eligible to the Hub (Workspace is non-empty) but
// arrives at the broker as Workspace="", GitClone=nil, which
// Manager.Reprovision correctly refuses only after the agent has already
// been stopped.
func effectiveDispatchWorkspace(workspace, linkedProjectPath string) string {
	if linkedProjectPath != "" {
		if workspace == "" || filepath.IsAbs(workspace) {
			return ""
		}
		// else: relative workspace -- keep it; broker joins with its own project root
	}
	return workspace
}

// projectDispatchInfo contains resolved project information for dispatching agent requests.
type projectDispatchInfo struct {
	projectPath     string
	projectSlug     string
	sharedDirs      []api.SharedDir
	sharedWorkspace bool   // true for git-workspace hybrid projects
	workspaceMode   string // resolved workspace mode label (e.g. "shared", "worktree-per-agent")
	// sharedWorkspaceClone is a shared-plain git project's workspace clone
	// settings (sharedWorkspaceCloneConfig); nil for every other project.
	sharedWorkspaceClone *api.GitCloneConfig
	// telemetryPolicy is the project's projectSettingTelemetryEnabled policy
	// (projectTelemetryPolicy); nil when unset or unparsable.
	telemetryPolicy *bool
	// projectID and gitRemote are the project's ID and stored (normalized)
	// git remote, for previousProjectIDs.
	projectID string
	gitRemote string
	// gitIdentity is the project's structured git commit attribution config
	// (ptone/scion#8832); nil when unset.
	gitIdentity *store.GitIdentityConfig
	// defaultHarnessAuth is the project's projectSettingDefaultHarnessAuth
	// annotation, if configured.
	defaultHarnessAuth string
}

// resolveDispatchProjectInfo resolves the project facts a dispatch carries.
// A project that no longer exists yields empty info (nothing to resolve); any
// other project lookup error is returned so the dispatch fails closed rather
// than sending an empty workspace mode — for an empty-per-agent project that
// would let a capable broker fall back to mounting the shared project
// directory (design #2703 D3).
func (d *HTTPAgentDispatcher) resolveDispatchProjectInfo(ctx context.Context, agent *store.Agent) (projectDispatchInfo, error) {
	// Look up the local path for this project on the target runtime broker.
	// A provider LocalPath (linked project) takes precedence over hub-native
	// slug resolution, even for projects without a git remote. Only when there
	// is no provider path and no git remote do we fall back to projectSlug so
	// the broker resolves the conventional ~/.scion/projects/<slug> path.
	// The global project also sends its slug alongside a provider path.
	if agent.ProjectID == "" {
		return projectDispatchInfo{}, nil
	}

	var info projectDispatchInfo

	project, err := d.store.GetProject(ctx, agent.ProjectID)
	if errors.Is(err, store.ErrNotFound) {
		return projectDispatchInfo{}, nil
	}
	if err != nil {
		return projectDispatchInfo{}, fmt.Errorf("resolve project %s for dispatch: %w", agent.ProjectID, err)
	}

	info.sharedDirs = project.SharedDirs
	info.sharedWorkspace = project.IsSharedWorkspace()
	info.workspaceMode = dispatchWorkspaceMode(project)
	info.sharedWorkspaceClone = sharedWorkspaceCloneConfig(project)
	info.telemetryPolicy = projectTelemetryPolicy(project)
	info.projectID = project.ID
	info.gitRemote = project.GitRemote
	info.gitIdentity = project.GitIdentity
	info.defaultHarnessAuth = project.Annotations[projectSettingDefaultHarnessAuth]

	// First check if the broker has a registered local path for this project.
	localPath := ""
	if agent.RuntimeBrokerID != "" {
		provider, provErr := d.store.GetProjectProvider(ctx, agent.ProjectID, agent.RuntimeBrokerID)
		if provErr != nil {
			if d.debug {
				d.log.Warn("Failed to get project provider for path lookup", "error", provErr)
			}
		} else if provider.LocalPath != "" {
			localPath = provider.LocalPath
			if d.debug {
				d.log.Debug("Found project path for broker", "brokerID", agent.RuntimeBrokerID, "path", localPath)
			}
		}
	}
	// If no provider path was found, let the broker resolve the path via
	// slug. This applies to both hub-native projects (no git remote) and
	// git-anchored projects — the broker needs a project identity to create
	// agent directories under ~/.scion/projects/<slug>/ rather than falling
	// back to the global project. The global project's slug travels with its
	// provider path so the broker can tell the global project apart from
	// another project whose path points at the broker's global directory.
	// The same helper decides the path the built-in profile reference count
	// reads agent-info.json from (ptone/scion#5113).
	info.projectPath, info.projectSlug = config.ProjectDispatchLocation(localPath, project.Slug, isGlobalHubProject(project.Slug))
	return info, nil
}

// applyResolvedGitIdentity resolves structured git identity (template/inline >
// project > default) and applies any resulting GIT_AUTHOR_* / GIT_COMMITTER_*
// overrides into resolvedEnv without overwriting explicit env vars.
func (d *HTTPAgentDispatcher) applyResolvedGitIdentity(
	ctx context.Context,
	agent *store.Agent,
	projectCfg *store.GitIdentityConfig,
	resolvedEnv map[string]string,
	envClassifications *map[string]api.EnvKind,
) error {
	overrides, err := gitidentity.Resolve(ctx, gitidentity.Input{
		Agent:         agent,
		ProjectConfig: projectCfg,
		Users:         d.store,
		Logger:        d.log,
	})
	if err != nil {
		return err
	}
	gitidentity.ApplyToEnv(resolvedEnv, overrides, func(k string) {
		classifyEnv(envClassifications, k, api.EnvKindPlain)
	})
	return nil
}

// dispatchProfile is the profile a start or restart sends: the agent's
// recorded AppliedConfig.Profile, or "" when it has none. It is never nil,
// so the broker always receives the hub's value.
func dispatchProfile(agent *store.Agent) *string {
	profile := ""
	if agent.AppliedConfig != nil {
		profile = agent.AppliedConfig.Profile
	}
	return &profile
}

// applyBrokerResponse updates agent fields from the broker's response and
// relays the broker's hub-only env warnings to the dispatch warnings
// collector on ctx, if the caller attached one.
func (d *HTTPAgentDispatcher) applyBrokerResponse(ctx context.Context, agent *store.Agent, resp *RemoteAgentResponse) {
	d.forgetRuntimeTarget(ctx, agent)
	if resp == nil || resp.Agent == nil {
		// Clear any stale pre-dispatch ContainerStatus (e.g. "created") so
		// callers never misread an empty/nil broker echo as a fresh "created"
		// reply (ptone/scion#2028 F1/CE-6).
		agent.ContainerStatus = ""
		if resp != nil && d.debug {
			d.log.Debug("applyBrokerResponse: broker response has nil Agent",
				"agentName", agent.Name,
			)
		}
		return
	}
	if resp.Agent != nil {
		addDispatchWarnings(ctx, resp.Agent.Warnings...)
		if d.debug {
			d.log.Debug("applyBrokerResponse: applying broker phase",
				"agentName", agent.Name,
				"previousPhase", agent.Phase,
				"brokerPhase", resp.Agent.Phase,
				"containerStatus", resp.Agent.ContainerStatus,
				"brokerAgentID", resp.Agent.ID,
			)
		}
		if resp.Agent.Phase != "" {
			agent.Phase = resp.Agent.Phase
		}
		if resp.Agent.Activity != "" {
			agent.Activity = resp.Agent.Activity
		}
		agent.ContainerStatus = resp.Agent.ContainerStatus
		if merged, ok := mergeBrokerRuntimeState(resp.Agent.ContainerID, resp.Agent.RuntimeState); ok {
			agent.RuntimeState = merged
		} else if resp.Agent.ContainerID != "" {
			agent.RuntimeState = "container:" + resp.Agent.ContainerID
		}
		applyBrokerAgentConfig(agent, resp.Agent)
		d.recordWorkspacePlacement(ctx, agent, resp.Agent.WorkspacePlacement)
		d.recordReportedImageDigest(ctx, agent, resp.Agent.RunID, resp.Agent.ResolvedImageDigest)
	}
}

// recordReportedImageDigest validates and persists the broker-resolved sha256
// image digest for the dispatched run via SetAgentReportedImageDigest, and
// mirrors it on the in-memory agent. Invalid or empty digests are ignored.
func (d *HTTPAgentDispatcher) recordReportedImageDigest(ctx context.Context, agent *store.Agent, respRunID, rawDigest string) {
	clean := versionskew.SanitizeImageDigest(rawDigest)
	if clean == "" {
		return
	}
	agent.ReportedImageDigest = clean
	if d.store == nil || agent.ID == "" {
		return
	}
	runID := respRunID
	if runID == "" {
		runID = agent.RunID
	}
	if err := d.store.SetAgentReportedImageDigest(ctx, agent.ID, runID, clean); err != nil && !errors.Is(err, store.ErrNotFound) {
		d.log.Warn("Failed to record the agent's reported image digest",
			"agent_id", agent.ID, "error", err)
	}
}

// recordWorkspacePlacement persists the workspace placement a broker reported
// for a start (see store.Agent.WorkspacePlacement) with the narrow
// SetAgentWorkspacePlacement write, and mirrors it on the in-memory agent.
// Every start that resolves the workspace reports it, so a re-provision
// overwrites the previous value. An empty or malformed value (a response
// from no start, or an older broker) records nothing. Best effort: a failed
// write leaves the previous value, which a move refuses unless it is export.
func (d *HTTPAgentDispatcher) recordWorkspacePlacement(ctx context.Context, agent *store.Agent, placement string) {
	if !validWorkspacePlacementReport(placement) {
		return
	}
	agent.WorkspacePlacement = placement
	if d.store == nil || agent.ID == "" {
		return
	}
	if err := d.store.SetAgentWorkspacePlacement(ctx, agent.ID, placement); err != nil && !errors.Is(err, store.ErrNotFound) {
		d.log.Warn("Failed to record the agent's workspace placement",
			"agent_id", agent.ID, "placement", placement, "error", err)
	}
}

// maxWorkspacePlacementBytes bounds a reported workspace placement.
const maxWorkspacePlacementBytes = 64

// maxBrokerRuntimeStateBytes bounds a broker-reported RuntimeState string.
const maxBrokerRuntimeStateBytes = 256

// mergeBrokerRuntimeState validates a broker-reported RuntimeState string
// (non-empty, bounded, and free of control characters) and prefixes
// "container:<containerID>;" when containerID is non-empty and no existing
// semicolon-delimited segment already starts with "container:".
func mergeBrokerRuntimeState(containerID, runtimeState string) (string, bool) {
	if runtimeState == "" || len(runtimeState) > maxBrokerRuntimeStateBytes || hasControlCharacter(runtimeState) {
		return "", false
	}
	if containerID == "" {
		return runtimeState, true
	}
	for _, seg := range strings.Split(runtimeState, ";") {
		if strings.HasPrefix(strings.TrimSpace(seg), "container:") {
			return runtimeState, true
		}
	}
	return "container:" + containerID + ";" + runtimeState, true
}

// validWorkspacePlacementReport reports whether a broker-reported workspace
// placement should be recorded: non-empty, bounded and free of control
// characters. Values the hub does not recognise are recorded as reported
// and read as "not on the export" (isWorkspacePlacementOnExport).
func validWorkspacePlacementReport(placement string) bool {
	return placement != "" && len(placement) <= maxWorkspacePlacementBytes && !hasControlCharacter(placement)
}

// applyBrokerAgentConfig copies the non-status fields of a broker's agent
// answer (template, harness, image, profile, runtime) onto agent. The rules
// live in store.ApplyBrokerAgentConfig, which an async launch's succeeded
// report also uses (ptone/scion#4818).
func applyBrokerAgentConfig(agent *store.Agent, info *RemoteAgentInfo) {
	store.ApplyBrokerAgentConfig(agent, brokerAgentConfigOf(info))
}

// brokerAgentConfigOf extracts the broker-resolved agent config from a
// broker's agent answer. A synchronous dispatch and an async launch's
// succeeded report both convert with it. A nil info yields the zero value,
// which changes nothing.
func brokerAgentConfigOf(info *RemoteAgentInfo) store.BrokerAgentConfig {
	if info == nil {
		return store.BrokerAgentConfig{}
	}
	return store.BrokerAgentConfig{
		Template:            info.Template,
		HarnessConfig:       info.HarnessConfig,
		HarnessAuth:         info.HarnessAuth,
		HarnessConfigSource: info.HarnessConfigSource,
		Image:               info.Image,
		Profile:             info.Profile,
		Runtime:             info.Runtime,
	}
}

// brokerEffectiveConfigOf extracts the broker's effective configuration
// of a run from its agent answer (WP1 slice 3 addendum v12 sections 2-5):
// the one conversion the synchronous dispatch and the async launch report
// share. brokerID is the broker the hub knows the answer came from (the
// dispatch target, or the authenticated reporting broker), never one the
// answer names. Each broker string is validated (validEchoString); an
// invalid one is omitted, with a DEBUG log naming the field. ok reports
// whether an effective-only field (template hash, harness, model, broker
// build) survived: without one the answer is from an older broker and is
// never recorded.
func brokerEffectiveConfigOf(info *RemoteAgentInfo, brokerID string, log *slog.Logger) (eff store.AgentEffectiveConfig, ok bool) {
	if info == nil {
		return store.AgentEffectiveConfig{}, false
	}
	eff.BrokerID = brokerID
	for _, f := range []struct {
		name string
		src  string
		dst  *string
	}{
		{"runId", info.RunID, &eff.RunID},
		{"template", info.Template, &eff.Template},
		{"templateHash", info.TemplateHash, &eff.TemplateHash},
		{"harness", info.Harness, &eff.Harness},
		{"model", info.Model, &eff.Model},
		{"harnessConfig", info.HarnessConfig, &eff.HarnessConfig},
		{"harnessConfigRevision", info.HarnessConfigRevision, &eff.HarnessConfigRevision},
		{"harnessConfigSource", info.HarnessConfigSource, &eff.HarnessConfigSource},
		{"image", info.Image, &eff.Image},
		{"profile", info.Profile, &eff.Profile},
		{"runtime", info.Runtime, &eff.Runtime},
		{"brokerBuild", info.BrokerBuild, &eff.BrokerBuild},
		{"maxDuration", info.MaxDuration, &eff.MaxDuration},
		{"runDeadline", info.RunDeadline, &eff.RunDeadline},
	} {
		if validEchoString(f.src) {
			*f.dst = f.src
		} else if log != nil {
			log.Debug("lifecycle: omitted an invalid broker effective-configuration field",
				"broker_id", brokerID, "field", f.name, "len", len(f.src))
		}
	}
	if info.MaxTurns > 0 {
		eff.MaxTurns = info.MaxTurns
	}
	if info.MaxModelCalls > 0 {
		eff.MaxModelCalls = info.MaxModelCalls
	}
	if len(info.LimitsClampedBy) > 0 {
		clamped := make([]string, 0, len(info.LimitsClampedBy))
		for _, field := range info.LimitsClampedBy {
			if validLimitClampedName(field) {
				clamped = append(clamped, field)
			} else if log != nil {
				log.Debug("lifecycle: omitted an invalid broker limitsClampedBy entry",
					"broker_id", brokerID, "field", field)
			}
		}
		if len(clamped) > 0 {
			eff.LimitsClampedBy = clamped
		}
	}
	if info.KubernetesIdentity != nil && (eff.Runtime == "" || eff.Runtime == "kubernetes") {
		if k8sID := sanitizeBrokerKubernetesIdentity(info.KubernetesIdentity, brokerID, log); k8sID != nil {
			eff.KubernetesIdentity = k8sID
		}
	}
	return eff, eff.HasEffectiveFields()
}

// sanitizeBrokerKubernetesIdentity validates every field of a broker-reported
// Kubernetes pod identity as untrusted input, omitting any invalid field and
// returning nil when no valid fields remain.
func sanitizeBrokerKubernetesIdentity(in *api.AgentKubernetesIdentity, brokerID string, log *slog.Logger) *store.AgentKubernetesIdentity {
	if in == nil {
		return nil
	}
	var out store.AgentKubernetesIdentity
	if in.Namespace != "" {
		if len(validation.IsDNS1123Label(in.Namespace)) == 0 {
			out.Namespace = in.Namespace
		} else if log != nil {
			log.Debug("lifecycle: omitted invalid broker kubernetesIdentity.namespace",
				"broker_id", brokerID, "len", len(in.Namespace))
		}
	}
	if in.ServiceAccountName != "" {
		if len(validation.IsDNS1123Subdomain(in.ServiceAccountName)) == 0 {
			out.ServiceAccountName = in.ServiceAccountName
		} else if log != nil {
			log.Debug("lifecycle: omitted invalid broker kubernetesIdentity.serviceAccountName",
				"broker_id", brokerID, "len", len(in.ServiceAccountName))
		}
	}
	if in.GCPServiceAccount != "" {
		if gcputil.IsValidGCPIdentityValue(in.GCPServiceAccount) {
			out.GCPServiceAccount = in.GCPServiceAccount
		} else if log != nil {
			log.Debug("lifecycle: omitted invalid broker kubernetesIdentity.gcpServiceAccount",
				"broker_id", brokerID, "len", len(in.GCPServiceAccount))
		}
	}
	if in.MetadataMode != "" {
		switch in.MetadataMode {
		case store.GCPMetadataModeAssign, store.GCPMetadataModePassthrough, store.GCPMetadataModeBlock:
			out.MetadataMode = in.MetadataMode
		default:
			if log != nil {
				log.Debug("lifecycle: omitted invalid broker kubernetesIdentity.metadataMode",
					"broker_id", brokerID, "len", len(in.MetadataMode))
			}
		}
	}
	if out == (store.AgentKubernetesIdentity{}) {
		return nil
	}
	return &out
}

// forgetRuntimeTarget drops the agent's recorded runtime target (and any
// candidate), in memory and in the store, after a create, start or restart
// was accepted by the broker. The broker may have placed the agent on a
// different runtime target than the one last recorded, so the
// missing-container reconcile must not consider the agent until heartbeats
// list it again and record its target. The store write is targeted (it does
// not depend on the caller persisting the agent), because the lifecycle start
// path only writes status fields. The clear bumps state_version; when the
// in-memory agent was current before the clear it adopts the new version, so
// the caller's own later UpdateAgent still succeeds, while any other holder
// of a pre-clear read gets a version conflict instead of writing the old
// target back.
//
// On a flat Runtime Broker, which serves exactly one runtime target, the
// removed target (else an earlier pending target, else
// store.RuntimeTargetPendingDefault) is kept as the pending target, so an
// agent whose container is gone before any heartbeat lists it can still be
// reconciled (ptone/scion#7251, see reconcileTarget). Another broker may
// place the agent on any of its targets, including one its heartbeats do not
// list yet, so no pending target is recorded for it. Nothing is recorded
// when the in-memory agent has no applied config, and the in-memory agent
// mirrors the store, so the caller's own later UpdateAgent keeps the pending
// target.
func (d *HTTPAgentDispatcher) forgetRuntimeTarget(ctx context.Context, agent *store.Agent) {
	recordPending := agent.AppliedConfig != nil && d.brokerIsFlat(ctx, agent.RuntimeBrokerID)
	if cfg := agent.AppliedConfig; cfg != nil {
		if recordPending {
			if cfg.RuntimeTarget != "" {
				cfg.RuntimeTargetPending = cfg.RuntimeTarget
			} else if cfg.RuntimeTargetPending == "" {
				cfg.RuntimeTargetPending = store.RuntimeTargetPendingDefault
			}
		}
		cfg.RuntimeTarget = ""
		cfg.RuntimeTargetCandidate = ""
	}
	if d.store == nil || agent.ID == "" {
		return
	}
	cleared, newVersion, err := d.store.ClearAgentRuntimeTarget(ctx, agent.ID, recordPending)
	if err != nil {
		d.log.Warn("Failed to clear the recorded runtime target after dispatch",
			"agent_id", agent.ID, "error", err)
		return
	}
	if cleared && agent.StateVersion == newVersion-1 {
		agent.StateVersion = newVersion
	}
}

// brokerIsFlat reports whether the Runtime Broker brokerID is flat. A broker
// that cannot be read is treated as not flat, which records no pending
// target.
func (d *HTTPAgentDispatcher) brokerIsFlat(ctx context.Context, brokerID string) bool {
	if d.store == nil || brokerID == "" {
		return false
	}
	b, err := d.store.GetRuntimeBroker(ctx, brokerID)
	return err == nil && b.IsFlat()
}

// beginRun mints a fresh run identity for a create, start or restart
// dispatch and persists it on the agent row before the broker call
// (ptone/scion#2550). The run ID is always a new UUID, never the launch ID.
// Persisting first means a delete issued while the broker is still
// creating the entry already targets the new run. The write is the narrow
// SetAgentRunID, which neither checks nor bumps state_version, so it cannot
// conflict with the caller's own later UpdateAgent. A failed write fails
// the dispatch: sending a run ID the row does not record would make the
// next delete miss the entry this dispatch creates.
// The write is refused (store.ErrDeleteInProgress) once a delete holds the
// row, so a delete that claimed after the start gate passed fails this
// dispatch closed, instead of leaving the delete with a snapshot that
// names the old run; the HTTP and DM entries answer 409 delete_in_progress
// (deleteClaimedDuringDispatch).
//
// The one exception is an agent with no row at all (ErrNotFound, or an ID
// that cannot name a row, ErrInvalidInput). Dispatching such an agent is
// pre-existing behaviour, used by callers and tests that hold an agent
// struct without a stored row; no hub delete can target it, so the
// dispatch proceeds with the minted ID unrecorded. This is not a
// fail-open for real rows: any other store error, for an agent that does
// have a row, still fails the dispatch.
//
// When grant is non-nil, the agent token is signed for the minted run
// before any write, and its credential is created in the same transaction
// as the run-ID write: the token is returned only if both were recorded.
// A signing error changes nothing. For the no-row exception the credential
// is recorded on its own, and a failure there fails the dispatch too.
//
// It returns the minted ID, the value the row held immediately before
// the write (read from the database, not from the caller's possibly stale
// struct), for revertRun, the signed token ("" when grant is nil), and
// whether the row recorded the run (false for the no-row exception above),
// for settleLandedRun.
func (d *HTTPAgentDispatcher) beginRun(ctx context.Context, agent *store.Agent, grant *AgentTokenGrant) (runID, previous, token string, recorded bool, err error) {
	previous = agent.RunID
	runID = uuid.NewString()
	var cred *store.AgentCredential
	if grant != nil {
		if d.tokenGenerator == nil {
			return "", "", "", false, fmt.Errorf("failed to sign the agent token for agent %s: no token generator", agent.ID)
		}
		token, cred, err = d.tokenGenerator.SignAgentToken(*grant, runID)
		if err != nil {
			return "", "", "", false, fmt.Errorf("failed to sign the agent token for agent %s: %w", agent.ID, err)
		}
	}
	credRecorded := false
	if d.store != nil && agent.ID != "" {
		prior, err := d.store.SetAgentRunID(ctx, agent.ID, runID, cred)
		switch {
		case cred != nil && errors.Is(err, store.ErrCredentialNotRecorded):
			return "", "", "", false, fmt.Errorf("%w for agent %s: %w", errAgentTokenRecord, agent.ID, err)
		case err == nil:
			previous = prior
			recorded = true
			credRecorded = cred != nil
			// Mirror the row's previous-run list (SetAgentRunID appended
			// the run it replaced) on the caller's struct. Best-effort: the
			// struct's list may be stale, so it can differ from the row's;
			// the delete engine acts on its own claim snapshot of the row,
			// which is authoritative.
			agent.PreviousRunIDs, _ = store.AppendPreviousRunID(agent.PreviousRunIDs, prior, runID)
		case errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput):
			d.log.Warn("Dispatcher: agent has no row; run ID not recorded",
				"agent_id", agent.ID, "agent", agent.Slug, "run_id", runID, "error", err)
		default:
			return "", "", "", false, fmt.Errorf("failed to record the run ID for agent %s: %w", agent.ID, err)
		}
	}
	if cred != nil && !credRecorded {
		if err := recordAgentCredential(ctx, d.store, cred); err != nil {
			return "", "", "", false, fmt.Errorf("failed to record the agent token for agent %s: %w", agent.ID, err) // wraps errAgentTokenRecord
		}
	}
	agent.RunID = runID
	if recorded && runID != "" && (previous == "" || !store.RebindReadySinceFromContext(ctx).IsZero()) {
		if hasHold, herr := d.store.HasAgentDeliveryHold(ctx, agent.ID); herr == nil && hasHold {
			if _, rerr := d.store.RebindHeldMessagesLaunch(ctx, agent.ID, previous, runID); rerr != nil {
				d.log.Warn("Dispatcher: failed to bind held messages to run ID",
					"agent_id", agent.ID, "previous_run_id", previous, "run_id", runID, "error", rerr)
			}
		}
	}
	d.log.Debug("Dispatcher: minted run ID",
		"agent_id", agent.ID, "agent", agent.Slug, "run_id", runID, "previous_run_id", previous)
	return runID, previous, token, recorded, nil
}

// reportedEntryProjectID returns the project ID reported on info (from
// info.ProjectID and the project-ID labels). If more than one source is set
// and they disagree, ok is false.
func reportedEntryProjectID(info *RemoteAgentInfo) (string, bool) {
	if info == nil {
		return "", false
	}
	var found string
	candidates := []string{
		info.ProjectID,
		projectkeys.ProjectIDFromLabels(info.Labels),
	}
	if info.Labels != nil {
		// Cloud Run sanitizes dotted label keys (runtime.CloudRunRuntime.storedLabelKey),
		// turning scion.project_id into scion_project_id.
		candidates = append(candidates, info.Labels["scion_project_id"])
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if found != "" && found != c {
			return "", false
		}
		found = c
	}
	return found, found != ""
}

// reportedEntryAgentID returns the agent ID reported on info (from
// info.Labels["agent_id"] and info.ID). If both are set and disagree, ok is
// false.
func reportedEntryAgentID(info *RemoteAgentInfo) (string, bool) {
	if info == nil {
		return "", false
	}
	labelID := ""
	if info.Labels != nil {
		labelID = info.Labels["agent_id"]
	}
	if labelID != "" {
		if info.ID != "" && info.ID != labelID {
			return "", false
		}
		return labelID, true
	}
	if info.ID != "" {
		return info.ID, true
	}
	return "", false
}

// canAdoptBrokerRunID verifies that a broker-reported run ID (different from
// the minted run) belongs to agent before the hub adopts it (ptone/scion#8240):
// the reported entry's project and agent ID must match agent, and the hub must
// have minted a credential for (agent.ID, info.RunID), matching heartbeat
// adoption's HasAgentCredentialForRun check. On any mismatch or lookup error,
// it logs a warning and returns false so the caller keeps the minted run.
func canAdoptBrokerRunID(ctx context.Context, st store.Store, log *slog.Logger, caller string, agent *store.Agent, minted string, info *RemoteAgentInfo) bool {
	if agent == nil || agent.ID == "" || info == nil || info.RunID == "" {
		return false
	}
	gotProject, ok := reportedEntryProjectID(info)
	if !ok || agent.ProjectID == "" || gotProject != agent.ProjectID {
		if log != nil {
			log.Warn(caller+": refusing to adopt broker run ID: reported entry project does not match agent",
				"agent_id", agent.ID, "agent", agent.Slug,
				"project_id", agent.ProjectID, "reported_project_id", gotProject,
				"minted_run_id", minted, "broker_run_id", info.RunID)
		}
		return false
	}
	gotAgent, ok := reportedEntryAgentID(info)
	if !ok || gotAgent != agent.ID {
		if log != nil {
			log.Warn(caller+": refusing to adopt broker run ID: reported entry agent ID does not match agent",
				"agent_id", agent.ID, "agent", agent.Slug,
				"reported_agent_id", gotAgent,
				"minted_run_id", minted, "broker_run_id", info.RunID)
		}
		return false
	}
	if st == nil {
		if log != nil {
			log.Warn(caller+": refusing to adopt broker run ID: no store to verify credential",
				"agent_id", agent.ID, "agent", agent.Slug,
				"minted_run_id", minted, "broker_run_id", info.RunID)
		}
		return false
	}
	credMinted, err := st.HasAgentCredentialForRun(ctx, agent.ID, info.RunID)
	if err != nil {
		if log != nil {
			log.Warn(caller+": refusing to adopt broker run ID: credential lookup failed",
				"agent_id", agent.ID, "agent", agent.Slug,
				"minted_run_id", minted, "broker_run_id", info.RunID, "error", err)
		}
		return false
	}
	if !credMinted {
		if log != nil {
			log.Warn(caller+": refusing to adopt broker run ID: hub did not mint a credential for the reported run",
				"agent_id", agent.ID, "agent", agent.Slug,
				"minted_run_id", minted, "broker_run_id", info.RunID)
		}
		return false
	}
	return true
}

// adoptBrokerRunID records the run ID the broker reports for the entry it
// created or found, when that differs from the one this dispatch minted:
// a start that found the agent already running keeps the existing entry
// and reports its run (ptone/scion#2550). Before adopting a different run ID,
// it verifies that the reported entry's project and agent ID match agent and
// that the hub minted a credential for that run (ptone/scion#8240); otherwise
// it keeps the minted run and logs the mismatch. The write is a
// compare-and-swap against the minted ID, so a late response cannot overwrite
// a newer run ID that a later dispatch has recorded. A response without a run
// ID (an older broker) keeps the minted value.
//
// Returns the settled run ID for downstream callers such as compensateLandedRun
// ("" when the broker reported no run ID, minted when adoption was rejected or
// matched minted, or the verified adopted run ID).
//
// When the run settles (a same-value swap when the broker reports the minted
// run or none, or a verified adoption swap), the swap also clears the row's
// previous runs (ptone/scion#3097): the broker's Start removes every existing
// entry of the agent's name in its project, whatever run it carries, before it
// creates the new one (agent.AgentManager.Start, step 0), so no previous
// run's entry is left once a start has landed. When adoption is refused by
// canAdoptBrokerRunID, no settle swap runs and PreviousRunIDs is preserved
// conservatively so a later delete still covers earlier runs.
func (d *HTTPAgentDispatcher) adoptBrokerRunID(ctx context.Context, agent *store.Agent, minted string, resp *RemoteAgentResponse) string {
	if resp == nil || resp.Agent == nil {
		return ""
	}
	if resp.Agent.RunID == "" {
		d.swapRunID(ctx, agent, minted, minted, true, "settled the run")
		return ""
	}
	if resp.Agent.RunID == minted {
		d.swapRunID(ctx, agent, minted, minted, true, "settled the run")
		return minted
	}
	if !canAdoptBrokerRunID(ctx, d.store, d.log, "Dispatcher", agent, minted, resp.Agent) {
		return minted
	}
	actual := resp.Agent.RunID
	if d.store != nil && agent.ID != "" {
		swapped, err := d.store.CompareAndSwapAgentRunID(ctx, agent.ID, minted, actual)
		if err != nil {
			d.log.Warn("Dispatcher: failed to record the broker's run ID",
				"agent_id", agent.ID, "minted_run_id", minted, "broker_run_id", actual, "error", err)
			return actual
		}
		if !swapped {
			d.log.Debug("Dispatcher: a newer run ID is recorded; not adopting the broker's",
				"agent_id", agent.ID, "minted_run_id", minted, "broker_run_id", actual)
			return actual
		}
	}
	if agent.RunID == minted {
		agent.RunID = actual
		agent.PreviousRunIDs = nil
	}
	d.log.Info("Dispatcher: adopted the broker's run ID",
		"agent_id", agent.ID, "agent", agent.Slug, "minted_run_id", minted, "run_id", actual)
	return actual
}

// shouldRevertRun reports whether a failed start or restart left the
// previous runtime entry as the agent's live run, so the dispatch should
// put the row's run ID back (ptone/scion#2550). That needs both:
//   - isStartRefusedBeforeCreate: the request never reached the broker,
//     the broker answered with its own confirmed rejection envelope, or
//     the broker refused before Manager.Start with 503 runtime_unavailable; and
//   - no api.BrokerErrorDetailStartAttempted marker in that envelope. The
//     broker sets the marker on any failure from inside Manager.Start, by
//     which point Start may already have removed the previous entry (and
//     restart has stopped it) and may have created one labelled with the
//     minted run, so reverting would aim the next delete at an entry that
//     is gone and leak the new one.
//
// An older broker never sets the marker, so against it a failure from inside
// Manager.Start falls back to isStartRefusedBeforeCreate alone, as before the
// marker existed.
func shouldRevertRun(err error) bool {
	if !isStartRefusedBeforeCreate(err) {
		return false
	}
	return !brokerStartAttempted(err)
}

// brokerStartAttempted reports whether err is a broker error envelope
// carrying the api.BrokerErrorDetailStartAttempted marker.
func brokerStartAttempted(err error) bool {
	var statusErr *brokerStatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	attempted, _ := statusErr.brokerErrorDetails()[api.BrokerErrorDetailStartAttempted].(bool)
	return attempted
}

// brokerCurrentRunID returns the api.BrokerErrorDetailCurrentRunID a broker
// reports on a failed start or restart: the run its runtime holds for the
// agent after the failure ("" for an unlabelled entry or several runs). ok
// is false when err is not a broker error envelope or carries no such
// detail (an older broker, no entry left, or a re-list that failed).
func brokerCurrentRunID(err error) (current string, ok bool) {
	var statusErr *brokerStatusError
	if !errors.As(err, &statusErr) {
		return "", false
	}
	current, ok = statusErr.brokerErrorDetails()[api.BrokerErrorDetailCurrentRunID].(string)
	return current, ok
}

// settleFailedRun fixes the row's run ID after a start or restart that
// failed with err (ptone/scion#2550). When the broker reports the run its
// runtime now holds, that is recorded (compare-and-swap from the minted
// ID): Manager.Start can fail before removing the previous entry or after
// creating the new one, and only the runtime knows which. Otherwise (an
// older broker, no entry left, a failed re-list, a transport error, or a
// rejection before Manager.Start) shouldRevertRun decides whether to put
// the previous value back; a marked failure keeps the minted ID.
func (d *HTTPAgentDispatcher) settleFailedRun(ctx context.Context, agent *store.Agent, minted, previous string, err error) {
	if err == nil {
		return
	}
	if current, ok := brokerCurrentRunID(err); ok {
		// Also when current is the minted run: the broker reports what its
		// runtime holds, so the swap settles the run and clears the
		// previous runs (ptone/scion#3097).
		d.swapRunID(ctx, agent, minted, current, true, "recorded the broker's current run ID after a failed start")
		return
	}
	if shouldRevertRun(err) {
		// The broker rejected the start before acting on it: the previous
		// entry, if any, is still the agent's live run.
		d.revertRun(ctx, agent, minted, previous)
	}
}

// revertRun restores the run ID the row held before beginRun, when the
// broker never acted on the dispatch (the request was not sent, or the
// broker rejected it) or the dispatch was handed to another node, which
// mints its own. The previous entry is then still the live one, and a
// delete must keep targeting it. Compare-and-swap against the minted ID,
// so a newer run is never overwritten.
//
// A revert does not settle the run (ptone/scion#3097): the restored run may
// itself be unsettled (an earlier start that failed in doubt), so the
// previous runs listed before this dispatch may still have entries and are
// kept (store.RevertAgentRunID).
func (d *HTTPAgentDispatcher) revertRun(ctx context.Context, agent *store.Agent, minted, previous string) {
	d.swapRunID(ctx, agent, minted, previous, false, "restored the previous run ID")
}

// swapRunID replaces the minted run ID with to, in the row (compare-and-swap
// against minted, so a newer run recorded by a later dispatch is never
// overwritten) and in the caller's struct. settle says the broker has told
// us what its runtime holds (a landed start, or a reported current run), so
// the previous runs are cleared too (CompareAndSwapAgentRunID); otherwise
// (a revert) they are kept (RevertAgentRunID), see ptone/scion#3097.
func (d *HTTPAgentDispatcher) swapRunID(ctx context.Context, agent *store.Agent, minted, to string, settle bool, what string) {
	if d.store != nil && agent.ID != "" {
		swap := d.store.RevertAgentRunID
		if settle {
			swap = d.store.CompareAndSwapAgentRunID
		}
		swapped, err := swap(ctx, agent.ID, minted, to)
		if err != nil {
			d.log.Warn("Dispatcher: failed to update the run ID",
				"agent_id", agent.ID, "minted_run_id", minted, "run_id", to, "error", err)
			return
		}
		if !swapped {
			d.log.Debug("Dispatcher: a newer run ID is recorded; leaving it",
				"agent_id", agent.ID, "minted_run_id", minted, "run_id", to)
			return
		}
	}
	if agent.RunID == minted {
		agent.RunID = to
		if settle {
			agent.PreviousRunIDs = nil
		}
	}
	d.log.Debug("Dispatcher: "+what,
		"agent_id", agent.ID, "minted_run_id", minted, "run_id", to)
}

// DispatchAgentCreate creates and starts an agent on the runtime broker.
func (d *HTTPAgentDispatcher) DispatchAgentCreate(ctx context.Context, agent *store.Agent) (_ *CreateDispatchResult, err error) {
	// One owner material chain verdict per dispatch (start_owner_material_chain.go).
	ctx = withOwnerChainMemo(ctx)
	ctx, span := tracer.Start(ctx, "hub.dispatch.create")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.agent.id", agent.ID),
		attribute.String("scion.broker.id", agent.RuntimeBrokerID),
	)

	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	endpoint, err := d.getProvisioningBrokerEndpointFor(ctx, agent, "created")
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	// Hub check before dispatch (ptone/scion#3329 phase 4b): no token,
	// no run and no broker call for a GCP identity the broker's recent,
	// complete report says is not mapped on the agent's profile.
	ctx, err = d.gcpIdentityPrecheck(ctx, agent)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.storageLayoutPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.hostedConfigPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.telemetryEnforcementPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.createHomeFilesPrecheck(ctx, agent, false); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.gateGitHubTokenInstallationOnly(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.limitCeilingsBrokerPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.resourceCeilingBrokerPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.scmSkillProviderPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	req, err := d.buildCreateRequestFor(ctx, agent, "DispatchAgentCreate", failOnSecretResolutionError)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	// buildCreateRequest authorizes the agent token (only when a token
	// generator is configured; with none it carries on without one); a
	// denial has already returned above, before any broker request.
	// beginRun signs it and records its credential with the run, or
	// records neither. Any failure after that must revoke the credential,
	// but only if this call actually issued one — see
	// revokeAgentCredentialsBestEffort's doc comment.
	issued := false
	defer func() {
		// A caller that keeps the agent on an unknown outcome keeps the
		// credential too: the broker may still be starting the agent with
		// it (ptone/scion#4817; keepCredentialOnDispatchError).
		if err != nil && issued && !keepCredentialOnDispatchError(ctx, err) {
			revokeAgentCredentialsBestEffort(ctx, d.store, agent.ID, agentCredentialRevokeReasonCreateFailed)
		}
	}()

	runID, _, token, recorded, err := d.beginRun(ctx, agent, req.tokenGrant)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("%w: %w", errStartRunNotBegun, err)
	}
	req.RunID = runID
	req.AgentToken = token
	issued = token != ""

	send := func(ctx context.Context, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		resp, err := d.sendCreate(ctx, agent, endpoint, req)
		if isHashMismatchError(err) {
			if repairErr := d.repairHashMismatch(ctx, agent, err); repairErr == nil {
				resp, err = d.sendCreate(ctx, agent, endpoint, req)
			}
		}
		return resp, nil, err
	}
	resp, _, launch, err := d.dispatchLaunching(ctx, agent, endpoint, req, false, send)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if launch != nil {
		d.applyAcceptedLaunchResponse(ctx, agent, resp)
		return &CreateDispatchResult{Launch: launch}, nil
	}

	d.applyBrokerResponse(ctx, agent, resp)
	d.settleLandedRun(ctx, agent, runID, recorded, resp)
	return nil, nil
}

// DispatchAgentProvision provisions an agent on the runtime broker without starting it.
// It uses the same GatherEnv two-pass mechanism as DispatchAgentCreateWithGather so
// that as_needed env vars (e.g. GOOGLE_CLOUD_PROJECT, GOOGLE_CLOUD_REGION) are
// resolved before auth provisioning runs on the broker.
//
// A secret resolution error does not fail a provision: it is logged and the
// agent is provisioned without injected secrets. The broker's provision does
// not read them, and a later start resolves them again and fails there.
func (d *HTTPAgentDispatcher) DispatchAgentProvision(ctx context.Context, agent *store.Agent) error {
	// One owner material chain verdict per dispatch (start_owner_material_chain.go).
	ctx = withOwnerChainMemo(ctx)
	return d.dispatchProvision(ctx, agent, "DispatchAgentProvision", false, "", "", ReprovisionOptions{})
}

// DispatchAgentReprovision re-renders an EXISTING agent's on-disk config
// (scion-agent.json, agent-info.json, home dotfiles, skills) on the runtime
// broker from the agent's current AppliedConfig, for a `scion reincarnate`
// request (design §3.4). The caller (the reincarnate worker) must have
// already replaced agent.AppliedConfig with a freshly resolved config before
// calling this — buildCreateRequest below reads directly from it, the same
// way it does for a brand new agent.
//
// A secret resolution error does not fail a reprovision: it is logged and
// the config is re-rendered without injected secrets. The reprovision does
// not read them, and the reincarnate worker's start leg (DispatchAgentStart)
// resolves them again and fails closed there.
//
// Unlike DispatchAgentProvision, this always sets Reprovision on the wire
// request, which tells the broker to overwrite the persisted config rather
// than reuse it (see runtimebroker.CreateAgentRequest.Reprovision and
// agent.Manager.Reprovision). It does not start the container; the caller
// does that separately via DispatchAgentStart. Precondition: the agent's
// container is already stopped.
//
// With opts.ResetHome the broker also resets the agent's home (a harness
// switch, ptone/scion#7757). A failure that certainly left the home intact
// satisfies reprovisionLeftHomeIntact; any other failure may have reset it.
func (d *HTTPAgentDispatcher) DispatchAgentReprovision(ctx context.Context, agent *store.Agent, opts ReprovisionOptions) error {
	// One owner material chain verdict per dispatch (start_owner_material_chain.go).
	ctx = withOwnerChainMemo(ctx)
	if opts.ResetHome && !api.ValidResetHomeID(opts.ResetID) {
		return fmt.Errorf("DispatchAgentReprovision: invalid home reset ID %q", opts.ResetID)
	}
	return d.dispatchProvision(ctx, agent, "DispatchAgentReprovision", true, "", "", opts)
}

// errProvisionReplayFailed marks an error returned by the second-pass replay
// in dispatchProvisionWithWorkspaceSource after the broker has already
// reported its env needs. errors.Is matches it through
// provisionReplayFailedError, which preserves the wrapped error's text and
// unwrap chain (so callers such as DispatchAgentReprovision and
// DispatchAgentProvisionForMove see unchanged error messages and types).
var errProvisionReplayFailed = errors.New("provision replay after needs-reporting failed")

type provisionReplayFailedError struct{ err error }

func (e provisionReplayFailedError) Error() string        { return e.err.Error() }
func (e provisionReplayFailedError) Unwrap() error        { return e.err }
func (e provisionReplayFailedError) Is(target error) bool { return target == errProvisionReplayFailed }

func provisionReplayFailed(err error) error {
	return provisionReplayFailedError{err: err}
}

// dispatchProvision is the shared implementation behind DispatchAgentProvision
// and DispatchAgentReprovision: build a provision-only create request, dispatch
// it with the GatherEnv two-pass mechanism, and merge any resolved storage env
// back into AppliedConfig.
func (d *HTTPAgentDispatcher) dispatchProvision(ctx context.Context, agent *store.Agent, callerName string, reprovision bool, expectNFSWorkspace, moveReincarnationID string, reset ReprovisionOptions) (err error) {
	return d.dispatchProvisionWithWorkspaceSource(ctx, agent, callerName, reprovision, expectNFSWorkspace, moveReincarnationID, "", reset)
}

func (d *HTTPAgentDispatcher) dispatchProvisionWithWorkspaceSource(ctx context.Context, agent *store.Agent, callerName string, reprovision bool, expectNFSWorkspace, moveReincarnationID, workspaceSource string, reset ReprovisionOptions) (err error) {
	// sent is set at the send boundary below. Every error returned once it
	// is set is marked errProvisionSent (provisionSent), except a deferred
	// route (ErrLifecycleDeferred), which sends nothing; an error returned
	// before it is never marked. A forced move removes files on the target
	// only for a marked error (moveTargetUntouched), so an early return
	// added here later stays safe.
	sent := false
	defer func() {
		if err != nil && sent && !errors.Is(err, ErrLifecycleDeferred) {
			err = provisionSent(err)
		}
	}()
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return err
	}
	// Flat placement backstop (requirePinnedPlacement): first after the
	// assignment check, before any store write or broker call.
	if err := d.placementBackstop(ctx, agent); err != nil {
		return err
	}

	endpoint, err := d.getProvisioningBrokerEndpoint(ctx, agent)
	if err != nil {
		return err
	}

	// Hub check before dispatch (see DispatchAgentCreate).
	ctx, err = d.gcpIdentityPrecheck(ctx, agent)
	if err != nil {
		return err
	}
	if err := d.storageLayoutPrecheck(ctx, agent); err != nil {
		return err
	}
	if err := d.hostedConfigPrecheck(ctx, agent); err != nil {
		return err
	}
	if err := d.telemetryEnforcementPrecheck(ctx, agent); err != nil {
		return err
	}
	if err := d.createHomeFilesPrecheck(ctx, agent, reprovision); err != nil {
		return err
	}
	if err := d.gateGitHubTokenInstallationOnly(ctx, agent); err != nil {
		return err
	}
	if err := d.limitCeilingsBrokerPrecheck(ctx, agent); err != nil {
		return err
	}
	if err := d.resourceCeilingBrokerPrecheck(ctx, agent); err != nil {
		return err
	}
	if err := d.scmSkillProviderPrecheck(ctx, agent); err != nil {
		return err
	}

	// Provision and reprovision keep going on a secret resolution error:
	// the broker's provision never reads the resolved secrets, and the
	// agent cannot start without them anyway, because every start
	// (including reincarnate's start leg after a reprovision) resolves
	// them again in buildStartEnv and fails closed there.
	req, err := d.buildCreateRequestFor(ctx, agent, callerName, continueOnSecretResolutionError)
	if err != nil {
		return err
	}
	// A provision starts no run: the token is issued for the agent's
	// current run, and its credential recorded on its own. A failed
	// record issues no token. See DispatchAgentCreate's identical defer
	// (gated on issued): every error return after this — including the
	// reprovision-specific hard-fail checks further down — must revoke it.
	if req.tokenGrant != nil {
		token, err := signAndRecordAgentToken(ctx, d.tokenGenerator, d.store, *req.tokenGrant, agent.RunID)
		if err != nil {
			return fmt.Errorf("%s: %w", callerName, err)
		}
		req.AgentToken = token
	}
	issued := req.AgentToken != ""
	defer func() {
		if err != nil && issued {
			revokeAgentCredentialsBestEffort(ctx, d.store, agent.ID, agentCredentialRevokeReasonCreateFailed)
		}
	}()
	req.ProvisionOnly = true
	req.Reprovision = reprovision
	if reprovision {
		req.HomeFiles = nil
	}
	req.ExpectExistingNFSWorkspace = expectNFSWorkspace
	req.MoveReincarnationID = moveReincarnationID
	req.WorkspaceSource = workspaceSource
	if reprovision && reset.ResetHome {
		req.ResetHome = true
		req.ResetHomeID = reset.ResetID
	}
	req.GatherEnv = true

	// First pass: use CreateAgentWithGather so the broker can report which
	// env vars are still needed (returned as a 202 with env requirements).
	//
	// The send boundary: from here on the request may have reached the
	// broker, so every error is marked sent (see the deferred wrap above).
	// That is conservative: a dial or marshal failure inside the transport
	// is ambiguous and counts as sent, so a forced move cleans up after it.
	sent = true
	resp, envReqs, err := d.sendCreateWithGather(ctx, agent, endpoint, req)
	if isHashMismatchError(err) {
		if repairErr := d.repairHashMismatch(ctx, agent, err); repairErr == nil {
			resp, envReqs, err = d.sendCreateWithGather(ctx, agent, endpoint, req)
		}
	}
	if errors.Is(err, ErrLifecycleDeferred) {
		// deferredCreateWithGather dispatches via DispatchAgentCreateWithGather which
		// does not set ProvisionOnly — fall back to returning the error rather than
		// accidentally triggering a full create on the remote node.
		return fmt.Errorf("%s not supported for cross-node broker: %w", callerName, err)
	} else if err != nil {
		return err
	} else if resp != nil {
		d.applyBrokerResponse(ctx, agent, resp)
	}

	finalResp := resp
	finalNeeds := envReqs
	// The names the second pass resolved, for the start that follows a
	// reincarnation's reprovision or move provision (reprovisionGatheredEnv).
	// Values stay here.
	var gatheredAsNeeded map[string]string
	var gatheredAlternatives map[string][]string

	// Second pass: if the broker reported needed keys, check whether any can
	// be satisfied by as_needed env vars or secrets — mirroring the pattern in
	// DispatchAgentCreateWithGather. We inline this instead of calling
	// DispatchFinalizeEnv because the finalize path does not set ProvisionOnly.
	// TZ is never a gathered key: drop it from the needs and, if an older
	// broker asked for it, answer it with the resolver in the replay.
	tzNeeded := takeTZGatherNeed(envReqs)
	if envReqs != nil && (len(envReqs.Needs) > 0 || tzNeeded) {
		var asNeededEnv map[string]string
		if len(envReqs.Needs) > 0 {
			var asErr error
			asNeededEnv, asErr = d.resolveAsNeededForKeys(ctx, agent, envReqs.Needs, envReqs.Alternatives)
			if asErr != nil {
				if isEnvStorageReadError(asErr) {
					// Provision and reprovision continue without stored env
					// settings (matching continueOnSecretResolutionError in
					// buildCreateRequestFor); the follow-up start re-reads
					// stored settings and fails closed.
					d.log.WarnContext(ctx, callerName+": failed to read stored env settings; provisioning without them",
						"agent_id", agent.ID, "scope", envReadScope(asErr))
				} else {
					return asErr
				}
			}
		}
		if len(asNeededEnv) > 0 || tzNeeded {
			if req.ResolvedEnv == nil {
				req.ResolvedEnv = make(map[string]string)
			}
			for k, v := range asNeededEnv {
				req.ResolvedEnv[k] = v
			}
			gatheredAsNeeded = asNeededEnv
			gatheredAlternatives = envReqs.Alternatives
			d.restrictCreateRequestTokenRemote(req)
			if tzNeeded {
				tz, tzErr := d.resolveAgentTZ(ctx, agent, true)
				if tzErr != nil {
					// Provision continues without stored settings (it does
					// not start the container; the start resolves TZ again
					// and fails closed): answer the need with the no-TZ
					// placeholder, never a lower rung.
					d.log.WarnContext(ctx, callerName+": failed to read stored TZ settings; answering the TZ need without them",
						"agent_id", agent.ID, "scope", tzReadScope(tzErr))
					tz = agentTZ{TZ: gatherAnswerTZ, Source: TZSourceNone}
				}
				setResolvedAgentTZ(req.ResolvedEnv, &req.EnvClassifications, tz)
			}
			// Design §3.4 Amendment A2.3: a fresh RequestID for the replay. Reusing the first
			// pass's ID would let the broker's attempt cache (keyed by
			// RequestID) replay the stored 202 instead of reprocessing with
			// the newly resolved env — silently defeating this whole retry.
			req.RequestID = api.NewUUID()

			// Replay the provision request with the resolved env.
			resp2, envReqs2, err2 := d.sendCreateWithGather(ctx, agent, endpoint, req)
			if isHashMismatchError(err2) {
				if repairErr := d.repairHashMismatch(ctx, agent, err2); repairErr == nil {
					resp2, envReqs2, err2 = d.sendCreateWithGather(ctx, agent, endpoint, req)
				}
			}
			if err2 != nil {
				return provisionReplayFailed(err2)
			}
			takeTZGatherNeed(envReqs2)
			if envReqs2 != nil && len(envReqs2.Needs) > 0 {
				d.log.Warn(callerName+": env vars still missing after second pass",
					"agent", agent.Name, "needs", envReqs2.Needs)
			}
			if resp2 != nil {
				d.applyBrokerResponse(ctx, agent, resp2)
			}
			finalResp = resp2
			finalNeeds = envReqs2
		}
	}

	// Design §3.4 Amendment A2.3: for a reprovision specifically, a final 202-with-Needs (env
	// still missing) or a missing 201 response is a hard failure, never
	// "warn and continue". DispatchAgentProvision's more forgiving behavior
	// exists because a follow-up start re-gathers env on that path; the
	// reincarnate worker goes straight from this call to DispatchAgentStart,
	// so "warn and continue" here would silently start the new generation on
	// an incomplete or unreplaced config and still report AC-1 success.
	if reprovision {
		if finalNeeds != nil && len(finalNeeds.Needs) > 0 {
			// The broker answered with env needs and did not reprovision,
			// so a home reset did not happen either.
			return fmt.Errorf("%s: required env still missing after reprovision: %v: %w", callerName, finalNeeds.Needs, errReprovisionHomeIntact)
		}
		if finalResp == nil {
			return fmt.Errorf("%s: broker returned no confirmation for the reprovision request", callerName)
		}
		// Design §3.4 Amendment A2.2(a): mandatory echo. An old broker has no concept of
		// Reprovision, so it silently ran a plain Provision and returned 201
		// with Reprovisioned unset — the persisted config was NOT replaced,
		// so this must fail exactly like any other reprovision failure.
		if !finalResp.Reprovisioned {
			return fmt.Errorf("%s: broker did not confirm the reprovision (it may not support reincarnate; its reported capabilities may be stale)", callerName)
		}
		// A broker that predates the home reset ignores ResetHome and
		// re-renders the config over the old home: fail closed. The home
		// was not reset.
		if req.ResetHome && !finalResp.HomeReset {
			return fmt.Errorf("%s: broker did not confirm the home reset (it may not support resetting an agent home; its reported capabilities may be stale): %w", callerName, errReprovisionHomeIntact)
		}
		d.log.InfoContext(ctx, callerName+": reprovision confirmed", "agent_id", agent.ID, "home_reset", finalResp.HomeReset)
	} else if len(createHomeFilesFromContext(ctx)) > 0 {
		// HomeFiles exist only on this dispatch's ctx: if the broker answered 202
		// with unresolved env needs instead of provisioning, fail closed rather
		// than returning nil and losing HomeFiles on a later start.
		if finalNeeds != nil && len(finalNeeds.Needs) > 0 {
			return &homeFilesEnvGatherDeferredError{needs: finalNeeds.Needs}
		}
		if finalResp == nil {
			return fmt.Errorf("%s: broker returned no confirmation for homeFiles provision (%w)", callerName, ErrHomeFilesEnvGatherDeferred)
		}
	}
	// Record gathered as_needed names for the reincarnation start that
	// follows: both in-place reprovisions (reprovision=true) and cross-broker
	// move provisions (DispatchAgentProvisionForMove, reprovision=false) carry
	// a holder in ctx, while standalone DispatchAgentProvision has no holder
	// and stays a no-op.
	recordReprovisionGatheredEnv(ctx, gatheredAsNeeded, gatheredAlternatives)
	if reprovision || reprovisionGatheredEnvFrom(ctx) != nil {
		setAgentGatheredAsNeededKeys(agent, buildGatheredEnvKeys(gatheredAsNeeded, gatheredAlternatives))
	}

	// Merge resolved storage env vars back into AppliedConfig so they are
	// visible in the advanced config form. Exclude internal SCION_* vars
	// which are injected at start time. This runs after both passes so that
	// as_needed vars resolved in the second pass are included.
	//
	// Only keys explicitly classified api.EnvKindPlain in req.EnvClassifications
	// are persisted (see shouldPersistResolvedEnvKey). A key that is merely
	// absent from the classification map is NOT plain by default -- it is
	// dropped, not kept. Every key merged into req.ResolvedEnv anywhere in
	// this dispatcher must have a matching classifyEnv/classifyEnvKeys call
	// (enforced by TestBuildCreateRequestClassifiesEveryResolvedEnvKey) or it
	// will silently stop showing up here; that is the intended fail-closed
	// behavior, not a bug to work around by classifying it Plain.
	//
	// Not on reprovision: the fresh config the reincarnate worker built is
	// authoritative, and resolved env is re-resolved on every dispatch, so
	// merging it back would only make the next reincarnation plan show a
	// false env diff. The skip applies before the classification check, so
	// it holds even for keys classified api.EnvKindPlain.
	if !reprovision && agent.AppliedConfig != nil && len(req.ResolvedEnv) > 0 {
		if agent.AppliedConfig.Env == nil {
			agent.AppliedConfig.Env = make(map[string]string)
		}
		for k, v := range req.ResolvedEnv {
			if !shouldPersistResolvedEnvKey(k, req.EnvClassifications) {
				continue
			}
			if _, exists := agent.AppliedConfig.Env[k]; !exists {
				agent.AppliedConfig.Env[k] = v
			}
		}
	}

	return nil
}

// DispatchAgentCreateWithGather creates an agent with env-gather support.
// If the broker returns 202 with env requirements, it returns the requirements
// as the first value instead of an error.
func (d *HTTPAgentDispatcher) DispatchAgentCreateWithGather(ctx context.Context, agent *store.Agent) (_ *CreateDispatchResult, err error) {
	// One owner material chain verdict per dispatch (start_owner_material_chain.go).
	ctx = withOwnerChainMemo(ctx)
	dispatchStart := time.Now()
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return nil, err
	}

	endpoint, err := d.getProvisioningBrokerEndpointFor(ctx, agent, "created")
	if err != nil {
		return nil, err
	}

	// Hub check before dispatch (see DispatchAgentCreate).
	ctx, err = d.gcpIdentityPrecheck(ctx, agent)
	if err != nil {
		return nil, err
	}
	if err := d.storageLayoutPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.hostedConfigPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.telemetryEnforcementPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.createHomeFilesPrecheck(ctx, agent, false); err != nil {
		return nil, err
	}
	if err := d.gateGitHubTokenInstallationOnly(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.limitCeilingsBrokerPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.resourceCeilingBrokerPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.scmSkillProviderPrecheck(ctx, agent); err != nil {
		return nil, err
	}

	req, err := d.buildCreateRequestFor(ctx, agent, "DispatchAgentCreateWithGather", failOnSecretResolutionError)
	if err != nil {
		return nil, err
	}
	// beginRun issues the credential (issued) below. A
	// nil error here can still mean failure from the caller's point of view
	// (envReqs.Needs non-empty on the non-gather path) — that case does not
	// go through this defer because it is not an error return; the caller
	// revokes explicitly instead (handlers_agents_core.go). Every actual
	// error return below, including through the cross-node
	// deferredCreateWithGather fallback, does go through this defer.
	issued := false
	defer func() {
		// A caller that keeps the agent on an unknown outcome keeps the
		// credential too: the broker may still be starting the agent with
		// it (ptone/scion#4817; keepCredentialOnDispatchError).
		if err != nil && issued && !keepCredentialOnDispatchError(ctx, err) {
			revokeAgentCredentialsBestEffort(ctx, d.store, agent.ID, agentCredentialRevokeReasonCreateFailed)
		}
	}()
	req.GatherEnv = true

	// The first pass creates the agent when no env is missing, so it
	// carries a run ID like any create. A cross-node hand-off re-dispatches
	// on the owning node, which mints its own.
	runID, _, token, recorded, err := d.beginRun(ctx, agent, req.tokenGrant)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errStartRunNotBegun, err)
	}
	req.RunID = runID
	req.AgentToken = token
	issued = token != ""

	d.log.Info("Dispatcher: request built, sending to broker",
		"agent_id", agent.ID, "agent", agent.Name,
		"broker", agent.RuntimeBrokerID, "buildElapsed", time.Since(dispatchStart).String())
	brokerCallStart := time.Now()
	send := func(ctx context.Context, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		resp, envReqs, err := d.sendCreateWithGather(ctx, agent, endpoint, req)
		d.log.Info("Dispatcher: broker responded",
			"agent_id", agent.ID, "agent", agent.Name,
			"brokerElapsed", time.Since(brokerCallStart).String(),
			"totalElapsed", time.Since(dispatchStart).String())
		if isHashMismatchError(err) {
			if repairErr := d.repairHashMismatch(ctx, agent, err); repairErr == nil {
				resp, envReqs, err = d.sendCreateWithGather(ctx, agent, endpoint, req)
			}
		}
		return resp, envReqs, err
	}
	resp, envReqs, launch, err := d.dispatchLaunching(ctx, agent, endpoint, req, true, send)
	if err == nil && launch != nil {
		d.applyAcceptedLaunchResponse(ctx, agent, resp)
		return &CreateDispatchResult{Launch: launch}, nil
	}
	if errors.Is(err, ErrLifecycleDeferred) {
		var deferred *CreateDispatchResult
		deferred, err = d.deferredCreateWithGather(ctx, agent)
		if err != nil {
			return nil, err
		}
		if deferred.AcceptedLaunch() != nil {
			// The owner node accepted the create for asynchronous launch;
			// return its result unchanged.
			return deferred, nil
		}
		envReqs = deferred.EnvRequirements()
		// Fall through to the second-pass as_needed resolution below.
	} else if err != nil {
		return nil, err
	} else if resp != nil {
		d.applyBrokerResponse(ctx, agent, resp)
		d.settleLandedRun(ctx, agent, runID, recorded, resp)
	}

	// Second pass: if the broker reported needed keys, check whether any can
	// be satisfied by as_needed env vars or secrets. If so, finalize them
	// transparently without requiring CLI intervention. TZ is never a
	// gathered key: it is removed from the needs here and, if an older
	// broker asked for it, answered by the resolver in the finalize pass.
	tzNeeded := takeTZGatherNeed(envReqs)
	if envReqs != nil && (len(envReqs.Needs) > 0 || tzNeeded) {
		var asNeededEnv map[string]string
		if len(envReqs.Needs) > 0 {
			var asErr error
			asNeededEnv, asErr = d.resolveAsNeededForKeys(ctx, agent, envReqs.Needs, envReqs.Alternatives)
			if asErr != nil {
				return nil, d.wrapAsNeededEnvReadError(ctx, "DispatchAgentCreateWithGather", agent, asErr)
			}
		}
		if len(asNeededEnv) > 0 || tzNeeded {
			gatheredKeys := buildGatheredEnvKeys(asNeededEnv, envReqs.Alternatives)
			finalized, err := d.finalizeEnv(ctx, agent, asNeededEnv, tzNeeded)
			if err == nil {
				// All needs satisfied by as_needed entries. finalized carries
				// Launch when that send was accepted for asynchronous launch.
				// Persist the admitted key names (never values) on AppliedConfig
				// so later plain resumes re-supply the same gathered set
				// (ptone/scion#10706).
				mergeAgentGatheredAsNeededKeys(agent, gatheredKeys)
				return finalized, nil
			}
			var stillMissing *ErrEnvStillMissing
			if errors.As(err, &stillMissing) {
				if len(createHomeFilesFromContext(ctx)) > 0 {
					var missing []string
					if stillMissing.Requirements != nil {
						missing = stillMissing.Requirements.Needs
					}
					return nil, &homeFilesEnvGatherDeferredError{needs: missing}
				}
				return envReqsResult(stillMissing.Requirements), nil // Partial; remaining needs returned
			}
			return nil, err
		}
	}

	if envReqs != nil && len(envReqs.Needs) > 0 && len(createHomeFilesFromContext(ctx)) > 0 {
		return nil, &homeFilesEnvGatherDeferredError{needs: envReqs.Needs}
	}

	return envReqsResult(envReqs), nil
}

// deferredCreateWithGather handles a cross-node create-with-gather via durable dispatch.
func (d *HTTPAgentDispatcher) deferredCreateWithGather(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error) {
	result, err := d.deferredDataOpResult(ctx, agent, "create", &CreateWithGatherDispatchArgs{
		HomeFiles: createHomeFilesFromContext(ctx),
	})
	if err != nil {
		return nil, err
	}
	if result.Result == "" {
		return nil, nil
	}
	var cr CreateWithGatherResult
	if err := json.Unmarshal([]byte(result.Result), &cr); err != nil {
		return nil, fmt.Errorf("unmarshal create result: %w", err)
	}
	// The owner's warnings (ptone/scion#3456), e.g. the outcome of the
	// compensating delete of a run that landed after a delete won.
	addDispatchWarnings(ctx, cr.Warnings...)
	mergeAgentGatheredAsNeededKeys(agent, cr.GatheredAsNeededKeys)
	if cr.Launch != nil {
		return &CreateDispatchResult{Launch: cr.Launch}, nil
	}
	if cr.EnvRequirements == nil {
		agent.ContainerStatus = cr.ContainerStatus
		if cr.Phase != "" {
			agent.Phase = cr.Phase
		}
		if cr.Activity != "" {
			agent.Activity = cr.Activity
		}
		if cr.RuntimeState != "" {
			agent.RuntimeState = cr.RuntimeState
		}
	}
	return envReqsResult(cr.EnvRequirements), nil
}

// ErrEnvStillMissing is returned when a replay-based finalize discovers that
// required env keys are still unsatisfied after merging CLI-gathered values.
type ErrEnvStillMissing struct {
	Requirements *RemoteEnvRequirementsResponse
}

func (e *ErrEnvStillMissing) Error() string {
	return fmt.Sprintf("env still missing after finalize: %v", e.Requirements.Needs)
}

// DispatchFinalizeEnv replays a full create request with CLI-gathered env merged
// at highest precedence, instead of calling the broker's stateful finalize-env
// action. This makes the finalize HA-safe: the replay can land on any broker
// replica because it carries the complete request state.
func (d *HTTPAgentDispatcher) DispatchFinalizeEnv(ctx context.Context, agent *store.Agent, env map[string]string) (*CreateDispatchResult, error) {
	// One owner material chain verdict per dispatch (start_owner_material_chain.go).
	ctx = withOwnerChainMemo(ctx)
	// Flat placement backstop: the first pass pinned the agent, so this
	// refuses only a pin corrupted between the two passes. A failed
	// broker-record read that is not a refusal is mapped to the fixed 503
	// (errBrokerRecordUnreadable) for "created" (ptone/scion#6131).
	if err := d.placementBackstop(ctx, agent); err != nil {
		err = mapPlacementBackstopBrokerReadError(err, "created")
		var readErr *brokerRecordReadError
		if errors.As(err, &readErr) {
			d.log.WarnContext(ctx, "DispatchFinalizeEnv: failed to read the agent's runtime broker; nothing sent",
				"agent_id", agent.ID, "broker_id", agent.RuntimeBrokerID, "error", readErr.err)
		}
		return nil, err
	}
	return d.finalizeEnv(ctx, agent, env, false)
}

// finalizeEnv implements DispatchFinalizeEnv. TZ in the caller env is
// dropped: only the resolver writes TZ. answerTZ sends the resolver's
// gather answer for TZ (UTC rather than no TZ) because the broker listed TZ
// as needed; a TZ need reported by this replay is answered the same way.
func (d *HTTPAgentDispatcher) finalizeEnv(ctx context.Context, agent *store.Agent, env map[string]string, answerTZ bool) (_ *CreateDispatchResult, err error) {
	// Defense in depth for a caller-supplied env map that does not go through
	// the submitAgentEnv reserved-target check (or reaches this dispatch path
	// some other way): never let it override a scion control-plane env var.
	// This reassigns the local env variable, so both the merge below and the
	// deferred-replay call further down inherit the sanitized map — and a
	// deferred op queued before this check existed is sanitized fresh the
	// next time it is replayed through this same function.
	if len(env) > 0 {
		sanitized := make(map[string]string, len(env))
		for k, v := range env {
			if secret.IsReservedEnvTarget(k) {
				if d.debug {
					d.log.Debug("DispatchFinalizeEnv: dropping reserved-target caller env", "agent_id", agent.ID, "key", k)
				}
				continue
			}
			sanitized[k] = v
		}
		env = sanitized
	}

	env = d.withoutCallerTZ(ctx, agent, env)
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return nil, err
	}

	endpoint, err := d.getProvisioningBrokerEndpointFor(ctx, agent, "created")
	if err != nil {
		return nil, err
	}

	// Hub check before dispatch (see DispatchAgentCreate): the gather pass
	// can be minutes old, and this pass mints a token and records a run.
	ctx, err = d.gcpIdentityPrecheck(ctx, agent)
	if err != nil {
		return nil, err
	}
	if err := d.storageLayoutPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.hostedConfigPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.telemetryEnforcementPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.createHomeFilesPrecheck(ctx, agent, false); err != nil {
		return nil, err
	}
	if err := d.gateGitHubTokenInstallationOnly(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.limitCeilingsBrokerPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.resourceCeilingBrokerPrecheck(ctx, agent); err != nil {
		return nil, err
	}
	if err := d.scmSkillProviderPrecheck(ctx, agent); err != nil {
		return nil, err
	}

	req, err := d.buildCreateRequestFor(ctx, agent, "DispatchFinalizeEnv", failOnSecretResolutionError)
	if err != nil {
		return nil, err
	}
	// See DispatchAgentCreate's identical defer (gated on issued, below):
	// once beginRun has issued a credential, every error return revokes
	// it, including ErrEnvStillMissing below, which is a real
	// error return on this path (unlike DispatchAgentCreateWithGather's
	// non-error needs-still-missing case).
	issued := false
	defer func() {
		// A caller that keeps the agent on an unknown outcome keeps the
		// credential too: the broker may still be starting the agent with
		// it (ptone/scion#4817; keepCredentialOnDispatchError).
		if err != nil && issued && !keepCredentialOnDispatchError(ctx, err) {
			revokeAgentCredentialsBestEffort(ctx, d.store, agent.ID, agentCredentialRevokeReasonCreateFailed)
		}
	}()
	req.GatherEnv = true

	// finalize_env is the pass that creates the agent after a gather, so it
	// mints the run ID the new entry carries.
	runID, _, token, recorded, err := d.beginRun(ctx, agent, req.tokenGrant)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errStartRunNotBegun, err)
	}
	req.RunID = runID
	req.AgentToken = token
	issued = token != ""

	if req.ResolvedEnv == nil {
		req.ResolvedEnv = map[string]string{}
	}
	installationOnly := usesInstallationGitHubToken(agent)
	for k, v := range env {
		if installationOnly && isBlockedInstallationGitHubEnvKey(k) {
			continue
		}
		req.ResolvedEnv[k] = v
		classifyEnv(&req.EnvClassifications, k, api.EnvKindPlain)
	}
	// The caller's env may carry a GITHUB_TOKEN: decide the token remote
	// again on the merged env.
	d.restrictCreateRequestTokenRemote(req)
	if answerTZ {
		tz, tzErr := d.resolveAgentTZ(ctx, agent, true)
		if tzErr != nil {
			return nil, d.finalizeEnvTZError(ctx, agent, tzErr)
		}
		setResolvedAgentTZ(req.ResolvedEnv, &req.EnvClassifications, tz)
	}

	send := func(ctx context.Context, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		resp, envReqs, err := d.sendCreateWithGather(ctx, agent, endpoint, req)
		if isHashMismatchError(err) {
			if repairErr := d.repairHashMismatch(ctx, agent, err); repairErr == nil {
				resp, envReqs, err = d.sendCreateWithGather(ctx, agent, endpoint, req)
			}
		}
		return resp, envReqs, err
	}
	resp, envReqs, launch, err := d.dispatchLaunching(ctx, agent, endpoint, req, true, send)
	if errors.Is(err, ErrLifecycleDeferred) {
		return d.deferredFinalizeEnv(ctx, agent, env)
	}
	if err != nil {
		return nil, err
	}
	if launch != nil {
		d.applyAcceptedLaunchResponse(ctx, agent, resp)
		return &CreateDispatchResult{Launch: launch}, nil
	}

	tzNeeded := takeTZGatherNeed(envReqs) && !answerTZ
	if envReqs != nil && (len(envReqs.Needs) > 0 || tzNeeded) {
		// Second pass: try to satisfy remaining needs with as_needed entries,
		// mirroring the pattern in DispatchAgentCreateWithGather.
		var asNeededEnv map[string]string
		if len(envReqs.Needs) > 0 {
			var asErr error
			asNeededEnv, asErr = d.resolveAsNeededForKeys(ctx, agent, envReqs.Needs, envReqs.Alternatives)
			if asErr != nil {
				return nil, d.wrapAsNeededEnvReadError(ctx, "DispatchFinalizeEnv", agent, asErr)
			}
		}
		if len(asNeededEnv) > 0 || tzNeeded {
			for k, v := range asNeededEnv {
				req.ResolvedEnv[k] = v
			}
			// as_needed env comes from storage — classify as secret-fetchable.
			classifyEnvKeys(&req.EnvClassifications, asNeededEnv, api.EnvKindSecretFetchable)
			d.restrictCreateRequestTokenRemote(req)
			if tzNeeded {
				tz, tzErr := d.resolveAgentTZ(ctx, agent, true)
				if tzErr != nil {
					return nil, d.finalizeEnvTZError(ctx, agent, tzErr)
				}
				setResolvedAgentTZ(req.ResolvedEnv, &req.EnvClassifications, tz)
			}
			// A fresh RequestID for the replay: reusing the first send's ID
			// would let the broker's attempt cache replay the stored 202
			// instead of processing the newly resolved env (and, for an
			// async launch, the new launch ID).
			req.RequestID = api.NewUUID()
			resp2, envReqs2, launch2, err2 := d.dispatchLaunching(ctx, agent, endpoint, req, true, func(ctx context.Context, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
				return d.sendCreateWithGather(ctx, agent, endpoint, req)
			})
			if err2 != nil {
				return nil, err2
			}
			takeTZGatherNeed(envReqs2)
			if envReqs2 != nil && len(envReqs2.Needs) > 0 {
				return nil, &ErrEnvStillMissing{Requirements: envReqs2}
			}
			if launch2 != nil {
				d.applyAcceptedLaunchResponse(ctx, agent, resp2)
				mergeAgentGatheredAsNeededKeys(agent, buildGatheredEnvKeys(asNeededEnv, envReqs.Alternatives))
				return &CreateDispatchResult{Launch: launch2}, nil
			}
			if resp2 != nil {
				d.applyBrokerResponse(ctx, agent, resp2)
				d.settleLandedRun(ctx, agent, runID, recorded, resp2)
			}
			mergeAgentGatheredAsNeededKeys(agent, buildGatheredEnvKeys(asNeededEnv, envReqs.Alternatives))
			return nil, nil
		}
		return nil, &ErrEnvStillMissing{Requirements: envReqs}
	}

	if resp != nil {
		d.applyBrokerResponse(ctx, agent, resp)
		d.settleLandedRun(ctx, agent, runID, recorded, resp)
	}
	return nil, nil
}

// deferredFinalizeEnv handles a cross-node finalize_env via durable dispatch.
// The owner's result carries Launch when its send was accepted for
// asynchronous launch.
func (d *HTTPAgentDispatcher) deferredFinalizeEnv(ctx context.Context, agent *store.Agent, env map[string]string) (*CreateDispatchResult, error) {
	result, err := d.deferredDataOpResult(ctx, agent, "finalize_env", &FinalizeEnvDispatchArgs{
		Env:       env,
		HomeFiles: createHomeFilesFromContext(ctx),
	})
	if err != nil {
		return nil, err
	}
	if result.Result == "" {
		return nil, nil
	}
	var fr FinalizeEnvResult
	if err := json.Unmarshal([]byte(result.Result), &fr); err != nil {
		return nil, fmt.Errorf("unmarshal finalize_env result: %w", err)
	}
	addDispatchWarnings(ctx, fr.Warnings...) // the owner's (ptone/scion#3456)
	mergeAgentGatheredAsNeededKeys(agent, fr.GatheredAsNeededKeys)
	if fr.Launch != nil {
		return &CreateDispatchResult{Launch: fr.Launch}, nil
	}
	agent.ContainerStatus = fr.ContainerStatus
	if fr.Phase != "" {
		agent.Phase = fr.Phase
	}
	if fr.Activity != "" {
		agent.Activity = fr.Activity
	}
	if fr.RuntimeState != "" {
		agent.RuntimeState = fr.RuntimeState
	}
	return nil, nil
}

// envScopePrecedence is the single, authoritative statement of the order in
// which Hub env var STORAGE scopes are applied, LOWEST PRECEDENCE FIRST:
//
//	runtime_broker  <  hub  <  project  <  user
//
// The slice below is written LOWEST FIRST, so read the sequence rather than a
// word: runtime_broker, then hub, then project, then user. runtime_broker is
// therefore the WEAKEST of the four in precedence and the FIRST element in the
// slice; user is the strongest and the last element. Saying "runtime_broker is
// last" is true of precedence and false of the literal, which is why the
// sequence is spelled out instead.
//
// It was the strongest until this changed, and
// that was an accident of the order four near-identical blocks happened to
// appear in — not a decision. Broker-scoped env is the most infrastructural and
// least specific of the four, so it is the weakest default rather than an
// override nobody can escape. The scope may be removed entirely in a future
// release; bottom-ranking it is a step in that direction.
//
// THIS IS ONLY THE STORAGE-SCOPE LADDER. It is not the whole settings
// precedence chain — templates, harness overrides, profiles and project
// annotations all sit between these scopes and the final agent config, and they
// are resolved elsewhere. See the settings-precedence reference doc for the
// full stack; do not read the four names above as a complete ordering.
//
// Where explicit agent config sits, precisely, because the relation is NOT a
// plain inequality: buildCreateRequest seeds ResolvedEnv from
// AppliedConfig.Env, then storage fills only the keys config left ABSENT or set
// to the EMPTY STRING. So a non-empty config value outranks all four scopes,
// while an empty one is a passthrough marker that deliberately yields to
// storage.
//
// Every consumer derives its order from this list: the resolver
// (resolveEnvFromStorage), the TZ chain's storage rung (resolveStorageTZ), the
// startup shadow warning
// (WarnOutrankedBrokerEnvKeys), and the env-gather provenance reporter
// (Server.buildEnvGatherResponse in handlers_agents_core.go, through
// envScopeFilters). Changing the order here is the only edit required, and it
// is a user-visible behaviour change for any deployment that defines the same
// key in two scopes.
//
// The env-gather reporter can also answer "config" (a non-empty explicit
// agent config value, which outranks every scope here) and "secret"; those
// are labels for sources outside this ladder, not further storage scopes.
var envScopePrecedence = []string{
	store.ScopeRuntimeBroker,
	store.ScopeHub,
	store.ScopeProject,
	store.ScopeUser,
}

// envScopeID returns the ID the given scope is keyed by for this agent, or ""
// if the scope does not apply (e.g. an agent with no project). The hub scope is
// keyed by the hub's own instance ID, not by anything on the agent, so it
// is returned even for a nil agent; every other scope is "" then.
func envScopeID(scope string, agent *store.Agent, hubID string) string {
	if scope == store.ScopeHub {
		return hubID
	}
	if agent == nil {
		return ""
	}
	switch scope {
	case store.ScopeProject:
		return agent.ProjectID
	case store.ScopeUser:
		return agent.OwnerID
	case store.ScopeRuntimeBroker:
		return agent.RuntimeBrokerID
	default:
		return ""
	}
}

// envScopesInPrecedenceOrder returns the env var storage queries that apply to
// this agent, lowest precedence first, so a caller can simply run them in order
// and let later scopes overwrite earlier ones.
//
// Scopes whose scope ID is empty for this agent are omitted, with the exception
// of the hub scope: it is always queried, because an empty ScopeID means "no
// scope-ID filter" to the store and the hub scope has always been queried
// unconditionally.
func (d *HTTPAgentDispatcher) envScopesInPrecedenceOrder(agent *store.Agent) []store.EnvVarFilter {
	if agent == nil {
		return nil
	}
	if d.debug {
		for _, scope := range envScopePrecedence {
			if scope != store.ScopeHub && envScopeID(scope, agent, d.hubID) == "" {
				d.log.Debug("env scope does not apply to agent (empty scope ID)", "scope", scope, "agent_id", agent.ID)
			}
		}
	}
	return envScopeFilters(agent, d.hubID)
}

// envScopeFilters is envScopesInPrecedenceOrder for a caller that holds the
// hub ID but not the dispatcher: the env var storage queries that apply to
// agent, lowest precedence first, with the same omission rule. The
// env-gather provenance reporter (Server.buildEnvGatherResponse) walks it so
// its scope order cannot drift from the resolver's.
func envScopeFilters(agent *store.Agent, hubID string) []store.EnvVarFilter {
	if agent == nil {
		return nil
	}
	filters := make([]store.EnvVarFilter, 0, len(envScopePrecedence))
	for _, scope := range envScopePrecedence {
		scopeID := envScopeID(scope, agent, hubID)
		if scopeID == "" && scope != store.ScopeHub {
			continue
		}
		filters = append(filters, store.EnvVarFilter{Scope: scope, ScopeID: scopeID})
	}
	return filters
}

// envScopeSourceLabel maps a storage scope to the source name reported to the
// CLI. The labels are the user-facing names, which are not identical to the
// scope constants: store.ScopeRuntimeBroker is reported as "broker".
func envScopeSourceLabel(scope string) string {
	switch scope {
	case store.ScopeHub:
		return "hub"
	case store.ScopeProject:
		return "project"
	case store.ScopeUser:
		return "user"
	case store.ScopeRuntimeBroker:
		return "broker"
	default:
		return scope
	}
}

// envScopesOutranking returns the scopes in order that beat the given scope,
// i.e. those appearing after it. Returns nil if scope is not in order at all,
// and an empty slice if nothing outranks it.
//
// This is derived from the ordering list rather than hard-coded so that moving
// an entry in envScopePrecedence changes who outranks whom for every consumer
// at once — the same property that keeps the resolver and the provenance
// reporters (`scion hub env list` and env-gather) from drifting apart.
func envScopesOutranking(order []string, scope string) []string {
	at := slices.Index(order, scope)
	if at < 0 {
		return nil
	}
	return slices.Clone(order[at+1:])
}

// envScopeCollision is one env var key that is defined at some scope and also
// at a scope that outranks it, so the lower scope's value is shadowed.
type envScopeCollision struct {
	// Key is the env var key defined in both places.
	Key string
	// ScopeIDs are the IDs, within the outranked scope, that define Key —
	// for the runtime_broker scope these are broker IDs. Sorted.
	ScopeIDs []string
	// OutrankedBy names the scopes that outrank the outranked scope and also
	// define Key, lowest precedence first.
	OutrankedBy []string
}

// envScopeCollisions reports the keys defined at scope `target` that are also
// defined at some scope outranking `target` under `order`, so that the value
// set at `target` never reaches an agent that the higher scope also applies to.
//
// `order` is a parameter rather than a read of envScopePrecedence so that this
// can be exercised against a ladder other than the one currently compiled in —
// which is the only way to test the warning while the ordering change it exists
// to announce has not landed yet.
//
// It deliberately OVER-reports: it matches on key alone and does not compare
// values or check that the two scope IDs share any agent. A broker-scoped key
// shadowed only by a user who never runs an agent on that broker is still
// listed. For a warning about a silent, unmigratable behaviour flip, a false
// positive costs a line of boot log and a false negative costs an operator
// their pinned value.
func envScopeCollisions(order []string, target string, vars []store.EnvVar) []envScopeCollision {
	higher := envScopesOutranking(order, target)
	if len(higher) == 0 {
		return nil
	}
	// key -> scope IDs at the target scope, and key -> outranking scopes.
	targetIDs := make(map[string]map[string]bool)
	shadowedBy := make(map[string]map[string]bool)
	for _, v := range vars {
		switch {
		case v.Scope == target:
			if targetIDs[v.Key] == nil {
				targetIDs[v.Key] = make(map[string]bool)
			}
			targetIDs[v.Key][v.ScopeID] = true
		case slices.Contains(higher, v.Scope):
			if shadowedBy[v.Key] == nil {
				shadowedBy[v.Key] = make(map[string]bool)
			}
			shadowedBy[v.Key][v.Scope] = true
		}
	}

	collisions := make([]envScopeCollision, 0, len(targetIDs))
	for key, ids := range targetIDs {
		scopes := shadowedBy[key]
		if len(scopes) == 0 {
			continue
		}
		// Report outranking scopes in precedence order, not alphabetically, so
		// the log reads in the same direction as the ladder.
		outrankedBy := make([]string, 0, len(scopes))
		for _, scope := range higher {
			if scopes[scope] {
				outrankedBy = append(outrankedBy, scope)
			}
		}
		scopeIDs := slices.Sorted(maps.Keys(ids))
		collisions = append(collisions, envScopeCollision{Key: key, ScopeIDs: scopeIDs, OutrankedBy: outrankedBy})
	}
	slices.SortFunc(collisions, func(a, b envScopeCollision) int {
		return strings.Compare(a.Key, b.Key)
	})
	return collisions
}

// WarnOutrankedBrokerEnvKeys logs, once at hub startup, every env var key that
// is set at runtime_broker scope and also at a scope that outranks
// runtime_broker — that is, every key whose broker-scoped value is silently not
// the one agents receive.
//
// It exists because moving runtime_broker down the ladder (design §3.4 variant
// 4-B) is a behaviour change with no migration available: the hub cannot tell a
// value a broker operator pinned deliberately from one set by accident, so it
// cannot fix them and must not try. Naming the affected keys at boot is the
// only warning that can be offered, and it is one query per scope.
//
// Whether it does anything at all is decided by envScopePrecedence and nothing
// else. UNDER THE LADDER THAT SHIPPED IN PHASE 10b, runtime_broker is the
// weakest scope, so hub, project and user all outrank it, envScopesOutranking
// returns those three, and THIS CHECK IS LIVE: it issues one query per
// outranking scope and warns on every shadowed key. Do not read the call site
// added at boot as a no-op.
//
// It goes inert only if runtime_broker is moved back to the top of that list,
// at which point envScopesOutranking returns empty and this returns before
// issuing a single query. The warning and the change it warns about are driven
// by the same one line, in both directions.
func (d *HTTPAgentDispatcher) WarnOutrankedBrokerEnvKeys(ctx context.Context) error {
	higher := envScopesOutranking(envScopePrecedence, store.ScopeRuntimeBroker)
	if len(higher) == 0 {
		return nil
	}

	// One query per scope. An empty ScopeID is "no scope-ID filter" to the
	// store, so each of these returns the scope's vars across every ID
	// (entadapter/secret_store.go: the ScopeID predicate is only applied when
	// the field is non-empty).
	var vars []store.EnvVar
	for _, scope := range append([]string{store.ScopeRuntimeBroker}, higher...) {
		got, err := d.store.ListEnvVars(ctx, store.EnvVarFilter{Scope: scope})
		if err != nil {
			return fmt.Errorf("listing %s-scoped env vars: %w", scope, err)
		}
		vars = append(vars, got...)
	}

	collisions := envScopeCollisions(envScopePrecedence, store.ScopeRuntimeBroker, vars)
	if len(collisions) == 0 {
		return nil
	}

	d.log.Warn("runtime_broker env vars are overridden by higher-precedence scopes; agents receive the higher scope's value",
		"key_count", len(collisions),
		"precedence_lowest_first", strings.Join(envScopePrecedence, " < "))
	for _, c := range collisions {
		d.log.Warn("broker-scoped env var is shadowed",
			"key", c.Key,
			"broker_ids", c.ScopeIDs,
			"outranked_by", c.OutrankedBy)
	}
	return nil
}

// resolveEnvFromStorage queries Hub env var storage for every scope that
// applies to the agent and returns a merged map, plus a companion map
// recording which of those keys came from a storage entry with Secret==false
// ("plain"). A key absent from the plain map (or present with false) is not
// known plain and must not be treated as one by a caller deciding what to
// persist. Scopes are applied lowest precedence first; the order itself is
// stated in exactly one place, envScopePrecedence above.
//
// The caller then overlays explicit agent config env on top of the result, so
// agent config outranks every storage scope (see buildCreateRequest).
//
// A store read error, for a scope or for the progeny list, is returned (with
// nil maps) as an *envStorageReadError whose text is a fixed reason plus the
// scope kind, never the backend error, a key or a value; the caller decides
// whether it fails the dispatch (see secretResolutionPolicy).
// Absence is not an error: zero rows, a scope that does not apply or has an
// empty scope ID (envScopesInPrecedenceOrder leaves it out), or an agent
// without ancestry resolves to empty maps.
//
// The owner's user-scope rows not shared with progeny, plain or flagged
// secret, are held to the owner material chain rule
// (authz_owner_material_chain.go): they are skipped when the agent's
// recorded chain does not end at their owner.
func (d *HTTPAgentDispatcher) resolveEnvFromStorage(ctx context.Context, agent *store.Agent) (map[string]string, map[string]bool, error) {
	result, plain, _, err := d.resolveEnvFromStorageWithSource(ctx, agent)
	return result, plain, err
}

// envSourceProgeny is the source resolveEnvFromStorageWithSource records for
// a key filled from an ancestor's progeny-shared user-scope setting.
const envSourceProgeny = "progeny"

// envStorageReadError is a failed env settings storage read in
// resolveEnvFromStorageWithSource, selectDeliveryEnvWith, or
// resolveAsNeededForKeys. Error() is a fixed reason plus the scope kind
// ("user", "project", "hub", "runtime_broker" or "progeny"), so it is safe
// in a log line or a wrapped error message: the backend error, which could
// carry scope IDs or values, is reachable only through Unwrap (errors.Is/As),
// never printed.
type envStorageReadError struct {
	Scope string
	Err   error
}

func (e *envStorageReadError) Error() string {
	return "stored env settings could not be read (" + e.Scope + " scope)"
}

func (e *envStorageReadError) Unwrap() error { return e.Err }

// envReadScope returns the scope kind of the *envStorageReadError in err's
// chain, for a log attribute that carries no backend detail.
func envReadScope(err error) string {
	var e *envStorageReadError
	if errors.As(err, &e) {
		return e.Scope
	}
	return "unknown"
}

// isEnvStorageReadError reports whether err is or wraps an *envStorageReadError.
func isEnvStorageReadError(err error) bool {
	var e *envStorageReadError
	return errors.As(err, &e)
}

// wrapAsNeededEnvReadError wraps an *envStorageReadError from
// resolveAsNeededForKeys in a *secretResolutionError so create and
// finalize-env handlers answer 503 unavailable with the fixed env-settings
// message, and logs the failed scope kind without backend detail. Other
// errors (such as secret.ErrResolveDecrypt) are returned unchanged.
func (d *HTTPAgentDispatcher) wrapAsNeededEnvReadError(ctx context.Context, callerName string, agent *store.Agent, err error) error {
	if !isEnvStorageReadError(err) {
		return err
	}
	d.log.WarnContext(ctx, callerName+": failed to read stored env settings; agent not created",
		"agent_id", agent.ID, "scope", envReadScope(err))
	return &secretResolutionError{Verb: "created", Source: resolutionSourceEnvSettings, Err: err}
}

// resolveEnvFromStorageWithSource is resolveEnvFromStorage that also returns,
// for each key, the scope of the setting that supplied its value
// (envSourceProgeny for a progeny-shared setting).
func (d *HTTPAgentDispatcher) resolveEnvFromStorageWithSource(ctx context.Context, agent *store.Agent) (map[string]string, map[string]bool, map[string]string, error) {
	result := make(map[string]string)
	plain := make(map[string]bool)
	source := make(map[string]string)
	if agent == nil {
		return result, plain, source, nil
	}

	// The owner material chain rule for the owner's rows not shared with
	// progeny (authz_owner_material_chain.go).
	gate := d.newOwnerMaterialGate(agent)
	defer gate.flush(ctx, ownerMaterialSiteEnvStorage)
	for _, filter := range d.envScopesForDispatch(ctx, agent) {
		vars, err := d.store.ListEnvVars(ctx, filter)
		if err != nil {
			return nil, nil, nil, &envStorageReadError{Scope: filter.Scope, Err: err}
		}
		if d.debug {
			keys := make([]string, 0, len(vars))
			for _, v := range vars {
				keys = append(keys, v.Key)
			}
			d.log.Debug("resolveEnvFromStorage: scope", "scope", filter.Scope, "scope_id", filter.ScopeID, "count", len(vars), "keys", keys)
		}
		for _, v := range vars {
			if v.InjectionMode == store.InjectionModeAsNeeded {
				continue
			}
			// Defense in depth for rows that predate the create/patch
			// reserved-target check, or that reached the store through some
			// other path: never let a stored env var decide a scion
			// control-plane env var's value.
			if secret.IsReservedEnvTarget(v.Key) {
				continue
			}
			if !gate.allowEnvRow(ctx, filter, v) {
				continue
			}
			result[v.Key] = v.Value
			plain[v.Key] = !v.Secret
			source[v.Key] = filter.Scope
		}
	}

	// Progeny env var resolution: when the agent has ancestry, include
	// user-scoped env vars marked allowProgeny (with injectionMode=always)
	// whose creator is in the ancestry chain. These are added at user-scope
	// precedence — project/broker env vars with the same key will already
	// have overridden them.
	if agent != nil && len(agent.Ancestry) > 1 && !isShellAgent(agent) {
		progenyVars, err := d.store.ListProgenyEnvVars(ctx, agent.Ancestry)
		if err != nil {
			return nil, nil, nil, &envStorageReadError{Scope: envSourceProgeny, Err: err}
		}
		for _, v := range progenyVars {
			if secret.IsReservedEnvTarget(v.Key) {
				continue
			}
			if _, exists := result[v.Key]; exists {
				continue // higher-precedence scope already set this key
			}
			result[v.Key] = v.Value
			plain[v.Key] = !v.Secret
			source[v.Key] = envSourceProgeny
		}
	}

	return result, plain, source, nil
}

// resolveAsNeededForKeys resolves as_needed env vars and environment-type
// secrets whose key/target matches one of the requested keys. It returns a
// map suitable for passing to DispatchFinalizeEnv.
//
// This is the second pass of the two-pass env-gather resolution: the first
// pass (resolveEnvFromStorage + resolveSecrets) skips as_needed entries, then
// the broker reports which keys are still needed, and this function checks
// whether any of those keys can be satisfied by as_needed entries.
//
// Known limitation: file-type as_needed secrets are not handled here because
// DispatchFinalizeEnv only accepts a string key=value map. File-type secrets
// that need on-demand injection would require a different mechanism.
func (d *HTTPAgentDispatcher) resolveAsNeededForKeys(
	ctx context.Context,
	agent *store.Agent,
	keys []string,
	alternatives map[string][]string,
) (map[string]string, error) {
	result := make(map[string]string)
	keySet := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		keySet[k] = struct{}{}
	}

	// Expand keySet with alternatives and build a reverse map so that when
	// a stored var is keyed by an alternative name, we store its value under
	// the canonical key (which is what the broker expects).
	var altToCanonical map[string]string
	resultIsCanonical := make(map[string]bool)
	resultScopeIdx := make(map[string]int)
	if len(alternatives) > 0 {
		altToCanonical = make(map[string]string)
		for canonical, alts := range alternatives {
			for _, alt := range alts {
				keySet[alt] = struct{}{}
				altToCanonical[alt] = canonical
			}
		}
	}

	// TZ is never an as_needed key: only the agent TZ resolver supplies it.
	delete(keySet, agentTZEnvKey)
	// When the agent requires installation-only GitHub tokens, never satisfy
	// as_needed requests for GITHUB_TOKEN or GH_* aliases from stored PATs.
	if usesInstallationGitHubToken(agent) {
		for k := range keySet {
			if isBlockedInstallationGitHubEnvKey(k) {
				delete(keySet, k)
			}
		}
	}

	// The start-time user-scope checks: both passes below apply them to the
	// owner's rows (startSecretResolveOpts).
	// One evaluation of the test-admin scope restriction, for both the
	// start-time checks' keep decision and the restriction itself.
	ta := d.testAdminScopesFor(ctx, agent)
	resolveOpts, gate := d.startSecretResolveOpts(ctx, agent, &ta)
	defer gate.flush(ctx, ownerMaterialSiteAsNeeded)

	// 1. Check env_vars table (all scopes, in precedence order so last-wins).
	for _, filter := range d.envScopesForDispatch(ctx, agent) {
		vars, err := d.store.ListEnvVars(ctx, filter)
		if err != nil {
			return nil, &envStorageReadError{Scope: filter.Scope, Err: err}
		}
		for _, v := range vars {
			if v.InjectionMode != store.InjectionModeAsNeeded {
				continue
			}
			// Defense in depth, matching resolveSecrets: never satisfy an
			// as-needed request for a scion control-plane env var from a
			// stored plain env var either.
			if secret.IsReservedEnvTarget(v.Key) {
				continue
			}
			if _, needed := keySet[v.Key]; needed {
				if !gate.allowEnvRow(ctx, filter, v) {
					continue
				}
				canonical, isAlt := altToCanonical[v.Key]
				resultKey := v.Key
				if isAlt {
					resultKey = canonical
				}
				// The key a value is stored under counts too: an
				// alternative name must not satisfy a reserved canonical
				// key (the send seal removes it as well).
				if secret.IsReservedEnvTarget(resultKey) {
					continue
				}
				currentScopeIdx := slices.Index(envScopePrecedence, filter.Scope)
				isCanonical := !isAlt
				storedScopeIdx, alreadySet := resultScopeIdx[resultKey]
				if !alreadySet || currentScopeIdx > storedScopeIdx {
					result[resultKey] = v.Value
					resultIsCanonical[resultKey] = isCanonical
					resultScopeIdx[resultKey] = currentScopeIdx
				} else if currentScopeIdx == storedScopeIdx {
					if isCanonical && !resultIsCanonical[resultKey] {
						result[resultKey] = v.Value
						resultIsCanonical[resultKey] = true
					}
				}
			}
		}
	}

	// 2. Check secrets (all scopes via backend.Resolve; shell agents are
	// restricted to the owning user's user-scope secrets only).
	// Only environment-type secrets can be mapped to env key=value pairs.
	if d.secretBackend != nil && agent != nil && (!isShellAgent(agent) || agent.OwnerID != "") {
		projectID, brokerID := agent.ProjectID, agent.RuntimeBrokerID
		if isShellAgent(agent) {
			projectID, brokerID = "", ""
		} else if resolveOpts == nil && d.agentSecretsEnabled() && agent != nil && agent.ID != "" {
			resolveOpts = &secret.ResolveOpts{AgentID: agent.ID}
		}
		resolved, err := d.secretBackend.Resolve(
			ctx, agent.OwnerID, projectID, brokerID, resolveOpts)
		if err == nil {
			resolved = filterShellUserSecrets(agent, resolved)
			resolved = d.applyTestAdminSecretScopes(ctx, agent, resolved, ta.restricted, ta.allowed, ta.root)
		}
		if errors.Is(err, secret.ErrResolveDecrypt) {
			// A stored secret could not be decrypted: never answer the
			// broker's needs as if it were missing (ptone/scion#1530 §5).
			return nil, err
		}
		if err != nil {
			if d.debug {
				d.log.Warn("resolveAsNeededForKeys: failed to resolve secrets", "error", err)
			}
		} else {
			// Iterate in reverse: resolved is ordered lowest-precedence first
			// (runtime_broker < hub < project < user < agent), so walking backwards
			// lets higher-precedence secrets win.
			for i := len(resolved) - 1; i >= 0; i-- {
				sv := resolved[i]
				if sv.InjectionMode != store.InjectionModeAsNeeded {
					continue
				}
				// Only environment-type deliverable secrets map to env vars.
				if !secret.DeliverableType(sv.SecretType) || (sv.SecretType != store.SecretTypeEnvironment && sv.SecretType != "") {
					continue
				}
				target := sv.Target
				if target == "" {
					target = sv.Name
				}
				// Defense in depth, matching resolveSecrets: never satisfy an
				// as-needed request for a scion control-plane env var from a
				// stored secret.
				if secret.IsReservedEnvTarget(target) {
					continue
				}
				if _, needed := keySet[target]; needed {
					// Store under the canonical key if this was an alternative match
					resultKey := target
					if canonical, isAlt := altToCanonical[target]; isAlt {
						if _, already := result[canonical]; already {
							continue // canonical key already matched; don't overwrite
						}
						resultKey = canonical
					}
					// As for env vars: never under a reserved canonical key.
					if secret.IsReservedEnvTarget(resultKey) {
						continue
					}
					if _, alreadySet := result[resultKey]; !alreadySet {
						result[resultKey] = sv.Value
					}
				}
			}
		}
	}

	if d.debug && len(result) > 0 {
		resolvedKeys := make([]string, 0, len(result))
		for k := range result {
			resolvedKeys = append(resolvedKeys, k)
		}
		d.log.Debug("resolveAsNeededForKeys: resolved as_needed entries",
			"count", len(result), "keys", resolvedKeys)
	}

	delete(result, agentTZEnvKey)
	if usesInstallationGitHubToken(agent) {
		for k := range result {
			if isBlockedInstallationGitHubEnvKey(k) {
				delete(result, k)
			}
		}
	}
	return result, nil
}

// setStartEnvToken adds the Hub auth token beginRun issued to a start's
// env. It does nothing for an empty token.
func setStartEnvToken(env map[string]string, classifications *map[string]api.EnvKind, token string) {
	if token == "" {
		return
	}
	env["SCION_AUTH_TOKEN"] = token
	// Bootstrap: NOT in argv. Diverted to ~/.scion/scion-token by
	// pkg/agent/run.go:761-777; read by pkg/hubsync/sync.go:1329.
	classifyEnv(classifications, "SCION_AUTH_TOKEN", api.EnvKindSecretBootstrap)
}

// startEnvResult bundles everything buildStartEnv assembles. DispatchAgentStart
// and DispatchAgentRestart both consume all of it: env, classifications and
// secrets for the broker call, projectInfo for projectPath/projectSlug/
// sharedDirs/sharedWorkspace, and workspace for the workspace extras.
type startEnvResult struct {
	env                  map[string]string
	classifications      map[string]api.EnvKind
	secrets              []ResolvedSecret
	inlineConfig         *api.ScionConfig
	storageEnvCount      int
	projectInfo          projectDispatchInfo
	workspace            WorkspaceDispatchSpec
	gitSSH               *api.ProvisionGitSSH
	githubInstallationID int64
	// tokenGrant is the authorized Hub auth token for this start, not yet
	// signed; nil when no generator is configured. A denial never reaches
	// this struct: buildStartEnv returns the error instead. The caller
	// signs it for the run with beginRun and adds it to env
	// (setStartEnvToken); DispatchAgentStart's revoke-on-failure defer
	// arms only once that issued a credential.
	tokenGrant *AgentTokenGrant
	// experiments is the dispatch experiment set read for this start; the
	// caller sends it to the broker so both see the same set.
	experiments []string
	// skippedSecrets are the secrets the secret store could not return
	// (selectDeliverySecrets); the start goes on without them.
	// skippedSecretWarning is their warning for this request's audience
	// (formatSkippedSecretWarning), "" when none was skipped. purpose is
	// the selection purpose the WARN line names. The caller reports them
	// with reportSkippedSecrets once it has sent the start.
	skippedSecrets        []skippedSecret
	skippedSecretWarning  string
	purpose               MaterialPurpose
	sel                   *deliverySelector
	credNames             credentialEnvNames
	availableAsNeededKeys []string
}

// buildStartEnv assembles the full resolved environment used to start or
// restart an agent on the runtime broker: applied-config env, model/
// thinking-level overrides, Hub-storage env (user/project/hub/broker scopes,
// plus progeny), type-aware secrets (environment-type ones merged into env),
// agent identity and hub-connectivity vars, workspace sharing mode and
// git-ness, GCP identity vars, a fresh Hub auth token, a transport token, and
// any GitHub App lifecycle token.
//
// DispatchAgentStart and DispatchAgentRestart previously each assembled this
// independently; this is the single assembly both now call, so the two
// dispatch paths cannot drift from each other on precedence or on a
// warning's wording.
//
// caller is the log-message prefix ("DispatchAgentStart" or
// "DispatchAgentRestart"). site is the caller's mint site, mintSiteStart or
// mintSiteRestart; it names the site in the mint audit record and gives the
// verb of the secrets-resolution failure (the agent was not <verb>). Any
// other site is an error before any work is done. It returns an error only
// for such a site, when the stored env settings read fails, the secret
// backend returns a resolution error, or the delivery credential an
// associated item needs cannot be minted (a *secretResolutionError; absence
// of stored settings or secrets is not an error, and an item the delivery
// decision refuses is simply not delivered), when the
// agent's project cannot be loaded (both checked before any token is
// minted), or when the agent token is not issued.
func (d *HTTPAgentDispatcher) buildStartEnv(ctx context.Context, agent *store.Agent, caller string, site mintSite) (startEnvResult, error) {
	var startedVerb string
	var purpose MaterialPurpose
	switch site {
	case mintSiteStart:
		startedVerb = "started"
		purpose = PurposeDispatch
	case mintSiteRestart:
		startedVerb = "restarted"
		purpose = PurposeRestart
	default:
		return startEnvResult{}, fmt.Errorf("%s: unsupported mint site %q for a start", caller, site)
	}
	if isShellAgent(agent) && agent.AppliedConfig == nil {
		return startEnvResult{}, fmt.Errorf("%s: execution container has unreadable applied config", caller)
	}
	// Launch material is selected under the delivery credential: every
	// project-, hub- and broker-scope env var and secret is authorized
	// (Decide *.deliver) before it is used, and no secret value is read
	// before the credential is minted and the item admitted
	// (material_delivery.go). The selector is per start, so nothing is
	// cached from an earlier start.
	sel := newDeliverySelector(d.authzService, agent, purpose)
	resolvedEnv := make(map[string]string)
	var envClassifications map[string]api.EnvKind

	// An agent written before ExplicitTimezone existed may still carry TZ in
	// its env records; adopt it as a pin before the env is copied below.
	adoptLegacyTZ(agent.AppliedConfig)

	// An agent without credentials gets the launch material create gives it
	// (noauth_delivery.go). The credential names are read once, here, before
	// any env is assembled; a read error fails the start or restart like a
	// stored env settings read error.
	noAuth := launchesWithoutCredentials(agent)
	var credNames credentialEnvNames
	if noAuth {
		names, err := d.noAuthCredentialEnvNames(ctx, agent)
		if err != nil {
			d.log.WarnContext(ctx, caller+": failed to read harness credential names; agent not "+startedVerb,
				"agent_id", agent.ID, "error", err)
			return startEnvResult{}, &secretResolutionError{Verb: startedVerb, Source: resolutionSourceEnvSettings, Err: err}
		}
		credNames = names
	}

	// Start with agent's applied config env (template/config-level vars).
	if agent.AppliedConfig != nil {
		configEnv := noAuthConfigEnv(agent, credNames)
		for k, v := range configEnv {
			resolvedEnv[k] = v
		}
		classifyEnvKeys(&envClassifications, configEnv, api.EnvKindPlain)
	}

	injectModelEnv(resolvedEnv, agent.AppliedConfig)
	if _, ok := resolvedEnv["SCION_MODEL"]; !ok && agent.EffectiveConfig != nil && agent.EffectiveConfig.Model != "" {
		resolvedEnv["SCION_MODEL"] = agent.EffectiveConfig.Model
	}
	if _, ok := resolvedEnv["SCION_MODEL"]; ok {
		classifyEnv(&envClassifications, "SCION_MODEL", api.EnvKindPlain)
	}
	injectThinkingLevelEnv(resolvedEnv, agent.AppliedConfig)
	if _, ok := resolvedEnv["SCION_THINKING_LEVEL"]; ok {
		classifyEnv(&envClassifications, "SCION_THINKING_LEVEL", api.EnvKindPlain)
	}

	// Merge env vars from Hub storage; storage vars fill in keys not already
	// set (with a non-empty value) by explicit config env vars.
	// Empty-value config entries are passthrough markers — storage values
	// should override them so that hub-stored secrets (API keys, etc.) are
	// available to the agent.
	//
	// A read error (not an absence) fails the start/restart here, like a
	// secret resolution error below: before any token is minted and before
	// anything reaches the broker. Only the fixed message leaves the hub.
	// After a reincarnation's reprovision or move provision, or on a plain
	// start/resume/restart of an agent whose create/reincarnation gather
	// admitted as_needed keys, those names are admitted through the same
	// delivery selector (reprovisionGatheredEnv, ptone/scion#10706).
	gathered := gatheredEnvForStart(ctx, agent)
	collectAvailable := !noAuth && !isShellAgent(agent)
	envFromStorage, envFromStoragePlain, availEnvKeys, err := d.selectDeliveryEnvForStart(ctx, sel, agent, credNames, gathered, collectAvailable)
	if err != nil {
		d.log.WarnContext(ctx, caller+": failed to read stored env settings; agent not "+startedVerb,
			"agent_id", agent.ID, "scope", envReadScope(err))
		return startEnvResult{}, &secretResolutionError{Verb: startedVerb, Source: resolutionSourceEnvSettings, Err: err}
	}
	if len(envFromStorage) > 0 {
		for k, v := range envFromStorage {
			if k == agentTZEnvKey {
				continue // the resolver owns TZ
			}
			if existing, exists := resolvedEnv[k]; !exists || existing == "" {
				resolvedEnv[k] = v
				if envFromStoragePlain[k] {
					classifyEnv(&envClassifications, k, api.EnvKindPlain)
				} else {
					classifyEnv(&envClassifications, k, api.EnvKindSecretFetchable)
				}
			}
		}
	}

	// Resolve type-aware secrets and inject environment-type secrets.
	// A resolution error fails the start/restart here, before the project
	// lookup and before any agent or transport token is minted below, so
	// nothing reaches the broker and there is nothing to revoke. Absence is
	// not an error: an agent with no secrets resolves to an empty list.
	resolvedSecrets, asNeededSecretEnv, availSecretKeys, skippedSecrets, err := d.selectDeliverySecretsForStart(ctx, sel, agent, gathered, collectAvailable)
	if err != nil {
		d.log.WarnContext(ctx, caller+": failed to resolve secrets; agent not "+startedVerb,
			"agent_id", agent.ID, "error", err)
		return startEnvResult{}, &secretResolutionError{Verb: startedVerb, Err: err}
	}
	// An agent without credentials: the selection returned only the git
	// token candidates. One is written into the env as create writes it
	// (over any existing value), and none is sent as a resolved secret.
	var gitToken noAuthGitToken
	if noAuth {
		// Defense in depth: deliverGitHubToken also strips non-installation GitHub tokens downstream.
		if !usesInstallationGitHubToken(agent) {
			gitToken = pickNoAuthGitTokenFrom(resolvedSecrets)
			applyNoAuthGitToken(resolvedEnv, &envClassifications, gitToken)
		}
		resolvedSecrets = nil
	}
	resolvedSecrets = d.dropTZTargetedSecrets(ctx, agent, resolvedSecrets)
	for _, s := range resolvedSecrets {
		if (s.Type == "environment" || s.Type == "") && s.Target != "" {
			if existing, exists := resolvedEnv[s.Target]; !exists || existing == "" {
				resolvedEnv[s.Target] = s.Value
				classifyEnv(&envClassifications, s.Target, api.EnvKindSecretFetchable)
			}
		}
	}
	// The admitted as_needed environment secrets fill only keys still unset.
	for k, v := range asNeededSecretEnv {
		if existing, exists := resolvedEnv[k]; !exists || existing == "" {
			resolvedEnv[k] = v
			classifyEnv(&envClassifications, k, api.EnvKindSecretFetchable)
		}
	}

	// TZ comes only from the agent TZ resolver, read live on every start
	// and restart so a storage or hub-default edit reaches unpinned agents.
	// A storage read error fails the start/restart like a stored env
	// settings read error above; no lower rung stands in.
	tz, err := d.resolveAgentTZ(ctx, agent, false)
	if err != nil {
		d.log.WarnContext(ctx, caller+": failed to read stored TZ settings; agent not "+startedVerb,
			"agent_id", agent.ID, "scope", tzReadScope(err))
		return startEnvResult{}, &secretResolutionError{Verb: startedVerb, Source: resolutionSourceEnvSettings, Err: err}
	}
	setResolvedAgentTZ(resolvedEnv, &envClassifications, tz)

	// Include agent identity and hub connectivity so the container can
	// report status to the Hub. The createAgent path sets these via the
	// request body, but the startAgent/restartAgent path on the broker
	// doesn't — so we inject them here as resolved env vars.
	if agent.ID != "" {
		resolvedEnv["SCION_AGENT_ID"] = agent.ID
		classifyEnv(&envClassifications, "SCION_AGENT_ID", api.EnvKindPlain)
	}
	if agent.ProjectID != "" {
		resolvedEnv["SCION_PROJECT_ID"] = agent.ProjectID
		classifyEnv(&envClassifications, "SCION_PROJECT_ID", api.EnvKindPlain)
	}
	if agent.Slug != "" {
		resolvedEnv["SCION_AGENT_SLUG"] = agent.Slug
		classifyEnv(&envClassifications, "SCION_AGENT_SLUG", api.EnvKindPlain)
	}
	// Include hub endpoint so the broker can inject it into the container.
	// The createAgent path sends this as req.HubEndpoint, but the
	// startAgent/restartAgent path relies on the broker's own config which
	// may be empty for standalone brokers. Including it here ensures the
	// broker always has the endpoint.
	if ep := d.effectiveAgentHubEndpoint(); ep != "" {
		resolvedEnv["SCION_HUB_ENDPOINT"] = ep
		classifyEnv(&envClassifications, "SCION_HUB_ENDPOINT", api.EnvKindPlain)
	}
	// Include hub name so agents can label their Cloud Logging entries with
	// the hub identity, matching the hub-scoped log query filter (labels.hub).
	if hubName := d.currentHubName(); hubName != "" {
		resolvedEnv["SCION_HUB_NAME"] = hubName
		classifyEnv(&envClassifications, "SCION_HUB_NAME", api.EnvKindPlain)
	}

	// Inject canonical workspace sharing mode and git-ness so the broker can
	// surface them in the container env on the start/restart path. The
	// createAgent path carries these via WorkspaceMode in the request body;
	// the startAgent/restartAgent path relies on resolvedEnv injection (this
	// block) following the existing SCION_AGENT_ID / SCION_METADATA_MODE
	// pattern.
	//
	// Resolve once so the switch below uses canonical constants —
	// unrecognized or future wire labels safely fall back to shared-plain
	// behavior.
	//
	// A project lookup error fails the start/restart here, before any agent
	// or transport token is minted below, so there is nothing to revoke.
	projectInfo, err := d.resolveDispatchProjectInfo(ctx, agent)
	if err != nil {
		return startEnvResult{}, err
	}
	if err := d.applyResolvedGitIdentity(ctx, agent, projectInfo.gitIdentity, resolvedEnv, &envClassifications); err != nil {
		return startEnvResult{}, fmt.Errorf("%s: %w", caller, err)
	}
	resolvedMode := store.ResolveWorkspaceSharingMode(projectInfo.workspaceMode)
	if projectInfo.workspaceMode != "" {
		resolvedEnv["SCION_WORKSPACE_MODE"] = string(resolvedMode)
		classifyEnv(&envClassifications, "SCION_WORKSPACE_MODE", api.EnvKindPlain)
	}
	wsSpec := workspaceSpecFor(agent, projectInfo)
	if err := checkDispatchCloneURLs(wsSpec, d.allowedCloneHosts); err != nil {
		return startEnvResult{}, fmt.Errorf("%s: %w", caller, err)
	}
	switch resolvedMode {
	case store.SharingModeClonePerAgent, store.SharingModeWorktreePerAgent:
		resolvedEnv["SCION_WORKSPACE_GIT"] = "true"
		classifyEnv(&envClassifications, "SCION_WORKSPACE_GIT", api.EnvKindPlain)
	case store.SharingModeEmptyPerAgent:
		// Never git: a private, initially empty directory. Kept as an
		// explicit case so it cannot fall into the shared-plain GitClone
		// sniff below (design #2703 §2.3).
	case store.SharingModeSharedPlain:
		// For shared-plain, git-ness is detected from the applied GitClone config.
		// Note: broker-local linked projects where the workspace is already a
		// git repo on disk but has no HTTPS GitClone config cannot be detected
		// as git-backed here. The broker's on-disk util.IsGitRepoDir check in
		// buildStartContext covers this for the create path; on start/restart paths
		// SCION_WORKSPACE_GIT will be absent for such workspaces. This is an
		// acknowledged limitation noted in the design doc.
		if wsSpec.GitClone != nil {
			resolvedEnv["SCION_WORKSPACE_GIT"] = "true"
			classifyEnv(&envClassifications, "SCION_WORKSPACE_GIT", api.EnvKindPlain)
		}
	}

	// Inject GCP identity env vars so the broker can configure the
	// metadata-server sidecar correctly on (re-)start. During the
	// createAgent path this information travels inside CreateAgentConfig,
	// but the startAgent/restartAgent path doesn't carry that struct, so we
	// surface the values through resolvedEnv instead
	// (sealDispatchMetadataEnv). The send wrapper seals the env again
	// right before the request goes to the broker.
	sealDispatchMetadataEnv(ctx, agent, resolvedEnv, &envClassifications)

	// Authorize a fresh agent token for Hub authentication. A denial
	// stops the start or restart before any broker request. The token is
	// signed and recorded with the run (beginRun), then added to the env
	// (setStartEnvToken).
	var tokenGrant *AgentTokenGrant
	if d.tokenGenerator != nil {
		grant, err := authorizeAgentTokenAt(ctx, d.tokenGenerator, d.store, agent, site)
		if err != nil {
			return startEnvResult{}, fmt.Errorf("%s: %w", caller, err)
		}
		tokenGrant = grant
		d.recordDroppedScopeWarnings(ctx, agent, grant)
	}

	// Transport token minting for platform-layer auth (IAP / Cloud Run invoker).
	if d.transportMinter != nil && d.transportAudience != "" {
		tToken, tExpiry, tErr := d.transportMinter.MintIDToken(ctx, d.transportAudience)
		if tErr != nil {
			if d.debug {
				d.log.Warn(caller+": failed to mint transport token", "error", tErr)
			}
		} else if tToken != "" {
			resolvedEnv["SCION_TRANSPORT_TOKEN"] = tToken
			// Bootstrap: IN argv. No diversion exists. Google-signed OIDC, 1h,
			// lifetime NOT boundable (GenerateIdTokenRequest has no Lifetime field).
			classifyEnv(&envClassifications, "SCION_TRANSPORT_TOKEN", api.EnvKindSecretBootstrap)
			resolvedEnv["SCION_TRANSPORT_AUDIENCE"] = d.transportAudience
			classifyEnv(&envClassifications, "SCION_TRANSPORT_AUDIENCE", api.EnvKindPlain)
			resolvedEnv["SCION_TRANSPORT_TOKEN_EXPIRY"] = tExpiry.UTC().Format(time.RFC3339)
			classifyEnv(&envClassifications, "SCION_TRANSPORT_TOKEN_EXPIRY", api.EnvKindPlain)
		}
		// The mode is set even when the mint failed, so the agent knows a
		// proxy guards the hub and can adopt a transport token delivered
		// later by a token refresh or reset-auth.
		if d.transportMode != "" {
			resolvedEnv["SCION_TRANSPORT_MODE"] = d.transportMode
			classifyEnv(&envClassifications, "SCION_TRANSPORT_MODE", api.EnvKindPlain)
		}
	}

	// Seed InlineConfig for both start and restart from AppliedConfig (with
	// stored inline telemetry stripped so telemetry travels only as tiers,
	// ptone/scion#4222) before running credential injectors so injectors can
	// overlay MCP servers without clobbering user-defined entries
	// (ptone/scion#6780).
	var inlineConfig *api.ScionConfig
	if (site == mintSiteStart || site == mintSiteRestart) && agent.AppliedConfig != nil {
		tel := d.dispatchTelemetry(agent, projectInfo.telemetryPolicy)
		inlineConfig = tel.inlineConfig(agent.AppliedConfig.InlineConfig)
	}

	var availableAsNeededKeys []string
	if collectAvailable && (len(availEnvKeys) > 0 || len(availSecretKeys) > 0) {
		seen := make(map[string]struct{}, len(availEnvKeys)+len(availSecretKeys))
		for _, k := range availEnvKeys {
			if usesInstallationGitHubToken(agent) && isBlockedInstallationGitHubEnvKey(k) {
				continue
			}
			seen[k] = struct{}{}
		}
		for _, k := range availSecretKeys {
			if usesInstallationGitHubToken(agent) && isBlockedInstallationGitHubEnvKey(k) {
				continue
			}
			seen[k] = struct{}{}
		}
		if len(seen) > 0 {
			availableAsNeededKeys = make([]string, 0, len(seen))
			for k := range seen {
				availableAsNeededKeys = append(availableAsNeededKeys, k)
			}
			slices.Sort(availableAsNeededKeys)
		}
	}

	injReq := CredentialInjectionRequest{
		Agent:                 agent,
		Operation:             caller,
		ResolvedEnv:           resolvedEnv,
		EnvClassifications:    envClassifications,
		ResolvedSecrets:       resolvedSecrets,
		AvailableAsNeededKeys: availableAsNeededKeys,
		InlineConfig:          inlineConfig,
	}
	injRes := d.runCredentialInjectors(ctx, &injReq)
	resolvedEnv = injReq.ResolvedEnv
	envClassifications = injReq.EnvClassifications
	resolvedSecrets = applyAuthRefreshWriteback(injReq.ResolvedSecrets, d.shouldEnableAuthRefreshWriteback(agent))
	availableAsNeededKeys = injReq.AvailableAsNeededKeys
	inlineConfig = injReq.InlineConfig
	projectToken := gitToken.projectBound()
	// Defense in depth: the noAuth fetch above is already skipped for installation-only agents.
	if usesInstallationGitHubToken(agent) {
		projectToken = ""
	}
	// A personal git token goes only to a recorded remote on the GitHub
	// host (personal_git_token.go).
	d.restrictPersonalTokenRemote(gitTokenDispatch{
		projectID:   agent.ProjectID,
		gitRemote:   projectInfo.gitRemote,
		env:         resolvedEnv,
		secrets:     resolvedSecrets,
		boundTokens: injRes.ProjectBoundTokens(),
		// The project's own token, for an agent without credentials (as
		// create passes it): it is not in secrets.
		projectToken: projectToken,
	}, &wsSpec.GitClone, &wsSpec.SharedWorkspaceClone)
	gitSSH, err := d.resolveDispatchGitSSH(ctx, agent, projectInfo.gitRemote, wsSpec.GitClone, wsSpec.SharedWorkspaceClone)
	if err != nil {
		return startEnvResult{}, err
	}
	if gitSSH != nil {
		if wsSpec.GitClone != nil && isSSHCloneURL(wsSpec.GitClone.URL) {
			wsSpec.GitClone = withoutTokenRemote(wsSpec.GitClone)
		}
		if wsSpec.SharedWorkspaceClone != nil && isSSHCloneURL(wsSpec.SharedWorkspaceClone.URL) {
			wsSpec.SharedWorkspaceClone = withoutTokenRemote(wsSpec.SharedWorkspaceClone)
		}
	}
	// Read once: DispatchAgentStart/Restart send the same set to the broker.
	experiments := d.dispatchExperiments()
	applyAgentExperiments(resolvedEnv, &envClassifications, experiments)
	d.applyConduitPolicy(resolvedEnv, &envClassifications)

	var skippedAudienceCanEditAgent bool
	for _, item := range skippedSecrets {
		if item.Scope == store.ScopeAgent {
			skippedAudienceCanEditAgent = d.skippedSecretAudienceCanEditAgent(ctx, agent)
			break
		}
	}
	return startEnvResult{
		env:                  resolvedEnv,
		classifications:      envClassifications,
		secrets:              resolvedSecrets,
		inlineConfig:         inlineConfig,
		storageEnvCount:      len(envFromStorage),
		projectInfo:          projectInfo,
		workspace:            wsSpec,
		gitSSH:               gitSSH,
		githubInstallationID: githubInstallationIDFromInjection(injRes),
		tokenGrant:           tokenGrant,
		experiments:          experiments,
		// The warning's audience is this request's: the agent's owner
		// sees user-scope names, requesters who can edit the agent see
		// agent-scope names, and everyone else sees counts.
		skippedSecrets: skippedSecrets,
		skippedSecretWarning: formatSkippedSecretWarningFor(
			skippedSecrets,
			startedVerb,
			skippedSecretAudienceIsOwner(ctx, agent),
			skippedAudienceCanEditAgent,
		),
		purpose:               purpose,
		sel:                   sel,
		credNames:             credNames,
		availableAsNeededKeys: availableAsNeededKeys,
	}, nil
}

// brokerSupportsStartEnvGather reports whether agent's runtime broker
// advertises the StartEnvGather capability (ptone/scion#6101, ptone/scion#6109).
func (d *HTTPAgentDispatcher) brokerSupportsStartEnvGather(ctx context.Context, agent *store.Agent) bool {
	if d.store == nil || agent == nil || agent.RuntimeBrokerID == "" {
		return false
	}
	broker, err := d.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil || broker == nil || broker.Capabilities == nil {
		return false
	}
	return broker.Capabilities.StartEnvGather
}

// resolveStartAsNeededPass2 resolves broker-requested as_needed env vars and
// environment-type secrets for start/restart pass 2 through the caller's
// deliverySelector (sel), enforcing full per-item *.deliver authorization,
// ownerMaterialGate, testAdminScopes, reserved-target filtering, and
// installation-only GitHub token blocking (ptone/scion#6101).
//
// Newly resolved values are merged into resolvedEnv (filling absent or empty
// entries as api.EnvKindSecretFetchable). It returns the key-name mapping for
// AppliedConfig.GatheredAsNeededKeys, the count of newly satisfied keys
// (including TZ if resolved), and any fatal error (*secretResolutionError or
// ErrBrokerRequestedBlockedGitHubEnv).
func (d *HTTPAgentDispatcher) resolveStartAsNeededPass2(
	ctx context.Context,
	sel *deliverySelector,
	agent *store.Agent,
	credNames credentialEnvNames,
	startedVerb string,
	envReqs *RemoteEnvRequirementsResponse,
	resolvedEnv map[string]string,
	envClassifications *map[string]api.EnvKind,
) (map[string]string, int, error) {
	if envReqs == nil || len(envReqs.Needs) == 0 {
		return nil, 0, nil
	}

	tzNeeded := takeTZGatherNeed(envReqs)
	resolvedCount := 0
	if tzNeeded {
		if existing, ok := resolvedEnv[agentTZEnvKey]; !ok || existing == "" {
			tz, err := d.resolveAgentTZ(ctx, agent, false)
			if err != nil {
				return nil, 0, &secretResolutionError{Verb: startedVerb, Source: resolutionSourceEnvSettings, Err: err}
			}
			if tz.TZ != "" {
				setResolvedAgentTZ(resolvedEnv, envClassifications, tz)
				resolvedCount++
			}
		}
	}

	remainingNeeds := envReqs.Needs
	if len(remainingNeeds) == 0 {
		return nil, resolvedCount, nil
	}

	filteredNeeds := filterInstallationEnvGatherKeys(agent, remainingNeeds)
	if len(filteredNeeds) == 0 {
		return nil, 0, ErrBrokerRequestedBlockedGitHubEnv
	}

	// Build expanded reprovisionGatheredEnv: start from existing gathered keys
	// and add every broker-requested need plus its accepted alternatives.
	// When installation-only GitHub token mode is enabled, strip any blocked
	// GitHub token key name from both existing and broker-supplied alternatives
	// so a broker cannot retrieve stored PATs under an alternate env var name.
	installationOnly := usesInstallationGitHubToken(agent)
	expandedKeys := make(map[string]string)
	if existing := gatheredEnvForStart(ctx, agent); existing != nil {
		for k, v := range existing.keys {
			if installationOnly && (isBlockedInstallationGitHubEnvKey(k) || isBlockedInstallationGitHubEnvKey(v)) {
				continue
			}
			expandedKeys[k] = v
		}
	}
	needsSet := make(map[string]string, len(filteredNeeds))
	for _, k := range filteredNeeds {
		needsSet[k] = ""
	}
	requestedKeyMap := buildGatheredEnvKeys(needsSet, envReqs.Alternatives)
	for storedKey, canonical := range requestedKeyMap {
		if installationOnly && (isBlockedInstallationGitHubEnvKey(storedKey) || isBlockedInstallationGitHubEnvKey(canonical)) {
			continue
		}
		if cur, taken := expandedKeys[storedKey]; taken && cur == storedKey && canonical != storedKey {
			continue
		}
		expandedKeys[storedKey] = canonical
	}
	expanded := &reprovisionGatheredEnv{keys: expandedKeys}

	envFromStorage, _, _, err := d.selectDeliveryEnvForStart(ctx, sel, agent, credNames, expanded, false)
	if err != nil {
		return nil, 0, &secretResolutionError{Verb: startedVerb, Source: resolutionSourceEnvSettings, Err: err}
	}
	_, asNeededSecretEnv, _, _, err := d.selectDeliverySecretsForStart(ctx, sel, agent, expanded, false)
	if err != nil {
		return nil, 0, &secretResolutionError{Verb: startedVerb, Err: err}
	}

	newlyResolved := make(map[string]string)
	for _, need := range filteredNeeds {
		if existing, ok := resolvedEnv[need]; ok && existing != "" {
			continue
		}
		// Secret backend takes precedence over stored env var for the same
		// canonical key, matching buildStartEnv / create gather precedence.
		if val, ok := asNeededSecretEnv[need]; ok && val != "" {
			resolvedEnv[need] = val
			classifyEnv(envClassifications, need, api.EnvKindSecretFetchable)
			newlyResolved[need] = val
			resolvedCount++
			continue
		}
		if val, ok := envFromStorage[need]; ok && val != "" {
			resolvedEnv[need] = val
			classifyEnv(envClassifications, need, api.EnvKindSecretFetchable)
			newlyResolved[need] = val
			resolvedCount++
		}
	}

	newlyGatheredKeys := buildGatheredEnvKeys(newlyResolved, envReqs.Alternatives)
	if installationOnly && len(newlyGatheredKeys) > 0 {
		for storedKey, canonical := range newlyGatheredKeys {
			if isBlockedInstallationGitHubEnvKey(storedKey) || isBlockedInstallationGitHubEnvKey(canonical) {
				delete(newlyGatheredKeys, storedKey)
			}
		}
	}
	return newlyGatheredKeys, resolvedCount, nil
}

// persistGatheredAsNeededKeys merges newly gathered as_needed key names into
// agent.AppliedConfig.GatheredAsNeededKeys via a targeted read-modify-write.
// Best-effort: version conflicts or transient store errors are logged at debug
// since values are never persisted and the next start will re-gather live.
func (d *HTTPAgentDispatcher) persistGatheredAsNeededKeys(ctx context.Context, agent *store.Agent, keys map[string]string) {
	if d.store == nil || agent == nil || agent.ID == "" || len(keys) == 0 {
		return
	}
	mergeAgentGatheredAsNeededKeys(agent, keys)
	fresh, err := d.store.GetAgent(ctx, agent.ID)
	if err != nil || fresh == nil {
		if d.debug {
			d.log.DebugContext(ctx, "persistGatheredAsNeededKeys: failed to reload agent", "agent_id", agent.ID, "error", err)
		}
		return
	}
	mergeAgentGatheredAsNeededKeys(fresh, keys)
	if err := d.store.UpdateAgent(ctx, fresh); err != nil && d.debug {
		d.log.DebugContext(ctx, "persistGatheredAsNeededKeys: failed to update agent", "agent_id", agent.ID, "error", err)
	}
}

// reportSkippedSecrets reports the secrets a start or restart went without
// (startEnv.skippedSecrets). sendErr is the error of the start or restart
// send (nil for an accepted asynchronous launch, including one whose
// outcome is unknown).
//
//   - The server log gets one WARN line whenever this node sent the
//     request, failed or not: the skip happened either way.
//   - The request's dispatch-warnings collector gets the warning only when
//     the send succeeded, so a failed start never says the agent was
//     started without them.
//   - A send the client deferred to another hub node reports nothing here:
//     the owner node selects and sends again, reports its own skips, and its
//     warning reaches this request through the dispatch row
//     (LifecycleDispatchResult.Warnings). A dispatch so logs one WARN line,
//     on the node that sent it, and its response carries the owner's
//     warning only.
func (d *HTTPAgentDispatcher) reportSkippedSecrets(ctx context.Context, agent *store.Agent, startEnv startEnvResult, sendErr error) {
	if len(startEnv.skippedSecrets) == 0 || errors.Is(sendErr, ErrLifecycleDeferred) {
		return
	}
	logSkippedSecrets(ctx, d.log, agent.ID, startEnv.purpose, startEnv.skippedSecrets)
	if sendErr == nil {
		addDispatchWarnings(ctx, startEnv.skippedSecretWarning)
	}
}

// DispatchAgentStart starts an agent on the runtime broker. When resume is
// true, the harness is asked to continue its prior session (e.g. Claude
// --continue) instead of starting a fresh conversation. The hub is the source
// of truth for resume: callers compute it from the agent's stored phase
// (suspended → resume). It is DispatchAgentStartWithOptions with no options
// (always synchronous); both call dispatchAgentStart directly, so neither is
// a guarded call site of the other.
func (d *HTTPAgentDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	// One owner material chain verdict per dispatch (start_owner_material_chain.go).
	ctx = withOwnerChainMemo(ctx)
	_, err := d.dispatchAgentStart(ctx, agent, task, resume, StartDispatchOptions{})
	return err
}

// DispatchAgentStartWithOptions is DispatchAgentStart with per-call options
// (ptone/scion#4669). With opts.Async, and when the dispatcher's own rules
// hold (asyncStartEligible), the start is sent as an asynchronous launch of
// opts.Kind; a broker that accepts it is returned as the result's Launch,
// and the launch's end settles the start. Otherwise the start is
// synchronous and the result is nil.
func (d *HTTPAgentDispatcher) DispatchAgentStartWithOptions(ctx context.Context, agent *store.Agent, task string, resume bool, opts StartDispatchOptions) (*StartDispatchResult, error) {
	// One owner material chain verdict per dispatch (start_owner_material_chain.go).
	ctx = withOwnerChainMemo(ctx)
	return d.dispatchAgentStart(ctx, agent, task, resume, opts)
}

// dispatchAgentStart is the start dispatch behind DispatchAgentStart and
// DispatchAgentStartWithOptions. The result is non-nil only for a start a
// broker accepted as an asynchronous launch (here or on the owner node).
func (d *HTTPAgentDispatcher) dispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool, opts StartDispatchOptions) (_ *StartDispatchResult, err error) {
	ctx, span := tracer.Start(ctx, "hub.dispatch.start")
	defer span.End()
	// The broker reads the hub's agent ID (api.AgentIDQueryParam) on every
	// start: its asynchronous branch needs it for the launch reports and
	// for a stop's agent match. An older broker ignores it.
	ctx = withDispatchAgentID(ctx, agent.ID)
	span.SetAttributes(
		attribute.String("scion.agent.id", agent.ID),
		attribute.String("scion.broker.id", agent.RuntimeBrokerID),
	)

	// Flat placement backstop, before the standing guard, the launch guard,
	// credential mint and beginRun: a stale pin is refused here for every
	// caller.
	if _, err := checkAgentPinnedPlacement(ctx, d.store, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	// Standing guard (ptone/scion#3433): no broker call for an agent that
	// is held or not in good standing. Fails closed, separately from the
	// launch guard below.
	if err := d.dispatchStandingError(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	// Start guard: no broker call
	// while a create launch is in flight, or after one did not complete.
	if err := d.launchGuardError(ctx, agent, "DispatchAgentStart"); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	// HomeFiles delivery backstop: no start path may launch an agent whose
	// create-time HomeFiles have not yet been delivered.
	if agentHomeFilesPending(agent) {
		span.SetStatus(codes.Error, errHomeFilesNotDelivered.Error())
		return nil, errHomeFilesNotDelivered
	}

	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.gateGitHubTokenInstallationOnly(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.limitCeilingsBrokerPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.resourceCeilingBrokerPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.scmSkillProviderPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	endpoint, err := d.getProvisioningBrokerEndpoint(ctx, agent)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	// Hub check before dispatch (ptone/scion#3329 phase 4b): no token,
	// no run and no broker call for a GCP identity the broker's recent,
	// complete report says is not mapped on the agent's profile.
	ctx, err = d.gcpIdentityPrecheck(ctx, agent)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.storageLayoutPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.hostedConfigPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if err := d.telemetryEnforcementPrecheck(ctx, agent); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	// Capture the phase and launch-error this dispatch found the agent in,
	// before buildStartEnv/applyBrokerResponse can change either. The
	// revoke-arming decision below must reflect this call's starting point:
	// the lifecycle Start action also dispatches here for an
	// already-running agent (resume-in-place, and a start called again on a
	// running agent per the handler's own comment), and the user-facing
	// Restart action is stop-then-start and tolerates a failed stop, so by
	// the time this start leg runs the container may still be up even
	// though Restart never changed agent.Phase away from "running" before
	// calling in.
	priorPhase := agent.Phase
	priorLaunchError := agent.LaunchError

	priorStatus := opts.PriorStatus
	if priorStatus == nil {
		priorStatus = dispatchPriorStatus(agent)
	}

	// If no explicit task provided, fall back to the agent's applied config
	// task. Skip this on a pure resume (no new message): the harness should
	// just continue its prior session rather than be re-handed the original
	// creation task. Also skip when the agent's prior run already completed
	// (ptone/scion#8900): the broker will present a completion notice instead
	// of replaying the original task prompt. A wake-with-message or explicit
	// task still passes that task through.
	explicitTask := task
	priorCompleted := priorStatus != nil && strings.EqualFold(strings.TrimSpace(priorStatus.Activity), string(state.ActivityCompleted))
	taskIsFallback := false
	if task == "" && !resume && !priorCompleted && agent.AppliedConfig != nil {
		task = agent.AppliedConfig.Task
		taskIsFallback = task != ""
	}

	// Assemble the resolved env (shared with DispatchAgentRestart; see
	// buildStartEnv).
	startEnv, err := d.buildStartEnv(ctx, agent, "DispatchAgentStart", mintSiteStart)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	resolvedEnv := startEnv.env
	envClassifications := startEnv.classifications
	resolvedSecrets := applyPreserveIfNewerForResume(
		startEnv.secrets,
		d.shouldPreserveRefreshedAuthOnResume(agent, resume),
	)
	projectInfo := startEnv.projectInfo
	projectPath := projectInfo.projectPath
	projectSlug := projectInfo.projectSlug

	// A failure from here on must revoke the credential beginRun issues
	// below, but only when it actually issued one — buildStartEnv carries
	// on without a grant when no tokenGenerator is configured, a denial has
	// already returned above, before any broker request, and a failed
	// beginRun records no credential. Arm the
	// revoke only when all of these hold:
	//  - priorPhase (captured above, before buildStartEnv/applyBrokerResponse
	//    could change it) is a confirmed non-running phase
	//    (isConfirmedNonRunningPhase: created, provisioning, stopped,
	//    suspended, error, or unset). Every other phase is excluded,
	//    including "running" and the transitional "starting"/"stopping":
	//    the lifecycle Start action can dispatch here against an
	//    already-running agent (resume-in-place, and a start called again on
	//    a running agent), the user-facing Restart action is stop-then-start
	//    and tolerates a failed stop, wake_dm leaves an agent in "starting"
	//    after a readiness-wait timeout with its container possibly still
	//    up, and reincarnate_worker.go writes "stopping" before its own stop
	//    dispatch has confirmed the container is actually gone. In every one
	//    of these cases the container this start leg targets may, in fact,
	//    still be up, and revoking by agent would take down the live
	//    container's own credential over a dispatch failure that says
	//    nothing about that container's health. See isConfirmedNonRunningPhase's
	//    doc comment for the empty-phase case.
	//  - priorLaunchError is not one the Hub declared on silence rather than
	//    on broker confirmation (isUnconfirmedLaunchError): the same risk
	//    applies there, since the prior credential may still be in use by a
	//    container the Hub has simply lost contact with. See that
	//    function's doc comment.
	//  - this call issued a credential (set once beginRun has signed and
	//    recorded it).
	revokeEligible := isConfirmedNonRunningPhase(priorPhase) && !isUnconfirmedLaunchError(priorLaunchError)
	issued := false
	defer func() {
		if err != nil && revokeEligible && issued {
			revokeAgentCredentialsBestEffort(ctx, d.store, agent.ID, agentCredentialRevokeReasonStartFailed)
		}
	}()

	if d.debug {
		configEnvCount := 0
		if agent.AppliedConfig != nil {
			configEnvCount = len(agent.AppliedConfig.Env)
		}
		d.log.Debug("DispatchAgentStart: env resolution summary",
			"configEnvCount", configEnvCount,
			"storageEnvCount", startEnv.storageEnvCount,
			"totalResolvedEnv", len(resolvedEnv),
		)
	}

	// Use agent name as identifier (runtime broker uses name or ID)
	// Pass the agent's harness config so the broker starts with the correct harness.
	harnessConfig := ""
	if agent.AppliedConfig != nil {
		harnessConfig = agent.AppliedConfig.HarnessConfig
	}

	// Thread HarnessConfigID and HarnessConfigHash so the broker can resolve the
	// harness config via hash-verified hydration instead of falling back to the
	// potentially-stale on-disk search (fix for #1667).
	var harnessConfigID, harnessConfigHash string
	if agent.AppliedConfig != nil {
		harnessConfigID = agent.AppliedConfig.HarnessConfigID
		harnessConfigHash = agent.AppliedConfig.HarnessConfigHash
	}

	// Telemetry for this start (see dispatch_telemetry.go). The inline
	// telemetry is rebuilt from the requester's CreateInputs, never resent
	// from the stored InlineConfig: an agent created by an older hub has a
	// hub-default copy there, and resending it would keep that default at
	// the top tier (ptone/scion#4222).
	tel := d.dispatchTelemetry(agent, projectInfo.telemetryPolicy)
	tel.injectRequesterEnabled(resolvedEnv, &envClassifications)
	d.warnGCPTelemetryBlockedWithoutCredentials(ctx, agent, tel, resolvedEnv, startEnv.secrets)

	// Thread through updated InlineConfig (prepared in buildStartEnv with
	// telemetry stripped and credential-injector MCP overrides applied) so
	// the broker can apply config changes (e.g. max_turns, cleared_fields,
	// changed_fields, injected MCP servers) made after initial provisioning.
	inlineConfig := d.warnInlineConfigUnsupported(ctx, agent, startEnv.inlineConfig)

	// Carry the same dispatch metadata the create path sends so that a
	// re-provision reached via start (e.g. after the broker deletes a stale
	// agent dir) can resolve required skills exactly as create does (#1960):
	// the same PreResolvedSkills the Hub resolves as the agent's creator (so
	// non-public hub-registry skills are never resolved with the broker's own
	// identity), the same project-scope ProvisionCredentials for gh:// skill
	// resolution, and the owning user's ID for user-scope resolution.
	// PreResolvedSkills always resolves as the agent's creator regardless of
	// who is dispatching this start (ptone/scion#1994), so the resolved set
	// for a given agent is the same whether the creator, an admin, or a
	// project owner starts it.
	// image_tag and image_digests, resolved once for both the explicit image
	// and the hub defaults (ptone/scion#6625, ptone/scion#6858 Phase 4).
	imageTag := d.dispatchImageTag(agent)
	imageDigests := d.dispatchImageDigests()
	ceiling, err := d.dispatchResourceCeiling(ctx, agent)
	if err != nil {
		return nil, err
	}
	extras := StartExtras{
		HubEndpoint:          d.effectiveAgentHubEndpoint(),
		UserID:               agent.OwnerID,
		ProvisionCredentials: d.resolveProvisionCredentials(ctx, agent, "DispatchAgentStart"),
		Workspace:            startEnv.workspace,
		HubAgentDefaults: withDispatchResourceCeiling(withDispatchHomeStorage(
			withDispatchImageDigests(
				withDispatchLimitCeilings(
					withDispatchMappedKSA(
						withDispatchCreateKSA(
							withDispatchImageTag(startHubAgentDefaults(d.hubAgentDefaults(), d.autoExposePortsDefault(), startEnv.experiments, tel.wireTelemetry()), imageTag),
							d.shouldCreateKSA(ctx, agent, startEnv.experiments),
						),
						d.dispatchMappedKSA(ctx, agent, nil),
					),
					d.agentLimitCeilings(),
				),
				imageDigests,
			),
			d.homeStorageOverride(),
		), ceiling),
		TelemetryPolicy:             tel.telemetryPolicy(),
		Image:                       d.dispatchImageForBrokerWithDigests(agent, imageTag, imageDigests),
		TemplateName:                agent.Template,
		PreviousProjectIDs:          d.previousProjectIDs(ctx, projectInfo),
		NoAuth:                      launchesWithoutCredentials(agent),
		PriorStatus:                 priorStatus,
		TaskIsFallback:              taskIsFallback,
		WakeForMessage:              opts.WakeForMessage,
		WakeReadyHoldSeconds:        wakeReadyHoldSeconds(opts.WakeForMessage, opts.WakeReadyHoldTTL),
		GitHubTokenInstallationOnly: usesInstallationGitHubToken(agent),
		GitHubInstallationID:        startEnv.githubInstallationID,
		GitSSH:                      startEnv.gitSSH,
		HubVersion:                  hubBuildToken(),
		HubCapabilities:             api.CurrentHubCapabilities(),
	}
	extras.TemplateID, extras.TemplateHash = dispatchTemplateIdentity(agent)
	extras.Profile = dispatchProfile(agent)
	// A flat Runtime Broker receives the agent's valid pinned target.
	extras.ExpectedRuntimeTargetID = validPinnedTarget(agent)
	extras.Persistence = dispatchPersistence(agent)
	if d.creatorSkillPreResolver != nil {
		extras.PreResolvedSkills = d.creatorSkillPreResolver(ctx, agent)
	}
	if appSnap, appErr := d.resolveAppSnapshotForDispatch(ctx, agent); appErr != nil {
		span.SetStatus(codes.Error, appErr.Error())
		return nil, fmt.Errorf("%w: %w", errStartRunNotBegun, appErr)
	} else {
		extras.AppSnapshot = appSnap
	}

	runID, previousRunID, token, recorded, err := d.beginRun(ctx, agent, startEnv.tokenGrant)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		// Nothing was sent: the claim releases the start (errStartRunNotBegun).
		return nil, fmt.Errorf("%w: %w", errStartRunNotBegun, err)
	}
	extras.RunID = runID
	setStartEnvToken(resolvedEnv, &envClassifications, token)
	issued = token != ""
	// The broker accepts the issued credential from resolvedEnv only with
	// its secret-bootstrap classification, so the classifications go with
	// the start, as they do with a create. The reverse direction, the
	// broker's own classifications (such as the clone URL's) reaching the
	// hub, is still open under #1350.
	extras.EnvClassifications = envClassifications

	startGatherEnabled := d.brokerSupportsStartEnvGather(ctx, agent) && !launchesWithoutCredentials(agent) && !isShellAgent(agent)
	if startGatherEnabled {
		extras.GatherEnv = true
		extras.AvailableAsNeededKeys = startEnv.availableAsNeededKeys
	}

	// send is one start send, including the hash-mismatch repair and
	// resend, so one asynchronous launch spans both attempts (design L7).
	// A non-nil f adds the launch fields.
	send := func(ctx context.Context, f *launchFields) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
		ex := extras
		ex.EnvClassifications = envClassifications
		if f != nil {
			ex.AsyncLaunch = true
			ex.LaunchID = f.LaunchID
			ex.LaunchTimeoutSeconds = f.TimeoutSeconds
			ex.LaunchKeepaliveSeconds = f.KeepaliveSeconds
		}
		if startGatherEnabled {
			return d.sendStartWithGatherAndRepair(ctx, agent, endpoint, agent.Slug, agent.ProjectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, projectInfo.sharedDirs, projectInfo.sharedWorkspace, resume, ex, f)
		}
		resp, err := d.sendStart(ctx, agent, endpoint, agent.Slug, agent.ProjectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, projectInfo.sharedDirs, projectInfo.sharedWorkspace, resume, ex)
		if isHashMismatchError(err) {
			if repairErr := d.repairHashMismatch(ctx, agent, err); repairErr == nil {
				if f != nil {
					// The repair took time: send the budget left now.
					ex.LaunchTimeoutSeconds = f.remaining()
				}
				resp, err = d.sendStart(ctx, agent, endpoint, agent.Slug, agent.ProjectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, projectInfo.sharedDirs, projectInfo.sharedWorkspace, resume, ex)
			}
		}
		return resp, nil, err
	}

	dispatchOnce := func() (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, *LaunchAccepted, bool, error) {
		launchID, settings, began, beginErr := d.beginStartLaunch(ctx, agent, endpoint, opts, revokeEligible && issued, runID)
		switch {
		case beginErr != nil:
			return nil, nil, nil, true, beginErr
		case launchID != "":
			r, envReqs, acc, sendErr := d.sendLaunching(ctx, agent, launchID, settings, began, "Agent start accepted for async launch",
				func(ctx context.Context, f launchFields) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
					return send(ctx, &f)
				})
			if errors.Is(sendErr, ErrLifecycleDeferred) {
				// The client deferred although the route check did not
				// predict it: end this node's launch before handing off, so
				// an owner that runs the start synchronously leaves no
				// launch for the reaper to fail.
				d.endLaunchNotLaunched(ctx, agent, launchID)
			}
			return r, envReqs, acc, false, sendErr
		default:
			r, envReqs, sendErr := send(ctx, nil)
			return r, envReqs, nil, false, sendErr
		}
	}

	var resp *RemoteAgentResponse
	var envReqs *RemoteEnvRequirementsResponse
	var accepted *LaunchAccepted
	var beginFailed bool
	var newlyGatheredKeys map[string]string
	resp, envReqs, accepted, beginFailed, err = dispatchOnce()
	if beginFailed {
		// Nothing was sent (a delete holds the row, or the store failed):
		// the claim releases the start (errStartRunNotBegun), as for a run
		// that could not be begun, and the run this call minted is reverted,
		// as for a hand-off before any send. A delete-held row
		// (ErrLaunchInvalidPhase wrapping store.ErrDeleteInProgress) is
		// released for the claim (startOutcomeOf), and startDidNotHappen
		// never counts it as not happened: the delete engine owns its intent.
		// The minted run never launched, so it is reverted even under a
		// delete hold (a compare-and-swap back to the previous run), so the
		// row does not keep a run the runtime never held; a delete that
		// already claimed sends its own snapshot's run ID.
		d.revertRun(ctx, agent, runID, previousRunID)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("%w: %w", errStartRunNotBegun, err)
	}

	// Pass 2: broker reported missing required env keys before touching the
	// container or agent dir. Resolve authorized as_needed values via the
	// same deliverySelector and replay with the same runID and token.
	if err == nil && envReqs != nil && len(envReqs.Needs) > 0 {
		var resolvedCount int
		newlyGatheredKeys, resolvedCount, err = d.resolveStartAsNeededPass2(ctx, startEnv.sel, agent, startEnv.credNames, "started", envReqs, resolvedEnv, &envClassifications)
		if err == nil {
			if resolvedCount == 0 {
				err = &ErrEnvStillMissing{Requirements: envReqs}
			} else {
				var envReqs2 *RemoteEnvRequirementsResponse
				resp, envReqs2, accepted, beginFailed, err = dispatchOnce()
				if beginFailed {
					d.revertRun(ctx, agent, runID, previousRunID)
					span.SetStatus(codes.Error, err.Error())
					return nil, fmt.Errorf("%w: %w", errStartRunNotBegun, err)
				}
				if err == nil && envReqs2 != nil && len(envReqs2.Needs) > 0 {
					err = &ErrEnvStillMissing{Requirements: envReqs2}
				}
			}
		}
	}
	d.reportSkippedSecrets(ctx, agent, startEnv, err)
	if accepted != nil {
		// The broker accepted the start as an asynchronous launch (or its
		// outcome is unknown and the launch is kept, ptone/scion#4866):
		// the launch's end reports the start. The revoke decision is the
		// launch's (launch_revoke_on_fail), so this call's defer is
		// disarmed; the run is adopted from the launch's succeeded report
		// (settleLaunchedRun), not here.
		revokeEligible = false
		d.persistGatheredAsNeededKeys(ctx, agent, newlyGatheredKeys)
		d.applyAcceptedLaunchResponse(ctx, agent, resp)
		return &StartDispatchResult{Launch: accepted}, nil
	}
	if errors.Is(err, ErrLifecycleDeferred) {
		// Cross-node hand-off: the owning node dispatches its own
		// DispatchAgentStart, which mints its own credential and carries its
		// own revoke-on-failure defer above. deferredStart only carries
		// Task/Resume, never the credential minted by this node's
		// buildStartEnv call, so that credential is never the one the
		// eventually-started container uses. Disarm this node's defer before
		// waiting on the cross-node result: a timeout or a closed event
		// channel here says nothing about whether the owner's own start (and
		// its own credential) succeeded, and this node revoking by agent on
		// that ambiguity can only take down a credential the owner is
		// actively relying on. The credential this node minted and never
		// sent is simply left alone — not revoked, not reused — and stays
		// valid until its own TTL expires.
		revokeEligible = false
		// The owning node mints and records its own run ID.
		d.revertRun(ctx, agent, runID, previousRunID)
		args := &StartDispatchArgs{
			Task:             explicitTask,
			Resume:           resume,
			PriorStatus:      priorStatus,
			WakeForMessage:   opts.WakeForMessage,
			WakeReadyHoldTTL: opts.WakeReadyHoldTTL,
		}
		if opts.Async {
			// The owner applies its own dispatcher rules; the requester
			// checked the experiment, the hub nodes and the phase.
			args.Async = true
			args.Kind = opts.launchKind()
			args.PriorPhase = opts.PriorPhase
		}
		return d.deferredStart(ctx, agent, args)
	}
	if err != nil && !isConfirmedStartNotActedOnError(err) {
		// The failure does not fall into one of the known-safe cases (the
		// request never reached the broker, or the broker explicitly
		// rejected it): it may be a timeout, a dropped connection, or a
		// response the broker did send that the Hub simply failed to read
		// or decode. Disarm the revoke the same way an unconfirmed
		// LaunchError does: the broker may already have started the
		// container the credential minted above belongs to. See
		// isConfirmedStartNotActedOnError's doc comment for the full list of
		// what counts as confirmed-safe and what does not.
		revokeEligible = false
	}
	d.settleFailedRun(ctx, agent, runID, previousRunID, err)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	d.persistGatheredAsNeededKeys(ctx, agent, newlyGatheredKeys)
	if resp != nil {
		d.applyBrokerResponse(ctx, agent, resp)
		d.settleLandedRun(ctx, agent, runID, recorded, resp)
	} else {
		// The broker accepted the start without a parseable body; the
		// recorded target is stale all the same.
		d.forgetRuntimeTarget(ctx, agent)
	}
	return nil, nil
}

// warnInlineConfigUnsupported records capability warnings for the dispatched
// InlineConfig (prepared in buildStartEnv with telemetry stripped and
// credential-injector overrides applied) when the target broker cannot apply
// changed_fields or Unlimited count limits (ptone/scion#3982, ptone/scion#5605).
func (d *HTTPAgentDispatcher) warnInlineConfigUnsupported(ctx context.Context, agent *store.Agent, inlineConfig *api.ScionConfig) *api.ScionConfig {
	d.warnRerenderUnsupported(ctx, agent, inlineConfig)
	d.warnUnlimitedUnsupported(ctx, agent, inlineConfig)
	return inlineConfig
}

// dispatchTemplateIdentity returns the agent's Hub template ID and content
// hash from its applied config, the same values buildCreateRequest sends as
// RemoteAgentConfig.TemplateID/TemplateHash. Both are empty for an agent with
// no Hub template.
func dispatchTemplateIdentity(agent *store.Agent) (id, hash string) {
	if agent == nil || agent.AppliedConfig == nil {
		return "", ""
	}
	return agent.AppliedConfig.TemplateID, agent.AppliedConfig.TemplateHash
}

// DispatchAgentStop stops an agent on the runtime broker. It delegates to
// dispatchAgentStop so DispatchAgentSuspend's non-suspend-client fallback can
// share the stop flow without one guarded lifecycle method calling another.
func (d *HTTPAgentDispatcher) DispatchAgentStop(ctx context.Context, agent *store.Agent) error {
	return d.dispatchAgentStop(ctx, agent)
}

func (d *HTTPAgentDispatcher) dispatchAgentStop(ctx context.Context, agent *store.Agent) error {
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return err
	}
	// Flat placement backstop (requirePinnedPlacement): first after the
	// assignment check, before any store write or broker call.
	if err := d.placementBackstop(ctx, agent); err != nil {
		return err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)
	ctx = withDispatchAgentID(ctx, agent.ID)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return err
	}

	// Send the row's run ID so the broker stops only that run's entry,
	// never a newer run recreated under the same name (ptone/scion#2550).
	// A row with no run ID sends none, and the broker stops by name as
	// before. The broker's run_mismatch 404 (api.BrokerErrorCodeRunMismatch)
	// on a run-scoped stop comes back as ErrStopRunNotFound: the requested
	// run is already gone, and callers must not record the current run as
	// stopped because of it. Any other 404 is returned as a plain broker
	// error.
	err = d.client.StopAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, agent.RunID)
	if errors.Is(err, ErrLifecycleDeferred) {
		err = d.deferredStop(ctx, agent)
	}
	if err == nil {
		// A confirmed stop: the native instance holds the agent's token
		// nowhere, so the recorded native decision is removed.
		d.clearCloudRunNative(ctx, agent)
	}
	return err
}

// sendStartWithGatherAndRepair sends a gather-capable start (or checkEnvOnly)
// request and, when the broker reports a template or harness-config manifest
// hash mismatch, repairs the manifest and resends once.
func (d *HTTPAgentDispatcher) sendStartWithGatherAndRepair(
	ctx context.Context,
	agent *store.Agent,
	endpoint, agentID, projectID, task, projectPath, projectSlug,
	harnessConfig, harnessConfigID, harnessConfigHash string,
	resolvedEnv map[string]string,
	resolvedSecrets []ResolvedSecret,
	inlineConfig *api.ScionConfig,
	sharedDirs []api.SharedDir,
	sharedWorkspace, resume bool,
	extras StartExtras,
	f *launchFields,
) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	resp, envReqs, err := d.sendStartWithGather(ctx, agent, endpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
	if isHashMismatchError(err) {
		if repairErr := d.repairHashMismatch(ctx, agent, err); repairErr == nil {
			if f != nil {
				extras.LaunchTimeoutSeconds = f.remaining()
			}
			resp, envReqs, err = d.sendStartWithGather(ctx, agent, endpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
		}
	}
	return resp, envReqs, err
}

// startEnvCheckDispatcher is an optional AgentDispatcher extension implemented
// by *HTTPAgentDispatcher to verify env requirements (and Hub-side secret
// resolution) before stopping a running agent in lifecycle restart
// (ptone/scion#6109).
type startEnvCheckDispatcher interface {
	CheckStartEnv(ctx context.Context, agent *store.Agent) error
}

// CheckStartEnv verifies that all required env vars and secrets for starting
// agent can be satisfied without stopping or starting the agent, minting a
// run ID/token, or mutating broker state (ptone/scion#6109).
//
// It always runs buildStartEnv so Hub-side secret/env resolution errors (503)
// fail before DispatchAgentStop. When the target broker advertises
// StartEnvGather (and the agent uses credentials and is not a shell agent),
// it also performs a CheckEnvOnly preflight against broker POST /start (with
// pass-2 as_needed resolution via deliverySelector) and records any newly
// resolved key names into ctx's reprovisionGatheredEnv holder and on the agent
// row so the subsequent start leg succeeds in one round-trip.
func (d *HTTPAgentDispatcher) CheckStartEnv(ctx context.Context, agent *store.Agent) error {
	ctx = withOwnerChainMemo(ctx)
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return err
	}
	startEnv, err := d.buildStartEnv(ctx, agent, "CheckStartEnv", mintSiteRestart)
	if err != nil {
		return err
	}
	if !d.brokerSupportsStartEnvGather(ctx, agent) || launchesWithoutCredentials(agent) || isShellAgent(agent) {
		return nil
	}

	endpoint, err := d.getProvisioningBrokerEndpoint(ctx, agent)
	if err != nil {
		return err
	}

	resolvedEnv := startEnv.env
	envClassifications := startEnv.classifications
	resolvedSecrets := startEnv.secrets
	projectInfo := startEnv.projectInfo
	harnessConfig := ""
	var harnessConfigID, harnessConfigHash string
	if agent.AppliedConfig != nil {
		harnessConfig = agent.AppliedConfig.HarnessConfig
		harnessConfigID = agent.AppliedConfig.HarnessConfigID
		harnessConfigHash = agent.AppliedConfig.HarnessConfigHash
	}
	tel := d.dispatchTelemetry(agent, projectInfo.telemetryPolicy)
	tel.injectRequesterEnabled(resolvedEnv, &envClassifications)
	inlineConfig := d.warnInlineConfigUnsupported(ctx, agent, startEnv.inlineConfig)
	imageTag := d.dispatchImageTag(agent)
	imageDigests := d.dispatchImageDigests()
	extras := StartExtras{
		HubEndpoint:                 d.effectiveAgentHubEndpoint(),
		UserID:                      agent.OwnerID,
		Workspace:                   startEnv.workspace,
		TelemetryPolicy:             tel.telemetryPolicy(),
		Image:                       d.dispatchImageForBrokerWithDigests(agent, imageTag, imageDigests),
		TemplateName:                agent.Template,
		PreviousProjectIDs:          d.previousProjectIDs(ctx, projectInfo),
		NoAuth:                      launchesWithoutCredentials(agent),
		GitHubTokenInstallationOnly: usesInstallationGitHubToken(agent),
		GitHubInstallationID:        startEnv.githubInstallationID,
		GitSSH:                      startEnv.gitSSH,
		HubVersion:                  hubBuildToken(),
		HubCapabilities:             api.CurrentHubCapabilities(),
		GatherEnv:                   true,
		CheckEnvOnly:                true,
		AvailableAsNeededKeys:       startEnv.availableAsNeededKeys,
		EnvClassifications:          envClassifications,
	}
	extras.TemplateID, extras.TemplateHash = dispatchTemplateIdentity(agent)
	extras.Profile = dispatchProfile(agent)
	extras.ExpectedRuntimeTargetID = validPinnedTarget(agent)
	extras.Persistence = dispatchPersistence(agent)

	_, envReqs, err := d.sendStartWithGatherAndRepair(ctx, agent, endpoint, agent.Slug, agent.ProjectID, "", projectInfo.projectPath, projectInfo.projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, projectInfo.sharedDirs, projectInfo.sharedWorkspace, false, extras, nil)
	if errors.Is(err, ErrLifecycleDeferred) {
		return d.deferredCheckStartEnv(ctx, agent)
	}
	if err != nil {
		return err
	}
	if envReqs == nil || len(envReqs.Needs) == 0 {
		return nil
	}

	newlyGatheredKeys, resolvedCount, err := d.resolveStartAsNeededPass2(ctx, startEnv.sel, agent, startEnv.credNames, "restarted", envReqs, resolvedEnv, &envClassifications)
	if err != nil {
		return err
	}
	if resolvedCount == 0 {
		return &ErrEnvStillMissing{Requirements: envReqs}
	}

	extras.EnvClassifications = envClassifications
	_, envReqs2, err := d.sendStartWithGatherAndRepair(ctx, agent, endpoint, agent.Slug, agent.ProjectID, "", projectInfo.projectPath, projectInfo.projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, projectInfo.sharedDirs, projectInfo.sharedWorkspace, false, extras, nil)
	if err != nil {
		return err
	}
	if envReqs2 != nil && len(envReqs2.Needs) > 0 {
		return &ErrEnvStillMissing{Requirements: envReqs2}
	}

	mergeReprovisionGatheredKeys(ctx, newlyGatheredKeys)
	d.persistGatheredAsNeededKeys(ctx, agent, newlyGatheredKeys)
	return nil
}

// deferredCheckStartEnv delegates CheckStartEnv to the broker-owning Hub node
// via the durable dispatch table (ptone/scion#6109).
func (d *HTTPAgentDispatcher) deferredCheckStartEnv(ctx context.Context, agent *store.Agent) error {
	_, err := d.deferredDataOpResult(ctx, agent, "check_start_env", nil)
	return err
}

// DispatchAgentRestart restarts an agent on the runtime broker.
// It generates a fresh auth token so the restarted container has valid
// Hub credentials, preventing auth loss across container restarts.
func (d *HTTPAgentDispatcher) DispatchAgentRestart(ctx context.Context, agent *store.Agent) error {
	// One owner material chain verdict per dispatch (start_owner_material_chain.go).
	ctx = withOwnerChainMemo(ctx)
	// Flat placement backstop (see DispatchAgentStart).
	if _, err := checkAgentPinnedPlacement(ctx, d.store, agent); err != nil {
		return err
	}
	// Standing guard (ptone/scion#3433), then the start guard.
	if err := d.dispatchStandingError(ctx, agent); err != nil {
		return err
	}
	if err := d.launchGuardError(ctx, agent, "DispatchAgentRestart"); err != nil {
		return err
	}
	if agentHomeFilesPending(agent) {
		return errHomeFilesNotDelivered
	}
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return err
	}
	if err := d.gateGitHubTokenInstallationOnly(ctx, agent); err != nil {
		return err
	}
	if err := d.limitCeilingsBrokerPrecheck(ctx, agent); err != nil {
		return err
	}
	if err := d.resourceCeilingBrokerPrecheck(ctx, agent); err != nil {
		return err
	}
	if err := d.scmSkillProviderPrecheck(ctx, agent); err != nil {
		return err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)

	endpoint, err := d.getProvisioningBrokerEndpoint(ctx, agent)
	if err != nil {
		return err
	}

	// Hub check before dispatch (see DispatchAgentStart).
	ctx, err = d.gcpIdentityPrecheck(ctx, agent)
	if err != nil {
		return err
	}
	if err := d.storageLayoutPrecheck(ctx, agent); err != nil {
		return err
	}
	if err := d.hostedConfigPrecheck(ctx, agent); err != nil {
		return err
	}
	if err := d.telemetryEnforcementPrecheck(ctx, agent); err != nil {
		return err
	}

	// Build resolved env with all env vars, secrets, and a fresh auth token
	// so the restarted container has full credentials and Hub connectivity.
	// This mirrors the resolution in DispatchAgentStart — without it, env vars
	// like GOOGLE_CLOUD_PROJECT are missing and auth provisioning fails.
	startEnv, err := d.buildStartEnv(ctx, agent, "DispatchAgentRestart", mintSiteRestart)
	if err != nil {
		return err
	}
	resolvedEnv := startEnv.env
	envClassifications := startEnv.classifications

	// Carry the same dispatch metadata as DispatchAgentStart (see comment
	// there) so a re-provision reached via restart resolves required skills
	// exactly as create does (#1960), always as the agent's creator
	// regardless of who is dispatching this restart (ptone/scion#1994).
	//
	// Restart also carries the inputs DispatchAgentStart sends as its own
	// StartAgent parameters (project path and slug, harness config, shared
	// dirs, inline config) and the same workspace-recreation inputs, so the
	// broker can resolve the agent's project, recreate its workspace without
	// finding a live container (ptone/scion#2157), and apply applied inline
	// config edits including cleared_fields and changed_fields
	// (ptone/scion#6780). The task and resume flag are not sent on restart.
	//
	// ResolvedSecrets are the secrets buildStartEnv resolved for this
	// restart, the single resolution start and reincarnate's start leg use,
	// so a restart picks up secret changes and gets exactly what a start
	// would. A resolution error is handled there as on start: it is logged
	// and the restart proceeds without injected secrets.
	projectInfo := startEnv.projectInfo
	// Telemetry tiers for this restart (see dispatch_telemetry.go). Inline
	// telemetry was stripped in buildStartEnv so telemetry travels only as
	// tiers, matching DispatchAgentStart (ptone/scion#4222).
	tel := d.dispatchTelemetry(agent, projectInfo.telemetryPolicy)
	tel.injectRequesterEnabled(resolvedEnv, &envClassifications)
	d.warnGCPTelemetryBlockedWithoutCredentials(ctx, agent, tel, resolvedEnv, startEnv.secrets)
	inlineConfig := d.warnInlineConfigUnsupported(ctx, agent, startEnv.inlineConfig)
	priorStatus := dispatchPriorStatusFromContext(ctx)
	if priorStatus == nil {
		priorStatus = dispatchPriorStatus(agent)
	}
	// image_tag and image_digests, resolved once for both the explicit image
	// and the hub defaults (ptone/scion#6625, ptone/scion#6858 Phase 4).
	imageTag := d.dispatchImageTag(agent)
	imageDigests := d.dispatchImageDigests()
	ceiling, err := d.dispatchResourceCeiling(ctx, agent)
	if err != nil {
		return err
	}
	extras := StartExtras{
		HubEndpoint:          d.effectiveAgentHubEndpoint(),
		UserID:               agent.OwnerID,
		ProvisionCredentials: d.resolveProvisionCredentials(ctx, agent, "DispatchAgentRestart"),
		Workspace:            startEnv.workspace,
		HubAgentDefaults: withDispatchResourceCeiling(withDispatchHomeStorage(
			withDispatchImageDigests(
				withDispatchLimitCeilings(
					withDispatchMappedKSA(
						withDispatchCreateKSA(
							withDispatchImageTag(startHubAgentDefaults(d.hubAgentDefaults(), d.autoExposePortsDefault(), startEnv.experiments, tel.wireTelemetry()), imageTag),
							d.shouldCreateKSA(ctx, agent, startEnv.experiments),
						),
						d.dispatchMappedKSA(ctx, agent, nil),
					),
					d.agentLimitCeilings(),
				),
				imageDigests,
			),
			d.homeStorageOverride(),
		), ceiling),
		TelemetryPolicy:             tel.telemetryPolicy(),
		Image:                       d.dispatchImageForBrokerWithDigests(agent, imageTag, imageDigests),
		SharedWorkspace:             projectInfo.sharedWorkspace,
		TemplateName:                agent.Template,
		ProjectPath:                 projectInfo.projectPath,
		ProjectSlug:                 projectInfo.projectSlug,
		SharedDirs:                  projectInfo.sharedDirs,
		ResolvedSecrets:             startEnv.secrets,
		InlineConfig:                inlineConfig,
		PreviousProjectIDs:          d.previousProjectIDs(ctx, projectInfo),
		NoAuth:                      launchesWithoutCredentials(agent),
		PriorStatus:                 priorStatus,
		GitHubTokenInstallationOnly: usesInstallationGitHubToken(agent),
		GitHubInstallationID:        startEnv.githubInstallationID,
		GitSSH:                      startEnv.gitSSH,
		HubVersion:                  hubBuildToken(),
		HubCapabilities:             api.CurrentHubCapabilities(),
	}
	extras.TemplateID, extras.TemplateHash = dispatchTemplateIdentity(agent)
	extras.Profile = dispatchProfile(agent)
	if agent.AppliedConfig != nil {
		extras.HarnessConfig = agent.AppliedConfig.HarnessConfig
		extras.HarnessConfigID = agent.AppliedConfig.HarnessConfigID
		extras.HarnessConfigHash = agent.AppliedConfig.HarnessConfigHash
	}
	// A flat Runtime Broker receives the agent's valid pinned target.
	extras.ExpectedRuntimeTargetID = validPinnedTarget(agent)
	extras.Persistence = dispatchPersistence(agent)
	if d.creatorSkillPreResolver != nil {
		extras.PreResolvedSkills = d.creatorSkillPreResolver(ctx, agent)
	}
	if appSnap, appErr := d.resolveAppSnapshotForDispatch(ctx, agent); appErr != nil {
		return appErr
	} else {
		extras.AppSnapshot = appSnap
	}

	// A restart replaces the runtime entry, so the new one gets a new run.
	runID, previousRunID, token, recorded, err := d.beginRun(ctx, agent, startEnv.tokenGrant)
	if err != nil {
		return err
	}
	extras.RunID = runID
	extras.PreviousRunID = previousRunID
	setStartEnvToken(resolvedEnv, &envClassifications, token)
	// As on start: the classifications carry the issued credential's
	// secret-bootstrap kind, without which the broker drops it.
	extras.EnvClassifications = envClassifications

	restartGatherEnabled := d.brokerSupportsStartEnvGather(ctx, agent) && !launchesWithoutCredentials(agent) && !isShellAgent(agent)
	if restartGatherEnabled {
		extras.GatherEnv = true
		extras.AvailableAsNeededKeys = startEnv.availableAsNeededKeys
	}

	var resp *RemoteAgentResponse
	var envReqs *RemoteEnvRequirementsResponse
	var newlyGatheredKeys map[string]string
	if restartGatherEnabled {
		resp, envReqs, err = d.sendRestartWithGather(ctx, agent, endpoint, agent.Slug, agent.ProjectID, resolvedEnv, extras)
		if err == nil && envReqs != nil && len(envReqs.Needs) > 0 {
			var resolvedCount int
			newlyGatheredKeys, resolvedCount, err = d.resolveStartAsNeededPass2(ctx, startEnv.sel, agent, startEnv.credNames, "restarted", envReqs, resolvedEnv, &envClassifications)
			if err == nil {
				if resolvedCount == 0 {
					err = &ErrEnvStillMissing{Requirements: envReqs}
				} else {
					extras.EnvClassifications = envClassifications
					var envReqs2 *RemoteEnvRequirementsResponse
					resp, envReqs2, err = d.sendRestartWithGather(ctx, agent, endpoint, agent.Slug, agent.ProjectID, resolvedEnv, extras)
					if err == nil && envReqs2 != nil && len(envReqs2.Needs) > 0 {
						err = &ErrEnvStillMissing{Requirements: envReqs2}
					}
				}
			}
		}
	} else {
		resp, err = d.sendRestart(ctx, agent, endpoint, agent.Slug, agent.ProjectID, resolvedEnv, extras)
	}
	d.reportSkippedSecrets(ctx, agent, startEnv, err)
	if errors.Is(err, ErrLifecycleDeferred) {
		// The owning node mints and records its own run ID.
		d.revertRun(ctx, agent, runID, previousRunID)
		return d.deferredRestart(ctx, agent, priorStatus)
	}
	d.settleFailedRun(ctx, agent, runID, previousRunID, err)
	if err != nil {
		return err
	}
	d.persistGatheredAsNeededKeys(ctx, agent, newlyGatheredKeys)
	d.forgetRuntimeTarget(ctx, agent)
	// A restart whose stop failed can find the entry still running and
	// keep it, reporting that entry's (older) run ID.
	d.settleLandedRun(ctx, agent, runID, recorded, resp)
	return nil
}

type dispatchPriorStatusCtxKey struct{}

// withDispatchPriorStatus attaches a requester-captured PriorStatus to ctx so
// cross-node execDispatchRestart can pass it into DispatchAgentRestart after
// the requester's starting write has cleared any retained activity on the row
// (ptone/scion#8900).
func withDispatchPriorStatus(ctx context.Context, ps *api.PriorStatus) context.Context {
	if ps == nil {
		return ctx
	}
	return context.WithValue(ctx, dispatchPriorStatusCtxKey{}, ps)
}

func dispatchPriorStatusFromContext(ctx context.Context) *api.PriorStatus {
	ps, _ := ctx.Value(dispatchPriorStatusCtxKey{}).(*api.PriorStatus)
	return ps
}

// dispatchPriorStatus snapshots the agent's last known activity status for the
// broker so a resume or restart can build a status-aware notice without
// replaying the original task prompt when the prior run completed
// (ptone/scion#8900). Returns nil when no prior activity is recorded.
func dispatchPriorStatus(agent *store.Agent) *api.PriorStatus {
	if agent == nil {
		return nil
	}
	activity := strings.ToLower(strings.TrimSpace(agent.Activity))
	if activity == "" {
		return nil
	}
	summary := strings.TrimSpace(agent.TaskSummary)
	if summary == "" && activity != string(state.ActivityCompleted) {
		summary = strings.TrimSpace(agent.Message)
	}
	ps := &api.PriorStatus{
		Activity: activity,
		Summary:  summary,
	}
	if !agent.LastActivityEvent.IsZero() {
		ps.At = agent.LastActivityEvent.UTC()
	}
	return ps
}

// DispatchAgentResetAuth injects a fresh auth token into a running agent without
// restarting it. It generates a new token and sends it to the broker's reset-auth
// endpoint, which writes it into the container and signals the agent process.
func (d *HTTPAgentDispatcher) DispatchAgentResetAuth(ctx context.Context, agent *store.Agent) error {
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return err
	}
	// Flat placement backstop (requirePinnedPlacement): first after the
	// assignment check, before any store write or broker call.
	if err := d.placementBackstop(ctx, agent); err != nil {
		return err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return err
	}

	// A reset-auth starts no run: the token is issued for the agent's
	// current run, and handed out only once its credential is recorded.
	var token string
	if d.tokenGenerator != nil {
		// A scope re-issue dispatches through here with its own site
		// (withMintSite), so a denial is recorded against it.
		grant, err := authorizeAgentTokenAt(ctx, d.tokenGenerator, d.store, agent, mintSiteFromContext(ctx, mintSiteResetAuth))
		if err != nil {
			return fmt.Errorf("DispatchAgentResetAuth: failed to generate agent token: %w", err)
		}
		token, err = signAndRecordAgentToken(ctx, d.tokenGenerator, d.store, *grant, agent.RunID)
		if err != nil {
			return fmt.Errorf("DispatchAgentResetAuth: failed to generate agent token: %w", err)
		}
	}
	if token == "" {
		return fmt.Errorf("DispatchAgentResetAuth: no token generated for agent %s", agent.ID)
	}

	// Also push a fresh transport token when the hub mints them, so a
	// reset recovers an agent whose transport token has already expired
	// (its own refresh cannot reach the hub through the platform guard).
	// A mint failure does not block the app-token reset.
	var transportToken string
	if d.transportMinter != nil && d.transportAudience != "" {
		tToken, _, tErr := d.transportMinter.MintIDToken(ctx, d.transportAudience)
		if tErr != nil {
			d.log.Warn("DispatchAgentResetAuth: failed to mint transport token; resetting app token only",
				"agent_id", agent.ID, "error", tErr)
		} else {
			transportToken = tToken
		}
	}

	return d.client.ResetAuthAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, token, transportToken)
}

// DispatchAgentDelete deletes an agent from the runtime broker.
//
// When the broker refuses the current run's delete because a different run
// holds the agent's name there (ptone/scion#3080), it returns a
// *DeleteRunMismatchError (errors.Is ErrDeleteRunMismatch), on a direct
// and a cross-node dispatch alike, and deletes no previous runs: nothing
// was deleted, and the caller must not finalize the agent's row.
func (d *HTTPAgentDispatcher) DispatchAgentDelete(ctx context.Context, agent *store.Agent, deleteFiles, removeBranch, softDelete bool, deletedAt time.Time) error {
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return err
	}
	// Flat placement backstop (requirePinnedPlacement): first after the
	// assignment check, before any store write or broker call.
	if err := d.placementBackstop(ctx, agent); err != nil {
		return err
	}
	// Rollout-skew backstop (ptone/scion#10610): never send captureHold=true
	// to a broker that does not advertise Capabilities.CaptureHold.
	if captureHoldFrom(ctx) {
		if err := checkBrokerCaptureHoldCapability(ctx, d.store, agent); err != nil {
			return err
		}
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)
	ctx = withDispatchAgentID(ctx, agent.ID)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return err
	}

	// For a linked project, tell the broker where the project lives on its
	// filesystem so it can find a file-only agent (container gone) there.
	// The broker checks the path's project identity before using it.
	// Best-effort: delete proceeds without a project path on lookup failure.
	if info, _ := d.resolveDispatchProjectInfo(ctx, agent); info.projectPath != "" {
		ctx = withDeleteProjectPath(ctx, info.projectPath)
	}

	// Send the row's run ID so the broker deletes only that run's entry,
	// never a newer run recreated under the same name (ptone/scion#2550).
	// A row with no run ID (not dispatched since run IDs existed) sends
	// none, and the broker resolves by name as before.
	if agent.RunID != "" {
		d.log.Debug("Dispatcher: delete carries run ID",
			"agent_id", agent.ID, "agent", agent.Slug, "run_id", agent.RunID)
	}
	// The delete engine fences its dispatch with a deadline
	// (ptone/scion#2906); every other caller sends none. opts carries it,
	// so each previous-run delete below is fenced by the same deadline.
	var notAfter time.Time
	if fence, ok := deleteDispatchFenceFrom(ctx); ok {
		notAfter = fence.notAfter
	}
	opts := DeleteAgentOptions{
		DeleteFiles:  deleteFiles,
		RemoveBranch: removeBranch,
		SoftDelete:   softDelete,
		DeletedAt:    deletedAt,
		RunID:        agent.RunID,
		NotAfter:     notAfter,
		// The purge job's removal of retained files (ptone/scion#4744).
		PurgeRetained: purgeRetainedFrom(ctx),
		// Forced delete (ptone/scion#5597).
		Force: api.IsForceDeleteFromContext(ctx),
		// Tokenomics P6.2 custody hold (ptone/scion#9254).
		CaptureHold: captureHoldFrom(ctx),
	}
	err = d.client.DeleteAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, opts)
	if errors.Is(err, ErrLifecycleDeferred) {
		if err := d.deferredDelete(ctx, agent, deleteFiles, removeBranch, softDelete, deletedAt); err != nil {
			return err
		}
		d.clearCloudRunNative(ctx, agent)
		return nil
	}
	if err != nil {
		if refused, ok := deleteRunMismatch(err, agent.RunID); ok {
			d.log.Warn("Dispatcher: broker holds a different run than the hub recorded; nothing was deleted",
				"agent_id", agent.ID, "agent", agent.Slug, "broker_id", agent.RuntimeBrokerID,
				"hub_run_id", refused.RequestedRunID, "broker_run_id", refused.CurrentRunID)
		}
		return err
	}
	if err := d.deletePreviousRuns(ctx, agent, endpoint, opts); err != nil {
		return err
	}
	// A confirmed delete of every run: the recorded native decision is
	// removed.
	d.clearCloudRunNative(ctx, agent)
	return nil
}

// deletePreviousRuns deletes the runtime entries of the agent's previous
// runs, after its current run's delete succeeded (ptone/scion#3097). A
// start or restart records its new run before the broker call, so a delete
// claimed while that call is in flight names the new run; when the start
// never lands (it fails, or the delete cancels it), the previous entry
// still carries the previous run and the current-run delete misses it.
// agent.PreviousRunIDs lists every run not yet settled (see
// store.Agent.PreviousRunIDs); the delete engine passes its claim
// snapshot, so a later start cannot change the list.
//
// Each delete is the current-run delete with only the run changed (opts
// carries everything else, including the files flags, so the previous
// run's files are deleted or kept exactly as the current run's are, and
// the delete engine's notAfter, so the broker refuses a late previous-run
// delete with 409 stale_dispatch as it does the current run's,
// ptone/scion#2906), and
// is always run-scoped, never by name, so it cannot remove a same-name
// successor. Newest run first. A run with no entry is the broker's 404,
// which counts as success, and so is the broker's refusal because another
// run holds the name (ErrDeleteRunMismatch, ptone/scion#3080): that is
// expected here, since the current run may still hold it. Any other error
// stops and is returned, and the caller's failure handling applies as for
// the current-run delete.
//
// notAfter is computed once per dispatch (by the engine, or by the
// executing node for an intent), not per run, so a loop over many previous
// runs that outlasts it has its later deletes refused as stale even while
// the engine's lease is still being renewed. That is safe and self-healing:
// the engine abandons the claim without finalizing, and a retry re-claims
// with a fresh deadline (runs already deleted are then the broker's 404).
//
// The empty-RunID guard is defensive: a stored list implies a run ID
// (SetAgentRunID always writes one, and a settle to "" clears the list),
// but a delete with no run ID resolves by name and already covers every
// run, so a run-scoped repeat would add nothing.
func (d *HTTPAgentDispatcher) deletePreviousRuns(ctx context.Context, agent *store.Agent, endpoint string, opts DeleteAgentOptions) error {
	if agent.RunID == "" {
		return nil
	}
	for i := len(agent.PreviousRunIDs) - 1; i >= 0; i-- {
		prev := agent.PreviousRunIDs[i]
		if prev == "" || prev == agent.RunID {
			continue
		}
		d.log.Info("Dispatcher: deleting a previous run of the agent",
			"agent_id", agent.ID, "agent", agent.Slug, "run_id", agent.RunID, "previous_run_id", prev)
		prevOpts := opts
		prevOpts.RunID = prev
		err := d.client.DeleteAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, prevOpts)
		if errors.Is(err, ErrLifecycleDeferred) {
			// Hand the remaining runs to the owning node, whose delete
			// names them (its repeat of the current run is a 404). ctx
			// still carries the engine's fence, so the intent records the
			// claim and the owning node re-fences it (ptone/scion#2906).
			rest := *agent
			rest.PreviousRunIDs = append([]string(nil), agent.PreviousRunIDs[:i+1]...)
			return d.deferredDelete(ctx, &rest, opts.DeleteFiles, opts.RemoveBranch, opts.SoftDelete, opts.DeletedAt)
		}
		if errors.Is(err, ErrDeleteRunMismatch) {
			d.log.Debug("Dispatcher: previous run has no entry; another run holds the name",
				"agent_id", agent.ID, "agent", agent.Slug, "previous_run_id", prev, "error", err)
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to delete previous run %s of agent %s: %w", prev, agent.Slug, err)
		}
	}
	return nil
}

// AttachmentIssuer issues the download capabilities of a message's attachment
// plan for one dispatch attempt to recipient on broker brokerID
// (ptone/scion#4596). The hub's attachmentDelivery implements it.
type AttachmentIssuer interface {
	Issue(ctx context.Context, recipient *store.Agent, brokerID string, plan []messages.AttachmentPlanEntry) []messages.WireAttachment
}

// SetAttachmentIssuer installs the attachment capability issuer.
func (d *HTTPAgentDispatcher) SetAttachmentIssuer(i AttachmentIssuer) {
	d.attachmentIssuer = i
}

// DispatchAgentMessage sends a message to an agent on the runtime broker.
func (d *HTTPAgentDispatcher) DispatchAgentMessage(ctx context.Context, agent *store.Agent, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error {
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return err
	}
	// Flat placement backstop (requirePinnedPlacement): first after the
	// assignment check, before any store write or broker call.
	if err := d.placementBackstop(ctx, agent); err != nil {
		return err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)

	// Keep the unmodified caller StructuredMessage for cross-node forwarding:
	// legacyAttachmentCopy is not idempotent, so forwarding the original lets
	// the owning hub apply legacyAttachmentCopy and issue capabilities once.
	origStructuredMsg := structuredMsg

	// Fresh capabilities on every attempt, retries included, from the plan
	// the render site stored on the message (ptone/scion#4596).
	// Under the legacy envelope (no rendered text) the plan is applied to
	// the copy sent, never to the caller's message.
	structuredMsg = legacyAttachmentCopy(structuredMsg)
	if d.attachmentIssuer != nil && structuredMsg != nil && len(structuredMsg.AttachmentPlan) > 0 {
		ctx = withDispatchAttachments(ctx, d.attachmentIssuer.Issue(ctx, agent, agent.RuntimeBrokerID, structuredMsg.AttachmentPlan))
		if r, ok := d.attachmentIssuer.(interface{ InboxRetentionDays() int }); ok {
			ctx = withDispatchRetention(ctx, r.InboxRetentionDays())
		}
	}

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return err
	}

	err = d.client.MessageAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, message, interrupt, structuredMsg)
	if errors.Is(err, errMessageForward) {
		if crossNodeForwardDisabled(ctx) {
			// Already executing a forwarded broker_dispatch row on the owning
			// hub; never insert a nested forward row if the local socket
			// dropped between claim and send.
			return ErrMessageDeferred
		}
		if d.events != nil && d.commandBus != nil {
			return d.deferredMessage(ctx, agent, message, interrupt, origStructuredMsg)
		}
	}
	return err
}

// DispatchAgentInterrupt sends a message-free interrupt request to the agent's
// assigned runtime broker.
func (d *HTTPAgentDispatcher) DispatchAgentInterrupt(ctx context.Context, agent *store.Agent, cancelStatusRelay bool) error {
	if agent.RuntimeBrokerID == "" {
		return fmt.Errorf("%w: agent %s has no assigned runtime broker", agentinterrupt.ErrBrokerUnavailable, agent.Slug)
	}
	if err := d.placementBackstop(ctx, agent); err != nil {
		return err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)
	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return fmt.Errorf("%w: %w", agentinterrupt.ErrBrokerUnavailable, err)
	}
	ic, ok := d.client.(interruptBrokerClient)
	if !ok {
		return fmt.Errorf("%w: runtime broker client does not support interrupt", agentinterrupt.ErrBrokerUnavailable)
	}
	return ic.InterruptAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, cancelStatusRelay)
}

type noCrossNodeForwardKey struct{}

// withNoCrossNodeForward marks ctx as executing a forwarded broker_dispatch
// row on the owning hub so DispatchAgentMessage never inserts a nested forward.
func withNoCrossNodeForward(ctx context.Context) context.Context {
	return context.WithValue(ctx, noCrossNodeForwardKey{}, true)
}

func crossNodeForwardDisabled(ctx context.Context) bool {
	v, _ := ctx.Value(noCrossNodeForwardKey{}).(bool)
	return v
}

// messageDispatchWaitTimeout is the rolling wait window for deferredMessage;
// defaults to dispatchRollingTimeout (90s) and is a var so tests can exercise
// the ErrDispatchFailed rolling-timeout path with a live caller ctx.
var messageDispatchWaitTimeout = dispatchRollingTimeout

// messageDispatchMaxClockSkewMargin caps the safety margin subtracted from
// broker_dispatch.deadline_at so small hub clock skew does not cause the owning
// hub to deliver after the originating waiter already timed out.
const messageDispatchMaxClockSkewMargin = time.Second

func messageDispatchDeadline(dl time.Time, now time.Time) time.Time {
	rem := dl.Sub(now)
	if rem <= 0 {
		return dl
	}
	if messageDispatchWaitTimeout > 0 && rem > messageDispatchWaitTimeout {
		rem = messageDispatchWaitTimeout
		dl = now.Add(rem)
	}
	margin := rem / 5
	if margin > messageDispatchMaxClockSkewMargin {
		margin = messageDispatchMaxClockSkewMargin
	}
	return dl.Add(-margin)
}

// dispatchClockNow returns the shared database clock via store.DBNow when
// available so cross-node broker_dispatch deadlines are anchored to one clock
// across HA hub replicas, falling back to fallback when DBNow is unavailable.
func dispatchClockNow(ctx context.Context, st store.Store, fallback time.Time) time.Time {
	if st != nil {
		if dbNow, err := st.DBNow(ctx); err == nil && !dbNow.IsZero() {
			return dbNow
		}
	}
	return fallback
}

// deferredMessage forwards a message to the hub replica that owns the target
// broker's control channel via a durable broker_dispatch row (op "message")
// and a tiny scion_broker_cmd NOTIFY wakeup, then waits synchronously for the
// owning hub to finish (ptone/scion#9944).
//
// Caller-timeout safety: on context.DeadlineExceeded or ErrDispatchFailed,
// deferredMessage re-reads the dispatch row once (in case the completion event
// raced the timeout) and otherwise returns ErrBrokerTimeout — never
// ErrMessageDeferred — so dispatchWithBrokerRetry does not retry and insert a
// second broker_dispatch row while the owning hub may still be executing.
func (d *HTTPAgentDispatcher) deferredMessage(
	ctx context.Context,
	agent *store.Agent,
	message string,
	interrupt bool,
	structuredMsg *messages.StructuredMessage,
) error {
	if d.events == nil || d.commandBus == nil {
		return fmt.Errorf("cross-node message dispatch not available: events or command bus not configured")
	}

	// Compute the bounded relative remaining budget on the originating hub's
	// own clock, capped by messageDispatchWaitTimeout (the waiter's rolling
	// window) and reduced by a small safety margin.
	localNow := time.Now()
	effectiveDL := localNow.Add(messageDispatchWaitTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(effectiveDL) {
		effectiveDL = dl
	}
	adjusted := messageDispatchDeadline(effectiveDL, localNow)
	remaining := adjusted.Sub(localNow)

	// Derive MessageID strictly from ctx (matching the local broker wire path).
	msgID := dispatchMessageIDFromContext(ctx)
	args := &MessageDispatchArgs{
		MessageID:     msgID,
		Message:       message,
		Interrupt:     interrupt,
		StructuredMsg: structuredMsg,
	}
	if remaining > 0 {
		if ms := remaining.Milliseconds(); ms > 0 {
			args.TimeoutMS = ms
		}
	}
	if structuredMsg != nil {
		args.StoredMessageID = structuredMsg.StoredMessageID
		if len(structuredMsg.AttachmentPlan) > 0 {
			args.AttachmentPlan = append([]messages.AttachmentPlanEntry(nil), structuredMsg.AttachmentPlan...)
		}
	}

	argsJSON, err := MarshalDispatchArgs(args)
	if err != nil {
		return fmt.Errorf("marshal message dispatch args: %w", err)
	}

	dispatchID := uuid.NewString()

	// 1. Subscribe BEFORE writing intent so we don't miss the completion event.
	eventCh, unsub := d.events.Subscribe("broker.dispatch." + dispatchID + ".done")

	// 2. Insert the durable intent row, anchored to the shared DB clock when
	//    available so clock skew between hub replicas does not shift
	//    deadline_at, and always bounded by the waiter's rolling window.
	anchorNow := dispatchClockNow(ctx, d.store, localNow)
	deadlineAt := anchorNow.Add(remaining)
	dispatch := &store.BrokerDispatch{
		ID:         dispatchID,
		BrokerID:   agent.RuntimeBrokerID,
		AgentID:    agent.ID,
		AgentSlug:  agent.Slug,
		ProjectID:  agent.ProjectID,
		Op:         brokerDispatchOpMessage,
		Args:       argsJSON,
		DeadlineAt: &deadlineAt,
	}
	setBrokerDispatchInitiator(ctx, dispatch)
	if err := d.store.InsertBrokerDispatch(ctx, dispatch); err != nil {
		unsub()
		return fmt.Errorf("insert message dispatch intent: %w", err)
	}
	if rec := d.dispatchMetrics; rec != nil {
		rec.IncPublished(ctx, 1, attribute.String("op", brokerDispatchOpMessage))
	}

	// 3. Best-effort NOTIFY wakeup (carries only {broker_id, kind}, never args).
	if err := d.commandBus.SignalBrokerCmd(ctx, agent.RuntimeBrokerID); err != nil {
		d.log.Warn("deferredMessage: signal failed (durable intent is backstop)",
			"brokerID", agent.RuntimeBrokerID, "dispatchID", dispatchID, "error", err)
	}

	// 4. Wait synchronously for the owning hub to complete, bounded by ctx and
	//    messageDispatchWaitTimeout.
	result, err := waitForDispatchDone(ctx, eventCh, unsub, d.store, dispatchID, messageDispatchWaitTimeout)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDispatchFailed) {
			// Bounded re-read: if the owning hub finished right as the deadline
			// expired, report the authoritative DB outcome instead of a 504.
			finCtx, finCancel := finalizationContext(ctx)
			row, rerr := d.store.GetBrokerDispatch(finCtx, dispatchID)
			finCancel()
			if rerr == nil && row != nil {
				if row.State == store.DispatchStateDone {
					return nil
				}
				if row.State == store.DispatchStateFailed {
					derr := dispatchFailureError(row)
					if errors.Is(derr, context.DeadlineExceeded) {
						return ErrBrokerTimeout
					}
					return derr
				}
			}
			return ErrBrokerTimeout
		}
		return err
	}
	if result.State == store.DispatchStateFailed {
		derr := dispatchFailureError(result)
		if errors.Is(derr, context.DeadlineExceeded) {
			return ErrBrokerTimeout
		}
		return derr
	}
	return nil
}

// DispatchAgentKeys implements agentkeys.Dispatcher: it looks up the target
// broker's endpoint (the same store lookup DispatchAgentMessage already
// performs via getBrokerEndpoint — the only store access this method
// performs), builds the internal agentkeys.BrokerRequest from target plus
// this call's own operationID/executeBefore/keys arguments, and hands it to
// the configured broker client's agentkeys.BrokerClient implementation. It
// does not re-resolve or re-authorize target: the caller (task 2.2's
// ExecuteAgentKeys) passes the already-resolved, already-authorized facts it
// gathered, per .design/agent-keys-contract.md §4.4.
//
// If the configured client does not implement agentkeys.BrokerClient (a
// wiring defect, not a runtime condition — every production client this task
// ships does), or the broker endpoint lookup itself fails, this is reported
// as agentkeys.ErrNotDispatched: both failures are proven, Hub-side, before
// any request could have reached a broker.
func (d *HTTPAgentDispatcher) DispatchAgentKeys(ctx context.Context, target agentkeys.Target, operationID string, executeBefore time.Time, keys string) (agentkeys.BrokerResult, error) {
	// Flat placement backstop, first: target is not an agent, so the row
	// is loaded and checked, and target must name the agent's current
	// Runtime Broker. Every failure is proven Hub-side, before anything is
	// built or sent (agentkeys.ErrNotDispatched).
	if err := d.keysPlacementBackstop(ctx, target); err != nil {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: %w", agentkeys.ErrNotDispatched, err)
	}
	// Fail closed on a missing or already-past deadline before spending a
	// network round trip on it: BrokerRequest.ExecuteBefore's doc requires a
	// zero value to fail closed, and contract §4.3 lists "the Hub's own
	// pre-send check found ExecuteBefore already past" as an ErrNotDispatched
	// source. The broker enforces this independently at admission (task
	// 1.1) — this is a cheap, redundant guard, not a substitute for that.
	if executeBefore.IsZero() || !time.Now().Before(executeBefore) {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: execute-before deadline is zero or already past", agentkeys.ErrNotDispatched)
	}
	// An empty operationID would make decodeBrokerKeysResponse's success-path
	// echo check ("OperationID == expectedOperationID") vacuous — an empty
	// echo would satisfy an empty expectation, silently discarding the audit
	// correlation the echo check exists to enforce. The operation ID is a
	// mandatory body field per contract §4.1; a caller (task 2.2) always
	// mints one before calling this method, so an empty value here is a
	// caller bug, proven before any request could be built.
	if operationID == "" {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: operation ID is required", agentkeys.ErrNotDispatched)
	}
	// An empty AgentSlug builds a path like "/api/v1/agents//keys": the
	// broker's mux would answer with a path-clean redirect, which keysClient
	// correctly does not follow, so this would otherwise surface as an
	// uncertain "may have run" outcome for a request that never reached a
	// handler. An empty AgentID, ProjectID or RuntimeBrokerID are caller bugs
	// too — task 2.2 always passes these fields from an already-resolved
	// *store.Agent — and are proven-empty before any request is built, the
	// same standard as the deadline and operation-ID guards above. Checking
	// RuntimeBrokerID here too (rather than only implicitly via the
	// getBrokerEndpoint call below) fails fast and avoids an unnecessary
	// store read for an already-known-invalid target. This is an
	// input-shape check, not re-resolution or re-authorization of target, so
	// it does not conflict with the "Dispatcher does not re-resolve" rule in
	// contract §4.4.
	if target.AgentSlug == "" || target.AgentID == "" || target.ProjectID == "" || target.RuntimeBrokerID == "" {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: target agent slug, agent ID, project ID and runtime broker ID are all required", agentkeys.ErrNotDispatched)
	}

	keysClient, ok := d.client.(agentkeys.BrokerClient)
	if !ok {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: configured broker client does not support keys dispatch", agentkeys.ErrNotDispatched)
	}

	endpoint, err := d.getBrokerEndpoint(ctx, target.RuntimeBrokerID)
	if err != nil {
		return agentkeys.BrokerResult{}, fmt.Errorf("%w: %w", agentkeys.ErrNotDispatched, err)
	}

	ctx = withRecordedRuntime(ctx, target.Runtime)
	req := agentkeys.BrokerRequest{
		ProjectID:     target.ProjectID,
		AgentID:       target.AgentID,
		OperationID:   operationID,
		ExecuteBefore: executeBefore.UTC(),
		Keys:          keys,
	}
	return keysClient.ExecuteKeys(ctx, target.RuntimeBrokerID, endpoint, target.AgentSlug, req)
}

// DispatchAgentLogs retrieves agent.log content from the runtime broker.
func (d *HTTPAgentDispatcher) DispatchAgentLogs(ctx context.Context, agent *store.Agent, tail int) (string, error) {
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return "", err
	}
	// Flat placement backstop (requirePinnedPlacement): first after the
	// assignment check, before any store write or broker call.
	if err := d.placementBackstop(ctx, agent); err != nil {
		return "", err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return "", err
	}

	return d.client.GetAgentLogs(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, tail)
}

// DispatchAgentExec executes a command in an agent on the runtime broker.
func (d *HTTPAgentDispatcher) DispatchAgentExec(ctx context.Context, agent *store.Agent, command []string, timeout int) (string, int, error) {
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return "", 0, err
	}
	// Flat placement backstop (requirePinnedPlacement): first after the
	// assignment check, before any store write or broker call.
	if err := d.placementBackstop(ctx, agent); err != nil {
		return "", 0, err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return "", 0, err
	}

	return d.client.ExecAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, command, timeout)
}

// DispatchCheckAgentPrompt checks if an agent has a non-empty prompt.md file.
func (d *HTTPAgentDispatcher) DispatchCheckAgentPrompt(ctx context.Context, agent *store.Agent) (bool, error) {
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return false, err
	}
	// Flat placement backstop (requirePinnedPlacement): first after the
	// assignment check, before any store write or broker call.
	if err := d.placementBackstop(ctx, agent); err != nil {
		return false, err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return false, err
	}

	hasPrompt, err := d.client.CheckAgentPrompt(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID)
	if errors.Is(err, ErrLifecycleDeferred) {
		return d.deferredCheckPrompt(ctx, agent)
	}
	return hasPrompt, err
}

// deferredCheckPrompt handles a cross-node check_prompt via durable dispatch.
func (d *HTTPAgentDispatcher) deferredCheckPrompt(ctx context.Context, agent *store.Agent) (bool, error) {
	result, err := d.deferredDataOpResult(ctx, agent, "check_prompt", &CheckPromptDispatchArgs{})
	if err != nil {
		return false, err
	}
	var cr CheckPromptResult
	if result.Result != "" {
		if err := json.Unmarshal([]byte(result.Result), &cr); err != nil {
			return false, fmt.Errorf("unmarshal check_prompt result: %w", err)
		}
	}
	return cr.HasPrompt, nil
}

// =============================================================================
// injectModelEnv sets SCION_MODEL in env from the agent's applied config model,
// if a model is configured and the key is not already present in env.
// env must be non-nil.
func injectModelEnv(env map[string]string, cfg *store.AgentAppliedConfig) {
	if cfg == nil || cfg.Model == "" {
		return
	}
	if _, ok := env["SCION_MODEL"]; !ok {
		env["SCION_MODEL"] = cfg.Model
	}
}

// effectiveThinkingLevel applies P2 precedence (ptone/scion#10674):
// explicit request thinking level > alias thinking level > project/template/hub
// default thinking level.
func effectiveThinkingLevel(ac *store.AgentAppliedConfig) *int {
	if ac == nil {
		return nil
	}
	if ac.ModelThinkingLevel == nil || thinkingLevelExplicit(ac) {
		return ac.ThinkingLevel
	}
	return ac.ModelThinkingLevel
}

// thinkingLevelExplicit reports whether the requester explicitly set a thinking
// level. CreateInputs.ThinkingLevel is the record of explicit input (set from
// the request at create, updated by PATCH and reincarnate patches). A legacy
// agent with no CreateInputs treats any stored level as explicit.
func thinkingLevelExplicit(ac *store.AgentAppliedConfig) bool {
	if ac.CreateInputs == nil {
		return ac.ThinkingLevel != nil
	}
	return ac.CreateInputs.ThinkingLevel != nil
}

// injectThinkingLevelEnv sets SCION_THINKING_LEVEL in env from the agent's
// applied config, if an effective thinking level is configured and the key is
// not already present in env. Mirrors the SCION_MODEL injector above and must
// be called from exactly the same dispatch sites — a site that injects one and
// not the other reproduces the annotation-drop bug on that path only, silently.
// env must be non-nil.
//
// The env var is the terminal hop for thinking level: pkg/agent/run.go reads
// SCION_THINKING_LEVEL from opts.Env under an "if not already set" guard, so a
// hub-supplied value wins and this fix works against already-deployed brokers
// without a wire-field change.
func injectThinkingLevelEnv(env map[string]string, cfg *store.AgentAppliedConfig) {
	level := effectiveThinkingLevel(cfg)
	if level == nil {
		return
	}
	if _, ok := env["SCION_THINKING_LEVEL"]; !ok {
		env["SCION_THINKING_LEVEL"] = strconv.Itoa(*level)
	}
}

// Cross-node lifecycle dispatch (B4-2)
// =============================================================================

// isStartTerminal returns true for terminal phases of a start/restart op.
// error and halted end it as a failure.
func isStartTerminal(phase string) bool {
	return phase == "running" || phase == "error" || phase == "halted"
}

// isStopTerminal returns true for terminal phases of a stop op.
func isStopTerminal(phase string) bool {
	return phase == "stopped" || phase == "error" || phase == "halted"
}

// deferredStart handles a cross-node agent start: subscribe → write intent →
// signal → wait for the terminal phase. Called when client.StartAgent returns
// ErrLifecycleDeferred (broker not locally connected).
//
// When the owner accepted the start as an asynchronous launch, its row's
// result carries the launch and it is returned (ptone/scion#4669); the
// wait ended on the row, not on the agent's phase. A wait that ended on
// the phase, or an owner that ran the start synchronously, returns nil.
func (d *HTTPAgentDispatcher) deferredStart(ctx context.Context, agent *store.Agent, args *StartDispatchArgs) (*StartDispatchResult, error) {
	res, err := d.deferredLifecycleResult(ctx, agent, "start", args, isStartTerminal)
	if err := d.deferredLaunchGuardError(ctx, agent, "deferredStart", err); err != nil {
		return nil, err
	}
	if res.Launch != nil {
		return &StartDispatchResult{Launch: res.Launch}, nil
	}
	agent.ContainerStatus = res.ContainerStatus
	return nil, nil
}

// deferredStop handles a cross-node agent stop.
func (d *HTTPAgentDispatcher) deferredStop(ctx context.Context, agent *store.Agent) error {
	// The intent pins the run this stop was dispatched for, so the owning
	// node stops that run even if the row's run ID moves on before it
	// drains the intent (ptone/scion#2550).
	return d.deferredLifecycle(ctx, agent, "stop", &StopDispatchArgs{RunID: agent.RunID}, isStopTerminal)
}

// deferredRestart handles a cross-node agent restart.
func (d *HTTPAgentDispatcher) deferredRestart(ctx context.Context, agent *store.Agent, priorStatus *api.PriorStatus) error {
	res, err := d.deferredLifecycleResult(ctx, agent, "restart", &RestartDispatchArgs{PriorStatus: priorStatus}, isStartTerminal)
	if err := d.deferredLaunchGuardError(ctx, agent, "deferredRestart", err); err != nil {
		return err
	}
	agent.ContainerStatus = res.ContainerStatus
	return nil
}

// deferredDelete handles a cross-node agent delete: subscribe → write intent →
// signal → wait for the dispatch row to reach terminal state. The intent
// pins agent's run and previous runs as they are now (DeleteDispatchArgs),
// so the owning node deletes those even if the row's run moves on before
// it drains the intent (ptone/scion#2550). Delete is
// idempotent: 404 from the owner is treated as success. The exception is
// the broker's refusal because another run holds the name
// (ErrDeleteRunMismatch, ptone/scion#3080): the executing node fails the
// row with the broker's answer recorded, and it is returned here as the
// same *DeleteRunMismatchError a direct dispatch returns.
func (d *HTTPAgentDispatcher) deferredDelete(ctx context.Context, agent *store.Agent, deleteFiles, removeBranch, softDelete bool, deletedAt time.Time) error {
	args := &DeleteDispatchArgs{
		DeleteFiles:    deleteFiles,
		RemoveBranch:   removeBranch,
		SoftDelete:     softDelete,
		DeletedAt:      deletedAt,
		RunID:          agent.RunID,
		PreviousRunIDs: agent.PreviousRunIDs,
		PurgeRetained:  purgeRetainedFrom(ctx),
		Force:          api.IsForceDeleteFromContext(ctx),
		CaptureHold:    captureHoldFrom(ctx),
		// The target lets the executing node send the delete even after
		// the agent row is gone, as after a project delete
		// (ptone/scion#3665).
		Target: &DeleteIntentTarget{
			BrokerID:  agent.RuntimeBrokerID,
			ProjectID: agent.ProjectID,
			Slug:      agent.Slug,
			Runtime:   agent.Runtime,
			Pin:       deleteIntentPinOf(agent),
		},
	}
	// An engine delete records its claim, not its notAfter: the executing
	// node checks the claim is still live and computes notAfter when it
	// actually sends (ptone/scion#2906). Any other delete records a
	// notAfter fixed now (ptone/scion#3674), or keeps the one it is already
	// executing under when the executing node defers it again.
	fence, ok := deleteDispatchFenceFrom(ctx)
	switch {
	case ok && fence.claim != 0:
		args.Claim = fence.claim
	case ok && !fence.notAfter.IsZero():
		args.NotAfter = fence.notAfter
	default:
		args.NotAfter = claimlessDeleteNotAfter(deleteClock())
	}
	return deferredDeleteError(d.deferredDataOp(ctx, agent, "delete", args))
}

// deferredDeleteError rebuilds the refusal of a cross-node delete
// (*DeleteRunMismatchError) from the failed dispatch row's broker error:
// the executing node fails the row only for the refusal, not for a plain
// 404 (deleteAgentError). The requested run is the one the broker names
// (api.BrokerErrorDetailRunID): the executing node sends the intent's run
// (DeleteDispatchArgs.RunID, ptone/scion#2550), or, for a legacy intent
// with no run, the run of the row it re-read, which may differ from this
// node's copy. Any other error,
// including a run-mismatch 404 that does not refuse, is returned unchanged.
func deferredDeleteError(err error) error {
	if err == nil || errors.Is(err, ErrDeleteRunMismatch) {
		return err
	}
	var se *brokerStatusError
	if !errors.As(err, &se) {
		return err
	}
	requested, _ := se.brokerErrorDetails()[api.BrokerErrorDetailRunID].(string)
	if refused, ok := deleteRunMismatch(err, requested); ok {
		return refused
	}
	return err
}

// deferredDataOp is the common flow for cross-node ops that return a result
// via the dispatch row (delete, finalize_env, check_prompt, create):
//  1. Subscribe to broker.dispatch.<id>.done BEFORE writing intent
//  2. InsertBrokerDispatch with serialized args
//  3. Best-effort SignalBrokerCmd
//  4. waitForDispatchDone (reads result from the DB row — authoritative)
func (d *HTTPAgentDispatcher) deferredDataOp(
	ctx context.Context,
	agent *store.Agent,
	op string,
	args interface{},
) error {
	_, err := d.deferredDataOpResult(ctx, agent, op, args)
	return err
}

// deferredDataOpResult is like deferredDataOp but returns the completed
// dispatch row so callers can read the result JSON.
func (d *HTTPAgentDispatcher) deferredDataOpResult(
	ctx context.Context,
	agent *store.Agent,
	op string,
	args interface{},
) (*store.BrokerDispatch, error) {
	if d.events == nil || d.commandBus == nil {
		return nil, fmt.Errorf("cross-node dispatch not available: events or command bus not configured")
	}

	dispatchID := uuid.NewString()

	// 1. Subscribe BEFORE writing intent so we don't miss events.
	eventCh, unsub := d.events.Subscribe("broker.dispatch." + dispatchID + ".done")

	// 2. Serialize args and insert the durable intent row.
	argsJSON, err := MarshalDispatchArgs(args)
	if err != nil {
		unsub()
		return nil, fmt.Errorf("marshal dispatch args: %w", err)
	}

	dispatch := &store.BrokerDispatch{
		ID:        dispatchID,
		BrokerID:  agent.RuntimeBrokerID,
		AgentID:   agent.ID,
		AgentSlug: agent.Slug,
		ProjectID: agent.ProjectID,
		Op:        op,
		Args:      argsJSON,
	}
	setBrokerDispatchInitiator(ctx, dispatch)
	if err := d.store.InsertBrokerDispatch(ctx, dispatch); err != nil {
		unsub()
		return nil, fmt.Errorf("insert dispatch intent: %w", err)
	}
	if rec := d.dispatchMetrics; rec != nil {
		rec.IncPublished(ctx, 1, attribute.String("op", op))
	}

	// 3. Best-effort signal.
	if err := d.commandBus.SignalBrokerCmd(ctx, agent.RuntimeBrokerID); err != nil {
		d.log.Warn("deferredDataOp: signal failed (durable intent is backstop)",
			"op", op, "brokerID", agent.RuntimeBrokerID, "error", err)
	}

	// 4. Wait for completion — reads result from the DB row (authoritative).
	// Delete operations use a shorter timeout (dispatchDeleteTimeout) since
	// they are lightweight broker-side operations and should not block the
	// caller for 90 seconds — unless the caller passed an explicit budget
	// with withDeleteWaitBudget (the delete engine, design ptone/scion#2483
	// §2.3.1), which then is the wait's only deadline.
	var timeoutOverrides []time.Duration
	if op == "delete" {
		timeoutOverrides = append(timeoutOverrides, deleteWaitTimeoutFn(ctx))
	}
	result, err := waitForDispatchDone(ctx, eventCh, unsub, d.store, dispatchID, timeoutOverrides...)
	if err != nil {
		return nil, err
	}
	if result.State == store.DispatchStateFailed {
		if op == "delete" && staleDeleteDispatchFromText(result.Error) {
			// Refused as stale on the executing node: nothing was done.
			return nil, fmt.Errorf("dispatch %s failed: %w (%s)", op, errStaleDeleteDispatch, result.Error)
		}
		return nil, dispatchFailureError(result)
	}
	return result, nil
}

// deferredLifecycle is the common flow for cross-node start/stop/restart:
//  1. Mint the dispatch ID, then subscribe to agent.<id>.status and
//     broker.dispatch.<dispatchID>.done BEFORE writing intent, so no event
//     for the row can be missed and the row cannot be terminal yet
//  2. InsertBrokerDispatch with serialized resolved args
//  3. Best-effort SignalBrokerCmd (the row is durable; reconnect-drain backstop)
//  4. waitForLifecycleOutcome: nil on the op's success phase; the row's
//     failure (the broker's typed error when recorded) once the row fails;
//     ErrDispatchFailed on timeout; a generic error on an error phase with
//     no failed row
func (d *HTTPAgentDispatcher) deferredLifecycle(
	ctx context.Context,
	agent *store.Agent,
	op string,
	args interface{},
	terminal func(string) bool,
) error {
	_, err := d.deferredLifecycleResult(ctx, agent, op, args, terminal)
	return err
}

// deferredLifecycleResult is deferredLifecycle that also returns the done
// row's decoded result (zero when the wait ended before the row was done,
// or on error).
func (d *HTTPAgentDispatcher) deferredLifecycleResult(
	ctx context.Context,
	agent *store.Agent,
	op string,
	args interface{},
	terminal func(string) bool,
) (LifecycleDispatchResult, error) {
	var none LifecycleDispatchResult
	if d.events == nil || d.commandBus == nil {
		return none, fmt.Errorf("cross-node dispatch not available: events or command bus not configured")
	}

	dispatchID := uuid.NewString()

	// 1. Subscribe BEFORE writing intent so we don't miss events. Keep the
	//    subscription open through step 5 so waitForLifecycleResult can observe
	//    broker.dispatch.<dispatchID>.done if the agent reported running before
	//    the owner finished settling the row (ptone/scion#6837).
	eventCh, unsub := d.events.Subscribe("agent."+agent.ID+".status", "broker.dispatch."+dispatchID+".done")
	defer unsub()

	// 2. Serialize args and insert the durable intent row.
	argsJSON, err := MarshalDispatchArgs(args)
	if err != nil {
		return none, fmt.Errorf("marshal dispatch args: %w", err)
	}

	dispatch := &store.BrokerDispatch{
		ID:        dispatchID,
		BrokerID:  agent.RuntimeBrokerID,
		AgentID:   agent.ID,
		AgentSlug: agent.Slug,
		ProjectID: agent.ProjectID,
		Op:        op,
		Args:      argsJSON,
	}
	setBrokerDispatchInitiator(ctx, dispatch)
	if err := d.store.InsertBrokerDispatch(ctx, dispatch); err != nil {
		return none, fmt.Errorf("insert dispatch intent: %w", err)
	}
	if rec := d.dispatchMetrics; rec != nil {
		rec.IncPublished(ctx, 1, attribute.String("op", op))
	}

	// 3. Best-effort signal — the row is the durable intent; reconnect-drain
	//    is the backstop if the signal is missed or no node owns the broker.
	if err := d.commandBus.SignalBrokerCmd(ctx, agent.RuntimeBrokerID); err != nil {
		d.log.Warn("deferredLifecycle: signal failed (durable intent is backstop)",
			"op", op, "brokerID", agent.RuntimeBrokerID, "error", err)
	}

	// 4. Wait for the outcome.
	if err := waitForLifecycleOutcome(ctx, eventCh, func() {}, d.store, dispatchID, op, terminal); err != nil {
		return none, err
	}
	// 5. Carry the owner's dispatch warnings into this request's collector
	//    (ptone/scion#3456, ptone/scion#6837). For start/restart, wait briefly
	//    (bounded) for the owner to settle the dispatch row if the agent's
	//    running status arrived first.
	if op == "start" || op == "restart" {
		res := waitForLifecycleResult(ctx, eventCh, d.store, dispatchID)
		addDispatchWarnings(ctx, res.Warnings...)
		return res, nil
	}
	if row, err := d.store.GetBrokerDispatch(ctx, dispatchID); err == nil && row.State == store.DispatchStateDone {
		res := decodeLifecycleResult(row.Result)
		addDispatchWarnings(ctx, res.Warnings...)
		return res, nil
	}
	return none, nil
}

// startSecretResolveOpts builds the resolve options for a start-time
// secret resolution. resolveSecrets, resolveAsNeededForKeys and the start
// and restart launch selection (selectDeliverySecrets) all use it, so they
// authorize a user-scope secret the same way. It returns nil when no
// authorization service is configured; nothing is then resolved through
// the progeny path and the owner path is unchecked.
//
// Two user-scope paths are checked, both for one synthetic identity built
// from the agent's stored role, scopes and ancestry:
//
// The progeny path (an agent created by another agent: ancestry of more
// than one entry). Each progeny candidate must be user-scope (any non-user
// scope fails closed) and pass secret.use with ActionUse on
// userSecretResource, the same decision the runtime read (check 8) makes.
// Its step 10 applies the user-scope secret parent ceiling
// (EvaluateUserSecretParentCeiling), including unrecorded-hop denial (S3a),
// intermediate agent secret.use (S3d), terminal user project admission
// (S4a) and secret.use access constraints (S4b), and the owner binding at
// the head of the ancestry (S7, S8); Decide also applies the agent's own
// scopes (project:secret:read) and access constraints for secret.use.
//
// The owner path (the user scope of agent.OwnerID, resolved directly; for an
// agent created by a user, OwnerID is that user). It used to have no check.
// Now a row shared with progeny (AllowProgeny) must pass the user-scope
// secret parent ceiling (EvaluateUserSecretParentCeiling, the evaluator the
// runtime read's step 10 runs) when the agent's chain has recorded
// provenance: the chain and its terminal user (S1-S4c), the terminal
// user's secret.use access constraints (S4b) and the owner binding at the
// head of the ancestry (S7, S8). The full Decide is not used here: it would
// also require the agent's own project:secret:read scope, which only the
// full role carries, and owner-path delivery has never depended on the
// agent's role. For the same reason the agent's own access constraints
// (Decide steps 7b and 7c) are not applied here, while the runtime read
// applies them. The boundary of this check:
//   - a row not shared with progeny is not held to it. The runtime read
//     never returns such a row (sharing_disabled), so there is no read to
//     agree with, and injecting a user's own secrets into that user's
//     agents is how they reach an agent (see the chain rule below);
//   - a chain without recorded provenance is unchanged (the read applies the
//     progeny rule to it, not the ceiling);
//   - an agent with no stored ancestry is unchanged;
//   - a chain lookup error rejects the row (fail closed).
//
// A row not shared with progeny is held to the owner material chain rule
// instead (ownerMaterialGate, start_owner_material_chain.go): it is
// delivered only when the agent's recorded chain ends at the row's owner
// and its ancestry starts there, so an agent whose authority was
// re-recorded to another user no longer receives the owner's own rows.
// The returned gate counts what that rule withheld or let through as
// legacy; the caller reports it with gate.flush once the site is done.
// The NoAuth GITHUB_TOKEN fallback in buildCreateRequestFor, which reads
// the owner's row by name outside Resolve, applies the same UserScopeCheck.
//
// The agent's own access constraints are not applied on the owner path:
// an access constraint that denies the agent secret.use does not stop
// start-time injection of its owner's user-scope rows (the runtime read
// does apply it).
//
// A row that is rejected is skipped inside the resolver, so a lower-scope
// row with the same key stays in effect. Neither check widens anything: a
// row is delivered only when every decision applied to it allows.
//
// ta is the test-admin scope restriction the caller applies, afterwards,
// to what this check keeps: the single evaluation (testAdminScopesFor) the
// caller also passes to applyTestAdminSecretScopes or uses for its own
// withholding (resolveSecrets, resolveAsNeededForKeys and the launch
// selection). When that restriction withholds the user scope, an unshared
// owner row is kept for the restriction to drop: its withheld row still
// masks a lower-scope row of the same name, exactly as without the owner
// material chain rule, and nothing of the owner's is delivered either way.
// A row kept this way is not counted by the owner material chain Warn or
// metric: the restriction drops it and reports the withheld scope itself.
// A nil ta (the by-name clone-token read, which applies no restriction
// afterwards) never keeps a row for it.
func (d *HTTPAgentDispatcher) startSecretResolveOpts(ctx context.Context, agent *store.Agent, ta *testAdminScopes) (*secret.ResolveOpts, *ownerMaterialGate) {
	if agent == nil || d.authzService == nil {
		return nil, nil
	}
	gate := d.newOwnerMaterialGate(agent)
	agentID := agent.ID
	ancestry := agent.Ancestry
	// The synthetic identity must carry the agent's real scopes.
	// Agent authority is derived from JWT scopes (buildAgentSyntheticBindings),
	// and agentScopeRestriction denies everything when the scope list is
	// empty, so an identity built without them can never be allowed.
	role, additionalScopes := agentRoleAndScopes(agent)
	scopes := append(ScopesForRole(role), additionalScopes...)
	identity := func() *agentIdentityWrapper {
		return &agentIdentityWrapper{
			AgentTokenClaims: &AgentTokenClaims{
				Claims:    jwt.Claims{Subject: agentID},
				ProjectID: agent.ProjectID,
				Ancestry:  ancestry,
				Scopes:    scopes,
			},
		}
	}
	secretUse := func(ident *agentIdentityWrapper, s secret.SecretMeta) Decision {
		return d.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(ident),
			Credential: credentialContextForIdentity(ident),
			Resource:   userSecretResource(s.ID, s.ScopeID),
			Action:     ActionUse,
			Permission: secretUsePermission,
		})
	}
	// A user-scope secret the start-time checks refuse is withheld from the
	// start (resolveSecrets, resolveAsNeededForKeys and the launch selection
	// all skip it; a lower-scope secret of the same name stays in effect).
	// It is logged at Warn with its name, scope, path and reason, never its
	// value, so an operator can see why an agent came up without it.
	deny := func(path string, s secret.SecretMeta, reason string) {
		d.log.WarnContext(ctx, "start-time secret withheld: denied by authz", "path", path,
			"agent_id", agentID, "secret", s.Name, "secret_id", s.ID, "scope", s.Scope,
			"reason", reason, "scopes", len(scopes))
	}
	// withheld logs, at Warn, a user-scope row that authorization keeps
	// from the agent (on the owner path, the user secret parent ceiling).
	// The start goes ahead without it, so without this line a missing
	// harness credential has no hub-side trace. It names the secret and the
	// cause, never the value, and is rate limited per (agent, secret,
	// cause).
	withheld := func(path string, s secret.SecretMeta, dec Decision) {
		record, suppressed := true, 0
		if d.withheldWarn != nil {
			record, suppressed = d.withheldWarn.Admit(agentID+"/"+s.ID, string(dec.DenyCause)+"/"+dec.Reason)
		}
		if !record {
			return
		}
		d.log.WarnContext(ctx, "start-time user secret withheld by authorization; the agent starts without it",
			"path", path, "agent_id", agentID, "secret", s.Name, "secret_id", s.ID,
			"user_id", s.ScopeID, "deny_cause", string(dec.DenyCause), "reason", dec.Reason,
			"suppressed_since_last", suppressed)
	}

	opts := &secret.ResolveOpts{}
	if len(ancestry) > 1 && !isShellAgent(agent) {
		if d.debug {
			d.log.Debug("progeny resolution enabled",
				"agent_id", agentID, "ancestry_len", len(ancestry),
				"role", string(role), "scopes", len(scopes))
		}
		opts.AgentAncestry = ancestry
		opts.AuthzCheck = func(s secret.SecretMeta) bool {
			if s.Scope != store.ScopeUser {
				deny("progeny", s, "progeny secret resolution applies to user-scope secrets only")
				return false
			}
			ident := identity()
			decision := secretUse(ident, s)
			if !decision.Allowed {
				// One line per refused user row: the rate-limited
				// withheld record, not also the deny line above.
				withheld("progeny", s, decision)
				return false
			}
			return true
		}
	}
	if agent.OwnerID != "" {
		// The chain verdict is the same for every row, so it is computed
		// once, on the first shared row, and shared by the dispatch's other
		// sites (userSecretChainVerdictFor).
		var (
			chainDone       bool
			chainUnrecorded bool
			chainErr        bool
			chain           userSecretChain
		)
		opts.UserScopeCheck = func(s secret.SecretMeta) bool {
			if !s.AllowProgeny {
				// Start-time owner-path injection: an agent-subject access
				// constraint that denies secret.use does not stop it.
				if ta.withholdsUser() {
					// The test-admin restriction drops the row and keeps its
					// masking (see startSecretResolveOpts).
					return true
				}
				return gate.allow(ctx, ownerMaterialKindSecret, s.ScopeID)
			}
			if len(ancestry) == 0 {
				// No stored ancestry: the parent ceiling has nothing to
				// hold the shared row to, so the row follows the owner
				// material chain verdict (erratum 2b section 3a makes no
				// ancestry exception). Only a recorded chain that ends at
				// the row's owner keeps it; anything else, including a
				// lookup error, withholds it.
				return gate.allowSharedNoAncestry(ctx, ownerMaterialKindSecret, s.ScopeID)
			}
			ident := identity()
			if !chainDone {
				chain = d.authzService.UserSecretChainVerdictFor(ctx, ident)
				// The views and the census decide shared rows on the
				// same test (ownerChainCheck.allowsSharedSecret).
				chainErr, chainUnrecorded = sharedChainWithholds(chain)
				chainDone = true
			}
			switch {
			case chainErr:
				withheld("owner", s, Decision{DenyCause: DenyCauseCeilingError, Reason: "delegation chain could not be evaluated"})
				return false
			case chainUnrecorded:
				// Start follows the runtime read, which refuses every
				// shared owner row to an agent whose chain is not
				// recorded (chain_unrecorded).
				return gate.withholdShared(ownerMaterialKindSecret)
			}
			// The row's ceiling reuses the dispatch's chain verdict rather
			// than walking the chain again.
			ceiling, _ := d.authzService.EvaluateUserSecretParentCeilingWithChain(ctx, ident, userSecretResource(s.ID, s.ScopeID), nil, NewPrecomputedUserSecretChain(ident, chain))
			if ceiling.Allowed && ceiling.LegacyFallback() != nil {
				d.authzService.RecordLegacyAdoptedFallback(ctx, legacyFallbackPathStart, ceiling.LegacyFallback(), agentID, s.ScopeID, s.ID, s.Name)
			}
			if ceiling.Allowed && ceiling.UATIntrinsic() {
				d.authzService.RecordUATIntrinsic(ctx, secretUsePermission, uatIntrinsicPathOwnerSecret)
			}
			if !ceiling.Allowed {
				withheld("owner", s, Decision{DenyCause: ceiling.DenyCause, Reason: ceiling.Reason})
			}
			return ceiling.Allowed
		}
	}
	if d.agentSecretsEnabled() && agentID != "" && !isShellAgent(agent) {
		opts.AgentID = agentID
	}
	return opts, gate
}

// skippedSecretAudienceCanEditAgent reports whether the requester of this
// dispatch can edit agent (agent.update), so skipped agent-scope secrets can
// be listed by name instead of counted.
func (d *HTTPAgentDispatcher) skippedSecretAudienceCanEditAgent(ctx context.Context, agent *store.Agent) bool {
	if agent == nil || ctx == nil {
		return false
	}
	if skippedSecretAudienceIsOwner(ctx, agent) {
		return true
	}
	if d.authzService == nil {
		return false
	}
	identity := GetIdentityFromContext(ctx)
	userIdent, ok := identity.(UserIdentity)
	if !ok || isNilIdentity(userIdent) {
		return false
	}
	return d.authzService.CheckAccess(ctx, userIdent, Resource{
		Type:       "agent",
		ID:         agent.ID,
		OwnerID:    agent.OwnerID,
		ParentType: "project",
		ParentID:   agent.ProjectID,
	}, ActionUpdate).Allowed
}

// resolveSecrets queries secrets from all applicable scopes and merges them
// into a flat list. Higher scopes override lower:
//
//	runtime_broker  <  hub  <  project  <  user  <  agent
//
// Plain env vars use envScopePrecedence (runtime_broker < hub < project < user);
// secrets add agent scope at the highest precedence (ptone/scion#8743). The
// earlier divergence tracked in issue #624 was corrected in PR #1227.
func (d *HTTPAgentDispatcher) resolveSecrets(ctx context.Context, agent *store.Agent) ([]ResolvedSecret, []string, error) {
	if d.secretBackend == nil {
		if d.debug {
			d.log.Debug("resolveSecrets: secretBackend is nil, skipping secret resolution")
		}
		return nil, nil, nil
	}
	if d.debug {
		d.log.Debug("resolveSecrets: querying secret backend",
			"ownerID", agent.OwnerID,
			"project_id", agent.ProjectID,
			"brokerID", agent.RuntimeBrokerID,
		)
	}
	// Shell execution containers receive only the owning user's user-scope
	// secrets, never project, broker, hub, or progeny secrets (ptone/scion#8817 H2).
	if isShellAgent(agent) && agent.OwnerID == "" {
		return nil, nil, nil
	}

	// The start-time checks on the progeny and owner user-scope paths
	// (startSecretResolveOpts).
	// One evaluation of the test-admin scope restriction, for both the
	// start-time checks' keep decision and the restriction itself.
	ta := d.testAdminScopesFor(ctx, agent)
	resolveOpts, gate := d.startSecretResolveOpts(ctx, agent, &ta)
	if resolveOpts == nil && d.agentSecretsEnabled() && agent != nil && agent.ID != "" && !isShellAgent(agent) {
		resolveOpts = &secret.ResolveOpts{AgentID: agent.ID}
	}
	if d.hostedMode {
		if resolveOpts == nil {
			resolveOpts = &secret.ResolveOpts{}
		}
		resolveOpts.DropReservedFileTargets = true
		resolveOpts.OnReservedFileTargetSkipped = func(m secret.SecretMeta) {
			if isShellAgent(agent) && m.Scope != store.ScopeUser {
				return
			}
			if ta.restricted && !ta.allowed[m.Scope] {
				return
			}
			d.warnReservedTelemetryCredentialSecret(ctx, agent, m.Name, m.Scope)
		}
	}

	projectID, brokerID := agent.ProjectID, agent.RuntimeBrokerID
	if isShellAgent(agent) {
		projectID, brokerID = "", ""
	}
	resolved, err := d.secretBackend.Resolve(ctx, agent.OwnerID, projectID, brokerID, resolveOpts)
	gate.flush(ctx, ownerMaterialSiteResolveSecrets)
	if err != nil {
		return nil, nil, err
	}
	resolved = filterShellUserSecrets(agent, resolved)
	resolved = d.applyTestAdminSecretScopes(ctx, agent, resolved, ta.restricted, ta.allowed, ta.root)
	result := make([]ResolvedSecret, 0, len(resolved))
	var asNeededKeys []string
	for _, sv := range resolved {
		// Allowlist defense in depth: never deliver non-deliverable types
		// (such as on_demand or internal) even if a custom backend returned one.
		if !secret.DeliverableType(sv.SecretType) {
			continue
		}
		// Defense in depth for rows that predate the create/patch reserved-
		// target check, or that reached the store through some other path:
		// drop any environment-type secret whose target is reserved for
		// scion's own control-plane env vars before it is attached to the
		// dispatch request at all, in either injection mode.
		if (sv.SecretType == store.SecretTypeEnvironment || sv.SecretType == "") && secret.IsReservedEnvTarget(sv.Target) {
			if d.debug {
				d.log.Debug("resolveSecrets: dropping reserved-target secret", "name", sv.Name, "target", sv.Target, "scope", sv.Scope)
			}
			continue
		}
		// Defense in depth for custom/fake backends that did not honor
		// DropReservedFileTargets: never deliver a non-hub-scope secret with
		// the reserved telemetry credential name or file target in hosted mode.
		if d.hostedMode && secret.IsReservedNonHubSecret(sv.Scope, sv.Name, sv.SecretType, sv.Target) {
			d.warnReservedTelemetryCredentialSecret(ctx, agent, sv.Name, sv.Scope)
			continue
		}
		// Only skip as_needed environment-type secrets (handled by the
		// two-pass env-gather flow). File-type secrets are always placed
		// regardless of injection mode — the as_needed concept does not apply
		// to them.
		if sv.InjectionMode == store.InjectionModeAsNeeded && (sv.SecretType == store.SecretTypeEnvironment || sv.SecretType == "") {
			// Collect the target key name so the broker's autodetect can
			// consider it when selecting auth type (closes #1447).
			target := sv.Target
			if target == "" {
				target = sv.Name
			}
			if target != "" {
				asNeededKeys = append(asNeededKeys, target)
			}
			continue
		}
		rs := ResolvedSecret{
			Name:   sv.Name,
			Type:   sv.SecretType,
			Target: sv.Target,
			Value:  sv.Value,
			Source: sv.Scope,
			Ref:    sv.SecretRef,
		}
		if sv.SecretType == store.SecretTypeFile {
			rs.UpdatedAt = sv.Updated
			rs.Version = sv.Version
			if sv.AllowAuthRefresh && d.shouldEnableAuthRefreshWriteback(agent) &&
				(sv.Scope == store.ScopeProject || sv.Scope == store.ScopeUser) {
				rs.RefreshWriteback = true
			}
		}
		result = append(result, rs)
	}
	if d.debug {
		names := make([]string, len(result))
		for i, r := range result {
			names[i] = r.Name
		}
		d.log.Debug("resolveSecrets: resolved secrets", "count", len(result), "names", names,
			"asNeededKeys", asNeededKeys)
	}
	return result, asNeededKeys, nil
}

// warnReservedTelemetryCredentialSecret logs and emits a dispatch warning when
// a pre-existing non-hub-scope secret using the reserved telemetry credential
// name or file target path is skipped during hosted dispatch. The secret's
// value is never included.
func (d *HTTPAgentDispatcher) warnReservedTelemetryCredentialSecret(ctx context.Context, agent *store.Agent, name, scope string) {
	agentID := ""
	if agent != nil {
		agentID = agent.ID
	}
	if d.log != nil {
		d.log.WarnContext(ctx, "skipping non-hub secret targeting reserved telemetry credential name or path",
			"agent_id", agentID, "secret", name, "scope", scope)
	}
	addDispatchWarnings(ctx, fmt.Sprintf(
		"Warning: skipping secret %q (%s scope): telemetry credential name %q and target path ~/.scion/telemetry-gcp-credentials.json are reserved for hub-scoped secrets in hosted mode",
		name, scope, "scion-telemetry-gcp-credentials"))
}

// filterShellUserSecrets restricts resolved secrets for shell execution
// containers to the owning user's own user-scope rows only, stripping hub,
// project, broker, and progeny rows (ptone/scion#8817 H2). For non-shell
// agents it returns resolved unchanged.
func filterShellUserSecrets(agent *store.Agent, resolved []secret.SecretWithValue) []secret.SecretWithValue {
	if !isShellAgent(agent) {
		return resolved
	}
	if agent.OwnerID == "" || len(resolved) == 0 {
		return nil
	}
	out := resolved[:0:0]
	for _, sv := range resolved {
		if sv.Scope == store.ScopeUser && sv.ScopeID == agent.OwnerID {
			out = append(out, sv)
		}
	}
	return out
}

// applyHubGCPMetadataModeEnv writes the hub's authoritative GCP identity
// mode into a dispatch env. Callers run it after every fill-absent merge
// (config env, storage env, environment-type secrets), so a stored value of
// these names never decides the mode.
//
// mode is the agent's AppliedConfig.GCPIdentity.MetadataMode, or empty when
// the agent has no GCP identity configured at all. The two cases stay
// distinct on the wire:
//
//   - An explicit mode (including an explicit "block" from the agent, a
//     project default or a hub default) is written as SCION_METADATA_MODE.
//   - No identity removes SCION_METADATA_MODE, so the broker applies its
//     runtime default: "block" on every runtime except Kubernetes,
//     "passthrough" on Kubernetes (ptone/scion#2980). Kubernetes refuses an
//     explicit "block", so writing "block" here for "nothing configured"
//     would refuse every unconfigured agent there. It also removes
//     SCION_METADATA_REQUIRE_LOCAL_RUNTIME, which the broker reads from env
//     when no GCPIdentity struct is present and which only a hub-default
//     passthrough grant may set.
//
// SCION_METADATA_MODE_SOURCE=hub is written in both cases. It marks the env
// as this hub's own decision: a broker that checks it only trusts an
// elevated (non-block) mode from resolvedEnv when it is present, which keeps
// a stray stored value from a hub that predates the marker from counting.
func applyHubGCPMetadataModeEnv(env map[string]string, cls *map[string]api.EnvKind, mode string) {
	if cls == nil {
		// Callers always pass a classification map pointer today; a nil one
		// gets a throwaway map so neither the delete nor classifyEnv below
		// dereferences nil.
		cls = new(map[string]api.EnvKind)
	}
	if mode == "" {
		for _, k := range []string{"SCION_METADATA_MODE", "SCION_METADATA_REQUIRE_LOCAL_RUNTIME"} {
			delete(env, k)
			if *cls != nil {
				delete(*cls, k)
			}
		}
	} else {
		env["SCION_METADATA_MODE"] = mode
		classifyEnv(cls, "SCION_METADATA_MODE", api.EnvKindPlain)
	}
	env["SCION_METADATA_MODE_SOURCE"] = "hub"
	classifyEnv(cls, "SCION_METADATA_MODE_SOURCE", api.EnvKindPlain)
}

// classifyEnv sets the classification for an env key in the given map,
// initialising the map on the pointer if nil. This is the write-side helper
// for the parallel classification map (#127, P3a). Every site that writes
// a key into ResolvedEnv must also call classifyEnv (or classifyEnvKeys for
// bulk operations) so that no key is unclassified when P3a lands.
func classifyEnv(m *map[string]api.EnvKind, key string, kind api.EnvKind) {
	if *m == nil {
		*m = make(map[string]api.EnvKind)
	}
	(*m)[key] = kind
}

// classifyEnvKeys sets the classification for every key in a map.
func classifyEnvKeys(m *map[string]api.EnvKind, keys map[string]string, kind api.EnvKind) {
	if len(keys) == 0 {
		return
	}
	if *m == nil {
		*m = make(map[string]api.EnvKind)
	}
	for k := range keys {
		(*m)[k] = kind
	}
}

// shouldPersistResolvedEnvKey decides whether a key from req.ResolvedEnv is
// allowed into the durable AppliedConfig.Env record. This is an allowlist,
// not a denylist: a key is persisted only when it is explicitly classified
// api.EnvKindPlain. Every other outcome -- classified as any non-plain kind,
// or simply absent from the classifications map -- is rejected. GITHUB_TOKEN
// is rejected unconditionally regardless of its classification, since it is
// never a legitimate value to keep in the durable config record.
//
// This mirrors the three-state lookup documented on api.EnvKind: a nil map
// and an "absent key in a non-nil map" both fail the check here, which is
// the correct fail-closed behavior for a persistence gate (contrast with a
// gate that would treat "nil map" as "trust everything" -- that would be
// backwards for this call site).
func shouldPersistResolvedEnvKey(key string, classifications map[string]api.EnvKind) bool {
	if api.IsBlockedInstallationGitHubEnvKey(key) {
		return false
	}
	// TZ is resolved on every dispatch and recorded only as
	// ExplicitTimezone; persisting it into AppliedConfig.Env would turn a
	// resolved value into a stale env record.
	if key == agentTZEnvKey {
		return false
	}
	if strings.HasPrefix(key, "SCION_") {
		return false
	}
	kind, ok := api.ClassifyEnvKey(classifications, key)
	return ok && kind == api.EnvKindPlain
}

type deleteProjectPathKey struct{}

// withDeleteProjectPath attaches the broker-local project path (a linked
// project's provider LocalPath) to a delete request context. The broker
// transports send it as the projectPath query parameter. It is carried on the
// context rather than as a parameter to keep the RuntimeBrokerClient
// interface unchanged.
func withDeleteProjectPath(ctx context.Context, projectPath string) context.Context {
	return context.WithValue(ctx, deleteProjectPathKey{}, projectPath)
}

// deleteProjectPathQuery returns "&projectPath=<escaped>" if a project path
// was attached with withDeleteProjectPath, otherwise "".
func deleteProjectPathQuery(ctx context.Context) string {
	if pp, _ := ctx.Value(deleteProjectPathKey{}).(string); pp != "" {
		return "&projectPath=" + url.QueryEscape(pp)
	}
	return ""
}

type recordedRuntimeKey struct{}

// dispatchRecordedRuntime returns the runtime type to send to the broker for
// an agent whose store record carries runtime: the broker-reported runtime
// type, or "" when there is none or the agent is a managed agent (those have
// no broker runtime).
func dispatchRecordedRuntime(runtime string) string {
	runtime = strings.TrimSpace(runtime)
	if runtime == "" || isManagedAgentRuntime(runtime) {
		return ""
	}
	return runtime
}

// withRecordedRuntime attaches the agent's recorded runtime type to an
// existing-agent broker request context (ptone/scion#2748). The broker
// transports send it as the api.RecordedRuntimeQueryParam query parameter,
// and the broker then looks for the agent only in runtimes of that type,
// answering 503 with Retry-After when none is registered instead of looking
// in its default runtime. Like withDeleteProjectPath it is carried on the
// context to keep the RuntimeBrokerClient interface unchanged; an empty
// runtime leaves ctx unchanged and the broker behaves as before.
func withRecordedRuntime(ctx context.Context, runtime string) context.Context {
	if rt := dispatchRecordedRuntime(runtime); rt != "" {
		return context.WithValue(ctx, recordedRuntimeKey{}, rt)
	}
	return ctx
}

// recordedRuntimeParam returns "runtime=<escaped>" if a recorded runtime was
// attached with withRecordedRuntime, otherwise "".
func recordedRuntimeParam(ctx context.Context) string {
	if rt, _ := ctx.Value(recordedRuntimeKey{}).(string); rt != "" {
		return api.RecordedRuntimeQueryParam + "=" + url.QueryEscape(rt)
	}
	return ""
}

// withRecordedRuntimeQuery appends the recorded runtime parameter (if any) to
// a raw query string, as used by the control channel transport.
func withRecordedRuntimeQuery(ctx context.Context, query string) string {
	param := recordedRuntimeParam(ctx)
	switch {
	case param == "":
		return query
	case query == "":
		return param
	default:
		return query + "&" + param
	}
}

// withRecordedRuntimeURL appends the recorded runtime parameter (if any) to a
// full request URL, as used by the HTTP transport.
func withRecordedRuntimeURL(ctx context.Context, endpoint string) string {
	param := recordedRuntimeParam(ctx)
	if param == "" {
		return endpoint
	}
	if strings.Contains(endpoint, "?") {
		return endpoint + "&" + param
	}
	return endpoint + "?" + param
}

// SnapshotTagAgent requests a snapshot tag on a remote runtime broker.
func (c *HTTPRuntimeBrokerClient) SnapshotTagAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	return c.transport.snapshotTagAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID, req)
}

// RevertAgent requests an in-place revert on a remote runtime broker.
func (c *HTTPRuntimeBrokerClient) RevertAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	return c.transport.revertAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}

// DispatchAgentSnapshotTag dispatches POST /api/v1/agents/{id}/snapshot-tag to
// the agent's assigned runtime broker.
func (d *HTTPAgentDispatcher) DispatchAgentSnapshotTag(ctx context.Context, agent *store.Agent, req SnapshotTagRequest) (*SnapshotTagInfo, error) {
	sc, ok := d.client.(brokerSnapshotClient)
	if !ok {
		return nil, errSnapshotNotSupported
	}
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return nil, err
	}
	if err := d.placementBackstop(ctx, agent); err != nil {
		return nil, err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)
	ctx = withDispatchAgentID(ctx, agent.ID)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return nil, err
	}
	return sc.SnapshotTagAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, agent.RunID, req)
}

// DispatchAgentRevert dispatches POST /api/v1/agents/{id}/revert to the
// agent's assigned runtime broker.
func (d *HTTPAgentDispatcher) DispatchAgentRevert(ctx context.Context, agent *store.Agent) error {
	sc, ok := d.client.(brokerSnapshotClient)
	if !ok {
		return errSnapshotNotSupported
	}
	if err := requireRuntimeBrokerAssigned(agent); err != nil {
		return err
	}
	if err := d.placementBackstop(ctx, agent); err != nil {
		return err
	}
	ctx = withRecordedRuntime(ctx, agent.Runtime)
	ctx = withDispatchAgentID(ctx, agent.ID)

	endpoint, err := d.getBrokerEndpoint(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return err
	}
	return sc.RevertAgent(ctx, agent.RuntimeBrokerID, endpoint, agent.Slug, agent.ProjectID, agent.RunID)
}
