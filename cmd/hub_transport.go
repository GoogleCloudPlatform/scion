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
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	_ "github.com/GoogleCloudPlatform/scion/pkg/transportauth/cmdsource"
)

// hubTransportSettings returns the transport-layer auth settings (IAP,
// Cloud Run invoker) for reaching the hub at endpoint: the transport of
// that hub's entry in the hub list, or nil. hub.transport in settings is
// not read, and agents never read the hub list. The environment
// (SCION_TRANSPORT_*) still wins over the result in
// transportauth.FromSettingsPreferADC.
func hubTransportSettings(endpoint string) *transportauth.TransportSettings {
	if endpoint == "" || contextDisabled(resolveMode()) {
		return nil
	}
	return hubsync.HubTransportSettings(nil, endpoint)
}

func hubTransportSettingsWithEndpoint(endpoint string) *transportauth.TransportSettings {
	ts := hubTransportSettings(endpoint)
	if ts == nil && endpoint != "" {
		return &transportauth.TransportSettings{Endpoint: endpoint}
	}
	if ts != nil && ts.Endpoint == "" {
		ts.Endpoint = endpoint
	}
	return ts
}

// resolveEffectiveHubTransport resolves transport-layer auth (IAP, Cloud Run
// invoker) for the effective hub at endpoint. Environment variables
// (SCION_TRANSPORT_*) take precedence; otherwise the hub's hubs.<name>.transport
// entry in ~/.scion/context.yaml is used via ADC
// (transportauth.FromSettingsPreferADC).
func resolveEffectiveHubTransport(endpoint string) (transportauth.TokenSource, transportauth.HeaderMode, error) {
	return transportauth.FromSettingsPreferADC(hubTransportSettingsWithEndpoint(endpoint), hubsync.HubTransportADCSource)
}
