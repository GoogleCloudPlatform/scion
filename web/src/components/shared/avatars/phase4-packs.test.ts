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

import { afterEach, describe, expect, it, vi } from 'vitest';

import './agent-avatar.js';
import '../agent-config-form.js';
import type { ScionAgentAvatar } from './agent-avatar.js';
import type { ScionAgentConfigForm } from '../agent-config-form.js';
import {
  compileAvatarPackManifest,
  getCompiledAvatarPack,
  registerAvatarPackManifest,
  resetAvatarPackRegistry,
  type AvatarPackManifest,
} from './manifest.js';
import { resolveRenderableAvatar } from './resolve.js';
import { buildAgentAvatarOptions, brandingFromConfig } from '../../pages/admin-branding-state.js';

const FIELD_NOTES_V1: AvatarPackManifest = {
  format_version: 1,
  pack_id: 'field-notes',
  content_version: '1.0.0',
  kind: 'family',
  display_name: 'Field Notes',
  author: 'Scion Studio',
  license: 'Apache-2.0',
  palettes: [
    {
      id: 'moss',
      label: 'Moss',
      light: '#b7e4c7',
      enamel: '#52b788',
      shadow: '#2d6a4f',
      rim: '#1b4332',
      eyes: '#d8f3dc',
      gradients: {
        case: [
          { offset: 0, color: '#b7e4c7', opacity: 1 },
          { offset: 1, color: '#2d6a4f', opacity: 1 },
        ],
      },
    },
  ],
  bodies: [
    {
      id: 'moss-critter',
      name: 'Moss Critter',
      default_palette: 'moss',
      expression: 'round',
      pale: false,
      face: {
        x: 28,
        y: 42,
        width: 44,
        height: 24,
        rx: 8,
        panel: 'none',
        pigment: 'rim',
      },
      shell: [{ kind: 'circle', cx: 50, cy: 54, r: 30, fill: '@case' }],
      hero_layers: [
        { kind: 'circle', cx: 38, cy: 38, r: 6, fill: 'highlight', opacity: 0.25, hero_only: true },
      ],
    },
    {
      id: 'fern',
      name: 'Fern',
      default_palette: 'moss',
      expression: 'smile',
      pale: true,
      face: { x: 30, y: 44, width: 40, height: 24, rx: 8, panel: 'none', pigment: 'rim' },
      back_accessories: [
        {
          kind: 'line-path',
          d: 'M50 28Q54 16 50 10',
          stroke: 'shadow',
          stroke_width: 4,
          part: 'sprout',
        },
      ],
      shell: [{ kind: 'rect', x: 24, y: 32, width: 52, height: 48, rx: 18, fill: '@case' }],
      gesture: { part: 'sprout', preset: 'antenna-flex', origin: '50px 28px' },
    },
  ],
};

const FIELD_NOTES_V2: AvatarPackManifest = {
  ...FIELD_NOTES_V1,
  content_version: '2.0.0',
  bodies: [FIELD_NOTES_V1.bodies[0]],
};

