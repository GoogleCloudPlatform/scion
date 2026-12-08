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

package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging/loglevel"
	yamlv3 "gopkg.in/yaml.v3"
)

// storedServerSettings is a settings.yaml whose server sections hold
// credential and connection fields that the admin UI does not send back
// on save. Values are placeholders.
const storedServerSettings = `schema_version: "1"
server:
  log_level: info
  hub:
    port: 9810
    host: 0.0.0.0
  github_app:
    app_id: 12345
    private_key: test-private-key
    private_key_path: /keys/app.pem
    webhook_secret: test-webhook-value
    installation_url: https://github.com/apps/test-app
  database:
    driver: postgres
    url: postgres://user:test-pass@db/scion
    max_open_conns: 7
  auth:
    dev_mode: true
    dev_token: test-dev-credential
    dev_token_file: /tokens/dev
  broker:
    enabled: true
    broker_token: test-broker-credential
    broker_id: broker-1
  secrets:
    backend: gcpsm
    gcp_project_id: test-project
    gcp_credentials: /creds/sa.json
`

// putFileModeServerConfig writes stored as settings.yaml under a temp HOME,
// issues a file-mode PUT with body and returns the recorder and the
// settings.yaml path.
func putFileModeServerConfig(t *testing.T, stored, body string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	isolateLogLevelState(t)
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	settingsPath := filepath.Join(tmpHome, ".scion", "settings.yaml")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte(stored), 0644); err != nil {
		t.Fatal(err)
	}
	srv := &Server{}
	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
	return rr, settingsPath
}

// readServerSection returns server.<section> of the settings file.
func readServerSection(t *testing.T, settingsPath, section string) map[string]interface{} {
	t.Helper()
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]interface{}
	if err := yamlv3.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	srv, _ := raw["server"].(map[string]interface{})
	if section == "" {
		return srv
	}
	m, _ := srv[section].(map[string]interface{})
	return m
}

// Each server section is deep-merged: a save that leaves a field out (as
// the admin UI does for credentials and fields it does not show) keeps the
// stored value, while the fields it sends are updated.
func TestHandlePutServerConfig_SaveKeepsOmittedServerFields(t *testing.T) {
	cases := []struct {
		name    string
		section string
		body    string
		updated map[string]interface{}
		kept    map[string]interface{}
	}{
		{
			name:    "github_app",
			section: "github_app",
			// The UI's copy of github_app after loading the GitHub App
			// config: no credential fields.
			body:    `{"server":{"github_app":{"app_id":12345,"webhooks_enabled":true,"installation_url":"https://github.com/apps/test-app"}}}`,
			updated: map[string]interface{}{"webhooks_enabled": true},
			kept: map[string]interface{}{
				"private_key":      "test-private-key",
				"private_key_path": "/keys/app.pem",
				"webhook_secret":   "test-webhook-value",
			},
		},
		{
			name:    "database",
			section: "database",
			body:    `{"server":{"database":{"driver":"sqlite"}}}`,
			updated: map[string]interface{}{"driver": "sqlite"},
			kept: map[string]interface{}{
				"url":            "postgres://user:test-pass@db/scion",
				"max_open_conns": 7,
			},
		},
		{
			name:    "auth",
			section: "auth",
			body:    `{"server":{"auth":{"dev_mode":true,"user_access_mode":"open"}}}`,
			updated: map[string]interface{}{"user_access_mode": "open"},
			kept: map[string]interface{}{
				"dev_token":      "test-dev-credential",
				"dev_token_file": "/tokens/dev",
			},
		},
		{
			name:    "broker",
			section: "broker",
			body:    `{"server":{"broker":{"enabled":true,"host":"127.0.0.1"}}}`,
			updated: map[string]interface{}{"host": "127.0.0.1"},
			kept: map[string]interface{}{
				"broker_token": "test-broker-credential",
				"broker_id":    "broker-1",
			},
		},
		{
			name:    "secrets",
			section: "secrets",
			body:    `{"server":{"secrets":{"backend":"gcpsm","gcp_project_id":"other-project"}}}`,
			updated: map[string]interface{}{"gcp_project_id": "other-project"},
			kept:    map[string]interface{}{"gcp_credentials": "/creds/sa.json"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr, settingsPath := putFileModeServerConfig(t, storedServerSettings, tc.body)
			if rr.Code != http.StatusOK {
				t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
			}
			got := readServerSection(t, settingsPath, tc.section)
			for k, want := range tc.updated {
				if got[k] != want {
					t.Errorf("server.%s.%s = %v, want updated value %v", tc.section, k, got[k], want)
				}
			}
			for k, want := range tc.kept {
				if got[k] != want {
					t.Errorf("server.%s.%s = %v, want kept value %v", tc.section, k, got[k], want)
				}
			}
			// Sections the request did not touch are kept as well.
			if tok := readServerSection(t, settingsPath, "auth")["dev_token"]; tok != "test-dev-credential" {
				t.Errorf("server.auth.dev_token = %v after saving another section", tok)
			}
		})
	}
}

