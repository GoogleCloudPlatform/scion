# Scion Avatar Pack Manifest Reference (`format_version: 1`)

This reference documents the exact declarative JSON schema accepted by
`pkg/hub/avatars/manifest.go`, `web/src/components/shared/avatars/manifest.ts`,
and `scripts/validate-pack.mjs`. Unknown fields at any object level are
rejected.

## Top-Level Manifest Object

| Field | Type | Required | Constraints |
|---|---|---|---|
| `format_version` | integer | Yes | Must be `1` |
| `pack_id` | string | Yes | Slug `^[a-z0-9][a-z0-9-]{0,63}$`. Reserved for imports: `off`, `mix`, `auto`, `default`, `none`, `pocket-bots` |
| `content_version` | string | Yes | `^[0-9]+(\.[0-9]+){0,2}(-[a-z0-9][a-z0-9.-]{0,31})?$` (e.g. `"1"`, `"1.0.0"`, `"1.2.0-beta.1"`) |
| `kind` | string | No | `"family"` (default when omitted) or `"portrait"` |
| `display_name` | string | Yes | 1–80 Unicode characters, safe text |
| `description` | string | No | 0–512 Unicode characters, safe text |
| `author` | string | Yes | 1–120 Unicode characters, safe text |
| `license` | string | Yes | 1–120 Unicode characters, safe text |
| `credits` | string | No | 0–512 Unicode characters, safe text |
| `palettes` | array | Yes | 1–32 palette objects (`portrait` requires **exact** length 1) |
| `bodies` | array | Yes | 1–64 body objects (`portrait` requires **exact** length 1) |

## Palette Object (`palettes[]`)

| Field | Type | Required | Constraints |
|---|---|---|---|
| `id` | string | Yes | Unique slug `^[a-z0-9][a-z0-9-]{0,63}$` |
| `label` | string | Yes | 1–80 Unicode characters, safe text |
| `light` | string | Yes | `#RRGGBB` hex color |
| `enamel` | string | Yes | `#RRGGBB` hex color |
| `shadow` | string | Yes | `#RRGGBB` hex color |
| `rim` | string | Yes | `#RRGGBB` hex color |
| `eyes` | string | Yes | `#RRGGBB` hex color |
| `gradients` | object | No | Optional map of role (`case`, `trim`, `glass`, `light`, `lamp`) → array of 2–8 gradient stop objects |

### Gradient Stop Object (`palettes[].gradients.<role>[]`)

| Field | Type | Required | Constraints |
|---|---|---|---|
| `offset` | number | Yes | Finite number in `[0, 1]`, non-decreasing within the array |
| `color` | string | Yes | `#RRGGBB` hex color |
| `opacity` | number | No | Finite number in `[0, 1]` |

## Body Object (`bodies[]`)

| Field | Type | Required | Constraints |
|---|---|---|---|
| `id` | string | Yes | Unique slug `^[a-z0-9][a-z0-9-]{0,63}$` |
| `name` | string | Yes | 1–80 Unicode characters, safe text |
| `default_palette` | string | Yes | Must match an `id` in `palettes[]` |
| `description` | string | No | 0–512 Unicode characters, safe text |
| `expression` | string | Yes | One of `"round"`, `"square"`, `"smile"`, `"lens"` |
| `pale` | boolean | No | When `true`, visor screen uses `@light` and default eye pigment uses `rim` |
| `face` | object | Yes | Face geometry object (below) |
| `shell` | array | Yes | Non-empty array of primitive objects |
| `back_accessories` | array | No | Array of primitive objects painted behind `shell` |
| `front_accessories` | array | No | Array of primitive objects painted in front of `face`/eyes |
| `hero_layers` | array | No | Array of primitive objects painted only in shaded hero/conversation mode (conversation headers animate; tag primitives with a gesture `part` if they should move with an animated accessory) |
| `gesture` | object | No | Optional active-state gesture binding (below) |

