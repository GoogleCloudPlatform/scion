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

package api

// AvatarPackFormatVersion is the current supported declarative avatar pack
// manifest format version shared by built-in families, imported packs, and
// template-bundled single portraits.
const AvatarPackFormatVersion = 1

// AvatarPackKind constants distinguish full avatar families from single
// template-bundled portraits.
const (
	AvatarPackKindFamily   = "family"
	AvatarPackKindPortrait = "portrait"
)

// AvatarPackManifest is the single versioned declarative manifest schema shared
// by built-in avatar families (Pocket Bots), imported portable family packs,
// and template-supplied single portraits.
//
// Packs contain only declarative vector primitives, palette roles, local paint
// references, and named-part bindings to allowlisted renderer motion presets.
// The renderer owns all executable behavior; scripts, event handlers, raw SVG
// markup, and remote resource references are unconditionally rejected.
type AvatarPackManifest struct {
	FormatVersion  int             `json:"format_version" yaml:"format_version"`
	PackID         string          `json:"pack_id" yaml:"pack_id"`
	ContentVersion string          `json:"content_version" yaml:"content_version"`
	Kind           string          `json:"kind,omitempty" yaml:"kind,omitempty"`
	DisplayName    string          `json:"display_name" yaml:"display_name"`
	Description    string          `json:"description,omitempty" yaml:"description,omitempty"`
	Author         string          `json:"author" yaml:"author"`
	License        string          `json:"license" yaml:"license"`
	Credits        string          `json:"credits,omitempty" yaml:"credits,omitempty"`
	Palettes       []AvatarPalette `json:"palettes" yaml:"palettes"`
	Bodies         []AvatarBody    `json:"bodies" yaml:"bodies"`
}

// AvatarGradientStop defines a single stop in an optional custom palette
// linearGradient override. Any gradient stop list must contain at least 2 stops.
type AvatarGradientStop struct {
	Offset  float64  `json:"offset" yaml:"offset"`
	Color   string   `json:"color" yaml:"color"`
	Opacity *float64 `json:"opacity,omitempty" yaml:"opacity,omitempty"`
}

// AvatarPalette defines a curated color finish with named semantic roles and
// optional custom gradient stops (each requiring >= 2 stops).
type AvatarPalette struct {
	ID        string                          `json:"id" yaml:"id"`
	Label     string                          `json:"label" yaml:"label"`
	Light     string                          `json:"light" yaml:"light"`
	Enamel    string                          `json:"enamel" yaml:"enamel"`
	Shadow    string                          `json:"shadow" yaml:"shadow"`
	Rim       string                          `json:"rim" yaml:"rim"`
	Eyes      string                          `json:"eyes" yaml:"eyes"`
	Gradients map[string][]AvatarGradientStop `json:"gradients,omitempty" yaml:"gradients,omitempty"`
}

// AvatarFaceGeometry defines the display/screen bounds inside the shared
// 100x100 viewBox coordinate space from which the renderer builds flat or
// shaded screens, eyes, and expression mouths. When Panel is "none", the visor
// frame is omitted and eyes/mouth are anchored to this box using Pigment (or
// default eye/rim contrast).
type AvatarFaceGeometry struct {
	X       float64 `json:"x" yaml:"x"`
	Y       float64 `json:"y" yaml:"y"`
	Width   float64 `json:"width" yaml:"width"`
	Height  float64 `json:"height" yaml:"height"`
	RX      float64 `json:"rx" yaml:"rx"`
	Panel   string  `json:"panel,omitempty" yaml:"panel,omitempty"`
	Pigment string  `json:"pigment,omitempty" yaml:"pigment,omitempty"`
}

// AvatarGestureBinding binds a named part on a body to an allowlisted
// character-specific motion preset during the active rail state.
type AvatarGestureBinding struct {
	Part    string `json:"part" yaml:"part"`
	Preset  string `json:"preset" yaml:"preset"`
	Origin  string `json:"origin" yaml:"origin"`
	Summary string `json:"summary,omitempty" yaml:"summary,omitempty"`
}

