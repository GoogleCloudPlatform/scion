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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubprofile"
)

// isolateJoinEnv clears the environment the join and mint commands read, so
// values exported by the surrounding container do not leak in.
func isolateJoinEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		envBrokerJoinToken, envBrokerID, "SCION_HUB_ENDPOINT", "SCION_HUB_URL",
		"SCION_AUTH_TOKEN", "SCION_HUB_TOKEN", "SCION_DEV_TOKEN", "SCION_DEV_TOKEN_FILE",
		"SCION_TRANSPORT_MODE", "SCION_TRANSPORT_AUDIENCE",
		"SCION_TRANSPORT_SA", "SCION_TRANSPORT_IAP_METHOD",
		hubprofile.EnvHubProfile, hubprofile.EnvHubRun,
	} {
		t.Setenv(k, "")
	}
	savedProjectPath, savedGlobal, savedHubEndpoint := projectPath, globalMode, hubEndpoint
	savedBrokerID, savedHubName := brokerJoinBrokerID, brokerHubName
	savedTokenFile, savedForce := brokerJoinTokenFile, brokerJoinForce
	savedTransportMode, savedTransportAud := brokerTransportMode, brokerTransportAudience
	savedTransportSA, savedTransportIAPMethod := brokerTransportSA, brokerTransportIAPMethod
	savedTTL, savedJSON, savedAdminManaged := hubBrokersJoinTokenTTL, outputJSONFlag, hubBrokersJoinTokenAdminManaged
	savedProfile, savedAs, savedRun := hubProfileFlag, hubProfileAs, hubProfileRun
	t.Cleanup(func() {
		projectPath, globalMode, hubEndpoint = savedProjectPath, savedGlobal, savedHubEndpoint
		brokerJoinBrokerID, brokerHubName = savedBrokerID, savedHubName
		brokerJoinTokenFile, brokerJoinForce = savedTokenFile, savedForce
		brokerTransportMode, brokerTransportAudience = savedTransportMode, savedTransportAud
		brokerTransportSA, brokerTransportIAPMethod = savedTransportSA, savedTransportIAPMethod
		brokerJoinCmd.SetIn(nil)
		hubBrokersJoinTokenTTL, outputJSONFlag, hubBrokersJoinTokenAdminManaged = savedTTL, savedJSON, savedAdminManaged
		hubProfileFlag, hubProfileAs, hubProfileRun = savedProfile, savedAs, savedRun
	})
	// cobra sets a context when the command is executed; these tests call
	// the run functions directly.
	brokerJoinCmd.SetContext(context.Background())
	hubBrokersJoinTokenCreateCmd.SetContext(context.Background())
	globalMode, hubEndpoint = false, ""
	brokerJoinBrokerID, brokerHubName = "", ""
	brokerJoinTokenFile, brokerJoinForce = "", false
	brokerTransportMode, brokerTransportAudience = "", ""
	brokerTransportSA, brokerTransportIAPMethod = "", ""
	hubBrokersJoinTokenTTL, outputJSONFlag, hubBrokersJoinTokenAdminManaged = 0, false, false
	// No hub profile selection: with one, the mint would use the profile
	// instead of the test hub.
	hubProfileFlag, hubProfileAs, hubProfileRun = "", "", ""
}
