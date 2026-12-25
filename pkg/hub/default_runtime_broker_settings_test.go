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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlv3 "gopkg.in/yaml.v3"
)

type defaultBrokerLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *defaultBrokerLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *defaultBrokerLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureDefaultBrokerSlog(t *testing.T) *defaultBrokerLogBuf {
	t.Helper()
	buf := &defaultBrokerLogBuf{}
	origSlog := slog.Default()
	origLogWriter := log.Default().Writer()
	origLogFlags := log.Default().Flags()

	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.Default().SetOutput(origLogWriter)
		log.Default().SetFlags(origLogFlags)
	})
	return buf
}

func readDefaultBrokerSettingsYAML(t *testing.T, path string) map[string]interface{} {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var m map[string]interface{}
	require.NoError(t, yamlv3.Unmarshal(data, &m))
	return m
}

func newDefaultBrokerTestBrokers(t *testing.T, s store.Store, prefix string) (legacy, flatDocker, flatK8s, flatCloudRun *store.RuntimeBroker) {
	t.Helper()
	ctx := context.Background()
	legacy = &store.RuntimeBroker{
		ID:     tid(prefix + "-legacy"),
		Name:   "Legacy Broker " + prefix,
		Slug:   "legacy-broker-" + prefix,
		Status: store.BrokerStatusOnline,
	}
	flatDocker = &store.RuntimeBroker{
		ID:     tid(prefix + "-flat-docker"),
		Name:   "Flat Docker " + prefix,
		Slug:   "flat-docker-" + prefix,
		Status: store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{
			ID:          tid(prefix + "-rt-docker"),
			Type:        "docker",
			DisplayName: "Docker",
		},
	}
	flatK8s = &store.RuntimeBroker{
		ID:     tid(prefix + "-flat-k8s"),
		Name:   "Flat K8s " + prefix,
		Slug:   "flat-k8s-" + prefix,
		Status: store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{
			ID:          tid(prefix + "-rt-k8s"),
			Type:        "kubernetes",
			DisplayName: "Kubernetes",
		},
	}
	flatCloudRun = &store.RuntimeBroker{
		ID:     tid(prefix + "-flat-cr"),
		Name:   "Flat CloudRun " + prefix,
		Slug:   "flat-cr-" + prefix,
		Status: store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{
			ID:          tid(prefix + "-rt-cr"),
			Type:        "cloudrun",
			DisplayName: "Cloud Run",
		},
	}
	for _, b := range []*store.RuntimeBroker{legacy, flatDocker, flatK8s, flatCloudRun} {
		require.NoError(t, s.CreateRuntimeBroker(ctx, b))
	}
	return legacy, flatDocker, flatK8s, flatCloudRun
}

