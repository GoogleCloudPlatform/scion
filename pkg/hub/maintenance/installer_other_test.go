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

//go:build !unix

package maintenance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNonUnixInstallerStubsFailClosed(t *testing.T) {
	if err := signalSelf(); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("signalSelf() = %v, want errors.ErrUnsupported", err)
	}
	if IsStopSignalExit(errors.New("exit status 1")) {
		t.Error("IsStopSignalExit() = true, want false")
	}
	fi, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fileOwnerUID(fi); ok {
		t.Error("fileOwnerUID() ok = true, want false")
	}
	if isWritableDir(t.TempDir()) {
		t.Error("isWritableDir() = true, want false")
	}
	if err := copyExecutable(filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "dst")); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("copyExecutable() = %v, want errors.ErrUnsupported", err)
	}
	if _, err := ReconcilePluginsAfterRollback(t.TempDir(), t.TempDir()); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("ReconcilePluginsAfterRollback() = %v, want errors.ErrUnsupported", err)
	}
	inst := newSymlinkInstaller(DetectOptions{InstallRoot: t.TempDir()})
	if inst.Name() != StrategyUnsupported || inst.Status().Supported {
		t.Errorf("newSymlinkInstaller() = %s %+v, want unsupported", inst.Name(), inst.Status())
	}
	if err := inst.Preflight(context.Background()); !errors.Is(err, ErrInstallerUnsupported) {
		t.Errorf("newSymlinkInstaller().Preflight() = %v, want ErrInstallerUnsupported", err)
	}
}
