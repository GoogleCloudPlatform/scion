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

package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	substrateRevertTimeout   = 5 * time.Minute
	substrateTagReadyTimeout = 5 * time.Minute
)

// SnapshotTagSupported implements SnapshotTagger.
func (r *SubstrateRuntime) SnapshotTagSupported() bool { return true }

// RevertSupported implements Reverter.
func (r *SubstrateRuntime) RevertSupported() bool { return true }

var (
	_ SnapshotTagger = (*SubstrateRuntime)(nil)
	_ Reverter       = (*SubstrateRuntime)(nil)
)

// resolveSourceTagForRun validates a source_tag reference ("<tag>" or
// "<atespace>/<tag>"), verifies the tag is completed and permitted for the
// target atespace (requiring TAG_SCOPE_PUBLISHED across atespaces), and
// resolves the tag's matching ActorTemplate while verifying that the template
// satisfies Scion's security invariants (digest-pinned image match,
// sciontool substrate-serve command, worker_selector, trust bundle, and
// allowed volumes).
func (r *SubstrateRuntime) resolveSourceTagForRun(ctx context.Context, cfg RunConfig, targetAtespace, rawRef string) (templateRef, tagRef *ateapipb.ObjectRef, err error) {
	tagAtespace, tagName, err := api.ParseSubstrateTagRef(rawRef, targetAtespace)
	if err != nil {
		return nil, nil, fmt.Errorf("substrate: %w", err)
	}

	tagObjRef := &ateapipb.ObjectRef{Atespace: tagAtespace, Name: tagName}
	tag, err := r.client.GetTag(ctx, &ateapipb.GetTagRequest{Tag: tagObjRef})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, nil, fmt.Errorf("substrate: source_tag %s/%s: %w", tagAtespace, tagName, ErrTagNotFound)
		}
		return nil, nil, fmt.Errorf("substrate: get source_tag %s/%s: %w", tagAtespace, tagName, err)
	}

	if tag.GetMetadata().GetDeleteTime() != nil {
		return nil, nil, fmt.Errorf("substrate: source_tag %s/%s is being deleted", tagAtespace, tagName)
	}
	if tagAtespace != targetAtespace && tag.GetScope() != ateapipb.TagScope_TAG_SCOPE_PUBLISHED {
		return nil, nil, fmt.Errorf("substrate: source_tag %s/%s is not published (TAG_SCOPE_PUBLISHED required for cross-atespace fork)", tagAtespace, tagName)
	}
	durableState := tag.GetStatus().GetSnapshot().GetDurableSnapshot().GetState()
	if durableState != ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED {
		return nil, nil, fmt.Errorf("substrate: source_tag %s/%s snapshot is not completed (state: %s)", tagAtespace, tagName, durableState)
	}
	wantTemplateUID := tag.GetStatus().GetActorTemplateUid()
	if wantTemplateUID == "" {
		return nil, nil, fmt.Errorf("substrate: source_tag %s/%s has no actor_template_uid", tagAtespace, tagName)
	}

	matchedTmpl, err := r.findActorTemplateByUID(ctx, tagAtespace, wantTemplateUID, cfg.Image, cfg.Resources)
	if err != nil {
		return nil, nil, fmt.Errorf("substrate: resolve ActorTemplate for source_tag %s/%s: %w", tagAtespace, tagName, err)
	}
	if err := r.verifySourceTagTemplate(matchedTmpl, cfg.Image, cfg.Resources); err != nil {
		return nil, nil, fmt.Errorf("substrate: source_tag %s/%s template %s/%s failed verification: %w",
			tagAtespace, tagName, tagAtespace, matchedTmpl.GetMetadata().GetName(), err)
	}

	return &ateapipb.ObjectRef{Atespace: tagAtespace, Name: matchedTmpl.GetMetadata().GetName()}, tagObjRef, nil
}

