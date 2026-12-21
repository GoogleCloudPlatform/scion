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

package telemetry

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

func newOutboxFixtureHome(t *testing.T) (*AnalyticsOutbox, string) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	dir := HubAnalyticsOutboxDirFor(home)
	o, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	if _, err := o.PinHubID("hub-test"); err != nil {
		t.Fatalf("PinHubID: %v", err)
	}
	return o, home
}

func TestOutboxFinalizeRefusesNonRegularFinalizingEntries(t *testing.T) {
	const sentinel = "external-sentinel-content-must-not-be-copied\n"

	cases := []struct {
		name  string
		setup func(t *testing.T, outboxDir, extPath string) string
		want  error
	}{
		{
			name: "symlink",
			setup: func(t *testing.T, outboxDir, extPath string) string {
				name := "finalizing-00000000000000000001.jsonl"
				if err := os.Symlink(extPath, filepath.Join(outboxDir, name)); err != nil {
					t.Fatal(err)
				}
				return name
			},
			want: privatefs.ErrReparsePoint,
		},
		{
			name: "hardlink",
			setup: func(t *testing.T, outboxDir, extPath string) string {
				name := "finalizing-00000000000000000002.jsonl"
				if err := os.Link(extPath, filepath.Join(outboxDir, name)); err != nil {
					t.Fatal(err)
				}
				return name
			},
			want: ErrOutboxHardLinkRefused,
		},
		{
			name: "fifo",
			setup: func(t *testing.T, outboxDir, _ string) string {
				name := "finalizing-00000000000000000003.jsonl"
				if err := unix.Mkfifo(filepath.Join(outboxDir, name), 0o600); err != nil {
					t.Fatal(err)
				}
				return name
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o, _ := newOutboxFixtureHome(t)
			extDir := t.TempDir()
			extPath := filepath.Join(extDir, "target.txt")
			if err := os.WriteFile(extPath, []byte(sentinel), 0o600); err != nil {
				t.Fatal(err)
			}

			name := tc.setup(t, o.Dir(), extPath)

			done := make(chan error, 1)
			go func() {
				_, err := o.finalizeFile(name, "hub-test")
				done <- err
			}()

			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("finalizeFile(%s) succeeded; want refusal", name)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Errorf("finalizeFile(%s) err = %v, want %v", name, err, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("finalizeFile(%s) blocked on non-regular entry", name)
			}

			if dl, err := os.ReadFile(filepath.Join(o.Dir(), "dead_letter.jsonl")); err == nil {
				if strings.Contains(string(dl), sentinel) {
					t.Fatalf("external content leaked into dead_letter.jsonl: %q", dl)
				}
			}
			if got, err := os.ReadFile(extPath); err != nil || string(got) != sentinel {
				t.Fatalf("external target altered: content=%q err=%v", got, err)
			}
		})
	}
}

