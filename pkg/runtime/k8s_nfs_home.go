package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// NFS-home pods.
//
// An NFS-home pod keeps the agent home on an NFS export instead of in the
// pod's own filesystem. The staged secret and auth-file volumes stay under
// k8sFileStagingRoot (see k8s_file_placement.go), and the files are found
// in the home through symbolic links instead of copies, so no secret
// content is written to the export. Files that must not be written to the
// export at all (harness outputs and harness staged secrets) live in a
// memory-backed directory, k8sMemDir, and are found through env vars.
//
// A pod is an NFS-home pod when RunConfig.HomeStorageBackend is
// HomeStorageNFS; buildPod then stamps k8sHomeStorageAnnotation on it. With
// any other value the pod spec is unchanged.

// HomeStorageNFS is the RunConfig.HomeStorageBackend value for NFS-home pods.
const HomeStorageNFS = "nfs"

// k8sHomeStorageAnnotation marks NFS-home pods. buildPod sets it from
// RunConfig.HomeStorageBackend only; a caller-supplied value is dropped.
const k8sHomeStorageAnnotation = "scion.home_storage"

const (
	// k8sMemVolume is the memory-backed emptyDir of NFS-home pods.
	k8sMemVolume = "scion-mem"
	// k8sMemDir is where k8sMemVolume is mounted.
	k8sMemDir = k8sFileStagingRoot + "/mem"
	// k8sHarnessOutputsDir and k8sHarnessSecretsDir replace the harness
	// bundle's outputs/ and secrets/ directories in NFS-home pods.
	k8sHarnessOutputsDir = k8sMemDir + "/outputs"
	k8sHarnessSecretsDir = k8sMemDir + "/harness-secrets"
	// k8sHomeLinksResultFile records what the link placement step did
	// with each requested link (see k8sHomeLinksResult).
	k8sHomeLinksResultFile = k8sMemDir + "/home-links-result.json"
)

// Env vars set on NFS-home pods only.
const (
	homeLinksEnvVar         = "SCION_HOME_LINKS"
	harnessOutputsDirEnvVar = "SCION_HARNESS_OUTPUTS_DIR"
	harnessSecretsDirEnvVar = "SCION_HARNESS_SECRETS_DIR"
)

// k8sHomeFileMode selects how placeK8sHomeFiles delivers the staged files
// to their home targets.
type k8sHomeFileMode int

const (
	// k8sHomeFilesCopy copies each staged file to its target (plain pods).
	k8sHomeFilesCopy k8sHomeFileMode = iota
	// k8sHomeFilesLink only verifies that each target is the expected
	// symbolic link, or a user file the link step recorded as skipped
	// (NFS-home pods). It never writes to the home.
	k8sHomeFilesLink
)

// nfsHomePod reports whether config builds an NFS-home pod. Values other
// than "", "local" and HomeStorageNFS are rejected.
func nfsHomePod(config RunConfig) (bool, error) {
	switch config.HomeStorageBackend {
	case "", "local":
		return false, nil
	case HomeStorageNFS:
		if config.UnixUsername == "" {
			return false, fmt.Errorf("home storage %q requires a container user name", HomeStorageNFS)
		}
		return true, nil
	default:
		return false, fmt.Errorf("unsupported home storage backend %q", config.HomeStorageBackend)
	}
}

// k8sHomeFileModeFor returns the placement mode for config.
func k8sHomeFileModeFor(config RunConfig) k8sHomeFileMode {
	if ok, _ := nfsHomePod(config); ok {
		return k8sHomeFilesLink
	}
	return k8sHomeFilesCopy
}

// k8sHomeLink is one entry of SCION_HOME_LINKS: a link at Target (relative
// to the home) pointing to the staged file Source. Mode is the declared
// mode of the staged file, not of the link. It holds paths only.
type k8sHomeLink struct {
	Target string `json:"target"`
	Source string `json:"source"`
	Mode   string `json:"mode"`
}

// k8sHomeLinks returns the links an NFS-home pod requests, from the same
// placement list copy mode uses, so both modes cover the same targets.
func (r *KubernetesRuntime) k8sHomeLinks(config RunConfig) []k8sHomeLink {
	home := util.GetHomeDir(config.UnixUsername)
	placements := r.k8sHomeFilePlacements(config)
	out := make([]k8sHomeLink, 0, len(placements))
	for _, p := range placements {
		out = append(out, k8sHomeLink{
			Target: strings.TrimPrefix(p.Target, home+"/"),
			Source: p.Source,
			Mode:   fmt.Sprintf("%04o", p.Mode),
		})
	}
	return out
}

// k8sHomeLinkTargets returns the home-relative link targets for config, or
// nil for plain pods.
func (r *KubernetesRuntime) k8sHomeLinkTargets(config RunConfig) []string {
	if k8sHomeFileModeFor(config) != k8sHomeFilesLink {
		return nil
	}
	var out []string
	for _, l := range r.k8sHomeLinks(config) {
		out = append(out, l.Target)
	}
	return out
}