// findActorTemplateByUID locates the ActorTemplate in atespace whose UID
// matches wantUID. It first probes the deterministic content-addressed name
// (O(1) fast path), then falls back to paginated ListActorTemplates.
func (r *SubstrateRuntime) findActorTemplateByUID(ctx context.Context, atespace, wantUID, imageDigest string, resources *api.ResourceSpec) (*ateapipb.ActorTemplate, error) {
	expectedName := substrateTemplateName(imageDigest, r.cfg, resources)
	if tmpl, err := r.client.GetActorTemplate(ctx, &ateapipb.GetActorTemplateRequest{
		ActorTemplate: &ateapipb.ObjectRef{Atespace: atespace, Name: expectedName},
	}); err == nil && tmpl.GetMetadata().GetUid() == wantUID {
		return tmpl, nil
	} else if err != nil && status.Code(err) != codes.NotFound {
		return nil, fmt.Errorf("get actor template %s/%s: %w", atespace, expectedName, err)
	}

	pageToken := ""
	for page := 0; ; page++ {
		if page >= maxActorListPages {
			return nil, fmt.Errorf("list actor templates in %s: exceeded %d pages", atespace, maxActorListPages)
		}
		resp, err := r.client.ListActorTemplates(ctx, &ateapipb.ListActorTemplatesRequest{
			Atespace: atespace,
			Options:  &ateapipb.ListOptions{PageSize: substrateListPageSize, PageToken: pageToken},
		})
		if err != nil {
			return nil, fmt.Errorf("list actor templates in %s: %w", atespace, err)
		}
		for _, tmpl := range resp.GetActorTemplates() {
			if tmpl.GetMetadata().GetUid() == wantUID {
				return tmpl, nil
			}
		}
		next := resp.GetNextPageToken()
		if next != "" && next == pageToken {
			return nil, fmt.Errorf("list actor templates in %s: server returned a repeated page token", atespace)
		}
		pageToken = next
		if pageToken == "" {
			break
		}
	}
	return nil, fmt.Errorf("no ActorTemplate with uid %q found in atespace %q", wantUID, atespace)
}

