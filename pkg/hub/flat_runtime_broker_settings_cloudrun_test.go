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

//go:build !no_sqlite

package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cloudRunPutTarget is a valid cloudrun runtime_target in JSON, with the
// field named by override replaced by its value ("" removes the field).
func cloudRunPutTarget(override map[string]string) string {
	fields := []struct{ k, v string }{
		{"type", "cloudrun"},
		{"project_id", "example-project"},
		{"region", "us-central1"},
		{"service_account", "agents@example-project.iam.gserviceaccount.com"},
		{"block_service_account", "no-role-block@example-project.iam.gserviceaccount.com"},
		{"subnetwork", "agents-subnet"},
		{"credentials_file", "/etc/scion/cr.json"},
	}
	var parts []string
	for _, f := range fields {
		v, ok := override[f.k]
		if !ok {
			v = f.v
		}
		if v == "" {
			continue
		}
		parts = append(parts, `"`+f.k+`":"`+v+`"`)
	}
	if rawList, ok := override["assignable_service_accounts_raw"]; ok && rawList != "" {
		parts = append(parts, `"assignable_service_accounts":`+rawList)
	}
	return `{` + strings.Join(parts, ",") + `}`
}

func cloudRunPutBody(target string) string {
	return `{"server":{"broker":{"instances":[{"key":"cr-a","name":"cloudrun-a","runtime_target":` + target + `}]}}}`
}

// TestAdminServerConfigPut_CloudRunValidation: the Hub admin server-config
// PUT applies the Cloud Run form rules of ValidateRuntimeBrokerInstances: a
// cloudrun entry without credentials_file, with a credentials_file that is
// not one absolute path, or with a project default service account is
// refused with 422 naming its path, and settings.yaml is not touched; a
// valid entry is applied.
func TestAdminServerConfigPut_CloudRunValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		override map[string]string
		field    string
	}{
		"no credentials_file":          {map[string]string{"credentials_file": ""}, "runtime_target.credentials_file"},
		"relative credentials_file":    {map[string]string{"credentials_file": "cr.json"}, "runtime_target.credentials_file"},
		"tilde credentials_file":       {map[string]string{"credentials_file": "~/cr.json"}, "runtime_target.credentials_file"},
		"compute default sa":           {map[string]string{"service_account": "123456789012-compute@developer.gserviceaccount.com"}, "runtime_target.service_account"},
		"compute default mixed":        {map[string]string{"service_account": "123456789012-Compute@developer.gserviceaccount.com"}, "runtime_target.service_account"},
		"app engine default sa":        {map[string]string{"service_account": "example-project@appspot.gserviceaccount.com"}, "runtime_target.service_account"},
		"no block_service_account":     {map[string]string{"block_service_account": ""}, "runtime_target.block_service_account"},
		"block equals service_account": {map[string]string{"block_service_account": "agents@example-project.iam.gserviceaccount.com"}, "runtime_target.block_service_account"},
		"block compute default sa":     {map[string]string{"block_service_account": "123456789012-compute@developer.gserviceaccount.com"}, "runtime_target.block_service_account"},
		"assignable compute default":   {map[string]string{"assignable_service_accounts_raw": `["123456789012-compute@developer.gserviceaccount.com"]`}, "runtime_target.assignable_service_accounts[0]"},
		"assignable service agent":     {map[string]string{"assignable_service_accounts_raw": `["service-123456789012@serverless-robot-prod.iam.gserviceaccount.com"]`}, "runtime_target.assignable_service_accounts[0]"},
		"assignable duplicate":         {map[string]string{"assignable_service_accounts_raw": `["worker-a@example-project.iam.gserviceaccount.com","worker-a@example-project.iam.gserviceaccount.com"]`}, "runtime_target.assignable_service_accounts[1]"},
		"assignable equals block":      {map[string]string{"assignable_service_accounts_raw": `["no-role-block@example-project.iam.gserviceaccount.com"]`}, "runtime_target.assignable_service_accounts[0]"},
		"docker rejects block_sa":      {map[string]string{"type": "docker", "project_id": "", "region": "", "service_account": "", "subnetwork": "", "credentials_file": ""}, "runtime_target.block_service_account"},
		"domain-scoped project":        {map[string]string{"project_id": "example.com:proj"}, "runtime_target.project_id"},
		"no network":                   {map[string]string{"subnetwork": ""}, "runtime_target.network"},
	} {
		t.Run(name, func(t *testing.T) {
			path := flatSettingsHome(t, flatInstanceSettingsYAML)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			rr := putFlatFileModeServerConfig(t, cloudRunPutBody(cloudRunPutTarget(tc.override)))
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("want 422, got %d %s", rr.Code, rr.Body.String())
			}
			found := false
			for _, e := range settingsErrorEntries(t, rr) {
				if !strings.HasPrefix(e.Field, "server.broker.instances") {
					t.Errorf("field %q is not under server.broker.instances", e.Field)
				}
				if strings.HasSuffix(e.Field, tc.field) {
					found = true
				}
			}
			if !found {
				t.Fatalf("no error at %s: %s", tc.field, rr.Body.String())
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatal("a refused PUT must not touch settings.yaml")
			}
		})
	}

	t.Run("valid entry is applied", func(t *testing.T) {
		flatSettingsHome(t, flatInstanceSettingsYAML)
		rr := putFlatFileModeServerConfig(t, cloudRunPutBody(cloudRunPutTarget(map[string]string{
			"assignable_service_accounts_raw": `["agents@example-project.iam.gserviceaccount.com","worker-a@example-project.iam.gserviceaccount.com"]`,
		})))
		if rr.Code != http.StatusOK {
			t.Fatalf("want 200, got %d %s", rr.Code, rr.Body.String())
		}
		got := storedInstances(t)
		if len(got) != 1 || got[0].Key != "cr-a" || got[0].RuntimeTarget == nil ||
			got[0].RuntimeTarget.CredentialsFile != "/etc/scion/cr.json" ||
			got[0].RuntimeTarget.Region != "us-central1" ||
			got[0].RuntimeTarget.BlockServiceAccount != "no-role-block@example-project.iam.gserviceaccount.com" ||
			len(got[0].RuntimeTarget.AssignableServiceAccounts) != 2 {
			t.Fatalf("stored instances: %+v", got)
		}
	})
}

