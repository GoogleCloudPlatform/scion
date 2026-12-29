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
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// projectResourceRouteID is the exact resolution of the project resource
// path /api/v1/projects/{id} (no sub-path, no trailing slash). The mux
// pattern "projects.byId" covers every path under /api/v1/projects/, so the
// admission table never matches that coarse pattern; it matches only this
// resolution (.design/agent-delegation.md §11.1).
const projectResourceRouteID DelegatedRouteID = "projects.byId.resource"

// opProjectRead is the catalog operation of GET /api/v1/projects/{id}.
const opProjectRead authzop.OperationID = "project.read"

// Exact resolutions of the project-scoped HTML artifact build-pack consumer
// routes on the "projects.byId" mux pattern (ptone/scion#13231).
const (
	projectArtifactBuildPacksListRouteID   DelegatedRouteID = "projects.artifactBuildPacks.list"
	projectArtifactBuildPacksSourceRouteID DelegatedRouteID = "projects.artifactBuildPacks.source"

	opArtifactBuildPackList authzop.OperationID = "project.artifactbuildpacks.list"
	opArtifactBuildPackRead authzop.OperationID = "project.artifactbuildpacks.read"
)

// agentsCollectionRouteID is the exact resolution of the hub agent list path
// /api/v1/agents (no sub-path, no trailing slash). The admission table
// matches only this resolution of the "agents.list" mux pattern.
const agentsCollectionRouteID DelegatedRouteID = "agents.list.collection"

// opAgentList is the catalog operation of GET /api/v1/agents.
const opAgentList authzop.OperationID = "agent.list"

// agentCollectionTargetType is the route target type of a list route: the
// collection the list reads, never one of its items and never a resource
// type. Capabilities computed for a list item never match it.
const agentCollectionTargetType = "agent_collection"

// hubAgentCollectionTarget is the route target of the hub agent list: the
// hub's agent collection.
var hubAgentCollectionTarget = DelegatedRouteTarget{Type: agentCollectionTargetType, ID: "hub"}

// projectAgentsCollectionRouteID is the exact resolution of the project
// agent list path /api/v1/projects/{projectId}/agents (no sub-path, no
// trailing slash), on the "projects.byId" mux pattern.
const projectAgentsCollectionRouteID DelegatedRouteID = "projects.agents.collection"

// projectAgentCollectionTarget is the route target of the project agent
// list: the agent collection of one project, named by the path's project
// segment resolved the way handleProjectAgents resolves it.
func projectAgentCollectionTarget(projectID string) DelegatedRouteTarget {
	return DelegatedRouteTarget{Type: agentCollectionTargetType, ID: "project:" + projectID}
}

// skillsCollectionRouteID and templatesCollectionRouteID are the exact
// resolutions of /api/v1/skills and /api/v1/templates (no sub-path, no
// trailing slash) on their list mux patterns.
const (
	skillsCollectionRouteID    DelegatedRouteID = "skills.list.collection"
	templatesCollectionRouteID DelegatedRouteID = "templates.list.collection"
)

// opSkillList and opTemplateList are the catalog operations of GET
// /api/v1/skills and GET /api/v1/templates.
const (
	opSkillList    authzop.OperationID = "skill.list"
	opTemplateList authzop.OperationID = "template.list"
)

// skillCollectionTargetType and templateCollectionTargetType are the route
// target types of the skill and template lists. Like
// agentCollectionTargetType, they name a collection, never a resource type.
const (
	skillCollectionTargetType    = "skill_collection"
	templateCollectionTargetType = "template_collection"
)

// hubSkillCollectionTarget and hubTemplateCollectionTarget are the route
// targets of the skill and template lists.
var (
	hubSkillCollectionTarget    = DelegatedRouteTarget{Type: skillCollectionTargetType, ID: "hub"}
	hubTemplateCollectionTarget = DelegatedRouteTarget{Type: templateCollectionTargetType, ID: "hub"}
)

// delegatedRoute is the single server-owned resolution of a request that
// the admission table is matched against.
type delegatedRoute struct {
	RouteID     DelegatedRouteID
	OperationID authzop.OperationID
	Target      DelegatedRouteTarget
}

