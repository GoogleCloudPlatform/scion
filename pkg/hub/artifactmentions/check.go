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

package artifactmentions

import (
	"context"
	"log/slog"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// Mention check recipient statuses returned by POST /api/v1/artifacts/{id}/mentions/check.
const (
	StatusWillNotify = "will_notify"
	StatusNoAccess   = "no_access"
)

// PrincipalRef identifies a typed mention target (used by HTML review #11659
// and typed principal checks).
type PrincipalRef struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// CheckDeps supplies the Hub operations needed to evaluate pre-submit mention
// visibility, read access, and same-project grant eligibility.
type CheckDeps interface {
	// ListReadableUsers returns active and invited users that the caller is
	// authorized to read.
	ListReadableUsers(ctx context.Context, reviewerKind, reviewerRef, homeScope string) ([]UserCandidate, error)
	// ListReadableAgents returns non-deleted agents that the caller is
	// authorized to read.
	ListReadableAgents(ctx context.Context, reviewerKind, reviewerRef, homeScope string) ([]AgentCandidate, error)
	// CanPrincipalRead checks non-access-granting artifact read access via
	// artifacts.RecipientAuthority.
	CanPrincipalRead(ctx context.Context, artifactID, kind, ref string) (bool, error)
	// IsUserInProject reports whether userID is an active member of projectID.
	IsUserInProject(ctx context.Context, userID, projectID string) (bool, error)
}

// CheckInput configures one pre-submit mention access check.
type CheckInput struct {
	ArtifactID     string
	ScopeKind      string
	ScopeRef       string
	CallerKind     string
	CallerRef      string
	CallerCanGrant bool
	Handles        []string
	Principals     []PrincipalRef
}

// CheckRecipient describes one resolved mention target in the pre-submit check
// response.
type CheckRecipient struct {
	Handle                  string   `json:"handle,omitempty"`
	Kind                    string   `json:"kind"`
	Ref                     string   `json:"ref"`
	DisplayName             string   `json:"displayName"`
	AccountStatus           string   `json:"accountStatus,omitempty"`
	Status                  string   `json:"status"`
	CanRead                 bool     `json:"canRead"`
	CanGrant                bool     `json:"canGrant,omitempty"`
	AllowedGrantPermissions []string `json:"allowedGrantPermissions,omitempty"`
	DefaultGrantPermission  string   `json:"defaultGrantPermission,omitempty"`
}

// CheckResult is the JSON payload returned by POST /api/v1/artifacts/{id}/mentions/check.
type CheckResult struct {
	CanGrant   bool             `json:"canGrant"`
	Recipients []CheckRecipient `json:"recipients"`
	Unresolved []string         `json:"unresolved"`
	Truncated  bool             `json:"truncated"`
}

// Check resolves raw handles and typed principals against caller-readable
// users and agents, evaluates non-access-granting read access via
// RecipientAuthority, and computes same-project grant-at-submit eligibility.
//
// Check never grants access and never acts as an existence oracle for
// principals the caller cannot read.
func Check(ctx context.Context, deps CheckDeps, in CheckInput) CheckResult {
	homeScope := ""
	if in.ScopeKind == artifacts.ScopeKindProject && in.ScopeRef != "" {
		homeScope = in.ScopeRef
	}
	res := CheckResult{
		CanGrant:   in.CallerCanGrant && homeScope != "",
		Recipients: []CheckRecipient{},
		Unresolved: []string{},
	}
	if deps == nil || in.ArtifactID == "" || (len(in.Handles) == 0 && len(in.Principals) == 0) {
		return res
	}

	users, err := deps.ListReadableUsers(ctx, in.CallerKind, in.CallerRef, homeScope)
	if err != nil {
		slog.WarnContext(ctx, "artifactmentions: check list readable users failed",
			"artifact_id", in.ArtifactID, "error", err)
	}
	agents, err := deps.ListReadableAgents(ctx, in.CallerKind, in.CallerRef, homeScope)
	if err != nil {
		slog.WarnContext(ctx, "artifactmentions: check list readable agents failed",
			"artifact_id", in.ArtifactID, "error", err)
	}

	idx := buildHandleIndex(users, agents, homeScope)
	userByID := make(map[string]*UserCandidate, len(users))
	for i := range users {
		if users[i].ID != "" {
			userByID[users[i].ID] = &users[i]
		}
	}
	agentByID := make(map[string]*AgentCandidate, len(agents))
	for i := range agents {
		if agents[i].ID != "" {
			agentByID[agents[i].ID] = &agents[i]
		}
	}

	var resolved []Principal
	seenPrincipal := make(map[string]bool)
	seenUnresolved := make(map[string]bool)

	addUnresolved := func(token string) {
		key := strings.ToLower(strings.TrimSpace(token))
		if key == "" || seenUnresolved[key] {
			return
		}
		seenUnresolved[key] = true
		res.Unresolved = append(res.Unresolved, token)
	}

	addResolved := func(p Principal) {
		pkey := p.Kind + ":" + p.Ref
		if seenPrincipal[pkey] {
			return
		}
		if len(resolved) >= messages.MaxMentionRecipients {
			res.Truncated = true
			return
		}
		seenPrincipal[pkey] = true
		resolved = append(resolved, p)
	}

	for _, rawHandle := range in.Handles {
		trimmed := strings.TrimSpace(rawHandle)
		if trimmed == "" {
			continue
		}
		p, ok, isSelf := idx.resolveOne(trimmed, in.CallerKind, in.CallerRef)
		if isSelf {
			continue
		}
		if !ok {
			addUnresolved(trimmed)
			continue
		}
		addResolved(p)
	}

	for _, pr := range in.Principals {
		kind := strings.TrimSpace(pr.Kind)
		ref := strings.TrimSpace(pr.Ref)
		if kind == "" || ref == "" {
			continue
		}
		if kind == in.CallerKind && ref == in.CallerRef {
			continue
		}
		switch kind {
		case artifacts.PrincipalKindUser:
			u, ok := userByID[ref]
			if !ok {
				addUnresolved(kind + ":" + ref)
				continue
			}
			dn := u.DisplayName
			if dn == "" {
				dn = u.Email
			}
			addResolved(Principal{
				Kind:        artifacts.PrincipalKindUser,
				Ref:         u.ID,
				DisplayName: dn,
				Status:      u.Status,
			})
		case artifacts.PrincipalKindAgent:
			a, ok := agentByID[ref]
			if !ok {
				addUnresolved(kind + ":" + ref)
				continue
			}
			dn := a.Name
			if dn == "" {
				dn = a.Slug
			}
			addResolved(Principal{
				Kind:        artifacts.PrincipalKindAgent,
				Ref:         a.ID,
				DisplayName: dn,
				Handle:      a.Slug,
				ProjectID:   a.ProjectID,
			})
		default:
			addUnresolved(kind + ":" + ref)
		}
	}

	for _, p := range resolved {
		canRead, err := deps.CanPrincipalRead(ctx, in.ArtifactID, p.Kind, p.Ref)
		if err != nil {
			slog.WarnContext(ctx, "artifactmentions: check read-access failed; failing closed",
				"artifact_id", in.ArtifactID, "kind", p.Kind, "ref", p.Ref, "error", err)
			canRead = false
		}

		rec := CheckRecipient{
			Handle:      p.Handle,
			Kind:        p.Kind,
			Ref:         p.Ref,
			DisplayName: p.DisplayName,
			CanRead:     canRead,
		}
		if p.Kind == artifacts.PrincipalKindUser && p.Status != "" && p.Status != "active" {
			rec.AccountStatus = p.Status
		}

		if canRead {
			rec.Status = StatusWillNotify
		} else {
			rec.Status = StatusNoAccess
			if res.CanGrant {
				sameProject := false
				switch p.Kind {
				case artifacts.PrincipalKindAgent:
					sameProject = p.ProjectID == homeScope
				case artifacts.PrincipalKindUser:
					inProj, perr := deps.IsUserInProject(ctx, p.Ref, homeScope)
					if perr != nil {
						slog.WarnContext(ctx, "artifactmentions: check project membership failed; failing closed",
							"artifact_id", in.ArtifactID, "user_id", p.Ref, "project_id", homeScope, "error", perr)
					} else {
						sameProject = inProj
					}
				}
				if sameProject {
					rec.CanGrant = true
					rec.DefaultGrantPermission = artifacts.GrantRead
					if p.Kind == artifacts.PrincipalKindUser {
						rec.AllowedGrantPermissions = []string{artifacts.GrantRead, artifacts.GrantReview}
					} else {
						rec.AllowedGrantPermissions = []string{artifacts.GrantRead}
					}
				}
			}
		}

		res.Recipients = append(res.Recipients, rec)
	}

	return res
}
