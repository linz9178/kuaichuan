package clipboard

import (
	"bytes"
	"encoding/binary"
	"image/color"
	"image/png"
	"testing"
)

func buildTestDIB(width, height int, topDown bool, bitCount uint16, pixels []byte) []byte {
	hdr := make([]byte, 40)
	binary.LittleEndian.PutUint32(hdr[0:4], 40)
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(width))
	h := int32(height)
	if topDown {
		h = -h
	}
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(h))
	binary.LittleEndian.PutUint16(hdr[12:14], 1)
	binary.LittleEndian.PutUint16(hdr[14:16], bitCount)
	binary.LittleEndian.PutUint32(hdr[16:20], biRGB)
	return append(hdr, pixels...)
}

func TestDecodeDIB24BottomUp(t *testing.T) {
	// 2x2 image, 24-bit BGR -> 6 bytes per row padded to 8 bytes.
	// Bottom row (y=1 in PNG): Blue, Green
	// Top row (y=0 in PNG): Red, White
	pixels := []byte{
		255, 0, 0, 0, 255, 0, 0, 0, // srcY=0 (bottom)
		0, 0, 255, 255, 255, 255, 0, 0, // srcY=1 (top)
	}
	dib := buildTestDIB(2, 2, false, 24, pixels)
	pngBytes, err := DecodeDIBToPNG(dib)
	if err != nil {
		t.Fatalf("DecodeDIBToPNG failed: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png.Decode failed: %v", err)
	}
	if got := color.NRGBAModel.Convert(img.At(0, 0)).(color.NRGBA); got != (color.NRGBA{R: 255, G: 0, B: 0, A: 255}) {
		t.Fatalf("top-left pixel mismatch: %+v", got)
	}
	if got := color.NRGBAModel.Convert(img.At(0, 1)).(color.NRGBA); got != (color.NRGBA{R: 0, G: 0, B: 255, A: 255}) {
		t.Fatalf("bottom-left pixel mismatch: %+v", got)
	}
}

func TestDecodeDIB32ZeroAlphaOpaqueFallback(t *testing.T) {
	// 1x1 top-down 32-bit BGRA with A=0 (typical Windows screenshot).
	pixels := []byte{10, 20, 30, 0}
	dib := buildTestDIB(1, 1, true, 32, pixels)
	pngBytes, err := DecodeDIBToPNG(dib)
	if err != nil {
		t.Fatalf("DecodeDIBToPNG failed: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png.Decode failed: %v", err)
	}
	if got := color.NRGBAModel.Convert(img.At(0, 0)).(color.NRGBA); got != (color.NRGBA{R: 30, G: 20, B: 10, A: 255}) {
		t.Fatalf("expected opaque fallback pixel, got %+v", got)
	}
}
