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

package handlers

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
)

func TestFileSessionState_RefusesSymlinkHardLinkFIFO(t *testing.T) {
	event := &hooks.Event{Name: hooks.EventSessionStart, Data: hooks.EventData{SessionID: "s1"}}
	apply := func() (telemetry.SessionSummary, bool) {
		return telemetry.SessionSummary{}, false
	}

	t.Run("symlinked_dot_scion_dir_refused", func(t *testing.T) {
		home := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(home, ".scion")); err != nil {
			t.Fatal(err)
		}
		store := NewFileSessionState(home)
		err := store.Update(telemetry.NewAggregator(), event, apply)
		if !errors.Is(err, ErrSessionStateUnavailable) {
			t.Fatalf("expected ErrSessionStateUnavailable, got %v", err)
		}
	})

	t.Run("symlinked_lock_file_refused", func(t *testing.T) {
		home := t.TempDir()
		scionDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(scionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside.lock")
		if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := NewFileSessionState(home)
		if err := os.Symlink(outside, store.Path+".lock"); err != nil {
			t.Fatal(err)
		}
		err := store.Update(telemetry.NewAggregator(), event, apply)
		if !errors.Is(err, ErrSessionStateUnavailable) {
			t.Fatalf("expected ErrSessionStateUnavailable, got %v", err)
		}
	})

	t.Run("hard_linked_lock_file_refused", func(t *testing.T) {
		home := t.TempDir()
		scionDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(scionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside.lock")
		if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := NewFileSessionState(home)
		if err := os.Link(outside, store.Path+".lock"); err != nil {
			t.Fatal(err)
		}
		err := store.Update(telemetry.NewAggregator(), event, apply)
		if !errors.Is(err, ErrSessionStateUnavailable) {
			t.Fatalf("expected ErrSessionStateUnavailable, got %v", err)
		}
	})

	t.Run("fifo_lock_file_refused_without_blocking", func(t *testing.T) {
		home := t.TempDir()
		scionDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(scionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		store := NewFileSessionState(home)
		if err := syscall.Mkfifo(store.Path+".lock", 0o600); err != nil {
			t.Fatal(err)
		}
		err := store.Update(telemetry.NewAggregator(), event, apply)
		if !errors.Is(err, ErrSessionStateUnavailable) {
			t.Fatalf("expected ErrSessionStateUnavailable, got %v", err)
		}
	})

	t.Run("symlinked_state_file_refused_on_save", func(t *testing.T) {
		home := t.TempDir()
		scionDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(scionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside.json")
		if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := NewFileSessionState(home)
		if err := os.Symlink(outside, store.Path); err != nil {
			t.Fatal(err)
		}
		err := store.Update(telemetry.NewAggregator(), event, apply)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
		got, err := os.ReadFile(outside)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "keep" {
			t.Fatalf("external target was modified: %q", string(got))
		}
	})

	t.Run("hard_linked_state_file_refused_on_save", func(t *testing.T) {
		home := t.TempDir()
		scionDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(scionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside.json")
		if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := NewFileSessionState(home)
		if err := os.Link(outside, store.Path); err != nil {
			t.Fatal(err)
		}
		err := store.Update(telemetry.NewAggregator(), event, apply)
		if !errors.Is(err, scionfs.ErrHardLinked) {
			t.Fatalf("expected ErrHardLinked, got %v", err)
		}
		got, err := os.ReadFile(outside)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "keep" {
			t.Fatalf("external target was modified: %q", string(got))
		}
	})

	t.Run("fifo_state_file_refused_without_blocking", func(t *testing.T) {
		home := t.TempDir()
		scionDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(scionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		store := NewFileSessionState(home)
		if err := syscall.Mkfifo(store.Path, 0o600); err != nil {
			t.Fatal(err)
		}
		err := store.Update(telemetry.NewAggregator(), event, apply)
		if !errors.Is(err, scionfs.ErrNotRegular) {
			t.Fatalf("expected ErrNotRegular, got %v", err)
		}
	})
}
