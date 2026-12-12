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

// Package service generates and manages user-level background service definitions
// (systemd --user on Linux and launchd LaunchAgents on macOS) for scion server.
package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Format identifies a supported user-level service manager type.
type Format string

const (
	// FormatSystemd generates a Linux systemd --user unit file.
	FormatSystemd Format = "systemd"
	// FormatLaunchd generates a macOS launchd LaunchAgent plist file.
	FormatLaunchd Format = "launchd"

	// DefaultSystemdUnitName is the default systemd user unit name (without .service).
	DefaultSystemdUnitName = "scion-server"
	// DefaultLaunchdLabel is the default macOS launchd LaunchAgent label.
	DefaultLaunchdLabel = "io.scion.server"

	launchdBootstrapAttempts = 3
)

// DefaultFormat returns the native service type for the given GOOS, or a
// descriptive error on unsupported platforms (such as Windows).
func DefaultFormat(goos string) (Format, error) {
	switch goos {
	case "linux":
		return FormatSystemd, nil
	case "darwin":
		return FormatLaunchd, nil
	default:
		return "", fmt.Errorf(
			"unsupported platform %q for managed background services; "+
				"on Windows, scion server runs inside WSL2 (on Linux or macOS, use --print --type systemd|launchd to preview a service file for another host)",
			goos,
		)
	}
}

// ParseFormat resolves an optional --type flag against the host GOOS.
func ParseFormat(raw, goos string) (Format, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return DefaultFormat(goos)
	case string(FormatSystemd):
		return FormatSystemd, nil
	case string(FormatLaunchd):
		return FormatLaunchd, nil
	default:
		return "", fmt.Errorf("invalid service type %q: must be %q or %q", raw, FormatSystemd, FormatLaunchd)
	}
}

// Spec describes the scion server service definition to render or manage.
type Spec struct {
	Format       Format
	Executable   string
	Args         []string
	Hosted       bool
	Description  string
	UnitName     string
	Label        string
	WorkingDir   string
	EnvFile      string
	LogFile      string
	HomeDir      string
	XDGConfigDir string
	OutputPath   string
}

// EffectiveUnitName returns the normalized systemd unit name (without .service).
func (s Spec) EffectiveUnitName() string {
	name := strings.TrimSpace(s.UnitName)
	name = strings.TrimSuffix(name, ".service")
	if name == "" {
		return DefaultSystemdUnitName
	}
	return name
}

// EffectiveLabel returns the normalized launchd label (without .plist).
func (s Spec) EffectiveLabel() string {
	label := strings.TrimSpace(s.Label)
	label = strings.TrimSuffix(label, ".plist")
	if label == "" {
		return DefaultLaunchdLabel
	}
	return label
}

// EffectiveWorkingDir returns the working directory to configure in the service.
func (s Spec) EffectiveWorkingDir() string {
	if s.WorkingDir != "" {
		return s.WorkingDir
	}
	return s.HomeDir
}

// EffectiveLogFile returns the log file path for launchd output streams.
func (s Spec) EffectiveLogFile() string {
	if s.LogFile != "" {
		return s.LogFile
	}
	if strings.TrimSpace(s.HomeDir) != "" {
		return filepath.Join(s.HomeDir, ".scion", "server.log")
	}
	return ""
}

// HasCustomOutputPath reports whether OutputPath points outside the default
// service path for spec.
func (s Spec) HasCustomOutputPath() bool {
	out := strings.TrimSpace(s.OutputPath)
	if out == "" {
		return false
	}
	defaultSpec := s
	defaultSpec.OutputPath = ""
	defPath, err := UnitPath(defaultSpec)
	if err != nil {
		return true
	}
	return filepath.Clean(out) != filepath.Clean(defPath)
}