func TestDefaultRuntimeBroker_SaveValidation_DBMode(t *testing.T) {
	srv, s := testServer(t)
	ops := NewOperationalSettings(s, koanf.New("."), koanf.New("."))
	ops.server = srv
	srv.SetOperationalSettings(ops)

	legacy, flatDocker, flatK8s, flatCloudRun := newDefaultBrokerTestBrokers(t, s, "dbval")

	put := func(body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body), ops)
		return rr
	}
	storedDefault := func() string {
		row, err := s.GetHubSetting(context.Background(), "agent_defaults")
		require.NoError(t, err)
		var doc map[string]string
		require.NoError(t, json.Unmarshal(row.Value, &doc))
		return doc["default_runtime_broker"]
	}

	// Valid broker by ID -> accepted and stored as canonical ID.
	rr := put(fmt.Sprintf(`{"default_runtime_broker":%q}`, legacy.ID))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, legacy.ID, storedDefault())
	assert.Equal(t, legacy.ID, srv.hubAgentDefaults().DefaultRuntimeBroker)

	// Valid broker by Name (case-insensitive) -> normalized to broker.ID.
	rr = put(fmt.Sprintf(`{"default_runtime_broker":"  LEGACY BROKER DBVAL  "}`))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, legacy.ID, storedDefault())

	// Valid broker by Slug (case-insensitive) -> normalized to broker.ID.
	rr = put(fmt.Sprintf(`{"default_runtime_broker":"LEGACY-BROKER-DBVAL"}`))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, legacy.ID, storedDefault())

	// Unknown broker -> 422 field error on default_runtime_broker.
	rr = put(`{"default_runtime_broker":"no-such-broker"}`)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	var errResp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
	errObj, _ := errResp["error"].(map[string]any)
	require.NotNil(t, errObj)
	details, _ := errObj["details"].(map[string]any)
	require.NotNil(t, details)
	assert.Equal(t, "default_runtime_broker", details["field"])
	assert.Equal(t, legacy.ID, storedDefault(), "rejected save must not overwrite stored value")

	// Graduated flat Docker & Kubernetes brokers -> accepted.
	rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, flatDocker.Slug))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, flatDocker.ID, storedDefault())

	rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, flatK8s.Name))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, flatK8s.ID, storedDefault())

	// Flat cloudrun broker with hub.flat_cloudrun_target off -> 412 experiment_disabled.
	setExperimentOverrides(t, srv, map[string]bool{experiments.FlatCloudRunTarget: false})
	rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, flatCloudRun.ID))
	require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
	var expResp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &expResp))
	assert.Equal(t, ErrCodeExperimentDisabled, expResp.Error.Code)
	assert.Equal(t, flatK8s.ID, storedDefault())

	// Flat cloudrun broker with hub.flat_cloudrun_target enabled -> accepted.
	setExperimentOverrides(t, srv, map[string]bool{experiments.FlatCloudRunTarget: true})
	rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, flatCloudRun.Slug))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, flatCloudRun.ID, storedDefault())

	// Clearing with "", whitespace, and null -> all accepted without lookup.
	for _, clearBody := range []string{
		`{"default_runtime_broker":""}`,
		`{"default_runtime_broker":"   "}`,
		`{"default_runtime_broker":null}`,
	} {
		// Seed a valid broker first so each clear proves removal.
		rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, legacy.ID))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		require.Equal(t, legacy.ID, storedDefault())

		rr = put(clearBody)
		require.Equal(t, http.StatusOK, rr.Code, "clear body %s: %s", clearBody, rr.Body.String())
		assert.Empty(t, storedDefault(), "clear body %s must clear DB row", clearBody)
		assert.Empty(t, srv.hubAgentDefaults().DefaultRuntimeBroker, "clear body %s must clear snapshot", clearBody)
	}
}

func TestDefaultRuntimeBroker_SaveValidation_FileMode(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o700))
	settingsPath := filepath.Join(scionDir, "settings.yaml")
	require.NoError(t, os.WriteFile(settingsPath, []byte("schema_version: \"1\"\ndefault_timezone: UTC\n"), 0o600))

	srv, s := testServer(t)
	srv.config.ConfigPath = scionDir

	legacy, flatDocker, flatK8s, flatCloudRun := newDefaultBrokerTestBrokers(t, s, "fileval")

	put := func(body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		srv.handlePutServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
		return rr
	}

	// Valid broker by ID -> accepted and stored as canonical ID.
	rr := put(fmt.Sprintf(`{"default_runtime_broker":%q}`, legacy.ID))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, legacy.ID, readDefaultBrokerSettingsYAML(t, settingsPath)["default_runtime_broker"])
	assert.Equal(t, legacy.ID, srv.hubAgentDefaults().DefaultRuntimeBroker)

	// Valid broker by Name (case-insensitive) -> normalized to broker.ID.
	rr = put(`{"default_runtime_broker":"legacy broker fileval"}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, legacy.ID, readDefaultBrokerSettingsYAML(t, settingsPath)["default_runtime_broker"])

	// Valid broker by Slug (case-insensitive) -> normalized to broker.ID.
	rr = put(`{"default_runtime_broker":"LEGACY-BROKER-FILEVAL"}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, legacy.ID, readDefaultBrokerSettingsYAML(t, settingsPath)["default_runtime_broker"])

	// Unknown broker -> 422 field error on default_runtime_broker.
	rr = put(`{"default_runtime_broker":"missing-file-broker"}`)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	var errResp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
	errObj, _ := errResp["error"].(map[string]any)
	details, _ := errObj["details"].(map[string]any)
	assert.Equal(t, "default_runtime_broker", details["field"])
	assert.Equal(t, legacy.ID, readDefaultBrokerSettingsYAML(t, settingsPath)["default_runtime_broker"])

	// Flat Docker & Kubernetes brokers -> accepted.
	rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, flatDocker.Slug))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, flatDocker.ID, readDefaultBrokerSettingsYAML(t, settingsPath)["default_runtime_broker"])

	rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, flatK8s.Name))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, flatK8s.ID, readDefaultBrokerSettingsYAML(t, settingsPath)["default_runtime_broker"])

	// Flat cloudrun broker with experiment off -> 412; enabled -> 200.
	setExperimentOverrides(t, srv, map[string]bool{experiments.FlatCloudRunTarget: false})
	rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, flatCloudRun.ID))
	require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
	assert.Equal(t, flatK8s.ID, readDefaultBrokerSettingsYAML(t, settingsPath)["default_runtime_broker"])

	setExperimentOverrides(t, srv, map[string]bool{experiments.FlatCloudRunTarget: true})
	rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, flatCloudRun.ID))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, flatCloudRun.ID, readDefaultBrokerSettingsYAML(t, settingsPath)["default_runtime_broker"])

	// Clearing with "", whitespace, and null -> all remove key from settings.yaml and clear snapshot.
	for _, clearBody := range []string{
		`{"default_runtime_broker":""}`,
		`{"default_runtime_broker":"   "}`,
		`{"default_runtime_broker":null}`,
	} {
		rr = put(fmt.Sprintf(`{"default_runtime_broker":%q}`, legacy.ID))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		require.Equal(t, legacy.ID, readDefaultBrokerSettingsYAML(t, settingsPath)["default_runtime_broker"])

		rr = put(clearBody)
		require.Equal(t, http.StatusOK, rr.Code, "clear body %s: %s", clearBody, rr.Body.String())
		raw := readDefaultBrokerSettingsYAML(t, settingsPath)
		assert.NotContains(t, raw, "default_runtime_broker", "clear body %s must remove key", clearBody)
		assert.Equal(t, "UTC", raw["default_timezone"], "unrelated keys are kept")
		assert.Empty(t, srv.hubAgentDefaults().DefaultRuntimeBroker, "clear body %s must clear snapshot", clearBody)
	}
}

