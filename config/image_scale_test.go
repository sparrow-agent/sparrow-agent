package config

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand"
	"strings"
	"testing"
)

func makeNoisyImage(w, h int, alpha uint8) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(42))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8(rng.Intn(256)),
				G: uint8(rng.Intn(256)),
				B: uint8(rng.Intn(256)),
				A: alpha,
			})
		}
	}
	return img
}

func TestScaleImage_ZeroLimitsPassThrough(t *testing.T) {
	raw := []byte("not-even-decoded")
	out, mime, err := ScaleImage(raw, "image/png", ImageInputLimits{})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if mime != "image/png" || !bytes.Equal(out, raw) {
		t.Fatalf("expected zero-copy pass-through")
	}
}

func TestScaleImage_JPEGDownscaleAndMaxBytes(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, makeNoisyImage(400, 200, 255), &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	orig := append([]byte(nil), buf.Bytes()...)

	// Dimension downscale preserving aspect ratio.
	out, mime, err := ScaleImage(buf.Bytes(), "image/jpeg", ImageInputLimits{MaxWidthPx: 200})
	if err != nil {
		t.Fatalf("ScaleImage dims: %v", err)
	}
	if mime != "image/jpeg" {
		t.Fatalf("mime = %q, want image/jpeg", mime)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != 200 || cfg.Height != 100 {
		t.Fatalf("resized dims = %dx%d, want 200x100", cfg.Width, cfg.Height)
	}
	if !bytes.Equal(buf.Bytes(), orig) {
		t.Fatal("input slice was mutated")
	}

	// Byte-budget compression via quality ladder / shrinking.
	budget := len(orig) / 4
	out2, mime2, err := ScaleImage(orig, "image/jpeg", ImageInputLimits{MaxBytes: budget})
	if err != nil {
		t.Fatalf("ScaleImage max_bytes=%d: %v", budget, err)
	}
	if mime2 != "image/jpeg" || len(out2) > budget {
		t.Fatalf("got mime=%s len=%d, want <= %d", mime2, len(out2), budget)
	}
}

func TestScaleImage_PNGOpaqueConvertsToJPEGWhenOversized(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, makeNoisyImage(240, 180, 255)); err != nil {
		t.Fatal(err)
	}
	orig := buf.Bytes()
	// Choose a budget smaller than shrunk PNGs but achievable by JPEG.
	budget := len(orig) / 8
	out, mime, err := ScaleImage(orig, "image/png", ImageInputLimits{MaxBytes: budget})
	if err != nil {
		t.Fatalf("ScaleImage PNG opaque: %v", err)
	}
	if mime != "image/jpeg" {
		t.Fatalf("expected opaque PNG fallback to image/jpeg, got %q", mime)
	}
	if len(out) > budget {
		t.Fatalf("out len = %d, want <= %d", len(out), budget)
	}
}

func TestScaleImage_PNGWithAlphaDoesNotConvertAndErrorsIfTooLarge(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, makeNoisyImage(160, 120, 128)); err != nil {
		t.Fatal(err)
	}
	_, _, err := ScaleImage(buf.Bytes(), "image/png", ImageInputLimits{MaxBytes: 100})
	if err == nil || !strings.Contains(err.Error(), "alpha") {
		t.Fatalf("expected alpha-channel max_bytes error, got %v", err)
	}
}

func TestScaleImage_UnsupportedGIFAndWebP(t *testing.T) {
	// GIF exceeding MaxBytes returns explicit error.
	var gbuf bytes.Buffer
	p := color.Palette{color.Black, color.White}
	gimg := image.NewPaletted(image.Rect(0, 0, 50, 50), p)
	if err := gif.Encode(&gbuf, gimg, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ScaleImage(gbuf.Bytes(), "image/gif", ImageInputLimits{MaxBytes: 10}); err == nil {
		t.Fatal("expected error for oversized GIF")
	}
	if _, _, err := ScaleImage(gbuf.Bytes(), "image/gif", ImageInputLimits{MaxWidthPx: 20}); err == nil {
		t.Fatal("expected error for over-dimension GIF")
	}
	// GIF within limits passes through untouched.
	out, mime, err := ScaleImage(gbuf.Bytes(), "image/gif", ImageInputLimits{MaxBytes: len(gbuf.Bytes()) + 10, MaxWidthPx: 100})
	if err != nil || mime != "image/gif" || !bytes.Equal(out, gbuf.Bytes()) {
		t.Fatalf("expected GIF pass-through, got err=%v mime=%s", err, mime)
	}

	// Minimal synthetic WebP VP8X header reporting 1000x500.
	webp := make([]byte, 30)
	copy(webp[0:4], "RIFF")
	binary.LittleEndian.PutUint32(webp[4:8], 22)
	copy(webp[8:12], "WEBP")
	copy(webp[12:16], "VP8X")
	binary.LittleEndian.PutUint32(webp[16:20], 10)
	// width-1 = 999, height-1 = 499
	webp[24], webp[25], webp[26] = byte(999&0xff), byte((999>>8)&0xff), byte((999>>16)&0xff)
	webp[27], webp[28], webp[29] = byte(499&0xff), byte((499>>8)&0xff), byte((499>>16)&0xff)

	if _, _, err := ScaleImage(webp, "image/webp", ImageInputLimits{MaxWidthPx: 800}); err == nil {
		t.Fatal("expected error for over-dimension WebP")
	}
	if _, _, err := ScaleImage(webp, "image/webp", ImageInputLimits{MaxBytes: 10}); err == nil {
		t.Fatal("expected error for oversized WebP")
	}
	if outW, mimeW, err := ScaleImage(webp, "image/webp", ImageInputLimits{MaxWidthPx: 1200, MaxBytes: 100}); err != nil || mimeW != "image/webp" || !bytes.Equal(outW, webp) {
		t.Fatalf("expected WebP pass-through, got err=%v mime=%s", err, mimeW)
	}
}
