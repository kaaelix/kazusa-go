package draw

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"sync"

	"github.com/KarpelesLab/goavif"
	"github.com/deepteams/webp"
	xdraw "golang.org/x/image/draw"

	"github.com/f1yingbanana/kazusa-go/internal/core"
)

// Constants mirroring kazusa-ref `draw.ts`.
const (
	// StickerPx is a sticker's side at most; one cut from a smaller square stays that size.
	StickerPx = 256
	// MaxInputPixels mirrors `limitInputPixels: 4096 * 4096`.
	MaxInputPixels = 4096 * 4096
	// MaxKept keeps the latest drawn pictures in LRU order.
	MaxKept = 256
	// numLanes limits concurrent renders to three (mirrors `lanes` array of length 3).
	numLanes = 3
)

// PatchSource is a smaller picture that replaces what `File` has at `At`.
type PatchSource struct {
	File string `json:"file"`
	At   [2]int `json:"at"`
}

// PictureSource mirrors `PictureSource` in kazusa-ref `pictures.ts`.
type PictureSource struct {
	File        string       `json:"file"`
	ContentType string       `json:"contentType"`
	Modified    int64        `json:"modified"`
	Patch       *PatchSource `json:"patch,omitempty"`
	Cut         *[3]int      `json:"cut,omitempty"`
}

// Pixels holds raw non-premultiplied RGBA pixel bytes (4 channels per pixel).
type Pixels struct {
	Data     []byte
	Width    int
	Height   int
	Channels int
}

// ToNRGBA wraps Pixels as an *image.NRGBA without copying when possible.
func (p *Pixels) ToNRGBA() *image.NRGBA {
	return &image.NRGBA{
		Pix:    p.Data,
		Stride: p.Width * 4,
		Rect:   image.Rect(0, 0, p.Width, p.Height),
	}
}

func nrgbaToPixels(img *image.NRGBA) *Pixels {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	data := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		srcStart := img.PixOffset(b.Min.X, b.Min.Y+y)
		dstStart := y * w * 4
		copy(data[dstStart:dstStart+w*4], img.Pix[srcStart:srcStart+w*4])
	}
	return &Pixels{Data: data, Width: w, Height: h, Channels: 4}
}

func imageToNRGBA(img image.Image) *image.NRGBA {
	if n, ok := img.(*image.NRGBA); ok {
		return n
	}
	b := img.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	xdraw.Copy(dst, image.Point{}, img, b, xdraw.Src, nil)
	return dst
}

// BytesOf resolves symlinks and ensures the target is a regular raster picture.
func BytesOf(file string) ([]byte, bool) {
	realPath, _, ok := core.PictureBehind(file)
	if !ok {
		return nil, false
	}
	data, err := os.ReadFile(realPath)
	if err != nil {
		return nil, false
	}
	return data, true
}

// DecodePixels decodes raw image bytes into upright non-premultiplied RGBA pixels,
// respecting MaxInputPixels and JPEG EXIF orientation.
func DecodePixels(raw []byte) (*Pixels, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, false
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxInputPixels {
		return nil, false
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, false
	}
	nrgba := imageToNRGBA(img)
	if format == "jpeg" {
		if orient := jpegEXIFOrientation(raw); orient > 1 && orient <= 8 {
			nrgba = applyOrientation(nrgba, orient)
		}
	}
	return nrgbaToPixels(nrgba), true
}

// PixelsOf reads a raster picture file and decodes it to raw RGBA Pixels.
func PixelsOf(file string) (*Pixels, bool) {
	raw, ok := BytesOf(file)
	if !ok {
		return nil, false
	}
	return DecodePixels(raw)
}

