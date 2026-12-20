---
name: avatar-family
description: >-
  Opt-in authoring workflow for creating portable Scion agent avatar family
  packs and template portraits (format_version: 1). Covers collecting the
  motif, palette constraints, and provenance; authoring declarative layered SVG
  bodies with safe primitives and allowlisted active gestures; validating packs
  locally with scripts/validate-pack.mjs; generating shaded hero, 16/28 px
  collision, and six-state motion review sheets with scripts/render-preview.mjs;
  and explicit Hub admin staging/installation or template pinning.
---

# Authoring Portable Scion Avatar Packs (`avatar-family`)

This is an **opt-in** skill for agents tasked with designing and building new
portable Scion avatar family packs (`kind: "family"`) or single template
portraits (`kind: "portrait"`). Standard Scion agents do not need this skill to
receive or display avatars.

Read `references/manifest-schema.md` alongside this guide for the complete
field-by-field `format_version: 1` contract, paint token table, allowlisted
gesture presets, and minimal valid examples.

## Core Design Contract

- **One geometry, two variants:** Every body is authored once in a `100 × 100`
  viewBox (`0 0 100 100`). Scion's renderer derives both **shaded** portraits
  (88 px hero, 56/40 px conversation headers) and **flat** portraits (35 px
  messages, 28 px chat rail, 24 px list, 20 px graph, 16 px dense rows) from
  the same declarative layers.
- **Transparent backgrounds & motion margins:** Never draw a full-bleed
  background box. Keep primary silhouettes roughly inside `x ∈ [10, 90]`,
  `y ∈ [8, 90]` so 28 px rail motion (`-8 -8 116 116` viewBox) never clips.
- **Recognizable at 16 px and 88 px:** Distinct outer silhouettes matter more
  than fine interior detail. Mark small accents with `"detail": true` so they
  automatically drop at compact sizes (`<= 20 px`), and reserve highlights or
  shading accents for `"hero_only": true` or `hero_layers`.
- **Declarative & zero-script:** Packs contain only JSON declarative vector
  primitives, palette hex colors, local semantic paint references, and
  allowlisted motion preset bindings. The Hub and browser unconditionally
  reject raw `<svg>` markup, scripts, event handlers, and remote URLs.

---

## Step 1 — Collect Brief & Provenance

Before writing geometry, establish and record:

1. **Motif & family identity:**
   - Choose a lowercase hyphenated `pack_id` matching `^[a-z0-9][a-z0-9-]{0,63}$`.
   - Avoid reserved IDs: `off`, `mix`, `auto`, `default`, `none`, `pocket-bots`.
   - Pick a `display_name`, concise `description`, and `content_version` (e.g. `"1.0.0"`).
2. **Target body count:**
   - For a full `family` pack, target **12–20 distinct silhouettes** (hard cap:
     64). Aim for varied head shapes, top silhouettes (ears, horns, stems, hats,
     antennae, handles), and side appendages so pairs remain distinguishable at
     16 px and 28 px.
   - For a single template-bundled `portrait`, define **exactly 1 body and 1
     palette** with `"kind": "portrait"`.
3. **Palette constraints:**
   - Author **5 curated finishes** (recommended for families; hard cap: 32)
     that work across **every** body on both light (`#ffffff`) and dark
     (`#111827`) Scion surfaces.
   - Each palette defines 5 `#RRGGBB` semantic roles:
     - `light`: specular highlight / top rim tint
     - `enamel`: primary flat body fill & gradient midtone
     - `shadow`: secondary trim, undersides, and flat stroke contrast
     - `rim`: deepest outline / visor bezel / dark-pigment eye contrast
     - `eyes`: bright eye/mouth glow on dark visor panels
   - Ensure strong contrast between `enamel` and both light and dark page
     surfaces (target `>= 3:1` enamel contrast on both `#ffffff` and `#111827`),
     and between `eyes` (or `face.pigment`) and the face background.
4. **Artwork provenance:**
   - Record `author`, `license` (e.g. `"Apache-2.0"`, `"CC-BY-4.0"`), and
     `credits`.
   - Author **original vector geometry only** — do not copy, trace, or embed
     third-party copyrighted characters or external assets.

---

## Step 2 — Author Declarative Layered Bodies

Write the pack manifest as a single UTF-8 JSON file conforming to
`format_version: 1` (see `references/manifest-schema.md` for every field).

### Top-level structure