// k8sStagedPathFor returns the staged path of the projection with the given
// key that is placed in the home, or "" if there is none.
func (r *KubernetesRuntime) k8sStagedPathFor(config RunConfig, key string) string {
	for _, p := range r.k8sFileProjections(config) {
		if p.Key == key && placedInK8sHome(p.Target, config.UnixUsername) {
			return k8sStagingDir(p.Volume) + "/" + p.Key
		}
	}
	return ""
}

// nfsHomeVolume returns the memory-backed volume and its mount.
func nfsHomeVolume() (corev1.Volume, corev1.VolumeMount) {
	return corev1.Volume{
			Name: k8sMemVolume,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory},
			},
		}, corev1.VolumeMount{
			Name:      k8sMemVolume,
			MountPath: k8sMemDir,
		}
}

// nfsHomeEnv returns the env vars an NFS-home pod adds. They are appended
// after the plain values so they take precedence.
//
// The link list is not among them: only the home-prepare init container
// receives SCION_HOME_LINKS.
func (r *KubernetesRuntime) nfsHomeEnv(config RunConfig) ([]corev1.EnvVar, error) {
	env := []corev1.EnvVar{
		{Name: harnessOutputsDirEnvVar, Value: k8sHarnessOutputsDir},
		{Name: harnessSecretsDirEnvVar, Value: k8sHarnessSecretsDir},
	}
	return env, nil
}

// k8sHomeLinksResult is the content of k8sHomeLinksResultFile, written in
// the pod by the step that places the links. Targets are relative to the
// home. State is "linked" or "skipped" (a user file was kept at the
// target).
type k8sHomeLinksResult struct {
	Links []k8sHomeLinkResult `json:"links"`
}

type k8sHomeLinkResult struct {
	Target string `json:"target"`
	State  string `json:"state"`
}

const k8sHomeLinkSkipped = "skipped"

// k8sHomeLinkVerifyScript returns a POSIX shell script that checks each
// link target under home without following links. For a target that is not
// in skipped, every directory between home and the target must not be a
// symbolic link, and the target must be a symbolic link to its staged
// source. A target in skipped is one the link step left alone (a user's
// file, link or directory at the target, or a parent that is a symbolic
// link or not a directory) and is not checked. Anything else fails, naming
// the path. The script reads and writes nothing else.
func k8sHomeLinkVerifyScript(home string, links []k8sHomeLink, skipped map[string]bool) string {
	var b strings.Builder
	b.WriteString(`fail() {
	echo "home file check failed at $1: $2" >&2
	exit 1
}
parent() {
	if [ -L "$1" ]; then
		fail "$1" "parent directory is a symbolic link"
	fi
}
check() {
	t=$1; src=$2
	if [ -L "$t" ]; then
		l=$(readlink "$t") || fail "$t" "cannot read symbolic link"
		[ "$l" = "$src" ] || fail "$t" "symbolic link does not point to the staged file"
	elif [ -e "$t" ]; then
		fail "$t" "expected a symbolic link to the staged file"
	else
		fail "$t" "missing"
	fi
}
`)
	seen := map[string]bool{}
	for _, l := range links {
		if skipped[l.Target] {
			continue
		}
		for _, dir := range homeLinkParents(l.Target) {
			if !seen[dir] {
				seen[dir] = true
				fmt.Fprintf(&b, "parent %s\n", shellQuote(path.Join(home, dir)))
			}
		}
		fmt.Fprintf(&b, "check %s %s\n", shellQuote(path.Join(home, l.Target)), shellQuote(l.Source))
	}
	return b.String()
}

// homeLinkParents returns the directories between the home and the
// home-relative target, outermost first: "a/b/c" gives "a" and "a/b".
func homeLinkParents(target string) []string {
	var out []string
	dir := path.Dir(path.Clean(target))
	for dir != "." && dir != "/" {
		out = append([]string{dir}, out...)
		dir = path.Dir(dir)
	}
	return out
}

// k8sHomeLinksResultCommand prints k8sHomeLinksResultFile if it exists.
var k8sHomeLinksResultCommand = []string{"sh", "-c", "f=" + k8sHomeLinksResultFile + "; if [ -e \"$f\" ]; then cat \"$f\"; fi"}

// parseK8sHomeLinksResult returns the targets recorded as skipped. Empty
// output (no result file) records none.
func parseK8sHomeLinksResult(out string) (map[string]bool, error) {
	skipped := map[string]bool{}
	if strings.TrimSpace(out) == "" {
		return skipped, nil
	}
	var res k8sHomeLinksResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", k8sHomeLinksResultFile, err)
	}
	for _, l := range res.Links {
		if l.State == k8sHomeLinkSkipped {
			skipped[l.Target] = true
		}
	}
	return skipped, nil
}

