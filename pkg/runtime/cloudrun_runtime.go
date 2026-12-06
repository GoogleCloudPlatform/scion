/*
Package runtime implements the Cloud Run Instances runtime for Scion.

Service Account and IAM Requirements:
The Runtime Broker executing this code must have a Service Account with the following IAM roles:
- roles/run.admin (to manage Cloud Run Instances)
- roles/iam.serviceAccountUser (to attach the runtime service account to instances)
- roles/logging.viewer (to stream and retrieve logs)
- roles/iap.tunnelResourceAccessor (to exec into instances via IAP)

Authentication Methods:

 1. GKE Workload Identity (Recommended for GKE-hosted brokers):
    Bind a Kubernetes Service Account (KSA) to the Google Service Account (GSA) using:
    `gcloud iam service-accounts add-iam-policy-binding <GSA_EMAIL> \
    --role roles/iam.workloadIdentityUser \
    --member "serviceAccount:<PROJECT_ID>.svc.id.goog[<NAMESPACE>/<KSA_NAME>]"`
    Annotate the KSA: `kubectl annotate sa <KSA_NAME> iam.gke.io/gcp-service-account=<GSA_EMAIL>`

 2. Key File (For VM-hosted brokers or local testing):
    Set the GOOGLE_APPLICATION_CREDENTIALS environment variable to point to a valid JSON key file
    downloaded from the GCP console for the target Service Account.
*/
package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/compute/metadata"
	resourcemanagerpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/cloudrun"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/startuplistener"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	googleapi "google.golang.org/genproto/googleapis/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const cloudRunInstanceIDMaxLength = 49

var defaultCallOpts = []gax.CallOption{
	gax.WithRetry(func() gax.Retryer {
		return gax.OnCodes([]codes.Code{
			codes.Unavailable,       // 503
			codes.ResourceExhausted, // 429
		}, gax.Backoff{
			Initial:    100 * time.Millisecond,
			Max:        10 * time.Second,
			Multiplier: 1.3,
		})
	}),
}

type CloudRunRuntime struct {
	config *config.CloudRunConfig
	exec   cloudrun.ExecConnector
	// newClient overrides how the Instances API client is constructed. Nil in
	// production (the real Cloud Run Admin API); tests inject a fake so the
	// lifecycle can be exercised without GCP credentials.
	newClient func(ctx context.Context) (cloudrun.InstancesAPI, error)
	// provisionNFS overrides how Run prepares the agent's NFS directories.
	// Nil in production (provisionCloudRunNFS); tests inject a stub so Run
	// can reach the Instances API without a mounted NFS export.
	provisionNFS func(ctx context.Context, cfg RunConfig, agentID string, uid, gid int) (*cloudRunNFSProvisionPaths, error)
	// testActAs overrides how the doctor check asks IAM whether the caller
	// may act as configured agent service accounts. Nil in production
	// (newIAMActAsTester); tests inject a stub.
	testActAs actAsTester
	// readyBoundsForTest overrides the bounds and clock of the wait for an
	// instance after a create or start. Nil in production
	// (defaultCloudRunReadyBounds); tests inject a fake clock.
	readyBoundsForTest *cloudRunReadyBounds

	// resolveMu protects the resolution of GCP metadata. When ProjectID
	// and Location are both empty (auto-detected Cloud Run environment),
	// resolveConfig populates them from the GCE metadata server on first
	// use. A mutex+bool is used instead of sync.Once so transient errors
	// can be retried on subsequent calls.
	resolveMu sync.Mutex
	resolved  bool

	// clientOpts are the client options every Cloud Run Admin, Cloud
	// Logging and Resource Manager client of this runtime is built with:
	// a flat instance's own credentials (NewFlatCloudRunRuntime). Nil for
	// the legacy constructors, whose clients use Application Default
	// Credentials.
	clientOpts []option.ClientOption
	// getProject overrides the Resource Manager read of the flat scope
	// probe (ProbeProject). Nil in production; tests inject a fake.
	getProject func(ctx context.Context, name string) (*resourcemanagerpb.Project, error)
	// projectNumber is the probed project number BindProjectNumber set
	// (amendment P5-CR, CR3). It is read only by parent(), so every Cloud
	// Run Admin resource name targets the probed scope; config.ProjectID
	// keeps the configured project ID, which Cloud Logging, the exec
	// connector and its key cache use. Guarded by resolveMu.
	projectNumber string
}

func NewCloudRunRuntime(cfg *config.CloudRunConfig) (*CloudRunRuntime, error) {
	if cfg == nil {
		return nil, fmt.Errorf("CloudRunConfig cannot be nil")
	}
	// When both ProjectID and Location are empty, this is an auto-detected
	// Cloud Run environment (K_SERVICE set, no explicit settings). The
	// runtime is valid — project/region will be discovered from GCP metadata
	// when API calls are made. Validate only when fields are provided.
	if cfg.ProjectID != "" || cfg.Location != "" {
		if cfg.ProjectID == "" {
			return nil, fmt.Errorf("cloudrun: ProjectID must be non-empty when Location is set")
		}
		if cfg.Location == "" || len(strings.Split(cfg.Location, "-")) < 2 {
			return nil, fmt.Errorf("cloudrun: Location must be a valid GCP region format (e.g., 'us-central1'), got %q", cfg.Location)
		}
	}

	execConn := cloudrun.NewIAPExecConnector("") // IapTunnelUrlOverride can be handled later if added to config
	return &CloudRunRuntime{config: cfg, exec: execConn}, nil
}

// NewCloudRunRuntimeFromInstances returns a new CloudRunRuntime from the
// Cloud Run Instances configuration. The instances variant uses ProjectID
// and Region from V1CloudRunInstancesConfig, mapping Region to Location.
func NewCloudRunRuntimeFromInstances(cfg *config.V1CloudRunInstancesConfig) (*CloudRunRuntime, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cloudrun-instances: config cannot be nil")
	}
	if cfg.ProjectID == "" {
		return nil, fmt.Errorf("cloudrun-instances: ProjectID must be non-empty")
	}
	if cfg.Region == "" {
		return nil, fmt.Errorf("cloudrun-instances: Region must be non-empty")
	}
	execConn := cloudrun.NewIAPExecConnector("") // IapTunnelUrlOverride can be handled later if added to config
	return &CloudRunRuntime{
		config: &config.CloudRunConfig{
			ProjectID: cfg.ProjectID,
			Location:  cfg.Region,
		},
		exec: execConn,
	}, nil
}

// NewCloudRunRuntimeForTest builds a CloudRunRuntime for cfg whose Instances
// API client comes from newClient. Exported so tests in other packages (e.g.
// pkg/agent, pkg/runtimebroker) can drive the real runtime through a fake
// Instances client, as NewCloudRunSandboxRuntimeForTest does for the
// sandbox runtime.
func NewCloudRunRuntimeForTest(cfg *config.CloudRunConfig, newClient func(ctx context.Context) (cloudrun.InstancesAPI, error)) (*CloudRunRuntime, error) {
	rt, err := NewCloudRunRuntime(cfg)
	if err != nil {
		return nil, err
	}
	rt.newClient = newClient
	return rt, nil
}

// StubNFSProvisionForTest replaces the kernel NFS mount check on r with a
// fixed test export so unit tests outside pkg/runtime can drive Run against a
// fake InstancesAPI without a mounted Filestore share.
func (r *CloudRunRuntime) StubNFSProvisionForTest(server, export string) {
	r.provisionNFS = func(_ context.Context, cfg RunConfig, agentID string, _, _ int) (*cloudRunNFSProvisionPaths, error) {
		return &cloudRunNFSProvisionPaths{
			server:              server,
			workspaceExportPath: export + "/projects/" + cfg.ProjectID + "/workspace",
			homeExportPath:      export + "/projects/" + cfg.ProjectID + "/agents/" + agentID + "/home",
		}, nil
	}
}

// resolveConfig ensures that ProjectID and Location are populated. When both
// are empty (auto-detected Cloud Run environment with no explicit settings),
// this method discovers them from the GCE metadata server. The resolution is
// idempotent and retryable — on success the result is cached; on failure
// subsequent calls will retry, allowing recovery from transient errors.
//
// This fills the gap described in NewCloudRunRuntime: "project/region will be
// discovered from GCP metadata when API calls are made." Without this, Run()
// formats an empty parent ("projects//locations/") causing
// RESOURCE_PROJECT_INVALID from the Cloud Run Instances API.
func (r *CloudRunRuntime) resolveConfig(ctx context.Context) error {
	r.resolveMu.Lock()
	defer r.resolveMu.Unlock()

	if r.resolved {
		return nil
	}

	if r.config.ProjectID != "" && r.config.Location != "" {
		r.resolved = true
		return nil
	}

	projectID := r.config.ProjectID
	if projectID == "" {
		var err error
		projectID, err = metadata.ProjectIDWithContext(ctx)
		if err != nil {
			return fmt.Errorf("cloudrun: auto-detecting ProjectID from GCE metadata: %w", err)
		}
	}

	location := r.config.Location
	if location == "" {
		// On Cloud Run, metadata.Zone() returns a full zone like
		// "projects/NUM/zones/us-central1-1". We need the region
		// portion (e.g. "us-central1"), which is the zone minus
		// the trailing "-<letter/number>" suffix.
		zone, err := metadata.ZoneWithContext(ctx)
		if err != nil {
			return fmt.Errorf("cloudrun: auto-detecting Location from GCE metadata: %w", err)
		}
		// metadata.Zone() returns the bare zone name (e.g. "us-central1-1").
		// Strip the last hyphen-delimited segment to derive the region.
		if idx := strings.LastIndex(zone, "-"); idx > 0 {
			location = zone[:idx]
		} else {
			location = zone
		}
	}

	// Commit both values atomically only after both resolve successfully.
	r.config.ProjectID = projectID
	r.config.Location = location
	r.resolved = true
	return nil
}

func (r *CloudRunRuntime) Name() string { return "cloudrun" }

// HomeReadableByBroker implements BrokerReadableHomeRuntime: Cloud Run
// Instances mount the broker-mounted NFS home leaf directly.
func (r *CloudRunRuntime) HomeReadableByBroker() bool { return true }

var _ BrokerReadableHomeRuntime = (*CloudRunRuntime)(nil)

// ExecAvailable implements ExecCapability: exec needs a configured exec
// connector (IAP).
func (r *CloudRunRuntime) ExecAvailable() bool { return r.exec != nil }

// SupportsEmptyPerAgentWorkspace reports false: Run rejects empty-per-agent
// workspaces (rejectEmptyPerAgentOnCloudRun), so a broker whose default
// runtime is Cloud Run must not advertise the capability.
func (r *CloudRunRuntime) SupportsEmptyPerAgentWorkspace() bool { return false }

// SupportsAttach implements AttachCapableRuntime and reports false: the
// agent terminal path cannot serve interactive attach for Cloud Run
// instances, so the broker refuses attach up front (and reports it as
// unsupported to the Hub) instead of failing after the stream opens. A
// later terminal over conduit may add attach (ptone/scion#2782). The
// cloudrun-sandbox runtime is separate and keeps attach support.
func (r *CloudRunRuntime) SupportsAttach() bool { return false }

var _ AttachCapableRuntime = (*CloudRunRuntime)(nil)

func (r *CloudRunRuntime) ExecUser() string {
	return "scion"
}

// client creates a new Cloud Run Instances client. Caller is responsible for closing.
func (r *CloudRunRuntime) client(ctx context.Context) (cloudrun.InstancesAPI, error) {
	if r.newClient != nil {
		return r.newClient(ctx)
	}
	return cloudrun.NewInstancesClient(ctx, r.clientOpts...)
}

// cloudRunMaxEnvValueBytes is Cloud Run's size cap for a single environment
// variable value (32 KiB). The name has its own cap, so only the value counts.
const cloudRunMaxEnvValueBytes = 32 * 1024

// cloudRunEnvLimit applies cloudRunMaxEnvValueBytes to values only.
var cloudRunEnvLimit = envSizeLimit{maxBytes: cloudRunMaxEnvValueBytes}

// cloudRunRuntimeEnvKeys are set by buildCloudRunInstance after cfg.Env, so
// an env-type secret must not also supply them (no duplicate EnvVar names).
var cloudRunRuntimeEnvKeys = []string{"SCION_HOST_UID", "SCION_HOST_GID", startuplistener.EnvPort, harnessSecretsDirEnvVar, harnessOutputsDirEnvVar}

// cloudRunResolvedAuthTaken reports the names that win over a resolved-auth
// entry on a Cloud Run instance, before env-type secrets are folded into
// cfg.Env: a cfg.Env name, an env-type secret's target, the runtime keys
// (cloudRunRuntimeEnvKeys) and the harness env (cloudRunHarnessEnv), as on
// Docker. buildCloudRunInstance emits the same harness entries, so a name
// the harness env sets is neither staged nor emitted from resolved auth.
func cloudRunResolvedAuthTaken(cfg RunConfig) func(name string) bool {
	harnessEnv, _ := cloudRunHarnessEnv(cfg)
	taken := make(map[string]bool, len(cfg.Env)+len(cfg.ResolvedSecrets)+len(cloudRunRuntimeEnvKeys)+len(harnessEnv))
	for _, e := range cfg.Env {
		k, _, _ := strings.Cut(e, "=")
		taken[k] = true
	}
	for _, s := range cfg.ResolvedSecrets {
		if s.Type == "environment" || s.Type == "" {
			taken[s.Target] = true
		}
	}
	for _, k := range cloudRunRuntimeEnvKeys {
		taken[k] = true
	}
	for _, e := range harnessEnv {
		k, _, _ := strings.Cut(e, "=")
		taken[k] = true
	}
	return func(name string) bool { return taken[name] }
}

// cloudRunHarnessEnvDeniedNames are the names the harness env never sets
// on a Cloud Run instance, whatever their value: sciontool init and the
// runtime own them (the staged blob, its markers and the telemetry
// credential path), so harness env must never pre-empt the staged-secret
// channel. Unlike Docker, a denied name is dropped even when no other
// source sets it. reservedAgentEnvName names, the names sciontool init owns
// (stagedsecrets.ReservedResolvedAuthEnvName) and the GCE_METADATA_
// settings are denied too.
var cloudRunHarnessEnvDeniedNames = map[string]bool{
	stagedsecrets.EnvVar:               true,
	stagedsecrets.HubTokenStagedEnvVar: true,
	telemetryGCPCredentialsEnvVar:      true,
}

// cloudRunHarnessEnvDeniedPrefix marks the GCP metadata settings the hub
// and broker write into cfg.Env (for example SCION_METADATA_MODE and, for
// a native identity, SCION_METADATA_SA_EMAIL): the harness env never sets
// one, so a value the hub did not write can never reach the instance.
const cloudRunHarnessEnvDeniedPrefix = "SCION_METADATA_"

