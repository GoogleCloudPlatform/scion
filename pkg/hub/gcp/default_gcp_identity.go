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

package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Default GCP identity project setting annotation keys (mirrored from
// project_settings_handlers.go and pinned by TestGCPDefaultIdentityAnnotationKeysMatchRegistry).
const (
	GcpAnnotationDefaultIdentityMode = "scion.io/default-gcp-identity-mode"
	GcpAnnotationDefaultIdentitySAID = "scion.io/default-gcp-identity-service-account-id"
	// JSON object: broker profile name -> registered SA ID.
	GcpAnnotationDefaultIdentitySAIDByProfile = "scion.io/default-gcp-identity-service-account-id-by-profile"
	// JSON object: flat Runtime Broker ID -> registered SA ID.
	GcpAnnotationDefaultIdentitySAIDByBroker = "scion.io/default-gcp-identity-service-account-id-by-broker"
)

// ProfileDefaultSAIDsFromAnnotations decodes the per-profile default service
// account annotation. A missing, empty or malformed value yields nil (the
// annotation is written only by SetProfileDefaultSAIDsAnnotation, so a
// malformed value means a hand edit; it is logged and ignored).
func ProfileDefaultSAIDsFromAnnotations(annotations map[string]string) map[string]string {
	raw := annotations[GcpAnnotationDefaultIdentitySAIDByProfile]
	if raw == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		slog.Warn("ignoring malformed per-profile default GCP service account annotation",
			"annotation", GcpAnnotationDefaultIdentitySAIDByProfile, "error", err)
		return nil
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// SetProfileDefaultSAIDsAnnotation stores m as the per-profile default
// service account annotation, or deletes the annotation when m is empty.
func SetProfileDefaultSAIDsAnnotation(annotations map[string]string, m map[string]string) {
	if annotations == nil {
		// Callers initialize the map; nothing can be stored without one.
		return
	}
	if len(m) == 0 {
		delete(annotations, GcpAnnotationDefaultIdentitySAIDByProfile)
		return
	}
	// encoding/json sorts map keys, so the stored value is stable.
	b, err := json.Marshal(m)
	if err != nil {
		// A map[string]string always marshals; keep the stored value rather
		// than writing a partial one.
		return
	}
	annotations[GcpAnnotationDefaultIdentitySAIDByProfile] = string(b)
}

// BrokerDefaultSAIDsFromAnnotations decodes the per-broker default service
// account annotation. A missing, empty or malformed value yields nil.
func BrokerDefaultSAIDsFromAnnotations(annotations map[string]string) map[string]string {
	raw := annotations[GcpAnnotationDefaultIdentitySAIDByBroker]
	if raw == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		slog.Warn("ignoring malformed per-broker default GCP service account annotation",
			"annotation", GcpAnnotationDefaultIdentitySAIDByBroker, "error", err)
		return nil
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// SetBrokerDefaultSAIDsAnnotation stores m as the per-broker default service
// account annotation, or deletes the annotation when m is empty.
func SetBrokerDefaultSAIDsAnnotation(annotations map[string]string, m map[string]string) {
	if annotations == nil {
		return
	}
	if len(m) == 0 {
		delete(annotations, GcpAnnotationDefaultIdentitySAIDByBroker)
		return
	}
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	annotations[GcpAnnotationDefaultIdentitySAIDByBroker] = string(b)
}

// IsKubernetesRuntimeType reports whether a BrokerProfile.Type names the
// Kubernetes runtime, under any spelling the runtime factory accepts
// (pkg/runtime/factory.go): "kubernetes" itself, the "k8s" alias, and
// "remote" (normalized to "kubernetes" before dispatch). Phase 1
// (pkg/runtimebroker/start_context.go, ptone/scion#2338) classifies by this
// same string set, checked against the resolved runtime's Name() rather than
// a stored profile field, so the two cannot drift on which spellings count.
//
// A profile's Type is the profile's resolved runtime type: the explicit
// `type:` of the runtime entry the profile's `runtime:` field references,
// else that entry's key (cmd/broker.go buildBrokerProfiles and
// cmd/server_broker.go buildStoreBrokerProfiles, the same rule as the
// broker's /info in pkg/runtimebroker/handlers.go). So `runtimes.gke-prod:
// {type: kubernetes}` referenced by `runtime: gke-prod` reports Type
// "kubernetes", and a key spelled "docker" with `type: kubernetes` reports
// "kubernetes" too. Profile names are never inspected. A record registered
// by an older broker, or by a broker that could not load its settings,
// still carries the runtime key as Type and is classified by that key, as
// before, until the broker registers again.
func IsKubernetesRuntimeType(t string) bool {
	switch t {
	case "kubernetes", "k8s", "remote":
		return true
	default:
		return false
	}
}

// Default-tier labels for the agent-creation GCP identity ladder (explicit
// request -> per-broker default -> per-profile default -> project default ->
// hub default -> unset, the broker applies its runtime default). They name the
// tier in log lines and in the user-facing error text, so an operator can tell
// which setting to fix.
//
// A DefaultTier is a struct rather than a string so the per-broker and
// per-profile rungs can name the broker or profile their entry belongs to in
// the user-facing error text.
type DefaultTier struct {
	// name labels the tier in log lines ("project", "hub", "project profile", "project broker").
	name string
	// profile is the broker profile of a per-profile default, "" otherwise.
	profile string
	// brokerID and brokerName identify the flat Runtime Broker of a per-broker default.
	brokerID   string
	brokerName string
}

var (
	DefaultTierProject = DefaultTier{name: "project"}
	DefaultTierHub     = DefaultTier{name: "hub"}
)

// ProfileDefaultTier is the tier of the per-profile default for profile.
func ProfileDefaultTier(profile string) DefaultTier {
	return DefaultTier{name: "project profile", profile: profile}
}

// BrokerDefaultTier is the tier of the per-broker default for a flat Runtime Broker.
func BrokerDefaultTier(brokerID, brokerName string) DefaultTier {
	return DefaultTier{name: "project broker", brokerID: brokerID, brokerName: brokerName}
}

func (t DefaultTier) BrokerLabel() string {
	if t.brokerName != "" {
		return t.brokerName
	}
	return t.brokerID
}

// Subject names the setting at fault in an error, e.g. "project default",
// `project default for Runtime Broker "cr-east"`, or `project default for profile "remote"`.
func (t DefaultTier) Subject() string {
	switch {
	case t.brokerID != "" || t.brokerName != "":
		return fmt.Sprintf("project default for Runtime Broker %q", t.BrokerLabel())
	case t.profile != "":
		return fmt.Sprintf("project default for profile %q", t.profile)
	default:
		return t.name + " default"
	}
}

// setting names what the operator should update.
func (t DefaultTier) setting() string {
	switch {
	case t.brokerID != "" || t.brokerName != "":
		return fmt.Sprintf("the project's per-broker default service account for Runtime Broker %q", t.BrokerLabel())
	case t.profile != "":
		return fmt.Sprintf("the project's per-profile default service account for profile %q", t.profile)
	default:
		return "the " + t.name + "'s default GCP identity setting"
	}
}

// fixer and fix name who changes the default and where (ptone/scion#4019):
// the settings field to update and the API route or page that carries it.
func (t DefaultTier) fixer() string {
	if t == DefaultTierHub {
		return "a hub admin"
	}
	return "a project admin"
}

func (t DefaultTier) fix() string {
	switch {
	case t.brokerID != "" || t.brokerName != "":
		if t.brokerName != "" && t.brokerID != "" && t.brokerName != t.brokerID {
			return fmt.Sprintf("the %q (%s) entry of defaultGCPIdentityServiceAccountIDByBroker in the project settings "+
				"(PUT /api/v1/projects/<project>/settings, or scion project identity default set|unset --broker %s)",
				t.brokerID, t.brokerName, t.brokerID)
		}
		id := t.brokerID
		if id == "" {
			id = t.brokerName
		}
		return fmt.Sprintf("the %q entry of defaultGCPIdentityServiceAccountIDByBroker in the project settings "+
			"(PUT /api/v1/projects/<project>/settings, or scion project identity default set|unset --broker %s)",
			id, id)
	case t.profile != "":
		return fmt.Sprintf("the %q entry of defaultGCPIdentityServiceAccountIDByProfile in the project settings "+
			"(PUT /api/v1/projects/<project>/settings, or the project's settings page)", t.profile)
	case t == DefaultTierHub:
		return "agent_defaults.default_gcp_identity_service_account_id in the hub's server config " +
			"(PUT /api/v1/admin/server-config, or the admin server-config page)"
	default:
		return "defaultGCPIdentityServiceAccountID in the project settings " +
			"(PUT /api/v1/projects/<project>/settings, or the project's settings page)"
	}
}

func (t DefaultTier) fixForMode(mode string) string {
	if mode != "" && mode != store.GCPMetadataModeAssign {
		switch t {
		case DefaultTierHub:
			return "agent_defaults.default_gcp_identity_mode in the hub's server config " +
				"(PUT /api/v1/admin/server-config, or the admin server-config page)"
		case DefaultTierProject:
			return "defaultGCPIdentityMode in the project settings " +
				"(PUT /api/v1/projects/<project>/settings, or scion project identity default set|unset)"
		}
	}
	return t.fix()
}

// BrokerRejectionSuffix formats the attribution appended when a Runtime Broker
// 400 rejects a GCP identity on agent create that came from this default rung
// rather than an explicit request GCP identity.
func (t DefaultTier) BrokerRejectionSuffix(mode string) string {
	return fmt.Sprintf(" (GCP identity was set by the %s; %s can change or clear %s, or pass an explicit GCP identity on the request)",
		t.Subject(), t.fixer(), t.fixForMode(mode))
}

// IsBrokerGCPIdentityError reports whether a Runtime Broker 400 validation
// error message rejects an agent's GCP identity configuration. Generic
// "service account" / "serviceaccount" substrings are intentionally omitted so
// Kubernetes pod-spec ServiceAccount validation 400s are not misattributed to a
// default GCP identity rung.
func IsBrokerGCPIdentityError(msg string) bool {
	lower := strings.ToLower(msg)
	for _, marker := range []string{
		"gcp identit",
		"service_account",
		"passthrough",
		"assigned identit",
		"cloud run identity",
		"cloud run native identity",
		"not attachable",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// ProjectProfileDefaultSA returns the per-profile default GCP service
// account ID (ProjectSettings.DefaultGCPIdentityServiceAccountIDByProfile)
// for the profile the agent runs under, and that profile's name. Both are
// empty when the project sets no per-profile default or has no entry for
// that profile, and the caller then applies the rest of the ladder
// unchanged.
//
// The profile is resolved with the same helpers the hub-default passthrough
// rung uses, so both rungs agree on which profile an agent dispatches under:
// EffectiveRuntimeProfileName (request profile, then the project's active
// profile), then ResolveAgentRuntimeProfileType against the broker record
// (falling back to the broker's default profile, or its single profile).
// When the broker record is unavailable or does not list a named profile,
// the named profile itself is used: the agent is dispatched under that name
// either way. The caller pins the returned profile onto the agent (see
// PinResolvedProfile) so the broker cannot dispatch it under another one.
func (s *Service) ProjectProfileDefaultSA(ctx context.Context, runtimeBrokerID string, project *store.Project, requestProfile string) (profile, saID string) {
	if s == nil || s.d == nil || project == nil {
		return "", ""
	}
	byProfile := ProfileDefaultSAIDsFromAnnotations(project.Annotations)
	if len(byProfile) == 0 {
		return "", ""
	}
	profile = EffectiveRuntimeProfileName(requestProfile, project)
	if runtimeBrokerID != "" {
		if st := s.d.Store(); st != nil {
			broker, err := st.GetRuntimeBroker(ctx, runtimeBrokerID)
			if err == nil && broker != nil {
				if resolved, _, ok := ResolveAgentRuntimeProfileType(broker, profile); ok {
					profile = resolved
				}
			} else {
				slog.Debug("per-profile default GCP service account: runtime broker unavailable, using the named profile only",
					"project_id", project.ID, "broker", runtimeBrokerID, "profile", profile, "error", err)
			}
		}
	}
	if profile == "" {
		return "", ""
	}
	saID = byProfile[profile]
	if saID == "" {
		return "", ""
	}
	return profile, saID
}

// PinResolvedProfile pins profile onto the agent's applied config and its
// CreateInputs (what reincarnate replays) when they name none yet, so the
// agent dispatches under the profile a profile-scoped default, or the
// passthrough mode decision (translatePassthroughForSandbox), was made for.
// An explicit profile already set is never overwritten.
func PinResolvedProfile(ac *store.AgentAppliedConfig, profile string) {
	if ac == nil || profile == "" {
		return
	}
	if ac.Profile == "" {
		ac.Profile = profile
	}
	if ac.CreateInputs != nil && ac.CreateInputs.Profile == "" {
		ac.CreateInputs.Profile = profile
	}
}

// ResolveDefaultSAAssignmentCore is the transport-independent body shared by
// every default-tier assign rung of the GCP identity ladder: the HTTP
// project-default and hub-default rungs in the interactive/API create path
// (via ResolveDefaultSAAssignment below), and both rungs on the scheduled
// dispatch path (applyScheduledProjectDefaultGCPIdentity, server.go), which
// has no http.ResponseWriter to write to. Routing all four call sites through
// one function is what keeps them from drifting apart (#1927).
//
// r is used only to annotate authorization-denial logs with the request
// path and may be nil for the scheduler, which authorizes against the
// identity already on ctx (the principal of the schedule's latest revision)
// rather than an HTTP request; evaluateSAAssignment accepts a nil request.
//
// A default that names an unavailable, unverified, or unauthorized account
// fails resolution rather than silently falling back to block (P10): the
// operator set the default, so the operator needs to hear that it is broken.
// The returned error is a *DefaultSAUnusableError (not available / not
// verified), a *SAAssignOutcome (authorization gate), an *ErrGCPSAAmbiguous
// (the reference matched more than one account), or any other error, which
// is an internal failure (for example the store) and not a statement about
// the default. A caller with an HTTP response renders them the way
// ResolveDefaultSAAssignment does.
func (s *Service) ResolveDefaultSAAssignmentCore(ctx context.Context, r *http.Request, projectID, saID, surface string, tier DefaultTier) (*store.GCPIdentityConfig, error) {
	if s == nil || s.d == nil {
		return nil, ErrGCPServiceUnavailable
	}
	sa, err := s.ResolveGCPServiceAccountRef(ctx, projectID, saID)
	var amb *ErrGCPSAAmbiguous
	if errors.As(err, &amb) {
		slog.Warn(tier.name+"-default SA assignment failed: service account reference is ambiguous",
			"surface", surface,
			"project_id", projectID,
			"sa_ref", saID)
		return nil, amb
	}
	// An internal failure is not "not available": reporting it as one would
	// tell the operator to fix a default that is fine. Only ErrNotFound is
	// folded into the not-available answer below, together with an
	// unreachable account, so those two stay indistinguishable.
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	// Scope-aware admissibility (P4 item F), same predicate as the two
	// caller-supplied assign sites. A default may legitimately nominate a
	// hub-scoped account; a project-scoped one is only usable in its own
	// project.
	if err != nil || sa == nil || !sa.ReachableFromProject(projectID) {
		slog.Warn(tier.name+"-default SA assignment failed: service account not available",
			"surface", surface,
			"project_id", projectID,
			"sa_id", saID,
			"err", err)
		return nil, &DefaultSAUnusableError{msg: fmt.Sprintf("%s GCP service account is not available in this project; "+
			"update %s: %s must change or clear %s.", tier.Subject(), tier.setting(), tier.fixer(), tier.fix())}
	}
	if !authz.GcpServiceAccountVerified(sa) {
		slog.Warn(tier.name+"-default SA assignment failed: service account not verified",
			"surface", surface,
			"project_id", projectID,
			"sa_id", sa.ID, "sa_email", sa.Email)
		// Naming the account follows the spec §9 Q1 rule: the caller is
		// creating an agent in this project, and the account is reachable
		// from it.
		return nil, &DefaultSAUnusableError{msg: fmt.Sprintf("%s GCP service account is not verified: "+
			"the hub cannot obtain tokens for %s. %s Or %s can point %s at a verified account.",
			tier.Subject(), sa.Email, IdentityVerifyRemedy(sa.Scope), tier.fixer(), tier.fix())}
	}

	// P10: Authorization gate for default SA assignment.
	//
	// Design §4.5 (ruled by ptone): default assignment checks the immediate
	// agent creator. The principal is:
	//   - for a human-created agent: the human creator;
	//   - for agent-creates-agent: the creating agent's assigned SA;
	//   - for a scheduled dispatch: the schedule's immediate creator, resolved
	//     by scheduledCreatorIdentity and placed on ctx before this runs —
	//     the same principal the project-default rung already authorizes
	//     against on this path, so the hub-default rung mirrors it exactly.
	//
	// The operator selected an available default, but did not grant every
	// future creator permission to act as it. The same holds one tier down:
	// a hub-configured default is no more a grant than a project one.
	//
	// evaluateSAAssignment runs:
	//   1. Hub-scoped mode coupling (D4) — denies hub-scoped SAs
	//      when gcpIamCheckMode != enforce.
	//   1a. Refusal of a broker host service account translation record
	//      (saReferencePreconditions), for every caller.
	//   2. Hub ActionAssign authorization.
	//   3. GCP actAs check via callerPrincipal, using the identity on ctx.
	//   4. Audit record via EvaluateActAs with the given surface.
	if outcome := s.d.EvaluateSAAssignment(ctx, r, sa, projectID, surface); !outcome.Allowed {
		slog.Warn(tier.name+"-default SA assignment denied by authorization gate",
			"surface", surface,
			"project_id", projectID,
			"sa_id", sa.ID, "sa_email", sa.Email)
		return nil, &outcome
	}

	return &store.GCPIdentityConfig{
		MetadataMode:        store.GCPMetadataModeAssign,
		ServiceAccountID:    sa.ID,
		ServiceAccountEmail: sa.Email,
		ProjectID:           sa.ProjectID,
	}, nil
}

// DefaultSAUnusableError is ResolveDefaultSAAssignmentCore's refusal of a
// configured default that is not available or not verified: a 400 the
// operator fixes by updating the default. It is a type rather than a plain
// error so callers can tell it from an internal failure without matching
// message text.
type DefaultSAUnusableError struct{ msg string }

func (e *DefaultSAUnusableError) Error() string { return e.msg }

// ResolveDefaultSAAssignment is the HTTP-transport wrapper around
// ResolveDefaultSAAssignmentCore for the interactive/API create path: on
// failure it writes the appropriate HTTP error (a *DefaultSAUnusableError as
// a 400 validation error, a *SAAssignOutcome and an *ErrGCPSAAmbiguous through
// their own writers, anything else as a plain 500 that does not echo the
// error) and returns ok=false.
func (s *Service) ResolveDefaultSAAssignment(ctx context.Context, w http.ResponseWriter, r *http.Request, projectID, saID, surface string, tier DefaultTier) (*store.GCPIdentityConfig, bool) {
	if s == nil || s.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, ErrGCPServiceUnavailable.Error(), nil)
		return nil, false
	}
	cfg, err := s.ResolveDefaultSAAssignmentCore(ctx, r, projectID, saID, surface, tier)
	if err == nil {
		return cfg, true
	}
	var outcome *SAAssignOutcome
	if errors.As(err, &outcome) {
		outcome.Write(w)
		return nil, false
	}
	if WriteGCPSAAmbiguous(w, err) {
		return nil, false
	}
	var unusable *DefaultSAUnusableError
	if errors.As(err, &unusable) {
		apierr.WriteError(w, http.StatusBadRequest, ErrCodeIdentityDefaultInvalid, unusable.Error(), nil)
		return nil, false
	}
	// An internal failure. Always a plain 500, never mapped through
	// writeErrorFromErr: a wrapped store sentinel would come out as a 404 or
	// 409, which would read as a statement about the default.
	slog.ErrorContext(ctx, tier.name+"-default SA assignment failed: internal error",
		"surface", surface, "project_id", projectID, "error", err)
	apierr.InternalError(w)
	return nil, false
}

// HubDefaultPassthroughAllowed reports whether a hub-default "passthrough"
// may be applied to an agent named agentName, dispatched to runtimeBrokerID
// under the given ProfileName — the effective profile for this dispatch
// (request profile, else the project's active profile; see
// EffectiveRuntimeProfileName), which may still be empty when neither the
// request nor the project named one. When allowed, the second return value
// is the specific profile name that was checked; callers should pin
// AppliedConfig.Profile to it before dispatch so the broker cannot resolve a
// different profile than the one this gate evaluated.
//
// Explicit passthrough requests go through authorizePassthroughIdentity
// (broker owner or admin, plus actAs on the broker host SA). A hub-wide
// default cannot run that gate meaningfully on behalf of the admin who set
// it, and granting it unconditionally would hand every broker's host
// identity — including remote brokers registered by other users — to every
// agent creator on the hub. The intended use is the single-node VM, whose
// broker is the embedded (co-located) one, so the hub default is confined to
// that broker. Anything else is denied, and the reason is logged so an
// operator can see why the hub default did not take effect; the caller
// leaves AppliedConfig.GCPIdentity unset on denial (ptone/scion#2328) rather
// than writing an explicit "block", so the broker applies its own
// runtime-aware default instead (unchanged "block" on most runtimes,
// "passthrough" on Kubernetes, which does not accept an explicit "block"
// here even if this gate wrote one).
//
// The broker check is isEmbeddedBroker, which compares against the embedded
// broker ID the server records at startup (SetEmbeddedBrokerID). It
// deliberately does not trust the scion.io/broker-role label: broker labels
// are writable by the broker's owner through the runtime-broker update API,
// so the label is not an authoritative signal for this gate — the recorded
// embedded broker ID is.
//
// Co-located registration runs after the Hub listener starts, so startup
// marks the embedded broker as expected (ExpectEmbeddedBroker) and this gate
// waits, bounded, for registration rather than denying an agent created in
// that window. When the result is still negative, the log line names the
// cause: registration failed, still pending, no embedded broker at all, or a
// different broker.
//
// Being the embedded broker is necessary but no longer sufficient: the
// embedded broker can itself run more than one runtime profile (for example
// a local container runtime alongside a kubernetes-type one), so this also
// calls HubDefaultRuntimeAllowed to resolve which profile this agent's
// dispatch actually uses and confine the default to the runtimes it was
// designed for. See that function's doc comment for the runtime rule.
func (s *Service) HubDefaultPassthroughAllowed(ctx context.Context, runtimeBrokerID, projectID, agentName, profileName string) (bool, string) {
	if s == nil || s.d == nil {
		return false, ""
	}
	if runtimeBrokerID == "" {
		slog.Info("hub-default GCP passthrough denied: no runtime broker resolved",
			"surface", gcpclient.SurfaceHubDefault, "project_id", projectID)
		return false, ""
	}
	state := s.d.WaitForEmbeddedBroker(ctx)
	if state.Has(runtimeBrokerID) {
		return s.HubDefaultRuntimeAllowed(ctx, runtimeBrokerID, profileName, agentName, projectID)
	}
	switch {
	case state.RegErr != "":
		slog.Warn("hub-default GCP passthrough denied: co-located broker registration failed at startup, so the hub has no embedded broker",
			"surface", gcpclient.SurfaceHubDefault, "project_id", projectID,
			"broker", runtimeBrokerID, "registration_error", state.RegErr)
	case state.Pending:
		slog.Warn("hub-default GCP passthrough denied: co-located broker registration still pending",
			"surface", gcpclient.SurfaceHubDefault, "project_id", projectID,
			"broker", runtimeBrokerID, "waited", state.WaitTimeout)
	case len(state.IDs) == 0:
		slog.Info("hub-default GCP passthrough denied: hub has no embedded broker registered",
			"surface", gcpclient.SurfaceHubDefault, "project_id", projectID,
			"broker", runtimeBrokerID)
	default:
		slog.Info("hub-default GCP passthrough denied: broker is not the hub's embedded broker",
			"surface", gcpclient.SurfaceHubDefault, "project_id", projectID,
			"broker", runtimeBrokerID, "embedded_brokers", state.IDs)
	}
	return false, ""
}

// ProjectDefaultPassthroughAllowed reports whether a project-default
// "passthrough" may be applied to an agent named agentName, dispatched to
// runtimeBrokerID under ProfileName (the effective profile; see
// EffectiveRuntimeProfileName). It applies the hub-default confinement
// unchanged (HubDefaultPassthroughAllowed: the embedded broker, on a local
// container runtime), then the passthrough authority
// (evaluatePassthroughIdentity) for the identity on ctx: the requesting user
// on agent create, the schedule's principal on scheduled dispatch. Both must
// hold. Confinement runs first so a broker outside it costs no permission
// check.
//
// A project default is checked here at consume time as well as when it is
// saved (validateDefaultGCPIdentity), so a default saved before that check
// existed, or copied in with a project, still cannot grant passthrough to a
// caller without the authority. On denial the caller leaves
// AppliedConfig.GCPIdentity unset, as the hub-default rung does. On a grant
// the second return value is the profile to pin, as for the hub default.
func (s *Service) ProjectDefaultPassthroughAllowed(ctx context.Context, r *http.Request, runtimeBrokerID, projectID, agentName, profileName string) (bool, string) {
	if s == nil || s.d == nil {
		return false, ""
	}
	allowed, resolvedProfile := s.HubDefaultPassthroughAllowed(ctx, runtimeBrokerID, projectID, agentName, profileName)
	if !allowed {
		slog.InfoContext(ctx, "project-default GCP passthrough denied: outside the passthrough default confinement",
			"surface", gcpclient.SurfacePassthroughProjectDefault, "project_id", projectID, "agent", agentName,
			"broker", runtimeBrokerID)
		return false, ""
	}
	st := s.d.Store()
	if st == nil {
		slog.InfoContext(ctx, "project-default GCP passthrough denied: runtime broker unavailable",
			"surface", gcpclient.SurfacePassthroughProjectDefault, "project_id", projectID, "agent", agentName,
			"broker", runtimeBrokerID)
		return false, ""
	}
	broker, err := st.GetRuntimeBroker(ctx, runtimeBrokerID)
	if err != nil || broker == nil {
		slog.InfoContext(ctx, "project-default GCP passthrough denied: runtime broker unavailable",
			"surface", gcpclient.SurfacePassthroughProjectDefault, "project_id", projectID, "agent", agentName,
			"broker", runtimeBrokerID, "error", err)
		return false, ""
	}
	if ok, denialMsg := s.d.EvaluatePassthroughIdentity(ctx, r, broker, projectID, gcpclient.SurfacePassthroughProjectDefault); !ok {
		slog.InfoContext(ctx, "project-default GCP passthrough denied: caller lacks passthrough authority",
			"surface", gcpclient.SurfacePassthroughProjectDefault, "project_id", projectID, "agent", agentName,
			"broker", runtimeBrokerID, "reason", denialMsg)
		return false, ""
	}
	return true, resolvedProfile
}

// hubDefaultPassthroughRuntimeTypes are the runtime profile types the
// hub-default passthrough rung may apply to: local container runtimes that
// run on the broker's own host and therefore share its metadata server.
//
// Kept separate from nodeBoundProfileTypes (harness_config_handlers.go),
// which drives image-status aggregation for an unrelated purpose. Widening
// that map for image reasons must not silently widen this security gate, so
// this gate keeps its own list. docker and podman are runtimes that exec a
// local daemon on the broker host with no network boundary between the
// container and the host's metadata server. "container" (Apple Container,
// macOS-only) is deliberately excluded: it has no GCE metadata server to
// reach in the first place, so there is nothing to gain by allowlisting it,
// and it fails closed here like any other unlisted type.
var hubDefaultPassthroughRuntimeTypes = map[string]bool{
	"docker": true,
	"podman": true,
}

// HubDefaultRuntimeAllowed reports whether the runtime profile an agent's
// dispatch resolves to on runtimeBrokerID is one the hub-default passthrough
// rung may apply to: a local container runtime that shares its host's
// metadata server (hubDefaultPassthroughRuntimeTypes, above). A
// kubernetes-type profile, or a profile that cannot be resolved at all, is
// denied: the caller then leaves the agent's GCP identity unset, the hub
// sends no metadata mode, and the broker applies its runtime default
// ("block" on most runtimes, "passthrough" on Kubernetes).
//
// Like resolvePassthroughProfile (handlers_agents_core.go), this resolves
// the single profile this agent's dispatch will actually use
// (ResolveAgentRuntimeProfileType), because one broker can run more than one
// runtime profile and only one of them applies to a given agent. On a grant
// it returns that profile's name so the caller can pin AppliedConfig.Profile
// to it.
func (s *Service) HubDefaultRuntimeAllowed(ctx context.Context, runtimeBrokerID, profileName, agentName, projectID string) (bool, string) {
	if s == nil || s.d == nil {
		return false, ""
	}
	st := s.d.Store()
	if st == nil {
		slog.Info("hub-default GCP passthrough denied: runtime broker unavailable",
			"surface", gcpclient.SurfaceHubDefault, "project_id", projectID, "agent", agentName,
			"broker", runtimeBrokerID, "profile", profileName)
		return false, ""
	}
	broker, err := st.GetRuntimeBroker(ctx, runtimeBrokerID)
	if err != nil || broker == nil {
		slog.Info("hub-default GCP passthrough denied: runtime broker unavailable",
			"surface", gcpclient.SurfaceHubDefault, "project_id", projectID, "agent", agentName,
			"broker", runtimeBrokerID, "profile", profileName, "error", err)
		return false, ""
	}
	// A flat Runtime Broker serves one runtime target: the gate evaluates
	// its type and pins no profile.
	if broker.IsFlat() {
		if !hubDefaultPassthroughRuntimeTypes[broker.RuntimeTarget.Type] {
			slog.Info("hub-default GCP passthrough denied: flat Runtime Broker target is not a local container runtime",
				"surface", gcpclient.SurfaceHubDefault, "project_id", projectID, "agent", agentName,
				"broker", runtimeBrokerID, "runtime_target_type", broker.RuntimeTarget.Type)
			return false, ""
		}
		return true, ""
	}
	resolvedProfile, runtimeType, ok := ResolveAgentRuntimeProfileType(broker, profileName)
	if !ok {
		slog.Info("hub-default GCP passthrough denied: runtime profile could not be resolved",
			"surface", gcpclient.SurfaceHubDefault, "project_id", projectID, "agent", agentName,
			"broker", runtimeBrokerID, "profile", profileName)
		return false, ""
	}
	if !hubDefaultPassthroughRuntimeTypes[runtimeType] {
		slog.Info("hub-default GCP passthrough denied: runtime is not a local-container runtime",
			"surface", gcpclient.SurfaceHubDefault, "project_id", projectID, "agent", agentName,
			"broker", runtimeBrokerID, "profile", resolvedProfile, "runtime_type", runtimeType)
		return false, ""
	}
	return true, resolvedProfile
}

// ResolveAgentRuntimeProfileType resolves the profile name and BrokerProfile
// type the hub believes an agent's dispatch will run under: the profile
// named ProfileName when the caller supplied one (the effective profile —
// request, else project active profile), else the broker's own default
// profile (DefaultProfile, recorded at registration from the broker's local
// active_profile setting — see registerGlobalProjectAndBroker). A named
// profile the broker does not have, a default profile the broker does not
// have or has not reported, or a broker with no profiles at all are all
// unresolvable, and the caller must fail closed rather than guess.
//
// This is registration-time data, so it can disagree with what the broker
// itself resolves for the same profile name at dispatch time against its
// own, current project-effective settings (an in-repo override, a DB
// settings overlay, or just registration drift) — this function approximates
// the broker's resolution, it does not guarantee it. HubDefaultRuntimeAllowed
// marks its grant accordingly (RequireLocalRuntime) so the broker can
// re-verify the resolved runtime itself before honoring passthrough.
func ResolveAgentRuntimeProfileType(broker *store.RuntimeBroker, profileName string) (resolvedProfile, runtimeType string, ok bool) {
	if profileName == "" {
		profileName = broker.DefaultProfile
	}
	if profileName != "" {
		for _, p := range broker.Profiles {
			if p.Name == profileName {
				return p.Name, p.Type, true
			}
		}
		return "", "", false
	}
	// Neither the caller nor the broker's own registration named a profile
	// (an old broker record predating DefaultProfile, most likely). A single
	// configured profile is unambiguous even without a name for it; more than
	// one is a guess, and the caller must fail closed rather than make it.
	if len(broker.Profiles) == 1 {
		return broker.Profiles[0].Name, broker.Profiles[0].Type, true
	}
	return "", "", false
}

// EffectiveRuntimeProfileName resolves the profile name the hub-default
// passthrough gate should evaluate, at the same precedence
// applyProjectDefaults (project_settings_handlers.go) later applies to
// AppliedConfig.Profile: the request's explicit profile first, else the
// project's active-profile setting. It deliberately does not fall further to
// the broker's own default profile — that step happens once inside
// ResolveAgentRuntimeProfileType, which needs the broker record.
//
// Both the create path (handlers_agents_core.go) and the scheduled dispatch
// path (server.go) call this before HubDefaultPassthroughAllowed, which runs
// before deriveAgentConfig/applyProjectDefaults would otherwise stamp
// AppliedConfig.Profile from the project setting. Without this, the gate
// would evaluate a different, less specific profile (or none) than the one
// the agent actually dispatches under.
func EffectiveRuntimeProfileName(requestProfile string, project *store.Project) string {
	if requestProfile != "" {
		return requestProfile
	}
	if project == nil || project.Annotations == nil {
		return ""
	}
	return project.Annotations[store.AnnotationProjectActiveProfile]
}