// A field is cleared by sending it explicitly as "" / 0 / false / [] or as
// null; null also removes a whole section.
func TestHandlePutServerConfig_ExplicitEmptyOrNullClearsServerField(t *testing.T) {
	body := `{"server":{
		"log_level":"",
		"hub":{"port":0,"host":null},
		"database":{"url":""},
		"broker":{"broker_token":null},
		"secrets":{"gcp_credentials":"","gcp_replication_locations":[]},
		"github_app":null
	}}`
	rr, settingsPath := putFileModeServerConfig(t, storedServerSettings, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}
	srv := readServerSection(t, settingsPath, "")
	if _, ok := srv["log_level"]; ok {
		t.Errorf("server.log_level not cleared by \"\": %v", srv["log_level"])
	}
	if _, ok := srv["github_app"]; ok {
		t.Errorf("server.github_app not removed by null: %v", srv["github_app"])
	}
	checks := []struct {
		section, key string
	}{
		{"hub", "port"},
		{"hub", "host"},
		{"database", "url"},
		{"broker", "broker_token"},
		{"secrets", "gcp_credentials"},
	}
	for _, c := range checks {
		if v, ok := readServerSection(t, settingsPath, c.section)[c.key]; ok {
			t.Errorf("server.%s.%s not cleared: %v", c.section, c.key, v)
		}
	}
	// Fields next to the cleared ones are kept.
	if d := readServerSection(t, settingsPath, "database")["driver"]; d != "postgres" {
		t.Errorf("server.database.driver = %v, want kept postgres", d)
	}
	if id := readServerSection(t, settingsPath, "broker")["broker_id"]; id != "broker-1" {
		t.Errorf("server.broker.broker_id = %v, want kept broker-1", id)
	}
}

// Masked placeholders sent back from GET keep the stored value (the
// existing restore), also when other sections of the save are partial.
func TestHandlePutServerConfig_MaskedPlaceholderKeepsStoredValue(t *testing.T) {
	body := `{"server":{
		"github_app":{"app_id":12345,"private_key":"********","private_key_path":"/keys/app.pem","webhook_secret":"********","installation_url":"https://github.com/apps/test-app"},
		"database":{"driver":"postgres","url":"********","max_open_conns":7},
		"broker":{"enabled":true}
	}}`
	rr, settingsPath := putFileModeServerConfig(t, storedServerSettings, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}
	gh := readServerSection(t, settingsPath, "github_app")
	if gh["private_key"] != "test-private-key" || gh["webhook_secret"] != "test-webhook-value" {
		t.Errorf("github_app credentials not restored: %v", gh)
	}
	if u := readServerSection(t, settingsPath, "database")["url"]; u != "postgres://user:test-pass@db/scion" {
		t.Errorf("server.database.url = %v, want stored value", u)
	}
	if tok := readServerSection(t, settingsPath, "broker")["broker_token"]; tok != "test-broker-credential" {
		t.Errorf("server.broker.broker_token = %v, want stored value", tok)
	}
	data, _ := os.ReadFile(settingsPath)
	if bytes.Contains(data, []byte("********")) {
		t.Errorf("masked placeholder written to settings.yaml:\n%s", data)
	}
}

// The strict PUT still holds with the deep merge: an unknown key inside a
// merged server section is a 422 and nothing is written.
func TestHandlePutServerConfig_DeepMergeStillRejectsUnknownKeys(t *testing.T) {
	for _, body := range []string{
		`{"server":{"github_app":{"app_id":1,"bogus":"x"}}}`,
		`{"server":{"database":{"driver":"sqlite","url_typo":""}}}`,
	} {
		rr, settingsPath := putFileModeServerConfig(t, storedServerSettings, body)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("PUT %s: status %d, want 422: %s", body, rr.Code, rr.Body.String())
		}
		data, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != storedServerSettings {
			t.Errorf("settings.yaml changed by a rejected PUT:\n%s", data)
		}
	}
}

// Sections whose validity depends on more than one field are validated
// again as merged with the stored fields.
func TestValidateMergedServerSections_ChecksMergedResult(t *testing.T) {
	raw := map[string]interface{}{
		"server": map[string]interface{}{
			"home_storage": map[string]interface{}{"backend": "local", "leaf": "bogus"},
		},
	}
	if err := validateMergedServerSections(raw, []byte(`{"home_storage":{"backend":"local"}}`)); err == nil {
		t.Error("expected an error for an invalid merged home_storage")
	}
	// A section the request did not send is not checked.
	if err := validateMergedServerSections(raw, []byte(`{"log_level":"info"}`)); err != nil {
		t.Errorf("unsent section checked: %v", err)
	}
}

// encoding/json and the strict unknown-key check both match field names
// case-insensitively, so a miscased key decodes into the request. The
// merge must find the same field and write it under its yaml name;
// otherwise the PUT returns 200 and writes nothing.
func TestHandlePutServerConfig_MiscasedKeyWrittenUnderCanonicalName(t *testing.T) {
	body := `{"server":{"Log_Level":"debug","github_app":{"Webhooks_Enabled":true}}}`
	rr, settingsPath := putFileModeServerConfig(t, storedServerSettings, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}
	srv := readServerSection(t, settingsPath, "")
	if srv["log_level"] != "debug" {
		t.Errorf("server.log_level = %v, want debug", srv["log_level"])
	}
	if _, ok := srv["Log_Level"]; ok {
		t.Errorf("miscased key written as-is: %v", srv)
	}
	gh := readServerSection(t, settingsPath, "github_app")
	if gh["webhooks_enabled"] != true {
		t.Errorf("server.github_app.webhooks_enabled = %v, want true", gh["webhooks_enabled"])
	}
	if _, ok := gh["Webhooks_Enabled"]; ok {
		t.Errorf("miscased key written as-is: %v", gh)
	}
	if gh["private_key"] != "test-private-key" {
		t.Errorf("server.github_app.private_key = %v, want kept value", gh["private_key"])
	}
}

