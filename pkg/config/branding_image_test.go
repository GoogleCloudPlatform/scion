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
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func makeTestPNG(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png %dx%d: %v", w, h, err)
	}
	return buf.Bytes()
}

func makeTestJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg %dx%d: %v", w, h, err)
	}
	return buf.Bytes()
}

func makeTestAnimatedGIF(t *testing.T, w, h int, frames int) []byte {
	t.Helper()
	pal := color.Palette{
		color.RGBA{R: 13, G: 148, B: 136, A: 255}, // frame 0: teal
		color.RGBA{R: 225, G: 29, B: 72, A: 255},  // frame 1+: crimson
	}
	g := &gif.GIF{}
	for f := 0; f < frames; f++ {
		pm := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		idx := uint8(0)
		if f > 0 {
			idx = 1
		}
		for i := range pm.Pix {
			pm.Pix[i] = idx
		}
		g.Image = append(g.Image, pm)
		g.Delay = append(g.Delay, 10)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

// makeMinimalVP8LWebP returns a valid 1x1 lossless WebP (VP8L) image.
func makeMinimalVP8LWebP() []byte {
	// Standard 1x1 lossless WebP (RIFF....WEBPVP8L...)
	raw, err := base64.StdEncoding.DecodeString("UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=")
	if err != nil {
		panic(err)
	}
	return raw
}

// makePNGHeaderBomb builds a tiny PNG (< 100 bytes) whose IHDR claims
// arbitrary width x height, triggering decompression-bomb guards in DecodeConfig.
func makePNGHeaderBomb(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write(pngMagic)

	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	writePNGChunk(&buf, "IHDR", ihdr[:])
	writePNGChunk(&buf, "IEND", nil)
	return buf.Bytes()
}

func writePNGChunk(buf *bytes.Buffer, typ string, data []byte) {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
	buf.Write(lenBuf[:])
	buf.WriteString(typ)
	buf.Write(data)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(typ))
	_, _ = crc.Write(data)
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc.Sum32())
	buf.Write(crcBuf[:])
}

func injectPNGTextChunk(t *testing.T, rawPNG []byte, keyword, text string) []byte {
	t.Helper()
	// Insert a tEXt chunk immediately before the final 12-byte IEND chunk.
	if len(rawPNG) < 20 {
		t.Fatalf("png too short")
	}
	iendOffset := len(rawPNG) - 12
	var out bytes.Buffer
	out.Write(rawPNG[:iendOffset])
	payload := append([]byte(keyword), 0)
	payload = append(payload, []byte(text)...)
	writePNGChunk(&out, "tEXt", payload)
	out.Write(rawPNG[iendOffset:])
	return out.Bytes()
}

