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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/brokeridentity"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Co-located flat Runtime Broker startup (.design/flat-runtime-brokers-contract.md
// sections 2, 4, 5 and R10). A process with server.broker.instances hosts
// only the flat instance: it never loads legacy Runtime Broker credentials,
// never runs the legacy embedded registration or orphan reassignment, and
// never resolves Runtime Broker Profiles for the instance.

// loadServerRuntimeBrokerInstances strictly loads server.broker.instances and
// refuses startup when the strict result differs from what the lenient server
// config loader produced (that difference means a silent fallback was taken).
func loadServerRuntimeBrokerInstances(cfg *config.GlobalConfig, configPath string) ([]config.V1RuntimeBrokerInstanceConfig, error) {
	instances, err := config.LoadRuntimeBrokerInstances(configPath)
	if err != nil {
		return nil, fmt.Errorf("server.broker.instances: %w", err)
	}
	strict := config.RuntimeBrokerInstancesToGlobal(instances)
	var loaded []config.RuntimeBrokerInstanceConfig
	if cfg != nil {
		loaded = cfg.RuntimeBroker.Instances
	}
	if len(strict) == 0 && len(loaded) == 0 {
		return nil, nil
	}
	if !reflect.DeepEqual(strict, loaded) {
		return nil, errors.New("server.broker.instances: the strictly loaded instances differ from the server configuration; check settings.yaml for a server section that failed to load")
	}
	return instances, nil
}

