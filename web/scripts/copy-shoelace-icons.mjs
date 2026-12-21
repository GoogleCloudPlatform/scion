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
 * Copies only the Shoelace icons used by the app into public/shoelace/assets/icons/.
 *
 * This avoids bundling the full 2000+ icon set (8MB+) while ensuring icons
 * load correctly when served by the Go server (which doesn't serve node_modules).
 *
 * To add a new icon: add its Bootstrap Icons name to the USED_ICONS array below,
 * then run `npm run copy:shoelace-icons`. Icons that Bootstrap Icons lacks live as
 * SVG files in web/icons/ and are copied automatically (e.g. `voice-head`).
 */

import { cpSync, mkdirSync, existsSync, readdirSync } from 'fs';
import { resolve, dirname } from 'path';
import { fileURLToPath } from 'url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(__dirname, '..');

const SRC = resolve(ROOT, 'node_modules/@shoelace-style/shoelace/dist/assets/icons');
const SRC_FALLBACK = resolve(ROOT, 'node_modules/bootstrap-icons/icons');
const DEST = resolve(ROOT, 'public/shoelace/assets/icons');
/** Tracked, project-owned icons (not part of Bootstrap Icons); copied unconditionally. */
const CUSTOM_SRC = resolve(ROOT, 'icons');

/** Icons referenced via <sl-icon name="..."> across the app. */
const USED_ICONS = [
  'activity',
  'archive',
  'arrow-clockwise',
  'arrow-counterclockwise',
  'bell-slash',
  'arrow-down',
  'arrow-down-circle',
  'arrow-left',
  'arrow-left-right',
  'arrow-right',
  'arrow-left-circle',
  'arrow-repeat',
  'arrow-return-right',
  'arrow-right-circle',
  'arrow-up',
  'arrow-up-circle',
  'arrows-angle-contract',
  'arrows-angle-expand',
  'arrows-fullscreen',
  'at',
  'bar-chart',
  'bell',
  'book',
  'box-arrow-in-down-left',
  'box-arrow-in-right',
  'box-arrow-right',
  'box-arrow-up',
  'box-arrow-up-right',
  'bucket',
  'building',
  'calculator',
  'calendar-event',
  'calendar-x',
  'check2',
  'check2-all',
  'check2-circle',
  'chevron-down',
  'chevron-left',
  'chevron-right',
  'chevron-up',
  'chat-dots',
  'chat-left-text',
  'chat-square',
  'chat-square-text',
  'chat-text',
  'check',
  'check-circle',
  'check-circle-fill',
  'check-lg',
  'circle',
  'circle-fill',
  'clipboard',
  'clipboard-check',
  'clock',
  'cloud',
  'cloud-arrow-down',
  'collection',
  'cloud-download',
  'cloud-upload',
  'clock-history',
  'compass',
  'code',
  'code-slash',
  'code-square',
  'copy',
  'cpu',
  'currency-dollar',
  'dash-circle',
  'database',
  'diagram-3',
  'diagram-3-fill',
  'discord',
  'door-open',
  'download',
  'emoji-frown',
  'emoji-smile',
  'envelope',
  'envelope-open',
  'exclamation-circle',
  'exclamation-circle-fill',
  'exclamation-octagon',
  'exclamation-triangle',
  'eye',
  'eye-slash',
  'file-earmark',
  'file-earmark-arrow-down',
  'file-earmark-code',
  'file-earmark-plus',
  'file-earmark-richtext',
  'flag-fill',
  'file-earmark-text',
  'file-earmark-zip',
  'file-text',
  'files',
  'filetype-md',
  'floppy',
  'folder',
  'folder-fill',
  'folder-minus',
  'folder-plus',
  'folder-symlink',
  'folder-x',
  'folder2-open',
  'funnel',
  'gear',
  'git',
  'github',
  'gitlab',
  'globe',
  'globe2',
  'graph-up',
  'grid',
  'grid-1x2',
  'grid-3x3-gap',
  'hammer',
  'google',
  'hash',
  'hdd-rack',
  'heart-pulse',
  'house',
  'hourglass-bottom',
  'hourglass-split',
  'image',
  'inbox',
  'info-circle',
  'info-circle-fill',
  'journal-text',
  'bell-fill',
  'key',
  'layers',
  'keyboard',
  'layout-three-columns',
  'lightbulb',
  'lightning-charge',
  'link',
  'link-45deg',
  'list',
  'list-check',
  'list-ul',
  'lock',
  'mic',
  'mic-mute',
  'microsoft',
  'microsoft-teams',
  'moon',
  'palette',
  'paperclip',
  'patch-check',
  'pencil',
  'pencil-square',
  'people',
  'person',
  'person-badge',
  'person-check',
  'person-circle',
  'person-lines-fill',
  'person-plus',
  'person-x',
  'play-circle',
  'plus-circle',
  'plug',
  'plus-lg',
  'power',
  'printer',
  'question-circle',
  'reply',
  'reply-all',
  'robot',
  'pause-circle',
  'search',
  'send',
  'shield',
  'shield-check',
  'shield-exclamation',
  'shield-lock',
  'shield-x',
  'signpost-split',
  'slack',
  'slash-circle',
  'sliders',
  'sort-down',
  'sort-alpha-down',
  'sort-alpha-down-alt',
  'speedometer2',
  'star',
  'star-fill',
  'stop-circle',
  'sun',
  'telegram',
  'terminal',
  'three-dots',
  'three-dots-vertical',
  'toggles',
  'trash',
  'tree',
  'upload',
  'volume-mute',
  'volume-up',
  'wifi-off',
  'window',
  'wrench-adjustable',
  'x-circle',
  'x-circle-fill',
  'x-lg',
];

mkdirSync(DEST, { recursive: true });

let copied = 0;
let missing = 0;

for (const name of USED_ICONS) {
  const src = resolve(SRC, `${name}.svg`);
  const srcFallback = resolve(SRC_FALLBACK, `${name}.svg`);
  const dest = resolve(DEST, `${name}.svg`);
  if (existsSync(src)) {
    cpSync(src, dest);
    copied++;
  } else if (existsSync(srcFallback)) {
    cpSync(srcFallback, dest);
    copied++;
  } else {
    console.warn(`  warning: icon "${name}.svg" not found in Shoelace or Bootstrap Icons`);
    missing++;
  }
}

if (existsSync(CUSTOM_SRC)) {
  for (const file of readdirSync(CUSTOM_SRC)) {
    if (!file.endsWith('.svg')) continue;
    cpSync(resolve(CUSTOM_SRC, file), resolve(DEST, file));
    copied++;
  }
}

console.log(`Shoelace icons: ${copied} copied${missing ? `, ${missing} missing` : ''}`);
