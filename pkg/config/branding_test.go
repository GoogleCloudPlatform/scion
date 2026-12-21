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

package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func minimalPNGDataURI(t *testing.T) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.NRGBA{R: 13, G: 148, B: 136, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func svgDataURI(svg string) string {
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg))
}

func TestDefaultResolvedBranding_Uncustomized(t *testing.T) {
	def := DefaultResolvedBranding()
	if def.Name != DefaultBrandName {
		t.Fatalf("Name = %q, want %q", def.Name, DefaultBrandName)
	}
	if def.ShortName != DefaultBrandName {
		t.Fatalf("ShortName = %q, want %q", def.ShortName, DefaultBrandName)
	}
	if def.Attribution != AttributionShown {
		t.Fatalf("Attribution = %q, want %q", def.Attribution, AttributionShown)
	}
	if def.IsCustomized() {
		t.Fatal("default branding should not report IsCustomized() == true")
	}
	if def.Public() != nil {
		t.Fatalf("default branding Public() = %+v, want nil", def.Public())
	}

	resolved, errs := ResolveBranding(nil)
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding(nil) errs = %v", errs)
	}
	if resolved.IsCustomized() || resolved.Public() != nil {
		t.Fatal("ResolveBranding(nil) should be uncustomized with nil Public()")
	}
}

func TestPublicBranding_HasZeroBooleanFields(t *testing.T) {
	visited := map[reflect.Type]bool{}
	var check func(typ reflect.Type, path string)
	check = func(typ reflect.Type, path string) {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.Kind() == reflect.Bool {
			t.Errorf("PublicBranding contains forbidden boolean field at %s", path)
			return
		}
		switch typ.Kind() {
		case reflect.Struct:
			if visited[typ] {
				return
			}
			visited[typ] = true
			for i := 0; i < typ.NumField(); i++ {
				f := typ.Field(i)
				if !f.IsExported() {
					continue
				}
				check(f.Type, path+"."+f.Name)
			}
		case reflect.Map:
			check(typ.Key(), path+"[key]")
			check(typ.Elem(), path+"[val]")
		case reflect.Slice, reflect.Array:
			check(typ.Elem(), path+"[]")
		}
	}
	check(reflect.TypeOf(PublicBranding{}), "PublicBranding")
}

func TestGenerateOKLCHScale_LuminanceAnchorsAcrossHues(t *testing.T) {
	accents := []string{
		"#0d9488", // teal
		"#d97706", // amber
		"#eab308", // yellow
		"#3b82f6", // blue
		"#1e3a8a", // dark navy
		"#7c3aed", // violet
		"#dc2626", // red
		"#64748b", // slate
		"#555555", // neutral gray
	}
	for _, accent := range accents {
		t.Run(accent, func(t *testing.T) {
			scale, err := GenerateOKLCHScale(accent)
			if err != nil {
				t.Fatalf("GenerateOKLCHScale(%q): %v", accent, err)
			}
			prevY := 1.1
			for _, anchor := range oklchShadeAnchors {
				hexVal, ok := scale[anchor.step]
				if !ok {
					t.Fatalf("missing step %q", anchor.step)
				}
				if !IsValidHexColor(hexVal) {
					t.Fatalf("step %s = %q is not valid #rrggbb", anchor.step, hexVal)
				}
				y, err := RelativeLuminance(hexVal)
				if err != nil {
					t.Fatalf("RelativeLuminance(%q): %v", hexVal, err)
				}
				if y >= prevY {
					t.Errorf("step %s luminance %.4f is not strictly darker than previous %.4f", anchor.step, y, prevY)
				}
				prevY = y
				// 8-bit sRGB rounding introduces at most ~0.015 luminance quantization near white.
				if math.Abs(y-anchor.targetY) > 0.02 {
					t.Errorf("step %s (%s) luminance = %.4f, want %.4f ± 0.02", anchor.step, hexVal, y, anchor.targetY)
				}
			}
		})
	}
}

func TestResolveBranding_MidToneAccentsAutoSelectForeground(t *testing.T) {
	cases := []struct {
		name           string
		accent         string
		wantDarkPrimFg string
	}{
		{name: "teal", accent: "#0d9488", wantDarkPrimFg: "#0f172a"},
		{name: "amber", accent: "#d97706", wantDarkPrimFg: "#0f172a"},
		{name: "yellow", accent: "#eab308", wantDarkPrimFg: "#0f172a"},
		{name: "navy", accent: "#1e3a8a", wantDarkPrimFg: "#0f172a"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolved, errs := ResolveBranding(&BrandingConfig{
				Name:        "Acme Cloud Platform",
				AccentColor: tc.accent,
			})
			if len(errs) > 0 {
				t.Fatalf("unexpected validation errors for accent %s: %v", tc.accent, errs)
			}
			if !resolved.IsCustomized() || !resolved.HasCustomPalette {
				t.Fatal("expected IsCustomized and HasCustomPalette to be true")
			}
			if resolved.Dark.PrimaryText != tc.wantDarkPrimFg {
				t.Errorf("Dark.PrimaryText = %q, want %q", resolved.Dark.PrimaryText, tc.wantDarkPrimFg)
			}
			if r, _ := ContrastRatio(resolved.Light.PrimaryText, resolved.Light.Primary); r < 4.5 {
				t.Errorf("light primary_text contrast = %.2f:1, want >= 4.5", r)
			}
			if r, _ := ContrastRatio(resolved.Dark.PrimaryText, resolved.Dark.Primary); r < 4.5 {
				t.Errorf("dark primary_text contrast = %.2f:1, want >= 4.5", r)
			}
			pub := resolved.Public()
			if pub == nil {
				t.Fatal("expected non-nil PublicBranding")
			}
			if pub.CSSText == "" || pub.Light == nil || pub.Dark == nil || len(pub.Scales) != 5 {
				t.Fatalf("incomplete PublicBranding palette fields: %+v", pub)
			}
		})
	}
}

func TestValidateBranding_WCAGContrastRejections(t *testing.T) {
	cases := []struct {
		name        string
		cfg         BrandingConfig
		wantPathSub string
		wantMsgSub  string
	}{
		{
			name: "light primary low contrast on white surface",
			cfg: BrandingConfig{
				Palette: &BrandingPaletteConfig{
					Light: &BrandingSemanticMode{
						Primary: "#eab308",
					},
				},
			},
			wantPathSub: "server.hub.branding.palette.light.primary",
			wantMsgSub:  "minimum WCAG AA is 4.50:1",
		},
		{
			name: "explicit white primary_text on bright dark-mode primary",
			cfg: BrandingConfig{
				AccentColor: "#d97706",
				Palette: &BrandingPaletteConfig{
					Dark: &BrandingSemanticMode{
						PrimaryText: "#ffffff",
					},
				},
			},
			wantPathSub: "server.hub.branding.palette.dark.primary_text",
			wantMsgSub:  "minimum WCAG AA is 4.50:1",
		},
		{
			name: "light text_muted too faint against surface",
			cfg: BrandingConfig{
				Palette: &BrandingPaletteConfig{
					Light: &BrandingSemanticMode{
						TextMuted: "#94a3b8",
					},
				},
			},
			wantPathSub: "server.hub.branding.palette.light.text_muted",
			wantMsgSub:  "minimum WCAG AA is 4.50:1",
		},
		{
			name: "dead-zone primary-600 fails Shoelace button contrast",
			cfg: BrandingConfig{
				Palette: &BrandingPaletteConfig{
					Primary: BrandingScale{
						"600": "#777777",
					},
				},
			},
			wantPathSub: "server.hub.branding.palette.primary.600",
			wantMsgSub:  "minimum WCAG AA is 4.50:1",
		},
		{
			name: "bright primary-600 fails light Shoelace white-foreground contrast",
			cfg: BrandingConfig{
				Palette: &BrandingPaletteConfig{
					Primary: BrandingScale{
						"600": "#eab308",
					},
				},
			},
			wantPathSub: "server.hub.branding.palette.primary.600",
			wantMsgSub:  "minimum WCAG AA is 4.50:1",
		},
		{
			name: "bright success-600 fails light Shoelace white-foreground contrast",
			cfg: BrandingConfig{
				Palette: &BrandingPaletteConfig{
					Success: BrandingScale{
						"600": "#eab308",
					},
				},
			},
			wantPathSub: "server.hub.branding.palette.success.600",
			wantMsgSub:  "minimum WCAG AA is 4.50:1",
		},
		{
			name: "dark primary-300 fails dark Shoelace neutral-800 foreground contrast",
			cfg: BrandingConfig{
				Palette: &BrandingPaletteConfig{
					Primary: BrandingScale{
						"300": "#1e3a8a",
					},
				},
			},
			wantPathSub: "server.hub.branding.palette.primary.300",
			wantMsgSub:  "dark --sl-color-primary-600 (step 300)",
		},
		{
			name: "dark primary-400 fails dark Shoelace hover neutral-800 foreground contrast",
			cfg: BrandingConfig{
				Palette: &BrandingPaletteConfig{
					Primary: BrandingScale{
						"400": "#1e3a8a",
					},
				},
			},
			wantPathSub: "server.hub.branding.palette.primary.400",
			wantMsgSub:  "minimum WCAG AA is 4.50:1",
		},
		{
			name: "neutral-600 fails 3.0 UI border contrast on light surface",
			cfg: BrandingConfig{
				Palette: &BrandingPaletteConfig{
					Neutral: BrandingScale{
						"600": "#cbd5e1",
					},
				},
			},
			wantPathSub: "server.hub.branding.palette.neutral.600",
			wantMsgSub:  "3.00:1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := ValidateBranding(&tc.cfg)
			if len(errs) == 0 {
				t.Fatal("expected WCAG validation error, got none")
			}
			matched := false
			for _, e := range errs {
				if strings.Contains(e.Path, tc.wantPathSub) && strings.Contains(e.Message, tc.wantMsgSub) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("errors %v did not contain path %q and message %q", errs, tc.wantPathSub, tc.wantMsgSub)
			}

			fallback, resolveErrs := ResolveBranding(&tc.cfg)
			if len(resolveErrs) == 0 {
				t.Fatal("expected ResolveBranding errors")
			}
			if !fallback.Malformed || fallback.IsCustomized() || fallback.Name != DefaultBrandName {
				t.Fatalf("expected Malformed stock fallback, got %+v", fallback)
			}
		})
	}
}

