package pdf

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"testing"
)

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.SetNRGBA(x, y, color.NRGBA{200, 30, 30, uint8(x * 255 / w)})
		}
	}
	return encodePNG(t, img)
}

func pngChunk(b *bytes.Buffer, typ string, data []byte) {
	_ = binary.Write(b, binary.BigEndian, uint32(len(data)))
	body := append([]byte(typ), data...)
	b.Write(body)
	_ = binary.Write(b, binary.BigEndian, crc32.ChecksumIEEE(body))
}

// interlacedPNG builds a real Adam7 grey PNG, which image/png cannot write.
func interlacedPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var raw bytes.Buffer
	for _, p := range [7][4]int{{0, 0, 8, 8}, {4, 0, 8, 8}, {0, 4, 4, 8}, {2, 0, 4, 4}, {0, 2, 2, 4}, {1, 0, 2, 2}, {0, 1, 1, 2}} {
		if p[0] >= w {
			continue
		}
		for y := p[1]; y < h; y += p[3] {
			raw.WriteByte(0)
			for x := p[0]; x < w; x += p[2] {
				raw.WriteByte(byte(x * y))
			}
		}
	}
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	_, _ = zw.Write(raw.Bytes())
	_ = zw.Close()
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr, uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(h))
	ihdr[8], ihdr[12] = 8, 1
	b := bytes.NewBufferString("\x89PNG\r\n\x1a\n")
	pngChunk(b, "IHDR", ihdr)
	pngChunk(b, "IDAT", z.Bytes())
	pngChunk(b, "IEND", nil)
	if _, err := png.Decode(bytes.NewReader(b.Bytes())); err != nil {
		t.Fatalf("test PNG is invalid: %v", err)
	}
	return b.Bytes()
}

func TestRender_PNGsTheWriterCannotReadAreRedrawn(t *testing.T) {
	deep := image.NewNRGBA64(image.Rect(0, 0, 60, 70))
	for i := range deep.Pix {
		deep.Pix[i] = 0x9f
	}
	for name, pic := range map[string][]byte{"16-bit": encodePNG(t, deep), "interlaced": interlacedPNG(t, 60, 70)} {
		for _, slot := range []string{"poster", "logo"} {
			t.Run(name+" "+slot, func(t *testing.T) {
				tk := validTicket(t)
				tk.OrgLogo, tk.PosterImage = nil, nil
				if slot == "logo" {
					tk.OrgLogo = pic
				} else {
					tk.PosterImage = pic
				}
				out, err := Render(context.Background(), tk)
				if err != nil {
					t.Fatalf("Render: %v", err)
				}
				if n := len(drawnImages(t, out)); n != 2 {
					t.Errorf("drawn images = %d, want the QR and the %s", n, slot)
				}
			})
		}
	}
}

func TestRender_HugePosterIsScaledDown(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 1450, 1500))
	rng := rand.NewPCG(1, 2)
	for i := range img.Pix {
		img.Pix[i] = byte(rng.Uint64())
		if i%4 == 3 {
			img.Pix[i] = 0xff
		}
	}
	poster := encodePNG(t, img)
	if len(poster) < 5<<20 {
		t.Fatalf("test poster is only %d bytes", len(poster))
	}
	tk := validTicket(t)
	tk.PosterImage = poster
	out, err := Render(context.Background(), tk)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if len(out) >= 600<<10 {
		t.Errorf("PDF is %d bytes, want under 600 KB", len(out))
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(preparePicture(poster, posterPicture)))
	if err != nil || format != "jpeg" || cfg.Width > 720 || cfg.Height > 754 {
		t.Errorf("normalised poster = %s %dx%d, %v", format, cfg.Width, cfg.Height, err)
	}
}

func TestPreparePicture_LogoKeepsTransparencyAndSmallPicturesPass(t *testing.T) {
	small := testPNG(t, 100, 40)
	if got := preparePicture(small, logoPicture); !bytes.Equal(got, small) {
		t.Error("a small ordinary picture must pass through untouched")
	}
	out := preparePicture(testPNG(t, 2000, 600), logoPicture)
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() > 700 || b.Dy() > 250 {
		t.Errorf("logo is %v", b)
	}
	if _, _, _, a := img.At(0, 0).RGBA(); a > 0x0500 {
		t.Errorf("left edge alpha = %#x, want transparent", a)
	}
}

func TestPreparePicture_HeavyPosterOfPrintSizeIsReencoded(t *testing.T) {
	m := image.NewRGBA(image.Rect(0, 0, 700, 750))
	seed := uint32(1)
	for i := range m.Pix {
		seed = seed*1664525 + 1013904223
		m.Pix[i] = byte(seed >> 24)
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	if out := preparePicture(b.Bytes(), posterPicture); out == nil || len(out) >= b.Len()/2 {
		t.Fatalf("poster of %d bytes became %d", b.Len(), len(out))
	}
}

func TestSupportsImage_RefusesWhatCannotBeDrawn(t *testing.T) {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr, 6000)
	binary.BigEndian.PutUint32(ihdr[4:], 6000)
	ihdr[8], ihdr[9] = 8, 2
	huge := bytes.NewBufferString("\x89PNG\r\n\x1a\n")
	pngChunk(huge, "IHDR", ihdr)
	if SupportsImage(huge.Bytes()) {
		t.Error("a picture over the pixel limit is accepted")
	}
	whole := testPNG(t, 50, 50)
	if SupportsImage(whole[:len(whole)/2]) {
		t.Error("a truncated picture is accepted")
	}
}

func TestPreparePicture_OneDecodeForAnOrder(t *testing.T) {
	poster := testPNG(t, 900, 901)
	before := pictureCache.decodes
	for range 8 {
		tk := validTicket(t)
		tk.OrgLogo, tk.PosterImage = nil, poster
		if !SupportsImage(poster) {
			t.Fatal("poster refused")
		}
		if _, err := Render(context.Background(), tk); err != nil {
			t.Fatal(err)
		}
	}
	if n := pictureCache.decodes - before; n != 1 {
		t.Errorf("decodes = %d, want 1", n)
	}
}
