package clipboard

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

const (
	biRGB        = 0
	biBitfields  = 3
	maxDIBWidth  = 8192
	maxDIBHeight = 8192
	maxDIBPixels = 40_000_000
)

func checkDIBBounds(width, height int) error {
	if width <= 0 || height <= 0 {
		return errors.New("image has empty dimensions")
	}
	if width > maxDIBWidth || height > maxDIBHeight || int64(width)*int64(height) > maxDIBPixels {
		return fmt.Errorf("image too large for CF_DIB: %dx%d", width, height)
	}
	return nil
}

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
	if width <= 0 || height <= 0 || width > 16384 || height > 16384 || int64(width)*int64(height) > 64_000_000 {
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
	var rMask, gMask, bMask, aMask uint32
	useMasks := false
	if compression == biBitfields && bitCount == 32 {
		if headerSize == 40 {
			if len(dib) < 52 {
				return nil, errors.New("dib bitfields masks truncated")
			}
			rMask = binary.LittleEndian.Uint32(dib[40:44])
			gMask = binary.LittleEndian.Uint32(dib[44:48])
			bMask = binary.LittleEndian.Uint32(dib[48:52])
			pixelOffset += 12
			useMasks = rMask != 0 && gMask != 0 && bMask != 0
		} else if headerSize >= 56 && len(dib) >= 56 {
			rMask = binary.LittleEndian.Uint32(dib[40:44])
			gMask = binary.LittleEndian.Uint32(dib[44:48])
			bMask = binary.LittleEndian.Uint32(dib[48:52])
			aMask = binary.LittleEndian.Uint32(dib[52:56])
			useMasks = rMask != 0 && gMask != 0 && bMask != 0
		}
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
			var r, g, b, a uint8
			if useMasks {
				px := binary.LittleEndian.Uint32(dib[off : off+4])
				r = extractMaskedChannel(px, rMask)
				g = extractMaskedChannel(px, gMask)
				b = extractMaskedChannel(px, bMask)
				if aMask != 0 {
					a = extractMaskedChannel(px, aMask)
				} else {
					a = uint8(px >> 24)
				}
				if a != 0 {
					hasNonZeroAlpha = true
				}
			} else {
				b = dib[off]
				g = dib[off+1]
				r = dib[off+2]
				a = 255
				if bitCount == 32 {
					a = dib[off+3]
					if a != 0 {
						hasNonZeroAlpha = true
					}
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

func extractMaskedChannel(px, mask uint32) uint8 {
	if mask == 0 {
		return 0
	}
	shift := bits.TrailingZeros32(mask)
	maxVal := mask >> shift
	val := (px & mask) >> shift
	if maxVal == 255 {
		return uint8(val)
	}
	if maxVal == 0 {
		return 0
	}
	return uint8((val*255 + maxVal/2) / maxVal)
}

// EncodeImageToDIB encodes an image as a universal 24-bit BGR bottom-up BI_RGB Windows CF_DIB payload,
// compositing any transparency onto white so Word, Paint, WeChat, QQ, and browsers paste cleanly.
func EncodeImageToDIB(img image.Image) ([]byte, error) {
	if img == nil {
		return nil, errors.New("image is nil")
	}
	b := img.Bounds()
	width := b.Dx()
	height := b.Dy()
	if err := checkDIBBounds(width, height); err != nil {
		return nil, err
	}

	stride := ((width*24 + 31) / 32) * 4
	imageSize := stride * height
	out := make([]byte, 40+imageSize)

	// BITMAPINFOHEADER (40 bytes)
	binary.LittleEndian.PutUint32(out[0:4], 40)
	binary.LittleEndian.PutUint32(out[4:8], uint32(width))
	binary.LittleEndian.PutUint32(out[8:12], uint32(height)) // positive = bottom-up
	binary.LittleEndian.PutUint16(out[12:14], 1)             // biPlanes
	binary.LittleEndian.PutUint16(out[14:16], 24)            // biBitCount
	binary.LittleEndian.PutUint32(out[16:20], biRGB)         // biCompression = BI_RGB
	binary.LittleEndian.PutUint32(out[20:24], uint32(imageSize))

	for y := 0; y < height; y++ {
		dstRow := 40 + (height-1-y)*stride
		for x := 0; x < width; x++ {
			c := color.NRGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			r, g, bl := c.R, c.G, c.B
			if c.A < 255 {
				a := uint32(c.A)
				inv := 255 - a
				r = uint8((uint32(r)*a + 255*inv) / 255)
				g = uint8((uint32(g)*a + 255*inv) / 255)
				bl = uint8((uint32(bl)*a + 255*inv) / 255)
			}
			off := dstRow + x*3
			out[off] = bl
			out[off+1] = g
			out[off+2] = r
		}
	}
	return out, nil
}

// EncodeFileToDIB decodes a local PNG/JPEG/GIF file into a Windows CF_DIB byte slice.
// It inspects dimensions via image.DecodeConfig first so huge images/decompression bombs are rejected before pixel allocation.
func EncodeFileToDIB(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return nil, err
	}
	if err := checkDIBBounds(cfg.Width, cfg.Height); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	return EncodeImageToDIB(img)
}

// EncodeUTF16Z encodes a Go string into a NUL-terminated UTF-16LE byte slice for Windows CF_UNICODETEXT.
func EncodeUTF16Z(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	out := make([]byte, (len(u16)+1)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], v)
	}
	return out
}

// BuildDropFilesPayload builds the Win32 DROPFILES (CF_HDROP) memory block with fWide=1 (UTF-16LE).
func BuildDropFilesPayload(paths []string) ([]byte, error) {
	var cleaned []string
	for _, p := range paths {
		t := strings.TrimSpace(p)
		if t == "" {
			continue
		}
		cleaned = append(cleaned, filepath.Clean(t))
	}
	if len(cleaned) == 0 {
		return nil, errors.New("no valid paths for CF_HDROP")
	}

	var u16 []uint16
	for _, p := range cleaned {
		u16 = append(u16, utf16.Encode([]rune(p))...)
		u16 = append(u16, 0) // NUL terminate each path
	}
	u16 = append(u16, 0) // double-NUL terminate list

	const headerSize = 20
	out := make([]byte, headerSize+len(u16)*2)
	binary.LittleEndian.PutUint32(out[0:4], headerSize) // pFiles
	// pt.x, pt.y, fNC remain 0
	binary.LittleEndian.PutUint32(out[16:20], 1) // fWide = TRUE
	for i, v := range u16 {
		off := headerSize + i*2
		binary.LittleEndian.PutUint16(out[off:off+2], v)
	}
	return out, nil
}
