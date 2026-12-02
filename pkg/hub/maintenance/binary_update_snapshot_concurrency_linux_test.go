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

//go:build linux

package maintenance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// hookSnapshotter is a DBSnapshotter backed by a custom function, for
// synchronizing concurrent snapshot and download tests.
type hookSnapshotter struct {
	fn func(ctx context.Context, from string, logger io.Writer) (string, error)
}

func (h *hookSnapshotter) SnapshotStatus() DBSnapshotStatus {
	return DBSnapshotStatus{Supported: true, Dir: fakeSnapshotDir}
}

func (h *hookSnapshotter) Snapshot(ctx context.Context, from string, logger io.Writer) (string, error) {
	return h.fn(ctx, from, logger)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// interceptTarball wraps e's HTTP transport so requests for the release
// tarball on objects.githubusercontent.com invoke fn instead of the default
// fakeGitHub response.
func interceptTarball(e *BinaryUpdateExecutor, tag string, fn func(r *http.Request, next http.RoundTripper) (*http.Response, error)) {
	tarballPath := downloadPath(tag, BinaryAssetName())
	base := e.httpClient.Transport
	e.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Host, "githubusercontent.com") && r.URL.Path == tarballPath {
				return fn(r, base)
			}
			return base.RoundTrip(r)
		}),
	}
}

// TestBinaryUpdate_SnapshotRunsConcurrentlyWithDownload proves that the
// database snapshot runs concurrently with the download+verify phase and
// that staging/activation/restart wait until the snapshot finishes.
func TestBinaryUpdate_SnapshotRunsConcurrentlyWithDownload(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.addRelease("nightly-20261023", "2026-10-23T04:00:00Z", "nightly-20261023")

	snapStarted := make(chan struct{})
	downloadDone := make(chan struct{})
	allowSnapFinish := make(chan struct{})
	stageCalled := make(chan struct{})

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	inst := &fakeInstaller{}
	e := newTestExecutor(gh, inst, "nightly-20261022")
	// Require that the snapshot has already started before the tarball
	// download completes. This fails on sequential code.
	interceptTarball(e, "nightly-20261023", func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
		select {
		case <-snapStarted:
		case <-time.After(2 * time.Second):
			return nil, errors.New("timed out waiting for snapshot to start concurrently")
		}
		resp, err := next.RoundTrip(r)
		close(downloadDone)
		return resp, err
	})

	wantSnap := fakeSnapshotDir + "/hub-nightly-20261022-20261029T070000Z.db"
	e.snapshots = &hookSnapshotter{
		fn: func(ctx context.Context, from string, _ io.Writer) (string, error) {
			record("snapshot:start")
			close(snapStarted)
			select {
			case <-allowSnapFinish:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			record("snapshot:done")
			return wantSnap, nil
		},
	}

	// Wrap installer via a small observer so we can detect if Stage runs
	// before allowSnapFinish is closed.
	e.installer = &observingInstaller{
		Installer: inst,
		onStage: func() {
			record("stage")
			close(stageCalled)
		},
	}

	type result struct {
		hook *PendingRestart
		log  string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		hook, log, err := runHooked(e, map[string]string{"target_version": "nightly-20261023"})
		done <- result{hook: hook, log: log, err: err}
	}()

	// Wait until download has finished.
	select {
	case <-downloadDone:
	case res := <-done:
		t.Fatalf("Run returned before download completed: err=%v\n%s", res.err, res.log)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for download to finish")
	}

	// Stage must NOT proceed while the snapshot is still in flight.
	select {
	case <-stageCalled:
		t.Fatal("Stage was called before the snapshot finished")
	case <-time.After(150 * time.Millisecond):
	}

	// Now let the snapshot complete; Stage, Activate, Restart must proceed.
	close(allowSnapFinish)

	var res result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Run to finish")
	}
	if res.err != nil {
		t.Fatalf("Run: %v\n%s", res.err, res.log)
	}
	if res.hook == nil || res.hook.Snapshot != wantSnap {
		t.Fatalf("hook = %+v, want Snapshot = %q", res.hook, wantSnap)
	}
	if !strings.Contains(res.log, "==> Database snapshot") {
		t.Fatalf("log missing snapshot header:\n%s", res.log)
	}

	mu.Lock()
	gotEvents := slices.Clone(events)
	mu.Unlock()
	wantEvents := []string{"snapshot:start", "snapshot:done", "stage"}
	if !slices.Equal(gotEvents, wantEvents) {
		t.Fatalf("events = %v, want %v", gotEvents, wantEvents)
	}
	wantCalls := []string{"preflight", "stage:nightly-20261023", "activate:staged-nightly-20261023", "restart"}
	if !slices.Equal(inst.calls, wantCalls) {
		t.Fatalf("installer calls = %v, want %v", inst.calls, wantCalls)
	}
}

