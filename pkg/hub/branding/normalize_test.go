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

package branding

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func buildMultipartRequest(t *testing.T, slot, filename, partMIME, declaredMIME string, data []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if slot != "" {
		if err := mw.WriteField("slot", slot); err != nil {
			t.Fatalf("write slot: %v", err)
		}
	}
	if declaredMIME != "" {
		if err := mw.WriteField("declared_mime", declaredMIME); err != nil {
			t.Fatalf("write declared_mime: %v", err)
		}
	}
	if data != nil {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
		if partMIME != "" {
			h.Set("Content-Type", partMIME)
		}
		pw, err := mw.CreatePart(h)
		if err != nil {
			t.Fatalf("create file part: %v", err)
		}
		if _, err := pw.Write(data); err != nil {
			t.Fatalf("write file part: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/branding/normalize-asset", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func makeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 37, G: 99, B: 235, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 13, G: 148, B: 136, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeHeaderBombPNG(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	writeChunk := func(typ string, data []byte) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(data)))
		buf.Write(l[:])
		buf.WriteString(typ)
		buf.Write(data)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(data)
		var c [4]byte
		binary.BigEndian.PutUint32(c[:], crc.Sum32())
		buf.Write(c[:])
	}
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8
	ihdr[9] = 6
	writeChunk("IHDR", ihdr[:])
	writeChunk("IEND", nil)
	return buf.Bytes()
}

func TestHandleNormalizeAsset(t *testing.T) {
	t.Run("downscales jpeg to png for icon-192", func(t *testing.T) {
		raw := makeJPEG(t, 500, 500)
		req := buildMultipartRequest(t, config.BrandSlotIcon192, "logo.jpg", "image/jpeg", "", raw)
		rr := httptest.NewRecorder()
		HandleNormalizeAsset(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
		var resp NormalizeAssetResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.MediaType != "image/png" || resp.Width != 192 || resp.Height != 192 {
			t.Fatalf("got %+v, want image/png 192x192", resp)
		}
		if !strings.HasPrefix(resp.DataURL, "data:image/png;base64,") {
			t.Fatalf("unexpected DataURL prefix")
		}
		if resp.Bytes <= 0 || resp.Bytes > config.MaxBrandAssetBytes {
			t.Fatalf("bytes = %d, want 1..%d", resp.Bytes, config.MaxBrandAssetBytes)
		}
	})

	t.Run("accepts safe svg on logo-light", func(t *testing.T) {
		svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><circle cx="8" cy="8" r="6" fill="#0d9488"/></svg>`)
		req := buildMultipartRequest(t, config.BrandSlotLogoLight, "logo.svg", "image/svg+xml", "", svg)
		rr := httptest.NewRecorder()
		HandleNormalizeAsset(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
		var resp NormalizeAssetResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.MediaType != "image/svg+xml" || !strings.HasPrefix(resp.DataURL, "data:image/svg+xml;base64,") {
			t.Fatalf("unexpected svg response: %+v", resp)
		}
	})

	t.Run("rejects decompression bomb with 422", func(t *testing.T) {
		bomb := makeHeaderBombPNG(16000, 16000)
		req := buildMultipartRequest(t, config.BrandSlotLogoLight, "bomb.png", "image/png", "", bomb)
		rr := httptest.NewRecorder()
		HandleNormalizeAsset(rr, req)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects mismatched MIME with 422", func(t *testing.T) {
		raw := makeJPEG(t, 64, 64)
		req := buildMultipartRequest(t, config.BrandSlotLogoLight, "fake.png", "image/png", "", raw)
		rr := httptest.NewRecorder()
		HandleNormalizeAsset(rr, req)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects corrupt input with 422", func(t *testing.T) {
		req := buildMultipartRequest(t, config.BrandSlotLogoLight, "bad.png", "image/png", "", []byte("corrupt-bytes"))
		rr := httptest.NewRecorder()
		HandleNormalizeAsset(rr, req)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects oversize raw upload with 413", func(t *testing.T) {
		oversize := make([]byte, config.MaxBrandRawUploadBytes+1024)
		copy(oversize, makePNG(t, 16, 16))
		req := buildMultipartRequest(t, config.BrandSlotLogoLight, "huge.png", "image/png", "", oversize)
		rr := httptest.NewRecorder()
		HandleNormalizeAsset(rr, req)
		if rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects non-POST with 405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/branding/normalize-asset", nil)
		rr := httptest.NewRecorder()
		HandleNormalizeAsset(rr, req)
		if rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rr.Code)
		}
	})
}
