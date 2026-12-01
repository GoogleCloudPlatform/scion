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

package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
	"github.com/spf13/cobra"
)

const (
	defaultDeliverDeadline = 120 * time.Second
	deliverDeadlineMargin  = 30 * time.Second
	maxDeliverStdinBytes   = 2 << 20 // 2 MiB
)

var (
	deliverRunnerFn = func() tmuxdeliver.Runner { return &sciontoolTmuxRunner{} }
	deliverNowFn    func() time.Time
	deliverSleepFn  func(context.Context, time.Duration) bool
	deliverLockPath string
	deliverIsBusyFn func() bool
)

type deliverCapabilities struct {
	V              int      `json:"v"`
	Verify         []string `json:"verify"`
	Ready          []string `json:"ready"`
	ResolvedVerify string   `json:"resolved_verify,omitempty"`
}

var (
	deliverCapabilitiesFlag bool
	deliverMessageIDs       []string
	deliverInterrupt        bool
	deliverNoReadyWait      bool
	deliverDeadline         time.Duration
	deliverSpecJSON         string
	deliverInterruptKeys    []string
)

var deliverCmd = &cobra.Command{
	Use:   "deliver",
	Short: "Deliver a message into the harness tmux session with verification",
	Long: `Deliver reads message text from stdin, waits for harness readiness, pastes
and submits into the harness tmux session, optionally confirms via hook events,
and prints a single JSON Result line on stdout.`,
	RunE: runDeliver,
}

func init() {
	rootCmd.AddCommand(deliverCmd)
	deliverCmd.Flags().BoolVar(&deliverCapabilitiesFlag, "capabilities", false, "Print supported delivery capabilities as JSON and exit")
	deliverCmd.Flags().StringArrayVar(&deliverMessageIDs, "message-id", nil, "Hub message ID(s) carried in this delivery (informational)")
	deliverCmd.Flags().BoolVar(&deliverInterrupt, "interrupt", false, "Send interrupt keys before pasting")
	deliverCmd.Flags().BoolVar(&deliverNoReadyWait, "no-ready-wait", false, "Skip the readiness wait before pasting when verify=none (ignored when verify=hook)")
	deliverCmd.Flags().DurationVar(&deliverDeadline, "deadline", 0, "Overall deadline for readiness, paste, and confirmation (0 derives from the resolved delivery/ready spec)")
	deliverCmd.Flags().StringVar(&deliverSpecJSON, "spec-json", "", "JSON override for the delivery spec (same schema as SCION_HARNESS_DELIVERY)")
	deliverCmd.Flags().StringArrayVar(&deliverInterruptKeys, "interrupt-key", nil, "Tmux key(s) to send when --interrupt is set")
}

func runDeliver(cmd *cobra.Command, _ []string) error {
	if deliverCapabilitiesFlag {
		resolvedVerify := state.DeliveryVerifyNone
		if spec, err := resolveDeliverVerifiedSpec(os.Getenv, deliverSpecJSON, nil); err == nil {
			if spec.Disabled {
				resolvedVerify = ""
			} else if spec.Verify != "" {
				resolvedVerify = spec.Verify
			}
		}
		caps := deliverCapabilities{
			V:              1,
			Verify:         []string{state.DeliveryVerifyNone, state.DeliveryVerifyHook},
			Ready:          []string{state.ReadyStrategyHook, state.ReadyStrategyDelay, state.ReadyStrategyPane},
			ResolvedVerify: resolvedVerify,
		}
		b, err := json.Marshal(caps)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))
		return err
	}

	spec, err := resolveDeliverVerifiedSpec(os.Getenv, deliverSpecJSON, deliverInterruptKeys)
	if err != nil {
		return err
	}

	rawStdin, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxDeliverStdinBytes+1))
	if err != nil {
		return fmt.Errorf("read stdin: %w", err)
	}
	if int64(len(rawStdin)) > maxDeliverStdinBytes {
		return fmt.Errorf("stdin exceeds %d bytes", maxDeliverStdinBytes)
	}

	deadline := deliverDeadline
	if deadline <= 0 {
		deadline = computeDefaultDeliverDeadline(spec, initRunFilePath)
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), deadline)
	defer cancel()

	res := tmuxdeliver.DeliverVerified(ctx, spec, string(rawStdin), tmuxdeliver.VerifiedOptions{
		Runner:            deliverRunnerFn(),
		Interrupt:         deliverInterrupt,
		SkipReadyWait:     deliverNoReadyWait,
		InitRunPath:       initRunFilePath,
		ReadyMarkerPath:   harnessReadyFilePath,
		ReadyTimedOutPath: readyTimedOutFilePath,
		PromptEventsPath:  promptEventsFilePath,
		LockPath:          deliverLockPath,
		IsBusy:            deliverIsBusyFn,
		Now:               deliverNowFn,
		Sleep:             deliverSleepFn,
	})

	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))
	return err
}

