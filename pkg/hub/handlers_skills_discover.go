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
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// skillDiscoverKind is the resourceImportKind used to scan a fetched remote
// directory for skills. A directory is a skill when it contains a SKILL.md.
//
// newStore is nil because skill discovery never persists anything: skills are
// referenced by URI, not imported into hub object storage. Only
// discoverResourceDirs is ever called with this kind, and that function does
// not touch newStore.
var skillDiscoverKind = resourceImportKind{
	noun:   "skills",
	marker: "SKILL.md",
	isResourceDir: func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, "SKILL.md"))
		return err == nil
	},
	newStore: nil,
}

// DiscoverSkillsRequest is the request body for
// POST /api/v1/skills/discover-directory.
//
// ProjectID is optional; when set it is used to resolve the project's GitHub
// credential (see importCredential) so private repositories can be scanned.
type DiscoverSkillsRequest struct {
	SourceURL string `json:"sourceUrl"`
	ProjectID string `json:"projectId,omitempty"`
}

// DiscoveredSkill is one skill found at the discovered directory. URI is the
// canonical skill URI (as produced by api.NormalizeSkillURI) and Name is the
// bare directory name, used as the display label.
type DiscoveredSkill struct {
	URI  string `json:"uri"`
	Name string `json:"name"`
}

// DiscoverSkillsResponse is the response body for
// POST /api/v1/skills/discover-directory.
// Skipped names the child directories that were passed over — either because
// they had no SKILL.md, or because their name could not be turned into a safe,
// addressable skill URI — so the UI can explain why a folder the user expected
// is missing.
type DiscoverSkillsResponse struct {
	Skills  []DiscoveredSkill `json:"skills"`
	Skipped []string          `json:"skipped,omitempty"`
	Count   int               `json:"count"`
}

// discoverNormalizeSkillURI is api.NormalizeSkillURI. It is a variable only so
// that a test can substitute a normalizer whose error text echoes its input,
// which checks the logging control below on its own, independently of the
// error texts api.NormalizeSkillURI happens to produce.
var discoverNormalizeSkillURI = api.NormalizeSkillURI

// maxDiscoverBodyBytes caps the request body. The body is two short strings;
// anything larger is a mistake or an attempt to make the hub buffer garbage.
const maxDiscoverBodyBytes = 64 << 10