func TestDeleteRuntimeBroker_ClearsHubDefault_DBMode(t *testing.T) {
	cases := []struct {
		name     string
		origin   string
		matchRef func(b *store.RuntimeBroker) string
	}{
		{name: "managed_by_id", origin: "managed", matchRef: func(b *store.RuntimeBroker) string { return b.ID }},
		{name: "managed_by_name", origin: "managed", matchRef: func(b *store.RuntimeBroker) string { return "DELETE TARGET BROKER" }},
		{name: "managed_by_slug", origin: "managed", matchRef: func(b *store.RuntimeBroker) string { return "DELETE-TARGET-BROKER" }},
		{name: "seeded_by_id", origin: "seeded", matchRef: func(b *store.RuntimeBroker) string { return b.ID }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s := testServer(t)
			ops := NewOperationalSettings(s, koanf.New("."), koanf.New("."))
			ops.server = srv
			srv.SetOperationalSettings(ops)

			ctx := context.Background()
			broker := &store.RuntimeBroker{
				ID:     tid("del-db-" + tc.name),
				Name:   "Delete Target Broker",
				Slug:   "delete-target-broker",
				Status: store.BrokerStatusOnline,
			}
			require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

			doc, err := json.Marshal(map[string]string{
				"default_runtime_broker": tc.matchRef(broker),
				"default_model":          "keep-model",
			})
			require.NoError(t, err)
			_, err = s.UpsertHubSetting(ctx, "agent_defaults", doc, "admin@example.com", 0, tc.origin)
			require.NoError(t, err)
			_, err = ops.Refresh(ctx)
			require.NoError(t, err)
			ApplySnapshot(srv, ops.Snapshot())
			require.Equal(t, tc.matchRef(broker), srv.hubAgentDefaults().DefaultRuntimeBroker)

			logs := captureDefaultBrokerSlog(t)
			rec := doRequest(t, srv, http.MethodDelete, "/api/v1/runtime-brokers/"+broker.ID, nil)
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

			row, err := s.GetHubSetting(ctx, "agent_defaults")
			require.NoError(t, err)
			var after map[string]string
			require.NoError(t, json.Unmarshal(row.Value, &after))
			assert.Empty(t, after["default_runtime_broker"], "default_runtime_broker must be cleared in DB")
			assert.Equal(t, "keep-model", after["default_model"], "other agent_defaults keys must be preserved")
			assert.Empty(t, srv.hubAgentDefaults().DefaultRuntimeBroker, "in-memory snapshot must be refreshed")
			assert.Contains(t, logs.String(), "Cleared agent_defaults.default_runtime_broker because its runtime broker was deleted")
		})
	}

	t.Run("deleting_different_broker_leaves_hub_default_untouched", func(t *testing.T) {
		srv, s := testServer(t)
		ops := NewOperationalSettings(s, koanf.New("."), koanf.New("."))
		ops.server = srv
		srv.SetOperationalSettings(ops)

		ctx := context.Background()
		keepBroker := &store.RuntimeBroker{ID: tid("del-db-keep"), Name: "Keep Broker", Slug: "keep-broker", Status: store.BrokerStatusOnline}
		otherBroker := &store.RuntimeBroker{ID: tid("del-db-other"), Name: "Other Broker", Slug: "other-broker", Status: store.BrokerStatusOnline}
		require.NoError(t, s.CreateRuntimeBroker(ctx, keepBroker))
		require.NoError(t, s.CreateRuntimeBroker(ctx, otherBroker))

		doc, err := json.Marshal(map[string]string{"default_runtime_broker": keepBroker.ID})
		require.NoError(t, err)
		_, err = s.UpsertHubSetting(ctx, "agent_defaults", doc, "admin@example.com", 0, "managed")
		require.NoError(t, err)
		_, err = ops.Refresh(ctx)
		require.NoError(t, err)
		ApplySnapshot(srv, ops.Snapshot())

		rec := doRequest(t, srv, http.MethodDelete, "/api/v1/runtime-brokers/"+otherBroker.ID, nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

		row, err := s.GetHubSetting(ctx, "agent_defaults")
		require.NoError(t, err)
		var after map[string]string
		require.NoError(t, json.Unmarshal(row.Value, &after))
		assert.Equal(t, keepBroker.ID, after["default_runtime_broker"])
		assert.Equal(t, keepBroker.ID, srv.hubAgentDefaults().DefaultRuntimeBroker)
	})
}

