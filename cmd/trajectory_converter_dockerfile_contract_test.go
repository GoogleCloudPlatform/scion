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
)

const trajectoryConverterDockerfile = "image-build/trajectory-converter/Dockerfile"

// TestTrajectoryConverterDockerfileContract verifies the slim trajectory
// converter image tracks the repo-root Go version, builds a static CGO-free
// sciontool binary, runs as non-root on distroless, and sets the entrypoint to
// `sciontool trajectory convert`.
func TestTrajectoryConverterDockerfileContract(t *testing.T) {
	rootDir := repoRoot(t)
	rootContent, err := os.ReadFile(filepath.Join(rootDir, "Dockerfile"))
	if err != nil {
		t.Fatalf("read root Dockerfile: %v", err)
	}
	convContent, err := os.ReadFile(filepath.Join(rootDir, trajectoryConverterDockerfile))
	if err != nil {
		t.Fatalf("read %s: %v", trajectoryConverterDockerfile, err)
	}

	rootStages := parseDockerfileStages(t, string(rootContent))
	convStages := parseDockerfileStages(t, string(convContent))

	rootGo := stageImageVersion(rootStages, "golang")
	convGo := stageImageVersion(convStages, "golang")
	if rootGo == "" || convGo == "" || rootGo != convGo {
		t.Errorf("%s uses golang:%s, want golang:%s (matching repo-root Dockerfile)", trajectoryConverterDockerfile, convGo, rootGo)
	}

	builder := findStage(convStages, "go-builder")
	if builder == nil {
		t.Fatalf("%s: missing go-builder stage", trajectoryConverterDockerfile)
	}
	foundBuild := false
	foundNoCGOAssert := false
	for _, in := range builder.instrs {
		if in.cmd != "RUN" {
			continue
		}
		norm := strings.Join(strings.Fields(in.args), " ")
		if strings.Contains(norm, "go build") {
			foundBuild = true
			for _, req := range []string{"CGO_ENABLED=0", "-buildvcs=false", "./cmd/sciontool/"} {
				if !strings.Contains(norm, req) {
					t.Errorf("%s: go-builder `go build` must include %q", trajectoryConverterDockerfile, req)
				}
			}
		}
		if strings.Contains(norm, "assert-no-cgo.sh") {
			foundNoCGOAssert = true
		}
	}
	if !foundBuild {
		t.Errorf("%s: go-builder stage must run `go build`", trajectoryConverterDockerfile)
	}
	if !foundNoCGOAssert {
		t.Errorf("%s: go-builder stage must verify static binary with assert-no-cgo.sh", trajectoryConverterDockerfile)
	}

	if len(convStages) < 2 {
		t.Fatalf("%s: expected builder and runtime stages, got %d", trajectoryConverterDockerfile, len(convStages))
	}
	last := convStages[len(convStages)-1]
	if last.name != "runtime" {
		t.Errorf("%s: final stage name = %q, want \"runtime\"", trajectoryConverterDockerfile, last.name)
	}
	if !strings.Contains(last.base, "distroless/static-debian12:nonroot") {
		t.Errorf("%s: final stage base = %q, want distroless/static-debian12:nonroot", trajectoryConverterDockerfile, last.base)
	}

	foundNonRootUser := false
	foundEntrypoint := false
	for _, in := range last.instrs {
		switch in.cmd {
		case "USER":
			u := strings.TrimSpace(in.args)
			if u != "" && u != "root" && u != "0" && !strings.HasPrefix(u, "0:") {
				foundNonRootUser = true
			}
		case "ENTRYPOINT":
			if strings.Contains(in.args, "sciontool") && strings.Contains(in.args, "trajectory") && strings.Contains(in.args, "convert") {
				foundEntrypoint = true
			}
		}
	}
	if !foundNonRootUser {
		t.Errorf("%s: runtime stage must set a non-root USER", trajectoryConverterDockerfile)
	}
	if !foundEntrypoint {
		t.Errorf("%s: runtime stage must set ENTRYPOINT to sciontool trajectory convert", trajectoryConverterDockerfile)
	}
}