// verifyK8sHomeLinks is link mode of placeK8sHomeFiles.
func (r *KubernetesRuntime) verifyK8sHomeLinks(ctx context.Context, namespace, podName string, config RunConfig) error {
	links := r.k8sHomeLinks(config)
	if len(links) == 0 {
		return nil
	}
	targets := make([]string, 0, len(links))
	for _, l := range links {
		targets = append(targets, l.Target)
	}
	runtimeLog().Info("Checking linked files in agent home", "agent", config.Name, "phase", "home-files", "targets", targets)
	out, err := r.execInPodDialRetry(ctx, namespace, podName, k8sHomeLinksResultCommand, config.Name, "home-files")
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", k8sHomeLinksResultFile, err)
	}
	skipped, err := parseK8sHomeLinksResult(out)
	if err != nil {
		return err
	}
	script := k8sHomeLinkVerifyScript(util.GetHomeDir(config.UnixUsername), links, skipped)
	if _, err := r.execInPodDialRetry(ctx, namespace, podName, []string{"sh", "-c", script}, config.Name, "home-files"); err != nil {
		return fmt.Errorf("failed to verify linked files in agent home: %w", err)
	}
	return nil
}

// homeFeatureToken is the sciontool capability NFS-home pods require: the
// "home leaf", "home prepare" and "home mark-seeded" contract. The init
// containers check the image's sciontool for it before using it.
const homeFeatureToken = "home-v1"
const homeResetFeatureToken = "home-reset-v1"

const (
	// k8sHomeVolume is the home's PVC volume when its claim differs from
	// the workspace claim.
	k8sHomeVolume = "scion-home"
	// k8sHomeLeafContainer creates the home directory (pod leaf mode).
	k8sHomeLeafContainer = "home-leaf"
	// k8sHomePrepareContainer prepares the home at every start.
	k8sHomePrepareContainer = "home-prepare"
	// k8sWorkspaceProvisionContainer is the workspace provisioning init
	// container buildPod adds for NFS workspaces.
	k8sWorkspaceProvisionContainer = "workspace-provision"
	// k8sHomePrepareMount and k8sHomeAgentDirMount are where those init
	// containers mount the home and the agent directory.
	k8sHomePrepareMount  = "/scion-home"
	k8sHomeAgentDirMount = "/scion-agent-dir"
	// k8sHomeModeFile is written by home-prepare and read by the broker.
	k8sHomeModeFile = k8sMemDir + "/home-mode.json"
	// k8sHomeLeafPod and k8sHomeLeafBroker are HomeStorageRealization.Leaf
	// values.
	k8sHomeLeafPod    = "pod"
	k8sHomeLeafBroker = "broker"
)

// Env vars set on the home init containers only.
const (
	homeAgentIDEnvVar     = "SCION_HOME_AGENT_ID"
	homeStartIDEnvVar     = "SCION_HOME_START_ID"
	homeGIDEnvVar         = "SCION_HOME_GID"
	homeSkeletonSrcEnvVar = "SCION_HOME_SKELETON_SOURCE"
	homeSkeletonMaxEnvVar = "SCION_HOME_SKELETON_MAX_BYTES"
)

// validHomeAgentID reports whether id is a hub agent ID in canonical
// (lower-case, hyphenated) UUID form.
func validHomeAgentID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

// NFSHomeSubPaths returns the agent directory
// <subPathRoot>/<projectID>/agents/<slug> and the agent's home directory
// in it, home-<agentID>, as paths relative to the export. Every component
// is validated: the subpath root must be a clean relative path, the
// project ID must pass shareddirs.ValidProjectID, the slug must be an
// agent slug (api.ValidateAgentName, as for NFSAgentDirSubPath), and the
// agent ID must be a canonical UUID that differs from the slug.
func NFSHomeSubPaths(subPathRoot, projectID, slug, agentID string) (agentDir, home string, err error) {
	if subPathRoot == "" || !filepath.IsLocal(subPathRoot) || filepath.Clean(subPathRoot) != subPathRoot {
		return "", "", fmt.Errorf("home storage nfs: invalid subpath root %q", subPathRoot)
	}
	if !shareddirs.ValidProjectID(projectID) {
		return "", "", fmt.Errorf("home storage nfs: invalid project ID %q", projectID)
	}
	if s, verr := api.ValidateAgentName(slug); verr != nil || s != slug {
		return "", "", fmt.Errorf("home storage nfs: agent name %q is not an agent slug", slug)
	}
	if !validHomeAgentID(agentID) || agentID == slug {
		return "", "", fmt.Errorf("home storage nfs: invalid agent ID %q", agentID)
	}
	// The layout authority places homes (ptone/scion#5825): the Cloud Run
	// agent runtime resolves the same path for the same (project, agent).
	layout := projectfs.Layout{Backend: projectfs.BackendNFS, SubPathRoot: subPathRoot}
	ar, err := layout.AgentRoot(projectID, slug)
	if err != nil {
		return "", "", fmt.Errorf("home storage nfs: %w", err)
	}
	h, err := layout.AgentHome(projectID, slug, agentID)
	if err != nil {
		return "", "", fmt.Errorf("home storage nfs: %w", err)
	}
	return ar.RelPath, h.RelPath, nil
}

