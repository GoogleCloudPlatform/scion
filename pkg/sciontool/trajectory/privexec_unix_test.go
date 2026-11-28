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

package trajectory

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

func TestNewExportRunner_FakeCommandNoSecretsCapAndTimeout(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	fakeExporter := filepath.Join(binDir, "fake-export")
	script := `#!/bin/sh
out=""
mode="normal"
for arg in "$@"; do
  case "$arg" in
    --out=*) out="${arg#--out=}" ;;
    --big) mode="big" ;;
    --sleep) mode="sleep" ;;
  esac
done
if [ -n "$SUPER_SECRET_TOKEN" ]; then
  echo "SECRET LEAKED" > "$out"
  exit 1
fi
if [ "$mode" = "sleep" ]; then
  sleep 5
  exit 0
fi
if [ "$mode" = "big" ]; then
  dd if=/dev/zero bs=1024 count=20 of="$out" 2>/dev/null
  exit 0
fi
printf '{"exported":true}\n' > "$out"
`
	require.NoError(t, os.WriteFile(fakeExporter, []byte(script), 0o755))
	t.Setenv("SUPER_SECRET_TOKEN", "must-not-leak")

	runner := newExportRunner(home, os.Getuid(), os.Getgid())

	// 1. Normal execution: no secrets leaked, output written.
	out1 := filepath.Join(t.TempDir(), "exp1.out")
	err := runner(context.Background(), []string{fakeExporter, "--out={out}"}, out1, 4096)
	require.NoError(t, err)
	got, err := os.ReadFile(out1)
	require.NoError(t, err)
	assert.Equal(t, "{\"exported\":true}\n", string(got))

	// 2. Output exceeding cap returns ErrExportOutputCapExceeded and removes output file.
	out2 := filepath.Join(t.TempDir(), "exp2.out")
	err = runner(context.Background(), []string{fakeExporter, "--big", "--out={out}"}, out2, 4096)
	assert.ErrorIs(t, err, shipper.ErrExportOutputCapExceeded)
	_, statErr := os.Stat(out2)
	assert.True(t, os.IsNotExist(statErr))

	// 3. Context timeout cancels the export process cleanly.
	out3 := filepath.Join(t.TempDir(), "exp3.out")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err = runner(ctx, []string{fakeExporter, "--sleep", "--out={out}"}, out3, 4096)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}
