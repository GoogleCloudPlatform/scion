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

// Goal: Make Kubernetes ImageVolume admission, pull and mount failures actionable.
// Why: Kubelet shares its pull machinery with ordinary container images.
// Invariants: Require image-specific evidence; never echo admission or CRI text.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
)

var (
	imageVolumeField      = regexp.MustCompile(`\bspec\.volumes\[([0-9]+)\](?:\.image\b|: Required value: must specify a volume type)`)
	imageVolumeFeature    = regexp.MustCompile(`(?:^|[[:space:]"'(])(?:ImageVolume|[Ii]mage volumes?)\b`)
	imageVolumeTypeDenied = regexp.MustCompile(`\b(?:restricted|invalid) volume type "?image"?\b`)
	imageVolumeMount      = regexp.MustCompile(`(?:^|[[:space:]])ImageVolumeMountFailed\b`)
	imagePullReference    = regexp.MustCompile(`(?i)(?:pull(?: and unpack)? image|pulling image|container image|resolve reference|image pull failed for) "?([^"\s]+)`)
)

// Goal: Attribute only a rejected image source to ImageVolume admission.
// Why: Older APIs can discard .image and then reject the sourceless volume.
// Invariants: Neither unrelated validation nor transport errors change type.
func podCreateError(pod *corev1.Pod, err error) error {
	fallback := fmt.Errorf("failed to create pod: %w", err)
	var status k8serrors.APIStatus
	if !errors.As(err, &status) {
		return fallback
	}
	rejection := status.Status()
	code := int(rejection.Code)
	admissionStatus := k8serrors.IsInvalid(err) || k8serrors.IsBadRequest(err) || k8serrors.IsForbidden(err) ||
		code == http.StatusBadRequest || code == http.StatusForbidden || code == http.StatusUnprocessableEntity
	if !admissionStatus {
		return fallback
	}
	fields := []string{rejection.Message}
	if rejection.Details != nil {
		for _, cause := range rejection.Details.Causes {
			fields = append(fields, cause.Field+": "+cause.Message)
		}
	}
	text := strings.Join(fields, "\n")
	for _, match := range imageVolumeField.FindAllStringSubmatch(text, -1) {
		i, parseErr := strconv.Atoi(match[1])
		if parseErr == nil && i < len(pod.Spec.Volumes) && pod.Spec.Volumes[i].Image != nil {
			return imageVolumeRejected(err)
		}
	}
	if (imageVolumeTypeDenied.MatchString(text) || imageVolumeFeature.MatchString(text)) && len(imageVolumeRefs(pod)) > 0 {
		return imageVolumeRejected(err)
	}
	return fallback
}

// Goal: Preserve API error identity behind a fixed remediation.
// Why: A StatusError can include complete rejected field values.
// Invariants: Only errors.Is/As can access the original admission details.
func imageVolumeRejected(cause error) error {
	return newLaunchFailure(api.LaunchCodeContainerConfig, api.LaunchStepPodCreate, api.ImageVolumeRejected,
		&opaqueRunScopeError{msg: api.ImageVolumeRejected + ": " + api.ImageVolumeFailureHint(api.LaunchCodeContainerConfig, api.ImageVolumeRejected), cause: cause})
}

// Goal: Canonicalize image references the same way Docker and containerd do.
// Why: Short or untagged volume refs arrive fully qualified in pull errors.
// Invariants: Default docker.io/library and :latest when no tag or digest is set.
func canonicalizeImageRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	name, digest, hasDigest := strings.Cut(ref, "@")
	first, rest, hasSlash := strings.Cut(name, "/")
	switch {
	case !hasSlash:
		name = "docker.io/library/" + name
	case strings.EqualFold(first, "index.docker.io") || strings.EqualFold(first, "docker.io"):
		if !strings.Contains(rest, "/") {
			name = "docker.io/library/" + rest
		} else {
			name = "docker.io/" + rest
		}
	case !strings.ContainsAny(first, ".:") && !strings.EqualFold(first, "localhost"):
		name = "docker.io/" + name
	default:
		name = strings.ToLower(first) + "/" + rest
	}
	if hasDigest {
		return name + "@" + digest
	}
	lastSlash := strings.LastIndexByte(name, '/')
	if !strings.Contains(name[lastSlash+1:], ":") {
		name += ":latest"
	}
	return name
}

// Goal: Track image sources separately from NFS probes.
// Why: A shared reference makes a volume pull indistinguishable from a container pull.
// Invariants: Mask ambiguous references but retain names for FailedMount events.
func imageVolumeRefs(pod *corev1.Pod) map[string]string {
	var refs map[string]string
	for _, v := range pod.Spec.Volumes {
		if v.Image == nil || v.Image.Reference == "" {
			continue
		}
		if refs == nil {
			refs = make(map[string]string)
		}
		refs[v.Name] = canonicalizeImageRef(v.Image.Reference)
	}
	if len(refs) == 0 {
		return nil
	}
	containers := make(map[string]bool)
	for _, group := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for _, c := range group {
			containers[canonicalizeImageRef(c.Image)] = true
		}
	}
	for name, ref := range refs {
		if containers[ref] {
			refs[name] = ""
		}
	}
	return refs
}

