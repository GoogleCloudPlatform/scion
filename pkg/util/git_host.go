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

package util

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

// Host-side git invocations.
//
// The hub and the broker run git on the host in repositories that agent
// containers can also write: a linked checkout whose .git is mounted into
// worktree-per-agent containers, the shared checkout of a hub-native
// worktree-per-agent project, and the shared clone of a shared-workspace
// project. Git reads behaviour from the repository's own config and hooks,
// so these invocations run without repository hooks and without
// repository-defined commands:
//
//   - HostGitArgs is the fixed set of -c settings every host-side call
//     carries (hooks, fsmonitor, pager, the ext transport, submodule
//     recursion, merge signature checks).
//   - HostGitEnv drops GIT_* variables that choose a repository, add config
//     or name programs from the environment git runs with.
//   - HostGitCommand adds, for commands that write the work tree or talk to
//     a remote, settings derived from the repository's own config: filter
//     drivers defined there are replaced with the global/system definition
//     (or disabled), and for remote operations a repository config with keys
//     outside a small allowlist is refused. It checks again after the
//     command that the repository config it depended on did not change.
//
// For local commands, global and system config are the host user's and stay
// in effect: git-lfs installs its filter there, so LFS content is still
// checked out. A command that talks to a remote reads neither, and offers no
// host credential (HostGitRemoteEnv). Command line settings (-c) take
// precedence over every config file, including files pulled in with
// include.path, which is why pinning works without rewriting the repository
// config.
//
// The repository config these commands read can still be written by agents
// on runtimes where it is mounted read-write. The check after each command
// detects a lasting change; keeping agents from writing the repository's git
// config and hooks at all is done by the runtime mounts.

// HostGitArgs returns the -c settings every host-side git invocation in a
// repository that agents can write carries, ahead of the subcommand:
//
//   - core.hooksPath=/dev/null: no hook runs (post-checkout,
//     reference-transaction, post-merge, ...). Hooks are repository content
//     here, not host configuration.
//   - core.fsmonitor=false: no file-system monitor command runs when git
//     reads the index.
//   - core.pager=cat: never starts a configured pager.
//   - protocol.ext.allow=never: the ext:: transport, which runs a command,
//     is never used, whatever a config file allows.
//   - submodule.recurse=false, fetch.recurseSubmodules=false: git never
//     works inside submodules, whose own config (.git/modules/<name>) is not
//     part of the checks here, and never fetches from submodule URLs.
//   - merge.verifySignatures=false, commit.gpgsign=false, tag.gpgsign=false:
//     no git invocation runs gpg.program to verify or make a signature.
//   - http.emptyAuth=false: git never starts Negotiate/NTLM authentication
//     with empty credentials, so a Kerberos ticket or NTLM identity of the
//     host user is not offered on an http(s) remote operation.
//   - protocol.file.allow=user: the file:// and local-path transports are
//     allowed for a top-level operation the user drives directly (git treats
//     those as GIT_PROTOCOL_FROM_USER=1), which includes a hub clone URL that is
//     a local path, but are blocked for git's own indirect uses such as
//     submodule fetches. It is not restricted to command-line URLs: a top-level
//     fetch of a configured file:// remote is still allowed.
func HostGitArgs() []string {
	return []string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.fsmonitor=false",
		"-c", "core.pager=cat",
		"-c", "protocol.ext.allow=never",
		"-c", "protocol.file.allow=user",
		"-c", "submodule.recurse=false",
		"-c", "fetch.recurseSubmodules=false",
		"-c", "merge.verifySignatures=false",
		"-c", "commit.gpgsign=false",
		"-c", "tag.gpgsign=false",
		"-c", "http.emptyAuth=false",
	}
}

// hostGitNetworkArgs are added to HostGitArgs for a remote operation: a
// transport allow-list that denies every protocol except the ones a hub
// fetch legitimately uses, so no repository or environment setting can
// re-enable, say, the ext or a custom helper transport. file is not listed
// here; HostGitArgs' protocol.file.allow=user already permits a local-path
// clone URL given on the command line while refusing a config-sourced one.
var hostGitNetworkArgs = []string{
	"-c", "protocol.allow=never",
	"-c", "protocol.http.allow=always",
	"-c", "protocol.https.allow=always",
	"-c", "protocol.ssh.allow=always",
	"-c", "protocol.git.allow=always",
}

// hostGitEnvKept are the GIT_* variables HostGitEnv keeps. They choose the
// host user's own config files and the transport and authentication the
// host operator set up; none of them chooses a repository or adds
// repository config.
var hostGitEnvKept = map[string]bool{
	"GIT_CONFIG_GLOBAL":   true,
	"GIT_CONFIG_SYSTEM":   true,
	"GIT_CONFIG_NOSYSTEM": true,
	"GIT_SSH":             true,
	"GIT_SSH_COMMAND":     true,
	"GIT_SSH_VARIANT":     true,
	"GIT_ASKPASS":         true,
	"GIT_TERMINAL_PROMPT": true,
	"GIT_SSL_CAINFO":      true,
	"GIT_SSL_CAPATH":      true,
	"GIT_ALLOW_PROTOCOL":  true,
	"GIT_HTTP_USER_AGENT": true,
	// Only stops repository discovery from walking above the listed
	// directories.
	"GIT_CEILING_DIRECTORIES": true,
	// Makes git treat every repository as owned by someone else (stricter
	// safe.directory checks); used by tests.
	"GIT_TEST_ASSUME_DIFFERENT_OWNER": true,
}

