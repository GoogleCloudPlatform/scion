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
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// heartbeatOnlyCapabilities are the capabilities a heartbeat adds to the
// static set that the hub does not store. TemplateTiers is not one: the
// heartbeat adds it to the static set (pinned in pkg/runtimebroker,
// TestHeartbeatCapabilities_StaticSetPlusTemplateTiers), and the hub stores
// it from the heartbeat (store.BrokerCapabilities.TemplateTiers,
// ptone/scion#4222). Registration leaves it false, the static set's value.
var heartbeatOnlyCapabilities = map[string]bool{}

// TestCapabilities_RegistrationMatchesHeartbeat: what a broker registers
// (the embedded registrations' stored capabilities and the capability names
// a remote registration sends) agrees with the static set the heartbeat
// builds on, for every stored capability. The capabilities the heartbeat
// adds to that set (TemplateTiers, and StartsInFlight when it reports starts
// in flight) are registered false and become true at the first heartbeat.
// Heartbeat-only capabilities are absent from the static set, the
// registration names and the stored capabilities.
// ephemeralCapableRuntime is a runtime that implements
// runtime.EphemeralPersistenceRuntime.
type ephemeralCapableRuntime struct{ *runtime.DockerRuntime }

func (ephemeralCapableRuntime) SupportsEphemeralPersistence() bool { return true }

func TestCapabilities_RegistrationMatchesHeartbeat(t *testing.T) {
	for name, rt := range map[string]runtime.Runtime{
		"docker": runtime.NewDockerRuntime(),
		"nil":    nil,
		// A runtime with ephemeral persistence, so the field is checked
		// with a true value (ptone/scion#7780).
		"ephemeral-capable": ephemeralCapableRuntime{runtime.NewDockerRuntime()},
	} {
		t.Run(name, func(t *testing.T) {
			// The node image registry is registered as the heartbeat
			// reports it (ptone/scion#3916).
			t.Setenv("SCION_IMAGE_REGISTRY", "node.example/scion")
			heartbeat := runtimebroker.StaticCapabilities(rt, "node.example/scion")
			registered := flatInstanceCapabilities(rt)
			names := runtimebroker.StaticCapabilityNames(rt)

			hv := reflect.ValueOf(*heartbeat)
			rv := reflect.ValueOf(*registered)
			for i := 0; i < hv.NumField(); i++ {
				f := hv.Type().Field(i)
				stored := rv.FieldByName(f.Name)
				if heartbeatOnlyCapabilities[f.Name] {
					tag := strings.Split(f.Tag.Get("json"), ",")[0]
					assert.False(t, hv.Field(i).Bool(), "the static set (registered) carries the heartbeat-only %s", f.Name)
					assert.False(t, slices.Contains(names, tag), "registration names carry the heartbeat-only %s", tag)
					assert.False(t, stored.IsValid(), "store.BrokerCapabilities has the heartbeat-only %s; update heartbeatOnlyCapabilities", f.Name)
					continue
				}
				require.True(t, stored.IsValid(), "store.BrokerCapabilities has no %s", f.Name)
				if f.Type.Kind() == reflect.Slice {
					// A list capability, registered as one prefixed name per item.
					assert.Equal(t, hv.Field(i).Interface(), stored.Interface(), "embedded registration and heartbeat disagree on %s", f.Name)
					var prefix string
					switch f.Name {
					case "ReprovisionResetHomeRuntimes":
						prefix = runtimebroker.ReprovisionResetHomeCapabilityPrefix
					case "RestartingRuntimes":
						prefix = runtimebroker.RestartingRuntimeCapabilityPrefix
					case "SCMSkillProviders":
						prefix = runtimebroker.SCMSkillProviderCapabilityPrefix
					case "SupportedWorkloads":
						prefix = runtimebroker.SupportedWorkloadCapabilityPrefix
					case "EnabledWorkloads":
						prefix = runtimebroker.EnabledWorkloadCapabilityPrefix
					default:
						t.Fatalf("unhandled slice capability %s: add its registration prefix to this switch", f.Name)
					}
					for _, item := range hv.Field(i).Interface().([]string) {
						assert.Contains(t, names, prefix+item, "registration names lack %s%s", prefix, item)
					}
					continue
				}
				if f.Type.Kind() == reflect.String {
					// A node configuration value, not a capability name.
					assert.Equal(t, hv.Field(i).String(), stored.String(), "embedded registration and heartbeat disagree on %s", f.Name)
					continue
				}
				assert.Equal(t, hv.Field(i).Bool(), stored.Bool(), "embedded registration and heartbeat disagree on %s", f.Name)
				if f.Name == "StartsInFlight" {
					continue // reported with the heartbeat's starts-in-flight list, not a static capability
				}
				tag := strings.Split(f.Tag.Get("json"), ",")[0]
				assert.Equal(t, hv.Field(i).Bool(), slices.Contains(names, tag), "registration names and heartbeat disagree on %s", tag)
			}
			assert.Equal(t, name == "ephemeral-capable", registered.EphemeralPersistence, "ephemeralPersistence registered")
			assert.Equal(t, reflect.TypeOf(hubclient.BrokerCapabilities{}).NumField()-len(heartbeatOnlyCapabilities), rv.NumField(), "every capability but the heartbeat-only ones has a stored counterpart")
		})
	}
}