// TestBinaryUpdate_SnapshotFailureAbortsDownload verifies that a snapshot
// failure cancels the in-flight download promptly, reports the snapshot error,
// and installs nothing.
func TestBinaryUpdate_SnapshotFailureAbortsDownload(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.addRelease("nightly-20261023", "2026-10-23T04:00:00Z", "nightly-20261023")

	downloadStarted := make(chan struct{})
	downloadCanceled := make(chan struct{})

	inst := &fakeInstaller{}
	e := newTestExecutor(gh, inst, "nightly-20261022")
	interceptTarball(e, "nightly-20261023", func(r *http.Request, _ http.RoundTripper) (*http.Response, error) {
		close(downloadStarted)
		select {
		case <-r.Context().Done():
			close(downloadCanceled)
			return nil, r.Context().Err()
		case <-time.After(2 * time.Second):
			return nil, errors.New("download was not canceled when snapshot failed")
		}
	})
	e.snapshots = &hookSnapshotter{
		fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
			select {
			case <-downloadStarted:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			return "", errors.New("not enough free disk space")
		},
	}

	hook, _, err := runHooked(e, map[string]string{"target_version": "nightly-20261023"})
	if err == nil || !strings.Contains(err.Error(), "database snapshot failed, nothing was installed") ||
		!strings.Contains(err.Error(), "not enough free disk space") {
		t.Fatalf("err = %v, want snapshot failure", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, should not report spurious context.Canceled", err)
	}
	if hook != nil || !slices.Equal(inst.calls, []string{"preflight"}) {
		t.Fatalf("hook = %+v, calls = %v; want preflight only", hook, inst.calls)
	}
	select {
	case <-downloadCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight download was not canceled when snapshot failed")
	}
}

// TestBinaryUpdate_DownloadFailureCancelsAndCleansSnapshot verifies that when
// the download fails, the in-flight snapshot is canceled, its partial file is
// cleaned up, its goroutine exits before Run returns, and the download error
// is reported cleanly.
func TestBinaryUpdate_DownloadFailureCancelsAndCleansSnapshot(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.addRelease("nightly-20261023", "2026-10-23T04:00:00Z", "nightly-20261023")

	snapDir := t.TempDir()
	snapStarted := make(chan struct{})
	snapExited := make(chan struct{})
	var snapSawCancel bool

	inst := &fakeInstaller{}
	e := newTestExecutor(gh, inst, "nightly-20261022")
	interceptTarball(e, "nightly-20261023", func(_ *http.Request, _ http.RoundTripper) (*http.Response, error) {
		select {
		case <-snapStarted:
		case <-time.After(2 * time.Second):
		}
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Status:     "502 Bad Gateway",
			Body:       io.NopCloser(strings.NewReader("upstream storage unavailable")),
		}, nil
	})
	e.snapshots = &hookSnapshotter{
		fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
			defer close(snapExited)
			target := filepath.Join(snapDir, "hub-nightly-20261022-20261029T070000Z.db")
			err := writeAtomically(target, func(_ string) error {
				close(snapStarted)
				<-ctx.Done()
				snapSawCancel = true
				return ctx.Err()
			})
			return "", err
		},
	}

	hook, _, err := runHooked(e, map[string]string{"target_version": "nightly-20261023"})
	if err == nil || !strings.Contains(err.Error(), "download failed") {
		t.Fatalf("err = %v, want download failure", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, should not report spurious context.Canceled from canceled snapshot", err)
	}
	// The snapshot goroutine must have already exited before Run returned.
	select {
	case <-snapExited:
	default:
		t.Fatal("snapshot goroutine still running after Run returned (goroutine leak)")
	}
	if !snapSawCancel {
		t.Fatal("snapshot context was not canceled when download failed")
	}
	entries, rerr := os.ReadDir(snapDir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover files in snapshot dir after cancel: %v", entries)
	}
	if hook != nil || !slices.Equal(inst.calls, []string{"preflight"}) {
		t.Fatalf("hook = %+v, calls = %v; want preflight only", hook, inst.calls)
	}
}

