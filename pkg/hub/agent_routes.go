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

package hub

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
)

// AgentSubRouteID identifies one agent sub-route shape. Each ID belongs to
// exactly one path form (the by-id form under /api/v1/agents/ or the project
// alias form under /api/v1/projects/{projectId}/agents).
type AgentSubRouteID string

// Agent sub-routes under /api/v1/agents/.
const (
	AgentRouteStopAll                    AgentSubRouteID = "agents.stopAll"
	AgentRouteRoot                       AgentSubRouteID = "agents.byId"
	AgentRoutePTY                        AgentSubRouteID = "agents.pty"
	AgentRouteWorkspace                  AgentSubRouteID = "agents.workspace"
	AgentRouteGroups                     AgentSubRouteID = "agents.groups"
	AgentRoutePorts                      AgentSubRouteID = "agents.ports"
	AgentRoutePortsTunnel                AgentSubRouteID = "agents.ports.tunnel"
	AgentRoutePortItem                   AgentSubRouteID = "agents.ports.item"
	AgentRoutePortProxy                  AgentSubRouteID = "agents.ports.proxy"
	AgentRouteLogs                       AgentSubRouteID = "agents.logs"
	AgentRouteScreen                     AgentSubRouteID = "agents.screen"
	AgentRouteCloudLogs                  AgentSubRouteID = "agents.cloudLogs"
	AgentRouteCloudLogsStream            AgentSubRouteID = "agents.cloudLogs.stream"
	AgentRouteMessageLogs                AgentSubRouteID = "agents.messageLogs"
	AgentRouteMessageLogsStream          AgentSubRouteID = "agents.messageLogs.stream"
	AgentRouteMessages                   AgentSubRouteID = "agents.messages"
	AgentRouteMessagesStream             AgentSubRouteID = "agents.messages.stream"
	AgentRouteSecrets                    AgentSubRouteID = "agents.secrets"
	AgentRouteAuthRefresh                AgentSubRouteID = "agents.authRefresh"
	AgentRouteMetricsSummary             AgentSubRouteID = "agents.metrics.summary"
	AgentRouteUsage                      AgentSubRouteID = "agents.usage"
	AgentRouteUsageBudgets               AgentSubRouteID = "agents.usage.budgets"
	AgentRouteUsageEvents                AgentSubRouteID = "agents.usage.events"
	AgentRouteUsageCapabilities          AgentSubRouteID = "agents.usage.capabilities"
	AgentRouteTrajectoryPrepare          AgentSubRouteID = "agents.trajectory.segments.prepare"
	AgentRouteTrajectoryCommit           AgentSubRouteID = "agents.trajectory.segments.commit"
	AgentRouteTrajectoryContent          AgentSubRouteID = "agents.trajectory.segments.content"
	AgentRouteTrajectorySegments         AgentSubRouteID = "agents.trajectory.segments"
	AgentRouteTrajectoryDownload         AgentSubRouteID = "agents.trajectory.segments.download"
	AgentRouteTrajectoryRuns             AgentSubRouteID = "agents.trajectory.runs"
	AgentRouteTrajectoryRunSessions      AgentSubRouteID = "agents.trajectory.runs.sessions"
	AgentRouteTrajectorySessionDownload  AgentSubRouteID = "agents.trajectory.runs.sessions.download"
	AgentRouteTrajectorySessionContent   AgentSubRouteID = "agents.trajectory.runs.sessions.content"
	AgentRouteActionStatus               AgentSubRouteID = "agents.action.status"
	AgentRouteActionStart                AgentSubRouteID = "agents.action.start"
	AgentRouteActionStop                 AgentSubRouteID = "agents.action.stop"
	AgentRouteActionSuspend              AgentSubRouteID = "agents.action.suspend"
	AgentRouteActionSnapshotTag          AgentSubRouteID = "agents.action.snapshotTag"
	AgentRouteActionRevert               AgentSubRouteID = "agents.action.revert"
	AgentRouteActionRestart              AgentSubRouteID = "agents.action.restart"
	AgentRouteActionMessage              AgentSubRouteID = "agents.action.message"
	AgentRouteActionInterrupt            AgentSubRouteID = "agents.action.interrupt"
	AgentRouteActionExec                 AgentSubRouteID = "agents.action.exec"
	AgentRouteActionRestore              AgentSubRouteID = "agents.action.restore"
	AgentRouteActionEnv                  AgentSubRouteID = "agents.action.env"
	AgentRouteActionTokenRefresh         AgentSubRouteID = "agents.action.tokenRefresh"
	AgentRouteActionRefreshToken         AgentSubRouteID = "agents.action.refreshToken"
	AgentRouteActionJiraToken            AgentSubRouteID = "agents.action.jiraToken"
	AgentRouteActionOutbound             AgentSubRouteID = "agents.action.outboundMessage"
	AgentRouteActionProactiveEligibility AgentSubRouteID = "agents.action.proactiveEligibility"
	AgentRouteActionMetrics              AgentSubRouteID = "agents.action.metrics"
	AgentRouteActionMessageMode          AgentSubRouteID = "agents.action.setMessageMode"
	AgentRouteActionReincarnate          AgentSubRouteID = "agents.action.reincarnate"
	AgentRouteActionResetAuth            AgentSubRouteID = "agents.action.resetAuth"
	AgentRouteActionKeys                 AgentSubRouteID = "agents.action.keys"
	AgentRouteHoldLift                   AgentSubRouteID = "agents.hold.lift"
	AgentRouteAcknowledgeMounts          AgentSubRouteID = "agents.acknowledgeMounts"
	AgentRoutePendingConfig              AgentSubRouteID = "agents.pendingConfig"
	AgentRouteLabels                     AgentSubRouteID = "agents.labels"
	// Agent delegation (.design/agent-delegation.md §18.4).
	AgentRouteDelegations          AgentSubRouteID = "agents.delegations"
	AgentRouteDelegationExchange   AgentSubRouteID = "agents.delegations.exchange"
	AgentRouteDelegationItem       AgentSubRouteID = "agents.delegations.byId"
	AgentRouteDelegationCredential AgentSubRouteID = "agents.delegations.credentials.byId"
	AgentRouteDelegationRevokeAll  AgentSubRouteID = "agents.delegations.revokeAll"
	// MCP client auth (ptone/scion#10066, ptone/scion#12062).
	AgentRouteMCPAuthServers       AgentSubRouteID = "agents.mcpAuth.servers"
	AgentRouteMCPAuthAttempts      AgentSubRouteID = "agents.mcpAuth.attempts"
	AgentRouteMCPAuthAttemptItem   AgentSubRouteID = "agents.mcpAuth.attempts.byId"
	AgentRouteMCPAuthAttemptLink   AgentSubRouteID = "agents.mcpAuth.attempts.authorizationLink"
	AgentRouteMCPAuthAttemptCheck  AgentSubRouteID = "agents.mcpAuth.attempts.check"
	AgentRouteMCPAuthAttemptCancel AgentSubRouteID = "agents.mcpAuth.attempts.cancel"
)