func TestDeleteRuntimeBroker_ClearsHubDefault_FileMode(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	scionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o700))
	settingsPath := filepath.Join(scionDir, "settings.yaml")

	srv, s := testServer(t)
	srv.config.ConfigPath = scionDir

	ctx := context.Background()
	broker := &store.RuntimeBroker{
		ID:     tid("del-file-b1"),
		Name:   "File Broker",
		Slug:   "file-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	initial := fmt.Sprintf("schema_version: \"1\"\ndefault_runtime_broker: %q\ndefault_timezone: UTC\n", broker.ID)
	require.NoError(t, os.WriteFile(settingsPath, []byte(initial), 0o600))
	srv.reloadSettings()
	require.Equal(t, broker.ID, srv.hubAgentDefaults().DefaultRuntimeBroker)

	logs := captureDefaultBrokerSlog(t)
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/runtime-brokers/"+broker.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	raw := readDefaultBrokerSettingsYAML(t, settingsPath)
	assert.NotContains(t, raw, "default_runtime_broker")
	assert.Equal(t, "UTC", raw["default_timezone"])
	assert.Empty(t, srv.hubAgentDefaults().DefaultRuntimeBroker)
	assert.Contains(t, logs.String(), "Cleared agent_defaults.default_runtime_broker because its runtime broker was deleted")
}

func TestDeleteRuntimeBroker_EnvLockedHubDefault_WarnsAndSucceeds(t *testing.T) {
	for _, envVar := range []string{"SCION_SEED_DEFAULT_RUNTIME_BROKER", "SCION_SERVER_DEFAULT_RUNTIME_BROKER"} {
		t.Run(envVar, func(t *testing.T) {
			srv, s := testServer(t)
			ops := NewOperationalSettings(s, koanf.New("."), koanf.New("."))
			ops.server = srv
			srv.SetOperationalSettings(ops)

			ctx := context.Background()
			broker := &store.RuntimeBroker{
				ID:     tid("del-env-" + envVar),
				Name:   "Env Locked Broker",
				Slug:   "env-locked-broker",
				Status: store.BrokerStatusOnline,
			}
			require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

			t.Setenv(envVar, broker.ID)
			doc, err := json.Marshal(map[string]string{"default_runtime_broker": broker.ID})
			require.NoError(t, err)
			_, err = s.UpsertHubSetting(ctx, "agent_defaults", doc, "admin@example.com", 0, "seeded")
			require.NoError(t, err)
			_, err = ops.Refresh(ctx)
			require.NoError(t, err)
			ApplySnapshot(srv, ops.Snapshot())

			logs := captureDefaultBrokerSlog(t)
			rec := doRequest(t, srv, http.MethodDelete, "/api/v1/runtime-brokers/"+broker.ID, nil)
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

			assert.Contains(t, logs.String(), "Deleted runtime broker is still referenced by env-locked agent_defaults.default_runtime_broker")
		})
	}
}
