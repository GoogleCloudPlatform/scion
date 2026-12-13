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

package api

import (
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"testing"
)

const peerCapabilitiesFixture = "testdata/peer_capabilities.json"

var capabilityTokenPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

func TestPeerCapabilitiesFixture(t *testing.T) {
	raw, err := os.ReadFile(peerCapabilitiesFixture)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fixture struct {
		HubToBroker   []string `json:"hub_to_broker"`
		BrokerToImage []string `json:"broker_to_image"`
		ImageToBroker []string `json:"image_to_broker"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}

	checks := []struct {
		name     string
		fixture  []string
		registry []string
	}{
		{"hub_to_broker", fixture.HubToBroker, CurrentHubCapabilities()},
		{"broker_to_image", fixture.BrokerToImage, RegisteredBrokerImageCapabilities()},
		{"image_to_broker", fixture.ImageToBroker, RegisteredImageCapabilities()},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.fixture) == 0 {
				t.Fatalf("%s lists no capabilities", tc.name)
			}
			inFixture := make(map[string]bool, len(tc.fixture))
			for i, tok := range tc.fixture {
				if !capabilityTokenPattern.MatchString(tok) {
					t.Errorf("fixture token %q does not match %s", tok, capabilityTokenPattern)
				}
				if inFixture[tok] {
					t.Errorf("fixture lists %q more than once", tok)
				}
				inFixture[tok] = true
				if i > 0 && tc.fixture[i-1] >= tok {
					t.Errorf("fixture is not sorted: %q comes after %q", tok, tc.fixture[i-1])
				}
			}

			inRegistry := make(map[string]bool, len(tc.registry))
			for i, tok := range tc.registry {
				if !capabilityTokenPattern.MatchString(tok) {
					t.Errorf("registry token %q does not match %s", tok, capabilityTokenPattern)
				}
				if inRegistry[tok] {
					t.Errorf("registry lists %q more than once", tok)
				}
				inRegistry[tok] = true
				if i > 0 && tc.registry[i-1] >= tok {
					t.Errorf("registry is not sorted: %q comes after %q", tok, tc.registry[i-1])
				}
			}

			var missing, extra []string
			for tok := range inRegistry {
				if !inFixture[tok] {
					missing = append(missing, tok)
				}
			}
			for tok := range inFixture {
				if !inRegistry[tok] {
					extra = append(extra, tok)
				}
			}
			sort.Strings(missing)
			sort.Strings(extra)
			if len(missing) > 0 {
				t.Errorf("registered tokens missing from %s (%s): %v", peerCapabilitiesFixture, tc.name, missing)
			}
			if len(extra) > 0 {
				t.Errorf("%s (%s) lists unregistered tokens: %v", peerCapabilitiesFixture, tc.name, extra)
			}
		})
	}
}

func TestHasCapability(t *testing.T) {
	caps := CurrentHubCapabilities()
	if !HasCapability(caps, HubCapEnvClassifications) {
		t.Fatal("expected env_classifications to be present")
	}
	if !HasCapability(caps, HubCapGitTokenRemote) {
		t.Fatal("expected git_token_remote to be present")
	}
	if HasCapability(caps, "nonexistent") {
		t.Fatal("unexpected match for nonexistent capability")
	}
	if HasCapability(caps, "") {
		t.Fatal("unexpected match for empty target")
	}
	if HasCapability(nil, HubCapEnvClassifications) {
		t.Fatal("unexpected match on nil slice")
	}
}

func TestHasEnvCapability(t *testing.T) {
	if !HasEnvCapability("git-token-remote,netns-setup", BrokerImageCapGitTokenRemote) {
		t.Fatal("expected git-token-remote match")
	}
	if !HasEnvCapability(" git-token-remote , netns-setup ", BrokerImageCapNetnsSetup) {
		t.Fatal("expected trimmed netns-setup match")
	}
	if HasEnvCapability("git-token-remote-extra", BrokerImageCapGitTokenRemote) {
		t.Fatal("substring must not match")
	}
	if HasEnvCapability("", BrokerImageCapGitTokenRemote) {
		t.Fatal("empty raw must not match")
	}
	if HasEnvCapability("git-token-remote", "") {
		t.Fatal("empty target must not match")
	}
}

func TestCurrentHubCapabilitiesReturnsFreshSlice(t *testing.T) {
	a := CurrentHubCapabilities()
	a[0] = "mutated"
	b := CurrentHubCapabilities()
	if b[0] == "mutated" {
		t.Fatal("CurrentHubCapabilities returned shared backing array")
	}
}
