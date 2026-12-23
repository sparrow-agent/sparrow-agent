package config

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // register GIF config/decoder for dimension checking
	"image/jpeg"
	"image/png"
	"math"
	"strings"
)

var jpegQualityLadder = []int{85, 70, 55, 40}

const maxShrinkRounds = 3

// ScaleImage enforces limits on an outbound in-memory image copy using pure Go
// (no CGO). It never mutates the caller's input slice.
//
// When limits are all zero, data and mimeType are returned unchanged.
// For JPEG and PNG, oversized images are downscaled proportionally with
// bilinear resampling; when still above MaxBytes, JPEG walks a quality ladder
// (85 -> 70 -> 55 -> 40) and shrinks 0.75x (up to 3 rounds), while PNG shrinks
// 0.75x (up to 3 rounds) and converts opaque images to JPEG if still oversized
// (updating the returned MIME type to "image/jpeg").
// For formats without a stdlib encoder (such as WebP or GIF), images exceeding
// MaxBytes or known dimension limits return an explicit error rather than being
// silently dropped.
func ScaleImage(data []byte, mimeType string, limits ImageInputLimits) ([]byte, string, error) {
	if limits.MaxWidthPx <= 0 && limits.MaxHeightPx <= 0 && limits.MaxBytes <= 0 {
		return data, mimeType, nil
	}
	normMIME := strings.ToLower(strings.TrimSpace(mimeType))
	if normMIME == "image/jpg" {
		normMIME = "image/jpeg"
	}

	switch normMIME {
	case "image/jpeg", "image/png":
		return scaleRasterImage(data, normMIME, limits)
	default:
		return checkUnsupportedImage(data, mimeType, normMIME, limits)
	}
}

func scaleRasterImage(data []byte, normMIME string, limits ImageInputLimits) ([]byte, string, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("image scale: decode %s: %w", normMIME, err)
	}
	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	withinDims := (limits.MaxWidthPx <= 0 || srcW <= limits.MaxWidthPx) &&
		(limits.MaxHeightPx <= 0 || srcH <= limits.MaxHeightPx)
	withinBytes := limits.MaxBytes <= 0 || len(data) <= limits.MaxBytes
	if withinDims && withinBytes {
		return data, normMIME, nil
	}

	targetW, targetH := fitDimensions(srcW, srcH, limits.MaxWidthPx, limits.MaxHeightPx)
	current := img
	if targetW != srcW || targetH != srcH {
		current = resizeBilinear(img, targetW, targetH)
	}

	if normMIME == "image/jpeg" {
		out, ok := tryJPEGLadder(current, limits.MaxBytes)
		if ok {
			return out, "image/jpeg", nil
		}
		curW, curH := current.Bounds().Dx(), current.Bounds().Dy()
		lastSize := len(out)
		for round := 0; round < maxShrinkRounds; round++ {
			nextW, nextH := shrink75(curW, curH)
			if nextW == curW && nextH == curH {
				break
			}
			curW, curH = nextW, nextH
			current = resizeBilinear(current, curW, curH)
			out, ok = tryJPEGLadder(current, limits.MaxBytes)
			lastSize = len(out)
			if ok {
				return out, "image/jpeg", nil
			}
		}
		return nil, "", fmt.Errorf("image scale: JPEG exceeds max_bytes (%d > %d) after compression and downscaling", lastSize, limits.MaxBytes)
	}

	// PNG path.
	out, err := encodePNG(current)
	if err != nil {
		return nil, "", fmt.Errorf("image scale: encode png: %w", err)
	}
	if limits.MaxBytes <= 0 || len(out) <= limits.MaxBytes {
		return out, "image/png", nil
	}

	curW, curH := current.Bounds().Dx(), current.Bounds().Dy()
	for round := 0; round < maxShrinkRounds; round++ {
		nextW, nextH := shrink75(curW, curH)
		if nextW == curW && nextH == curH {
			break
		}
		curW, curH = nextW, nextH
		current = resizeBilinear(current, curW, curH)
		out, err = encodePNG(current)
		if err != nil {
			return nil, "", fmt.Errorf("image scale: encode png: %w", err)
		}
		if len(out) <= limits.MaxBytes {
			return out, "image/png", nil
		}
	}

	if isOpaque(current) {
		jpgOut, ok := tryJPEGLadder(current, limits.MaxBytes)
		if ok {
			return jpgOut, "image/jpeg", nil
		}
		return nil, "", fmt.Errorf("image scale: PNG exceeds max_bytes (%d > %d) even after downscaling and JPEG conversion", len(jpgOut), limits.MaxBytes)
	}
	return nil, "", fmt.Errorf("image scale: PNG with alpha channel exceeds max_bytes (%d > %d) after downscaling", len(out), limits.MaxBytes)
}

