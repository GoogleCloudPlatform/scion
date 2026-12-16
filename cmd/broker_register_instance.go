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
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerhost"
	"github.com/GoogleCloudPlatform/scion/pkg/brokeridentity"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerownership"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerregistration"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// brokerRegisterInstance is the --instance flag of 'scion broker register':
// the key of a configured flat Runtime Broker instance to register.
var brokerRegisterInstance string

// runBrokerRegisterInstance registers one configured flat Runtime Broker
// instance with the Hub (contract R10, P2.1 remote registration):
//  1. strictly load server.broker.instances and select the instance by key;
//  2. run the shared activation precheck, then load or create its identity
//     and verify its execution scope;
//  3. brokerregistration.RegisterInstance: register and join with the
//     runtime target, check both acknowledgements, and only then save the
//     instance-scoped credentials.
//
// It uses the operator's user credential (the existing user-credential
// registration endpoint and broker.create). It does not need the instance
// to be running: the host validates the saved binding at its next start.
func runBrokerRegisterInstance(cmd *cobra.Command, key string) error {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return fmt.Errorf("resolving the global Scion directory: %w", err)
	}
	settings, err := config.LoadSettings(globalDir)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}
	endpoint := invocationHubEndpoint()
	if endpoint == "" {
		return errHubNotConfigured
	}
	if err := checkBrokerHubURL(endpoint); err != nil {
		return err
	}

	// Step 1: the strictly loaded instance with this key.
	instances, err := config.LoadRuntimeBrokerInstances("")
	if err != nil {
		return fmt.Errorf("server.broker.instances: %w", err)
	}
	var inst *config.V1RuntimeBrokerInstanceConfig
	for i := range instances {
		if instances[i].Key == key {
			inst = &instances[i]
			break
		}
	}
	if inst == nil {
		return fmt.Errorf("no Runtime Broker instance with key %q is configured under server.broker.instances", key)
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
	defer cancel()

	// This is the remote registration flow (ModeRemote).
	creds, id, err := registerConfiguredFlatInstance(ctx, settings, globalDir, endpoint, *inst, os.Stdout, flatPrecheckHost{mode: brokerhost.ModeRemote})
	if err != nil {
		return err
	}
	fmt.Printf("Registered flat Runtime Broker instance %q as Runtime Broker %s (%s), runtime target %s\n",
		key, creds.BrokerID, inst.Name, id.RuntimeTarget.ID)
	fmt.Printf("Instance credentials saved to %s\n", brokerregistration.InstanceCredentialsDir(globalDir, key))
	return nil
}

// flatRegistrationActivation runs the shared activation precheck the host
// applies (amendment P5-CR) before inst is registered, for the host hc. In
// the remote registration flow (ModeRemote) a cloudrun instance is refused
// outright (P1); on a co-located host (ModeColocated) the cloudrun
// preconditions apply to the host's storage layout and Hub endpoint. An
// instance the host would refuse, for these or for its default volumes,
// mints nothing. The returned activation builds the instance's runtime.
func flatRegistrationActivation(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, hc flatPrecheckHost) (*flatInstanceActivation, error) {
	activation := newFlatInstanceActivation(hc)
	if err := activation.precondition(ctx, inst); err != nil {
		return nil, fmt.Errorf("flat Runtime Broker instance %q not registered: %w", inst.Key, err)
	}
	return activation, nil
}