// handleSkillsDiscoverDirectory handles POST /api/v1/skills/discover-directory:
// it fetches a remote GitHub directory, scans it for subdirectories containing
// a SKILL.md, and returns the canonical skill URI plus display name for each.
//
// Nothing is persisted — this is a read-only probe used by the UI (and, in a
// later phase, the CLI) to offer a batch-add selection list. Unlike template
// and harness-config discovery, no hub object storage is required.
func (s *Server) handleSkillsDiscoverDirectory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	r.Body = http.MaxBytesReader(w, r.Body, maxDiscoverBodyBytes)

	var req DiscoverSkillsRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body", nil)
		return
	}

	if !s.authorizeSkillDiscover(r, w, &req) {
		return
	}

	if req.SourceURL == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "sourceUrl is required", nil)
		return
	}
	// Skills are only resolvable from supported SCM web hosts, so anything else
	// is a mistake or an attack. config.IsRemoteURI is deliberately not used
	// here: it also admits rclone connection strings (":local:/" would have the
	// hub copy its own filesystem) and bare http:// URLs (an SSRF vector against
	// hub-internal hosts). Neither can ever yield a usable skill URI.
	//
	// The host check is also load-bearing for not echoing credentials. A
	// pasted credential written with a confused delimiter lands in the host
	// position: "https://github.com:SECRET/..." has the credential in the port
	// (a parse error, or Host "github.com:<digits>" for an all-digit one), and
	// "https://github.com:SECRET@other.example/..." moves the real host after
	// the '@'. The check rejects these before base is built, logged or echoed:
	// LookupWebHost matches u.Host (exact built-in web host, any case, no port)
	// and userinfo is dropped below. With scm.multi_provider disabled, only
	// github.com is accepted (byte-identical to main). If this span changes,
	// keep pkg/util/urlredact/hub_skills_discover_copy_test.go in sync.
	multiProvider := s.experimentEnabled(experiments.SCMMultiProvider)
	u, parseErr := url.Parse(req.SourceURL)
	if parseErr != nil || u.Scheme != "https" || u.Opaque != "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"sourceUrl must be an https://github.com/... URL", nil)
		return
	}
	hostEntry, hostOK := scm.DefaultHostTable().LookupWebHost(u.Host)
	if !hostOK || (!multiProvider && hostEntry.Provider != scm.GitHub) {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"sourceUrl must be an https://github.com/... URL", nil)
		return
	}

	// Canonicalize before anything downstream sees the URL:
	//
	//   - Lowercase the host via hostEntry.WebHost so downstream host matching
	//     always sees the canonical lowercase host. For Azure DevOps (including
	//     legacy *.visualstudio.com URLs), canonicalize via scm.ParseRemote and
	//     keep only validated path/version query parameters.
	//   - Split off a ?token=SECRET_NAME suffix. A skill URI may name the secret
	//     used to resolve it, but discoverResourceDirs builds child URLs by plain
	//     concatenation ("<sourceURL>/<child>"), which would bury the query
	//     mid-path and make every child unnormalizable. It is re-attached per
	//     skill below. It is also irrelevant to the fetch itself, which
	//     authenticates from project credentials, so the fetch gets the bare URL.
	//     Only the supported query parameter (token) is kept; every other
	//     parameter (including GitLab's ?ref_type=heads|tags) is dropped here, so
	//     nothing else the caller put in the query is copied onto the returned URIs.
	//   - Drop any #fragment, for the same concatenation reason: ".../skills#notes"
	//     would yield child URLs like ".../skills#notes/alpha-skill".
	//   - Drop any userinfo. "https://x-access-token:SECRET@github.com/..." parses
	//     with Host == "github.com", and base is both logged and echoed in the
	//     "no skills found at <base>" message — so leaving it in would write a
	//     pasted credential to the hub log and hand it back to the client.
	//     Discovery authenticates from project credentials, never from the URL.
	tokenName, hasToken := api.SkillURITokenParam(u.RawQuery)
	if hasToken && !api.IsValidSkillTokenSecretName(tokenName) {
		// Input hygiene, not the redaction boundary: a secret name and a pasted
		// secret cannot be told apart from the string, so this check only
		// rejects values that cannot be a secret name. The value is never
		// echoed. What keeps the query out of the logs is the per-skill
		// handling below, which must not be relaxed on the strength of this
		// check.
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"the token query parameter in sourceUrl must name a secret "+
				"(uppercase letters, digits and underscores, starting with a letter)", nil)
		return
	}
	tokenSuffix := ""
	if hasToken {
		tokenSuffix = "?token=" + tokenName
	}
	u.User = nil
	// A bare trailing '?' (".../skills?" or ".../skills?#notes") parses with an
	// empty RawQuery but ForceQuery set, and u.String() would still write the
	// '?': base and every child URL would carry it.
	u.ForceQuery = false
	u.Fragment = ""
	if hostEntry.Provider == scm.AzureDevOps {
		if repo, rerr := scm.ParseRemote("https://"+strings.ToLower(u.Hostname())+u.EscapedPath(), scm.DefaultHostTable()); rerr == nil && repo.Provider == scm.AzureDevOps && len(repo.Path) == 3 {
			u.Host = hostEntry.WebHost
			u.Path = "/" + repo.Path[0] + "/" + repo.Path[1] + "/_git/" + repo.Path[2]
			u.RawPath = ""
		} else {
			u.Host = hostEntry.WebHost
		}
		cleanQuery := url.Values{}
		if u.RawQuery != "" && !strings.Contains(u.RawQuery, ";") {
			if q, qerr := url.ParseQuery(u.RawQuery); qerr == nil {
				if p := q.Get("path"); p != "" {
					cleanQuery.Set("path", p)
				}
				if v := q.Get("version"); v != "" {
					cleanQuery.Set("version", v)
				}
			}
		}
		u.RawQuery = cleanQuery.Encode()
	} else {
		u.Host = hostEntry.WebHost
		u.RawQuery = ""
	}
	base := u.String()

	// Require a directory ref form so bare-repo URLs fail up front with an
	// actionable message instead of triggering a full archive fetch and failing
	// child normalization.
	switch hostEntry.Provider {
	case scm.GitHub:
		if !strings.Contains(u.Path, "/tree/") {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				"sourceUrl must point to a directory in a GitHub repository "+
					"(e.g. https://github.com/org/repo/tree/main/skills)", nil)
			return
		}
	case scm.GitLab:
		if !strings.Contains(u.Path, "/-/tree/") {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				"sourceUrl must point to a directory in a GitLab repository "+
					"(e.g. https://gitlab.com/group/project/-/tree/main/skills)", nil)
			return
		}
	case scm.AzureDevOps:
		if !strings.Contains(u.Path, "/_git/") {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				"sourceUrl must point to a directory in an Azure DevOps repository "+
					"(e.g. https://dev.azure.com/org/project/_git/repo?path=/skills&version=GBmain)", nil)
			return
		}
	case scm.Bitbucket:
		if !strings.Contains(u.Path, "/src/") {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				"sourceUrl must point to a directory in a Bitbucket repository "+
					"(e.g. https://bitbucket.org/workspace/repo/src/main/skills)", nil)
			return
		}
	}

	cachePath, err := s.fetchRemoteForImport(ctx, store.TemplateScopeProject, req.ProjectID, base)
	if err != nil {
		if writeImportBusyError(w, err) {
			return
		}
		kind := ""
		var ife *importFetchError
		if errors.As(err, &ife) {
			kind = string(ife.Kind)
		} else {
			var scme *scmfetch.Error
			if errors.As(err, &scme) {
				kind = string(scme.Kind)
			}
		}
		s.resourceLog.Warn("skill discovery fetch failed",
			"sourceURL", base, "projectID", req.ProjectID, "kind", kind, "error", err)
		writeError(w, http.StatusBadRequest, ErrCodeDiscoverFailed,
			"Failed to fetch remote skills; check the URL and repository access", nil)
		return
	}
	defer func() { _ = os.RemoveAll(cachePath) }()

	dirs, skippedDirs, err := discoverResourceDirs(cachePath, base, skillDiscoverKind)
	if err != nil {
		s.resourceLog.Warn("skill discovery scan failed", "sourceURL", base, "error", err)
		writeError(w, http.StatusBadRequest, ErrCodeDiscoverFailed,
			"Failed to scan skills at the given URL", nil)
		return
	}

	// Directories dropped inside the loop below. They are merged into the
	// response's Skipped list so a user whose folder vanished from the dialog
	// gets an explanation rather than a silent omission.
	var droppedNames []string

	skills := make([]DiscoveredSkill, 0, len(dirs))
	for _, d := range dirs {
		// Reject names that would inject URI syntax. A repo directory literally
		// named "helper?token=PROD_SECRET" would otherwise smuggle a token
		// parameter into the skill URI we hand back to the client.
		if strings.ContainsAny(d.name, "?#&=") || strings.Contains(d.name, "..") {
			s.resourceLog.Warn("skipping discovered skill with unsafe directory name", "name", d.name)
			droppedNames = append(droppedNames, d.name)
			continue
		}
		// The candidate URI is normalized and logged WITHOUT its query, and the
		// token suffix is attached to the normalized result. This is the
		// control that keeps the caller's query out of the hub log: no query
		// reaches NormalizeSkillURI (whose error text is logged below) or any
		// log line, whatever the normalizer's error texts say. Do not relax it
		// on the strength of the token-name check above, which is only input
		// hygiene. NormalizeSkillURI appends a token suffix unchanged, so
		// normalizing first and appending gives the same URI as normalizing
		// the URI with the suffix.
		candidate := api.SkillURIWithoutQuery(d.sourceURL)
		if hostEntry.Provider == scm.AzureDevOps {
			// ADO encodes the skill path and ref in ?path=...&version=...;
			// base already stripped token and all other caller query params.
			candidate = d.sourceURL
		}
		uri, normErr := discoverNormalizeSkillURI(candidate)
		if normErr != nil {
			// Defence in depth. The registry check above means a well-formed
			// SCM directory URL should always normalize, so this branch is
			// not reachable from validated input — but a directory whose URL
			// cannot be expressed as a skill URI is not addressable and so
			// cannot be added. Drop it rather than failing the whole discovery.
			s.resourceLog.Warn("skipping discovered skill with unnormalizable URI",
				"sourceURL", api.SkillURIWithoutQuery(candidate), "error", normErr)
			droppedNames = append(droppedNames, d.name)
			continue
		}
		fullURI := uri
		if hasToken {
			if strings.Contains(uri, "?") {
				fullURI = uri + "&token=" + tokenName
			} else {
				fullURI = uri + tokenSuffix
			}
		}
		skills = append(skills, DiscoveredSkill{URI: fullURI, Name: d.name})
	}

	if len(skills) == 0 {
		writeError(w, http.StatusBadRequest, ErrCodeDiscoverFailed,
			"no skills found at "+base, nil)
		return
	}

	skipped := make([]string, 0, len(skippedDirs)+len(droppedNames))
	for _, sd := range skippedDirs {
		skipped = append(skipped, sd.name)
	}
	skipped = append(skipped, droppedNames...)

	writeJSON(w, http.StatusOK, DiscoverSkillsResponse{
		Skills:  skills,
		Skipped: skipped,
		Count:   len(skills),
	})
}