// AvatarPrimitive is a declarative vector drawing primitive. Supported kinds
// are "path", "rect", "circle", "line-path", and "mirror".
type AvatarPrimitive struct {
	Kind        string            `json:"kind" yaml:"kind"`
	Detail      bool              `json:"detail,omitempty" yaml:"detail,omitempty"`
	HeroOnly    bool              `json:"hero_only,omitempty" yaml:"hero_only,omitempty"`
	FlatOnly    bool              `json:"flat_only,omitempty" yaml:"flat_only,omitempty"`
	Part        string            `json:"part,omitempty" yaml:"part,omitempty"`
	MirrorPart  string            `json:"mirror_part,omitempty" yaml:"mirror_part,omitempty"`
	D           string            `json:"d,omitempty" yaml:"d,omitempty"`
	X           *float64          `json:"x,omitempty" yaml:"x,omitempty"`
	Y           *float64          `json:"y,omitempty" yaml:"y,omitempty"`
	Width       *float64          `json:"width,omitempty" yaml:"width,omitempty"`
	Height      *float64          `json:"height,omitempty" yaml:"height,omitempty"`
	RX          *float64          `json:"rx,omitempty" yaml:"rx,omitempty"`
	CX          *float64          `json:"cx,omitempty" yaml:"cx,omitempty"`
	CY          *float64          `json:"cy,omitempty" yaml:"cy,omitempty"`
	R           *float64          `json:"r,omitempty" yaml:"r,omitempty"`
	Fill        string            `json:"fill,omitempty" yaml:"fill,omitempty"`
	Stroke      string            `json:"stroke,omitempty" yaml:"stroke,omitempty"`
	StrokeWidth *float64          `json:"stroke_width,omitempty" yaml:"stroke_width,omitempty"`
	Opacity     *float64          `json:"opacity,omitempty" yaml:"opacity,omitempty"`
	Primitives  []AvatarPrimitive `json:"primitives,omitempty" yaml:"primitives,omitempty"`
}

// AvatarBody defines one character silhouette within an avatar pack.
type AvatarBody struct {
	ID               string                `json:"id" yaml:"id"`
	Name             string                `json:"name" yaml:"name"`
	DefaultPalette   string                `json:"default_palette" yaml:"default_palette"`
	Description      string                `json:"description,omitempty" yaml:"description,omitempty"`
	Expression       string                `json:"expression" yaml:"expression"`
	Pale             bool                  `json:"pale,omitempty" yaml:"pale,omitempty"`
	Face             AvatarFaceGeometry    `json:"face" yaml:"face"`
	Shell            []AvatarPrimitive     `json:"shell" yaml:"shell"`
	BackAccessories  []AvatarPrimitive     `json:"back_accessories,omitempty" yaml:"back_accessories,omitempty"`
	FrontAccessories []AvatarPrimitive     `json:"front_accessories,omitempty" yaml:"front_accessories,omitempty"`
	HeroLayers       []AvatarPrimitive     `json:"hero_layers,omitempty" yaml:"hero_layers,omitempty"`
	Gesture          *AvatarGestureBinding `json:"gesture,omitempty" yaml:"gesture,omitempty"`
}

// TemplateAvatarConfig declares an optional avatar on a template's
// scion-agent.{yaml,yml,json} config. A template may either pin an installed
// pack entry (Family, optional Version, Body, Palette) or bundle a single
// declarative portrait (Portrait).
type TemplateAvatarConfig struct {
	Family   string              `json:"family,omitempty" yaml:"family,omitempty"`
	Version  string              `json:"version,omitempty" yaml:"version,omitempty"`
	Body     string              `json:"body,omitempty" yaml:"body,omitempty"`
	Palette  string              `json:"palette,omitempty" yaml:"palette,omitempty"`
	Portrait *AvatarPackManifest `json:"portrait,omitempty" yaml:"portrait,omitempty"`
}
