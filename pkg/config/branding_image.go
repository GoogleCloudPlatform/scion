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
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"sort"
	"strings"

	"golang.org/x/image/draw"
	"golang.org/x/image/webp"
)

const (
	// MaxBrandRawUploadBytes is the maximum raw byte size accepted for a
	// branding image upload before hub-side decoding and normalisation (4 MiB).
	MaxBrandRawUploadBytes = 4 << 20

	// MaxBrandImageWidth is the maximum decoded width permitted by DecodeConfig
	// before full raster decoding (decompression-bomb guard).
	MaxBrandImageWidth = 4096

	// MaxBrandImageHeight is the maximum decoded height permitted by DecodeConfig
	// before full raster decoding (decompression-bomb guard).
	MaxBrandImageHeight = 4096

	// MaxBrandImagePixels is the maximum total pixel count (width * height)
	// permitted by DecodeConfig before full raster decoding (16 MP).
	MaxBrandImagePixels = 16_000_000
)

// BrandSlotImageSpec describes the target output dimensions and SVG policy for
// a canonical branding image slot.
type BrandSlotImageSpec struct {
	Slot      string
	MaxWidth  int
	MaxHeight int
	AllowSVG  bool
}

var brandSlotImageSpecs = map[string]BrandSlotImageSpec{
	BrandSlotLogoLight:       {Slot: BrandSlotLogoLight, MaxWidth: 512, MaxHeight: 128, AllowSVG: true},
	BrandSlotLogoDark:        {Slot: BrandSlotLogoDark, MaxWidth: 512, MaxHeight: 128, AllowSVG: true},
	BrandSlotFavicon:         {Slot: BrandSlotFavicon, MaxWidth: 64, MaxHeight: 64, AllowSVG: true},
	BrandSlotAppleTouchIcon:  {Slot: BrandSlotAppleTouchIcon, MaxWidth: 180, MaxHeight: 180, AllowSVG: false},
	BrandSlotIcon192:         {Slot: BrandSlotIcon192, MaxWidth: 192, MaxHeight: 192, AllowSVG: false},
	BrandSlotIcon512:         {Slot: BrandSlotIcon512, MaxWidth: 512, MaxHeight: 512, AllowSVG: false},
	BrandSlotIconMaskable512: {Slot: BrandSlotIconMaskable512, MaxWidth: 512, MaxHeight: 512, AllowSVG: false},
	BrandSlotHarnessIcon:     {Slot: BrandSlotHarnessIcon, MaxWidth: 64, MaxHeight: 64, AllowSVG: true},
}

// BrandSlotSpec returns the normalisation spec for a canonical branding slot.
func BrandSlotSpec(slot string) (BrandSlotImageSpec, bool) {
	spec, ok := brandSlotImageSpecs[slot]
	return spec, ok
}

// NormalizedBrandAsset is the output of NormalizeBrandAsset.
type NormalizedBrandAsset struct {
	Slot      string
	MediaType string
	Data      []byte
	DataURL   string
	Width     int
	Height    int
}