// hostGitEnvDropped are the non-GIT_* variables HostGitEnv drops: host
// authentication sources (the ssh agent and askpass program, a netrc path,
// the GSS proxy switch and the Kerberos credential cache and client keytab)
// that no host-side git call relies on, and the marker of HostGitRemoteEnv's
// layer. Remote commands also get HostGitRemoteEnv, which points HOME and the
// Kerberos variables at nothing: dropping KRB5CCNAME alone would fall back to
// the default credential cache, and libcurl reads $HOME/.netrc, not NETRC.
var hostGitEnvDropped = map[string]bool{
	"SSH_AUTH_SOCK":       true,
	"SSH_ASKPASS":         true,
	"NETRC":               true,
	"GSS_USE_PROXY":       true,
	"KRB5CCNAME":          true,
	"KRB5_CLIENT_KTNAME":  true,
	hostGitRemoteLayerEnv: true,
}

// HostGitEnv returns env without GIT_* variables other than hostGitEnvKept:
// no inherited GIT_DIR, GIT_WORK_TREE, GIT_COMMON_DIR, GIT_INDEX_FILE,
// GIT_CONFIG_COUNT/KEY/VALUE, GIT_CONFIG_PARAMETERS, GIT_EXEC_PATH, editor or
// pager variables, and no TLS client certificate (GIT_SSL_CERT, GIT_SSL_KEY,
// GIT_SSL_CERT_PASSWORD_PROTECTED) or GIT_SSL_NO_VERIFY. It also drops the
// host authentication variables in hostGitEnvDropped. Callers append the
// GIT_* variables they set themselves.
//
// It also drops any inherited LC_ALL entry and appends LC_ALL=C, so git
// reports in the C locale whatever the user's locale: callers match git's
// message text (for example "not a git repository" or "is not a working
// tree"). On Windows, where environment keys are case-insensitive, an entry
// spelled another way (such as Lc_All) can remain, but the appended LC_ALL=C
// overrides it: os/exec keeps the last of duplicate entries, matching keys
// case-insensitively there. Inherited LANG, LANGUAGE, LC_MESSAGES and other
// LC_* entries are left in place: LC_ALL overrides LANG and every LC_*
// category, and under the C locale gettext ignores LANGUAGE.
func HostGitEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") && !hostGitEnvKept[k] {
			continue
		}
		if k == "LC_ALL" || hostGitEnvDropped[k] {
			continue
		}
		// Drop any inherited scoped-credential variable so it never reaches a host
		// git call that did not set it. ScopedCredentialHelperEnv appends it back
		// after this scrub for the one command that needs it.
		if k == scopedGitCredentialEnv {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "LC_ALL=C")
}

// HostGitCeiling selects whether git may discover a repository above the
// command's directory. HostGitCommand refuses any value other than CeilingOn
// and CeilingOff before running anything.
type HostGitCeiling int

const (
	// CeilingOn, the default, stops repository discovery at the command's
	// directory when that directory has no .git entry: git runs with
	// GIT_CEILING_DIRECTORIES set to its parent, so it never finds, or reads
	// the config of, a repository above it.
	CeilingOn HostGitCeiling = iota
	// CeilingOff lets git discover a repository above the command's
	// directory, which the policy check does not read. Every use needs an
	// entry, with its reason, in TestHostGitGoesThroughOneDoor's allowlist.
	CeilingOff
)

// HostGitOptions configures HostGitCommand and RunHostGit.
type HostGitOptions struct {
	// Config holds extra key=value settings passed as -c after HostGitArgs,
	// for example "safe.directory=<path>".
	Config []string
	// Env is the command environment; nil means HostGitEnv(os.Environ()).
	// A caller that sets it starts from HostGitEnv itself.
	Env []string
	// Network marks a command that fetches from or pushes to a remote. It
	// has no effect on the policy check (deny-by-default applies either way).
	// It widens the before/after snapshot to every repository key, adds the
	// transport allow-list, and selects the remote authentication layer:
	// the command runs with HostGitRemoteEnv for Remote. A network command
	// without Remote is refused.
	Network bool
	// Remote is the remote a Network command talks to and the project
	// credential offered to it (NewHostGitRemoteWithProvider or
	// NewHostGitRemoteSSH). It is required with Network and refused without it.
	Remote *HostGitRemote
	// Policy selects the deny-by-default allow-list the repository config is
	// checked against before the command runs. The zero value,
	// RepoPolicyManaged, is the strict list for a Scion-managed repository;
	// RepoPolicyLinked is the wider list for the user's own checkout.
	Policy RepoConfigPolicy
	// AllowedWorktreePath, when set, is the one path a repository-scope
	// core.worktree may equal without the command being refused.
	AllowedWorktreePath string
	// SkipLFSSmudge sets GIT_LFS_SKIP_SMUDGE=1 for the command, so a
	// host-side checkout writes git-lfs pointer files instead of resolving
	// them through the git-lfs smudge filter (which would read a tracked
	// .lfsconfig for its endpoint). Used for managed-repository checkouts;
	// agents fetch LFS objects in-container.
	SkipLFSSmudge bool
	// LFSURL, when set, pins lfs.url on the command line (which outranks a
	// tracked .lfsconfig), so a host-side checkout that does resolve LFS uses
	// a trusted endpoint. Used for linked checkouts.
	LFSURL string
	// Audience is who reads the command's errors. AudienceRemote (broker and
	// Hub callers) gives a refusal that names no host path.
	Audience Audience
	// Ceiling bounds repository discovery when dir has no .git entry and the
	// environment pins no GIT_DIR. The zero value, CeilingOn, keeps git from
	// discovering a repository above dir.
	Ceiling HostGitCeiling
}