// probeDockerExecutionScope probes the Docker execution scope through the
// same CLI command the DockerRuntime uses, so the active docker context,
// DOCKER_CONTEXT and DOCKER_HOST are honoured exactly as the runtime honours
// them. The daemon ID is the identity; the endpoint is informational.
func probeDockerExecutionScope(ctx context.Context, command string) (brokeridentity.ExecutionScope, error) {
	if command == "" {
		command = "docker"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, command, "info", "--format", "{{.ID}}").Output()
	daemonID := strings.TrimSpace(string(out))
	if err != nil || daemonID == "" {
		return brokeridentity.ExecutionScope{}, fmt.Errorf("%w: %s info returned no daemon ID: %v", brokeridentity.ErrExecutionScopeUnidentified, command, err)
	}
	endpoint := ""
	if epOut, epErr := exec.CommandContext(probeCtx, command, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output(); epErr == nil {
		endpoint = brokeridentity.NormalizeDockerEndpoint(strings.TrimSpace(string(epOut)))
	}
	return brokeridentity.ExecutionScope{
		Type:   brokeridentity.TargetTypeDocker,
		Docker: &brokeridentity.DockerScope{DaemonID: daemonID, Endpoint: endpoint},
	}, nil
}

// legacyRuntimeBrokerIDs lists every legacy Runtime Broker identity source
// visible to this process, read-only, so a flat identity can never collide
// with one. Credential files are read here only for their broker IDs; a flat
// process never hosts them.
func legacyRuntimeBrokerIDs(cfg *config.GlobalConfig, settings *config.Settings, vsBroker *config.V1BrokerConfig, globalDir string) []string {
	var ids []string
	add := func(id string) {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if vsBroker != nil {
		add(vsBroker.BrokerID)
	}
	if settings != nil && settings.Hub != nil {
		add(settings.Hub.BrokerID)
	}
	if cfg != nil {
		add(cfg.RuntimeBroker.BrokerID)
	}
	if globalDir != "" {
		if creds, err := brokercredentials.NewStore(filepath.Join(globalDir, "broker-credentials.json")).Load(); err == nil && creds != nil {
			add(creds.BrokerID)
		}
		if list, err := brokercredentials.NewMultiStore(filepath.Join(globalDir, "hub-credentials")).List(); err == nil {
			for _, c := range list {
				add(c.BrokerID)
			}
		}
	}
	return ids
}

// warnUnhostedFlatIdentities is the startup safety net for a process with no
// instance configured: it warns, naming the flat Runtime Broker IDs whose
// identities exist on disk but are not hosted. It does not refuse, so a
// deliberate rollback to legacy hosting stays possible.
func warnUnhostedFlatIdentities(globalDir string) {
	if globalDir == "" {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(globalDir, brokeridentity.RuntimeBrokersDirName, "*", brokeridentity.IdentityFileName))
	var unhosted []string
	for _, m := range matches {
		key := filepath.Base(filepath.Dir(m))
		var id brokeridentity.Identity
		data, err := os.ReadFile(m)
		if err == nil {
			err = json.Unmarshal(data, &id)
		}
		if err != nil || id.RuntimeBrokerID == "" {
			unhosted = append(unhosted, key+" (unreadable identity)")
			continue
		}
		unhosted = append(unhosted, fmt.Sprintf("%s (Runtime Broker %s)", key, id.RuntimeBrokerID))
	}
	if len(unhosted) > 0 {
		slog.Warn("Flat Runtime Broker identities exist but server.broker.instances is not configured; they are NOT hosted by this process and their agents cannot start until the instance is configured again",
			"instances", unhosted)
	}
}

// flatInstanceCapabilities are the embedded flat instance's capabilities on
// its runtime: the same static set its heartbeat reports
// (runtimebroker.StaticCapabilities), so registration and heartbeat never
// disagree.
func flatInstanceCapabilities(rt runtime.Runtime) *store.BrokerCapabilities {
	return storeBrokerCapabilities(runtimebroker.StaticCapabilities(rt, config.ImageRegistryFromEnv()))
}

// flatInstanceCapabilitiesForInstance overlays a flat instance's configured
// SupportedWorkloads and EnabledWorkloads onto flatInstanceCapabilities while
// preserving agent-only defaults when unspecified and explicit empty slices
// when configured.
func flatInstanceCapabilitiesForInstance(rt runtime.Runtime, inst config.V1RuntimeBrokerInstanceConfig) *store.BrokerCapabilities {
	caps := flatInstanceCapabilities(rt)
	if caps == nil {
		return nil
	}
	if inst.SupportedWorkloads != nil {
		caps.SupportedWorkloads = cloneStringSlicePreserveEmpty(inst.SupportedWorkloads)
	}
	if inst.EnabledWorkloads != nil {
		caps.EnabledWorkloads = cloneStringSlicePreserveEmpty(inst.EnabledWorkloads)
	}
	return caps
}

// storeBrokerCapabilities converts the broker's reported capabilities to
// the stored form, field for field.
func storeBrokerCapabilities(c *hubclient.BrokerCapabilities) *store.BrokerCapabilities {
	if c == nil {
		return nil
	}
	return &store.BrokerCapabilities{
		WebPTY:                       c.WebPTY,
		Sync:                         c.Sync,
		Attach:                       c.Attach,
		Reprovision:                  c.Reprovision,
		AsyncLaunch:                  c.AsyncLaunch,
		AsyncStart:                   c.AsyncStart,
		EmptyPerAgentWorkspace:       c.EmptyPerAgentWorkspace,
		EphemeralPersistence:         c.EphemeralPersistence,
		AgentMove:                    c.AgentMove,
		AgentMoveRecreate:            c.AgentMoveRecreate,
		AgentMoveBundle:              c.AgentMoveBundle,
		ReprovisionEmptyPerAgent:     c.ReprovisionEmptyPerAgent,
		ReprovisionResetHomeRuntimes: append([]string(nil), c.ReprovisionResetHomeRuntimes...),
		RestartingRuntimes:           append([]string(nil), c.RestartingRuntimes...),
		ChangedFields:                c.ChangedFields,
		ClearedFields:                c.ClearedFields,
		UnlimitedCountLimits:         c.UnlimitedCountLimits,
		LimitCeilings:                c.LimitCeilings,
		ClearedResourceSubfields:     c.ClearedResourceSubfields,
		StartsInFlight:               c.StartsInFlight,
		AttachmentDelivery:           c.AttachmentDelivery,
		HomeFiles:                    c.HomeFiles,
		GitHubTokenInstallationOnly:  c.GitHubTokenInstallationOnly,
		HubGHCredentialRef:           c.HubGHCredentialRef,
		AppSnapshots:                 c.AppSnapshots,
		ArtifactAppReferenceV1:       c.ArtifactAppReferenceV1,
		GitSSHKey:                    c.GitSSHKey,
		SCMSkillProviders:            append([]string(nil), c.SCMSkillProviders...),
		CaptureHold:                  c.CaptureHold,
		StartEnvGather:               c.StartEnvGather,
		WITargetsV1:                  c.WITargetsV1,
		NodeImageRegistry:            c.NodeImageRegistry,
		ResourceCeiling:              c.ResourceCeiling,
		SupportedWorkloads:           cloneStringSlicePreserveEmpty(c.SupportedWorkloads),
		EnabledWorkloads:             cloneStringSlicePreserveEmpty(c.EnabledWorkloads),
	}
}

func cloneStringSlicePreserveEmpty(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}