// agentDelegationAdmittedRoutes is the code-owned, deny-by-default list of
// routes that admit an agent delegated credential. A delegated request on
// any other route answers 403 credential_not_admitted in routeGuard.
// TestAgentDelegationAdmission_MatchesCatalog pins it against the catalog in
// both directions, and TestAgentDelegationHandlerBranches_MatchCatalog pins
// it against the handlers' explicit delegated branches.
var agentDelegationAdmittedRoutes = []AgentDelegationAdmission{
	{Method: http.MethodGet, RouteID: DelegatedRouteID(AgentRouteRoot), Operation: opAgentRead},
	{Method: http.MethodGet, RouteID: projectResourceRouteID, Operation: opProjectRead},
	{Method: http.MethodPost, RouteID: DelegatedRouteID(AgentRouteActionMessage), Operation: opAgentActionMessage},
	{Method: http.MethodPost, RouteID: DelegatedRouteID(ProjectAgentRouteActionMessage), Operation: opAgentActionMessage},
	// The PTY WebSocket handshake. The lifecycle operations that share
	// agent.attach (exec, env, resetauth, keys) are not admitted.
	{Method: http.MethodGet, RouteID: DelegatedRouteID(AgentRoutePTY), Operation: opAgentAttach},
	// The hub agent list. Each listed agent is decided for agent.read.
	{Method: http.MethodGet, RouteID: agentsCollectionRouteID, Operation: opAgentList, ItemFilter: "agent.read"},
	{Method: http.MethodGet, RouteID: projectAgentsCollectionRouteID, Operation: opAgentList, ItemFilter: "agent.read"},
	{Method: http.MethodGet, RouteID: skillsCollectionRouteID, Operation: opSkillList, ItemFilter: "skill.read"},
	{Method: http.MethodGet, RouteID: templatesCollectionRouteID, Operation: opTemplateList, ItemFilter: "template.read"},
	{Method: http.MethodGet, RouteID: projectArtifactBuildPacksListRouteID, Operation: opArtifactBuildPackList},
	{Method: http.MethodGet, RouteID: projectArtifactBuildPacksSourceRouteID, Operation: opArtifactBuildPackRead},
}

// agentDelegationAdmissionFor returns the admission entry for method and
// routeID.
func agentDelegationAdmissionFor(method string, routeID DelegatedRouteID) (AgentDelegationAdmission, bool) {
	for _, entry := range agentDelegationAdmittedRoutes {
		if entry.Method == method && entry.RouteID == routeID {
			return entry, true
		}
	}
	return AgentDelegationAdmission{}, false
}

// resolveProjectArtifactBuildPacksRoute resolves method and escapedPath to
// the exact project-scoped HTML artifact build-pack consumer routes:
//   - /api/v1/projects/{projectId}/artifact-build-packs
//   - /api/v1/projects/{projectId}/artifact-build-packs/{scope}/{id}/{version}/source
//
// Only GET (and HEAD) have an operation. Management routes under
// /api/v1/projects/{projectId}/admin/artifact-build-packs are never resolved
// here and remain denied to delegated agents.
func resolveProjectArtifactBuildPacksRoute(method, escapedPath string) (delegatedRoute, bool) {
	if strings.HasSuffix(escapedPath, "/") {
		return delegatedRoute{}, false
	}
	raw, ok := strings.CutPrefix(escapedPath, "/api/v1/projects/")
	if !ok {
		return delegatedRoute{}, false
	}
	projRaw, rest, ok := strings.Cut(raw, "/")
	if !ok || projRaw == "" {
		return delegatedRoute{}, false
	}
	projDecoded, ok := decodeAgentRouteSegment(projRaw)
	if !ok || projDecoded == "register" || projDecoded == "import" {
		return delegatedRoute{}, false
	}
	projectID := resolveProjectID(projDecoded)

	if rest == "artifact-build-packs" {
		route := delegatedRoute{
			RouteID: projectArtifactBuildPacksListRouteID,
			Target:  DelegatedRouteTarget{Type: "project", ID: projectID},
		}
		if method == http.MethodGet || method == http.MethodHead {
			route.OperationID = opArtifactBuildPackList
		}
		return route, true
	}

	sub, ok := strings.CutPrefix(rest, "artifact-build-packs/")
	if !ok {
		return delegatedRoute{}, false
	}
	parts := strings.Split(sub, "/")
	if len(parts) != 4 || parts[3] != "source" || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return delegatedRoute{}, false
	}
	if _, ok := decodeAgentRouteSegment(parts[0]); !ok {
		return delegatedRoute{}, false
	}
	if _, ok := decodeAgentRouteSegment(parts[1]); !ok {
		return delegatedRoute{}, false
	}
	if _, ok := decodeAgentRouteSegment(parts[2]); !ok {
		return delegatedRoute{}, false
	}
	route := delegatedRoute{
		RouteID: projectArtifactBuildPacksSourceRouteID,
		Target:  DelegatedRouteTarget{Type: "project", ID: projectID},
	}
	if method == http.MethodGet || method == http.MethodHead {
		route.OperationID = opArtifactBuildPackRead
	}
	return route, true
}