// NormalizeBrandAsset validates and normalises an uploaded branding image for
// the given canonical slot:
//
//   - Enforces MaxBrandRawUploadBytes on raw input.
//   - For SVG (logo and favicon slots only): enforces MaxBrandAssetBytes and
//     runs the existing verifySafeSVG allowlist without rasterising.
//   - For raster formats (PNG, JPEG, WebP, GIF): reads dimensions with
//     image.DecodeConfig on a bounded io.LimitReader before full decode, rejects
//     mismatched MIME/format and images exceeding MaxBrandImageWidth,
//     MaxBrandImageHeight, or MaxBrandImagePixels, decodes only the first frame
//     with pure-Go allowlisted decoders, downscales to the slot's target
//     bounding box (preserving aspect ratio, never upscaling), and re-encodes
//     as PNG (stripping metadata) within MaxBrandAssetBytes.
func NormalizeBrandAsset(slot, declaredMIME string, raw []byte) (*NormalizedBrandAsset, error) {
	spec, ok := BrandSlotSpec(slot)
	if !ok {
		return nil, fmt.Errorf("unknown branding asset slot %q", slot)
	}
	if len(raw) == 0 {
		return nil, errors.New("uploaded image must not be empty")
	}
	if len(raw) > MaxBrandRawUploadBytes {
		return nil, fmt.Errorf("uploaded image size %d bytes exceeds maximum raw upload cap of %d bytes (%d MiB)",
			len(raw), MaxBrandRawUploadBytes, MaxBrandRawUploadBytes>>20)
	}

	mime := canonicalImageMIME(declaredMIME)
	if mime == "" {
		return nil, errors.New("declared image media type is required")
	}

	if mime == "image/svg+xml" {
		if !spec.AllowSVG {
			return nil, fmt.Errorf("slot %q does not accept SVG images", slot)
		}
		if len(raw) > MaxBrandAssetBytes {
			return nil, fmt.Errorf("SVG asset size %d bytes exceeds stored limit of %d bytes (%d KiB)",
				len(raw), MaxBrandAssetBytes, MaxBrandAssetBytes>>10)
		}
		if err := verifySafeSVG(raw); err != nil {
			return nil, err
		}
		out := append([]byte(nil), raw...)
		return &NormalizedBrandAsset{
			Slot:      slot,
			MediaType: "image/svg+xml",
			Data:      out,
			DataURL:   "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(out),
		}, nil
	}

	expectedFormat, allowed := rasterMIMEFormat(mime)
	if !allowed {
		return nil, fmt.Errorf("unsupported image media type %q (allowed: image/png, image/jpeg, image/webp, image/gif, image/svg+xml)", mime)
	}

	// Header-first dimension & format check on a bounded LimitReader before full decode.
	cfg, detectedFormat, err := image.DecodeConfig(io.LimitReader(bytes.NewReader(raw), MaxBrandRawUploadBytes))
	if err != nil {
		return nil, fmt.Errorf("invalid or corrupt %s image header: %w", mime, err)
	}
	if detectedFormat != expectedFormat {
		return nil, fmt.Errorf("declared media type %q does not match detected image format %q", mime, detectedFormat)
	}
	if err := checkImageDimensions(cfg.Width, cfg.Height); err != nil {
		return nil, err
	}

	// Single-frame bounded full decode using pure-Go allowlisted decoders only.
	img, err := decodeSingleFrameRaster(expectedFormat, io.LimitReader(bytes.NewReader(raw), MaxBrandRawUploadBytes))
	if err != nil {
		return nil, fmt.Errorf("invalid or corrupt %s image payload: %w", mime, err)
	}

	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if err := checkImageDimensions(srcW, srcH); err != nil {
		return nil, err
	}

	dstW, dstH := fitInsideBox(srcW, srcH, spec.MaxWidth, spec.MaxHeight)
	encoded, finalW, finalH, err := scaleAndEncodePNGWithinBudget(img, dstW, dstH, MaxBrandAssetBytes)
	if err != nil {
		return nil, err
	}

	return &NormalizedBrandAsset{
		Slot:      slot,
		MediaType: "image/png",
		Data:      encoded,
		DataURL:   "data:image/png;base64," + base64.StdEncoding.EncodeToString(encoded),
		Width:     finalW,
		Height:    finalH,
	}, nil
}

// NormalizeBrandDataURI normalises a base64 data:image/... URI for the given
// branding slot. Non-data: URIs (such as https:// URLs or same-origin /paths)
// are returned unchanged and are never fetched.
func NormalizeBrandDataURI(raw, slot string) (string, error) {
	if raw == "" || !strings.HasPrefix(strings.ToLower(raw), "data:") {
		return raw, nil
	}
	if hasControlOrSpace(raw) {
		return "", errors.New("URI must not contain whitespace or control characters")
	}
	commaIdx := strings.IndexByte(raw, ',')
	if commaIdx < 0 {
		return "", errors.New("invalid data: URI: missing ',' payload separator")
	}
	header := strings.ToLower(raw[len("data:"):commaIdx])
	payload := raw[commaIdx+1:]
	if !strings.HasSuffix(header, ";base64") {
		return "", errors.New("data: URI must be base64-encoded (data:image/<subtype>;base64,...)")
	}
	mt := strings.TrimSuffix(header, ";base64")
	if len(payload) == 0 {
		return "", errors.New("data: URI payload must not be empty")
	}
	maxEncodedLen := ((MaxBrandRawUploadBytes + 2) / 3) * 4
	if len(payload) > maxEncodedLen+16 {
		return "", fmt.Errorf("data: asset exceeds maximum raw upload cap of %d bytes (%d MiB)",
			MaxBrandRawUploadBytes, MaxBrandRawUploadBytes>>20)
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", fmt.Errorf("invalid base64 payload in data: URI: %w", err)
	}
	norm, err := NormalizeBrandAsset(slot, mt, decoded)
	if err != nil {
		return "", err
	}
	return norm.DataURL, nil
}

