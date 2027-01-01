package admin

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func buildPNGHeaderOnly(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})

	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	// compression=0, filter=0, interlace=0

	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ihdr)))
	buf.Write(lenBuf[:])
	buf.WriteString("IHDR")
	buf.Write(ihdr)

	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte("IHDR"))
	_, _ = crc.Write(ihdr)
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc.Sum32())
	buf.Write(crcBuf[:])
	return buf.Bytes()
}

func TestNormalizeAvatarPNGRejectsOversizedDimensionsBeforeDecode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		width  uint32
		height uint32
	}{
		{name: "decompression bomb 100000x100000", width: 100_000, height: 100_000},
		{name: "just over pixel cap 4001x4001", width: 4001, height: 4001},
		{name: "zero width", width: 0, height: 64},
		{name: "zero height", width: 64, height: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crafted := buildPNGHeaderOnly(tc.width, tc.height)
			if _, err := normalizeAvatarPNG(crafted); err == nil {
				t.Fatalf("normalizeAvatarPNG(%s) unexpectedly succeeded", tc.name)
			}
		})
	}
}

func TestNormalizeAvatarPNGAcceptsValidSmallImage(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			src.Set(x, y, color.RGBA{R: 30, G: 120, B: 220, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, src); err != nil {
		t.Fatalf("encode valid png: %v", err)
	}
	out, err := normalizeAvatarPNG(encoded.Bytes())
	if err != nil {
		t.Fatalf("normalizeAvatarPNG failed for valid PNG: %v", err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode normalized avatar config: %v", err)
	}
	if cfg.Width != avatarOutputSize || cfg.Height != avatarOutputSize {
		t.Fatalf("normalized avatar dimensions = %dx%d, want %dx%d", cfg.Width, cfg.Height, avatarOutputSize, avatarOutputSize)
	}
}