// Put copies `from` over `onto` at `[left, top]`. Nothing is alpha-blended:
// transparent pixels in `from` replace what was in `onto`.
func Put(from, onto *Pixels, left, top int) {
	if from == nil || onto == nil {
		return
	}
	start := max(0, -left)
	end := min(from.Width, onto.Width-left)
	if start >= end {
		return
	}
	yStart := max(0, -top)
	for y := yStart; y < from.Height && top+y < onto.Height; y++ {
		dstOff := ((top+y)*onto.Width + left + start) * 4
		srcStart := (y*from.Width + start) * 4
		srcEnd := (y*from.Width + end) * 4
		copy(onto.Data[dstOff:], from.Data[srcStart:srcEnd])
	}
}

// Resize returns a resized copy using separable Lanczos-3 resampling.
func Resize(src *Pixels, width, height int) *Pixels {
	if src == nil || width <= 0 || height <= 0 {
		return src
	}
	if src.Width == width && src.Height == height {
		cp := make([]byte, len(src.Data))
		copy(cp, src.Data)
		return &Pixels{Data: cp, Width: width, Height: height, Channels: 4}
	}
	dst := lanczos3Scale(src.ToNRGBA(), width, height)
	return nrgbaToPixels(dst)
}

// Extract crops a box from `src` (bounds must be within `src`).
func Extract(src *Pixels, left, top, width, height int) *Pixels {
	dst := &Pixels{
		Data:     make([]byte, width*height*4),
		Width:    width,
		Height:   height,
		Channels: 4,
	}
	Put(src, dst, -left, -top)
	return dst
}

