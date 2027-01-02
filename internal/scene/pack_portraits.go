package scene

import (
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/draw"
	"github.com/f1yingbanana/kazusa-go/internal/stickers"
)

// Constants mirroring kazusa-ref `scene/pack-portraits.ts`.
const (
	packCell          = 8
	packNoise         = 4
	packMaxShare      = 0.4
	packStickerToFace = 1.9
	packStickerRise   = 0.08
	packSmall         = 24
	packSameSquare    = 8
	packSameFace      = 18
	packSameOutline   = 32
)

type pixelBox struct {
	left, top, width, height int
}

type packBody struct {
	on     string
	pixels *draw.Pixels
	look   *PortraitFull
}

// Packed reports the outcome of PackPortraits (mirrors `Packed` in `scene/pack-portraits.ts`).
type Packed struct {
	Looks    int   `json:"looks"`
	Whole    int   `json:"whole"`
	Stickers int   `json:"stickers"`
	Before   int64 `json:"before"`
	After    int64 `json:"after"`
}

// difference returns the smallest box of whole 8x8 cells around everything that differs,
// or nil when the images match within packNoise.
func difference(a, b *draw.Pixels) *pixelBox {
	w, h := a.Width, a.Height
	left, top := w, h
	right, bottom := 0, 0
	for y0 := 0; y0 < h; y0 += packCell {
		for x0 := 0; x0 < w; x0 += packCell {
			y1 := min(y0+packCell, h)
			x1 := min(x0+packCell, w)
			sum := 0.0
			for y := y0; y < y1; y++ {
				rowOff := (y*w + x0) * 4
				rowEnd := (y*w + x1) * 4
				for at := rowOff; at < rowEnd; at += 4 {
					aAlpha := float64(a.Data[at+3])
					bAlpha := float64(b.Data[at+3])
					sum += math.Abs(aAlpha - bAlpha)
					for ch := 0; ch < 3; ch++ {
						sum += math.Abs(float64(a.Data[at+ch])*aAlpha-float64(b.Data[at+ch])*bAlpha) / 255.0
					}
				}
			}
			cellAvg := sum / float64((x1-x0)*(y1-y0)*4)
			if cellAvg <= packNoise {
				continue
			}
			if x0 < left {
				left = x0
			}
			if y0 < top {
				top = y0
			}
			if x1 > right {
				right = x1
			}
			if y1 > bottom {
				bottom = y1
			}
		}
	}
	if right == 0 {
		return nil
	}
	left = max(0, left-packCell)
	top = max(0, top-packCell)
	right = min(w, right+packCell)
	bottom = min(h, bottom+packCell)
	return &pixelBox{left: left, top: top, width: right - left, height: bottom - top}
}

func patchOf(p *draw.Pixels, box pixelBox) ([]byte, error) {
	cropped := draw.Extract(p, box.left, box.top, box.width, box.height)
	return draw.EncodeWebP(cropped, 90, -1, 4)
}

func squareAround(boxes []pixelBox, p *draw.Pixels) [3]int {
	left := boxes[0].left
	top := boxes[0].top
	right := boxes[0].left + boxes[0].width
	bottom := boxes[0].top + boxes[0].height
	for _, b := range boxes[1:] {
		if b.left < left {
			left = b.left
		}
		if b.top < top {
			top = b.top
		}
		if b.left+b.width > right {
			right = b.left + b.width
		}
		if b.top+b.height > bottom {
			bottom = b.top + b.height
		}
	}
	side := int(math.Round(float64(max(right-left, bottom-top)) * packStickerToFace))
	side = min(side, min(p.Width, p.Height))
	within := func(middle float64, length int) int {
		v := middle - float64(side)/2.0
		maxV := float64(length - side)
		if v < 0 {
			v = 0
		}
		if v > maxV {
			v = maxV
		}
		return int(math.Round(v))
	}
	cx := float64(left+right) / 2.0
	cy := float64(top+bottom)/2.0 - float64(side)*packStickerRise
	return [3]int{within(cx, p.Width), within(cy, p.Height), side}
}

func hasSameOutline(a, b []byte) bool {
	one, ok1 := draw.ResizeAlpha(a, packSmall, packSmall)
	other, ok2 := draw.ResizeAlpha(b, packSmall, packSmall)
	if !ok1 || !ok2 || len(one) != len(other) {
		return false
	}
	apart := 0
	for i := range one {
		d := int(one[i]) - int(other[i])
		if d < 0 {
			d = -d
		}
		apart += d
	}
	return float64(apart)/float64(packSmall*packSmall) <= packSameOutline
}

