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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubBrokerMappingSettings substitutes the global settings a joining broker
// reports its kubernetes_service_account_mappings from.
func stubBrokerMappingSettings(t *testing.T, vs *config.VersionedSettings, err error) {
	t.Helper()
	prev := loadBrokerMappingSettings
	t.Cleanup(func() { loadBrokerMappingSettings = prev })
	loadBrokerMappingSettings = func() (*config.VersionedSettings, error) { return vs, err }
}

func profileByName(t *testing.T, profiles []hubclient.BrokerProfile, name string) hubclient.BrokerProfile {
	t.Helper()
	for _, p := range profiles {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("profile %q not found", name)
	return hubclient.BrokerProfile{}
}

func TestBuildBrokerProfiles_ReportsSAMappings(t *testing.T) {
	stubBrokerMappingSettings(t, &config.VersionedSettings{
		Profiles: map[string]config.V1ProfileConfig{
			"gke":   {Runtime: "gke-entry", KubernetesServiceAccountMappings: map[string]string{"p@x.iam.gserviceaccount.com": "ksa-p"}},
			"empty": {Runtime: "k8s"},
			"local": {Runtime: "docker"},
		},
		Runtimes: map[string]config.V1RuntimeConfig{
			// A custom entry key whose type is kubernetes counts.
			"gke-entry": {Type: "kubernetes", KubernetesServiceAccountMappings: map[string]string{"r@x.iam.gserviceaccount.com": "ksa-r"}},
			"k8s":       {},
			"docker":    {},
		},
	}, nil)

	profiles := buildBrokerProfiles(&config.Settings{Profiles: map[string]config.ProfileConfig{
		"gke":     {Runtime: "gke-entry"},
		"empty":   {Runtime: "k8s"},
		"local":   {Runtime: "docker"},
		"missing": {Runtime: "k8s"}, // not in the global settings
	}})

	gke := profileByName(t, profiles, "gke")
	assert.True(t, gke.MappingsReported)
	assert.Equal(t, []hubclient.BrokerProfileSAMapping{
		{GSA: "p@x.iam.gserviceaccount.com"}, {GSA: "r@x.iam.gserviceaccount.com"},
	}, gke.ServiceAccountMappings, "profile mapping plus its runtime entry's")

	empty := profileByName(t, profiles, "empty")
	assert.True(t, empty.MappingsReported, "a Kubernetes profile reports, with nothing mapped")
	assert.Empty(t, empty.ServiceAccountMappings)

	local := profileByName(t, profiles, "local")
	assert.False(t, local.MappingsReported, "only Kubernetes profiles report")
	assert.False(t, profileByName(t, profiles, "missing").MappingsReported, "a profile the settings lack is unknown")

	// Wire shape: additive, omitempty fields.
	b, err := json.Marshal(gke)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"serviceAccountMappings":[{"gsa":"p@x.iam.gserviceaccount.com"}`)
	assert.Contains(t, string(b), `"mappingsReported":true`)
	b, err = json.Marshal(local)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "mappingsReported")
}

func TestBuildBrokerProfiles_UnreadableSettingsReportUnknown(t *testing.T) {
	stubBrokerMappingSettings(t, nil, errors.New("bad settings"))

	profiles := buildBrokerProfiles(&config.Settings{Profiles: map[string]config.ProfileConfig{"gke": {Runtime: "k8s"}}})
	gke := profileByName(t, profiles, "gke")
	assert.False(t, gke.MappingsReported, "unreadable settings must read as unknown, not as nothing mapped")
	assert.Empty(t, gke.ServiceAccountMappings)
	b, err := json.Marshal(gke)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "mappingsReported")
	assert.NotContains(t, string(b), "serviceAccountMappings")
}

func doctorSAMappingsServer(t *testing.T, items int, warnings []string) hubclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/gcp-service-accounts", r.URL.Path)
		assert.Equal(t, "project", r.URL.Query().Get("scope"))
		assert.Equal(t, "proj-1", r.URL.Query().Get("scopeId"))
		list := make([]hubclient.GCPServiceAccount, items)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": list, "warnings": warnings})
	}))
	t.Cleanup(srv.Close)
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	return c
}

func TestCheckDoctorSAMappings(t *testing.T) {
	t.Run("warn lists each unmapped account", func(t *testing.T) {
		c := doctorSAMappingsServer(t, 2, []string{"GCP service account a@x is not mapped"})
		res := checkDoctorSAMappings("http://hub", true, c, "proj-1")
		assert.Equal(t, "warn", res.Status)
		assert.Contains(t, res.Message, "1 of 2")
		assert.Contains(t, res.Message, "a@x is not mapped")
		assert.Contains(t, res.Remediation, "kubernetes_service_account_mappings")
	})
	t.Run("pass without warnings", func(t *testing.T) {
		c := doctorSAMappingsServer(t, 2, nil)
		res := checkDoctorSAMappings("http://hub", true, c, "proj-1")
		assert.Equal(t, "pass", res.Status)
	})
	t.Run("skips", func(t *testing.T) {
		assert.Equal(t, "skip", checkDoctorSAMappings("", true, nil, "proj-1").Status)
		assert.Equal(t, "skip", checkDoctorSAMappings("http://hub", false, nil, "proj-1").Status)
		assert.Equal(t, "skip", checkDoctorSAMappings("http://hub", true, nil, "proj-1").Status)
		c := doctorSAMappingsServer(t, 0, nil)
		assert.Equal(t, "skip", checkDoctorSAMappings("http://hub", true, c, "").Status)
	})
	t.Run("list error is a warning, never a failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":{"code":"internal","message":"boom"}}`, http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)
		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		res := checkDoctorSAMappings("http://hub", true, c, "proj-1")
		assert.Equal(t, "warn", res.Status)
	})
}

