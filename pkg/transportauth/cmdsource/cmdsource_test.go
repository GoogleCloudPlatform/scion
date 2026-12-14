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

package cmdsource

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fakeJWT(claims map[string]any) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	b, _ := json.Marshal(claims)
	return h + "." + base64.RawURLEncoding.EncodeToString(b) + ".c2lnbmF0dXJl"
}

// TestCommandSourceHelperProcess is invoked as a subprocess by cmdsource tests
// (cross-platform, no shell dependency).
func TestCommandSourceHelperProcess(t *testing.T) {
	if os.Getenv("SCION_TEST_CMDSOURCE_HELPER") != "1" {
		return
	}
	args := os.Args
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(args) {
		os.Exit(2)
	}
	mode := args[sep+1]
	switch mode {
	case "print":
		_, _ = fmt.Fprintln(os.Stdout, args[sep+2])
	case "echo-arg":
		// Prints the literal argument so tests verify no shell interpretation occurred.
		_, _ = fmt.Fprint(os.Stdout, args[sep+2])
	case "jwt":
		expUnix, _ := strconv.ParseInt(args[sep+2], 10, 64)
		tok := fakeJWT(map[string]any{"sub": "helper", "exp": expUnix})
		_, _ = fmt.Fprintf(os.Stdout, "  %s \n", tok)
	case "empty":
		_, _ = fmt.Fprint(os.Stdout, "   \n")
	case "spaces":
		_, _ = fmt.Fprint(os.Stdout, "tok with space\n")
	case "fail":
		_, _ = fmt.Fprint(os.Stdout, "SECRET-TOKEN-ON-STDOUT")
		_, _ = fmt.Fprint(os.Stderr, "helper failed: bad credentials")
		os.Exit(1)
	case "sleep":
		time.Sleep(2 * time.Second)
		_, _ = fmt.Fprint(os.Stdout, "too-late")
	default:
		os.Exit(3)
	}
	os.Exit(0)
}

func quoteArg(s string) string {
	return `"` + s + `"`
}

func helperCmd(t *testing.T, helperArgs ...string) string {
	t.Helper()
	t.Setenv("SCION_TEST_CMDSOURCE_HELPER", "1")
	exe, err := os.Executable()
	require.NoError(t, err)
	parts := quoteArg(exe) + ` -test.run=^TestCommandSourceHelperProcess$ --`
	for _, a := range helperArgs {
		parts += " " + quoteArg(a)
	}
	return parts
}

func TestInitRegistersDefaultCommandRunner(t *testing.T) {
	assert.NotNil(t, transportauth.DefaultCommandRunner, "cmdsource init must register DefaultCommandRunner")
}

func TestCommandSource_NoShellInterpretation(t *testing.T) {
	// Shell metacharacters must be passed verbatim to the executable, never interpreted by a shell.
	literal := "tok;$(echo_INJECTED)"
	src, err := New(helperCmd(t, "echo-arg", literal))
	require.NoError(t, err)

	got, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, literal, got)
}

func TestCommandSource_RealSubprocessJWT(t *testing.T) {
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	src, err := New(helperCmd(t, "jwt", strconv.FormatInt(exp.Unix(), 10)))
	require.NoError(t, err)

	tok, err := src.Token()
	require.NoError(t, err)
	assert.NotEmpty(t, tok)
	assert.Equal(t, exp.Unix(), src.Expiry().Unix())
}

func TestCommandSource_RealSubprocessFailClosedCases(t *testing.T) {
	t.Run("empty stdout", func(t *testing.T) {
		src, err := New(helperCmd(t, "empty"))
		require.NoError(t, err)
		_, err = src.Token()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty token")
	})

	t.Run("whitespace inside token", func(t *testing.T) {
		src, err := New(helperCmd(t, "spaces"))
		require.NoError(t, err)
		_, err = src.Token()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "whitespace")
		assert.NotContains(t, err.Error(), "tok with space")
	})

	t.Run("non-zero exit never leaks stdout", func(t *testing.T) {
		src, err := New(helperCmd(t, "fail"))
		require.NoError(t, err)
		_, err = src.Token()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bad credentials")
		assert.NotContains(t, err.Error(), "SECRET-TOKEN-ON-STDOUT")
	})

	t.Run("timeout kills hung command", func(t *testing.T) {
		src, err := New(helperCmd(t, "sleep"), transportauth.WithCommandTimeout(100*time.Millisecond))
		require.NoError(t, err)
		_, err = src.Token()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out")
	})
}

func TestFromEnv_CommandSource(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{
		transportauth.EnvTransportToken,
		transportauth.EnvTransportTokenFile,
		transportauth.EnvTransportSA,
		transportauth.EnvTransportIAPMethod,
		transportauth.EnvTransportAudience,
		transportauth.EnvHubOIDCAudience,
	} {
		t.Setenv(k, "")
	}
	t.Setenv(transportauth.EnvTransportMode, "iap")
	t.Setenv(transportauth.EnvTransportTokenCmd, helperCmd(t, "print", "my-helper-token"))

	src, err := transportauth.FromEnv()
	require.NoError(t, err)
	cmdSrc, ok := src.(*transportauth.CommandSource)
	require.True(t, ok, "expected *transportauth.CommandSource, got %T", src)
	tok, err := cmdSrc.Token()
	require.NoError(t, err)
	assert.Equal(t, "my-helper-token", tok)

	// Invalid command syntax fails closed.
	t.Setenv(transportauth.EnvTransportTokenCmd, `gcloud "unclosed`)
	_, err = transportauth.FromEnv()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unclosed")
}

func TestFormatCommandStderr_UTF8SafeTruncation(t *testing.T) {
	longUTF8 := strings.Repeat("é", 250)
	got := formatCommandStderr(longUTF8)
	assert.True(t, utf8.ValidString(got), "truncated stderr must remain valid UTF-8")
	assert.True(t, strings.HasSuffix(got, "..."))
	assert.Equal(t, 203, utf8.RuneCountInString(got))
}

func TestFormatCommandStderr_StripsANSIAndControlChars(t *testing.T) {
	assert.Equal(t, "err", formatCommandStderr("\x1b[31merr\x1b[0m"))
	assert.Equal(t, "bad credentials", formatCommandStderr("\x00bad\x07\t\n\x1b[1;33mcredentials\x1b[0m\x7f"))
	assert.NotContains(t, formatCommandStderr("\x1b[31merr\x1b[0m"), "\x1b")
}
