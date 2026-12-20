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
 * Shared declarative types for the Scion agent avatar renderer and built-in
 * avatar families. Structured so future portable packs can map onto the same
 * vector primitive and named-part gesture model without executable payloads.
 */

export type AvatarFamilyId = string;

export type PocketBotFinishId = 'jade' | 'copper' | 'sky' | 'iris' | 'honey';

export type AvatarPaletteId = string;

export type AvatarBodyId = string;

export type PocketBotBodyId =
  | 'pip'
  | 'mox'
  | 'dot'
  | 'bit'
  | 'rover'
  | 'bell'
  | 'fin'
  | 'relay'
  | 'skiff'
  | 'bolt'
  | 'otto'
  | 'tug'
  | 'luma'
  | 'scout'
  | 'atlas'
  | 'rotor'
  | 'comet'
  | 'echo'
  | 'blink'
  | 'crab';

/**
 * The six rail states defined by the Scion avatar motion contract.
 */
export type AvatarRailState = 'static' | 'idle' | 'active' | 'suspended' | 'waiting' | 'error';

/**
 * Rendering variant derived from the same named-layer geometry:
 * - `flat`: clean flat fills for rail, list, graph, message history, and dense rows.
 * - `shaded`: layered gradients, bezel lip, glass reflections, and specular gleams for heroes.
 */
export type AvatarVariant = 'flat' | 'shaded';

/**
 * Standard Scion UI placements that resolve to a default variant and density.
 */
export type AvatarPlacement =
  | 'hero'
  | 'conversation'
  | 'rail'
  | 'message'
  | 'list'
  | 'graph'
  | 'dense';

/**
 * Eye/face expression style for a Pocket Bot body.
 */
export type PocketBotExpression = 'round' | 'square' | 'smile' | 'lens';

/**
 * Paint references resolved by the renderer against the active finish palette
 * and variant (`@*` keys resolve to instance-scoped linearGradients in shaded
 * mode and clean flat palette colors in flat mode).
 */
export type PaintRef =
  | '@case'
  | '@trim'
  | '@glass'
  | '@light'
  | '@lamp'
  | 'light'
  | 'enamel'
  | 'shadow'
  | 'rim'
  | 'eyes'
  | 'metal'
  | 'lamp'
  | 'highlight';

/**
 * Single stop in an optional custom palette linearGradient override.
 */
export interface AvatarGradientStop {
  readonly offset: number;
  readonly color: string;
  readonly opacity?: number;
}

/**
 * Palette role values for a single finish (built-in or portable pack).
 */
export interface AvatarFinishPalette {
  readonly id: AvatarPaletteId;
  readonly label: string;
  /** Light specular enamel highlight. */
  readonly light: string;
  /** Primary chassis enamel fill. */
  readonly enamel: string;
  /** Secondary chassis / outline shadow tone. */
  readonly shadow: string;
  /** Deep rim / gasket / pale-screen pupil tone. */
  readonly rim: string;
  /** Display phosphor eye/mouth glow tone. */
  readonly eyes: string;
  /** Optional custom gradient stops keyed by role (`case`, `trim`, `glass`, `light`, `lamp`). */
  readonly gradients?: Readonly<Record<string, readonly AvatarGradientStop[]>>;
}

/**
 * Named character-specific gesture presets layered on top of the shared
 * active bounce/slide loop and bound to a named accessory part.
 */
export type AvatarGesturePreset =
  | 'antenna-flex'
  | 'cap-bob'
  | 'feeler-wiggle'
  | 'ear-pop'
  | 'antenna-whip'
  | 'bell-swing'
  | 'fins-fan'
  | 'dish-ping'
  | 'thruster-flare'
  | 'crest-pulse'
  | 'ear-tilt'
  | 'handle-rock'
  | 'beacon-glow'
  | 'ear-perk'
  | 'brim-nod'
  | 'rotor-spin'
  | 'tail-flutter'
  | 'boom-bounce'
  | 'periscope-bob'
  | 'claw-snip';

interface PrimitiveFlags {
  /** Omitted on compact / dense surfaces (<= 20 px) to keep silhouettes legible. */
  readonly detail?: boolean;
  /** Rendered only in shaded (hero) variant. */
  readonly heroOnly?: boolean;
  /** Rendered only in flat variant. */
  readonly flatOnly?: boolean;
  /** Optional named part identifier for gesture binding or semantic grouping. */
  readonly part?: string;
}

