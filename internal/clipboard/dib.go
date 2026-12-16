package clipboard

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
)

const (
	biRGB       = 0
	biBitfields = 3
)

// DecodeDIBToPNG converts Windows CF_DIB bytes (24-bit BGR or 32-bit BGRA) into PNG bytes.
func DecodeDIBToPNG(dib []byte) ([]byte, error) {
	if len(dib) < 40 {
		return nil, errors.New("dib header too short")
	}
	headerSize := int(binary.LittleEndian.Uint32(dib[0:4]))
	if headerSize < 40 || len(dib) < headerSize {
		return nil, fmt.Errorf("invalid dib header size: %d", headerSize)
	}

	width := int(int32(binary.LittleEndian.Uint32(dib[4:8])))
	rawHeight := int32(binary.LittleEndian.Uint32(dib[8:12]))
	topDown := rawHeight < 0
	height := int(rawHeight)
	if height < 0 {
		height = -height
	}
	if width <= 0 || height <= 0 || width > 16384 || height > 16384 {
		return nil, fmt.Errorf("invalid dib dimensions: %dx%d", width, height)
	}

	bitCount := int(binary.LittleEndian.Uint16(dib[14:16]))
	compression := binary.LittleEndian.Uint32(dib[16:20])
	if compression != biRGB && compression != biBitfields {
		return nil, fmt.Errorf("unsupported dib compression: %d", compression)
	}
	if bitCount != 24 && bitCount != 32 {
		return nil, fmt.Errorf("unsupported dib bitCount: %d", bitCount)
	}

	pixelOffset := headerSize
	if headerSize == 40 && compression == biBitfields {
		pixelOffset += 12
	}
	stride := ((width*bitCount + 31) / 32) * 4
	needed := pixelOffset + stride*height
	if len(dib) < needed {
		return nil, fmt.Errorf("dib pixel buffer truncated: got %d need %d", len(dib), needed)
	}

	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	hasNonZeroAlpha := false

	for y := 0; y < height; y++ {
		srcY := y
		if !topDown {
			srcY = height - 1 - y
		}
		rowStart := pixelOffset + srcY*stride
		for x := 0; x < width; x++ {
			off := rowStart + x*(bitCount/8)
			b := dib[off]
			g := dib[off+1]
			r := dib[off+2]
			a := uint8(255)
			if bitCount == 32 {
				a = dib[off+3]
				if a != 0 {
					hasNonZeroAlpha = true
				}
			}
			img.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: a})
		}
	}

	// Windows screenshots frequently leave 32-bit alpha channel as 0 across all pixels.
	if bitCount == 32 && !hasNonZeroAlpha {
		for i := 3; i < len(img.Pix); i += 4 {
			img.Pix[i] = 255
		}
	}

	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
