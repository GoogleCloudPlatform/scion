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
 * Zero-dependency CLI validator for Scion portable avatar pack manifests
 * (format_version: 1). Mirrors pkg/hub/avatars/manifest.go and
 * web/src/components/shared/avatars/manifest.ts validation rules.
 *
 * Usage:
 *   node extra-skills/avatar-family/scripts/validate-pack.mjs <pack.json> [--portrait] [--allow-builtin] [--json]
 */

import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

export const AVATAR_PACK_FORMAT_VERSION = 1;
export const MAX_MANIFEST_BYTES = 512 * 1024; // 512 KiB
export const MAX_BODIES_PER_PACK = 64;
export const MAX_PALETTES_PER_PACK = 32;
export const MAX_PRIMITIVES_PER_BODY = 256;
export const MAX_MIRROR_DEPTH = 3;
export const MAX_PATH_DATA_LEN = 4096;
export const MIN_GRADIENT_STOPS = 2;
export const MAX_GRADIENT_STOPS = 8;

const MAX_DISPLAY_NAME_RUNES = 80;
const MAX_META_RUNES = 120;
const MAX_DESCRIPTION_RUNES = 512;

export const PACK_SLUG_RE = /^[a-z0-9][a-z0-9-]{0,63}$/;
export const CONTENT_VERSION_RE = /^[0-9]+(\.[0-9]+){0,2}(-[a-z0-9][a-z0-9.-]{0,31})?$/;
export const HEX_COLOR_RE = /^#[0-9a-fA-F]{6}$/;
export const SVG_PATH_DATA_RE = /^[MmLlHhVvCcSsQqTtAaZz0-9., \t\n\r+-]+$/;
export const GESTURE_ORIGIN_RE = /^(-?[0-9]+(?:\.[0-9]+)?)px (-?[0-9]+(?:\.[0-9]+)?)px$/;
const EVENT_HANDLER_RE = /\bon[a-z]{2,32}\s*=/i;
const EVENT_TOKEN_RE =
  /\bon(load|error|click|dblclick|mousedown|mouseup|mouseover|mouseout|mouseenter|mouseleave|mousemove|focus|blur|keydown|keyup|keypress|submit|change|input|animationstart|animationend|transitionend|begin|end|repeat)\b/i;

export const UNSAFE_SUBSTRINGS = [
  '<script',
  '</script',
  '<foreignobject',
  '<iframe',
  '<object',
  '<embed',
  '<svg',
  '<style',
  '<link',
  '<use',
  '<!entity',
  '<!doctype',
  'javascript:',
  'vbscript:',
  'data:',
  'http://',
  'https://',
  'file://',
  'ftp://',
  'url(',
  'expression(',
  '@import',
  'xlink:href',
  'href=',
];

export const RESERVED_IMPORT_PACK_IDS = new Set([
  'off',
  'mix',
  'auto',
  'default',
  'none',
  'pocket-bots',
]);

export const ALLOWED_EXPRESSIONS = new Set(['round', 'square', 'smile', 'lens']);

export const ALLOWED_PAINT_REFS = new Set([
  '@case',
  '@trim',
  '@glass',
  '@light',
  '@lamp',
  'light',
  'enamel',
  'shadow',
  'rim',
  'eyes',
  'metal',
  'lamp',
  'highlight',
]);

export const ALLOWED_GRADIENT_ROLES = new Set(['case', 'trim', 'glass', 'light', 'lamp']);

export const ALLOWED_GESTURE_PRESETS = new Set([
  'antenna-flex',
  'cap-bob',
  'feeler-wiggle',
  'ear-pop',
  'antenna-whip',
  'bell-swing',
  'fins-fan',
  'dish-ping',
  'thruster-flare',
  'crest-pulse',
  'ear-tilt',
  'handle-rock',
  'beacon-glow',
  'ear-perk',
  'brim-nod',
  'rotor-spin',
  'tail-flutter',
  'boom-bounce',
  'periscope-bob',
  'claw-snip',
]);

const MANIFEST_KEYS = new Set([
  'format_version',
  'pack_id',
  'content_version',
  'kind',
  'display_name',
  'description',
  'author',
  'license',
  'credits',
  'palettes',
  'bodies',
]);

const PALETTE_KEYS = new Set([
  'id',
  'label',
  'light',
  'enamel',
  'shadow',
  'rim',
  'eyes',
  'gradients',
]);

const GRADIENT_STOP_KEYS = new Set(['offset', 'color', 'opacity']);

const BODY_KEYS = new Set([
  'id',
  'name',
  'default_palette',
  'description',
  'expression',
  'pale',
  'face',
  'shell',
  'back_accessories',
  'front_accessories',
  'hero_layers',
  'gesture',
]);

const FACE_KEYS = new Set(['x', 'y', 'width', 'height', 'rx', 'panel', 'pigment']);

const GESTURE_KEYS = new Set(['part', 'preset', 'origin', 'summary']);

const PRIMITIVE_KEYS = new Set([
  'kind',
  'detail',
  'hero_only',
  'flat_only',
  'part',
  'mirror_part',
  'd',
  'x',
  'y',
  'width',
  'height',
  'rx',
  'cx',
  'cy',
  'r',
  'fill',
  'stroke',
  'stroke_width',
  'opacity',
  'primitives',
]);

