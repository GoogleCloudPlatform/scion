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
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/spf13/cobra"
)

const brokerPrewarmShort = "Prewarm rootless Podman keep-id image layers"

var (
	brokerPrewarmPull    bool
	brokerPrewarmTimeout time.Duration
)

var brokerPrewarmCmd = &cobra.Command{
	Use:   "prewarm <image> [image...]",
	Short: brokerPrewarmShort,
	Long: `Prewarm ID-mapped image layers in rootless Podman storage for --userns=keep-id.

On rootless Podman brokers with subordinate UID/GID ranges, the first container
created from an image with --userns=keep-id:uid=1000,gid=1000 triggers Podman to
create ID-mapped copies of every image layer while holding exclusive storage
locks (userns.lock, layers.lock, images.lock). For large images (4+ GB), this
one-time copy can take several minutes and cause initial agent launches or
concurrent status checks to time out.

Running this command prepares each image's ID-mapped layers ahead of time by
creating and immediately removing a non-started container with the same
--userns=keep-id mapping; Podman retains the mapped image layers in storage so
subsequent agent launches start quickly.

On non-Podman runtimes, rootful Podman, or single-UID rootless Podman hosts,
this command reports that prewarming is not needed and exits cleanly.

Examples:
  # Prewarm a locally pulled agent image
  scion runtime-broker prewarm ghcr.io/example/scion-gemini-cli:latest

  # Pull missing images first and prewarm multiple images
  scion runtime-broker prewarm --pull ghcr.io/example/scion-claude:latest ghcr.io/example/scion-gemini-cli:latest`,
	Args: cobra.MinimumNArgs(1),
	RunE: runBrokerPrewarm,
}

func init() {
	brokerCmd.AddCommand(brokerPrewarmCmd)
	brokerPrewarmCmd.Flags().BoolVar(&brokerPrewarmPull, "pull", false, "Pull images that are not present locally before prewarming")
	brokerPrewarmCmd.Flags().DurationVar(&brokerPrewarmTimeout, "timeout", 15*time.Minute, "Maximum time to wait for each image to prewarm")
}

type brokerPrewarmImageResult struct {
	Image      string `json:"image"`
	Status     string `json:"status"`
	DurationMs int64  `json:"durationMs,omitempty"`
}

type brokerPrewarmOutput struct {
	Runtime string                     `json:"runtime"`
	Status  string                     `json:"status"`
	Reason  string                     `json:"reason,omitempty"`
	Images  []brokerPrewarmImageResult `json:"images,omitempty"`
}

func validateBrokerPrewarmArgs(images []string, timeout time.Duration) error {
	if timeout <= 0 {
		return newUsageError("--timeout must be greater than zero (got %s)", timeout)
	}
	if len(images) == 0 {
		return newUsageError("at least one image reference is required")
	}
	for _, img := range images {
		if err := runtime.ValidatePodmanImageRef(img); err != nil {
			return newUsageError("%v", err)
		}
	}
	return nil
}

func runBrokerPrewarm(cmd *cobra.Command, args []string) error {
	if err := validateBrokerPrewarmArgs(args, brokerPrewarmTimeout); err != nil {
		return err
	}
	// Default to the broker's own global settings unless --project was
	// explicitly passed, matching host-level broker commands (e.g. join) so
	// running inside an arbitrary project directory does not override the
	// broker's runtime configuration.
	gp := projectPath
	if gp == "" {
		gp = "global"
	}

	rt := runtime.GetRuntime(gp, profile)
	return runBrokerPrewarmWithRuntime(cmd.Context(), cmd, rt, args, brokerPrewarmPull, brokerPrewarmTimeout)
}

func runBrokerPrewarmWithRuntime(ctx context.Context, cmd *cobra.Command, rt runtime.Runtime, images []string, pull bool, timeout time.Duration) error {
	if err := validateBrokerPrewarmArgs(images, timeout); err != nil {
		return err
	}
	if errRT, ok := rt.(*runtime.ErrorRuntime); ok {
		return errRT.Err
	}

	writeResult := func(out brokerPrewarmOutput) error {
		if isJSONOutput() {
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(out)
		}
		if out.Status == "skipped" {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Skipped prewarm (%s): %s\n", out.Runtime, out.Reason)
			return nil
		}
		for _, img := range out.Images {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Prewarmed %s (%s)\n", img.Image, (time.Duration(img.DurationMs) * time.Millisecond).String())
		}
		return nil
	}

	pr, ok := rt.(*runtime.PodmanRuntime)
	if !ok {
		return writeResult(brokerPrewarmOutput{
			Runtime: rt.Name(),
			Status:  "skipped",
			Reason:  "runtime does not use rootless Podman --userns=keep-id layer mapping",
		})
	}
	if !pr.Rootless {
		return writeResult(brokerPrewarmOutput{
			Runtime: pr.Name(),
			Status:  "skipped",
			Reason:  "Podman is running in rootful mode; --userns=keep-id layer mapping is not used",
		})
	}
	if pr.SingleUID {
		return writeResult(brokerPrewarmOutput{
			Runtime: pr.Name(),
			Status:  "skipped",
			Reason:  "rootless Podman is in single-UID mode; --userns=keep-id layer mapping is not used",
		})
	}

	if ctx == nil {
		ctx = context.Background()
	}

	results := make([]brokerPrewarmImageResult, 0, len(images))
	for _, image := range images {
		start := time.Now()
		imgCtx, cancel := context.WithTimeout(ctx, timeout)

		var err error
		if pull {
			var exists bool
			exists, err = pr.ImageExists(imgCtx, image)
			if err == nil && !exists {
				err = pr.PullImage(imgCtx, image)
			}
		}
		// Always verify keep-id prewarm after PullImage as well: if PullImage's
		// internal prewarm succeeded, PrewarmKeepID returns immediately from
		// cache; if it failed (swallowed as a warning by PullImage), this call
		// surfaces the error instead of falsely reporting success.
		if err == nil {
			err = pr.PrewarmKeepID(imgCtx, image)
		}
		cancel()
		if err != nil {
			return fmt.Errorf("failed to prewarm image %q: %w", image, err)
		}

		results = append(results, brokerPrewarmImageResult{
			Image:      image,
			Status:     "prewarmed",
			DurationMs: time.Since(start).Milliseconds(),
		})
	}

	return writeResult(brokerPrewarmOutput{
		Runtime: pr.Name(),
		Status:  "prewarmed",
		Images:  results,
	})
}