// cloudRunHarnessEnvDeniedGCEPrefix marks the GCE metadata server settings
// (for example GCE_METADATA_HOST): the harness env never redirects the
// instance's metadata server.
const cloudRunHarnessEnvDeniedGCEPrefix = "GCE_METADATA_"

// cloudRunNativeIdentityHarnessEnvDeniedNames are the names the harness env
// never sets on an instance that runs as a broker-resolved identity
// (RunConfig.CloudRunIdentity): each would point GCP clients away from the
// instance's own identity. GOOGLE_CLOUD_PROJECT stays allowed: it is a
// discovery setting, not a credential.
var cloudRunNativeIdentityHarnessEnvDeniedNames = map[string]bool{
	"GOOGLE_APPLICATION_CREDENTIALS": true,
	"CLOUDSDK_CONFIG":                true,
	"NO_GCE_CHECK":                   true,
}

// CloudRunInitFirewallEnv is the setting that turns on sciontool init's
// opt-in firewall (initFirewallEnv in cmd/sciontool/commands/init_netadmin.go).
const CloudRunInitFirewallEnv = "SCION_INIT_FIREWALL"

// CloudRunInitFirewallRefusal is the refusal of the init firewall on a
// Cloud Run Instances "assign" dispatch with native identity, an
// unsupported combination. pkg/runtimebroker refuses it on the broker's
// merged env and Run refuses it on the final instance env, both with this
// text (CloudRunInitFirewallRefused).
const CloudRunInitFirewallRefusal = "the init firewall (" + CloudRunInitFirewallEnv + ") is an unsupported combination with Cloud Run native identity (hub.cloudrun_native_identity); remove one of the two"

// CloudRunInitFirewallRequested parses an SCION_INIT_FIREWALL value exactly
// as sciontool init does (initFirewallRequested in
// cmd/sciontool/commands/init_netadmin.go): surrounding space is trimmed,
// an empty value means off, and anything else goes through
// strconv.ParseBool. A value ParseBool rejects is an error, as init fails
// the start on it. Keep the two in step; pkg/runtime does not import
// cmd/sciontool.
func CloudRunInitFirewallRequested(value string) (bool, error) {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s is not a boolean", CloudRunInitFirewallEnv)
	}
	return on, nil
}

// CloudRunInitFirewallRefused returns the refusal, without an agent
// prefix, for an SCION_INIT_FIREWALL value on a native "assign" dispatch:
// CloudRunInitFirewallRefusal when init would read it as on, the same
// text after "the SCION_INIT_FIREWALL value is invalid; " when init cannot
// parse it (CloudRunInitFirewallRequested), and "" for an off value. The
// text never carries the value.
func CloudRunInitFirewallRefused(value string) string {
	on, err := CloudRunInitFirewallRequested(value)
	if err != nil {
		return "the " + CloudRunInitFirewallEnv + " value is invalid; " + CloudRunInitFirewallRefusal
	}
	if on {
		return CloudRunInitFirewallRefusal
	}
	return ""
}

// cloudRunNativeAssign reports whether the instance runs as a
// broker-resolved identity in mode "assign" (RunConfig.CloudRunIdentity).
func cloudRunNativeAssign(cfg RunConfig) bool {
	return cfg.CloudRunIdentity != nil && cfg.CloudRunIdentity.Mode == store.GCPMetadataModeAssign
}

// checkCloudRunInitFirewall refuses an instance env (the final env
// buildCloudRunInstance computed) that carries SCION_INIT_FIREWALL on a
// native "assign" instance (cloudRunNativeAssign) when init would read it
// as on or cannot parse it (CloudRunInitFirewallRefused). It covers the
// sources the broker's check cannot see, such as the settings and
// harness-config env the agent manager adds to cfg.Env and the harness
// env. Any other instance passes unchanged.
func checkCloudRunInitFirewall(cfg RunConfig, env []*runpb.EnvVar) error {
	if !cloudRunNativeAssign(cfg) {
		return nil
	}
	for _, ev := range env {
		if ev.GetName() != CloudRunInitFirewallEnv {
			continue
		}
		if refusal := CloudRunInitFirewallRefused(ev.GetValue()); refusal != "" {
			return fmt.Errorf("agent %q: %s", cfg.Labels["agent_id"], refusal)
		}
	}
	return nil
}

// cloudRunHarnessEnvDenied reports whether the harness env may not set name
// on a Cloud Run instance. nativeIdentity is set when the instance runs as
// a broker-resolved identity (RunConfig.CloudRunIdentity).
func cloudRunHarnessEnvDenied(name string, nativeIdentity bool) bool {
	if nativeIdentity && cloudRunNativeIdentityHarnessEnvDeniedNames[name] {
		return true
	}
	return cloudRunHarnessEnvDeniedNames[name] || reservedAgentEnvName(name) ||
		stagedsecrets.ReservedResolvedAuthEnvName(name) ||
		strings.HasPrefix(name, cloudRunHarnessEnvDeniedPrefix) ||
		strings.HasPrefix(name, cloudRunHarnessEnvDeniedGCEPrefix)
}

// cloudRunHarnessEnv returns the harness env entries (harnessEnvEntries) a
// Cloud Run instance receives, sorted by name, and the sorted names it
// denied (cloudRunHarnessEnvDenied). GetEnv gets cfg.HomeDir, the
// broker-side host path per the {{ .AgentHome }} contract, as on Docker
// and Kubernetes. A name cfg.Env or a runtime key (cloudRunRuntimeEnvKeys)
// sets is left out: those win over the harness env, as on Docker.
//
// It runs twice per start, once for Run's staged split
// (cloudRunResolvedAuthTaken) and once in buildCloudRunInstance, and three
// times on a native "assign" start, where Run's early init firewall check
// builds the instance once more. So GetEnv and GetTelemetryEnv are called
// two or three times per Cloud Run start; this assumes they are
// deterministic and side-effect free, as every in-tree harness is.
// Otherwise the name sets could differ.
func cloudRunHarnessEnv(cfg RunConfig) (entries, denied []string) {
	sourced, denied := cloudRunHarnessEnvWithSource(cfg)
	if len(sourced) == 0 {
		return nil, denied
	}
	entries = make([]string, 0, len(sourced))
	for _, e := range sourced {
		entries = append(entries, e.Key+"="+e.Value)
	}
	return entries, denied
}

func cloudRunHarnessEnvWithSource(cfg RunConfig) (entries []harnessEnvEntry, denied []string) {
	all := harnessEnvEntriesWithSource(cfg, cfg.HomeDir)
	if len(all) == 0 {
		return nil, nil
	}
	set := make(map[string]bool, len(cfg.Env)+len(cloudRunRuntimeEnvKeys))
	for _, e := range cfg.Env {
		k, _, _ := strings.Cut(e, "=")
		set[k] = true
	}
	for _, k := range cloudRunRuntimeEnvKeys {
		set[k] = true
	}
	for _, e := range all {
		if cloudRunHarnessEnvDenied(e.Key, cfg.CloudRunIdentity != nil) {
			denied = append(denied, e.Key)
			continue
		}
		if set[e.Key] {
			continue
		}
		entries = append(entries, e)
	}
	return entries, denied
}

// foldCloudRunSecretsAndAuth splits resolved auth between plain and staged
// entries and folds non-colliding env-type secrets (plus staged extras) into
// cfg.Env before buildCloudRunInstance runs. Shared by Run and env-emission
// parity tests so both exercise the exact same pre-fold sequence.
func foldCloudRunSecretsAndAuth(cfg *RunConfig, hubToken string, harnessSecrets []stagedsecrets.HarnessSecret) (secretEnvTargets []string, resolvedAuthStaged map[string]string, sizes stagedSizes, err error) {
	_, resolvedAuthStaged = splitResolvedAuthEnv(cfg.ResolvedAuth, cloudRunResolvedAuthTaken(*cfg))
	secretEnvTargets, sizes, err = applyStagedSecretsToEnvExtras(cfg, cloudRunEnvLimit, stagedExtras{
		HubToken:         hubToken,
		HarnessSecrets:   harnessSecrets,
		ResolvedAuthEnv:  resolvedAuthStaged,
		FieldClassErrors: true,
	}, cloudRunRuntimeEnvKeys...)
	return secretEnvTargets, resolvedAuthStaged, sizes, err
}

// cloudRunOwnerIDs returns the uid and gid the Cloud Run instance runs
// as and owns its NFS workspace with: the broker's own ids for a
// non-NFS backend, otherwise the configured NFS ids with 0 (unset)
// meaning 1000, as in buildCommonRunArgs.
func cloudRunOwnerIDs(cfg RunConfig) (uid, gid int) {
	if cfg.WorkspaceBackendName != "nfs" {
		return os.Getuid(), os.Getgid()
	}
	return nfsOwnerIDs(cfg.NFSUID, cfg.NFSGID)
}