// An explicit false on a pointer bool is a setting of its own (nil means
// "no preference"), so it is written as false rather than deleted.
func TestHandlePutServerConfig_ExplicitFalsePointerBoolWritten(t *testing.T) {
	stored := storedServerSettings + `  native_chat:
    enabled: true
`
	stored = strings.Replace(stored, "    host: 0.0.0.0\n", "    host: 0.0.0.0\n    soft_delete_retain_files: true\n", 1)
	body := `{"server":{"native_chat":{"enabled":false},"hub":{"soft_delete_retain_files":false}}}`
	rr, settingsPath := putFileModeServerConfig(t, stored, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}
	if v, ok := readServerSection(t, settingsPath, "native_chat")["enabled"]; !ok || v != false {
		t.Errorf("server.native_chat.enabled = %v (present %v), want false", v, ok)
	}
	hub := readServerSection(t, settingsPath, "hub")
	if v, ok := hub["soft_delete_retain_files"]; !ok || v != false {
		t.Errorf("server.hub.soft_delete_retain_files = %v (present %v), want false", v, ok)
	}
	if hub["port"] != 9810 {
		t.Errorf("server.hub.port = %v, want kept 9810", hub["port"])
	}
}

// Sections nested two levels deep are merged field by field too.
func TestHandlePutServerConfig_DepthTwoPartialUpdateKeepsSiblings(t *testing.T) {
	stored := strings.Replace(storedServerSettings, "    host: 0.0.0.0\n", `    host: 0.0.0.0
    cors:
      enabled: true
      allowed_origins:
        - https://example.com
      max_age: 600
`, 1)
	stored = strings.Replace(stored, "    dev_token_file: /tokens/dev\n", `    dev_token_file: /tokens/dev
    proxy:
      provider: iap
      iap:
        audience: test-audience
        issuer: https://issuer.example.com
`, 1)
	body := `{"server":{"hub":{"cors":{"max_age":120}},"auth":{"proxy":{"iap":{"issuer":"https://other.example.com"}}}}}`
	rr, settingsPath := putFileModeServerConfig(t, stored, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}
	hub := readServerSection(t, settingsPath, "hub")
	cors, _ := hub["cors"].(map[string]interface{})
	if cors["max_age"] != 120 {
		t.Errorf("server.hub.cors.max_age = %v, want 120", cors["max_age"])
	}
	if cors["enabled"] != true {
		t.Errorf("server.hub.cors.enabled = %v, want kept true", cors["enabled"])
	}
	if origins, _ := cors["allowed_origins"].([]interface{}); len(origins) != 1 || origins[0] != "https://example.com" {
		t.Errorf("server.hub.cors.allowed_origins = %v, want kept", cors["allowed_origins"])
	}
	if hub["port"] != 9810 {
		t.Errorf("server.hub.port = %v, want kept 9810", hub["port"])
	}
	auth := readServerSection(t, settingsPath, "auth")
	proxy, _ := auth["proxy"].(map[string]interface{})
	iap, _ := proxy["iap"].(map[string]interface{})
	if iap["issuer"] != "https://other.example.com" {
		t.Errorf("server.auth.proxy.iap.issuer = %v, want updated", iap["issuer"])
	}
	if iap["audience"] != "test-audience" {
		t.Errorf("server.auth.proxy.iap.audience = %v, want kept", iap["audience"])
	}
	if proxy["provider"] != "iap" {
		t.Errorf("server.auth.proxy.provider = %v, want kept iap", proxy["provider"])
	}
	if auth["dev_token"] != "test-dev-credential" {
		t.Errorf("server.auth.dev_token = %v, want kept", auth["dev_token"])
	}
}

// When the merged result fails validateMergedServerSections, the PUT is a
// 422 validation_error and settings.yaml is left byte-identical.
func TestHandlePutServerConfig_MergedValidationRejectsWithoutWriting(t *testing.T) {
	stored := storedServerSettings + `  home_storage:
    backend: local
    leaf: bogus
`
	rr, settingsPath := putFileModeServerConfig(t, stored, `{"server":{"home_storage":{"backend":"local"}}}`)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("PUT: status %d, want 422: %s", rr.Code, rr.Body.String())
	}
	settingsErrorEntries(t, rr)
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != stored {
		t.Errorf("settings.yaml changed by a rejected PUT:\n%s", data)
	}
}

