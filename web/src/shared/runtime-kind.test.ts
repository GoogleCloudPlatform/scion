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

import { describe, it, expect } from 'vitest';
import {
  isKubernetesRuntimeType,
  isBrokerKubernetesOnly,
  isTargetKubernetesOnly,
} from './runtime-kind.js';

describe('isKubernetesRuntimeType', () => {
  it('accepts every spelling the runtime factory treats as Kubernetes', () => {
    expect(isKubernetesRuntimeType('kubernetes')).toBe(true);
    expect(isKubernetesRuntimeType('k8s')).toBe(true);
    expect(isKubernetesRuntimeType('remote')).toBe(true);
  });

  it('rejects other runtime types and empty input', () => {
    expect(isKubernetesRuntimeType('docker')).toBe(false);
    expect(isKubernetesRuntimeType('podman')).toBe(false);
    expect(isKubernetesRuntimeType('apple')).toBe(false);
    expect(isKubernetesRuntimeType(undefined)).toBe(false);
    expect(isKubernetesRuntimeType('')).toBe(false);
  });
});

describe('isBrokerKubernetesOnly', () => {
  it('classifies a Runtime Broker by runtimeTarget.type under any accepted spelling', () => {
    expect(isBrokerKubernetesOnly({ runtimeTarget: { type: 'kubernetes' } })).toBe(true);
    expect(isBrokerKubernetesOnly({ runtimeTarget: { type: 'k8s' } })).toBe(true);
    expect(isBrokerKubernetesOnly({ runtimeTarget: { type: 'remote' } })).toBe(true);
    expect(isBrokerKubernetesOnly({ runtimeTarget: { type: 'docker' } })).toBe(false);
  });

  it('is false when runtimeTarget is absent', () => {
    expect(isBrokerKubernetesOnly({})).toBe(false);
    expect(isBrokerKubernetesOnly(undefined)).toBe(false);
  });
});

describe('isTargetKubernetesOnly', () => {
  it('is false with no broker', () => {
    expect(isTargetKubernetesOnly(undefined)).toBe(false);
  });

  it('classifies a Runtime Broker by runtimeTarget.type', () => {
    expect(isTargetKubernetesOnly({ runtimeTarget: { type: 'kubernetes' } })).toBe(true);
    expect(isTargetKubernetesOnly({ runtimeTarget: { type: 'docker' } })).toBe(false);
  });
});
