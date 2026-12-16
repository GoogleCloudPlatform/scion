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
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	k8sexecutil "k8s.io/client-go/util/exec"
)

type fakeExecStreamExecutor struct {
	stdout  string
	stderr  string
	err     error
	onStdin func(string)
}

func (f *fakeExecStreamExecutor) Stream(options remotecommand.StreamOptions) error {
	return f.StreamWithContext(context.Background(), options)
}

func (f *fakeExecStreamExecutor) StreamWithContext(_ context.Context, options remotecommand.StreamOptions) error {
	if options.Stdin != nil && f.onStdin != nil {
		b, _ := io.ReadAll(options.Stdin)
		f.onStdin(string(b))
	}
	// Write stdout and stderr from separate goroutines, matching client-go's
	// SPDY/WebSocket stream copy behavior so -race catches any unsafe shared
	// buffer usage.
	var wg sync.WaitGroup
	if f.stdout != "" && options.Stdout != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.WriteString(options.Stdout, f.stdout)
		}()
	}
	if f.stderr != "" && options.Stderr != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.WriteString(options.Stderr, f.stderr)
		}()
	}
	wg.Wait()
	return f.err
}

func newTestK8sRuntimeWithExecutor(t *testing.T, exec remotecommand.Executor) *KubernetesRuntime {
	t.Helper()
	cfg := &rest.Config{Host: "https://127.0.0.1:6443"}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig: %v", err)
	}
	return &KubernetesRuntime{
		Client: &k8s.Client{Clientset: clientset, Config: cfg},
		newExecExecutor: func(*rest.Config, string, *url.URL) (remotecommand.Executor, error) {
			return exec, nil
		},
	}
}

func TestKubernetesRuntime_Exec_CombinedOutput(t *testing.T) {
	tests := []struct {
		name           string
		stdout         string
		stderr         string
		streamErr      error
		sensitive      bool
		wantOutput     string
		wantErr        bool
		wantExitCode   int
		wantStderrInEr bool
	}{
		{
			name:       "exit 0 stdout only",
			stdout:     "hello\n",
			wantOutput: "hello\n",
		},
		{
			name:       "exit 0 stderr only",
			stderr:     "warning: something\n",
			wantOutput: "warning: something\n",
		},
		{
			name:       "exit 0 stdout and stderr combined",
			stdout:     "out line",
			stderr:     "err line",
			wantOutput: "out line\nerr line",
		},
		{
			name:           "non-zero exit stderr only",
			stderr:         "no server running on /tmp/tmux-1000/default\n",
			streamErr:      k8sexecutil.CodeExitError{Err: errors.New("command terminated with exit code 1"), Code: 1},
			wantOutput:     "no server running on /tmp/tmux-1000/default\n",
			wantErr:        true,
			wantExitCode:   1,
			wantStderrInEr: true,
		},
		{
			name:           "non-zero exit stdout and stderr combined",
			stdout:         "partial\n",
			stderr:         "boom\n",
			streamErr:      k8sexecutil.CodeExitError{Err: errors.New("command terminated with exit code 2"), Code: 2},
			wantOutput:     "partial\nboom\n",
			wantErr:        true,
			wantExitCode:   2,
			wantStderrInEr: true,
		},
		{
			name:           "non-zero exit with sensitive exec suppresses stderr in error",
			stdout:         "out\n",
			stderr:         "K8S-SENSITIVE-STDERR-TOKEN",
			streamErr:      k8sexecutil.CodeExitError{Err: errors.New("command terminated with exit code 1"), Code: 1},
			sensitive:      true,
			wantOutput:     "out\nK8S-SENSITIVE-STDERR-TOKEN",
			wantErr:        true,
			wantExitCode:   1,
			wantStderrInEr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := newTestK8sRuntimeWithExecutor(t, &fakeExecStreamExecutor{
				stdout: tt.stdout,
				stderr: tt.stderr,
				err:    tt.streamErr,
			})
			ctx := context.Background()
			if tt.sensitive {
				ctx = WithSensitiveExec(ctx)
			}

			got, err := rt.Exec(ctx, "default/test-pod", []string{"sh", "-c", "test"})
			if got != tt.wantOutput {
				t.Errorf("Exec() output = %q, want %q", got, tt.wantOutput)
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("Exec() err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				return
			}
			var exitErr k8sexecutil.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("Exec() err %T (%v) does not unwrap to k8sexecutil.ExitError", err, err)
			}
			if exitErr.ExitStatus() != tt.wantExitCode {
				t.Errorf("ExitStatus() = %d, want %d", exitErr.ExitStatus(), tt.wantExitCode)
			}
			if tt.wantStderrInEr && !strings.Contains(err.Error(), tt.stderr) {
				t.Errorf("Exec() err = %q, want it to contain stderr %q", err.Error(), tt.stderr)
			}
			if !tt.wantStderrInEr && strings.Contains(err.Error(), tt.stderr) {
				t.Errorf("SECURITY: sensitive Exec() err leaked stderr: %q", err.Error())
			}
		})
	}
}

func TestKubernetesRuntime_ExecWithStdin_CombinedOutput(t *testing.T) {
	var gotStdin string
	rt := newTestK8sRuntimeWithExecutor(t, &fakeExecStreamExecutor{
		stdout: "ok\n",
		stderr: "note\n",
		onStdin: func(s string) {
			gotStdin = s
		},
	})

	out, err := rt.ExecWithStdin(context.Background(), "default/test-pod", []string{"cat"}, strings.NewReader("payload"))
	if err != nil {
		t.Fatalf("ExecWithStdin() error = %v", err)
	}
	if out != "ok\nnote\n" {
		t.Errorf("ExecWithStdin() output = %q, want %q", out, "ok\nnote\n")
	}
	if gotStdin != "payload" {
		t.Errorf("stdin = %q, want %q", gotStdin, "payload")
	}
}
