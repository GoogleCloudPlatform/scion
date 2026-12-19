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
 * Curated finish palettes and shared artwork material tones for the Pocket Bots
 * avatar family. Every finish is tested across all 20 bodies on both light and
 * dark Scion surfaces at 16 px through 88 px.
 */

import type { AvatarFinishPalette, PocketBotFinishId } from './types.js';

export const POCKET_BOT_FINISH_IDS: readonly PocketBotFinishId[] = [
  'jade',
  'copper',
  'sky',
  'iris',
  'honey',
];

export const POCKET_BOT_FINISHES: Readonly<Record<PocketBotFinishId, AvatarFinishPalette>> = {
  jade: {
    id: 'jade',
    label: 'Jade',
    light: '#cbffda',
    enamel: '#59c49d',
    shadow: '#238078',
    rim: '#164d50',
    eyes: '#ccffb3',
  },
  copper: {
    id: 'copper',
    label: 'Copper',
    light: '#ffe0a9',
    enamel: '#ed9767',
    shadow: '#b9563f',
    rim: '#77372e',
    eyes: '#ffe3a1',
  },
  sky: {
    id: 'sky',
    label: 'Sky',
    light: '#d8f6ff',
    enamel: '#74b9e8',
    shadow: '#4174b0',
    rim: '#2e4776',
    eyes: '#91f6ff',
  },
  iris: {
    id: 'iris',
    label: 'Iris',
    light: '#f2ddff',
    enamel: '#b193e4',
    shadow: '#7852a9',
    rim: '#4b397b',
    eyes: '#f9caff',
  },
  honey: {
    id: 'honey',
    label: 'Honey',
    light: '#fff5b2',
    enamel: '#f8c349',
    shadow: '#d1812d',
    rim: '#945126',
    eyes: '#fff5a6',
  },
};

/**
 * Shared non-enamel material tones used across Pocket Bot bodies (glass
 * display, pale display, brushed metal hardware, amber indicator lamps,
 * specular highlights, and the error-state exclamation badge).
 */
export const POCKET_BOT_MATERIALS = {
  metal: '#657e99',
  lampFlat: '#ffc65a',
  highlight: '#fffdf1',
  glassFlat: '#263a50',
  lightScreenFlat: '#e6f4f8',
  glassStops: ['#577181', '#263a50', '#121f34'] as readonly [string, string, string],
  lightScreenStops: ['#fffdf1', '#d5edf6', '#92bbd1'] as readonly [string, string, string],
  lampStops: ['#fff6bd', '#ffc65a', '#de702b'] as readonly [string, string, string],
  errorBadgeBg: '#b23532',
  errorBadgeFg: '#ffffff',
} as const;

export function isPocketBotFinishId(value: string): value is PocketBotFinishId {
  return Object.prototype.hasOwnProperty.call(POCKET_BOT_FINISHES, value);
}

export function getPocketBotFinish(id: string | undefined): AvatarFinishPalette | undefined {
  if (!id || !isPocketBotFinishId(id)) {
    return undefined;
  }
  return POCKET_BOT_FINISHES[id];
}
