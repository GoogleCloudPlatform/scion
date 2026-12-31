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

package hubclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// AgentService handles agent operations.
type AgentService interface {
	// List returns agents matching the filter criteria.
	List(ctx context.Context, opts *ListAgentsOptions) (*ListAgentsResponse, error)

	// Get returns a single agent by ID.
	Get(ctx context.Context, agentID string) (*Agent, error)

	// Create creates a new agent.
	Create(ctx context.Context, req *CreateAgentRequest) (*CreateAgentResponse, error)

	// Update updates an agent's metadata.
	Update(ctx context.Context, agentID string, req *UpdateAgentRequest) (*Agent, error)

	// UpdateLabels merges label additions/updates and removals on an agent
	// without replacing unrelated labels.
	UpdateLabels(ctx context.Context, agentID string, req *UpdateAgentLabelsRequest) (*Agent, error)

	// Delete removes an agent.
	Delete(ctx context.Context, agentID string, opts *DeleteAgentOptions) error

	// Start starts a stopped agent. It sends no request body, so it never
	// asks for a force-resume; see agentService.Start.
	Start(ctx context.Context, agentID string) (*LifecycleResponse, error)

	// Stop stops a running agent.
	Stop(ctx context.Context, agentID string) (*LifecycleResponse, error)

	// Suspend pauses a running agent, preserving state for later resume.
	Suspend(ctx context.Context, agentID string) (*LifecycleResponse, error)

	// SnapshotTag prepares, suspends, and tags an agent's Substrate snapshot.
	SnapshotTag(ctx context.Context, agentID string, req *SnapshotTagRequest) (*SnapshotTagResponse, error)

	// Revert rolls an agent back in place to its last durable Substrate snapshot.
	Revert(ctx context.Context, agentID string) (*RevertAgentResponse, error)

	// RevertWithOptions rolls an agent back in place to its last durable
	// Substrate snapshot with optional request options (such as Force).
	RevertWithOptions(ctx context.Context, agentID string, req *RevertAgentRequest) (*RevertAgentResponse, error)

	// Restart restarts an agent.
	Restart(ctx context.Context, agentID string) (*LifecycleResponse, error)

	// ResetAuth injects a fresh token into a running agent without restarting.
	ResetAuth(ctx context.Context, agentID string) error

	// StopAll stops all running agents in scope.
	StopAll(ctx context.Context) (*StopAllResponse, error)

	// SendMessage sends a plain text message to an agent (legacy).
	SendMessage(ctx context.Context, agentID string, message string, interrupt bool) error

	// SendStructuredMessage sends a structured message to an agent.
	// If notify is true, the sender subscribes to status notifications for the target agent.
	// If wake is true, a suspended agent will be resumed before delivering the message.
	//
	// It delegates to SendStructuredMessageWithOptions with no explicit
	// mentions; callers that need to pass mentions should call that method
	// directly.
	SendStructuredMessage(ctx context.Context, agentID string, msg *messages.StructuredMessage, interrupt bool, notify bool, wake bool) (*MessageResponse, error)

	// SendStructuredMessageWithOptions sends a structured message to an
	// agent, same as SendStructuredMessage, plus an explicit list of agent
	// slugs to mention: the server unions Mentions with body-extracted
	// @mentions, deduplicates, excludes the sender and the primary
	// recipient, and fans out a TypeMention to each. Callers on these send
	// paths do not fan mentions out client-side; the server does it.
	SendStructuredMessageWithOptions(ctx context.Context, agentID string, msg *messages.StructuredMessage, opts SendMessageOptions) (*MessageResponse, error)

	// SubmitEnv submits gathered environment variables for an agent after a 202 env-gather response.
	SubmitEnv(ctx context.Context, agentID string, req *SubmitEnvRequest) (*CreateAgentResponse, error)

	// Restore restores a soft-deleted agent.
	Restore(ctx context.Context, agentID string) (*Agent, error)

	// Exec executes a command in an agent container.
	Exec(ctx context.Context, agentID string, command []string, timeout int) (*ExecResponse, error)

	// GetScreen retrieves the terminal screen saved before an agent's most recent suspend.
	GetScreen(ctx context.Context, agentID string) (*AgentScreen, error)

	// GetLogs retrieves agent logs.
	GetLogs(ctx context.Context, agentID string, opts *GetLogsOptions) (string, error)

	// SendOutboundMessage sends a message from an agent via the outbound
	// endpoint and returns the server-assigned message identity and delivery
	// status. The SDK adds no retry or fallback routing; send budget, policy,
	// and capabilities are server-enforced.
	SendOutboundMessage(ctx context.Context, agentID string, msg *OutboundMessageRequest) (*OutboundMessageResult, error)

	// CheckProactiveEligibility checks whether the calling agent is eligible to
	// send a proactive update of the requested category to voice-delegate:<user-id>.
	CheckProactiveEligibility(ctx context.Context, agentID string, req *ProactiveEligibilityRequest) (*ProactiveEligibilityResponse, error)

	// GetCloudLogs retrieves structured log entries from Cloud Logging.
	GetCloudLogs(ctx context.Context, agentID string, opts *GetCloudLogsOptions) (*CloudLogsResponse, error)

	// StreamCloudLogs opens an SSE connection for streaming log entries.
	// The handler is called for each log entry received. Blocks until the
	// context is cancelled or the server closes the connection.
	StreamCloudLogs(ctx context.Context, agentID string, opts *GetCloudLogsOptions, handler func(CloudLogEntry)) error

	// SetMessageMode changes the messaging mode for an agent.
	SetMessageMode(ctx context.Context, agentID string, req *SetMessageModeRequest, opts *SetMessageModeOptions) (*SetMessageModeResponse, error)

	// Reincarnate requests a `scion reincarnate` migration for an agent:
	// re-resolve its configuration against the current template/harness-config
	// catalog and start a new generation with the given handoff as its first
	// task. With req.DryRun, returns the resolved plan and changes nothing.
	Reincarnate(ctx context.Context, agentID string, req *ReincarnateAgentRequest) (*ReincarnateAgentResponse, error)

	// SendKeys delivers literal terminal input to an agent's tmux session via
	// the dedicated agent-keys operation (.design/agent-keys-contract.md),
	// POSTing to {id}/keys — never to /message, and never as a Raw
	// StructuredMessage. It never creates a conversation message, never uses
	// message-mode authorization, and is never retried: the request is sent
	// exactly once regardless of how the client was constructed (including
	// WithRetry), and an HTTP redirect is never followed and re-sent. A
	// network-level failure (no response received at all) is returned
	// unchanged — the caller cannot know whether the broker executed the
	// keys, and must not infer success or failure from this call having
	// failed to connect. A response the Hub did send is decoded and
	// returned as *apiclient.APIError on any non-2xx status, preserving the
	// outcome code (Code) and, where the contract says one exists for that
	// outcome, the operation ID (Details["operation_id"]) — see contract
	// §2.4a/§2.5. SendKeys performs no client-side retry, fallback, or
	// downgrade to messaging of any kind.
	SendKeys(ctx context.Context, agentID string, keys string) (*agentkeys.Response, error)
}

// agentService is the implementation of AgentService.
type agentService struct {
	c         *client
	projectID string
}

func (s *agentService) agentPath(agentID string) string {
	if s.projectID != "" {
		return "/api/v1/projects/" + url.PathEscape(s.projectID) + "/agents/" + url.PathEscape(agentID)
	}
	return "/api/v1/agents/" + url.PathEscape(agentID)
}

func (s *agentService) agentsPath() string {
	if s.projectID != "" {
		return "/api/v1/projects/" + url.PathEscape(s.projectID) + "/agents"
	}
	return "/api/v1/agents"
}

// ListAgentsOptions configures agent list filtering.
type ListAgentsOptions struct {
	ProjectID       string            // Filter by project
	Phase           string            // Filter by lifecycle phase (created, running, stopped, error, etc.)
	RuntimeBrokerID string            // Filter by runtime broker
	Labels          map[string]string // Label selector
	IncludeDeleted  bool              // Include soft-deleted agents

	// OwnerID, when set, restricts results to agents owned by this principal
	// ID. Always combined with every other option using AND (ptone/scion#2146).
	OwnerID string

	// AncestorID, when set, restricts results to agents whose Ancestry chain
	// contains this principal ID (transitive descendants of AncestorID).
	AncestorID string

	// HarnessConfig, when set, restricts results to agents whose resolved
	// harness-config name equals this value.
	HarnessConfig string

	// IDs, when non-empty, restricts results to agents whose ID is in this
	// set. Used for relationship queries (e.g. CLI --ancestors) that resolve
	// a specific set of candidate IDs client-side and ask the Hub to narrow
	// them to the caller's authorized, currently-existing agents.
	IDs []string

	// LineageRootID, when set, restricts results to the agent whose ID
	// equals this value OR whose Ancestry contains it — the root agent plus
	// all its descendants. Used by CLI --lineage.
	LineageRootID string

	// IncludeAuthority asks the Hub to include each agent's authority
	// state (include=authority). It costs the Hub a delegation chain walk
	// per listed agent.
	IncludeAuthority bool

	// IncludeCapabilities asks the Hub to include each agent's
	// resolvedHarness and harnessCapabilities (include=capabilities).
	IncludeCapabilities bool

	// IncludeDecisions asks the Hub to include each agent's aggregate
	// pending-question (decision) state (include=decisions).
	IncludeDecisions bool

	Page apiclient.PageOptions
}