// computeDefaultDeliverDeadline derives a command-level deadline that covers
// the resolved readiness timeout, settle period, verification/retry budget,
// extra-submit delays, and a safety margin, floored at defaultDeliverDeadline.
// This ensures legal harness ready timeouts (up to state.MaxReadyTimeout = 10m)
// and multi-attempt confirm windows are never prematurely cut off.
func computeDefaultDeliverDeadline(spec tmuxdeliver.VerifiedSpec, initRunPath string) time.Duration {
	strategy := spec.ReadyStrategy
	settle := spec.ReadySettle
	timeout := spec.ReadyTimeout

	if initRunPath != "" {
		if raw, err := dirfd.ReadFileNoFollow(initRunPath, readinessFileMaxBytes); err == nil {
			if run, parsed := state.ParseInitRunSpec(string(raw)); parsed {
				if strategy == "" {
					strategy = run.Spec.Strategy
				}
				if run.HasSpec {
					if settle <= 0 {
						settle = run.Spec.Settle
					}
					if timeout <= 0 && run.Mode == state.ReadyModeHook {
						timeout = run.Spec.Timeout
					}
				}
			}
		}
	}
	if strategy == "" {
		strategy = state.ReadyStrategyDelay
	}
	def := state.DefaultReadySpec(strategy)
	if settle < 0 {
		settle = def.Settle
	}
	if timeout <= 0 {
		if strategy == state.ReadyStrategyHook {
			timeout = def.Timeout
		} else {
			timeout = settle + 30*time.Second
		}
	}

	attempts := 1
	var verifyBudget time.Duration
	if spec.Verify == state.DeliveryVerifyHook {
		if spec.Retries > 0 {
			attempts = 1 + spec.Retries
		}
		vt := spec.VerifyTimeout
		if vt <= 0 {
			vt = state.DefaultDeliveryVerifyTimeout
		}
		verifyBudget = time.Duration(attempts) * vt
	}

	var extraBudget time.Duration
	if spec.ExtraSubmits > 0 && spec.ExtraSubmitDelay > 0 {
		extraBudget = time.Duration(attempts) * time.Duration(spec.ExtraSubmits) * spec.ExtraSubmitDelay
	}

	total := timeout + settle + verifyBudget + extraBudget + deliverDeadlineMargin
	if total < defaultDeliverDeadline {
		total = defaultDeliverDeadline
	}
	return total
}

func resolveDeliverVerifiedSpec(getenv func(string) string, specJSON string, interruptKeys []string) (tmuxdeliver.VerifiedSpec, error) {
	if state.HarnessDeliveryDisabled(getenv) || state.IsShellExecContainerEnv(getenv) {
		return tmuxdeliver.VerifiedSpec{Disabled: true}, nil
	}

	var readySpec api.ReadySpec
	if rawReady := strings.TrimSpace(getenv(state.HarnessReadyEnv)); rawReady != "" {
		if parsed, err := state.ParseReadySpecEnv(rawReady); err == nil {
			readySpec = parsed
		}
	}

	deliverySpec := api.DeliverySpec{
		SubmitKeys:       []string{"Enter"},
		ExtraSubmits:     2,
		ExtraSubmitDelay: 300 * time.Millisecond,
		Verify:           state.DeliveryVerifyNone,
		VerifyTimeout:    state.DefaultDeliveryVerifyTimeout,
		Retries:          state.DefaultDeliveryRetries,
	}
	if rawDel := strings.TrimSpace(getenv(state.HarnessDeliveryEnv)); rawDel != "" {
		if parsed, err := state.ParseDeliverySpecEnv(rawDel); err == nil {
			deliverySpec = parsed
		} else {
			log.Warn("sciontool deliver: failed to parse %s, using defaults (verify=none): %v", state.HarnessDeliveryEnv, err)
		}
	}
	if strings.TrimSpace(specJSON) != "" {
		parsed, err := state.ParseDeliverySpecEnv(specJSON)
		if err != nil {
			return tmuxdeliver.VerifiedSpec{}, fmt.Errorf("parse --spec-json: %w", err)
		}
		deliverySpec = parsed
	}

	return tmuxdeliver.VerifiedSpec{
		ReadyStrategy:    readySpec.Strategy,
		ReadySettle:      readySpec.Settle,
		ReadyTimeout:     readySpec.Timeout,
		ReadyPanePattern: readySpec.PanePattern,
		Disabled:         deliverySpec.Disabled,
		SubmitKeys:       deliverySpec.SubmitKeys,
		ExtraSubmits:     deliverySpec.ExtraSubmits,
		ExtraSubmitDelay: deliverySpec.ExtraSubmitDelay,
		InterruptKeys:    interruptKeys,
		Verify:           deliverySpec.Verify,
		VerifyEvents:     deliverySpec.VerifyEvents,
		VerifyTimeout:    deliverySpec.VerifyTimeout,
		Retries:          deliverySpec.Retries,
	}, nil
}

// sciontoolTmuxRunner runs tmux commands inside the container using
// rootexec.Resolve + rootexec.Env so root-context invocations cannot be
// hijacked via ambient PATH.
type sciontoolTmuxRunner struct{}

func (r *sciontoolTmuxRunner) Run(ctx context.Context, argv []string, stdin io.Reader) (string, error) {
	if len(argv) == 0 {
		return "", fmt.Errorf("empty argv")
	}
	bin, err := rootexec.Resolve(argv[0])
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, bin, argv[1:]...)
	var extraEnv []string
	if tmpdir := os.Getenv("TMUX_TMPDIR"); tmpdir != "" {
		extraEnv = append(extraEnv, "TMUX_TMPDIR="+tmpdir)
	}
	cmd.Env = rootexec.Env(extraEnv...)
	cmd.Stdin = stdin
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s: %w (output: %s)", argv[0], err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}
