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

package commands

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/initenv"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/procreap"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/suppgroups"
)

const (
	// DefaultGitUserName is the neutral fallback git user.name written to
	// <agentHome>/.gitconfig when no override or existing value is present.
	DefaultGitUserName = "Scion Agent"
	// DefaultGitUserEmail is the neutral fallback git user.email written to
	// <agentHome>/.gitconfig when no override or existing value is present.
	DefaultGitUserEmail = "agent@scion.dev"
)

var errGitIdentityPrivilegeDropRequired = errors.New(
	"configureGitIdentity: privilege drop required but uid/gid were not both set; refusing to run git as root")

// configureGitIdentity is a convenience wrapper around
// configureGitIdentityWithPolicy using the default initenv policy.
func configureGitIdentity(agentHome string, uid, gid int, requirePrivilegeDrop bool) error {
	return configureGitIdentityWithPolicy(agentHome, uid, gid, requirePrivilegeDrop, initenv.Policy{})
}

// configureGitIdentityWithPolicy ensures fallback user.name and user.email in
// <agentHome>/.gitconfig without clobbering existing config or explicit
// GIT_AUTHOR_* / GIT_COMMITTER_* environment variables.
func configureGitIdentityWithPolicy(agentHome string, uid, gid int, requirePrivilegeDrop bool, policy initenv.Policy) error {
	skipName := os.Getenv("GIT_AUTHOR_NAME") != "" || os.Getenv("GIT_COMMITTER_NAME") != ""
	skipEmail := os.Getenv("GIT_AUTHOR_EMAIL") != "" || os.Getenv("GIT_COMMITTER_EMAIL") != ""
	if skipName && skipEmail {
		return nil
	}

	gitconfigPath := filepath.Join(agentHome, ".gitconfig")
	fi, statErr := os.Stat(gitconfigPath)
	if statErr == nil && !fi.Mode().IsRegular() {
		log.Warn("Refusing existing %s: not a regular file (mode %v); leaving it untouched and skipping git identity configuration.", gitconfigPath, fi.Mode())
		return nil
	}
	gitconfigExists := statErr == nil

	var configureCmd func(cmd *exec.Cmd)
	switch {
	case suppgroups.ShouldDropPrivileges(uid, gid):
		configureCmd = func(cmd *exec.Cmd) { configureGitCommandWithPolicy(cmd, uid, gid, agentHome, policy) }
	case requirePrivilegeDrop:
		return errGitIdentityPrivilegeDropRequired
	default:
		configureCmd = func(cmd *exec.Cmd) { cmd.Env = policy.StartupChildEnv("/root") }
	}

	fields := []struct {
		key        string
		defaultVal string
		skipByEnv  bool
	}{
		{"user.name", DefaultGitUserName, skipName},
		{"user.email", DefaultGitUserEmail, skipEmail},
	}

	for _, f := range fields {
		if f.skipByEnv {
			continue
		}
		if gitconfigExists {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			getCmd, rerr := newInitGitCommandContext(ctx, "config", "--file", gitconfigPath, "--get", f.key)
			if rerr != nil {
				cancel()
				log.Error("Failed to resolve a trusted git binary for git identity check (%s): %v", f.key, rerr)
				continue
			}
			configureCmd(getCmd)
			out, cerr := procreap.CombinedOutputManaged(getCmd)
			cancel()
			if cerr == nil && strings.TrimSpace(string(out)) != "" {
				continue
			}
			if cerr != nil {
				var exitErr *exec.ExitError
				if !errors.As(cerr, &exitErr) || exitErr.ExitCode() != 1 {
					log.Error("Failed to read %s from %s: %s %v", f.key, gitconfigPath, string(out), cerr)
					continue
				}
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		setCmd, rerr := newInitGitCommandContext(ctx, "config", "--file", gitconfigPath, f.key, f.defaultVal)
		if rerr != nil {
			cancel()
			log.Error("Failed to resolve a trusted git binary for git identity (%s): %v", f.key, rerr)
			continue
		}
		configureCmd(setCmd)
		if out, cerr := procreap.CombinedOutputManaged(setCmd); cerr != nil {
			cancel()
			log.Error("Failed to set %s in %s: %s %v", f.key, gitconfigPath, string(out), cerr)
			continue
		}
		cancel()
	}

	return nil
}