// resolveProjectResourceRoute resolves method and escapedPath (the request's
// URL.EscapedPath()) to the exact project resource route: exactly
// /api/v1/projects/{id}, one acceptable segment, no sub-path and no
// trailing slash. Only GET has an operation. The project ID is resolved the
// way handleProjectRoutes resolves it ({uuid}__{slug} → uuid). It performs
// no authorization and no store reads.
func resolveProjectResourceRoute(method, escapedPath string) (delegatedRoute, bool) {
	raw, ok := strings.CutPrefix(escapedPath, "/api/v1/projects/")
	if !ok || strings.Contains(raw, "/") {
		return delegatedRoute{}, false
	}
	decoded, ok := decodeAgentRouteSegment(raw)
	if !ok || decoded == "register" {
		return delegatedRoute{}, false
	}
	route := delegatedRoute{
		RouteID: projectResourceRouteID,
		Target:  DelegatedRouteTarget{Type: "project", ID: resolveProjectID(decoded)},
	}
	if method == http.MethodGet {
		route.OperationID = opProjectRead
	}
	return route, true
}

// resolveAgentsCollectionRoute resolves method and escapedPath to the exact
// hub agent list route: exactly /api/v1/agents. Only GET has an operation.
// The target is the hub's agent collection. It performs no authorization
// and no store reads.
func resolveAgentsCollectionRoute(method, escapedPath string) (delegatedRoute, bool) {
	if escapedPath != "/api/v1/agents" {
		return delegatedRoute{}, false
	}
	route := delegatedRoute{
		RouteID: agentsCollectionRouteID,
		Target:  hubAgentCollectionTarget,
	}
	if method == http.MethodGet {
		route.OperationID = opAgentList
	}
	return route, true
}

// resolveProjectAgentsCollectionRoute resolves method and escapedPath to the
// exact project agent list route: exactly /api/v1/projects/{projectId}/agents,
// with no trailing slash. It returns the agent sub-route resolution too,
// because handleProjectAgents dispatches on it. Only GET has an operation.
// It performs no authorization and no store reads.
func resolveProjectAgentsCollectionRoute(method, escapedPath string) (delegatedRoute, *AgentSubRoute, bool) {
	if strings.HasSuffix(escapedPath, "/") {
		return delegatedRoute{}, nil, false
	}
	sub, ok := ResolveAgentSubRoute(method, escapedPath)
	if !ok || sub.RouteID != ProjectAgentRouteCollection || sub.ProjectID == "" {
		return delegatedRoute{}, nil, false
	}
	route := delegatedRoute{
		RouteID: projectAgentsCollectionRouteID,
		Target:  projectAgentCollectionTarget(resolveProjectID(sub.ProjectID)),
	}
	if method == http.MethodGet {
		route.OperationID = opAgentList
	}
	return route, &sub, true
}

// resolveCatalogCollectionRoute resolves method and escapedPath to the exact
// list route at path: no sub-path and no trailing slash. Only GET has an
// operation. It performs no authorization and no store reads.
func resolveCatalogCollectionRoute(method, escapedPath, path string, routeID DelegatedRouteID, op authzop.OperationID, target DelegatedRouteTarget) (delegatedRoute, bool) {
	if escapedPath != path {
		return delegatedRoute{}, false
	}
	route := delegatedRoute{RouteID: routeID, Target: target}
	if method == http.MethodGet {
		route.OperationID = op
	}
	return route, true
}