// validateMergedServerSections selects the sent sections with the same
// key matching as the merge, so a section sent under a miscased key is
// validated on the merged result.
func TestHandlePutServerConfig_MiscasedHomeStorageValidatedAsMerged(t *testing.T) {
	stored := storedServerSettings + `  home_storage:
    backend: local
    leaf: bogus
`
	rr, settingsPath := putFileModeServerConfig(t, stored, `{"server":{"Home_Storage":{"backend":"local"}}}`)
	if rr.Code == http.StatusOK {
		t.Fatalf("PUT: status 200, want an error: %s", rr.Body.String())
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != stored {
		t.Errorf("settings.yaml changed by a rejected PUT:\n%s", data)
	}
}

// The sent nfs block is complete on its own; the merge keeps the stored
// subpath_root, which is invalid, so only the merged result fails.
func TestHandlePutServerConfig_MiscasedSharedDirStorageValidatedAsMerged(t *testing.T) {
	stored := storedServerSettings + `  shared_dir_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/shared
      subpath_root: /abs
      shares:
        - id: s1
runtimes:
  docker:
    type: docker
    shared_dir_storage_backend: nfs
`
	body := `{"server":{"Shared_Dir_Storage":{"backend":"nfs","nfs":{"mount_root":"/mnt/other","shares":[{"id":"s2"}]}}}}`
	rr, settingsPath := putFileModeServerConfig(t, stored, body)
	if rr.Code == http.StatusOK {
		t.Fatalf("PUT: status 200, want an error: %s", rr.Body.String())
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != stored {
		t.Errorf("settings.yaml changed by a rejected PUT:\n%s", data)
	}
}

// When two sent keys fold to the same field and one value is null, the
// later value replaces the earlier one, as in encoding/json, on every run.
func TestMergeServerSettings_DuplicateFoldedKeysLastWins(t *testing.T) {
	cases := []struct {
		body     string
		wantKept bool
	}{
		{`{"github_app":null,"GitHub_App":{"app_id":99}}`, true},
		{`{"GitHub_App":{"app_id":99},"github_app":null}`, false},
	}
	for _, tc := range cases {
		for i := 0; i < 50; i++ {
			var incoming config.V1ServerConfig
			if err := json.Unmarshal([]byte(tc.body), &incoming); err != nil {
				t.Fatal(err)
			}
			raw := map[string]interface{}{
				"server": map[string]interface{}{
					"github_app": map[string]interface{}{"app_id": 1, "private_key": "test-private-key"},
				},
			}
			mergeServerSettings(raw, &incoming, json.RawMessage(tc.body))
			srv := raw["server"].(map[string]interface{})
			gh, ok := srv["github_app"].(map[string]interface{})
			if ok != tc.wantKept {
				t.Fatalf("%s (run %d): github_app present = %v, want %v", tc.body, i, ok, tc.wantKept)
			}
			if !tc.wantKept {
				continue
			}
			if fmt.Sprint(gh["app_id"]) != "99" {
				t.Fatalf("%s (run %d): app_id = %v, want 99", tc.body, i, gh["app_id"])
			}
			if gh["private_key"] != "test-private-key" {
				t.Fatalf("%s (run %d): private_key = %v, want kept", tc.body, i, gh["private_key"])
			}
		}
	}
}

// The request decode matches the top-level "server" key
// case-insensitively, so rawServerObject resolves it with the same rule.
// A partial home_storage sent under "Server" is validated on the merged
// result, and a failing result leaves settings.yaml byte-identical.
func TestHandlePutServerConfig_MixedCaseServerKeyValidatedAsMerged(t *testing.T) {
	stored := storedServerSettings + `  home_storage:
    backend: local
    leaf: bogus
`
	for _, key := range []string{"Server", "SERVER"} {
		t.Run(key, func(t *testing.T) {
			body := fmt.Sprintf(`{%q:{"home_storage":{"backend":"local"}}}`, key)
			rr, settingsPath := putFileModeServerConfig(t, stored, body)
			if rr.Code == http.StatusOK {
				t.Fatalf("PUT: status 200, want an error: %s", rr.Body.String())
			}
			data, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != stored {
				t.Errorf("settings.yaml changed by a rejected PUT:\n%s", data)
			}
		})
	}
}

// A valid partial update sent under a mixed-case top-level server key
// merges exactly like the lower-case key: sent fields are updated,
// explicit zero values clear their field, and siblings are kept.
func TestHandlePutServerConfig_MixedCaseServerKeyMergesLikeLowerCase(t *testing.T) {
	const update = `{"log_level":"debug","github_app":{"installation_url":""},"database":{"max_open_conns":3}}`
	read := func(t *testing.T, key string) []byte {
		t.Helper()
		rr, settingsPath := putFileModeServerConfig(t, storedServerSettings, fmt.Sprintf(`{%q:%s}`, key, update))
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", key, rr.Code, rr.Body.String())
		}
		data, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	want := read(t, "server")
	for _, key := range []string{"Server", "SERVER"} {
		t.Run(key, func(t *testing.T) {
			got := read(t, key)
			if !bytes.Equal(got, want) {
				t.Errorf("settings.yaml for %q differs from \"server\":\n got:\n%s\nwant:\n%s", key, got, want)
			}
			settingsPath := filepath.Join(os.Getenv("HOME"), ".scion", "settings.yaml")
			gh := readServerSection(t, settingsPath, "github_app")
			if _, ok := gh["installation_url"]; ok {
				t.Errorf("server.github_app.installation_url = %v, want cleared", gh["installation_url"])
			}
			if gh["private_key"] != "test-private-key" {
				t.Errorf("server.github_app.private_key = %v, want kept", gh["private_key"])
			}
			db := readServerSection(t, settingsPath, "database")
			if db["max_open_conns"] != 3 {
				t.Errorf("server.database.max_open_conns = %v, want 3", db["max_open_conns"])
			}
			if db["url"] != "postgres://user:test-pass@db/scion" {
				t.Errorf("server.database.url = %v, want kept", db["url"])
			}
		})
	}
}

// A PUT body that sends one member twice in an object, under the same
// name or names that fold to the same field, is refused with 400 by
// rejectRepeatedJSONMembers before the decode, and settings.yaml is
// left byte-identical. This holds for sections and for the top-level
// server key.
func TestHandlePutServerConfig_RepeatedFoldedKeysRejectedWithoutWriting(t *testing.T) {
	cases := []struct {
		name string
		body string
		key  string
	}{
		{"section", `{"server":{"github_app":{"app_id":5},"GitHub_App":{"installation_url":"x"}}}`, "GitHub_App"},
		{"server", `{"server":{"github_app":{"app_id":5}},"Server":{"github_app":{"installation_url":"x"}}}`, "Server"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr, settingsPath := putFileModeServerConfig(t, storedServerSettings, tc.body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("PUT: status %d, want 400: %s", rr.Code, rr.Body.String())
			}
			var resp struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("PUT body %s: %v", rr.Body.String(), err)
			}
			if want := "repeats the member name " + strconv.Quote(tc.key); !strings.Contains(resp.Error.Message, want) {
				t.Errorf("PUT error = %q, want it to contain %s", resp.Error.Message, want)
			}
			data, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != storedServerSettings {
				t.Errorf("settings.yaml changed by a rejected PUT:\n%s", data)
			}
		})
	}
}