Total primitives per body (counting every primitive across `shell`,
`back_accessories`, `front_accessories`, `hero_layers`, and nested `mirror`
children) must not exceed **256**.

## Face Geometry Object (`bodies[].face`)

| Field | Type | Required | Constraints |
|---|---|---|---|
| `x`, `y` | number | Yes | Finite numbers in `[0, 100]` |
| `width`, `height` | number | Yes | Finite numbers in `[1, 100]`; `x + width <= 100` and `y + height <= 100` |
| `rx` | number | Yes | Finite number in `[0, 50]` |
| `panel` | string | No | `"visor"` (default when omitted) or `"none"` (omits screen box) |
| `pigment` | string | No | Allowed paint ref overriding eye/mouth color (resolved as a flat paint token; useful with `panel: "none"`) |

**Face & expression rendering notes:**
- **Horizontal centering:** Eyes (`x = 50 ± face.width * 0.222`) and mouth (`x = 45..55`) are always centered on `x = 50` regardless of `face.x`. `face.x` only positions the visor rectangle when `panel: "visor"` (keep `face.x = 50 - face.width / 2` so the visor frames the eyes symmetrically). Vertical placement uses `face.y` and `face.height` (`ey = y + height * 0.45`, `mouthY = y + height * 0.73`).
- **`expression: "lens"` pupil color:** The outer iris (`r = 6.7`, or `7.1` in `active`) uses `face.pigment` (or `palette.rim` when `pale: true`, else `palette.eyes`), while the **inner pupil (`r = 3.9`) is hardcoded to `palette.rim`** (with a `highlight` glint at non-compact sizes). With `panel: "none"`, setting `pigment: "rim"` produces a solid circle; use `"highlight"` or `"light"` (or `"eyes"`) for `pigment` instead.

## Primitive Object

Common optional fields on all primitives:
- `detail` (boolean): omitted at compact sizes (`<= 20 px`)
- `hero_only` (boolean): rendered only in shaded mode
- `flat_only` (boolean): rendered only in flat mode
- `part` (slug): groups consecutive siblings with the same `part` for gesture binding
- `mirror_part` (slug): on `"mirror"` primitives, binds each mirrored half to a gesture
- `opacity` (number in `[0, 1]`)
- `stroke_width` (number in `[0, 20]`; `[0.1, 20]` required for `"line-path"`)

| `kind` | Required fields | Optional paint/geometry fields |
|---|---|---|
| `"path"` | `d` (starts with `M`/`m`, `<= 4096` bytes, safe SVG path grammar), `fill` (paint ref or `"none"`) | `stroke`, `stroke_width`, `opacity` |
| `"rect"` | `x`, `y` (`[-200, 300]`), `width`, `height` (`[0, 300]`), `rx` (`[0, 150]`), `fill` | `stroke`, `stroke_width`, `opacity` |
| `"circle"` | `cx`, `cy` (`[-200, 300]`), `r` (`[0, 150]`), `fill` | `stroke`, `stroke_width`, `opacity` |
| `"line-path"` | `d` (starts with `M`/`m`), `stroke` (paint ref), `stroke_width` (`[0.1, 20]`) | `opacity` |
| `"mirror"` | `primitives` (non-empty child array, nesting depth `<= 3`) | `mirror_part` |

## Allowed Paint References