function isPlainObject(v) {
  return v !== null && typeof v === 'object' && !Array.isArray(v);
}

function isFiniteInRange(v, minVal, maxVal) {
  return typeof v === 'number' && Number.isFinite(v) && v >= minVal && v <= maxVal;
}

function runeCount(str) {
  return [...str].length;
}

function hasControlChar(str) {
  for (const ch of str) {
    const code = ch.codePointAt(0);
    if ((code >= 0x00 && code <= 0x1f) || (code >= 0x7f && code <= 0x9f)) {
      return true;
    }
  }
  return false;
}

export function findUnsafeToken(s) {
  if (typeof s !== 'string') return '';
  const lower = s.toLowerCase();
  for (const sub of UNSAFE_SUBSTRINGS) {
    if (lower.includes(sub)) {
      return sub;
    }
  }
  if (lower.includes('//')) {
    return '//';
  }
  const handlerMatch = s.match(EVENT_HANDLER_RE);
  if (handlerMatch) {
    return handlerMatch[0].trim();
  }
  const tokenMatch = s.match(EVENT_TOKEN_RE);
  if (tokenMatch) {
    return tokenMatch[0];
  }
  return '';
}

function checkUnknownKeys(issues, obj, allowedKeys, prefix) {
  for (const key of Object.keys(obj)) {
    if (!allowedKeys.has(key)) {
      const p = prefix ? `${prefix}.${key}` : key;
      issues.push({
        path: p,
        code: 'unknown_field',
        message: `unknown field "${key}" is not allowed in format_version ${AVATAR_PACK_FORMAT_VERSION}`,
      });
    }
  }
}

function validateSafeText(issues, fieldPath, val, minRunes, maxRunes) {
  if (val === undefined || val === null) {
    if (minRunes > 0) {
      issues.push({ path: fieldPath, code: 'required_field', message: 'field is required' });
    }
    return;
  }
  if (typeof val !== 'string') {
    issues.push({ path: fieldPath, code: 'invalid_type', message: 'field must be a string' });
    return;
  }
  if (val.includes('\u0000')) {
    issues.push({ path: fieldPath, code: 'unsafe_content', message: 'must not contain NUL bytes' });
    return;
  }
  if (hasControlChar(val)) {
    issues.push({
      path: fieldPath,
      code: 'invalid_text',
      message: 'must not contain control characters',
    });
    return;
  }
  const trimmed = val.trim();
  if (runeCount(trimmed) < minRunes) {
    issues.push({ path: fieldPath, code: 'required_field', message: 'field is required' });
    return;
  }
  if (runeCount(val) > maxRunes) {
    issues.push({
      path: fieldPath,
      code: 'string_too_long',
      message: `must be at most ${maxRunes} characters`,
    });
    return;
  }
  const tok = findUnsafeToken(val);
  if (tok) {
    issues.push({
      path: fieldPath,
      code: 'unsafe_content',
      message: `contains forbidden token "${tok}"`,
    });
  }
}

function validateHexColor(issues, fieldPath, val) {
  if (typeof val !== 'string' || !HEX_COLOR_RE.test(val)) {
    issues.push({
      path: fieldPath,
      code: 'invalid_color',
      message: `color ${JSON.stringify(val)} must be a #RRGGBB hex value`,
    });
  }
}

function validateFillPaint(issues, fieldPath, paint) {
  if (paint === 'none' || ALLOWED_PAINT_REFS.has(paint)) {
    return;
  }
  issues.push({
    path: fieldPath,
    code: 'invalid_paint_ref',
    message: `unsupported fill paint reference ${JSON.stringify(paint)}`,
  });
}

function validateStrokePaint(issues, fieldPath, paint) {
  if (ALLOWED_PAINT_REFS.has(paint)) {
    return;
  }
  issues.push({
    path: fieldPath,
    code: 'invalid_paint_ref',
    message: `unsupported stroke paint reference ${JSON.stringify(paint)}`,
  });
}

function validatePathData(issues, fieldPath, d) {
  if (typeof d !== 'string') {
    issues.push({ path: fieldPath, code: 'invalid_path', message: 'path d must be a string' });
    return;
  }
  const trimmed = d.trim();
  if (!trimmed) {
    issues.push({ path: fieldPath, code: 'invalid_path', message: 'path d must not be empty' });
    return;
  }
  if (Buffer.byteLength(d, 'utf8') > MAX_PATH_DATA_LEN) {
    issues.push({
      path: fieldPath,
      code: 'path_too_long',
      message: `path d exceeds ${MAX_PATH_DATA_LEN} bytes`,
    });
    return;
  }
  if (trimmed[0] !== 'M' && trimmed[0] !== 'm') {
    issues.push({
      path: fieldPath,
      code: 'invalid_path',
      message: 'path d must start with a moveto command (M or m)',
    });
    return;
  }
  if (!SVG_PATH_DATA_RE.test(d)) {
    issues.push({
      path: fieldPath,
      code: 'invalid_path',
      message: 'path d contains characters outside the allowed SVG path grammar',
    });
  }
}