// EncodeWebP encodes Pixels as lossy WebP matching sharp's webp options.
// `effort` maps to libwebp's `Method` (0..6).
func EncodeWebP(p *Pixels, quality float32, alphaQuality, effort int) ([]byte, error) {
	if p == nil {
		return nil, webp.ErrUnsupported
	}
	opts := webp.DefaultOptions()
	opts.Quality = quality
	opts.AlphaQuality = alphaQuality
	opts.Method = effort
	// Pure-Go SharpYUV has no SIMD and dominates CPU during live portrait/sticker serving.
	opts.UseSharpYUV = false
	var buf bytes.Buffer
	if err := webp.Encode(&buf, p.ToNRGBA(), opts); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// FlattenAndResizeRGB flattens raw image bytes onto `bg` and stretches to `w x h`,
// returning packed RGB bytes (3 bytes per pixel), mirroring `smallOf` in `pack-portraits.ts`.
func FlattenAndResizeRGB(raw []byte, bg color.NRGBA, w, h int) ([]byte, bool) {
	p, ok := DecodePixels(raw)
	if !ok {
		return nil, false
	}
	flat := image.NewNRGBA(image.Rect(0, 0, p.Width, p.Height))
	bgA := float64(bg.A) / 255.0
	for i := 0; i < len(p.Data); i += 4 {
		a := float64(p.Data[i+3]) / 255.0
		inv := 1.0 - a
		outA := a + bgA*inv
		if outA > 0 {
			flat.Pix[i] = clampByte((float64(p.Data[i])*a + float64(bg.R)*bgA*inv) / outA)
			flat.Pix[i+1] = clampByte((float64(p.Data[i+1])*a + float64(bg.G)*bgA*inv) / outA)
			flat.Pix[i+2] = clampByte((float64(p.Data[i+2])*a + float64(bg.B)*bgA*inv) / outA)
			flat.Pix[i+3] = clampByte(outA * 255.0)
		}
	}
	resized := lanczos3Scale(flat, w, h)
	rgb := make([]byte, w*h*3)
	for i, j := 0, 0; i < len(resized.Pix); i, j = i+4, j+3 {
		rgb[j] = resized.Pix[i]
		rgb[j+1] = resized.Pix[i+1]
		rgb[j+2] = resized.Pix[i+2]
	}
	return rgb, true
}

// ResizeAlpha extracts the alpha channel and stretches it to `w x h`,
// mirroring `hasSameOutline` in `pack-portraits.ts`.
func ResizeAlpha(raw []byte, w, h int) ([]byte, bool) {
	p, ok := DecodePixels(raw)
	if !ok {
		return nil, false
	}
	resized := lanczos3Scale(p.ToNRGBA(), w, h)
	alpha := make([]byte, w*h)
	for i, j := 3, 0; i < len(resized.Pix); i, j = i+4, j+1 {
		alpha[j] = resized.Pix[i]
	}
	return alpha, true
}

// IsStill reports whether raw image bytes represent a single still frame
// (mirrors `isStill` in `pack-portraits.ts`).
func IsStill(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	// APNG: `acTL` chunk appears before the first `IDAT` chunk.
	if len(raw) >= 8 && string(raw[:8]) == "\x89PNG\r\n\x1a\n" {
		if idat := bytes.Index(raw, []byte("IDAT")); idat > 0 {
			if bytes.Contains(raw[:idat], []byte("acTL")) {
				return false
			}
		}
		return true
	}
	// Animated WebP.
	if len(raw) >= 12 && string(raw[0:4]) == "RIFF" && string(raw[8:12]) == "WEBP" {
		feat, err := webp.GetFeatures(bytes.NewReader(raw))
		if err != nil {
			return false
		}
		return !feat.HasAnimation && feat.FrameCount <= 1
	}
	// Animated GIF.
	if len(raw) >= 6 && (string(raw[:6]) == "GIF87a" || string(raw[:6]) == "GIF89a") {
		g, err := gif.DecodeAll(bytes.NewReader(raw))
		if err != nil {
			return false
		}
		return len(g.Image) <= 1
	}
	// AVIF / AVIS (animated sequence).
	if len(raw) >= 12 && string(raw[4:8]) == "ftyp" {
		brand := string(raw[8:12])
		if brand == "avis" {
			return false
		}
		if brand == "avif" {
			frames, _, err := goavif.DecodeAll(bytes.NewReader(raw))
			if err != nil {
				return false
			}
			return len(frames) <= 1
		}
	}
	_, _, err := image.DecodeConfig(bytes.NewReader(raw))
	return err == nil
}

func render(source PictureSource) ([]byte, bool) {
	whole, ok := PixelsOf(source.File)
	if !ok {
		return nil, false
	}
	if source.Patch != nil {
		patch, ok := PixelsOf(source.Patch.File)
		if !ok {
			return nil, false
		}
		Put(patch, whole, source.Patch.At[0], source.Patch.At[1])
	}
	out := whole
	if source.Cut != nil {
		left, top, side := source.Cut[0], source.Cut[1], source.Cut[2]
		if side <= 0 || side > 4096 {
			return nil, false
		}
		square := &Pixels{
			Data:     make([]byte, side*side*4),
			Width:    side,
			Height:   side,
			Channels: 4,
		}
		Put(whole, square, -left, -top)
		if side > StickerPx {
			out = Resize(square, StickerPx, StickerPx)
		} else {
			out = square
		}
	}
	encoded, err := EncodeWebP(out, 90, 90, 2)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

// LRU cache + 3-lane worker serialization mirroring `draw.ts`.
type cacheEntry struct {
	key   string
	done  chan struct{}
	bytes []byte
	ok    bool
}

var (
	cacheMu sync.Mutex
	lruList []string // oldest at 0, newest at end
	kept    = make(map[string]*cacheEntry)
	lanes   [numLanes]chan struct{}
	asked   int
)

func init() {
	for i := range lanes {
		lanes[i] = make(chan struct{}, 1)
	}
}

func touchLRU(key string) {
	for i, k := range lruList {
		if k == key {
			lruList = append(lruList[:i], lruList[i+1:]...)
			break
		}
	}
	lruList = append(lruList, key)
	for len(lruList) > MaxKept {
		oldest := lruList[0]
		lruList = lruList[1:]
		delete(kept, oldest)
	}
}

func removeLRU(key string) {
	delete(kept, key)
	for i, k := range lruList {
		if k == key {
			lruList = append(lruList[:i], lruList[i+1:]...)
			return
		}
	}
}

func cacheKey(source PictureSource) string {
	b, _ := json.Marshal([]any{source.File, source.Modified, source.Patch, source.Cut})
	return string(b)
}

func drawPicture(source PictureSource) ([]byte, bool) {
	key := cacheKey(source)

	cacheMu.Lock()
	entry, hit := kept[key]
	var lane chan struct{}
	if !hit {
		entry = &cacheEntry{key: key, done: make(chan struct{})}
		kept[key] = entry
		lane = lanes[asked%numLanes]
		asked++
	}
	touchLRU(key)
	cacheMu.Unlock()

	if !hit {
		lane <- struct{}{}
		bytesOut, ok := render(source)
		<-lane
		entry.bytes = bytesOut
		entry.ok = ok
		close(entry.done)
		if !ok {
			cacheMu.Lock()
			if cur, exists := kept[key]; exists && cur == entry {
				removeLRU(key)
			}
			cacheMu.Unlock()
		}
		return bytesOut, ok
	}
	<-entry.done
	return entry.bytes, entry.ok
}

// ClearCache empties the rendered picture LRU cache (useful in tests).
func ClearCache() {
	cacheMu.Lock()
	lruList = nil
	kept = make(map[string]*cacheEntry)
	cacheMu.Unlock()
}

// IsDrawn reports whether a picture has no standalone file to send.
func IsDrawn(source PictureSource) bool {
	return source.Patch != nil || source.Cut != nil
}

// PictureBytes returns a picture as sent over HTTP (composite WebP if patched/cut,
// raw file bytes otherwise).
func PictureBytes(source PictureSource) ([]byte, bool) {
	if IsDrawn(source) {
		return drawPicture(source)
	}
	return BytesOf(source.File)
}

func clampByte(v float64) byte {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return byte(v + 0.5)
}

// jpegEXIFOrientation parses the TIFF Orientation tag (0x0112) from a JPEG APP1 Exif segment.
func jpegEXIFOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			return 1
		}
		marker := data[pos+1]
		if marker == 0xDA || marker == 0xD9 { // SOS or EOI
			return 1
		}
		if marker == 0x00 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 {
			pos += 2
			continue
		}
		segLen := int(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
		if segLen < 2 || pos+2+segLen > len(data) {
			return 1
		}
		if marker == 0xE1 && segLen >= 8 { // APP1
			seg := data[pos+4 : pos+2+segLen]
			if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				return parseTIFFOrientation(seg[6:])
			}
		}
		pos += 2 + segLen
	}
	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(tiff[2:4]) != 42 {
		return 1
	}
	ifdOff := int(bo.Uint32(tiff[4:8]))
	if ifdOff+2 > len(tiff) {
		return 1
	}
	count := int(bo.Uint16(tiff[ifdOff : ifdOff+2]))
	for i := 0; i < count; i++ {
		off := ifdOff + 2 + i*12
		if off+12 > len(tiff) {
			return 1
		}
		if bo.Uint16(tiff[off:off+2]) == 0x0112 {
			val := int(bo.Uint16(tiff[off+8 : off+10]))
			if val >= 1 && val <= 8 {
				return val
			}
			return 1
		}
	}
	return 1
}

func applyOrientation(src *image.NRGBA, orient int) *image.NRGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	var dst *image.NRGBA
	if orient >= 5 && orient <= 8 {
		dst = image.NewNRGBA(image.Rect(0, 0, h, w))
	} else {
		dst = image.NewNRGBA(image.Rect(0, 0, w, h))
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch orient {
			case 2: // flip horizontal
				dx, dy = w-1-x, y
			case 3: // rotate 180
				dx, dy = w-1-x, h-1-y
			case 4: // flip vertical
				dx, dy = x, h-1-y
			case 5: // transpose
				dx, dy = y, x
			case 6: // rotate 90 CW
				dx, dy = h-1-y, x
			case 7: // transverse
				dx, dy = h-1-y, w-1-x
			case 8: // rotate 270 CW
				dx, dy = y, w-1-x
			default:
				dx, dy = x, y
			}
			dst.SetNRGBA(dx, dy, src.NRGBAAt(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}
