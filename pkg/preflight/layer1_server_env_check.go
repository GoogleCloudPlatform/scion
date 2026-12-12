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

package preflight

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
)

// Layer1ServerEnvCheckName is the name of the Layer-1 SCION_SERVER_* check.
const Layer1ServerEnvCheckName = "settings.layer1_server_env"

// layer1ServerEnvCheckTimeout bounds the settings.layer1_server_env check.
const layer1ServerEnvCheckTimeout = 10 * time.Second

// brokerAcceptedHubEndpointEnv is accepted on broker-only processes (which
// connect to a remote hub) while rejected on hub-enabled processes where it
// targets Layer-1 server.hub.public_url.
const brokerAcceptedHubEndpointEnv = "SCION_SERVER_HUB_ENDPOINT"

// Layer1ServerEnvCheck returns the settings.layer1_server_env check. It
// inspects the process environment for SCION_SERVER_* variables targeting
// Layer-1 operational settings (which are managed in the settings database and
// refused at hub startup). On hub-enabled processes (the default for
// preflight), each violation is a blocking finding naming the exact
// SCION_SEED_* replacement (or Web UI / Admin API guidance). On non-hub roles
// (broker-only or --role relay), violations are warnings and
// SCION_SERVER_HUB_ENDPOINT is accepted on broker-only processes.
func Layer1ServerEnvCheck() Check {
	return Check{
		Name:    Layer1ServerEnvCheckName,
		Timeout: layer1ServerEnvCheckTimeout,
		Run:     runLayer1ServerEnvCheck,
	}
}

func runLayer1ServerEnvCheck(_ context.Context, env Env) ([]Finding, error) {
	environ := env.Environ
	if environ == nil {
		environ = os.Environ()
	}
	violations := config.Layer1ServerEnv(environ, opsettings.IsLayer1Key, opsettings.IsSeedableKey)
	if len(violations) == 0 {
		return nil, nil
	}

	nonHub := env.HubDisabled || env.Role == "relay"
	if nonHub && env.Role != "relay" {
		filtered := violations[:0]
		for _, v := range violations {
			if strings.EqualFold(v.Name, brokerAcceptedHubEndpointEnv) {
				continue
			}
			filtered = append(filtered, v)
		}
		violations = filtered
		if len(violations) == 0 {
			return nil, nil
		}
	}

	findings := make([]Finding, 0, len(violations))
	for _, v := range violations {
		var remediation string
		if v.SeedName != "" {
			remediation = fmt.Sprintf("rename %s to %s (initial value only)", v.Name, v.SeedName)
			if v.Hint != "" {
				remediation += "; " + v.Hint
			}
		} else {
			remediation = "no seed equivalent; set it in the Web UI or Admin API"
			if v.Hint != "" {
				remediation += " (" + v.Hint + ")"
			}
		}
		if nonHub {
			findings = append(findings, Finding{
				Code:        Layer1ServerEnvCheckName + ".ignored",
				Severity:    SeverityWarn,
				Message:     fmt.Sprintf("%s targets Hub operational (Layer-1) setting %s and is ignored on this non-hub process", v.Name, v.Path),
				Remediation: remediation,
				Subjects:    []string{v.Name},
			})
			continue
		}
		findings = append(findings, Finding{
			Code:          Layer1ServerEnvCheckName + ".rejected",
			Severity:      SeverityBlock,
			Message:       fmt.Sprintf("%s sets Hub operational (Layer-1) setting %s, which cannot be set with SCION_SERVER_* on a hub process", v.Name, v.Path),
			Remediation:   remediation,
			Subjects:      []string{v.Name},
			BlocksStartup: true,
		})
	}
	return findings, nil
}