// homeInitCommand wraps a sciontool home command in a check that the
// image's sciontool supports the contract, so an older image fails with a
// clear message instead of an unknown command.
func homeInitCommand(args ...string) []string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	script := fmt.Sprintf(`if sciontool version --features 2>/dev/null | grep -qx %s; then exec %s; fi
echo "home_prepare_failed: image sciontool lacks NFS-home support (needs %s)" >&2
exit 3`, shellQuote(homeFeatureToken), strings.Join(quoted, " "), homeFeatureToken)
	return []string{"sh", "-c", script}
}

func homeResetInitCommand(args ...string) []string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	message := "home_prepare_failed: the agent image's sciontool cannot reset an NFS home (missing feature " + homeResetFeatureToken + "); use an image built from a scion release with " + homeResetFeatureToken + " support"
	script := fmt.Sprintf(`if sciontool version --features 2>/dev/null | grep -qx %s; then exec %s; fi
echo %s >&2
exit 3`, shellQuote(homeResetFeatureToken), strings.Join(quoted, " "), shellQuote(message))
	return []string{"sh", "-c", script}
}

// nfsHomePodParts is what buildPod adds to an NFS-home pod.
type nfsHomePodParts struct {
	// volume is set when the home needs its own PVC volume.
	volume *corev1.Volume
	// mount is the agent container's home mount.
	mount corev1.VolumeMount
	// initContainers run first, in order.
	initContainers []corev1.Container
}

// nfsHomePodSpec builds the home volume, the agent container's home mount
// and the home init containers. workspaceShare is the share of the
// workspace volume "workspace", or the zero share when the workspace is not
// on NFS; the home shares that volume when it is the same claim.
func (r *KubernetesRuntime) nfsHomePodSpec(config RunConfig, containerHome string, workspaceShare NFSPodShare) (nfsHomePodParts, error) {
	var parts nfsHomePodParts
	hs := config.HomeStorage
	if hs == nil || hs.PVClaimName == "" {
		return parts, fmt.Errorf("home storage %q needs a claim", HomeStorageNFS)
	}
	if workspaceShare.Inline() {
		// The same refusal as at agent start: an inline workspace share
		// (no shares[0].pv_name) does not carry NFS homes yet.
		return parts, fmt.Errorf("home storage %q needs a claim (shares[0].pv_name) on the workspace share: "+
			"without it Kubernetes pods mount the share inline, which NFS homes do not support yet", HomeStorageNFS)
	}
	agentDir, home, err := NFSHomeSubPaths(hs.SubPathRoot, hs.ProjectID, hs.AgentSlug, hs.AgentID)
	if err != nil {
		return parts, err
	}
	// Defense in depth: NFSHomeSubPaths validates every component and takes
	// the paths from the layout, so no accepted input reaches a refusal
	// here today.
	for _, sub := range []string{agentDir, home} {
		if err := checkNFSMountScope(sub, hs.SubPathRoot, hs.ProjectID); err != nil {
			return parts, fmt.Errorf("NFS home: %w", err)
		}
	}
	if hs.GID <= 0 {
		return parts, fmt.Errorf("home storage %q needs the export group", HomeStorageNFS)
	}
	startID := config.Labels[labelStartID]
	if startID == "" {
		return parts, fmt.Errorf("home storage %q needs a start ID", HomeStorageNFS)
	}

	volName := k8sHomeVolume
	if workspaceShare.Same(NFSPodShare{ClaimName: hs.PVClaimName}) {
		volName = "workspace"
	} else {
		// NFS homes are on a claim only (an inline workspace share is
		// refused above and at agent start); the volume source comes from
		// the same translation as every other NFS share volume. A
		// whole-claim volume is the deliberate exception to
		// projectfs.Layout.Realize, which models subPath mounts only.
		src, err := podVolumeSource(projectfs.Realized{ClaimName: hs.PVClaimName, Target: containerHome})
		if err != nil {
			return parts, err
		}
		parts.volume = &corev1.Volume{Name: volName, VolumeSource: src}
	}
	parts.mount = corev1.VolumeMount{Name: volName, MountPath: containerHome, SubPath: home}

	noEscalation := false
	if hs.Leaf == k8sHomeLeafPod {
		parts.initContainers = append(parts.initContainers, corev1.Container{
			Name:    k8sHomeLeafContainer,
			Image:   config.Image,
			Command: homeInitCommand("sciontool", "home", "leaf", "--agent-dir", k8sHomeAgentDirMount),
			Env: []corev1.EnvVar{
				{Name: homeAgentIDEnvVar, Value: hs.AgentID},
				{Name: homeGIDEnvVar, Value: strconv.Itoa(hs.GID)},
			},
			VolumeMounts:             []corev1.VolumeMount{{Name: volName, MountPath: k8sHomeAgentDirMount, SubPath: agentDir}},
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			// The same security context as the workspace provisioning init
			// container: root with only the ownership capabilities.
			SecurityContext: &corev1.SecurityContext{
				RunAsUser:                int64Ptr(0),
				RunAsGroup:               int64Ptr(0),
				RunAsNonRoot:             boolPtr(false),
				AllowPrivilegeEscalation: &noEscalation,
				Capabilities: &corev1.Capabilities{
					Drop: []corev1.Capability{"ALL"},
					Add:  []corev1.Capability{"CHOWN", "FOWNER", "DAC_OVERRIDE"},
				},
			},
		})
	} else if hs.Leaf != k8sHomeLeafBroker {
		return parts, fmt.Errorf("home storage %q: unknown leaf mode %q", HomeStorageNFS, hs.Leaf)
	}

	links, err := json.Marshal(r.k8sHomeLinks(config))
	if err != nil {
		return parts, fmt.Errorf("failed to encode home links: %w", err)
	}
	skeletonMax := hs.SkeletonMaxBytes
	_, memMount := nfsHomeVolume()
	prepareArgs := []string{"sciontool", "home", "prepare", "--home", k8sHomePrepareMount, "--mem-dir", k8sMemDir}
	prepareCommand := homeInitCommand(prepareArgs...)
	if config.HomeResetID != "" {
		prepareArgs = append(prepareArgs, "--reset-id", config.HomeResetID)
		prepareCommand = homeResetInitCommand(prepareArgs...)
	}
	parts.initContainers = append(parts.initContainers, corev1.Container{
		Name:    k8sHomePrepareContainer,
		Image:   config.Image,
		Command: prepareCommand,
		Env: []corev1.EnvVar{
			{Name: homeAgentIDEnvVar, Value: hs.AgentID},
			{Name: homeStartIDEnvVar, Value: startID},
			{Name: homeLinksEnvVar, Value: string(links)},
			{Name: homeSkeletonSrcEnvVar, Value: containerHome},
			{Name: homeSkeletonMaxEnvVar, Value: strconv.FormatInt(skeletonMax, 10)},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: volName, MountPath: k8sHomePrepareMount, SubPath: home},
			memMount,
		},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:                int64Ptr(K8sContainerUID),
			RunAsGroup:               int64Ptr(K8sContainerUID),
			RunAsNonRoot:             boolPtr(true),
			AllowPrivilegeEscalation: &noEscalation,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	})
	return parts, nil
}