func checkUnsupportedImage(data []byte, origMIME, normMIME string, limits ImageInputLimits) ([]byte, string, error) {
	if limits.MaxBytes > 0 && len(data) > limits.MaxBytes {
		return nil, "", fmt.Errorf("image scale: %s exceeds max_bytes (%d > %d) and cannot be re-encoded without CGO", origMIME, len(data), limits.MaxBytes)
	}
	if limits.MaxWidthPx > 0 || limits.MaxHeightPx > 0 {
		w, h, ok := probeDimensions(data, normMIME)
		if ok {
			if (limits.MaxWidthPx > 0 && w > limits.MaxWidthPx) || (limits.MaxHeightPx > 0 && h > limits.MaxHeightPx) {
				return nil, "", fmt.Errorf("image scale: %s dimensions %dx%d exceed limit (%dx%d) and cannot be re-encoded without CGO",
					origMIME, w, h, limits.MaxWidthPx, limits.MaxHeightPx)
			}
		}
	}
	return data, origMIME, nil
}

func probeDimensions(data []byte, normMIME string) (int, int, bool) {
	if normMIME == "image/webp" {
		return parseWebPDimensions(data)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

// parseWebPDimensions extracts width and height from RIFF/WebP container headers
// (VP8X, VP8L, or VP8) without external dependencies.
func parseWebPDimensions(data []byte) (int, int, bool) {
	if len(data) < 20 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, false
	}
	chunk := string(data[12:16])
	switch chunk {
	case "VP8X":
		if len(data) < 30 {
			return 0, 0, false
		}
		w := 1 + int(data[24]) + (int(data[25]) << 8) + (int(data[26]) << 16)
		h := 1 + int(data[27]) + (int(data[28]) << 8) + (int(data[29]) << 16)
		return w, h, true
	case "VP8L":
		if len(data) < 25 || data[20] != 0x2f {
			return 0, 0, false
		}
		b := binary.LittleEndian.Uint32(data[21:25])
		w := int(b&0x3fff) + 1
		h := int((b>>14)&0x3fff) + 1
		return w, h, true
	case "VP8 ":
		if len(data) < 30 || data[23] != 0x9d || data[24] != 0x01 || data[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
		return w, h, true
	default:
		return 0, 0, false
	}
}

func fitDimensions(w, h, maxW, maxH int) (int, int) {
	scale := 1.0
	if maxW > 0 && w > maxW {
		if s := float64(maxW) / float64(w); s < scale {
			scale = s
		}
	}
	if maxH > 0 && h > maxH {
		if s := float64(maxH) / float64(h); s < scale {
			scale = s
		}
	}
	if scale >= 1.0 {
		return w, h
	}
	nw := int(math.Floor(float64(w) * scale))
	nh := int(math.Floor(float64(h) * scale))
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	return nw, nh
}

func shrink75(w, h int) (int, int) {
	nw := int(math.Floor(float64(w) * 0.75))
	nh := int(math.Floor(float64(h) * 0.75))
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	return nw, nh
}

func tryJPEGLadder(img image.Image, maxBytes int) ([]byte, bool) {
	var last []byte
	for _, q := range jpegQualityLadder {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
			continue
		}
		last = buf.Bytes()
		if maxBytes <= 0 || len(last) <= maxBytes {
			return last, true
		}
	}
	return last, false
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func isOpaque(img image.Image) bool {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a != 0xffff {
				return false
			}
		}
	}
	return true
}

func resizeBilinear(src image.Image, dstW, dstH int) *image.NRGBA {
	sb := src.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}
	xRatio := float64(srcW-1) / float64(maxInt(dstW-1, 1))
	yRatio := float64(srcH-1) / float64(maxInt(dstH-1, 1))
	if dstW == 1 {
		xRatio = 0
	}
	if dstH == 1 {
		yRatio = 0
	}

	for dy := 0; dy < dstH; dy++ {
		sy := float64(dy) * yRatio
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= srcH {
			y1 = srcH - 1
		}
		wy := sy - float64(y0)
		for dx := 0; dx < dstW; dx++ {
			sx := float64(dx) * xRatio
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= srcW {
				x1 = srcW - 1
			}
			wx := sx - float64(x0)

			c00 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y0)).(color.NRGBA)
			c10 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y0)).(color.NRGBA)
			c01 := color.NRGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y1)).(color.NRGBA)
			c11 := color.NRGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y1)).(color.NRGBA)

			dst.SetNRGBA(dx, dy, color.NRGBA{
				R: lerpByte(c00.R, c10.R, c01.R, c11.R, wx, wy),
				G: lerpByte(c00.G, c10.G, c01.G, c11.G, wx, wy),
				B: lerpByte(c00.B, c10.B, c01.B, c11.B, wx, wy),
				A: lerpByte(c00.A, c10.A, c01.A, c11.A, wx, wy),
			})
		}
	}
	return dst
}

func lerpByte(c00, c10, c01, c11 uint8, wx, wy float64) uint8 {
	top := float64(c00)*(1-wx) + float64(c10)*wx
	bot := float64(c01)*(1-wx) + float64(c11)*wx
	v := top*(1-wy) + bot*wy + 0.5
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