// authorizeSkillDiscover authorizes the caller and, for agents, forces the
// request onto the agent's own project. It writes the error response and
// returns false when the caller is rejected.
//
// Discovery persists nothing, but it does *spend* a project's GitHub
// credentials: fetchRemoteForImport reads the project's GH_{OWNER}__{REPO},
// GH_{OWNER} or GITHUB_TOKEN secret, or mints a GitHub App installation token
// (see importCredential). Supplying a projectId therefore has
// to be authorized exactly like any other use of that project's credentials,
// which is why the user branch runs the same CheckAccess as
// authorizeProjectImport rather than settling for "is logged in".
func (s *Server) authorizeSkillDiscover(r *http.Request, w http.ResponseWriter, req *DiscoverSkillsRequest) bool {
	ctx := r.Context()
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if !agentIdent.HasScope(ScopeAgentCreate) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "Missing required scope: project:agent:create", nil)
			return false
		}
		if req.ProjectID != "" && req.ProjectID != agentIdent.ProjectID() {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "Agents can only discover skills within their own project", nil)
			return false
		}
		// Scope the fetch to the agent's own project even when the caller
		// omitted projectId, so project GitHub credentials still apply.
		req.ProjectID = agentIdent.ProjectID()
		return true
	}

	userIdent := GetUserIdentityFromContext(ctx)
	if userIdent == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "Authentication required", nil)
		return false
	}

	if isUserAccessTokenRequest(r, userIdent) {
		return s.authorizeTokenSkillDiscover(ctx, w, userIdent, req.ProjectID)
	}

	// No projectId means an unauthenticated fetch of a public repo — any
	// logged-in user may do that.
	if req.ProjectID == "" {
		return true
	}

	decision := s.authzService.CheckAccess(ctx, userIdent, Resource{
		Type:       "agent",
		ParentType: "project",
		ParentID:   req.ProjectID,
	}, ActionCreate)
	if !decision.Allowed {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"You don't have permission to discover skills in this project", nil)
		return false
	}

	// Confirm the project exists so a typo'd UUID fails loudly rather than
	// silently degrading to an unauthenticated fetch.
	if _, perr := s.store.GetProject(ctx, req.ProjectID); perr != nil {
		if errors.Is(perr, store.ErrNotFound) {
			NotFound(w, "Project")
			return false
		}
		writeErrorFromErr(w, perr, "")
		return false
	}
	return true
}

