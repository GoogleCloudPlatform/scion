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

//go:build unix

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

// mockSbx is a fake sbx CLI. It logs every call's arguments (one line per
// call, --no-input dropped), saves the environment of `create`, and keeps
// each sandbox's status in a state file ("NAME STATUS" lines) that `ls
// --json` prints.
type mockSbx struct {
	cli, log, env, state, stdin string
}

// newMockSbx writes the fake CLI. failOn, when set, is a subcommand that
// exits 1 with an error message instead of running.
func newMockSbx(t *testing.T, failOn string) *mockSbx {
	t.Helper()
	dir := t.TempDir()
	m := &mockSbx{
		cli:   filepath.Join(dir, "sbx"),
		log:   filepath.Join(dir, "calls.log"),
		env:   filepath.Join(dir, "create.env"),
		state: filepath.Join(dir, "state"),
		stdin: filepath.Join(dir, "exec.stdin"),
	}
	script := fmt.Sprintf(`#!/bin/sh
[ "$1" = "--no-input" ] && shift
echo "$*" >> %[1]q
if [ "$1" = %[4]q ]; then echo "error: $1 failed" >&2; exit 1; fi
touch %[3]q
case "$1" in
  create)
    env > %[2]q
    prev=""; for a in "$@"; do [ "$prev" = "--name" ] && name="$a"; prev="$a"; done
    echo "$name stopped" >> %[3]q ;;
  run|stop)
    prev=""; name=""; for a in "$@"; do [ "$prev" = "--name" ] && name="$a"; prev="$a"; done
    [ -z "$name" ] && name="$2"
    st=running; [ "$1" = stop ] && st=stopped
    grep -v "^$name " %[3]q > %[3]q.tmp; echo "$name $st" >> %[3]q.tmp; mv %[3]q.tmp %[3]q ;;
  rm)
    for a in "$@"; do grep -v "^$a " %[3]q > %[3]q.tmp; mv %[3]q.tmp %[3]q; done ;;
  ls)
    printf '['; sep=""
    while read n s; do printf '%%s{"name":"%%s","status":"%%s"}' "$sep" "$n" "$s"; sep=","; done < %[3]q
    printf ']\n' ;;
  exec)
    [ "$2" = "-i" ] && cat > %[5]q
    [ "$2 $3 $4" = "-i -u root" ] && echo "scion-sbx-ids 1000 1000"
    echo "exec-output" ;;
esac
exit 0
`, m.log, m.env, m.state, failOn, m.stdin)
	if err := os.WriteFile(m.cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *mockSbx) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(m.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (m *mockSbx) runtime(t *testing.T) *DockerSandboxRuntime {
	t.Helper()
	return NewDockerSandboxRuntimeForTest(m.cli, filepath.Join(t.TempDir(), "records"))
}

// sandboxRunConfig is a start with a home, a workspace, a secret env value
// and a Hub on the host.
func sandboxRunConfig(t *testing.T) RunConfig {
	t.Helper()
	return RunConfig{
		Harness:      &harness.Generic{},
		Name:         "proj--agent1",
		UnixUsername: "scion",
		Image:        "example.com/scion/agent:latest",
		HomeDir:      t.TempDir(),
		Workspace:    t.TempDir(),
		Task:         "hello",
		BrokerMode:   true,
		Env: []string{
			"SECRET_TOKEN=s3cr3t-value",
			"SCION_HUB_ENDPOINT=http://host.docker.internal:8080",
		},
		Labels: map[string]string{
			api.LabelRunID:   "run-1",
			api.LabelAgentID: "agent-id-1",
			"scion.name":     "agent1",
			"scion.agent":    "true",
		},
	}
}

func callIndex(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestDockerSandboxRun_LaunchSequence(t *testing.T) {
	m := newMockSbx(t, "")
	rt := m.runtime(t)
	cfg := sandboxRunConfig(t)

	id, err := rt.Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if id != "proj--agent1" {
		t.Errorf("Run returned %q, want the sandbox name", id)
	}
	calls := m.calls(t)
	create := callIndex(calls, "create ")
	policy := callIndex(calls, "policy allow network --sandbox proj--agent1 localhost:8080")
	run := callIndex(calls, "run -d --name proj--agent1")
	prepare := callIndex(calls, "exec -i -u root proj--agent1 sh -c")
	start := callIndex(calls, "exec -u root")
	if create < 0 || policy < 0 || run < 0 || prepare < 0 || start < 0 {
		t.Fatalf("missing launch step in calls:\n%s", strings.Join(calls, "\n"))
	}
	if create >= policy || policy >= run || run >= prepare || prepare >= start {
		t.Errorf("launch steps out of order:\n%s", strings.Join(calls, "\n"))
	}
	// The preparation script spans lines, so check the whole call log.
	if log, _ := os.ReadFile(m.log); !strings.Contains(string(log), "find / -xdev -type f -perm /6000 -exec chmod ug-s {} +") {
		t.Errorf("the sandbox is not confined before the agent starts:\n%s", log)
	}
	if !strings.Contains(calls[start], "setpriv --no-new-privs --bounding-set "+sbxAgentBoundingSet+" -- sciontool init") {
		t.Errorf("sciontool init does not run confined: %s", calls[start])
	}
	realHome, err := filepath.EvalSymlinks(cfg.HomeDir)
	if err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(realHome, sbxPrimaryRel)
	if fi, err := os.Stat(primary); err != nil || !fi.IsDir() {
		t.Errorf("primary directory %s not created: %v", primary, err)
	}
	if !strings.Contains(calls[start], "sciontool init -- sh -c") || !strings.Contains(calls[start], "kill -TERM 1") {
		t.Errorf("start call does not run sciontool init and stop the sandbox after it: %s", calls[start])
	}
	if !strings.Contains(calls[start], "while tmux has-session -t scion") {
		t.Errorf("start command must poll the tmux session (no TTY in a sandbox): %s", calls[start])
	}
	if !strings.Contains(calls[create], "-t example.com/scion/agent:latest") || !strings.Contains(calls[create], " shell ") {
		t.Errorf("create call: %s", calls[create])
	}
	if !strings.Contains(calls[create], " shell "+primary+" ") {
		t.Errorf("create call does not start its paths with the empty primary directory: %s", calls[create])
	}
	if !strings.Contains(calls[create], cfg.HomeDir+":/home/scion") {
		t.Errorf("create call does not mount the agent home at /home/scion: %s", calls[create])
	}

	// No env value reaches a command line; the secret is in the sbx
	// process environment only.
	for _, c := range calls {
		if strings.Contains(c, "s3cr3t-value") {
			t.Fatalf("secret value on the sbx command line: %s", c)
		}
	}
	if strings.Contains(calls[create], "SCION_HOST_UID") {
		t.Errorf("create passes the broker's uid, which sbx exec -u would not match: %s", calls[create])
	}
	if !strings.Contains(calls[start], "SCION_HOST_UID=1000 SCION_HOST_GID=1000 setpriv") {
		t.Errorf("sciontool init does not get the image's agent user ids: %s", calls[start])
	}
	if !strings.Contains(calls[create], "-e SECRET_TOKEN ") {
		t.Errorf("create call does not pass SECRET_TOKEN by name: %s", calls[create])
	}
	env, err := os.ReadFile(m.env)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "SECRET_TOKEN=s3cr3t-value") {
		t.Errorf("sbx create environment lacks SECRET_TOKEN")
	}

	agents, err := rt.List(context.Background(), map[string]string{api.LabelRunID: "run-1"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("List returned %d agents, want 1", len(agents))
	}
	a := agents[0]
	if a.ContainerID != "proj--agent1" || a.Name != "agent1" || a.ID != "agent-id-1" || a.Phase != "running" || a.Runtime != "docker-sandbox" {
		t.Errorf("List entry = %+v", a)
	}
	if ws, err := rt.GetWorkspacePath(context.Background(), id); err != nil || ws == "" {
		t.Errorf("GetWorkspacePath = %q, %v", ws, err)
	}
}

func TestDockerSandboxRun_CreateFailureRemovesSandboxAndRecord(t *testing.T) {
	m := newMockSbx(t, "create")
	rt := m.runtime(t)

	if _, err := rt.Run(context.Background(), sandboxRunConfig(t)); err == nil {
		t.Fatal("Run succeeded with a failing sbx create")
	}
	calls := m.calls(t)
	if callIndex(calls, "rm -f proj--agent1") < 0 {
		t.Errorf("failed start did not remove the sandbox:\n%s", strings.Join(calls, "\n"))
	}
	recs, err := rt.records.all()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 0 {
		t.Errorf("failed start left records: %v", recs)
	}
}

func TestDockerSandboxRun_StartFailureRemovesSandbox(t *testing.T) {
	m := newMockSbx(t, "run")
	rt := m.runtime(t)

	if _, err := rt.Run(context.Background(), sandboxRunConfig(t)); err == nil {
		t.Fatal("Run succeeded with a failing sbx run")
	}
	calls := m.calls(t)
	if callIndex(calls, "rm -f proj--agent1") < 0 {
		t.Errorf("failed start did not remove the sandbox:\n%s", strings.Join(calls, "\n"))
	}
	if callIndex(calls, "exec ") >= 0 {
		t.Errorf("sciontool started after a failed sbx run:\n%s", strings.Join(calls, "\n"))
	}
}

func TestDockerSandboxRun_RefusesUnsupportedOptions(t *testing.T) {
	cases := map[string]func(*RunConfig){
		"git ssh":  func(c *RunConfig) { c.GitSSH = &api.ProvisionGitSSH{Key: "k", KnownHosts: "h"} },
		"firewall": func(c *RunConfig) { c.Env = append(c.Env, "SCION_INIT_FIREWALL=true") },
		"network":  func(c *RunConfig) { c.NetworkMode = "host" },
		"extra hosts": func(c *RunConfig) {
			c.ExtraHosts = []string{"hub.example.com:host-gateway"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := newMockSbx(t, "")
			rt := m.runtime(t)
			cfg := sandboxRunConfig(t)
			mutate(&cfg)
			_, err := rt.Run(context.Background(), cfg)
			var lf *LaunchFailure
			if !errors.As(err, &lf) {
				t.Fatalf("Run error = %v, want a typed launch failure", err)
			}
			if calls := m.calls(t); len(calls) != 0 {
				t.Errorf("refused start still ran sbx:\n%s", strings.Join(calls, "\n"))
			}
		})
	}
}

func TestDockerSandboxExec_RefusesStoppedSandbox(t *testing.T) {
	m := newMockSbx(t, "")
	rt := m.runtime(t)
	id, err := rt.Run(context.Background(), sandboxRunConfig(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := rt.Stop(context.Background(), RunRef{ID: id}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	before := len(m.calls(t))
	if _, err := rt.Exec(context.Background(), id, []string{"true"}); err == nil {
		t.Fatal("Exec into a stopped sandbox succeeded")
	}
	for _, c := range m.calls(t)[before:] {
		if strings.HasPrefix(c, "exec ") {
			t.Fatalf("Exec ran sbx exec on a stopped sandbox (which would start it): %s", c)
		}
	}
	if _, err := rt.Exec(context.Background(), "unknown-sandbox", []string{"true"}); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("Exec of an unknown sandbox = %v, want ErrContainerNotFound", err)
	}
}

func TestDockerSandboxDelete_RunMismatchTouchesNothing(t *testing.T) {
	m := newMockSbx(t, "")
	rt := m.runtime(t)
	id, err := rt.Run(context.Background(), sandboxRunConfig(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	before := len(m.calls(t))
	if err := rt.Delete(context.Background(), RunRef{ID: id, RunID: "run-other"}); !errors.Is(err, ErrRunMismatch) {
		t.Fatalf("Delete of another run = %v, want ErrRunMismatch", err)
	}
	if calls := m.calls(t)[before:]; len(calls) != 0 {
		t.Errorf("mismatched Delete ran sbx: %v", calls)
	}
	if err := rt.Delete(context.Background(), RunRef{ID: id, RunID: "run-1"}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	agents, err := rt.List(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 0 {
		t.Errorf("List after Delete = %+v", agents)
	}
}

func TestDockerSandboxList_IgnoresSandboxesItDidNotCreate(t *testing.T) {
	m := newMockSbx(t, "")
	if err := os.WriteFile(m.state, []byte("someone-else running\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := m.runtime(t)
	if _, err := rt.Run(context.Background(), sandboxRunConfig(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	agents, err := rt.List(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].ContainerID != "proj--agent1" {
		t.Errorf("List = %+v, want only the sandbox this runtime created", agents)
	}
}

// sbxAgentHomeDir recovers the agent home from the init log path Run
// records, with the host's separators, and refuses any other path.
func TestSbxAgentHomeDir(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agents", "a1", "home")
	got, ok := sbxAgentHomeDir(filepath.Join(home, filepath.FromSlash(sbxInitLogRel)))
	if !ok || got != home {
		t.Fatalf("sbxAgentHomeDir(home init log) = %q, %v; want %q, true", got, ok, home)
	}
	for _, bad := range []string{
		"",
		home,
		filepath.Join(home, ".scion", "other.log"),
		string(filepath.Separator) + filepath.FromSlash(sbxInitLogRel),
	} {
		if got, ok := sbxAgentHomeDir(bad); ok {
			t.Errorf("sbxAgentHomeDir(%q) = %q, true; want false", bad, got)
		}
	}
}

func TestDockerSandboxGetLogs_RefusesALinkInTheHome(t *testing.T) {
	m := newMockSbx(t, "")
	rt := m.runtime(t)
	cfg := sandboxRunConfig(t)
	id, err := rt.Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	logPath := filepath.Join(cfg.HomeDir, sbxInitLogRel)
	if err := os.WriteFile(logPath, []byte("init output\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := rt.GetLogs(context.Background(), id); err != nil || out != "init output\n" {
		t.Fatalf("GetLogs = %q, %v", out, err)
	}
	secret := filepath.Join(t.TempDir(), "broker-secret")
	if err := os.WriteFile(secret, []byte("broker only"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, logPath); err != nil {
		t.Fatal(err)
	}
	if out, err := rt.GetLogs(context.Background(), id); err == nil || strings.Contains(out, "broker only") {
		t.Fatalf("GetLogs followed a link the agent planted: %q, %v", out, err)
	}
}

func TestSbxCreateArgs_HostKeysInlineAndPrimaryFirst(t *testing.T) {
	t.Setenv("FROM_BROKER", "broker-value")
	spec := &sbxSpec{
		Name:    "sb",
		Image:   "img",
		Workdir: "/workspace",
		Env:     []string{"HOME=/home/scion", "A=1", "A=2", "FROM_BROKER", "UNSET_ON_BROKER"},
		Mounts: []sbxMount{
			{Source: "/h/home", Target: "/home/scion"},
			{Source: "/h/ws", Target: "/workspace"},
			{Source: "/h/cfg", Target: "/workspace/.scion", ReadOnly: true},
		},
	}
	args, env, err := sbxCreateArgs(RunConfig{Resources: &api.ResourceSpec{Limits: api.ResourceList{CPU: "1.5", Memory: "256Mi"}}}, spec, "/h/home/.scion/sbx-primary")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"-e HOME=/home/scion", "-e A ", "-e FROM_BROKER", "--cpus 2", "--memory 512m", "shell /h/home/.scion/sbx-primary /h/home:/home/scion /h/ws:/workspace /h/cfg:/workspace/.scion:ro"} {
		if !strings.Contains(joined+" ", want) {
			t.Errorf("create args lack %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "UNSET_ON_BROKER") {
		t.Errorf("a bare name unset on the broker must not be passed: %s", joined)
	}
	envs := strings.Join(env, "\n")
	if !strings.Contains(envs, "A=2") || strings.Contains(envs, "A=1") {
		t.Errorf("later env entry must win: %v", env)
	}
	if !strings.Contains(envs, "FROM_BROKER=broker-value") {
		t.Errorf("bare entry must copy the broker's value: %v", env)
	}
	if strings.Contains(envs, "HOME=/home/scion") {
		t.Errorf("HOME must not replace the sbx process's own HOME: %v", env)
	}
}

func TestSbxHubHostPort(t *testing.T) {
	cases := []struct {
		env  []string
		want string
	}{
		{[]string{"SCION_HUB_ENDPOINT=http://host.docker.internal:8080"}, "localhost:8080"},
		{[]string{"SCION_HUB_URL=https://host.docker.internal"}, "localhost:443"},
		{[]string{"SCION_HUB_ENDPOINT=https://hub.example.com"}, ""},
		{[]string{"OTHER=http://host.docker.internal:1"}, ""},
	}
	for _, c := range cases {
		if got := sbxHubHostPort(c.env); got != c.want {
			t.Errorf("sbxHubHostPort(%v) = %q, want %q", c.env, got, c.want)
		}
	}
}

func TestExecCLI(t *testing.T) {
	if got := ExecCLI("docker-sandbox"); got != "sbx" {
		t.Errorf("ExecCLI(docker-sandbox) = %q", got)
	}
	if got := ExecCLI("podman"); got != "podman" {
		t.Errorf("ExecCLI(podman) = %q", got)
	}
}