func (r *CloudRunRuntime) Run(ctx context.Context, cfg RunConfig) (string, error) {
	// Project SSH git keys cannot be delivered strictly in-memory on Cloud Run
	// (the instance API stores env vars in the persistent control-plane spec).
	// Fail fast with a typed failure before any provisioning or API call.
	if hasGitSSH(cfg.GitSSH) {
		return "", newGitSSHUnsupportedByRuntimeFailure("cloudrun")
	}
	// Checked before anything is resolved or provisioned: other than a
	// clone-per-agent agent, which mounts its own workspace on the share,
	// this runtime mounts the project's shared NFS workspace (see
	// provisionCloudRunNFS), which would break empty-per-agent and
	// worktree-per-agent isolation.
	if err := rejectEmptyPerAgentOnCloudRun(cfg); err != nil {
		return "", err
	}
	if err := rejectWorktreePerAgentOnCloudRun(cfg); err != nil {
		return "", err
	}
	// Also checked up front: buildCloudRunInstance mounts the workspace,
	// agent home and staged files only from the NFS share, so an instance
	// on any other backend has none of them and can never run.
	if err := rejectNonNFSOnCloudRun(cfg); err != nil {
		return "", err
	}
	if _, _, err := r.cloudRunSharedDirVolumes(cfg); err != nil {
		return "", err
	}
	if _, _, err := r.cloudRunAppSnapshotVolume(cfg); err != nil {
		return "", err
	}
	if err := r.checkOwnerLabel(cfg); err != nil {
		return "", err
	}
	// A broker-resolved identity with no account is refused before
	// anything is provisioned: it never falls back to the configured
	// account (hub.cloudrun_native_identity, fail closed).
	if err := checkCloudRunIdentity(cfg); err != nil {
		return "", err
	}
	// The instance's CPU and memory from the resolved resources, checked
	// against the Cloud Run limits before anything is provisioned or any
	// API call is made.
	resources, err := cloudRunContainerResources(cfg.Resources)
	if err != nil {
		return "", err
	}
	// The instance mounts its own home leaf from the NFS share in every
	// homes mode, never cfg.HomeDir, so the hub-issued credential pkg/agent
	// wrote there is carried in the staged blob (Staged.HubToken, never an
	// env var of its own) and sciontool init writes it to the instance's
	// token file. A refused read stages nothing and is reported by
	// condition only; the instance then logs that its hub client is not
	// configured.
	hubToken, hubTokenCond := readCloudRunHubToken(cfg.HomeDir)
	if hubTokenCond != "" {
		runtimeLog().Warn("Cloud Run start: the agent's hub credential is not staged",
			"agent_id", cfg.Labels["agent_id"], "condition", hubTokenCond)
	}
	// The harness bundle's staged secrets are never copied onto the share
	// (cloudRunHomeExcludes): they travel in the staged blob
	// (Staged.HarnessSecrets) and sciontool init writes them into the
	// in-memory volume (cloudRunMemVolume).
	harnessSecrets, err := readCloudRunHarnessSecrets(cfg.HomeDir, cfg.Labels["agent_id"])
	if err != nil {
		return "", err
	}
	// Resolved-auth entries that are not discovery settings travel in the
	// staged blob (splitResolvedAuthEnv), with the Docker rules: cfg.Env, an
	// env-type secret and the runtime keys win over resolved auth. The
	// discovery settings are emitted as plain env by buildCloudRunInstance.
	// Deliver resolved secrets through the instance env: env-type secrets as
	// plain variables, file secrets, the hub credential, the
	// harness secrets and the staged resolved-auth entries as the staged
	// blob that sciontool init writes out.
	// Done before any provisioning so an oversized blob fails fast; its
	// error names only the largest field class. The blob's sizes (never
	// names or values) are logged at every start.
	secretEnvTargets, _, sizes, err := foldCloudRunSecretsAndAuth(&cfg, hubToken, harnessSecrets)
	runtimeLog().Info("Cloud Run start: staged secrets size",
		"agent_id", cfg.Labels["agent_id"], "total_bytes", sizes.Total, "limit_bytes", cloudRunMaxEnvValueBytes,
		"hub_credential_bytes", sizes.HubToken, "file_secrets_bytes", sizes.FileSecrets, "harness_secrets_bytes", sizes.HarnessSecrets,
		"resolved_auth_bytes", sizes.ResolvedAuthEnv)
	if err != nil {
		return "", fmt.Errorf("cloudrun: %w", err)
	}
	if err := r.resolveConfig(ctx); err != nil {
		return "", fmt.Errorf("failed to resolve Cloud Run config: %w", err)
	}
	parent := r.parent()
	agentID := cfg.Labels["agent_id"]
	if agentID == "" {
		return "", fmt.Errorf("agent_id label is required")
	}
	instanceID := cloudRunInstanceID(agentID)

	uid, gid := cloudRunOwnerIDs(cfg)

	// The init firewall on a native "assign" instance, checked on the
	// instance env (every source, harness env included) before anything
	// is provisioned and before any Instances API call. Without NFS paths
	// buildCloudRunInstance leaves out only the harness secrets and
	// outputs directory settings and the volumes, so the setting reads the
	// same as in the instance built below.
	if cloudRunNativeAssign(cfg) {
		envInst, err := r.buildCloudRunInstance(cfg, uid, gid, nil)
		if err != nil {
			return "", err
		}
		if err := checkCloudRunInitFirewall(cfg, envInst.Containers[0].GetEnv()); err != nil {
			return "", err
		}
	}

	// Async-launch gate before the NFS workspace and agent directories
	// are provisioned (ptone/scion#4761); a no-op on the
	// synchronous path. Nothing has been written yet.
	hooks := cfg.launchHooks()
	if err := hooks.checkpoint(ctx, CheckpointStepWorkspaceProvision); err != nil {
		return "", err
	}

	provision := r.provisionCloudRunNFS
	if r.provisionNFS != nil {
		provision = r.provisionNFS
	}
	nfsPaths, err := provision(ctx, cfg, agentID, uid, gid)
	if err != nil {
		return "", err
	}
	// The instance's home is the agent's home leaf on the share in every
	// homes mode, so the provisioned home is copied onto it at every start
	// (provisionCloudRunHome). It runs only once this start owns the
	// instance: before the create, or before starting this run's own
	// existing instance, never when another run holds the instance ID, so a
	// conflicting or racing start never rewrites a live instance's home.
	// provisionCloudRunNFS always returns the leaf's host path; only a test
	// provisioning stub may leave it empty.
	deliverHome := func() error {
		if cfg.HomeDir == "" || nfsPaths == nil || nfsPaths.homeHostPath == "" {
			return nil
		}
		hooks.progress(api.LaunchStepHomeSync)
		return provisionCloudRunHome(cfg, nfsPaths, uid, gid)
	}

	c, err := r.client(ctx)
	if err != nil {
		nfsPaths.rollbackCreated(err)
		return "", fmt.Errorf("failed to create client: %w", err)
	}
	defer func() { _ = c.Close() }()

	// The instance this start computes. It is built before the read, so an
	// existing instance is reused only when it matches (ptone/scion#7297).
	inst, err := r.buildCloudRunInstance(cfg, uid, gid, nfsPaths)
	if err != nil {
		if nfsPaths != nil {
			nfsPaths.rollbackCreated(err)
		}
		return "", err
	}
	inst.Containers[0].Resources = resources
	// The init firewall on a native "assign" instance, checked on the
	// final instance env (every source, harness env included) before any
	// Instances API call; the agent directories this start created go
	// again.
	// Defense in depth: the early check above should already have refused.
	if err := checkCloudRunInitFirewall(cfg, inst.Containers[0].GetEnv()); err != nil {
		nfsPaths.rollbackCreated(err)
		return "", err
	}
	secretEnv := map[string]bool{stagedsecrets.EnvVar: true}
	for _, name := range secretEnvTargets {
		secretEnv[name] = true
	}
	runID := cfg.Labels[api.LabelRunID]
	runKey := sanitizeGCPLabelKey(api.LabelRunID)
	want := sanitizeGCPLabelValue(runID)
	bounds := r.readyBounds()

	// Check if the instance already exists
	getReq := &runpb.GetInstanceRequest{
		Name: fmt.Sprintf("%s/instances/%s", parent, instanceID),
	}
	existing, err := c.GetInstance(ctx, getReq, defaultCallOpts...)
	if err == nil {
		if existing == nil {
			// Not an unlabelled legacy instance with no etag: refuse
			// rather than reuse it unchecked.
			return "", fmt.Errorf("failed to get instance %s: GetInstance returned no instance", instanceID)
		}
		// Instance exists. The instance ID is deterministic per agent, so
		// it may belong to another run (Start's pre-clean normally deletes
		// it first; this is reached after a failed listing or a race). The
		// Instances API (cloud.google.com/go/run v1.21.0) has no
		// UpdateInstance, so an instance's labels change only by recreating
		// it, and reusing another run's instance would serve this run under
		// that run's label: refuse it with ErrRunConflict (ptone/scion#2550).
		run := existing.GetLabels()[runKey]
		if want != "" && run != "" && run != want && existing.GetDeleteTime() == nil {
			runtimeLog().Info("Cloud Run instance of another run holds the agent's instance ID; not reusing it",
				"instance", instanceID, "run_id", want, "instance_run_id", run)
			return "", fmt.Errorf("instance %s belongs to run %q, not %q: %w", instanceID, run, want, ErrRunConflict)
		}
		reuse, err := r.reuseOrClearExisting(ctx, c, cfg, getReq.Name, existing, inst, secretEnv, want, bounds, hooks)
		if err != nil {
			return "", err
		}
		if reuse {
			return r.startExistingInstance(ctx, c, parent, getReq.Name, existing, runID, want, run, deliverHome, hubToken != "", len(harnessSecrets) > 0, bounds, hooks)
		}
		// The existing instance is gone: create this start's below.
	} else if status.Code(err) != codes.NotFound {
		return "", fmt.Errorf("failed to get instance %s: %w", instanceID, err)
	}

	// Instance doesn't exist, proceed to create. The home is provisioned
	// first; a failure removes the agent directories this start created
	// (only empty ones).
	if err := deliverHome(); err != nil {
		nfsPaths.rollbackCreated(err)
		return "", err
	}
	logCloudRunResources(instanceID, resources, cfg.Resources)

	req := &runpb.CreateInstanceRequest{
		Parent:     parent,
		InstanceId: instanceID,
		Instance:   inst,
	}

	// Async-launch gate immediately before CreateInstance
	// (ptone/scion#4761); a no-op on the synchronous path. No create has
	// been issued, so the agent directories this start created go again.
	if err := hooks.checkpoint(ctx, CheckpointStepInstanceCreate); err != nil {
		nfsPaths.rollbackCreated(err)
		return "", err
	}
	// The handle is reported before the create is issued, so a create cut
	// off mid-request still leaves the launch's cleanup something to
	// delete. With the hooks active the create starts in doubt: until it
	// is observed, DeleteResource re-polls a NotFound instead of treating
	// it as gone (cloudRunCreatesInDoubt).
	if hooks.active() {
		markCloudRunCreateInDoubt(ctx, getReq.Name, runID)
	}
	hooks.created(api.ResourceHandle{Kind: api.ResourceKindCloudRunInstance, Namespace: parent, Name: instanceID, UID: runID})

	// CreateInstance is issued at most once per Run; nothing below
	// re-issues it.
	var first *runpb.Instance
	op, err := c.CreateInstance(ctx, req, defaultCallOpts...)
	switch {
	case err != nil && status.Code(err) == codes.AlreadyExists && ctx.Err() == nil && cfg.CloudRunIdentity != nil:
		// With a broker-resolved identity, an instance holding the ID
		// cannot be shown to have been created by this Run: the refused
		// create returned no operation (it may also be this Run's own
		// create, retried after it landed). It is never adopted.
		clearCloudRunCreateInDoubt(getReq.Name, runID)
		runtimeLog().Info("Cloud Run create found an instance that cannot be shown to be this start's; not adopting it under a native identity",
			"instance", instanceID, "agent_id", agentID, "run_id", want)
		return "", fmt.Errorf("agent %q: instance %s holds the ID and cannot be shown to have been created by this start, so it is not adopted under a native identity: %w: %w", agentID, instanceID, ErrRunConflict, err)
	case err != nil && status.Code(err) == codes.AlreadyExists && ctx.Err() == nil:
		// An instance holds the ID (a client retry of a create that had
		// landed, or another start racing this one). It is adopted only
		// when it is this run's and matches this start's spec.
		clearCloudRunCreateInDoubt(getReq.Name, runID)
		adopted, aerr := adoptCloudRunInstance(ctx, c, getReq.Name, inst, secretEnv, want, err)
		if aerr != nil {
			return "", aerr
		}
		first = adopted
	case err != nil:
		if cloudRunServerRejected(ctx, err) {
			clearCloudRunCreateInDoubt(getReq.Name, runID)
			// The server refused the create (for example a missing actAs
			// permission): no instance exists or will appear, so the agent
			// directories this start created are removed again. A create
			// that may still land keeps them.
			nfsPaths.rollbackCreated(err)
			return "", fmt.Errorf("failed to create instance (not retried): %w", err)
		}
		return "", fmt.Errorf("failed to create instance: %w", err)
	default:
		created, err := op.Wait(ctx)
		if err != nil {
			return "", fmt.Errorf("wait for create operation failed: %w", err)
		}
		// The create has finished, so it cannot appear later. That is not
		// proof the instance exists: the operation succeeds even when the
		// instance was deleted while it ran (ptone/scion#4760). The wait
		// below reads it.
		clearCloudRunCreateInDoubt(getReq.Name, runID)
		first = created
	}

	target := cloudRunReadyTarget{name: getReq.Name, runID: want, created: true}
	if _, err := waitCloudRunInstance(ctx, c, target, first, bounds, hooks); err != nil {
		r.deleteOwnAfterFailedWait(ctx, c, getReq.Name, runID, err)
		return "", err
	}
	return instanceID, nil
}

// reuseOrClearExisting decides what Run does with existing, the instance
// read under the agent's instance ID, which is not another run's live
// instance. It reports true when existing is reused as is: this run's own
// instance (or any instance, for a start with no run ID) whose spec
// matches inst (cloudRunSpecDiff). A start with no run ID refuses a
// labelled instance that differs. Otherwise it removes existing and waits
// until it is gone, so Run creates a fresh instance:
//   - an instance being deleted (delete_time set) is only waited for;
//   - a legacy instance with no run label, or this run's instance with a
//     differing spec, is deleted run-checked (another run's instance is
//     never deleted) and then waited for.
//
// With a broker-resolved identity (cfg.CloudRunIdentity) it never reports
// true: see clearExistingForIdentity.
func (r *CloudRunRuntime) reuseOrClearExisting(ctx context.Context, c cloudrun.InstancesAPI, cfg RunConfig, name string, existing, inst *runpb.Instance, secretEnv map[string]bool, want string, bounds cloudRunReadyBounds, hooks launchHooks) (bool, error) {
	short := cloudRunShortInstanceID(name)
	if existing.GetDeleteTime() != nil {
		runtimeLog().Info("Cloud Run instance is being deleted; waiting for it before the create",
			"instance", short, "run_id", want)
		// The instance created next has the same name, so the exec key
		// cached for the one being deleted is dropped.
		r.forgetExecKey(short)
		return false, waitCloudRunInstanceGone(ctx, c, name, bounds)
	}
	run := existing.GetLabels()[sanitizeGCPLabelKey(api.LabelRunID)]
	diff := cloudRunSpecDiff(existing, inst, secretEnv)
	if cfg.CloudRunIdentity != nil {
		return false, r.clearExistingForIdentity(ctx, c, cfg, name, existing, run, want, diff, bounds, hooks)
	}
	if (run == want || want == "") && len(diff) == 0 {
		if want == "" && run != "" {
			// A start with no run ID reuses a matching instance labelled
			// with a run; it is not adopted silently. Names and state only.
			runtimeLog().Info("Cloud Run start with no run ID: reusing a matching instance labelled with a run",
				"instance", short, "instance_run_id", run, "state", describeCloudRunInstance(existing))
		}
		return true, nil
	}
	if want == "" && run != "" {
		// Without a run ID the delete could not be run-checked, so a
		// labelled instance is never deleted here.
		return false, fmt.Errorf("instance %s of run %q differs from this start's spec (%s), and a start with no run ID does not recreate it: %w",
			short, run, strings.Join(diff, ", "), ErrRunConflict)
	}
	// Only field names and the run IDs are logged, never values.
	runtimeLog().Info("Cloud Run start: recreating the existing instance",
		"instance", short, "run_id", want, "instance_run_id", run, "legacy", run == "",
		"changed_fields", strings.Join(diff, ","))
	// The delete is by the deterministic instance ID, so an async launch
	// checkpoints first, as Start's pre-clean does.
	if err := hooks.checkpoint(ctx, CheckpointStepPreClean); err != nil {
		return false, err
	}
	ref := RunRef{ID: short, RunID: cfg.Labels[api.LabelRunID]}
	err := r.instanceOpWith(ctx, c, ref, "delete", false, func(c cloudrun.InstancesAPI, name, etag string) (cloudrun.InstanceOperation, error) {
		return c.DeleteInstance(ctx, &runpb.DeleteInstanceRequest{Name: name, Etag: etag}, defaultCallOpts...)
	})
	// The recreated instance has the same name, so the exec key cached for
	// the deleted one is dropped, also after a failed delete, as Delete does.
	r.forgetExecKey(short)
	if err != nil {
		return false, fmt.Errorf("cloudrun: failed to remove instance %s before recreating it: %w", short, err)
	}
	return false, waitCloudRunInstanceGone(ctx, c, name, bounds)
}

// clearExistingForIdentity handles, for reuseOrClearExisting, an instance
// that holds the agent's instance ID, is not being deleted and is not
// another run's live instance (Run refuses that one), when the dispatch
// carries a broker-resolved identity (hub.cloudrun_native_identity). Such
// an instance is never started, even when its spec matches: an identity
// change or a secret change must reach a new instance, and the Instances
// API cannot update either in place. So:
//   - an instance with no run label, or a start with no run ID, cannot be
//     matched to this run and is refused with ErrRunConflict, naming the
//     agent; nothing is deleted, and the exec key cached for the instance
//     ID is dropped, since the name belongs to an instance this run cannot
//     attribute;
//   - this run's own instance is deleted run-checked and strict
//     (instanceOpWith): one that has no run label at the delete's own read
//     is refused like the first case, its exec key dropped as well.
//     Otherwise the exec key cached for it is dropped, and the instance is
//     waited for until it is gone; Run then creates a new one with the
//     current account and staged secrets, and waits for it to be ready. A
//     delete that finds the instance already gone is not an error.
//
// The identity labels are compared and logged as hashes only, with the
// names of the fields whose spec differs.
func (r *CloudRunRuntime) clearExistingForIdentity(ctx context.Context, c cloudrun.InstancesAPI, cfg RunConfig, name string, existing *runpb.Instance, run, want string, diff []string, bounds cloudRunReadyBounds, hooks launchHooks) error {
	short := cloudRunShortInstanceID(name)
	agentID := cfg.Labels["agent_id"]
	// run != want is reached only if Run's check of another run's live
	// instance changes; dropping the cached exec key there is harmless (a
	// new key is signed when next needed).
	if run == "" || want == "" || run != want {
		runtimeLog().Info("Cloud Run instance that cannot be matched to this start's run holds the agent's instance ID; not replacing it under a native identity",
			"instance", short, "agent_id", agentID, "run_id", want, "instance_run_id", run)
		r.forgetExecKey(short)
		return fmt.Errorf("agent %q: existing instance %s cannot be matched to this start's run, so it is neither started nor replaced: %w", agentID, short, ErrRunConflict)
	}
	have := existing.GetLabels()[cloudRunIdentityLabel]
	next := cloudRunIdentityHash(cfg.CloudRunIdentity.ServiceAccount)
	runtimeLog().Info("Cloud Run start: replacing this run's existing instance; it is never started in place under a native identity",
		"instance", short, "agent_id", agentID, "run_id", want, "identity_label", have, "identity_label_next", next,
		"identity_changed", have != next, "changed_fields", strings.Join(diff, ","))
	// The delete is by the deterministic instance ID, so an async launch
	// checkpoints first, as Start's pre-clean does.
	if err := hooks.checkpoint(ctx, CheckpointStepPreClean); err != nil {
		return err
	}
	// Strict: an instance that, on the delete's own read, has no run label
	// cannot be attributed to this run and is not deleted.
	ref := RunRef{ID: short, RunID: cfg.Labels[api.LabelRunID]}
	err := r.instanceOpWith(ctx, c, ref, "delete", true, func(c cloudrun.InstancesAPI, name, etag string) (cloudrun.InstanceOperation, error) {
		return c.DeleteInstance(ctx, &runpb.DeleteInstanceRequest{Name: name, Etag: etag}, defaultCallOpts...)
	})
	if errors.Is(err, errCloudRunUnlabelled) {
		runtimeLog().Info("Cloud Run instance without a run label holds the agent's instance ID at the delete's read; not replacing it under a native identity",
			"instance", short, "agent_id", agentID, "run_id", want)
		r.forgetExecKey(short)
		return fmt.Errorf("agent %q: existing instance %s cannot be matched to this start's run, so it is neither started nor replaced: %w", agentID, short, ErrRunConflict)
	}
	// The new instance has the same name, so the exec key cached for the
	// deleted one is dropped, also after a failed delete, as Delete does.
	r.forgetExecKey(short)
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("cloudrun: failed to remove instance %s before recreating it: %w", short, err)
	}
	return waitCloudRunInstanceGone(ctx, c, name, bounds)
}