// ErrRepoConfigChanged is returned (wrapped) when the repository config a
// host-side git command depended on changed while the command ran.
var ErrRepoConfigChanged = errors.New("the repository's git config changed while host-side git ran")

// filterDriverVars are the per-driver variables git reads for a filter
// driver (gitattributes(5)).
var filterDriverVars = []string{"clean", "smudge", "process", "required"}

// repoConfigScope reports whether a git config scope is part of the
// repository (and so writable by whoever can write the repository's .git):
// "local" is .git/config, "worktree" a worktree's config.worktree. Entries
// from included files carry the scope of the including file.
func repoConfigScope(scope string) bool {
	return scope == "local" || scope == "worktree"
}

type gitConfigEntry struct {
	scope string
	key   string
	value string
	// hasValue is false for a valueless boolean entry ("key" with no "\n"),
	// which git treats as true. It distinguishes that from an explicit empty
	// value ("key\n").
	hasValue bool
}

// parseGitConfigList parses `git config --show-scope -z --list` output:
// records "<scope>\0<key>\n<value>\0", or "<scope>\0<key>\0" for a valueless
// boolean key.
func parseGitConfigList(out []byte) []gitConfigEntry {
	fields := bytes.Split(out, []byte{0})
	var entries []gitConfigEntry
	for i := 0; i+1 < len(fields); i += 2 {
		scope := string(fields[i])
		kv := string(fields[i+1])
		key, value, hasValue := strings.Cut(kv, "\n")
		entries = append(entries, gitConfigEntry{scope: scope, key: key, value: value, hasValue: hasValue})
	}
	return entries
}

// splitConfigKey splits a config key into section, subsection and
// variable: "filter.My.Driver.smudge" is ("filter", "My.Driver", "smudge").
// The subsection is empty for a two-part key.
func splitConfigKey(key string) (section, subsection, variable string) {
	first := strings.Index(key, ".")
	last := strings.LastIndex(key, ".")
	if first < 0 {
		return key, "", ""
	}
	if first == last {
		return key[:first], "", key[last+1:]
	}
	return key[:first], key[first+1 : last], key[last+1:]
}

// readFilterPins lists the config git sees in dir (with the leading args
// lead) and returns, for every filter driver variable (clean, smudge,
// process, required) the repository config sets, a -c setting that re-sets
// it to its global/system value, or, when there is none, to the empty value
// (no command; an empty process disables the whole driver) and required to
// false. Variables the repository does not set keep their global/system
// value. This is defence in depth; the deny-by-default policy
// (checkRepoConfigPolicy) is the primary control and already refuses any
// non-standard filter driver.
func readFilterPins(ctx context.Context, dir string, lead []string, env []string) ([]string, error) {
	ctx, cancel := withHostGitCheckTimeout(ctx)
	defer cancel()
	listArgs := append(append([]string{}, lead...), "config", "--show-scope", "-z", "--list")
	cmd := exec.CommandContext(ctx, "git", listArgs...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = hostGitCheckWaitDelay
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			err = fmt.Errorf("%w: %w", ctxErr, err)
		}
		return nil, fmt.Errorf("read git config in %s: %w: %s", dir, err, strings.TrimSpace(stderr.String()))
	}

	repoDrivers := map[string]map[string]bool{}
	trusted := map[string]string{}
	for _, e := range parseGitConfigList(out) {
		section, subsection, variable := splitConfigKey(e.key)
		isFilter := strings.EqualFold(section, "filter") && subsection != ""
		if repoConfigScope(e.scope) {
			if isFilter {
				v := strings.ToLower(variable)
				if slices.Contains(filterDriverVars, v) {
					if repoDrivers[subsection] == nil {
						repoDrivers[subsection] = map[string]bool{}
					}
					repoDrivers[subsection][v] = true
				}
			}
			continue
		}
		if (e.scope == "system" || e.scope == "global") && isFilter {
			// Later entries win, as in git: system is listed before global.
			trusted[subsection+"."+strings.ToLower(variable)] = e.value
		}
	}

	names := make([]string, 0, len(repoDrivers))
	for name := range repoDrivers {
		names = append(names, name)
	}
	sort.Strings(names)
	var pins []string
	for _, name := range names {
		for _, v := range filterDriverVars {
			if !repoDrivers[name][v] {
				continue
			}
			value, ok := trusted[name+"."+v]
			if !ok && v == "required" {
				value = "false"
			}
			pins = append(pins, "-c", "filter."+name+"."+v+"="+value)
		}
	}
	return pins, nil
}

