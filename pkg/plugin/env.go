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

package plugin

import (
	"log/slog"
	"os"
)

// basePluginEnvKeys is the minimal set of Hub process environment variables
// forwarded to every hub-managed plugin subprocess when set in the Hub's
// environment:
//   - PATH: binary lookup for os/exec and standard process conventions
//   - HOME: os.UserHomeDir() (used by plugins for ~/.scion state/config paths)
//   - TMPDIR: os.TempDir() (used by go-plugin sockets, SQLite temp files, attachments)
//   - TZ: Go time.Local timezone resolution
//   - LANG, LC_ALL, LC_CTYPE: POSIX locale / UTF-8 encoding
//   - SSL_CERT_FILE, SSL_CERT_DIR: Go crypto/x509 custom root CA bundle overrides
//
// Credentials, tokens, Hub configuration, and proxy variables (HTTP_PROXY /
// HTTPS_PROXY may embed credentials) are deliberately excluded; operators who
// need additional variables must opt them in by name via env_allowlist.
var basePluginEnvKeys = []string{
	"PATH",
	"HOME",
	"TMPDIR",
	"TZ",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"SSL_CERT_FILE",
	"SSL_CERT_DIR",
}

// IsValidPluginEnvName reports whether name is a valid POSIX environment
// variable name (^[A-Za-z_][A-Za-z0-9_]*$).
func IsValidPluginEnvName(name string) bool {
	if len(name) == 0 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
		} else if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// buildPluginEnv constructs the explicit environment for a hub-managed plugin
// subprocess from basePluginEnvKeys plus any valid names in allowlist that are
// currently set in lookupEnv.
//
// Malformed names in allowlist are ignored and logged without printing the
// malformed entry itself (preventing accidental secret disclosure if an
// operator mistakenly writes KEY=VALUE in env_allowlist). Variable values are
// never logged.
func buildPluginEnv(pluginName string, allowlist []string, lookupEnv func(string) (string, bool), logger *slog.Logger) []string {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	env := make([]string, 0, len(basePluginEnvKeys)+len(allowlist))
	seen := make(map[string]struct{}, len(basePluginEnvKeys)+len(allowlist))

	add := func(key string) {
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		if val, ok := lookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}

	for _, key := range basePluginEnvKeys {
		add(key)
	}
	for i, key := range allowlist {
		if !IsValidPluginEnvName(key) {
			if logger != nil {
				logger.Warn("Ignoring invalid plugin env_allowlist entry",
					"plugin", pluginName,
					"index", i,
				)
			}
			continue
		}
		add(key)
	}

	return env
}