type stickerPair struct {
	file     string
	modified int64
	fromKey  string
	cutBytes []byte
}

func sameStickers(pairs []stickerPair) map[string]bool {
	out := make(map[string]bool)
	if len(pairs) == 0 {
		return out
	}
	grey := color.NRGBA{R: 0x80, G: 0x80, B: 0x80, A: 0xff}
	diffs := make([][]int, 0, len(pairs))
	valid := make([]stickerPair, 0, len(pairs))
	for _, pair := range pairs {
		raw, err := os.ReadFile(pair.file)
		if err != nil {
			continue
		}
		own, ok1 := draw.FlattenAndResizeRGB(raw, grey, packSmall, packSmall)
		given, ok2 := draw.FlattenAndResizeRGB(pair.cutBytes, grey, packSmall, packSmall)
		if !ok1 || !ok2 || len(own) != len(given) {
			continue
		}
		d := make([]int, len(own))
		for i := range own {
			d[i] = int(own[i]) - int(given[i])
		}
		diffs = append(diffs, d)
		valid = append(valid, pair)
	}
	if len(diffs) == 0 {
		return out
	}
	n := len(diffs[0])
	shared := make([]int, n)
	if len(diffs) >= 3 {
		vals := make([]int, len(diffs))
		for at := 0; at < n; at++ {
			for i, d := range diffs {
				vals[i] = d[at]
			}
			sort.Ints(vals)
			shared[at] = vals[len(vals)>>1]
		}
	}
	for i, pair := range valid {
		one := diffs[i]
		sum := 0
		allWithin := true
		for at, v := range one {
			if v < 0 {
				sum -= v
			} else {
				sum += v
			}
			diffShared := v - shared[at]
			if diffShared < 0 {
				diffShared = -diffShared
			}
			if diffShared > packSameFace {
				allWithin = false
			}
		}
		mean := float64(sum) / float64(len(one))
		if mean <= packSameSquare && allWithin {
			out[pair.file] = true
		}
	}
	return out
}

func hasOneFile(file string) bool {
	dir := filepath.Dir(file)
	base := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	count := 0
	for _, e := range entries {
		name := e.Name()
		if strings.TrimSuffix(name, filepath.Ext(name)) == base {
			count++
		}
	}
	return count == 1
}

func isStillFile(file string) bool {
	raw, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	return draw.IsStill(raw)
}

func bestFit(bodies []*packBody, pixels *draw.Pixels) (*packBody, *pixelBox) {
	w, h := pixels.Width, pixels.Height
	var best *packBody
	var bestBox *pixelBox
	least := float64(w*h) * packMaxShare
	for _, body := range bodies {
		if body.pixels.Width != w || body.pixels.Height != h {
			continue
		}
		box := difference(body.pixels, pixels)
		area := 0.0
		if box != nil {
			area = float64(box.width * box.height)
		}
		if area >= least {
			continue
		}
		least = area
		best = body
		bestBox = box
	}
	return best, bestBox
}

func sizeOfDirs(dirs []string) int64 {
	var total int64
	for _, dir := range dirs {
		for _, p := range readPicturesDir(dir) {
			if fi, err := os.Stat(p.File); err == nil {
				total += fi.Size()
			}
		}
	}
	return total
}

func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}

type cutStickerEntry struct {
	name   string
	source draw.PictureSource
}