// HostGitCmd is a host-side git command built by HostGitCommand. Run,
// Output and CombinedOutput run it, release any ephemeral credential material
// (such as an SSH private key temp directory), and then read the repository
// config again: if the entries it was built from (repository filter drivers,
// and for a remote operation every repository key) changed, they return an
// error wrapping ErrRepoConfigChanged, after logging it, whatever the
// command's own result.
//
// Callers must execute the command through Run, Output, or CombinedOutput (and
// defer Close when the command may not be run); calling the embedded
// exec.Cmd's Start/Wait directly bypasses both config verification and
// ephemeral credential cleanup.
type HostGitCmd struct {
	*exec.Cmd
	verify  func() error
	cleanup func()
}

// Close releases any ephemeral credential material created for the command
// (such as an SSH private key temp directory). It is safe to call more than
// once, and Run/Output/CombinedOutput also call it automatically.
func (c *HostGitCmd) Close() {
	if c == nil || c.cleanup == nil {
		return
	}
	fn := c.cleanup
	c.cleanup = nil
	fn()
}

// Run runs the command, then checks the repository config.
func (c *HostGitCmd) Run() error {
	return c.after(c.Cmd.Run())
}

// Output runs the command and returns its standard output, then checks the
// repository config.
func (c *HostGitCmd) Output() ([]byte, error) {
	out, err := c.Cmd.Output()
	return out, c.after(err)
}

// CombinedOutput runs the command and returns its combined output, then
// checks the repository config.
func (c *HostGitCmd) CombinedOutput() ([]byte, error) {
	out, err := c.Cmd.CombinedOutput()
	return out, c.after(err)
}

func (c *HostGitCmd) after(runErr error) error {
	defer c.Close()
	if c.verify == nil {
		return runErr
	}
	if err := c.verify(); err != nil {
		slog.Error("host-side git: repository config changed while the command ran",
			"dir", c.Dir, "git_args", c.Args, "error", err)
		if runErr != nil {
			return fmt.Errorf("%w (command error: %v)", err, runErr)
		}
		return err
	}
	return runErr
}

