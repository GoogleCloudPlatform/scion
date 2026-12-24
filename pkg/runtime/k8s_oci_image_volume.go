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

// Goal: Realize Kubernetes image volumes alongside existing pod mounts.
// Why: Kubelet, not the broker, resolves and pulls the image reference.
// Invariants: Only the agent receives the read-only image mount.
package runtime

import (
	"fmt"
	"path"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	corev1 "k8s.io/api/core/v1"
)

// Goal: Add a validated image volume and return its normalized agent mount path.
// Why: Kubelet uses the pod's imagePullSecrets for both containers and volumes.
// Invariants: Leave pod credentials intact and inherit the agent's effective pull
// policy unless the read-only volume overrides it.
func addOCIImagePodVolume(pod *corev1.Pod, index int, v api.VolumeMount) (string, error) {
	realized, err := realizeUserVolume(v.Source, path.Clean(v.Target), true, projectfs.RuntimePod)
	if err != nil {
		return "", fmt.Errorf("volumes[%d]: cannot realize image mount: %w", index, err)
	}
	agent := &pod.Spec.Containers[0]
	policy := corev1.PullPolicy(v.PullPolicy)
	if policy == "" {
		policy = agent.ImagePullPolicy
	}
	name := fmt.Sprintf("oci-img-vol-%d", index)
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			Image: &corev1.ImageVolumeSource{Reference: v.Source, PullPolicy: policy},
		},
	})
	agent.VolumeMounts = append(agent.VolumeMounts, corev1.VolumeMount{
		Name: name, MountPath: realized.Target, ReadOnly: true,
	})
	return realized.Target, nil
}

// Goal: Reject image target collisions regardless of declaration order.
// Why: A later GCS mount can shadow an earlier image just as easily as the reverse.
// Invariants: Count final agent mounts once; ignore duplicates not involving an image.
func checkOCIImageTargets(mounts []corev1.VolumeMount, imageTargets []string) error {
	if len(imageTargets) == 0 {
		return nil
	}
	counts := make(map[string]int, len(mounts))
	for _, mount := range mounts {
		counts[path.Clean(mount.MountPath)]++
	}
	for _, target := range imageTargets {
		if counts[target] > 1 {
			return fmt.Errorf("%w: image volume mount target %q conflicts with an existing pod mount; choose a unique target", ErrInvalidVolumeConfig, target)
		}
	}
	return nil
}