func TestNormalizeBrandAsset_DownscaleAllSlots(t *testing.T) {
	cases := []struct {
		slot         string
		srcW, srcH   int
		wantW, wantH int
	}{
		{BrandSlotLogoLight, 1024, 256, 512, 128},
		{BrandSlotLogoDark, 400, 400, 128, 128},
		{BrandSlotLogoLight, 120, 40, 120, 40}, // no upscale
		{BrandSlotFavicon, 256, 256, 64, 64},
		{BrandSlotAppleTouchIcon, 512, 512, 180, 180},
		{BrandSlotIcon192, 600, 600, 192, 192},
		{BrandSlotIcon512, 1024, 1024, 512, 512},
		{BrandSlotIconMaskable512, 1024, 512, 512, 256},
	}

	for _, tc := range cases {
		t.Run(tc.slot, func(t *testing.T) {
			raw := makeTestPNG(t, tc.srcW, tc.srcH, color.NRGBA{R: 37, G: 99, B: 235, A: 255})
			res, err := NormalizeBrandAsset(tc.slot, "image/png", raw)
			if err != nil {
				t.Fatalf("NormalizeBrandAsset(%s): %v", tc.slot, err)
			}
			if res.MediaType != "image/png" {
				t.Fatalf("MediaType = %q, want image/png", res.MediaType)
			}
			if res.Width != tc.wantW || res.Height != tc.wantH {
				t.Fatalf("dims = %dx%d, want %dx%d", res.Width, res.Height, tc.wantW, tc.wantH)
			}
			if len(res.Data) == 0 || len(res.Data) > MaxBrandAssetBytes {
				t.Fatalf("len(Data) = %d, want 1..%d", len(res.Data), MaxBrandAssetBytes)
			}
			if !strings.HasPrefix(res.DataURL, "data:image/png;base64,") {
				t.Fatalf("unexpected DataURL prefix: %q", res.DataURL[:min(32, len(res.DataURL))])
			}
			// Verify output is a valid PNG matching reported dimensions.
			cfg, format, err := image.DecodeConfig(bytes.NewReader(res.Data))
			if err != nil {
				t.Fatalf("output not decodable: %v", err)
			}
			if format != "png" || cfg.Width != tc.wantW || cfg.Height != tc.wantH {
				t.Fatalf("decoded output = %s %dx%d, want png %dx%d", format, cfg.Width, cfg.Height, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestNormalizeBrandAsset_ConvertsJPEGWebPGIFAndStripsMetadata(t *testing.T) {
	t.Run("jpeg to png", func(t *testing.T) {
		raw := makeTestJPEG(t, 400, 400, color.RGBA{R: 13, G: 148, B: 136, A: 255})
		res, err := NormalizeBrandAsset(BrandSlotIcon192, "image/jpeg", raw)
		if err != nil {
			t.Fatalf("jpeg normalize failed: %v", err)
		}
		if res.MediaType != "image/png" || res.Width != 192 || res.Height != 192 {
			t.Fatalf("got %s %dx%d, want image/png 192x192", res.MediaType, res.Width, res.Height)
		}
	})

	t.Run("webp to png", func(t *testing.T) {
		raw := makeMinimalVP8LWebP()
		res, err := NormalizeBrandAsset(BrandSlotLogoLight, "image/webp", raw)
		if err != nil {
			t.Fatalf("webp normalize failed: %v", err)
		}
		if res.MediaType != "image/png" || res.Width != 1 || res.Height != 1 {
			t.Fatalf("got %s %dx%d, want image/png 1x1", res.MediaType, res.Width, res.Height)
		}
	})

	t.Run("animated gif decodes first frame only", func(t *testing.T) {
		raw := makeTestAnimatedGIF(t, 128, 128, 5)
		res, err := NormalizeBrandAsset(BrandSlotFavicon, "image/gif", raw)
		if err != nil {
			t.Fatalf("gif normalize failed: %v", err)
		}
		if res.MediaType != "image/png" || res.Width != 64 || res.Height != 64 {
			t.Fatalf("got %s %dx%d, want image/png 64x64", res.MediaType, res.Width, res.Height)
		}
		img, err := png.Decode(bytes.NewReader(res.Data))
		if err != nil {
			t.Fatalf("decode output png: %v", err)
		}
		r, g, b, _ := img.At(32, 32).RGBA()
		// Frame 0 is teal (13, 148, 136); frame 1+ is crimson (225, 29, 72).
		if r>>8 > 50 || g>>8 < 120 || b>>8 < 110 {
			t.Fatalf("expected frame 0 teal pixel, got rgb(%d,%d,%d)", r>>8, g>>8, b>>8)
		}
	})

	t.Run("strips png metadata chunks", func(t *testing.T) {
		raw := makeTestPNG(t, 64, 64, color.NRGBA{R: 10, G: 20, B: 30, A: 255})
		withMeta := injectPNGTextChunk(t, raw, "Comment", "SENSITIVE-EXIF-METADATA-MARKER")
		if !bytes.Contains(withMeta, []byte("SENSITIVE-EXIF-METADATA-MARKER")) {
			t.Fatal("test fixture missing metadata marker")
		}
		res, err := NormalizeBrandAsset(BrandSlotFavicon, "image/png", withMeta)
		if err != nil {
			t.Fatalf("normalize with metadata failed: %v", err)
		}
		if bytes.Contains(res.Data, []byte("SENSITIVE-EXIF-METADATA-MARKER")) {
			t.Fatal("re-encoded PNG retained tEXt metadata chunk")
		}
	})
}

func TestNormalizeBrandAsset_SVGAllowlistAndSlotPolicy(t *testing.T) {
	safeSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><circle cx="16" cy="16" r="14" fill="#0d9488"/></svg>`)

	for _, slot := range []string{BrandSlotLogoLight, BrandSlotLogoDark, BrandSlotFavicon} {
		res, err := NormalizeBrandAsset(slot, "image/svg+xml", safeSVG)
		if err != nil {
			t.Fatalf("safe SVG on %s failed: %v", slot, err)
		}
		if res.MediaType != "image/svg+xml" {
			t.Fatalf("MediaType = %q, want image/svg+xml", res.MediaType)
		}
		if !bytes.Equal(res.Data, safeSVG) {
			t.Fatalf("safe SVG bytes altered")
		}
	}

	// PNG-only slots reject SVG.
	for _, slot := range []string{BrandSlotAppleTouchIcon, BrandSlotIcon192, BrandSlotIcon512, BrandSlotIconMaskable512} {
		if _, err := NormalizeBrandAsset(slot, "image/svg+xml", safeSVG); err == nil {
			t.Fatalf("expected SVG to be rejected on slot %s", slot)
		}
	}

	// Active/unsafe SVG rejected by verifySafeSVG.
	unsafeSVGs := [][]byte{
		[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		[]byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"><rect width="10" height="10"/></svg>`),
		[]byte(`<!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "http://example.com/a.dtd"><svg xmlns="http://www.w3.org/2000/svg"/>`),
	}
	for i, bad := range unsafeSVGs {
		if _, err := NormalizeBrandAsset(BrandSlotLogoLight, "image/svg+xml", bad); err == nil {
			t.Fatalf("case %d: expected unsafe SVG to be rejected", i)
		}
	}

	// Oversize SVG (> 128 KiB) rejected even though < 4 MiB raw cap.
	bigSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><title>` + strings.Repeat("a", MaxBrandAssetBytes+10) + `</title></svg>`)
	if _, err := NormalizeBrandAsset(BrandSlotLogoLight, "image/svg+xml", bigSVG); err == nil {
		t.Fatal("expected > 128 KiB SVG to be rejected")
	}
}

func TestNormalizeBrandAsset_DecompressionBombRejectedBeforeDecode(t *testing.T) {
	cases := []struct {
		name string
		w, h uint32
	}{
		{"huge 20000x20000 bomb", 20000, 20000},
		{"width over cap", MaxBrandImageWidth + 1, 16},
		{"height over cap", 16, MaxBrandImageHeight + 1},
		{"pixels over 16MP cap", 4096, 4096}, // 16,777,216 > 16,000,000
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bomb := makePNGHeaderBomb(tc.w, tc.h)
			if len(bomb) > 100 {
				t.Fatalf("expected tiny bomb header, got %d bytes", len(bomb))
			}
			_, err := NormalizeBrandAsset(BrandSlotLogoLight, "image/png", bomb)
			if err == nil {
				t.Fatalf("expected decompression bomb %dx%d to be rejected", tc.w, tc.h)
			}
		})
	}
}

func TestNormalizeBrandAsset_MismatchedMIMECorruptAndOversize(t *testing.T) {
	validPNG := makeTestPNG(t, 32, 32, color.NRGBA{R: 1, G: 2, B: 3, A: 255})
	validJPEG := makeTestJPEG(t, 32, 32, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	validSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle cx="5" cy="5" r="4"/></svg>`)

	t.Run("mismatched MIME", func(t *testing.T) {
		mismatchCases := []struct {
			name string
			mime string
			data []byte
		}{
			{"jpeg declared as png", "image/png", validJPEG},
			{"png declared as jpeg", "image/jpeg", validPNG},
			{"svg declared as png", "image/png", validSVG},
			{"png declared as svg", "image/svg+xml", validPNG},
			{"png declared as webp", "image/webp", validPNG},
			{"unsupported mime", "image/bmp", validPNG},
			{"empty mime", "", validPNG},
		}
		for _, tc := range mismatchCases {
			if _, err := NormalizeBrandAsset(BrandSlotLogoLight, tc.mime, tc.data); err == nil {
				t.Fatalf("%s: expected rejection, got nil", tc.name)
			}
		}
	})

	t.Run("corrupt or truncated inputs", func(t *testing.T) {
		// Valid IHDR for 16x16, but corrupt IDAT payload.
		var corruptIDAT bytes.Buffer
		corruptIDAT.Write(pngMagic)
		var ihdr [13]byte
		binary.BigEndian.PutUint32(ihdr[0:4], 16)
		binary.BigEndian.PutUint32(ihdr[4:8], 16)
		ihdr[8] = 8
		ihdr[9] = 6
		writePNGChunk(&corruptIDAT, "IHDR", ihdr[:])
		writePNGChunk(&corruptIDAT, "IDAT", []byte("not-valid-zlib-data"))
		writePNGChunk(&corruptIDAT, "IEND", nil)

		corruptCases := []struct {
			name string
			mime string
			data []byte
		}{
			{"empty", "image/png", nil},
			{"random garbage", "image/png", []byte("not an image at all")},
			{"truncated png magic", "image/png", validPNG[:12]},
			{"corrupt idat", "image/png", corruptIDAT.Bytes()},
			{"truncated jpeg", "image/jpeg", validJPEG[:20]},
			{"corrupt webp", "image/webp", []byte("RIFF\x10\x00\x00\x00WEBPVP8 corrupted")},
			{"corrupt gif", "image/gif", []byte("GIF89a\x04\x00\x04\x00broken")},
		}
		for _, tc := range corruptCases {
			if _, err := NormalizeBrandAsset(BrandSlotLogoLight, tc.mime, tc.data); err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
		}
	})

	t.Run("oversize raw input", func(t *testing.T) {
		oversize := make([]byte, MaxBrandRawUploadBytes+1)
		copy(oversize, validPNG)
		if _, err := NormalizeBrandAsset(BrandSlotLogoLight, "image/png", oversize); err == nil {
			t.Fatal("expected oversize raw upload to be rejected")
		}
	})

	t.Run("unknown slot", func(t *testing.T) {
		if _, err := NormalizeBrandAsset("not-a-slot", "image/png", validPNG); err == nil {
			t.Fatal("expected unknown slot to be rejected")
		}
	})
}

func TestNormalizeBrandingAssets_NeverFetchesRemoteURLs(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	jpegRaw := makeTestJPEG(t, 400, 400, color.RGBA{R: 37, G: 99, B: 235, A: 255})
	jpegURI := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegRaw)

	cfg := &BrandingConfig{
		Logo: &BrandingLogoConfig{
			Light: srv.URL + "/remote-logo.png",
			Dark:  "/assets/same-origin.png",
		},
		Icons: &BrandingIconsConfig{
			Icon192: jpegURI,
		},
	}

	errs := NormalizeBrandingAssets(cfg)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if hits.Load() != 0 {
		t.Fatalf("remote URL was fetched %d times; hub must never fetch remote branding URLs", hits.Load())
	}
	if cfg.Logo.Light != srv.URL+"/remote-logo.png" {
		t.Fatalf("remote URL modified: %q", cfg.Logo.Light)
	}
	if cfg.Logo.Dark != "/assets/same-origin.png" {
		t.Fatalf("same-origin path modified: %q", cfg.Logo.Dark)
	}
	if !strings.HasPrefix(cfg.Icons.Icon192, "data:image/png;base64,") {
		t.Fatalf("expected Icon192 JPEG data URI to be normalised to PNG, got %q", cfg.Icons.Icon192[:min(32, len(cfg.Icons.Icon192))])
	}
}

func TestNormalizeBrandingAssetsWithPrev_PreservesStoredValidAssets(t *testing.T) {
	icoBytes := []byte{0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x10, 0x10, 0x00, 0x00, 0x01, 0x00, 0x20, 0x00, 0x00, 0x00, 0x16, 0x00, 0x00, 0x00}
	icoURI := "data:image/x-icon;base64," + base64.StdEncoding.EncodeToString(icoBytes)
	webpURI := "data:image/webp;base64," + base64.StdEncoding.EncodeToString(makeMinimalVP8LWebP())
	jpegRaw := makeTestJPEG(t, 300, 300, color.RGBA{R: 13, G: 148, B: 136, A: 255})
	jpegURI := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegRaw)

	prev := &BrandingConfig{
		Logo:  &BrandingLogoConfig{Light: webpURI},
		Icons: &BrandingIconsConfig{Favicon: icoURI},
	}

	// Unchanged stored ICO + WebP pass through untouched while a new JPEG in another slot is normalised.
	cfg := &BrandingConfig{
		Name:  "Renamed Hub",
		Logo:  &BrandingLogoConfig{Light: webpURI},
		Icons: &BrandingIconsConfig{Favicon: icoURI, Icon192: jpegURI},
	}
	if errs := NormalizeBrandingAssetsWithPrev(cfg, prev); len(errs) != 0 {
		t.Fatalf("expected unchanged stored ICO/WebP + new JPEG to succeed, got: %v", errs)
	}
	if cfg.Icons.Favicon != icoURI {
		t.Fatalf("stored ICO favicon was altered")
	}
	if cfg.Logo.Light != webpURI {
		t.Fatalf("stored WebP logo was re-encoded unexpectedly")
	}
	if !strings.HasPrefix(cfg.Icons.Icon192, "data:image/png;base64,") {
		t.Fatalf("expected new JPEG icon to be normalised to PNG")
	}

	// A new/changed ICO not present in prev is still rejected.
	newICOCfg := &BrandingConfig{
		Icons: &BrandingIconsConfig{Favicon: icoURI},
	}
	if errs := NormalizeBrandingAssetsWithPrev(newICOCfg, nil); len(errs) == 0 {
		t.Fatal("expected new ICO upload without matching prev to be rejected")
	}

	// A new decompression bomb in a changed slot is still rejected even when prev is non-nil.
	bombURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(makePNGHeaderBomb(16000, 16000))
	bombCfg := &BrandingConfig{
		Logo:  &BrandingLogoConfig{Light: webpURI, Dark: bombURI},
		Icons: &BrandingIconsConfig{Favicon: icoURI},
	}
	if errs := NormalizeBrandingAssetsWithPrev(bombCfg, prev); len(errs) == 0 {
		t.Fatal("expected new decompression bomb in changed slot to be rejected")
	}
}

func TestNormalizeBrandAsset_HarnessIconSlot(t *testing.T) {
	// Oversized 256x256 JPEG is downscaled to 64x64 PNG.
	raw := makeTestJPEG(t, 256, 256, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	norm, err := NormalizeBrandAsset(BrandSlotHarnessIcon, "image/jpeg", raw)
	if err != nil {
		t.Fatalf("NormalizeBrandAsset(harness-icon) failed: %v", err)
	}
	if norm.MediaType != "image/png" {
		t.Errorf("MediaType = %q, want image/png", norm.MediaType)
	}
	if norm.Width != 64 || norm.Height != 64 {
		t.Errorf("dimensions = %dx%d, want 64x64", norm.Width, norm.Height)
	}
	if !strings.HasPrefix(norm.DataURL, "data:image/png;base64,") {
		t.Errorf("unexpected DataURL prefix: %q", norm.DataURL[:min(32, len(norm.DataURL))])
	}

	// Safe SVG passes through unchanged; unsafe SVG is rejected.
	safeSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><rect width="16" height="16"/></svg>`)
	svgNorm, err := NormalizeBrandAsset(BrandSlotHarnessIcon, "image/svg+xml", safeSVG)
	if err != nil {
		t.Fatalf("safe SVG failed: %v", err)
	}
	if svgNorm.MediaType != "image/svg+xml" {
		t.Errorf("SVG MediaType = %q, want image/svg+xml", svgNorm.MediaType)
	}
	unsafeSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	if _, err := NormalizeBrandAsset(BrandSlotHarnessIcon, "image/svg+xml", unsafeSVG); err == nil {
		t.Fatal("expected unsafe SVG to be rejected for harness-icon slot")
	}
}

func TestNormalizeBrandingAssetsWithPrev_HarnessIcons(t *testing.T) {
	webpBytes := makeMinimalVP8LWebP()
	webpURI := "data:image/webp;base64," + base64.StdEncoding.EncodeToString(webpBytes)
	jpegURI := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(makeTestJPEG(t, 128, 128, color.RGBA{R: 40, G: 50, B: 60, A: 255}))

	prev := &BrandingConfig{
		HarnessIcons: map[string]string{
			"claude": webpURI,
		},
	}
	cfg := &BrandingConfig{
		HarnessIcons: map[string]string{
			"claude":     webpURI, // unchanged stored WebP preserved without re-encoding
			"my-harness": jpegURI, // new JPEG normalised to 64x64 PNG
		},
	}
	if errs := NormalizeBrandingAssetsWithPrev(cfg, prev); len(errs) != 0 {
		t.Fatalf("NormalizeBrandingAssetsWithPrev failed: %v", errs)
	}
	if cfg.HarnessIcons["claude"] != webpURI {
		t.Fatal("expected unchanged stored harness icon to be preserved byte-for-byte")
	}
	if !strings.HasPrefix(cfg.HarnessIcons["my-harness"], "data:image/png;base64,") {
		t.Fatalf("expected new JPEG harness icon to be normalised to PNG")
	}

	// Invalid key fails normalisation.
	badKeyCfg := &BrandingConfig{
		HarnessIcons: map[string]string{"../bad": jpegURI},
	}
	if errs := NormalizeBrandingAssetsWithPrev(badKeyCfg, prev); len(errs) == 0 {
		t.Fatal("expected invalid harness key to fail normalisation")
	}
}
