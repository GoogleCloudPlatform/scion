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
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	triggithub "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// GitHubSourceWireVerifier returns GitHub's source.WireVerifier backed by the
// Server's live configured AppID and clock.
func (s *Server) GitHubSourceWireVerifier() source.WireVerifier {
	var v source.WireVerifier = &triggithub.WireVerifier{
		ExpectedAppIDFn: s.githubAppConfiguredID,
		Now:             s.githubWebhookIngress.now,
	}
	if wrap := s.githubWebhookIngress.getWrapWireVerifier(); wrap != nil {
		v = wrap(v)
	}
	return v
}

// GitHubSourceInstallationResolver returns GitHub's source.InstallationResolver
// backed by Server's installation store lookup, candidate/primary routing, and
// installation/installation_repositories lifecycle handlers.
func (s *Server) GitHubSourceInstallationResolver() source.InstallationResolver {
	var r source.InstallationResolver = &triggithub.InstallationResolver{
		LookupInstallation: func(ctx context.Context, installationID int64) (source.Installation, error) {
			if s.store == nil {
				return source.Installation{}, fmt.Errorf("%w: trigger store is not available", source.ErrUnavailable)
			}
			inst, err := s.store.GetGitHubInstallation(ctx, installationID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return source.Installation{}, fmt.Errorf("%w: %w", source.ErrInstallationNotFound, err)
				}
				return source.Installation{}, err
			}
			var routing map[string]string
			if len(inst.TriggerRouting) > 0 {
				routing = make(map[string]string, len(inst.TriggerRouting))
				for repo, route := range inst.TriggerRouting {
					if pid := strings.TrimSpace(route.PrimaryProjectID); pid != "" {
						routing[strings.ToLower(strings.TrimSpace(repo))] = pid
					}
				}
			}
			return source.Installation{
				ID:      strconv.FormatInt(inst.InstallationID, 10),
				Account: inst.AccountLogin,
				Active:  inst.Status == store.GitHubInstallationStatusActive,
				Routing: routing,
			}, nil
		},
		ResolveTargets: func(ctx context.Context, inst source.Installation, repoFullName string) ([]source.Target, error) {
			if s.store == nil {
				return nil, fmt.Errorf("%w: trigger store is not available", source.ErrUnavailable)
			}
			instID, err := strconv.ParseInt(strings.TrimSpace(inst.ID), 10, 64)
			if err != nil || instID <= 0 {
				return nil, fmt.Errorf("invalid github installation id %q", inst.ID)
			}
			candidates, err := s.listGitHubInstallationCandidateProjects(ctx, instID, repoFullName)
			if err != nil {
				return nil, err
			}
			if len(candidates) == 0 {
				return nil, nil
			}
			routing := make(map[string]store.GitHubTriggerRoute, len(inst.Routing))
			for repo, primaryID := range inst.Routing {
				routing[repo] = store.GitHubTriggerRoute{PrimaryProjectID: primaryID}
			}
			selected, bypassed, routingStatus := ApplyPrimaryRouting(candidates, routing, repoFullName)
			sourceRoutingStatus := source.RoutingStatusNone
			switch routingStatus {
			case GitHubTriggerRoutingStatusOK:
				sourceRoutingStatus = source.RoutingStatusOK
			case GitHubTriggerRoutingStatusStalePrimary:
				sourceRoutingStatus = source.RoutingStatusStalePrimary
				s.githubWebhookIngress.maybeWarnStalePrimary(instID, repoFullName, s.githubWebhookIngress.now().UTC())
			}
			targets := make([]source.Target, len(selected))
			for i := range selected {
				targets[i] = source.Target{
					ProjectID:          selected[i].ID,
					InstallationID:     inst.ID,
					Resource:           repoFullName,
					RoutingStatus:      sourceRoutingStatus,
					BypassedProjectIDs: append([]string(nil), bypassed...),
				}
			}
			return targets, nil
		},
		HandleLifecycle: func(ctx context.Context, d source.Delivery, body []byte) (bool, error) {
			switch d.Event {
			case triggithub.EventInstallation:
				return true, s.processInstallationWebhook(ctx, body)
			case triggithub.EventInstallationRepositories:
				return true, s.processInstallationRepositoriesWebhook(ctx, body)
			default:
				return false, nil
			}
		},
	}
	if wrap := s.githubWebhookIngress.getWrapResolver(); wrap != nil {
		r = wrap(r)
	}
	return r
}

// GitHubSourceNormalizer returns GitHub's source.Normalizer wired to Server's
// in-memory App mention identity cache (pure, no DB or network I/O, matching
// webhook ingress step 4).
func (s *Server) GitHubSourceNormalizer() source.Normalizer {
	var n source.Normalizer = &triggithub.EventNormalizer{
		OptionsFn: func(_ context.Context, d source.Delivery) triggithub.Options {
			slug, aliases, _ := s.peekGitHubAppMentionIdentities()
			return triggithub.Options{
				AppSlug:        slug,
				MentionAliases: aliases,
				ReceivedAt:     d.ReceivedAt,
			}
		},
		FinalizeFn: func(ctx context.Context, _ source.Delivery) (string, []string, bool) {
			slug, aliases, ok := s.GitHubAppMentionIdentities(ctx)
			if !ok || slug == "" {
				return "", nil, false
			}
			return slug, aliases, true
		},
	}
	if wrap := s.githubWebhookIngress.getWrapNormalizer(); wrap != nil {
		n = wrap(n)
	}
	return n
}

