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
 * All 20 Pocket Bot bodies defined in a shared 100-unit coordinate space with
 * named layers (`shell`, `face`, `backAccessories`, `frontAccessories`) and
 * per-body character-specific active gestures.
 *
 * Both flat (compact/rail/list/graph) and shaded (hero) variants are derived
 * from this single set of declarative vector primitives.
 */

import type {
  CirclePrimitive,
  LinePathPrimitive,
  MirrorPrimitive,
  PaintRef,
  PathPrimitive,
  PocketBotBodyDefinition,
  PocketBotBodyId,
  RectPrimitive,
  SvgPrimitive,
} from './types.js';

function path(
  d: string,
  fill: PaintRef | 'none',
  extra: Partial<Omit<PathPrimitive, 'kind' | 'd' | 'fill'>> = {}
): PathPrimitive {
  return { kind: 'path', d, fill, ...extra };
}

function rect(
  x: number,
  y: number,
  width: number,
  height: number,
  rx: number,
  fill: PaintRef | 'none',
  extra: Partial<Omit<RectPrimitive, 'kind' | 'x' | 'y' | 'width' | 'height' | 'rx' | 'fill'>> = {}
): RectPrimitive {
  return { kind: 'rect', x, y, width, height, rx, fill, ...extra };
}

function circle(
  cx: number,
  cy: number,
  r: number,
  fill: PaintRef | 'none',
  extra: Partial<Omit<CirclePrimitive, 'kind' | 'cx' | 'cy' | 'r' | 'fill'>> = {}
): CirclePrimitive {
  return { kind: 'circle', cx, cy, r, fill, ...extra };
}

function linePath(
  d: string,
  stroke: PaintRef,
  strokeWidth = 3,
  extra: Partial<Omit<LinePathPrimitive, 'kind' | 'd' | 'stroke' | 'strokeWidth'>> = {}
): LinePathPrimitive {
  return { kind: 'line-path', d, stroke, strokeWidth, ...extra };
}

function mirror(
  primitives: readonly SvgPrimitive[],
  extra: Partial<Omit<MirrorPrimitive, 'kind' | 'primitives'>> = {}
): MirrorPrimitive {
  return { kind: 'mirror', primitives, ...extra };
}

function antenna(
  x: number,
  y: number,
  endX: number,
  endY: number,
  part?: string
): readonly SvgPrimitive[] {
  const partOpt = part ? { part } : {};
  return [
    linePath(`M${x} ${y}L${endX} ${endY}`, 'metal', 3.8, partOpt),
    circle(endX, endY, 5, '@lamp', partOpt),
    circle(endX - 1.4, endY - 1.6, 1.6, 'highlight', { ...partOpt, heroOnly: true }),
  ];
}

function vents(x: number, y: number, count: number): readonly SvgPrimitive[] {
  const result: SvgPrimitive[] = [];
  for (let i = 0; i < count; i++) {
    result.push(rect(x + i * 6, y, 3, 5, 1.5, 'metal', { detail: true }));
  }
  return result;
}

function gleam(d: string): LinePathPrimitive {
  return linePath(d, 'highlight', 2.5, { opacity: 0.78, heroOnly: true, detail: true });
}

export const POCKET_BOT_BODY_IDS: readonly PocketBotBodyId[] = [
  'pip',
  'mox',
  'dot',
  'bit',
  'rover',
  'bell',
  'fin',
  'relay',
  'skiff',
  'bolt',
  'otto',
  'tug',
  'luma',
  'scout',
  'atlas',
  'rotor',
  'comet',
  'echo',
  'blink',
  'crab',
];