// ListAgentsResponse is the response from listing agents.
type ListAgentsResponse struct {
	Agents     []Agent
	ServerTime time.Time // Hub server timestamp for clock-skew-safe sync watermarks
	Page       apiclient.PageResult
}

// StopAllResult represents the outcome of stopping a single agent.
type StopAllResult struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// StopAllResponse is the response from the stop-all endpoint.
type StopAllResponse struct {
	Stopped int `json:"stopped"`
	Failed  int `json:"failed"`
	// StopRecorded counts agents whose start was in flight: the stop intent
	// is recorded but the start is not interrupted (result status
	// "stop_recorded").
	StopRecorded int             `json:"stopRecorded,omitempty"`
	Total        int             `json:"total"`
	Results      []StopAllResult `json:"results"`
}

// CreateAgentRequest is the request body for creating an agent.
type CreateAgentRequest struct {
	Name            string `json:"name"`
	ProjectID       string `json:"projectId"`
	Template        string `json:"template,omitempty"`
	HarnessConfig   string `json:"harnessConfig,omitempty"` // Explicit harness config name (used during sync when template may not be on Hub)
	HarnessAuth     string `json:"harnessAuth,omitempty"`   // Late-binding override for auth_selected_type
	RuntimeBrokerID string `json:"runtimeBrokerId,omitempty"`
	// ManagedAgent selects hub-direct managed-agent execution (e.g. managed:google),
	// bypassing Runtime Brokers entirely. Mutually exclusive with RuntimeBrokerID
	// and ExpectedRuntimeTargetID.
	ManagedAgent  bool              `json:"managedAgent,omitempty"`
	Task          string            `json:"task,omitempty"`
	Branch        string            `json:"branch,omitempty"`
	Workspace     string            `json:"workspace,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Config        *api.ScionConfig  `json:"config,omitempty"`
	Resume        bool              `json:"resume,omitempty"`
	ForceResume   bool              `json:"forceResume,omitempty"`
	Attach        bool              `json:"attach,omitempty"`        // If true, signals interactive attach mode to the broker/harness
	ProvisionOnly bool              `json:"provisionOnly,omitempty"` // If true, provision only (write task to prompt.md) without starting
	// WorkspaceFiles is populated for non-git workspace bootstrap.
	WorkspaceFiles []transfer.FileInfo `json:"workspaceFiles,omitempty"`

	// WorkspaceBootstrapCapable hints that the client has a local non-git
	// workspace root it can upload via sync-to / sync-to/finalize if the Hub
	// responds with WorkspaceUploadRequired: true. Strictly a capability hint,
	// never an assertion of shared storage or host paths.
	WorkspaceBootstrapCapable bool `json:"workspaceBootstrapCapable,omitempty"`

	// GatherEnv enables the env-gather flow: the Hub/Broker will evaluate env
	// completeness and return a 202 with requirements if keys are missing,
	// allowing the CLI to gather and submit them.
	GatherEnv bool `json:"gatherEnv,omitempty"`

	// Notify subscribes the creating agent/user to status notifications
	// (COMPLETED, WAITING_FOR_INPUT, LIMITS_EXCEEDED) for the new agent.
	Notify bool `json:"notify,omitempty"`

	// AgentRole specifies the requested authorization role.
	AgentRole string `json:"agentRole,omitempty"`

	// NoAuth disables auth credential propagation into the agent container
	// (CLI --no-auth). Honoured by the Hub on the create path only; an
	// existing agent that is resumed/restarted in place does not re-read it
	// (ptone/scion#1855).
	NoAuth bool `json:"noAuth,omitempty"`

	// MessageMode specifies the initial message mode for the agent.
	// Valid values: "none", "owner", "direct", "tree", "project", "hub".
	// When omitted, resolved from template, parent inheritance, or "project" default.
	MessageMode string `json:"messageMode,omitempty"`

	// SuspendPolicy sets the agent's automatic suspension policy ("auto" or "never").
	// Requires the lifecycle.never_suspend experiment on the Hub.
	SuspendPolicy string `json:"suspendPolicy,omitempty"`

	// GCPIdentity specifies the GCP identity assignment for the agent.
	// Controls metadata server behavior and optional service account binding.
	// When nil, the project default (if any) is applied by the Hub.
	GCPIdentity *GCPIdentityConfig `json:"gcp_identity,omitempty"`

	// AcceptAsyncLaunch opts in to a non-blocking launch. A Hub that has
	// async launch enabled may then answer as soon as the broker accepts the
	// create, with the agent in a pre-running phase and an active Launch;
	// the client follows the launch with GET agent. A Hub that does not
	// support or enable it ignores the field and answers synchronously.
	AcceptAsyncLaunch bool `json:"acceptAsyncLaunch,omitempty"`

	// ExpectedRuntimeTargetID optionally guards a create against placement
	// on a different runtime target than the caller showed
	// (.design/flat-runtime-brokers-contract.md section 9).
	ExpectedRuntimeTargetID string `json:"expectedRuntimeTargetId,omitempty"`

	// Secrets supplies agent-scoped secrets to store at creation time (behind
	// hub.agent_secrets). Never persisted on the agent record.
	Secrets []AgentSecretInput `json:"secrets,omitempty"`
}

// AgentSecretInput describes an agent-scoped secret supplied at agent creation
// (or existing-agent start) time.
type AgentSecretInput struct {
	Key           string `json:"key"`
	Value         string `json:"value"` // base64-encoded when Encoding == "base64"; raw UTF-8 otherwise
	Encoding      string `json:"encoding,omitempty"`
	Type          string `json:"type,omitempty"` // environment (default) | file | variable
	Target        string `json:"target,omitempty"`
	InjectionMode string `json:"injectionMode,omitempty"`
	Description   string `json:"description,omitempty"`
}

// GCPIdentityConfig specifies GCP identity configuration for agent creation.
// Mirrors the Hub's GCPIdentityAssignment structure.
type GCPIdentityConfig struct {
	// MetadataMode controls the GCE metadata server behavior for the agent:
	//   "block" — metadata server is blocked (default)
	//   "passthrough" — metadata server passes through the broker host identity
	//   "assign" — a specific service account is bound to the agent
	MetadataMode string `json:"metadata_mode"`

	// ServiceAccountID is the Scion resource ID of the service account to assign.
	// Required when MetadataMode is "assign", must be empty otherwise.
	ServiceAccountID string `json:"service_account_id,omitempty"`
}

// CreateAgentResponse is the response from creating an agent.
type CreateAgentResponse struct {
	Agent    *Agent   `json:"agent"`
	Warnings []string `json:"warnings,omitempty"`
	// Provisioned reports whether the runtime broker provisioned the agent on
	// a provision-only create (ptone/scion#2876). Nil when omitted by older
	// hubs or on non-provision-only responses.
	Provisioned *bool `json:"provisioned,omitempty"`
	// AlreadyRunning is true when an explicit resume request targeted an agent
	// that was already running; no broker dispatch or state mutation occurred.
	AlreadyRunning bool `json:"alreadyRunning,omitempty"`
	// UploadURLs is populated during workspace bootstrap (non-git projects).
	UploadURLs []transfer.UploadURLInfo `json:"uploadUrls,omitempty"`
	// Expires indicates when the upload URLs expire.
	Expires *time.Time `json:"expires,omitempty"`
	// WorkspaceUploadRequired is true when the Hub created the agent in
	// provisioning phase and requires the client to upload the local workspace
	// via sync-to and sync-to/finalize before broker dispatch.
	WorkspaceUploadRequired bool `json:"workspaceUploadRequired,omitempty"`

	// EnvGather is populated when the Hub returns HTTP 202, indicating the
	// broker needs additional env vars that only the CLI can provide.
	EnvGather *EnvGatherResponse `json:"envGather,omitempty"`

	// TrajectoryCapture reports the effective Track 2 trajectory capture policy
	// for the agent's project when experiment tokenomics.trajectory_capture is on.
	TrajectoryCapture *telemetrycontract.TrajectoryCapturePolicyStatus `json:"trajectory_capture,omitempty"`

	// BrokerSelectionTier reports which precedence tier chose the agent's
	// runtime broker: "explicit", "project_default", "hub_default", or "auto".
	// Omitted for managed (hub-direct) agents.
	BrokerSelectionTier string `json:"brokerSelectionTier,omitempty"`
}

// EnvGatherResponse contains env requirements returned by the Hub when the
// broker cannot satisfy all required environment variables.
// SecretKeyInfo provides metadata about a required secret key.
type SecretKeyInfo struct {
	Description string `json:"description,omitempty"`
	Source      string `json:"source"`         // "harness", "template", "settings"
	Type        string `json:"type,omitempty"` // "environment" (default), "file"
}

type EnvGatherResponse struct {
	AgentID     string                   `json:"agentId"`
	Required    []string                 `json:"required"`
	HubHas      []EnvSource              `json:"hubHas"`
	BrokerHas   []string                 `json:"brokerHas"`
	Needs       []string                 `json:"needs"`
	SecretInfo  map[string]SecretKeyInfo `json:"secretInfo,omitempty"`
	HubWarnings []string                 `json:"hubWarnings,omitempty"`
}

// EnvSource tracks which scope provided an env var key.
type EnvSource struct {
	Key   string `json:"key"`
	Scope string `json:"scope"`
}

// SubmitEnvRequest is sent by the CLI to provide gathered env vars
// after receiving a 202 env-gather response.
type SubmitEnvRequest struct {
	Env map[string]string `json:"env"`
}

// UpdateAgentLabelsRequest is the request body for PATCH /agents/{id}/labels.
type UpdateAgentLabelsRequest struct {
	Set          map[string]string `json:"set,omitempty"`
	Remove       []string          `json:"remove,omitempty"`
	StateVersion int64             `json:"stateVersion,omitempty"`
}

// UpdateAgentRequest is the request body for updating an agent.
type UpdateAgentRequest struct {
	Name         string            `json:"name,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	TaskSummary  string            `json:"taskSummary,omitempty"`
	StateVersion int64             `json:"stateVersion"` // Required for optimistic locking

	// Config edits the agent's inline config. The hub applies only the
	// keys the request names, and every api.ScionConfig key is omitempty,
	// so only non-empty values are sent: this field cannot clear a key.
	// The response's disposition says when each edit takes effect (applied
	// now, held until the next start, or held until a reincarnation).
	Config *api.ScionConfig `json:"config,omitempty"`
	// GCPIdentity changes the agent's GCP identity. The hub accepts it only
	// for an agent that has not started yet (created phase).
	GCPIdentity *GCPIdentityConfig `json:"gcp_identity,omitempty"`
	// AgentRole is reserved for held role edits. A hub with held edits on
	// refuses it (409): the role changes by reincarnating the agent.
	AgentRole *string `json:"agentRole,omitempty"`
	// ExplicitTimezone pins (an IANA zone name) or unpins ("") the agent's
	// container timezone; nil leaves it unchanged. Applies at the next
	// start, in any phase.
	ExplicitTimezone *string `json:"explicitTimezone,omitempty"`
	// Task is the task the agent gets at its next fresh start (a resume
	// does not send it). It is sent as config.task: Update copies it there,
	// and refuses a request that sets both Task and Config.Task.
	Task string `json:"-"`
}

