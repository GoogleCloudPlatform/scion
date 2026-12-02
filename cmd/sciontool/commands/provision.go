/*
Copyright 2026 The Scion Authors.
*/
package commands

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/fsutil"
	"github.com/spf13/cobra"
)

var (
	provisionWorkspace string
	provisionMode      string
	provisionDepth     int
	provisionUID       int
	provisionGID       int
	provisionTimeout   int
)

var provisionCmd = &cobra.Command{
	Use:   "provision",
	Short: "Provision an NFS workspace",
	Long: `Provision a shared workspace in an NFS-backed init container.

In default (clone) mode, reads SCION_CLONE_URL and SCION_CLONE_BRANCH from
the environment and invokes the shared provisioning function. When
GITHUB_TOKEN is set and SCION_GIT_TOKEN_REMOTE names the project's recorded
git remote, the clone authenticates with it only if SCION_CLONE_URL is https
and names that remote's host and owner/repo, through a host-scoped
credential helper given to the clone command only; otherwise the clone gets
no token. The token is not written to the clone URL, the workspace or the
state directory. The sentinel
file (.scion-provisioned) and the provisioning lock are kept in the
project's provisioning state directory, which the Kubernetes runtime mounts
next to the workspace and names in SCION_PROVISION_STATE_DIR, so nothing of
them is visible in the workspace. In the shared modes (shared-plain and
worktree-per-agent) that variable is required: a pod without it was built
by a runtime broker without provisioning state directory support, and
provisioning fails until the broker is upgraded. Nothing is read, written
or locked in the workspace root.

In clone-per-agent mode (SCION_WORKSPACE_MODE=clone-per-agent, with
SCION_AGENT_SLUG and SCION_AGENT_BRANCH), the mounted directory is the
agent's own directory: it prepares the empty workspace directory inside it
for the agent container's clone, records the branch, and writes the
sentinel next to the workspace. It does not clone.

In empty-per-agent mode (SCION_WORKSPACE_MODE=empty-per-agent, with
SCION_AGENT_SLUG), it does the same without a branch: it makes sure the
agent's empty workspace directory exists and writes the sentinel. Nothing
is cloned and no git is run.

URL and branch are ALWAYS read from environment variables (never from flags)
to prevent shell injection via crafted values.`,
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, args []string) error {
		// Wired locally to this one subcommand, not at the root command
		// level: a pod deleted mid-provisioning sends this init container
		// SIGTERM, and without this, cmd.Context() never observes it
		// (rootCmd.Execute() does not itself install a signal-to-context
		// handler). Cancelling the context here makes acquireFileLock's
		// wait loop return promptly instead of running out its retry budget,
		// and — since ProvisionShared's lock release is always deferred, and
		// exec.CommandContext kills the in-flight git process on
		// cancellation too — makes an in-progress holder's own defer still
		// fire and release the lock cleanly, instead of leaving it for
		// provisionLockStaleAfter to reclaim.
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()

		return runProvision(ctx)
	},
}

func init() {
	rootCmd.AddCommand(provisionCmd)

	provisionCmd.Flags().StringVar(&provisionWorkspace, "workspace", "/workspace",
		"Path to the workspace directory")
	provisionCmd.Flags().StringVar(&provisionMode, "mode", "shared-plain",
		"Workspace sharing mode (shared-plain, worktree-per-agent, clone-per-agent)")
	provisionCmd.Flags().IntVar(&provisionDepth, "depth", 1,
		"Git clone depth (0=full clone, >0=that depth; default 1=shallow)")
	provisionCmd.Flags().IntVar(&provisionUID, "uid", 1000,
		"UID for chown of provisioned files (0 means 1000)")
	provisionCmd.Flags().IntVar(&provisionGID, "gid", 1000,
		"GID for chown of provisioned files (0 means 1000)")
	provisionCmd.Flags().IntVar(&provisionTimeout, "timeout", 300,
		"Minimum time in seconds to wait for the provisioning lock (all modes except shared-plain)")
}