function validateFaceGeometry(issues, fieldPath, f) {
  if (!isPlainObject(f)) {
    issues.push({
      path: fieldPath,
      code: 'invalid_geometry',
      message: 'face must be an object',
    });
    return;
  }
  checkUnknownKeys(issues, f, FACE_KEYS, fieldPath);
  if (!isFiniteInRange(f.x, 0, 100) || !isFiniteInRange(f.y, 0, 100)) {
    issues.push({
      path: fieldPath,
      code: 'invalid_geometry',
      message: 'face x and y must be within [0, 100]',
    });
  }
  if (!isFiniteInRange(f.width, 1, 100) || !isFiniteInRange(f.height, 1, 100)) {
    issues.push({
      path: fieldPath,
      code: 'invalid_geometry',
      message: 'face width and height must be within [1, 100]',
    });
  }
  if (
    typeof f.x === 'number' &&
    typeof f.width === 'number' &&
    typeof f.y === 'number' &&
    typeof f.height === 'number' &&
    (f.x + f.width > 100.001 || f.y + f.height > 100.001)
  ) {
    issues.push({
      path: fieldPath,
      code: 'invalid_geometry',
      message: 'face bounds must stay within 100x100 viewBox',
    });
  }
  if (!isFiniteInRange(f.rx, 0, 50)) {
    issues.push({
      path: fieldPath,
      code: 'invalid_geometry',
      message: 'face rx must be within [0, 50]',
    });
  }
  if (f.panel !== undefined && f.panel !== '' && f.panel !== 'visor' && f.panel !== 'none') {
    issues.push({
      path: `${fieldPath}.panel`,
      code: 'invalid_face_panel',
      message: `unsupported face panel ${JSON.stringify(f.panel)} (allowed: "visor", "none")`,
    });
  }
  if (f.pigment !== undefined && f.pigment !== '' && !ALLOWED_PAINT_REFS.has(f.pigment)) {
    issues.push({
      path: `${fieldPath}.pigment`,
      code: 'invalid_paint_ref',
      message: `unsupported face pigment ${JSON.stringify(f.pigment)}`,
    });
  }
}

function validateGesture(issues, fieldPath, g, railParts) {
  if (!isPlainObject(g)) {
    issues.push({
      path: fieldPath,
      code: 'invalid_type',
      message: 'gesture must be an object',
    });
    return;
  }
  checkUnknownKeys(issues, g, GESTURE_KEYS, fieldPath);
  if (typeof g.part !== 'string' || !PACK_SLUG_RE.test(g.part)) {
    issues.push({
      path: `${fieldPath}.part`,
      code: 'invalid_identifier',
      message: 'gesture part must match ^[a-z0-9][a-z0-9-]{0,63}$',
    });
  } else if (!railParts.has(g.part)) {
    issues.push({
      path: `${fieldPath}.part`,
      code: 'unknown_part_ref',
      message: `gesture part "${g.part}" must reference a named part or mirror_part that survives flat 28 px rail rendering (not hero_only or detail)`,
    });
  }
  if (typeof g.preset !== 'string' || !ALLOWED_GESTURE_PRESETS.has(g.preset)) {
    issues.push({
      path: `${fieldPath}.preset`,
      code: 'invalid_gesture_preset',
      message: `unsupported gesture preset ${JSON.stringify(g.preset)}`,
    });
  }
  const m = typeof g.origin === 'string' ? g.origin.match(GESTURE_ORIGIN_RE) : null;
  if (!m) {
    issues.push({
      path: `${fieldPath}.origin`,
      code: 'invalid_origin',
      message: 'gesture origin must have format "<x>px <y>px" in viewBox coordinates',
    });
  } else {
    const ox = Number(m[1]);
    const oy = Number(m[2]);
    if (!isFiniteInRange(ox, -100, 200) || !isFiniteInRange(oy, -100, 200)) {
      issues.push({
        path: `${fieldPath}.origin`,
        code: 'invalid_origin',
        message: 'gesture origin coordinates must be finite numbers in [-100, 200]',
      });
    }
  }
  validateSafeText(issues, `${fieldPath}.summary`, g.summary, 0, MAX_DESCRIPTION_RUNES);
}

function validatePrimitiveFieldTypes(issues, prim, pPath) {
  for (const boolKey of ['detail', 'hero_only', 'flat_only']) {
    if (prim[boolKey] !== undefined && prim[boolKey] !== null && typeof prim[boolKey] !== 'boolean') {
      issues.push({
        path: `${pPath}.${boolKey}`,
        code: 'invalid_json',
        message: `${boolKey} must be a boolean`,
      });
    }
  }
  for (const strKey of ['kind', 'part', 'mirror_part', 'd', 'fill', 'stroke']) {
    if (prim[strKey] !== undefined && prim[strKey] !== null && typeof prim[strKey] !== 'string') {
      issues.push({
        path: `${pPath}.${strKey}`,
        code: 'invalid_json',
        message: `${strKey} must be a string`,
      });
    }
  }
  for (const numKey of ['x', 'y', 'width', 'height', 'rx', 'cx', 'cy', 'r', 'stroke_width', 'opacity']) {
    if (
      prim[numKey] !== undefined &&
      prim[numKey] !== null &&
      (typeof prim[numKey] !== 'number' || !Number.isFinite(prim[numKey]))
    ) {
      issues.push({
        path: `${pPath}.${numKey}`,
        code: 'invalid_json',
        message: `${numKey} must be a finite number`,
      });
    }
  }
  if (prim.primitives !== undefined && prim.primitives !== null) {
    if (!Array.isArray(prim.primitives)) {
      issues.push({
        path: `${pPath}.primitives`,
        code: 'invalid_json',
        message: 'primitives must be an array of primitive objects',
      });
    } else if (prim.kind !== 'mirror') {
      for (let ci = 0; ci < prim.primitives.length; ci++) {
        const child = prim.primitives[ci];
        const cPath = `${pPath}.primitives[${ci}]`;
        if (!isPlainObject(child)) {
          issues.push({
            path: cPath,
            code: 'invalid_json',
            message: 'primitive must be an object',
          });
          continue;
        }
        checkUnknownKeys(issues, child, PRIMITIVE_KEYS, cPath);
        validatePrimitiveFieldTypes(issues, child, cPath);
      }
    }
  }
}