// captureStdoutStderr runs fn with os.Stdout and os.Stderr redirected and
// returns what each received.
func captureStdoutStderr(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	require.NoError(t, err)
	rErr, wErr, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout, os.Stderr = wOut, wErr
	outCh, errCh := make(chan string), make(chan string)
	go func() { b, _ := io.ReadAll(rOut); outCh <- string(b) }()
	go func() { b, _ := io.ReadAll(rErr); errCh <- string(b) }()
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	fn()
	_ = wOut.Close()
	_ = wErr.Close()
	return <-outCh, <-errCh
}

// The service-account commands print the Hub's warnings to stderr; with
// --json, stdout carries only the JSON document.
func TestProjectServiceAccountCommands_WarningsOnStderr(t *testing.T) {
	const warning = "GCP service account a@p.iam.gserviceaccount.com is not mapped"
	sa := map[string]interface{}{"id": "sa-1", "email": "a@p.iam.gserviceaccount.com", "warnings": []string{warning}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": []interface{}{sa}, "warnings": []string{warning}})
		case strings.HasSuffix(r.URL.Path, "/mint"):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(sa)
		case strings.HasSuffix(r.URL.Path, "/verify"):
			_ = json.NewEncoder(w).Encode(sa)
		default: // create
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(sa)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	prevResolve, prevFormat, prevListJSON := resolveProjectForSA, outputFormat, outputJSONFlag
	t.Cleanup(func() { resolveProjectForSA, outputFormat, outputJSONFlag = prevResolve, prevFormat, prevListJSON })
	resolveProjectForSA = func() (hubclient.Client, string, error) { return client, "proj-1", nil }

	cases := []struct {
		name string
		run  func() error
		json func(bool)
	}{
		{"add", func() error { return runSAAdd(nil, []string{"a@p.iam.gserviceaccount.com"}) }, func(b bool) { outputFormat = map[bool]string{true: "json", false: ""}[b] }},
		{"mint", func() error { return runSAMint(nil, nil) }, func(b bool) { outputFormat = map[bool]string{true: "json", false: ""}[b] }},
		{"verify", func() error { return runSAVerify(nil, []string{"sa-1"}) }, func(b bool) { outputFormat = map[bool]string{true: "json", false: ""}[b] }},
		{"list", func() error { return runSAList(nil, nil) }, func(b bool) { outputJSONFlag = b }},
	}
	for _, tc := range cases {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s json=%v", tc.name, asJSON), func(t *testing.T) {
				tc.json(asJSON)
				var runErr error
				stdout, stderr := captureStdoutStderr(t, func() { runErr = tc.run() })
				require.NoError(t, runErr, "warnings never fail the command")
				assert.Contains(t, stderr, "Warning: "+warning)
				assert.NotContains(t, stdout, "Warning: ")
				if asJSON {
					var v interface{}
					assert.NoError(t, json.Unmarshal([]byte(stdout), &v), "stdout must be one clean JSON document: %q", stdout)
				}
			})
		}
	}
}

