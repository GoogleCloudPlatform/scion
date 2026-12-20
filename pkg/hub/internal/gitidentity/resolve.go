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

// Package gitidentity resolves structured git commit attribution modes
// ("default", "custom", "delegator") into standard GIT_AUTHOR_* and
// GIT_COMMITTER_* environment variables for Hub agent dispatch.
package gitidentity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	EnvGitAuthorName     = "GIT_AUTHOR_NAME"
	EnvGitAuthorEmail    = "GIT_AUTHOR_EMAIL"
	EnvGitCommitterName  = "GIT_COMMITTER_NAME"
	EnvGitCommitterEmail = "GIT_COMMITTER_EMAIL"
)

// UserLookup is the minimal store interface needed to resolve delegator users.
type UserLookup interface {
	GetUser(ctx context.Context, id string) (*store.User, error)
}

// Input holds the inputs for resolving an agent's structured git identity.
type Input struct {
	Agent         *store.Agent
	ProjectConfig *api.GitIdentityConfig
	Users         UserLookup
	Logger        *slog.Logger
}

// Resolve computes GIT_AUTHOR_* and GIT_COMMITTER_* environment overrides for
// an agent launch according to the precedence order:
//
//	template/inline AppliedConfig.GitIdentity > project GitIdentity > default.
//
// When the effective mode is "default" (or unset), Resolve returns nil, nil so
// container-side .gitconfig or fallback defaults apply.
// When the effective mode is "delegator" and no human delegator can be resolved
// (headless trigger, schedule, deleted user, or missing email), Resolve logs a
// structured warning and falls back to "default" (nil, nil).
// Only transient store errors from UserLookup return a non-nil error.
func Resolve(ctx context.Context, in Input) (map[string]string, error) {
	cfg := effectiveConfig(in.Agent, in.ProjectConfig)
	if cfg == nil {
		return nil, nil
	}

	mode := api.NormalizeGitIdentityMode(cfg.Mode)
	switch mode {
	case api.GitIdentityModeDefault:
		return nil, nil

	case api.GitIdentityModeCustom:
		name := strings.TrimSpace(cfg.Name)
		email := strings.TrimSpace(cfg.Email)
		if name == "" || email == "" {
			warn(in.Logger, ctx, in.Agent, "incomplete_custom_config")
			return nil, nil
		}
		return map[string]string{
			EnvGitAuthorName:     name,
			EnvGitAuthorEmail:    email,
			EnvGitCommitterName:  name,
			EnvGitCommitterEmail: email,
		}, nil

	case api.GitIdentityModeDelegator:
		return resolveDelegator(ctx, in)

	default:
		warn(in.Logger, ctx, in.Agent, "unknown_mode")
		return nil, nil
	}
}

// ApplyToEnv writes overrides into resolvedEnv without overwriting any key
// already present with a non-empty value (preserving explicit env vars at tier 1).
// When classify is non-nil, it is called for each key that is actually written.
func ApplyToEnv(resolvedEnv map[string]string, overrides map[string]string, classify func(key string)) {
	if resolvedEnv == nil || len(overrides) == 0 {
		return
	}
	for k, v := range overrides {
		if v == "" || resolvedEnv[k] != "" {
			continue
		}
		resolvedEnv[k] = v
		if classify != nil {
			classify(k)
		}
	}
}

func effectiveConfig(agent *store.Agent, projectCfg *api.GitIdentityConfig) *api.GitIdentityConfig {
	if agent != nil && agent.AppliedConfig != nil && agent.AppliedConfig.GitIdentity != nil && agent.AppliedConfig.GitIdentity.Mode != "" {
		return agent.AppliedConfig.GitIdentity
	}
	return projectCfg
}

func resolveDelegator(ctx context.Context, in Input) (map[string]string, error) {
	candidateID := delegatorUserID(in.Agent)
	if candidateID == "" || in.Users == nil {
		warn(in.Logger, ctx, in.Agent, "no_human_delegator")
		return nil, nil
	}

	user, err := in.Users.GetUser(ctx, candidateID)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
		warn(in.Logger, ctx, in.Agent, "no_human_delegator")
		return nil, nil
	}
	if err != nil {
		if in.Logger != nil {
			in.Logger.WarnContext(ctx, "failed to look up delegating user for git identity",
				"agent_id", agentID(in.Agent),
				"project_id", projectID(in.Agent),
				"user_id", candidateID,
				"error", err,
			)
		}
		return nil, fmt.Errorf("resolve delegator git identity for user %s: %w", candidateID, err)
	}

	email := strings.TrimSpace(user.Email)
	if user.Kind == store.UserKindFederated && user.FederatedEmail != nil && strings.TrimSpace(*user.FederatedEmail) != "" {
		email = strings.TrimSpace(*user.FederatedEmail)
	}
	if email == "" {
		warn(in.Logger, ctx, in.Agent, "missing_delegator_email")
		return nil, nil
	}

	name := strings.TrimSpace(user.DisplayName)
	if name == "" {
		if local, _, ok := strings.Cut(email, "@"); ok && strings.TrimSpace(local) != "" {
			name = strings.TrimSpace(local)
		} else {
			name = api.DefaultGitUserName
		}
	}

	return map[string]string{
		EnvGitAuthorName:     name,
		EnvGitAuthorEmail:    email,
		EnvGitCommitterName:  api.DefaultGitUserName,
		EnvGitCommitterEmail: api.DefaultGitUserEmail,
	}, nil
}

func delegatorUserID(agent *store.Agent) string {
	if agent == nil {
		return ""
	}
	if len(agent.Ancestry) > 0 && agent.Ancestry[0] != "" {
		return agent.Ancestry[0]
	}
	if agent.CreatedBy != "" {
		return agent.CreatedBy
	}
	return agent.OwnerID
}

func agentID(agent *store.Agent) string {
	if agent == nil {
		return ""
	}
	return agent.ID
}

func projectID(agent *store.Agent) string {
	if agent == nil {
		return ""
	}
	return agent.ProjectID
}

func warn(logger *slog.Logger, ctx context.Context, agent *store.Agent, reason string) {
	if logger == nil {
		return
	}
	logger.WarnContext(ctx, "git identity falling back to default",
		"agent_id", agentID(agent),
		"project_id", projectID(agent),
		"reason", reason,
	)
}