// Agent sub-routes under /api/v1/projects/{projectId}/agents.
const (
	ProjectAgentRouteCollection        AgentSubRouteID = "projects.agents"
	ProjectAgentRouteStopAll           AgentSubRouteID = "projects.agents.stopAll"
	ProjectAgentRouteRoot              AgentSubRouteID = "projects.agents.byId"
	ProjectAgentRouteLogs              AgentSubRouteID = "projects.agents.logs"
	ProjectAgentRouteScreen            AgentSubRouteID = "projects.agents.screen"
	ProjectAgentRouteCloudLogs         AgentSubRouteID = "projects.agents.cloudLogs"
	ProjectAgentRouteCloudLogsStream   AgentSubRouteID = "projects.agents.cloudLogs.stream"
	ProjectAgentRouteMessageLogs       AgentSubRouteID = "projects.agents.messageLogs"
	ProjectAgentRouteMessageLogsStream AgentSubRouteID = "projects.agents.messageLogs.stream"
	ProjectAgentRouteActionStatus      AgentSubRouteID = "projects.agents.action.status"
	ProjectAgentRouteActionStart       AgentSubRouteID = "projects.agents.action.start"
	ProjectAgentRouteActionStop        AgentSubRouteID = "projects.agents.action.stop"
	ProjectAgentRouteActionSuspend     AgentSubRouteID = "projects.agents.action.suspend"
	ProjectAgentRouteActionSnapshotTag AgentSubRouteID = "projects.agents.action.snapshotTag"
	ProjectAgentRouteActionRevert      AgentSubRouteID = "projects.agents.action.revert"
	ProjectAgentRouteActionRestart     AgentSubRouteID = "projects.agents.action.restart"
	ProjectAgentRouteActionMessage     AgentSubRouteID = "projects.agents.action.message"
	ProjectAgentRouteActionInterrupt   AgentSubRouteID = "projects.agents.action.interrupt"
	ProjectAgentRouteActionExec        AgentSubRouteID = "projects.agents.action.exec"
	ProjectAgentRouteActionRestore     AgentSubRouteID = "projects.agents.action.restore"
	ProjectAgentRouteActionEnv         AgentSubRouteID = "projects.agents.action.env"
	ProjectAgentRouteActionOutbound    AgentSubRouteID = "projects.agents.action.outboundMessage"
	ProjectAgentRouteActionMessageMode AgentSubRouteID = "projects.agents.action.setMessageMode"
	ProjectAgentRouteActionReincarnate AgentSubRouteID = "projects.agents.action.reincarnate"
	ProjectAgentRouteActionResetAuth   AgentSubRouteID = "projects.agents.action.resetAuth"
	ProjectAgentRouteActionKeys        AgentSubRouteID = "projects.agents.action.keys"
	ProjectAgentRouteLabels            AgentSubRouteID = "projects.agents.labels"
)

// AgentSubRouteSuffix is the typed tail of an agent sub-route.
type AgentSubRouteSuffix struct {
	// Param is the decoded value of the route's first parameter segment
	// (the port number on the port item and proxy routes, the grant ID on
	// the agent delegation routes), or "".
	Param string
	// SecondParam is the decoded value of the route's second parameter
	// segment (the credential ID on the delegated credential revoke
	// route), or "".
	SecondParam string
	// Opaque is the raw (still escaped) payload after the route's literal
	// segments on routes that carry one (port proxy path, secret key,
	// workspace action). It keeps its leading "/" when present, so "" and
	// "/" are distinct.
	Opaque string
}

// AgentSubRoute is the immutable classification of one request against the
// agent sub-route table. It carries no authorization result.
type AgentSubRoute struct {
	RouteID AgentSubRouteID
	// OperationID is the authzop catalog operation for this RouteID and
	// Method, or "" when the catalog declares none.
	OperationID authzop.OperationID
	Method      string
	// AgentID is the decoded agent path segment: an agent ID on the by-id
	// form, an agent ID or slug on the project form, "" on collection rows.
	AgentID string
	// ProjectID is the decoded project path segment on the project form
	// (possibly in {uuid}__{slug} form), "" on the by-id form.
	ProjectID string
	Suffix    AgentSubRouteSuffix
}

type agentRouteForm int

const (
	agentFormByID agentRouteForm = iota
	agentFormProject
)

// agentRouteParam marks a parameter segment of a row's literal path. A row
// has at most two.
const agentRouteParam = "{param}"