export interface PathPrimitive extends PrimitiveFlags {
  readonly kind: 'path';
  readonly d: string;
  readonly fill: PaintRef | 'none';
  readonly stroke?: PaintRef;
  readonly strokeWidth?: number;
  readonly opacity?: number;
}

export interface RectPrimitive extends PrimitiveFlags {
  readonly kind: 'rect';
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
  readonly rx: number;
  readonly fill: PaintRef | 'none';
  readonly stroke?: PaintRef;
  readonly strokeWidth?: number;
  readonly opacity?: number;
}

export interface CirclePrimitive extends PrimitiveFlags {
  readonly kind: 'circle';
  readonly cx: number;
  readonly cy: number;
  readonly r: number;
  readonly fill: PaintRef | 'none';
  readonly stroke?: PaintRef;
  readonly strokeWidth?: number;
  readonly opacity?: number;
}

export interface LinePathPrimitive extends PrimitiveFlags {
  readonly kind: 'line-path';
  readonly d: string;
  readonly stroke: PaintRef;
  readonly strokeWidth: number;
  readonly opacity?: number;
}

export interface MirrorPrimitive extends PrimitiveFlags {
  readonly kind: 'mirror';
  readonly primitives: readonly SvgPrimitive[];
  /**
   * When set, each mirrored half is wrapped individually in a gesture/part
   * group so left and right halves animate symmetrically (e.g., fins fanning
   * outward or claws snipping). Use `part` instead when the whole mirrored pair
   * should transform around a shared center axis (e.g., Rotor's blades).
   */
  readonly mirrorPart?: string;
}

export type SvgPrimitive =
  | PathPrimitive
  | RectPrimitive
  | CirclePrimitive
  | LinePathPrimitive
  | MirrorPrimitive;

/**
 * Display/screen geometry from which the renderer builds the flat or shaded
 * face panel, eyes, and expression mouth. When `panel === 'none'`, the visor
 * frame is omitted and eyes/mouth are anchored directly to this box using
 * `pigment` (or contrast-safe default).
 */
export interface PocketBotFaceGeometry {
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
  readonly rx: number;
  readonly panel?: 'visor' | 'none';
  readonly pigment?: PaintRef;
}

/**
 * Binding between a body's named accessory part and its active-state gesture.
 */
export interface PocketBotGestureBinding {
  readonly part: string;
  readonly preset: AvatarGesturePreset;
  /** SVG transform-origin in 100-unit viewBox coordinates (e.g. "50px 23px"). */
  readonly origin: string;
  readonly summary: string;
}

/**
 * Complete declarative definition of one avatar body (built-in or portable pack).
 */
export interface PocketBotBodyDefinition {
  readonly id: AvatarBodyId;
  readonly name: string;
  readonly defaultFinish: AvatarPaletteId;
  readonly description: string;
  readonly expression: PocketBotExpression;
  /** True when the bot uses a light display panel with dark eyes (Dot, Luma, Echo). */
  readonly pale: boolean;
  /** Main chassis silhouette drawn in the shared 100×100 coordinate space. */
  readonly shell: readonly SvgPrimitive[];
  /** Display screen bounds driving flat/shaded screen and eyes/mouth placement. */
  readonly face: PocketBotFaceGeometry;
  /** Accessories drawn behind the main shell (antennae, fins, ears, treads, blades). */
  readonly backAccessories: readonly SvgPrimitive[];
  /** Accessories drawn in front of the shell and face (gleams, vents, visors, lamps). */
  readonly frontAccessories: readonly SvgPrimitive[];
  /** Optional hero-only highlight/reflection layers rendered only in shaded mode. */
  readonly heroLayers?: readonly SvgPrimitive[];
  /** Optional character-specific gesture active during the `active` rail state. */
  readonly gesture?: PocketBotGestureBinding;
}

/**
 * Resolved avatar assignment record suitable for local fixtures and
 * Hub-provided agent avatar metadata.
 */
export interface AgentAvatarAssignment {
  readonly family: AvatarFamilyId;
  readonly version?: string;
  readonly body: AvatarBodyId;
  readonly finish: AvatarPaletteId;
  readonly manifest?: unknown;
}