func TestValidateBranding_AssetsAndSVGSafety(t *testing.T) {
	pngURI := minimalPNGDataURI(t)
	safeSVG := svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><circle cx="12" cy="12" r="10" fill="#0d9488"/></svg>`)

	resolved, errs := ResolveBranding(&BrandingConfig{
		Name:     "Acme Engineering Cloud Platform",
		Subtitle: "Internal Agent Hub",
		Logo:     &BrandingLogoConfig{Light: safeSVG},
		Icons:    &BrandingIconsConfig{Favicon: "https://cdn.example.com/favicon.svg", Icon192: pngURI},
	})
	if len(errs) > 0 {
		t.Fatalf("unexpected valid asset errors: %v", errs)
	}
	if resolved.ShortName != "Acme Engineering Cloud P" {
		t.Errorf("ShortName = %q, want 24-rune truncation", resolved.ShortName)
	}
	if !strings.HasPrefix(resolved.LogoLight, "/brand/logo-light?v=") {
		t.Errorf("LogoLight = %q, want /brand/logo-light?v=<sha8>", resolved.LogoLight)
	}
	if resolved.LogoDark != resolved.LogoLight {
		t.Errorf("LogoDark = %q, want fallback to LogoLight %q", resolved.LogoDark, resolved.LogoLight)
	}
	if resolved.AppleTouchIconURL != resolved.Icon192URL {
		t.Errorf("AppleTouchIconURL = %q, want fallback to Icon192URL %q", resolved.AppleTouchIconURL, resolved.Icon192URL)
	}
	if resolved.NotificationIconURL != resolved.Icon192URL {
		t.Errorf("NotificationIconURL = %q, want %q", resolved.NotificationIconURL, resolved.Icon192URL)
	}

	rejectCases := []struct {
		name string
		cfg  BrandingConfig
	}{
		{
			name: "http URL rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: "http://cdn.example.com/logo.svg"}},
		},
		{
			name: "protocol-relative path rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: "//evil.example.com/logo.svg"}},
		},
		{
			name: "path traversal rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: "/assets/../secret.svg"}},
		},
		{
			name: "same-origin /auth/logout route rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: "/auth/logout"}},
		},
		{
			name: "same-origin /auth prefix with image suffix rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: "/auth/logout/logo.svg"}},
		},
		{
			name: "same-origin /api prefix rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: "/api/v1/export.png"}},
		},
		{
			name: "same-origin /brand prefix rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: "/brand/logo-light.svg"}},
		},
		{
			name: "same-origin non-image path rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: "/login"}},
		},
		{
			name: "svg data URI rejected on icon_192",
			cfg:  BrandingConfig{Icons: &BrandingIconsConfig{Icon192: safeSVG}},
		},
		{
			name: "invalid PNG magic bytes rejected",
			cfg:  BrandingConfig{Icons: &BrandingIconsConfig{Icon192: "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("not-a-png-header"))}},
		},
		{
			name: "svg script element rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)}},
		},
		{
			name: "svg foreignObject rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><foreignObject><div>x</div></foreignObject></svg>`)}},
		},
		{
			name: "svg onload handler rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`)}},
		},
		{
			name: "svg javascript href rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><a href="javascript:alert(1)"><rect width="10" height="10"/></a></svg>`)}},
		},
		{
			name: "svg DOCTYPE ENTITY rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<!DOCTYPE svg [<!ENTITY xxe "boom">]><svg xmlns="http://www.w3.org/2000/svg"/>`)}},
		},
		{
			name: "svg xml-stylesheet processing instruction rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<?xml-stylesheet type="text/xsl" href="javascript:alert(1)"?><svg xmlns="http://www.w3.org/2000/svg"/>`)}},
		},
		{
			name: "svg style element @import rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><style>@import url("https://evil.example/x.css");</style></svg>`)}},
		},
		{
			name: "svg style element expression() rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><style>rect { width: expression(alert(1)); }</style></svg>`)}},
		},
		{
			name: "svg style element javascript URI rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><style>rect { fill: url(javascript:alert(1)); }</style></svg>`)}},
		},
		{
			name: "svg style element CSS backslash escape rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><style>@\69mport "https://evil.example/x.css";</style></svg>`)}},
		},
		{
			name: "svg style element comment-split @import rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><style>@im<!--x-->port url("https://evil.example/x.css");</style></svg>`)}},
		},
		{
			name: "svg style element child-element-split @import rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><style>@im<g>z</g>port url("https://evil.example/x.css");</style></svg>`)}},
		},
		{
			name: "svg style element child-element-split javascript URI rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><style>rect{fill:url(java<desc>z</desc>script:alert(1))}</style></svg>`)}},
		},
		{
			name: "svg nested style element rejected",
			cfg:  BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><style>@im<style>z</style>port url("https://evil.example/x.css");</style></svg>`)}},
		},
		{
			name: "oversized single asset > 128 KiB rejected",
			cfg: BrandingConfig{
				Logo: &BrandingLogoConfig{
					Light: svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><!-- ` + strings.Repeat("a", MaxBrandAssetBytes) + ` --></svg>`),
				},
			},
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			if errs := ValidateBranding(&tc.cfg); len(errs) == 0 {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}

	// Oversized total > 512 KiB across 5 valid 110 KiB SVGs.
	chunkSVG := svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg"><!-- ` + strings.Repeat("x", 110<<10) + ` --></svg>`)
	totalErrs := ValidateBranding(&BrandingConfig{
		Logo: &BrandingLogoConfig{
			Light: chunkSVG,
			Dark:  chunkSVG,
		},
		Icons: &BrandingIconsConfig{
			Favicon:        chunkSVG,
			AppleTouchIcon: "https://cdn.example.com/a.png",
		},
	})
	if len(totalErrs) != 0 {
		t.Fatalf("330 KiB across 3 SVGs should pass, got: %v", totalErrs)
	}

	bigPNGPayload := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0}, 110<<10)...)
	bigPNG := "data:image/png;base64," + base64.StdEncoding.EncodeToString(bigPNGPayload)
	exceedTotalErrs := ValidateBranding(&BrandingConfig{
		Logo: &BrandingLogoConfig{
			Light: bigPNG,
			Dark:  bigPNG,
		},
		Icons: &BrandingIconsConfig{
			Favicon:        bigPNG,
			AppleTouchIcon: bigPNG,
			Icon192:        bigPNG,
		},
	})
	if len(exceedTotalErrs) == 0 {
		t.Fatal("expected > 512 KiB total asset error across 5 slots, got none")
	}

	// Valid static same-origin image path (outside reserved Hub prefixes) and standard <?xml?> + benign <style> SVG pass.
	xmlDeclSVG := svgDataURI(`<?xml version="1.0" encoding="UTF-8"?><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><style>.mark { fill: #0d9488; }</style><circle class="mark" cx="8" cy="8" r="6"/></svg>`)
	validPathCfg := BrandingConfig{
		Logo:  &BrandingLogoConfig{Light: "/assets/custom-logo.svg", Dark: xmlDeclSVG},
		Icons: &BrandingIconsConfig{Favicon: "/favicon.ico"},
	}
	if errs := ValidateBranding(&validPathCfg); len(errs) > 0 {
		t.Fatalf("expected valid same-origin image paths to pass, got: %v", errs)
	}
}

func TestResolveBranding_NeutralScaleOverridesMatchSemanticBgAndSurface(t *testing.T) {
	// Light neutral.50 override must re-derive light.primary to primary-600 and pass AA,
	// matching the equivalent palette.light.bg override.
	viaLightBg, errs := ResolveBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Light: &BrandingSemanticMode{Bg: "#fafaf9"},
		},
	})
	if len(errs) > 0 {
		t.Fatalf("palette.light.bg=#fafaf9 unexpected errors: %v", errs)
	}

	viaNeutral50, errs := ResolveBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Neutral: BrandingScale{"50": "#fafaf9"},
		},
	})
	if len(errs) > 0 {
		t.Fatalf("palette.neutral.50=#fafaf9 unexpected errors: %v", errs)
	}
	if viaNeutral50.Light.Bg != "#fafaf9" {
		t.Errorf("viaNeutral50.Light.Bg = %q, want #fafaf9", viaNeutral50.Light.Bg)
	}
	if viaNeutral50.Light.Primary != viaLightBg.Light.Primary {
		t.Errorf("viaNeutral50.Light.Primary = %q, want %q (same as palette.light.bg)", viaNeutral50.Light.Primary, viaLightBg.Light.Primary)
	}
	if viaNeutral50.Light.Primary != DefaultPrimaryScale()["600"] {
		t.Errorf("viaNeutral50.Light.Primary = %q, want primary-600 %q", viaNeutral50.Light.Primary, DefaultPrimaryScale()["600"])
	}
	// Dark mode was not touched by neutral.50, so dark primary stays stock.
	if viaNeutral50.Dark.Primary != DefaultDarkSemanticMode().Primary {
		t.Errorf("viaNeutral50.Dark.Primary = %q, want untouched stock %q", viaNeutral50.Dark.Primary, DefaultDarkSemanticMode().Primary)
	}

	// Dark neutral 900/800 overrides must similarly re-derive dark primary tokens consistently
	// with palette.dark.bg / palette.dark.surface without perturbing light mode.
	viaDarkBgSurface, errs := ResolveBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Dark: &BrandingSemanticMode{Bg: "#0c0a09", Surface: "#1c1917"},
		},
	})
	if len(errs) > 0 {
		t.Fatalf("palette.dark.{bg,surface} unexpected errors: %v", errs)
	}

	viaDarkNeutral, errs := ResolveBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Neutral: BrandingScale{"900": "#0c0a09", "800": "#1c1917"},
		},
	})
	if len(errs) > 0 {
		t.Fatalf("palette.neutral.{900,800} unexpected errors: %v", errs)
	}
	if viaDarkNeutral.Dark.Primary != viaDarkBgSurface.Dark.Primary ||
		viaDarkNeutral.Dark.PrimaryHover != viaDarkBgSurface.Dark.PrimaryHover ||
		viaDarkNeutral.Dark.PrimaryActive != viaDarkBgSurface.Dark.PrimaryActive ||
		viaDarkNeutral.Dark.PrimaryText != viaDarkBgSurface.Dark.PrimaryText {
		t.Errorf("dark neutral override primary tokens %+v != explicit dark bg/surface tokens %+v", viaDarkNeutral.Dark, viaDarkBgSurface.Dark)
	}
	if viaDarkNeutral.Light.Primary != DefaultLightSemanticMode().Primary {
		t.Errorf("viaDarkNeutral.Light.Primary = %q, want untouched stock %q", viaDarkNeutral.Light.Primary, DefaultLightSemanticMode().Primary)
	}
}

func TestValidateBranding_SameOriginPathEncodingAndHTTPSQuotes(t *testing.T) {
	rejectURIs := []struct {
		name string
		uri  string
	}{
		// Percent-encoded dot-segment traversal variants
		{"encoded .. lowercase", "/x/%2e%2e/api/v1/foo.png"},
		{"encoded .. mixed-case %2E.", "/x/%2E./api/v1/foo.png"},
		{"encoded .. mixed-case .%2e", "/x/.%2e/api/v1/foo.png"},
		{"encoded .. uppercase %2E%2E", "/x/%2E%2E/auth/logout.svg"},
		// Double-encoded traversal and prefix variants
		{"double-encoded ..", "/x/%252e%252e/api/v1/foo.png"},
		{"double-encoded reserved prefix", "/%2561pi/v1/foo.png"},
		// Percent-encoded reserved prefixes, slashes, backslashes, and spaces
		{"encoded /api prefix", "/%61pi/v1/foo.png"},
		{"encoded /AUTH prefix", "/%41UTH/logout.png"},
		{"encoded slash traversal", "/assets%2f..%2fapi/v1/foo.png"},
		{"encoded backslash", "/assets%5clogo.png"},
		{"encoded space in same-origin path", "/assets/my%20logo.png"},
		// Mixed-case literal reserved prefixes with valid image extensions
		{"mixed-case /API prefix", "/API/v1/foo.png"},
		{"mixed-case /AuTh prefix", "/AuTh/logout.svg"},
		{"mixed-case /BrAnD prefix", "/BrAnD/logo-light.svg"},
		{"mixed-case /EvEnTs prefix", "/EvEnTs/stream.png"},
		{"mixed-case /.WeLl-KnOwN prefix", "/.WeLl-KnOwN/logo.svg"},
		{"mixed-case /HeAlThZ prefix", "/HeAlThZ/check.png"},
		{"mixed-case /ReAdYz prefix", "/ReAdYz/check.ico"},
		// Literal dot segments, empty segments, backslashes, quotes/metacharacters, and C1/bidi controls
		{"leading ./ segment", "/./logo.svg"},
		{"leading ../ segment", "/../logo.svg"},
		{"interior ./ segment", "/assets/./logo.svg"},
		{"interior ../ segment", "/assets/../logo.svg"},
		{"empty interior // segment", "/assets//logo.svg"},
		{"backslash in same-origin path", `/assets\logo.svg`},
		{"double quote in same-origin path", `/assets/a"b.png`},
		{"single quote in same-origin path", `/assets/a'b.png`},
		{"parentheses in same-origin path", `/assets/a(b).png`},
		{"angle brackets in same-origin path", `/assets/a<b>.png`},
		{"C1 control in same-origin path", "/assets/logo\u0085.svg"},
		{"bidi override in same-origin path", "/assets/logo\u202e.svg"},
		// Quotes, parens, angle brackets, backticks, and backslashes in https:// URLs
		{"double quote and paren in https URL", `https://e.com/a")x.png`},
		{"single quote in https URL", `https://e.com/a'x.png`},
		{"parentheses in https URL", `https://e.com/a(1).png`},
		{"angle brackets in https URL", `https://e.com/a<x>.png`},
		{"backtick in https URL", "https://e.com/a`x.png"},
		{"backslash in https URL", `https://e.com/a\x.png`},
		{"bidi override in https URL", "https://e.com/a\u202ex.png"},
	}

	for _, tc := range rejectURIs {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			cfg := BrandingConfig{Logo: &BrandingLogoConfig{Light: tc.uri}}
			if errs := ValidateBranding(&cfg); len(errs) == 0 {
				t.Fatalf("expected validation error for URI %q, got none", tc.uri)
			}
		})
	}

	// Bidi override and C1 control in display names are also rejected.
	for _, badName := range []string{"Acme\u202eevil", "Acme\u0085Cloud"} {
		if errs := ValidateBranding(&BrandingConfig{Name: badName}); len(errs) == 0 {
			t.Fatalf("expected validation error for Name %q, got none", badName)
		}
	}

	// Valid static same-origin paths and https URLs continue to pass.
	validURIs := []string{
		"/assets/custom-logo.svg",
		"/static/v2/acme_brand-dark@2x.png",
		"/favicon.ico",
		"https://cdn.example.com/brand/logo-v2.svg?rev=1",
	}
	for _, u := range validURIs {
		cfg := BrandingConfig{Logo: &BrandingLogoConfig{Light: u}}
		if errs := ValidateBranding(&cfg); len(errs) > 0 {
			t.Fatalf("expected valid URI %q to pass, got: %v", u, errs)
		}
	}
}