func readCutStickers(workspace string) []cutStickerEntry {
	portraits := ReadPortraitsManifest(workspace)
	manifestFile := filepath.Join(workspace, "stickers", "stickers.json")
	var manifest stickers.Manifest
	if raw, err := os.ReadFile(manifestFile); err == nil {
		_ = json.Unmarshal(raw, &manifest)
	}
	hasAnyStickerPlacement := false
	for _, pl := range portraits.Placement {
		if pl.Sticker != nil {
			hasAnyStickerPlacement = true
			break
		}
	}
	hasOwn := false
	for name, entry := range manifest.Stickers {
		if entry.Cut != nil && !entry.Hidden && isPictureName(name) && entry.Cut.Square[2] > 0 && entry.Cut.Square[2] <= 4096 {
			hasOwn = true
			break
		}
	}
	if !hasOwn && !hasAnyStickerPlacement {
		return nil
	}
	looksList := ReadPortraitFiles(workspace, portraits)
	looks := make(map[string]PortraitFull, len(looksList))
	for _, l := range looksList {
		looks[l.Name] = l
	}
	seen := make(map[string]bool)
	var out []cutStickerEntry
	add := func(name string, look PortraitFull, ok bool, cut *[3]int, writtenIn string) {
		if !ok || cut == nil || seen[name] {
			return
		}
		mod := look.Modified
		if wm, wok := fileMtimeMS(writtenIn); wok && wm > mod {
			mod = wm
		}
		var patch *draw.PatchSource
		if look.Patch != nil {
			patch = &draw.PatchSource{File: look.Patch.File, At: look.Patch.At}
		}
		cp := *cut
		seen[name] = true
		out = append(out, cutStickerEntry{
			name: name,
			source: draw.PictureSource{
				File:        look.File,
				ContentType: "image/webp",
				Modified:    mod,
				Patch:       patch,
				Cut:         &cp,
			},
		})
	}
	for name, entry := range manifest.Stickers {
		if entry.Cut != nil && !entry.Hidden && isPictureName(name) && entry.Cut.Square[2] > 0 && entry.Cut.Square[2] <= 4096 {
			look, ok := looks[entry.Cut.Portrait]
			add(name, look, ok, &entry.Cut.Square, manifestFile)
		}
	}
	outfits := make(map[string]bool, len(manifest.Outfits))
	for k := range manifest.Outfits {
		outfits[k] = true
	}
	squaresFile := filepath.Join(PortraitsDir(workspace), "portraits.json")
	for _, look := range looksList {
		if !IsPacked(workspace, look.File) || manifest.Stickers[look.Name].Hidden {
			continue
		}
		prefix, _ := splitOutfitMood(look.Name, outfits)
		if pl, ok := portraits.Placement[prefix]; ok && pl.Sticker != nil {
			add(look.Name, look, true, pl.Sticker, squaresFile)
		}
	}
	return out
}

func cutKey(e cutStickerEntry) string {
	b, _ := json.Marshal([]any{e.name, e.source.File, e.source.Modified, e.source.Patch, e.source.Cut})
	return string(b)
}

func readStickerFileNames(workspace string) map[string]bool {
	out := make(map[string]bool)
	for _, p := range readPicturesDir(filepath.Join(workspace, "stickers")) {
		out[p.Name] = true
	}
	for _, c := range readCutStickers(workspace) {
		out[c.name] = true
	}
	return out
}

func restingMoodIndex(mood string) int {
	for i, m := range RestingMoods {
		if m == mood {
			return i
		}
	}
	return len(RestingMoods)
}