```json
{
  "format_version": 1,
  "pack_id": "my-family",
  "content_version": "1.0.0",
  "kind": "family",
  "display_name": "My Family",
  "description": "Short summary of the silhouette family.",
  "author": "Author Name",
  "license": "Apache-2.0",
  "credits": "Original vector geometry created for Scion.",
  "palettes": [ ... ],
  "bodies": [ ... ]
}
```

### Layering order (back to front)

For each entry in `bodies`, the renderer paints layers in this exact order:

1. `back_accessories` (optional) — ears, fins, antennae, stems, handles, tails
2. `shell` (**required**, at least 1 primitive) — primary body silhouette
3. `face` (**required**) — bounding box `{ x, y, width, height, rx }`:
   - `panel: "visor"` (default when omitted): renders a recessed display screen
     (`@glass`, or `@light` when `pale: true`) with shaded bezel/gloss.
   - `panel: "none"`: omits the visor rectangle so eyes and mouth sit directly
     on the shell; pair with `pigment` (e.g. `"rim"` or `"shadow"`) for crisp
     contrast against `enamel`.
4. Eyes & mouth — generated automatically by the renderer from `face` bounds,
   `expression` (`"round"`, `"square"`, `"smile"`, or `"lens"`), and live rail
   state (alert eyes in `active`, closed eyes in `suspended`, flat mouth in
   `error`).
5. `front_accessories` (optional) — forehead crests, collar lines, specular
   arcs, cheek details
6. `hero_layers` (optional) — rendered **only** in shaded hero/conversation
   mode (never in flat or 28 px rail mode)

### Declarative primitives

Every layer array contains primitives of 5 allowed `kind` values:

- `"path"`: `d` (SVG path data starting with `M`/`m`, `<= 4096` bytes), `fill`
  (paint ref or `"none"`), optional `stroke`, `stroke_width`, `opacity`
- `"rect"`: `x`, `y`, `width`, `height`, `rx`, `fill`, optional `stroke`,
  `stroke_width`, `opacity`
- `"circle"`: `cx`, `cy`, `r`, `fill`, optional `stroke`, `stroke_width`,
  `opacity`
- `"line-path"`: `d`, `stroke`, `stroke_width` (`0.1`–`20`), optional `opacity`
  (always rendered with `fill="none"`, round caps/joins)
- `"mirror"`: `primitives` (non-empty child array, max nesting depth `3`),
  optional `mirror_part` — renders children once as authored and once mirrored
  across `x = 50` (`translate(100 0) scale(-1 1)`)

Any primitive may also set:
- `"detail": true` — omitted at compact sizes (`<= 20 px`, e.g. 16 px dense rows)
- `"hero_only": true` — rendered only in shaded mode
- `"flat_only": true` — rendered only in flat mode
- `"part": "<slug>"` — binds consecutive primitives with the same `part` into a
  named `<g>` for character-specific active motion

### Optional per-body `gesture`

To give a body a recognizable secondary action during the `active` rail state,
add:

```json
"gesture": {
  "part": "sprout",
  "preset": "antenna-flex",
  "origin": "50px 26px",
  "summary": "Sprout sways on each landing"
}
```

- `part` **must** match a `part` or `mirror_part` that **survives flat 28 px
  rail rendering** — it cannot be marked `hero_only: true`, marked
  `detail: true`, or placed inside `hero_layers`.
- `preset` must be one of the 20 renderer-owned presets listed in
  `references/manifest-schema.md`.
- `origin` must be `"<x>px <y>px"` in viewBox coordinates (typically the pivot
  joint where the accessory meets the shell).
- `gesture` may be omitted (`null` or absent); the body still uses the shared
  `active` bounce/slide/glance baseline.

### Strict safety & size limits

- Total JSON file size: **`<= 512 KiB`** (524,288 bytes), valid UTF-8, no NUL
  bytes, no control characters, no unknown fields.
- Caps: `<= 64` bodies, `<= 32` palettes, `<= 256` primitives per body, mirror
  nesting depth `<= 3`, optional custom gradients `2–8` stops per role
  (`case`, `trim`, `glass`, `light`, `lamp`) with non-decreasing `offset ∈ [0, 1]`.
- Forbidden everywhere in raw bytes: `<script`, `<svg`, `<style`, `<foreignobject`,
  `<iframe`, `<object`, `<embed`, `<link`, `<use`, `<!doctype`, `<!entity`,
  `javascript:`, `vbscript:`, `data:`, `http://`, `https://`, `file://`,
  `ftp://`, `//`, `url(`, `expression(`, `@import`, `xlink:href`, `href=`, and
  event handler names (`onclick=`, `onload`, etc.).

