#!/usr/bin/env node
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
 * Zero-dependency visual review sheet generator for Scion portable avatar
 * packs (format_version: 1).
 *
 * Produces a self-contained HTML inspection bundle (<out-dir>/index.html)
 * containing:
 *   1. Shaded hero sheet (88 px on light & dark surfaces across all bodies and palettes)
 *   2. Compact collision review (16 px and 28 px matrix across bodies × palettes on light & dark surfaces)
 *   3. Six-state motion preview (static, idle, active, suspended, waiting, error at 36 px flat rail and 56 px shaded conversation header with per-body gestures)
 *
 * All metadata is strictly HTML-escaped and all SVG output is built solely from
 * validated declarative primitives (zero raw SVG passthrough or inline scripts).
 *
 * Usage:
 *   node scripts/render-preview.mjs <pack.json> <out-dir> [--allow-builtin] [--portrait]
 */

import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { parseAndValidateManifestBytes } from './validate-pack.mjs';

export const RAIL_STATES = ['static', 'idle', 'active', 'suspended', 'waiting', 'error'];

const MATERIALS = {
  metal: '#657e99',
  lampFlat: '#ffc65a',
  highlight: '#fffdf1',
  glassFlat: '#263a50',
  lightScreenFlat: '#e6f4f8',
  glassStops: ['#577181', '#263a50', '#121f34'],
  lightScreenStops: ['#fffdf1', '#d5edf6', '#92bbd1'],
  lampStops: ['#fff6bd', '#ffc65a', '#de702b'],
  errorBadgeBg: '#b23532',
  errorBadgeFg: '#ffffff',
};