// resolveDelegatedRoute returns the single resolution of a delegated request
// on the mux route meta: the agent sub-route resolution (the one dispatch
// uses) on the agent sub-route patterns, the exact project resource route
// on the project pattern, the exact hub agent list route on the agent list
// pattern, and nothing anywhere else.
func resolveDelegatedRoute(meta RouteMetadata, method, escapedPath string) (delegatedRoute, *AgentSubRoute, bool) {
	// The project agent list shares the agent sub-route namespace, where
	// its collection row names no operation; it resolves here first.
	if meta.RouteID == "projects.byId" {
		if route, sub, ok := resolveProjectAgentsCollectionRoute(method, escapedPath); ok {
			return route, sub, true
		}
		if route, ok := resolveProjectArtifactBuildPacksRoute(method, escapedPath); ok {
			return route, nil, true
		}
	}
	if agentSubRouteGuardedRoutes[meta.RouteID] && isAgentSubRoutePath(escapedPath) {
		route, ok := ResolveAgentSubRoute(method, escapedPath)
		if !ok {
			return delegatedRoute{}, nil, false
		}
		target := DelegatedRouteTarget{Type: "agent", ID: route.AgentID}
		if strings.HasPrefix(escapedPath, "/api/v1/projects/") {
			if route.ProjectID == "" {
				return delegatedRoute{}, nil, false
			}
			target.ProjectID = resolveProjectID(route.ProjectID)
		}
		return delegatedRoute{
			RouteID:     DelegatedRouteID(route.RouteID),
			OperationID: route.OperationID,
			Target:      target,
		}, &route, true
	}
	if meta.RouteID == "projects.byId" {
		route, ok := resolveProjectResourceRoute(method, escapedPath)
		return route, nil, ok
	}
	if meta.RouteID == "agents.list" {
		route, ok := resolveAgentsCollectionRoute(method, escapedPath)
		return route, nil, ok
	}
	if meta.RouteID == "skills.list" {
		route, ok := resolveCatalogCollectionRoute(method, escapedPath, "/api/v1/skills", skillsCollectionRouteID, opSkillList, hubSkillCollectionTarget)
		return route, nil, ok
	}
	if meta.RouteID == "templates.list" {
		route, ok := resolveCatalogCollectionRoute(method, escapedPath, "/api/v1/templates", templatesCollectionRouteID, opTemplateList, hubTemplateCollectionTarget)
		return route, nil, ok
	}
	return delegatedRoute{}, nil, false
}

// admitDelegatedRequest is routeGuard's admission check for a request whose
// identity is an agent delegated credential. It resolves the request once,
// looks the resolution up in the admission table and, on a match, stores
// the table entry and the route target in the request context. Any other
// route, an unresolved route, or a resolution whose operation is empty or
// differs from the table's answers 403 credential_not_admitted. It reports
// whether the request may continue.
func (s *Server) admitDelegatedRequest(w http.ResponseWriter, r *http.Request, meta RouteMetadata) (*http.Request, bool) {
	refuse := func() (*http.Request, bool) {
		writeDelegatedNotAdmitted(w)
		return nil, false
	}
	route, agentRoute, ok := resolveDelegatedRoute(meta, r.Method, r.URL.EscapedPath())
	if !ok || route.OperationID == "" || route.Target.ID == "" {
		return refuse()
	}
	entry, ok := agentDelegationAdmissionFor(r.Method, route.RouteID)
	if !ok || entry.Operation != route.OperationID {
		return refuse()
	}
	ctx := r.Context()
	if agentRoute != nil {
		ctx = withAgentSubRoute(ctx, *agentRoute)
	}
	ctx = ContextWithDelegatedTarget(ContextWithDelegatedAdmission(ctx, entry), route.Target)
	if entry.ItemFilter != "" {
		ctx = ContextWithListFilterCollector(ctx, NewListFilterCollector(entry.ItemFilter))
	}
	return r.WithContext(ctx), true
}