// homeMountRules describes, for checkHomeMounts, the home mount and the
// export paths the home volume must not expose.
type homeMountRules struct {
	home      string             // home path in the agent container
	mount     corev1.VolumeMount // the agent container's home mount
	agentDir  string             // <root>/<pid>/agents/<slug> on the export
	agentsDir string             // <root>/<pid>/agents on the export
	root      string             // the subpath root on the export
	project   string             // <root>/<pid> on the export
	forbidden map[string]bool    // export paths no container may mount
	// provisionMount, when set, is the exact mount of the agent directory
	// the clone-per-agent workspace provisioning init container uses.
	provisionMount *corev1.VolumeMount
}

func newHomeMountRules(home string, mount corev1.VolumeMount, hs *HomeStorageRealization, provisionMount *corev1.VolumeMount) (homeMountRules, error) {
	agentDir, _, err := NFSHomeSubPaths(hs.SubPathRoot, hs.ProjectID, hs.AgentSlug, hs.AgentID)
	if err != nil {
		return homeMountRules{}, err
	}
	project := filepath.Join(hs.SubPathRoot, hs.ProjectID)
	forbidden := map[string]bool{"": true, ".": true, "/": true, project: true, filepath.Join(project, "agents"): true}
	// The subpath root and every ancestor of it.
	for p := hs.SubPathRoot; p != "." && p != "/" && p != ""; p = filepath.Dir(p) {
		forbidden[p] = true
	}
	return homeMountRules{
		home: home, mount: mount, agentDir: agentDir, agentsDir: filepath.Join(project, "agents"),
		root: hs.SubPathRoot, project: project,
		forbidden: forbidden, provisionMount: provisionMount,
	}, nil
}