func TestValidateBranding_DarkBadgeCompositeContrast(t *testing.T) {
	// Branch 1: Custom ramp step 300 fails both dark Shoelace button contrast (against neutral-800)
	// and dark badge composite contrast (20% step 500 over dark.surface) while untouched steps
	// (600, 400, 800, 100) do not produce spurious errors.
	errs := ValidateBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Success: BrandingScale{"300": "#334155"},
		},
	})
	if len(errs) != 2 {
		t.Fatalf("expected 2 errors on success.300 (dark Shoelace button + dark badge contrast), got %d: %v", len(errs), errs)
	}
	var sawButton, sawBadge bool
	for _, e := range errs {
		if e.Path != "server.hub.branding.palette.success.300" {
			t.Errorf("unexpected error path: %+v", e)
		}
		if strings.Contains(e.Message, "dark --sl-color-success-600 (step 300)") {
			sawButton = true
		}
		if strings.Contains(e.Message, "dark badge contrast") {
			sawBadge = true
		}
	}
	if !sawButton || !sawBadge {
		t.Errorf("expected both dark Shoelace button and dark badge errors, got: %v", errs)
	}

	// Branch 2: Custom lightish dark.surface triggers dark-badge composite checks even when ramps are stock.
	surfaceErrs := ValidateBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Dark: &BrandingSemanticMode{
				Bg:            "#0f172a",
				Surface:       "#cbd5e1",
				Text:          "#0f172a",
				TextSecondary: "#0f172a",
				TextMuted:     "#1e293b",
				Primary:       "#1d4ed8",
				PrimaryHover:  "#1e40af",
				PrimaryActive: "#1e3a8a",
				PrimaryText:   "#ffffff",
			},
			Neutral: BrandingScale{"400": "#334155"},
		},
	})
	foundDarkBadge := false
	for _, e := range surfaceErrs {
		if strings.HasSuffix(e.Path, ".300") && strings.Contains(e.Message, "dark badge contrast") {
			foundDarkBadge = true
			break
		}
	}
	if !foundDarkBadge {
		t.Fatalf("expected darkSurfaceCustomized branch to flag dark badge contrast on .300, got: %v", surfaceErrs)
	}
}

func hexHueDegrees(t *testing.T, hexStr string) float64 {
	t.Helper()
	r, g, b, err := parseHexRGB(hexStr)
	if err != nil {
		t.Fatalf("parseHexRGB(%q): %v", hexStr, err)
	}
	_, _, h := srgbToOKLCH(r, g, b)
	return h * 180.0 / math.Pi
}

func hueAngleDiffDeg(a, b float64) float64 {
	d := math.Mod(math.Abs(a-b), 360.0)
	if d > 180.0 {
		d = 360.0 - d
	}
	return d
}

func assertSameHue(t *testing.T, label, gotHex, wantHueRefHex string, maxDeg float64) {
	t.Helper()
	gotDeg := hexHueDegrees(t, gotHex)
	wantDeg := hexHueDegrees(t, wantHueRefHex)
	if diff := hueAngleDiffDeg(gotDeg, wantDeg); diff > maxDeg {
		t.Errorf("%s (%s, hue %.1f°) drifted %.1f° from %s (hue %.1f°); max %.1f°",
			label, gotHex, gotDeg, diff, wantHueRefHex, wantDeg, maxDeg)
	}
}

func TestResolveBranding_ExplicitModePrimaryPreservesHueAndSingleTokenSymmetry(t *testing.T) {
	// 1. Both palette.light.primary and palette.dark.primary set (teal) without accent_color or palette.primary:
	// hover, active, scales["primary"], and PublicBranding/CSSText must stay teal (no stock-blue leak).
	bothModes, errs := ResolveBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Light: &BrandingSemanticMode{Primary: "#0f766e"},
			Dark:  &BrandingSemanticMode{Primary: "#2dd4bf"},
		},
	})
	if len(errs) > 0 {
		t.Fatalf("explicit light+dark teal primary unexpected errors: %v", errs)
	}
	assertSameHue(t, "light.PrimaryHover", bothModes.Light.PrimaryHover, "#0f766e", 10.0)
	assertSameHue(t, "light.PrimaryActive", bothModes.Light.PrimaryActive, "#0f766e", 10.0)
	assertSameHue(t, "dark.PrimaryHover", bothModes.Dark.PrimaryHover, "#2dd4bf", 10.0)
	assertSameHue(t, "dark.PrimaryActive", bothModes.Dark.PrimaryActive, "#2dd4bf", 10.0)
	assertSameHue(t, "scales[primary][600]", bothModes.Scales["primary"]["600"], "#0f766e", 10.0)
	pub := bothModes.Public()
	if pub == nil || !strings.Contains(pub.CSSText, "--scion-primary-hover: "+bothModes.Light.PrimaryHover) {
		t.Fatalf("expected PublicBranding.CSSText to publish teal light.PrimaryHover %s", bothModes.Light.PrimaryHover)
	}

	// 2. Single-mode palette.light.primary alone (#0f766e): no stock-blue leak in light, dark, or primary scale.
	lightOnly, errs := ResolveBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Light: &BrandingSemanticMode{Primary: "#0f766e"},
		},
	})
	if len(errs) > 0 {
		t.Fatalf("light-only primary unexpected errors: %v", errs)
	}
	assertSameHue(t, "lightOnly light.PrimaryHover", lightOnly.Light.PrimaryHover, "#0f766e", 10.0)
	assertSameHue(t, "lightOnly light.PrimaryActive", lightOnly.Light.PrimaryActive, "#0f766e", 10.0)
	assertSameHue(t, "lightOnly dark.Primary", lightOnly.Dark.Primary, "#0f766e", 10.0)
	assertSameHue(t, "lightOnly dark.PrimaryHover", lightOnly.Dark.PrimaryHover, "#0f766e", 10.0)
	assertSameHue(t, "lightOnly dark.PrimaryActive", lightOnly.Dark.PrimaryActive, "#0f766e", 10.0)

	// 3. Single-mode palette.dark.primary alone (#2dd4bf): no stock-blue leak in dark, light, or primary scale.
	darkOnly, errs := ResolveBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Dark: &BrandingSemanticMode{Primary: "#2dd4bf"},
		},
	})
	if len(errs) > 0 {
		t.Fatalf("dark-only primary unexpected errors: %v", errs)
	}
	assertSameHue(t, "darkOnly dark.PrimaryHover", darkOnly.Dark.PrimaryHover, "#2dd4bf", 10.0)
	assertSameHue(t, "darkOnly dark.PrimaryActive", darkOnly.Dark.PrimaryActive, "#2dd4bf", 10.0)
	assertSameHue(t, "darkOnly light.Primary", darkOnly.Light.Primary, "#2dd4bf", 10.0)
	assertSameHue(t, "darkOnly light.PrimaryHover", darkOnly.Light.PrimaryHover, "#2dd4bf", 10.0)
	assertSameHue(t, "darkOnly light.PrimaryActive", darkOnly.Light.PrimaryActive, "#2dd4bf", 10.0)

	// 4. Split-hue explicit light (#0f766e teal) + dark (#c084fc purple): each mode keeps its own hue.
	splitHue, errs := ResolveBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Light: &BrandingSemanticMode{Primary: "#0f766e"},
			Dark:  &BrandingSemanticMode{Primary: "#c084fc"},
		},
	})
	if len(errs) > 0 {
		t.Fatalf("split-hue primary unexpected errors: %v", errs)
	}
	assertSameHue(t, "splitHue light.PrimaryHover", splitHue.Light.PrimaryHover, "#0f766e", 10.0)
	assertSameHue(t, "splitHue dark.PrimaryHover", splitHue.Dark.PrimaryHover, "#c084fc", 10.0)

	// 5. accent_color alone (#d97706 amber): both modes and scale stay amber.
	accentOnly, errs := ResolveBranding(&BrandingConfig{AccentColor: "#d97706"})
	if len(errs) > 0 {
		t.Fatalf("accent_color alone unexpected errors: %v", errs)
	}
	assertSameHue(t, "accentOnly light.Primary", accentOnly.Light.Primary, "#d97706", 12.0)
	assertSameHue(t, "accentOnly light.PrimaryHover", accentOnly.Light.PrimaryHover, "#d97706", 12.0)
	assertSameHue(t, "accentOnly dark.Primary", accentOnly.Dark.Primary, "#d97706", 12.0)
	assertSameHue(t, "accentOnly dark.PrimaryHover", accentOnly.Dark.PrimaryHover, "#d97706", 12.0)

	// 6. Pin O3: setting palette.light.primary_text alone ("#ffffff") shifts light.Primary from
	// grandfathered stock #3b82f6 (3.68:1 on white) to AA-passing primary-600 (#2563eb, 5.17:1).
	primaryTextOnly, errs := ResolveBranding(&BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Light: &BrandingSemanticMode{PrimaryText: "#ffffff"},
		},
	})
	if len(errs) > 0 {
		t.Fatalf("primary_text alone unexpected errors: %v", errs)
	}
	if primaryTextOnly.Light.Primary != DefaultPrimaryScale()["600"] {
		t.Errorf("primaryTextOnly.Light.Primary = %q, want AA-compliant primary-600 %q",
			primaryTextOnly.Light.Primary, DefaultPrimaryScale()["600"])
	}
}

func TestValidateBranding_DeterministicScaleErrorOrder(t *testing.T) {
	cfg := BrandingConfig{
		Palette: &BrandingPaletteConfig{
			Primary: BrandingScale{
				"999": "#000000",
				"500": "not-a-hex",
				"50":  "bad",
				"123": "#000000",
				"900": "nope",
			},
		},
	}
	first := ValidateBranding(&cfg)
	wantPaths := []string{
		"server.hub.branding.palette.primary.50",
		"server.hub.branding.palette.primary.500",
		"server.hub.branding.palette.primary.900",
		"server.hub.branding.palette.primary.123",
		"server.hub.branding.palette.primary.999",
	}
	gotPaths := make([]string, len(first))
	for i, e := range first {
		gotPaths[i] = e.Path
	}
	if !reflect.DeepEqual(gotPaths, wantPaths) {
		t.Fatalf("got error paths %v, want %v", gotPaths, wantPaths)
	}
	for run := 0; run < 50; run++ {
		again := ValidateBranding(&cfg)
		if !reflect.DeepEqual(again, first) {
			t.Fatalf("run %d returned different error order: %v vs %v", run, again, first)
		}
	}
}