type agentSubRouteRow struct {
	id   AgentSubRouteID
	form agentRouteForm
	// noAgent rows have no agent segment (collection and stop-all rows).
	noAgent bool
	// segs are the literal segments after the agent segment (or after the
	// collection prefix on noAgent rows). agentRouteParam marks a parameter.
	segs []string
	// opaque rows accept any remaining raw payload after segs.
	opaque bool
	// trailingSlash rows accept one empty trailing segment.
	trailingSlash bool
	// ops maps HTTP method to catalog operation; allMethodsOp applies to
	// every method not listed in ops. Every method resolves; handlers keep
	// their own method checks and 405 responses.
	ops          map[string]authzop.OperationID
	allMethodsOp authzop.OperationID
	// kind is the catalog entry point kind for this row.
	kind authzop.EntryPointKind
	// paramNames are the catalog placeholders for the row's parameter
	// segments, in order; a missing name means "{port}".
	paramNames []string
}

func (row agentSubRouteRow) operation(method string) authzop.OperationID {
	if op, ok := row.ops[method]; ok {
		return op
	}
	return row.allMethodsOp
}

// Catalog operation IDs used by agent sub-routes.
const (
	opAgentRead                         authzop.OperationID = "agent.read"
	opAgentUpdate                       authzop.OperationID = "agent.update"
	opAgentLabelsUpdate                 authzop.OperationID = "agent.labels.update"
	opAgentDelete                       authzop.OperationID = "agent.lifecycle.delete"
	opAgentAttach                       authzop.OperationID = "agent.attach"
	opAgentPortAccess                   authzop.OperationID = "agent.portaccess"
	opAgentStopAll                      authzop.OperationID = "agent.stopall"
	opAgentLifecycleControl             authzop.OperationID = "agent.lifecycle.control"
	opAgentLifecycleRestore             authzop.OperationID = "agent.lifecycle.restore"
	opAgentExec                         authzop.OperationID = "agent.lifecycle.exec"
	opAgentEnv                          authzop.OperationID = "agent.lifecycle.env"
	opAgentResetAuth                    authzop.OperationID = "agent.lifecycle.resetauth"
	opAgentHoldLift                     authzop.OperationID = "agent.hold.lift"
	opAgentAcknowledgeMounts            authzop.OperationID = "agent.mounts.acknowledge"
	opAgentPendingDiscard               authzop.OperationID = "agent.update.pendingconfig.delete"
	opAgentReincarnate                  authzop.OperationID = "agent.lifecycle.reincarnate"
	opAgentSetMessageMode               authzop.OperationID = "agent.setmessagemode"
	opAgentTokenRefresh                 authzop.OperationID = "agent.token.refresh"
	opAgentOutboundMessage              authzop.OperationID = "agent.outbound.message"
	opAgentProactiveEligibility         authzop.OperationID = "agent.proactive.eligibility"
	opAgentMetricsReport                authzop.OperationID = "agent.metrics.report"
	opAgentUsageRead                    authzop.OperationID = "agent.usage.read"
	opAgentUsageBudgetsRead             authzop.OperationID = "agent.usage.budgets.read"
	opAgentUsageIngest                  authzop.OperationID = "agent.usage.ingest"
	opAgentAuthRefresh                  authzop.OperationID = "agent.authrefresh"
	opAgentUsageCapabilities            authzop.OperationID = "agent.usage.capabilities"
	opAgentTrajectoryPrepare            authzop.OperationID = "agent.trajectory.segments.prepare"
	opAgentTrajectoryCommit             authzop.OperationID = "agent.trajectory.segments.commit"
	opAgentTrajectoryContent            authzop.OperationID = "agent.trajectory.segments.content"
	opAgentTrajectoryContentRead        authzop.OperationID = "agent.trajectory.segments.content.read"
	opAgentTrajectoryList               authzop.OperationID = "project.trajectory.segments.list"
	opAgentTrajectoryDownload           authzop.OperationID = "project.trajectory.segments.download"
	opAgentTrajectoryRunsList           authzop.OperationID = "project.trajectory.runs.list"
	opAgentTrajectoryRunSessionsList    authzop.OperationID = "project.trajectory.sessions.list"
	opAgentTrajectorySessionDownload    authzop.OperationID = "project.trajectory.sessions.download"
	opAgentTrajectorySessionContentRead authzop.OperationID = "agent.trajectory.sessions.content.read"
	opAgentStatusUpdate                 authzop.OperationID = "agent.status.update"
	opAgentLogsRead                     authzop.OperationID = "agent.logs.read"
	opAgentScreenRead                   authzop.OperationID = "agent.screen.read"
	opAgentMessagesRead                 authzop.OperationID = "agent.messages.read"
	opAgentMetricsRead                  authzop.OperationID = "agent.metrics.read"
	opAgentKeys                         authzop.OperationID = "agent.lifecycle.keys"
	opAgentActionMessage                authzop.OperationID = "agent.action.message"
	opAgentActionInterrupt              authzop.OperationID = "agent.action.interrupt"
	opAgentPortList                     authzop.OperationID = "agent.port.list"
	opAgentPortRegister                 authzop.OperationID = "agent.port.register"
	opAgentPortTunnel                   authzop.OperationID = "agent.port.tunnel"
	opAgentStopAllProject               authzop.OperationID = "agent.stopall.project"

	opAgentDelegationCreate           authzop.OperationID = "agent.delegation.create"
	opAgentDelegationExchange         authzop.OperationID = "agent.delegation.exchange"
	opAgentDelegationList             authzop.OperationID = "agent.delegation.list"
	opAgentDelegationRead             authzop.OperationID = "agent.delegation.read"
	opAgentDelegationRevoke           authzop.OperationID = "agent.delegation.revoke"
	opAgentDelegationCredentialRevoke authzop.OperationID = "agent.delegation.credential.revoke"
	opAgentDelegationRevokeAll        authzop.OperationID = "agent.delegation.revokeall"

	opAgentMCPAuthCreate            authzop.OperationID = "agent.mcpauth.create"
	opAgentMCPAuthRead              authzop.OperationID = "agent.mcpauth.read"
	opAgentMCPAuthAuthorizationLink authzop.OperationID = "agent.mcpauth.authorizationlink"
	opAgentMCPAuthCheck             authzop.OperationID = "agent.mcpauth.check"
	opAgentMCPAuthCancel            authzop.OperationID = "agent.mcpauth.cancel"
)