// GitHubSourceActorIdentity returns GitHub's source.ActorIdentity backed by
// Server's App bot login and configured AppID.
func (s *Server) GitHubSourceActorIdentity() source.ActorIdentity {
	var a source.ActorIdentity = &triggithub.AppActorIdentity{
		Resolve: func(ctx context.Context) (string, int64) {
			botLogin := s.GitHubAppBotLogin(ctx)
			appID := s.githubAppConfiguredID()
			if botLogin == "" {
				s.githubWebhookIngress.maybeWarnUnknownAppIdentity(appID, s.githubWebhookIngress.now().UTC())
			}
			return botLogin, appID
		},
	}
	if wrap := s.githubWebhookIngress.getWrapActor(); wrap != nil {
		a = wrap(a)
	}
	return a
}

// GitHubSourceIdentityMinter returns GitHub's source.IdentityMinter backed by
// Server.MintGitHubAppTokenWithPermissions (with association authorization,
// project permission limits, and in-memory token caching).
func (s *Server) GitHubSourceIdentityMinter() source.IdentityMinter {
	return &triggithub.TokenMinter{
		MintFunc: func(ctx context.Context, t source.Target, scope source.CredentialScope) (source.Credential, error) {
			if s.store == nil {
				return source.Credential{}, errors.New("trigger store is not available")
			}
			project, err := s.store.GetProject(ctx, t.ProjectID)
			if err != nil {
				return source.Credential{}, err
			}
			perms, err := githubapp.TokenPermissionsFromScope(scope)
			if err != nil {
				return source.Credential{}, err
			}
			token, expStr, granted, err := s.mintGitHubAppTokenInternal(ctx, project, &perms, true, nil, false)
			if err != nil {
				return source.Credential{}, err
			}
			exp, err := time.Parse(time.RFC3339, expStr)
			if err != nil {
				return source.Credential{}, fmt.Errorf("parse github installation token expiry: %w", err)
			}
			return source.Credential{
				Token:     token,
				ExpiresAt: exp,
				Scope:     granted,
			}, nil
		},
	}
}

// GitHubSourceReadiness returns GitHub's source.Readiness backed directly by
// Server's canonical computeGitHubTriggersReadiness evaluator (single table,
// single evaluator, 1:1 field projection into source.Report).
func (s *Server) GitHubSourceReadiness() source.Readiness {
	return &triggithub.ReadinessChecker{
		CheckFunc: func(ctx context.Context) (source.Report, error) {
			cfg, _, hasWebhookSecret := s.githubAppCredentialPresence(ctx)
			full := s.computeGitHubTriggersReadiness(ctx, cfg, hasWebhookSecret)
			return source.Report{
				Ready:              full.Ready,
				WebhooksEnabled:    full.WebhooksEnabled,
				HasWebhookSecret:   full.HasWebhookSecret,
				MissingEvents:      append([]string{}, full.MissingEvents...),
				MissingPermissions: append([]string{}, full.MissingPermissions...),
				AppSlug:            full.AppSlug,
				CheckedAt:          full.CheckedAt,
				Error:              full.Error,
			}, nil
		},
	}
}

// Compile-time assertion that serverTriggerCore satisfies source.Enricher
// (Stage 3 §5.5, app-shaped-source-seams.md §2).
var _ source.Enricher = serverTriggerCore{}

// GitHubSourceEnricher returns GitHub's source.Enricher delegating directly to
// serverTriggerCore's G2 PR-comment enricher.
func (s *Server) GitHubSourceEnricher() source.Enricher {
	return serverTriggerCore{srv: s}
}

// GitHubSourcePresets returns GitHub's source.Presets catalog.
func (s *Server) GitHubSourcePresets() source.Presets {
	return &triggithub.PresetCatalog{}
}

type githubSourceCommentPoster struct {
	srv *Server
}

func (p githubSourceCommentPoster) PostCommentIdempotent(
	ctx context.Context,
	installationToken string,
	opts triggithub.CommentPostOptions,
) (triggithub.PostedComment, error) {
	comment, err := p.srv.PostGitHubCommentIdempotent(ctx, installationToken, githubapp.PostCommentOptions{
		Owner:           opts.Owner,
		Repo:            opts.Repo,
		IssueNumber:     opts.IssueNumber,
		ReviewCommentID: opts.ReviewCommentID,
		Body:            opts.Body,
		FireID:          opts.FireID,
		Attempts:        opts.Attempts,
		Since:           opts.Since,
	})
	if err != nil {
		return triggithub.PostedComment{}, err
	}
	return triggithub.PostedComment{
		ID:           comment.ID,
		HTMLURL:      comment.HTMLURL,
		Deduplicated: comment.Deduplicated,
	}, nil
}

