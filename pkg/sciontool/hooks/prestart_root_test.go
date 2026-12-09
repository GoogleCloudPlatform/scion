/*
Copyright 2026 The Scion Authors.
*/

package hooks

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLifecycleManager_PreStartRanAsRoot_NoScripts(t *testing.T) {
	m := &LifecycleManager{
		HooksDirs: []string{t.TempDir(), filepath.Join(t.TempDir(), "missing")},
		Handlers:  make(map[string][]Handler),
	}
	if err := m.RunPreStart(); err != nil {
		t.Fatalf("RunPreStart: %v", err)
	}
	if m.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = true, want false when no pre-start scripts exist")
	}
}

func TestLifecycleManager_PreStartRanAsRoot_NonExecutableScript(t *testing.T) {
	dir := t.TempDir()
	preStartDir := filepath.Join(dir, "pre-start.d")
	if err := os.MkdirAll(preStartDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	script := filepath.Join(preStartDir, "10-noop")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	m := &LifecycleManager{
		HooksDirs: []string{dir},
		Handlers:  make(map[string][]Handler),
	}
	if err := m.RunPreStart(); err != nil {
		t.Fatalf("RunPreStart: %v", err)
	}
	if m.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = true, want false when script is not executable")
	}
}

func TestLifecycleManager_PreStartRanAsRoot_NonEnforcedScriptRuns(t *testing.T) {
	dir := t.TempDir()
	preStartDir := filepath.Join(dir, "pre-start.d")
	if err := os.MkdirAll(preStartDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	script := filepath.Join(preStartDir, "10-ok")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	m := &LifecycleManager{
		HooksDirs: []string{dir},
		Handlers:  make(map[string][]Handler),
	}
	if err := m.RunPreStart(); err != nil {
		t.Fatalf("RunPreStart: %v", err)
	}
	if !m.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = false, want true when a non-enforced pre-start script ran")
	}
}

func TestLifecycleManager_PreStartRanAsRoot_FailingRootScriptStillMarksTrue(t *testing.T) {
	dir := t.TempDir()
	preStartDir := filepath.Join(dir, "pre-start.d")
	if err := os.MkdirAll(preStartDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	script := filepath.Join(preStartDir, "10-fail")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	m := &LifecycleManager{
		HooksDirs: []string{dir},
		Handlers:  make(map[string][]Handler),
	}
	if err := m.RunPreStart(); err == nil {
		t.Fatal("RunPreStart() = nil, want error from failing script")
	}
	if !m.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = false, want true even when the root pre-start script exited non-zero")
	}
}

func TestLifecycleManager_PreStartRanAsRoot_ResetsAcrossCalls(t *testing.T) {
	dir := t.TempDir()
	preStartDir := filepath.Join(dir, "pre-start.d")
	if err := os.MkdirAll(preStartDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	script := filepath.Join(preStartDir, "10-ok")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	m := &LifecycleManager{
		HooksDirs: []string{dir},
		Handlers:  make(map[string][]Handler),
	}
	if err := m.RunPreStart(); err != nil {
		t.Fatalf("first RunPreStart: %v", err)
	}
	if !m.PreStartRanAsRoot() {
		t.Fatal("first RunPreStart: PreStartRanAsRoot() = false, want true")
	}

	if err := os.Remove(script); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := m.RunPreStart(); err != nil {
		t.Fatalf("second RunPreStart: %v", err)
	}
	if m.PreStartRanAsRoot() {
		t.Fatal("second RunPreStart: PreStartRanAsRoot() = true, want false after script removal")
	}
}

func TestLifecycleManager_PreStartRanAsRoot_PostStartDoesNotSetFlag(t *testing.T) {
	dir := t.TempDir()
	postStartDir := filepath.Join(dir, "post-start.d")
	if err := os.MkdirAll(postStartDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	script := filepath.Join(postStartDir, "10-post")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	m := &LifecycleManager{
		HooksDirs: []string{dir},
		Handlers:  make(map[string][]Handler),
	}
	if err := m.RunPostStart(); err != nil {
		t.Fatalf("RunPostStart: %v", err)
	}
	if m.PreStartRanAsRoot() {
		t.Fatal("PreStartRanAsRoot() = true, want false when only post-start ran")
	}
}

func TestLifecycleManager_PreStartRanAsRoot_NilReceiverConservative(t *testing.T) {
	var m *LifecycleManager
	if !m.PreStartRanAsRoot() {
		t.Fatal("(*LifecycleManager)(nil).PreStartRanAsRoot() = false, want true (conservative)")
	}
}