// HostGitCommand builds a git command run in dir (cmd.Dir) with HostGitArgs,
// opts.Config and the repository filter-driver pins ahead of args. Use it for
// host-side commands that write the work tree (worktree add, checkout,
// switch, merge), refresh the index (status) or talk to a remote
// (opts.Network).
//
// Before building the command it reads the repository config files as data
// (never through git) and refuses, returning a *RepoConfigRefusedError
// without running anything, when the config holds an include directive or a
// key outside opts.Policy's allow-list (checkRepoConfigPolicy). It then reads
// the config once through git to compute the filter pins and snapshots the
// sensitive keys; running the returned command re-checks the policy and the
// sensitive keys afterwards (HostGitCmd, verifyConfigStable). The policy read
// is the primary control; the pins and HostGitArgs are defence in depth.
//
// Discovery mode: when dir has no .git entry and env pins no GIT_DIR, there
// is no repository at dir for the policy to read, and git would look for one
// in dir's ancestors. This mode runs only the subcommands in
// hostGitDiscoverySubcommands (rev-parse, ls-remote), in the resolved
// directory, which is checked again for a .git or HEAD entry just before the
// command is built. With opts.Ceiling at its default (CeilingOn) git runs
// with GIT_CEILING_DIRECTORIES set to dir's parent (symlinks resolved), so it
// finds no repository above dir. A parent whose resolved path contains the
// path-list separator (':' or, on Windows, ';') cannot be expressed as a
// ceiling, so the command is refused. With CeilingOff git may discover a
// repository above dir, whose config is not checked here. In either ceiling
// mode, a directory that cannot be resolved is refused. A dir that git
// would itself treat as a git directory (it holds a HEAD entry) is refused.
// A .git or HEAD created in the resolved directory while the command runs is
// seen only after it has run, and fails the command (ErrRepoConfigChanged),
// as does dir resolving elsewhere after the run.
//
// In every mode the caller's first argument must be the subcommand: no
// arguments, an empty first argument, or a first argument that starts with
// an option is refused before anything runs (errHostGitArgsOption). The
// directory, repository and config come only from dir, opts.Env and
// opts.Config, never from a global option such as -C, --git-dir, --work-tree
// or -c. Options after the subcommand are the caller's.
//
// For opts.Audience AudienceRemote, the errors of discovery mode carry no
// host path; the argument and subcommand refusals carry none for either
// audience.
func HostGitCommand(ctx context.Context, dir string, opts HostGitOptions, args ...string) (*HostGitCmd, error) {
	if dir == "" {
		return nil, fmt.Errorf("HostGitCommand: dir is required")
	}
	// args is exactly the slice appended after HostGitArgs (and the pins)
	// below, so its first element is what git reads first after them.
	if len(args) == 0 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		return nil, errHostGitArgsOption
	}
	switch opts.Ceiling {
	case CeilingOn, CeilingOff:
	default:
		return nil, errHostGitCeilingInvalid
	}
	switch {
	case opts.Network && opts.Remote == nil:
		return nil, errHostGitRemoteRequired
	case !opts.Network && opts.Remote != nil:
		return nil, errHostGitRemoteWithoutNetwork
	}
	if args[0] == "ls-remote" && (!opts.Network || opts.Ceiling != CeilingOn) {
		return nil, errHostGitLsRemoteGuard
	}
	env := opts.Env
	if env == nil {
		env = HostGitEnv(os.Environ())
	}
	if opts.SkipLFSSmudge {
		env = append(env, "GIT_LFS_SKIP_SMUDGE=1")
	}
	var sshCleanup func()
	cmdBuilt := false
	defer func() {
		if !cmdBuilt && sshCleanup != nil {
			sshCleanup()
		}
	}()
	if opts.Network {
		if opts.Remote.ssh != nil {
			var err error
			env, sshCleanup, err = HostGitRemoteEnvSSH(env, opts.Remote.url, opts.Remote.ssh)
			if err != nil {
				return nil, err
			}
		} else {
			env = HostGitRemoteEnvForProvider(env, opts.Remote.url, opts.Remote.token, opts.Remote.provider)
		}
	}
	discover, err := hostGitDiscovers(dir, env, opts.Audience)
	if err != nil {
		return nil, err
	}
	allowOpts := repoConfigAllowOptions{worktreePath: opts.AllowedWorktreePath, audience: opts.Audience}
	// runDir is where git runs: dir, or in discovery mode the resolved
	// directory, so a link swapped after resolution cannot move the command.
	runDir := dir
	var verify func() error
	if discover {
		if !hostGitDiscoverySubcommands[args[0]] {
			return nil, errHostGitDiscoverySubcommand
		}
		resolved, err := hostGitResolveDir(dir, opts.Audience)
		if err != nil {
			return nil, err
		}
		hostGitAfterResolve(resolved)
		// Detection, the ceiling and cmd.Dir must agree on one directory:
		// check the resolved one again, so a directory swapped in after the
		// first check (one holding a .git) is refused before git runs there.
		stillNone, err := hostGitDiscovers(resolved, env, opts.Audience)
		if err != nil {
			return nil, err
		}
		if !stillNone {
			return nil, fmt.Errorf("%w: a repository appeared in the command's directory before it ran", ErrRepoConfigChanged)
		}
		runDir = resolved
		switch opts.Ceiling {
		case CeilingOn:
			ceiling := filepath.Dir(resolved)
			if strings.ContainsRune(ceiling, filepath.ListSeparator) {
				return nil, errHostGitCeilingSeparator
			}
			env = setEnvValue(env, "GIT_CEILING_DIRECTORIES", ceiling)
		case CeilingOff:
			// No bound: git may discover a repository above dir.
		}
		verify = func() error {
			// dir must still resolve to where git ran.
			again, err := hostGitResolveDir(dir, opts.Audience)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrRepoConfigChanged, err)
			}
			if again != resolved {
				return fmt.Errorf("%w: the command's directory resolved elsewhere after it ran", ErrRepoConfigChanged)
			}
			hostGitBeforeVerifyDiscover(resolved)
			// Nothing was read before the command; the resolved directory,
			// where git ran, must still hold no repository afterwards. The
			// check uses the resolved path, as the before-run check does,
			// because dir may be repointed after the comparison above.
			stillNone, err := hostGitDiscovers(resolved, env, opts.Audience)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrRepoConfigChanged, err)
			}
			if !stillNone {
				return fmt.Errorf("%w: a repository appeared in the command's directory while it ran", ErrRepoConfigChanged)
			}
			return nil
		}
	} else {
		if err := checkRepoConfigPolicy(ctx, dir, env, opts.Policy, allowOpts); err != nil {
			return nil, err
		}
		// Snapshot the sensitive keys before the command, to detect any change
		// to them while it runs (verifyConfigStable).
		before, err := repoConfigSnapshot(dir, env)
		if err != nil {
			return nil, err
		}
		verify = func() error {
			// After the command, re-run the deny-by-default policy (allow-list
			// plus the git cross-check) on the current repository config, and
			// confirm no sensitive key changed value. The command fails
			// (ErrRepoConfigChanged) on a newly-added include or refused key, or
			// a change to a sensitive key (remote url/fetch, branch tracking,
			// submodule url/update, core.worktree, user.signingkey, gpg.format,
			// filter.lfs.*). A change confined to other allowed keys is
			// tolerated — git-lfs writes lfs.repositoryformatversion (and
			// lfs.<url>.access after auth) during its own filter-process even
			// with the smudge skipped. A fresh context, bounded by
			// hostGitVerifyTimeout: the command's own may have expired.
			vctx, cancel := context.WithTimeout(context.Background(), hostGitVerifyTimeout)
			defer cancel()
			return verifyConfigStable(vctx, dir, env, opts.Policy, allowOpts, before)
		}
	}
	lead := HostGitArgs()
	if opts.Network {
		lead = append(lead, hostGitNetworkArgs...)
	}
	if opts.LFSURL != "" {
		// Pin the LFS endpoint and its auth mode; -c outranks a tracked
		// .lfsconfig. Pinning access=basic stops a committed
		// lfs.<endpoint>.access=negotiate from making git-lfs use ambient
		// Kerberos/NTLM credentials on the broker host.
		lead = append(lead, "-c", "lfs.url="+opts.LFSURL, "-c", "lfs."+opts.LFSURL+".access=basic")
	}
	for _, kv := range opts.Config {
		lead = append(lead, "-c", kv)
	}
	pins, err := readFilterPins(ctx, runDir, lead, env)
	if err != nil {
		return nil, err
	}
	full := append(append(append([]string{}, lead...), pins...), args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = runDir
	cmd.Env = env
	cmdBuilt = true
	return &HostGitCmd{Cmd: cmd, verify: verify, cleanup: sshCleanup}, nil
}