func postOp(op authzop.OperationID) map[string]authzop.OperationID {
	return map[string]authzop.OperationID{http.MethodPost: op}
}

func getOp(op authzop.OperationID) map[string]authzop.OperationID {
	return map[string]authzop.OperationID{http.MethodGet: op}
}

// agentSubRouteTable lists every agent sub-route. Rows are matched in order;
// the first match wins. G and D append rows here (see B/plan/g-interfaces.md).
// Every row names a catalog operation through ops or allMethodsOp, or its
// pattern is a catalog entry point, or its pattern is listed in
// authzop.PendingBearerDispositions
// (TestBearerDisposition_AgentSubRoutesNameAnOperation).
var agentSubRouteTable = []agentSubRouteRow{
	// --- /api/v1/agents/ ---
	{id: AgentRouteStopAll, form: agentFormByID, noAgent: true, segs: []string{"stop-all"}, ops: postOp(opAgentStopAll)},
	{id: AgentRouteRoot, form: agentFormByID, trailingSlash: true, ops: map[string]authzop.OperationID{
		http.MethodGet:    opAgentRead,
		http.MethodDelete: opAgentDelete,
		http.MethodPatch:  opAgentUpdate,
	}},
	{id: AgentRoutePTY, form: agentFormByID, segs: []string{"pty"}, ops: map[string]authzop.OperationID{http.MethodGet: opAgentAttach}, kind: authzop.EntryPointWebSocket},
	{id: AgentRouteWorkspace, form: agentFormByID, segs: []string{"workspace"}, opaque: true},
	{id: AgentRouteGroups, form: agentFormByID, segs: []string{"groups"}},
	{id: AgentRoutePorts, form: agentFormByID, segs: []string{"ports"}, trailingSlash: true, ops: map[string]authzop.OperationID{
		http.MethodGet:    opAgentPortList,
		http.MethodPost:   opAgentPortRegister,
		http.MethodDelete: opAgentPortRegister,
	}},
	{id: AgentRoutePortsTunnel, form: agentFormByID, segs: []string{"ports", "tunnel"}, ops: map[string]authzop.OperationID{http.MethodGet: opAgentPortTunnel}, kind: authzop.EntryPointWebSocket},
	{id: AgentRoutePortProxy, form: agentFormByID, segs: []string{"ports", agentRouteParam, "proxy"}, opaque: true, allMethodsOp: opAgentPortAccess},
	{id: AgentRoutePortItem, form: agentFormByID, segs: []string{"ports", agentRouteParam}, ops: map[string]authzop.OperationID{http.MethodDelete: opAgentPortRegister}},
	{id: AgentRouteLogs, form: agentFormByID, segs: []string{"logs"}, ops: getOp(opAgentLogsRead)},
	{id: AgentRouteScreen, form: agentFormByID, segs: []string{"screen"}, ops: getOp(opAgentScreenRead)},
	{id: AgentRouteCloudLogs, form: agentFormByID, segs: []string{"cloud-logs"}, ops: getOp(opAgentLogsRead)},
	{id: AgentRouteCloudLogsStream, form: agentFormByID, segs: []string{"cloud-logs", "stream"}, ops: getOp(opAgentLogsRead), kind: authzop.EntryPointSSE},
	{id: AgentRouteMessageLogs, form: agentFormByID, segs: []string{"message-logs"}, ops: getOp(opAgentMessagesRead)},
	{id: AgentRouteMessageLogsStream, form: agentFormByID, segs: []string{"message-logs", "stream"}, ops: getOp(opAgentMessagesRead), kind: authzop.EntryPointSSE},
	{id: AgentRouteMessages, form: agentFormByID, segs: []string{"messages"}, ops: getOp(opAgentMessagesRead)},
	{id: AgentRouteMessagesStream, form: agentFormByID, segs: []string{"messages", "stream"}, ops: getOp(opAgentMessagesRead), kind: authzop.EntryPointSSE},
	{id: AgentRouteSecrets, form: agentFormByID, segs: []string{"secrets"}, opaque: true},
	{id: AgentRouteAuthRefresh, form: agentFormByID, segs: []string{"auth-refresh", agentRouteParam}, ops: postOp(opAgentAuthRefresh), paramNames: []string{"{key}"}},
	{id: AgentRouteMetricsSummary, form: agentFormByID, segs: []string{"metrics", "summary"}, ops: getOp(opAgentMetricsRead)},
	{id: AgentRouteUsage, form: agentFormByID, segs: []string{"usage"}, ops: getOp(opAgentUsageRead)},
	{id: AgentRouteUsageBudgets, form: agentFormByID, segs: []string{"usage", "budgets"}, ops: getOp(opAgentUsageBudgetsRead)},
	{id: AgentRouteUsageEvents, form: agentFormByID, segs: []string{"usage", "events"}, ops: postOp(opAgentUsageIngest)},
	{id: AgentRouteUsageCapabilities, form: agentFormByID, segs: []string{"usage", "capabilities"}, ops: getOp(opAgentUsageCapabilities)},
	{id: AgentRouteTrajectoryPrepare, form: agentFormByID, segs: []string{"trajectory", "segments:prepare"}, ops: postOp(opAgentTrajectoryPrepare)},
	{id: AgentRouteTrajectoryCommit, form: agentFormByID, segs: []string{"trajectory", "segments:commit"}, ops: postOp(opAgentTrajectoryCommit)},
	{id: AgentRouteTrajectorySegments, form: agentFormByID, segs: []string{"trajectory", "segments"}, ops: getOp(opAgentTrajectoryList)},
	{id: AgentRouteTrajectoryDownload, form: agentFormByID, segs: []string{"trajectory", "segments", agentRouteParam, "download"}, ops: getOp(opAgentTrajectoryDownload), paramNames: []string{"{segmentId}"}},
	{id: AgentRouteTrajectoryContent, form: agentFormByID, segs: []string{"trajectory", "segments", agentRouteParam, "content"}, ops: map[string]authzop.OperationID{
		http.MethodPut: opAgentTrajectoryContent,
		http.MethodGet: opAgentTrajectoryContentRead,
	}, paramNames: []string{"{segmentId}"}},
	{id: AgentRouteTrajectoryRuns, form: agentFormByID, segs: []string{"trajectory", "runs"}, ops: getOp(opAgentTrajectoryRunsList)},
	{id: AgentRouteTrajectoryRunSessions, form: agentFormByID, segs: []string{"trajectory", "runs", agentRouteParam, "sessions"}, ops: getOp(opAgentTrajectoryRunSessionsList), paramNames: []string{"{runId}"}},
	{id: AgentRouteTrajectorySessionDownload, form: agentFormByID, segs: []string{"trajectory", "runs", agentRouteParam, "sessions", agentRouteParam, "download"}, ops: getOp(opAgentTrajectorySessionDownload), paramNames: []string{"{runId}", "{sessionId}"}},
	{id: AgentRouteTrajectorySessionContent, form: agentFormByID, segs: []string{"trajectory", "runs", agentRouteParam, "sessions", agentRouteParam, "content"}, ops: getOp(opAgentTrajectorySessionContentRead), paramNames: []string{"{runId}", "{sessionId}"}},
	{id: AgentRouteActionStatus, form: agentFormByID, segs: []string{"status"}, ops: postOp(opAgentStatusUpdate)},
	{id: AgentRouteActionStart, form: agentFormByID, segs: []string{"start"}, ops: postOp(opAgentLifecycleControl)},
	{id: AgentRouteActionStop, form: agentFormByID, segs: []string{"stop"}, ops: postOp(opAgentLifecycleControl)},
	{id: AgentRouteActionSuspend, form: agentFormByID, segs: []string{"suspend"}, ops: postOp(opAgentLifecycleControl)},
	{id: AgentRouteActionSnapshotTag, form: agentFormByID, segs: []string{"snapshot-tag"}, ops: postOp(opAgentLifecycleControl)},
	{id: AgentRouteActionRevert, form: agentFormByID, segs: []string{"revert"}, ops: postOp(opAgentLifecycleControl)},
	{id: AgentRouteActionRestart, form: agentFormByID, segs: []string{"restart"}, ops: postOp(opAgentLifecycleControl)},
	{id: AgentRouteActionMessage, form: agentFormByID, segs: []string{"message"}, ops: postOp(opAgentActionMessage)},
	{id: AgentRouteActionInterrupt, form: agentFormByID, segs: []string{"interrupt"}, ops: postOp(opAgentActionInterrupt)},
	{id: AgentRouteActionExec, form: agentFormByID, segs: []string{"exec"}, ops: postOp(opAgentExec)},
	{id: AgentRouteActionRestore, form: agentFormByID, segs: []string{"restore"}, ops: postOp(opAgentLifecycleRestore)},
	{id: AgentRouteActionEnv, form: agentFormByID, segs: []string{"env"}, ops: postOp(opAgentEnv)},
	{id: AgentRouteActionTokenRefresh, form: agentFormByID, segs: []string{"token", "refresh"}, ops: postOp(opAgentTokenRefresh)},
	{id: AgentRouteActionRefreshToken, form: agentFormByID, segs: []string{"refresh-token"}, ops: postOp(opAgentTokenRefresh)},
	{id: AgentRouteActionJiraToken, form: agentFormByID, segs: []string{"jira-token"}, ops: postOp(opAgentTokenRefresh)},
	{id: AgentRouteActionOutbound, form: agentFormByID, segs: []string{"outbound-message"}, ops: postOp(opAgentOutboundMessage)},
	{id: AgentRouteActionProactiveEligibility, form: agentFormByID, segs: []string{"proactive-eligibility"}, ops: postOp(opAgentProactiveEligibility)},
	{id: AgentRouteActionMetrics, form: agentFormByID, segs: []string{"metrics"}, ops: postOp(opAgentMetricsReport)},
	{id: AgentRouteActionMessageMode, form: agentFormByID, segs: []string{"set_message_mode"}, ops: postOp(opAgentSetMessageMode)},
	{id: AgentRouteActionReincarnate, form: agentFormByID, segs: []string{"reincarnate"}, ops: postOp(opAgentReincarnate)},
	{id: AgentRouteActionResetAuth, form: agentFormByID, segs: []string{"reset-auth"}, ops: postOp(opAgentResetAuth)},
	// The keys action is routed and authorized by its own dedicated branch
	// (authorizeAgentKeys in handleAgentAction).
	{id: AgentRouteActionKeys, form: agentFormByID, segs: []string{"keys"}, ops: postOp(opAgentKeys)},
	// Hub-admin lift of an agent's holds (ptone/scion#3433).
	{id: AgentRouteHoldLift, form: agentFormByID, segs: []string{"hold", "lift"}, ops: postOp(opAgentHoldLift)},
	// Hub-admin acknowledgement of an unverified missing-bind-source hold (ptone/scion#7171).
	{id: AgentRouteAcknowledgeMounts, form: agentFormByID, segs: []string{"acknowledge-mounts"}, ops: postOp(opAgentAcknowledgeMounts)},
	// Discard of held config edits (ptone/scion#3976), behind
	// hub.agent_edit_held.
	{id: AgentRoutePendingConfig, form: agentFormByID, segs: []string{"pending-config"}, ops: map[string]authzop.OperationID{http.MethodDelete: opAgentPendingDiscard}},
	// Server-side label merge (ptone/scion#9521).
	{id: AgentRouteLabels, form: agentFormByID, segs: []string{"labels"}, ops: map[string]authzop.OperationID{http.MethodPatch: opAgentLabelsUpdate}},
	// Agent delegation (.design/agent-delegation.md §18.4): grant issuance
	// and credential exchange, behind hub.agent_delegation; grant list,
	// read, revoke and revoke-all, and delegated credential revoke, which
	// answer while the experiment is off (§10).
	{id: AgentRouteDelegations, form: agentFormByID, segs: []string{"delegations"}, ops: map[string]authzop.OperationID{
		http.MethodPost: opAgentDelegationCreate,
		http.MethodGet:  opAgentDelegationList,
	}},
	{id: AgentRouteDelegationExchange, form: agentFormByID, segs: []string{"delegations", agentRouteParam, "exchange"}, ops: postOp(opAgentDelegationExchange), paramNames: []string{"{grantId}"}},
	// revoke-all is matched before the grant item row, which would
	// otherwise take "revoke-all" as a grant ID.
	{id: AgentRouteDelegationRevokeAll, form: agentFormByID, segs: []string{"delegations", "revoke-all"}, ops: postOp(opAgentDelegationRevokeAll)},
	{id: AgentRouteDelegationItem, form: agentFormByID, segs: []string{"delegations", agentRouteParam}, ops: map[string]authzop.OperationID{
		http.MethodGet:    opAgentDelegationRead,
		http.MethodDelete: opAgentDelegationRevoke,
	}, paramNames: []string{"{grantId}"}},
	{id: AgentRouteDelegationCredential, form: agentFormByID, segs: []string{"delegations", agentRouteParam, "credentials", agentRouteParam}, ops: map[string]authzop.OperationID{
		http.MethodDelete: opAgentDelegationCredentialRevoke,
	}, paramNames: []string{"{grantId}", "{credentialId}"}},
	// MCP client auth (ptone/scion#10066, ptone/scion#12062), behind hub.mcp_client_auth.
	{id: AgentRouteMCPAuthServers, form: agentFormByID, segs: []string{"mcp-auth", "servers"}, ops: getOp(opAgentMCPAuthRead)},
	{id: AgentRouteMCPAuthAttempts, form: agentFormByID, segs: []string{"mcp-auth", "attempts"}, ops: map[string]authzop.OperationID{
		http.MethodPost: opAgentMCPAuthCreate,
		http.MethodGet:  opAgentMCPAuthRead,
	}},
	{id: AgentRouteMCPAuthAttemptLink, form: agentFormByID, segs: []string{"mcp-auth", "attempts", agentRouteParam, "authorization-link"}, ops: postOp(opAgentMCPAuthAuthorizationLink), paramNames: []string{"{attemptId}"}},
	{id: AgentRouteMCPAuthAttemptCheck, form: agentFormByID, segs: []string{"mcp-auth", "attempts", agentRouteParam, "check"}, ops: postOp(opAgentMCPAuthCheck), paramNames: []string{"{attemptId}"}},
	{id: AgentRouteMCPAuthAttemptCancel, form: agentFormByID, segs: []string{"mcp-auth", "attempts", agentRouteParam, "cancel"}, ops: postOp(opAgentMCPAuthCancel), paramNames: []string{"{attemptId}"}},
	{id: AgentRouteMCPAuthAttemptItem, form: agentFormByID, segs: []string{"mcp-auth", "attempts", agentRouteParam}, ops: getOp(opAgentMCPAuthRead), paramNames: []string{"{attemptId}"}},

	// --- /api/v1/projects/{projectId}/agents ---
	// The collection row names no operation: its POST shares the
	// agent.lifecycle.create operation with POST /api/v1/agents, which is
	// not an agent sub-route, and its GET is listed in
	// authzop.PendingBearerDispositions.
	{id: ProjectAgentRouteCollection, form: agentFormProject, noAgent: true, trailingSlash: true},
	{id: ProjectAgentRouteStopAll, form: agentFormProject, noAgent: true, segs: []string{"stop-all"}, ops: postOp(opAgentStopAllProject)},
	{id: ProjectAgentRouteRoot, form: agentFormProject, trailingSlash: true, ops: map[string]authzop.OperationID{
		http.MethodGet:    opAgentRead,
		http.MethodDelete: opAgentDelete,
		http.MethodPatch:  opAgentUpdate,
	}},
	{id: ProjectAgentRouteLogs, form: agentFormProject, segs: []string{"logs"}, ops: getOp(opAgentLogsRead)},
	{id: ProjectAgentRouteScreen, form: agentFormProject, segs: []string{"screen"}, ops: getOp(opAgentScreenRead)},
	{id: ProjectAgentRouteCloudLogs, form: agentFormProject, segs: []string{"cloud-logs"}, ops: getOp(opAgentLogsRead)},
	{id: ProjectAgentRouteCloudLogsStream, form: agentFormProject, segs: []string{"cloud-logs", "stream"}, ops: getOp(opAgentLogsRead), kind: authzop.EntryPointSSE},
	{id: ProjectAgentRouteMessageLogs, form: agentFormProject, segs: []string{"message-logs"}, ops: getOp(opAgentMessagesRead)},
	{id: ProjectAgentRouteMessageLogsStream, form: agentFormProject, segs: []string{"message-logs", "stream"}, ops: getOp(opAgentMessagesRead), kind: authzop.EntryPointSSE},
	{id: ProjectAgentRouteActionStatus, form: agentFormProject, segs: []string{"status"}, ops: postOp(opAgentStatusUpdate)},
	{id: ProjectAgentRouteActionStart, form: agentFormProject, segs: []string{"start"}, ops: postOp(opAgentLifecycleControl)},
	{id: ProjectAgentRouteActionStop, form: agentFormProject, segs: []string{"stop"}, ops: postOp(opAgentLifecycleControl)},
	{id: ProjectAgentRouteActionSuspend, form: agentFormProject, segs: []string{"suspend"}, ops: postOp(opAgentLifecycleControl)},
	{id: ProjectAgentRouteActionSnapshotTag, form: agentFormProject, segs: []string{"snapshot-tag"}, ops: postOp(opAgentLifecycleControl)},
	{id: ProjectAgentRouteActionRevert, form: agentFormProject, segs: []string{"revert"}, ops: postOp(opAgentLifecycleControl)},
	{id: ProjectAgentRouteActionRestart, form: agentFormProject, segs: []string{"restart"}, ops: postOp(opAgentLifecycleControl)},
	{id: ProjectAgentRouteActionMessage, form: agentFormProject, segs: []string{"message"}, ops: postOp(opAgentActionMessage)},
	{id: ProjectAgentRouteActionInterrupt, form: agentFormProject, segs: []string{"interrupt"}, ops: postOp(opAgentActionInterrupt)},
	{id: ProjectAgentRouteActionExec, form: agentFormProject, segs: []string{"exec"}, ops: postOp(opAgentExec)},
	{id: ProjectAgentRouteActionRestore, form: agentFormProject, segs: []string{"restore"}, ops: postOp(opAgentLifecycleRestore)},
	{id: ProjectAgentRouteActionEnv, form: agentFormProject, segs: []string{"env"}, ops: postOp(opAgentEnv)},
	{id: ProjectAgentRouteActionOutbound, form: agentFormProject, segs: []string{"outbound-message"}, ops: postOp(opAgentOutboundMessage)},
	{id: ProjectAgentRouteActionMessageMode, form: agentFormProject, segs: []string{"set_message_mode"}, ops: postOp(opAgentSetMessageMode)},
	{id: ProjectAgentRouteActionReincarnate, form: agentFormProject, segs: []string{"reincarnate"}, ops: postOp(opAgentReincarnate)},
	{id: ProjectAgentRouteActionResetAuth, form: agentFormProject, segs: []string{"reset-auth"}, ops: postOp(opAgentResetAuth)},
	// See AgentRouteActionKeys above: same early-branch choke point
	// (handleProjectAgentAction's authorizeAgentKeys call).
	{id: ProjectAgentRouteActionKeys, form: agentFormProject, segs: []string{"keys"}, ops: postOp(opAgentKeys)},
	// Server-side label merge (ptone/scion#9521).
	{id: ProjectAgentRouteLabels, form: agentFormProject, segs: []string{"labels"}, ops: map[string]authzop.OperationID{http.MethodPatch: opAgentLabelsUpdate}},
}