// refCombineJSONValues is the pairwise combine sentStructFields used
// before the single-pass combineJSONValues, kept as the reference the
// differential test compares against.
func refCombineJSONValues(prev, next json.RawMessage) json.RawMessage {
	if !isJSONObject(prev) || !isJSONObject(next) {
		return next
	}
	a := bytes.TrimSpace(prev)
	b := bytes.TrimSpace(next)
	ai := bytes.TrimSpace(a[1 : len(a)-1])
	bi := bytes.TrimSpace(b[1 : len(b)-1])
	switch {
	case len(ai) == 0:
		return next
	case len(bi) == 0:
		return prev
	}
	out := make([]byte, 0, len(ai)+len(bi)+3)
	out = append(out, '{')
	out = append(out, ai...)
	out = append(out, ',')
	out = append(out, bi...)
	out = append(out, '}')
	return out
}

func refCombineAll(vals []json.RawMessage) json.RawMessage {
	acc := vals[0]
	for _, v := range vals[1:] {
		acc = refCombineJSONValues(acc, v)
	}
	return acc
}

// combineJSONValues returns byte-identical output to folding the
// reference pairwise combine over the same values, for every sequence of
// up to four values drawn from nested, mixed and empty cases.
func TestCombineJSONValues_MatchesPairwiseReference(t *testing.T) {
	atoms := []string{
		`{}`,
		`{ }`,
		`{"app_id":1}`,
		`{ "installation_url" : "x" }`,
		" {\"app_id\":2}\n",
		`{"proxy":{"provider":"iap","iap":{"audience":"a"}}}`,
		`{"proxy":{}}`,
		`{"a":1,"b":{"c":[1,2]}}`,
		`null`,
		`0`,
		`"s"`,
		`true`,
		`[]`,
		`[{"a":1}]`,
	}
	var walk func(seq []json.RawMessage)
	checked := 0
	walk = func(seq []json.RawMessage) {
		if len(seq) > 0 {
			got := combineJSONValues(seq)
			want := refCombineAll(seq)
			if !bytes.Equal(got, want) {
				t.Fatalf("combine %q:\n got %s\nwant %s", seq, got, want)
			}
			checked++
		}
		if len(seq) == 4 {
			return
		}
		for _, a := range atoms {
			walk(append(append([]json.RawMessage(nil), seq...), json.RawMessage(a)))
		}
	}
	walk(nil)
	if checked == 0 {
		t.Fatal("no sequences checked")
	}
}