export const POCKET_BOT_BODIES: Readonly<Record<PocketBotBodyId, PocketBotBodyDefinition>> = {
  pip: {
    id: 'pip',
    name: 'Pip',
    defaultFinish: 'jade',
    description: 'Spring antenna · round screen',
    expression: 'round',
    pale: false,
    shell: [
      rect(19, 23, 62, 57, 20, '@case', { stroke: 'shadow', strokeWidth: 1.1 }),
      path('M19 60Q50 77 81 60V65Q81 80 62 80H38Q19 80 19 65Z', '@trim', {
        detail: true,
        flatOnly: true,
      }),
    ],
    face: { x: 26, y: 33, width: 48, height: 34, rx: 13 },
    backAccessories: [
      linePath('M50 23V12', 'shadow', 4, { part: 'antenna' }),
      circle(50, 10, 5, '@lamp', { part: 'antenna' }),
      circle(48.6, 8.5, 1.6, 'highlight', { part: 'antenna', heroOnly: true }),
      mirror([
        rect(11, 41, 12, 24, 5, '@trim'),
        linePath('M14 48V54', 'highlight', 1.6, { opacity: 0.75, heroOnly: true, detail: true }),
      ]),
    ],
    frontAccessories: [
      linePath('M23 39Q25 26 40 26H58', 'highlight', 2.2, {
        opacity: 0.85,
        heroOnly: true,
        detail: true,
      }),
      linePath('M33 28H49', 'light', 3, { flatOnly: true, detail: true }),
      linePath('M44 74H56', 'rim', 2.8, { detail: true }),
      mirror([circle(40, 74, 1.4, 'eyes', { detail: true, heroOnly: true })]),
    ],
    gesture: {
      part: 'antenna',
      preset: 'antenna-flex',
      origin: '50px 23px',
      summary: 'Spring antenna flexes on each landing',
    },
  },

  mox: {
    id: 'mox',
    name: 'Mox',
    defaultFinish: 'copper',
    description: 'Beveled casing · warm display',
    expression: 'round',
    pale: false,
    shell: [
      path('M22 18H78L89 38V72L72 86H28L11 72V38Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
      path('M22 18H78L85 31H15Z', 'light', { opacity: 0.28, flatOnly: true, detail: true }),
    ],
    face: { x: 22, y: 35, width: 56, height: 36, rx: 9 },
    backAccessories: [rect(38, 10, 24, 11, 4, '@trim', { part: 'top-cap' })],
    frontAccessories: [
      gleam('M20 27L24 21H51'),
      mirror([circle(17, 51, 2.6, '@lamp', { detail: true })]),
      ...vents(40, 76, 4),
    ],
    gesture: {
      part: 'top-cap',
      preset: 'cap-bob',
      origin: '50px 18px',
      summary: 'Top cap bobs in sync with the bounce',
    },
  },

  dot: {
    id: 'dot',
    name: 'Dot',
    defaultFinish: 'sky',
    description: 'Twin feelers · capsule shell',
    expression: 'round',
    pale: true,
    shell: [
      path('M12 53C12 31 31 24 50 24S88 31 88 53S68 82 50 82S12 75 12 53Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 22, y: 37, width: 56, height: 34, rx: 16 },
    backAccessories: [mirror(antenna(27, 33, 15, 17), { mirrorPart: 'feelers' })],
    frontAccessories: [gleam('M29 31Q39 26 51 27')],
    gesture: {
      part: 'feelers',
      preset: 'feeler-wiggle',
      origin: '27px 33px',
      summary: 'Twin feelers wiggle symmetrically',
    },
  },

  bit: {
    id: 'bit',
    name: 'Bit',
    defaultFinish: 'iris',
    description: 'Stackable chassis · pixel eyes',
    expression: 'square',
    pale: false,
    shell: [
      path('M13 35L26 22H74L87 35V72L74 84H26L13 72Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 21, y: 34, width: 58, height: 39, rx: 9 },
    backAccessories: [
      rect(34, 13, 32, 13, 5, '@trim'),
      circle(50, 18, 3, '@lamp', { detail: true }),
      mirror([rect(8, 46, 10, 16, 4, '@case', { stroke: 'shadow', strokeWidth: 0.9 })], {
        mirrorPart: 'ears',
      }),
    ],
    frontAccessories: [
      gleam('M18 35L28 25H40'),
      rect(41, 78, 18, 2, 1, 'highlight', { detail: true }),
    ],
    gesture: {
      part: 'ears',
      preset: 'ear-pop',
      origin: '18px 54px',
      summary: 'Side ear modules pop outward and back',
    },
  },

  rover: {
    id: 'rover',
    name: 'Rover',
    defaultFinish: 'honey',
    description: 'Tracked treads · whip antenna',
    expression: 'round',
    pale: false,
    shell: [
      path('M14 66V43Q14 27 32 27H68Q86 27 86 43V66L77 77H23Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 24, y: 36, width: 52, height: 32, rx: 10 },
    backAccessories: [
      mirror([
        rect(10, 65, 23, 21, 6, '@glass'),
        rect(13, 74, 17, 5, 2, '@trim', { detail: true }),
      ]),
      ...antenna(66, 30, 73, 14, 'antenna'),
    ],
    frontAccessories: [
      rect(11, 68, 78, 8, 4, '@trim'),
      mirror([rect(17, 70, 10, 3, 1.5, 'highlight', { detail: true })]),
      gleam('M22 35Q25 30 35 30'),
    ],
    gesture: {
      part: 'antenna',
      preset: 'antenna-whip',
      origin: '66px 30px',
      summary: 'Rear whip antenna sways with momentum',
    },
  },

  bell: {
    id: 'bell',
    name: 'Bell',
    defaultFinish: 'iris',
    description: 'Bell dome · swinging clapper',
    expression: 'smile',
    pale: false,
    shell: [
      path('M16 70Q22 65 23 39Q25 16 50 16Q75 16 77 39Q78 65 84 70L87 79H13Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 29, y: 35, width: 42, height: 33, rx: 15 },
    backAccessories: [circle(50, 15, 7, '@lamp'), circle(50, 80, 8, '@trim', { part: 'clapper' })],
    frontAccessories: [rect(11, 73, 78, 8, 4, '@trim'), gleam('M29 31Q34 21 46 20')],
    gesture: {
      part: 'clapper',
      preset: 'bell-swing',
      origin: '50px 73px',
      summary: 'Lower clapper swings like a ringing bell',
    },
  },

  fin: {
    id: 'fin',
    name: 'Fin',
    defaultFinish: 'jade',
    description: 'Dorsal crest · fanning side fins',
    expression: 'round',
    pale: false,
    shell: [
      path('M18 53Q18 24 50 24Q82 24 82 53Q82 78 50 84Q18 78 18 53Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 27, y: 37, width: 46, height: 33, rx: 12 },
    backAccessories: [
      mirror(
        [
          path('M25 43L4 29L9 61L24 70Z', '@trim'),
          path('M21 46L8 36L12 50Z', '@case', { detail: true }),
        ],
        { mirrorPart: 'side-fins' }
      ),
      path('M35 28Q45 10 63 9L58 28Z', '@trim'),
    ],
    frontAccessories: [gleam('M32 32Q39 27 48 27'), ...vents(43, 74, 3)],
    gesture: {
      part: 'side-fins',
      preset: 'fins-fan',
      origin: '25px 50px',
      summary: 'Side fins fan outward and tuck back in',
    },
  },

  relay: {
    id: 'relay',
    name: 'Relay',
    defaultFinish: 'sky',
    description: 'Tall transceiver · signal wand',
    expression: 'square',
    pale: false,
    shell: [
      path('M26 17H66L78 29V77L66 89H34L22 77V24Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 30, y: 31, width: 40, height: 37, rx: 6 },
    backAccessories: [
      ...antenna(32, 24, 26, 10, 'antenna'),
      mirror([rect(13, 40, 12, 25, 4, '@trim')]),
    ],
    frontAccessories: [
      gleam('M26 27V21H48'),
      rect(33, 74, 34, 7, 2, '@trim', { detail: true }),
      ...vents(39, 75, 3),
      circle(61, 77.5, 2, '@lamp', { detail: true }),
    ],
    gesture: {
      part: 'antenna',
      preset: 'dish-ping',
      origin: '32px 24px',
      summary: 'Signal wand rocks back and forth as it pings',
    },
  },

  skiff: {
    id: 'skiff',
    name: 'Skiff',
    defaultFinish: 'copper',
    description: 'Glass canopy · twin winglets',
    expression: 'lens',
    pale: false,
    shell: [
      path('M8 57L26 34Q50 25 74 34L92 57L82 72Q50 86 18 72Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 22, y: 38, width: 56, height: 30, rx: 14 },
    backAccessories: [
      path('M28 38Q30 12 50 12Q70 12 72 38Z', '@glass'),
      gleam('M36 24Q39 18 48 17'),
    ],
    frontAccessories: [
      mirror(
        [path('M8 50L22 59L12 68L4 60Z', '@trim'), circle(12, 59, 3, '@lamp', { detail: true })],
        { mirrorPart: 'thrusters' }
      ),
      gleam('M36 34L54 32'),
    ],
    gesture: {
      part: 'thrusters',
      preset: 'thruster-flare',
      origin: '18px 59px',
      summary: 'Winglet thrusters tilt outward on each pulse',
    },
  },

  bolt: {
    id: 'bolt',
    name: 'Bolt',
    defaultFinish: 'honey',
    description: 'Hexagonal armor · riveted brow',
    expression: 'square',
    pale: false,
    shell: [
      path('M48 9L81 23L90 56L70 83L50 91L30 83L10 56L19 23Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 24, y: 30, width: 52, height: 41, rx: 10 },
    backAccessories: [],
    frontAccessories: [
      path('M19 23L48 9L81 23L48 19Z', '@trim', { part: 'crest' }),
      gleam('M15 54L22 28'),
      mirror([circle(18, 54, 2.8, 'metal', { detail: true })]),
      ...vents(43, 76, 3),
    ],
    gesture: {
      part: 'crest',
      preset: 'crest-pulse',
      origin: '50px 18px',
      summary: 'Crown crest dips and pulses energetically',
    },
  },

  otto: {
    id: 'otto',
    name: 'Otto',
    defaultFinish: 'sky',
    description: 'Circular hull · twin lens eyes',
    expression: 'lens',
    pale: false,
    shell: [
      path('M14 50A36 36 0 1 1 86 50A36 36 0 1 1 14 50Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 25, y: 30, width: 50, height: 42, rx: 21 },
    backAccessories: [
      mirror([rect(7, 37, 15, 26, 7, '@trim'), rect(10, 41, 4, 14, 2, '@case', { detail: true })], {
        mirrorPart: 'ear-cups',
      }),
    ],
    frontAccessories: [gleam('M26 29Q33 19 49 17'), circle(50, 79, 3.6, '@lamp', { detail: true })],
    gesture: {
      part: 'ear-cups',
      preset: 'ear-tilt',
      origin: '18px 50px',
      summary: 'Side ear cups rock gently on their axle',
    },
  },

  tug: {
    id: 'tug',
    name: 'Tug',
    defaultFinish: 'jade',
    description: 'Utility carry-handle · sturdy feet',
    expression: 'square',
    pale: false,
    shell: [
      path('M20 25H80Q88 25 88 33V72Q88 80 80 80H20Q12 80 12 72V33Q12 25 20 25Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 22, y: 37, width: 56, height: 32, rx: 6 },
    backAccessories: [
      rect(30, 10, 40, 22, 7, '@trim', { part: 'handle' }),
      rect(36, 16, 28, 14, 4, '@light', { part: 'handle' }),
      mirror([rect(20, 76, 17, 10, 3, '@glass')]),
    ],
    frontAccessories: [
      gleam('M18 33Q18 29 25 29H51'),
      mirror([rect(9, 44, 10, 19, 3, '@trim')]),
      ...vents(40, 73, 4),
    ],
    gesture: {
      part: 'handle',
      preset: 'handle-rock',
      origin: '50px 25px',
      summary: 'Top carry handle rocks side to side',
    },
  },

  luma: {
    id: 'luma',
    name: 'Luma',
    defaultFinish: 'iris',
    description: 'Lantern pyramid · brow beacon',
    expression: 'round',
    pale: true,
    shell: [
      path('M50 9Q58 9 67 25L86 58Q95 79 72 83H28Q5 79 14 58L33 25Q42 9 50 9Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 26, y: 42, width: 48, height: 32, rx: 14 },
    backAccessories: [],
    frontAccessories: [
      gleam('M30 39L42 19'),
      circle(50, 29, 6, '@trim', { part: 'beacon' }),
      circle(50, 29, 3.5, '@lamp', { part: 'beacon' }),
      mirror([circle(20, 68, 2.4, 'highlight', { detail: true })]),
    ],
    gesture: {
      part: 'beacon',
      preset: 'beacon-glow',
      origin: '50px 29px',
      summary: 'Forehead beacon pulses smoothly',
    },
  },

  scout: {
    id: 'scout',
    name: 'Scout',
    defaultFinish: 'copper',
    description: 'Pointed ears · smiling screen',
    expression: 'smile',
    pale: false,
    shell: [
      path('M16 35L10 12L37 26Q50 22 63 26L90 12L84 35V63Q84 79 50 87Q16 79 16 63Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 24, y: 36, width: 52, height: 36, rx: 14 },
    backAccessories: [],
    frontAccessories: [
      mirror([path('M16 19L31 27L20 33Z', '@trim')], { mirrorPart: 'ears' }),
      mirror([gleam('M19 39V49')]),
      rect(42, 77, 16, 3, 1.5, 'metal', { detail: true }),
    ],
    gesture: {
      part: 'ears',
      preset: 'ear-perk',
      origin: '24px 28px',
      summary: 'Inner ear accents perk and twitch attentively',
    },
  },

  atlas: {
    id: 'atlas',
    name: 'Atlas',
    defaultFinish: 'honey',
    description: 'Hard-hat brim · crest ridge',
    expression: 'round',
    pale: false,
    shell: [
      path('M13 48Q13 14 50 14Q87 14 87 48L79 77L66 84H34L21 77Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 24, y: 42, width: 52, height: 32, rx: 9 },
    backAccessories: [],
    frontAccessories: [
      rect(7, 33, 86, 9, 4, '@trim', { part: 'visor-brim' }),
      rect(44, 11, 12, 25, 4, '@case', {
        stroke: 'shadow',
        strokeWidth: 0.9,
        part: 'visor-brim',
      }),
      gleam('M21 29Q27 19 38 18'),
      mirror([rect(14, 55, 7, 12, 2, 'metal', { detail: true })]),
    ],
    gesture: {
      part: 'visor-brim',
      preset: 'brim-nod',
      origin: '50px 36px',
      summary: 'Helmet brim gives a steady nod',
    },
  },

  rotor: {
    id: 'rotor',
    name: 'Rotor',
    defaultFinish: 'jade',
    description: 'Spinning rotor · landing skids',
    expression: 'round',
    pale: false,
    shell: [
      path('M17 52Q17 31 39 31H61Q83 31 83 52V63Q83 79 61 79H39Q17 79 17 63Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 26, y: 39, width: 48, height: 32, rx: 11 },
    backAccessories: [
      linePath('M50 32V18', 'metal', 5),
      mirror([path('M50 16L12 10Q4 10 9 19L50 20Z', '@trim')], { part: 'blades' }),
      circle(50, 17, 7, '@lamp'),
      mirror([linePath('M29 73L24 86H15M24 86H38', 'metal', 4)]),
    ],
    frontAccessories: [gleam('M24 43Q26 37 35 35')],
    gesture: {
      part: 'blades',
      preset: 'rotor-spin',
      origin: '50px 17px',
      summary: 'Rotor blades spin up and coast smoothly',
    },
  },

  comet: {
    id: 'comet',
    name: 'Comet',
    defaultFinish: 'copper',
    description: 'Rocket nosecone · swept fins',
    expression: 'square',
    pale: false,
    shell: [
      path('M24 40Q28 18 50 7Q72 18 76 40V73L64 82H36L24 73Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 30, y: 35, width: 40, height: 35, rx: 13 },
    backAccessories: [
      mirror([path('M25 49Q9 63 10 86L29 73Z', '@trim')], { mirrorPart: 'tail-fins' }),
      rect(37, 78, 26, 10, 3, '@glass'),
    ],
    frontAccessories: [
      path('M32 23Q38 13 50 7Q62 13 68 23Z', '@trim'),
      gleam('M32 32L36 25'),
      ...vents(43, 74, 3),
    ],
    gesture: {
      part: 'tail-fins',
      preset: 'tail-flutter',
      origin: '25px 62px',
      summary: 'Swept tail fins flutter as if lifting off',
    },
  },

  echo: {
    id: 'echo',
    name: 'Echo',
    defaultFinish: 'iris',
    description: 'Studio headphones · boom mic',
    expression: 'round',
    pale: true,
    shell: [
      path('M19 40C19 23 32 20 50 20S81 23 81 40V65Q81 81 50 81Q19 81 19 65Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 27, y: 36, width: 46, height: 35, rx: 17 },
    backAccessories: [
      mirror([
        circle(18, 45, 14, '@trim'),
        circle(18, 45, 10, '@case', { detail: true }),
        circle(18, 45, 5, '@glass', { detail: true }),
      ]),
      linePath('M20 40Q20 10 50 10Q80 10 80 40', 'metal', 5),
    ],
    frontAccessories: [
      gleam('M26 32Q31 24 47 24'),
      linePath('M84 47Q91 77 62 77', 'metal', 3, { part: 'boom' }),
      rect(54, 73, 13, 7, 3.5, '@glass', { part: 'boom' }),
    ],
    gesture: {
      part: 'boom',
      preset: 'boom-bounce',
      origin: '84px 47px',
      summary: 'Boom microphone bobs gently while speaking',
    },
  },

  blink: {
    id: 'blink',
    name: 'Blink',
    defaultFinish: 'sky',
    description: 'Wide visor · twin camera pods',
    expression: 'lens',
    pale: false,
    shell: [
      path('M12 37Q12 26 22 26H78Q88 26 88 37V64Q88 77 75 77H25Q12 77 12 64Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 19, y: 32, width: 62, height: 35, rx: 15 },
    backAccessories: [
      mirror(
        [
          path('M25 31L19 11L38 13L42 30Z', '@trim'),
          rect(23, 15, 11, 5, 2, '@lamp', { detail: true }),
        ],
        { mirrorPart: 'periscopes' }
      ),
    ],
    frontAccessories: [
      gleam('M21 29H55'),
      mirror([rect(18, 72, 14, 10, 4, '@trim')]),
      ...vents(43, 70, 3),
    ],
    gesture: {
      part: 'periscopes',
      preset: 'periscope-bob',
      origin: '30px 28px',
      summary: 'Top camera pods bob up and down',
    },
  },

  crab: {
    id: 'crab',
    name: 'Crab',
    defaultFinish: 'honey',
    description: 'Side pincers · four articulated legs',
    expression: 'smile',
    pale: false,
    shell: [
      path('M24 25L50 20L76 25L81 54L69 77H31L19 54Z', '@case', {
        stroke: 'shadow',
        strokeWidth: 1.1,
      }),
    ],
    face: { x: 27, y: 32, width: 46, height: 34, rx: 9 },
    backAccessories: [
      mirror([path('M26 41L15 48L8 36L4 50L13 63L26 58Z', '@trim')], { mirrorPart: 'claws' }),
      mirror([linePath('M36 69L25 83H19M43 70L39 85H34', 'metal', 5)]),
    ],
    frontAccessories: [
      gleam('M27 29L47 24'),
      mirror([circle(24, 51, 2, '@lamp', { detail: true })]),
      ...vents(43, 70, 3),
    ],
    gesture: {
      part: 'claws',
      preset: 'claw-snip',
      origin: '24px 50px',
      summary: 'Side pincers lift and snip outward',
    },
  },
};

export function isPocketBotBodyId(value: string): value is PocketBotBodyId {
  return Object.prototype.hasOwnProperty.call(POCKET_BOT_BODIES, value);
}

export function getPocketBotBody(id: string | undefined): PocketBotBodyDefinition {
  if (id && isPocketBotBodyId(id)) {
    return POCKET_BOT_BODIES[id];
  }
  return POCKET_BOT_BODIES.pip;
}
