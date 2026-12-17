package clipboard

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"testing"
	"unicode/utf16"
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

func TestEncodeImageToDIBRoundTripOddWidth(t *testing.T) {
	// 5x3 image exercises 4-byte row padding (5*3 = 15 -> stride 16) and alpha compositing onto white.
	src := image.NewNRGBA(image.Rect(0, 0, 5, 3))
	src.SetNRGBA(0, 0, color.NRGBA{R: 217, G: 119, B: 87, A: 255}) // Anthropic terracotta
	src.SetNRGBA(4, 2, color.NRGBA{R: 47, G: 111, B: 94, A: 255})  // Sage
	src.SetNRGBA(2, 1, color.NRGBA{R: 0, G: 0, B: 0, A: 0})        // Transparent -> blends onto white

	dib, err := EncodeImageToDIB(src)
	if err != nil {
		t.Fatalf("EncodeImageToDIB failed: %v", err)
	}
	pngBytes, err := DecodeDIBToPNG(dib)
	if err != nil {
		t.Fatalf("DecodeDIBToPNG round-trip failed: %v", err)
	}
	gotImg, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png.Decode failed: %v", err)
	}
	if got := color.NRGBAModel.Convert(gotImg.At(0, 0)).(color.NRGBA); got != (color.NRGBA{R: 217, G: 119, B: 87, A: 255}) {
		t.Fatalf("top-left terracotta mismatch: %+v", got)
	}
	if got := color.NRGBAModel.Convert(gotImg.At(4, 2)).(color.NRGBA); got != (color.NRGBA{R: 47, G: 111, B: 94, A: 255}) {
		t.Fatalf("bottom-right sage mismatch: %+v", got)
	}
	if got := color.NRGBAModel.Convert(gotImg.At(2, 1)).(color.NRGBA); got != (color.NRGBA{R: 255, G: 255, B: 255, A: 255}) {
		t.Fatalf("transparent pixel should composite onto white, got %+v", got)
	}
}

func TestBuildDropFilesPayloadUnicode(t *testing.T) {
	raw, err := BuildDropFilesPayload([]string{`H:\kuaichuan\姓名-学号.docx`, `H:\kuaichuan\图片.jpg`})
	if err != nil {
		t.Fatalf("BuildDropFilesPayload failed: %v", err)
	}
	if got := binary.LittleEndian.Uint32(raw[0:4]); got != 20 {
		t.Fatalf("expected pFiles=20, got %d", got)
	}
	if got := binary.LittleEndian.Uint32(raw[16:20]); got != 1 {
		t.Fatalf("expected fWide=1, got %d", got)
	}
	body := raw[20:]
	if len(body) < 4 || body[len(body)-1] != 0 || body[len(body)-2] != 0 || body[len(body)-3] != 0 || body[len(body)-4] != 0 {
		t.Fatalf("expected double-NUL UTF-16LE terminator")
	}
	u16 := make([]uint16, len(body)/2)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(body[i*2 : i*2+2])
	}
	var parts []string
	start := 0
	for i, v := range u16 {
		if v == 0 {
			if i == start {
				break
			}
			parts = append(parts, string(utf16.Decode(u16[start:i])))
			start = i + 1
		}
	}
	if len(parts) != 2 || parts[0] != `H:\kuaichuan\姓名-学号.docx` || parts[1] != `H:\kuaichuan\图片.jpg` {
		t.Fatalf("unexpected decoded drop paths: %#v", parts)
	}
}

func TestDecodeDIB32BitfieldsCustomRGBAMasks(t *testing.T) {
	// 1x1 top-down 32-bit BI_BITFIELDS with RGBA masks (R in low byte, B in byte 2).
	hdr := make([]byte, 52)
	binary.LittleEndian.PutUint32(hdr[0:4], 40)
	binary.LittleEndian.PutUint32(hdr[4:8], 1)
	h := int32(-1)
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(h))
	binary.LittleEndian.PutUint16(hdr[12:14], 1)
	binary.LittleEndian.PutUint16(hdr[14:16], 32)
	binary.LittleEndian.PutUint32(hdr[16:20], biBitfields)
	binary.LittleEndian.PutUint32(hdr[40:44], 0x000000FF) // Red mask
	binary.LittleEndian.PutUint32(hdr[44:48], 0x0000FF00) // Green mask
	binary.LittleEndian.PutUint32(hdr[48:52], 0x00FF0000) // Blue mask

	// Pixel bytes: R=217, G=119, B=87, A=255
	dib := append(hdr, 217, 119, 87, 255)
	pngBytes, err := DecodeDIBToPNG(dib)
	if err != nil {
		t.Fatalf("DecodeDIBToPNG BI_BITFIELDS failed: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png.Decode failed: %v", err)
	}
	if got := color.NRGBAModel.Convert(img.At(0, 0)).(color.NRGBA); got != (color.NRGBA{R: 217, G: 119, B: 87, A: 255}) {
		t.Fatalf("BI_BITFIELDS RGB channel mask mismatch: got %+v", got)
	}

	// Verify MarkSelfDigest records digest cleanly without panicking.
	w := NewWatcher(false, nil)
	w.MarkSelfDigest("abc123")
	if w.lastDigest != "abc123" {
		t.Fatalf("expected lastDigest updated, got %q", w.lastDigest)
	}
}
