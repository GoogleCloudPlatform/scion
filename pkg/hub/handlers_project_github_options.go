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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	triggithub "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	githubOptionsKindLabels        = "labels"
	githubOptionsKindBranches      = "branches"
	githubOptionsKindCommandsInUse = "commands_in_use"

	githubOptionsErrorUnavailable = "unavailable"

	githubOptionsCacheTTL        = 60 * time.Second
	githubOptionsFailureCacheTTL = 15 * time.Second
	githubOptionsFillTimeout     = 15 * time.Second
	githubOptionsCacheMaxEntries = 1024
)

// ProjectGitHubOptionsResponse is the response payload for
// GET /api/v1/projects/{id}/github/options?kind=labels|branches|commands_in_use (M5 §3.1).
type ProjectGitHubOptionsResponse struct {
	Kind      string     `json:"kind"`
	Values    []string   `json:"values"`
	Truncated bool       `json:"truncated"`
	FetchedAt *time.Time `json:"fetched_at,omitempty"`
	Error     string     `json:"error,omitempty"`
}

type githubOptionsCacheKey struct {
	projectID string
	kind      string
}

type githubOptionsCacheEntry struct {
	ownerRepo   string
	values      []string
	truncated   bool
	unavailable bool
	fetchedAt   time.Time
	expiresAt   time.Time
}

// githubOptionsCache is a bounded, per-replica in-memory cache for GitHub
// repository preset options (labels and branches), keyed by (project, kind)
// with a 60-second TTL. Its zero value is ready to use.
type githubOptionsCache struct {
	mu         sync.Mutex
	entries    map[githubOptionsCacheKey]githubOptionsCacheEntry
	now        func() time.Time
	maxEntries int
}

func (c *githubOptionsCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return timeNow()
}

func (c *githubOptionsCache) capLimit() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return githubOptionsCacheMaxEntries
}

func (c *githubOptionsCache) get(projectID, kind, ownerRepo string) ([]string, bool, time.Time, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		return nil, false, time.Time{}, false, false
	}
	key := githubOptionsCacheKey{projectID: projectID, kind: kind}
	entry, ok := c.entries[key]
	if !ok {
		return nil, false, time.Time{}, false, false
	}
	if !c.clock().Before(entry.expiresAt) || !strings.EqualFold(entry.ownerRepo, ownerRepo) {
		delete(c.entries, key)
		return nil, false, time.Time{}, false, false
	}
	if entry.unavailable {
		return nil, false, time.Time{}, true, true
	}
	cp := make([]string, len(entry.values))
	copy(cp, entry.values)
	return cp, entry.truncated, entry.fetchedAt, false, true
}

func (c *githubOptionsCache) set(projectID, kind, ownerRepo string, values []string, truncated bool, fetchedAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[githubOptionsCacheKey]githubOptionsCacheEntry)
	}
	now := c.clock()
	key := githubOptionsCacheKey{projectID: projectID, kind: kind}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.capLimit() {
		c.evictLocked(now)
	}
	cp := make([]string, len(values))
	copy(cp, values)
	c.entries[key] = githubOptionsCacheEntry{
		ownerRepo: ownerRepo,
		values:    cp,
		truncated: truncated,
		fetchedAt: fetchedAt,
		expiresAt: now.Add(githubOptionsCacheTTL),
	}
}

func (c *githubOptionsCache) setFailure(projectID, kind, ownerRepo string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[githubOptionsCacheKey]githubOptionsCacheEntry)
	}
	now := c.clock()
	key := githubOptionsCacheKey{projectID: projectID, kind: kind}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.capLimit() {
		c.evictLocked(now)
	}
	c.entries[key] = githubOptionsCacheEntry{
		ownerRepo:   ownerRepo,
		unavailable: true,
		fetchedAt:   now,
		expiresAt:   now.Add(githubOptionsFailureCacheTTL),
	}
}

func (c *githubOptionsCache) evictLocked(now time.Time) {
	for k, v := range c.entries {
		if !now.Before(v.expiresAt) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) < c.capLimit() {
		return
	}
	var oldestKey githubOptionsCacheKey
	var oldestTime time.Time
	first := true
	for k, v := range c.entries {
		if first || v.fetchedAt.Before(oldestTime) {
			oldestKey = k
			oldestTime = v.fetchedAt
			first = false
		}
	}
	if !first {
		delete(c.entries, oldestKey)
	}
}