| Token | Flat mode | Shaded mode |
|---|---|---|
| `@case` | `palette.enamel` | `linearGradient` (`case`: `light → enamel → enamel → shadow → rim`, or custom) |
| `@trim` | `palette.shadow` | `linearGradient` (`trim`: `enamel → shadow → rim`, or custom) |
| `@glass` | `#263a50` | `linearGradient` (`glass`: `#577181 → #263a50 → #121f34`, or custom) |
| `@light` | `#e6f4f8` | `linearGradient` (`light`: `#fffdf1 → #d5edf6 → #92bbd1`, or custom) |
| `@lamp` | `#ffc65a` | `linearGradient` (`lamp`: `#fff6bd → #ffc65a → #de702b`, or custom) |
| `light` | `palette.light` | `palette.light` |
| `enamel` | `palette.enamel` | `palette.enamel` |
| `shadow` | `palette.shadow` | `palette.shadow` |
| `rim` | `palette.rim` | `palette.rim` |
| `eyes` | `palette.eyes` | `palette.eyes` |
| `metal` | `#657e99` | `#657e99` |
| `lamp` | `#ffc65a` | `#ffc65a` |
| `highlight` | `#fffdf1` | `#fffdf1` |
| `none` | `none` (`fill` only) | `none` (`fill` only) |

## Gesture Binding Object (`bodies[].gesture`)

| Field | Type | Required | Constraints |
|---|---|---|---|
| `part` | string | Yes | Slug matching a `part` or `mirror_part` that survives flat rail rendering (not solely `hero_only`, `detail`, or inside `hero_layers`; additional `hero_only`/`hero_layers` primitives may share the same `part` to move with it in animated shaded conversation headers) |
| `preset` | string | Yes | One of the 20 allowlisted presets below |
| `origin` | string | Yes | `"<x>px <y>px"` with `x, y ∈ [-100, 200]` |
| `summary` | string | No | 0–512 Unicode characters, safe text |

### Allowlisted Gesture Presets

All presets run only during `state: "active"` (in both flat 36 px rail and shaded conversation headers). For `mirror_part` gestures, the mirrored half runs inside `translate(100 0) scale(-1 1)`, so rotations and horizontal translations mirror symmetrically around `x = 50`.

#### Top / vertical presets

| Preset | Period | Motion (`0%/100%` ↔ `50%`) | `origin` expectation |
|---|---|---|---|
| `antenna-flex` | `0.5s` | Rotate `-8°` + `scaleY(0.94)` ↔ `+8°` + `scaleY(1.04)` | Base of stem where it joins the shell |
| `cap-bob` | `0.5s` | Vertical bob `translateY(0)` ↔ `translateY(-2.4px)` | Translation only (`origin` has no effect) |
| `feeler-wiggle` | `1s` | Symmetric rock `rotate(-7°)` ↔ `rotate(+7°)` | Base/root of the feeler |
| `antenna-whip` | `1s` | Asymmetric whip `rotate(-9°)` ↔ `rotate(+7°)` | Base of the antenna |
| `bell-swing` | `1s` | Wide pendulum `rotate(-10°)` ↔ `rotate(+10°)` | Top hinge or mount point |
| `dish-ping` | `1s` | Dish tilt `rotate(-8°)` ↔ `rotate(+8°)` | Dish pivot joint |
| `crest-pulse` | `0.5s` | Lift + scale `translateY(0) scale(1)` ↔ `translateY(-1.5px) scale(1.03)` | Crest center or base |
| `handle-rock` | `1s` | Gentle rock `rotate(-5°)` ↔ `rotate(+5°)` | Handle center or mount baseline |
| `beacon-glow` | `1s` | Scale + opacity pulse `scale(0.95) / 0.9` ↔ `scale(1.12) / 1.0` | Center of the beacon/lamp |
| `brim-nod` | `0.5s` | Downward nod `translateY(0)` ↔ `translateY(+1.6px)` | Translation only (`origin` has no effect) |
| `rotor-spin` | `1s` | Horizontal spin foreshortening `scaleX(1 → 0.18 → 1 → 0.24 → 0.94 → 1)` | Rotor shaft center (`x = 50` for centered blades) |
| `periscope-bob` | `0.5s` | Vertical upward pop `translateY(0)` ↔ `translateY(-2.2px)` | Translation only (`origin` has no effect) |

#### Side / paired presets (often used on `mirror_part`)