// verifySourceTagTemplate enforces Scion's template security and resource
// invariants before creating an actor (and delivering bootstrap secrets)
// against an existing tag's ActorTemplate. Every security-sensitive field is
// checked against buildActorTemplate's exact contract so an untrusted or
// drifted cross-atespace template cannot redirect snapshot storage, inject
// env/mounts/volumes/capabilities, override wakeup probes, or bypass compute
// limits.
func (r *SubstrateRuntime) verifySourceTagTemplate(tmpl *ateapipb.ActorTemplate, wantImage string, resources *api.ResourceSpec) error {
	wantTmpl, err := buildActorTemplate(tmpl.GetMetadata().GetAtespace(), tmpl.GetMetadata().GetName(), wantImage, r.cfg, resources)
	if err != nil {
		return fmt.Errorf("build expected template: %w", err)
	}
	wantContainer := wantTmpl.GetContainers()[0]

	containers := tmpl.GetContainers()
	if len(containers) != 1 {
		return fmt.Errorf("expected exactly 1 container, got %d", len(containers))
	}
	c := containers[0]
	if c.GetImage() != wantImage {
		return fmt.Errorf("container image %q does not match configured image %q", c.GetImage(), wantImage)
	}
	if !slices.Equal(c.GetCommand(), wantContainer.GetCommand()) {
		return fmt.Errorf("container command %v does not match %v", c.GetCommand(), wantContainer.GetCommand())
	}
	if len(c.GetArgs()) != 0 {
		return fmt.Errorf("container args %v must be empty", c.GetArgs())
	}
	if !proto.Equal(c.GetWakeupProbe(), wantContainer.GetWakeupProbe()) {
		return fmt.Errorf("container wakeup_probe does not match expected Scion probe")
	}
	if c.GetResources() != nil {
		return fmt.Errorf("container-level resources override is not permitted in tag template")
	}
	if !proto.Equal(tmpl.GetResources(), wantTmpl.GetResources()) {
		return fmt.Errorf("template resources do not match configured limits")
	}

	// Verify SnapshotConfig so a cross-atespace published template cannot
	// redirect subsequent memory snapshots (containing victim tokens/secrets)
	// to an attacker-controlled storage_location or downgrade fidelity.
	gotSnap := tmpl.GetSnapshotConfig()
	wantSnap := wantTmpl.GetSnapshotConfig()
	if gotSnap.GetStorageLocation() != wantSnap.GetStorageLocation() {
		return fmt.Errorf("snapshot_config.storage_location %q does not match configured %q",
			gotSnap.GetStorageLocation(), wantSnap.GetStorageLocation())
	}
	if gotSnap.GetPreferredFidelity() != wantSnap.GetPreferredFidelity() {
		return fmt.Errorf("snapshot_config.preferred_fidelity %s does not match %s",
			gotSnap.GetPreferredFidelity(), wantSnap.GetPreferredFidelity())
	}

	// Verify container env contains only the expected trust-bundle CA paths
	// (none when egress_trust_bundle is unset), with no duplicate keys,
	// preventing an untrusted template from injecting LD_PRELOAD/PATH/secret
	// env vars into PID 1.
	wantEnv := make(map[string]string)
	if r.cfg.EgressTrustBundle != "" {
		for _, name := range substrateenv.TrustBundleVarNames {
			value := substrateTrustBundleFile
			if name == "SSL_CERT_DIR" {
				value = substrateTrustBundleMountPath
			}
			wantEnv[name] = value
		}
	}
	if len(c.GetEnv()) != len(wantEnv) {
		return fmt.Errorf("container env does not match expected Scion template environment")
	}
	gotEnv := make(map[string]string, len(c.GetEnv()))
	for _, ev := range c.GetEnv() {
		if _, dup := gotEnv[ev.GetName()]; dup {
			return fmt.Errorf("duplicate container env key %q in tag template", ev.GetName())
		}
		gotEnv[ev.GetName()] = ev.GetValue()
	}
	if !maps.Equal(gotEnv, wantEnv) {
		return fmt.Errorf("container env does not match expected Scion template environment")
	}

	gotSelector := tmpl.GetWorkerSelector().GetMatchLabels()
	if !maps.Equal(gotSelector, r.cfg.WorkerSelector) {
		return fmt.Errorf("worker_selector mismatch")
	}

	// Verify Linux capabilities match Scion's contract: no dropped default
	// capabilities (which would break setuid/runtime assumptions) and no added
	// capabilities outside Scion's required allowlist (with no duplicates).
	if len(c.GetSecurityContext().GetCapabilities().GetDrop()) != 0 {
		return fmt.Errorf("unexpected container capabilities.drop in tag template")
	}
	seenCaps := make(map[string]struct{}, len(c.GetSecurityContext().GetCapabilities().GetAdd()))
	for _, capName := range c.GetSecurityContext().GetCapabilities().GetAdd() {
		if _, dup := seenCaps[capName]; dup {
			return fmt.Errorf("duplicate container capability %q in tag template", capName)
		}
		seenCaps[capName] = struct{}{}
		if !slices.Contains(substrateContainerCapabilitiesAdd, capName) {
			return fmt.Errorf("unexpected container capability %q in tag template", capName)
		}
	}

	wantVolCount := 1
	if r.cfg.EgressTrustBundle != "" {
		wantVolCount = 2
	}
	if len(tmpl.GetVolumes()) != wantVolCount {
		return fmt.Errorf("unexpected volume count %d in tag template (want %d)", len(tmpl.GetVolumes()), wantVolCount)
	}
	hasWorkspace := false
	hasTrustBundle := false
	for _, v := range tmpl.GetVolumes() {
		switch v.GetName() {
		case "workspace":
			if hasWorkspace {
				return fmt.Errorf("duplicate workspace volume in tag template")
			}
			if v.GetDurableDir() == nil || v.GetExternal() != nil || v.GetImage() != nil || v.GetSystemInfo() != nil {
				return fmt.Errorf("workspace volume must be exclusively DurableDir")
			}
			hasWorkspace = true
		case "system-info":
			if r.cfg.EgressTrustBundle == "" {
				return fmt.Errorf("unexpected system-info volume when egress_trust_bundle is unset")
			}
			if hasTrustBundle {
				return fmt.Errorf("duplicate system-info volume in tag template")
			}
			if v.GetSystemInfo() == nil || v.GetDurableDir() != nil || v.GetExternal() != nil || v.GetImage() != nil {
				return fmt.Errorf("system-info volume must be exclusively SystemInfo")
			}
			ds := v.GetSystemInfo().GetDataSources()
			if len(ds) != 1 || ds[0].GetActorMetadata() != nil || ds[0].GetTrustBundle() == nil ||
				!slices.Equal(ds[0].GetTrustBundle().GetNames(), []string{r.cfg.EgressTrustBundle}) ||
				ds[0].GetTrustBundle().GetPath() != substrateTrustBundleFileName {
				return fmt.Errorf("system-info trust bundle does not match configured egress_trust_bundle %q", r.cfg.EgressTrustBundle)
			}
			hasTrustBundle = true
		default:
			return fmt.Errorf("unexpected volume %q in tag template", v.GetName())
		}
	}
	if !hasWorkspace {
		return fmt.Errorf("template is missing required workspace volume")
	}
	if r.cfg.EgressTrustBundle != "" && !hasTrustBundle {
		return fmt.Errorf("template is missing configured egress_trust_bundle %q", r.cfg.EgressTrustBundle)
	}

	wantMounts := map[string]string{
		"/workspace": "workspace",
	}
	if r.cfg.EgressTrustBundle != "" {
		wantMounts[substrateTrustBundleMountPath] = "system-info"
	}
	if len(c.GetVolumeMounts()) != len(wantMounts) {
		return fmt.Errorf("container volume_mounts do not match expected Scion mounts")
	}
	gotMounts := make(map[string]string, len(c.GetVolumeMounts()))
	for _, m := range c.GetVolumeMounts() {
		if _, dup := gotMounts[m.GetMountPath()]; dup {
			return fmt.Errorf("duplicate container volume_mount path %q in tag template", m.GetMountPath())
		}
		gotMounts[m.GetMountPath()] = m.GetName()
	}
	if !maps.Equal(gotMounts, wantMounts) {
		return fmt.Errorf("container volume_mounts do not match expected Scion mounts")
	}
	return nil
}