// Goal: Fail before provisioning if the API silently pruned a requested image.
// Why: An older API may default an unknown volume source to an empty directory.
// Invariants: Allow admission rewrites, but watch only requested image sources.
func (w podMountWatch) verifyImageSources(created *corev1.Pod) error {
	if len(w.images) == 0 {
		return nil
	}
	refs := imageVolumeRefs(created)
	for name := range w.images {
		ref, ok := refs[name]
		if !ok {
			return imageVolumeRejected(errors.New("admitted pod lacks the requested ImageVolume source"))
		}
		w.images[name] = ref
	}
	return nil
}

// Goal: Match a pull to a volume without mistaking the base or init image for it.
// Why: A container and a volume can share a reference, even in one pod.
// Invariants: Only exact, unambiguous references count; no substring matching.
func (w podMountWatch) imagePullVolume(message string) string {
	match := imagePullReference.FindStringSubmatch(message)
	if match == nil {
		return ""
	}
	ref := canonicalizeImageRef(strings.TrimSuffix(match[1], ":"))
	var first string
	for name, image := range w.images {
		if image != "" && image == ref && (first == "" || name < first) {
			first = name
		}
	}
	return first
}

// Goal: Distinguish precise terminal kubelet errors without requiring Events RBAC.
// Why: Kubelet reports volume pulls via the consuming container's Waiting state.
// Invariants: Never infer a volume failure from a generic waiting reason alone.
func (w podMountWatch) imageWaitingError(reason, message string) error {
	if len(w.images) == 0 {
		return nil
	}
	switch reason {
	case "ImagePullBackOff", "ErrImagePull", "ErrImageNeverPull", "RegistryUnavailable", "SignatureValidationFailed", "InvalidImageName":
		if w.imagePullVolume(message) != "" {
			return imageMountError(api.ImageVolumePullFailed)
		}
	case "CreateContainerError", "CreateContainerConfigError", api.ImageVolumeMountFailed:
		if reason == api.ImageVolumeMountFailed || imageVolumeMount.MatchString(message) || imageVolumeFeature.MatchString(message) {
			return imageMountError(api.ImageVolumeMountFailed)
		}
	}
	return nil
}

// Goal: Resolve otherwise ambiguous terminal pulls using the last pod pull event.
// Why: A registry error can omit the reference from the container Waiting message.
// Invariants: One bounded lookup; reject stale, superseded, and conflicting evidence.
func (r *KubernetesRuntime) volumePullEvent(ctx context.Context, namespace string, pod *corev1.Pod, watch podMountWatch, message string) bool {
	if len(watch.images) == 0 || imagePullReference.MatchString(message) {
		return false
	}
	var latest *corev1.Event
	matched := false
	for _, event := range r.podMountEvents(ctx, namespace, pod) {
		switch event.Reason {
		case "Pulled", "Pulling":
		case "Failed", "BackOff":
			if !imagePullReference.MatchString(event.Message) {
				continue
			}
		default:
			continue
		}
		at := eventTime(event)
		if !at.IsZero() && r.now().Sub(at) > defaultMountFailGrace {
			continue
		}
		volume := event.InvolvedObject.FieldPath == "" && (event.Reason == "Failed" || event.Reason == "BackOff") && watch.imagePullVolume(event.Message) != ""
		if latest == nil || at.After(eventTime(latest)) || (at.Equal(eventTime(latest)) && !volume) {
			latest, matched = event, volume
		}
	}
	return matched
}

// Goal: Match image-specific kubelet events while pod creation is pending.
// Why: CRI can report a mount failure without a Kubernetes volume name.
// Invariants: Successful pull events and unrelated container failures never count.
func (w podMountWatch) imageEvent(e *corev1.Event) (string, string) {
	if len(w.images) == 0 {
		return "", ""
	}
	switch e.Reason {
	case "Failed", "BackOff", "ErrImageNeverPull", eventReasonFailedMount, api.ImageVolumeMountFailed:
		if name := w.imagePullVolume(e.Message); name != "" {
			return name, api.ImageVolumePullFailed
		}
		if e.Reason == api.ImageVolumeMountFailed || imageVolumeMount.MatchString(e.Message) || imageVolumeFeature.MatchString(e.Message) {
			return "", api.ImageVolumeMountFailed
		}
	}
	return "", ""
}

// Goal: Give operators a stable remedy without publishing registry diagnostics.
// Why: Kubelet errors may contain credentials, image URLs and internal paths.
// Invariants: Fixed reason and text only; preserve existing wire vocabulary.
func imageMountError(reason string) error {
	msg := reason + ": " + api.ImageVolumeFailureHint(api.LaunchCodeVolumeMountFailed, reason)
	return newLaunchFailure(api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, reason, errors.New(msg))
}