// PackPortraits mirrors `packPortraits` in kazusa-ref `scene/pack-portraits.ts`.
func PackPortraits(workspace string) (Packed, error) {
	dir := PortraitsDir(workspace)
	stickersDir := filepath.Join(workspace, "stickers")
	bodiesDir := filepath.Join(dir, "bodies")
	patchesDir := filepath.Join(dir, "patches")
	folders := []string{dir, bodiesDir, patchesDir, stickersDir}
	before := sizeOfDirs(folders)

	jsonFile := filepath.Join(dir, "portraits.json")
	written, hasWritten := fileMtimeMS(jsonFile)
	jsonRaw, err := ReadPortraitsJSON(workspace)
	if err != nil {
		return Packed{}, err
	}
	manifest := ReadPortraitsManifest(workspace)
	patches := make(map[string]PatchSpec, len(manifest.Patches))
	for k, v := range manifest.Patches {
		patches[k] = v
	}
	placementRaw, _ := jsonRaw["placement"].(map[string]any)
	placement := make(map[string]PortraitPlacement, len(manifest.Placement))
	for k, v := range manifest.Placement {
		placement[k] = v
	}
	declared := stickers.DeclaredOutfits(workspace)
	outfits := make(map[string]bool, len(declared))
	for k := range declared {
		outfits[k] = true
	}
	outfitOf := func(name string) string {
		prefix, _ := splitOutfitMood(name, outfits)
		return prefix
	}
	moodOf := func(name string) string {
		_, rest := splitOutfitMood(name, outfits)
		return rest
	}
	withStickers := make(map[string]bool)
	for name := range readStickerFileNames(workspace) {
		withStickers[outfitOf(name)] = true
	}
	taken := make(map[string]bool)
	for _, spec := range patches {
		taken[spec.On] = true
	}
	for _, p := range readPicturesDir(bodiesDir) {
		taken[p.Name] = true
	}

	type fileCopy struct{ from, to string }
	type drawnPatch struct {
		file  string
		bytes []byte
	}
	var packed []PortraitFull
	var copies []fileCopy
	var drawn []drawnPatch

	allLooks := ReadPortraitFiles(workspace, manifest)
	grouped := make(map[string][]PortraitFull)
	var outfitOrder []string
	for _, look := range allLooks {
		o := outfitOf(look.Name)
		if _, exists := grouped[o]; !exists {
			outfitOrder = append(outfitOrder, o)
		}
		grouped[o] = append(grouped[o], look)
	}

	for _, outfit := range outfitOrder {
		pictures := grouped[outfit]
		var bodies []*packBody
		for _, pic := range pictures {
			if !IsPacked(workspace, pic.File) {
				continue
			}
			spec, ok := patches[pic.Name]
			if !ok || spec.On == "" {
				continue
			}
			exists := false
			for _, b := range bodies {
				if b.on == spec.On {
					exists = true
					break
				}
			}
			if exists {
				continue
			}
			if pixels, ok := draw.PixelsOf(pic.File); ok {
				bodies = append(bodies, &packBody{on: spec.On, pixels: pixels})
			}
		}

		var whole []PortraitFull
		for _, pic := range pictures {
			if !IsPacked(workspace, pic.File) {
				whole = append(whole, pic)
			}
		}
		sort.SliceStable(whole, func(i, j int) bool {
			return restingMoodIndex(moodOf(whole[i].Name)) < restingMoodIndex(moodOf(whole[j].Name))
		})

		var faces []pixelBox
		for i := range whole {
			look := whole[i]
			pixels, ok := draw.PixelsOf(look.File)
			if !ok || !hasOneFile(look.File) || !isStillFile(look.File) {
				continue
			}
			body, box := bestFit(bodies, pixels)
			if body == nil {
				on := look.Name
				short := on
				if len(short) > 60 {
					short = short[:60]
				}
				short = strings.TrimSuffix(short, "-")
				for n := 2; taken[on]; n++ {
					on = fmt.Sprintf("%s-%d", short, n)
				}
				taken[on] = true
				lk := look
				bodies = append(bodies, &packBody{on: on, pixels: pixels, look: &lk})
				continue
			}
			if body.look != nil {
				bl := *body.look
				copies = append(copies, fileCopy{
					from: bl.File,
					to:   filepath.Join(bodiesDir, body.on+filepath.Ext(bl.File)),
				})
				patches[bl.Name] = PatchSpec{On: body.on}
				packed = append(packed, bl)
				body.look = nil
			}
			if box != nil {
				patchBytes, err := patchOf(pixels, *box)
				if err != nil {
					return Packed{}, err
				}
				drawn = append(drawn, drawnPatch{
					file:  filepath.Join(patchesDir, look.Name+".webp"),
					bytes: patchBytes,
				})
				faces = append(faces, *box)
			}
			spec := PatchSpec{On: body.on}
			if box != nil {
				at := [2]int{box.left, box.top}
				spec.At = &at
			}
			patches[look.Name] = spec
			packed = append(packed, look)
		}

		var packedBodies []*packBody
		for _, b := range bodies {
			if b.look == nil {
				packedBodies = append(packedBodies, b)
			}
		}
		if len(packedBodies) > 0 && len(faces) > 0 {
			first := packedBodies[0]
			sameSize := true
			for _, other := range packedBodies[1:] {
				if other.pixels.Width != first.pixels.Width || other.pixels.Height != first.pixels.Height {
					sameSize = false
					break
				}
			}
			if sameSize && !withStickers[outfit] && placement[outfit].Sticker == nil {
				pl := placement[outfit]
				sq := squareAround(faces, first.pixels)
				pl.Sticker = &sq
				placement[outfit] = pl
			}
		}
	}

	if len(packed) > 0 {
		checkUnchanged := func() error {
			cur, curOk := fileMtimeMS(jsonFile)
			if curOk != hasWritten || cur != written {
				return fmt.Errorf("%s changed while it was packed. Run it again.", dir)
			}
			for _, p := range packed {
				pm, ok := fileMtimeMS(p.File)
				if !ok || pm != p.Modified {
					return fmt.Errorf("%s changed while it was packed. Run it again.", dir)
				}
			}
			return nil
		}
		if err := checkUnchanged(); err != nil {
			return Packed{}, err
		}
		if err := os.MkdirAll(bodiesDir, 0o755); err != nil {
			return Packed{}, err
		}
		if err := os.MkdirAll(patchesDir, 0o755); err != nil {
			return Packed{}, err
		}
		for _, c := range copies {
			if err := copyFile(c.from, c.to); err != nil {
				return Packed{}, err
			}
		}
		for _, d := range drawn {
			if err := os.WriteFile(d.file, d.bytes, 0o644); err != nil {
				return Packed{}, err
			}
		}
		if err := checkUnchanged(); err != nil {
			return Packed{}, err
		}
		if len(placement) > 0 {
			mergedPlacement := make(map[string]any, len(placementRaw)+len(placement))
			for k, v := range placementRaw {
				mergedPlacement[k] = v
			}
			for k, pl := range placement {
				existing, _ := mergedPlacement[k].(map[string]any)
				entry := make(map[string]any, len(existing)+1)
				for ek, ev := range existing {
					entry[ek] = ev
				}
				if pl.Sticker != nil {
					entry["sticker"] = *pl.Sticker
				}
				mergedPlacement[k] = entry
			}
			jsonRaw["placement"] = mergedPlacement
		}
		jsonRaw["patches"] = patches
		if err := WritePortraitsJSON(workspace, jsonRaw); err != nil {
			return Packed{}, err
		}
		hasInDir := func(folder, name string) bool {
			for _, p := range readPicturesDir(folder) {
				if p.Name == name {
					return true
				}
			}
			return false
		}
		savedManifest := ReadPortraitsManifest(workspace)
		for _, p := range packed {
			saved, ok := savedManifest.Patches[p.Name]
			if !ok {
				continue
			}
			sb, _ := json.Marshal(saved)
			pb, _ := json.Marshal(patches[p.Name])
			if string(sb) != string(pb) {
				continue
			}
			if !hasInDir(bodiesDir, saved.On) {
				continue
			}
			if saved.At != nil && !hasInDir(patchesDir, p.Name) {
				continue
			}
			if curMod, mok := fileMtimeMS(p.File); mok && curMod == p.Modified {
				_ = os.Remove(p.File)
			}
		}
	}

	// Delete duplicate sticker files matching portrait-cut squares.
	stickerFiles := make(map[string]PortraitFull)
	for _, s := range readPicturesDir(stickersDir) {
		stickerFiles[s.Name] = s
	}
	stickersRemoved := 0
	cutsByOutfit := make(map[string][]cutStickerEntry)
	for _, c := range readCutStickers(workspace) {
		o := outfitOf(c.name)
		cutsByOutfit[o] = append(cutsByOutfit[o], c)
	}
	for _, cuts := range cutsByOutfit {
		var pairs []stickerPair
		for _, c := range cuts {
			sf, ok := stickerFiles[c.name]
			if !ok || !hasOneFile(sf.File) {
				continue
			}
			if _, ok := draw.PixelsOf(sf.File); !ok || !isStillFile(sf.File) {
				continue
			}
			rendered, ok := draw.PictureBytes(c.source)
			if !ok {
				continue
			}
			rawSticker, err := os.ReadFile(sf.File)
			if err != nil {
				continue
			}
			if hasSameOutline(rawSticker, rendered) {
				pairs = append(pairs, stickerPair{
					file:     sf.File,
					modified: sf.Modified,
					fromKey:  cutKey(c),
					cutBytes: rendered,
				})
			}
		}
		same := sameStickers(pairs)
		given := make(map[string]bool)
		for _, c := range readCutStickers(workspace) {
			given[cutKey(c)] = true
		}
		for _, pair := range pairs {
			if !same[pair.file] || !given[pair.fromKey] {
				continue
			}
			if curMod, mok := fileMtimeMS(pair.file); mok && curMod == pair.modified {
				if err := os.Remove(pair.file); err == nil {
					stickersRemoved++
				}
			}
		}
	}

	return Packed{
		Looks:    len(patches),
		Whole:    len(readPicturesDir(dir)),
		Stickers: stickersRemoved,
		Before:   before,
		After:    sizeOfDirs(folders),
	}, nil
}