// hostGitError is a discovery-mode error: the fixed class, and for the local
// audience the cause (which may name a path) as well. A remote error wraps
// nothing, so no *fs.PathError reaches it.
func hostGitError(audience Audience, class string, cause error) error {
	if audience == AudienceRemote || cause == nil {
		return errors.New("host-side git: " + class)
	}
	return fmt.Errorf("host-side git: %s: %w", class, cause)
}

// hostGitDiscovers reports whether git, run in dir with env, would look for
// the repository in dir's ancestors: env pins no GIT_DIR and dir has no .git
// entry. A dir holding a HEAD entry (which git may take as a git directory,
// reading its config unchecked) and any error other than a missing .git are
// refused.
func hostGitDiscovers(dir string, env []string, audience Audience) (bool, error) {
	if gitEnvValue(env, "GIT_DIR") != "" {
		return false, nil
	}
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false, hostGitError(audience, "cannot check the command's directory for a repository", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "HEAD")); !errors.Is(err, fs.ErrNotExist) {
		return false, hostGitError(audience, "the command's directory has no .git entry but may itself be a git directory; refusing", nil)
	}
	return true, nil
}

// hostGitResolveDir returns dir made absolute with symlinks resolved: where
// discovery-mode git runs, and the base of its GIT_CEILING_DIRECTORIES (the
// parent of this value lets git check the directory itself and nothing above
// it; git compares ceilings against its resolved working directory, so an
// unresolved parent would not stop it). git splits the ceiling at the
// path-list separator, so a parent containing one would become several
// unrelated ceilings: the caller refuses it, with an error that names no
// path for either audience.
func hostGitResolveDir(dir string, audience Audience) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", hostGitError(audience, "cannot resolve the command's directory", err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", hostGitError(audience, "cannot resolve the command's directory", err)
	}
	return resolved, nil
}

// hostGitDiscoverySubcommands are the git subcommands discovery mode runs:
// read-only ones that need no repository at the command's directory. Adding
// a subcommand, or a discovery-mode caller, needs security review of the
// options it passes too: for example, rev-parse
// --show-superproject-working-tree starts a child git in the parent
// directory, which CeilingOff does not bound. ls-remote with an explicit URL
// and Network:true talks only to that remote through HostGitRemoteEnv without
// touching a local repository.
var hostGitDiscoverySubcommands = map[string]bool{
	"rev-parse": true,
	"ls-remote": true,
}

// hostGitAfterResolve runs in discovery mode between resolving the command's
// directory and checking it again. It does nothing; it is a variable so a
// test can change the directory in that window.
var hostGitAfterResolve = func(resolved string) {}

// hostGitBeforeVerifyDiscover runs in discovery mode after the after-run
// check has found that the command's directory still resolves to where git
// ran, and before that directory is checked for a repository. It does
// nothing; it is a variable so a test can repoint the directory in that
// window.
var hostGitBeforeVerifyDiscover = func(resolved string) {}

// errHostGitArgsOption refuses caller arguments that are missing, start with
// an empty argument or start with an option: the first argument must be the
// git subcommand.
var errHostGitArgsOption = errors.New("host-side git: the first argument must be the git subcommand, not an option; refusing")

// errHostGitDiscoverySubcommand refuses, in discovery mode, a subcommand
// outside hostGitDiscoverySubcommands.
var errHostGitDiscoverySubcommand = errors.New("host-side git: without a repository at the command's directory only read-only subcommands run; refusing")

// errHostGitLsRemoteGuard refuses ls-remote unless Network:true (which also
// requires Remote != nil) and CeilingOn are set, so ls-remote never bypasses
// HostGitRemoteEnv or discovers an unchecked ancestor repository.
var errHostGitLsRemoteGuard = errors.New("host-side git: ls-remote requires Network:true and CeilingOn; refusing")

// errHostGitCeilingInvalid refuses a Ceiling value other than CeilingOn and
// CeilingOff.
var errHostGitCeilingInvalid = errors.New("host-side git: unknown repository discovery setting; refusing")

// errHostGitCeilingSeparator refuses a discovery bound whose path contains
// the path-list separator.
var errHostGitCeilingSeparator = errors.New("host-side git: cannot bound repository discovery: the parent directory's path contains the path-list separator; refusing")

// hostGitVerifyTimeout bounds the after-run check of the repository config,
// which runs git with a fresh context.
const hostGitVerifyTimeout = 30 * time.Second

// hostGitWaitDelay bounds how long RunHostGit waits for git's output pipes
// to close after git exits or is killed, so a descendant holding them open
// cannot keep the call running.
const hostGitWaitDelay = 5 * time.Second

// hostGitCheckTimeout bounds read-only host-git checker invocations
// (readFilterPins, crossCheckAgainstGit, seedGitlinks) when the caller passes
// a context without a deadline. Overridden in tests.
var hostGitCheckTimeout = hostGitVerifyTimeout

// hostGitCheckWaitDelay bounds how long read-only host-git checker invocations
// wait for git's output pipes to close after git exits or is killed.
// Overridden in tests.
var hostGitCheckWaitDelay = hostGitWaitDelay