// CreateTag implements SnapshotTagger: prepares a warm Substrate actor for
// clean fan-out via POST /scion/v1/prepare-snapshot (unless opts.SkipPrepare),
// synchronously suspends it, and creates an immutable reusable Substrate Tag
// in the actor's atespace.
func (r *SubstrateRuntime) CreateTag(ctx context.Context, ref RunRef, opts CreateSnapshotTagOptions) (*SnapshotTagInfo, error) {
	if err := api.ValidateSubstrateTagName(opts.Name); err != nil {
		return nil, fmt.Errorf("substrate: %w", err)
	}
	atespace, actorName, err := splitSubstrateID(ref.ID)
	if err != nil {
		return nil, err
	}
	id := atespace + "/" + actorName

	actor, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			r.dropRouterActor(atespace, actorName)
			return nil, fmt.Errorf("substrate: actor %s: %w", id, ErrSnapshotTargetGone)
		}
		return nil, fmt.Errorf("substrate: get actor %s: %w", id, err)
	}
	uid := actor.GetMetadata().GetUid()
	if ref.RunID != "" {
		if run := recordedRunIDForUID(uid); run != "" && run != ref.RunID {
			return nil, fmt.Errorf("substrate: actor %s belongs to run %q, not %q: %w", id, run, ref.RunID, ErrRunMismatch)
		}
	}

	// Fail fast before quiescing/suspending a live actor when the requested tag
	// name already exists in the atespace.
	if _, err := r.client.GetTag(ctx, &ateapipb.GetTagRequest{
		Tag: &ateapipb.ObjectRef{Atespace: atespace, Name: opts.Name},
	}); err == nil {
		return nil, fmt.Errorf("substrate: tag %s/%s: %w", atespace, opts.Name, ErrTagAlreadyExists)
	} else if status.Code(err) != codes.NotFound {
		return nil, fmt.Errorf("substrate: check existing tag %s/%s: %w", atespace, opts.Name, err)
	}

	if err := r.prepareAndSuspendForTag(ctx, ref, atespace, actorName, actor, opts.SkipPrepare); err != nil {
		return nil, err
	}

	scope := ateapipb.TagScope_TAG_SCOPE_ATESPACE
	if opts.Published {
		scope = ateapipb.TagScope_TAG_SCOPE_PUBLISHED
	}

	created, err := r.client.CreateTag(ctx, &ateapipb.CreateTagRequest{
		Tag: &ateapipb.Tag{
			Metadata: &ateapipb.ResourceMetadata{
				Atespace: atespace,
				Name:     opts.Name,
			},
			Scope:       scope,
			SourceActor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		},
	})
	if err != nil {
		switch status.Code(err) {
		case codes.AlreadyExists:
			return nil, fmt.Errorf("substrate: tag %s/%s: %w", atespace, opts.Name, ErrTagAlreadyExists)
		case codes.NotFound:
			return nil, fmt.Errorf("substrate: source actor %s: %w", id, ErrSnapshotTargetGone)
		default:
			return nil, fmt.Errorf("substrate: create tag %s/%s from %s: %w", atespace, opts.Name, id, err)
		}
	}

	tag, err := r.waitTagReady(ctx, atespace, opts.Name, created)
	if err != nil {
		return nil, err
	}
	return tagToSnapshotTagInfo(tag), nil
}