// checkHomeMounts enforces, for an NFS-home pod:
//   - exactly one mount at or under the home path: the home mount itself,
//     on the agent container;
//   - no container mounts the home volume at the export root, the subpath
//     root, the project directory or its agents directory;
//   - no container mounts another project's directory, or another agent's
//     directory, or anything in them;
//   - only the home-leaf init container mounts the agent directory, and,
//     for a clone-per-agent workspace on the same claim, the workspace
//     provisioning init container with exactly the mount buildPod gives
//     it.
//
// On an NFS-home pod the home is the export, so another mount there would
// hide it or be created inside it, and a wider mount of the home volume
// would expose other agents' homes.
func checkHomeMounts(pod *corev1.Pod, rules homeMountRules) error {
	check := func(container string, mounts []corev1.VolumeMount, isAgent bool, mayMountAgentDir func(corev1.VolumeMount) bool) error {
		for _, vm := range mounts {
			p := path.Clean(vm.MountPath)
			if (p == rules.home || strings.HasPrefix(p, rules.home+"/")) && (!isAgent || vm != rules.mount) {
				return fmt.Errorf("volume %q is mounted at %s in container %q, at or inside the agent home %s; with home storage %q only the home volume may be mounted there",
					vm.Name, vm.MountPath, container, rules.home, HomeStorageNFS)
			}
			if vm.Name != rules.mount.Name {
				continue
			}
			sub := path.Clean(vm.SubPath)
			if vm.SubPath == "" || rules.forbidden[sub] {
				return fmt.Errorf("container %q mounts the home volume %q at export path %q; with home storage %q that path is not mounted", container, vm.Name, vm.SubPath, HomeStorageNFS)
			}
			if strings.HasPrefix(sub, rules.root+"/") && sub != rules.project && !strings.HasPrefix(sub, rules.project+"/") {
				return fmt.Errorf("container %q mounts %q of the home volume, which belongs to another project", container, vm.SubPath)
			}
			if rest, ok := strings.CutPrefix(sub, rules.agentsDir+"/"); ok && rules.agentsDir+"/"+strings.SplitN(rest, "/", 2)[0] != rules.agentDir {
				return fmt.Errorf("container %q mounts %q of the home volume, which belongs to another agent", container, vm.SubPath)
			}
			if sub == rules.agentDir && !mayMountAgentDir(vm) {
				return fmt.Errorf("container %q mounts the agent directory %q of the home volume; with home storage %q only the home-leaf init container mounts it", container, vm.SubPath, HomeStorageNFS)
			}
		}
		return nil
	}
	found := 0
	never := func(corev1.VolumeMount) bool { return false }
	for i, c := range pod.Spec.Containers {
		if err := check(c.Name, c.VolumeMounts, i == 0, never); err != nil {
			return err
		}
		if i == 0 {
			for _, vm := range c.VolumeMounts {
				if vm == rules.mount {
					found++
				}
			}
		}
	}
	for _, c := range pod.Spec.InitContainers {
		may := never
		switch c.Name {
		case k8sHomeLeafContainer:
			may = func(corev1.VolumeMount) bool { return true }
		case k8sWorkspaceProvisionContainer:
			may = func(vm corev1.VolumeMount) bool { return rules.provisionMount != nil && vm == *rules.provisionMount }
		}
		if err := check(c.Name, c.VolumeMounts, false, may); err != nil {
			return err
		}
	}
	if found != 1 {
		return fmt.Errorf("the agent home %s must be mounted exactly once in the agent container (found %d)", rules.home, found)
	}
	return nil
}

// isNFSHomePod reports whether pod carries the NFS-home annotation.
func isNFSHomePod(pod *corev1.Pod) bool {
	return pod != nil && pod.Annotations[k8sHomeStorageAnnotation] == HomeStorageNFS
}

// podDeleteOptions returns the delete options for pod. An NFS-home pod is
// never force-deleted: it is deleted with its own grace period, so its
// containers stop writing to the home before another pod of the agent can
// start. Other pods keep the immediate deletion.
func podDeleteOptions(pod *corev1.Pod) metav1.DeleteOptions {
	if isNFSHomePod(pod) {
		return metav1.DeleteOptions{}
	}
	zero := int64(0)
	return metav1.DeleteOptions{GracePeriodSeconds: &zero}
}

// k8sHomeModeCommand prints the mode file home-prepare wrote.
var k8sHomeModeCommand = []string{"cat", k8sHomeModeFile}

// k8sHomeMode is the content of k8sHomeModeFile.
type k8sHomeMode struct {
	Mode    string `json:"mode"`
	StartID string `json:"start_id"`
}

// Home modes home-prepare chooses.
const (
	k8sHomeModeSeed     = "seed"
	k8sHomeModeSeedOver = "seed-over"
)

// parseK8sHomeMode parses the mode file and checks that it belongs to this
// start and names a known mode.
func parseK8sHomeMode(out, startID string) (string, error) {
	var m k8sHomeMode
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return "", fmt.Errorf("invalid %s: %w", k8sHomeModeFile, err)
	}
	if m.StartID != startID {
		return "", fmt.Errorf("%s belongs to start %q, not this start", k8sHomeModeFile, m.StartID)
	}
	switch m.Mode {
	case k8sHomeModeSeed, k8sHomeModeSeedOver:
		return m.Mode, nil
	}
	return "", fmt.Errorf("%s names an unknown mode %q", k8sHomeModeFile, m.Mode)
}

// k8sHomeMarkSeededCommand marks the home seeded after the first transfer.
func k8sHomeMarkSeededCommand(home, agentID, startID string) []string {
	return []string{"sciontool", "home", "mark-seeded", "--home", home, "--agent-id", agentID, "--start-id", startID}
}

// Termination wait.
//
// Before a start creates the agent's pod, the previous pod of the agent
// must have finished terminating and disappeared from Kubernetes, so two
// pods never write to the same home and pod creation does not collide with
// a terminating pod object (AlreadyExists: "object is being deleted"). The
// previous NFS-home pod is deleted with its grace period; the start then
// waits until the pod object is gone (NotFound), for at most the grace
// period plus the configured wait. A pod whose node is lost is refused at
// once.