type fakeSAMappingsHub struct {
	mu          sync.Mutex
	brokers     []hubclient.RuntimeBroker
	mappings    map[string]string
	revision    int64
	forceStatus int // if non-zero, PATCH returns this status
	requests    []string
	lastPatch   map[string]any
}

func (f *fakeSAMappingsHub) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
}

func (f *fakeSAMappingsHub) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeSAMappingsHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	w.Header().Set("Content-Type", "application/json")

	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/runtime-brokers" {
		name := r.URL.Query().Get("name")
		var matches []hubclient.RuntimeBroker
		for _, b := range f.brokers {
			if name == "" || strings.EqualFold(b.Name, name) {
				matches = append(matches, b)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"brokers": matches})
		return
	}

	if rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/runtime-brokers/"); ok {
		if brokerID, isSettings := strings.CutSuffix(rest, "/settings"); isSettings && brokerID != "" {
			f.mu.Lock()
			defer f.mu.Unlock()
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(hubclient.RuntimeBrokerSettings{
					BrokerID: brokerID,
					Revision: f.revision,
					Settings: hubclient.RuntimeBrokerSettingsValues{
						KubernetesServiceAccountMappings: cloneSAMappings(f.mappings),
					},
				})
				return
			case http.MethodPatch:
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":"invalid_request","message":"bad json"}}`))
					return
				}
				f.lastPatch = body
				if f.forceStatus != 0 {
					w.WriteHeader(f.forceStatus)
					_, _ = w.Write([]byte(`{"error":{"code":"revision_conflict","message":"revision mismatch"}}`))
					return
				}
				expRev, _ := body["expectedRevision"].(float64)
				if int64(expRev) != f.revision {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"error":{"code":"revision_conflict","message":"revision mismatch"}}`))
					return
				}
				if settingsObj, ok := body["settings"].(map[string]any); ok {
					if rawMap, ok := settingsObj["kubernetesServiceAccountMappings"]; ok {
						if rawMap == nil {
							f.mappings = nil
						} else if mm, ok := rawMap.(map[string]any); ok {
							next := make(map[string]string, len(mm))
							for k, v := range mm {
								next[k], _ = v.(string)
							}
							if len(next) == 0 {
								f.mappings = nil
							} else {
								f.mappings = next
							}
						}
					}
				}
				f.revision++
				_ = json.NewEncoder(w).Encode(hubclient.RuntimeBrokerSettings{
					BrokerID: brokerID,
					Revision: f.revision,
					Settings: hubclient.RuntimeBrokerSettingsValues{
						KubernetesServiceAccountMappings: cloneSAMappings(f.mappings),
					},
				})
				return
			}
		}

		if r.Method == http.MethodGet {
			for _, b := range f.brokers {
				if b.ID == rest {
					_ = json.NewEncoder(w).Encode(b)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"RuntimeBroker not found"}}`))
			return
		}
	}

	http.NotFound(w, r)
}