// prepareAndSuspendForTag drives an actor into a clean, suspended state ready
// for CreateTag. When skipPrepare is false and the actor is not already known
// to have been prepared before its last suspend, it probes healthz (waking a
// suspended actor if needed), calls POST /scion/v1/prepare-snapshot if the
// control server is running/init-failed, and synchronously suspends the actor.
func (r *SubstrateRuntime) prepareAndSuspendForTag(ctx context.Context, ref RunRef, atespace, actorName string, actor *ateapipb.Actor, skipPrepare bool) error {
	id := atespace + "/" + actorName
	uid := actor.GetMetadata().GetUid()
	state := actor.GetStatus().GetState()

	if skipPrepare {
		if state == ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
			return nil
		}
		if err := r.Suspend(ctx, ref); err != nil {
			if errors.Is(err, ErrSuspendTargetGone) {
				return fmt.Errorf("substrate: actor %s: %w", id, ErrSnapshotTargetGone)
			}
			return err
		}
		return nil
	}

	if state == ateapipb.ActorState_ACTOR_STATE_SUSPENDED && isActorPrepared(uid) {
		return nil
	}

	wokenByUs := false
	resuspendIfWoken := func() {
		if wokenByUs {
			r.resuspendAfterFailedResume(atespace, actorName, uid)
		}
	}
	switch state {
	case ateapipb.ActorState_ACTOR_STATE_RUNNING:
		// Ready to probe healthz directly.
	case ateapipb.ActorState_ACTOR_STATE_SUSPENDED,
		ateapipb.ActorState_ACTOR_STATE_SUSPENDING,
		ateapipb.ActorState_ACTOR_STATE_RESUMING:
		woke, err := r.resumeActor(ctx, atespace, actorName, state)
		if err != nil {
			if errors.Is(err, ErrSuspendTargetGone) || isGRPCNotFound(err) {
				r.dropRouterActor(atespace, actorName)
				return fmt.Errorf("substrate: actor %s: %w", id, ErrSnapshotTargetGone)
			}
			if woke {
				r.resuspendAfterFailedResume(atespace, actorName, uid)
			}
			return err
		}
		wokenByUs = true
	default:
		return fmt.Errorf("substrate: actor %s is %s and cannot be prepared for snapshot tag", id, state)
	}

	hz, err := r.waitForAnyHealthz(ctx, atespace, actorName)
	if err != nil {
		resuspendIfWoken()
		return r.redactExecErr(id, err)
	}
	switch hz {
	case healthzAwaitingBootstrap:
		// Control server is already clean and awaiting bootstrap.
		markActorPrepared(uid, true)
	case healthzRunning, healthzInitFailed:
		token := controlTokenFor(id)
		if token == "" {
			resuspendIfWoken()
			return fmt.Errorf("substrate: actor %s has no cached control token in memory to prepare for snapshot tag; delete and recreate the agent", id)
		}
		if err := postPrepareSnapshot(ctx, r.router, atespace, actorName, token, r.execRedactor(id)); err != nil {
			resuspendIfWoken()
			return r.redactExecErr(id, err)
		}
		// prepare-snapshot cleared controlToken inside the actor and returned
		// it to awaiting-bootstrap: drop the now-invalid cached broker token
		// and mark the actor prepared immediately so a subsequent resume can
		// re-bootstrap it even if Suspend retries or fails.
		substrateAgentStateMu.Lock()
		delete(substrateControlTokens, id)
		delete(substrateControlTokenUIDs, id)
		if uid != "" {
			substratePreparedActors[uid] = true
		}
		substrateAgentStateMu.Unlock()
	default:
		resuspendIfWoken()
		return fmt.Errorf("substrate: actor %s reported unexpected healthz state %q during snapshot preparation", id, hz)
	}

	if err := r.Suspend(ctx, ref); err != nil {
		if errors.Is(err, ErrSuspendTargetGone) {
			return fmt.Errorf("substrate: actor %s: %w", id, ErrSnapshotTargetGone)
		}
		return err
	}
	markActorPrepared(uid, true)
	return nil
}