// sentStructFields gives each field the same value as folding the
// reference pairwise combine over its values in body order, at every
// depth the merge reads.
func TestSentStructFields_DuplicatesMatchPairwiseReference(t *testing.T) {
	bodies := []string{
		`{"github_app":{"app_id":5},"GitHub_App":{"installation_url":"x"}}`,
		`{"github_app":{"app_id":5},"GITHUB_APP":{},"GitHub_App":{"installation_url":"x"},"github_app":{"private_key":"k"}}`,
		`{"github_app":{"app_id":5},"GitHub_App":null,"github_app":{"installation_url":"x"}}`,
		`{"github_app":{"app_id":5},"GitHub_App":{"installation_url":"x"},"github_app":7}`,
		`{"auth":{"proxy":{"provider":"iap"}},"Auth":{"Proxy":{"iap":{"audience":"a"}}},"log_level":"x","Log_Level":"y"}`,
		`{"github_app":{},"GitHub_App":{ }}`,
		`{"log_level":"debug"}`,
		`{}`,
	}
	typ := reflect.TypeOf(config.V1ServerConfig{})
	for _, body := range bodies {
		got, ok := sentStructFields(typ, json.RawMessage(body))
		if !ok {
			t.Fatalf("%s: not ok", body)
		}
		// Reference: group the values per field in body order.
		dec := json.NewDecoder(strings.NewReader(body))
		if _, err := dec.Token(); err != nil {
			t.Fatal(err)
		}
		want := map[string][]json.RawMessage{}
		for dec.More() {
			tok, _ := dec.Token()
			var v json.RawMessage
			if err := dec.Decode(&v); err != nil {
				t.Fatal(err)
			}
			f, found := structFieldByJSONName(typ, tok.(string))
			if found {
				want[f.Name] = append(want[f.Name], v)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d fields, want %d", body, len(got), len(want))
		}
		for _, sf := range got {
			if w := refCombineAll(want[sf.field.Name]); !bytes.Equal(sf.val, w) {
				t.Errorf("%s: field %s = %s, want %s", body, sf.field.Name, sf.val, w)
			}
		}
	}
}

// dupGitHubAppBody returns a server object with n keys that all fold to
// github_app, each an object with one member.
func dupGitHubAppBody(n int) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"github_app":{"app_id":%d}`, i)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// Combining duplicate keys costs memory linear in the body size: four
// times the duplicates allocate about four times the bytes (the former
// pairwise combine allocated about sixteen times). Bytes allocated are
// deterministic, so this does not depend on timing.
func TestSentStructFields_DuplicateCombineIsLinear(t *testing.T) {
	typ := reflect.TypeOf(config.V1ServerConfig{})
	allocated := func(body []byte) uint64 {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fields, ok := sentStructFields(typ, body)
		runtime.ReadMemStats(&after)
		if !ok || len(fields) != 1 {
			t.Fatalf("sentStructFields: ok=%v, %d fields", ok, len(fields))
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	small := allocated(dupGitHubAppBody(5000))
	large := allocated(dupGitHubAppBody(20000))
	if ratio := float64(large) / float64(small); ratio > 6 {
		t.Errorf("4x duplicates allocated %.1fx the bytes (%d vs %d), want about 4x", ratio, large, small)
	}
}

func BenchmarkSentStructFields_20kDuplicates(b *testing.B) {
	typ := reflect.TypeOf(config.V1ServerConfig{})
	body := dupGitHubAppBody(20000)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		sentStructFields(typ, body)
	}
}

// When the decoded request has a server value but its raw server object
// is missing or not an object, the sent sections cannot be told apart,
// so validateMergedServerSections rejects instead of skipping the check.
func TestValidateMergedServerSections_RejectsUnreadableServerObject(t *testing.T) {
	raw := map[string]interface{}{
		"server": map[string]interface{}{
			"home_storage": map[string]interface{}{"backend": "local", "leaf": "bogus"},
		},
	}
	for _, rs := range []json.RawMessage{nil, json.RawMessage(``), json.RawMessage(`null`), json.RawMessage(`[]`)} {
		if err := validateMergedServerSections(raw, rs); err == nil {
			t.Errorf("rawServer %q: got nil, want an error", rs)
		}
	}
}

// putFileModeServerConfig triggers reloadSettings(), which applies
// server.log_level to the process-wide loglevel state. Verify that the helper
// restores the previous level when the test ends so later tests do not inherit
// debug logging (ptone/scion#6855).
func TestPutFileModeServerConfig_RestoresLogLevel(t *testing.T) {
	isolateLogLevelState(t)
	t.Run("set debug", func(t *testing.T) {
		rr, _ := putFileModeServerConfig(t, storedServerSettings, `{"server":{"Log_Level":"debug"}}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		if !loglevel.DebugEnabled(webLogSubsystem) {
			t.Fatal("expected web log level to be debug inside subtest")
		}
	})
	if loglevel.DebugEnabled(webLogSubsystem) {
		t.Fatalf("putFileModeServerConfig leaked web debug log level after subtest ended (effective=%v)", loglevel.Effective(webLogSubsystem))
	}
}