// startExistingInstance starts existing, this run's own matching instance
// (reuseOrClearExisting), and waits until it is ready. Its home is
// provisioned before it is started.
func (r *CloudRunRuntime) startExistingInstance(ctx context.Context, c cloudrun.InstancesAPI, parent, name string, existing *runpb.Instance, runID, want, run string, deliverHome func() error, hubTokenStaged, harnessSecretsStaged bool, bounds cloudRunReadyBounds, hooks launchHooks) (string, error) {
	instanceID := cloudRunShortInstanceID(name)
	if err := hooks.checkpoint(ctx, CheckpointStepInstanceStart); err != nil {
		return "", err
	}
	if err := deliverHome(); err != nil {
		return "", err
	}
	// Only this run's own instance is reported: a legacy instance with
	// no run label is not this launch's to clean up (DeleteResource
	// would skip it anyway).
	if want != "" && run == want {
		hooks.created(api.ResourceHandle{Kind: api.ResourceKindCloudRunInstance, Namespace: parent, Name: instanceID, UID: runID})
	}
	// The instance matches this start's secret-backed env
	// (cloudRunSpecDiff), so its staged secrets are the ones this start
	// computed. When a crash or kill left a newer token file in the
	// instance's home, sciontool init keeps it (its iat rule).
	if hubTokenStaged || harnessSecretsStaged {
		runtimeLog().Info("Cloud Run start: reusing the existing instance; its staged secrets match this start's",
			"instance", instanceID)
	}
	// The start carries the read's etag, meant to keep an instance
	// replaced after the read from being started. Whether the API
	// enforces it on a start is unverified; it does not on a delete
	// (ptone/scion#4760). A start refused while the instance settles (a
	// stop still in progress) is retried within the wait's bounds
	// (startCloudRunInstanceSettled).
	op, read, bounds, err := startCloudRunInstanceSettled(ctx, c, name, existing, want, bounds)
	if err != nil {
		return "", err
	}
	started, err := op.Wait(ctx)
	if err != nil {
		return "", fmt.Errorf("wait for start operation failed: %w", err)
	}
	target := cloudRunReadyTarget{name: name, runID: want, legacyOK: true, minGeneration: read.GetGeneration()}
	if _, err := waitCloudRunInstance(ctx, c, target, started, bounds, hooks); err != nil {
		r.deleteOwnAfterFailedWait(ctx, c, name, want, err)
		return "", err
	}
	return instanceID, nil
}

// adoptCloudRunInstance reads the instance a create found already
// present (AlreadyExists) and returns it when it may be adopted: this
// run's instance (want, never "" here), not being deleted, whose spec
// matches inst. Any other instance is refused with a clear error and
// left as it is: another run's, a legacy one with no run label, one being
// deleted, or this run's with a differing spec. Each refusal wraps
// createErr, the create's AlreadyExists. The create is never re-issued.
func adoptCloudRunInstance(ctx context.Context, c cloudrun.InstancesAPI, name string, inst *runpb.Instance, secretEnv map[string]bool, want string, createErr error) (*runpb.Instance, error) {
	short := cloudRunShortInstanceID(name)
	got, err := c.GetInstance(ctx, &runpb.GetInstanceRequest{Name: name}, defaultCallOpts...)
	if err != nil {
		return nil, fmt.Errorf("cloudrun: create of instance %s found it present (%w), and reading it failed: %w", short, createErr, err)
	}
	if got == nil {
		return nil, fmt.Errorf("cloudrun: create of instance %s found it present, and GetInstance returned no instance: %w", short, createErr)
	}
	run := got.GetLabels()[sanitizeGCPLabelKey(api.LabelRunID)]
	if want == "" || run != want {
		runtimeLog().Info("Cloud Run create found an instance of another run; not adopting it",
			"instance", short, "run_id", want, "instance_run_id", run)
		return nil, fmt.Errorf("instance %s already exists under run %q, not %q; not adopted: %w: %w", short, run, want, ErrRunConflict, createErr)
	}
	if got.GetDeleteTime() != nil {
		return nil, fmt.Errorf("cloudrun: instance %s of this run already exists and is being deleted; not adopted: %w", short, createErr)
	}
	if diff := cloudRunSpecDiff(got, inst, secretEnv); len(diff) > 0 {
		runtimeLog().Info("Cloud Run create found this run's instance with a different spec; not adopting it",
			"instance", short, "run_id", want, "changed_fields", strings.Join(diff, ","))
		return nil, fmt.Errorf("cloudrun: instance %s of this run already exists with different %s; not adopted: %w", short, strings.Join(diff, ", "), createErr)
	}
	runtimeLog().Info("Cloud Run create found this run's own instance; adopting it", "instance", short, "run_id", want)
	return got, nil
}

// deleteOwnAfterFailedWait removes this run's instance name after its
// wait ended without a ready instance because it ended or the cap was
// reached. The delete is strict and run-checked (instanceOpWith), so
// another run's or a legacy instance is never touched. Other wait errors
// (a refusal, another run's instance, a deleted instance, ctx ending)
// delete nothing: the launch's cleanup holds the created handle. A failed
// delete is logged; the wait's error is what Run returns.
func (r *CloudRunRuntime) deleteOwnAfterFailedWait(ctx context.Context, c cloudrun.InstancesAPI, name, runID string, waitErr error) {
	if runID == "" || ctx.Err() != nil {
		return
	}
	if !errors.Is(waitErr, errCloudRunInstanceEnded) && !errors.Is(waitErr, errCloudRunReadyCap) {
		return
	}
	short := cloudRunShortInstanceID(name)
	err := r.instanceOpWith(ctx, c, RunRef{ID: short, RunID: runID}, "delete", true, func(c cloudrun.InstancesAPI, name, etag string) (cloudrun.InstanceOperation, error) {
		return c.DeleteInstance(ctx, &runpb.DeleteInstanceRequest{Name: name, Etag: etag}, defaultCallOpts...)
	})
	// As Delete does, the deleted instance's cached exec key is dropped.
	r.forgetExecKey(short)
	if err != nil {
		runtimeLog().Warn("Cloud Run start failed and its instance was not removed; the launch cleanup or the next start removes it",
			"instance", short, "run_id", runID, "error", err)
	}
}

// buildCloudRunInstance computes the instance Run creates for cfg. Its
// environment follows the Docker order (buildCommonRunArgs); for a name
// set by more than one source, the later source in this list wins:
//  1. resolved auth: the discovery names as plain env, every other entry
//     in the staged blob (splitResolvedAuthEnv, Run);
//  2. the harness env: Harness.GetEnv, then Harness.GetTelemetryEnv when
//     telemetry is enabled (cloudRunHarnessEnv);
//  3. cfg.Env, with the env-type secrets folded into it for names it does
//     not set (applyStagedSecretsToEnvExtras, Run), and the runtime keys
//     (cloudRunRuntimeEnvKeys).
//
// The template fallback then fills only names no source set. A reserved
// name (reservedAgentEnvName, the staged blob markers; not
// secret.IsReservedEnvTarget) never reaches the instance from any source,
// and the harness env never sets a name cloudRunHarnessEnvDenied reports,
// so the SCION_METADATA_* settings in cfg.Env are always the hub's.
func (r *CloudRunRuntime) buildCloudRunInstance(cfg RunConfig, uid, gid int, nfsPaths *cloudRunNFSProvisionPaths) (*runpb.Instance, error) {
	var envVars []*runpb.EnvVar
	withheld := newHookWithheldTracker(cfg)
	appendEnv := func(name, value string, isWithheld bool) {
		envVars = append(envVars, &runpb.EnvVar{
			Name:   name,
			Values: &runpb.EnvVar_Value{Value: value},
		})
		withheld.Record(name, isWithheld)
	}
	for _, e := range cfg.Env {
		parts := strings.SplitN(e, "=", 2)
		if nfsPaths != nil && (parts[0] == harnessSecretsDirEnvVar || parts[0] == harnessOutputsDirEnvVar) {
			// Set below, pointing into the in-memory volume.
			continue
		}
		if len(parts) == 2 {
			appendEnv(parts[0], parts[1], withheld.IsConfigHC(parts[0]))
		}
	}

	appendEnv("SCION_HOST_UID", fmt.Sprintf("%d", uid), false)
	appendEnv("SCION_HOST_GID", fmt.Sprintf("%d", gid), false)
	// The harness secrets and outputs directories on the in-memory volume
	// (cloudRunMemVolume), mounted with the NFS volumes below.
	if nfsPaths != nil {
		appendEnv(harnessSecretsDirEnvVar, k8sHarnessSecretsDir, false)
		appendEnv(harnessOutputsDirEnvVar, k8sHarnessOutputsDir, false)
	}
	// sciontool init opens the startup listener on this port, which the
	// container's startup probe below checks.
	appendEnv(startuplistener.EnvPort, strconv.Itoa(startuplistener.Port), false)

	// The harness env (GetEnv, then GetTelemetryEnv when telemetry is
	// enabled), with the Docker rules: cfg.Env (with the env-type secrets
	// folded into it) and the runtime keys above win, and an empty value
	// is skipped. It wins over resolved auth and the template fallback
	// below, which treat its names as set; Run's staged split
	// (cloudRunResolvedAuthTaken) leaves the same names out. A denied name
	// (cloudRunHarnessEnvDenied) is dropped and logged by name only.
	harnessEnv, deniedHarnessEnv := cloudRunHarnessEnvWithSource(cfg)
	for _, e := range harnessEnv {
		appendEnv(e.Key, e.Value, e.FromTemplate)
	}
	if len(deniedHarnessEnv) > 0 {
		runtimeLog().Warn("Cloud Run start: harness env names not applied; the runtime owns them",
			"agent_id", cfg.Labels["agent_id"], "names", strings.Join(deniedHarnessEnv, ","))
	}

	emitted := make(map[string]bool, len(envVars))
	for _, ev := range envVars {
		emitted[ev.GetName()] = true
	}

	// Resolved-auth discovery settings (for example the claude vertex-ai
	// variables) as plain env, with the Docker rules: cfg.Env, the env-type
	// secrets folded into it and the runtime keys above win, and an empty
	// value is skipped. Without this the harness's env overlay supplies
	// those names instead, with unexpanded ${VAR} placeholder text. The
	// other resolved-auth entries are in the staged blob (Run); they count
	// as set for the template fallback below, as on Docker, without being
	// emitted here.
	plainAuth, stagedAuth := splitResolvedAuthEnv(cfg.ResolvedAuth, func(name string) bool { return emitted[name] })
	for _, e := range plainAuth {
		k, v, _ := strings.Cut(e, "=")
		appendEnv(k, v, false)
		emitted[k] = true
	}
	for k := range stagedAuth {
		emitted[k] = true
	}

	// The template env fallback (ptone/scion#4524) is the LAST env step:
	// only names no source above set (env-type secrets are already folded
	// into cfg.Env), never a suppressed key.
	for _, e := range FallbackEnvEntries(cfg.FallbackEnv, cfg.SuppressedFallbackKeys, emitted) {
		k, v, _ := strings.Cut(e, "=")
		appendEnv(k, v, false)
	}

	workspaceMount := cfg.ContainerWorkspace
	if workspaceMount == "" {
		workspaceMount = "/workspace"
	}

	var volumes []*runpb.Volume
	var volumeMounts []*runpb.VolumeMount

	// Cloud Run NFS volumes take no mount options, so the nosuid,nodev a
	// Runtime Broker adds to its own NFS mounts are not set here: Cloud Run
	// instances run sandboxed, and that is the boundary relied on.
	if nfsPaths != nil {
		volumes = append(volumes, &runpb.Volume{
			Name: "workspace",
			VolumeType: &runpb.Volume_Nfs{
				Nfs: &runpb.NFSVolumeSource{
					Server:   nfsPaths.server,
					Path:     nfsPaths.workspaceExportPath,
					ReadOnly: false,
				},
			},
		})
		volumeMounts = append(volumeMounts, &runpb.VolumeMount{
			Name:      "workspace",
			MountPath: workspaceMount,
		})

		volumes = append(volumes, &runpb.Volume{
			Name: "home",
			VolumeType: &runpb.Volume_Nfs{
				Nfs: &runpb.NFSVolumeSource{
					Server:   nfsPaths.server,
					Path:     nfsPaths.homeExportPath,
					ReadOnly: false,
				},
			},
		})
		volumeMounts = append(volumeMounts, &runpb.VolumeMount{
			Name:      "home",
			MountPath: "/home/" + r.ExecUser(),
		})

		// File secrets travel in SCION_STAGED_SECRETS and are written to their
		// targets by sciontool init (including paths below ~/.scion/secrets),
		// so nothing is mounted over ~/.scion/secrets.
		// The harness secrets and outputs never live on the share: both
		// directories are on an in-memory volume, as in Kubernetes NFS-home
		// pods (k8sMemDir). sciontool init writes the staged harness
		// secrets there.
		volumes = append(volumes, &runpb.Volume{
			Name: cloudRunMemVolume,
			VolumeType: &runpb.Volume_EmptyDir{
				EmptyDir: &runpb.EmptyDirVolumeSource{
					Medium:    runpb.EmptyDirVolumeSource_MEMORY,
					SizeLimit: cloudRunMemVolumeSizeLimit,
				},
			},
		})
		volumeMounts = append(volumeMounts, &runpb.VolumeMount{
			Name:      cloudRunMemVolume,
			MountPath: k8sMemDir,
		})

		sdVols, sdMounts, err := r.cloudRunSharedDirVolumes(cfg)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, sdVols...)
		volumeMounts = append(volumeMounts, sdMounts...)
	}

	if appVol, appMount, err := r.cloudRunAppSnapshotVolume(cfg); err != nil {
		return nil, err
	} else if appVol != nil && appMount != nil {
		volumes = append(volumes, appVol)
		volumeMounts = append(volumeMounts, appMount)
	}

	labels := CloudRunStoredLabels(cfg.Labels)
	// An instance created under a broker-resolved identity records it,
	// hashed, so a later start can log whether the identity changed.
	if cfg.CloudRunIdentity != nil {
		labels[cloudRunIdentityLabel] = cloudRunIdentityHash(cfg.CloudRunIdentity.ServiceAccount)
	}

	// Build the container command. Cloud Run Instances have no TTY, so the
	// harness is wrapped in tmux (which allocates a PTY) following the same
	// pattern as cloudrun-sandbox (buildEntrypoint in
	// cloudrun_sandbox_runtime.go).
	//
	// The image ENTRYPOINT is "sciontool init --" (from scion-base), so we
	// set Args (CMD override) to the tmux-wrapped command. sciontool init
	// receives it as the child process to supervise.
	//
	// Previously, cfg.CommandArgs was passed as Container.Command (which
	// overrides ENTRYPOINT), bypassing both GetCommand() and tmux. The CLI
	// then ran without a PTY and crashed: "bubbletea: could not open TTY".
	// A reserved name never reaches the instance, whatever its source.
	envVars = slices.DeleteFunc(envVars, func(ev *runpb.EnvVar) bool { return reservedAgentEnvName(ev.GetName()) })
	withheld.DeleteReserved()
	// Emit the runtime-owned hook-withheld marker last, derived directly from
	// the winning provenance of the entries emitted above.
	if marker := withheld.Marker(); marker != "" {
		envVars = append(envVars, &runpb.EnvVar{Name: envpolicy.HookWithheldEnvVar, Values: &runpb.EnvVar_Value{Value: marker}})
	}
	container := &runpb.Container{
		Name:         "scion-agent",
		Image:        cfg.Image,
		WorkingDir:   workspaceMount,
		Env:          envVars,
		VolumeMounts: volumeMounts,
		// The agent serves nothing, so without an explicit probe the
		// platform's default TCP startup probe on 8080 never succeeds and
		// the instance is restarted about every 4 minutes. Probe sciontool's
		// startup listener instead: every 10s, up to 24 failures (a 240s
		// budget, the same as the default probe's).
		Ports: []*runpb.ContainerPort{{ContainerPort: startuplistener.Port}},
		StartupProbe: &runpb.Probe{
			PeriodSeconds:    10,
			FailureThreshold: 24,
			ProbeType: &runpb.Probe_TcpSocket{
				TcpSocket: &runpb.TCPSocketAction{Port: startuplistener.Port},
			},
		},
	}

	if cfg.NoAuth || cfg.Harness != nil {
		// harnessCmdLine covers both branches (NoAuth checked first,
		// matching the priority order above); ok is always true here.
		cmdLine, _ := harnessCmdLine(cfg, harnessCmdLineOptions{})
		agentWindowCmd := tmuxAgentWindowCmdForConfig("/bin/sh", cmdLine, cfg)
		// Use poll loop instead of attach-session: CRI has no TTY for PID 1,
		// so tmux attach-session would fail with "not a terminal". The poll
		// loop tracks the tmux session's lifetime without needing a terminal,
		// matching the cloudrun-sandbox pattern.
		tmuxCmd := buildTmuxStartCmd(agentWindowCmd, tmuxPollSession)
		container.Args = []string{"/bin/sh", "-c", tmuxCmd}
	} else if len(cfg.CommandArgs) > 0 {
		// Fallback: no harness, pass raw command args as CMD override.
		container.Args = cfg.CommandArgs
	}
	// If none of the above, image defaults (ENTRYPOINT + CMD) are used.

	var annotations map[string]string
	if !cfg.RunDeadline.IsZero() {
		annotations = map[string]string{
			api.LabelRunDeadline: cfg.RunDeadline.UTC().Format(time.RFC3339),
		}
	}

	inst := &runpb.Instance{
		// No run.googleapis.com/ annotations: the Instances API rejects
		// system annotations with INVALID_ARGUMENT. The instance therefore
		// gets the platform default restart behaviour, under which an agent
		// that exits 0 may not be restarted. Restoring ALWAYS needs the
		// native Instance.restartPolicy field, which runpb does not expose
		// yet; see ptone/scion#5141.
		// User/custom annotations (such as scion.dev/run-deadline) are accepted
		// and preserve exact RFC3339 UTC values without GCP label sanitization.
		LaunchStage: googleapi.LaunchStage_ALPHA,
		Containers:  []*runpb.Container{container},
		Volumes:     volumes,
		Labels:      labels,
		Annotations: annotations,
	}

	if r.config != nil {
		inst.ServiceAccount = r.config.ServiceAccount
		if r.config.Network != "" || r.config.Subnetwork != "" {
			inst.VpcAccess = &runpb.VpcAccess{
				NetworkInterfaces: []*runpb.VpcAccess_NetworkInterface{
					{
						Network:    r.config.Network,
						Subnetwork: r.config.Subnetwork,
					},
				},
			}
		}
	}
	// The broker-resolved identity replaces the configured account; nil
	// leaves the instance as before. Run has already refused one with no
	// account (checkCloudRunIdentity).
	if cfg.CloudRunIdentity != nil {
		inst.ServiceAccount = cfg.CloudRunIdentity.ServiceAccount
	}
	return inst, nil
}

