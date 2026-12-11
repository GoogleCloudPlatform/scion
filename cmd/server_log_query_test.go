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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/lokilog"
)

func TestLogQueryConfigFromEnv(t *testing.T) {
	lokiEnv := map[string]string{
		envLokiURL:      " http://loki:3100 ",
		envLokiTenantID: " tenant-a ",
		envLokiUsername: "123",
		envLokiPassword: "token",
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want hub.LogQueryConfig
	}{
		{name: "unset", env: lokiEnv, want: hub.LogQueryConfig{}},
		{
			name: "cloud logging ignores the Loki variables",
			env:  mergeLogQueryEnv(lokiEnv, map[string]string{envLogQueryBackend: "cloud_logging"}),
			want: hub.LogQueryConfig{Backend: "cloud_logging"},
		},
		{
			name: "loki",
			env:  mergeLogQueryEnv(lokiEnv, map[string]string{envLogQueryBackend: " LOKI "}),
			want: hub.LogQueryConfig{Backend: "LOKI", Loki: lokilog.Config{
				URL: "http://loki:3100", TenantID: "tenant-a", Username: "123", Password: "token",
			}},
		},
		{
			name: "unknown backend is passed through for the hub to refuse",
			env:  map[string]string{envLogQueryBackend: "elasticsearch"},
			want: hub.LogQueryConfig{Backend: "elasticsearch"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := logQueryConfigFromEnv(func(k string) string { return tc.env[k] })
			if got.Backend != tc.want.Backend || got.Loki.URL != tc.want.Loki.URL ||
				got.Loki.TenantID != tc.want.Loki.TenantID || got.Loki.Username != tc.want.Loki.Username ||
				got.Loki.Password != tc.want.Loki.Password {
				t.Fatalf("logQueryConfigFromEnv = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// mergeLogQueryEnv returns a copy of a with b's entries added.
func mergeLogQueryEnv(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
