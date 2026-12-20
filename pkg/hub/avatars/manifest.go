// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package avatars

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// Hard limits enforced on portable avatar pack manifests during staging,
// validation, and template portrait resolution.
const (
	MaxManifestBytes     = 512 * 1024 // 512 KiB
	MaxBodiesPerPack     = 64
	MaxPalettesPerPack   = 32
	MaxPrimitivesPerBody = 256
	MaxMirrorDepth       = 3
	MaxPathDataLen       = 4096
	MinGradientStops     = 2
	MaxGradientStops     = 8

	maxDisplayNameRunes = 80
	maxMetaRunes        = 120
	maxDescriptionRunes = 512
)

var (
	packSlugRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	contentVersionRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,2}(-[a-z0-9][a-z0-9.-]{0,31})?$`)
	hexColorRe       = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	svgPathDataRe    = regexp.MustCompile(`^[MmLlHhVvCcSsQqTtAaZz0-9., \t\n\r+-]+$`)
	gestureOriginRe  = regexp.MustCompile(`^(-?[0-9]+(?:\.[0-9]+)?)px (-?[0-9]+(?:\.[0-9]+)?)px$`)
	eventHandlerRe   = regexp.MustCompile(`(?i)\bon[a-z]{2,32}\s*=`)
	eventTokenRe     = regexp.MustCompile(`(?i)\bon(load|error|click|dblclick|mousedown|mouseup|mouseover|mouseout|mouseenter|mouseleave|mousemove|focus|blur|keydown|keyup|keypress|submit|change|input|animationstart|animationend|transitionend|begin|end|repeat)\b`)
)

// unsafeSubstrings are unconditionally rejected in raw manifest bytes and
// every string field (case-insensitive).
var unsafeSubstrings = []string{
	"<script",
	"</script",
	"<foreignobject",
	"<iframe",
	"<object",
	"<embed",
	"<svg",
	"<style",
	"<link",
	"<use",
	"<!entity",
	"<!doctype",
	"javascript:",
	"vbscript:",
	"data:",
	"http://",
	"https://",
	"file://",
	"ftp://",
	"url(",
	"expression(",
	"@import",
	"xlink:href",
	"href=",
}

// reservedImportPackIDs cannot be claimed by externally imported packs.
var reservedImportPackIDs = map[string]bool{
	"off":         true,
	"mix":         true,
	"auto":        true,
	"default":     true,
	"none":        true,
	"pocket-bots": true,
}

var allowedExpressions = map[string]bool{
	"round":  true,
	"square": true,
	"smile":  true,
	"lens":   true,
}

var allowedPaintRefs = map[string]bool{
	"@case":     true,
	"@trim":     true,
	"@glass":    true,
	"@light":    true,
	"@lamp":     true,
	"light":     true,
	"enamel":    true,
	"shadow":    true,
	"rim":       true,
	"eyes":      true,
	"metal":     true,
	"lamp":      true,
	"highlight": true,
}

var allowedGradientRoles = map[string]bool{
	"case":  true,
	"trim":  true,
	"glass": true,
	"light": true,
	"lamp":  true,
}

// AllowedGesturePresets is the strict allowlist of character-specific active
// motion presets owned by the renderer.
var AllowedGesturePresets = map[string]bool{
	"antenna-flex":   true,
	"cap-bob":        true,
	"feeler-wiggle":  true,
	"ear-pop":        true,
	"antenna-whip":   true,
	"bell-swing":     true,
	"fins-fan":       true,
	"dish-ping":      true,
	"thruster-flare": true,
	"crest-pulse":    true,
	"ear-tilt":       true,
	"handle-rock":    true,
	"beacon-glow":    true,
	"ear-perk":       true,
	"brim-nod":       true,
	"rotor-spin":     true,
	"tail-flutter":   true,
	"boom-bounce":    true,
	"periscope-bob":  true,
	"claw-snip":      true,
}

// ValidationIssue represents one structured manifest validation error.
type ValidationIssue struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ValidateManifestOptions controls contextual validation rules.
type ValidateManifestOptions struct {
	// AllowBuiltinPackID permits the built-in "pocket-bots" pack_id when
	// validating the embedded built-in manifest. External imports leave this
	// false so built-ins cannot be overwritten.
	AllowBuiltinPackID bool
	// RequireKindPortrait enforces kind == "portrait" and len(Bodies) == 1
	// (used for template-bundled single portraits).
	RequireKindPortrait bool
}

// ParseAndValidateManifest decodes raw JSON bytes into an AvatarPackManifest
// with strict size, unknown-field, unsafe-content, and schema validation.
// Returns the normalized manifest, canonical JSON bytes, SHA-256 content hash,
// and any structured validation issues.
func ParseAndValidateManifest(raw []byte, opts ValidateManifestOptions) (*api.AvatarPackManifest, []byte, string, []ValidationIssue) {
	if len(raw) == 0 {
		return nil, nil, "", []ValidationIssue{{
			Path:    "$",
			Code:    "empty_payload",
			Message: "manifest payload must not be empty",
		}}
	}
	if len(raw) > MaxManifestBytes {
		return nil, nil, "", []ValidationIssue{{
			Path:    "$",
			Code:    "payload_too_large",
			Message: fmt.Sprintf("manifest payload exceeds maximum size of %d bytes", MaxManifestBytes),
		}}
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return nil, nil, "", []ValidationIssue{{
			Path:    "$",
			Code:    "unsafe_content",
			Message: "manifest payload must not contain NUL bytes",
		}}
	}
	if !utf8.Valid(raw) {
		return nil, nil, "", []ValidationIssue{{
			Path:    "$",
			Code:    "invalid_utf8",
			Message: "manifest payload must be valid UTF-8",
		}}
	}
	if tok := findUnsafeToken(string(raw)); tok != "" {
		return nil, nil, "", []ValidationIssue{{
			Path:    "$",
			Code:    "unsafe_content",
			Message: fmt.Sprintf("manifest payload contains forbidden token %q", tok),
		}}
	}

	var manifest api.AvatarPackManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, nil, "", []ValidationIssue{{
			Path:    "$",
			Code:    "invalid_json",
			Message: fmt.Sprintf("failed to parse manifest JSON: %v", err),
		}}
	}
	// Reject trailing tokens after the root JSON object.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, nil, "", []ValidationIssue{{
			Path:    "$",
			Code:    "trailing_data",
			Message: "manifest payload must contain exactly one JSON object",
		}}
	}

	issues := ValidateManifest(&manifest, opts)
	if len(issues) > 0 {
		return nil, nil, "", issues
	}

	canonical, hash, err := CanonicalizeManifest(&manifest)
	if err != nil {
		return nil, nil, "", []ValidationIssue{{
			Path:    "$",
			Code:    "canonicalize_error",
			Message: fmt.Sprintf("failed to serialize canonical manifest: %v", err),
		}}
	}
	return &manifest, canonical, hash, nil
}

// CanonicalizeManifest normalizes defaults (e.g. default kind="family") and
// returns deterministic JSON bytes plus their SHA-256 hex digest.
func CanonicalizeManifest(m *api.AvatarPackManifest) ([]byte, string, error) {
	if m == nil {
		return nil, "", fmt.Errorf("nil manifest")
	}
	cp := *m
	if cp.Kind == "" {
		cp.Kind = api.AvatarPackKindFamily
	}
	b, err := json.Marshal(&cp)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:]), nil
}

// ValidateManifest validates an already-parsed AvatarPackManifest against all
// Phase 4 schema, reference, size-limit, and security invariants.
func ValidateManifest(m *api.AvatarPackManifest, opts ValidateManifestOptions) []ValidationIssue {
	if m == nil {
		return []ValidationIssue{{Path: "$", Code: "missing_manifest", Message: "manifest is required"}}
	}

	var issues []ValidationIssue
	add := func(path, code, msg string) {
		issues = append(issues, ValidationIssue{Path: path, Code: code, Message: msg})
	}

	// Format version
	if m.FormatVersion != api.AvatarPackFormatVersion {
		add("format_version", "unsupported_format_version",
			fmt.Sprintf("unsupported format_version %d (supported: %d)", m.FormatVersion, api.AvatarPackFormatVersion))
	}

	// Pack ID
	if !packSlugRe.MatchString(m.PackID) {
		add("pack_id", "invalid_identifier", "pack_id must match ^[a-z0-9][a-z0-9-]{0,63}$")
	} else if !opts.AllowBuiltinPackID && reservedImportPackIDs[m.PackID] {
		add("pack_id", "reserved_pack_id", fmt.Sprintf("pack_id %q is reserved and cannot be imported", m.PackID))
	}

	// Content version
	if !contentVersionRe.MatchString(m.ContentVersion) {
		add("content_version", "invalid_version", "content_version must be a numeric or semver string (e.g. \"1\" or \"1.0.0\")")
	}

	// Kind
	kind := m.Kind
	if kind == "" {
		kind = api.AvatarPackKindFamily
	}
	if kind != api.AvatarPackKindFamily && kind != api.AvatarPackKindPortrait {
		add("kind", "invalid_kind", fmt.Sprintf("kind must be %q or %q", api.AvatarPackKindFamily, api.AvatarPackKindPortrait))
	}
	if opts.RequireKindPortrait && kind != api.AvatarPackKindPortrait {
		add("kind", "invalid_kind", fmt.Sprintf("template portrait manifest must have kind %q", api.AvatarPackKindPortrait))
	}

	// Metadata strings
	validateSafeText(&issues, "display_name", m.DisplayName, 1, maxDisplayNameRunes)
	validateSafeText(&issues, "author", m.Author, 1, maxMetaRunes)
	validateSafeText(&issues, "license", m.License, 1, maxMetaRunes)
	validateSafeText(&issues, "description", m.Description, 0, maxDescriptionRunes)
	validateSafeText(&issues, "credits", m.Credits, 0, maxDescriptionRunes)

	// Palettes
	if len(m.Palettes) == 0 {
		add("palettes", "empty_palettes", "manifest must define at least 1 palette")
	} else if kind == api.AvatarPackKindPortrait && len(m.Palettes) != 1 {
		add("palettes", "invalid_portrait_palette_count", "portrait manifest must define exactly 1 palette")
	} else if len(m.Palettes) > MaxPalettesPerPack {
		add("palettes", "too_many_palettes", fmt.Sprintf("manifest exceeds maximum of %d palettes", MaxPalettesPerPack))
	}

	paletteIDs := make(map[string]bool, len(m.Palettes))
	for i, p := range m.Palettes {
		prefix := fmt.Sprintf("palettes[%d]", i)
		if !packSlugRe.MatchString(p.ID) {
			add(prefix+".id", "invalid_identifier", "palette id must match ^[a-z0-9][a-z0-9-]{0,63}$")
		} else if paletteIDs[p.ID] {
			add(prefix+".id", "duplicate_identifier", fmt.Sprintf("duplicate palette id %q", p.ID))
		} else {
			paletteIDs[p.ID] = true
		}
		validateSafeText(&issues, prefix+".label", p.Label, 1, maxDisplayNameRunes)
		validateHexColor(&issues, prefix+".light", p.Light)
		validateHexColor(&issues, prefix+".enamel", p.Enamel)
		validateHexColor(&issues, prefix+".shadow", p.Shadow)
		validateHexColor(&issues, prefix+".rim", p.Rim)
		validateHexColor(&issues, prefix+".eyes", p.Eyes)

		for gradRole, stops := range p.Gradients {
			gPath := fmt.Sprintf("%s.gradients.%s", prefix, gradRole)
			if !allowedGradientRoles[gradRole] {
				add(gPath, "invalid_gradient_role", fmt.Sprintf("unsupported gradient role %q", gradRole))
				continue
			}
			if len(stops) < MinGradientStops {
				add(gPath, "insufficient_gradient_stops",
					fmt.Sprintf("gradient %q must have at least %d stops (got %d)", gradRole, MinGradientStops, len(stops)))
				continue
			}
			if len(stops) > MaxGradientStops {
				add(gPath, "too_many_gradient_stops",
					fmt.Sprintf("gradient %q exceeds maximum of %d stops", gradRole, MaxGradientStops))
				continue
			}
			prevOffset := -1.0
			for si, st := range stops {
				sPath := fmt.Sprintf("%s[%d]", gPath, si)
				if !isFiniteInRange(st.Offset, 0, 1) {
					add(sPath+".offset", "invalid_number", "gradient stop offset must be a finite number in [0, 1]")
				} else if st.Offset < prevOffset {
					add(sPath+".offset", "invalid_order", "gradient stop offsets must be non-decreasing")
				} else {
					prevOffset = st.Offset
				}
				validateHexColor(&issues, sPath+".color", st.Color)
				if st.Opacity != nil && !isFiniteInRange(*st.Opacity, 0, 1) {
					add(sPath+".opacity", "invalid_number", "gradient stop opacity must be a finite number in [0, 1]")
				}
			}
		}
	}

	// Bodies
	if len(m.Bodies) == 0 {
		add("bodies", "empty_bodies", "manifest must define at least 1 body")
	} else if kind == api.AvatarPackKindPortrait && len(m.Bodies) != 1 {
		add("bodies", "invalid_portrait_body_count", "portrait manifest must define exactly 1 body")
	} else if len(m.Bodies) > MaxBodiesPerPack {
		add("bodies", "too_many_bodies", fmt.Sprintf("manifest exceeds maximum of %d bodies", MaxBodiesPerPack))
	}

	bodyIDs := make(map[string]bool, len(m.Bodies))
	for i, b := range m.Bodies {
		prefix := fmt.Sprintf("bodies[%d]", i)
		if !packSlugRe.MatchString(b.ID) {
			add(prefix+".id", "invalid_identifier", "body id must match ^[a-z0-9][a-z0-9-]{0,63}$")
		} else if bodyIDs[b.ID] {
			add(prefix+".id", "duplicate_identifier", fmt.Sprintf("duplicate body id %q", b.ID))
		} else {
			bodyIDs[b.ID] = true
		}
		validateSafeText(&issues, prefix+".name", b.Name, 1, maxDisplayNameRunes)
		validateSafeText(&issues, prefix+".description", b.Description, 0, maxDescriptionRunes)

		if !paletteIDs[b.DefaultPalette] {
			add(prefix+".default_palette", "unknown_palette_ref",
				fmt.Sprintf("default_palette %q does not match any palette in manifest", b.DefaultPalette))
		}
		if !allowedExpressions[b.Expression] {
			add(prefix+".expression", "invalid_expression",
				fmt.Sprintf("unsupported expression %q (allowed: round, square, smile, lens)", b.Expression))
		}

		// Face geometry
		validateFaceGeometry(&issues, prefix+".face", b.Face)

		// Layers & primitives
		if len(b.Shell) == 0 {
			add(prefix+".shell", "empty_shell", "body shell layer must contain at least 1 primitive")
		}
		primCount := 0
		railParts := make(map[string]bool)
		validatePrimitiveList(&issues, prefix+".shell", b.Shell, 0, &primCount, railParts, false)
		validatePrimitiveList(&issues, prefix+".back_accessories", b.BackAccessories, 0, &primCount, railParts, false)
		validatePrimitiveList(&issues, prefix+".front_accessories", b.FrontAccessories, 0, &primCount, railParts, false)
		validatePrimitiveList(&issues, prefix+".hero_layers", b.HeroLayers, 0, &primCount, railParts, true)
		if primCount > MaxPrimitivesPerBody {
			add(prefix, "too_many_primitives",
				fmt.Sprintf("body exceeds maximum of %d primitives (got %d)", MaxPrimitivesPerBody, primCount))
		}

		// Optional gesture binding (omitted gestures use the shared active cadence).
		if b.Gesture != nil {
			validateGesture(&issues, prefix+".gesture", *b.Gesture, railParts)
		}
	}

	return issues
}

func validateSafeText(issues *[]ValidationIssue, path, val string, minRunes, maxRunes int) {
	if strings.ContainsRune(val, 0) {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "unsafe_content", Message: "must not contain NUL bytes"})
		return
	}
	for _, r := range val {
		if unicode.IsControl(r) {
			*issues = append(*issues, ValidationIssue{Path: path, Code: "invalid_text", Message: "must not contain control characters"})
			return
		}
	}
	trimmed := strings.TrimSpace(val)
	n := utf8.RuneCountInString(trimmed)
	if n < minRunes {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "required_field", Message: "field is required"})
		return
	}
	if utf8.RuneCountInString(val) > maxRunes {
		*issues = append(*issues, ValidationIssue{
			Path:    path,
			Code:    "string_too_long",
			Message: fmt.Sprintf("must be at most %d characters", maxRunes),
		})
		return
	}
	if tok := findUnsafeToken(val); tok != "" {
		*issues = append(*issues, ValidationIssue{
			Path:    path,
			Code:    "unsafe_content",
			Message: fmt.Sprintf("contains forbidden token %q", tok),
		})
	}
}

func validateHexColor(issues *[]ValidationIssue, path, val string) {
	if !hexColorRe.MatchString(val) {
		*issues = append(*issues, ValidationIssue{
			Path:    path,
			Code:    "invalid_color",
			Message: fmt.Sprintf("color %q must be a #RRGGBB hex value", val),
		})
	}
}

func validateFaceGeometry(issues *[]ValidationIssue, path string, f api.AvatarFaceGeometry) {
	if !isFiniteInRange(f.X, 0, 100) || !isFiniteInRange(f.Y, 0, 100) {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "invalid_geometry", Message: "face x and y must be within [0, 100]"})
	}
	if !isFiniteInRange(f.Width, 1, 100) || !isFiniteInRange(f.Height, 1, 100) {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "invalid_geometry", Message: "face width and height must be within [1, 100]"})
	}
	if f.X+f.Width > 100.001 || f.Y+f.Height > 100.001 {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "invalid_geometry", Message: "face bounds must stay within 100x100 viewBox"})
	}
	if !isFiniteInRange(f.RX, 0, 50) {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "invalid_geometry", Message: "face rx must be within [0, 50]"})
	}
	if f.Panel != "" && f.Panel != "visor" && f.Panel != "none" {
		*issues = append(*issues, ValidationIssue{
			Path:    path + ".panel",
			Code:    "invalid_face_panel",
			Message: fmt.Sprintf("unsupported face panel %q (allowed: \"visor\", \"none\")", f.Panel),
		})
	}
	if f.Pigment != "" && !allowedPaintRefs[f.Pigment] {
		*issues = append(*issues, ValidationIssue{
			Path:    path + ".pigment",
			Code:    "invalid_paint_ref",
			Message: fmt.Sprintf("unsupported face pigment %q", f.Pigment),
		})
	}
}

func validateGesture(issues *[]ValidationIssue, path string, g api.AvatarGestureBinding, railParts map[string]bool) {
	if !packSlugRe.MatchString(g.Part) {
		*issues = append(*issues, ValidationIssue{Path: path + ".part", Code: "invalid_identifier", Message: "gesture part must match ^[a-z0-9][a-z0-9-]{0,63}$"})
	} else if !railParts[g.Part] {
		*issues = append(*issues, ValidationIssue{
			Path:    path + ".part",
			Code:    "unknown_part_ref",
			Message: fmt.Sprintf("gesture part %q must reference a named part or mirror_part that survives flat 28 px rail rendering (not hero_only or detail)", g.Part),
		})
	}
	if !AllowedGesturePresets[g.Preset] {
		*issues = append(*issues, ValidationIssue{
			Path:    path + ".preset",
			Code:    "invalid_gesture_preset",
			Message: fmt.Sprintf("unsupported gesture preset %q", g.Preset),
		})
	}
	m := gestureOriginRe.FindStringSubmatch(g.Origin)
	if m == nil {
		*issues = append(*issues, ValidationIssue{
			Path:    path + ".origin",
			Code:    "invalid_origin",
			Message: "gesture origin must have format \"<x>px <y>px\" in viewBox coordinates",
		})
	} else {
		ox, err1 := strconv.ParseFloat(m[1], 64)
		oy, err2 := strconv.ParseFloat(m[2], 64)
		if err1 != nil || err2 != nil || !isFiniteInRange(ox, -100, 200) || !isFiniteInRange(oy, -100, 200) {
			*issues = append(*issues, ValidationIssue{
				Path:    path + ".origin",
				Code:    "invalid_origin",
				Message: "gesture origin coordinates must be finite numbers in [-100, 200]",
			})
		}
	}
	validateSafeText(issues, path+".summary", g.Summary, 0, maxDescriptionRunes)
}

func validatePrimitiveList(issues *[]ValidationIssue, path string, list []api.AvatarPrimitive, depth int, count *int, railParts map[string]bool, inHeroOnly bool) {
	for i, prim := range list {
		pPath := fmt.Sprintf("%s[%d]", path, i)
		*count++
		if *count > MaxPrimitivesPerBody {
			return
		}
		survivesFlatRail := !inHeroOnly && !prim.HeroOnly && !prim.Detail
		if prim.Part != "" {
			if !packSlugRe.MatchString(prim.Part) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".part", Code: "invalid_identifier", Message: "part must match ^[a-z0-9][a-z0-9-]{0,63}$"})
			} else if survivesFlatRail {
				railParts[prim.Part] = true
			}
		}
		if prim.MirrorPart != "" {
			if !packSlugRe.MatchString(prim.MirrorPart) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".mirror_part", Code: "invalid_identifier", Message: "mirror_part must match ^[a-z0-9][a-z0-9-]{0,63}$"})
			} else if survivesFlatRail {
				railParts[prim.MirrorPart] = true
			}
		}
		if prim.Opacity != nil && !isFiniteInRange(*prim.Opacity, 0, 1) {
			*issues = append(*issues, ValidationIssue{Path: pPath + ".opacity", Code: "invalid_number", Message: "opacity must be within [0, 1]"})
		}
		if prim.StrokeWidth != nil && !isFiniteInRange(*prim.StrokeWidth, 0, 20) {
			*issues = append(*issues, ValidationIssue{Path: pPath + ".stroke_width", Code: "invalid_number", Message: "stroke_width must be within [0, 20]"})
		}

		switch prim.Kind {
		case "path":
			validatePathData(issues, pPath+".d", prim.D)
			validateFillPaint(issues, pPath+".fill", prim.Fill)
			if prim.Stroke != "" {
				validateStrokePaint(issues, pPath+".stroke", prim.Stroke)
			}
		case "rect":
			if prim.X == nil || !isFiniteInRange(*prim.X, -200, 300) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".x", Code: "invalid_geometry", Message: "rect x is required and must be within [-200, 300]"})
			}
			if prim.Y == nil || !isFiniteInRange(*prim.Y, -200, 300) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".y", Code: "invalid_geometry", Message: "rect y is required and must be within [-200, 300]"})
			}
			if prim.Width == nil || !isFiniteInRange(*prim.Width, 0, 300) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".width", Code: "invalid_geometry", Message: "rect width is required and must be within [0, 300]"})
			}
			if prim.Height == nil || !isFiniteInRange(*prim.Height, 0, 300) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".height", Code: "invalid_geometry", Message: "rect height is required and must be within [0, 300]"})
			}
			if prim.RX == nil || !isFiniteInRange(*prim.RX, 0, 150) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".rx", Code: "invalid_geometry", Message: "rect rx is required and must be within [0, 150]"})
			}
			validateFillPaint(issues, pPath+".fill", prim.Fill)
			if prim.Stroke != "" {
				validateStrokePaint(issues, pPath+".stroke", prim.Stroke)
			}
		case "circle":
			if prim.CX == nil || !isFiniteInRange(*prim.CX, -200, 300) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".cx", Code: "invalid_geometry", Message: "circle cx is required and must be within [-200, 300]"})
			}
			if prim.CY == nil || !isFiniteInRange(*prim.CY, -200, 300) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".cy", Code: "invalid_geometry", Message: "circle cy is required and must be within [-200, 300]"})
			}
			if prim.R == nil || !isFiniteInRange(*prim.R, 0, 150) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".r", Code: "invalid_geometry", Message: "circle r is required and must be within [0, 150]"})
			}
			validateFillPaint(issues, pPath+".fill", prim.Fill)
			if prim.Stroke != "" {
				validateStrokePaint(issues, pPath+".stroke", prim.Stroke)
			}
		case "line-path":
			validatePathData(issues, pPath+".d", prim.D)
			validateStrokePaint(issues, pPath+".stroke", prim.Stroke)
			if prim.StrokeWidth == nil || !isFiniteInRange(*prim.StrokeWidth, 0.1, 20) {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".stroke_width", Code: "invalid_number", Message: "line-path stroke_width is required and must be within [0.1, 20]"})
			}
		case "mirror":
			if depth >= MaxMirrorDepth {
				*issues = append(*issues, ValidationIssue{
					Path:    pPath,
					Code:    "mirror_depth_exceeded",
					Message: fmt.Sprintf("mirror nesting exceeds maximum depth of %d", MaxMirrorDepth),
				})
				continue
			}
			if len(prim.Primitives) == 0 {
				*issues = append(*issues, ValidationIssue{Path: pPath + ".primitives", Code: "empty_mirror", Message: "mirror primitive must contain at least 1 child primitive"})
				continue
			}
			validatePrimitiveList(issues, pPath+".primitives", prim.Primitives, depth+1, count, railParts, inHeroOnly || prim.HeroOnly)
		default:
			*issues = append(*issues, ValidationIssue{
				Path:    pPath + ".kind",
				Code:    "unsupported_primitive",
				Message: fmt.Sprintf("unsupported primitive kind %q (allowed: path, rect, circle, line-path, mirror)", prim.Kind),
			})
		}
	}
}

func validatePathData(issues *[]ValidationIssue, path, d string) {
	trimmed := strings.TrimSpace(d)
	if trimmed == "" {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "invalid_path", Message: "path d must not be empty"})
		return
	}
	if len(d) > MaxPathDataLen {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "path_too_long", Message: fmt.Sprintf("path d exceeds %d bytes", MaxPathDataLen)})
		return
	}
	if trimmed[0] != 'M' && trimmed[0] != 'm' {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "invalid_path", Message: "path d must start with a moveto command (M or m)"})
		return
	}
	if !svgPathDataRe.MatchString(d) {
		*issues = append(*issues, ValidationIssue{Path: path, Code: "invalid_path", Message: "path d contains characters outside the allowed SVG path grammar"})
	}
}

func validateFillPaint(issues *[]ValidationIssue, path, paint string) {
	if paint == "none" || allowedPaintRefs[paint] {
		return
	}
	*issues = append(*issues, ValidationIssue{
		Path:    path,
		Code:    "invalid_paint_ref",
		Message: fmt.Sprintf("unsupported fill paint reference %q", paint),
	})
}

func validateStrokePaint(issues *[]ValidationIssue, path, paint string) {
	if allowedPaintRefs[paint] {
		return
	}
	*issues = append(*issues, ValidationIssue{
		Path:    path,
		Code:    "invalid_paint_ref",
		Message: fmt.Sprintf("unsupported stroke paint reference %q", paint),
	})
}

func isFiniteInRange(v, minVal, maxVal float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= minVal && v <= maxVal
}

// findUnsafeToken scans s for forbidden active/remote content tokens.
func findUnsafeToken(s string) string {
	lower := strings.ToLower(s)
	for _, sub := range unsafeSubstrings {
		if strings.Contains(lower, sub) {
			return sub
		}
	}
	if strings.Contains(lower, "//") {
		return "//"
	}
	if m := eventHandlerRe.FindString(s); m != "" {
		return strings.TrimSpace(m)
	}
	if m := eventTokenRe.FindString(s); m != "" {
		return m
	}
	return ""
}

// CompareContentVersions compares two valid content_version strings (e.g.
// "1", "2", "1.0.0", "1.2.0", "1.10.0") monotonically. Returns -1 if a < b,
// 0 if equal, +1 if a > b.
func CompareContentVersions(a, b string) int {
	aCore, aPre, _ := strings.Cut(a, "-")
	bCore, bPre, _ := strings.Cut(b, "-")
	aParts := strings.Split(aCore, ".")
	bParts := strings.Split(bCore, ".")
	n := len(aParts)
	if len(bParts) > n {
		n = len(bParts)
	}
	for i := 0; i < n; i++ {
		var av, bv int
		if i < len(aParts) {
			av, _ = strconv.Atoi(aParts[i])
		}
		if i < len(bParts) {
			bv, _ = strconv.Atoi(bParts[i])
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	// Release > prerelease (semver semantics).
	if aPre == "" && bPre != "" {
		return 1
	}
	if aPre != "" && bPre == "" {
		return -1
	}
	return strings.Compare(aPre, bPre)
}