// githubTargetFromStoredProject constructs a source.Target strictly from a
// stored store.Project row (carry #7: Target values passed to IdentityMinter
// never come from request or event input).
func githubTargetFromStoredProject(project *store.Project) (source.Target, error) {
	if project == nil || strings.TrimSpace(project.ID) == "" {
		return source.Target{}, errors.New("stored project is required")
	}
	var instID string
	if project.GitHubInstallationID != nil && *project.GitHubInstallationID > 0 {
		instID = strconv.FormatInt(*project.GitHubInstallationID, 10)
	}
	return source.Target{
		ProjectID:      project.ID,
		InstallationID: instID,
		Resource:       strings.TrimSpace(project.GitRemote),
	}, nil
}

// classifyGitHubCommentMintError maps GitHub installation token mint errors
// into a terminal ActionFireResult. Returns handled=false for unclassified
// errors so the caller logs and fails closed with "github comment failed".
func classifyGitHubCommentMintError(err error) (source.ActionFireResult, bool) {
	switch {
	case errors.Is(err, ErrGitHubWriteNotPermitted):
		return source.ActionFireResult{
			Status: "refused",
			Error:  "github write not permitted",
		}, true
	case errors.Is(err, ErrGitHubPermissionNotPermitted):
		return source.ActionFireResult{
			Status: "refused",
			Error:  "github permission not permitted",
		}, true
	case errors.Is(err, errGitHubAssociationUnauthorized):
		return source.ActionFireResult{
			Status: "refused",
			Error:  "github association not authorized",
		}, true
	default:
		var mintErr *githubapp.TokenMintError
		if errors.As(err, &mintErr) && mintErr.ErrorCode == githubapp.ErrCodePermissionDenied {
			return source.ActionFireResult{
				Status: "failed",
				Error:  "github comment refused",
			}, true
		}
		return source.ActionFireResult{}, false
	}
}

// classifyGitHubCommentPostError classifies a GitHub comment post failure,
// emits content-free warning logs, and degrades the project's GitHub App
// status on ErrCommentRefused. If project is nil on refusal, it is loaded from
// s.store using projectID.
func (s *Server) classifyGitHubCommentPostError(
	ctx context.Context,
	project *store.Project,
	projectID, fireID, repoFullName string,
	number int,
	err error,
) source.ActionFireResult {
	var commentErr *githubapp.CommentAPIError
	upstream := ""
	if errors.As(err, &commentErr) {
		upstream = commentErr.UpstreamDetail()
	}
	switch {
	case errors.Is(err, githubapp.ErrCommentRefused):
		slog.WarnContext(ctx, "github.comment refused by GitHub",
			"project_id", projectID,
			"fire_id", fireID,
			"repo", repoFullName,
			"number", number,
			"error", err,
			"upstream", upstreamText(upstream))
		if project == nil && s.store != nil && projectID != "" {
			if p, pErr := s.store.GetProject(ctx, projectID); pErr == nil {
				project = p
			}
		}
		if project != nil {
			s.updateProjectGitHubAppStatus(ctx, project, store.GitHubAppStateDegraded,
				githubapp.ErrCodePermissionDenied, githubAppStatusMessage(githubapp.ErrCodePermissionDenied))
		}
		return source.ActionFireResult{
			Status: "failed",
			Error:  "github comment refused",
		}
	case errors.Is(err, githubapp.ErrRateLimited):
		slog.WarnContext(ctx, "github.comment rate limited by GitHub",
			"project_id", projectID,
			"fire_id", fireID,
			"repo", repoFullName,
			"number", number,
			"error", err)
		return source.ActionFireResult{
			Status: "failed",
			Error:  "github rate limited",
		}
	default:
		slog.WarnContext(ctx, "github.comment post failed",
			"project_id", projectID,
			"fire_id", fireID,
			"repo", repoFullName,
			"number", number,
			"error", err,
			"upstream", upstreamText(upstream))
		return source.ActionFireResult{
			Status: "failed",
			Error:  "github comment failed",
		}
	}
}

// GitHubSourceCommentAction returns GitHub's source.ProviderAction for
// github.comment, backed by Server's idempotent comment poster and error
// classification/project-status hooks.
func (s *Server) GitHubSourceCommentAction() source.ProviderAction {
	return &triggithub.CommentAction{
		Poster: githubSourceCommentPoster{srv: s},
		ClassifyMintError: func(_ context.Context, _ source.ActionFireRequest, err error) (source.ActionFireResult, bool) {
			return classifyGitHubCommentMintError(err)
		},
		ClassifyPostError: func(ctx context.Context, req source.ActionFireRequest, target triggithub.CommentTarget, err error) (source.ActionFireResult, bool) {
			return s.classifyGitHubCommentPostError(ctx, nil, req.Target.ProjectID, req.FireID, target.RepoFullName, target.Number, err), true
		},
	}
}