func (r *SubstrateRuntime) waitTagReady(ctx context.Context, atespace, tagName string, tag *ateapipb.Tag) (*ateapipb.Tag, error) {
	if tag.GetStatus().GetSnapshot().GetDurableSnapshot().GetState() == ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED {
		return tag, nil
	}
	deadline := r.nowNow().Add(substrateTagReadyTimeout)
	for {
		cur, err := r.client.GetTag(ctx, &ateapipb.GetTagRequest{
			Tag: &ateapipb.ObjectRef{Atespace: atespace, Name: tagName},
		})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return nil, fmt.Errorf("substrate: tag %s/%s: %w", atespace, tagName, ErrTagNotFound)
			}
			return nil, fmt.Errorf("substrate: get tag %s/%s: %w", atespace, tagName, err)
		}
		if cur.GetMetadata().GetDeleteTime() != nil {
			return nil, fmt.Errorf("substrate: tag %s/%s is being deleted", atespace, tagName)
		}
		if cur.GetStatus().GetSnapshot().GetDurableSnapshot().GetState() == ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED {
			return cur, nil
		}
		if r.nowNow().After(deadline) {
			return nil, fmt.Errorf("substrate: tag %s/%s did not reach COMPLETED within %s", atespace, tagName, substrateTagReadyTimeout)
		}
		if err := r.sleepWithCtx(ctx, actorRunningPollInterval); err != nil {
			return nil, fmt.Errorf("substrate: wait for tag %s/%s: %w", atespace, tagName, err)
		}
	}
}

// GetTag implements SnapshotTagger.
func (r *SubstrateRuntime) GetTag(ctx context.Context, projectID, tagRef string) (*SnapshotTagInfo, error) {
	defaultAtespace := ""
	if projectID != "" {
		defaultAtespace = substrateAtespaceName(projectID)
	}
	atespace, name, err := api.ParseSubstrateTagRef(tagRef, defaultAtespace)
	if err != nil {
		return nil, fmt.Errorf("substrate: %w", err)
	}
	tag, err := r.client.GetTag(ctx, &ateapipb.GetTagRequest{
		Tag: &ateapipb.ObjectRef{Atespace: atespace, Name: name},
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, fmt.Errorf("substrate: tag %s/%s: %w", atespace, name, ErrTagNotFound)
		}
		return nil, fmt.Errorf("substrate: get tag %s/%s: %w", atespace, name, err)
	}
	if defaultAtespace != "" && atespace != defaultAtespace && tag.GetScope() != ateapipb.TagScope_TAG_SCOPE_PUBLISHED {
		return nil, fmt.Errorf("substrate: tag %s/%s is private to another atespace: %w", atespace, name, ErrTagNotFound)
	}
	return tagToSnapshotTagInfo(tag), nil
}