---

## Step 3 — Validate the Pack Locally

Run the zero-dependency validator script before previewing or sharing:

```bash
node extra-skills/avatar-family/scripts/validate-pack.mjs <pack.json>
```

Useful flags:
- `--portrait` — enforce `kind: "portrait"` with exactly 1 body and 1 palette
- `--allow-builtin` — allow the reserved `pocket-bots` pack ID when validating
  the built-in reference manifest (`pkg/hub/avatars/pocket_bots_manifest.json`)
- `--json` — emit a structured JSON validation report

Fix every reported `path [code]: message` issue until the validator exits `0`.

---

## Step 4 — Generate Visual Review Sheets

Generate a self-contained HTML inspection bundle:

```bash
node extra-skills/avatar-family/scripts/render-preview.mjs <pack.json> <out-dir>
```

This writes `<out-dir>/index.html` (zero external dependencies, zero `<script>`
tags, strictly escaped metadata) containing three review sheets:

1. **Shaded Hero Sheet (88 px):** Every body across every palette on both light
   and dark surfaces. Check gradient contrast, visor/face legibility, and
   transparent edges.
2. **Compact Collision Review (16 px & 28 px):** Full bodies × palettes matrix
   on light and dark surfaces. Scan rows and columns for look-alike pairs and
   refine silhouettes that collapse at 16 px.
3. **Six-State Motion Preview (28 px):** Every body across `static`, `idle`,
   `active`, `suspended`, `waiting`, and `error` with rail viewBox
   (`-8 -8 116 116`) and per-body active gestures. Confirm gestures stay inside
   avatar bounds and remain legible alongside the shared cadence and error badge.

Iterate on geometry, palettes, and gestures until all three sheets pass visual
review, re-running `validate-pack.mjs` and `render-preview.mjs` after each edit.

---

## Step 5 — Explicit Hub Installation (Never Automatic)

Authoring a pack **never** installs it automatically. Hub installation is always
an explicit Hub admin action:

### Admin UI

Open **Admin → Appearance → Portable Avatar Packs**, upload `<pack.json>` to
stage and preview it, then confirm installation. Once installed, the family
appears in **Hub configuration → Appearance** both as a named family and in
**Mix** mode alongside `pocket-bots`.

### Admin HTTP API

1. **Stage & validate (non-mutating preview):**
   ```bash
   curl -X POST "$HUB_URL/api/v1/admin/avatar-packs/stage" \
     -H "Authorization: Bearer $ADMIN_TOKEN" \
     -H "Content-Type: application/json" \
     --data-binary @<pack.json>
   ```
   Inspect `valid`, `stageId`, `contentHash`, `duplicate`, and `conflict`.
2. **Install atomically from `stageId`:**
   ```bash
   curl -X POST "$HUB_URL/api/v1/admin/avatar-packs/install" \
     -H "Authorization: Bearer $ADMIN_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"stageId":"<stage-id>"}'
   ```
   Duplicate imports with the same `(pack_id, content_version, content_hash)`
   succeed idempotently (`200 OK`); conflicting content for an existing version
   is rejected (`409 Conflict`) without mutating the catalog.
3. **Export for portability between Hubs:**
   ```bash
   curl -H "Authorization: Bearer $TOKEN" \
     "$HUB_URL/api/v1/avatars/packs/<pack-id>/export?version=<content-version>" \
     -o <pack-id>-<content-version>.scion-avatar-pack.json
   ```

### Using a Pack Entry or Bundled Portrait in a Template (`scion-agent.yaml`)

- **Pin an installed pack entry** (resolves at agent creation; falls back to
  Hub selection with a preview warning if the pack is not installed):
  ```yaml
  avatar:
    family: my-family
    version: "1.0.0"   # optional; defaults to latest installed version
    body: sprout-pot   # optional; defaults to first body
    palette: sage      # optional; defaults to body's default_palette
  ```
- **Bundle a single self-contained portrait** (`kind: "portrait"`, 1 body, 1
  palette — stored inline on the agent without modifying the Hub-global pack
  catalog):
  ```yaml
  avatar:
    portrait:
      format_version: 1
      pack_id: reviewer-owl
      content_version: "1.0.0"
      kind: portrait
      display_name: Reviewer Owl
      author: Scion Studio
      license: Apache-2.0
      palettes: [ ... ]
      bodies: [ ... ]
  ```

Global **Off** in Hub Appearance always wins over template avatars.