// registerConfiguredFlatInstance is steps 2 and 3 of
// runBrokerRegisterInstance for the instance inst: run the shared
// activation precheck, load or create its identity with a verified
// execution scope, then register and join it, check both
// acknowledgements and only then save its credentials. It
// writes the Hub's kept-settings notes to out (nil: none). 'runtime-broker
// convert --apply' calls it with the planned instance. hc is the host the
// shared precheck applies: ModeRemote for the remote registration flow,
// ModeColocated (with the host's storage layout and Hub endpoint) for a
// co-located host's convert.
func registerConfiguredFlatInstance(ctx context.Context, settings *config.Settings, globalDir, endpoint string, inst config.V1RuntimeBrokerInstanceConfig, out io.Writer, hc flatPrecheckHost) (*brokercredentials.BrokerCredentials, *brokeridentity.Identity, error) {
	key := inst.Key
	// Step 2: identity with a verified execution scope, after the shared
	// precheck.
	activation, err := flatRegistrationActivation(ctx, inst, hc)
	if err != nil {
		return nil, nil, err
	}
	rt, err := activation.newRuntime(ctx, inst)
	if err != nil {
		return nil, nil, fmt.Errorf("flat Runtime Broker instance %q: %w", key, err)
	}
	scope, err := flatScopeProber(ctx, inst, rt)
	if err != nil {
		return nil, nil, fmt.Errorf("flat Runtime Broker instance %q: %w", key, err)
	}
	var vsBroker *config.V1BrokerConfig
	if vs, _, vsErr := config.LoadEffectiveSettings(""); vsErr == nil && vs != nil && vs.Server != nil {
		vsBroker = vs.Server.Broker
	}
	id, err := brokeridentity.LoadOrCreate(brokeridentity.InstanceDir(globalDir, key), key, inst.RuntimeTarget.Type, scope,
		legacyRuntimeBrokerIDs(nil, settings, vsBroker, globalDir))
	if err != nil {
		return nil, nil, fmt.Errorf("flat Runtime Broker instance %q: %w", key, err)
	}

	client, err := getHubClient(settings)
	if err != nil {
		return nil, nil, err
	}
	hubName := brokerHubName
	if hubName == "" {
		hubName = brokercredentials.DeriveHubName(endpoint)
	}
	if hubName == "" {
		hubName = "default"
	}
	transportMode := brokerTransportMode
	if transportMode == "" {
		transportMode = os.Getenv(transportauth.EnvTransportMode)
	}
	transportAudience := brokerTransportAudience
	if transportAudience == "" {
		transportAudience = os.Getenv(transportauth.EnvTransportAudience)
	}
	hostname, _ := os.Hostname()

	opts := flatInstanceRegistrationOptions(
		inst,
		hc.mode,
		hostname,
		runtimebroker.StaticCapabilityNames(rt),
		brokerAutoProvide,
		loadBrokerRegistrationWorkspaceStorage(),
		transportMode,
		transportAudience,
		endpoint,
		out,
	)
	opts.AdminManaged = brokerAdminManaged
	creds, err := registerFlatInstance(ctx, client, inst, id, hubName, brokerregistration.InstanceCredentialsDir(globalDir, key), opts)
	if err != nil {
		return nil, nil, err
	}
	return creds, id, nil
}

// flatInstanceRegistrationOptions builds the brokerregistration.Options sent by
// 'scion broker register --instance' (and 'runtime-broker convert --apply'),
// populating the GCP host pair from runtime_target.service_account for cloudrun
// targets.
func flatInstanceRegistrationOptions(
	inst config.V1RuntimeBrokerInstanceConfig,
	mode brokerhost.Mode,
	hostname string,
	capabilities []string,
	autoProvide bool,
	workspaceStorage *api.BrokerWorkspaceStorage,
	transportMode, transportAudience, endpoint string,
	out io.Writer,
) brokerregistration.Options {
	gcpEmail, gcpProject := config.FlatCloudRunGCPHostPair(inst)
	labels := map[string]string{brokerownership.LabelBrokerRole: "remote"}
	if mode == brokerhost.ModeColocated {
		labels[store.BrokerTypeLabel] = store.BrokerTypeHosted
	}
	return brokerregistration.Options{
		Hostname:                   hostname,
		Version:                    version.Short(),
		HostOS:                     runtime.GOOS,
		Capabilities:               capabilities,
		AutoProvide:                autoProvide,
		Labels:                     labels,
		WorkspaceStorage:           workspaceStorage,
		GCPHostServiceAccountEmail: gcpEmail,
		GCPHostProjectID:           gcpProject,
		TransportMode:              transportMode,
		TransportAudience:          transportAudience,
		HubEndpoint:                endpoint,
		Out:                        out,
	}
}

// registerFlatInstance is brokerregistration.RegisterInstance; a variable so
// command tests can observe the call.
var registerFlatInstance = func(ctx context.Context, client hubclient.Client, inst config.V1RuntimeBrokerInstanceConfig, id *brokeridentity.Identity, hubName, credDir string, o brokerregistration.Options) (*brokercredentials.BrokerCredentials, error) {
	return brokerregistration.RegisterInstance(ctx, client, inst, id, hubName, credDir, brokerregistration.WithOptions(o))
}