func TestOutboxRefusesSymlinkAndHardLinkStateFiles(t *testing.T) {
	const original = "original-external-data\n"

	for _, kind := range []string{"symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			plant := func(t *testing.T, linkPath, extPath string) {
				t.Helper()
				_ = os.Remove(linkPath)
				if kind == "symlink" {
					if err := os.Symlink(extPath, linkPath); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Link(extPath, linkPath); err != nil {
						t.Fatal(err)
					}
				}
			}

			t.Run("staging", func(t *testing.T) {
				o, _ := newOutboxFixtureHome(t)
				extPath := filepath.Join(t.TempDir(), "ext-staging")
				if err := os.WriteFile(extPath, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				chowned := false
				o.owner = &OutboxOwner{UID: 1000, GID: 1000}
				o.geteuid = func() int { return 0 }
				o.chown = func(p string, _, _ int) error {
					if filepath.Base(p) == "staging.jsonl" {
						chowned = true
					}
					return nil
				}
				plant(t, filepath.Join(o.Dir(), "staging.jsonl"), extPath)

				if _, err := o.AppendUsage(draftUsage(telemetrycontract.SourceIdentityComposite, "cmp:1", 1)); err == nil {
					t.Fatalf("AppendUsage with %s staging.jsonl succeeded; want refusal", kind)
				}
				if chowned {
					t.Fatal("ownership hook was invoked for pre-existing non-regular/linked staging.jsonl")
				}
				if got, err := os.ReadFile(extPath); err != nil || string(got) != original {
					t.Fatalf("external staging target modified: %q err=%v", got, err)
				}
			})

			t.Run("dead_letter", func(t *testing.T) {
				o, _ := newOutboxFixtureHome(t)
				extPath := filepath.Join(t.TempDir(), "ext-dead-letter")
				if err := os.WriteFile(extPath, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				plant(t, filepath.Join(o.Dir(), "dead_letter.jsonl"), extPath)

				if err := o.deadLetter([]byte(`{"bad":true}`)); err == nil {
					t.Fatalf("deadLetter with %s dead_letter.jsonl succeeded; want refusal", kind)
				}
				if got, err := os.ReadFile(extPath); err != nil || string(got) != original {
					t.Fatalf("external dead_letter target modified: %q err=%v", got, err)
				}
			})

			t.Run("intent", func(t *testing.T) {
				o, _ := newOutboxFixtureHome(t)
				extPath := filepath.Join(t.TempDir(), "ext-intent")
				if err := os.WriteFile(extPath, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				plant(t, filepath.Join(o.Dir(), "intent"), extPath)

				if err := o.writeIntent(appendIntent{EventID: "ev-1", Seq: 1}); err == nil {
					t.Fatalf("writeIntent with %s intent succeeded; want refusal", kind)
				}
				if _, err := o.recoverIntent(); err == nil {
					t.Fatalf("recoverIntent with %s intent succeeded; want refusal", kind)
				}
				if got, err := os.ReadFile(extPath); err != nil || string(got) != original {
					t.Fatalf("external intent target modified: %q err=%v", got, err)
				}
			})

			t.Run("cursor", func(t *testing.T) {
				o, _ := newOutboxFixtureHome(t)
				extPath := filepath.Join(t.TempDir(), "ext-cursor")
				if err := os.WriteFile(extPath, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				plant(t, filepath.Join(o.Dir(), "cursor"), extPath)

				if err := o.writeCursor(1, 10); err == nil {
					t.Fatalf("writeCursor with %s cursor succeeded; want refusal", kind)
				}
				if _, _, err := o.readCursor(); err == nil {
					t.Fatalf("readCursor with %s cursor succeeded; want refusal", kind)
				}
				if got, err := os.ReadFile(extPath); err != nil || string(got) != original {
					t.Fatalf("external cursor target modified: %q err=%v", got, err)
				}
			})

			t.Run("lock", func(t *testing.T) {
				o, _ := newOutboxFixtureHome(t)
				extPath := filepath.Join(t.TempDir(), "ext-lock")
				if err := os.WriteFile(extPath, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				plant(t, filepath.Join(o.Dir(), "lock"), extPath)

				if unlock, err := o.lock(); err == nil {
					unlock()
					t.Fatalf("lock with %s lock file succeeded; want refusal", kind)
				}
			})
		})
	}
}

func TestOutboxRefusesSymlinkedDirectories(t *testing.T) {
	t.Run("index_symlink_blocks_expire_and_removeIndexBatch", func(t *testing.T) {
		o, _ := newOutboxFixtureHome(t)
		extDir := t.TempDir()
		extFile := filepath.Join(extDir, "keep-me")
		if err := os.WriteFile(extFile, []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(extFile, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		if err := os.RemoveAll(o.indexDir()); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extDir, o.indexDir()); err != nil {
			t.Fatal(err)
		}

		if _, err := o.ExpireIndex(); err == nil {
			t.Fatal("ExpireIndex on symlinked index/ succeeded; want refusal")
		}
		if _, err := o.removeIndexBatch([]indexAge{{name: "keep-me", mod: time.Now()}}); err == nil {
			t.Fatal("removeIndexBatch on symlinked index/ succeeded; want refusal")
		}
		if _, err := os.Stat(extFile); err != nil {
			t.Fatalf("external file in symlinked index target was removed: %v", err)
		}
	})

	t.Run("relocated_symlink_blocks_summary_and_drain", func(t *testing.T) {
		o, _ := newOutboxFixtureHome(t)
		extDir := t.TempDir()
		extHub := filepath.Join(extDir, "hub-test")
		if err := os.MkdirAll(extHub, 0o700); err != nil {
			t.Fatal(err)
		}
		extFile := filepath.Join(extHub, "hub_id")
		if err := os.WriteFile(extFile, []byte("hub-test"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extDir, o.path(relocatedDirName)); err != nil {
			t.Fatal(err)
		}

		if _, err := o.readRelocatedMarker(); !errors.Is(err, privatefs.ErrReparsePoint) {
			t.Errorf("readRelocatedMarker err = %v, want ErrReparsePoint", err)
		}
		if _, _, err := o.parkedSummary(); !errors.Is(err, privatefs.ErrReparsePoint) {
			t.Errorf("parkedSummary err = %v, want ErrReparsePoint", err)
		}
		if o.hasParkedForHub("hub-test") {
			t.Error("hasParkedForHub returned true through symlinked relocated/")
		}
		if _, err := o.drainParkedForHub(context.Background(), "hub-test", func(context.Context, []byte) error { return nil }); err != nil {
			t.Errorf("drainParkedForHub returned unexpected error when hasParkedForHub is false: %v", err)
		}
		if _, err := os.Stat(extFile); err != nil {
			t.Fatalf("external file under symlinked relocated/ was removed: %v", err)
		}
	})

	t.Run("outbox_dir_symlink_blocks_open_and_markers", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		scionDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(scionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		extDir := t.TempDir()
		extActive := filepath.Join(extDir, hubOutboxActiveMarker)
		if err := os.WriteFile(extActive, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		hubDir := HubAnalyticsOutboxDirFor(home)
		if err := os.Symlink(extDir, hubDir); err != nil {
			t.Fatal(err)
		}

		if _, err := OpenAnalyticsOutboxOwned(hubDir, &OutboxOwner{UID: 1000, GID: 1000}); !errors.Is(err, privatefs.ErrReparsePoint) {
			t.Errorf("OpenAnalyticsOutboxOwned on symlinked outbox dir = %v, want ErrReparsePoint", err)
		}
		if isHubOutboxActiveDir(hubDir) {
			t.Error("isHubOutboxActiveDir returned true through symlinked outbox dir")
		}
		ClearHubOutboxActive(hubDir)
		if _, err := os.Stat(extActive); err != nil {
			t.Fatalf("external file removed through symlinked outbox dir: %v", err)
		}
	})
}

func TestOutboxWriteFileFromCommitRefusesSymlinkTargetAndDir(t *testing.T) {
	t.Run("target_is_symlink", func(t *testing.T) {
		o, _ := newOutboxFixtureHome(t)
		extPath := filepath.Join(t.TempDir(), "ext-commit-target")
		if err := os.WriteFile(extPath, []byte("unchanged"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extPath, filepath.Join(o.Dir(), "custom-target")); err != nil {
			t.Fatal(err)
		}

		err := o.writeFileFromCommit(o.Dir(), "custom-target", func(w io.Writer) error {
			_, werr := w.Write([]byte("new-data"))
			return werr
		}, nil)
		if !errors.Is(err, privatefs.ErrReparsePoint) {
			t.Fatalf("writeFileFromCommit err = %v, want ErrReparsePoint", err)
		}
		if got, rerr := os.ReadFile(extPath); rerr != nil || string(got) != "unchanged" {
			t.Fatalf("external target changed: %q err=%v", got, rerr)
		}
	})

	t.Run("target_dir_is_symlink", func(t *testing.T) {
		o, _ := newOutboxFixtureHome(t)
		extDir := t.TempDir()
		if err := os.RemoveAll(o.indexDir()); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extDir, o.indexDir()); err != nil {
			t.Fatal(err)
		}

		err := o.writeFileFromCommit(o.indexDir(), "entry-1", func(w io.Writer) error {
			_, werr := w.Write([]byte("1"))
			return werr
		}, nil)
		if !errors.Is(err, privatefs.ErrReparsePoint) {
			t.Fatalf("writeFileFromCommit into symlinked dir err = %v, want ErrReparsePoint", err)
		}
		entries, rerr := os.ReadDir(extDir)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if len(entries) != 0 {
			t.Fatalf("expected external directory to stay empty, found %d entries", len(entries))
		}
	})
}

func TestOutboxHardLinkCursorAndOutboxFilesRefused(t *testing.T) {
	t.Run("hard_linked_cursor_refused_by_drain_and_append", func(t *testing.T) {
		o, _ := newOutboxFixtureHome(t)
		if _, err := o.PinHubID("hub"); err != nil {
			t.Fatal(err)
		}
		if _, err := o.AppendUsage(draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:hl-1", 1)); err != nil {
			t.Fatal(err)
		}
		if _, err := o.finalize(context.Background(), o.PinnedHubID()); err != nil {
			t.Fatal(err)
		}

		extCursor := filepath.Join(t.TempDir(), "ext-cursor")
		if err := os.WriteFile(extCursor, []byte("1 0"), 0o600); err != nil {
			t.Fatal(err)
		}
		cursorPath := filepath.Join(o.Dir(), "cursor")
		_ = os.Remove(cursorPath)
		if err := os.Link(extCursor, cursorPath); err != nil {
			t.Skipf("hard links unsupported in temp dir: %v", err)
		}

		if err := o.advanceCursor(1, 10); !errors.Is(err, ErrOutboxHardLinkRefused) {
			t.Fatalf("advanceCursor err = %v, want ErrOutboxHardLinkRefused", err)
		}
		if _, err := o.Drain(context.Background(), func(context.Context, []byte) error { return nil }); !errors.Is(err, ErrOutboxHardLinkRefused) {
			t.Fatalf("Drain err = %v, want ErrOutboxHardLinkRefused", err)
		}
		if _, err := o.AppendUsage(draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:hl-2", 1)); !errors.Is(err, ErrOutboxHardLinkRefused) {
			t.Fatalf("AppendUsage err = %v, want ErrOutboxHardLinkRefused", err)
		}
		if got, err := os.ReadFile(extCursor); err != nil || string(got) != "1 0" {
			t.Fatalf("external cursor target modified: %q err=%v", got, err)
		}
	})

	t.Run("hard_linked_staging_refused_by_append", func(t *testing.T) {
		o, _ := newOutboxFixtureHome(t)
		extStaging := filepath.Join(t.TempDir(), "ext-staging")
		if err := os.WriteFile(extStaging, []byte("precious\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stagingPath := filepath.Join(o.Dir(), "staging.jsonl")
		_ = os.Remove(stagingPath)
		if err := os.Link(extStaging, stagingPath); err != nil {
			t.Skipf("hard links unsupported in temp dir: %v", err)
		}

		if _, err := o.AppendUsage(draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:hl-staging", 1)); !errors.Is(err, ErrOutboxHardLinkRefused) {
			t.Fatalf("AppendUsage with hard-linked staging err = %v, want ErrOutboxHardLinkRefused", err)
		}
		if got, err := os.ReadFile(extStaging); err != nil || string(got) != "precious\n" {
			t.Fatalf("external staging target modified: %q err=%v", got, err)
		}
	})
}
