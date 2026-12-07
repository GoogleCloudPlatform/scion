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
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const (
	defaultAppSyncWatchDebounce     = 300 * time.Millisecond
	defaultAppSyncWatchPollInterval = 500 * time.Millisecond
)

var (
	projectAppSyncWatch        bool
	projectAppSyncDryRun       bool
	projectAppSyncYes          bool
	projectAppSyncDebounce     time.Duration
	projectAppSyncPollInterval time.Duration
)

var projectAppSyncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Re-snapshot a workstation-local Scion Application from disk",
	Long: `Re-snapshot a workstation-local (source_kind=local) Scion Application from
its bound local directory and apply any updates to the project.

The resulting snapshot is still immutable and mounted read-only into agents.
Only supported on workstation Hubs; hosted Hubs refuse local application sources.

Pass --watch to monitor the local application directory and trigger debounced
re-snapshot syncs automatically whenever files change.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if projectAppSyncWatch && projectAppSyncDryRun {
			return newUsageError("--watch cannot be combined with --dry-run")
		}
		if projectAppSyncDebounce < 0 {
			return newUsageError("--debounce must be non-negative")
		}
		if projectAppSyncPollInterval <= 0 {
			return newUsageError("--poll-interval must be positive")
		}
		format, err := settingsOutputFormat()
		if err != nil {
			return err
		}
		client, projectID, err := resolveProjectForApp()
		if err != nil {
			return err
		}

		opts := projectAppSyncOptions{
			DryRun:       projectAppSyncDryRun,
			Yes:          projectAppSyncYes,
			JSONOut:      format == "json",
			IsTTY:        term.IsTerminal(int(os.Stdin.Fd())),
			Debounce:     projectAppSyncDebounce,
			PollInterval: projectAppSyncPollInterval,
			In:           cmd.InOrStdin(),
			Out:          cmd.OutOrStdout(),
			ErrOut:       cmd.ErrOrStderr(),
		}

		if projectAppSyncWatch {
			sigCtx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runProjectAppSyncWatch(sigCtx, client.Projects(), projectID, opts)
		}

		ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
		defer cancel()
		return runProjectAppSyncOnce(ctx, client.Projects(), projectID, opts)
	},
}

func init() {
	projectAppSyncCmd.Flags().BoolVarP(&projectAppSyncWatch, "watch", "w", false,
		"Watch the local application directory and re-sync on changes")
	projectAppSyncCmd.Flags().BoolVar(&projectAppSyncDryRun, "dry-run", false,
		"Preview the sync plan without applying changes")
	projectAppSyncCmd.Flags().BoolVarP(&projectAppSyncYes, "yes", "y", false,
		"Automatically confirm sync and acknowledge executable content changes")
	projectAppSyncCmd.Flags().DurationVar(&projectAppSyncDebounce, "debounce", defaultAppSyncWatchDebounce,
		"Debounce interval before triggering a sync after filesystem changes (--watch)")
	projectAppSyncCmd.Flags().DurationVar(&projectAppSyncPollInterval, "poll-interval", defaultAppSyncWatchPollInterval,
		"Polling interval for detecting local directory changes (--watch)")
}

type projectAppSyncOptions struct {
	DryRun       bool
	Yes          bool
	WatchMode    bool
	JSONOut      bool
	IsTTY        bool
	Debounce     time.Duration
	PollInterval time.Duration
	In           io.Reader
	Out          io.Writer
	ErrOut       io.Writer
}

func runProjectAppSyncOnce(ctx context.Context, projects hubclient.ProjectService, projectID string, opts projectAppSyncOptions) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}

	appResp, err := projects.GetApp(ctx, projectID)
	if err != nil {
		return err
	}
	if appResp == nil || appResp.Binding == nil {
		return fmt.Errorf("no application is bound to this project")
	}
	binding := appResp.Binding
	if binding.SourceKind != "local" {
		return fmt.Errorf("project application %q has source_kind=%q; sync only supports workstation-local (source_kind=local) bindings",
			binding.Name, binding.SourceKind)
	}

	dryResp, err := projects.SyncApp(ctx, projectID, &hubclient.ProjectAppSyncRequest{
		DryRun: true,
	})
	if err != nil {
		return err
	}

	if opts.DryRun {
		return renderProjectAppSyncOutput(out, dryResp, opts.JSONOut)
	}

	if dryResp.Unchanged {
		unchangedResp := *dryResp
		unchangedResp.DryRun = false
		if unchangedResp.Binding == nil {
			unchangedResp.Binding = binding
		}
		return renderProjectAppSyncOutput(out, &unchangedResp, opts.JSONOut)
	}

	if dryResp.Plan != nil {
		if len(dryResp.Plan.Conflicts) > 0 {
			return fmt.Errorf("sync plan has %d unresolved naming conflict(s); resolve before syncing", len(dryResp.Plan.Conflicts))
		}
		if len(dryResp.Plan.Violations) > 0 {
			return fmt.Errorf("sync plan failed validation with %d violation(s)", len(dryResp.Plan.Violations))
		}
	}

	ackExec := false
	if dryResp.Plan != nil && len(dryResp.Plan.ExecutableChanges) > 0 {
		if opts.Yes {
			ackExec = true
		} else if opts.WatchMode || opts.JSONOut || !opts.IsTTY {
			return fmt.Errorf("sync introduces %d executable content change(s); re-run with --yes to acknowledge",
				len(dryResp.Plan.ExecutableChanges))
		} else {
			_, _ = fmt.Fprintf(out, "Executable content changes detected (%d):\n", len(dryResp.Plan.ExecutableChanges))
			for _, ec := range dryResp.Plan.ExecutableChanges {
				_, _ = fmt.Fprintf(out, "  - [%s] %s %s: %s\n", safeLine(ec.Op), safeLine(ec.Kind), safeLine(ec.Target), safeLine(ec.Summary))
			}
			_, _ = fmt.Fprint(out, "Proceed and acknowledge executable changes? [y/N]: ")
			reader := bufio.NewReader(in)
			line, readErr := reader.ReadString('\n')
			if readErr != nil && readErr != io.EOF {
				return fmt.Errorf("read confirmation: %w", readErr)
			}
			answer := strings.ToLower(strings.TrimSpace(line))
			if answer != "y" && answer != "yes" {
				return fmt.Errorf("sync aborted by user")
			}
			ackExec = true
		}
	}

	applied, err := projects.SyncApp(ctx, projectID, &hubclient.ProjectAppSyncRequest{
		DryRun:                       false,
		ExpectedRevision:             binding.Revision,
		ExpectedDigest:               dryResp.SnapshotDigest,
		AcknowledgeExecutableContent: ackExec,
	})
	if err != nil {
		return err
	}
	return renderProjectAppSyncOutput(out, applied, opts.JSONOut)
}

func renderProjectAppSyncOutput(out io.Writer, resp *hubclient.ProjectAppSyncResponse, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	if resp.DryRun {
		if resp.Unchanged {
			_, _ = fmt.Fprintf(out, "Dry run: application is up to date (%s).\n", resp.SnapshotDigest)
			return nil
		}
		_, _ = fmt.Fprintf(out, "Dry run: target snapshot digest %s\n", resp.SnapshotDigest)
		printProjectAppPlanSummary(out, resp.Plan)
		return nil
	}
	if resp.Unchanged {
		_, _ = fmt.Fprintf(out, "Application is already up to date (%s).\n", resp.SnapshotDigest)
		return nil
	}
	rev := int64(0)
	if resp.Binding != nil {
		rev = resp.Binding.Revision
	}
	_, _ = fmt.Fprintf(out, "Synced application snapshot %s (revision %d, read-only).\n", resp.SnapshotDigest, rev)
	printProjectAppPlanSummary(out, resp.Plan)
	return nil
}

func printProjectAppPlanSummary(out io.Writer, plan *hubclient.ProjectAppUpgradePlan) {
	if plan == nil {
		return
	}
	for _, it := range plan.Items {
		if it.Op == "unchanged" {
			continue
		}
		_, _ = fmt.Fprintf(out, "  %s %s/%s\n", safeLine(it.Op), safeLine(it.Kind), safeLine(it.Slug))
	}
	for _, ec := range plan.ExecutableChanges {
		_, _ = fmt.Fprintf(out, "  exec [%s] %s %s\n", safeLine(ec.Op), safeLine(ec.Kind), safeLine(ec.Target))
	}
}

func runProjectAppSyncWatch(ctx context.Context, projects hubclient.ProjectService, projectID string, opts projectAppSyncOptions) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	errOut := opts.ErrOut
	if errOut == nil {
		errOut = os.Stderr
	}

	appResp, err := projects.GetApp(ctx, projectID)
	if err != nil {
		return err
	}
	if appResp == nil || appResp.Binding == nil {
		return fmt.Errorf("no application is bound to this project")
	}
	binding := appResp.Binding
	if binding.SourceKind != "local" {
		return fmt.Errorf("project application %q has source_kind=%q; sync --watch only supports workstation-local (source_kind=local) bindings",
			binding.Name, binding.SourceKind)
	}
	localDir := binding.SourceURL
	if localDir == "" {
		return fmt.Errorf("local application binding has an empty source path")
	}

	opts.WatchMode = true
	syncOnce := func(syncCtx context.Context) error {
		callCtx, cancel := context.WithTimeout(syncCtx, 2*time.Minute)
		defer cancel()
		return runProjectAppSyncOnce(callCtx, projects, projectID, opts)
	}

	if !opts.JSONOut {
		_, _ = fmt.Fprintf(out, "Watching local application %s (%s)...\n", safeLine(binding.Name), safeLine(localDir))
	}
	// Perform an initial sync so the Hub matches disk at watch start.
	if err := syncOnce(ctx); err != nil && ctx.Err() == nil {
		_, _ = fmt.Fprintf(errOut, "Initial sync error: %v\n", err)
	}

	return watchLocalAppDir(ctx, localDir, opts.PollInterval, opts.Debounce, func(syncCtx context.Context) {
		if err := syncOnce(syncCtx); err != nil && syncCtx.Err() == nil {
			_, _ = fmt.Fprintf(errOut, "Sync error: %v\n", err)
		}
	})
}

type appSyncWatchTimer interface {
	Chan() <-chan time.Time
	Reset(d time.Duration)
	Stop()
}

type appSyncWatchClock interface {
	NewTicker(d time.Duration) (ch <-chan time.Time, stop func())
	NewTimer(d time.Duration) appSyncWatchTimer
	PollDone()
}

type realAppSyncWatchClock struct{}

func (realAppSyncWatchClock) NewTicker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

func (realAppSyncWatchClock) NewTimer(d time.Duration) appSyncWatchTimer {
	return &realAppSyncWatchTimer{t: time.NewTimer(d)}
}

func (realAppSyncWatchClock) PollDone() {}

type realAppSyncWatchTimer struct {
	t *time.Timer
}

func (r *realAppSyncWatchTimer) Chan() <-chan time.Time { return r.t.C }

func (r *realAppSyncWatchTimer) Reset(d time.Duration) {
	if !r.t.Stop() {
		select {
		case <-r.t.C:
		default:
		}
	}
	r.t.Reset(d)
}

func (r *realAppSyncWatchTimer) Stop() {
	if !r.t.Stop() {
		select {
		case <-r.t.C:
		default:
		}
	}
}

// watchLocalAppDir polls dir for filesystem changes (skipping .git) and invokes
// onChange after changes settle for debounce. Exits cleanly when ctx is cancelled.
func watchLocalAppDir(
	ctx context.Context,
	dir string,
	pollInterval time.Duration,
	debounce time.Duration,
	onChange func(context.Context),
) error {
	return watchLocalAppDirWithClock(ctx, dir, pollInterval, debounce, realAppSyncWatchClock{}, onChange)
}

func watchLocalAppDirWithClock(
	ctx context.Context,
	dir string,
	pollInterval time.Duration,
	debounce time.Duration,
	clock appSyncWatchClock,
	onChange func(context.Context),
) error {
	if pollInterval <= 0 {
		pollInterval = defaultAppSyncWatchPollInterval
	}
	if debounce < 0 {
		debounce = 0
	}
	if clock == nil {
		clock = realAppSyncWatchClock{}
	}

	lastFP, err := fingerprintLocalAppDir(dir)
	if err != nil {
		return fmt.Errorf("watch local application directory %q: %w", dir, err)
	}

	pollCh, stopPoll := clock.NewTicker(pollInterval)
	defer stopPoll()

	var (
		debounceTimer appSyncWatchTimer
		debounceCh    <-chan time.Time
		dirty         bool
	)
	stopDebounce := func() {
		if debounceTimer != nil {
			debounceTimer.Stop()
		}
		debounceCh = nil
	}
	defer stopDebounce()

	resetDebounce := func() {
		if debounce == 0 {
			dirty = false
			onChange(ctx)
			return
		}
		dirty = true
		if debounceTimer == nil {
			debounceTimer = clock.NewTimer(debounce)
		} else {
			debounceTimer.Reset(debounce)
		}
		debounceCh = debounceTimer.Chan()
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-pollCh:
			if fp, fpErr := fingerprintLocalAppDir(dir); fpErr == nil && fp != lastFP {
				lastFP = fp
				resetDebounce()
			}
			// If fpErr != nil, directory may be momentarily unavailable during atomic
			// editor saves; skip this tick and retry on the next poll.
			clock.PollDone()
		case <-debounceCh:
			debounceCh = nil
			if !dirty {
				continue
			}
			dirty = false
			onChange(ctx)
			// Refresh fingerprint after sync in case files changed during the sync.
			if fp, fpErr := fingerprintLocalAppDir(dir); fpErr == nil && fp != lastFP {
				lastFP = fp
				resetDebounce()
			}
		}
	}
}

// fingerprintLocalAppDir computes a deterministic metadata fingerprint of all
// non-.git entries under dir so watchLocalAppDir detects creates, edits,
// deletes, renames, and permission changes cross-platform.
func fingerprintLocalAppDir(dir string) (string, error) {
	var records []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dir {
			return nil
		}
		if d.IsDir() && strings.EqualFold(d.Name(), ".git") {
			return fs.SkipDir
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		records = append(records, fmt.Sprintf("%s|%d|%d|%d",
			filepath.ToSlash(rel),
			uint32(info.Mode()),
			info.Size(),
			info.ModTime().UnixNano(),
		))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(records)
	h := sha256.New()
	for _, rec := range records {
		_, _ = io.WriteString(h, rec)
		_, _ = io.WriteString(h, "\n")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