// errPreviousPodUnconfirmed is the retryable refusal when the previous pod
// of an NFS-home agent has not finished terminating.
var errPreviousPodUnconfirmed = errors.New("previous_pod_unconfirmed")

// previousPodUnconfirmedFailure wraps an errPreviousPodUnconfirmed error as
// a typed LaunchFailure so the broker classifies it as retryable
// previous_pod_unconfirmed rather than terminal runtime_error.
func previousPodUnconfirmedFailure(step string, err error) error {
	if err == nil {
		return nil
	}
	return newLaunchFailure(api.LaunchCodePreviousPodUnconfirmed, step, "", err)
}

// k8sTerminationPollInterval is how often the wait reads the previous pod.
var k8sTerminationPollInterval = time.Second

// k8sNodeNotReadyReason is the Ready condition reason the node lifecycle
// controller sets on pods of a node that stopped reporting.
const k8sNodeNotReadyReason = "NodeNotReady"

// podNodeLost reports whether pod shows that its node is lost, from the
// pod's own conditions (no node read access is needed): a true
// DisruptionTarget condition, or Ready false with the node lifecycle
// reason.
func podNodeLost(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue {
			return true
		}
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionFalse && c.Reason == k8sNodeNotReadyReason {
			return true
		}
	}
	return false
}

// Defaults for HomeStorageRealization values left at zero.
const (
	defaultHomeStopGraceSeconds       = 30
	defaultHomeTerminationWaitSeconds = 15
)

// homeTerminationGrace returns the grace period of NFS-home pods.
func homeTerminationGrace(hs *HomeStorageRealization) int {
	if hs != nil && hs.StopGraceSeconds > 0 {
		return hs.StopGraceSeconds
	}
	return defaultHomeStopGraceSeconds
}

// waitForPodTermination waits until the pod object with uid is gone
// (NotFound or replaced by a different UID), for at most bound. Even after
// every container in a terminating pod reports State.Terminated, the pod
// object remains in etcd while kubelet unmounts volumes and finalizes
// deletion; creating a new pod with the same name before NotFound fails
// with AlreadyExists ("object is being deleted"). It refuses with
// errPreviousPodUnconfirmed at once when the pod shows a lost node, and
// when the bound runs out.
func (r *KubernetesRuntime) waitForPodTermination(ctx context.Context, namespace, podName string, uid types.UID, bound time.Duration) error {
	clock := r.execReadyClock
	if clock.now == nil || clock.sleep == nil {
		clock = realExecReadyClock()
	}
	deadline := clock.now().Add(bound)
	for {
		pod, err := r.Client.Clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		switch {
		case k8serrors.IsNotFound(err):
			return nil
		case err != nil:
			if !clock.now().Before(deadline) {
				return fmt.Errorf("%w: cannot read the previous pod %s: %v", errPreviousPodUnconfirmed, podName, err)
			}
			runtimeLog().Debug("Reading the previous pod failed; retrying", "pod", podName, "error", err)
		case pod.UID != uid:
			// The name now belongs to another pod: the one we waited for is gone.
			return nil
		case podNodeLost(pod):
			return fmt.Errorf("%w: the previous pod %s is on a node that is not reachable; retry once the node is back or the pod is gone", errPreviousPodUnconfirmed, podName)
		}
		if !clock.now().Before(deadline) {
			return fmt.Errorf("%w: the previous pod %s did not finish terminating within %s; retry later", errPreviousPodUnconfirmed, podName, bound)
		}
		if err := clock.sleep(ctx, k8sTerminationPollInterval); err != nil {
			return err
		}
	}
}