func cloneSAMappings(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func setupSAMappingsTest(t *testing.T, hub *fakeSAMappingsHub) hubclient.Client {
	t.Helper()
	hermeticCLIEnv(t)
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)

	workDir := t.TempDir()
	t.Chdir(workDir)
	t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
	t.Setenv("SCION_DEV_TOKEN", "scion_dev_test")

	origProjectPath := projectPath
	origOutputFormat := outputFormat
	origJSONFlag := outputJSONFlag
	origGlobal := globalMode
	origReplace := brokerSAMappingsReplace
	t.Cleanup(func() {
		projectPath = origProjectPath
		outputFormat = origOutputFormat
		outputJSONFlag = origJSONFlag
		globalMode = origGlobal
		brokerSAMappingsReplace = origReplace
	})
	projectPath = ""
	outputFormat = ""
	outputJSONFlag = false
	globalMode = true
	brokerSAMappingsReplace = false

	client, err := hubclient.New(srv.URL, hubclient.WithBearerToken("scion_dev_test"))
	require.NoError(t, err)
	return client
}

func TestBrokerSAMappings_List(t *testing.T) {
	const brokerID = "11111111-1111-4111-8111-111111111111"
	const gsaA = "alpha@my-proj.iam.gserviceaccount.com"
	const gsaB = "beta@my-proj.iam.gserviceaccount.com"

	t.Run("sorted table output", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers: []hubclient.RuntimeBroker{
				{ID: brokerID, Name: "k8s-prod"},
			},
			mappings: map[string]string{
				gsaB: "beta-ksa",
				gsaA: "alpha-ksa",
			},
			revision: 3,
		}
		client := setupSAMappingsTest(t, hub)

		var buf bytes.Buffer
		err := runBrokerSAMappingsListWithClient(context.Background(), &buf, client, "k8s-prod")
		require.NoError(t, err)

		out := buf.String()
		assert.Contains(t, out, "GSA EMAIL")
		assert.Contains(t, out, "KSA NAME")
		idxA := strings.Index(out, gsaA)
		idxB := strings.Index(out, gsaB)
		assert.Greater(t, idxA, 0)
		assert.Greater(t, idxB, idxA, "output should be sorted by GSA email")
		assert.Contains(t, out, "alpha-ksa")
		assert.Contains(t, out, "beta-ksa")
	})

	t.Run("empty message", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:  []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			revision: 0,
		}
		client := setupSAMappingsTest(t, hub)

		var buf bytes.Buffer
		err := runBrokerSAMappingsListWithClient(context.Background(), &buf, client, brokerID)
		require.NoError(t, err)
		assert.Equal(t, "No Hub-managed Kubernetes ServiceAccount mappings configured.\n", buf.String())
	})

	t.Run("json output", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:  []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			mappings: map[string]string{gsaA: "alpha-ksa"},
			revision: 5,
		}
		client := setupSAMappingsTest(t, hub)
		outputJSONFlag = true

		var buf bytes.Buffer
		err := runBrokerSAMappingsListWithClient(context.Background(), &buf, client, "k8s-prod")
		require.NoError(t, err)

		var parsed brokerSAMappingsJSONOutput
		require.NoError(t, json.Unmarshal(buf.Bytes(), &parsed))
		assert.Equal(t, brokerID, parsed.BrokerID)
		assert.Equal(t, int64(5), parsed.Revision)
		assert.Equal(t, map[string]string{gsaA: "alpha-ksa"}, parsed.KubernetesServiceAccountMappings)
	})
}