// authorizeTokenSkillDiscover authorizes skill discovery for a user access
// token. Discovery offers skills to add to a catalog, so the check is the
// skill create permission of the catalog the request names:
//
//   - with a projectId, skill.create on a collection-level request inside
//     that project (skill:create on a boundary that contains the project);
//   - without one, skill.create_global on a collection-level request at the
//     hub scope (skill:create_global on a hub boundary).
//
// A named project must exist. It writes the error response and returns false
// when the request is refused.
func (s *Server) authorizeTokenSkillDiscover(ctx context.Context, w http.ResponseWriter, userIdent UserIdentity, projectID string) bool {
	if projectID == "" {
		decision := s.authzService.CheckAccessWithEvidence(ctx, userIdent,
			skillScopeResource(store.SkillScopeGlobal, ""), catalogWriteAction(permissions.ResourceSkill, store.SkillScopeGlobal, ActionCreate), hubCollectionEvidence("skill.create_global"))
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"You don't have permission to discover skills for the global catalog", nil)
			return false
		}
		return true
	}
	decision := s.authzService.CheckAccessWithEvidence(ctx, userIdent,
		skillScopeResource(store.SkillScopeProject, projectID), ActionCreate, projectCollectionEvidence("skill.create", projectID))
	if !decision.Allowed {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"You don't have permission to discover skills in this project", nil)
		return false
	}
	if _, perr := s.store.GetProject(ctx, projectID); perr != nil {
		if errors.Is(perr, store.ErrNotFound) {
			NotFound(w, "Project")
			return false
		}
		writeErrorFromErr(w, perr, "")
		return false
	}
	return true
}