// TestBinaryUpdate_IndependentErrorsBothReported verifies that when both the
// download and the snapshot fail with independent non-cancellation errors,
// both errors are reported in the returned error regardless of which branch's
// peer cancellation fires first.
func TestBinaryUpdate_IndependentErrorsBothReported(t *testing.T) {
	t.Run("snapshot_cancels_peer_before_download_returns", func(t *testing.T) {
		gh := newFakeGitHub(t)
		gh.addRelease("nightly-20261023", "2026-10-23T04:00:00Z", "nightly-20261023")

		downloadReached := make(chan struct{})

		inst := &fakeInstaller{}
		e := newTestExecutor(gh, inst, "nightly-20261022")
		interceptTarball(e, "nightly-20261023", func(r *http.Request, _ http.RoundTripper) (*http.Response, error) {
			close(downloadReached)
			// Wait until the snapshot failure has already canceled dlCtx before
			// returning an independent HTTP 500 error. Even with dlCtx canceled,
			// the independent HTTP failure must not be misclassified as a
			// secondary context.Canceled error.
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
				return nil, errors.New("timed out waiting for snapshot failure to cancel download context")
			}
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Status:     "500 Internal Server Error",
				Body:       io.NopCloser(strings.NewReader("mirror error")),
			}, nil
		})
		e.snapshots = &hookSnapshotter{
			fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
				select {
				case <-downloadReached:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				return "", errors.New("disk I/O error")
			},
		}

		var log bytes.Buffer
		err := e.Run(context.Background(), &log, map[string]string{"target_version": "nightly-20261023"})
		if err == nil {
			t.Fatal("expected error when both download and snapshot fail")
		}
		msg := err.Error()
		if !strings.Contains(msg, "download failed") || !strings.Contains(msg, "disk I/O error") {
			t.Fatalf("err = %q, want both download and snapshot errors", msg)
		}
	})

	t.Run("download_cancels_snapshot_before_snapshot_returns", func(t *testing.T) {
		gh := newFakeGitHub(t)
		gh.addRelease("nightly-20261023", "2026-10-23T04:00:00Z", "nightly-20261023")

		inst := &fakeInstaller{}
		e := newTestExecutor(gh, inst, "nightly-20261022")
		interceptTarball(e, "nightly-20261023", func(_ *http.Request, _ http.RoundTripper) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Status:     "500 Internal Server Error",
				Body:       io.NopCloser(strings.NewReader("mirror error")),
			}, nil
		})
		e.snapshots = &hookSnapshotter{
			fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
				// Wait until the download failure has canceled snapCtx before
				// returning an independent non-cancellation I/O error.
				select {
				case <-ctx.Done():
				case <-time.After(2 * time.Second):
					return "", errors.New("timed out waiting for download failure to cancel snapshot context")
				}
				return "", errors.New("disk I/O error")
			},
		}

		var log bytes.Buffer
		err := e.Run(context.Background(), &log, map[string]string{"target_version": "nightly-20261023"})
		if err == nil {
			t.Fatal("expected error when both download and snapshot fail")
		}
		msg := err.Error()
		if !strings.Contains(msg, "download failed") || !strings.Contains(msg, "disk I/O error") {
			t.Fatalf("err = %q, want both download and snapshot errors", msg)
		}
	})
}

// TestBinaryUpdate_SnapshotFailureDuringVerifyReportsOnlySnapshotError verifies
// that when a snapshot fails while VerifyScionBinary's subprocess is running
// and cancelPeer kills that subprocess (producing *exec.ExitError rather than
// context.Canceled), Run reports only the snapshot error.
func TestBinaryUpdate_SnapshotFailureDuringVerifyReportsOnlySnapshotError(t *testing.T) {
	gh := newFakeGitHub(t)
	verifyMarker := filepath.Join(t.TempDir(), "verify-started")
	script := "#!/bin/sh\n: > '" + verifyMarker + "'\nexec sleep 30\n"
	tarball := createTestTarball(t, map[string][]byte{"scion": []byte(script)})
	sum := sha256.Sum256(tarball)
	asset := BinaryAssetName()
	gh.files[downloadPath("nightly-20261023", asset)] = tarball
	gh.files[downloadPath("nightly-20261023", ChecksumsAssetName)] = []byte(fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset))
	gh.setRelease("nightly-20261023", "2026-10-23T04:00:00Z",
		"https://github.com"+downloadPath("nightly-20261023", asset),
		"https://github.com"+downloadPath("nightly-20261023", ChecksumsAssetName))

	inst := &fakeInstaller{}
	e := newTestExecutor(gh, inst, "nightly-20261022")
	e.snapshots = &hookSnapshotter{
		fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(verifyMarker); err == nil {
					break
				}
				if time.Now().After(deadline) {
					return "", errors.New("timed out waiting for VerifyScionBinary to start")
				}
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(10 * time.Millisecond):
				}
			}
			return "", errors.New("not enough free disk space")
		},
	}

	hook, _, err := runHooked(e, map[string]string{"target_version": "nightly-20261023"})
	if err == nil || !strings.Contains(err.Error(), "database snapshot failed, nothing was installed: not enough free disk space") {
		t.Fatalf("err = %v, want snapshot failure only", err)
	}
	if strings.Contains(err.Error(), "verification failed") || strings.Contains(err.Error(), "signal: killed") {
		t.Fatalf("err = %v, must not include secondary verification cancellation", err)
	}
	if hook != nil || !slices.Equal(inst.calls, []string{"preflight"}) {
		t.Fatalf("hook = %+v, calls = %v; want preflight only", hook, inst.calls)
	}
}

type observingInstaller struct {
	Installer
	onStage func()
}

func (o *observingInstaller) Stage(ctx context.Context, tag, binaryPath string) (string, error) {
	if o.onStage != nil {
		o.onStage()
	}
	return o.Installer.Stage(ctx, tag, binaryPath)
}