func TestBrokerSAMappings_Set(t *testing.T) {
	const brokerID = "11111111-1111-4111-8111-111111111111"
	const gsaA = "alpha@my-proj.iam.gserviceaccount.com"
	const gsaB = "beta@my-proj.iam.gserviceaccount.com"

	t.Run("merges onto existing mappings", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:  []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			mappings: map[string]string{gsaA: "alpha-ksa"},
			revision: 2,
		}
		client := setupSAMappingsTest(t, hub)
		outputJSONFlag = true

		var buf bytes.Buffer
		err := runBrokerSAMappingsSetWithClient(context.Background(), &buf, client, "k8s-prod", map[string]string{gsaB: "beta-ksa"}, false)
		require.NoError(t, err)

		var parsed brokerSAMappingsJSONOutput
		require.NoError(t, json.Unmarshal(buf.Bytes(), &parsed))
		assert.Equal(t, int64(3), parsed.Revision)
		assert.Equal(t, map[string]string{gsaA: "alpha-ksa", gsaB: "beta-ksa"}, parsed.KubernetesServiceAccountMappings)
		assert.Equal(t, float64(2), hub.lastPatch["expectedRevision"])
	})

	t.Run("replace flag replaces entire map", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:  []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			mappings: map[string]string{gsaA: "alpha-ksa"},
			revision: 4,
		}
		client := setupSAMappingsTest(t, hub)
		outputJSONFlag = true

		var buf bytes.Buffer
		err := runBrokerSAMappingsSetWithClient(context.Background(), &buf, client, "k8s-prod", map[string]string{gsaB: "beta-ksa"}, true)
		require.NoError(t, err)

		var parsed brokerSAMappingsJSONOutput
		require.NoError(t, json.Unmarshal(buf.Bytes(), &parsed))
		assert.Equal(t, int64(5), parsed.Revision)
		assert.Equal(t, map[string]string{gsaB: "beta-ksa"}, parsed.KubernetesServiceAccountMappings)
	})

	t.Run("local validation errors before network calls", func(t *testing.T) {
		cases := []struct {
			name    string
			args    []string
			wantErr string
		}{
			{
				name:    "missing equals",
				args:    []string{"k8s-prod", "alpha@my-proj.iam.gserviceaccount.com"},
				wantErr: "expected <gsa-email>=<ksa-name>",
			},
			{
				name:    "duplicate GSA key in args",
				args:    []string{"k8s-prod", gsaA + "=ksa-1", gsaA + "=ksa-2"},
				wantErr: "duplicate GSA email",
			},
			{
				name:    "uppercase GSA email",
				args:    []string{"k8s-prod", "Alpha@my-proj.iam.gserviceaccount.com=alpha-ksa"},
				wantErr: "well-formed, lowercase GCP service account email",
			},
			{
				name:    "invalid KSA name",
				args:    []string{"k8s-prod", gsaA + "=Invalid_KSA"},
				wantErr: "not a valid Kubernetes ServiceAccount name",
			},
			{
				name:    "empty KSA name",
				args:    []string{"k8s-prod", gsaA + "="},
				wantErr: "not a valid Kubernetes ServiceAccount name",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				hub := &fakeSAMappingsHub{
					brokers: []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
				}
				_ = setupSAMappingsTest(t, hub)

				cmd := &cobra.Command{}
				cmd.SetContext(context.Background())
				var buf bytes.Buffer
				cmd.SetOut(&buf)

				err := runBrokerSAMappingsSet(cmd, tc.args)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Empty(t, hub.recorded(), "local validation must fail before any Hub HTTP call")
			})
		}
	})

	t.Run("409 conflict error", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:     []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			revision:    7,
			forceStatus: http.StatusConflict,
		}
		client := setupSAMappingsTest(t, hub)

		var buf bytes.Buffer
		err := runBrokerSAMappingsSetWithClient(context.Background(), &buf, client, "k8s-prod", map[string]string{gsaA: "alpha-ksa"}, false)
		require.Error(t, err)
		assert.Equal(t, brokerSettingsConflictMessage, err.Error())
	})
}