// MarshalJSON encodes r with Config reduced to its set keys: a key whose
// value encodes as null (api.ScionConfig.Detached has no omitempty) is left
// out, so the hub never reads it as an edit of that key.
func (r UpdateAgentRequest) MarshalJSON() ([]byte, error) {
	type alias UpdateAgentRequest
	var cfg json.RawMessage
	if r.Config != nil {
		b, err := json.Marshal(r.Config)
		if err != nil {
			return nil, err
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(b, &keys); err != nil {
			return nil, err
		}
		for k, v := range keys {
			if string(v) == "null" {
				delete(keys, k)
			}
		}
		if cfg, err = json.Marshal(keys); err != nil {
			return nil, err
		}
	}
	return json.Marshal(struct {
		alias
		Config json.RawMessage `json:"config,omitempty"`
	}{alias: alias(r), Config: cfg})
}

// wireBody returns the body Update sends for r: r itself, or a copy whose
// Config carries Task as config.task.
func (r *UpdateAgentRequest) wireBody() (*UpdateAgentRequest, error) {
	if r == nil || r.Task == "" {
		return r, nil
	}
	if r.Config != nil && r.Config.Task != "" {
		return nil, fmt.Errorf("update agent: set Task or Config.Task, not both")
	}
	body := *r
	cfg := api.ScionConfig{}
	if r.Config != nil {
		cfg = *r.Config
	}
	cfg.Task = r.Task
	body.Config = &cfg
	return &body, nil
}

// DeleteAgentOptions configures agent deletion.
type DeleteAgentOptions struct {
	DeleteFiles  bool // Also delete agent files
	RemoveBranch bool // Remove git branch
	Force        bool // Force hard-delete even when soft-delete is configured
}

// GetLogsOptions configures log retrieval.
type GetLogsOptions struct {
	Tail  int    // Number of lines from end
	Since string // RFC3339 timestamp
}

// ExecResponse is the response from executing a command.
type ExecResponse struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exitCode"`
}

// List returns agents matching the filter criteria.
func (s *agentService) List(ctx context.Context, opts *ListAgentsOptions) (*ListAgentsResponse, error) {
	query := url.Values{}
	if opts != nil {
		if opts.ProjectID != "" {
			query.Set("projectId", opts.ProjectID)
		}
		if opts.Phase != "" {
			query.Set("phase", opts.Phase)
		}
		if opts.RuntimeBrokerID != "" {
			query.Set("runtimeBrokerId", opts.RuntimeBrokerID)
		}
		if opts.IncludeDeleted {
			query.Set("includeDeleted", "true")
		}
		for k, v := range opts.Labels {
			query.Add("label", fmt.Sprintf("%s=%s", k, v))
		}
		if opts.OwnerID != "" {
			query.Set("ownerId", opts.OwnerID)
		}
		if opts.AncestorID != "" {
			query.Set("ancestorId", opts.AncestorID)
		}
		if opts.HarnessConfig != "" {
			query.Set("harnessConfig", opts.HarnessConfig)
		}
		for _, id := range opts.IDs {
			query.Add("id", id)
		}
		if opts.LineageRootID != "" {
			query.Set("lineageRootId", opts.LineageRootID)
		}
		var includes []string
		if opts.IncludeAuthority {
			includes = append(includes, "authority")
		}
		if opts.IncludeCapabilities {
			includes = append(includes, "capabilities")
		}
		if opts.IncludeDecisions {
			includes = append(includes, "decisions")
		}
		if len(includes) > 0 {
			query.Set("include", strings.Join(includes, ","))
		}
		opts.Page.ToQuery(query)
	}

	resp, err := s.c.getWithQuery(ctx, s.agentsPath(), query, nil)
	if err != nil {
		return nil, err
	}

	type listResponse struct {
		Agents     []Agent   `json:"agents"`
		NextCursor string    `json:"nextCursor,omitempty"`
		TotalCount int       `json:"totalCount,omitempty"`
		ServerTime time.Time `json:"serverTime"`
	}

	result, err := apiclient.DecodeRequired[listResponse](resp)
	if err != nil {
		return nil, err
	}

	return &ListAgentsResponse{
		Agents:     result.Agents,
		ServerTime: result.ServerTime,
		Page: apiclient.PageResult{
			NextCursor: result.NextCursor,
			TotalCount: result.TotalCount,
		},
	}, nil
}

// Get returns a single agent by ID.
func (s *agentService) Get(ctx context.Context, agentID string) (*Agent, error) {
	resp, err := s.c.get(ctx, s.agentPath(agentID), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Agent](resp)
}