func TestIsValidBrandSlot(t *testing.T) {
	valid := []string{
		BrandSlotLogoLight,
		BrandSlotLogoDark,
		BrandSlotFavicon,
		BrandSlotAppleTouchIcon,
		BrandSlotIcon192,
		BrandSlotIcon512,
		BrandSlotIconMaskable512,
	}
	for _, slot := range valid {
		if !IsValidBrandSlot(slot) {
			t.Errorf("IsValidBrandSlot(%q) = false, want true", slot)
		}
	}
	invalid := []string{"", "logo", "logo-light/extra", "../favicon", "LOGO-LIGHT", "favicon.svg", "unknown"}
	for _, slot := range invalid {
		if IsValidBrandSlot(slot) {
			t.Errorf("IsValidBrandSlot(%q) = true, want false", slot)
		}
	}
}

func TestValidateBranding_SVGAllowlistAndExternalRefs(t *testing.T) {
	// Valid static brand SVG using gradients, clipPath, filter, <use href="#id"/>, and <style> with url(#grad).
	richValidSVG := svgDataURI(`<?xml version="1.0" encoding="UTF-8"?>
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 32">
  <defs>
    <linearGradient id="g1" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0%" stop-color="#0d9488"/>
      <stop offset="100%" stop-color="#0f766e"/>
    </linearGradient>
    <clipPath id="c1"><rect width="32" height="32" rx="6"/></clipPath>
    <filter id="f1"><feGaussianBlur stdDeviation="1"/></filter>
    <symbol id="mark" viewBox="0 0 32 32"><path d="M4 16L16 4L28 16L16 28Z"/></symbol>
  </defs>
  <style>.badge { fill: url(#g1); }</style>
  <g clip-path="url(#c1)" filter="url(#f1)">
    <use href="#mark" class="badge"/>
  </g>
  <text x="40" y="22">Acme</text>
</svg>`)
	if errs := ValidateBranding(&BrandingConfig{Logo: &BrandingLogoConfig{Light: richValidSVG}}); len(errs) > 0 {
		t.Fatalf("expected valid rich static SVG to pass, got: %v", errs)
	}

	rejectSVGs := []struct {
		name string
		svg  string
	}{
		{"SMIL animate element", `<svg xmlns="http://www.w3.org/2000/svg"><animate attributeName="x" from="0" to="10"/></svg>`},
		{"SMIL set element", `<svg xmlns="http://www.w3.org/2000/svg"><set attributeName="onbegin" to="alert(1)"/></svg>`},
		{"SMIL animateTransform element", `<svg xmlns="http://www.w3.org/2000/svg"><animateTransform attributeName="transform" type="rotate"/></svg>`},
		{"handler element", `<svg xmlns="http://www.w3.org/2000/svg"><handler>alert(1)</handler></svg>`},
		{"image element", `<svg xmlns="http://www.w3.org/2000/svg"><image href="https://evil.example/track.png"/></svg>`},
		{"feImage filter element", `<svg xmlns="http://www.w3.org/2000/svg"><filter id="f"><feImage href="https://evil.example/x.png"/></filter></svg>`},
		{"hyperlink a element", `<svg xmlns="http://www.w3.org/2000/svg"><a href="https://evil.example"><rect width="10" height="10"/></a></svg>`},
		{"XHTML namespace element", `<svg xmlns="http://www.w3.org/2000/svg"><div xmlns="http://www.w3.org/1999/xhtml">hi</div></svg>`},
		{"use with external https href", `<svg xmlns="http://www.w3.org/2000/svg"><use href="https://evil.example/x.svg#a"/></svg>`},
		{"use with xlink:href data URI", `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><use xlink:href="data:image/svg+xml;base64,PHN2Zy8+"/></svg>`},
		{"style element external url()", `<svg xmlns="http://www.w3.org/2000/svg"><style>rect { fill: url(https://evil.example/track.svg#a); }</style></svg>`},
		{"style attribute external url()", `<svg xmlns="http://www.w3.org/2000/svg"><rect style="background:url(https://evil.example/track.png)"/></svg>`},
		{"style element data URI", `<svg xmlns="http://www.w3.org/2000/svg"><style>rect { fill: url(data:image/png;base64,AAAA); }</style></svg>`},
		{"style element image-set external URL", `<svg xmlns="http://www.w3.org/2000/svg"><style>rect { background-image: image-set("https://evil.example/track.png" 1x); }</style></svg>`},
		{"style attribute image-set external URL", `<svg xmlns="http://www.w3.org/2000/svg"><rect style='background: -webkit-image-set("https://evil.example/track.png" 1x)'/></svg>`},
		{"fill presentation attribute external url()", `<svg xmlns="http://www.w3.org/2000/svg"><rect fill="url(https://evil.example/paint.svg#g)"/></svg>`},
		{"stroke presentation attribute external url()", `<svg xmlns="http://www.w3.org/2000/svg"><rect stroke="url(https://evil.example/paint.svg#s)"/></svg>`},
		{"filter presentation attribute external url()", `<svg xmlns="http://www.w3.org/2000/svg"><rect filter="url(https://evil.example/f.svg#f)"/></svg>`},
		{"clip-path presentation attribute external url()", `<svg xmlns="http://www.w3.org/2000/svg"><rect clip-path="url(https://evil.example/c.svg#c)"/></svg>`},
		{"mask presentation attribute external url()", `<svg xmlns="http://www.w3.org/2000/svg"><rect mask="url(https://evil.example/m.svg#m)"/></svg>`},
		{"marker-end presentation attribute external url()", `<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0 L10 10" marker-end="url(https://evil.example/m.svg#a)"/></svg>`},
		{"fill presentation attribute CSS-escaped url()", `<svg xmlns="http://www.w3.org/2000/svg"><rect fill="u\72l(https://evil.example/p.svg#g)"/></svg>`},
		{"filter presentation attribute CSS-escaped url()", `<svg xmlns="http://www.w3.org/2000/svg"><rect filter="u\72l(https://evil.example/f.svg#f)"/></svg>`},
	}
	for _, tc := range rejectSVGs {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			cfg := BrandingConfig{Logo: &BrandingLogoConfig{Light: svgDataURI(tc.svg)}}
			if errs := ValidateBranding(&cfg); len(errs) == 0 {
				t.Fatalf("expected SVG validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestResolveBranding_CornersPresetsAndComposition(t *testing.T) {
	t.Run("default corners stays uncustomized", func(t *testing.T) {
		def := DefaultResolvedBranding()
		if def.Corners != BrandCornersDefault || def.HasCustomStyle {
			t.Fatalf("DefaultResolvedBranding corners=%q hasCustomStyle=%v", def.Corners, def.HasCustomStyle)
		}
		resolved, errs := ResolveBranding(&BrandingConfig{Corners: BrandCornersDefault})
		if len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if resolved.IsCustomized() || resolved.HasCustomStyle || resolved.HasCustomPalette {
			t.Fatalf("explicit default corners should remain uncustomized: %+v", resolved)
		}
		if resolved.Public() != nil || resolved.CSSText != "" {
			t.Fatalf("explicit default corners should have nil Public() and empty CSSText")
		}
	})

	t.Run("square corners without custom palette emits mode-independent radius CSS only", func(t *testing.T) {
		cfg := BrandingConfig{Corners: BrandCornersSquare}
		if cfg.IsZero() {
			t.Fatal("BrandingConfig with Corners set must not report IsZero()")
		}
		if cloned := cfg.Clone(); cloned == nil || cloned.Corners != BrandCornersSquare {
			t.Fatalf("Clone() did not preserve Corners: %+v", cloned)
		}

		resolved, errs := ResolveBranding(&cfg)
		if len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if !resolved.IsCustomized() || !resolved.HasCustomStyle || resolved.HasCustomPalette {
			t.Fatalf("unexpected flags: IsCustomized=%v HasCustomStyle=%v HasCustomPalette=%v",
				resolved.IsCustomized(), resolved.HasCustomStyle, resolved.HasCustomPalette)
		}
		if resolved.ThemeColor != DefaultBrandThemeColor {
			t.Errorf("ThemeColor = %q, want default %q", resolved.ThemeColor, DefaultBrandThemeColor)
		}
		for _, want := range []string{
			"html:root, :host, .sl-theme-light {",
			"--scion-radius-sm: 0;",
			"--scion-radius: 0;",
			"--scion-radius-md: 0;",
			"--scion-radius-lg: 0;",
			"--scion-radius-xl: 0;",
		} {
			if !strings.Contains(resolved.CSSText, want) {
				t.Errorf("CSSText missing %q:\n%s", want, resolved.CSSText)
			}
		}
		for _, forbidden := range []string{"--scion-primary:", "sl-theme-dark", "prefers-color-scheme: dark"} {
			if strings.Contains(resolved.CSSText, forbidden) {
				t.Errorf("corners-only CSSText must not contain %q:\n%s", forbidden, resolved.CSSText)
			}
		}
		pub := resolved.Public()
		if pub == nil {
			t.Fatal("expected non-nil PublicBranding")
		}
		if pub.Corners != BrandCornersSquare {
			t.Errorf("Public().Corners = %q, want %q", pub.Corners, BrandCornersSquare)
		}
		if pub.CSSText != resolved.CSSText {
			t.Errorf("Public().CSSText mismatch")
		}
		if pub.Light != nil || pub.Dark != nil || pub.Scales != nil {
			t.Errorf("corners-only PublicBranding must omit palette fields: %+v", pub)
		}
	})

	t.Run("rounded corners emits rounded radius scale", func(t *testing.T) {
		resolved, errs := ResolveBranding(&BrandingConfig{Corners: BrandCornersRounded})
		if len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		for _, want := range []string{
			"--scion-radius-sm: 0.375rem;",
			"--scion-radius: 0.75rem;",
			"--scion-radius-md: 0.75rem;",
			"--scion-radius-lg: 1rem;",
			"--scion-radius-xl: 1.25rem;",
		} {
			if !strings.Contains(resolved.CSSText, want) {
				t.Errorf("CSSText missing %q:\n%s", want, resolved.CSSText)
			}
		}
		if pub := resolved.Public(); pub == nil || pub.Corners != BrandCornersRounded {
			t.Fatalf("Public().Corners = %+v, want %q", pub, BrandCornersRounded)
		}
	})

	t.Run("corners composes with custom palette across light and dark blocks", func(t *testing.T) {
		resolved, errs := ResolveBranding(&BrandingConfig{
			AccentColor: "#0d9488",
			Corners:     BrandCornersSquare,
		})
		if len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if !resolved.HasCustomPalette || !resolved.HasCustomStyle {
			t.Fatal("expected both HasCustomPalette and HasCustomStyle to be true")
		}
		for _, want := range []string{
			"--scion-primary:",
			"--scion-radius: 0;",
			"html:root.sl-theme-dark",
			"prefers-color-scheme: dark",
		} {
			if !strings.Contains(resolved.CSSText, want) {
				t.Errorf("combined CSSText missing %q:\n%s", want, resolved.CSSText)
			}
		}
		pub := resolved.Public()
		if pub == nil || pub.Corners != BrandCornersSquare || pub.Light == nil || pub.Dark == nil || len(pub.Scales) != 5 {
			t.Fatalf("combined PublicBranding incomplete: %+v", pub)
		}
	})

	t.Run("invalid corners rejected and triggers malformed fallback", func(t *testing.T) {
		for _, bad := range []string{"pill", "SQUARE", "0; } body { color: red; }"} {
			fallback, errs := ResolveBranding(&BrandingConfig{Corners: bad})
			if len(errs) == 0 {
				t.Fatalf("expected validation error for corners=%q", bad)
			}
			if errs[0].Path != BrandingSectionKey+".corners" {
				t.Errorf("err.Path = %q, want %q", errs[0].Path, BrandingSectionKey+".corners")
			}
			for _, allowed := range []string{BrandCornersDefault, BrandCornersSquare, BrandCornersRounded} {
				if !strings.Contains(errs[0].Message, allowed) {
					t.Errorf("err.Message %q should name allowed enum value %q", errs[0].Message, allowed)
				}
			}
			if !fallback.Malformed || fallback.IsCustomized() || fallback.Corners != BrandCornersDefault {
				t.Fatalf("malformed fallback unexpected: %+v", fallback)
			}
		}
	})
}

func TestResolveBranding_FontSansPresetsGoogleFontsAndValidation(t *testing.T) {
	t.Run("default font_sans stays uncustomized", func(t *testing.T) {
		def := DefaultResolvedBranding()
		if def.FontSans != BrandFontSansDefault || def.FontSansStack != DefaultBrandFontSansStack || def.FontSansStylesheetURL != DefaultBrandFontSansURL || def.HasCustomStyle {
			t.Fatalf("DefaultResolvedBranding font_sans unexpected: %+v", def)
		}
		resolved, errs := ResolveBranding(&BrandingConfig{FontSans: BrandFontSansDefault})
		if len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if resolved.IsCustomized() || resolved.HasCustomStyle || resolved.HasCustomPalette {
			t.Fatalf("explicit default font_sans should remain uncustomized: %+v", resolved)
		}
		if resolved.Public() != nil || resolved.CSSText != "" {
			t.Fatalf("explicit default font_sans should have nil Public() and empty CSSText")
		}
	})

	t.Run("system preset omits Google Fonts URL and emits OS stack only", func(t *testing.T) {
		cfg := BrandingConfig{FontSans: BrandFontSansSystem}
		if cfg.IsZero() {
			t.Fatal("BrandingConfig with FontSans set must not report IsZero()")
		}
		if cloned := cfg.Clone(); cloned == nil || cloned.FontSans != BrandFontSansSystem {
			t.Fatalf("Clone() did not preserve FontSans: %+v", cloned)
		}

		resolved, errs := ResolveBranding(&cfg)
		if len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if !resolved.IsCustomized() || !resolved.HasCustomStyle || resolved.HasCustomPalette {
			t.Fatalf("unexpected flags: IsCustomized=%v HasCustomStyle=%v HasCustomPalette=%v",
				resolved.IsCustomized(), resolved.HasCustomStyle, resolved.HasCustomPalette)
		}
		if resolved.FontSansStylesheetURL != "" {
			t.Errorf("system preset must have empty FontSansStylesheetURL, got %q", resolved.FontSansStylesheetURL)
		}
		if resolved.FontSansStack != SystemFontSansFallback {
			t.Errorf("FontSansStack = %q, want %q", resolved.FontSansStack, SystemFontSansFallback)
		}
		if !strings.Contains(resolved.CSSText, "--scion-font-sans: "+SystemFontSansFallback+";") {
			t.Errorf("CSSText missing system --scion-font-sans:\n%s", resolved.CSSText)
		}
		for _, forbidden := range []string{"--scion-font-mono", "--scion-primary:", "sl-theme-dark", "prefers-color-scheme: dark"} {
			if strings.Contains(resolved.CSSText, forbidden) {
				t.Errorf("font_sans-only CSSText must not contain %q:\n%s", forbidden, resolved.CSSText)
			}
		}
		pub := resolved.Public()
		if pub == nil || pub.FontSans != BrandFontSansSystem || pub.CSSText != resolved.CSSText {
			t.Fatalf("unexpected PublicBranding for system font: %+v", pub)
		}
		if pub.Light != nil || pub.Dark != nil || pub.Scales != nil {
			t.Errorf("font_sans-only PublicBranding must omit palette fields: %+v", pub)
		}
	})

	t.Run("curated presets map to canonical Google Fonts display names and URLs", func(t *testing.T) {
		cases := []struct {
			slug       string
			wantFamily string
			wantURL    string
		}{
			{
				slug:       BrandFontSansIBMPlexSans,
				wantFamily: "IBM Plex Sans",
				wantURL:    "https://fonts.googleapis.com/css2?family=IBM+Plex+Sans:wght@400;500;600;700&display=swap",
			},
			{
				slug:       BrandFontSansPlusJakartaSans,
				wantFamily: "Plus Jakarta Sans",
				wantURL:    "https://fonts.googleapis.com/css2?family=Plus+Jakarta+Sans:wght@400;500;600;700&display=swap",
			},
			{
				slug:       BrandFontSansDMSans,
				wantFamily: "DM Sans",
				wantURL:    "https://fonts.googleapis.com/css2?family=DM+Sans:wght@400;500;600;700&display=swap",
			},
			{
				slug:       BrandFontSansSourceSans3,
				wantFamily: "Source Sans 3",
				wantURL:    "https://fonts.googleapis.com/css2?family=Source+Sans+3:wght@400;500;600;700&display=swap",
			},
		}
		for _, tc := range cases {
			resolved, errs := ResolveBranding(&BrandingConfig{FontSans: tc.slug})
			if len(errs) != 0 {
				t.Fatalf("preset %q unexpected errs: %v", tc.slug, errs)
			}
			if resolved.FontSans != tc.slug {
				t.Errorf("FontSans = %q, want %q", resolved.FontSans, tc.slug)
			}
			if resolved.FontSansStylesheetURL != tc.wantURL {
				t.Errorf("FontSansStylesheetURL = %q, want %q", resolved.FontSansStylesheetURL, tc.wantURL)
			}
			wantStack := "'" + tc.wantFamily + "', " + SystemFontSansFallback
			if resolved.FontSansStack != wantStack {
				t.Errorf("FontSansStack = %q, want %q", resolved.FontSansStack, wantStack)
			}
			if !strings.Contains(resolved.CSSText, "--scion-font-sans: "+wantStack+";") {
				t.Errorf("CSSText missing --scion-font-sans for %q:\n%s", tc.slug, resolved.CSSText)
			}
		}
	})

	t.Run("arbitrary Google Font family normalizes internal whitespace and composes with palette and corners", func(t *testing.T) {
		resolved, errs := ResolveBranding(&BrandingConfig{
			AccentColor: "#0d9488",
			Corners:     BrandCornersSquare,
			FontSans:    "Work   Sans",
		})
		if len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if resolved.FontSans != "Work Sans" {
			t.Errorf("FontSans = %q, want %q", resolved.FontSans, "Work Sans")
		}
		wantURL := "https://fonts.googleapis.com/css2?family=Work+Sans:wght@400;500;600;700&display=swap"
		if resolved.FontSansStylesheetURL != wantURL {
			t.Errorf("FontSansStylesheetURL = %q, want %q", resolved.FontSansStylesheetURL, wantURL)
		}
		for _, want := range []string{
			"--scion-primary:",
			"--scion-radius: 0;",
			"--scion-font-sans: 'Work Sans', " + SystemFontSansFallback + ";",
			"html:root.sl-theme-dark",
		} {
			if !strings.Contains(resolved.CSSText, want) {
				t.Errorf("combined CSSText missing %q:\n%s", want, resolved.CSSText)
			}
		}
		if strings.Contains(resolved.CSSText, "--scion-font-mono") {
			t.Errorf("CSSText must never touch --scion-font-mono:\n%s", resolved.CSSText)
		}
		pub := resolved.Public()
		if pub == nil || pub.FontSans != "Work Sans" || pub.Corners != BrandCornersSquare {
			t.Fatalf("combined PublicBranding unexpected: %+v", pub)
		}
	})

	t.Run("injection and invalid font_sans values rejected with malformed fallback", func(t *testing.T) {
		badValues := []string{
			"   ",
			" Work Sans",
			"Work Sans ",
			"  Work Sans  ",
			"-LeadingHyphen",
			"Inter'",
			`Inter"`,
			"Inter; } body { display: none",
			"Inter{color:red}",
			"Inter<script>",
			`Inter\0027`,
			"Inter\nbody{color:red}",
			"Inter\x00",
			"Inter\u202eevil",
			"Inter&family=Evil",
			"Inter?foo=bar",
			"Inter/evil",
			strings.Repeat("A", MaxBrandFontSansLen+1),
		}
		for _, bad := range badValues {
			fallback, errs := ResolveBranding(&BrandingConfig{FontSans: bad})
			if len(errs) == 0 {
				t.Fatalf("expected validation error for font_sans=%q, got none", bad)
			}
			if errs[0].Path != BrandingSectionKey+".font_sans" {
				t.Errorf("font_sans=%q err.Path = %q, want %q", bad, errs[0].Path, BrandingSectionKey+".font_sans")
			}
			if !fallback.Malformed || fallback.IsCustomized() || fallback.FontSans != BrandFontSansDefault {
				t.Fatalf("malformed fallback unexpected for %q: %+v", bad, fallback)
			}
		}
	})
}

func TestBrandingFontSans_CrossBoundaryParity(t *testing.T) {
	wantRegex := googleFontFamilyRe.String()

	// 1. JSON Schema (pkg/config/schemas/settings-v1.schema.json)
	schemaBytes, err := os.ReadFile(filepath.Join("schemas", "settings-v1.schema.json"))
	if err != nil {
		t.Fatalf("read settings-v1.schema.json: %v", err)
	}
	var schemaDoc struct {
		Defs struct {
			ServerHubBranding struct {
				Properties struct {
					FontSans struct {
						Pattern   string `json:"pattern"`
						MaxLength int    `json:"maxLength"`
					} `json:"font_sans"`
				} `json:"properties"`
			} `json:"serverHubBranding"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(schemaBytes, &schemaDoc); err != nil {
		t.Fatalf("parse settings-v1.schema.json: %v", err)
	}
	if got := schemaDoc.Defs.ServerHubBranding.Properties.FontSans.Pattern; got != wantRegex {
		t.Errorf("JSON schema font_sans.pattern = %q, want %q", got, wantRegex)
	}
	if got := schemaDoc.Defs.ServerHubBranding.Properties.FontSans.MaxLength; got != MaxBrandFontSansLen {
		t.Errorf("JSON schema font_sans.maxLength = %d, want %d", got, MaxBrandFontSansLen)
	}

	// 2. CLI localhost callback (pkg/hub/auth/localhost_server.go)
	callbackSrc, err := os.ReadFile(filepath.Join("..", "hub", "auth", "localhost_server.go"))
	if err != nil {
		t.Fatalf("read pkg/hub/auth/localhost_server.go: %v", err)
	}
	cbReMatch := regexp.MustCompile("callbackGoogleFontFamilyRe\\s*=\\s*regexp\\.MustCompile\\(`([^`]+)`\\)").FindSubmatch(callbackSrc)
	if len(cbReMatch) != 2 {
		t.Fatal("could not locate callbackGoogleFontFamilyRe in pkg/hub/auth/localhost_server.go")
	}
	if got := string(cbReMatch[1]); got != wantRegex {
		t.Errorf("localhost_server.go callbackGoogleFontFamilyRe = %q, want %q", got, wantRegex)
	}

	cbFallbackMatch := regexp.MustCompile(`callbackSystemFontSansFallback\s*=\s*"([^"]+)"`).FindSubmatch(callbackSrc)
	if len(cbFallbackMatch) != 2 {
		t.Fatal("could not locate callbackSystemFontSansFallback in pkg/hub/auth/localhost_server.go")
	}
	if got := string(cbFallbackMatch[1]); got != SystemFontSansFallback {
		t.Errorf("localhost_server.go callbackSystemFontSansFallback = %q, want %q", got, SystemFontSansFallback)
	}

	cbMapBlock := regexp.MustCompile(`(?s)callbackCuratedFontSansFamilies\s*=\s*map\[string\]string\{(.*?)\}`).FindSubmatch(callbackSrc)
	if len(cbMapBlock) != 2 {
		t.Fatal("could not locate callbackCuratedFontSansFamilies in pkg/hub/auth/localhost_server.go")
	}
	cbPresets := make(map[string]string)
	for _, m := range regexp.MustCompile(`"([^"]+)"\s*:\s*"([^"]+)"`).FindAllSubmatch(cbMapBlock[1], -1) {
		cbPresets[string(m[1])] = string(m[2])
	}
	if !reflect.DeepEqual(cbPresets, curatedFontSansFamilies) {
		t.Errorf("localhost_server.go callbackCuratedFontSansFamilies = %v, want %v", cbPresets, curatedFontSansFamilies)
	}

	// 3. Web runtime (web/src/client/branding-runtime.ts)
	tsSrc, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "client", "branding-runtime.ts"))
	if err != nil {
		t.Fatalf("read web/src/client/branding-runtime.ts: %v", err)
	}
	tsReMatch := regexp.MustCompile(`GOOGLE_FONT_FAMILY_RE\s*=\s*/([^/]+)/;`).FindSubmatch(tsSrc)
	if len(tsReMatch) != 2 {
		t.Fatal("could not locate GOOGLE_FONT_FAMILY_RE in web/src/client/branding-runtime.ts")
	}
	if got := string(tsReMatch[1]); got != wantRegex {
		t.Errorf("branding-runtime.ts GOOGLE_FONT_FAMILY_RE = %q, want %q", got, wantRegex)
	}

	tsMapBlock := regexp.MustCompile(`(?s)CURATED_FONT_SANS_FAMILIES[^=]*=\s*\{(.*?)\};`).FindSubmatch(tsSrc)
	if len(tsMapBlock) != 2 {
		t.Fatal("could not locate CURATED_FONT_SANS_FAMILIES in web/src/client/branding-runtime.ts")
	}
	tsPresets := make(map[string]string)
	for _, m := range regexp.MustCompile(`'([^']+)'\s*:\s*'([^']+)'`).FindAllSubmatch(tsMapBlock[1], -1) {
		tsPresets[string(m[1])] = string(m[2])
	}
	if !reflect.DeepEqual(tsPresets, curatedFontSansFamilies) {
		t.Errorf("branding-runtime.ts CURATED_FONT_SANS_FAMILIES = %v, want %v", tsPresets, curatedFontSansFamilies)
	}
}

func TestBrandingPalette_GoldenFixtureParity(t *testing.T) {
	type goldenInput struct {
		AccentColor string                 `json:"accentColor"`
		PaletteMode string                 `json:"paletteMode,omitempty"`
		Palette     *BrandingPaletteConfig `json:"palette"`
	}
	type goldenScenario struct {
		Name             string                   `json:"name"`
		Input            goldenInput              `json:"input"`
		HasCustomPalette bool                     `json:"hasCustomPalette"`
		Light            *BrandingSemanticMode    `json:"light"`
		Dark             *BrandingSemanticMode    `json:"dark"`
		Scales           map[string]BrandingScale `json:"scales,omitempty"`
		Errors           []string                 `json:"errors"`
	}
	type goldenFixture struct {
		Ramps            map[string]BrandingScale `json:"ramps"`
		Scenarios        []goldenScenario         `json:"scenarios"`
		DerivedScenarios []goldenScenario         `json:"derivedScenarios"`
	}

	raw, err := os.ReadFile(filepath.Join("testdata", "branding-palette-golden.json"))
	if err != nil {
		t.Fatalf("read testdata/branding-palette-golden.json: %v", err)
	}
	var fixture goldenFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("unmarshal testdata/branding-palette-golden.json: %v", err)
	}
	if len(fixture.Ramps) == 0 {
		t.Fatal("golden fixture has no ramps")
	}
	if len(fixture.Scenarios) == 0 {
		t.Fatal("golden fixture has no scenarios")
	}

	accents := make([]string, 0, len(fixture.Ramps))
	for accent := range fixture.Ramps {
		accents = append(accents, accent)
	}
	sort.Strings(accents)
	for _, accent := range accents {
		wantScale := fixture.Ramps[accent]
		t.Run("ramp/"+accent, func(t *testing.T) {
			gotScale, err := GenerateOKLCHScale(accent)
			if err != nil {
				t.Fatalf("GenerateOKLCHScale(%q) error: %v", accent, err)
			}
			if !reflect.DeepEqual(gotScale, wantScale) {
				t.Errorf("GenerateOKLCHScale(%q) = %v, want %v", accent, gotScale, wantScale)
			}
		})
	}

	runScenario := func(t *testing.T, sc goldenScenario, modeOverride string) {
		t.Helper()
		mode := sc.Input.PaletteMode
		if modeOverride != "" {
			mode = modeOverride
		}
		cfg := &BrandingConfig{
			AccentColor: sc.Input.AccentColor,
			PaletteMode: mode,
			Palette:     sc.Input.Palette,
		}
		resolved, errs := ResolveBranding(cfg)

		gotErrors := make([]string, 0, len(errs))
		for _, e := range errs {
			gotErrors = append(gotErrors, fmt.Sprintf("%s|%s", e.Path, e.Message))
		}
		sort.Strings(gotErrors)
		wantErrors := append([]string(nil), sc.Errors...)
		sort.Strings(wantErrors)
		if len(gotErrors) == 0 && len(wantErrors) == 0 {
			// Both empty.
		} else if !reflect.DeepEqual(gotErrors, wantErrors) {
			t.Errorf("errors mismatch:\n  got:  %q\n  want: %q", gotErrors, wantErrors)
		}

		if resolved.HasCustomPalette != sc.HasCustomPalette {
			t.Errorf("HasCustomPalette = %v, want %v", resolved.HasCustomPalette, sc.HasCustomPalette)
		}

		if len(sc.Errors) == 0 {
			if sc.Light == nil || sc.Dark == nil {
				t.Fatalf("passing scenario %q must specify both light and dark tokens", sc.Name)
			}
			if resolved.Light != *sc.Light {
				t.Errorf("Light mismatch:\n  got:  %+v\n  want: %+v", resolved.Light, *sc.Light)
			}
			if resolved.Dark != *sc.Dark {
				t.Errorf("Dark mismatch:\n  got:  %+v\n  want: %+v", resolved.Dark, *sc.Dark)
			}
			if len(sc.Scales) > 0 && !reflect.DeepEqual(resolved.Scales, sc.Scales) {
				t.Errorf("Scales mismatch:\n  got:  %+v\n  want: %+v", resolved.Scales, sc.Scales)
			}
		}
	}

	for _, sc := range fixture.Scenarios {
		t.Run("scenario/"+sc.Name, func(t *testing.T) {
			runScenario(t, sc, "")
		})
		t.Run("scenario-explicit-accent-only/"+sc.Name, func(t *testing.T) {
			runScenario(t, sc, BrandPaletteModeAccentOnly)
		})
	}

	if len(fixture.DerivedScenarios) == 0 {
		t.Fatal("golden fixture has no derivedScenarios")
	}
	for _, sc := range fixture.DerivedScenarios {
		t.Run("derived/"+sc.Name, func(t *testing.T) {
			runScenario(t, sc, "")
		})
	}
}

func TestBrandingConfig_PaletteModeIsZeroAndClone(t *testing.T) {
	cfg := BrandingConfig{PaletteMode: BrandPaletteModeDerived}
	if cfg.IsZero() {
		t.Fatal("BrandingConfig with only PaletteMode set must not be IsZero")
	}
	cp := cfg.Clone()
	if cp == nil {
		t.Fatal("Clone() returned nil for mode-only BrandingConfig")
	}
	if cp.PaletteMode != BrandPaletteModeDerived {
		t.Errorf("Clone().PaletteMode = %q, want %q", cp.PaletteMode, BrandPaletteModeDerived)
	}
	cp.PaletteMode = BrandPaletteModeAccentOnly
	if cfg.PaletteMode != BrandPaletteModeDerived {
		t.Errorf("mutating clone modified original PaletteMode: %q", cfg.PaletteMode)
	}
}

func TestResolveBranding_PaletteModeValidation(t *testing.T) {
	for _, valid := range []string{"", BrandPaletteModeAccentOnly, BrandPaletteModeDerived} {
		if errs := ValidateBranding(&BrandingConfig{PaletteMode: valid}); len(errs) != 0 {
			t.Errorf("ValidateBranding(PaletteMode=%q) unexpected errors: %v", valid, errs)
		}
	}

	for _, invalid := range []string{"auto", "full", "DERIVED", "derived ", "true"} {
		resolved, errs := ResolveBranding(&BrandingConfig{
			AccentColor: "#0d9488",
			PaletteMode: invalid,
		})
		if len(errs) == 0 {
			t.Errorf("ResolveBranding(PaletteMode=%q) expected validation error, got nil", invalid)
			continue
		}
		if !resolved.Malformed {
			t.Errorf("ResolveBranding(PaletteMode=%q) expected Malformed=true", invalid)
		}
		found := false
		for _, e := range errs {
			if e.Path == BrandingSectionKey+".palette_mode" {
				found = true
			}
		}
		if !found {
			t.Errorf("ResolveBranding(PaletteMode=%q) errors missing %s.palette_mode: %v", invalid, BrandingSectionKey, errs)
		}
	}
}

func TestResolveBranding_PaletteModeInertWithoutAccentOrPalette(t *testing.T) {
	resolved, errs := ResolveBranding(&BrandingConfig{PaletteMode: BrandPaletteModeDerived})
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if resolved.HasCustomPalette {
		t.Error("expected HasCustomPalette=false for derived mode without accent or palette")
	}
	if resolved.IsCustomized() {
		t.Error("expected IsCustomized()=false for derived mode without accent or palette")
	}
	if resolved.Public() != nil {
		t.Errorf("expected Public()=nil, got %+v", resolved.Public())
	}
	if resolved.CSSText != "" {
		t.Errorf("expected empty CSSText, got %q", resolved.CSSText)
	}

	// Name-only branding with derived palette_mode has no active palette and must omit paletteMode on Public().
	named, errs := ResolveBranding(&BrandingConfig{Name: "Acme", PaletteMode: BrandPaletteModeDerived})
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if named.HasCustomPalette {
		t.Error("expected HasCustomPalette=false for name + derived mode without accent")
	}
	pub := named.Public()
	if pub == nil {
		t.Fatal("expected non-nil Public() for custom name")
	}
	if pub.PaletteMode != "" {
		t.Errorf("expected empty Public().PaletteMode when palette is inert, got %q", pub.PaletteMode)
	}
}

func TestResolveBranding_PaletteModeLegacyAccentOnlyKeepsStockNeutralAndStatus(t *testing.T) {
	for _, mode := range []string{"", BrandPaletteModeAccentOnly} {
		resolved, errs := ResolveBranding(&BrandingConfig{
			AccentColor: "#0d9488",
			PaletteMode: mode,
		})
		if len(errs) != 0 {
			t.Fatalf("mode=%q unexpected errors: %v", mode, errs)
		}
		if !reflect.DeepEqual(resolved.Scales["neutral"], DefaultNeutralScale()) {
			t.Errorf("mode=%q modified neutral scale", mode)
		}
		if !reflect.DeepEqual(resolved.Scales["success"], DefaultSuccessScale()) {
			t.Errorf("mode=%q modified success scale", mode)
		}
		if !reflect.DeepEqual(resolved.Scales["warning"], DefaultWarningScale()) {
			t.Errorf("mode=%q modified warning scale", mode)
		}
		if !reflect.DeepEqual(resolved.Scales["danger"], DefaultDangerScale()) {
			t.Errorf("mode=%q modified danger scale", mode)
		}
	}
}

func TestGenerateDerivedOKLCHScales_MatrixAndWCAG(t *testing.T) {
	accents := []string{
		// Curated presets
		"#2563eb", // Cobalt Slate
		"#0d9488", // Teal Harbor
		"#059669", // Forest Moss (success collision separation)
		"#6366f1", // Indigo Iris
		"#9333ea", // Plum Berry
		"#c2410c", // Terracotta Ember
		"#e11d48", // Crimson Rose (danger collision separation)
		"#475569", // Graphite Mono
		// Edge cases & full hue sweep
		"#000000", // pure black (achromatic)
		"#ffffff", // pure white (achromatic)
		"#555555", // neutral gray (achromatic)
		"#ff0000", // saturated red
		"#00ff00", // saturated green
		"#0000ff", // saturated blue
		"#d97706", // amber (warning collision separation)
		"#eab308", // yellow (warm yellow/olive neutral guard)
		"#84cc16", // lime (warm yellow/olive neutral guard)
		"#1e3a8a", // dark navy
		"#06b6d4", // cyan
		"#ec4899", // pink
	}

	for _, accent := range accents {
		t.Run(accent, func(t *testing.T) {
			resolved, errs := ResolveBranding(&BrandingConfig{
				AccentColor: accent,
				PaletteMode: BrandPaletteModeDerived,
			})
			if len(errs) != 0 {
				t.Fatalf("derived palette for %s failed WCAG AA validation: %v", accent, errs)
			}
			if !resolved.HasCustomPalette {
				t.Fatalf("expected HasCustomPalette=true for %s", accent)
			}
			if resolved.PaletteMode != BrandPaletteModeDerived {
				t.Errorf("PaletteMode = %q, want %q", resolved.PaletteMode, BrandPaletteModeDerived)
			}
			pub := resolved.Public()
			if pub == nil || pub.PaletteMode != BrandPaletteModeDerived {
				t.Fatalf("Public().PaletteMode = %v, want %q", pub, BrandPaletteModeDerived)
			}
			if resolved.Light.Surface != "#ffffff" || resolved.Light.SurfaceRaised != "#ffffff" {
				t.Errorf("light surfaces must remain #ffffff, got surface=%s raised=%s", resolved.Light.Surface, resolved.Light.SurfaceRaised)
			}

			// Neutral scale must be monotonically decreasing in luminance and match neutralShadeAnchors within ±0.02.
			prevY := 1.1
			for _, anchor := range neutralShadeAnchors {
				hexVal := resolved.Scales["neutral"][anchor.step]
				y, err := RelativeLuminance(hexVal)
				if err != nil {
					t.Fatalf("neutral[%s]=%q invalid hex: %v", anchor.step, hexVal, err)
				}
				if y >= prevY {
					t.Errorf("neutral[%s] luminance %.4f not strictly less than previous %.4f", anchor.step, y, prevY)
				}
				prevY = y
				if diff := math.Abs(y - anchor.targetY); diff > 0.02 {
					t.Errorf("neutral[%s] luminance %.4f outside ±0.02 of target %.4f", anchor.step, y, anchor.targetY)
				}
			}
		})
	}

	// Achromatic accents must produce pure gray (r==g==b) primary and neutral scales.
	for _, ach := range []string{"#000000", "#ffffff", "#555555"} {
		scales, err := GenerateDerivedOKLCHScales(ach)
		if err != nil {
			t.Fatalf("GenerateDerivedOKLCHScales(%s): %v", ach, err)
		}
		for _, ramp := range []string{"primary", "neutral"} {
			for _, step := range ScaleSteps {
				r, g, b, err := parseHexRGB(scales[ramp][step])
				if err != nil {
					t.Fatalf("%s %s[%s]: %v", ach, ramp, step, err)
				}
				if r != g || g != b {
					t.Errorf("achromatic %s %s[%s] = %s is not pure gray", ach, ramp, step, scales[ramp][step])
				}
			}
		}
	}

	// Status collision separation: Forest Moss (#059669) near green (148°) must keep success inside [138°, 160°]
	// and Crimson Rose (#e11d48) near red (27°) must keep danger inside [18°, 36°].
	checkStatusHueBand := func(accent, scaleName string, minH, maxH float64) {
		t.Helper()
		scales, err := GenerateDerivedOKLCHScales(accent)
		if err != nil {
			t.Fatalf("GenerateDerivedOKLCHScales(%s): %v", accent, err)
		}
		r, g, b, err := parseHexRGB(scales[scaleName]["500"])
		if err != nil {
			t.Fatalf("parseHexRGB: %v", err)
		}
		_, _, hRad := srgbToOKLCH(r, g, b)
		hDeg := math.Mod(hRad*180.0/math.Pi+360.0, 360.0)
		if hDeg < minH-1.0 || hDeg > maxH+1.0 {
			t.Errorf("%s %s[500]=%s hue %.1f° outside safe band [%.0f°, %.0f°]", accent, scaleName, scales[scaleName]["500"], hDeg, minH, maxH)
		}
	}
	checkStatusHueBand("#059669", "success", 138, 160)
	checkStatusHueBand("#d97706", "warning", 65, 86)
	checkStatusHueBand("#e11d48", "danger", 18, 36)
}

func TestResolveBranding_DerivedOverridePrecedenceAndWCAGActivation(t *testing.T) {
	// 1. Scale and semantic overrides win over derived values while non-overridden scales stay derived.
	resolved, errs := ResolveBranding(&BrandingConfig{
		AccentColor: "#0d9488",
		PaletteMode: BrandPaletteModeDerived,
		Palette: &BrandingPaletteConfig{
			Neutral: BrandingScale{"50": "#ffffff"},
			Light:   &BrandingSemanticMode{Bg: "#fafafa"},
		},
	})
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if resolved.Scales["neutral"]["50"] != "#ffffff" {
		t.Errorf("neutral.50 = %s, want #ffffff", resolved.Scales["neutral"]["50"])
	}
	if resolved.Light.Bg != "#fafafa" {
		t.Errorf("light.bg = %s, want #fafafa", resolved.Light.Bg)
	}
	if reflect.DeepEqual(resolved.Scales["neutral"], DefaultNeutralScale()) {
		t.Error("expected non-overridden neutral steps to be derived, not stock")
	}
	if reflect.DeepEqual(resolved.Scales["success"], DefaultSuccessScale()) {
		t.Error("expected success scale to be derived, not stock")
	}

	// 2. Derived mode seeded from palette.light.primary without accent_color preserves explicit neutral overrides.
	seeded, errs := ResolveBranding(&BrandingConfig{
		PaletteMode: BrandPaletteModeDerived,
		Palette: &BrandingPaletteConfig{
			Neutral: BrandingScale{"50": "#ffffff"},
			Light:   &BrandingSemanticMode{Primary: "#0f766e"},
		},
	})
	if len(errs) != 0 {
		t.Fatalf("seeded derived mode unexpected errors: %v", errs)
	}
	if seeded.Scales["neutral"]["50"] != "#ffffff" {
		t.Errorf("seeded neutral.50 = %s, want #ffffff", seeded.Scales["neutral"]["50"])
	}
	if seeded.Scales["neutral"]["900"] == DefaultNeutralScale()["900"] {
		t.Errorf("seeded neutral.900 = %s matched stock default; expected derived neutral", seeded.Scales["neutral"]["900"])
	}

	// 3. Derived mode activates full WCAG matrix: bad light text_muted, bad status 600, bad neutral 800 all fail.
	if errs := ValidateBranding(&BrandingConfig{
		AccentColor: "#0d9488",
		PaletteMode: BrandPaletteModeDerived,
		Palette: &BrandingPaletteConfig{
			Light: &BrandingSemanticMode{TextMuted: "#cccccc"},
		},
	}); len(errs) == 0 {
		t.Error("expected WCAG error for low-contrast light.text_muted in derived mode")
	}

	if errs := ValidateBranding(&BrandingConfig{
		AccentColor: "#0d9488",
		PaletteMode: BrandPaletteModeDerived,
		Palette: &BrandingPaletteConfig{
			Success: BrandingScale{"600": "#ffffff"},
		},
	}); len(errs) == 0 {
		t.Error("expected WCAG error for low-contrast success.600 in derived mode")
	}

	if errs := ValidateBranding(&BrandingConfig{
		AccentColor: "#0d9488",
		PaletteMode: BrandPaletteModeDerived,
		Palette: &BrandingPaletteConfig{
			Neutral: BrandingScale{"800": "#cccccc"},
		},
	}); len(errs) == 0 {
		t.Error("expected WCAG error for low-contrast neutral.800 in derived mode")
	}
}

func TestBrandingAgentAvatars_DefaultsValidationAndPublic(t *testing.T) {
	// 1. Default stock branding has avatars off and motion enabled, not customized.
	def := DefaultResolvedBranding()
	if def.AgentAvatars != AgentAvatarsOff {
		t.Errorf("default AgentAvatars = %q, want %q", def.AgentAvatars, AgentAvatarsOff)
	}
	if def.AgentAvatarMotion != AgentAvatarMotionEnabled {
		t.Errorf("default AgentAvatarMotion = %q, want %q", def.AgentAvatarMotion, AgentAvatarMotionEnabled)
	}
	if def.AgentAvatarsEnabled() {
		t.Error("default AgentAvatarsEnabled() = true, want false")
	}
	if def.AgentAvatarMotionEnabled() {
		t.Error("default AgentAvatarMotionEnabled() = true, want false when avatars are off")
	}
	if def.IsCustomized() {
		t.Error("default branding must not be customized")
	}
	if pub := def.Public(); pub != nil {
		t.Errorf("default Public() = %+v, want nil", pub)
	}

	// 2. Enabling pocket-bots with default motion customizes PublicBranding.
	pb, errs := ResolveBranding(&BrandingConfig{AgentAvatars: AgentAvatarsPocketBots})
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding(pocket-bots) errors: %v", errs)
	}
	if !pb.AgentAvatarsEnabled() || !pb.AgentAvatarMotionEnabled() {
		t.Errorf("expected avatars and motion enabled: avatars=%v motion=%v", pb.AgentAvatarsEnabled(), pb.AgentAvatarMotionEnabled())
	}
	pub := pb.Public()
	if pub == nil || pub.AgentAvatars != AgentAvatarsPocketBots || pub.AgentAvatarMotion != AgentAvatarMotionEnabled {
		t.Fatalf("unexpected PublicBranding for pocket-bots: %+v", pub)
	}

	// 3. Motion preference is stored independently of avatar selection.
	motionOnly, errs := ResolveBranding(&BrandingConfig{
		AgentAvatars:      AgentAvatarsOff,
		AgentAvatarMotion: AgentAvatarMotionDisabled,
	})
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding(off + motion disabled) errors: %v", errs)
	}
	if motionOnly.AgentAvatarsEnabled() || motionOnly.AgentAvatarMotionEnabled() {
		t.Errorf("expected both disabled when off + motion disabled")
	}
	if !motionOnly.IsCustomized() {
		t.Error("expected IsCustomized() true when motion is explicitly disabled")
	}
	pubMotionOnly := motionOnly.Public()
	if pubMotionOnly == nil || pubMotionOnly.AgentAvatars != "" || pubMotionOnly.AgentAvatarMotion != AgentAvatarMotionDisabled {
		t.Fatalf("unexpected PublicBranding for off + motion disabled: %+v", pubMotionOnly)
	}

	// 4. Mix mode with motion disabled.
	mixDisabled, errs := ResolveBranding(&BrandingConfig{
		AgentAvatars:      AgentAvatarsMix,
		AgentAvatarMotion: AgentAvatarMotionDisabled,
	})
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding(mix + motion disabled) errors: %v", errs)
	}
	if !mixDisabled.AgentAvatarsEnabled() || mixDisabled.AgentAvatarMotionEnabled() {
		t.Errorf("expected avatars enabled and motion disabled: avatars=%v motion=%v", mixDisabled.AgentAvatarsEnabled(), mixDisabled.AgentAvatarMotionEnabled())
	}
	pubMix := mixDisabled.Public()
	if pubMix == nil || pubMix.AgentAvatars != AgentAvatarsMix || pubMix.AgentAvatarMotion != AgentAvatarMotionDisabled {
		t.Fatalf("unexpected PublicBranding for mix + motion disabled: %+v", pubMix)
	}

	// 5. Custom installed pack slug is accepted as a valid pack identifier.
	customPack, errs := ResolveBranding(&BrandingConfig{AgentAvatars: "field-notes"})
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding(field-notes) errors = %v", errs)
	}
	if !customPack.AgentAvatarsEnabled() || customPack.AgentAvatars != "field-notes" {
		t.Errorf("unexpected resolved custom pack branding: %+v", customPack)
	}
	if pubCustom := customPack.Public(); pubCustom == nil || pubCustom.AgentAvatars != "field-notes" {
		t.Fatalf("unexpected PublicBranding for custom pack: %+v", pubCustom)
	}

	// 6. Invalid values fail closed with malformed fallback.
	if fallback, errs := ResolveBranding(&BrandingConfig{AgentAvatars: "INVALID PACK!"}); len(errs) == 0 || !fallback.Malformed {
		t.Errorf("expected malformed fallback for invalid agent_avatars, got errs=%v malformed=%v", errs, fallback.Malformed)
	}
	if fallback, errs := ResolveBranding(&BrandingConfig{AgentAvatars: "../escape"}); len(errs) == 0 || !fallback.Malformed {
		t.Errorf("expected malformed fallback for path-like agent_avatars, got errs=%v malformed=%v", errs, fallback.Malformed)
	}
	if fallback, errs := ResolveBranding(&BrandingConfig{AgentAvatarMotion: "fast"}); len(errs) == 0 || !fallback.Malformed {
		t.Errorf("expected malformed fallback for invalid agent_avatar_motion, got errs=%v malformed=%v", errs, fallback.Malformed)
	}
}

