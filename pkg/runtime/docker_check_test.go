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

package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestDockerCheckMissingLabels(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "")
	r := &DockerRuntime{Command: filepath.Join(t.TempDir(), "no-docker")}
	cfg := RunConfig{Image: "sha256:" + strings.Repeat("a", 64), RunDeadline: time.Now().Add(time.Minute)}
	for _, labels := range []map[string]string{nil, {}, {api.LabelAgentID: "agent"}, {api.LabelRunID: "run"}} {
		cfg.Labels = labels
		id, err := r.RunDockerCheck(t.Context(), cfg)
		if id != "" || err == nil || !strings.Contains(err.Error(), "incomplete local Docker check") {
			t.Fatalf("expected rejection before launch for labels %v, got %v", labels, err)
		}
	}
}

// The fake only implements the CLI operations a check is allowed. In
// particular, an inspect failure must not fall through to docker run.
func TestDockerCheckLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh")
	}
	const reply = `[{"Id":"ID","Name":"/check-agent","Image":"IMAGE","Path":"/check","Args":[],
 "State":{"Status":"STATUS","Running":RUNNING},
 "Mounts":[],
 "Config":{"User":"1000:1000","WorkingDir":"/tmp","OpenStdin":true,"Env":["HOME=/tmp"],
 "Labels":{"agent_id":"agent","scion.run_id":"run","scion.dev/docker-check":"NONCE","scion.dev/run-deadline":"DEADLINE","scion.bind_sources":"W10="},
 "Healthcheck":{"Test":["NONE"]}},
 "HostConfig":{"ReadonlyRootfs":true,"NetworkMode":"none","IpcMode":"private","CapDrop":["ALL"],
 "SecurityOpt":["no-new-privileges"],"Tmpfs":{"/tmp":"rw,noexec,nosuid,nodev,size=32m,mode=1777"},
 "Memory":536870912,"MemorySwap":536870912,"NanoCpus":500000000,"PidsLimit":48,
 "LogConfig":{"Type":"none"},"RestartPolicy":{"Name":"no"}}}]`
	id := strings.Repeat("a", 64)
	pin := "sha256:" + strings.Repeat("b", 64)
	deadline := time.Now().UTC().Add(time.Minute).Truncate(time.Second).Add(123 * time.Millisecond)
	for _, tc := range []struct{ name, from, to, want string }{
		{"success", "", "", "create inspect start inspect"},
		{"remote", "", "", ""},
		{"context-override", "", "", ""},
		{"cancel-before-create", "", "", ""},
		{"cancel-after-create", "", "", "create rm"},
		{"denied-at-start", "", "", "create inspect rm"},
		{"lost-create-reply", "", "", "create ps rm"},
		{"duplicate-name", "", "", "create ps"},
		{"start-error", "", "", "create inspect start rm"},
		{"live-drift", `"NetworkMode":"none"`, `"NetworkMode":"bridge"`, "create inspect start inspect rm"},
		{"image", "IMAGE", "wrong", "create inspect rm"},
		{"container", `"ID"`, `"wrong"`, "create inspect rm"},
		{"run", `"run"`, `"old"`, "create inspect rm"},
		{"shell", "/check\"", "/bin/sh\"", "create inspect rm"},
		{"mount", `"Mounts":[]`, `"Mounts":[{}]`, "create inspect rm"},
		{"volume", `"OpenStdin"`, `"Volumes":{"/workspace":{}},"OpenStdin"`, "create inspect rm"},
		{"env", `"HOME=/tmp"`, `"HOME=/tmp","UNEXPECTED=fixture"`, "create inspect rm"},
		{"privileged", `"ReadonlyRootfs"`, `"Privileged":true,"ReadonlyRootfs"`, "create inspect rm"},
		{"deadline", "DEADLINE", "2090-01-01T00:00:00Z", "create inspect rm"},
		{"cpu", "500000000", "500000001", "create inspect rm"},
		{"logging", `"Type":"none"`, `"Type":"local"`, "create inspect rm"},
		{"oversize", "", "", "create inspect rm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("DIR", dir)
			t.Setenv("CASE", tc.name)
			t.Setenv("CID", id)
			t.Setenv("DOCKER_HOST", "unix:///fixture.sock")
			t.Setenv("DOCKER_CONTEXT", "")
			if tc.name == "context-override" {
				t.Setenv("DOCKER_CONTEXT", "override")
			}
			if tc.name == "remote" {
				t.Setenv("DOCKER_HOST", "tcp://invalid.example:2376")
			}
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write("calls", "")
			for _, phase := range []string{"created", "running"} {
				data := reply
				if tc.from != "" && (phase == "running" || tc.name != "live-drift") {
					if !strings.Contains(data, tc.from) {
						t.Fatal("invalid fixture mutation")
					}
					data = strings.Replace(data, tc.from, tc.to, 1)
				}
				running := "false"
				if phase == "running" {
					running = "true"
				}
				write(phase, strings.NewReplacer("ID", id, "IMAGE", pin, "STATUS", phase, "RUNNING", running, "DEADLINE", deadline.Format(time.RFC3339Nano)).Replace(data))
			}
			write("docker", `#!/bin/sh
set -eu
cd "$DIR"
echo "$1" >> calls
case "$1" in
 create)
  for arg do
   case "$arg" in
    scion.dev/docker-check=*) echo "${arg#*=}" > nonce ;;
    --volume*|--mount*|--privileged*|*UNEXPECTED*) exit 2 ;;
   esac
  done
  test "$CASE" != duplicate-name && test "$CASE" != lost-create-reply || exit 1
  echo "$CID" ;;
 ps)
  test "$6" = "label=scion.dev/docker-check=$(cat nonce)" || exit 1
  if test "$CASE" = lost-create-reply; then echo "$CID"; fi ;;
 inspect)
  test "$3" = "$CID"
  if test "$CASE" = oversize; then dd if=/dev/zero bs=65537 count=1 2>/dev/null; exit; fi
  phase=created; if test -f started; then phase=running; fi
  sed "s/NONCE/$(cat nonce)/" "$phase" ;;
 start)
  test "$2" = "$CID"
  if test "$CASE" = start-error; then echo UNEXPECTED >&2; exit 1; fi
  touch started ;;
 rm)
  test "$2" = --force && test "$3" = --volumes && test "$4" = "$CID"
  touch removed ;;
 *) exit 1 ;;
esac
`)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.name == "cancel-before-create" {
				cancel()
			}
			var observed api.ResourceHandle
			calls := 0
			cfg := RunConfig{Name: "check-agent", Image: pin, RunDeadline: deadline,
				Labels: map[string]string{api.LabelAgentID: "agent", api.LabelRunID: "run"},
				Checkpoint: func(context.Context, string) error {
					calls++
					if tc.name == "denied-at-start" && calls == 2 {
						return errors.New("withdrawn")
					}
					return nil
				},
				ObserveResourceCreated: func(h api.ResourceHandle) {
					observed = h
					if tc.name == "cancel-after-create" {
						cancel()
					}
				},
			}
			docker := &DockerRuntime{Command: filepath.Join(dir, "docker")}
			got, err := docker.RunDockerCheck(ctx, cfg)
			if tc.name == "success" {
				if err != nil || got != id || observed.Kind != api.ResourceKindContainer || observed.UID != id || observed.Name != cfg.Name {
					t.Fatalf("launch = %q, %v, observed %+v", got, err, observed)
				}
			} else if err == nil || got != "" || strings.Contains(err.Error(), "UNEXPECTED") {
				t.Fatalf("refusal = %q, %v", got, err)
			}
			b, e := os.ReadFile(filepath.Join(dir, "calls"))
			if e != nil || strings.Join(strings.Fields(string(b)), " ") != tc.want {
				t.Fatalf("operations = %q, want %s, error %v", b, tc.want, err)
			}
			if strings.HasSuffix(tc.want, " rm") {
				if _, e := os.Stat(filepath.Join(dir, "removed")); e != nil {
					t.Fatal("missing ID-scoped cleanup")
				}
			}
		})
	}
}