function validatePrimitiveList(issues, fieldPath, list, depth, counter, railParts, inHeroOnly) {
  if (list === undefined || list === null) {
    return;
  }
  if (!Array.isArray(list)) {
    issues.push({
      path: fieldPath,
      code: 'invalid_type',
      message: 'layer must be an array of primitives',
    });
    return;
  }
  for (let i = 0; i < list.length; i++) {
    const prim = list[i];
    const pPath = `${fieldPath}[${i}]`;
    counter.count += 1;
    if (counter.count > MAX_PRIMITIVES_PER_BODY) {
      return;
    }
    if (!isPlainObject(prim)) {
      issues.push({ path: pPath, code: 'invalid_type', message: 'primitive must be an object' });
      continue;
    }
    checkUnknownKeys(issues, prim, PRIMITIVE_KEYS, pPath);
    validatePrimitiveFieldTypes(issues, prim, pPath);

    const survivesFlatRail = !inHeroOnly && !prim.hero_only && !prim.detail;
    if (prim.part !== undefined && prim.part !== null && prim.part !== '') {
      if (typeof prim.part !== 'string' || !PACK_SLUG_RE.test(prim.part)) {
        issues.push({
          path: `${pPath}.part`,
          code: 'invalid_identifier',
          message: 'part must match ^[a-z0-9][a-z0-9-]{0,63}$',
        });
      } else if (survivesFlatRail) {
        railParts.add(prim.part);
      }
    }
    if (prim.mirror_part !== undefined && prim.mirror_part !== null && prim.mirror_part !== '') {
      if (typeof prim.mirror_part !== 'string' || !PACK_SLUG_RE.test(prim.mirror_part)) {
        issues.push({
          path: `${pPath}.mirror_part`,
          code: 'invalid_identifier',
          message: 'mirror_part must match ^[a-z0-9][a-z0-9-]{0,63}$',
        });
      } else if (survivesFlatRail) {
        railParts.add(prim.mirror_part);
      }
    }
    if (prim.opacity !== undefined && prim.opacity !== null && !isFiniteInRange(prim.opacity, 0, 1)) {
      issues.push({
        path: `${pPath}.opacity`,
        code: 'invalid_number',
        message: 'opacity must be within [0, 1]',
      });
    }
    if (prim.stroke_width !== undefined && prim.stroke_width !== null && !isFiniteInRange(prim.stroke_width, 0, 20)) {
      issues.push({
        path: `${pPath}.stroke_width`,
        code: 'invalid_number',
        message: 'stroke_width must be within [0, 20]',
      });
    }

    switch (prim.kind) {
      case 'path':
        validatePathData(issues, `${pPath}.d`, prim.d);
        validateFillPaint(issues, `${pPath}.fill`, prim.fill);
        if (prim.stroke !== undefined && prim.stroke !== '') {
          validateStrokePaint(issues, `${pPath}.stroke`, prim.stroke);
        }
        break;
      case 'rect':
        if (!isFiniteInRange(prim.x, -200, 300)) {
          issues.push({
            path: `${pPath}.x`,
            code: 'invalid_geometry',
            message: 'rect x is required and must be within [-200, 300]',
          });
        }
        if (!isFiniteInRange(prim.y, -200, 300)) {
          issues.push({
            path: `${pPath}.y`,
            code: 'invalid_geometry',
            message: 'rect y is required and must be within [-200, 300]',
          });
        }
        if (!isFiniteInRange(prim.width, 0, 300)) {
          issues.push({
            path: `${pPath}.width`,
            code: 'invalid_geometry',
            message: 'rect width is required and must be within [0, 300]',
          });
        }
        if (!isFiniteInRange(prim.height, 0, 300)) {
          issues.push({
            path: `${pPath}.height`,
            code: 'invalid_geometry',
            message: 'rect height is required and must be within [0, 300]',
          });
        }
        if (!isFiniteInRange(prim.rx, 0, 150)) {
          issues.push({
            path: `${pPath}.rx`,
            code: 'invalid_geometry',
            message: 'rect rx is required and must be within [0, 150]',
          });
        }
        validateFillPaint(issues, `${pPath}.fill`, prim.fill);
        if (prim.stroke !== undefined && prim.stroke !== '') {
          validateStrokePaint(issues, `${pPath}.stroke`, prim.stroke);
        }
        break;
      case 'circle':
        if (!isFiniteInRange(prim.cx, -200, 300)) {
          issues.push({
            path: `${pPath}.cx`,
            code: 'invalid_geometry',
            message: 'circle cx is required and must be within [-200, 300]',
          });
        }
        if (!isFiniteInRange(prim.cy, -200, 300)) {
          issues.push({
            path: `${pPath}.cy`,
            code: 'invalid_geometry',
            message: 'circle cy is required and must be within [-200, 300]',
          });
        }
        if (!isFiniteInRange(prim.r, 0, 150)) {
          issues.push({
            path: `${pPath}.r`,
            code: 'invalid_geometry',
            message: 'circle r is required and must be within [0, 150]',
          });
        }
        validateFillPaint(issues, `${pPath}.fill`, prim.fill);
        if (prim.stroke !== undefined && prim.stroke !== '') {
          validateStrokePaint(issues, `${pPath}.stroke`, prim.stroke);
        }
        break;
      case 'line-path':
        validatePathData(issues, `${pPath}.d`, prim.d);
        validateStrokePaint(issues, `${pPath}.stroke`, prim.stroke);
        if (!isFiniteInRange(prim.stroke_width, 0.1, 20)) {
          issues.push({
            path: `${pPath}.stroke_width`,
            code: 'invalid_number',
            message: 'line-path stroke_width is required and must be within [0.1, 20]',
          });
        }
        break;
      case 'mirror':
        if (depth >= MAX_MIRROR_DEPTH) {
          issues.push({
            path: pPath,
            code: 'mirror_depth_exceeded',
            message: `mirror nesting exceeds maximum depth of ${MAX_MIRROR_DEPTH}`,
          });
          continue;
        }
        if (!Array.isArray(prim.primitives) || prim.primitives.length === 0) {
          issues.push({
            path: `${pPath}.primitives`,
            code: 'empty_mirror',
            message: 'mirror primitive must contain at least 1 child primitive',
          });
          continue;
        }
        validatePrimitiveList(
          issues,
          `${pPath}.primitives`,
          prim.primitives,
          depth + 1,
          counter,
          railParts,
          inHeroOnly || Boolean(prim.hero_only)
        );
        break;
      default:
        issues.push({
          path: `${pPath}.kind`,
          code: 'unsupported_primitive',
          message: `unsupported primitive kind ${JSON.stringify(prim.kind)} (allowed: path, rect, circle, line-path, mirror)`,
        });
    }
  }
}

