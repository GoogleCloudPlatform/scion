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

package cmd

import (
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/cliupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

// resolveUpdateHubSource resolves the target Hub endpoint and authenticated
// HTTP client when cli.update.source == "hub".
//
// Target Hub precedence (design.md §3.1):
//  1. --hub-endpoint / --hub-profile (or root --hub)
//  2. cli.update.hub (nickname in ~/.scion/context.yaml)
//  3. ~/.scion/context.yaml current_hub
//  4. Global ~/.scion/settings.yaml hub.endpoint
//
// Fails closed with an actionable error if no Hub is configured — never falls
// back to github.
func resolveUpdateHubSource(cfg *cliupdate.EffectiveConfig, hubEndpointFlag string) (cliupdate.UpdateSource, error) {
	const overrideHint = "no silent fallback to github; run 'scion update --source github' to update from GitHub explicitly"

	// 1a. Explicit --hub-endpoint flag on `scion update` / `scion version`.
	flagTarget := strings.TrimSpace(hubEndpointFlag)
	if flagTarget == "" && !hubProfileSelected() {
		// Also honor root persistent --hub flag when no profile is selected.
		flagTarget = strings.TrimSpace(hubEndpoint)
	}

	if flagTarget != "" {
		endpoint, err := resolveHubTargetOrNickname(flagTarget)
		if err != nil {
			return nil, fmt.Errorf("update source: hub: %w (%s)", err, overrideHint)
		}
		return buildHubUpdateSource(endpoint)
	}

	// 1b. --hub-profile / SCION_HUB_PROFILE.
	if hubProfileSelected() {
		c, err := openHubProfileClient()
		if err != nil {
			return nil, fmt.Errorf("update source: hub: open hub profile client: %w (%s)", err, overrideHint)
		}
		endpoint := hubclient.BaseURL(c)
		httpClient := hubclient.AuthenticatedHTTPClient(c)
		if endpoint == "" || httpClient == nil {
			return nil, fmt.Errorf("update source: hub: hub profile client has no usable endpoint or HTTP transport (%s)", overrideHint)
		}
		return &cliupdate.HubSource{
			BaseURL:    endpoint,
			HTTPClient: httpClient,
		}, nil
	}

	// 2. cli.update.hub (nickname in ~/.scion/context.yaml).
	cliCtx, ctxErr := config.LoadCLIContext()
	if cfg != nil && strings.TrimSpace(cfg.Hub) != "" {
		nickname := strings.TrimSpace(cfg.Hub)
		if ctxErr != nil {
			return nil, fmt.Errorf("update source: hub: load ~/.scion/context.yaml for cli.update.hub %q: %w (%s)", nickname, ctxErr, overrideHint)
		}
		if cliCtx == nil || cliCtx.Hubs == nil || cliCtx.Hubs[nickname] == nil || strings.TrimSpace(cliCtx.Hubs[nickname].Endpoint) == "" {
			return nil, fmt.Errorf("update source: hub: cli.update.hub nickname %q not found in ~/.scion/context.yaml (%s)", cliupdate.StripControlChars(nickname), overrideHint)
		}
		return buildHubUpdateSource(strings.TrimSpace(cliCtx.Hubs[nickname].Endpoint))
	}

	// 3. ~/.scion/context.yaml current_hub.
	if ctxErr == nil && cliCtx != nil {
		if entry := cliCtx.CurrentHubEntry(); entry != nil && strings.TrimSpace(entry.Endpoint) != "" {
			return buildHubUpdateSource(strings.TrimSpace(entry.Endpoint))
		}
	}

	// 4. Environment variable fallback (SCION_HUB_ENDPOINT / SCION_HUB_URL).
	if envEP, _ := envHubEndpoint(); strings.TrimSpace(envEP) != "" {
		return buildHubUpdateSource(strings.TrimSpace(envEP))
	}

	return nil, fmt.Errorf("update source: hub: no Hub endpoint is configured (pass --hub-endpoint, set cli.update.hub, run 'scion hub auth login', or pass --source github; %s)", overrideHint)
}

func resolveHubTargetOrNickname(raw string) (string, error) {
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
		return raw, nil
	}
	cliCtx, err := config.LoadCLIContext()
	if err != nil {
		return "", fmt.Errorf("load ~/.scion/context.yaml for hub %q: %w", raw, err)
	}
	if cliCtx != nil && cliCtx.Hubs != nil {
		if entry := cliCtx.Hubs[raw]; entry != nil && strings.TrimSpace(entry.Endpoint) != "" {
			return strings.TrimSpace(entry.Endpoint), nil
		}
	}
	// If it wasn't a known nickname, let HubSource validate it as a URL (so
	// malformed/non-https URLs produce a clear validation error).
	return raw, nil
}

func buildHubUpdateSource(endpoint string) (cliupdate.UpdateSource, error) {
	if err := config.ValidateCLIUpdateRemoteURL(endpoint, true); err != nil {
		return nil, fmt.Errorf("update source: hub: invalid Hub endpoint %s: %w (no silent fallback to github; run 'scion update --source github' to update from GitHub explicitly)", cliupdate.RedactURL(endpoint), err)
	}
	globalSettings, _ := config.LoadSettings("global")
	c, err := hubClientForEndpoint(globalSettings, endpoint)
	if err != nil {
		return nil, fmt.Errorf("update source: hub: configure Hub client for %s: %w (no silent fallback to github; run 'scion update --source github' to update from GitHub explicitly)", cliupdate.RedactURL(endpoint), err)
	}
	httpClient := hubclient.AuthenticatedHTTPClient(c)
	if httpClient == nil {
		return nil, fmt.Errorf("update source: hub: unable to obtain authenticated HTTP client for %s", cliupdate.RedactURL(endpoint))
	}
	return &cliupdate.HubSource{
		BaseURL:    endpoint,
		HTTPClient: httpClient,
	}, nil
}