func (s Spec) validateTargetName() error {
	switch s.Format {
	case FormatSystemd:
		if raw := strings.TrimSpace(s.UnitName); raw != "" {
			stripped := strings.TrimSuffix(raw, ".service")
			return validateIdentifier("unit name", stripped, true)
		}
		return validateIdentifier("unit name", s.EffectiveUnitName(), true)
	case FormatLaunchd:
		if raw := strings.TrimSpace(s.Label); raw != "" {
			stripped := strings.TrimSuffix(raw, ".plist")
			return validateIdentifier("launchd label", stripped, false)
		}
		return validateIdentifier("launchd label", s.EffectiveLabel(), false)
	default:
		return fmt.Errorf("invalid service type %q: must be %q or %q", s.Format, FormatSystemd, FormatLaunchd)
	}
}

// Validate checks Spec fields for syntax, safety, and format compatibility.
func (s Spec) Validate() error {
	if s.Format != FormatSystemd && s.Format != FormatLaunchd {
		return fmt.Errorf("invalid service type %q: must be %q or %q", s.Format, FormatSystemd, FormatLaunchd)
	}
	if strings.TrimSpace(s.Executable) == "" {
		return errors.New("executable path must not be empty")
	}
	for _, field := range []struct {
		name string
		val  string
	}{
		{"executable", s.Executable},
		{"description", s.Description},
		{"working directory", s.WorkingDir},
		{"env file", s.EnvFile},
		{"log file", s.LogFile},
		{"output path", s.OutputPath},
		{"home directory", s.HomeDir},
		{"XDG config directory", s.XDGConfigDir},
	} {
		if err := checkNoControlChars(field.name, field.val); err != nil {
			return err
		}
	}
	for i, arg := range s.Args {
		if err := checkNoControlChars(fmt.Sprintf("arg[%d]", i), arg); err != nil {
			return err
		}
	}

	if err := s.validateTargetName(); err != nil {
		return err
	}

	if s.Format == FormatSystemd {
		if strings.HasSuffix(s.Description, `\`) {
			return errors.New("description must not end with a trailing backslash in systemd units")
		}
		if wd := s.EffectiveWorkingDir(); wd != "" {
			if err := validateSystemdPath("working directory", wd); err != nil {
				return err
			}
		}
		if s.EnvFile != "" {
			if err := validateSystemdPath("env file", s.EnvFile); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSystemdPath(field, val string) error {
	if strings.TrimSpace(val) != val {
		return fmt.Errorf("%s must not have leading or trailing whitespace", field)
	}
	if !isAbsolutePath(val) {
		return fmt.Errorf("%s %q must be an absolute path for systemd units", field, val)
	}
	if strings.HasSuffix(val, `\`) {
		return fmt.Errorf("%s %q must not end with a trailing backslash in systemd units", field, val)
	}
	return nil
}

func isAbsolutePath(p string) bool {
	return strings.HasPrefix(p, "/") || filepath.IsAbs(p)
}

func checkNoControlChars(field, val string) error {
	for _, r := range val {
		if r == '\n' || r == '\r' || r == 0 || (unicode.IsControl(r) && r != '\t') {
			return fmt.Errorf("%s contains unsupported control character", field)
		}
	}
	return nil
}

func validateIdentifier(field, val string, allowAt bool) error {
	if val == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if strings.HasPrefix(val, ".") || strings.HasPrefix(val, "-") || strings.Contains(val, "..") || strings.ContainsAny(val, `/\`) {
		return fmt.Errorf("invalid %s %q", field, val)
	}
	if allowAt {
		if strings.HasPrefix(val, "@") || strings.Count(val, "@") > 1 {
			return fmt.Errorf("invalid %s %q", field, val)
		}
	}
	for _, r := range val {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		isPunct := r == '.' || r == '_' || r == '-' || (allowAt && r == '@')
		if !isAlphaNum && !isPunct {
			return fmt.Errorf("invalid %s %q: contains unsupported character %q", field, val, r)
		}
	}
	return nil
}

// UnitPath returns the destination path for the service definition file.
func UnitPath(spec Spec) (string, error) {
	if spec.Format != FormatSystemd && spec.Format != FormatLaunchd {
		return "", fmt.Errorf("invalid service type %q: must be %q or %q", spec.Format, FormatSystemd, FormatLaunchd)
	}
	if err := checkNoControlChars("output path", spec.OutputPath); err != nil {
		return "", err
	}
	if err := checkNoControlChars("home directory", spec.HomeDir); err != nil {
		return "", err
	}
	if err := checkNoControlChars("XDG config directory", spec.XDGConfigDir); err != nil {
		return "", err
	}
	if err := spec.validateTargetName(); err != nil {
		return "", err
	}
	if strings.TrimSpace(spec.OutputPath) != "" {
		return spec.OutputPath, nil
	}

	switch spec.Format {
	case FormatSystemd:
		cfgBase := strings.TrimSpace(spec.XDGConfigDir)
		if cfgBase == "" || !filepath.IsAbs(cfgBase) {
			if strings.TrimSpace(spec.HomeDir) == "" {
				return "", errors.New("cannot resolve systemd user directory: home directory is empty")
			}
			cfgBase = filepath.Join(spec.HomeDir, ".config")
		}
		return filepath.Join(cfgBase, "systemd", "user", spec.EffectiveUnitName()+".service"), nil

	case FormatLaunchd:
		if strings.TrimSpace(spec.HomeDir) == "" {
			return "", errors.New("cannot resolve LaunchAgents directory: home directory is empty")
		}
		return filepath.Join(spec.HomeDir, "Library", "LaunchAgents", spec.EffectiveLabel()+".plist"), nil
	}

	return "", fmt.Errorf("unsupported service type %q", spec.Format)
}

// Render generates the systemd unit or launchd plist text for spec.
func Render(spec Spec) (string, error) {
	if err := spec.Validate(); err != nil {
		return "", err
	}
	switch spec.Format {
	case FormatSystemd:
		return renderSystemd(spec), nil
	case FormatLaunchd:
		return renderLaunchd(spec)
	default:
		return "", fmt.Errorf("unsupported service type %q", spec.Format)
	}
}

func buildCommandArgs(spec Spec) []string {
	argv := make([]string, 0, 5+len(spec.Args))
	argv = append(argv, spec.Executable, "server", "start", "--foreground")
	if spec.Hosted {
		argv = append(argv, "--hosted")
	}
	argv = append(argv, spec.Args...)
	return argv
}

func renderSystemd(spec Spec) string {
	description := strings.TrimSpace(spec.Description)
	if description == "" {
		if spec.Hosted {
			description = "Scion Server (Hosted)"
		} else {
			description = "Scion Workstation Server"
		}
	}

	argv := buildCommandArgs(spec)
	quotedArgs := make([]string, len(argv))
	for i, a := range argv {
		quotedArgs[i] = quoteSystemdExecArg(a)
	}

	var b strings.Builder
	b.WriteString("[Unit]\n")
	fmt.Fprintf(&b, "Description=%s\n", escapeSystemdSpecifiers(description))
	b.WriteString("After=network.target\n\n")

	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	// systemd.exec(5) does not unquote WorkingDirectory= or EnvironmentFile=;
	// emit raw absolute paths with only '%' specifier escaping.
	if wd := spec.EffectiveWorkingDir(); wd != "" {
		fmt.Fprintf(&b, "WorkingDirectory=%s\n", escapeSystemdSpecifiers(wd))
	}
	if spec.EnvFile != "" {
		fmt.Fprintf(&b, "EnvironmentFile=%s\n", escapeSystemdSpecifiers(spec.EnvFile))
	}
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(quotedArgs, " "))
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=5\n")
	b.WriteString("KillSignal=SIGTERM\n")
	b.WriteString("TimeoutStopSec=30\n\n")

	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return b.String()
}

// escapeSystemdSpecifiers escapes literal '%' so systemd does not treat it as
// a unit specifier (e.g. %h, %u).
func escapeSystemdSpecifiers(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

// quoteSystemdExecArg formats a single ExecStart= argument according to
// systemd.syntax(7) and systemd.service(5) quoting rules.
func quoteSystemdExecArg(arg string) string {
	if arg == "" {
		return `""`
	}
	needsQuote := strings.ContainsAny(arg, " \t\"'\\$%;#")
	if !needsQuote {
		return arg
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '$':
			b.WriteString(`$$`)
		case '%':
			b.WriteString(`%%`)
		default:
			b.WriteByte(arg[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func renderLaunchd(spec Spec) (string, error) {
	label, err := xmlEscape(spec.EffectiveLabel())
	if err != nil {
		return "", err
	}

	argv := buildCommandArgs(spec)
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	b.WriteString("<plist version=\"1.0\">\n")
	b.WriteString("<dict>\n")
	b.WriteString("    <key>Label</key>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", label)
	b.WriteString("    <key>ProgramArguments</key>\n")
	b.WriteString("    <array>\n")
	for _, arg := range argv {
		esc, err := xmlEscape(arg)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "        <string>%s</string>\n", esc)
	}
	b.WriteString("    </array>\n")
	if wd := spec.EffectiveWorkingDir(); wd != "" {
		escWD, err := xmlEscape(wd)
		if err != nil {
			return "", err
		}
		b.WriteString("    <key>WorkingDirectory</key>\n")
		fmt.Fprintf(&b, "    <string>%s</string>\n", escWD)
	}
	b.WriteString("    <key>RunAtLoad</key>\n")
	b.WriteString("    <true/>\n")
	b.WriteString("    <key>KeepAlive</key>\n")
	b.WriteString("    <dict>\n")
	b.WriteString("        <key>SuccessfulExit</key>\n")
	b.WriteString("        <false/>\n")
	b.WriteString("    </dict>\n")
	b.WriteString("    <key>ThrottleInterval</key>\n")
	b.WriteString("    <integer>5</integer>\n")
	if logFile := spec.EffectiveLogFile(); logFile != "" {
		escLog, err := xmlEscape(logFile)
		if err != nil {
			return "", err
		}
		b.WriteString("    <key>StandardOutPath</key>\n")
		fmt.Fprintf(&b, "    <string>%s</string>\n", escLog)
		b.WriteString("    <key>StandardErrorPath</key>\n")
		fmt.Fprintf(&b, "    <string>%s</string>\n", escLog)
	}
	b.WriteString("</dict>\n")
	b.WriteString("</plist>\n")
	return b.String(), nil
}

func xmlEscape(s string) (string, error) {
	var buf bytes.Buffer
	if err := xml.EscapeText(&buf, []byte(s)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func isShellSafeByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		c == '/' || c == '.' || c == '_' || c == '-' || c == ':' || c == '+' || c == '@'
}

// shellQuote formats a path safely for copy-paste in POSIX shells.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	for i := 0; i < len(s); i++ {
		if !isShellSafeByte(s[i]) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

// CommandResult captures the output of a service manager subprocess.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner executes external service manager commands (systemctl, launchctl).
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (CommandResult, error)
}

// ExecRunner runs real subprocesses via os/exec.
type ExecRunner struct{}

// Run executes name with args and captures stdout, stderr, and exit code.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) (CommandResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := CommandResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, err
	}
	return res, nil
}

// Manager performs install, uninstall, and status operations for user services.
type Manager struct {
	Runner Runner
	UID    func() int
	Sleep  func(ctx context.Context, d time.Duration) error
}

// NewManager returns a Manager backed by ExecRunner and os.Getuid.
func NewManager() *Manager {
	return &Manager{
		Runner: ExecRunner{},
		UID:    os.Getuid,
		Sleep:  sleepWithContext,
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (m *Manager) runner() Runner {
	if m != nil && m.Runner != nil {
		return m.Runner
	}
	return ExecRunner{}
}

func (m *Manager) uid() int {
	if m != nil && m.UID != nil {
		return m.UID()
	}
	return os.Getuid()
}

func (m *Manager) sleep(ctx context.Context, d time.Duration) error {
	if m != nil && m.Sleep != nil {
		return m.Sleep(ctx, d)
	}
	return sleepWithContext(ctx, d)
}

// InstallOptions controls Install behavior.
type InstallOptions struct {
	Enable bool
	Start  bool
	DryRun bool
}

// InstallResult reports the outcome of Install.
type InstallResult struct {
	Path      string   `json:"path"`
	Type      Format   `json:"type"`
	Content   string   `json:"content,omitempty"`
	DryRun    bool     `json:"dryRun,omitempty"`
	Created   bool     `json:"created,omitempty"`
	Updated   bool     `json:"updated,omitempty"`
	Enabled   bool     `json:"enabled,omitempty"`
	Started   bool     `json:"started,omitempty"`
	NextSteps []string `json:"nextSteps,omitempty"`
}

// Install renders and writes the service file (mode 0600), and optionally
// enables/starts it with the host service manager.
func (m *Manager) Install(ctx context.Context, spec Spec, opts InstallOptions) (*InstallResult, error) {
	content, err := Render(spec)
	if err != nil {
		return nil, err
	}
	targetPath, err := UnitPath(spec)
	if err != nil {
		return nil, err
	}

	res := &InstallResult{
		Path:    targetPath,
		Type:    spec.Format,
		Content: content,
		DryRun:  opts.DryRun,
	}
	if opts.DryRun {
		return res, nil
	}

	if spec.Format == FormatSystemd && spec.HasCustomOutputPath() && (opts.Enable || opts.Start) {
		return nil, fmt.Errorf("cannot enable or start a systemd service written to custom --output path %q; systemd --user only loads units from the user unit directory", targetPath)
	}

	// Refuse symlink targets so we never follow or clobber a symlink unexpectedly.
	var existed bool
	if info, statErr := os.Lstat(targetPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to overwrite symlink at %s", targetPath)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("refusing to overwrite directory at %s", targetPath)
		}
		existed = true
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("failed to inspect %s: %w", targetPath, statErr)
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		return nil, fmt.Errorf("failed to create service directory %s: %w", filepath.Dir(targetPath), err)
	}

	if spec.Format == FormatLaunchd {
		if logFile := spec.EffectiveLogFile(); logFile != "" {
			if err := os.MkdirAll(filepath.Dir(logFile), 0o700); err != nil {
				return nil, fmt.Errorf("failed to create log directory %s: %w", filepath.Dir(logFile), err)
			}
		}
	}

	if err := writeFileAtomic0600(targetPath, []byte(content)); err != nil {
		return nil, err
	}

	res.Created = !existed
	res.Updated = existed

	if opts.Enable || opts.Start {
		if err := m.activateService(ctx, spec, targetPath, opts); err != nil {
			return res, err
		}
		res.Enabled = opts.Enable
		res.Started = opts.Start
	}

	res.NextSteps = m.buildNextSteps(spec, targetPath, opts)
	return res, nil
}

// writeFileAtomic0600 writes data to a 0600 temporary file in target's directory
// and atomically renames it into place. Because os.CreateTemp creates the file
// with mode 0600 directly, no Chmod call is needed and overwriting an existing
// looser-mode file tightens its permissions atomically.
func writeFileAtomic0600(targetPath string, data []byte) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".scion-service-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary service file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write service file %s: %w", targetPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to sync service file %s: %w", targetPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temporary service file: %w", err)
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return fmt.Errorf("failed to install service file %s: %w", targetPath, err)
	}
	cleanup = false
	return nil
}

func (m *Manager) activateService(ctx context.Context, spec Spec, targetPath string, opts InstallOptions) error {
	r := m.runner()
	switch spec.Format {
	case FormatSystemd:
		unitFile := spec.EffectiveUnitName() + ".service"
		if res, err := r.Run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return formatCommandErr("systemctl --user daemon-reload", res, err)
		}
		if opts.Enable {
			if res, err := r.Run(ctx, "systemctl", "--user", "enable", unitFile); err != nil {
				return formatCommandErr("systemctl --user enable "+unitFile, res, err)
			}
		}
		if opts.Start {
			// Use restart (not start / enable --now) so re-installing an already-active
			// unit reloads the new ExecStart/env configuration immediately.
			if res, err := r.Run(ctx, "systemctl", "--user", "restart", unitFile); err != nil {
				return formatCommandErr("systemctl --user restart "+unitFile, res, err)
			}
		}
		return nil

	case FormatLaunchd:
		domain := fmt.Sprintf("gui/%d", m.uid())
		serviceTarget := domain + "/" + spec.EffectiveLabel()
		// Clear any disabled override before bootstrap so launchd loads the agent.
		if opts.Enable {
			if res, err := r.Run(ctx, "launchctl", "enable", serviceTarget); err != nil {
				return formatCommandErr("launchctl enable "+serviceTarget, res, err)
			}
		}
		if opts.Start {
			// Best-effort unload prior instance so re-install + --start is idempotent.
			_, _ = r.Run(ctx, "launchctl", "bootout", serviceTarget)
			var lastRes CommandResult
			var lastErr error
			for attempt := 0; attempt < launchdBootstrapAttempts; attempt++ {
				if attempt > 0 {
					backoff := time.Duration(attempt) * 250 * time.Millisecond
					if sleepErr := m.sleep(ctx, backoff); sleepErr != nil {
						return sleepErr
					}
				}
				lastRes, lastErr = r.Run(ctx, "launchctl", "bootstrap", domain, targetPath)
				if lastErr == nil {
					return nil
				}
			}
			return formatCommandErr("launchctl bootstrap "+domain+" "+targetPath, lastRes, lastErr)
		}
		return nil
	default:
		return fmt.Errorf("unsupported service type %q", spec.Format)
	}
}

func (m *Manager) buildNextSteps(spec Spec, targetPath string, opts InstallOptions) []string {
	switch spec.Format {
	case FormatSystemd:
		if spec.HasCustomOutputPath() {
			return []string{
				fmt.Sprintf("cp %s ~/.config/systemd/user/%s.service", shellQuote(targetPath), spec.EffectiveUnitName()),
				"systemctl --user daemon-reload",
				"systemctl --user enable --now " + spec.EffectiveUnitName() + ".service",
			}
		}
		unit := spec.EffectiveUnitName()
		if !opts.Enable && !opts.Start {
			return []string{
				"systemctl --user daemon-reload",
				"systemctl --user enable --now " + unit + ".service",
				"journalctl --user -u " + unit + ".service -f",
			}
		}
		if opts.Enable && !opts.Start {
			return []string{
				"systemctl --user restart " + unit + ".service",
				"journalctl --user -u " + unit + ".service -f",
			}
		}
		return []string{
			"systemctl --user status " + unit + ".service",
			"journalctl --user -u " + unit + ".service -f",
		}
	case FormatLaunchd:
		domain := fmt.Sprintf("gui/%d", m.uid())
		label := spec.EffectiveLabel()
		if !opts.Start {
			return []string{
				fmt.Sprintf("launchctl bootstrap %s %s", domain, shellQuote(targetPath)),
				fmt.Sprintf("launchctl print %s/%s", domain, label),
			}
		}
		steps := []string{
			fmt.Sprintf("launchctl print %s/%s", domain, label),
		}
		if logFile := spec.EffectiveLogFile(); logFile != "" {
			steps = append(steps, "tail -f "+shellQuote(logFile))
		}
		return steps
	default:
		return nil
	}
}

// UninstallOptions controls Uninstall behavior.
type UninstallOptions struct {
	KeepRunning bool
}

// UninstallResult reports the outcome of Uninstall.
type UninstallResult struct {
	Path          string   `json:"path"`
	Type          Format   `json:"type"`
	Removed       bool     `json:"removed"`
	AlreadyAbsent bool     `json:"alreadyAbsent,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
}

// Uninstall disables/stops (best-effort unless KeepRunning is set) and removes
// the installed service file. Removing an already-absent file succeeds.
func (m *Manager) Uninstall(ctx context.Context, spec Spec, opts UninstallOptions) (*UninstallResult, error) {
	targetPath, err := UnitPath(spec)
	if err != nil {
		return nil, err
	}

	res := &UninstallResult{
		Path: targetPath,
		Type: spec.Format,
	}

	info, statErr := os.Lstat(targetPath)
	if os.IsNotExist(statErr) {
		res.AlreadyAbsent = true
		return res, nil
	}
	if statErr != nil {
		return nil, fmt.Errorf("failed to inspect %s: %w", targetPath, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to remove symlink at %s", targetPath)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("refusing to remove directory %s", targetPath)
	}

	customSystemdOutput := spec.Format == FormatSystemd && spec.HasCustomOutputPath()
	r := m.runner()
	if !opts.KeepRunning && !customSystemdOutput {
		switch spec.Format {
		case FormatSystemd:
			unitFile := spec.EffectiveUnitName() + ".service"
			if cmdRes, runErr := r.Run(ctx, "systemctl", "--user", "disable", "--now", unitFile); runErr != nil {
				res.Warnings = append(res.Warnings, formatCommandErr("systemctl --user disable --now "+unitFile, cmdRes, runErr).Error())
			}
		case FormatLaunchd:
			serviceTarget := fmt.Sprintf("gui/%d/%s", m.uid(), spec.EffectiveLabel())
			if cmdRes, runErr := r.Run(ctx, "launchctl", "bootout", serviceTarget); runErr != nil && !isLaunchctlNotLoaded(cmdRes) {
				res.Warnings = append(res.Warnings, formatCommandErr("launchctl bootout "+serviceTarget, cmdRes, runErr).Error())
			}
		}
	}

	if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to remove service file %s: %w", targetPath, err)
	}
	res.Removed = true

	if !opts.KeepRunning && spec.Format == FormatSystemd && !customSystemdOutput {
		if cmdRes, runErr := r.Run(ctx, "systemctl", "--user", "daemon-reload"); runErr != nil {
			res.Warnings = append(res.Warnings, formatCommandErr("systemctl --user daemon-reload", cmdRes, runErr).Error())
		}
	}

	return res, nil
}

// ServiceStatus describes the installation and runtime state of the service.
type ServiceStatus struct {
	Type             Format `json:"type"`
	Name             string `json:"name"`
	Path             string `json:"path"`
	Installed        bool   `json:"installed"`
	FileMode         string `json:"fileMode,omitempty"`
	ManagerAvailable bool   `json:"managerAvailable"`
	Enabled          string `json:"enabled"`
	Active           string `json:"active"`
	PID              int    `json:"pid,omitempty"`
	Note             string `json:"note,omitempty"`
}

// Status inspects both the service file on disk and the host service manager.
func (m *Manager) Status(ctx context.Context, spec Spec) (*ServiceStatus, error) {
	targetPath, err := UnitPath(spec)
	if err != nil {
		return nil, err
	}

	st := &ServiceStatus{
		Type:    spec.Format,
		Path:    targetPath,
		Enabled: "unknown",
		Active:  "unknown",
	}
	if spec.Format == FormatSystemd {
		st.Name = spec.EffectiveUnitName() + ".service"
	} else {
		st.Name = spec.EffectiveLabel()
	}

	if info, statErr := os.Lstat(targetPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to inspect symlink at %s", targetPath)
		}
		if !info.IsDir() {
			st.Installed = true
			st.FileMode = fmt.Sprintf("%04o", info.Mode().Perm())
		}
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("failed to inspect %s: %w", targetPath, statErr)
	}

	if spec.Format == FormatSystemd && spec.HasCustomOutputPath() {
		st.Note = "custom --output path is outside systemd user unit directory; skipping systemctl query"
		return st, nil
	}

	r := m.runner()
	switch spec.Format {
	case FormatSystemd:
		enRes, enErr := r.Run(ctx, "systemctl", "--user", "is-enabled", st.Name)
		enOut := firstLine(enRes.Stdout)
		if isKnownSystemdEnabledState(enOut) {
			st.ManagerAvailable = true
			st.Enabled = enOut
		} else if enErr != nil {
			st.Note = summarizeManagerUnavailable("systemctl --user", enRes, enErr)
		}

		actRes, actErr := r.Run(ctx, "systemctl", "--user", "is-active", st.Name)
		actOut := firstLine(actRes.Stdout)
		if isKnownSystemdActiveState(actOut) {
			st.ManagerAvailable = true
			st.Active = actOut
		} else if actErr != nil && st.Note == "" {
			st.Note = summarizeManagerUnavailable("systemctl --user", actRes, actErr)
		}

	case FormatLaunchd:
		serviceTarget := fmt.Sprintf("gui/%d/%s", m.uid(), spec.EffectiveLabel())
		prRes, prErr := r.Run(ctx, "launchctl", "print", serviceTarget)
		if prErr == nil {
			st.ManagerAvailable = true
			st.Enabled = "enabled"
			state, pid := parseLaunchctlPrint(prRes.Stdout)
			if state != "" {
				st.Active = state
			} else {
				st.Active = "active"
			}
			st.PID = pid
		} else if isLaunchctlNotLoaded(prRes) {
			st.ManagerAvailable = true
			st.Enabled = "not-loaded"
			st.Active = "inactive"
		} else {
			st.Note = summarizeManagerUnavailable("launchctl", prRes, prErr)
		}
	}

	return st, nil
}

func isLaunchctlNotLoaded(res CommandResult) bool {
	if res.ExitCode == 3 || res.ExitCode == 113 {
		return true
	}
	combined := res.Stderr + "\n" + res.Stdout
	return strings.Contains(combined, "Could not find service") ||
		strings.Contains(combined, "No such process")
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return s
}

func isKnownSystemdEnabledState(s string) bool {
	switch s {
	case "enabled", "enabled-runtime", "linked", "linked-runtime", "alias",
		"masked", "masked-runtime", "static", "indirect", "disabled",
		"generated", "transient", "not-found":
		return true
	default:
		return false
	}
}

func isKnownSystemdActiveState(s string) bool {
	switch s {
	case "active", "reloading", "inactive", "failed", "activating", "deactivating", "maintenance":
		return true
	default:
		return false
	}
}

// parseLaunchctlPrint reads top-level "state =" and "pid =" entries from
// `launchctl print gui/<uid>/<label>` output (brace depth == 1 only).
func parseLaunchctlPrint(out string) (state string, pid int) {
	depth := 0
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if depth == 1 {
			if strings.HasPrefix(trimmed, "state =") {
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "state ="))
				switch val {
				case "running":
					state = "active"
				case "waiting":
					state = "loaded"
				case "not running":
					state = "inactive"
				default:
					state = val
				}
			} else if strings.HasPrefix(trimmed, "pid =") {
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "pid ="))
				if n, err := strconv.Atoi(val); err == nil && n > 0 {
					pid = n
				}
			}
		}
		depth += strings.Count(trimmed, "{") - strings.Count(trimmed, "}")
		if depth < 0 {
			depth = 0
		}
	}
	return state, pid
}

func formatCommandErr(cmdLabel string, res CommandResult, err error) error {
	detail := strings.TrimSpace(res.Stderr)
	if detail == "" {
		detail = strings.TrimSpace(res.Stdout)
	}
	if detail != "" {
		return fmt.Errorf("%s failed: %s (%w)", cmdLabel, detail, err)
	}
	return fmt.Errorf("%s failed: %w", cmdLabel, err)
}

func summarizeManagerUnavailable(mgr string, res CommandResult, err error) string {
	detail := strings.TrimSpace(res.Stderr)
	if detail == "" {
		detail = err.Error()
	}
	return fmt.Sprintf("%s unavailable: %s", mgr, detail)
}