export function validateManifestObject(m, opts = {}) {
  const { allowBuiltin = false, requireKindPortrait = false } = opts;
  if (!isPlainObject(m)) {
    return [{ path: '$', code: 'missing_manifest', message: 'manifest must be a JSON object' }];
  }

  const issues = [];
  const add = (p, code, message) => issues.push({ path: p, code, message });

  checkUnknownKeys(issues, m, MANIFEST_KEYS, '');

  // format_version
  if (!Number.isInteger(m.format_version) || m.format_version !== AVATAR_PACK_FORMAT_VERSION) {
    add(
      'format_version',
      'unsupported_format_version',
      `unsupported format_version ${JSON.stringify(m.format_version)} (supported: ${AVATAR_PACK_FORMAT_VERSION})`
    );
  }

  // pack_id
  if (typeof m.pack_id !== 'string' || !PACK_SLUG_RE.test(m.pack_id)) {
    add('pack_id', 'invalid_identifier', 'pack_id must match ^[a-z0-9][a-z0-9-]{0,63}$');
  } else if (RESERVED_IMPORT_PACK_IDS.has(m.pack_id)) {
    if (!(allowBuiltin && m.pack_id === 'pocket-bots')) {
      add(
        'pack_id',
        'reserved_pack_id',
        `pack_id "${m.pack_id}" is reserved and cannot be imported`
      );
    }
  }

  // content_version
  if (typeof m.content_version !== 'string' || !CONTENT_VERSION_RE.test(m.content_version)) {
    add(
      'content_version',
      'invalid_version',
      'content_version must be a numeric or semver string (e.g. "1" or "1.0.0")'
    );
  }

  // kind
  const kind = m.kind === undefined || m.kind === '' ? 'family' : m.kind;
  if (kind !== 'family' && kind !== 'portrait') {
    add('kind', 'invalid_kind', 'kind must be "family" or "portrait"');
  }
  if (requireKindPortrait && kind !== 'portrait') {
    add('kind', 'invalid_kind', 'template portrait manifest must have kind "portrait"');
  }

  // Metadata strings
  validateSafeText(issues, 'display_name', m.display_name, 1, MAX_DISPLAY_NAME_RUNES);
  validateSafeText(issues, 'author', m.author, 1, MAX_META_RUNES);
  validateSafeText(issues, 'license', m.license, 1, MAX_META_RUNES);
  validateSafeText(issues, 'description', m.description, 0, MAX_DESCRIPTION_RUNES);
  validateSafeText(issues, 'credits', m.credits, 0, MAX_DESCRIPTION_RUNES);

  // Palettes
  const palettes = Array.isArray(m.palettes) ? m.palettes : [];
  if (!Array.isArray(m.palettes) || palettes.length === 0) {
    add('palettes', 'empty_palettes', 'manifest must define at least 1 palette');
  } else if (kind === 'portrait' && palettes.length !== 1) {
    add(
      'palettes',
      'invalid_portrait_palette_count',
      'portrait manifest must define exactly 1 palette'
    );
  } else if (palettes.length > MAX_PALETTES_PER_PACK) {
    add(
      'palettes',
      'too_many_palettes',
      `manifest exceeds maximum of ${MAX_PALETTES_PER_PACK} palettes`
    );
  }

  const paletteIDs = new Set();
  for (let i = 0; i < palettes.length; i++) {
    const p = palettes[i];
    const prefix = `palettes[${i}]`;
    if (!isPlainObject(p)) {
      add(prefix, 'invalid_type', 'palette entry must be an object');
      continue;
    }
    checkUnknownKeys(issues, p, PALETTE_KEYS, prefix);

    if (typeof p.id !== 'string' || !PACK_SLUG_RE.test(p.id)) {
      add(`${prefix}.id`, 'invalid_identifier', 'palette id must match ^[a-z0-9][a-z0-9-]{0,63}$');
    } else if (paletteIDs.has(p.id)) {
      add(`${prefix}.id`, 'duplicate_identifier', `duplicate palette id "${p.id}"`);
    } else {
      paletteIDs.add(p.id);
    }

    validateSafeText(issues, `${prefix}.label`, p.label, 1, MAX_DISPLAY_NAME_RUNES);
    validateHexColor(issues, `${prefix}.light`, p.light);
    validateHexColor(issues, `${prefix}.enamel`, p.enamel);
    validateHexColor(issues, `${prefix}.shadow`, p.shadow);
    validateHexColor(issues, `${prefix}.rim`, p.rim);
    validateHexColor(issues, `${prefix}.eyes`, p.eyes);

    if (p.gradients !== undefined) {
      if (!isPlainObject(p.gradients)) {
        add(`${prefix}.gradients`, 'invalid_type', 'gradients must be an object');
      } else {
        for (const [gradRole, stops] of Object.entries(p.gradients)) {
          const gPath = `${prefix}.gradients.${gradRole}`;
          if (!ALLOWED_GRADIENT_ROLES.has(gradRole)) {
            add(gPath, 'invalid_gradient_role', `unsupported gradient role "${gradRole}"`);
            continue;
          }
          if (!Array.isArray(stops) || stops.length < MIN_GRADIENT_STOPS) {
            add(
              gPath,
              'insufficient_gradient_stops',
              `gradient "${gradRole}" must have at least ${MIN_GRADIENT_STOPS} stops (got ${Array.isArray(stops) ? stops.length : 0})`
            );
            continue;
          }
          if (stops.length > MAX_GRADIENT_STOPS) {
            add(
              gPath,
              'too_many_gradient_stops',
              `gradient "${gradRole}" exceeds maximum of ${MAX_GRADIENT_STOPS} stops`
            );
            continue;
          }
          let prevOffset = -1;
          for (let si = 0; si < stops.length; si++) {
            const st = stops[si];
            const sPath = `${gPath}[${si}]`;
            if (!isPlainObject(st)) {
              add(sPath, 'invalid_type', 'gradient stop must be an object');
              continue;
            }
            checkUnknownKeys(issues, st, GRADIENT_STOP_KEYS, sPath);
            if (!isFiniteInRange(st.offset, 0, 1)) {
              add(
                `${sPath}.offset`,
                'invalid_number',
                'gradient stop offset must be a finite number in [0, 1]'
              );
            } else if (st.offset < prevOffset) {
              add(
                `${sPath}.offset`,
                'invalid_order',
                'gradient stop offsets must be non-decreasing'
              );
            } else {
              prevOffset = st.offset;
            }
            validateHexColor(issues, `${sPath}.color`, st.color);
            if (st.opacity !== undefined && !isFiniteInRange(st.opacity, 0, 1)) {
              add(
                `${sPath}.opacity`,
                'invalid_number',
                'gradient stop opacity must be a finite number in [0, 1]'
              );
            }
          }
        }
      }
    }
  }

  // Bodies
  const bodies = Array.isArray(m.bodies) ? m.bodies : [];
  if (!Array.isArray(m.bodies) || bodies.length === 0) {
    add('bodies', 'empty_bodies', 'manifest must define at least 1 body');
  } else if (kind === 'portrait' && bodies.length !== 1) {
    add('bodies', 'invalid_portrait_body_count', 'portrait manifest must define exactly 1 body');
  } else if (bodies.length > MAX_BODIES_PER_PACK) {
    add('bodies', 'too_many_bodies', `manifest exceeds maximum of ${MAX_BODIES_PER_PACK} bodies`);
  }

  const bodyIDs = new Set();
  for (let i = 0; i < bodies.length; i++) {
    const b = bodies[i];
    const prefix = `bodies[${i}]`;
    if (!isPlainObject(b)) {
      add(prefix, 'invalid_type', 'body entry must be an object');
      continue;
    }
    checkUnknownKeys(issues, b, BODY_KEYS, prefix);

    if (typeof b.id !== 'string' || !PACK_SLUG_RE.test(b.id)) {
      add(`${prefix}.id`, 'invalid_identifier', 'body id must match ^[a-z0-9][a-z0-9-]{0,63}$');
    } else if (bodyIDs.has(b.id)) {
      add(`${prefix}.id`, 'duplicate_identifier', `duplicate body id "${b.id}"`);
    } else {
      bodyIDs.add(b.id);
    }

    validateSafeText(issues, `${prefix}.name`, b.name, 1, MAX_DISPLAY_NAME_RUNES);
    validateSafeText(issues, `${prefix}.description`, b.description, 0, MAX_DESCRIPTION_RUNES);

    if (typeof b.default_palette !== 'string' || !paletteIDs.has(b.default_palette)) {
      add(
        `${prefix}.default_palette`,
        'unknown_palette_ref',
        `default_palette ${JSON.stringify(b.default_palette)} does not match any palette in manifest`
      );
    }
    if (typeof b.expression !== 'string' || !ALLOWED_EXPRESSIONS.has(b.expression)) {
      add(
        `${prefix}.expression`,
        'invalid_expression',
        `unsupported expression ${JSON.stringify(b.expression)} (allowed: round, square, smile, lens)`
      );
    }
    if (b.pale !== undefined && typeof b.pale !== 'boolean') {
      add(`${prefix}.pale`, 'invalid_type', 'pale must be a boolean');
    }

    validateFaceGeometry(issues, `${prefix}.face`, b.face);

    if (!Array.isArray(b.shell) || b.shell.length === 0) {
      add(`${prefix}.shell`, 'empty_shell', 'body shell layer must contain at least 1 primitive');
    }

    const counter = { count: 0 };
    const railParts = new Set();
    validatePrimitiveList(issues, `${prefix}.shell`, b.shell, 0, counter, railParts, false);
    validatePrimitiveList(
      issues,
      `${prefix}.back_accessories`,
      b.back_accessories,
      0,
      counter,
      railParts,
      false
    );
    validatePrimitiveList(
      issues,
      `${prefix}.front_accessories`,
      b.front_accessories,
      0,
      counter,
      railParts,
      false
    );
    validatePrimitiveList(
      issues,
      `${prefix}.hero_layers`,
      b.hero_layers,
      0,
      counter,
      railParts,
      true
    );
    if (counter.count > MAX_PRIMITIVES_PER_BODY) {
      add(
        prefix,
        'too_many_primitives',
        `body exceeds maximum of ${MAX_PRIMITIVES_PER_BODY} primitives (got ${counter.count})`
      );
    }

    if (b.gesture !== undefined && b.gesture !== null) {
      validateGesture(issues, `${prefix}.gesture`, b.gesture, railParts);
    }
  }

  return issues;
}