func TestCapabilities_ExplicitEmptyWorkloadsWireAndRegistration(t *testing.T) {
	// 1. Wire-level JSON round-trip across hubclient, runtimebroker, and store
	// preserves explicit empty EnabledWorkloads: []string{} (never falls back to
	// legacy default ["agents"]), while nil still defaults to ["agents"].
	hcEmpty := hubclient.BrokerCapabilities{
		SupportedWorkloads: []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{},
	}
	rawHC, err := json.Marshal(hcEmpty)
	require.NoError(t, err)
	assert.Contains(t, string(rawHC), `"enabledWorkloads":[]`)

	var rtDecoded runtimebroker.BrokerCapabilities
	require.NoError(t, json.Unmarshal(rawHC, &rtDecoded))
	require.NotNil(t, rtDecoded.EnabledWorkloads)
	assert.Empty(t, rtDecoded.EnabledWorkloads)

	rawRT, err := json.Marshal(rtDecoded)
	require.NoError(t, err)
	var stDecoded store.BrokerCapabilities
	require.NoError(t, json.Unmarshal(rawRT, &stDecoded))
	require.NotNil(t, stDecoded.EnabledWorkloads)
	assert.Empty(t, stDecoded.EnabledWorkloads)
	assert.False(t, stDecoded.WorkloadEligible(store.BrokerWorkloadAgents), "explicit empty EnabledWorkloads must make agents ineligible")
	assert.False(t, stDecoded.WorkloadEligible(store.BrokerWorkloadDesktops), "explicit empty EnabledWorkloads must make desktops ineligible")

	// Embedded storeBrokerCapabilities copy must also preserve explicit empty slice.
	stCopied := storeBrokerCapabilities(&hcEmpty)
	require.NotNil(t, stCopied.EnabledWorkloads)
	assert.False(t, stCopied.WorkloadEligible(store.BrokerWorkloadAgents))
	assert.False(t, stCopied.WorkloadEligible(store.BrokerWorkloadDesktops))

	// Legacy nil JSON round-trip still defaults to ["agents"] only.
	var legacyDecoded store.BrokerCapabilities
	require.NoError(t, json.Unmarshal([]byte(`{"webPty":true}`), &legacyDecoded))
	assert.Nil(t, legacyDecoded.EnabledWorkloads)
	assert.True(t, legacyDecoded.WorkloadEligible(store.BrokerWorkloadAgents))
	assert.False(t, legacyDecoded.WorkloadEligible(store.BrokerWorkloadDesktops))

	// 2. Registration capability-names round-trip preserves explicit empty sets
	// via workloads_declared marker so neither agents nor desktops is eligible.
	emptyNames := runtimebroker.WorkloadCapabilityNames(
		[]string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
		[]string{},
	)
	assert.Contains(t, emptyNames, runtimebroker.WorkloadsDeclaredCapabilityName)
	parsedEmpty := hub.CapabilitiesFromStrings(emptyNames)
	require.NotNil(t, parsedEmpty.EnabledWorkloads)
	assert.Empty(t, parsedEmpty.EnabledWorkloads)
	assert.False(t, parsedEmpty.WorkloadEligible(store.BrokerWorkloadAgents))
	assert.False(t, parsedEmpty.WorkloadEligible(store.BrokerWorkloadDesktops))

	// Legacy registration names without workloads_declared default to agent-only.
	parsedLegacy := hub.CapabilitiesFromStrings([]string{"webPty", "sync"})
	assert.Nil(t, parsedLegacy.EnabledWorkloads)
	assert.True(t, parsedLegacy.WorkloadEligible(store.BrokerWorkloadAgents))
	assert.False(t, parsedLegacy.WorkloadEligible(store.BrokerWorkloadDesktops))
}
