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

//go:build integration

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

func containerEngineReady(engine string) error {
	if _, err := exec.LookPath(engine); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, engine, "info")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// TestDockerAndPodman_EnvSecretPassesMountVerification starts a real Docker
// (and Podman, when available) container with an environment-type resolved
// secret and verifies that InspectBindMounts + VerifyContainerBinds accepts
// the runtime-owned staged-env bind mount while still refusing an unrequested
// bind.
func TestDockerAndPodman_EnvSecretPassesMountVerification(t *testing.T) {
	image := strings.TrimSpace(os.Getenv("SCION_TEST_DOCKER_IMAGE"))
	if image == "" {
		image = "alpine:3.20"
	}

	for _, engine := range []string{"docker", "podman"} {
		t.Run(engine, func(t *testing.T) {
			if err := containerEngineReady(engine); err != nil {
				t.Skipf("%s daemon unavailable: %v", engine, err)
			}

			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			homeDir := filepath.Join(root, "home")
			wsDir := filepath.Join(root, "workspace")
			for _, d := range []string{homeDir, wsDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			var rt Runtime
			switch engine {
			case "docker":
				rt = &DockerRuntime{Command: engine}
			case "podman":
				rt = &PodmanRuntime{Command: engine}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			cfg := RunConfig{
				Name:         fmt.Sprintf("scion-envsec-verify-%s-%d", engine, time.Now().UnixNano()),
				Image:        image,
				HomeDir:      homeDir,
				Workspace:    wsDir,
				UnixUsername: "scion",
				Harness:      &harness.Generic{},
				ResolvedSecrets: []api.ResolvedSecret{
					{
						Name:   "TEST_ENV_SECRET",
						Type:   "environment",
						Target: "TEST_ENV_SECRET",
						Value:  "integration-test-secret-value",
						Source: "project",
					},
				},
			}

			id, err := rt.Run(ctx, cfg)
			if err != nil {
				t.Fatalf("%s Run with env-type secret failed: %v", engine, err)
			}
			t.Cleanup(func() {
				cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cleanCancel()
				_ = rt.Delete(cleanCtx, RunRef{ID: id})
			})

			insp, ok := rt.(MountInspector)
			if !ok {
				t.Fatalf("%s runtime does not implement MountInspector", engine)
			}
			ib, err := insp.InspectBindMounts(ctx, id)
			if err != nil {
				t.Fatalf("InspectBindMounts: %v", err)
			}
			if err := VerifyContainerBinds(ib); err != nil {
				t.Fatalf("VerifyContainerBinds failed for %s container with env-type secret: %v", engine, err)
			}

			// Confirm the daemon reported the staged-env bind mount.
			foundStagedEnv := false
			for _, b := range ib.Reported {
				if cleanMountPath(b.Destination) == containerEnvSecretsDir {
					foundStagedEnv = true
					break
				}
			}
			if !foundStagedEnv {
				t.Fatalf("expected daemon to report bind mount at %s; reported=%+v", containerEnvSecretsDir, ib.Reported)
			}

			// Negative check: an unrequested bind alongside the legitimate mounts
			// must still be refused.
			tampered := ib
			tampered.Reported = append(append([]BindMount(nil), ib.Reported...), BindMount{
				Source:      wsDir,
				Destination: "/mnt/unrequested",
			})
			if err := VerifyContainerBinds(tampered); !errors.Is(err, brokercontrol.ErrControlPathMount) {
				t.Fatalf("VerifyContainerBinds(tampered) = %v, want ErrControlPathMount", err)
			}
		})
	}
}