// cloudRunSharedDirVolumes validates and realizes cfg.SharedDirs as Cloud Run
// inline NFS volumes and container mounts from the same NFS share that backs
// the instance's workspace and home (ptone/scion#5926). Each leaf is realized
// through projectfs.Layout (ProjectLeaf + Realize) and checked against
// validateUnixPathBelowRoot and checkNFSMountScope so no volume ever mounts the
// export root, the project root, the project .scion config directory, or
// another project's tree. Fails closed whenever a shared dir cannot be served
// from that unified NFS share.
func (r *CloudRunRuntime) cloudRunSharedDirVolumes(cfg RunConfig) ([]*runpb.Volume, []*runpb.VolumeMount, error) {
	if len(cfg.SharedDirs) == 0 {
		return nil, nil, nil
	}
	if err := api.ValidateSharedDirs(cfg.SharedDirs); err != nil {
		return nil, nil, fmt.Errorf("cloudrun: shared_dirs: %w", err)
	}
	sds := cfg.SharedDirStorage
	if sds == nil {
		return nil, nil, fmt.Errorf("cloudrun: project shared directories require NFS project storage (server.project_storage with backend \"nfs\")")
	}
	if sds.Backend != string(projectfs.BackendNFS) {
		return nil, nil, fmt.Errorf("cloudrun: project shared directories on backend %q are not supported on the Cloud Run runtime, which mounts shared directories only from an NFS share", sds.Backend)
	}
	var runtimeServer, runtimeExport string
	if r.config != nil {
		runtimeServer, runtimeExport = r.config.NFSServer, r.config.NFSExport
	}
	server, export, err := resolveCloudRunNFSTarget(runtimeServer, runtimeExport, cfg.NFSShareServer, cfg.NFSShareExport)
	if err != nil {
		return nil, nil, err
	}
	exportRoot := path.Clean(export)
	if !path.IsAbs(exportRoot) {
		return nil, nil, fmt.Errorf("cloudrun: nfs_export must be an absolute server path, got %q", export)
	}
	if sds.Server == "" || sds.Export == "" || sds.SubPathRoot == "" {
		return nil, nil, fmt.Errorf("cloudrun: project shared directories must reside on the instance's workspace NFS share (server.project_storage with backend \"nfs\"); split or incomplete shared-dir storage is not supported")
	}
	if sds.Server != server || path.Clean(sds.Export) != exportRoot {
		return nil, nil, fmt.Errorf("cloudrun: shared-dir storage NFS target %s:%s does not match the instance's workspace NFS share %s:%s",
			sds.Server, path.Clean(sds.Export), server, exportRoot)
	}
	wsRoot, err := config.ResolveSubPathRoot(cfg.NFSSubPathRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("cloudrun: invalid NFS %w", err)
	}
	sdRoot, err := config.ResolveSubPathRoot(sds.SubPathRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("cloudrun: invalid shared-dir NFS %w", err)
	}
	wsRootSlash := filepath.ToSlash(wsRoot)
	sdRootSlash := filepath.ToSlash(sdRoot)
	if sdRootSlash != wsRootSlash {
		return nil, nil, fmt.Errorf("cloudrun: shared-dir storage subpath_root %q does not match workspace subpath_root %q", sds.SubPathRoot, cfg.NFSSubPathRoot)
	}
	if err := validateCloudRunNFSElement("project_id", cfg.ProjectID); err != nil {
		return nil, nil, err
	}
	if !shareddirs.ValidProjectID(cfg.ProjectID) {
		return nil, nil, fmt.Errorf("cloudrun: shared dirs: invalid hub project ID %q", cfg.ProjectID)
	}
	if sds.ProjectID == "" || sds.ProjectID != cfg.ProjectID {
		return nil, nil, fmt.Errorf("cloudrun: shared-dir storage project ID %q does not match run project ID %q", sds.ProjectID, cfg.ProjectID)
	}

	// Cloud Run Instances have no Kubernetes PVCs: omit PVName even on a
	// hybrid share that carries one for GKE, so Layout.Realize always emits
	// each directory's inline NFS server path.
	layout := nfsShareLayout(projectfs.BackendNFS, sdRootSlash, NFSPodShare{
		Server: server,
		Export: exportRoot,
	})

	vols := make([]*runpb.Volume, 0, len(cfg.SharedDirs))
	mounts := make([]*runpb.VolumeMount, 0, len(cfg.SharedDirs))
	for i, sd := range cfg.SharedDirs {
		_, subPath, err := sharedDirClaimSubPath(sds, sd.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("cloudrun: %w", err)
		}
		subPathSlash := filepath.ToSlash(subPath)
		wantSubPath := path.Join(sdRootSlash, cfg.ProjectID, "shared-dirs", sd.Name)
		if subPathSlash != wantSubPath {
			return nil, nil, fmt.Errorf("cloudrun: shared dir %q: resolved subPath %q does not match %q", sd.Name, subPath, wantSubPath)
		}
		target := projectfs.SharedDirTarget(sd.Name, sd.InWorkspace, cfg.ContainerWorkspace)
		realized, err := realizeNFSLeaf(layout, cfg.ProjectID, subPathSlash, target, sd.ReadOnly)
		if err != nil {
			return nil, nil, fmt.Errorf("cloudrun: shared dir %q: %w", sd.Name, err)
		}
		if realized.NFS == nil || realized.NFS.Server == "" || realized.NFS.Path == "" || realized.SubPath != "" {
			return nil, nil, fmt.Errorf("cloudrun: shared dir %q: inline NFS realization missing server or path", sd.Name)
		}
		if err := validateUnixPathBelowRoot(realized.NFS.Path, exportRoot); err != nil {
			return nil, nil, fmt.Errorf("cloudrun: invalid NFS shared dir %q path: %w", sd.Name, err)
		}
		if err := checkNFSMountScope(subPathSlash, sdRootSlash, cfg.ProjectID); err != nil {
			return nil, nil, fmt.Errorf("cloudrun: NFS shared dir %q volume: %w", sd.Name, err)
		}

		volName := fmt.Sprintf("shared-dir-%d", i)
		vols = append(vols, &runpb.Volume{
			Name: volName,
			VolumeType: &runpb.Volume_Nfs{
				Nfs: &runpb.NFSVolumeSource{
					Server:   realized.NFS.Server,
					Path:     realized.NFS.Path,
					ReadOnly: realized.ReadOnly,
				},
			},
		})
		mounts = append(mounts, &runpb.VolumeMount{
			Name:      volName,
			MountPath: realized.Target,
		})
	}
	return vols, mounts, nil
}

// cloudRunAppSnapshotVolume realizes cfg.AppSnapshot as a read-only Cloud Run
// inline NFS volume from the instance's NFS share (mode M2, design §4.5).
// Refuses with typed app_mount_unsupported when Cloud Run has no NFS backend.
func (r *CloudRunRuntime) cloudRunAppSnapshotVolume(cfg RunConfig) (*runpb.Volume, *runpb.VolumeMount, error) {
	if cfg.AppSnapshot == nil {
		return nil, nil, nil
	}
	sds := cfg.AppSnapshotStorage
	if sds == nil {
		sds = cfg.SharedDirStorage
	}
	backendName := "local"
	if sds != nil && sds.Backend != "" {
		backendName = sds.Backend
	}
	if sds == nil || sds.Backend != string(projectfs.BackendNFS) {
		return nil, nil, newLaunchFailure(
			api.LaunchCodeAppMountUnsupported,
			api.LaunchStepLaunching,
			"",
			fmt.Errorf("application snapshot mount unsupported on runtime \"cloudrun\" with storage backend %q", backendName),
		)
	}
	var runtimeServer, runtimeExport string
	if r.config != nil {
		runtimeServer, runtimeExport = r.config.NFSServer, r.config.NFSExport
	}
	server, export, err := resolveCloudRunNFSTarget(runtimeServer, runtimeExport, sds.Server, sds.Export)
	if err != nil {
		return nil, nil, newLaunchFailure(
			api.LaunchCodeAppMountUnsupported,
			api.LaunchStepLaunching,
			"",
			fmt.Errorf("application snapshot mount unsupported on runtime \"cloudrun\" with storage backend %q: %w", backendName, err),
		)
	}
	exportRoot := path.Clean(export)
	if !path.IsAbs(exportRoot) {
		return nil, nil, fmt.Errorf("cloudrun: nfs_export must be an absolute server path, got %q", export)
	}
	sdRoot, err := config.ResolveSubPathRoot(sds.SubPathRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("cloudrun: invalid app snapshot NFS %w", err)
	}
	subPath, err := appsnapshot.SharedSubPath(filepath.ToSlash(sdRoot), cfg.AppSnapshot.Digest)
	if err != nil {
		return nil, nil, fmt.Errorf("cloudrun: app snapshot %q: %w", cfg.AppSnapshot.MountName, err)
	}
	serverPath := path.Join(exportRoot, subPath)
	if err := validateUnixPathBelowRoot(serverPath, exportRoot); err != nil {
		return nil, nil, fmt.Errorf("cloudrun: invalid app snapshot NFS path: %w", err)
	}
	target := projectfs.SharedDirTarget(cfg.AppSnapshot.MountName, false, cfg.ContainerWorkspace)
	vol := &runpb.Volume{
		Name: "app-snapshot",
		VolumeType: &runpb.Volume_Nfs{
			Nfs: &runpb.NFSVolumeSource{
				Server:   server,
				Path:     serverPath,
				ReadOnly: true,
			},
		},
	}
	mount := &runpb.VolumeMount{
		Name:      "app-snapshot",
		MountPath: target,
	}
	return vol, mount, nil
}

// cloudRunIdentityLabel is the instance label holding cloudRunIdentityHash
// of the account an instance was created with under a broker-resolved
// identity (hub.cloudrun_native_identity). Instances created without one
// have no such label.
const cloudRunIdentityLabel = "scion-identity"

// cloudRunIdentityHash returns the first 16 hex characters of the SHA-256
// of the lower-cased account. A label value cannot hold '@' or '.', and
// the hash keeps the account itself off the instance's labels and out of
// the logs.
func cloudRunIdentityHash(account string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(account)))
	return hex.EncodeToString(sum[:])[:16]
}