// agentRoutePatternPrefix returns the catalog-style pattern prefix of a form.
func agentRoutePatternPrefix(form agentRouteForm) string {
	if form == agentFormProject {
		return "/api/v1/projects/{projectId}/agents"
	}
	return "/api/v1/agents"
}

// catalogPattern renders a row as an authzop catalog pattern. withOpaque adds
// the "/{subpath}" (proxy) or "/{key}" style placeholder for opaque rows.
func (row agentSubRouteRow) catalogPattern(withOpaque bool) string {
	var b strings.Builder
	b.WriteString(agentRoutePatternPrefix(row.form))
	if !row.noAgent {
		b.WriteString("/{id}")
	}
	params := 0
	for _, seg := range row.segs {
		b.WriteByte('/')
		if seg == agentRouteParam {
			if params < len(row.paramNames) && row.paramNames[params] != "" {
				b.WriteString(row.paramNames[params])
			} else {
				b.WriteString("{port}")
			}
			params++
			continue
		}
		b.WriteString(seg)
	}
	if withOpaque && row.opaque {
		b.WriteString("/{subpath}")
	}
	return b.String()
}

// isAgentSubRoutePath reports whether escapedPath lies in the agent
// sub-route namespace: /api/v1/agents/... or
// /api/v1/projects/{projectId}/agents[/...]. Paths in that namespace must
// resolve through ResolveAgentSubRoute; paths outside it are not agent
// sub-routes.
func isAgentSubRoutePath(escapedPath string) bool {
	if strings.HasPrefix(escapedPath, "/api/v1/agents/") {
		return true
	}
	rest, ok := strings.CutPrefix(escapedPath, "/api/v1/projects/")
	if !ok {
		return false
	}
	_, after, found := strings.Cut(rest, "/")
	if !found {
		return false
	}
	return after == "agents" || strings.HasPrefix(after, "agents/")
}

