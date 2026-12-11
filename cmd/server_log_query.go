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
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/lokilog"
)

// Environment variables that select the hub's log query backend. They are
// read once at startup, like the Cloud Logging settings.
const (
	// envLogQueryBackend selects the backend: empty or "cloud_logging"
	// (Cloud Logging, when a GCP project ID is found) or "loki".
	envLogQueryBackend = "SCION_LOG_QUERY_BACKEND"
	// envLokiURL is Loki's base URL, for example http://loki:3100.
	envLokiURL = "SCION_LOKI_URL"
	// envLokiTenantID is sent as X-Scope-OrgID to a multi-tenant Loki.
	envLokiTenantID = "SCION_LOKI_TENANT_ID"
	// envLokiUsername and envLokiPassword are HTTP basic auth (Grafana
	// Cloud: the user ID and an access policy token).
	envLokiUsername = "SCION_LOKI_USERNAME"
	envLokiPassword = "SCION_LOKI_PASSWORD"
)

// logQueryConfigFromEnv reads the log query backend configuration through
// getenv. The Loki settings are read only when the backend is Loki.
func logQueryConfigFromEnv(getenv func(string) string) hub.LogQueryConfig {
	cfg := hub.LogQueryConfig{Backend: strings.TrimSpace(getenv(envLogQueryBackend))}
	if !strings.EqualFold(cfg.Backend, hub.LogBackendLoki) {
		return cfg
	}
	cfg.Loki = lokilog.Config{
		URL:      strings.TrimSpace(getenv(envLokiURL)),
		TenantID: strings.TrimSpace(getenv(envLokiTenantID)),
		Username: getenv(envLokiUsername),
		Password: getenv(envLokiPassword),
	}
	return cfg
}