// handleProjectGitHubOptions handles
// GET /api/v1/projects/{id}/github/options?kind=labels|branches|commands_in_use.
//
// Gated by requireGitHubTriggers (hub.triggers + hub.github_triggers) before
// project lookup and authorization. Requires trigger.create on the project (not
// project.read) so private-repository label and branch names are not exposed to
// project readers without trigger authoring permission. Agent and visitor
// identities are refused with 403.
func (s *Server) handleProjectGitHubOptions(w http.ResponseWriter, r *http.Request, projectID string) {
	s.requireGitHubTriggers(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}

		ctx := r.Context()
		if GetAgentIdentityFromContext(ctx) != nil {
			Forbidden(w)
			return
		}
		if isVisitorIdentity(GetIdentityFromContext(ctx)) {
			writeVisitorRefusal(w)
			return
		}

		project, err := s.store.GetProject(ctx, projectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, ErrCodeNotFound, "project not found", nil)
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to get project", nil)
			return
		}

		// SECURITY-GATE: CheckAccess — requires trigger.create on the project,
		// not project.read (M5 §3.1).
		if !s.authorize(w, r, triggerResource(project.ID), ActionCreate) {
			return
		}

		kind := strings.TrimSpace(r.URL.Query().Get("kind"))
		switch kind {
		case githubOptionsKindCommandsInUse:
			s.serveProjectGitHubCommandsInUse(w, r, project)
		case githubOptionsKindLabels, githubOptionsKindBranches:
			s.serveProjectGitHubRepoOptions(w, r, project, kind)
		default:
			ValidationError(w, "invalid kind; must be one of labels, branches, commands_in_use", nil)
		}
	})(w, r)
}

func (s *Server) serveProjectGitHubCommandsInUse(w http.ResponseWriter, r *http.Request, project *store.Project) {
	ctx := r.Context()
	seen := make(map[string]struct{})
	cursor := ""

	for {
		res, err := s.store.ListTriggers(ctx, store.TriggerFilter{
			ProjectID:  project.ID,
			SourceKind: triggithub.SourceKind,
		}, store.ListOptions{
			Limit:  100,
			Cursor: cursor,
		})
		if err != nil {
			slog.WarnContext(ctx, "github preset options unavailable",
				"project_id", project.ID,
				"kind", githubOptionsKindCommandsInUse,
				"error_code", "store_list_failed",
			)
			writeJSON(w, http.StatusOK, ProjectGitHubOptionsResponse{
				Kind:   githubOptionsKindCommandsInUse,
				Values: []string{},
				Error:  githubOptionsErrorUnavailable,
			})
			return
		}

		for _, tr := range res.Items {
			if tr.MatchForm == "" {
				continue
			}
			var form struct {
				Preset string         `json:"preset"`
				Fields map[string]any `json:"fields"`
			}
			if err := json.Unmarshal([]byte(tr.MatchForm), &form); err != nil {
				continue
			}
			if form.Preset != triggithub.PresetCommand {
				continue
			}
			rawCmd, ok := form.Fields["command"].(string)
			if !ok {
				continue
			}
			cmd := strings.TrimSpace(rawCmd)
			if cmd == "" {
				continue
			}
			seen[cmd] = struct{}{}
		}

		if res.NextCursor == "" || res.NextCursor == cursor {
			break
		}
		cursor = res.NextCursor
	}

	values := make([]string, 0, len(seen))
	for cmd := range seen {
		values = append(values, cmd)
	}
	sort.Strings(values)

	fetchedAt := s.githubOptionsCache.clock().UTC()
	writeJSON(w, http.StatusOK, ProjectGitHubOptionsResponse{
		Kind:      githubOptionsKindCommandsInUse,
		Values:    values,
		Truncated: false,
		FetchedAt: &fetchedAt,
	})
}

