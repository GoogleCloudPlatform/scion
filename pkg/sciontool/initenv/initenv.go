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

// Package initenv loads and normalizes container startup environment policy
// for sciontool init before hooks or startup child processes run.
package initenv

import (
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
)

// proxyEnvVarNames lists the HTTP/HTTPS/NO/ALL proxy environment variable names
// (upper- and lower-case forms) propagated into startup child environments when
// not withheld.
var proxyEnvVarNames = []string{
	"HTTP_PROXY",
	"http_proxy",
	"HTTPS_PROXY",
	"https_proxy",
	"NO_PROXY",
	"no_proxy",
	"ALL_PROXY",
	"all_proxy",
}

// Policy holds the startup environment filtering configuration loaded by
// sciontool init.
type Policy struct {
	// Mode is the active hook environment filtering mode (currently always
	// envpolicy.HookEnvModeDenylist).
	Mode string

	// Withheld is the effective set of environment variable names withheld
	// from lifecycle hooks (static denylist union per-start marker keys).
	Withheld envpolicy.Set

	// StagedGitToken holds a GITHUB_TOKEN supplied via out-of-band staged
	// environment secrets (SCION_STAGED_ENV_DIR) when PID 1's own environment
	// does not carry GITHUB_TOKEN. StartupChildEnv never exports it
	// automatically; only authenticating git clone commands consume it
	// explicitly so the token never enters PID 1's environment or hooks.
	StagedGitToken string
}

// Load reads and unsets the runtime-provided withheld-key marker from the
// process environment, returning the effective Policy. When the marker is
// absent or empty, only the static denylist applies. Unknown SCION_HOOK_*
// variables are ignored.
func Load() Policy {
	raw := os.Getenv(envpolicy.HookWithheldEnvVar)
	_ = os.Unsetenv(envpolicy.HookWithheldEnvVar)

	received := envpolicy.ParseWithheldMarker(raw)
	return Policy{
		Mode:     envpolicy.HookEnvModeDenylist,
		Withheld: envpolicy.NewSet(received...),
	}
}

// StartupChildEnv builds a from-scratch environment for sciontool init startup
// child processes (such as git during workspace clone and credential setup).
// It never starts from os.Environ().
//
// The returned environment contains:
//   - PATH set to rootexec.SearchPath;
//   - HOME set to home (or "/root" when home is empty);
//   - LANG=C.UTF-8;
//   - GIT_TERMINAL_PROMPT=0;
//   - non-empty trust-bundle variables (substrateenv.TrustBundleVarNames) not in p.Withheld;
//   - non-empty proxy variables (HTTP(S)_PROXY, NO_PROXY, ALL_PROXY and lowercase forms) not in p.Withheld;
//   - caller-supplied extra "KEY=VALUE" pairs appended verbatim.
func (p Policy) StartupChildEnv(home string, extra ...string) []string {
	return p.startupChildEnvFrom(os.Getenv, home, extra...)
}

func (p Policy) startupChildEnvFrom(getenv func(string) string, home string, extra ...string) []string {
	if home == "" {
		home = "/root"
	}
	pairs := make([]string, 0, 3+len(substrateenv.TrustBundleVarNames)+len(proxyEnvVarNames)+len(extra))
	pairs = append(pairs,
		"HOME="+home,
		"LANG=C.UTF-8",
		"GIT_TERMINAL_PROMPT=0",
	)
	for _, name := range substrateenv.TrustBundleVarNames {
		if p.Withheld.Withholds(name) {
			continue
		}
		if v := getenv(name); v != "" {
			pairs = append(pairs, name+"="+v)
		}
	}
	for _, name := range proxyEnvVarNames {
		if p.Withheld.Withholds(name) {
			continue
		}
		if v := getenv(name); v != "" {
			pairs = append(pairs, name+"="+v)
		}
	}
	pairs = append(pairs, extra...)
	return rootexec.Env(pairs...)
}