func TestBrokerSAMappings_Unset(t *testing.T) {
	const brokerID = "11111111-1111-4111-8111-111111111111"
	const gsaA = "alpha@my-proj.iam.gserviceaccount.com"
	const gsaB = "beta@my-proj.iam.gserviceaccount.com"

	t.Run("removes specified key", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:  []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			mappings: map[string]string{gsaA: "alpha-ksa", gsaB: "beta-ksa"},
			revision: 3,
		}
		client := setupSAMappingsTest(t, hub)
		outputJSONFlag = true

		var buf bytes.Buffer
		err := runBrokerSAMappingsUnsetWithClient(context.Background(), &buf, client, "k8s-prod", []string{gsaA})
		require.NoError(t, err)

		var parsed brokerSAMappingsJSONOutput
		require.NoError(t, json.Unmarshal(buf.Bytes(), &parsed))
		assert.Equal(t, int64(4), parsed.Revision)
		assert.Equal(t, map[string]string{gsaB: "beta-ksa"}, parsed.KubernetesServiceAccountMappings)
	})

	t.Run("missing key returns error without PATCH", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:  []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			mappings: map[string]string{gsaA: "alpha-ksa"},
			revision: 3,
		}
		client := setupSAMappingsTest(t, hub)

		var buf bytes.Buffer
		err := runBrokerSAMappingsUnsetWithClient(context.Background(), &buf, client, "k8s-prod", []string{gsaB})
		require.Error(t, err)
		assert.Contains(t, err.Error(), gsaB)
		assert.Nil(t, hub.lastPatch, "missing key should not send PATCH")
	})

	t.Run("409 conflict error", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:     []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			mappings:    map[string]string{gsaA: "alpha-ksa"},
			revision:    3,
			forceStatus: http.StatusConflict,
		}
		client := setupSAMappingsTest(t, hub)

		var buf bytes.Buffer
		err := runBrokerSAMappingsUnsetWithClient(context.Background(), &buf, client, "k8s-prod", []string{gsaA})
		require.Error(t, err)
		assert.Equal(t, brokerSettingsConflictMessage, err.Error())
	})
}

func TestBrokerSAMappings_Clear(t *testing.T) {
	const brokerID = "11111111-1111-4111-8111-111111111111"
	const gsaA = "alpha@my-proj.iam.gserviceaccount.com"

	t.Run("clears all mappings", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:  []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			mappings: map[string]string{gsaA: "alpha-ksa"},
			revision: 6,
		}
		client := setupSAMappingsTest(t, hub)

		var buf bytes.Buffer
		err := runBrokerSAMappingsClearWithClient(context.Background(), &buf, client, "k8s-prod")
		require.NoError(t, err)
		assert.Contains(t, buf.String(), "Cleared Hub-managed Kubernetes ServiceAccount mappings")
		assert.Empty(t, hub.mappings)
		assert.Equal(t, float64(6), hub.lastPatch["expectedRevision"])
		settingsBody, ok := hub.lastPatch["settings"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, map[string]any{}, settingsBody["kubernetesServiceAccountMappings"])
	})

	t.Run("json output", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:  []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			mappings: map[string]string{gsaA: "alpha-ksa"},
			revision: 6,
		}
		client := setupSAMappingsTest(t, hub)
		outputJSONFlag = true

		var buf bytes.Buffer
		err := runBrokerSAMappingsClearWithClient(context.Background(), &buf, client, "k8s-prod")
		require.NoError(t, err)

		var parsed brokerSAMappingsJSONOutput
		require.NoError(t, json.Unmarshal(buf.Bytes(), &parsed))
		assert.Equal(t, brokerID, parsed.BrokerID)
		assert.Equal(t, int64(7), parsed.Revision)
		assert.NotNil(t, parsed.KubernetesServiceAccountMappings)
		assert.Empty(t, parsed.KubernetesServiceAccountMappings)
	})

	t.Run("409 conflict error", func(t *testing.T) {
		hub := &fakeSAMappingsHub{
			brokers:     []hubclient.RuntimeBroker{{ID: brokerID, Name: "k8s-prod"}},
			revision:    6,
			forceStatus: http.StatusConflict,
		}
		client := setupSAMappingsTest(t, hub)

		var buf bytes.Buffer
		err := runBrokerSAMappingsClearWithClient(context.Background(), &buf, client, "k8s-prod")
		require.Error(t, err)
		assert.Equal(t, brokerSettingsConflictMessage, err.Error())
	})
}

func TestBrokerSAMappings_Gates(t *testing.T) {
	for _, path := range []string{
		"runtime-broker.sa-mappings",
		"runtime-broker.sa-mappings.list",
		"runtime-broker.sa-mappings.set",
		"runtime-broker.sa-mappings.unset",
		"runtime-broker.sa-mappings.clear",
	} {
		assert.False(t, agentAllowed[path], "%s must not be in agentAllowed", path)
		assert.False(t, windowsAllowed[path], "%s must not be in windowsAllowed", path)
	}
}