// withHostGitCheckTimeout returns ctx unchanged when it already carries a
// deadline, or wraps it with hostGitCheckTimeout otherwise.
func withHostGitCheckTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, hostGitCheckTimeout)
}

// setEnvValue returns env without any key= entry, with key=value appended.
func setEnvValue(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k == key {
			continue
		}
		out = append(out, kv)
	}
	return append(out, key+"="+value)
}

// HostGitResult is the outcome of RunHostGit.
type HostGitResult struct {
	// ExitCode is git's exit status, or -1 when git did not run or did not
	// exit normally (refused, failed to start, killed by a signal or by ctx).
	ExitCode int
	// Stdout and Stderr are git's output, unmodified.
	Stdout []byte
	Stderr []byte
	// Err is a refusal before the run, a start or wait failure, or a change
	// to the repository config during the run (wrapping
	// ErrRepoConfigChanged). A normal non-zero exit is not an error here: it is
	// in ExitCode. When git's output pipes stay open past hostGitWaitDelay
	// after git exits (a descendant holds them), a zero exit reports
	// exec.ErrWaitDelay, and a non-zero exit reports its ExitCode with Err nil;
	// either way the output may be truncated.
	Err error
}

// RunHostGit builds the command with HostGitCommand (policy check, snapshot,
// filter pins, HostGitArgs, HostGitEnv, the discovery ceiling), runs it once
// under ctx and applies the after-run check. It does not retry and does not
// interpret git's output: callers classify ExitCode, Stdout and Stderr.
func RunHostGit(ctx context.Context, dir string, opts HostGitOptions, args ...string) HostGitResult {
	cmd, err := HostGitCommand(ctx, dir, opts, args...)
	if err != nil {
		return HostGitResult{ExitCode: -1, Err: err}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = hostGitWaitDelay
	runErr := cmd.Cmd.Run()
	res := HostGitResult{ExitCode: -1}
	if ps := cmd.ProcessState; ps != nil && ps.Exited() {
		res.ExitCode = ps.ExitCode()
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			runErr = nil
		}
	}
	if ctxErr := ctx.Err(); runErr != nil && ctxErr != nil && !errors.Is(runErr, ctxErr) {
		runErr = fmt.Errorf("%w: %w", ctxErr, runErr)
	}
	res.Err = cmd.after(runErr)
	res.Stdout = stdout.Bytes()
	res.Stderr = stderr.Bytes()
	return res
}

// hostGit returns a git command with HostGitArgs ahead of args and the
// environment from HostGitEnv, for host-side commands that neither write
// the work tree nor read the index through filters (rev-parse, worktree
// list, show-ref, branch -D, config). A caller that sets cmd.Env starts
// from HostGitEnv.
func hostGit(args ...string) *exec.Cmd {
	cmd := exec.Command("git", append(HostGitArgs(), args...)...)
	cmd.Env = HostGitEnv(os.Environ())
	return cmd
}

// DeriveLFSEndpoint returns the git-lfs API endpoint for an http(s) remote
// URL, mirroring git-lfs's own default guess: <remote>.git/info/lfs (or
// <remote>/info/lfs when the URL already ends in .git). It reports ok=false
// for a non-http(s) remote (ssh/scp, where git-lfs negotiates the endpoint
// over SSH and no static URL can be pinned), so the caller can fall back to
// skipping the smudge. The point is to pin a trusted endpoint on the command
// line, outranking any endpoint a tracked .lfsconfig would supply.
func DeriveLFSEndpoint(remote string) (endpoint string, ok bool) {
	parsed, err := url.Parse(strings.TrimSpace(remote))
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return "", false
	}
	// Drop any userinfo, query and fragment: userinfo would otherwise put a
	// stored credential on the git argv (visible in host process listings),
	// and a query would end up spliced into the path.
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	if strings.HasSuffix(strings.ToLower(parsed.Path), ".git") {
		parsed.Path += "/info/lfs"
	} else {
		parsed.Path += ".git/info/lfs"
	}
	return parsed.String(), true
}

// ScopedCredentialHelperEnv returns the GIT_CONFIG_* environment that
// installs a one-shot credential helper returning the token, scoped to the
// clone URL's scheme and host only (credential.<scheme>://<host>.helper), so
// git offers the token to that host and to no other endpoint (for example an
// LFS endpoint a tracked .lfsconfig might name). provider selects the
// compile-time credential-helper constant for that provider's username
// (oauth2 for GitHub/GitLab/empty, pat for Azure DevOps, x-token-auth for
// Bitbucket). It returns ok=false when the URL has no usable http(s) host or
// when provider is non-empty and unrecognized, so the caller can decide (a
// plain host-wide helper is never used for an untrusted endpoint). base is
// appended to, so an existing GIT_CONFIG_COUNT is respected.
func ScopedCredentialHelperEnv(base []string, cloneURL, token string, provider scm.Provider) (env []string, ok bool) {
	scheme, host, ok := httpSchemeHost(cloneURL)
	if !ok {
		return base, false
	}
	helperText, ok := scopedCredentialHelperFor(provider)
	if !ok {
		return base, false
	}
	start := existingConfigCount(base)
	key := fmt.Sprintf("credential.%s://%s.helper", scheme, host)
	// The helper text is a constant that reads the credential from the environment
	// at run time (scopedGitCredentialEnv), so the credential value appears in no
	// config value and in no argv — git runs a "!" helper via `sh -c <text>`, and
	// the text is the same for every call of that provider. The value is carried
	// only in this git command's environment (below); HostGitEnv scrubs
	// scopedGitCredentialEnv from every host git call, so an inherited value never
	// reaches an unrelated command.
	//
	// First reset the generic credential helper list to empty, so no other
	// configured helper (for example a global `credential.helper = store`) runs
	// and persists the token, or offers credentials to any other host. Then add
	// the one-shot helper scoped to the clone URL's host. NOTE: the empty
	// `credential.helper` reset below is the single sanctioned use of that
	// unscoped key; the TestNoUnscopedHostGitCredentials guard exempts this file
	// for exactly this line.
	return append(base,
		scopedGitCredentialEnv+"="+token,
		"GIT_CONFIG_COUNT="+strconv.Itoa(start+2),
		fmt.Sprintf("GIT_CONFIG_KEY_%d=credential.helper", start),
		fmt.Sprintf("GIT_CONFIG_VALUE_%d=", start),
		fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", start+1, key),
		fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", start+1, helperText),
	), true
}