describe('Phase 4 portable avatar packs & template portraits', () => {
  afterEach(() => {
    resetAvatarPackRegistry();
    document.body.innerHTML = '';
  });

  it('renders a custom pack body with panel="none", omitted gesture, hero_layers, and custom 2-stop gradient', async () => {
    const compiled = registerAvatarPackManifest(FIELD_NOTES_V1);
    expect(compiled).not.toBeNull();

    const el = document.createElement('scion-agent-avatar') as ScionAgentAvatar;
    el.family = 'field-notes';
    el.version = '1.0.0';
    el.body = 'moss-critter';
    el.finish = 'moss';
    el.placement = 'hero';
    el.state = 'active';
    el.animated = true;
    document.body.appendChild(el);
    await el.updateComplete;

    const svg = el.shadowRoot!.querySelector('svg')!;
    expect(svg.dataset.family).toBe('field-notes');
    expect(svg.dataset.body).toBe('moss-critter');
    expect(svg.dataset.gesture).toBe('none');
    // Visor face panel omitted when panel === 'none'
    expect(svg.querySelector('[data-layer="face"]')).toBeNull();
    // Eyes still render with pigment ('rim' -> #1b4332)
    expect(svg.querySelector('[data-layer="eyes"]')).not.toBeNull();
    // Hero layer renders in shaded hero placement
    expect(svg.querySelector('[data-layer="hero"]')).not.toBeNull();
    // Custom 2-stop gradient rendered without divide-by-zero
    const caseGrad = svg.querySelector('linearGradient[id$="-case"]')!;
    expect(caseGrad.querySelectorAll('stop').length).toBe(2);
  });

  it('preserves pinned v1 pack versions alongside v2', () => {
    registerAvatarPackManifest(FIELD_NOTES_V1);
    registerAvatarPackManifest(FIELD_NOTES_V2);

    const v1 = getCompiledAvatarPack('field-notes', '1.0.0');
    const v2 = getCompiledAvatarPack('field-notes', '2.0.0');
    expect(v1?.bodies['fern']).toBeDefined();
    expect(v2?.bodies['fern']).toBeUndefined();

    const resolvedV1 = resolveRenderableAvatar({
      family: 'field-notes',
      version: '1.0.0',
      body: 'fern',
      palette: 'moss',
    });
    expect(resolvedV1).toEqual({
      family: 'field-notes',
      version: '1.0.0',
      body: 'fern',
      finish: 'moss',
    });
  });

  it('rejects malformed manifests (1-stop gradient, unsupported format_version, unsafe path)', () => {
    const badGrad: AvatarPackManifest = {
      ...FIELD_NOTES_V1,
      palettes: [
        {
          ...FIELD_NOTES_V1.palettes[0],
          gradients: { case: [{ offset: 0, color: '#ffffff' }] },
        },
      ],
    };
    expect(compileAvatarPackManifest(badGrad)).toBeNull();

    const badFormat: AvatarPackManifest = { ...FIELD_NOTES_V1, format_version: 2 };
    expect(compileAvatarPackManifest(badFormat)).toBeNull();

    const badPath: AvatarPackManifest = {
      ...FIELD_NOTES_V1,
      bodies: [
        {
          ...FIELD_NOTES_V1.bodies[0],
          shell: [{ kind: 'path', d: 'M0 0; javascript:alert(1)', fill: '@case' }],
        },
      ],
    };
    expect(compileAvatarPackManifest(badPath)).toBeNull();

    const nanRect: AvatarPackManifest = {
      ...FIELD_NOTES_V1,
      bodies: [
        {
          ...FIELD_NOTES_V1.bodies[0],
          shell: [
            { kind: 'rect', x: Number.NaN, y: 10, width: 20, height: 20, rx: 4, fill: '@case' },
          ],
        },
      ],
    };
    expect(compileAvatarPackManifest(nanRect)).toBeNull();

    const infCircle: AvatarPackManifest = {
      ...FIELD_NOTES_V1,
      bodies: [
        {
          ...FIELD_NOTES_V1.bodies[0],
          shell: [{ kind: 'circle', cx: 50, cy: 50, r: Number.POSITIVE_INFINITY, fill: '@case' }],
        },
      ],
    };
    expect(compileAvatarPackManifest(infCircle)).toBeNull();
  });

  it('unsubscribes agent-config-form from avatar catalog updates on disconnect', async () => {
    const form = document.createElement('scion-agent-config-form') as ScionAgentConfigForm;
    form.mode = 'create';
    document.body.appendChild(form);
    await form.updateComplete;

    const reqSpy = vi.spyOn(form, 'requestUpdate');
    registerAvatarPackManifest(FIELD_NOTES_V1);
    expect(reqSpy).toHaveBeenCalled();

    form.remove();
    reqSpy.mockClear();
    registerAvatarPackManifest(FIELD_NOTES_V2);
    expect(reqSpy).not.toHaveBeenCalled();
  });

  it('includes installed custom family packs in Appearance options and accepts valid slugs in branding state', () => {
    const opts = buildAgentAvatarOptions([
      { packId: 'pocket-bots', displayName: 'Pocket Bots' },
      { packId: 'field-notes', displayName: 'Field Notes' },
    ]);
    expect(opts.map((o) => o.value)).toEqual(['off', 'pocket-bots', 'field-notes', 'mix']);

    const state = brandingFromConfig({ agent_avatars: 'field-notes' });
    expect(state.agent_avatars).toBe('field-notes');

    const invalid = brandingFromConfig({ agent_avatars: 'INVALID PACK!' });
    expect(invalid.agent_avatars).toBe('off');
  });

  it('resolves and renders inline template-bundled portrait manifests without registering them globally', async () => {
    const portraitManifest: AvatarPackManifest = {
      format_version: 1,
      pack_id: 'inline-owl-only',
      content_version: '1.0.0',
      kind: 'portrait',
      display_name: 'Inline Owl',
      author: 'Template Author',
      license: 'Apache-2.0',
      palettes: [
        {
          id: 'slate',
          label: 'Slate',
          light: '#cbd5e1',
          enamel: '#64748b',
          shadow: '#334155',
          rim: '#0f172a',
          eyes: '#f8fafc',
        },
      ],
      bodies: [
        {
          id: 'owl',
          name: 'Owl',
          default_palette: 'slate',
          expression: 'lens',
          pale: false,
          face: { x: 26, y: 36, width: 48, height: 28, rx: 10, panel: 'visor' },
          shell: [{ kind: 'rect', x: 20, y: 24, width: 60, height: 56, rx: 20, fill: '@case' }],
        },
      ],
    };

    // Not in global registry, yet resolveRenderableAvatar resolves it inline.
    expect(getCompiledAvatarPack('inline-owl-only')).toBeNull();
    const resolved = resolveRenderableAvatar({
      family: 'inline-owl-only',
      version: '1.0.0',
      body: 'owl',
      palette: 'slate',
      manifest: portraitManifest,
    });
    expect(resolved).not.toBeNull();
    expect(resolved?.manifest).toEqual(portraitManifest);
    expect(getCompiledAvatarPack('inline-owl-only')).toBeNull();

    const el = document.createElement('scion-agent-avatar') as ScionAgentAvatar;
    el.family = resolved!.family;
    el.version = resolved!.version ?? '';
    el.body = resolved!.body;
    el.finish = resolved!.finish;
    el.manifest = resolved!.manifest ?? null;
    document.body.appendChild(el);
    await el.updateComplete;

    const svg = el.shadowRoot!.querySelector('svg')!;
    expect(svg.dataset.family).toBe('inline-owl-only');
    expect(svg.dataset.body).toBe('owl');
  });
});
