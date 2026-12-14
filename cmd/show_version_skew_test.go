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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func TestShowText_ReportedRuntimeDigestAndStartupWarnings(t *testing.T) {
	digest := "sha256:" + strings.Repeat("c", 64)
	info := hubAgentToAgentInfo(hubclient.Agent{
		ID:                  "agent-1",
		Slug:                "skew-agent",
		Name:                "skew-agent",
		Phase:               "running",
		Image:               "us-docker.pkg.dev/proj/scion-claude:latest",
		ReportedImageDigest: digest,
		ReportedRuntime: &api.AgentReportedRuntime{
			ImageVersion:     "v0.12.0",
			ImageRevision:    "1e823035",
			SciontoolVersion: "v0.12.1",
			Capabilities:     []string{"netns-setup"},
		},
		StartupWarnings: []string{
			"Broker did not advertise git-token-remote and SCION_GIT_TOKEN_REMOTE is unset; preserved existing git credential config",
		},
	})

	var buf bytes.Buffer
	if err := printAgentShowText(&buf, info, false); err != nil {
		t.Fatalf("printAgentShowText: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Image Digest:",
		digest,
		"Image Build:",
		"v0.12.0 (1e823035)",
		"Sciontool:",
		"v0.12.1",
		"Startup Warnings:",
		"Broker did not advertise git-token-remote",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("show output missing %q:\n%s", want, out)
		}
	}
}

func TestShowText_OmitsProvenanceAndStartupWarningsWhenEmpty(t *testing.T) {
	info := hubAgentToAgentInfo(hubclient.Agent{
		ID:    "agent-2",
		Slug:  "clean-agent",
		Name:  "clean-agent",
		Phase: "running",
		Image: "us-docker.pkg.dev/proj/scion-claude:v0.12.0",
	})

	var buf bytes.Buffer
	if err := printAgentShowText(&buf, info, false); err != nil {
		t.Fatalf("printAgentShowText: %v", err)
	}
	out := buf.String()
	for _, unwanted := range []string{"Image Digest:", "Image Build:", "Sciontool:", "Startup Warnings:"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("show output unexpectedly contained %q:\n%s", unwanted, out)
		}
	}
}