// ListTags implements SnapshotTagger, scoped strictly to projectID's atespace.
func (r *SubstrateRuntime) ListTags(ctx context.Context, projectID string) ([]SnapshotTagInfo, error) {
	if projectID == "" {
		return nil, fmt.Errorf("substrate: projectID is required to list tags")
	}
	atespace := substrateAtespaceName(projectID)
	var out []SnapshotTagInfo
	pageToken := ""
	for page := 0; ; page++ {
		if page >= maxActorListPages {
			return nil, fmt.Errorf("substrate: list tags in %s: exceeded %d pages", atespace, maxActorListPages)
		}
		resp, err := r.client.ListTags(ctx, &ateapipb.ListTagsRequest{
			Atespace: atespace,
			Options:  &ateapipb.ListOptions{PageSize: substrateListPageSize, PageToken: pageToken},
		})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return nil, nil
			}
			return nil, fmt.Errorf("substrate: list tags in %s: %w", atespace, err)
		}
		for _, t := range resp.GetTags() {
			if t.GetMetadata().GetAtespace() != atespace {
				continue
			}
			out = append(out, *tagToSnapshotTagInfo(t))
		}
		next := resp.GetNextPageToken()
		if next != "" && next == pageToken {
			return nil, fmt.Errorf("substrate: list tags in %s: server returned a repeated page token", atespace)
		}
		pageToken = next
		if pageToken == "" {
			break
		}
	}
	return out, nil
}

// DeleteTag implements SnapshotTagger, strictly scoped to projectID's own
// atespace (cross-atespace deletion is rejected).
func (r *SubstrateRuntime) DeleteTag(ctx context.Context, projectID, tagName string) error {
	if projectID == "" {
		return fmt.Errorf("substrate: projectID is required to delete a tag")
	}
	if err := api.ValidateSubstrateTagName(tagName); err != nil {
		return fmt.Errorf("substrate: %w", err)
	}
	atespace := substrateAtespaceName(projectID)
	if _, err := r.client.DeleteTag(ctx, &ateapipb.DeleteTagRequest{
		Tag: &ateapipb.ObjectRef{Atespace: atespace, Name: tagName},
	}); err != nil {
		if status.Code(err) == codes.NotFound {
			return fmt.Errorf("substrate: tag %s/%s: %w", atespace, tagName, ErrTagNotFound)
		}
		return fmt.Errorf("substrate: delete tag %s/%s: %w", atespace, tagName, err)
	}
	return nil
}