// NormalizeBrandingAssets normalises every data: URI present in cfg's logo and
// icon slots in place. Remote https:// URLs and same-origin /paths are never
// fetched or modified.
func NormalizeBrandingAssets(cfg *BrandingConfig) []ValidationError {
	return NormalizeBrandingAssetsWithPrev(cfg, nil)
}

// NormalizeBrandingAssetsWithPrev normalises every new or changed data: URI
// present in cfg's logo and icon slots in place. Any slot whose data: URI is
// byte-for-byte identical to the previously stored value in prev and still
// satisfies parseBrandDataURI (including legacy stored formats such as
// image/x-icon favicons) is preserved unchanged without re-encoding. New or
// changed data: URIs are always strictly normalised and validated. Remote
// https:// URLs and same-origin /paths are never fetched or modified.
func NormalizeBrandingAssetsWithPrev(cfg, prev *BrandingConfig) []ValidationError {
	if cfg == nil {
		return nil
	}
	var errs []ValidationError
	normSlot := func(val *string, prevVal, fieldPath, slot string, pngOnly bool) {
		if val == nil || *val == "" {
			return
		}
		if !strings.HasPrefix(strings.ToLower(*val), "data:") {
			return
		}
		if prev != nil && *val == prevVal {
			if _, _, _, err := parseBrandDataURI(*val, slot, pngOnly); err == nil {
				return
			}
		}
		out, err := NormalizeBrandDataURI(*val, slot)
		if err != nil {
			errs = append(errs, ValidationError{
				Path:    BrandingSectionKey + "." + fieldPath,
				Message: err.Error(),
			})
			return
		}
		*val = out
	}

	var prevLogoLight, prevLogoDark string
	if prev != nil && prev.Logo != nil {
		prevLogoLight = prev.Logo.Light
		prevLogoDark = prev.Logo.Dark
	}
	if cfg.Logo != nil {
		normSlot(&cfg.Logo.Light, prevLogoLight, "logo.light", BrandSlotLogoLight, false)
		normSlot(&cfg.Logo.Dark, prevLogoDark, "logo.dark", BrandSlotLogoDark, false)
	}

	var prevFavicon, prevAppleTouch, prevIcon192, prevIcon512, prevIconMaskable512 string
	if prev != nil && prev.Icons != nil {
		prevFavicon = prev.Icons.Favicon
		prevAppleTouch = prev.Icons.AppleTouchIcon
		prevIcon192 = prev.Icons.Icon192
		prevIcon512 = prev.Icons.Icon512
		prevIconMaskable512 = prev.Icons.IconMaskable512
	}
	if cfg.Icons != nil {
		normSlot(&cfg.Icons.Favicon, prevFavicon, "icons.favicon", BrandSlotFavicon, false)
		normSlot(&cfg.Icons.AppleTouchIcon, prevAppleTouch, "icons.apple_touch_icon", BrandSlotAppleTouchIcon, true)
		normSlot(&cfg.Icons.Icon192, prevIcon192, "icons.icon_192", BrandSlotIcon192, true)
		normSlot(&cfg.Icons.Icon512, prevIcon512, "icons.icon_512", BrandSlotIcon512, true)
		normSlot(&cfg.Icons.IconMaskable512, prevIconMaskable512, "icons.icon_maskable_512", BrandSlotIconMaskable512, true)
	}

	if len(cfg.HarnessIcons) > 0 {
		if len(cfg.HarnessIcons) > MaxBrandHarnessIcons {
			errs = append(errs, ValidationError{
				Path:    BrandingSectionKey + ".harness_icons",
				Message: fmt.Sprintf("cannot exceed %d custom harness icons (got %d)", MaxBrandHarnessIcons, len(cfg.HarnessIcons)),
			})
			return errs
		}
		var prevHarness map[string]string
		if prev != nil {
			prevHarness = prev.HarnessIcons
		}
		keys := make([]string, 0, len(cfg.HarnessIcons))
		for k := range cfg.HarnessIcons {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !IsValidBrandHarnessKey(k) {
				errs = append(errs, ValidationError{
					Path:    BrandingSectionKey + ".harness_icons",
					Message: fmt.Sprintf("invalid harness icon key %q (must match ^[a-z0-9][a-z0-9_-]{0,63}$)", k),
				})
				continue
			}
			val := cfg.HarnessIcons[k]
			if val == "" || !strings.HasPrefix(strings.ToLower(val), "data:") {
				errs = append(errs, ValidationError{
					Path:    BrandingSectionKey + ".harness_icons." + k,
					Message: "custom harness icon must be a base64 data:image URI",
				})
				continue
			}
			if prevHarness != nil && prevHarness[k] == val {
				if _, _, _, err := parseBrandHarnessDataURI(val, k); err == nil {
					continue
				}
			}
			out, err := NormalizeBrandDataURI(val, BrandSlotHarnessIcon)
			if err != nil {
				errs = append(errs, ValidationError{
					Path:    BrandingSectionKey + ".harness_icons." + k,
					Message: err.Error(),
				})
				continue
			}
			cfg.HarnessIcons[k] = out
		}
	}
	return errs
}