function extractTopLevelRawToken(jsonText, targetKey) {
  let i = 0;
  const n = jsonText.length;
  const skipWS = () => {
    while (i < n && (jsonText[i] === ' ' || jsonText[i] === '\t' || jsonText[i] === '\n' || jsonText[i] === '\r')) {
      i++;
    }
  };
  const readString = () => {
    if (jsonText[i] !== '"') return null;
    const start = i;
    i++;
    while (i < n) {
      const ch = jsonText[i];
      if (ch === '\\') {
        i += 2;
        continue;
      }
      if (ch === '"') {
        i++;
        return JSON.parse(jsonText.slice(start, i));
      }
      i++;
    }
    return null;
  };
  const skipValue = () => {
    skipWS();
    if (i >= n) return '';
    const ch = jsonText[i];
    if (ch === '"') {
      const start = i;
      readString();
      return jsonText.slice(start, i);
    }
    if (ch === '{' || ch === '[') {
      const start = i;
      let depth = 0;
      while (i < n) {
        const c = jsonText[i];
        if (c === '"') {
          readString();
          continue;
        }
        if (c === '{' || c === '[') depth++;
        else if (c === '}' || c === ']') {
          depth--;
          if (depth === 0) {
            i++;
            break;
          }
        }
        i++;
      }
      return jsonText.slice(start, i);
    }
    const start = i;
    while (
      i < n &&
      jsonText[i] !== ',' &&
      jsonText[i] !== '}' &&
      jsonText[i] !== ']' &&
      jsonText[i] !== ' ' &&
      jsonText[i] !== '\t' &&
      jsonText[i] !== '\n' &&
      jsonText[i] !== '\r'
    ) {
      i++;
    }
    return jsonText.slice(start, i);
  };

  skipWS();
  if (jsonText[i] !== '{') return null;
  i++;
  while (i < n) {
    skipWS();
    if (jsonText[i] === '}') break;
    if (jsonText[i] === ',') {
      i++;
      continue;
    }
    const key = readString();
    if (key === null) break;
    skipWS();
    if (jsonText[i] !== ':') break;
    i++;
    const rawVal = skipValue();
    if (key === targetKey) {
      return rawVal;
    }
  }
  return null;
}

