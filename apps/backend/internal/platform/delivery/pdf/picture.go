package pdf

import (
	"bytes"
	"crypto/sha256"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log/slog"
	"math"
	"sync"

	"golang.org/x/image/draw"
)

// pictureBox is the largest raster a picture keeps in the PDF, about the
// print box at high resolution, and the format an oversized one becomes.
type pictureBox struct {
	w, h int
	jpeg bool // flattened on white; otherwise PNG keeping alpha
}

var (
	posterPicture = pictureBox{w: 720, h: 754, jpeg: true}
	// Narrower than the poster: gofpdf orders image objects by pixel width.
	logoPicture = pictureBox{w: 700, h: 250}
)

const (
	// maxPicturePixels is checked from the header, before any decoding.
	maxPicturePixels  = 25_000_000
	pictureJPEGQual   = 85
	pictureCacheSlots = 16
	// maxPlainPosterBytes: a poster of print size but heavier is re-encoded.
	maxPlainPosterBytes = 400 << 10
)

type pictureKey struct {
	sum [sha256.Size]byte
	box pictureBox
}

type pictureEntry struct {
	out  []byte // the normalised picture; nil for asIs and unusable ones
	asIs bool   // the input is drawn as it is
}

// pictureCache holds verdicts and normalised (small) outputs only. Its mutex
// is held while decoding, so large sources are decoded one at a time.
var pictureCache = struct {
	sync.Mutex
	entries map[pictureKey]pictureEntry
	order   []pictureKey
	decodes int // read by tests
}{entries: map[pictureKey]pictureEntry{}}

// preparePicture returns the bytes to draw for raw: raw itself for a small
// ordinary picture, a scaled and re-encoded copy for a large one or one gofpdf
// cannot read (16-bit, interlaced), nil when there is nothing to draw.
func preparePicture(raw []byte, box pictureBox) []byte {
	info, ok := decodeImageInfo(raw)
	if !ok {
		return nil
	}
	pixels := int64(info.w) * int64(info.h)
	if info.typ == "PNG" && len(raw) > 24 && raw[24] == 16 {
		pixels *= 2 // decodes to twice the memory
	}
	if pixels > maxPicturePixels {
		slog.Warn("pdf: picture has too many pixels; drawing without it",
			slog.Int("width", info.w), slog.Int("height", info.h))
		return nil
	}
	key := pictureKey{sum: sha256.Sum256(raw), box: box}

	pictureCache.Lock()
	defer pictureCache.Unlock()
	e, hit := pictureCache.entries[key]
	if !hit {
		e = normalisePicture(raw, info, box)
		if len(pictureCache.order) >= pictureCacheSlots {
			delete(pictureCache.entries, pictureCache.order[0])
			pictureCache.order = pictureCache.order[1:]
		}
		pictureCache.entries[key] = e
		pictureCache.order = append(pictureCache.order, key)
	}
	if e.asIs {
		return raw
	}
	return e.out
}

func normalisePicture(raw []byte, info imageInfo, box pictureBox) (e pictureEntry) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("pdf: picture could not be processed; drawing without it", slog.Any("panic", r))
			e = pictureEntry{}
		}
	}()
	pictureCache.decodes++
	// A full decode, also for pass-through: a damaged file must not reach gofpdf.
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		slog.Warn("pdf: picture cannot be decoded; drawing without it", slog.String("error", err.Error()))
		return pictureEntry{}
	}
	fits := info.w <= box.w && info.h <= box.h
	heavy := box.jpeg && len(raw) > maxPlainPosterBytes
	if fits && !heavy && gofpdfReads(raw, info) {
		return pictureEntry{asIs: true}
	}

	w, h := info.w, info.h
	if !fits {
		scale := math.Min(float64(box.w)/float64(w), float64(box.h)/float64(h))
		w = max(1, int(math.Round(float64(w)*scale)))
		h = max(1, int(math.Round(float64(h)*scale)))
	}
	var dst draw.Image = image.NewNRGBA(image.Rect(0, 0, w, h))
	op := draw.Src
	if box.jpeg {
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
		op = draw.Over
	}
	if fits {
		draw.Draw(dst, dst.Bounds(), src, src.Bounds().Min, op)
	} else {
		draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), op, nil)
	}

	var buf bytes.Buffer
	if box.jpeg {
		err = jpeg.Encode(&buf, dst, &jpeg.Options{Quality: pictureJPEGQual})
	} else {
		err = png.Encode(&buf, dst)
	}
	if err != nil {
		slog.Warn("pdf: picture cannot be encoded; drawing without it", slog.String("error", err.Error()))
		return pictureEntry{}
	}
	return pictureEntry{out: buf.Bytes()}
}

// gofpdfReads reports whether gofpdf embeds a decodable picture as it is.
func gofpdfReads(raw []byte, info imageInfo) bool {
	if info.typ == "PNG" {
		// IHDR: bit depth at byte 24, interlace method at byte 28.
		return len(raw) > 28 && raw[24] <= 8 && raw[28] == 0
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	switch cfg.ColorModel {
	case color.YCbCrModel, color.GrayModel, color.CMYKModel:
		return true
	}
	return false
}
