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

package stagedsecrets

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func evalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	return dir
}

func TestStageHostEnvSecretsDir_RoundTripAndUnlink(t *testing.T) {
	want := map[string]string{
		"API_KEY":           "fake-api-key-12345",
		"DATABASE_PASSWORD": "fake-db-password-67890",
	}

	dir, err := StageHostEnvSecretsDir(want)
	if err != nil {
		t.Fatalf("StageHostEnvSecretsDir: %v", err)
	}
	defer RemoveHostEnvSecretsDir(dir)

	if !strings.HasPrefix(filepath.Base(dir), HostEnvSecretsDirPrefix) {
		t.Errorf("dir basename = %q, want prefix %q", filepath.Base(dir), HostEnvSecretsDirPrefix)
	}
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if got := di.Mode().Perm(); got != 0o700 {
		t.Errorf("dir mode = %04o, want 0700", got)
	}
	fi, err := os.Stat(filepath.Join(dir, EnvSecretsFile))
	if err != nil {
		t.Fatalf("stat file: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("file mode = %04o, want 0600", got)
	}

	got, err := TakeEnvSecrets(dir)
	if err != nil {
		t.Fatalf("TakeEnvSecrets: %v", err)
	}
	if !maps.Equal(got, want) {
		t.Errorf("TakeEnvSecrets = %v, want %v", got, want)
	}

	// File must be unlinked immediately on consume.
	if _, err := os.Lstat(filepath.Join(dir, EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("env secrets file still exists after TakeEnvSecrets: err=%v", err)
	}

	// Second call reports os.ErrNotExist so callers can warn clearly.
	got2, err := TakeEnvSecrets(dir)
	if !errors.Is(err, os.ErrNotExist) || got2 != nil {
		t.Errorf("second TakeEnvSecrets = (%v, %v), want (nil, os.ErrNotExist)", got2, err)
	}

	RemoveHostEnvSecretsDir(dir)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dir still exists after RemoveHostEnvSecretsDir: err=%v", err)
	}
}

func TestStageHostEnvSecretsDir_SymlinkedTempDirCanonicalized(t *testing.T) {
	// Simulates macOS (/var -> /private/var, /tmp -> /private/tmp) or a
	// symlinked TMPDIR when host tmpfs is unavailable: StageHostEnvSecretsDir
	// must canonicalize the path so dirfd.OpenDirNoFollow never fails ELOOP.
	restore := SetCheckRootTmpfsForTest(func(string) error { return ErrNonTmpfsGitSSHRoot })
	defer restore()

	base := evalTempDir(t)
	realTmp := filepath.Join(base, "real-tmp")
	if err := os.Mkdir(realTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	linkTmp := filepath.Join(base, "link-tmp")
	if err := os.Symlink(realTmp, linkTmp); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", linkTmp)
	t.Setenv("XDG_RUNTIME_DIR", "")

	dir, err := StageHostEnvSecretsDir(map[string]string{"API_KEY": "symlink-ok"})
	if err != nil {
		t.Fatalf("StageHostEnvSecretsDir under symlinked TMPDIR: %v", err)
	}
	defer RemoveHostEnvSecretsDir(dir)

	if filepath.Dir(dir) != realTmp {
		t.Errorf("staged dir parent = %q, want canonical %q", filepath.Dir(dir), realTmp)
	}
	got, err := TakeEnvSecrets(dir)
	if err != nil {
		t.Fatalf("TakeEnvSecrets: %v", err)
	}
	if got["API_KEY"] != "symlink-ok" {
		t.Errorf("got = %v, want API_KEY=symlink-ok", got)
	}
	RemoveHostEnvSecretsDir(dir)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dir still exists after RemoveHostEnvSecretsDir: err=%v", err)
	}
}

func TestStageHostEnvSecretsDir_EmptyReturnsEmpty(t *testing.T) {
	dir, err := StageHostEnvSecretsDir(nil)
	if err != nil || dir != "" {
		t.Fatalf("StageHostEnvSecretsDir(nil) = (%q, %v), want (\"\", nil)", dir, err)
	}
	dir, err = StageHostEnvSecretsDir(map[string]string{})
	if err != nil || dir != "" {
		t.Fatalf("StageHostEnvSecretsDir(empty) = (%q, %v), want (\"\", nil)", dir, err)
	}
}

func TestWriteEnvSecretsFile_RefusesOversizePayload(t *testing.T) {
	dir := evalTempDir(t)
	huge := strings.Repeat("x", maxEnvSecretsFileBytes+1)
	err := WriteEnvSecretsFile(dir, map[string]string{"BIG_SECRET": huge})
	if err == nil {
		t.Fatal("WriteEnvSecretsFile accepted oversize payload, want error")
	}
	if strings.Contains(err.Error(), "xxxx") {
		t.Errorf("oversize error leaked secret bytes: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, EnvSecretsFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("oversize write left file behind: err=%v", statErr)
	}
}

func TestTakeEnvSecrets_EmptyOrMissing(t *testing.T) {
	if got, err := TakeEnvSecrets(""); err != nil || got != nil {
		t.Errorf("TakeEnvSecrets(\"\") = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := TakeEnvSecrets(filepath.Join(evalTempDir(t), "does-not-exist")); !errors.Is(err, os.ErrNotExist) || got != nil {
		t.Errorf("TakeEnvSecrets(missing) = (%v, %v), want (nil, os.ErrNotExist)", got, err)
	}
	if got, err := TakeEnvSecrets("relative/path"); err == nil || got != nil {
		t.Errorf("TakeEnvSecrets(relative) = (%v, %v), want error", got, err)
	}
}

func TestTakeEnvSecrets_RefusesSymlinkAndHardlink(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		dir := evalTempDir(t)
		victim := filepath.Join(evalTempDir(t), "victim.json")
		if err := os.WriteFile(victim, []byte(`{"env":{"API_KEY":"stolen"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(dir, EnvSecretsFile)); err != nil {
			t.Fatal(err)
		}
		if got, err := TakeEnvSecrets(dir); err == nil || got != nil {
			t.Errorf("TakeEnvSecrets(symlink) = (%v, %v), want error", got, err)
		}
		// Symlink itself is unlinked; victim file is untouched.
		if _, err := os.Lstat(filepath.Join(dir, EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("symlink was not unlinked: err=%v", err)
		}
		if _, err := os.Stat(victim); err != nil {
			t.Errorf("victim file was modified or removed: %v", err)
		}
	})

	t.Run("hardlink", func(t *testing.T) {
		dir := evalTempDir(t)
		other := filepath.Join(dir, "other")
		if err := os.WriteFile(other, []byte(`{"env":{"API_KEY":"hardlinked"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(other, filepath.Join(dir, EnvSecretsFile)); err != nil {
			t.Fatal(err)
		}
		if got, err := TakeEnvSecrets(dir); err == nil || got != nil {
			t.Errorf("TakeEnvSecrets(hardlink) = (%v, %v), want error", got, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("hardlink was not unlinked: err=%v", err)
		}
	})
}

func TestTakeEnvSecrets_RefusesOversizeAndBadJSONWithoutLeakingContent(t *testing.T) {
	t.Run("oversize", func(t *testing.T) {
		dir := evalTempDir(t)
		big := make([]byte, maxEnvSecretsFileBytes+1)
		for i := range big {
			big[i] = 'a'
		}
		if err := os.WriteFile(filepath.Join(dir, EnvSecretsFile), big, 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := TakeEnvSecrets(dir); err == nil || got != nil {
			t.Errorf("TakeEnvSecrets(oversize) = (%v, %v), want error", got, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("oversize file was not unlinked: err=%v", err)
		}
	})

	t.Run("malformed JSON", func(t *testing.T) {
		dir := evalTempDir(t)
		canary := "super-secret-canary-value-9999"
		if err := os.WriteFile(filepath.Join(dir, EnvSecretsFile), []byte("not-json-"+canary), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := TakeEnvSecrets(dir)
		if err == nil || got != nil {
			t.Fatalf("TakeEnvSecrets(malformed) = (%v, %v), want error", got, err)
		}
		if strings.Contains(err.Error(), canary) {
			t.Errorf("error leaked file content: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("malformed file was not unlinked: err=%v", err)
		}
	})
}

func TestRemoveHostEnvSecretsDir_SafetyGuardsAndRootConfinement(t *testing.T) {
	// Point TMPDIR at a controlled root so we can test both inside and outside
	// allowed staging roots deterministically.
	outer := evalTempDir(t)
	allowedTmp := filepath.Join(outer, "allowed-tmp")
	outsideDir := filepath.Join(outer, "outside-root")
	for _, d := range []string{allowedTmp, outsideDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", allowedTmp)

	// Valid prefix + mode 0700, but OUTSIDE allowed staging roots -> MUST NOT remove.
	victimOutside := filepath.Join(outsideDir, HostEnvSecretsDirPrefix+"victim")
	if err := os.Mkdir(victimOutside, 0o700); err != nil {
		t.Fatal(err)
	}
	RemoveHostEnvSecretsDir(victimOutside)
	if _, err := os.Stat(victimOutside); err != nil {
		t.Errorf("RemoveHostEnvSecretsDir deleted directory outside allowed roots: %v", err)
	}

	// Wrong prefix inside allowed root -> MUST NOT remove.
	wrongPrefix := filepath.Join(allowedTmp, "other-dir-123")
	if err := os.Mkdir(wrongPrefix, 0o700); err != nil {
		t.Fatal(err)
	}
	RemoveHostEnvSecretsDir(wrongPrefix)
	if _, err := os.Stat(wrongPrefix); err != nil {
		t.Errorf("RemoveHostEnvSecretsDir removed wrong-prefix dir: %v", err)
	}

	// Wrong mode (0755) inside allowed root -> MUST NOT remove.
	wrongMode := filepath.Join(allowedTmp, HostEnvSecretsDirPrefix+"wrongmode")
	if err := os.Mkdir(wrongMode, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wrongMode, 0o755); err != nil {
		t.Fatal(err)
	}
	RemoveHostEnvSecretsDir(wrongMode)
	if _, err := os.Stat(wrongMode); err != nil {
		t.Errorf("RemoveHostEnvSecretsDir removed 0755 dir: %v", err)
	}

	// Symlink inside allowed root -> MUST NOT follow or remove target.
	target := filepath.Join(outsideDir, "target-dir")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(allowedTmp, HostEnvSecretsDirPrefix+"symlink")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	RemoveHostEnvSecretsDir(link)
	if _, err := os.Stat(target); err != nil {
		t.Errorf("RemoveHostEnvSecretsDir removed symlink target: %v", err)
	}

	// Legitimate 0700 prefixed dir inside allowed root -> MUST remove.
	valid := filepath.Join(allowedTmp, HostEnvSecretsDirPrefix+"valid")
	if err := os.Mkdir(valid, 0o700); err != nil {
		t.Fatal(err)
	}
	RemoveHostEnvSecretsDir(valid)
	if _, err := os.Stat(valid); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("RemoveHostEnvSecretsDir did not remove valid dir: err=%v", err)
	}
}

func TestEnvSecretsDirEnv_IsReserved(t *testing.T) {
	if !ReservedResolvedAuthEnvName(EnvSecretsDirEnv) {
		t.Errorf("ReservedResolvedAuthEnvName(%q) = false, want true", EnvSecretsDirEnv)
	}
}

func TestDiscardEnvSecrets_RemovesFileAndHandlesMissingAndSymlink(t *testing.T) {
	// Empty dir and missing dir/file are clean no-ops.
	if err := DiscardEnvSecrets(""); err != nil {
		t.Errorf("DiscardEnvSecrets(\"\") = %v, want nil", err)
	}
	if err := DiscardEnvSecrets(filepath.Join(evalTempDir(t), "nonexistent")); err != nil {
		t.Errorf("DiscardEnvSecrets(missing) = %v, want nil", err)
	}

	// Regular staged file is unlinked.
	dir := evalTempDir(t)
	if err := WriteEnvSecretsFile(dir, map[string]string{"API_KEY": "discard-me"}); err != nil {
		t.Fatalf("WriteEnvSecretsFile: %v", err)
	}
	if err := DiscardEnvSecrets(dir); err != nil {
		t.Fatalf("DiscardEnvSecrets: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file still exists after DiscardEnvSecrets: err=%v", err)
	}
	// Second call when file is already absent is a no-op.
	if err := DiscardEnvSecrets(dir); err != nil {
		t.Errorf("second DiscardEnvSecrets = %v, want nil", err)
	}

	// Symlink named env-secrets.json is unlinked without touching its target.
	victim := filepath.Join(evalTempDir(t), "victim.json")
	if err := os.WriteFile(victim, []byte(`keep`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, EnvSecretsFile)); err != nil {
		t.Fatal(err)
	}
	if err := DiscardEnvSecrets(dir); err != nil {
		t.Fatalf("DiscardEnvSecrets(symlink): %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("symlink was not removed: err=%v", err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("symlink target was touched: %v", err)
	}
}