func TestRunHubBrokersInfo_KSAMappingsSummary(t *testing.T) {
	const brokerID = "33333333-3333-4333-8333-333333333333"

	makeServer := func(t *testing.T, targetType string, settingsStatus int, mappings map[string]string) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/runtime-brokers/" + brokerID:
				_ = json.NewEncoder(w).Encode(hubclient.RuntimeBroker{
					ID:     brokerID,
					Name:   "k8s-broker",
					Status: "online",
					RuntimeTarget: &api.RuntimeTargetDescriptor{
						ID:   "target-1",
						Type: targetType,
					},
				})
			case "/api/v1/runtime-brokers/" + brokerID + "/projects":
				_ = json.NewEncoder(w).Encode(hubclient.ListBrokerProjectsResponse{})
			case "/api/v1/runtime-brokers/" + brokerID + "/settings":
				if settingsStatus != http.StatusOK {
					w.WriteHeader(settingsStatus)
					_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"denied"}}`))
					return
				}
				_ = json.NewEncoder(w).Encode(hubclient.RuntimeBrokerSettings{
					BrokerID: brokerID,
					Revision: 2,
					Settings: hubclient.RuntimeBrokerSettingsValues{
						KubernetesServiceAccountMappings: mappings,
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
	}

	setupEnv := func(t *testing.T, url string) {
		t.Helper()
		hermeticCLIEnv(t)
		workDir := t.TempDir()
		t.Chdir(workDir)
		t.Setenv("SCION_HUB_ENDPOINT", url)
		t.Setenv("SCION_DEV_TOKEN", "scion_dev_test")

		origProjectPath := projectPath
		origOutputFormat := outputFormat
		origJSONFlag := outputJSONFlag
		origGlobal := globalMode
		t.Cleanup(func() {
			projectPath = origProjectPath
			outputFormat = origOutputFormat
			outputJSONFlag = origJSONFlag
			globalMode = origGlobal
		})
		projectPath = ""
		outputFormat = ""
		outputJSONFlag = false
		globalMode = true
	}

	t.Run("prints KSA Mappings count for Kubernetes broker", func(t *testing.T) {
		srv := makeServer(t, config.RuntimeTargetTypeKubernetes, http.StatusOK, map[string]string{
			"a@proj.iam.gserviceaccount.com": "ksa-a",
			"b@proj.iam.gserviceaccount.com": "ksa-b",
		})
		defer srv.Close()
		setupEnv(t, srv.URL)

		var runErr error
		out := captureStdout(t, func() {
			runErr = runHubBrokersInfo(hubBrokersInfoCmd, []string{brokerID})
		})
		require.NoError(t, runErr)
		assert.Contains(t, out, "KSA Mappings: 2 Hub-managed")
	})

	t.Run("omits KSA Mappings on settings error without failing info", func(t *testing.T) {
		srv := makeServer(t, config.RuntimeTargetTypeKubernetes, http.StatusForbidden, nil)
		defer srv.Close()
		setupEnv(t, srv.URL)

		var runErr error
		out := captureStdout(t, func() {
			runErr = runHubBrokersInfo(hubBrokersInfoCmd, []string{brokerID})
		})
		require.NoError(t, runErr)
		assert.NotContains(t, out, "KSA Mappings:")
	})

	t.Run("omits KSA Mappings for Docker broker", func(t *testing.T) {
		srv := makeServer(t, config.RuntimeTargetTypeDocker, http.StatusOK, nil)
		defer srv.Close()
		setupEnv(t, srv.URL)

		var runErr error
		out := captureStdout(t, func() {
			runErr = runHubBrokersInfo(hubBrokersInfoCmd, []string{brokerID})
		})
		require.NoError(t, runErr)
		assert.NotContains(t, out, "KSA Mappings:")
	})
}