func runProvision(ctx context.Context) error {
	if err := validateProvisionOwner(provisionUID, provisionGID); err != nil {
		return err
	}
	cloneURL := os.Getenv("SCION_CLONE_URL")
	cloneBranch := os.Getenv("SCION_CLONE_BRANCH")
	projectID := projectkeys.ProjectIDFromEnv(os.Getenv)
	if projectID == "" {
		projectID = "unknown"
	}

	var gc *api.GitCloneConfig
	if cloneURL != "" {
		depthVal := provisionDepth
		gc = &api.GitCloneConfig{
			URL:    cloneURL,
			Branch: cloneBranch,
			Depth:  &depthVal,
		}
	}

	// The Kubernetes runtime passes the workspace mode and the agent's
	// worktree as env vars (an older sciontool ignores them and provisions
	// the shared checkout only). SCION_WORKSPACE_MODE takes precedence over
	// --mode.
	modeLabel := provisionMode
	if envMode := os.Getenv("SCION_WORKSPACE_MODE"); envMode != "" {
		modeLabel = envMode
	}
	mode := store.ResolveWorkspaceSharingMode(modeLabel)
	// The agent's worktree directory is named after the agent's slug.
	agentSlug := os.Getenv("SCION_AGENT_SLUG")
	worktree := mode == store.SharingModeWorktreePerAgent
	// Clone-per-agent: the workspace path is the agent's directory
	// (<project>/agents/<agent name>); this step prepares its workspace
	// directory and the agent container clones into it.
	// Empty-per-agent on NFS: the same agent directory, whose workspace
	// stays empty (no branch, no clone).
	agentDir := mode == store.SharingModeClonePerAgent || mode == store.SharingModeEmptyPerAgent
	if worktree || agentDir {
		if slug, err := api.ValidateAgentName(agentSlug); err != nil || slug != agentSlug {
			return fmt.Errorf("provision: %s mode needs SCION_AGENT_SLUG set to the agent's slug (got %q)", mode, agentSlug)
		}
	}
	if worktree || agentDir {
		// Files the worktree step creates as root keep group write, like
		// the directories the broker prepares.
		defer setProvisionUmask()()
	}

	// F-111 (design §9): the k8s runtime mounts each NFS-backed shared dir
	// into this init container at its own path (mirroring the main
	// container's mounts) and passes "name=mountPath" pairs here, comma-joined
	// — mkdir+chown must reach them the same as the workspace dir, since
	// they're separate volume mounts the workspace's own chown doesn't reach.
	// Keyed explicitly by the shared dir's own name (the producer side,
	// pkg/runtime/k8s_runtime.go's nfsSharedDirMount, carries it alongside
	// the mount for exactly this reason), not derived from the path here —
	// two shared dirs could produce the same path basename through different
	// target shapes (InWorkspace vs not), so reconstructing the key from the
	// path on this side would risk a silent collision.
	sharedDirs := make(map[string]provision.ResolvedSharedDir)
	if raw := os.Getenv("SCION_SHARED_DIR_PATHS"); raw != "" {
		for i, pair := range strings.Split(raw, ",") {
			if pair == "" {
				continue
			}
			name, path, ok := strings.Cut(pair, "=")
			if !ok || name == "" || path == "" {
				log.Info("SCION_SHARED_DIR_PATHS: skipping malformed entry %q (want name=path)", pair)
				continue
			}
			key := name
			if _, dup := sharedDirs[key]; dup {
				key = fmt.Sprintf("%s-%d", name, i)
			}
			sharedDirs[key] = provision.ResolvedSharedDir{HostPath: path}
		}
	}

	// Shared-plain and worktree-per-agent: keep the sentinel and the lock
	// in the provisioning state directory the pod mounts; a pod without
	// one fails (requireProvisionStateDir). The agent-directory modes keep
	// them in the mounted agent directory, outside the workspace already.
	sentinelDir := provisionWorkspace
	if !agentDir {
		stateDir, err := requireProvisionStateDir(os.Getenv, provisionWorkspace)
		if err != nil {
			return err
		}
		// Without the broker's preparation (no setgid and group write),
		// the node created the directory as root: give it to the
		// workspace owner, the same condition under which the workspace
		// chown stays strict. 0 means the default 1000, as for the
		// workspace.
		uid, gid := provision.DefaultOwnerID(provisionUID), provision.DefaultOwnerID(provisionGID)
		if err := prepareStateDir(stateDir, uid, gid, provisionRequireChownSuccess(os.Getenv)); err != nil {
			return fmt.Errorf("provision: %w", err)
		}
		sentinelDir = stateDir
	}

	cloneSSHIdent, cloneSSHRemote := provisionCloneSSH(gc, os.Getenv(stagedsecrets.GitSSHDirEnv))
	cloneToken := provisionCloneToken(gc, os.Getenv(provision.GitTokenEnv), os.Getenv(api.EnvGitTokenRemote))
	if cloneSSHIdent != nil {
		// D11: transport follows URL scheme; never offer an HTTPS token on an SSH clone.
		cloneToken = ""
	}

	in := provision.ProvisionInput{
		Ctx: ctx,
		Resolved: provision.ResolvedWorkspace{
			HostPath:   provisionWorkspace,
			SharedDirs: sharedDirs,
		},
		ProjectID: projectID,
		Mode:      mode,
		GitClone:  gc,
		// The Kubernetes runtime gives the cloning init container the
		// project's git token from the agent's Secret (secretKeyRef) when
		// one is configured, and the project's recorded remote in
		// api.EnvGitTokenRemote. The token is offered only to a clone of
		// that remote (provisionCloneToken); provision.ProvisionShared then
		// gives it to the clone command alone, through a host-scoped
		// credential helper.
		CloneToken:       cloneToken,
		CloneTokenRemote: os.Getenv(api.EnvGitTokenRemote),
		// When the Kubernetes runtime mounted the dedicated git-ssh Secret
		// volume (SCION_GIT_SSH_DIR), authenticate SSH clones only when
		// provision.CloneSSHKeyBound(remote, gc.URL) holds; otherwise clone
		// anonymously as before.
		CloneSSHIdentity: cloneSSHIdent,
		CloneSSHRemote:   cloneSSHRemote,
		// The clone URL is project-supplied: https, ssh and git transports
		// only, as on the other provisioning paths.
		HostGitHardened: true,
		NFSUID:          provisionUID,
		NFSGID:          provisionGID,
		SentinelDir:     sentinelDir,
		// F-111: this command's entire purpose is the chown. A silent
		// failure here would reproduce the "workspace stuck root:root" bug
		// invisibly — the sentinel would still get written, and every future
		// pod for this project would see it and skip provisioning forever.
		// Failing the init container (non-zero exit, pod doesn't start) is
		// the correct, loud failure mode. The one exception is a workspace
		// the broker prepared before the pod existed, by creating it or
		// finding it with setgid and group write (see
		// provision.ChownBestEffortEnv): agents reach it through its group,
		// so a chown the export does not allow is logged and the sentinel is
		// still written.
		RequireChownSuccess: provisionRequireChownSuccess(os.Getenv),
	}
	if !agentDir {
		for key, value := range provisionSafeDirectoryEnv(os.Getenv, provisionWorkspace) {
			if err := os.Setenv(key, value); err != nil {
				return fmt.Errorf("provision: set %s: %w", key, err)
			}
		}
		// util.HostGitEnv (used by provision.SafeGitCommand) scrubs
		// GIT_CONFIG_COUNT/KEY/VALUE but preserves GIT_CONFIG_GLOBAL, so also
		// point GIT_CONFIG_GLOBAL at a temporary config containing only the
		// scoped safe.directory entries for the duration of this run.
		if cfgPath, err := writeProvisionSafeDirectoryConfig(provisionWorkspace); err != nil {
			return fmt.Errorf("provision: write safe.directory gitconfig: %w", err)
		} else if cfgPath != "" {
			defer func() { _ = os.Remove(cfgPath) }()
			if err := os.Setenv("GIT_CONFIG_GLOBAL", cfgPath); err != nil {
				return fmt.Errorf("provision: set GIT_CONFIG_GLOBAL: %w", err)
			}
		}
	}
	if worktree {
		setWorktreeInput(&in, agentSlug, os.Getenv("SCION_AGENT_BRANCH"), provisionTimeout)
	}
	if agentDir {
		branch := os.Getenv("SCION_AGENT_BRANCH")
		if mode == store.SharingModeEmptyPerAgent {
			branch = ""
		}
		setAgentDirInput(&in, agentSlug, branch, provisionTimeout)
	}
	if !in.RequireChownSuccess {
		log.Info("Best-effort chown requested (workspace directory prepared by the broker); a failed chown is logged and provisioning continues")
	}

	log.Info("Provisioning workspace at %s (mode=%s, project=%s, shared_dirs=%d)",
		provisionWorkspace, mode, projectID, len(sharedDirs))
	if in.CloneSSHIdentity != nil {
		log.Info("Cloning with the project's SSH git key")
	} else if in.CloneToken != "" {
		log.Info("Cloning with the project's git credential (%s)", provision.GitTokenEnv)
	} else if gc != nil && os.Getenv(provision.GitTokenEnv) != "" {
		log.Info("The clone URL does not name the project's recorded git remote (%s); cloning without the project's git credential", api.EnvGitTokenRemote)
	}
	if worktree {
		log.Info("Adding the worktree for agent %s at %s", agentSlug, provision.WorktreePath(provisionWorkspace, agentSlug))
	}
	if agentDir {
		log.Info("Preparing the workspace of agent %s at %s", agentSlug, filepath.Join(provisionWorkspace, provision.AgentWorkspaceDir))
		if err := provision.ProvisionAgentDir(in); err != nil {
			return fmt.Errorf("provision failed: %w", err)
		}
		log.Info("Agent workspace prepared")
		return nil
	}
	if err := provisionShared(in); err != nil {
		return fmt.Errorf("provision failed: %w", err)
	}
	log.Info("Workspace provisioned successfully")
	return nil
}

