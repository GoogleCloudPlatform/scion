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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

// taskFilePath is the --task-file flag of start and create.
var taskFilePath string

// maxTaskFileBytes is the largest task --task-file accepts, counting any
// task given as arguments. The Hub forwards the create request to a
// broker as JSON, base64-encoded in a control channel message of at most
// 1 MiB. JSON escaping can make each byte of the task 6 bytes (<, > and &
// become \u003c and so on), and base64 adds a third, so a 96 KiB task
// takes at most 768 KiB of the message, leaving room for the rest of the
// request.
const maxTaskFileBytes = 96 * 1024

const taskFileFlagUsage = "Read the task from a file ('-' for stdin), up to 96 KiB. " +
	"Task arguments, if any, come first. The full task is written to ~/.scion/task.md in the agent"

// errTaskFileTooLarge reports a task over maxTaskFileBytes.
var errTaskFileTooLarge = errors.New("task is over the 96 KiB (98304 bytes) limit")

// applyTaskFile returns task with the content of the file at path
// appended, separated by a blank line, or task unchanged when path is
// empty. path "-" reads stdin. The file must be valid UTF-8 and not
// empty or whitespace only, and the result must be at most
// maxTaskFileBytes.
func applyTaskFile(task, path string, stdin io.Reader) (string, error) {
	if path == "" {
		return task, nil
	}
	name, what := path, "the file"
	var r io.Reader
	if path == "-" {
		name, what = "stdin", "the input"
		r = stdin
	} else {
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("--task-file: %w", err)
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, maxTaskFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("--task-file: failed to read %s: %w", name, err)
	}
	if len(data) > maxTaskFileBytes {
		return "", fmt.Errorf("--task-file %s: %w", name, errTaskFileTooLarge)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("--task-file %s: %s is not valid UTF-8 text", name, what)
	}
	content := string(data)
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("--task-file %s: %s is empty or whitespace only", name, what)
	}
	if task = strings.TrimSpace(task); task != "" {
		content = task + "\n\n" + content
	}
	if len(content) > maxTaskFileBytes {
		return "", fmt.Errorf("--task-file %s with the task arguments is %d bytes: %w", name, len(content), errTaskFileTooLarge)
	}
	return content, nil
}

// validateTaskFileStdin rejects reading both --task-file and --config
// from stdin.
func validateTaskFileStdin() error {
	if taskFilePath == "-" && inlineConfigPath == "-" {
		return newUsageError("--task-file and --config cannot both read from stdin ('-')")
	}
	return nil
}

// resolvePositionalTask resolves positional CLI task arguments. When the first
// argument starts with "file://", it must be the sole task argument (to catch
// unquoted paths with spaces or accidental trailing text) and is read from the
// local host filesystem relative to the current working directory. Plain inline
// arguments without a "file://" prefix are joined with spaces unchanged.
func resolvePositionalTask(taskArgs []string) (string, error) {
	if len(taskArgs) == 0 {
		return "", nil
	}
	if strings.HasPrefix(strings.TrimSpace(taskArgs[0]), "file://") {
		if len(taskArgs) > 1 {
			return "", errors.New("file:// task URI cannot be combined with extra positional arguments; quote paths containing spaces")
		}
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("failed to determine working directory for task file URI: %w", err)
		}
		return resolveTaskContent(taskArgs[0], cwd)
	}
	return strings.Join(taskArgs, " "), nil
}

// resolveTaskContent resolves a task value when it uses a file:// URI, using
// baseDir for relative file:// URIs and os.UserHomeDir for file://~/... URIs.
// Plain inline task strings (without a file:// prefix) are returned unchanged.
//
// Resolved files are validated with the same pre-flight guardrails as
// --task-file: must be a regular file (rejecting directories, FIFOs, and
// device nodes before reading), valid UTF-8, non-empty / non-whitespace-only,
// and at most maxTaskFileBytes (96 KiB).
func resolveTaskContent(task, baseDir string) (string, error) {
	trimmed := strings.TrimSpace(task)
	if !strings.HasPrefix(trimmed, "file://") {
		return task, nil
	}

	filePath, err := resolveTaskFilePath(trimmed, baseDir)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to resolve task: failed to stat %s: %w", filePath, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("failed to resolve task: %s is not a regular file (mode %v)", filePath, info.Mode().Type())
	}

	f, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to resolve task: failed to open %s: %w", filePath, err)
	}
	defer func() { _ = f.Close() }()

	// Re-check on the open descriptor to guard against a FIFO/device swap.
	finfo, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to resolve task: failed to stat %s: %w", filePath, err)
	}
	if !finfo.Mode().IsRegular() {
		return "", fmt.Errorf("failed to resolve task: %s is not a regular file (mode %v)", filePath, finfo.Mode().Type())
	}

	data, err := io.ReadAll(io.LimitReader(f, maxTaskFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("failed to resolve task: failed to read %s: %w", filePath, err)
	}
	if len(data) > maxTaskFileBytes {
		return "", fmt.Errorf("failed to resolve task %s: %w", filePath, errTaskFileTooLarge)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("failed to resolve task %s: the file is not valid UTF-8 text", filePath)
	}
	content := string(data)
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("failed to resolve task %s: the file is empty or whitespace only", filePath)
	}
	return content, nil
}

// resolveTaskFilePath converts a file:// URI into a host filesystem path.
// Supported forms:
//   - file:///absolute/path (including RFC 8089 file:///C:/... on Windows)
//   - file://~/path         (expanded via os.UserHomeDir)
//   - file://relative/path  (joined with baseDir)
func resolveTaskFilePath(uri, baseDir string) (string, error) {
	rest := strings.TrimPrefix(uri, "file://")
	if strings.TrimSpace(strings.TrimLeft(rest, "/")) == "" {
		return "", fmt.Errorf("failed to resolve task: invalid file:// URI %q: missing file path", uri)
	}

	if strings.HasPrefix(uri, "file:///") {
		absPart := strings.TrimPrefix(uri, "file:///")
		return normalizeFileURIAbsPath(absPart, runtime.GOOS), nil
	}

	if rest == "~" || strings.HasPrefix(rest, "~/") || strings.HasPrefix(rest, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to resolve task: failed to determine home directory for %q: %w", uri, err)
		}
		if rest == "~" {
			return home, nil
		}
		return filepath.Join(home, filepath.FromSlash(rest[2:])), nil
	}

	return filepath.Join(baseDir, filepath.FromSlash(rest)), nil
}

// normalizeFileURIAbsPath converts the path segment after "file:///" into an
// OS-native absolute path. On Windows, RFC 8089 drive-letter URIs such as
// "file:///C:/dir/task.md" strip the leading slash so "C:\dir\task.md" is
// opened instead of "\C:\dir\task.md".
func normalizeFileURIAbsPath(absPart, goos string) string {
	if goos == "windows" && len(absPart) >= 2 && isASCIIAlpha(absPart[0]) && absPart[1] == ':' &&
		(len(absPart) == 2 || absPart[2] == '/' || absPart[2] == '\\') {
		return filepath.FromSlash(absPart)
	}
	return "/" + absPart
}