// checkCloudRunIdentity refuses a broker-resolved identity that names no
// account. Nil (the experiment off, or no identity resolved) passes and
// the configured account is used, as before.
func checkCloudRunIdentity(cfg RunConfig) error {
	if cfg.CloudRunIdentity != nil && strings.TrimSpace(cfg.CloudRunIdentity.ServiceAccount) == "" {
		return fmt.Errorf("cloudrun: agent %q: the dispatch's instance identity names no service account; refusing to start", cfg.Labels["agent_id"])
	}
	return nil
}

// cloudRunShortInstanceID returns the bare instance ID for either a short ID
// or a full "projects/<p>/locations/<l>/instances/<id>" resource name. Run
// returns short IDs while the Instances API reports full resource names, so
// either form can reach Stop, Delete or GetLogs.
func cloudRunShortInstanceID(id string) string {
	if idx := strings.LastIndex(id, "/"); idx != -1 {
		return id[idx+1:]
	}
	return id
}

// instanceResourceName builds the fully qualified instance resource name,
// accepting either a short ID or an already-qualified name so that qualifying
// an ID twice is impossible.
func (r *CloudRunRuntime) instanceResourceName(id string) string {
	return r.parent() + "/instances/" + cloudRunShortInstanceID(id)
}

func cloudRunInstanceID(agentID string) string {
	slug := api.Slugify(agentID)
	sum := sha256.Sum256([]byte(agentID))
	suffix := hex.EncodeToString(sum[:])[:10]
	if slug == "" {
		slug = "agent"
	}

	prefix := "agent-"
	maxSlugLen := cloudRunInstanceIDMaxLength - len(prefix) - 1 - len(suffix)
	if len(slug) > maxSlugLen {
		slug = strings.TrimRight(slug[:maxSlugLen], "-")
	}
	if slug == "" {
		slug = "agent"
	}
	return fmt.Sprintf("%s%s-%s", prefix, slug, suffix)
}

type cloudRunNFSProvisionPaths struct {
	// server is the NFS server the instance mounts; see
	// resolveCloudRunNFSTarget.
	server              string
	workspaceExportPath string
	homeExportPath      string
	hostBase            string
	workspaceHostPath   string
	homeHostPath        string
	// homeRel is the home leaf's path relative to hostBase (and to the
	// export root), from the layout authority (cloudRunAgentHomeLeaf).
	homeRel string
	// created lists the agent directories this provision created (the
	// agent directory agents/<slug> and the home and own workspace below
	// it), parents first. A start whose instance was never created removes
	// them again (rollbackCreated).
	created []string
}

// mkdirAgentDir is mkdirNFSAgentDir for dir, a directory below the agent
// directory (the parent of the home): it records in p.created every
// directory from the agent directory down to dir that did not exist and
// does now, also when the mkdir fails part-way.
func (p *cloudRunNFSProvisionPaths) mkdirAgentDir(dir string, uid, gid int) error {
	agentDir := filepath.Dir(p.homeHostPath)
	var missing []string
	if dir == agentDir || strings.HasPrefix(dir, agentDir+string(filepath.Separator)) {
		for d := dir; ; d = filepath.Dir(d) {
			if _, err := os.Lstat(d); errors.Is(err, fs.ErrNotExist) {
				missing = append([]string{d}, missing...)
			}
			if d == agentDir {
				break
			}
		}
	}
	err := cloudRunMkdirNFSAgentDir(dir, uid, gid)
	// Record each directory that was missing and exists now: all of them on
	// success, and on a failure part-way the ones already created, so the
	// rollback removes those too (they did not exist before this start).
	for _, d := range missing {
		if _, statErr := os.Lstat(d); statErr == nil && !slices.Contains(p.created, d) {
			p.created = append(p.created, d)
		}
	}
	return err
}

// cloudRunMkdirNFSAgentDir is mkdirNFSAgentDir; tests replace it to fail
// after creating directories.
var cloudRunMkdirNFSAgentDir = mkdirNFSAgentDir

// rollbackCreated removes the agent directories this provision created,
// newest first, for a start whose instance was never created
// (ptone/scion#7100): nothing has used them. Each is removed only while
// it is empty (os.Remove, never recursive), so anything another start put
// there meanwhile is kept.
func (p *cloudRunNFSProvisionPaths) rollbackCreated(reason error) {
	if p == nil || len(p.created) == 0 {
		return
	}
	var removed, kept []string
	for i := len(p.created) - 1; i >= 0; i-- {
		d := p.created[i]
		if err := os.Remove(d); err != nil && !errors.Is(err, fs.ErrNotExist) {
			kept = append(kept, d)
			continue
		}
		removed = append(removed, d)
	}
	runtimeLog().Info("cloudrun: removed the agent directories provisioned for a start whose instance was not created",
		"removed", removed, "kept", kept, "reason", reason)
}

// cloudRunRequireNFSFilesystem is requireNFSFilesystem, replaceable in
// tests, which have no NFS mount to provision on.
var cloudRunRequireNFSFilesystem = requireNFSFilesystem

// cloudRunProvisionShared is ProvisionShared, replaceable in tests so they
// can observe the shared workspace provisioning input.
var cloudRunProvisionShared = ProvisionShared

// provisionCloudRunNFS prepares the agent's NFS directories. uid and gid
// must already be defaulted by the caller (cloudRunOwnerIDs); they are
// used as given.
func (r *CloudRunRuntime) provisionCloudRunNFS(ctx context.Context, cfg RunConfig, agentID string, uid, gid int) (_ *cloudRunNFSProvisionPaths, retErr error) {
	if cfg.WorkspaceBackendName != "nfs" {
		return nil, nil
	}
	server, export, err := resolveCloudRunNFSTarget(r.config.NFSServer, r.config.NFSExport, cfg.NFSShareServer, cfg.NFSShareExport)
	if err != nil {
		return nil, err
	}
	slug := cfg.Labels["scion.name"]
	paths, err := cloudRunNFSExportPaths(export, cfg.NFSSubPathRoot, cfg.ProjectID, slug, agentID)
	if err != nil {
		return nil, err
	}
	// A provision that fails part-way removes the agent directories it
	// already created (the same rules as a failed start's rollback).
	defer func() {
		if retErr != nil {
			paths.rollbackCreated(retErr)
		}
	}()
	paths.server = server
	if cfg.Workspace == "" {
		return nil, fmt.Errorf("cloudrun: cannot provision NFS workspace because RunConfig.Workspace is empty; "+
			"mount the Filestore export into the Hub/Broker and pass the resolved host path for %s, "+
			"or run an external provisioner before creating Cloud Run instances", paths.workspaceExportPath)
	}
	hostPaths, err := cloudRunNFSHostPaths(cfg.Workspace, cfg.NFSSubPathRoot, cfg.ProjectID, slug, agentID)
	if err != nil {
		return nil, err
	}
	paths.hostBase = hostPaths.hostBase
	paths.workspaceHostPath = hostPaths.workspaceHostPath
	paths.homeHostPath = hostPaths.homeHostPath
	paths.homeRel = hostPaths.homeRel

	// A clone-per-agent agent mounts its own workspace on the share,
	// <subpath_root>/<project>/agents/<slug>/workspace (the Kubernetes
	// agent directory layout, which the broker's delete path removes), and
	// clones into it in-container on its first start (sciontool init); a
	// later start finds it populated and keeps the work.
	clonePerAgent := isClonePerAgentRun(cfg)
	if clonePerAgent {
		rel, err := cloudRunAgentWorkspaceRel(hostPaths.serverRelativePath, slug)
		if err != nil {
			return nil, err
		}
		exportRoot := path.Clean(export)
		paths.workspaceExportPath = path.Join(exportRoot, rel)
		if err := validateUnixPathBelowRoot(paths.workspaceExportPath, exportRoot); err != nil {
			return nil, fmt.Errorf("cloudrun: invalid NFS agent workspace path: %w", err)
		}
		// The instance mounts this directory as its workspace; it may not be
		// the project root or its configuration directory
		// (checkNFSMountScope), checked before anything is created.
		if err := checkNFSMountScope(rel, cfg.NFSSubPathRoot, cfg.ProjectID); err != nil {
			return nil, fmt.Errorf("cloudrun: NFS agent workspace volume: %w", err)
		}
		paths.workspaceHostPath = filepath.Join(hostPaths.hostBase, filepath.FromSlash(rel))
	}

	if err := cloudRunRequireNFSFilesystem(hostPaths.hostBase); err != nil {
		return nil, err
	}
	if err := refuseUnmigratedCloudRunHome(hostPaths, cfg.NFSSubPathRoot, cfg.ProjectID, agentID); err != nil {
		return nil, err
	}

	resolved := ResolvedWorkspace{
		HostPath:           hostPaths.workspaceHostPath,
		ServerRelativePath: hostPaths.serverRelativePath,
		HostBase:           hostPaths.hostBase,
		Backend:            "nfs",
		SharedDirs:         map[string]ResolvedSharedDir{},
	}
	// The project's shared workspace is neither cloned nor mounted for a
	// clone-per-agent agent: only its own (empty until its first start)
	// workspace directory is created.
	if clonePerAgent {
		if err := paths.mkdirAgentDir(paths.workspaceHostPath, uid, gid); err != nil {
			return nil, fmt.Errorf("cloudrun: provision NFS agent workspace %s via Hub-mounted path %s: %w",
				paths.workspaceExportPath, paths.workspaceHostPath, err)
		}
	} else if err := cloudRunProvisionShared(ProvisionInput{
		Ctx:       ctx,
		Resolved:  resolved,
		ProjectID: cfg.ProjectID,
		AgentID:   agentID,
		Mode:      store.SharingModeSharedPlain,
		GitClone:  cfg.GitClone,
		// The clone runs on the provisioning host from a project-supplied
		// URL: https, ssh and git transports only.
		HostGitHardened: true,
		NFSUID:          uid,
		NFSGID:          gid,
	}); err != nil {
		return nil, fmt.Errorf("cloudrun: provision NFS workspace %s via Hub-mounted path %s: %w; "+
			"verify the Hub Cloud Run service mounts the Filestore export read/write or run an external provisioner",
			paths.workspaceExportPath, hostPaths.workspaceHostPath, err)
	}
	if err := paths.mkdirAgentDir(hostPaths.homeHostPath, uid, gid); err != nil {
		return nil, fmt.Errorf("cloudrun: provision NFS agent home %s via Hub-mounted path %s: %w",
			paths.homeExportPath, hostPaths.homeHostPath, err)
	}

	return paths, nil
}

// resolveCloudRunNFSTarget returns the NFS server and export the Cloud Run
// instance mounts. The broker provisions the workspace on
// project_storage.nfs.shares[0], so the instance must mount that same
// share. An empty cloudrun.nfs_server or cloudrun.nfs_export defaults to the
// share's value; a set value that differs from the share is a configuration
// error, since the broker would write to one export and the instance would
// mount another. Exports are compared after path.Clean.
func resolveCloudRunNFSTarget(runtimeServer, runtimeExport, shareServer, shareExport string) (server, export string, err error) {
	server, export = runtimeServer, runtimeExport
	if server == "" {
		server = shareServer
	} else if shareServer != "" && server != shareServer {
		return "", "", fmt.Errorf("cloudrun: runtime setting cloudrun.nfs_server %q does not match "+
			"server.project_storage.nfs.shares[0].server %q; the broker provisions workspaces on the share, "+
			"so set cloudrun.nfs_server to the same value or leave it empty to use the share's", runtimeServer, shareServer)
	}
	if export == "" {
		export = shareExport
	} else if shareExport != "" && path.Clean(export) != path.Clean(shareExport) {
		return "", "", fmt.Errorf("cloudrun: runtime setting cloudrun.nfs_export %q does not match "+
			"server.project_storage.nfs.shares[0].export %q; the broker provisions workspaces on the share, "+
			"so set cloudrun.nfs_export to the same value or leave it empty to use the share's", runtimeExport, shareExport)
	}
	if server == "" {
		return "", "", fmt.Errorf("cloudrun: nfs_server must be non-empty when workspace backend is NFS " +
			"(set cloudrun.nfs_server or server.project_storage.nfs.shares[0].server)")
	}
	if export == "" {
		return "", "", fmt.Errorf("cloudrun: nfs_export must be non-empty when workspace backend is NFS " +
			"(set cloudrun.nfs_export or server.project_storage.nfs.shares[0].export)")
	}
	return server, export, nil
}

// cloudRunNFSExportPaths builds the server-side export paths of an agent's
// workspace and home under <nfs_export>/<subpath_root>/<project>.
// The home is agents/<slug>/home-<agentID>, as the layout authority places it
// for every runtime (projectfs.Layout.AgentHome, ptone/scion#5825). subPathRoot
// is workspace_storage.nfs.subpath_root as configured (empty means the
// default); it is validated before any path is built from it.
func cloudRunNFSExportPaths(nfsExport, subPathRoot, projectID, slug, agentID string) (*cloudRunNFSProvisionPaths, error) {
	if nfsExport == "" {
		return nil, fmt.Errorf("cloudrun: nfs_export must be non-empty when workspace backend is NFS")
	}
	exportRoot := path.Clean(nfsExport)
	if !path.IsAbs(exportRoot) {
		return nil, fmt.Errorf("cloudrun: nfs_export must be an absolute server path, got %q", nfsExport)
	}
	if err := validateCloudRunNFSElement("project_id", projectID); err != nil {
		return nil, err
	}
	if err := validateCloudRunNFSElement("agent_id", agentID); err != nil {
		return nil, err
	}
	root, err := config.ResolveSubPathRoot(subPathRoot)
	if err != nil {
		return nil, fmt.Errorf("cloudrun: invalid NFS %w", err)
	}
	home, err := cloudRunAgentHomeLeaf(root, projectID, slug, agentID)
	if err != nil {
		return nil, err
	}
	// Export paths are always slash-separated server paths, hence path.Join.
	root = filepath.ToSlash(root)

	paths := &cloudRunNFSProvisionPaths{
		workspaceExportPath: path.Join(exportRoot, root, projectID, "workspace"),
		homeExportPath:      path.Join(exportRoot, filepath.ToSlash(home)),
	}
	for name, p := range map[string]string{
		"workspace": paths.workspaceExportPath,
		"home":      paths.homeExportPath,
	} {
		if err := validateUnixPathBelowRoot(p, exportRoot); err != nil {
			return nil, fmt.Errorf("cloudrun: invalid NFS %s path: %w", name, err)
		}
		// The instance mounts these directories of the share; none may be
		// the project root or its configuration directory
		// (checkNFSMountScope). Defense in depth: the inputs validated
		// above (project and agent IDs, the slug through the layout) cannot
		// produce such a path today.
		rel := strings.TrimPrefix(strings.TrimPrefix(p, exportRoot), "/")
		if err := checkNFSMountScope(rel, root, projectID); err != nil {
			return nil, fmt.Errorf("cloudrun: NFS %s volume: %w", name, err)
		}
	}
	return paths, nil
}