// Create creates a new agent.
func (s *agentService) Create(ctx context.Context, req *CreateAgentRequest) (*CreateAgentResponse, error) {
	resp, err := s.c.post(ctx, s.agentsPath(), req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[CreateAgentResponse](resp)
}

// SubmitEnv submits gathered environment variables for an agent after a 202 env-gather response.
func (s *agentService) SubmitEnv(ctx context.Context, agentID string, req *SubmitEnvRequest) (*CreateAgentResponse, error) {
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/env", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[CreateAgentResponse](resp)
}

// Update updates an agent's metadata and config.
func (s *agentService) Update(ctx context.Context, agentID string, req *UpdateAgentRequest) (*Agent, error) {
	body, err := req.wireBody()
	if err != nil {
		return nil, err
	}
	resp, err := s.c.patch(ctx, s.agentPath(agentID), body, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Agent](resp)
}

// UpdateLabels merges label additions/updates and removals on an agent.
func (s *agentService) UpdateLabels(ctx context.Context, agentID string, req *UpdateAgentLabelsRequest) (*Agent, error) {
	resp, err := s.c.patch(ctx, s.agentPath(agentID)+"/labels", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Agent](resp)
}

// Delete removes an agent.
func (s *agentService) Delete(ctx context.Context, agentID string, opts *DeleteAgentOptions) error {
	resp, err := s.c.delete(ctx, s.deletePath(agentID, opts), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// deletePath builds the DELETE URL, with the query parameters for opts.
func (s *agentService) deletePath(agentID string, opts *DeleteAgentOptions) string {
	return withDeleteAgentQuery(s.agentPath(agentID), opts)
}

// withDeleteAgentQuery appends the DELETE query parameters for opts to path.
// It is shared by the agent-scoped and project-scoped delete calls so both
// encode the options identically. A nil opts sends no parameters, leaving the
// server defaults in place.
func withDeleteAgentQuery(path string, opts *DeleteAgentOptions) string {
	if opts == nil {
		return path
	}
	query := url.Values{}
	// Server defaults deleteFiles/removeBranch to true, so only send
	// the parameter when the caller explicitly wants to preserve them.
	if !opts.DeleteFiles {
		query.Set("deleteFiles", "false")
	}
	if !opts.RemoveBranch {
		query.Set("removeBranch", "false")
	}
	if opts.Force {
		query.Set("force", "true")
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return path
}

// Start starts a stopped agent via the hub's /start lifecycle action. It
// sends no request body.
//
// The hub's /start route also accepts an optional {"forceResume":true} body
// (hub.AgentLifecycleStartRequest), which resumes the interrupted harness
// session of an agent in phase=error. The client deliberately does not expose
// it here: the scion CLI reaches force-resume through the create path
// instead (`scion resume --force` sends CreateAgentRequest with Resume and
// ForceResume set), which also covers an agent that is not yet provisioned
// or no longer exists on the hub. No caller needs force-resume on Start
// (ptone/scion#2864).
func (s *agentService) Start(ctx context.Context, agentID string) (*LifecycleResponse, error) {
	return s.lifecycle(ctx, agentID, "start")
}

// Stop stops a running agent.
func (s *agentService) Stop(ctx context.Context, agentID string) (*LifecycleResponse, error) {
	return s.lifecycle(ctx, agentID, "stop")
}

// Suspend pauses a running agent, preserving state for later resume.
func (s *agentService) Suspend(ctx context.Context, agentID string) (*LifecycleResponse, error) {
	return s.lifecycle(ctx, agentID, "suspend")
}

// SnapshotTagRequest is the request body for AgentService.SnapshotTag.
type SnapshotTagRequest struct {
	Name      string `json:"name"`
	Published bool   `json:"published,omitempty"`
	Force     bool   `json:"force,omitempty"`
}

// SnapshotTagInfo describes a created Substrate snapshot Tag.
type SnapshotTagInfo struct {
	Atespace  string `json:"atespace"`
	Name      string `json:"name"`
	Published bool   `json:"published"`
	Template  string `json:"template,omitempty"`
	State     string `json:"state,omitempty"`
}

// SnapshotTagResponse is the response from AgentService.SnapshotTag.
type SnapshotTagResponse struct {
	Agent *Agent           `json:"agent"`
	Tag   *SnapshotTagInfo `json:"tag"`
}

// RevertAgentRequest is the optional request body for AgentService.RevertWithOptions.
type RevertAgentRequest struct {
	Force bool `json:"force,omitempty"`
}

// RevertAgentResponse is the response from AgentService.Revert and RevertWithOptions.
type RevertAgentResponse struct {
	Agent    *Agent `json:"agent"`
	Reverted bool   `json:"reverted"`
}

// SnapshotTag prepares, suspends, and tags an agent's Substrate snapshot.
func (s *agentService) SnapshotTag(ctx context.Context, agentID string, req *SnapshotTagRequest) (*SnapshotTagResponse, error) {
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/"+api.AgentActionSnapshotTag, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[SnapshotTagResponse](resp)
}

// Revert rolls an agent back in place to its last durable Substrate snapshot.
func (s *agentService) Revert(ctx context.Context, agentID string) (*RevertAgentResponse, error) {
	return s.RevertWithOptions(ctx, agentID, nil)
}

// RevertWithOptions rolls an agent back in place to its last durable Substrate
// snapshot with optional request fields (such as Force).
func (s *agentService) RevertWithOptions(ctx context.Context, agentID string, req *RevertAgentRequest) (*RevertAgentResponse, error) {
	var body any
	if req != nil {
		body = req
	}
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/"+api.AgentActionRevert, body, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[RevertAgentResponse](resp)
}

// Restart restarts an agent.
func (s *agentService) Restart(ctx context.Context, agentID string) (*LifecycleResponse, error) {
	return s.lifecycle(ctx, agentID, "restart")
}

// LifecycleResponse is the result of a start, stop, suspend or restart.
type LifecycleResponse struct {
	// Agent is the agent as the hub left it, when the hub returned it.
	Agent *Agent
	// Warnings are messages the hub raised while applying the action.
	Warnings []string
	// Queued is true when the hub accepted the action but has not applied
	// it yet (HTTP 202), for example a stop for an agent whose broker is
	// offline, which runs when the broker reconnects.
	Queued bool
}

// lifecycle posts a lifecycle action and decodes the hub's response. The
// body is the agent plus an optional warnings list; a body that cannot be
// decoded is ignored, since the action itself succeeded.
func (s *agentService) lifecycle(ctx context.Context, agentID, action string) (*LifecycleResponse, error) {
	return s.lifecycleWithBody(ctx, agentID, action, nil)
}

// lifecycleWithBody is lifecycle with a request body; a nil reqBody posts
// none.
func (s *agentService) lifecycleWithBody(ctx context.Context, agentID, action string, reqBody interface{}) (*LifecycleResponse, error) {
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/"+action, reqBody, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, apiclient.ParseErrorResponse(resp)
	}
	out := &LifecycleResponse{Queued: resp.StatusCode == http.StatusAccepted}
	var body struct {
		Agent
		Warnings []string `json:"warnings,omitempty"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err == nil {
		out.Warnings = body.Warnings
		if body.ID != "" {
			agent := body.Agent
			out.Agent = &agent
		}
	}
	return out, nil
}

// LifecycleStartOptions is the optional body of a start or restart.
type LifecycleStartOptions struct {
	// AcceptAsyncLaunch opts in to a non-blocking start or restart. A Hub
	// that has async start enabled may then answer as soon as the broker
	// accepts the start, with the agent in a pre-running phase and an
	// active Launch; the client follows the launch with WaitForLaunch. A
	// Hub that does not support or enable it ignores the field and answers
	// synchronously.
	AcceptAsyncLaunch bool `json:"acceptAsyncLaunch,omitempty"`
}

// LifecycleOptionsStarter starts or restarts an agent with options. It is a
// separate interface so AgentService implementations outside this package
// are not affected; the client's agent service implements it.
type LifecycleOptionsStarter interface {
	// StartWithOptions is Start with a request body. Zero options post no
	// body, exactly like Start. It never asks for a force-resume.
	StartWithOptions(ctx context.Context, agentID string, opts LifecycleStartOptions) (*LifecycleResponse, error)
	// RestartWithOptions is Restart with a request body. Zero options post
	// no body, exactly like Restart.
	RestartWithOptions(ctx context.Context, agentID string, opts LifecycleStartOptions) (*LifecycleResponse, error)
}

var _ LifecycleOptionsStarter = (*agentService)(nil)

// StartWithOptions starts a stopped agent with options; see
// LifecycleOptionsStarter.
func (s *agentService) StartWithOptions(ctx context.Context, agentID string, opts LifecycleStartOptions) (*LifecycleResponse, error) {
	return s.lifecycleWithBody(ctx, agentID, "start", lifecycleStartBody(opts))
}

// RestartWithOptions restarts an agent with options; see
// LifecycleOptionsStarter.
func (s *agentService) RestartWithOptions(ctx context.Context, agentID string, opts LifecycleStartOptions) (*LifecycleResponse, error) {
	return s.lifecycleWithBody(ctx, agentID, "restart", lifecycleStartBody(opts))
}

// lifecycleStartBody returns the body for opts: nil (no body) for zero
// options, so a plain start or restart is unchanged on the wire.
func lifecycleStartBody(opts LifecycleStartOptions) interface{} {
	if opts == (LifecycleStartOptions{}) {
		return nil
	}
	return opts
}

// LifecycleSuspendOptions is the optional body of a suspend request.
type LifecycleSuspendOptions struct {
	Reason string `json:"reason,omitempty"`
	Force  bool   `json:"force,omitempty"`
}

// LifecycleOptionsSuspender suspends an agent with options. It is a separate
// interface so AgentService implementations outside this package are not
// affected; the client's agent service implements it.
type LifecycleOptionsSuspender interface {
	// SuspendWithOptions is Suspend with a request body. Zero options post no
	// body, exactly like Suspend.
	SuspendWithOptions(ctx context.Context, agentID string, opts LifecycleSuspendOptions) (*LifecycleResponse, error)
}

var _ LifecycleOptionsSuspender = (*agentService)(nil)

// SuspendWithOptions suspends a running agent with options; see
// LifecycleOptionsSuspender.
func (s *agentService) SuspendWithOptions(ctx context.Context, agentID string, opts LifecycleSuspendOptions) (*LifecycleResponse, error) {
	return s.lifecycleWithBody(ctx, agentID, "suspend", lifecycleSuspendBody(opts))
}

// lifecycleSuspendBody returns the body for opts: nil (no body) for zero
// options, so a plain suspend is unchanged on the wire.
func lifecycleSuspendBody(opts LifecycleSuspendOptions) interface{} {
	if opts == (LifecycleSuspendOptions{}) {
		return nil
	}
	return opts
}

// ResetAuth injects a fresh token into a running agent without restarting.
func (s *agentService) ResetAuth(ctx context.Context, agentID string) error {
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/reset-auth", nil, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// ScopeReissuer re-issues an agent's role scopes from its delegator's
// current authority (hub super-admin only). It is a separate interface so
// AgentService implementations outside this package are not affected;
// the client's agent service implements it.
type ScopeReissuer interface {
	ReissueScopes(ctx context.Context, agentID string, dryRun bool) (*ScopeReissueResult, error)
}

// AcknowledgeMountsResult is the response from
// POST /api/v1/agents/{id}/acknowledge-mounts (ptone/scion#7171).
type AcknowledgeMountsResult struct {
	AgentID        string    `json:"agentId,omitempty"`
	Status         string    `json:"status"`
	Agent          string    `json:"agent"`
	ContainerID    string    `json:"containerId,omitempty"`
	MissingIndices []int     `json:"missingIndices,omitempty"`
	BindsDigest    string    `json:"bindsDigest,omitempty"`
	AcknowledgedBy string    `json:"acknowledgedBy,omitempty"`
	AcknowledgedAt time.Time `json:"acknowledgedAt"`
}

// MountAcknowledger runs a live bind-mount check on an agent's container and
// acknowledges a missing host bind source hold (hub admin only). It is a
// separate interface so AgentService implementations outside this package are
// not affected; the client's agent service implements it.
type MountAcknowledger interface {
	AcknowledgeMounts(ctx context.Context, agentID string) (*AcknowledgeMountsResult, error)
}

var _ MountAcknowledger = (*agentService)(nil)

// AcknowledgeMounts calls POST /api/v1/agents/{id}/acknowledge-mounts.
func (s *agentService) AcknowledgeMounts(ctx context.Context, agentID string) (*AcknowledgeMountsResult, error) {
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/acknowledge-mounts", nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[AcknowledgeMountsResult](resp)
}

// ScopeReissueWithheld is one candidate scope left out of the re-issued set.
type ScopeReissueWithheld struct {
	Scope string `json:"scope"`
	Cause string `json:"cause"`
}

// ScopeReissueCeilingSource names where the re-issued ceiling came from.
type ScopeReissueCeilingSource struct {
	DelegatorKind        string `json:"delegator_kind"`
	DelegatorID          string `json:"delegator_id"`
	SourceCredentialKind string `json:"source_credential_kind"`
	SourceCredentialID   string `json:"source_credential_id,omitempty"`
	CeilingKind          string `json:"ceiling_kind"`
}

// ScopeReissueResult is the hub's answer to a scope re-issue.
type ScopeReissueResult struct {
	OpID               string                    `json:"op_id"`
	AgentID            string                    `json:"agent_id"`
	DryRun             bool                      `json:"dry_run"`
	Noop               bool                      `json:"noop"`
	Added              []string                  `json:"added"`
	Removed            []string                  `json:"removed"`
	Kept               []string                  `json:"kept"`
	Withheld           []ScopeReissueWithheld    `json:"withheld"`
	RoleBefore         string                    `json:"role_before"`
	RoleAfter          string                    `json:"role_after"`
	CeilingSource      ScopeReissueCeilingSource `json:"ceiling_source"`
	EdgeReplaced       string                    `json:"edge_replaced,omitempty"`
	EdgeNew            string                    `json:"edge_new,omitempty"`
	CredentialsRevoked int                       `json:"credentials_revoked"`
	Dispatched         bool                      `json:"dispatched"`
	DispatchError      string                    `json:"dispatch_error,omitempty"`
	// ReloadUnconfirmed is set when the new credential was delivered but
	// the running agent did not confirm the reload.
	ReloadUnconfirmed string `json:"reload_unconfirmed,omitempty"`
	Message           string `json:"message"`
}

// ReissueScopes posts {"reissue_scopes": true, "dry_run": dryRun} to the
// agent's reset-auth route. It is not retried: a request that may have
// committed is re-run by the operator, where it is a no-op.
func (s *agentService) ReissueScopes(ctx context.Context, agentID string, dryRun bool) (*ScopeReissueResult, error) {
	body := map[string]bool{"reissue_scopes": true, "dry_run": dryRun}
	resp, err := s.c.postNoRetry(ctx, s.agentPath(agentID)+"/reset-auth", body, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ScopeReissueResult](resp)
}

// BulkScopeReissuer runs the hub-wide scope re-issue (hub super-admin
// only). Dry run unless apply is true. The client's agent service
// implements it.
type BulkScopeReissuer interface {
	ReissueScopesAll(ctx context.Context, apply bool) (*ScopeReissueBulkResult, error)
}

// ScopeReissueBulkAgent is one agent's outcome in a bulk re-issue.
type ScopeReissueBulkAgent struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	ProjectID     string   `json:"project_id"`
	Depth         int      `json:"depth"`
	Outcome       string   `json:"outcome"`
	Cause         string   `json:"cause,omitempty"`
	Added         []string `json:"added,omitempty"`
	Removed       []string `json:"removed,omitempty"`
	RoleBefore    string   `json:"role_before,omitempty"`
	RoleAfter     string   `json:"role_after,omitempty"`
	OpID          string   `json:"op_id,omitempty"`
	DispatchError string   `json:"dispatch_error,omitempty"`
	// ReloadUnconfirmed is set on a "changed" agent whose new credential
	// was delivered but whose running agent did not confirm the reload.
	ReloadUnconfirmed string `json:"reload_unconfirmed,omitempty"`
}

// ScopeReissueBulkRef names an agent in a bulk result list.
type ScopeReissueBulkRef struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Cause string `json:"cause,omitempty"`
}

// ScopeReissueBulkResult is the hub's answer to a bulk re-issue.
type ScopeReissueBulkResult struct {
	BatchOpID  string                  `json:"batch_op_id"`
	DryRun     bool                    `json:"dry_run"`
	Total      int                     `json:"total"`
	Succeeded  []ScopeReissueBulkRef   `json:"succeeded"`
	Noop       []ScopeReissueBulkRef   `json:"noop"`
	Refused    []ScopeReissueBulkRef   `json:"refused"`
	PushFailed []ScopeReissueBulkRef   `json:"push_failed"`
	Agents     []ScopeReissueBulkAgent `json:"agents"`
	// DepthUnresolved lists agents whose delegation edge could not be read
	// when ordering the run.
	DepthUnresolved []string `json:"depth_unresolved"`
	// BatchAuditRecorded is false when the hub could not write the batch
	// audit row.
	BatchAuditRecorded bool `json:"batch_audit_recorded"`
}

// ReissueScopesAll posts the bulk re-issue to the admin reset-auth-all
// route. It is not retried. The run can take much longer than the client's
// default request timeout, so this one call waits until ctx's deadline
// instead (callers must set one).
func (s *agentService) ReissueScopesAll(ctx context.Context, apply bool) (*ScopeReissueBulkResult, error) {
	body := map[string]bool{"reissue_scopes": true, "dry_run": !apply}
	tr := *s.c.transport
	if deadline, ok := ctx.Deadline(); ok && tr.HTTPClient != nil {
		hc := *tr.HTTPClient
		hc.Timeout = time.Until(deadline)
		tr.HTTPClient = &hc
	}
	resp, err := tr.PostNoRetry(ctx, "/api/v1/admin/agents/reset-auth-all", body, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ScopeReissueBulkResult](resp)
}

// StopAll stops all running agents in scope.
func (s *agentService) StopAll(ctx context.Context) (*StopAllResponse, error) {
	resp, err := s.c.post(ctx, s.agentsPath()+"/stop-all", nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[StopAllResponse](resp)
}

// Restore restores a soft-deleted agent.
func (s *agentService) Restore(ctx context.Context, agentID string) (*Agent, error) {
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/restore", nil, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Agent](resp)
}

// SendMessage sends a message to an agent.
func (s *agentService) SendMessage(ctx context.Context, agentID string, message string, interrupt bool) error {
	body := struct {
		Message   string `json:"message"`
		Interrupt bool   `json:"interrupt,omitempty"`
	}{
		Message:   message,
		Interrupt: interrupt,
	}
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/message", body, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// MessageResponse is the parsed response from a successful agent message delivery.
type MessageResponse struct {
	MessageID  string `json:"message_id"`
	Status     string `json:"status"`
	Held       bool   `json:"held,omitempty"`
	Agent      string `json:"agent"`
	AgentPhase string `json:"agent_phase"`
	// Deferred is set when Status is "deferred": the recipient is
	// mid-`scion reincarnate` (design agent-reincarnate §3.7). The message
	// was saved to conversation history but not dispatched.
	Deferred string `json:"deferred,omitempty"`
	// ConversationID is the conversation the message was recorded in, so
	// the sender can reply into it. Empty on hubs that predate this field,
	// or when the message was not recorded in a conversation.
	ConversationID string `json:"conversation_id,omitempty"`
	// Cursor is the opaque eventfeed cursor positioned at the persisted
	// message's conversation sequence, allocated atomically with the message.
	Cursor string `json:"cursor,omitempty"`
	// MentionResults reports the outcome of server-side @mention fan-out,
	// one entry per resolved mention name. Empty when the message had no
	// mentions, or on hubs that predate this field.
	MentionResults []messages.MentionResult `json:"mention_results,omitempty"`
	// ArtifactWarning is set when artifact references the message named
	// were not attached. Empty on hubs that predate this field.
	ArtifactWarning string `json:"artifact_warning,omitempty"`

	// AttachmentWarnings lists attachments the hub could not record on the
	// message, which was still sent without them. Empty when every
	// attachment was recorded, or on hubs that predate this field.
	AttachmentWarnings []AttachmentWarning `json:"attachment_warnings,omitempty"`
}

// AttachmentWarning names one attachment the hub could not record or bind on a
// sent message, for example because the file was staged on a different broker
// than the hub or because a named upload was already bound to another message.
type AttachmentWarning struct {
	// ID is the uploaded attachment ID when the warning concerns a named
	// attachment upload that could not be bound.
	ID string `json:"id,omitempty"`
	// Path is the attachment path or filename as sent.
	Path string `json:"path"`
	// Reason is the hub's short explanation.
	Reason string `json:"reason"`
}

// SendMessageOptions holds the optional parameters for
// SendStructuredMessageWithOptions.
type SendMessageOptions struct {
	// Interrupt the harness before sending.
	Interrupt bool
	// Notify subscribes the sender to status notifications for the target agent.
	Notify bool
	// Wake resumes a suspended target agent before delivering the message.
	Wake bool
	// Mentions lists agent slugs to receive mention notifications, in
	// addition to any @mentions the server extracts from the body. The
	// primary recipient and the sender are excluded automatically.
	Mentions []string
	// AttachmentIDs names attachments the sender uploaded
	// (AttachmentUploader.UploadAttachments), by id (ptone/scion#4596).
	AttachmentIDs []string
	// ReplyToMessageID is an optional stored message ID (UUID) in the same
	// conversation that this message replies to.
	ReplyToMessageID string
	// ClientTimezone is the client's auto-detected IANA time zone name, used
	// by the hub when the human sender has no pinned profile time zone
	// (ptone/scion#10366).
	ClientTimezone string
	// ThreadRef carries a Google Chat thread resource name
	// ("spaces/<space>/threads/<thread>") for user-authenticated scion-chat-app
	// inbound messages.
	// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
	ThreadRef string
}

// SendStructuredMessage sends a structured message to an agent.
// If notify is true, the sender subscribes to status notifications for the target agent.
// If wake is true, a suspended agent will be resumed before delivering the message.
func (s *agentService) SendStructuredMessage(ctx context.Context, agentID string, msg *messages.StructuredMessage, interrupt bool, notify bool, wake bool) (*MessageResponse, error) {
	return s.SendStructuredMessageWithOptions(ctx, agentID, msg, SendMessageOptions{
		Interrupt: interrupt,
		Notify:    notify,
		Wake:      wake,
	})
}

// SendStructuredMessageWithOptions sends a structured message to an agent
// with an explicit mentions list. See AgentService.SendStructuredMessageWithOptions.
func (s *agentService) SendStructuredMessageWithOptions(ctx context.Context, agentID string, msg *messages.StructuredMessage, opts SendMessageOptions) (*MessageResponse, error) {
	body := struct {
		StructuredMessage *messages.StructuredMessage `json:"structured_message"`
		Interrupt         bool                        `json:"interrupt,omitempty"`
		Notify            bool                        `json:"notify,omitempty"`
		Wake              bool                        `json:"wake,omitempty"`
		Mentions          []string                    `json:"mentions,omitempty"`
		AttachmentIDs     []string                    `json:"attachment_ids,omitempty"`
		ReplyToMessageID  string                      `json:"reply_to_message_id,omitempty"`
		ClientTimezone    string                      `json:"client_timezone,omitempty"`
		// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
		ThreadRef string `json:"thread_ref,omitempty"`
	}{
		StructuredMessage: msg,
		Interrupt:         opts.Interrupt,
		Notify:            opts.Notify,
		Wake:              opts.Wake,
		Mentions:          opts.Mentions,
		AttachmentIDs:     opts.AttachmentIDs,
		ReplyToMessageID:  opts.ReplyToMessageID,
		ClientTimezone:    opts.ClientTimezone,
		ThreadRef:         opts.ThreadRef,
	}
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/message", body, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[MessageResponse](resp)
}

// SendKeys implements AgentService.SendKeys. See that method's doc comment
// for the no-replay and error-fidelity guarantees; agentPath already honors
// project scoping, so the same call reaches either public route shape
// (.design/agent-keys-contract.md §2.1) depending on whether this service was
// obtained from Client.Agents() or Client.ProjectAgents(projectID).
func (s *agentService) SendKeys(ctx context.Context, agentID string, keys string) (*agentkeys.Response, error) {
	resp, err := s.c.postNoRetry(ctx, s.agentPath(agentID)+"/keys", agentkeys.Request{Keys: keys}, nil)
	if err != nil {
		// No response was received at all (connection refused/reset, DNS
		// failure, context deadline, ...): honest uncertainty, not a 503/502
		// to reclassify. The caller must not infer either outcome from this.
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return nil, apiclient.ParseErrorResponse(resp)
	}

	// Contract §2.4: the ONLY success shape is HTTP 200 with
	// Response.Status == agentkeys.StatusDispatched. Nothing else — a 204,
	// a 2xx the server never defines, or an unfollowed 3xx — may be reported
	// as success: each is either a response this contract never promises
	// (so treating it as success would be a guess, not a decision) or a
	// response DoNoRetry's "do not follow the redirect" contract leaves
	// unresolved. Either way the caller must receive "unknown", never
	// "dispatched" and never a nil *Response with a nil error.
	if resp.StatusCode != http.StatusOK {
		return nil, &apiclient.APIError{
			StatusCode: resp.StatusCode,
			Code:       string(agentkeys.OutcomeKeysOutcomeUnknown),
			Message:    fmt.Sprintf("unexpected keys response status %d (only 200 means dispatched)", resp.StatusCode),
		}
	}

	var result agentkeys.Response
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, &apiclient.APIError{
			StatusCode: resp.StatusCode,
			Code:       string(agentkeys.OutcomeKeysOutcomeUnknown),
			Message:    "could not decode keys response body",
		}
	}
	if result.Status != agentkeys.StatusDispatched {
		return nil, &apiclient.APIError{
			StatusCode: resp.StatusCode,
			Code:       string(agentkeys.OutcomeKeysOutcomeUnknown),
			Message:    fmt.Sprintf("unexpected keys response status %q (not %q)", result.Status, agentkeys.StatusDispatched),
		}
	}
	return &result, nil
}

// OutboundMessageRequest is the request body for sending an outbound message
// from an agent. The recipient may be a human user or another agent; the hub
// determines the delivery path from the addressing fields.
type OutboundMessageRequest struct {
	Recipient        string            `json:"recipient,omitempty"`
	RecipientID      string            `json:"recipient_id,omitempty"`
	Msg              string            `json:"msg"`
	Type             string            `json:"type,omitempty"`
	Urgent           bool              `json:"urgent,omitempty"`
	Attachments      []string          `json:"attachments,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	ConversationID   string            `json:"conversation_id,omitempty"`
	ConversationRef  string            `json:"conversation_ref,omitempty"`
	ReplyToMessageID string            `json:"reply_to_message_id,omitempty"`
	// Wake requests that a suspended target agent be resumed before
	// delivering the message. Ignored for non-agent recipients.
	Wake bool `json:"wake,omitempty"`
	// AttachmentIDs names attachments the sending agent uploaded, by id
	// (ptone/scion#4596). Attachments keeps meaning staged paths.
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
	// Decisions makes the message a decision prompt: the decisions as the JSON
	// array scion message takes. The hub validates them (the web.decisions
	// experiment); Msg is then the optional intro.
	Decisions json.RawMessage `json:"decisions,omitempty"`
	// DecisionsUpdate lets Decisions replace decisions whose keys exist.
	DecisionsUpdate bool `json:"decisions_update,omitempty"`
	// SecretRequests makes the message a secret request prompt: the requested
	// keys as a JSON array of SecretRequestInput. The hub validates them (the
	// hub.agent_secrets experiment); Msg is then the optional intro.
	SecretRequests json.RawMessage `json:"secret_requests,omitempty"`
	// SecretRequestsUpdate lets SecretRequests replace pending secret requests
	// whose keys already exist.
	SecretRequestsUpdate bool `json:"secret_requests_update,omitempty"`
	// CommandRequest makes the message a command-execution proposal for a named
	// human to approve (hub.command_requests experiment).
	CommandRequest json.RawMessage `json:"command_request,omitempty"`
	// CommandRequestUpdate lets CommandRequest replace a pending command request
	// for the same key.
	CommandRequestUpdate bool `json:"command_request_update,omitempty"`
	// Update carries the typed proactive update payload when addressing
	// voice-delegate:<user-id> (ptone/scion#12549).
	Update *ProactiveUpdateInput `json:"update,omitempty"`
}

// ProactiveUpdateInput is the typed proactive update payload attached to
// OutboundMessageRequest when addressing voice-delegate:<user-id>.
type ProactiveUpdateInput struct {
	Kind             string `json:"kind"`
	Topic            string `json:"topic,omitempty"`
	State            string `json:"state"`
	PreviousRevision *int64 `json:"previous_revision,omitempty"`
	Summary          string `json:"summary"`
	DecisionID       string `json:"decision_id,omitempty"`
	IdempotencyKey   string `json:"idempotency_key,omitempty"`
}

// ProactiveUpdateOutcome reports the outcome of a proactive update submission
// without leaking user presence, mute state, quiet hours, or playback state.
type ProactiveUpdateOutcome struct {
	Status        string `json:"status"`
	UpdateID      string `json:"update_id,omitempty"`
	TopicRevision int64  `json:"topic_revision,omitempty"`
}

// ProactiveEligibilityRequest is the request body for
// POST /api/v1/agents/{id}/proactive-eligibility.
type ProactiveEligibilityRequest struct {
	Recipient string `json:"recipient"`
	Category  string `json:"category"`
}

// ProactiveEligibilityResponse is the strictly boolean response of
// POST /api/v1/agents/{id}/proactive-eligibility.
type ProactiveEligibilityResponse struct {
	Eligible bool `json:"eligible"`
}

// DecisionSendResult is one decision of a sent decision prompt.
type DecisionSendResult struct {
	Key      string            `json:"key"`
	Version  int               `json:"version"`
	Ref      string            `json:"ref"`
	RowID    string            `json:"row_id,omitempty"`
	Replaced *DecisionReplaced `json:"replaced"`
}

// DecisionReplaced is the version a decision prompt replaced.
// For a decided version, Answer is the effective answer's label and
// AnsweredBy who gave it (the name, else the email).
type DecisionReplaced struct {
	Version    int    `json:"version"`
	Status     string `json:"status"`
	Answer     string `json:"answer,omitempty"`
	AnsweredBy string `json:"answered_by,omitempty"`
}

// OutboundMessageResult is the parsed response from a successful outbound
// message send. It carries the server-assigned message identity and delivery
// status so callers can correlate the message or detect ambiguous delivery.
//
// All fields are populated by the server on every 2xx response; omitempty is
// intentionally absent because the contract guarantees non-empty values on
// success. A nil result (with a non-nil error) indicates a non-2xx response.
type OutboundMessageResult struct {
	// MessageID is the server-assigned UUID for the persisted message.
	MessageID string `json:"message_id"`
	// Status is the delivery status reported by the hub (e.g. "sent").
	Status string `json:"status"`
	// Recipient is the wire-format recipient (e.g. "user:alice" or "agent:builder").
	Recipient string `json:"recipient"`
	// RecipientID is the recipient's UUID.
	RecipientID string `json:"recipient_id"`
	// Deferred is set only when Status == "deferred".
	Deferred string `json:"deferred,omitempty"`
	// ConversationID is the conversation the message was recorded in. It is
	// empty on hubs that predate this field, or when the message was not
	// recorded in a conversation.
	ConversationID string `json:"conversation_id,omitempty"`
	// MentionResults reports the outcome of server-side @mention fan-out,
	// one entry per resolved mention name. Empty when the message had no
	// mentions, or on hubs that predate this field.
	MentionResults []messages.MentionResult `json:"mention_results,omitempty"`
	// DefaultAgentResult reports the delivery of a group post to the
	// conversation's default agent. Set only for a group post that
	// @mentioned no agent, in a conversation with a default agent.
	DefaultAgentResult *messages.MentionResult `json:"default_agent_result,omitempty"`
	// WokenAgents lists the agents a group post reached, through
	// @mentions or the conversation's default agent.
	WokenAgents []string `json:"woken_agents,omitempty"`
	// NoAgentWoken is true when a group post reached no agent. Always
	// false for other sends, and on hubs that predate this field.
	NoAgentWoken bool `json:"no_agent_woken,omitempty"`
	// ArtifactWarning is set when artifact references the message named
	// were not attached. Empty on hubs that predate this field.
	ArtifactWarning string `json:"artifact_warning,omitempty"`

	// AttachmentWarnings lists attachments the hub could not record on the
	// message, which was still sent without them. Empty when every
	// attachment was recorded, or on hubs that predate this field.
	AttachmentWarnings []AttachmentWarning `json:"attachment_warnings,omitempty"`

	// Decisions lists the decisions of a decision prompt, one per decision
	// sent; empty for any other message.
	Decisions []DecisionSendResult `json:"decisions,omitempty"`

	// DecisionArtifactNotice is set when a --update decision prompt replaces
	// a prompt that carried artifact references which were omitted from the
	// new prompt, so the sending agent can catch an accidental drop.
	DecisionArtifactNotice string `json:"decision_artifact_notice,omitempty"`

	// SecretRequests lists the secret requests of a secret-request prompt, one
	// per key sent; empty for any other message.
	SecretRequests []messages.SecretRequestSendResult `json:"secret_requests,omitempty"`

	// CommandRequest reports the created command request row when sending a
	// command-request prompt; nil for any other message.
	CommandRequest *messages.CommandRequestSendResult `json:"command_request,omitempty"`

	// UpdateOutcome reports the recorded/duplicate outcome for a proactive
	// update submission; nil for any other message.
	UpdateOutcome *ProactiveUpdateOutcome `json:"update_outcome,omitempty"`
}

// SendOutboundMessage sends a message from an agent via the outbound endpoint.
// Returns the server-assigned message identity and delivery status, or a
// structured error on failure. The SDK adds no retry or fallback routing;
// send budget, policy, and capabilities are server-enforced.
func (s *agentService) SendOutboundMessage(ctx context.Context, agentID string, msg *OutboundMessageRequest) (*OutboundMessageResult, error) {
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/outbound-message", msg, nil)
	if err != nil {
		return nil, err
	}
	// No body is valid here: the CLI prints a minimal confirmation on a 204.
	return apiclient.DecodeResponse[OutboundMessageResult](resp)
}

// CheckProactiveEligibility checks whether the calling agent is eligible to
// send a proactive update of req.Category to req.Recipient (voice-delegate:<user-id>).
func (s *agentService) CheckProactiveEligibility(ctx context.Context, agentID string, req *ProactiveEligibilityRequest) (*ProactiveEligibilityResponse, error) {
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/proactive-eligibility", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProactiveEligibilityResponse](resp)
}

// Exec executes a command in an agent container.
func (s *agentService) Exec(ctx context.Context, agentID string, command []string, timeout int) (*ExecResponse, error) {
	body := struct {
		Command []string `json:"command"`
		Timeout int      `json:"timeout,omitempty"`
	}{
		Command: command,
		Timeout: timeout,
	}
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/exec", body, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ExecResponse](resp)
}

// AgentScreen is the saved terminal screen returned by GET .../agents/{id}/screen.
type AgentScreen struct {
	AgentID    string    `json:"agentId"`
	Content    string    `json:"content"`
	CapturedAt time.Time `json:"capturedAt"`
	Truncated  bool      `json:"truncated"`
	Phase      string    `json:"phase"`
}

// GetScreen retrieves the terminal screen saved before an agent's most recent suspend.
func (s *agentService) GetScreen(ctx context.Context, agentID string) (*AgentScreen, error) {
	resp, err := s.c.get(ctx, s.agentPath(agentID)+"/screen", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[AgentScreen](resp)
}

// GetLogs retrieves agent logs.
func (s *agentService) GetLogs(ctx context.Context, agentID string, opts *GetLogsOptions) (string, error) {
	query := url.Values{}
	if opts != nil {
		if opts.Tail > 0 {
			query.Set("tail", fmt.Sprintf("%d", opts.Tail))
		}
		if opts.Since != "" {
			query.Set("since", opts.Since)
		}
	}

	resp, err := s.c.getWithQuery(ctx, s.agentPath(agentID)+"/logs", query, nil)
	if err != nil {
		return "", err
	}

	type logsResponse struct {
		Logs string `json:"logs"`
	}

	result, err := apiclient.DecodeRequired[logsResponse](resp)
	if err != nil {
		return "", err
	}
	return result.Logs, nil
}

// GetCloudLogsOptions configures cloud log retrieval.
type GetCloudLogsOptions struct {
	Tail     int
	Since    string
	Until    string
	Severity string
	BrokerID string
}

// CloudLogsResponse is the response from querying cloud logs.
type CloudLogsResponse struct {
	Entries       []CloudLogEntry `json:"entries"`
	NextPageToken string          `json:"nextPageToken,omitempty"`
	HasMore       bool            `json:"hasMore"`
}

// CloudLogEntry represents a structured log entry from Cloud Logging.
type CloudLogEntry struct {
	Timestamp      time.Time              `json:"timestamp"`
	Severity       string                 `json:"severity"`
	Message        string                 `json:"message"`
	Labels         map[string]string      `json:"labels,omitempty"`
	Resource       map[string]interface{} `json:"resource,omitempty"`
	JSONPayload    map[string]interface{} `json:"jsonPayload,omitempty"`
	InsertID       string                 `json:"insertId"`
	SourceLocation *SourceLocation        `json:"sourceLocation,omitempty"`
}

// SourceLocation identifies the source code location of a log entry.
type SourceLocation struct {
	File     string `json:"file,omitempty"`
	Line     string `json:"line,omitempty"`
	Function string `json:"function,omitempty"`
}

// GetCloudLogs retrieves structured log entries from Cloud Logging.
func (s *agentService) GetCloudLogs(ctx context.Context, agentID string, opts *GetCloudLogsOptions) (*CloudLogsResponse, error) {
	query := url.Values{}
	if opts != nil {
		if opts.Tail > 0 {
			query.Set("tail", fmt.Sprintf("%d", opts.Tail))
		}
		if opts.Since != "" {
			query.Set("since", opts.Since)
		}
		if opts.Until != "" {
			query.Set("until", opts.Until)
		}
		if opts.Severity != "" {
			query.Set("severity", opts.Severity)
		}
		if opts.BrokerID != "" {
			query.Set("broker_id", opts.BrokerID)
		}
	}

	resp, err := s.c.getWithQuery(ctx, s.agentPath(agentID)+"/cloud-logs", query, nil)
	if err != nil {
		return nil, err
	}

	return apiclient.DecodeRequired[CloudLogsResponse](resp)
}

// StreamCloudLogs opens an SSE connection for streaming cloud log entries.
func (s *agentService) StreamCloudLogs(ctx context.Context, agentID string, opts *GetCloudLogsOptions, handler func(CloudLogEntry)) error {
	query := url.Values{}
	if opts != nil {
		if opts.Severity != "" {
			query.Set("severity", opts.Severity)
		}
		if opts.BrokerID != "" {
			query.Set("broker_id", opts.BrokerID)
		}
	}

	headers := http.Header{}
	headers.Set("Accept", "text/event-stream")

	resp, err := s.c.getWithQuery(ctx, s.agentPath(agentID)+"/cloud-logs/stream", query, headers)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return apiclient.CheckResponse(resp)
	}

	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()

		// Skip empty lines, heartbeats, and event type lines
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}

		// Parse data lines
		if strings.HasPrefix(line, "data: ") {
			data := strings.TrimPrefix(line, "data: ")
			var entry CloudLogEntry
			if err := json.Unmarshal([]byte(data), &entry); err != nil {
				continue
			}
			handler(entry)
		}
	}

	return scanner.Err()
}

// SetMessageModeRequest is the request body for changing an agent's message mode.
type SetMessageModeRequest struct {
	Mode    string `json:"mode"`
	Cascade bool   `json:"cascade,omitempty"`
}

// SetMessageModeResponse is the response from changing an agent's message mode.
type SetMessageModeResponse struct {
	AgentID  string          `json:"agent_id"`
	Mode     string          `json:"mode"`
	Previous string          `json:"previous_mode"`
	Cascade  json.RawMessage `json:"cascade,omitempty"`
}

// SetMessageModeOptions configures the set-message-mode call.
type SetMessageModeOptions struct {
	DryRun bool
}

// SetMessageMode changes the messaging mode for an agent.
func (s *agentService) SetMessageMode(ctx context.Context, agentID string, req *SetMessageModeRequest, opts *SetMessageModeOptions) (*SetMessageModeResponse, error) {
	path := s.agentPath(agentID) + "/set_message_mode"
	if opts != nil && opts.DryRun {
		path += "?dryRun=true"
	}
	resp, err := s.c.post(ctx, path, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[SetMessageModeResponse](resp)
}

// Reincarnate requests a `scion reincarnate` migration for an agent (design
// /scion-volumes/scratchpad/projects/agent-migrate/design.md §3.2).
func (s *agentService) Reincarnate(ctx context.Context, agentID string, req *ReincarnateAgentRequest) (*ReincarnateAgentResponse, error) {
	resp, err := s.c.post(ctx, s.agentPath(agentID)+"/reincarnate", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ReincarnateAgentResponse](resp)
}

// ReincarnateAgentRequest is the request body for Reincarnate. Besides
// Handoff and DryRun it carries the patch fields of ptone/scion#3302. A hub
// that predates them ignores ServiceAccount, Role and ThinkingLevel and
// rejects the others with a 400; ReincarnationPlan.Patched tells a client
// whether the hub applied them.
type ReincarnateAgentRequest struct {
	Handoff string `json:"handoff,omitempty"`
	DryRun  bool   `json:"dryRun,omitempty"`
	// TargetBroker (a broker ID, name or slug) asks to move the agent to
	// that broker, which must mount the same NFS export as its current one.
	TargetBroker string `json:"targetBroker,omitempty"`
	// ForceMove, with TargetBroker, allows a move whose workspace cannot
	// travel through a shared NFS export: the workspace is recreated on the
	// target and the agent's local state is given up. A hub that predates
	// it ignores it; MoveVerdict.TransferMode tells a client the hub knows it.
	ForceMove bool `json:"forceMove,omitempty"`

	// Patch fields: each changes the next generation's setting, and later
	// reincarnations keep it. Empty (nil for ThinkingLevel) is unchanged.
	ServiceAccount string             `json:"serviceAccount,omitempty"`
	GCPIdentity    *GCPIdentityConfig `json:"gcpIdentity,omitempty"`
	ApplyPending   *bool              `json:"applyPending,omitempty"`
	Role           string             `json:"role,omitempty"`
	Image          string             `json:"image,omitempty"`
	Model          string             `json:"model,omitempty"`
	ThinkingLevel  *int               `json:"thinkingLevel,omitempty"`
	HarnessAuth    string             `json:"harnessAuth,omitempty"`
	// HarnessConfig (`--harness`) moves the agent to another harness config
	// and resets its home (ptone/scion#7757). A hub that predates it
	// answers 400 "not yet supported".
	HarnessConfig string `json:"harnessConfig,omitempty"`

	// Overrides not yet supported by the hub.
	Env            map[string]string `json:"env,omitempty"`
	TemplateHash   string            `json:"templateHash,omitempty"`
	ResetOverrides bool              `json:"resetOverrides,omitempty"`
	Rollback       bool              `json:"rollback,omitempty"`
}

// ReincarnateAgentResponse is the response body for Reincarnate: 202 for a
// persisted (pending) reincarnation, or 200 for a dry run.
type ReincarnateAgentResponse struct {
	AgentID    string            `json:"agentId"`
	Generation int               `json:"generation"`
	State      string            `json:"state"`
	Plan       ReincarnationPlan `json:"plan"`
	// SourceBrokerID and TargetBrokerID are set when the request named a
	// target broker; they are equal for a plain reincarnation.
	SourceBrokerID string `json:"sourceBrokerId,omitempty"`
	TargetBrokerID string `json:"targetBrokerId,omitempty"`
	// MoveVerdict is the move eligibility verdict of a dry-run move.
	MoveVerdict *MoveVerdict `json:"moveVerdict,omitempty"`
	// TransferMode is how an accepted cross-broker move carries the
	// workspace: "export", "bundle", or "recreate" (a forced move). Empty for
	// a plain reincarnation and from a hub that predates forced moves.
	TransferMode string `json:"transferMode,omitempty"`
}

// MoveVerdict is the hub's eligibility verdict for moving an agent to
// another broker. A refused request carries it in the error details under
// "verdict". Checks lists every check in evaluation order, each passed,
// failed, not_evaluated or waived; treat any other value as not passed.
type MoveVerdict struct {
	Eligible     bool          `json:"eligible"`
	SourceBroker MoveBrokerRef `json:"sourceBroker"`
	TargetBroker MoveBrokerRef `json:"targetBroker"`
	Profile      string        `json:"profile,omitempty"`
	RuntimeType  string        `json:"runtimeType,omitempty"`
	Checks       []MoveCheck   `json:"checks"`
	// TransferMode is how the workspace reaches the target of an eligible
	// move: "export" (carried through a shared NFS export), "bundle"
	// (workspace and $HOME copied through Hub object storage), or "recreate"
	// (provisioned fresh; local state is lost). A hub that predates --force
	// never sets it.
	TransferMode string `json:"transferMode,omitempty"`
	// Consequences lists what an eligible move keeps, carries, recreates
	// and loses.
	Consequences []MoveConsequence `json:"consequences,omitempty"`
	// BundleUnavailable explains why transfer mode "bundle" did not apply when
	// export failed and bundle could not be used.
	BundleUnavailable string `json:"bundleUnavailable,omitempty"`
	// BundleEstimate carries the source broker's stat-only workspace and $HOME
	// estimate when transfer mode "bundle" is selected.
	BundleEstimate *MoveBundleEstimate `json:"bundleEstimate,omitempty"`
}

// MoveBundleEstimate is the stat-only size/entry estimate reported by the
// source broker during move-bundle precheck.
type MoveBundleEstimate struct {
	WorkspaceBytes   int64 `json:"workspaceBytes"`
	WorkspaceEntries int64 `json:"workspaceEntries"`
	HomeBytes        int64 `json:"homeBytes"`
	HomeEntries      int64 `json:"homeEntries"`
}

// MoveConsequence is one item a move keeps, carries, recreates or loses.
type MoveConsequence struct {
	Kind string `json:"kind"` // kept | carried | recreated | lost
	Item string `json:"item"` // stable key, e.g. "identity", "workspace"
	Text string `json:"text"`
}

// MoveBrokerRef identifies a broker in a MoveVerdict.
type MoveBrokerRef struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// MoveCheck is one move eligibility check result.
type MoveCheck struct {
	Name    string `json:"name"`
	Result  string `json:"result"`
	Message string `json:"message,omitempty"`
}

// FieldChange describes an old→new change to a single scalar field on the
// reincarnation plan, with an optional hub-written reason explaining why the
// field changed (or noting broker-side resolution).
type FieldChange struct {
	Old    string `json:"old,omitempty"`
	New    string `json:"new,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// KeyDiff describes an old→new change to a set of map keys (e.g. env var
// names), by name only — never by value.
type KeyDiff struct {
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	Changed []string `json:"changed,omitempty"`
}

// PendingSkippedEdit names a held pending-config edit that a reincarnation
// did not apply and the reason it was skipped.
type PendingSkippedEdit struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// ReincarnationPlan is the old→new diff returned by both a dry run and a real
// reincarnate request.
type ReincarnationPlan struct {
	Template   FieldChange `json:"template"`
	Image      FieldChange `json:"image"`
	HarnessCfg FieldChange `json:"harnessConfig"`
	Model      FieldChange `json:"model"`
	EnvKeys    KeyDiff     `json:"envKeys"`
	Branch     string      `json:"branch"`
	Warnings   []string    `json:"warnings,omitempty"`

	// Patched lists the patch fields the hub applied, in display order.
	Patched []string `json:"patched,omitempty"`
	// Old and new values of patch fields not otherwise on the plan, set
	// only when patched. ThinkingLevel is always populated by current hubs
	// with the resolved effort level for both generations.
	Role           *FieldChange `json:"role,omitempty"`
	ServiceAccount *FieldChange `json:"serviceAccount,omitempty"`
	ThinkingLevel  *FieldChange `json:"thinkingLevel,omitempty"`
	HarnessAuth    *FieldChange `json:"harnessAuth,omitempty"`

	// HomeReset is set when the reincarnation deletes and rebuilds the
	// agent's home (a harness switch); Warnings[0] is then the home-reset
	// warning. Harness is the harness-config name old→new. HarnessName is
	// the resolved harness-config name for the new generation.
	HomeReset   bool         `json:"homeReset,omitempty"`
	Harness     *FieldChange `json:"harness,omitempty"`
	HarnessName string       `json:"harnessName,omitempty"`

	// PendingApplied lists sorted wire keys from agents.pending_config that
	// this reincarnation applies; PendingSkipped lists eligible pending keys
	// that were not applied and why.
	PendingApplied []string             `json:"pendingApplied,omitempty"`
	PendingSkipped []PendingSkippedEdit `json:"pendingSkipped,omitempty"`
}