// A partial server section that sends a masked placeholder keeps the stored
// secret when the merged block matches GET's masked view, never persists the
// placeholder, and keeps secrets masked on subsequent GET responses.
func TestHandlePutServerConfig_PartialSectionMaskedPlaceholderKeepsStoredValue(t *testing.T) {
	stored := storedServerSettings + `  oauth:
    web:
      google:
        client_id: google-client-id
        client_secret: test-google-secret
`
	cases := []struct {
		name     string
		body     string
		check    func(t *testing.T, settingsPath string)
		getCheck func(t *testing.T, resp *ServerConfigResponse)
	}{
		{
			name: "database url only",
			body: `{"server":{"database":{"url":"********"}}}`,
			check: func(t *testing.T, settingsPath string) {
				db := readServerSection(t, settingsPath, "database")
				if db["url"] != "postgres://user:test-pass@db/scion" || db["driver"] != "postgres" || db["max_open_conns"] != 7 {
					t.Errorf("database = %v, want stored values kept", db)
				}
			},
			getCheck: func(t *testing.T, resp *ServerConfigResponse) {
				if resp.Server == nil || resp.Server.Database == nil || resp.Server.Database.URL != maskedValue {
					t.Errorf("GET database.url = %+v, want masked", resp.Server)
				}
			},
		},
		{
			name: "github_app one secret masked other omitted",
			body: `{"server":{"github_app":{"private_key":"********"}}}`,
			check: func(t *testing.T, settingsPath string) {
				gh := readServerSection(t, settingsPath, "github_app")
				if gh["private_key"] != "test-private-key" || gh["webhook_secret"] != "test-webhook-value" || gh["private_key_path"] != "/keys/app.pem" {
					t.Errorf("github_app = %v, want stored values kept", gh)
				}
			},
			getCheck: func(t *testing.T, resp *ServerConfigResponse) {
				if resp.Server == nil || resp.Server.GitHubApp == nil ||
					resp.Server.GitHubApp.PrivateKey != maskedValue || resp.Server.GitHubApp.WebhookSecret != maskedValue {
					t.Errorf("GET github_app secrets not masked: %+v", resp.Server)
				}
			},
		},
		{
			name: "github_app both secrets masked siblings omitted",
			body: `{"server":{"github_app":{"app_id":12345,"private_key":"********","webhook_secret":"********"}}}`,
			check: func(t *testing.T, settingsPath string) {
				gh := readServerSection(t, settingsPath, "github_app")
				if gh["private_key"] != "test-private-key" || gh["webhook_secret"] != "test-webhook-value" || gh["installation_url"] != "https://github.com/apps/test-app" {
					t.Errorf("github_app = %v, want stored values kept", gh)
				}
			},
		},
		{
			name: "auth dev_token only",
			body: `{"server":{"auth":{"dev_token":"********"}}}`,
			check: func(t *testing.T, settingsPath string) {
				auth := readServerSection(t, settingsPath, "auth")
				if auth["dev_token"] != "test-dev-credential" || auth["dev_token_file"] != "/tokens/dev" || auth["dev_mode"] != true {
					t.Errorf("auth = %v, want stored values kept", auth)
				}
			},
		},
		{
			name: "nested oauth client_secret only",
			body: `{"server":{"oauth":{"web":{"google":{"client_secret":"********"}}}}}`,
			check: func(t *testing.T, settingsPath string) {
				oauth := readServerSection(t, settingsPath, "oauth")
				web, _ := oauth["web"].(map[string]interface{})
				google, _ := web["google"].(map[string]interface{})
				if google["client_secret"] != "test-google-secret" || google["client_id"] != "google-client-id" {
					t.Errorf("oauth.web.google = %v, want stored values kept", google)
				}
			},
		},
		{
			name: "partial masked section alongside unrelated update",
			body: `{"server":{"log_level":"debug","database":{"url":"********"}}}`,
			check: func(t *testing.T, settingsPath string) {
				if lv := readServerSection(t, settingsPath, "")["log_level"]; lv != "debug" {
					t.Errorf("log_level = %v, want debug", lv)
				}
				if u := readServerSection(t, settingsPath, "database")["url"]; u != "postgres://user:test-pass@db/scion" {
					t.Errorf("database.url = %v, want stored value", u)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr, settingsPath := putFileModeServerConfig(t, stored, tc.body)
			if rr.Code != http.StatusOK {
				t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
			}
			tc.check(t, settingsPath)
			data, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte(maskedValue)) {
				t.Errorf("masked placeholder written to settings.yaml:\n%s", data)
			}
			if tc.getCheck != nil {
				getRR := httptest.NewRecorder()
				(&Server{}).handleAdminServerConfig(getRR, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""))
				if getRR.Code != http.StatusOK {
					t.Fatalf("GET: %d %s", getRR.Code, getRR.Body.String())
				}
				var resp ServerConfigResponse
				if err := json.Unmarshal(getRR.Body.Bytes(), &resp); err != nil {
					t.Fatalf("decode GET: %v", err)
				}
				tc.getCheck(t, &resp)
			}
		})
	}
}

// Partial-section masked placeholders are still rejected when any sibling
// field in the merged block changes or is cleared, when no secret is stored,
// or when the stored value is itself the placeholder.
func TestHandlePutServerConfig_PartialSectionMaskedPlaceholderRejectsInvalid(t *testing.T) {
	noSecretStored := `schema_version: "1"
server:
  database:
    driver: postgres
`
	corruptedStored := `schema_version: "1"
server:
  database:
    driver: postgres
    url: "********"
`
	cases := []struct {
		name    string
		stored  string
		body    string
		wantSub string
	}{
		{
			name:    "sibling changed",
			stored:  storedServerSettings,
			body:    `{"server":{"database":{"driver":"sqlite","url":"********"}}}`,
			wantSub: "other fields of its block changed",
		},
		{
			name:    "sibling cleared with zero value",
			stored:  storedServerSettings,
			body:    `{"server":{"database":{"max_open_conns":0,"url":"********"}}}`,
			wantSub: "other fields of its block changed",
		},
		{
			name:    "sibling cleared with null",
			stored:  storedServerSettings,
			body:    `{"server":{"database":{"driver":null,"url":"********"}}}`,
			wantSub: "other fields of its block changed",
		},
		{
			name:    "sibling secret changed alongside masked secret",
			stored:  storedServerSettings,
			body:    `{"server":{"github_app":{"private_key":"********","webhook_secret":"new-webhook"}}}`,
			wantSub: "other fields of its block changed",
		},
		{
			name:    "sibling secret cleared alongside masked secret",
			stored:  storedServerSettings,
			body:    `{"server":{"github_app":{"private_key":"********","webhook_secret":""}}}`,
			wantSub: "other fields of its block changed",
		},
		{
			name:    "no stored secret",
			stored:  noSecretStored,
			body:    `{"server":{"database":{"url":"********"}}}`,
			wantSub: "no value is stored",
		},
		{
			name:    "stored secret is itself placeholder",
			stored:  corruptedStored,
			body:    `{"server":{"database":{"url":"********"}}}`,
			wantSub: "lost by an earlier save",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr, settingsPath := putFileModeServerConfig(t, tc.stored, tc.body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("PUT: status %d, want 400: %s", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), tc.wantSub) {
				t.Errorf("PUT body %q does not contain %q", rr.Body.String(), tc.wantSub)
			}
			data, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tc.stored {
				t.Errorf("settings.yaml changed by rejected PUT:\n%s", data)
			}
		})
	}
}