func TestBrandingAgentBadges_DefaultsValidationAndPublic(t *testing.T) {
	// 1. Default stock branding has both agent badge toggles off and is not customized.
	def := DefaultResolvedBranding()
	if def.AgentHarnessBadge != AgentBadgesOff {
		t.Errorf("default AgentHarnessBadge = %q, want %q", def.AgentHarnessBadge, AgentBadgesOff)
	}
	if def.AgentModelBadge != AgentBadgesOff {
		t.Errorf("default AgentModelBadge = %q, want %q", def.AgentModelBadge, AgentBadgesOff)
	}
	if def.AgentHarnessBadgeEnabled() {
		t.Error("default AgentHarnessBadgeEnabled() = true, want false")
	}
	if def.AgentModelBadgeEnabled() {
		t.Error("default AgentModelBadgeEnabled() = true, want false")
	}
	if def.IsCustomized() {
		t.Error("default branding must not be customized")
	}
	if pub := def.Public(); pub != nil {
		t.Errorf("default Public() = %+v, want nil", pub)
	}

	// 2. Explicit "off" for both resolves cleanly and is not customized.
	off, errs := ResolveBranding(&BrandingConfig{
		AgentHarnessBadge: AgentBadgesOff,
		AgentModelBadge:   AgentBadgesOff,
	})
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding(off/off) errors: %v", errs)
	}
	if off.AgentHarnessBadgeEnabled() || off.AgentModelBadgeEnabled() {
		t.Error("expected both badge helpers false when off/off")
	}
	if off.IsCustomized() {
		t.Error("explicit off/off must not be customized")
	}
	if pub := off.Public(); pub != nil {
		t.Errorf("explicit off/off Public() = %+v, want nil", pub)
	}

	// 3. Harness badge on, model badge off.
	harnessOnly, errs := ResolveBranding(&BrandingConfig{AgentHarnessBadge: AgentBadgesOn})
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding(on/off) errors: %v", errs)
	}
	if !harnessOnly.AgentHarnessBadgeEnabled() || harnessOnly.AgentModelBadgeEnabled() {
		t.Errorf("expected harness=true model=false, got harness=%v model=%v",
			harnessOnly.AgentHarnessBadgeEnabled(), harnessOnly.AgentModelBadgeEnabled())
	}
	if !harnessOnly.IsCustomized() {
		t.Error("expected IsCustomized() true when agent_harness_badge is on")
	}
	if pub := harnessOnly.Public(); pub == nil || pub.AgentHarnessBadge != AgentBadgesOn || pub.AgentModelBadge != "" {
		t.Fatalf("unexpected PublicBranding for harness=on/model=off: %+v", pub)
	}

	// 4. Harness badge off, model badge on.
	modelOnly, errs := ResolveBranding(&BrandingConfig{AgentModelBadge: AgentBadgesOn})
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding(off/on) errors: %v", errs)
	}
	if modelOnly.AgentHarnessBadgeEnabled() || !modelOnly.AgentModelBadgeEnabled() {
		t.Errorf("expected harness=false model=true, got harness=%v model=%v",
			modelOnly.AgentHarnessBadgeEnabled(), modelOnly.AgentModelBadgeEnabled())
	}
	if !modelOnly.IsCustomized() {
		t.Error("expected IsCustomized() true when agent_model_badge is on")
	}
	if pub := modelOnly.Public(); pub == nil || pub.AgentHarnessBadge != "" || pub.AgentModelBadge != AgentBadgesOn {
		t.Fatalf("unexpected PublicBranding for harness=off/model=on: %+v", pub)
	}

	// 5. Both on.
	bothOn, errs := ResolveBranding(&BrandingConfig{
		AgentHarnessBadge: AgentBadgesOn,
		AgentModelBadge:   AgentBadgesOn,
	})
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding(on/on) errors: %v", errs)
	}
	if !bothOn.AgentHarnessBadgeEnabled() || !bothOn.AgentModelBadgeEnabled() {
		t.Error("expected both badge helpers true when on/on")
	}
	if !bothOn.IsCustomized() {
		t.Error("expected IsCustomized() true when both badges are on")
	}
	if pub := bothOn.Public(); pub == nil || pub.AgentHarnessBadge != AgentBadgesOn || pub.AgentModelBadge != AgentBadgesOn {
		t.Fatalf("unexpected PublicBranding for on/on: %+v", pub)
	}

	// 6. Invalid values fail closed with malformed fallback.
	if fallback, errs := ResolveBranding(&BrandingConfig{AgentHarnessBadge: "always"}); len(errs) == 0 || !fallback.Malformed {
		t.Errorf("expected malformed fallback for invalid agent_harness_badge, got errs=%v malformed=%v", errs, fallback.Malformed)
	}
	if fallback, errs := ResolveBranding(&BrandingConfig{AgentModelBadge: "always"}); len(errs) == 0 || !fallback.Malformed {
		t.Errorf("expected malformed fallback for invalid agent_model_badge, got errs=%v malformed=%v", errs, fallback.Malformed)
	}
}