| Preset | Period | Motion (`0%/100%` ↔ `50%`) | `origin` expectation |
|---|---|---|---|
| `ear-pop` | `0.5s` | Outward horizontal pop `translateX(0)` ↔ `translateX(-2px)` | Translation only (`origin` has no effect) |
| `fins-fan` | `0.5s` | Outward fanning sweep `rotate(+4°)` ↔ `rotate(-9°)` | Inner hinge where fin meets the shell |
| `thruster-flare` | `0.5s` | Angled flare tilt `rotate(+3°)` ↔ `rotate(-7°)` | Thruster mount point |
| `ear-tilt` | `1s` | Symmetric rock `rotate(-6°)` ↔ `rotate(+6°)` | Ear base joint |
| `ear-perk` | `0.5s` | Upward perk + tilt `translateY(0) rotate(0°)` ↔ `translateY(-1.8px) rotate(-4°)` | Ear root |
| `tail-flutter` | `0.5s` | Brisk flutter sweep `rotate(+3°)` ↔ `rotate(-7°)` | Tail or appendage root |
| `boom-bounce` | `0.5s` | One-sided bounce `rotate(0°)` ↔ `rotate(-6°)` | Arm or boom hinge |
| `claw-snip` | `0.5s` | Brisk snapping rotation `rotate(+4°)` ↔ `rotate(-9°)` | Claw or pincer pivot |

## Hard Limits & Forbidden Tokens

- **Max manifest size:** 512 KiB (524,288 bytes), valid UTF-8, no NUL bytes, no
  C0/C1 control characters.
- **Forbidden substrings (case-insensitive):** `<script`, `</script`,
  `<foreignobject`, `<iframe`, `<object`, `<embed`, `<svg`, `<style`, `<link`,
  `<use`, `<!entity`, `<!doctype`, `javascript:`, `vbscript:`, `data:`,
  `http://`, `https://`, `file://`, `ftp://`, `//`, `url(`, `expression(`,
  `@import`, `xlink:href`, `href=`, inline event handlers (`on...=`), and event
  tokens (`onload`, `onclick`, `onerror`, etc.).

## Minimal Valid Family Example

```json
{
  "format_version": 1,
  "pack_id": "window-garden",
  "content_version": "1.0.0",
  "kind": "family",
  "display_name": "Window Garden",
  "description": "Potted botanical companions.",
  "author": "Scion Studio",
  "license": "Apache-2.0",
  "credits": "Original declarative vector geometry.",
  "palettes": [
    {
      "id": "sage",
      "label": "Sage",
      "light": "#d8f3dc",
      "enamel": "#52b788",
      "shadow": "#2d6a4f",
      "rim": "#1b4332",
      "eyes": "#e9f5db"
    }
  ],
  "bodies": [
    {
      "id": "sprout-pot",
      "name": "Sprout Pot",
      "default_palette": "sage",
      "description": "Rounded planter with swaying sprout",
      "expression": "smile",
      "face": {
        "x": 28,
        "y": 44,
        "width": 44,
        "height": 26,
        "rx": 10,
        "panel": "none",
        "pigment": "rim"
      },
      "back_accessories": [
        {
          "kind": "line-path",
          "part": "sprout",
          "d": "M50 30Q52 16 50 10",
          "stroke": "shadow",
          "stroke_width": 4
        },
        {
          "kind": "circle",
          "part": "sprout",
          "cx": 50,
          "cy": 10,
          "r": 5,
          "fill": "light"
        }
      ],
      "shell": [
        {
          "kind": "rect",
          "x": 22,
          "y": 30,
          "width": 56,
          "height": 52,
          "rx": 16,
          "fill": "@case",
          "stroke": "shadow",
          "stroke_width": 1.2
        }
      ],
      "gesture": {
        "part": "sprout",
        "preset": "antenna-flex",
        "origin": "50px 30px",
        "summary": "Sprout sways on landing"
      }
    }
  ]
}
```