export function escapeHtml(value) {
  return String(value ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&#39;');
}

function fmtNum(n) {
  if (!Number.isFinite(n)) return '0';
  return Number(n.toFixed(4)).toString();
}

function computePhaseOffset(seed, periodSeconds = 5.2) {
  let h = 2166136261;
  for (let i = 0; i < seed.length; i++) {
    h ^= seed.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  const frac = (h >>> 0) / 0xffffffff;
  return (-frac * periodSeconds).toFixed(2);
}

function resolvePaint(ref, palette, shaded, instanceId) {
  if (ref === 'none') return 'none';
  switch (ref) {
    case '@case':
      return shaded ? `url(#${instanceId}-case)` : palette.enamel;
    case '@trim':
      return shaded ? `url(#${instanceId}-trim)` : palette.shadow;
    case '@glass':
      return shaded ? `url(#${instanceId}-glass)` : MATERIALS.glassFlat;
    case '@light':
      return shaded ? `url(#${instanceId}-light)` : MATERIALS.lightScreenFlat;
    case '@lamp':
      return shaded ? `url(#${instanceId}-lamp)` : MATERIALS.lampFlat;
    case 'light':
      return palette.light;
    case 'enamel':
      return palette.enamel;
    case 'shadow':
      return palette.shadow;
    case 'rim':
      return palette.rim;
    case 'eyes':
      return palette.eyes;
    case 'metal':
      return MATERIALS.metal;
    case 'lamp':
      return MATERIALS.lampFlat;
    case 'highlight':
      return MATERIALS.highlight;
    default:
      return 'none';
  }
}

function renderGradientDefs(palette, instanceId) {
  const defaultLayers = [
    ['case', [palette.light, palette.enamel, palette.enamel, palette.shadow, palette.rim]],
    ['trim', [palette.enamel, palette.shadow, palette.rim]],
    ['glass', MATERIALS.glassStops],
    ['light', MATERIALS.lightScreenStops],
    ['lamp', MATERIALS.lampStops],
  ];

  const defs = defaultLayers
    .map(([key, defaultStops]) => {
      const customStops = palette.gradients?.[key];
      if (Array.isArray(customStops) && customStops.length >= 2) {
        const stopsXml = customStops
          .map((st) => {
            const op = st.opacity !== undefined ? ` stop-opacity="${fmtNum(st.opacity)}"` : '';
            return `<stop offset="${st.offset.toFixed(3)}" stop-color="${escapeHtml(st.color)}"${op}/>`;
          })
          .join('');
        return `<linearGradient id="${instanceId}-${key}" x1="0.25" y1="0" x2="0.6" y2="1">${stopsXml}</linearGradient>`;
      }
      const denom = Math.max(1, defaultStops.length - 1);
      const stopsXml = defaultStops
        .map(
          (color, idx) =>
            `<stop offset="${(idx / denom).toFixed(3)}" stop-color="${escapeHtml(color)}"/>`
        )
        .join('');
      return `<linearGradient id="${instanceId}-${key}" x1="0.25" y1="0" x2="0.6" y2="1">${stopsXml}</linearGradient>`;
    })
    .join('');

  return `<defs>${defs}</defs>`;
}

function shouldRenderPrimitive(prim, shaded, compact) {
  if (compact && prim.detail) return false;
  if (prim.hero_only && !shaded) return false;
  if (prim.flat_only && shaded) return false;
  return true;
}

function renderSinglePrimitive(prim, body, palette, shaded, compact, instanceId) {
  if (!shouldRenderPrimitive(prim, shaded, compact)) return '';
  const strokeAttr = prim.stroke
    ? ` stroke="${escapeHtml(resolvePaint(prim.stroke, palette, shaded, instanceId))}"`
    : '';
  const strokeWidthAttr =
    prim.stroke_width !== undefined ? ` stroke-width="${fmtNum(prim.stroke_width)}"` : '';
  const opacityAttr = prim.opacity !== undefined ? ` opacity="${fmtNum(prim.opacity)}"` : '';

  switch (prim.kind) {
    case 'path':
      return `<path d="${escapeHtml(prim.d)}" fill="${escapeHtml(resolvePaint(prim.fill, palette, shaded, instanceId))}"${strokeAttr}${strokeWidthAttr}${opacityAttr}/>`;
    case 'rect':
      return `<rect x="${fmtNum(prim.x)}" y="${fmtNum(prim.y)}" width="${fmtNum(prim.width)}" height="${fmtNum(prim.height)}" rx="${fmtNum(prim.rx)}" fill="${escapeHtml(resolvePaint(prim.fill, palette, shaded, instanceId))}"${strokeAttr}${strokeWidthAttr}${opacityAttr}/>`;
    case 'circle':
      return `<circle cx="${fmtNum(prim.cx)}" cy="${fmtNum(prim.cy)}" r="${fmtNum(prim.r)}" fill="${escapeHtml(resolvePaint(prim.fill, palette, shaded, instanceId))}"${strokeAttr}${strokeWidthAttr}${opacityAttr}/>`;
    case 'line-path':
      return `<path d="${escapeHtml(prim.d)}" fill="none" stroke="${escapeHtml(resolvePaint(prim.stroke, palette, shaded, instanceId))}" stroke-width="${fmtNum(prim.stroke_width)}" stroke-linecap="round" stroke-linejoin="round"${opacityAttr}/>`;
    case 'mirror': {
      const inner = renderPrimitiveList(
        prim.primitives || [],
        body,
        palette,
        shaded,
        compact,
        instanceId
      );
      if (!inner) return '';
      const gesture = body.gesture;
      const wrapHalf = (content) => {
        if (gesture && prim.mirror_part && prim.mirror_part === gesture.part) {
          return `<g class="gesture-part gesture-${escapeHtml(gesture.preset)}" data-part="${escapeHtml(prim.mirror_part)}" style="transform-origin:${escapeHtml(gesture.origin)}">${content}</g>`;
        }
        return content;
      };
      return `${wrapHalf(inner)}<g transform="translate(100 0) scale(-1 1)">${wrapHalf(inner)}</g>`;
    }
    default:
      return '';
  }
}

function renderPrimitiveList(primitives, body, palette, shaded, compact, instanceId) {
  if (!Array.isArray(primitives) || primitives.length === 0) return '';
  const gesture = body.gesture;
  const parts = [];
  let i = 0;
  while (i < primitives.length) {
    const prim = primitives[i];
    if (gesture && prim.part && prim.part === gesture.part) {
      const group = [prim];
      let j = i + 1;
      while (j < primitives.length && primitives[j].part === prim.part) {
        group.push(primitives[j]);
        j++;
      }
      const rendered = group
        .map((item) => renderSinglePrimitive(item, body, palette, shaded, compact, instanceId))
        .filter(Boolean)
        .join('');
      if (rendered) {
        parts.push(
          `<g class="gesture-part gesture-${escapeHtml(gesture.preset)}" data-part="${escapeHtml(prim.part)}" style="transform-origin:${escapeHtml(gesture.origin)}">${rendered}</g>`
        );
      }
      i = j;
    } else {
      const rendered = renderSinglePrimitive(prim, body, palette, shaded, compact, instanceId);
      if (rendered) parts.push(rendered);
      i++;
    }
  }
  return parts.join('');
}

function renderFaceScreen(body, palette, shaded, compact, instanceId) {
  if (body.face.panel === 'none') return '';
  const { x, y, width, height, rx } = body.face;
  const lensPaint = body.pale ? '@light' : '@glass';

  const bezel = shaded
    ? `<rect x="${fmtNum(x - 1.6)}" y="${fmtNum(y - 1)}" width="${fmtNum(width + 3.2)}" height="${fmtNum(height + 3.1)}" rx="${fmtNum(rx + 1.5)}" fill="${escapeHtml(palette.light)}" opacity="0.65"/>` +
      `<rect x="${fmtNum(x - 1.4)}" y="${fmtNum(y - 1.8)}" width="${fmtNum(width + 2.8)}" height="${fmtNum(height + 2.8)}" rx="${fmtNum(rx + 1.4)}" fill="${escapeHtml(palette.rim)}"/>`
    : '';

  const flatPaleStroke =
    !shaded && body.pale ? ` stroke="${escapeHtml(palette.shadow)}" stroke-width="1"` : '';

  const gloss =
    shaded && !compact
      ? `<path d="M${fmtNum(x + 4)} ${fmtNum(y + height * 0.48)}Q${fmtNum(x + 3)} ${fmtNum(y + 3)} ${fmtNum(x + rx + 2)} ${fmtNum(y + 3)}H${fmtNum(x + width * 0.72)}L${fmtNum(x + 6)} ${fmtNum(y + height * 0.62)}Z" fill="${MATERIALS.highlight}" opacity="0.12"/>` +
        `<path d="M${fmtNum(x + 7)} ${fmtNum(y + 7)}q2 -3 8 -3" fill="none" stroke="${MATERIALS.highlight}" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" opacity="0.66"/>`
      : '';

  return (
    `<g class="layer-face" data-layer="face">${bezel}` +
    `<rect x="${fmtNum(x)}" y="${fmtNum(y)}" width="${fmtNum(width)}" height="${fmtNum(height)}" rx="${fmtNum(rx)}" fill="${escapeHtml(resolvePaint(lensPaint, palette, shaded, instanceId))}"${flatPaleStroke}/>` +
    `${gloss}</g>`
  );
}

function renderEyesAndMouth(body, palette, shaded, compact, state, instanceId) {
  const { y, width, height, pigment } = body.face;
  const pupil = pigment
    ? resolvePaint(pigment, palette, false, instanceId)
    : body.pale
      ? palette.rim
      : palette.eyes;
  const ey = y + height * 0.45;
  const mouthY = y + height * 0.73;
  const isAlert = state === 'active';
  const isSleeping = state === 'suspended';
  const isError = state === 'error';

  const renderEye = (side) => {
    const ex = 50 + side * width * 0.222;
    if (isSleeping) {
      return `<g class="eye"><path d="M${fmtNum(ex - 5)} ${fmtNum(ey)}q5 4.5 10 0" fill="none" stroke="${escapeHtml(pupil)}" stroke-width="3.6" stroke-linecap="round" stroke-linejoin="round"/></g>`;
    }
    const alertScale = isAlert ? 1.12 : 1;
    switch (body.expression) {
      case 'square': {
        const h = 9.2 * alertScale;
        return `<g class="eye"><rect x="${fmtNum(ex - 4)}" y="${fmtNum(ey - h / 2)}" width="8" height="${fmtNum(h)}" rx="2" fill="${escapeHtml(pupil)}"/></g>`;
      }
      case 'smile':
        return `<g class="eye"><path d="M${fmtNum(ex - 4)} ${fmtNum(ey + 1)}q4 ${isAlert ? -8 : -7} 8 0" fill="none" stroke="${escapeHtml(pupil)}" stroke-width="3.4" stroke-linecap="round" stroke-linejoin="round"/></g>`;
      case 'lens': {
        const glint = !compact
          ? `<circle cx="${fmtNum(ex - 1)}" cy="${fmtNum(ey - 1)}" r="1.7" fill="${MATERIALS.highlight}"/>`
          : '';
        return `<g class="eye"><circle cx="${fmtNum(ex)}" cy="${fmtNum(ey)}" r="${isAlert ? '7.1' : '6.7'}" fill="${escapeHtml(pupil)}"/><circle cx="${fmtNum(ex)}" cy="${fmtNum(ey)}" r="3.9" fill="${escapeHtml(palette.rim)}"/>${glint}</g>`;
      }
      case 'round':
      default: {
        const h = 10 * alertScale;
        const glint =
          shaded && !compact
            ? `<circle cx="${fmtNum(ex - 1.1)}" cy="${fmtNum(ey - 2.3)}" r="1.25" fill="${MATERIALS.highlight}" opacity="0.8"/>`
            : '';
        return `<g class="eye"><rect x="${fmtNum(ex - 3.6)}" y="${fmtNum(ey - h / 2)}" width="7.2" height="${fmtNum(h)}" rx="3.6" fill="${escapeHtml(pupil)}"/>${glint}</g>`;
      }
    }
  };

  const mouth = isError
    ? `<path d="M45 ${fmtNum(mouthY)}h10" fill="none" stroke="${escapeHtml(pupil)}" stroke-width="3.1" stroke-linecap="round" stroke-linejoin="round"/>`
    : `<path d="M45 ${fmtNum(mouthY)}q5 4.5 10 0" fill="none" stroke="${escapeHtml(pupil)}" stroke-width="2.6" stroke-linecap="round" stroke-linejoin="round"/>`;

  return `<g class="layer-eyes" data-layer="eyes">${renderEye(-1)}${renderEye(1)}${mouth}</g>`;
}

function renderErrorMark(size, state) {
  if (state !== 'error') return '';
  const scale = size <= 18 ? 1.4 : size <= 32 ? 1.2 : 1;
  const tx = 100 - 15 * scale;
  const ty = 15 * scale;
  return (
    `<g class="error-mark" data-layer="status-error" transform="translate(${tx.toFixed(1)} ${ty.toFixed(1)}) scale(${scale})">` +
    `<circle cx="0" cy="0" r="13" fill="${MATERIALS.errorBadgeBg}"/>` +
    `<path d="M0 -7V1" fill="none" stroke="${MATERIALS.errorBadgeFg}" stroke-width="4" stroke-linecap="round" stroke-linejoin="round"/>` +
    `<circle cx="0" cy="7" r="2.1" fill="${MATERIALS.errorBadgeFg}"/>` +
    `</g>`
  );
}

export function renderAvatarSvg({
  packId,
  body,
  palette,
  size,
  shaded,
  state = 'static',
  animated = false,
  railViewBox = false,
  instanceId,
}) {
  const compact = size <= 20;
  const motionEnabled = animated && state !== 'static';
  const viewBox = railViewBox ? '-8 -8 116 116' : '0 0 100 100';
  const phaseSeconds = computePhaseOffset(`${packId}:${body.id}:${palette.id}:${state}`, 5.2);
  const classes = [
    'avatar',
    `state-${state}`,
    `variant-${shaded ? 'shaded' : 'flat'}`,
    compact ? 'compact' : '',
    motionEnabled ? 'motion-enabled' : 'motion-static',
  ]
    .filter(Boolean)
    .join(' ');

  const defs = shaded ? renderGradientDefs(palette, instanceId) : '';
  const backAcc = renderPrimitiveList(
    body.back_accessories,
    body,
    palette,
    shaded,
    compact,
    instanceId
  );
  const shell = renderPrimitiveList(body.shell, body, palette, shaded, compact, instanceId);
  const face = renderFaceScreen(body, palette, shaded, compact, instanceId);
  const eyes = renderEyesAndMouth(body, palette, shaded, compact, state, instanceId);
  const frontAcc = renderPrimitiveList(
    body.front_accessories,
    body,
    palette,
    shaded,
    compact,
    instanceId
  );
  const hero =
    shaded && Array.isArray(body.hero_layers) && body.hero_layers.length > 0
      ? `<g class="layer-hero" data-layer="hero">${renderPrimitiveList(body.hero_layers, body, palette, shaded, compact, instanceId)}</g>`
      : '';
  const errMark = renderErrorMark(size, state);

  return (
    `<svg class="${classes}" style="--avatar-phase:${phaseSeconds}s" width="${size}" height="${size}" viewBox="${viewBox}" ` +
    `data-family="${escapeHtml(packId)}" data-body="${escapeHtml(body.id)}" data-finish="${escapeHtml(palette.id)}" ` +
    `data-variant="${shaded ? 'shaded' : 'flat'}" data-state="${escapeHtml(state)}" ` +
    `data-gesture="${escapeHtml(body.gesture?.preset ?? 'none')}" aria-hidden="true">` +
    `${defs}<g class="slide"><g class="character">` +
    `<g class="layer-back-accessories" data-layer="accessories-back">${backAcc}</g>` +
    `<g class="layer-shell" data-layer="shell">${shell}</g>` +
    `${face}${eyes}` +
    `<g class="layer-front-accessories" data-layer="accessories-front">${frontAcc}</g>` +
    `${hero}</g></g>${errMark}</svg>`
  );
}

const AVATAR_MOTION_CSS = `
.avatar { display: block; flex: none; overflow: hidden; background: transparent; }
.avatar .slide, .avatar .character, .avatar .eye { transform-box: fill-box; transform-origin: center; }

.avatar.motion-enabled.state-idle .character { animation: avatar-breathe 5.2s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-idle .eye { animation: avatar-blink 5.2s linear var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .slide { animation: avatar-shift 2.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .character { animation: avatar-bounce 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .eye { animation: avatar-glance 2.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-suspended .character { transform-origin: center bottom; animation: avatar-rest 4s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-waiting .character { animation: avatar-tilt 3.2s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-error .character { animation: avatar-nudge 3.6s ease-in-out var(--avatar-phase, 0s) infinite; }

.avatar.motion-enabled.state-active .gesture-antenna-flex { animation: gesture-antenna-flex 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-cap-bob { animation: gesture-cap-bob 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-feeler-wiggle { animation: gesture-feeler-wiggle 1s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-ear-pop { animation: gesture-ear-pop 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-antenna-whip { animation: gesture-antenna-whip 1s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-bell-swing { animation: gesture-bell-swing 1s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-fins-fan { animation: gesture-fins-fan 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-dish-ping { animation: gesture-dish-ping 1s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-thruster-flare { animation: gesture-thruster-flare 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-crest-pulse { animation: gesture-crest-pulse 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-ear-tilt { animation: gesture-ear-tilt 1s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-handle-rock { animation: gesture-handle-rock 1s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-beacon-glow { animation: gesture-beacon-glow 1s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-ear-perk { animation: gesture-ear-perk 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-brim-nod { animation: gesture-brim-nod 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-rotor-spin { animation: gesture-rotor-spin 1s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-tail-flutter { animation: gesture-tail-flutter 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-boom-bounce { animation: gesture-boom-bounce 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-periscope-bob { animation: gesture-periscope-bob 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }
.avatar.motion-enabled.state-active .gesture-claw-snip { animation: gesture-claw-snip 0.5s ease-in-out var(--avatar-phase, 0s) infinite; }

#pause-motion:checked ~ main .avatar * { animation-play-state: paused !important; }

@keyframes avatar-breathe { 0%, 100% { transform: translateY(0); } 45% { transform: translateY(-2px) scale(1.025); } }
@keyframes avatar-blink { 0%, 9%, 13%, 100% { transform: scaleY(1); } 11% { transform: scaleY(0.12); } }
@keyframes avatar-shift { 0%, 100% { transform: translateX(-8px); } 50% { transform: translateX(8px); } }
@keyframes avatar-bounce { 0%, 100% { transform: translateY(1px); } 50% { transform: translateY(-3px); } }
@keyframes avatar-glance { 0%, 100% { transform: translate(-3px, -1px); } 50% { transform: translate(3px, -1px); } }
@keyframes avatar-rest { 0%, 100% { transform: scaleY(0.94); } 50% { transform: scaleY(1); } }
@keyframes avatar-tilt { 0%, 12%, 100% { transform: rotate(-9deg); } 45%, 62% { transform: rotate(9deg); } }
@keyframes avatar-nudge { 0%, 16%, 100% { transform: none; } 4%, 12% { transform: translateX(-4px); } 8% { transform: translateX(4px); } }

@keyframes gesture-antenna-flex { 0%, 100% { transform: rotate(-8deg) scaleY(0.94); } 50% { transform: rotate(8deg) scaleY(1.04); } }
@keyframes gesture-cap-bob { 0%, 100% { transform: translateY(0); } 50% { transform: translateY(-2.4px); } }
@keyframes gesture-feeler-wiggle { 0%, 100% { transform: rotate(-7deg); } 50% { transform: rotate(7deg); } }
@keyframes gesture-ear-pop { 0%, 100% { transform: translateX(0); } 50% { transform: translateX(-2px); } }
@keyframes gesture-antenna-whip { 0%, 100% { transform: rotate(-9deg); } 50% { transform: rotate(7deg); } }
@keyframes gesture-bell-swing { 0%, 100% { transform: rotate(-10deg); } 50% { transform: rotate(10deg); } }
@keyframes gesture-fins-fan { 0%, 100% { transform: rotate(4deg); } 50% { transform: rotate(-9deg); } }
@keyframes gesture-dish-ping { 0%, 100% { transform: rotate(-8deg); } 50% { transform: rotate(8deg); } }
@keyframes gesture-thruster-flare { 0%, 100% { transform: rotate(3deg); } 50% { transform: rotate(-7deg); } }
@keyframes gesture-crest-pulse { 0%, 100% { transform: translateY(0) scale(1); } 50% { transform: translateY(-1.5px) scale(1.03); } }
@keyframes gesture-ear-tilt { 0%, 100% { transform: rotate(-6deg); } 50% { transform: rotate(6deg); } }
@keyframes gesture-handle-rock { 0%, 100% { transform: rotate(-5deg); } 50% { transform: rotate(5deg); } }
@keyframes gesture-beacon-glow { 0%, 100% { transform: scale(0.95); opacity: 0.9; } 50% { transform: scale(1.12); opacity: 1; } }
@keyframes gesture-ear-perk { 0%, 100% { transform: translateY(0) rotate(0deg); } 50% { transform: translateY(-1.8px) rotate(-4deg); } }
@keyframes gesture-brim-nod { 0%, 100% { transform: translateY(0); } 50% { transform: translateY(1.6px); } }
@keyframes gesture-rotor-spin { 0% { transform: scaleX(1); } 18% { transform: scaleX(0.18); } 36% { transform: scaleX(1); } 54% { transform: scaleX(0.24); } 74% { transform: scaleX(0.94); } 100% { transform: scaleX(1); } }
@keyframes gesture-tail-flutter { 0%, 100% { transform: rotate(3deg); } 50% { transform: rotate(-7deg); } }
@keyframes gesture-boom-bounce { 0%, 100% { transform: rotate(0deg); } 50% { transform: rotate(-6deg); } }
@keyframes gesture-periscope-bob { 0%, 100% { transform: translateY(0); } 50% { transform: translateY(-2.2px); } }
@keyframes gesture-claw-snip { 0%, 100% { transform: rotate(4deg); } 50% { transform: rotate(-9deg); } }

@media (prefers-reduced-motion: reduce) {
  .avatar * { animation: none !important; }
}
`;

export function buildPreviewHtml(manifest) {
  let seq = 0;
  const nextId = () => `av-${++seq}`;
  const paletteById = new Map(manifest.palettes.map((p) => [p.id, p]));
  const kind = manifest.kind || 'family';

  // 1. Shaded Hero Sheet (88 px on light & dark surfaces across all bodies and palettes)
  const heroSurfaceSections = ['light', 'dark']
    .map((surface) => {
      const cards = manifest.bodies
        .map((body) => {
          const paletteTiles = manifest.palettes
            .map((palette) => {
              const svgStr = renderAvatarSvg({
                packId: manifest.pack_id,
                body,
                palette,
                size: 88,
                shaded: true,
                state: 'static',
                animated: false,
                railViewBox: false,
                instanceId: nextId(),
              });
              const isDef = palette.id === body.default_palette ? ' is-default' : '';
              return `<div class="hero-tile${isDef}" title="${escapeHtml(body.name)} — ${escapeHtml(palette.label)}">${svgStr}<span class="tile-label">${escapeHtml(palette.label)}</span></div>`;
            })
            .join('');
          const gestureBadge = body.gesture
            ? `gesture: ${escapeHtml(body.gesture.preset)} (${escapeHtml(body.gesture.part)})`
            : 'gesture: shared cadence';
          return (
            `<article class="hero-card" data-body="${escapeHtml(body.id)}">` +
            `<header class="hero-card-head"><strong>${escapeHtml(body.name)}</strong><code>${escapeHtml(body.id)}</code><span class="meta-pill">${gestureBadge}</span></header>` +
            (body.description ? `<p class="body-desc">${escapeHtml(body.description)}</p>` : '') +
            `<div class="hero-palette-row">${paletteTiles}</div>` +
            `</article>`
          );
        })
        .join('');
      return (
        `<div class="surface-block surface-${surface}" data-section="hero" data-surface="${surface}">` +
        `<h3>${surface === 'light' ? 'Light Surface' : 'Dark Surface'} · 88 px Shaded</h3>` +
        `<div class="hero-grid">${cards}</div>` +
        `</div>`
      );
    })
    .join('');

  // 2. Compact Collision Review (16 px and 28 px matrix across bodies × palettes on light & dark surfaces)
  const collisionSections = [16, 28]
    .map((size) => {
      const surfaceTables = ['light', 'dark']
        .map((surface) => {
          const headerCells = manifest.palettes
            .map((p) => `<th>${escapeHtml(p.label)}<br/><code>${escapeHtml(p.id)}</code></th>`)
            .join('');
          const rows = manifest.bodies
            .map((body) => {
              const cells = manifest.palettes
                .map((palette) => {
                  const svgStr = renderAvatarSvg({
                    packId: manifest.pack_id,
                    body,
                    palette,
                    size,
                    shaded: false,
                    state: 'static',
                    animated: false,
                    railViewBox: false,
                    instanceId: nextId(),
                  });
                  return `<td><div class="matrix-cell">${svgStr}</div></td>`;
                })
                .join('');
              return `<tr><th scope="row">${escapeHtml(body.name)} <code>${escapeHtml(body.id)}</code></th>${cells}</tr>`;
            })
            .join('');
          return (
            `<div class="surface-block surface-${surface}" data-section="collision" data-size="${size}" data-surface="${surface}">` +
            `<h3>${size} px Flat · ${surface === 'light' ? 'Light Surface' : 'Dark Surface'}</h3>` +
            `<div class="table-wrap"><table class="matrix-table"><thead><tr><th>Body</th>${headerCells}</tr></thead><tbody>${rows}</tbody></table></div>` +
            `</div>`
          );
        })
        .join('');
      return `<div class="size-group" data-collision-size="${size}">${surfaceTables}</div>`;
    })
    .join('');

  // 3. Six-State Motion Preview (36 px flat rail + 56 px shaded conversation header with -8 -8 116 116 viewBox)
  const motionHeaderCells = RAIL_STATES.map((st) => `<th>${escapeHtml(st)}</th>`).join('');
  const motionSpecs = [
    { label: '36 px Flat Rail Motion', size: 36, shaded: false },
    { label: '56 px Shaded Conversation Motion', size: 56, shaded: true },
  ];
  const motionSections = motionSpecs
    .map(({ label, size, shaded }) => {
      const variant = shaded ? 'shaded' : 'flat';
      const surfaceBlocks = ['light', 'dark']
        .map((surface) => {
          const rows = manifest.bodies
            .map((body) => {
              const palette = paletteById.get(body.default_palette) || manifest.palettes[0];
              const cells = RAIL_STATES.map((state) => {
                const svgStr = renderAvatarSvg({
                  packId: manifest.pack_id,
                  body,
                  palette,
                  size,
                  shaded,
                  state,
                  animated: state !== 'static',
                  railViewBox: true,
                  instanceId: nextId(),
                });
                return `<td><div class="motion-cell">${svgStr}</div></td>`;
              }).join('');
              const gestureInfo = body.gesture
                ? `<code>${escapeHtml(body.gesture.preset)}</code> on <code>${escapeHtml(body.gesture.part)}</code>`
                : '<em>shared baseline</em>';
              return (
                `<tr>` +
                `<th scope="row">${escapeHtml(body.name)} <code>${escapeHtml(body.id)}</code><div class="gesture-sub">${gestureInfo}</div></th>` +
                `${cells}` +
                `</tr>`
              );
            })
            .join('');
          return (
            `<div class="surface-block surface-${surface}" data-section="motion" data-surface="${surface}" data-variant="${variant}" data-size="${size}">` +
            `<h3>${label} · ${surface === 'light' ? 'Light Surface' : 'Dark Surface'}</h3>` +
            `<div class="table-wrap"><table class="matrix-table motion-table"><thead><tr><th>Body &amp; Gesture</th>${motionHeaderCells}</tr></thead><tbody>${rows}</tbody></table></div>` +
            `</div>`
          );
        })
        .join('');
      return `<div class="motion-group" data-motion-variant="${variant}" data-motion-size="${size}">${surfaceBlocks}</div>`;
    })
    .join('');

  const paletteSwatches = manifest.palettes
    .map(
      (p) =>
        `<span class="swatch-pill">` +
        `<span class="swatch-dot" style="background:${escapeHtml(p.enamel)};border-color:${escapeHtml(p.rim)}"></span>` +
        `${escapeHtml(p.label)} (<code>${escapeHtml(p.id)}</code>)` +
        `</span>`
    )
    .join('');

  return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8"/>
<meta name="viewport" content="width=device-width, initial-scale=1"/>
<title>${escapeHtml(manifest.display_name)} (${escapeHtml(manifest.pack_id)}@${escapeHtml(manifest.content_version)}) — Avatar Pack Review</title>
<style>
  :root {
    --page-bg: #f4f6f9;
    --page-fg: #182230;
    --muted: #556275;
    --border: #d7dee8;
    --light-surface: #ffffff;
    --light-card: #f8fafc;
    --light-fg: #182230;
    --dark-surface: #111827;
    --dark-card: #1f2937;
    --dark-fg: #f3f4f6;
  }
  * { box-sizing: border-box; }
  body { margin: 0; font-family: ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; background: var(--page-bg); color: var(--page-fg); line-height: 1.45; }
  header.page-header { padding: 24px 32px; background: #ffffff; border-bottom: 1px solid var(--border); }
  header.page-header h1 { margin: 0 0 8px; font-size: 1.5rem; }
  .meta-line { display: flex; flex-wrap: wrap; gap: 12px; font-size: 0.9rem; color: var(--muted); margin: 6px 0; }
  .meta-line code { background: #eef2f6; padding: 1px 6px; border-radius: 4px; color: #182230; }
  .swatch-row { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 10px; }
  .swatch-pill { display: inline-flex; align-items: center; gap: 6px; font-size: 0.85rem; padding: 3px 9px; background: #f1f5f9; border: 1px solid var(--border); border-radius: 999px; }
  .swatch-dot { width: 12px; height: 12px; border-radius: 50%; border: 2px solid; display: inline-block; }
  nav.sheet-nav { display: flex; flex-wrap: wrap; align-items: center; gap: 16px; padding: 12px 32px; background: #eef2f6; border-bottom: 1px solid var(--border); position: sticky; top: 0; z-index: 10; }
  nav.sheet-nav a { color: #1d4ed8; text-decoration: none; font-weight: 600; font-size: 0.9rem; }
  nav.sheet-nav a:hover { text-decoration: underline; }
  .pause-label { margin-left: auto; font-size: 0.88rem; display: inline-flex; align-items: center; gap: 6px; cursor: pointer; }
  main { padding: 24px 32px 64px; max-width: 1440px; margin: 0 auto; }
  section.review-section { margin-bottom: 48px; }
  section.review-section > h2 { margin: 0 0 6px; font-size: 1.25rem; }
  section.review-section > p.section-note { margin: 0 0 16px; color: var(--muted); font-size: 0.92rem; }
  .surface-block { padding: 20px; border-radius: 12px; margin-bottom: 20px; border: 1px solid var(--border); }
  .surface-block h3 { margin: 0 0 14px; font-size: 1rem; }
  .surface-light { background: var(--light-surface); color: var(--light-fg); }
  .surface-dark { background: var(--dark-surface); color: var(--dark-fg); border-color: #374151; }
  .surface-dark code { background: #374151; color: #e5e7eb; padding: 1px 5px; border-radius: 4px; }
  .surface-light code { background: #eef2f6; color: #182230; padding: 1px 5px; border-radius: 4px; }
  .hero-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(460px, 1fr)); gap: 14px; }
  .hero-card { padding: 14px; border-radius: 10px; border: 1px solid var(--border); background: var(--light-card); }
  .surface-dark .hero-card { background: var(--dark-card); border-color: #374151; }
  .hero-card-head { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; margin-bottom: 6px; font-size: 0.92rem; }
  .meta-pill { margin-left: auto; font-size: 0.78rem; opacity: 0.8; }
  .body-desc { margin: 0 0 10px; font-size: 0.82rem; opacity: 0.78; }
  .hero-palette-row { display: flex; flex-wrap: wrap; gap: 10px; align-items: flex-end; }
  .hero-tile { display: flex; flex-direction: column; align-items: center; gap: 4px; padding: 6px; border-radius: 8px; }
  .hero-tile.is-default { outline: 1px dashed #60a5fa; }
  .tile-label { font-size: 0.75rem; opacity: 0.82; }
  .table-wrap { overflow-x: auto; }
  .matrix-table { border-collapse: collapse; width: 100%; font-size: 0.85rem; }
  .matrix-table th, .matrix-table td { padding: 8px 10px; border-bottom: 1px solid rgba(148, 163, 184, 0.25); text-align: center; vertical-align: middle; }
  .matrix-table tbody th { text-align: left; white-space: nowrap; }
  .matrix-cell, .motion-cell { display: inline-flex; align-items: center; justify-content: center; }
  .gesture-sub { font-size: 0.76rem; font-weight: 400; opacity: 0.78; margin-top: 2px; }
  ${AVATAR_MOTION_CSS}
</style>
</head>
<body>
<input type="checkbox" id="pause-motion" style="position:absolute;opacity:0;pointer-events:none"/>
<header class="page-header">
  <h1>${escapeHtml(manifest.display_name)}</h1>
  <div class="meta-line">
    <span>Pack: <code>${escapeHtml(manifest.pack_id)}@${escapeHtml(manifest.content_version)}</code></span>
    <span>Kind: <code>${escapeHtml(kind)}</code></span>
    <span>Format: <code>v${escapeHtml(manifest.format_version)}</code></span>
    <span>Author: ${escapeHtml(manifest.author)}</span>
    <span>License: ${escapeHtml(manifest.license)}</span>
    <span>Combinations: <strong>${manifest.bodies.length} bodies × ${manifest.palettes.length} palettes = ${manifest.bodies.length * manifest.palettes.length}</strong></span>
  </div>
  ${manifest.description ? `<p class="body-desc">${escapeHtml(manifest.description)}</p>` : ''}
  ${manifest.credits ? `<p class="body-desc"><strong>Credits:</strong> ${escapeHtml(manifest.credits)}</p>` : ''}
  <div class="swatch-row">${paletteSwatches}</div>
</header>
<nav class="sheet-nav">
  <a href="#hero-sheet">1. Shaded Hero Sheet (88 px)</a>
  <a href="#collision-review">2. Compact Collision Review (16 px &amp; 28 px)</a>
  <a href="#motion-preview">3. Six-State Motion Preview (36 px Rail &amp; 56 px Shaded)</a>
  <label class="pause-label" for="pause-motion">Pause / resume motion</label>
</nav>
<main>
  <section id="hero-sheet" class="review-section">
    <h2>1. Shaded Hero Sheet (88 px)</h2>
    <p class="section-note">Inspect shading, gradient contrast, face readability, and silhouette balance across all bodies and finishes on both light and dark surfaces. Dashed outline marks each body's default palette.</p>
    ${heroSurfaceSections}
  </section>
  <section id="collision-review" class="review-section">
    <h2>2. Compact Collision Review (16 px &amp; 28 px)</h2>
    <p class="section-note">Scan rows and columns at 16 px (detail primitives omitted) and 28 px (flat compact) on light and dark surfaces to catch look-alike body/palette pairs.</p>
    ${collisionSections}
  </section>
  <section id="motion-preview" class="review-section">
    <h2>3. Six-State Motion Preview (36 px Flat Rail &amp; 56 px Shaded Conversation Header)</h2>
    <p class="section-note">Verify all six states (static, idle, active, suspended, waiting, error) and per-body active gestures stay within the padded motion bounds (-8 -8 116 116 viewBox) for both the 36 px flat rail and 56 px shaded conversation headers, including hero_layers / hero_only alignment.</p>
    ${motionSections}
  </section>
</main>
</body>
</html>
`;
}

export function generatePreviewBundle(packPath, outDir, opts = {}) {
  const raw = fs.readFileSync(packPath);
  const res = parseAndValidateManifestBytes(raw, opts);
  if (!res.valid || !res.manifest) {
    const details = res.issues.map((i) => `${i.path} [${i.code}]: ${i.message}`).join('\n  - ');
    throw new Error(`Refusing to render invalid avatar pack:\n  - ${details}`);
  }
  fs.mkdirSync(outDir, { recursive: true });
  const html = buildPreviewHtml(res.manifest);
  const outPath = path.join(outDir, 'index.html');
  fs.writeFileSync(outPath, html, 'utf8');
  return { outPath, manifest: res.manifest, bytes: Buffer.byteLength(html, 'utf8') };
}

function parseCliArgs(argv) {
  const positional = [];
  let allowBuiltin = false;
  let requireKindPortrait = false;

  for (const arg of argv) {
    if (arg === '--allow-builtin') {
      allowBuiltin = true;
    } else if (arg === '--portrait') {
      requireKindPortrait = true;
    } else if (arg === '-h' || arg === '--help') {
      return { help: true };
    } else if (arg.startsWith('-')) {
      return { error: `Unknown flag: ${arg}` };
    } else {
      positional.push(arg);
    }
  }
  if (positional.length !== 2) {
    return { error: 'Expected <pack.json> and <out-dir>' };
  }
  return { packPath: positional[0], outDir: positional[1], allowBuiltin, requireKindPortrait };
}

function runCli() {
  const args = parseCliArgs(process.argv.slice(2));
  if (args.help) {
    console.log(
      'Usage: node scripts/render-preview.mjs <pack.json> <out-dir> [--allow-builtin] [--portrait]'
    );
    process.exit(0);
  }
  if (args.error) {
    console.error(`Error: ${args.error}`);
    console.error(
      'Usage: node scripts/render-preview.mjs <pack.json> <out-dir> [--allow-builtin] [--portrait]'
    );
    process.exit(2);
  }

  try {
    const result = generatePreviewBundle(args.packPath, args.outDir, {
      allowBuiltin: args.allowBuiltin,
      requireKindPortrait: args.requireKindPortrait,
    });
    console.log(
      `Generated preview bundle for ${result.manifest.pack_id}@${result.manifest.content_version}: ${result.outPath} (${result.bytes} bytes)`
    );
    process.exit(0);
  } catch (err) {
    console.error(err.message);
    process.exit(1);
  }
}

const isMain = process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href;
if (isMain) {
  runCli();
}