// agentRouteGrammarSegmentOK reports whether an escaped grammar segment is
// acceptable: non-empty, not a dot segment, and free of encoded separators,
// encoded backslashes and double encoding.
func agentRouteGrammarSegmentOK(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	lower := strings.ToLower(seg)
	for _, bad := range []string{"%2f", "%5c", "%25", "%00"} {
		if strings.Contains(lower, bad) {
			return false
		}
	}
	return !strings.Contains(seg, `\`)
}

// decodeAgentRouteSegment validates and unescapes one grammar segment.
func decodeAgentRouteSegment(seg string) (string, bool) {
	if !agentRouteGrammarSegmentOK(seg) {
		return "", false
	}
	decoded, err := url.PathUnescape(seg)
	if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.Contains(decoded, "\x00") {
		return "", false
	}
	return decoded, true
}

// ResolveAgentSubRoute classifies method and escapedPath (the request's
// URL.EscapedPath()) against agentSubRouteTable. It performs no
// authorization and no store reads. ok is false for any path in the agent
// namespace that no row accepts, and for any path outside that namespace.
func ResolveAgentSubRoute(method, escapedPath string) (AgentSubRoute, bool) {
	var (
		form      agentRouteForm
		projectID string
		rest      []string
	)
	switch {
	case strings.HasPrefix(escapedPath, "/api/v1/agents/"):
		form = agentFormByID
		rest = strings.Split(strings.TrimPrefix(escapedPath, "/api/v1/agents/"), "/")
	case strings.HasPrefix(escapedPath, "/api/v1/projects/"):
		parts := strings.Split(strings.TrimPrefix(escapedPath, "/api/v1/projects/"), "/")
		if len(parts) < 2 || parts[1] != "agents" {
			return AgentSubRoute{}, false
		}
		pid, ok := decodeAgentRouteSegment(parts[0])
		if !ok {
			return AgentSubRoute{}, false
		}
		form = agentFormProject
		projectID = pid
		rest = parts[2:]
	default:
		return AgentSubRoute{}, false
	}

	for _, row := range agentSubRouteTable {
		if row.form != form {
			continue
		}
		route, ok := row.match(rest)
		if !ok {
			continue
		}
		route.Method = method
		route.ProjectID = projectID
		route.OperationID = row.operation(method)
		return route, true
	}
	return AgentSubRoute{}, false
}

// match applies one row to the segments after the form prefix.
func (row agentSubRouteRow) match(rest []string) (AgentSubRoute, bool) {
	route := AgentSubRoute{RouteID: row.id}
	segs := rest
	if !row.noAgent {
		if len(segs) == 0 {
			return AgentSubRoute{}, false
		}
		agentID, ok := decodeAgentRouteSegment(segs[0])
		if !ok {
			return AgentSubRoute{}, false
		}
		route.AgentID = agentID
		segs = segs[1:]
	}
	params := 0
	for _, lit := range row.segs {
		if len(segs) == 0 {
			return AgentSubRoute{}, false
		}
		if lit == agentRouteParam {
			param, ok := decodeAgentRouteSegment(segs[0])
			if !ok {
				return AgentSubRoute{}, false
			}
			if params == 0 {
				route.Suffix.Param = param
			} else {
				route.Suffix.SecondParam = param
			}
			params++
		} else if segs[0] != lit {
			return AgentSubRoute{}, false
		}
		segs = segs[1:]
	}
	switch {
	case row.opaque:
		if len(segs) > 0 {
			route.Suffix.Opaque = "/" + strings.Join(segs, "/")
		}
	case len(segs) == 0:
	case len(segs) == 1 && segs[0] == "" && row.trailingSlash:
	default:
		return AgentSubRoute{}, false
	}
	// On the by-id form the empty path "/api/v1/agents/" splits to [""]
	// and never reaches here: the agent segment rejects "".
	return route, true
}

// DecodedOpaque returns the unescaped opaque payload. ok is false when the
// payload is not a valid escape sequence.
func (s AgentSubRouteSuffix) DecodedOpaque() (string, bool) {
	decoded, err := url.PathUnescape(s.Opaque)
	if err != nil {
		return "", false
	}
	return decoded, true
}

type agentSubRouteContextKey struct{}

// withAgentSubRoute stores route in ctx. The value is stored by value, so
// handlers cannot change it.
func withAgentSubRoute(ctx context.Context, route AgentSubRoute) context.Context {
	return context.WithValue(ctx, agentSubRouteContextKey{}, route)
}

// agentSubRouteFromContext returns the route stored by routeGuard.
func agentSubRouteFromContext(ctx context.Context) (AgentSubRoute, bool) {
	route, ok := ctx.Value(agentSubRouteContextKey{}).(AgentSubRoute)
	return route, ok
}

// agentSubRouteGuardedRoutes are the mux routes whose agent sub-routes
// routeGuard resolves.
var agentSubRouteGuardedRoutes = map[string]bool{
	"agents.byId":   true,
	"projects.byId": true,
}

// resolveAgentSubRouteForRequest resolves r once for routeGuard. For a path
// in the agent namespace it returns the request carrying the route, or
// writes 404 and returns ok=false when no row accepts it. Paths outside the
// namespace pass through unchanged.
func resolveAgentSubRouteForRequest(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	escaped := r.URL.EscapedPath()
	if !isAgentSubRoutePath(escaped) {
		return r, true
	}
	route, ok := ResolveAgentSubRoute(r.Method, escaped)
	if !ok {
		NotFound(w, "Agent route")
		return nil, false
	}
	return r.WithContext(withAgentSubRoute(r.Context(), route)), true
}

// requireAgentSubRoute returns the route routeGuard stored for r. A missing
// route is a wiring error and fails closed with 500.
func requireAgentSubRoute(w http.ResponseWriter, r *http.Request) (AgentSubRoute, bool) {
	route, ok := agentSubRouteFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError, "agent route not resolved", nil)
		return AgentSubRoute{}, false
	}
	return route, true
}