// restoreMaskedServerSecretsFile fails closed when a request carries a masked
// placeholder but its raw server object is missing or unreadable.
func TestRestoreMaskedServerSecretsFile_RejectsUnreadableRawServer(t *testing.T) {
	stored := &config.V1ServerConfig{Database: &config.V1DatabaseConfig{Driver: "postgres", URL: "real-url"}}
	for _, rs := range []json.RawMessage{nil, json.RawMessage(``), json.RawMessage(`null`), json.RawMessage(`[]`)} {
		incoming := &config.V1ServerConfig{Database: &config.V1DatabaseConfig{URL: maskedValue}}
		if err := restoreMaskedServerSecretsFile(incoming, stored, rs); err == nil {
			t.Errorf("rawServer %q: got nil, want error", rs)
		}
		if incoming.Database.URL != maskedValue {
			t.Errorf("rawServer %q: secret restored despite error: %q", rs, incoming.Database.URL)
		}
	}
}

// Partial updates to shared_dir_storage and project_storage are validated
// against the merged result rather than the partial request alone.
func TestHandlePutServerConfig_PartialStorageValidWhenMerged(t *testing.T) {
	storedSharedDir := storedServerSettings + `  shared_dir_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/shared
      shares:
        - id: s1
          server: 10.0.0.1
          export: /export
`
	t.Run("shared_dir_storage partial nfs mount_root", func(t *testing.T) {
		body := `{"server":{"shared_dir_storage":{"nfs":{"mount_root":"/mnt/other"}}}}`
		rr, settingsPath := putFileModeServerConfig(t, storedSharedDir, body)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
		}
		sd := readServerSection(t, settingsPath, "shared_dir_storage")
		if sd["backend"] != "nfs" {
			t.Errorf("shared_dir_storage.backend = %v, want nfs", sd["backend"])
		}
		nfs, _ := sd["nfs"].(map[string]interface{})
		if nfs["mount_root"] != "/mnt/other" {
			t.Errorf("shared_dir_storage.nfs.mount_root = %v, want /mnt/other", nfs["mount_root"])
		}
		if shares, _ := nfs["shares"].([]interface{}); len(shares) != 1 {
			t.Errorf("shared_dir_storage.nfs.shares = %v, want 1 kept share", nfs["shares"])
		}
	})

	t.Run("shared_dir_storage partial nfs subpath_root", func(t *testing.T) {
		body := `{"server":{"shared_dir_storage":{"nfs":{"subpath_root":"sub"}}}}`
		rr, settingsPath := putFileModeServerConfig(t, storedSharedDir, body)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
		}
		sd := readServerSection(t, settingsPath, "shared_dir_storage")
		nfs, _ := sd["nfs"].(map[string]interface{})
		if nfs["subpath_root"] != "sub" || nfs["mount_root"] != "/mnt/shared" {
			t.Errorf("shared_dir_storage.nfs = %v, want subpath_root=sub and kept mount_root", nfs)
		}
	})

	storedProjectStorage := storedServerSettings + `  project_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/project
      shares:
        - id: s1
          server: 10.0.0.1
          export: /export
`
	t.Run("project_storage partial nfs mount_root", func(t *testing.T) {
		body := `{"server":{"project_storage":{"nfs":{"mount_root":"/mnt/project2"}}}}`
		rr, settingsPath := putFileModeServerConfig(t, storedProjectStorage, body)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
		}
		ps := readServerSection(t, settingsPath, "project_storage")
		if ps["backend"] != "nfs" {
			t.Errorf("project_storage.backend = %v, want nfs", ps["backend"])
		}
		nfs, _ := ps["nfs"].(map[string]interface{})
		if nfs["mount_root"] != "/mnt/project2" {
			t.Errorf("project_storage.nfs.mount_root = %v, want /mnt/project2", nfs["mount_root"])
		}
	})
}

// Partial storage updates that leave the merged result invalid are still
// rejected with 422 without modifying settings.yaml.
func TestHandlePutServerConfig_PartialStorageInvalidWhenMerged(t *testing.T) {
	storedSharedDir := storedServerSettings + `  shared_dir_storage:
    backend: nfs
    nfs:
      mount_root: /mnt/shared
      shares:
        - id: s1
          server: 10.0.0.1
          export: /export
`
	cases := []struct {
		name string
		body string
	}{
		{
			name: "invalid subpath_root in partial nfs",
			body: `{"server":{"shared_dir_storage":{"nfs":{"subpath_root":"/abs"}}}}`,
		},
		{
			name: "clearing required mount_root",
			body: `{"server":{"shared_dir_storage":{"nfs":{"mount_root":""}}}}`,
		},
		{
			name: "adding conflicting project_storage alongside stored shared_dir_storage",
			body: `{"server":{"project_storage":{"backend":"local"}}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr, settingsPath := putFileModeServerConfig(t, storedSharedDir, tc.body)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("PUT: status %d, want 422: %s", rr.Code, rr.Body.String())
			}
			settingsErrorEntries(t, rr)
			data, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != storedSharedDir {
				t.Errorf("settings.yaml changed by rejected PUT:\n%s", data)
			}
		})
	}
}