// setAgentDirInput fills in the clone-per-agent part of in: the agent's
// slug and branch, and a lock wait of at least the --timeout value. The
// clone itself is left to the agent container: ProvisionAgentDir does not
// use clone settings.
func setAgentDirInput(in *provision.ProvisionInput, agentSlug, branch string, timeoutSeconds int) {
	in.AgentID = agentSlug
	in.AgentName = branch
	in.LockWait = time.Duration(timeoutSeconds) * time.Second
}

// setWorktreeInput fills in the worktree-per-agent part of in. The branch
// is used as the broker passes it, as for worktrees on the local runtimes,
// and ProvisionShared checks that it is a valid branch name. In this mode
// every pod of the project takes the provisioning file lock, so the lock
// wait is at least the --timeout value.
func setWorktreeInput(in *provision.ProvisionInput, agentSlug, branch string, timeoutSeconds int) {
	in.AgentID = agentSlug
	in.AgentName = branch
	in.MountedWorktree = true
	in.LockWait = time.Duration(timeoutSeconds) * time.Second
}

// provisionSafeDirectoryEnv returns the environment entries that trust the
// project-storage workspace root and its subtree (<workspace> and
// <workspace>/*) as git safe.directory entries for the git commands this
// process runs. The init container runs as root while the workspace and its
// worktrees may belong to another user (for example, an NFS project store
// written by a broker with a different UID), and git refuses to operate in a
// repository owned by another user unless it is listed. The trust is scoped
// to the workspace root and never uses "*". The entries are appended to any
// GIT_CONFIG_* entries already in the environment.
func provisionSafeDirectoryEnv(getenv func(string) string, workspace string) map[string]string {
	paths := scopedSafeDirectoryEntries(workspace)
	if len(paths) == 0 {
		return nil
	}
	base := 0
	if raw := getenv("GIT_CONFIG_COUNT"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			base = n
		}
	}
	env := map[string]string{"GIT_CONFIG_COUNT": strconv.Itoa(base + len(paths))}
	for i, p := range paths {
		env[fmt.Sprintf("GIT_CONFIG_KEY_%d", base+i)] = "safe.directory"
		env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", base+i)] = p
	}
	return env
}