type cloudRunNFSHostProvisionPaths struct {
	// serverRelativePath is <subpath_root>/<project>/workspace, relative to
	// hostBase (and to the export root).
	serverRelativePath string
	hostBase           string
	workspaceHostPath  string
	homeHostPath       string
	// homeRel is the home leaf relative to hostBase.
	homeRel string
}

// cloudRunNFSHostPaths derives the Hub-mounted host paths of an agent from
// the resolved workspace host path, which must end with
// <subpath_root>/<project>/workspace. subPathRoot is
// workspace_storage.nfs.subpath_root as configured (empty means the
// default); it is validated before any path is built from it.
func cloudRunNFSHostPaths(workspaceHostPath, subPathRoot, projectID, slug, agentID string) (*cloudRunNFSHostProvisionPaths, error) {
	if err := validateCloudRunNFSElement("project_id", projectID); err != nil {
		return nil, err
	}
	if err := validateCloudRunNFSElement("agent_id", agentID); err != nil {
		return nil, err
	}

	root, err := config.ResolveSubPathRoot(subPathRoot)
	if err != nil {
		return nil, fmt.Errorf("cloudrun: invalid NFS %w", err)
	}
	home, err := cloudRunAgentHomeLeaf(root, projectID, slug, agentID)
	if err != nil {
		return nil, err
	}

	workspaceHostPath = filepath.Clean(workspaceHostPath)
	if !filepath.IsAbs(workspaceHostPath) {
		return nil, fmt.Errorf("cloudrun: NFS workspace host path must be absolute, got %q", workspaceHostPath)
	}
	expectedSuffix := filepath.Join(root, projectID, "workspace")
	hostSlash := filepath.ToSlash(workspaceHostPath)
	suffixSlash := filepath.ToSlash(expectedSuffix)
	if !strings.HasSuffix(hostSlash, "/"+suffixSlash) {
		return nil, fmt.Errorf("cloudrun: NFS workspace host path %q must end with %q so it maps to <export>/%s/<project-id>/workspace",
			workspaceHostPath, expectedSuffix, filepath.ToSlash(root))
	}

	// The host base is what remains once the <subpath_root>/<project>/workspace
	// suffix is removed; subpath_root may span several path segments.
	hostBase := filepath.Clean(filepath.FromSlash(strings.TrimSuffix(hostSlash, "/"+suffixSlash)))
	if hostBase == "" || hostBase == "." {
		hostBase = string(filepath.Separator)
	}
	if err := ValidateNotExportRoot(workspaceHostPath, hostBase); err != nil {
		return nil, fmt.Errorf("cloudrun: invalid NFS workspace host path: %w", err)
	}
	return &cloudRunNFSHostProvisionPaths{
		serverRelativePath: path.Join(filepath.ToSlash(root), projectID, "workspace"),
		hostBase:           hostBase,
		workspaceHostPath:  workspaceHostPath,
		homeHostPath:       filepath.Join(hostBase, home),
		homeRel:            home,
	}, nil
}

// refuseUnmigratedCloudRunHome refuses to start an agent whose home is
// still at the pre-upgrade Cloud Run location (agents/<agent ID>/home) and
// not yet at agents/<slug>/home-<agent ID>: starting it would give it a new,
// empty home that the project-storage migration could then no longer merge
// into without conflicts (ptone/scion#5825). The migration moves the home of
// a stopped agent; the agent starts normally afterwards.
func refuseUnmigratedCloudRunHome(hp *cloudRunNFSHostProvisionPaths, subPathRoot, projectID, agentID string) error {
	if _, err := os.Lstat(hp.homeHostPath); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	root, err := config.ResolveSubPathRoot(subPathRoot)
	if err != nil {
		return fmt.Errorf("cloudrun: invalid NFS %w", err)
	}
	legacyHome := filepath.Join(hp.hostBase, projectfs.LegacyCloudRunAgentDir(filepath.Join(root, projectID), agentID), "home")
	if _, err := os.Lstat(legacyHome); err == nil {
		return fmt.Errorf("cloudrun: agent %s has its home at the location used before this version; run the project-storage-migrate maintenance operation (with the agent stopped) before starting it", agentID)
	}
	return nil
}

// cloudRunAgentWorkspaceRel returns the export-relative path of a
// clone-per-agent agent's own workspace, <subpath_root>/<project>/agents/
// <slug>/workspace, derived from the project's workspace path the same way
// the broker's delete path derives it (NFSAgentDirSubPath and
// provision.AgentWorkspaceDir), so the directory created here is the one
// removed when the agent is deleted.
func cloudRunAgentWorkspaceRel(projectWorkspaceRel, slug string) (string, error) {
	agentDir, err := NFSAgentDirSubPath(filepath.FromSlash(projectWorkspaceRel), slug)
	if err != nil {
		return "", fmt.Errorf("cloudrun: %w", err)
	}
	return filepath.ToSlash(filepath.Join(agentDir, provision.AgentWorkspaceDir)), nil
}

// cloudRunAgentHomeLeaf returns an agent's home path relative to the export
// (and to the host base), from the layout authority:
// <root>/<project>/agents/<slug>/home-<agentID>, the path the Kubernetes NFS
// home uses for the same (project, agent) (ptone/scion#5825). agentID must be
// the hub agent ID.
func cloudRunAgentHomeLeaf(root, projectID, slug, agentID string) (string, error) {
	layout := projectfs.Layout{Backend: projectfs.BackendNFS, SubPathRoot: root}
	h, err := layout.AgentHome(projectID, slug, agentID)
	if err != nil {
		return "", fmt.Errorf("cloudrun: invalid NFS home path: %w", err)
	}
	return h.RelPath, nil
}

func validateCloudRunNFSElement(name, value string) error {
	if value == "" || value == "." || value == ".." ||
		strings.Contains(value, "/") || strings.Contains(value, "\\") {
		return fmt.Errorf("cloudrun: %s %q is not a safe NFS path element", name, value)
	}
	return nil
}

func validateUnixPathBelowRoot(child, root string) error {
	child = path.Clean(child)
	root = path.Clean(root)
	if child == root {
		return fmt.Errorf("path %q equals export root %q; Cloud Run agents must mount project subtrees, never the export root", child, root)
	}
	if root == "/" {
		if !path.IsAbs(child) || child == "/" {
			return fmt.Errorf("path %q is not below export root %q", child, root)
		}
		return nil
	}
	if !strings.HasPrefix(child, root+"/") {
		return fmt.Errorf("path %q is not below export root %q", child, root)
	}
	return nil
}

func mkdirNFSAgentDir(dir string, uid, gid int) error {
	if err := os.MkdirAll(dir, 0770); err != nil {
		return err
	}
	_ = os.Chown(dir, uid, gid)
	return nil
}

// Stop stops the Cloud Run instance ref.ID. The instance ID is
// deterministic per agent, so another run can hold it; when ref.RunID is set
// the stop is run-checked (see runScopedInstanceOp) and an instance of
// another run is left running with ErrRunMismatch (ptone/scion#2550).
func (r *CloudRunRuntime) Stop(ctx context.Context, ref RunRef) error {
	defer r.forgetExecKey(ref.ID)
	return r.instanceOp(ctx, ref, "stop", false, func(c cloudrun.InstancesAPI, name, etag string) (cloudrun.InstanceOperation, error) {
		return c.StopInstance(ctx, &runpb.StopInstanceRequest{Name: name, Etag: etag}, defaultCallOpts...)
	})
}

// Delete removes the Cloud Run instance ref.ID. As for Stop, when ref.RunID
// is set the delete is run-checked and an instance of another run is left
// untouched with ErrRunMismatch. The check is on the read only: the API
// does not enforce the etag a delete carries (a made-up etag was
// accepted, ptone/scion#4760).
func (r *CloudRunRuntime) Delete(ctx context.Context, ref RunRef) error {
	defer r.forgetExecKey(ref.ID)
	return r.instanceOp(ctx, ref, "delete", false, func(c cloudrun.InstancesAPI, name, etag string) (cloudrun.InstanceOperation, error) {
		return c.DeleteInstance(ctx, &runpb.DeleteInstanceRequest{Name: name, Etag: etag}, defaultCallOpts...)
	})
}

// execKeyForgetter is implemented by exec connectors that cache SSH keys per
// instance.
type execKeyForgetter interface {
	Forget(project, location, instanceName string)
}

// forgetExecKey drops any SSH key the exec connector cached for instance id.
// It does nothing until the config has been resolved, since no key can have
// been cached before then.
func (r *CloudRunRuntime) forgetExecKey(id string) {
	f, ok := r.exec.(execKeyForgetter)
	if !ok {
		return
	}
	r.resolveMu.Lock()
	resolved, project, location := r.resolved, r.config.ProjectID, r.config.Location
	r.resolveMu.Unlock()
	if resolved {
		f.Forget(project, location, id)
	}
}

// cloudRunRunCheckAttempts bounds how often a run-checked stop or delete
// re-reads an instance whose etag changed between the read and the call.
const cloudRunRunCheckAttempts = 3

// instanceCall issues a stop or delete for the instance resource name,
// with etag as its precondition ("" for none), and returns the operation.
type instanceCall func(c cloudrun.InstancesAPI, name, etag string) (cloudrun.InstanceOperation, error)

// instanceOp runs a stop or delete (verb) of the instance ref.ID and waits
// for it.
//
// Without ref.RunID the call is made by name with no precondition, as
// before run IDs existed. With it, the call is run-scoped:
//   - the instance is read; one labelled with another run is left untouched
//     and ErrRunMismatch is returned. An instance of ref.RunID, or a legacy
//     one with no run label (the rule k8s and the broker apply), passes;
//   - the call carries the read's etag. The API does not enforce it on a
//     delete (a made-up etag was accepted, ptone/scion#4760), so
//     for a delete the run label check on the read is the only guard, and
//     an instance replaced in the short time between the read and the
//     delete is not detected; the API has no other delete precondition.
//     Whether a stop enforces it is unverified. When the API does refuse
//     the call (ABORTED or FAILED_PRECONDITION), the instance is read and
//     checked again, at most cloudRunRunCheckAttempts times in all. If the
//     re-read shows the etag the call carried, nothing changed and that
//     refusal is returned;
//   - an instance that is gone at the read gives the same NotFound error the
//     call itself gives.
//
// strict (the launch cleanup, DeleteResource, and the native identity
// recreate, clearExistingForIdentity) also leaves a legacy instance with
// no run label untouched and returns errCloudRunUnlabelled; user stop and
// delete pass false and keep the legacy rule.
func (r *CloudRunRuntime) instanceOp(ctx context.Context, ref RunRef, verb string, strict bool, call instanceCall) error {
	if err := r.resolveConfig(ctx); err != nil {
		return fmt.Errorf("failed to resolve Cloud Run config: %w", err)
	}
	c, err := r.client(ctx)
	if err != nil {
		return fmt.Errorf("failed to create client: %w", err)
	}
	defer func() { _ = c.Close() }()
	return r.instanceOpWith(ctx, c, ref, verb, strict, call)
}

// instanceOpWith is instanceOp on the open client c, which the caller
// owns and closes; the caller has resolved the config. DeleteResource uses
// it to share one client across its retries.
func (r *CloudRunRuntime) instanceOpWith(ctx context.Context, c cloudrun.InstancesAPI, ref RunRef, verb string, strict bool, call instanceCall) error {
	name := r.instanceResourceName(ref.ID)
	if ref.RunID == "" {
		op, err := call(c, name, "")
		if err != nil {
			return fmt.Errorf("failed to %s instance: %w", verb, err)
		}
		if _, err := op.Wait(ctx); err != nil {
			return fmt.Errorf("wait for %s operation failed: %w", verb, err)
		}
		return nil
	}

	want := sanitizeGCPLabelValue(ref.RunID)
	runKey := sanitizeGCPLabelKey(api.LabelRunID)
	var lastErr error
	var sentEtag string
	for attempt := 0; attempt < cloudRunRunCheckAttempts; attempt++ {
		inst, err := c.GetInstance(ctx, &runpb.GetInstanceRequest{Name: name}, defaultCallOpts...)
		if err != nil {
			return fmt.Errorf("failed to %s instance: %w", verb, err)
		}
		if inst == nil {
			// Not an unlabelled legacy instance with no etag: refuse
			// rather than call without the run check and precondition.
			return fmt.Errorf("failed to %s instance: GetInstance returned no instance", verb)
		}
		if lastErr != nil && inst.GetEtag() == sentEtag {
			// The refusal was not a change: the instance still has the
			// etag the call carried, so the API refused it for another
			// reason (for example a state precondition). Report that
			// refusal rather than retrying it.
			return fmt.Errorf("failed to %s instance: %w", verb, lastErr)
		}
		if strict && inst.GetLabels()[runKey] == "" {
			return fmt.Errorf("instance %s: %w", cloudRunShortInstanceID(name), errCloudRunUnlabelled)
		}
		if run := inst.GetLabels()[runKey]; run != "" && run != want {
			runtimeLog().Info("Left a Cloud Run instance of another run untouched",
				"instance", name, "verb", verb, "run_id", ref.RunID, "instance_run_id", run)
			return fmt.Errorf("instance %s belongs to run %q, not %q: %w", cloudRunShortInstanceID(name), run, want, ErrRunMismatch)
		}
		sentEtag = inst.GetEtag()
		op, err := call(c, name, sentEtag)
		if err != nil {
			if code := status.Code(err); code == codes.Aborted || code == codes.FailedPrecondition {
				// The instance may have changed after the read: re-read
				// and re-check.
				runtimeLog().Info("Cloud Run refused a run-checked call; re-checking",
					"instance", name, "verb", verb, "run_id", ref.RunID, "attempt", attempt+1, "error", err)
				lastErr = err
				continue
			}
			return fmt.Errorf("failed to %s instance: %w", verb, err)
		}
		if _, err := op.Wait(ctx); err != nil {
			return fmt.Errorf("wait for %s operation failed: %w", verb, err)
		}
		return nil
	}
	return fmt.Errorf("failed to %s instance: refused in each of %d run-checked attempts: %w", verb, cloudRunRunCheckAttempts, lastErr)
}

func (r *CloudRunRuntime) List(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
	if err := r.resolveConfig(ctx); err != nil {
		return nil, fmt.Errorf("failed to resolve Cloud Run config: %w", err)
	}
	c, err := r.client(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create client: %w", err)
	}
	defer func() { _ = c.Close() }()

	parent := r.parent()
	req := &runpb.ListInstancesRequest{
		Parent: parent,
	}

	it := c.ListInstances(ctx, req, defaultCallOpts...)
	var agents []api.AgentInfo
	for {
		inst, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("error listing instances: %w", err)
		}

		match := true
		for k, v := range labelFilter {
			if inst.Labels[sanitizeGCPLabelKey(k)] != v {
				match = false
				break
			}
		}
		if !match {
			continue
		}

		phase, status := cloudRunInstancePhase(inst)

		agents = append(agents, api.AgentInfo{
			ID:              inst.Labels["agent_id"],
			ContainerID:     cloudRunShortInstanceID(inst.Name),
			RunID:           inst.Labels[sanitizeGCPLabelKey(api.LabelRunID)], // Run stored scion.run_id under its GCP-sanitized key
			Name:            cloudRunAgentName(inst),
			ProjectID:       inst.Labels[sanitizeGCPLabelKey(projectkeys.LabelProjectID)],
			ContainerStatus: status,
			Phase:           phase,
			Labels:          inst.Labels,
			Annotations:     inst.Annotations,
		})
	}

	return agents, nil
}