func (s *Server) serveProjectGitHubRepoOptions(w http.ResponseWriter, r *http.Request, project *store.Project, kind string) {
	ctx := r.Context()
	unavailableResp := func() ProjectGitHubOptionsResponse {
		return ProjectGitHubOptionsResponse{
			Kind:   kind,
			Values: []string{},
			Error:  githubOptionsErrorUnavailable,
		}
	}

	owner, repo, ok := githubapp.RemoteOwnerRepo(project.GitRemote, s.githubAppWebHost())
	if !ok {
		slog.WarnContext(ctx, "github preset options unavailable",
			"project_id", project.ID,
			"kind", kind,
			"error_code", "no_github_remote",
		)
		writeJSON(w, http.StatusOK, unavailableResp())
		return
	}
	ownerRepo := strings.ToLower(owner + "/" + repo)

	if values, truncated, fetchedAt, unavailable, hit := s.githubOptionsCache.get(project.ID, kind, ownerRepo); hit {
		if unavailable {
			writeJSON(w, http.StatusOK, unavailableResp())
			return
		}
		writeJSON(w, http.StatusOK, ProjectGitHubOptionsResponse{
			Kind:      kind,
			Values:    values,
			Truncated: truncated,
			FetchedAt: &fetchedAt,
		})
		return
	}

	sfKey := project.ID + "\x00" + kind + "\x00" + ownerRepo
	v, _, _ := s.githubOptionsFill.Do(sfKey, func() (any, error) {
		if values, truncated, fetchedAt, unavailable, hit := s.githubOptionsCache.get(project.ID, kind, ownerRepo); hit {
			if unavailable {
				return unavailableResp(), nil
			}
			return ProjectGitHubOptionsResponse{
				Kind:      kind,
				Values:    values,
				Truncated: truncated,
				FetchedAt: &fetchedAt,
			}, nil
		}

		// Detach from a single caller's cancellation so one aborted request does
		// not fail all coalesced waiters, while keeping a hard timeout.
		fillCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), githubOptionsFillTimeout)
		defer cancel()

		recordUnavailable := func(errorCode string) ProjectGitHubOptionsResponse {
			slog.WarnContext(fillCtx, "github preset options unavailable",
				"project_id", project.ID,
				"kind", kind,
				"error_code", errorCode,
			)
			s.githubOptionsCache.setFailure(project.ID, kind, ownerRepo)
			return unavailableResp()
		}

		var perms githubapp.TokenPermissions
		switch kind {
		case githubOptionsKindBranches:
			perms = githubapp.TokenPermissions{Metadata: "read", Contents: "read"}
		case githubOptionsKindLabels:
			perms = githubapp.TokenPermissions{Metadata: "read", Issues: "read"}
		}

		token, _, err := s.MintGitHubAppTokenWithPermissions(fillCtx, project, perms)
		if err != nil {
			return recordUnavailable(extractGitHubOptionsErrorCode(err, "token_mint_failed")), nil
		}

		client, err := s.getGitHubAppClient()
		if err != nil {
			return recordUnavailable("client_unavailable"), nil
		}

		var values []string
		var truncated bool
		switch kind {
		case githubOptionsKindLabels:
			values, truncated, err = client.ListLabels(fillCtx, token, owner, repo)
		case githubOptionsKindBranches:
			values, truncated, err = client.ListBranches(fillCtx, token, owner, repo)
		}
		if err != nil {
			return recordUnavailable(extractGitHubOptionsErrorCode(err, githubapp.ErrCodeOptionsRequestFailed)), nil
		}

		if values == nil {
			values = []string{}
		}
		fetchedAt := s.githubOptionsCache.clock().UTC()
		s.githubOptionsCache.set(project.ID, kind, ownerRepo, values, truncated, fetchedAt)

		return ProjectGitHubOptionsResponse{
			Kind:      kind,
			Values:    values,
			Truncated: truncated,
			FetchedAt: &fetchedAt,
		}, nil
	})

	writeJSON(w, http.StatusOK, v.(ProjectGitHubOptionsResponse))
}

func extractGitHubOptionsErrorCode(err error, fallback string) string {
	var mintErr *githubapp.TokenMintError
	if errors.As(err, &mintErr) && mintErr.ErrorCode != "" {
		return mintErr.ErrorCode
	}
	var optErr *githubapp.OptionsAPIError
	if errors.As(err, &optErr) && optErr.ErrorCode != "" {
		return optErr.ErrorCode
	}
	return fallback
}