// createPodWithTerminationWait creates pod, handling the immediate-resume
// race where the previous pod object is still being deleted in Kubernetes
// (AlreadyExists: "object is being deleted"). While the existing pod is
// terminating, it waits within the configured termination bound for the pod
// object to disappear (NotFound) and retries Create; if the bound expires,
// the node is lost, or the pod cannot be read, it returns a retryable
// previous_pod_unconfirmed LaunchFailure rather than a terminal runtime_error.
func (r *KubernetesRuntime) createPodWithTerminationWait(ctx context.Context, namespace string, pod *corev1.Pod, config RunConfig, nfsHomeStart bool) (*corev1.Pod, error) {
	pods := r.Client.Clientset.CoreV1().Pods(namespace)
	clock := r.execReadyClock
	if clock.now == nil || clock.sleep == nil {
		clock = realExecReadyClock()
	}
	runID := config.Labels[api.LabelRunID]
	var deadline time.Time
	seenTerminating := false
	notFoundRetries := 0
	for {
		createdPod, err := pods.Create(ctx, pod, metav1.CreateOptions{})
		if err == nil {
			return createdPod, nil
		}
		if !k8serrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("failed to create pod: %w", err)
		}
		existing, gerr := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if k8serrors.IsNotFound(gerr) {
			if deadline.IsZero() {
				deadline = clock.now().Add(nfsHomeTerminationBound(pod, config.HomeStorage))
			}
			if !clock.now().Before(deadline) {
				if seenTerminating || nfsHomeStart {
					return nil, previousPodUnconfirmedFailure(api.LaunchStepPodCreate,
						opaqueStartError(errPreviousPodUnconfirmed.Error()+": the previous agent pod has not finished terminating; retry later",
							fmt.Errorf("%w: %w", errPreviousPodUnconfirmed, err),
							"pod", pod.Name, "namespace", namespace, "run_id", runID))
				}
				return nil, fmt.Errorf("failed to create pod: %w", err)
			}
			notFoundRetries++
			if notFoundRetries > 1 {
				if serr := clock.sleep(ctx, k8sTerminationPollInterval); serr != nil {
					return nil, serr
				}
			}
			continue
		}
		if gerr != nil {
			if nfsHomeStart || seenTerminating {
				return nil, previousPodUnconfirmedFailure(api.LaunchStepPodCreate,
					opaqueStartError(errPreviousPodUnconfirmed.Error()+": failed to read the previous agent pod; retry later",
						fmt.Errorf("%w: %w", errPreviousPodUnconfirmed, gerr),
						"pod", pod.Name, "namespace", namespace, "run_id", runID))
			}
			return nil, fmt.Errorf("failed to create pod: %w", err)
		}
		if existing.DeletionTimestamp != nil {
			seenTerminating = true
			if deadline.IsZero() {
				deadline = clock.now().Add(nfsHomeTerminationBound(existing, config.HomeStorage))
			}
			remaining := deadline.Sub(clock.now())
			if remaining <= 0 {
				return nil, previousPodUnconfirmedFailure(api.LaunchStepPodCreate,
					opaqueStartError(errPreviousPodUnconfirmed.Error()+": the previous agent pod has not finished terminating; retry later",
						fmt.Errorf("%w: %w", errPreviousPodUnconfirmed, err),
						"pod", pod.Name, "namespace", namespace, "run_id", runID))
			}
			runtimeLog().Info("Waiting for terminating pod to disappear before pod create",
				"pod", pod.Name, "namespace", namespace, "run_id", runID, "bound", remaining.String(), "phase", "home-wait")
			if werr := r.waitForPodTermination(ctx, namespace, pod.Name, existing.UID, remaining); werr != nil {
				if errors.Is(werr, errPreviousPodUnconfirmed) {
					return nil, previousPodUnconfirmedFailure(api.LaunchStepPodCreate,
						opaqueStartError(errPreviousPodUnconfirmed.Error()+": the previous agent pod has not finished terminating; retry later",
							werr, "pod", pod.Name, "namespace", namespace, "run_id", runID))
				}
				return nil, werr
			}
			continue
		}
		if runID != "" {
			if podRun := existing.Labels[api.LabelRunID]; podRun != "" && podRun != runID {
				return nil, runConflictError("Start refused: a live pod of another run holds the agent name",
					"pod", pod.Name, "namespace", namespace, "run_id", runID, "pod_run_id", podRun, "phase", existing.Status.Phase)
			}
		}
		return nil, fmt.Errorf("failed to create pod: %w", err)
	}
}

// k8sHomeHooksGuardCommand fails when .scion or .scion/hooks in the home is
// a symbolic link, so the seed-over transfer never writes hook scripts
// through a link. It runs before the transfer, while no agent process runs
// in the pod.
func k8sHomeHooksGuardCommand(home string) []string {
	return []string{"sh", "-c", `for p in "$1/.scion" "$1/.scion/hooks"; do
	if [ -L "$p" ]; then
		echo "home_prepare_failed: $p is a symbolic link in the agent home; the home is not transferred through it" >&2
		exit 1
	fi
done`, "sh", home}
}

// nfsHomeSyncExcludes returns what the home transfer of an NFS-home pod
// leaves out: the shared home transfer set's excludes (homeTransferExcludes:
// the link targets and the harness bundle's secrets and outputs), plus the
// retired .scion/secrets.json path unconditionally so a stale file from an
// old run is never synced back. The harness secrets are staged in memory
// (k8sHarnessSecretsDir) and the outputs are regenerated in the pod
// (k8sHarnessOutputsDir).
func (r *KubernetesRuntime) nfsHomeSyncExcludes(config RunConfig) []string {
	if k8sHomeFileModeFor(config) != k8sHomeFilesLink {
		return []string{harnessBundleSecretsRel, harnessBundleOutputsRel, cloudRunSecretsJSONHomeRel}
	}
	return append(homeTransferExcludes(config), cloudRunSecretsJSONHomeRel)
}

// k8sHarnessSecretsDirCommand creates the in-memory harness secrets
// directory, private to the pod user.
var k8sHarnessSecretsDirCommand = []string{"sh", "-c", "mkdir -p " + k8sHarnessSecretsDir + " && chmod 0700 " + k8sHarnessSecretsDir}