export function parseAndValidateManifestBytes(rawBuf, opts = {}) {
  const buf = Buffer.isBuffer(rawBuf) ? rawBuf : Buffer.from(rawBuf);
  if (buf.length === 0) {
    return {
      valid: false,
      manifest: null,
      bytes: 0,
      issues: [{ path: '$', code: 'empty_payload', message: 'manifest payload must not be empty' }],
    };
  }
  if (buf.length > MAX_MANIFEST_BYTES) {
    return {
      valid: false,
      manifest: null,
      bytes: buf.length,
      issues: [
        {
          path: '$',
          code: 'payload_too_large',
          message: `manifest payload exceeds maximum size of ${MAX_MANIFEST_BYTES} bytes (got ${buf.length})`,
        },
      ],
    };
  }
  if (buf.includes(0)) {
    return {
      valid: false,
      manifest: null,
      bytes: buf.length,
      issues: [
        {
          path: '$',
          code: 'unsafe_content',
          message: 'manifest payload must not contain NUL bytes',
        },
      ],
    };
  }

  let text;
  try {
    text = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(buf);
  } catch {
    return {
      valid: false,
      manifest: null,
      bytes: buf.length,
      issues: [{ path: '$', code: 'invalid_utf8', message: 'manifest payload must be valid UTF-8' }],
    };
  }

  if (text.startsWith('\uFEFF')) {
    return {
      valid: false,
      manifest: null,
      bytes: buf.length,
      issues: [
        {
          path: '$',
          code: 'invalid_json',
          message: 'manifest payload must not start with a UTF-8 BOM',
        },
      ],
    };
  }

  const unsafeTok = findUnsafeToken(text);
  if (unsafeTok) {
    return {
      valid: false,
      manifest: null,
      bytes: buf.length,
      issues: [
        {
          path: '$',
          code: 'unsafe_content',
          message: `manifest payload contains forbidden token "${unsafeTok}"`,
        },
      ],
    };
  }

  let parsed;
  try {
    parsed = JSON.parse(text);
  } catch (err) {
    return {
      valid: false,
      manifest: null,
      bytes: buf.length,
      issues: [
        {
          path: '$',
          code: 'invalid_json',
          message: `failed to parse manifest JSON: ${err.message}`,
        },
      ],
    };
  }

  const rawFormatVersion = extractTopLevelRawToken(text, 'format_version');
  if (rawFormatVersion !== null && !/^-?[0-9]+$/.test(rawFormatVersion)) {
    return {
      valid: false,
      manifest: null,
      bytes: buf.length,
      issues: [
        {
          path: 'format_version',
          code: 'invalid_json',
          message: `format_version must be an integer JSON literal (got ${rawFormatVersion})`,
        },
      ],
    };
  }

  const issues = validateManifestObject(parsed, opts);
  return {
    valid: issues.length === 0,
    manifest: issues.length === 0 ? parsed : null,
    bytes: buf.length,
    issues,
  };
}