// writeProvisionSafeDirectoryConfig writes a temporary gitconfig file holding
// only the scoped safe.directory entries for workspace (<workspace> and
// <workspace>/*). Callers set GIT_CONFIG_GLOBAL to the returned path (which
// util.HostGitEnv preserves) and remove the file on return.
func writeProvisionSafeDirectoryConfig(workspace string) (string, error) {
	paths := scopedSafeDirectoryEntries(workspace)
	if len(paths) == 0 {
		return "", nil
	}
	f, err := os.CreateTemp("", "scion-provision-gitconfig-*")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("[safe]\n")
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	for _, p := range paths {
		fmt.Fprintf(&b, "\tdirectory = \"%s\"\n", esc.Replace(p))
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// provisionCloneToken returns the git token to offer to the clone gc, or ""
// for none: token only when there is a clone and gc.URL names the project's
// recorded remote tokenRemote (provision.CloneTokenAllowed: https, same host
// and owner/repo). An empty tokenRemote yields "" (fail closed), so a clone
// URL taken from a label never gets the token on its own.
func provisionCloneToken(gc *api.GitCloneConfig, token, tokenRemote string) string {
	if gc == nil || token == "" || !provision.CloneTokenAllowed(tokenRemote, gc.URL) {
		return ""
	}
	return token
}

// provisionShared is provision.ProvisionShared; a variable so tests can
// observe the input it is given.
var provisionShared = provision.ProvisionShared

// prepareStateDir is provision.PrepareStateDir; a variable so tests can
// observe the owner it is given.
var prepareStateDir = provision.PrepareStateDir

// provisionRequireChownSuccess keeps a chown failure fatal unless the
// Kubernetes runtime marked the workspace directory as prepared by the
// broker, created or found with setgid and group write
// (provision.ChownBestEffortEnv set to exactly "1").
func provisionRequireChownSuccess(getenv func(string) string) bool {
	return !provision.ChownBestEffortRequested(getenv)
}

// provisionStateDirEnv names the provisioning state directory the
// Kubernetes runtime mounts into the init container (shared-plain and
// worktree-per-agent modes), required in those modes. An environment
// variable rather than a flag.
const provisionStateDirEnv = "SCION_PROVISION_STATE_DIR"

// errNoProvisionStateDir is the shared-mode failure of a pod without a
// provisioning state directory mount.
var errNoProvisionStateDir = fmt.Errorf("provision: this pod has no provisioning state directory (%s is not set); "+
	"the runtime broker must be upgraded", provisionStateDirEnv)

// requireProvisionStateDir is provisionStateDir for the shared modes: an
// unset SCION_PROVISION_STATE_DIR is errNoProvisionStateDir, before
// anything is created, so nothing is written to the workspace root.
func requireProvisionStateDir(getenv func(string) string, workspace string) (string, error) {
	dir, err := provisionStateDir(getenv, workspace)
	if err != nil {
		return "", err
	}
	if dir == "" {
		return "", errNoProvisionStateDir
	}
	return dir, nil
}

// provisionStateDir returns the provisioning state directory from
// SCION_PROVISION_STATE_DIR, or "" when it is unset. It must be a clean
// absolute path other than /, and neither inside the workspace nor
// containing it.
func provisionStateDir(getenv func(string) string, workspace string) (string, error) {
	dir := getenv(provisionStateDirEnv)
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return "", fmt.Errorf("provision: %s=%q must be a clean absolute path other than /", provisionStateDirEnv, dir)
	}
	ws := filepath.Clean(workspace)
	if within(dir, ws) || within(ws, dir) {
		return "", fmt.Errorf("provision: %s=%q must be outside the workspace %s", provisionStateDirEnv, dir, ws)
	}
	return dir, nil
}

// within reports whether path is dir or below it (both clean).
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// validateProvisionOwner checks the --uid and --gid values before anything
// is created or chowned. 0 is accepted and keeps meaning "use the default
// 1000" (see provision.ProvisionInput.NFSUID).
func validateProvisionOwner(uid, gid int) error {
	if err := fsutil.ValidateOwnerID("--uid", uid); err != nil {
		return fmt.Errorf("provision: %w", err)
	}
	if err := fsutil.ValidateOwnerID("--gid", gid); err != nil {
		return fmt.Errorf("provision: %w", err)
	}
	return nil
}

// provisionCloneSSH returns the staged project SSH git identity and bound
// remote for an in-container initial clone when gc.URL is bound to the staged
// remote (provision.CloneSSHKeyBound). Otherwise it returns (nil, "") so the
// clone proceeds anonymously as before.
func provisionCloneSSH(gc *api.GitCloneConfig, sshDir string) (*util.SSHIdentity, string) {
	if gc == nil || gc.URL == "" || sshDir == "" {
		return nil, ""
	}
	idPath, khPath, sshRemote, ok := stagedGitSSHPaths(sshDir)
	if !ok {
		return nil, ""
	}
	if sshRemote == "" || !provision.CloneSSHKeyBound(sshRemote, gc.URL) {
		log.Info("The clone URL does not name the project's recorded SSH git remote; cloning without the project's SSH git key")
		return nil, ""
	}
	keyBytes, err := os.ReadFile(idPath)
	if err != nil || len(strings.TrimSpace(string(keyBytes))) == 0 {
		return nil, ""
	}
	khBytes, err := os.ReadFile(khPath)
	if err != nil || len(strings.TrimSpace(string(khBytes))) == 0 {
		return nil, ""
	}
	return &util.SSHIdentity{
		PrivateKey:  keyBytes,
		KnownHosts:  khBytes,
		StrictTmpfs: true,
	}, sshRemote
}
