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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// TestCloudRunDeploySettingsTemplate_ValidFlatBroker validates that
// scripts/cloudrun/hub-settings-template.yaml renders a strict, valid flat
// Cloud Run Runtime Broker configuration with no retired hosted-profile keys.
func TestCloudRunDeploySettingsTemplate_ValidFlatBroker(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "scripts", "cloudrun", "hub-settings-template.yaml"))
	if err != nil {
		t.Fatalf("read hub-settings-template.yaml: %v", err)
	}
	replacer := strings.NewReplacer(
		"__HUB_ID__", "scion-hub",
		"__IMAGE_REGISTRY__", "us-central1-docker.pkg.dev/example-proj/scion",
		"__SERVICE_URL__", "https://scion-hub-abc123-uc.a.run.app",
		"__PROJECT_ID__", "example-proj",
		"__REGION__", "us-central1",
		"__POSTGRES_DSN__", "postgres://scion:pass@/scionhub?host=/cloudsql/example-proj:us-central1:db",
		"__DB_MAX_OPEN_CONNS__", "10",
		"__DB_MAX_IDLE_CONNS__", "5",
		"__GCS_BUCKET__", "example-scion-blobs",
		"__IAP_AUDIENCE__", "/projects/123456789012/locations/us-central1/services/scion-hub",
		"__TRANSPORT_SA_EMAIL__", "scion-hub-sa-transport@example-proj.iam.gserviceaccount.com",
		"__BROKER_NAME__", "Cloud Run Instances",
		"__RUNTIME_SA_EMAIL__", "scion-agent-runtime-sa@example-proj.iam.gserviceaccount.com",
		"__BLOCK_SA_EMAIL__", "scion-agent-runtime-sa-block@example-proj.iam.gserviceaccount.com",
		"__RUNTIME_NETWORK__", "projects/example-proj/global/networks/default",
		"__RUNTIME_SUBNETWORK__", "projects/example-proj/regions/us-central1/subnetworks/default",
		"__CLOUDRUN_CREDENTIALS_FILE__", "/run/secrets/cloudrun-creds.json",
		"__FILESTORE_IP__", "10.0.0.2",
		"__FILESTORE_EXPORT__", "/scion_share",
	)
	rendered := replacer.Replace(string(raw))
	if strings.Contains(rendered, "__") {
		t.Fatalf("unsubstituted placeholder remained in rendered template:\n%s", rendered)
	}

	var vs config.VersionedSettings
	dec := yaml.NewDecoder(strings.NewReader(rendered))
	dec.KnownFields(true)
	if err := dec.Decode(&vs); err != nil {
		t.Fatalf("strict KnownFields(true) decode failed: %v", err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	gdir := filepath.Join(home, ".scion")
	if err := os.MkdirAll(gdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gdir, "settings.yaml"), []byte(rendered), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := config.ValidateNoUnconvertedHostedProfiles(gdir); err != nil {
		t.Fatalf("ValidateNoUnconvertedHostedProfiles failed: %v", err)
	}
	instances, err := config.LoadRuntimeBrokerInstances(gdir)
	if err != nil {
		t.Fatalf("LoadRuntimeBrokerInstances failed: %v", err)
	}
	if len(instances) != 1 {
		t.Fatalf("expected 1 configured flat broker instance, got len=%d", len(instances))
	}
	if instances[0].Key != "cloudrun" || instances[0].RuntimeTarget == nil || instances[0].RuntimeTarget.Type != "cloudrun" {
		t.Fatalf("unexpected flat broker instance: %+v", instances[0])
	}
}