// cloudRunInstancePhase maps inst to the agent phase and container status
// List reports (ptone/scion#5270, ptone/scion#5295). The Instances API has
// no run-state field; the mapping follows the shapes recorded from a live
// instance through create, stop, start, exit and delete. In order:
//   - delete_time set: "stopped" (the instance is soft-deleted);
//   - reconciling: "provisioning" (the system is still acting on it:
//     creating, stopping, restarting or deleting);
//   - terminal condition succeeded: "running" (a started instance);
//   - terminal condition failed with a clean end (see
//     cloudRunInstanceEndedCleanly): "stopped";
//   - terminal condition failed otherwise: "error";
//   - otherwise (no condition, unspecified, pending, reconciling state):
//     "provisioning".
//
// A stopped instance and one whose container exited 0 on its own both
// report a failed terminal condition with no reason and no Retry
// condition; no structured field tells them apart, so both are "stopped".
//
// The container status is the raw condition state ("unknown" without a
// condition), with ",reconciling" appended while reconciling.
func cloudRunInstancePhase(inst *runpb.Instance) (phase, containerStatus string) {
	containerStatus = "unknown"
	condState := runpb.Condition_STATE_UNSPECIFIED
	if tc := inst.GetTerminalCondition(); tc != nil {
		condState = tc.GetState()
		containerStatus = condState.String()
	}
	if inst.GetReconciling() {
		containerStatus += ",reconciling"
	}

	switch {
	case inst.GetDeleteTime() != nil:
		phase = string(state.PhaseStopped)
	case inst.GetReconciling():
		phase = string(state.PhaseProvisioning)
	case condState == runpb.Condition_CONDITION_SUCCEEDED:
		phase = string(state.PhaseRunning)
	case condState == runpb.Condition_CONDITION_FAILED && cloudRunInstanceEndedCleanly(inst):
		phase = string(state.PhaseStopped)
	case condState == runpb.Condition_CONDITION_FAILED:
		phase = string(state.PhaseError)
	default:
		phase = string(state.PhaseProvisioning)
	}
	return phase, containerStatus
}

// cloudRunInstanceEndedCleanly reports whether inst, whose terminal
// condition failed, has the shape recorded for a stopped instance and for
// one whose container exited 0: the terminal condition carries no reason
// of any kind, and the instance has no Retry condition (a started instance
// always had one). Any reason or a Retry condition, as a crash or a
// platform failure may report, is not a clean end and stays "error". The
// condition message is free text and is not read.
func cloudRunInstanceEndedCleanly(inst *runpb.Instance) bool {
	tc := inst.GetTerminalCondition()
	if tc.GetReason() != runpb.Condition_COMMON_REASON_UNDEFINED ||
		tc.GetRevisionReason() != runpb.Condition_REVISION_REASON_UNDEFINED ||
		tc.GetExecutionReason() != runpb.Condition_EXECUTION_REASON_UNDEFINED {
		return false
	}
	for _, c := range inst.GetConditions() {
		if c.GetType() == "Retry" {
			return false
		}
	}
	return true
}

// cloudRunAgentName is the agent name List reports for inst: the agent slug
// from the scion.name label (stored under its GCP-sanitized key), as
// DockerRuntime.List reports it, not the instance resource name. The
// broker's delete and stop resolution and AgentManager match the hub-side
// agent name against Name, so a resource-name Name never matches and the
// instance is left behind (ptone/scion#5268). An instance without the label
// falls back to its resource name.
func cloudRunAgentName(inst *runpb.Instance) string {
	if name := inst.GetLabels()[sanitizeGCPLabelKey("scion.name")]; name != "" {
		return name
	}
	return inst.GetName()
}

func (r *CloudRunRuntime) GetLogs(ctx context.Context, id string) (string, error) {
	if err := r.resolveConfig(ctx); err != nil {
		return "", fmt.Errorf("failed to resolve Cloud Run config: %w", err)
	}
	logClient, err := cloudrun.NewLogClient(ctx, r.config.ProjectID, r.clientOpts...)
	if err != nil {
		return "", fmt.Errorf("initializing log client: %w", err)
	}
	defer func() { _ = logClient.Close() }()

	entries, err := logClient.GetLogs(ctx, cloudRunShortInstanceID(id), cloudrun.LogOptions{Lines: 100}) // default lines
	if err != nil {
		return "", fmt.Errorf("fetching logs: %w", err)
	}

	var sb strings.Builder
	for _, entry := range entries {
		sb.WriteString(entry.Message)
		if !strings.HasSuffix(entry.Message, "\n") {
			sb.WriteString("\n")
		}
	}
	return sb.String(), nil
}

func (r *CloudRunRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	if strings.TrimSpace(image) == "" {
		return false, fmt.Errorf("cloudrun: image must be non-empty")
	}
	return true, nil
}

func (r *CloudRunRuntime) ImageID(ctx context.Context, image string) (string, error) {
	return "", fmt.Errorf("cloudrun: ImageID not yet implemented")
}

func (r *CloudRunRuntime) RemoveImage(ctx context.Context, image string) error {
	return fmt.Errorf("cloudrun: RemoveImage not yet implemented")
}

func (r *CloudRunRuntime) PullImage(ctx context.Context, image string) error {
	if strings.TrimSpace(image) == "" {
		return fmt.Errorf("cloudrun: image must be non-empty")
	}
	return nil
}

func (r *CloudRunRuntime) Sync(ctx context.Context, id string, direction SyncDirection) error {
	return fmt.Errorf("cloudrun: agent workspace sync is not supported by the Cloud Run runtime; use the Hub workspace API for hosted agents")
}

func (r *CloudRunRuntime) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	if r.exec == nil {
		return "", fmt.Errorf("cloudrun: exec connector not configured")
	}
	if err := r.resolveConfig(ctx); err != nil {
		return "", fmt.Errorf("failed to resolve Cloud Run config: %w", err)
	}
	out, err := r.exec.Exec(ctx, r.config.ProjectID, r.config.Location, id, cmd)
	return string(out), err
}

// ExecWithStdin runs cmd on the instance with stdin piped from the given
// reader, instead of embedding data in cmd's argv. See #1355.
func (r *CloudRunRuntime) ExecWithStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	if r.exec == nil {
		return "", fmt.Errorf("cloudrun: exec connector not configured")
	}
	if err := r.resolveConfig(ctx); err != nil {
		return "", fmt.Errorf("failed to resolve Cloud Run config: %w", err)
	}
	out, err := r.exec.ExecWithStdin(ctx, r.config.ProjectID, r.config.Location, id, cmd, stdin)
	return string(out), err
}

func (r *CloudRunRuntime) Attach(ctx context.Context, id string) error {
	if r.exec == nil {
		return fmt.Errorf("cloudrun: exec connector not configured")
	}
	if err := r.resolveConfig(ctx); err != nil {
		return fmt.Errorf("failed to resolve Cloud Run config: %w", err)
	}
	return r.exec.Connect(ctx, r.config.ProjectID, r.config.Location, id)
}

func (r *CloudRunRuntime) GetWorkspacePath(ctx context.Context, id string) (string, error) {
	return "", fmt.Errorf("cloudrun: host workspace paths are not available for Cloud Run instances; use the Hub workspace API")
}

// StreamLogs tails log output in real time.
func (r *CloudRunRuntime) StreamLogs(ctx context.Context, instanceName string, opts cloudrun.LogOptions) (<-chan cloudrun.LogEntry, error) {
	if err := r.resolveConfig(ctx); err != nil {
		return nil, fmt.Errorf("failed to resolve Cloud Run config: %w", err)
	}
	logClient, err := cloudrun.NewLogClient(ctx, r.config.ProjectID, r.clientOpts...)
	if err != nil {
		return nil, fmt.Errorf("initializing log client: %w", err)
	}
	// Note: We don't defer logClient.Close() here because it's streaming.
	// The client might need to be closed later, or we can rely on GC/context cancellation.

	ch, err := logClient.StreamLogs(ctx, instanceName, opts)
	if err != nil {
		_ = logClient.Close()
		return nil, fmt.Errorf("streaming logs: %w", err)
	}

	// Create a wrapper channel to close the client when context is done or channel is closed
	outCh := make(chan cloudrun.LogEntry)
	go func() {
		defer func() { _ = logClient.Close() }()
		defer close(outCh)
		for entry := range ch {
			select {
			case outCh <- entry:
			case <-ctx.Done():
				return
			}
		}
	}()
	return outCh, nil
}

// sanitizeGCPLabelKey converts a label key to comply with GCP naming constraints.
// GCP label keys must: start with a lowercase letter, contain only lowercase letters,
// digits, underscores, and dashes, and be at most 63 characters long.
// Dots are replaced with underscores.
func sanitizeGCPLabelKey(key string) string {
	key = strings.Map(func(r rune) rune {
		if r == '.' || r == '/' {
			return '_'
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 32 // lowercase
		}
		return '_'
	}, key)
	// GCP label keys must start with a lowercase letter. Prepend "k_" if
	// the sanitized key begins with a digit, underscore, or dash.
	if len(key) > 0 && (key[0] < 'a' || key[0] > 'z') {
		key = "k_" + key
	}
	if len(key) > 63 {
		key = key[:63]
	}
	return key
}

// sanitizeGCPLabelValue ensures a label value complies with GCP constraints.
// Values must be at most 63 characters, contain only lowercase letters, digits,
// underscores, and dashes, and must start and end with alphanumeric characters.
// Empty values are allowed.
func sanitizeGCPLabelValue(value string) string {
	if value == "" {
		return value
	}
	value = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 32 // lowercase
		}
		return '_'
	}, value)
	// GCP label values must start and end with an alphanumeric character.
	value = strings.TrimFunc(value, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	if len(value) > 63 {
		value = value[:63]
	}
	return value
}

// errEmptyPerAgentCloudRun is returned by CloudRunRuntime.Run for an
// empty-per-agent agent (design #2703).
var errEmptyPerAgentCloudRun = errors.New("cloudrun: \"Empty directory per agent\" (empty-per-agent) workspaces are not supported on the Cloud Run runtime, " +
	"which mounts the project's shared workspace; use a Docker, Podman, Apple or Kubernetes broker for this project")

// errWorktreePerAgentCloudRun is returned by CloudRunRuntime.Run for a
// worktree-per-agent agent (ptone/scion#7865).
var errWorktreePerAgentCloudRun = errors.New(`cloudrun: "Worktree per agent" (worktree-per-agent) workspaces are not supported on the Cloud Run runtime; ` +
	`Cloud Run supports "Clone per agent" (clone-per-agent) and "Shared workspace" (shared-plain) modes, ` +
	`or use a Docker, Podman or Apple broker for this project`)

// errCloudRunNeedsNFSWorkspace is returned, wrapped with the backend name,
// by CloudRunRuntime.Run for a workspace backend other than "nfs"
// (ptone/scion#5264).
var errCloudRunNeedsNFSWorkspace = errors.New("cloudrun: the Cloud Run runtime needs an NFS (Filestore) workspace share: " +
	"it mounts the agent's workspace and home only from that share. Set server.project_storage.backend to \"nfs\" " +
	"with the Filestore share in server.project_storage.nfs.shares[0] (server and export), mounted on the broker " +
	"under server.project_storage.nfs.mount_root, or use a Docker, Podman, Apple or Kubernetes broker for this project")

// rejectNonNFSOnCloudRun fails when cfg's workspace backend is not "nfs".
func rejectNonNFSOnCloudRun(cfg RunConfig) error {
	if cfg.WorkspaceBackendName == "nfs" {
		return nil
	}
	backend := cfg.WorkspaceBackendName
	if backend == "" {
		backend = "none"
	}
	return fmt.Errorf("%w (workspace backend: %s)", errCloudRunNeedsNFSWorkspace, backend)
}

// isEmptyPerAgentRun reports whether cfg starts an empty-per-agent agent,
// identified by SCION_WORKSPACE_MODE in its env. Runtimes that cannot
// provide the private workspace use it to refuse the mode at Run, which
// backs up their SupportsEmptyPerAgentWorkspace=false opt-out for requests
// that reach the broker before its first heartbeat corrects the static
// registration capabilities.
func isEmptyPerAgentRun(cfg RunConfig) bool {
	for _, kv := range cfg.Env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && k == "SCION_WORKSPACE_MODE" && store.ResolveWorkspaceSharingMode(v) == store.SharingModeEmptyPerAgent {
			return true
		}
	}
	return false
}

// isClonePerAgentRun reports whether cfg starts a clone-per-agent agent:
// SCION_WORKSPACE_MODE clone-per-agent in its env and a git clone to make,
// the same test the agent start uses (isClonePerAgentStart). A start that
// keeps an existing agent on the shared checkout sends shared-plain
// instead (pkg/agent cloudRunKeepSharedCheckout).
func isClonePerAgentRun(cfg RunConfig) bool {
	if cfg.GitClone == nil {
		return false
	}
	for _, kv := range cfg.Env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && k == "SCION_WORKSPACE_MODE" && store.ResolveWorkspaceSharingMode(v) == store.SharingModeClonePerAgent {
			return true
		}
	}
	return false
}

// rejectEmptyPerAgentOnCloudRun fails when cfg starts an empty-per-agent
// agent.
func rejectEmptyPerAgentOnCloudRun(cfg RunConfig) error {
	if isEmptyPerAgentRun(cfg) {
		return errEmptyPerAgentCloudRun
	}
	return nil
}

// isWorktreePerAgentRun reports whether cfg starts a worktree-per-agent agent,
// identified by the effective (last) SCION_WORKSPACE_MODE entry in its env.
func isWorktreePerAgentRun(cfg RunConfig) bool {
	for i := len(cfg.Env) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(cfg.Env[i], "=")
		if ok && k == "SCION_WORKSPACE_MODE" {
			return store.ResolveWorkspaceSharingMode(v) == store.SharingModeWorktreePerAgent
		}
	}
	return false
}

// rejectWorktreePerAgentOnCloudRun fails when cfg starts a worktree-per-agent
// agent.
func rejectWorktreePerAgentOnCloudRun(cfg RunConfig) error {
	if isWorktreePerAgentRun(cfg) {
		return errWorktreePerAgentCloudRun
	}
	return nil
}
