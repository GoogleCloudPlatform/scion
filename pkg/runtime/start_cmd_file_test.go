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
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBuildCommonRunArgs_FUSEWritesPrivateStartCmdFile(t *testing.T) {
	homeDir := t.TempDir()
	task := "check $(id) and `uname` with 'single' \"double\"\nnewline"

	args, err := buildCommonRunArgs(RunConfig{
		Harness:      &harness.Generic{},
		Name:         "fuse-start-cmd-agent",
		UnixUsername: "scion",
		HomeDir:      homeDir,
		Image:        "scion-agent:latest",
		Task:         task,
		Volumes: []api.VolumeMount{
			{Type: "gcs", Bucket: "my-bucket", Target: "/data"},
		},
	})
	if err != nil {
		t.Fatalf("buildCommonRunArgs: %v", err)
	}

	var startCmdEnv string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-e" && strings.HasPrefix(args[i+1], state.StartCmdEnvVar+"=") {
			startCmdEnv = strings.TrimPrefix(args[i+1], state.StartCmdEnvVar+"=")
			break
		}
	}
	wantPath := "/home/scion/.scion/start-cmd"
	if startCmdEnv != wantPath {
		t.Fatalf("SCION_START_CMD = %q, want %q", startCmdEnv, wantPath)
	}

	if len(args) < 3 || !strings.HasSuffix(args[len(args)-1], " && "+state.FUSEStartCmdExecSuffix) {
		t.Errorf("trailing command = %q, want suffix %q", args[len(args)-1], " && "+state.FUSEStartCmdExecSuffix)
	}

	hostPath := filepath.Join(homeDir, ".scion", "start-cmd")
	data, err := os.ReadFile(hostPath)
	if err != nil {
		t.Fatalf("read written start-cmd file: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, `tmux "$@" new-session -d -s scion -n agent`) {
		t.Errorf("start-cmd file missing tmux invocation: %q", content)
	}
	if !strings.Contains(content, "$(id)") || !strings.Contains(content, "`uname`") {
		t.Errorf("start-cmd file missing task payload: %q", content)
	}
	if goruntime.GOOS != "windows" {
		st, err := os.Stat(hostPath)
		if err != nil {
			t.Fatalf("stat start-cmd file: %v", err)
		}
		if got := st.Mode().Perm(); got != 0o600 {
			t.Errorf("start-cmd file mode = %o, want 0600", got)
		}
	}
}

func TestKubernetesRuntime_Run_WritesPrivateStartCmdFile(t *testing.T) {
	requireTools(t, "sh")
	t.Setenv("SCION_K8S_NAMESPACE", "default")

	rt, clientset, _ := newTestK8sRuntime()
	rt.execProbe = func(context.Context, string, string) error { return nil }

	podHome := t.TempDir()
	// Pre-plant a symlink at the start-cmd path to prove writeStartCmdToPod
	// atomically replaces it instead of writing through it.
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(podHome, ".scion"), 0o755); err != nil {
		t.Fatal(err)
	}
	hostStartPath := filepath.Join(podHome, ".scion", "start-cmd")
	if err := os.Symlink(victim, hostStartPath); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var steps []string
	var capturedStartCmd string

	rt.podExec = func(_ context.Context, _, _ string, cmd []string) (string, error) {
		mu.Lock()
		steps = append(steps, strings.Join(cmd, " "))
		mu.Unlock()
		return "", nil
	}
	rt.podExecWithStdin = func(_ context.Context, _, _ string, cmd []string, stdin []byte) (string, error) {
		mu.Lock()
		steps = append(steps, "write-start-cmd")
		capturedStartCmd = string(stdin)
		mu.Unlock()

		// Execute the exact in-pod write script with the container path mapped
		// to our test podHome directory.
		mapped := append([]string(nil), cmd...)
		if len(mapped) == 5 && mapped[4] == "/home/scion/.scion/start-cmd" {
			mapped[4] = hostStartPath
		}
		c := exec.Command(mapped[0], mapped[1:]...)
		c.Stdin = bytes.NewReader(stdin)
		out, err := c.CombinedOutput()
		return string(out), err
	}

	task := "inspect $(id) `uname` 'single' \"double\"\nnewline"
	cfg := RunConfig{
		Name:         "start-cmd-pod",
		Image:        "test-image",
		UnixUsername: "scion",
		Harness:      &harness.Generic{},
		Task:         task,
	}

	if err := startFakeK8sPod(t, rt, clientset, cfg); err != nil {
		t.Fatalf("Run: %v", err)
	}

	pod, err := clientset.CoreV1().Pods("default").Get(context.Background(), cfg.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pod: %v", err)
	}
	if got := podEnv(pod)[state.StartCmdEnvVar]; got != "/home/scion/.scion/start-cmd" {
		t.Errorf("pod SCION_START_CMD = %q, want %q", got, "/home/scion/.scion/start-cmd")
	}
	if got := strings.Join(pod.Spec.Containers[0].Command, " "); !strings.Contains(got, `exec sciontool init -- sh "$SCION_START_CMD"`) {
		t.Errorf("pod gate command = %q, want file-based handoff", got)
	}

	mu.Lock()
	defer mu.Unlock()
	writeIdx, gateIdx := -1, -1
	for i, s := range steps {
		if s == "write-start-cmd" && writeIdx < 0 {
			writeIdx = i
		}
		if strings.Contains(s, ".scion-home-ready") && gateIdx < 0 {
			gateIdx = i
		}
	}
	if writeIdx < 0 || gateIdx < 0 || writeIdx > gateIdx {
		t.Errorf("write-start-cmd at step %d, startup gate at step %d: want write before gate; steps=%q", writeIdx, gateIdx, steps)
	}

	gotBytes, err := os.ReadFile(hostStartPath)
	if err != nil {
		t.Fatalf("read written start-cmd: %v", err)
	}
	if string(gotBytes) != capturedStartCmd {
		t.Errorf("written file differs from streamed stdin")
	}
	if !strings.Contains(string(gotBytes), `tmux "$@" new-session -d -s scion -n agent`) || !strings.Contains(string(gotBytes), "$(id)") {
		t.Errorf("unexpected start-cmd content: %q", string(gotBytes))
	}
	if goruntime.GOOS != "windows" {
		lst, err := os.Lstat(hostStartPath)
		if err != nil {
			t.Fatalf("lstat start-cmd: %v", err)
		}
		if lst.Mode()&os.ModeSymlink != 0 {
			t.Errorf("start-cmd is still a symlink after write")
		}
		if got := lst.Mode().Perm(); got != 0o600 {
			t.Errorf("start-cmd mode = %o, want 0600", got)
		}
	}
	victimData, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(victimData) != "untouched" {
		t.Errorf("symlink target was modified: %q", string(victimData))
	}
}