// Revert implements Reverter: calls Substrate's RevertActor RPC to roll back
// ref in place to its last completed durable snapshot (such as its initial
// source_tag snapshot or last durable suspend checkpoint) without tearing down
// the actor, waits until the actor reaches ACTOR_STATE_SUSPENDED, and drops
// pooled router tunnels. The actor's in-memory record and cached control token
// are preserved so a subsequent Run(Resume: true) cleanly re-bootstraps (when
// reverting to a prepared tag) or resumes in place (when reverting to a
// running suspend checkpoint).
func (r *SubstrateRuntime) Revert(ctx context.Context, ref RunRef) error {
	atespace, actorName, err := splitSubstrateID(ref.ID)
	if err != nil {
		return err
	}
	id := atespace + "/" + actorName

	actor, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			r.dropRouterActor(atespace, actorName)
			return fmt.Errorf("substrate: actor %s: %w", id, ErrSnapshotTargetGone)
		}
		return fmt.Errorf("substrate: get actor %s: %w", id, err)
	}
	uid := actor.GetMetadata().GetUid()
	if ref.RunID != "" {
		if run := recordedRunIDForUID(uid); run != "" && run != ref.RunID {
			return fmt.Errorf("substrate: actor %s belongs to run %q, not %q: %w", id, run, ref.RunID, ErrRunMismatch)
		}
	}

	resp, err := r.client.RevertActor(ctx, &ateapipb.RevertActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
	})
	if err != nil {
		switch status.Code(err) {
		case codes.NotFound:
			r.dropRouterActor(atespace, actorName)
			return fmt.Errorf("substrate: actor %s: %w", id, ErrSnapshotTargetGone)
		case codes.FailedPrecondition:
			return fmt.Errorf("substrate: revert actor %s: %w (%v)", id, ErrRevertPrecondition, err)
		default:
			return fmt.Errorf("substrate: revert actor %s: %w", id, err)
		}
	}

	if resp.GetActor().GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
		if err := r.waitReverted(ctx, atespace, actorName); err != nil {
			return err
		}
	}
	r.dropRouterActor(atespace, actorName)
	// Only clear prepared state when the actor still holds a live control
	// token (meaning it was running/suspended normally rather than already
	// scrubbed via prepare-snapshot). Keeping prepared=true when no token is
	// cached preserves runResume's ability to re-bootstrap an actor that was
	// tagged and then reverted before resuming.
	if hasControlToken(id) {
		markActorPrepared(uid, false)
	}
	return nil
}

func (r *SubstrateRuntime) waitReverted(ctx context.Context, atespace, actorName string) error {
	deadline := r.nowNow().Add(substrateRevertTimeout)
	for {
		actor, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				r.dropRouterActor(atespace, actorName)
				return fmt.Errorf("substrate: actor %s/%s: %w", atespace, actorName, ErrSnapshotTargetGone)
			}
			return fmt.Errorf("substrate: get actor %s/%s: %w", atespace, actorName, err)
		}
		switch state := actor.GetStatus().GetState(); state {
		case ateapipb.ActorState_ACTOR_STATE_SUSPENDED:
			return nil
		case ateapipb.ActorState_ACTOR_STATE_REVERTING:
		default:
			return fmt.Errorf("substrate: actor %s/%s is %s, not SUSPENDED, after RevertActor", atespace, actorName, state)
		}
		if r.nowNow().After(deadline) {
			return fmt.Errorf("substrate: actor %s/%s did not reach SUSPENDED within %s after RevertActor", atespace, actorName, substrateRevertTimeout)
		}
		if err := r.sleepWithCtx(ctx, actorRunningPollInterval); err != nil {
			return fmt.Errorf("substrate: wait for actor %s/%s to revert: %w", atespace, actorName, err)
		}
	}
}

func tagToSnapshotTagInfo(t *ateapipb.Tag) *SnapshotTagInfo {
	if t == nil {
		return nil
	}
	return &SnapshotTagInfo{
		Atespace:  t.GetMetadata().GetAtespace(),
		Name:      t.GetMetadata().GetName(),
		Published: t.GetScope() == ateapipb.TagScope_TAG_SCOPE_PUBLISHED,
		Template:  t.GetStatus().GetActorTemplateUid(),
		State:     t.GetStatus().GetSnapshot().GetDurableSnapshot().GetState().String(),
	}
}

func controlTokenFor(id string) string {
	substrateAgentStateMu.Lock()
	defer substrateAgentStateMu.Unlock()
	return substrateControlTokens[id]
}

func isActorPrepared(uid string) bool {
	if uid == "" {
		return false
	}
	substrateAgentStateMu.Lock()
	defer substrateAgentStateMu.Unlock()
	return substratePreparedActors[uid]
}

func markActorPrepared(uid string, prepared bool) {
	if uid == "" {
		return
	}
	substrateAgentStateMu.Lock()
	defer substrateAgentStateMu.Unlock()
	if prepared {
		substratePreparedActors[uid] = true
	} else {
		delete(substratePreparedActors, uid)
	}
}