func canonicalImageMIME(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, ';'); idx >= 0 {
		s = s[:idx]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func rasterMIMEFormat(mime string) (string, bool) {
	switch mime {
	case "image/png":
		return "png", true
	case "image/jpeg":
		return "jpeg", true
	case "image/webp":
		return "webp", true
	case "image/gif":
		return "gif", true
	default:
		return "", false
	}
}

func checkImageDimensions(width, height int) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("invalid image dimensions %dx%d", width, height)
	}
	if width > MaxBrandImageWidth || height > MaxBrandImageHeight {
		return fmt.Errorf("image dimensions %dx%d exceed maximum allowed %dx%d",
			width, height, MaxBrandImageWidth, MaxBrandImageHeight)
	}
	pixels := int64(width) * int64(height)
	if pixels > MaxBrandImagePixels {
		return fmt.Errorf("image pixel count %d (%dx%d) exceeds maximum allowed %d pixels",
			pixels, width, height, MaxBrandImagePixels)
	}
	return nil
}

func decodeSingleFrameRaster(format string, r io.Reader) (image.Image, error) {
	switch format {
	case "png":
		return png.Decode(r)
	case "jpeg":
		return jpeg.Decode(r)
	case "gif":
		// gif.Decode reads only the first frame (never gif.DecodeAll).
		return gif.Decode(r)
	case "webp":
		// golang.org/x/image/webp decodes only still single-frame WebP images.
		return webp.Decode(r)
	default:
		return nil, fmt.Errorf("unsupported raster format %q", format)
	}
}

// fitInsideBox returns the largest (w, h) <= (maxW, maxH) preserving srcW:srcH,
// without upscaling when src already fits inside the box.
func fitInsideBox(srcW, srcH, maxW, maxH int) (int, int) {
	if srcW <= maxW && srcH <= maxH {
		return srcW, srcH
	}
	scaleW := float64(maxW) / float64(srcW)
	scaleH := float64(maxH) / float64(srcH)
	scale := math.Min(scaleW, scaleH)
	dstW := int(math.Round(float64(srcW) * scale))
	dstH := int(math.Round(float64(srcH) * scale))
	if dstW < 1 {
		dstW = 1
	}
	if dstH < 1 {
		dstH = 1
	}
	if dstW > maxW {
		dstW = maxW
	}
	if dstH > maxH {
		dstH = maxH
	}
	return dstW, dstH
}

func scaleAndEncodePNGWithinBudget(src image.Image, dstW, dstH, maxBytes int) ([]byte, int, int, error) {
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	w, h := dstW, dstH

	for attempt := 0; attempt < 4; attempt++ {
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		if src.Bounds().Dx() == w && src.Bounds().Dy() == h {
			draw.Copy(dst, image.Point{}, src, src.Bounds(), draw.Src, nil)
		} else {
			draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
		}

		var buf bytes.Buffer
		if err := enc.Encode(&buf, dst); err != nil {
			return nil, 0, 0, fmt.Errorf("failed to encode normalised PNG: %w", err)
		}
		if buf.Len() <= maxBytes {
			return buf.Bytes(), w, h, nil
		}

		// Step down by 75% if the encoded PNG still exceeds the stored byte budget.
		nextW := int(math.Round(float64(w) * 0.75))
		nextH := int(math.Round(float64(h) * 0.75))
		if nextW < 32 || nextH < 32 || (nextW == w && nextH == h) {
			break
		}
		w, h = nextW, nextH
	}

	return nil, 0, 0, fmt.Errorf("normalised PNG exceeds stored asset limit of %d bytes (%d KiB)", maxBytes, maxBytes>>10)
}
