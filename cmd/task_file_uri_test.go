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
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const specialCharsMarkdownTask = "# Task Spec\n\n" +
	"Run `go test -run 'Test(Foo|Bar)' ./pkg/*.go` with $HOME and $(uname -a).\n" +
	"Check \"double quotes\", 'single quotes', \\backslashes\\, and globs (*.md, ??.txt).\n" +
	"```bash\necho \"$PATH\" && ls -la *.go\n```\n"

func TestResolveTaskContent(t *testing.T) {
	t.Run("absolute file URI", func(t *testing.T) {
		dir := t.TempDir()
		taskPath := filepath.Join(dir, "task.md")
		require.NoError(t, os.WriteFile(taskPath, []byte(specialCharsMarkdownTask), 0o600))

		got, err := resolveTaskContent("file://"+taskPath, "/unrelated/base")
		require.NoError(t, err)
		assert.Equal(t, specialCharsMarkdownTask, got)
	})

	t.Run("relative file URI", func(t *testing.T) {
		dir := t.TempDir()
		sub := filepath.Join(dir, "tasks")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(sub, "brief.md"), []byte(specialCharsMarkdownTask), 0o600))

		got, err := resolveTaskContent("file://tasks/brief.md", dir)
		require.NoError(t, err)
		assert.Equal(t, specialCharsMarkdownTask, got)
	})

	t.Run("tilde home file URI", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		sub := filepath.Join(home, "tasks")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(sub, "home-task.md"), []byte(specialCharsMarkdownTask), 0o600))

		got, err := resolveTaskContent("file://~/tasks/home-task.md", "/unrelated/base")
		require.NoError(t, err)
		assert.Equal(t, specialCharsMarkdownTask, got)
	})

	t.Run("path with spaces when quoted as single URI", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "dir with spaces")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		p := filepath.Join(dir, "my task.md")
		require.NoError(t, os.WriteFile(p, []byte("spaced path content"), 0o600))

		got, err := resolveTaskContent("file://"+p, "/unrelated")
		require.NoError(t, err)
		assert.Equal(t, "spaced path content", got)
	})

	t.Run("exact 96 KiB limit accepted", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "exact.md")
		content := strings.Repeat("a", maxTaskFileBytes)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))

		got, err := resolveTaskContent("file://"+p, dir)
		require.NoError(t, err)
		assert.Len(t, got, maxTaskFileBytes)
	})

	t.Run("over 96 KiB limit rejected", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "huge.md")
		require.NoError(t, os.WriteFile(p, []byte(strings.Repeat("a", maxTaskFileBytes+1)), 0o600))

		_, err := resolveTaskContent("file://"+p, dir)
		require.Error(t, err)
		assert.True(t, errors.Is(err, errTaskFileTooLarge), "err = %v", err)
		assert.Contains(t, err.Error(), "96 KiB")
	})

	t.Run("non-UTF-8 binary file rejected", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "bin.dat")
		require.NoError(t, os.WriteFile(p, []byte{'o', 'k', 0xff, 0xfe}, 0o600))

		_, err := resolveTaskContent("file://"+p, dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not valid UTF-8")
	})

	t.Run("empty and whitespace-only files rejected", func(t *testing.T) {
		dir := t.TempDir()
		for _, tc := range []struct {
			name, body string
		}{
			{"empty", ""},
			{"whitespace", "  \n\t \n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := filepath.Join(dir, tc.name+".md")
				require.NoError(t, os.WriteFile(p, []byte(tc.body), 0o600))
				_, err := resolveTaskContent("file://"+p, dir)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "empty or whitespace only")
			})
		}
	})

	t.Run("directory rejected as non-regular file", func(t *testing.T) {
		dir := t.TempDir()
		_, err := resolveTaskContent("file://"+dir, "/tmp")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a regular file")
	})

	t.Run("bare and empty file URIs rejected with invalid URI error", func(t *testing.T) {
		for _, uri := range []string{"file://", "file://   ", "file:///", "file:////", "  file:///  "} {
			_, err := resolveTaskContent(uri, t.TempDir())
			require.Error(t, err, "uri=%q", uri)
			assert.Contains(t, err.Error(), "invalid file:// URI", "uri=%q", uri)
		}
	})

	t.Run("missing absolute file URI fails loudly", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.md")
		_, err := resolveTaskContent("file://"+missing, "/tmp")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to resolve task")
		assert.True(t, errors.Is(err, os.ErrNotExist), "want os.ErrNotExist, got %v", err)
	})

	t.Run("missing relative file URI fails loudly", func(t *testing.T) {
		_, err := resolveTaskContent("file://missing.md", t.TempDir())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to resolve task")
		assert.True(t, errors.Is(err, os.ErrNotExist), "want os.ErrNotExist, got %v", err)
	})

	t.Run("plain inline task unchanged", func(t *testing.T) {
		cases := []string{
			"",
			"Fix the failing unit test",
			"  preserve leading/trailing spaces  ",
			"Read file://docs/spec.md and implement it",
			specialCharsMarkdownTask,
		}
		for _, tc := range cases {
			got, err := resolveTaskContent(tc, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, tc, got)
		}
	})
}