// NoCredentialHelperEnv returns base, for a git command that talks to
// cloneURL, with:
//   - the configured credential helper list reset to empty, so no helper of
//     the host user's (a credential store, also one scoped to a URL) is
//     asked;
//   - the configured extra HTTP headers reset to empty, twice: git picks
//     http.<url>.extraHeader settings by the most specific matching URL and
//     skips a less specific reset, so one reset is keyed on cloneURL itself,
//     which no other setting for this request can be more specific than;
//     and git applies no URL-scoped setting at all to a URL it cannot
//     normalize (for example one with a "/../" segment), so the generic
//     http.extraHeader is reset too;
//   - askpass disabled: an empty GIT_ASKPASS stops git's askpass lookup, and
//     with GIT_TERMINAL_PROMPT=0 git then fails instead of prompting.
//
// It does not change other git authentication sources, for example
// ~/.netrc, TLS client certificates (http.sslCert), Kerberos/Negotiate or
// ssh; HostGitRemoteEnv, which applies it, covers those.
func NoCredentialHelperEnv(base []string, cloneURL string) []string {
	start := existingConfigCount(base)
	return append(base,
		"GIT_ASKPASS=",
		"GIT_CONFIG_COUNT="+strconv.Itoa(start+3),
		fmt.Sprintf("GIT_CONFIG_KEY_%d=credential.helper", start),
		fmt.Sprintf("GIT_CONFIG_VALUE_%d=", start),
		fmt.Sprintf("GIT_CONFIG_KEY_%d=http.extraHeader", start+1),
		fmt.Sprintf("GIT_CONFIG_VALUE_%d=", start+1),
		fmt.Sprintf("GIT_CONFIG_KEY_%d=http.%s.extraHeader", start+2, cloneURL),
		fmt.Sprintf("GIT_CONFIG_VALUE_%d=", start+2),
	)
}

// scopedGitCredentialEnv is the environment variable the scoped credential helper
// reads at run time. It is set only in the environment of the single git command
// that needs it, and scrubbed by HostGitEnv from every host git call. Its value is
// readable through /proc/<pid>/environ only by the same uid (and root).
const scopedGitCredentialEnv = "SCION_SCOPED_GIT_CREDENTIAL"

// Compile-time git credential-helper constants, one per fixed provider
// username. Each expands scopedGitCredentialEnv at run time, so neither a
// username nor a credential value is ever formatted into a config value or
// passed on an argv.
const (
	scopedCredentialHelperOAuth2     = `!f() { echo username=oauth2; echo "password=${` + scopedGitCredentialEnv + `}"; }; f`
	scopedCredentialHelperPAT        = `!f() { echo username=pat; echo "password=${` + scopedGitCredentialEnv + `}"; }; f`
	scopedCredentialHelperXTokenAuth = `!f() { echo username=x-token-auth; echo "password=${` + scopedGitCredentialEnv + `}"; }; f`
)

// scopedCredentialHelperFor returns the compile-time credential helper command
// for provider. An empty provider defaults to oauth2 (matching existing
// behavior for non-SaaS/local test hosts where the caller already chose to
// offer a token). Any other unrecognized provider returns "", false.
func scopedCredentialHelperFor(provider scm.Provider) (string, bool) {
	switch provider {
	case "", scm.GitHub, scm.GitLab:
		return scopedCredentialHelperOAuth2, true
	case scm.AzureDevOps:
		return scopedCredentialHelperPAT, true
	case scm.Bitbucket:
		return scopedCredentialHelperXTokenAuth, true
	default:
		return "", false
	}
}

// existingConfigCount returns the GIT_CONFIG_COUNT already set in env, or 0.
func existingConfigCount(env []string) int {
	n := 0
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
				n = parsed
			}
		}
	}
	return n
}

// httpSchemeHost returns the lower-cased scheme ("http"/"https") and the host
// (with port) of an http(s) URL.
func httpSchemeHost(raw string) (scheme, host string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", false
	}
	s := strings.ToLower(u.Scheme)
	if (s != "http" && s != "https") || u.Host == "" {
		return "", "", false
	}
	return s, u.Host, true
}
