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
import { readFileSync } from 'fs';
import { resolve } from 'path';

/** The Voice navigation icon is project-owned and must ship in production builds. */
describe('voice-cadence icon bundling', () => {
  it('has a tracked source SVG that uses currentColor and no external references', () => {
    const svg = readFileSync(resolve(__dirname, '../../icons/voice-cadence.svg'), 'utf8');
    expect(svg).toContain('<svg');
    expect(svg).toContain('currentColor');
    expect(svg).not.toMatch(/https?:\/\/(?!www\.w3\.org)/);
    expect(svg).not.toMatch(/<script|href=/i);
  });

  it('is the five-bar cadence mark, not the legacy head outline', () => {
    const svg = readFileSync(resolve(__dirname, '../../icons/voice-cadence.svg'), 'utf8');
    expect(svg).toContain('viewBox="0 0 24 24"');
    expect(svg.match(/[Mm]\d/g)).toHaveLength(1);
    expect(svg.match(/v-?\d/g)).toHaveLength(5);
  });

  it('is copied by the icon bundling script into the served icon directory', () => {
    const copied = readFileSync(
      resolve(__dirname, '../../public/shoelace/assets/icons/voice-cadence.svg'),
      'utf8'
    );
    expect(copied).toContain('<svg');
  });
});