func TestIsValidBrandHarnessKey(t *testing.T) {
	valid := []string{
		"a",
		"0",
		"claude",
		"gemini-cli",
		"my_custom_harness-1",
		strings.Repeat("a", 64),
	}
	for _, k := range valid {
		if !IsValidBrandHarnessKey(k) {
			t.Errorf("IsValidBrandHarnessKey(%q) = false, want true", k)
		}
	}

	invalid := []string{
		"",
		"Claude",
		"-claude",
		"_claude",
		"a/b",
		"..",
		"../etc",
		"a..b",
		"a.b",
		"a%2fb",
		"a b",
		"a\nb",
		strings.Repeat("a", 65),
	}
	for _, k := range invalid {
		if IsValidBrandHarnessKey(k) {
			t.Errorf("IsValidBrandHarnessKey(%q) = true, want false", k)
		}
	}
}

func TestResolveBranding_HarnessIcons(t *testing.T) {
	svgData := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><circle cx="8" cy="8" r="6"/></svg>`)
	svgURI := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(svgData)
	pngURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngMagic)

	t.Run("valid custom icons resolve and stay off pre-auth Public()", func(t *testing.T) {
		cfg := &BrandingConfig{
			HarnessIcons: map[string]string{
				"claude":         svgURI,
				"my_custom-icon": pngURI,
			},
		}
		resolved, errs := ResolveBranding(cfg)
		if len(errs) != 0 {
			t.Fatalf("ResolveBranding errors: %v", errs)
		}
		if !resolved.IsCustomized() {
			t.Fatal("expected IsCustomized() true when HarnessIcons is non-empty")
		}
		if len(resolved.HarnessIcons) != 2 || len(resolved.HarnessAssets) != 2 {
			t.Fatalf("unexpected HarnessIcons/HarnessAssets counts: %d / %d", len(resolved.HarnessIcons), len(resolved.HarnessAssets))
		}
		if !strings.HasPrefix(resolved.HarnessIcons["claude"], "/brand/harness/claude?v=") {
			t.Errorf("unexpected claude URL: %q", resolved.HarnessIcons["claude"])
		}
		if resolved.HarnessAssets["claude"].MediaType != "image/svg+xml" {
			t.Errorf("unexpected claude MediaType: %q", resolved.HarnessAssets["claude"].MediaType)
		}
		if !strings.HasPrefix(resolved.HarnessIcons["my_custom-icon"], "/brand/harness/my_custom-icon?v=") {
			t.Errorf("unexpected custom URL: %q", resolved.HarnessIcons["my_custom-icon"])
		}

		// Pre-auth Public() must not expose harness icons (and returns nil when nothing else is customized).
		if pub := resolved.Public(); pub != nil {
			t.Errorf("expected nil Public() when only HarnessIcons is set, got %+v", pub)
		}

		// Authenticated PublicAuthenticated() includes a deep copy of HarnessIcons.
		authPub := resolved.PublicAuthenticated()
		if authPub == nil || len(authPub.HarnessIcons) != 2 {
			t.Fatalf("expected PublicAuthenticated().HarnessIcons to have 2 entries, got %+v", authPub)
		}
		if authPub.HarnessIcons["claude"] != resolved.HarnessIcons["claude"] {
			t.Errorf("authPub claude URL mismatch: %q vs %q", authPub.HarnessIcons["claude"], resolved.HarnessIcons["claude"])
		}

		// Even when other public fields are customized, Public() still omits HarnessIcons.
		cfg.AgentHarnessBadge = AgentBadgesOn
		resolved2, errs := ResolveBranding(cfg)
		if len(errs) != 0 {
			t.Fatalf("ResolveBranding errors: %v", errs)
		}
		pub2 := resolved2.Public()
		if pub2 == nil || pub2.AgentHarnessBadge != AgentBadgesOn {
			t.Fatalf("expected Public() with agentHarnessBadge=on, got %+v", pub2)
		}
		if len(pub2.HarnessIcons) != 0 {
			t.Errorf("expected Public() to omit HarnessIcons, got %+v", pub2.HarnessIcons)
		}
	})

	t.Run("entry count cap enforced at MaxBrandHarnessIcons", func(t *testing.T) {
		atCap := make(map[string]string, MaxBrandHarnessIcons)
		for i := 0; i < MaxBrandHarnessIcons; i++ {
			atCap[fmt.Sprintf("harness-%02d", i)] = pngURI
		}
		if _, errs := ResolveBranding(&BrandingConfig{HarnessIcons: atCap}); len(errs) != 0 {
			t.Fatalf("expected %d entries to succeed, got errs: %v", MaxBrandHarnessIcons, errs)
		}
		overCap := make(map[string]string, MaxBrandHarnessIcons+1)
		for k, v := range atCap {
			overCap[k] = v
		}
		overCap["harness-overflow"] = pngURI
		if _, errs := ResolveBranding(&BrandingConfig{HarnessIcons: overCap}); len(errs) == 0 {
			t.Fatalf("expected %d entries to fail entry-count cap", MaxBrandHarnessIcons+1)
		}
	})

	t.Run("total decoded bytes cap includes harness icons", func(t *testing.T) {
		// 100 KiB PNG payload (padded after PNG magic); 6 entries = 600 KiB > 512 KiB cap.
		bigPNG := make([]byte, 100<<10)
		copy(bigPNG, pngMagic)
		bigURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(bigPNG)
		icons := map[string]string{
			"h1": bigURI,
			"h2": bigURI,
			"h3": bigURI,
			"h4": bigURI,
			"h5": bigURI,
			"h6": bigURI,
		}
		if _, errs := ResolveBranding(&BrandingConfig{HarnessIcons: icons}); len(errs) == 0 {
			t.Fatal("expected total decoded bytes cap failure across harness icons")
		}
	})

	t.Run("invalid keys and non-data URIs rejected", func(t *testing.T) {
		badCases := []struct {
			name  string
			icons map[string]string
		}{
			{"traversal key", map[string]string{"../etc": svgURI}},
			{"uppercase key", map[string]string{"Claude": svgURI}},
			{"percent key", map[string]string{"a%2fb": svgURI}},
			{"https URL", map[string]string{"claude": "https://cdn.example.com/claude.png"}},
			{"same-origin path", map[string]string{"claude": "/claude.png"}},
			{"empty value", map[string]string{"claude": ""}},
			{"unsafe SVG", map[string]string{"claude": "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))}},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				if _, errs := ResolveBranding(&BrandingConfig{HarnessIcons: tc.icons}); len(errs) == 0 {
					t.Errorf("expected validation error for %s", tc.name)
				}
			})
		}
	})
}
