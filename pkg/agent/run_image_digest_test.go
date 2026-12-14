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

package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

const testPinnedDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func startWithImageDigests(t *testing.T, opts api.StartOptions, tag string, digests map[string]string, runtimeName string, localImages map[string]bool) (string, []string) {
	t.Helper()
	var captured runtime.RunConfig
	var asked []string
	mockRT := &runtime.MockRuntime{
		NameFunc: func() string { return runtimeName },
		ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
			return []api.AgentInfo{}, nil
		},
		ImageExistsFunc: func(ctx context.Context, image string) (bool, error) {
			asked = append(asked, image)
			return localImages[image], nil
		},
		RunFunc: func(ctx context.Context, cfg runtime.RunConfig) (string, error) {
			captured = cfg
			return "mock-id", nil
		},
	}
	ctx := context.Background()
	if tag != "" || len(digests) > 0 {
		ctx = api.ContextWithHubAgentDefaults(ctx, &api.HubAgentDefaults{
			ImageTag:     tag,
			ImageDigests: digests,
		})
	}
	opts.BrokerMode = true
	opts.NoAuth = true
	if _, err := NewManager(mockRT).Start(ctx, opts); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	return captured.Image, asked
}

// TestStart_ImageDigestsApplied verifies broker-side HubAgentDefaults.ImageDigests
// resolution for harness-config and explicit images across :latest, untagged,
// explicit non-latest tag, user digest, non-bundled, and missing-from-manifest cases.
func TestStart_ImageDigestsApplied(t *testing.T) {
	digests := map[string]string{
		"scion-claude": testPinnedDigest,
		"scion-codex":  testPinnedDigest,
		"file-default": testPinnedDigest,
	}
	userDigest := "sha256:" + strings.Repeat("f", 64)

	tests := []struct {
		name, image, registry, explicit, tag string
		digests                              map[string]string
		want                                 string
	}{
		{
			name:    "latest pinned without registry",
			image:   "scion-claude:latest",
			digests: digests,
			want:    "scion-claude@" + testPinnedDigest,
		},
		{
			name:     "untagged pinned with registry",
			image:    "scion-claude",
			registry: "ghcr.io/org",
			digests:  digests,
			want:     "ghcr.io/org/scion-claude@" + testPinnedDigest,
		},
		{
			name:     "latest pinned with registry supersedes image_tag",
			image:    "scion-claude:latest",
			registry: "ghcr.io/org",
			tag:      "v0.3.0",
			digests:  digests,
			want:     "ghcr.io/org/scion-claude@" + testPinnedDigest,
		},
		{
			name:     "registry-qualified latest pinned",
			image:    "ghcr.io/org/scion-claude:latest",
			registry: "ghcr.io/org",
			digests:  digests,
			want:     "ghcr.io/org/scion-claude@" + testPinnedDigest,
		},
		{
			name:     "explicit non-latest tag preserved",
			image:    "scion-claude:v1.2.3",
			registry: "ghcr.io/org",
			tag:      "v0.3.0",
			digests:  digests,
			want:     "ghcr.io/org/scion-claude:v1.2.3",
		},
		{
			name:     "user digest preserved",
			image:    "scion-claude@" + userDigest,
			registry: "ghcr.io/org",
			digests:  digests,
			want:     "ghcr.io/org/scion-claude@" + userDigest,
		},
		{
			name:     "other FQ registry untouched",
			image:    "quay.io/x/scion-claude:latest",
			registry: "ghcr.io/org",
			digests:  digests,
			want:     "quay.io/x/scion-claude:latest",
		},
		{
			name:     "non-bundled image untouched even if in manifest",
			image:    "file-default:latest",
			registry: "ghcr.io/org",
			digests:  digests,
			want:     "ghcr.io/org/file-default:latest",
		},
		{
			name:     "bundled image missing from manifest falls back to image_tag",
			image:    "scion-gemini:latest",
			registry: "ghcr.io/org",
			tag:      "v0.3.0",
			digests:  digests,
			want:     "ghcr.io/org/scion-gemini:v0.3.0",
		},
		{
			name:     "explicit request image pinned",
			image:    "file-default:latest",
			explicit: "scion-codex:latest",
			registry: "ghcr.io/org",
			digests:  digests,
			want:     "ghcr.io/org/scion-codex@" + testPinnedDigest,
		},
		{
			name:     "hub-pinned explicit image is idempotent",
			image:    "file-default:latest",
			explicit: "ghcr.io/org/scion-codex@" + testPinnedDigest,
			registry: "ghcr.io/org",
			digests:  digests,
			want:     "ghcr.io/org/scion-codex@" + testPinnedDigest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(config.EnvImageRegistry, "")
			projectScionDir := imagePrecedenceFixture(t, "", imageTagSettings(tt.image, tt.registry))
			got, _ := startWithImageDigests(
				t,
				api.StartOptions{Name: "test-agent", ProjectPath: projectScionDir, Profile: "staging", Image: tt.explicit},
				tt.tag,
				tt.digests,
				"mock",
				nil,
			)
			if got != tt.want {
				t.Fatalf("image = %q, want %q", got, tt.want)
			}
		})
	}
}