// admitDelegatedHandler is the explicit delegated branch of every handler
// that serves an admitted operation. For any caller other than an agent
// delegated credential it does nothing and returns true. For a delegated
// caller it returns true only when routeGuard admitted this request for
// exactly op, on a route whose target is resource; otherwise it answers
// 403 credential_not_admitted and returns false.
//
// Every call names its operation as a constant, and
// TestAgentDelegationHandlerBranches_MatchCatalog requires the set of
// operations named in calls to equal the set of catalog operations that
// admit the delegated pair: no handler admits the delegated kind without a
// catalog entry, and no catalog entry lacks a handler branch.
func admitDelegatedHandler(w http.ResponseWriter, r *http.Request, op authzop.OperationID, resource Resource) bool {
	ctx := r.Context()
	if !isDelegatedAgentIdentity(GetIdentityFromContext(ctx)) {
		return true
	}
	entry, admitted := delegatedAdmissionFromContext(ctx)
	target, hasTarget := delegatedTargetFromContext(ctx)
	if !admitted || entry.Operation != op || !hasTarget || target.ProjectID != "" ||
		target.Type != resource.Type || target.ID == "" || target.ID != resource.ID {
		writeDelegatedNotAdmitted(w)
		return false
	}
	return true
}

// admitDelegatedListHandler is admitDelegatedHandler for a list handler,
// whose target is a collection rather than a resource. For a delegated
// caller it returns true only when routeGuard admitted this request for
// exactly op, on a list route (an entry with an item filter) whose target
// is collection; otherwise it answers 403 credential_not_admitted. The
// handler-branch drift test counts its calls with admitDelegatedHandler's.
func admitDelegatedListHandler(w http.ResponseWriter, r *http.Request, op authzop.OperationID, collection DelegatedRouteTarget) bool {
	ctx := r.Context()
	if !isDelegatedAgentIdentity(GetIdentityFromContext(ctx)) {
		return true
	}
	entry, admitted := delegatedAdmissionFromContext(ctx)
	target, hasTarget := delegatedTargetFromContext(ctx)
	if !admitted || entry.Operation != op || entry.ItemFilter == "" || !hasTarget || target != collection {
		writeDelegatedNotAdmitted(w)
		return false
	}
	return true
}

// admitDelegatedAgentHandler is admitDelegatedHandler for a handler whose
// target is an agent it loaded by the path's agent segment, which on the
// project form may be the agent's slug. For a delegated caller it returns
// true only when routeGuard admitted this request for exactly op and the
// route target names agent (DelegatedRouteTarget.namesAgent); otherwise it
// answers 403 credential_not_admitted. The handler-branch drift test counts
// its calls with admitDelegatedHandler's.
func admitDelegatedAgentHandler(w http.ResponseWriter, r *http.Request, op authzop.OperationID, agent *store.Agent) bool {
	ctx := r.Context()
	if !isDelegatedAgentIdentity(GetIdentityFromContext(ctx)) {
		return true
	}
	if !delegatedRequestAdmittedFor(ctx, op, agent) {
		writeDelegatedNotAdmitted(w)
		return false
	}
	return true
}

// delegatedRequestAdmittedFor reports whether routeGuard admitted the
// request in ctx for exactly op, on a route whose target names agent.
func delegatedRequestAdmittedFor(ctx context.Context, op authzop.OperationID, agent *store.Agent) bool {
	entry, admitted := delegatedAdmissionFromContext(ctx)
	target, hasTarget := delegatedTargetFromContext(ctx)
	return admitted && entry.Operation == op && hasTarget && target.NamesAgent(agent)
}

// admitDelegatedProjectHandler is admitDelegatedHandler for a handler whose
// target is a project loaded by the path's project segment, which may be the
// project's UUID or slug. For a delegated caller it returns true only when
// routeGuard admitted this request for exactly op and the route target names
// project (DelegatedRouteTarget.namesProject); otherwise it answers 403
// credential_not_admitted. The handler-branch drift test counts its calls with
// admitDelegatedHandler's.
func admitDelegatedProjectHandler(w http.ResponseWriter, r *http.Request, op authzop.OperationID, project *store.Project) bool {
	ctx := r.Context()
	if !isDelegatedAgentIdentity(GetIdentityFromContext(ctx)) {
		return true
	}
	entry, admitted := delegatedAdmissionFromContext(ctx)
	target, hasTarget := delegatedTargetFromContext(ctx)
	if !admitted || entry.Operation != op || !hasTarget || !target.NamesProject(project) {
		writeDelegatedNotAdmitted(w)
		return false
	}
	return true
}

func writeDelegatedNotAdmitted(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, agentDelegationCodeCredentialNotAdmitted,
		"this route does not accept a delegated credential", nil)
}
