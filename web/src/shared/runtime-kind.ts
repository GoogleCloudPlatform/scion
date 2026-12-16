/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Shared classification for "is this Runtime Broker Kubernetes",
 * used by every surface that explains the "block" GCP identity mode
 * for a Kubernetes target (ptone/scion#2328 Phase 2).
 *
 * The runtime factory (pkg/runtime/factory.go) accepts "k8s" as an alias for
 * "kubernetes" and normalizes "remote" to "kubernetes" before dispatch, so all
 * three spellings are treated as Kubernetes here.
 */
const KUBERNETES_RUNTIME_TYPES = new Set(['kubernetes', 'k8s', 'remote']);

/** A Runtime Broker, or just enough of one to classify its runtime kind. */
export interface RuntimeKindBroker {
  runtimeTarget?: { type?: string } | null;
}

/** Whether a runtime type names the Kubernetes runtime, under any accepted spelling. */
export function isKubernetesRuntimeType(type: string | undefined): boolean {
  return !!type && KUBERNETES_RUNTIME_TYPES.has(type);
}

/** Whether a Runtime Broker serves Kubernetes (`runtimeTarget.type`). */
export function isBrokerKubernetesOnly(broker: RuntimeKindBroker | undefined): boolean {
  return isKubernetesRuntimeType(broker?.runtimeTarget?.type);
}

/** Whether a selected Runtime Broker resolves to Kubernetes. */
export function isTargetKubernetesOnly(broker: RuntimeKindBroker | undefined): boolean {
  return isBrokerKubernetesOnly(broker);
}