function parseCliArgs(argv) {
  let filePath = null;
  let allowBuiltin = false;
  let requireKindPortrait = false;
  let jsonOutput = false;

  for (const arg of argv) {
    if (arg === '--allow-builtin') {
      allowBuiltin = true;
    } else if (arg === '--portrait') {
      requireKindPortrait = true;
    } else if (arg === '--json') {
      jsonOutput = true;
    } else if (arg === '-h' || arg === '--help') {
      return { help: true };
    } else if (arg.startsWith('-')) {
      return { error: `Unknown flag: ${arg}` };
    } else if (!filePath) {
      filePath = arg;
    } else {
      return { error: `Unexpected positional argument: ${arg}` };
    }
  }
  if (!filePath) {
    return { error: 'Missing required <pack.json> file path' };
  }
  return { filePath, allowBuiltin, requireKindPortrait, jsonOutput };
}

function runCli() {
  const args = parseCliArgs(process.argv.slice(2));
  if (args.help) {
    console.log(
      'Usage: node extra-skills/avatar-family/scripts/validate-pack.mjs <pack.json> [--portrait] [--allow-builtin] [--json]'
    );
    process.exit(0);
  }
  if (args.error) {
    console.error(`Error: ${args.error}`);
    console.error(
      'Usage: node extra-skills/avatar-family/scripts/validate-pack.mjs <pack.json> [--portrait] [--allow-builtin] [--json]'
    );
    process.exit(2);
  }

  let raw;
  try {
    raw = fs.readFileSync(args.filePath);
  } catch (err) {
    console.error(`Error reading ${args.filePath}: ${err.message}`);
    process.exit(2);
  }

  const res = parseAndValidateManifestBytes(raw, {
    allowBuiltin: args.allowBuiltin,
    requireKindPortrait: args.requireKindPortrait,
  });

  if (args.jsonOutput) {
    console.log(
      JSON.stringify(
        {
          file: path.resolve(args.filePath),
          valid: res.valid,
          bytes: res.bytes,
          pack_id: res.manifest?.pack_id ?? null,
          content_version: res.manifest?.content_version ?? null,
          kind: res.manifest ? res.manifest.kind || 'family' : null,
          bodies: res.manifest ? res.manifest.bodies.length : 0,
          palettes: res.manifest ? res.manifest.palettes.length : 0,
          errors: res.issues,
        },
        null,
        2
      )
    );
    process.exit(res.valid ? 0 : 1);
  }

  if (!res.valid) {
    console.error(`INVALID avatar pack (${res.issues.length} issue${res.issues.length === 1 ? '' : 's'}): ${args.filePath}`);
    for (const iss of res.issues) {
      console.error(`  - ${iss.path} [${iss.code}]: ${iss.message}`);
    }
    process.exit(1);
  }

  const m = res.manifest;
  const kind = m.kind || 'family';
  const combos = m.bodies.length * m.palettes.length;
  console.log(
    `VALID avatar pack: ${m.pack_id}@${m.content_version} (${kind}) — ` +
      `${m.bodies.length} bodies × ${m.palettes.length} palettes (${combos} combinations), ` +
      `${res.bytes} / ${MAX_MANIFEST_BYTES} bytes`
  );
  process.exit(0);
}

const isMain = process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href;
if (isMain) {
  runCli();
}