// TestAdminServerConfigGet_CloudRunCredentialsFileContentsNeverReturned verifies
// that GET /api/v1/admin/server-config never reads or returns the contents of a
// flat Cloud Run runtime_target.credentials_file (at most the file path itself).
func TestAdminServerConfigGet_CloudRunCredentialsFileContentsNeverReturned(t *testing.T) {
	const (
		uniqueMarker = "CLOUDRUN-SA-PRIVATE-KEY-SENTINEL-9f4e2a1c"
		privateKeyID = "key-id-9876543210fedcba"
		clientEmail  = "cloudrun-deployer-secret@example-project.iam.gserviceaccount.com"
	)

	credPath := filepath.Join(t.TempDir(), "cloudrun-sa.json")
	credJSON := fmt.Sprintf(`{
  "type": "service_account",
  "project_id": "example-project",
  "private_key_id": %q,
  "private_key": "-----BEGIN PRIVATE KEY-----\n%s\n-----END PRIVATE KEY-----\n",
  "client_email": %q,
  "client_id": "109876543210987654321",
  "auth_uri": "https://accounts.google.com/o/oauth2/auth",
  "token_uri": "https://oauth2.googleapis.com/token"
}`, privateKeyID, uniqueMarker, clientEmail)
	if err := os.WriteFile(credPath, []byte(credJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	settingsYAML := fmt.Sprintf(`schema_version: "1"
server:
  broker:
    enabled: true
    broker_id: b-cr-1
    broker_token: tok-secret
    instances:
      - key: cr-a
        name: cloudrun-a
        runtime_target:
          type: cloudrun
          project_id: example-project
          region: us-central1
          service_account: agents@example-project.iam.gserviceaccount.com
          block_service_account: no-role-block@example-project.iam.gserviceaccount.com
          subnetwork: agents-subnet
          credentials_file: %q
`, credPath)

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) *Server
	}{
		{
			name:  "file mode",
			setup: func(t *testing.T) *Server { return &Server{} },
		},
		{
			name: "db mode",
			setup: func(t *testing.T) *Server {
				srv, _, _ := newSQLiteHubInMode(t, true, nil)
				return srv
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flatSettingsHome(t, settingsYAML)
			if got := storedInstances(t); len(got) != 1 || got[0].RuntimeTarget == nil || got[0].RuntimeTarget.CredentialsFile != credPath {
				t.Fatalf("stored instances not valid: %+v", got)
			}

			srv := tc.setup(t)
			rr := httptest.NewRecorder()
			srv.handleAdminServerConfig(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""))
			if rr.Code != http.StatusOK {
				t.Fatalf("GET /api/v1/admin/server-config: want 200, got %d %s", rr.Code, rr.Body.String())
			}

			body := rr.Body.String()
			for _, forbidden := range []string{uniqueMarker, privateKeyID, clientEmail, "BEGIN PRIVATE KEY"} {
				if strings.Contains(body, forbidden) {
					t.Errorf("response body leaked credential file content %q", forbidden)
				}
			}

			var resp ServerConfigResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.Server == nil || resp.Server.Broker == nil || len(resp.Server.Broker.Instances) != 1 ||
				resp.Server.Broker.Instances[0].Key != "cr-a" ||
				resp.Server.Broker.Instances[0].RuntimeTarget == nil {
				t.Fatalf("expected configured flat cloudrun instance in response, got %+v", resp.Server)
			}
			gotCred := resp.Server.Broker.Instances[0].RuntimeTarget.CredentialsFile
			if gotCred != "" && gotCred != credPath {
				t.Fatalf("runtime_target.credentials_file = %q, want empty or %q", gotCred, credPath)
			}
		})
	}
}