func TestNormalizeFileURIAbsPath(t *testing.T) {
	assert.Equal(t, "/tmp/task.md", normalizeFileURIAbsPath("tmp/task.md", "linux"))
	assert.Equal(t, "/C:/Users/me/task.md", normalizeFileURIAbsPath("C:/Users/me/task.md", "linux"))
	assert.Equal(t, filepath.FromSlash("C:/Users/me/task.md"), normalizeFileURIAbsPath("C:/Users/me/task.md", "windows"))
	assert.Equal(t, filepath.FromSlash("d:/task.md"), normalizeFileURIAbsPath("d:/task.md", "windows"))
	assert.Equal(t, "/plain/path.md", normalizeFileURIAbsPath("plain/path.md", "windows"))
}

func TestResolvePositionalTask_UsesCWDAndRejectsExtraArgs(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "relative-task.md"), []byte(specialCharsMarkdownTask), 0o600))
	t.Chdir(dir)

	got, err := resolvePositionalTask([]string{"file://relative-task.md"})
	require.NoError(t, err)
	assert.Equal(t, specialCharsMarkdownTask, got)

	gotAbs, err := resolvePositionalTask([]string{"file://" + filepath.Join(dir, "relative-task.md")})
	require.NoError(t, err)
	assert.Equal(t, specialCharsMarkdownTask, gotAbs)

	gotInline, err := resolvePositionalTask([]string{"plain", "task", "without", "uri"})
	require.NoError(t, err)
	assert.Equal(t, "plain task without uri", gotInline)

	gotEmpty, err := resolvePositionalTask(nil)
	require.NoError(t, err)
	assert.Equal(t, "", gotEmpty)

	// Multi-arg with leading file:// URI must fail loudly rather than joining into a bogus path.
	_, err = resolvePositionalTask([]string{"file://relative-task.md", "extra", "words"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be combined with extra positional arguments")
}

func TestTaskFileURI_InvalidAndMissingRejectsBeforeHub(t *testing.T) {
	resetHubStartGlobals(t)
	origTF, origCfg, origLabels := taskFilePath, inlineConfigPath, labelFlags
	t.Cleanup(func() {
		taskFilePath, inlineConfigPath, labelFlags = origTF, origCfg, origLabels
	})

	workDir := t.TempDir()
	t.Chdir(workDir)
	missingAbs := filepath.Join(workDir, "nope.md")

	cfgWithMissingTask := filepath.Join(workDir, "agent.yaml")
	require.NoError(t, os.WriteFile(cfgWithMissingTask, []byte("task: file://missing-from-config.md\n"), 0o600))

	cfgWithOversizedTask := filepath.Join(workDir, "agent-big.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "big.md"), []byte(strings.Repeat("x", maxTaskFileBytes+1)), 0o600))
	require.NoError(t, os.WriteFile(cfgWithOversizedTask, []byte("task: file://big.md\n"), 0o600))

	commands := []struct {
		name              string
		appliesInlineConf bool
		run               func(args []string) error
	}{
		{"start", true, func(args []string) error { return RunAgent(startCmd, args, false) }},
		{"create", true, func(args []string) error { return createCmd.RunE(createCmd, args) }},
		{"resume", false, func(args []string) error { return RunAgent(resumeCmd, args, true) }},
	}

	for _, c := range commands {
		t.Run(c.name+"_missing_positional_abs_uri", func(t *testing.T) {
			taskFilePath, inlineConfigPath, labelFlags = "", "", nil
			err := c.run([]string{"good-agent", "file://" + missingAbs})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to resolve task")
			assert.True(t, errors.Is(err, os.ErrNotExist), "want os.ErrNotExist, got %v", err)
			var ue *usageError
			assert.True(t, errors.As(err, &ue), "want usageError, got %T: %v", err, err)
		})

		t.Run(c.name+"_missing_positional_rel_uri", func(t *testing.T) {
			taskFilePath, inlineConfigPath, labelFlags = "", "", nil
			err := c.run([]string{"good-agent", "file://does-not-exist.md"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to resolve task")
			assert.True(t, errors.Is(err, os.ErrNotExist), "want os.ErrNotExist, got %v", err)
			var ue *usageError
			assert.True(t, errors.As(err, &ue), "want usageError, got %T: %v", err, err)
		})

		t.Run(c.name+"_multi_arg_file_uri_rejected", func(t *testing.T) {
			taskFilePath, inlineConfigPath, labelFlags = "", "", nil
			err := c.run([]string{"good-agent", "file://task.md", "trailing"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot be combined with extra positional arguments")
			var ue *usageError
			assert.True(t, errors.As(err, &ue), "want usageError, got %T: %v", err, err)
		})

		if !c.appliesInlineConf {
			continue
		}

		t.Run(c.name+"_missing_config_task_uri", func(t *testing.T) {
			taskFilePath, inlineConfigPath, labelFlags = "", cfgWithMissingTask, nil
			err := c.run([]string{"good-agent"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to resolve task")
			assert.True(t, errors.Is(err, os.ErrNotExist), "want os.ErrNotExist, got %v", err)
			var ue *usageError
			assert.True(t, errors.As(err, &ue), "want usageError, got %T: %v", err, err)
		})

		t.Run(c.name+"_oversized_config_task_uri", func(t *testing.T) {
			taskFilePath, inlineConfigPath, labelFlags = "", cfgWithOversizedTask, nil
			err := c.run([]string{"good-agent"})
			require.Error(t, err)
			assert.True(t, errors.Is(err, errTaskFileTooLarge), "err = %v", err)
			var ue *usageError
			assert.True(t, errors.As(err, &ue), "want usageError, got %T: %v", err, err)
		})
	}
}

func TestStartAndCreateViaHub_TaskFileURI(t *testing.T) {
	t.Run("create with --config task file:// URI populates both req.Task and config.task", func(t *testing.T) {
		resetHubStartGlobals(t)
		origPath := inlineConfigPath
		t.Cleanup(func() { inlineConfigPath = origPath })

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "task.md"), []byte(specialCharsMarkdownTask), 0o600))
		cfgPath := filepath.Join(dir, "agent.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("task: file://task.md\n"), 0o600))
		inlineConfigPath = cfgPath

		inlineCfg, err := loadCreateInlineConfig(nil)
		require.NoError(t, err)
		require.NotNil(t, inlineCfg)
		assert.Equal(t, specialCharsMarkdownTask, inlineCfg.Task)

		const projectID, agentName = "proj-task-uri", "task-uri-agent"
		stub := newHubStartStub(t, projectID, agentName, "")
		captureStdIO(t, func() {
			err = createAgentViaHub(stub.hubCtx(t, projectID), agentName, "", inlineCfg)
		})
		require.NoError(t, err)
		require.Equal(t, 1, stub.createCalls)

		assert.Equal(t, specialCharsMarkdownTask, stub.createBody["task"])
		cfgMap, ok := stub.createBody["config"].(map[string]interface{})
		require.True(t, ok, "create request must carry config")
		assert.Equal(t, specialCharsMarkdownTask, cfgMap["task"])
	})

	t.Run("start with --config task file:// URI populates req.Task and runs prompt path check", func(t *testing.T) {
		resetHubStartGlobals(t)
		t.Setenv("SCION_HUB_ENDPOINT", "")
		t.Setenv("SCION_HUB_URL", "")
		t.Setenv("SCION_PROJECT_ID", "")

		projDir := t.TempDir()
		dotScion := filepath.Join(projDir, ".scion")
		require.NoError(t, os.MkdirAll(dotScion, 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(projDir, "docs"), 0o755))

		origProjectPath := projectPath
		t.Cleanup(func() { projectPath = origProjectPath })
		projectPath = projDir

		taskBody := "Read your brief at docs/nonexistent-brief.md and summarize it.\n"
		require.NoError(t, os.WriteFile(filepath.Join(projDir, "task.md"), []byte(taskBody), 0o600))
		cfgPath := filepath.Join(projDir, "agent.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("task: file://task.md\n"), 0o600))

		inlineCfg, cfgDir, err := loadInlineConfig(cfgPath)
		require.NoError(t, err)
		require.NoError(t, resolveInlineConfigContent(inlineCfg, cfgDir))

		const projectID, agentName = "proj-start-cfg-uri", "start-cfg-uri-agent"
		stub := newHubStartStub(t, projectID, agentName, "")
		hubCtx := stub.hubCtx(t, projectID)
		hubCtx.IsGlobal = false
		hubCtx.ProjectPath = dotScion

		var errBuf bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetErr(&errBuf)
		captureStdIO(t, func() {
			err = startAgentViaHub(cmd, hubCtx, agentName, "", false, inlineCfg)
		})
		require.NoError(t, err)
		require.Equal(t, 1, stub.createCalls)
		assert.Equal(t, taskBody, stub.createBody["task"])
		assert.Contains(t, errBuf.String(), "docs/nonexistent-brief.md")
	})

	t.Run("resume does not inject --config task into req.Task", func(t *testing.T) {
		resetHubStartGlobals(t)
		const projectID, agentName = "proj-resume-cfg", "resume-cfg-agent"
		stub := newHubStartStub(t, projectID, agentName, "")
		inlineCfg := &api.ScionConfig{Task: "config task should not apply on resume"}

		var err error
		captureStdIO(t, func() {
			err = startAgentViaHub(nil, stub.hubCtx(t, projectID), agentName, "", true, inlineCfg)
		})
		require.NoError(t, err)
		require.Equal(t, 1, stub.createCalls)
		assert.Empty(t, stub.createBody["task"])
	})

	t.Run("start with positional file:// URI sends resolved markdown intact", func(t *testing.T) {
		resetHubStartGlobals(t)
		dir := t.TempDir()
		taskPath := filepath.Join(dir, "task.md")
		require.NoError(t, os.WriteFile(taskPath, []byte(specialCharsMarkdownTask), 0o600))

		resolved, err := resolvePositionalTask([]string{"file://" + taskPath})
		require.NoError(t, err)

		const projectID, agentName = "proj-start-uri", "start-uri-agent"
		stub := newHubStartStub(t, projectID, agentName, "")
		captureStdIO(t, func() {
			err = startAgentViaHub(nil, stub.hubCtx(t, projectID), agentName, resolved, false, nil)
		})
		require.NoError(t, err)
		require.Equal(t, 1, stub.createCalls)
		assert.Equal(t, specialCharsMarkdownTask, stub.createBody["task"])
	})

	t.Run("positional file:// URI combined with --task-file resolves URI first", func(t *testing.T) {
		dir := t.TempDir()
		introPath := filepath.Join(dir, "intro.md")
		bodyPath := filepath.Join(dir, "body.md")
		require.NoError(t, os.WriteFile(introPath, []byte("Intro section"), 0o600))
		require.NoError(t, os.WriteFile(bodyPath, []byte("Body section"), 0o600))

		task, err := resolvePositionalTask([]string{"file://" + introPath})
		require.NoError(t, err)
		task, err = applyTaskFile(task, bodyPath, nil)
		require.NoError(t, err)
		assert.Equal(t, "Intro section\n\nBody section", task)
	})
}

func TestConfigSchema_DocumentsTaskFileURI(t *testing.T) {
	assert.Contains(t, configSchemaCmd.Long, "task, system_prompt, agent_instructions")
	assert.Contains(t, configSchemaCmd.Long, "file://~/path")
	assert.Contains(t, resumeCmd.Use, "[task...]")

	var found bool
	for _, f := range configSchemaFields() {
		if f.Name == "task" {
			found = true
			assert.True(t, strings.Contains(f.Description, "file://"),
				"expected task schema description to mention file://, got %q", f.Description)
		}
	}
	assert.True(t, found, "task field must be present in configSchemaFields()")
}
