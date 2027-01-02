package stickers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/draw"
)

type portraitPlacementManifest struct {
	Sticker *[3]int `json:"sticker,omitempty"`
}

type portraitPatchManifest struct {
	On string  `json:"on"`
	At *[2]int `json:"at,omitempty"`
}

type portraitsManifestLight struct {
	Placement map[string]portraitPlacementManifest `json:"placement,omitempty"`
	Patches   map[string]portraitPatchManifest     `json:"patches,omitempty"`
}

type portraitFileLight struct {
	name     string
	file     string
	modified int64
	isPacked bool
	patch    *draw.PatchSource
}

func fileMtimeMS(p string) (int64, bool) {
	fi, err := os.Stat(p)
	if err != nil {
		return 0, false
	}
	return fi.ModTime().UnixMilli(), true
}

func listRasterFiles(dir string) []portraitFileLight {
	pics, ok := core.ReadPictures(dir)
	if !ok {
		return nil
	}
	out := make([]portraitFileLight, 0, len(pics))
	for _, p := range pics {
		out = append(out, portraitFileLight{
			name:     p.Name,
			file:     p.File,
			modified: p.ModifiedMS,
		})
	}
	return out
}

func readPortraitFilesLight(workspace string, manifest portraitsManifestLight) []portraitFileLight {
	dir := filepath.Join(workspace, "portraits")
	whole := listRasterFiles(dir)
	if len(manifest.Patches) == 0 {
		return whole
	}
	names := make(map[string]bool, len(whole))
	for _, p := range whole {
		names[p.name] = true
	}
	bodies := make(map[string]portraitFileLight)
	for _, p := range listRasterFiles(filepath.Join(dir, "bodies")) {
		bodies[p.name] = p
	}
	patches := make(map[string]portraitFileLight)
	for _, p := range listRasterFiles(filepath.Join(dir, "patches")) {
		patches[p.name] = p
	}
	written, _ := fileMtimeMS(filepath.Join(dir, "portraits.json"))
	out := append([]portraitFileLight(nil), whole...)
	for name, spec := range manifest.Patches {
		if names[name] || !core.IsPictureName(name) {
			continue
		}
		body, ok := bodies[spec.On]
		if !ok {
			continue
		}
		if spec.At == nil {
			mod := max(body.modified, written)
			out = append(out, portraitFileLight{
				name:     name,
				file:     body.file,
				modified: mod,
				isPacked: true,
			})
			continue
		}
		patch, ok := patches[name]
		if !ok {
			continue
		}
		mod := max(body.modified, max(patch.modified, written))
		out = append(out, portraitFileLight{
			name:     name,
			file:     body.file,
			modified: mod,
			isPacked: true,
			patch:    &draw.PatchSource{File: patch.file, At: *spec.At},
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name+"." < out[j].name+"." })
	return out
}

// CutSticker describes a sticker rendered dynamically from a portrait square
// (mirrors `StickerPicture` in kazusa-ref `stickers/stickers.ts`).
type CutSticker struct {
	Name        string
	File        string
	ContentType string
	Modified    int64
	Patch       *draw.PatchSource
	Cut         [3]int
	Portrait    string
	Shared      bool
}

// CutStickers returns stickers cut from a workspace's portraits: explicit `cut`
// entries in `stickers/stickers.json`, plus packed looks of outfits that have
// `placement.sticker` in `portraits/portraits.json`.
func CutStickers(workspace string) []CutSticker {
	dir := filepath.Join(workspace, "portraits")
	squaresFile := filepath.Join(dir, "portraits.json")
	var portraits portraitsManifestLight
	if raw, err := os.ReadFile(squaresFile); err == nil {
		_ = json.Unmarshal(raw, &portraits)
	}
	manifestFile := filepath.Join(workspace, "stickers", "stickers.json")
	manifest := readManifest(manifestFile)

	hasOwn := false
	for name, e := range manifest.Stickers {
		if e.Cut != nil && !e.Hidden && core.IsPictureName(name) {
			hasOwn = true
			break
		}
	}
	hasPlacement := false
	for _, pl := range portraits.Placement {
		if pl.Sticker != nil {
			hasPlacement = true
			break
		}
	}
	if !hasOwn && !hasPlacement {
		return nil
	}

	looksList := readPortraitFilesLight(workspace, portraits)
	looks := make(map[string]portraitFileLight, len(looksList))
	for _, l := range looksList {
		looks[l.name] = l
	}
	seen := make(map[string]bool)
	var out []CutSticker
	add := func(name string, look portraitFileLight, ok bool, cut *[3]int, writtenIn string, shared bool) {
		if !ok || cut == nil || seen[name] {
			return
		}
		mod := look.modified
		if wm, wok := fileMtimeMS(writtenIn); wok && wm > mod {
			mod = wm
		}
		seen[name] = true
		out = append(out, CutSticker{
			Name:        name,
			File:        look.file,
			ContentType: "image/webp",
			Modified:    mod,
			Patch:       look.patch,
			Cut:         *cut,
			Portrait:    look.name,
			Shared:      shared,
		})
	}
	declared := declaredOutfitsFromManifest(manifest)
	for name, e := range manifest.Stickers {
		if e.Cut != nil && !e.Hidden && core.IsPictureName(name) && isValidCutSquare(e.Cut.Square) {
			look, ok := looks[e.Cut.Portrait]
			add(name, look, ok, &e.Cut.Square, manifestFile, false)
		}
	}
	for _, look := range looksList {
		if !look.isPacked || manifest.Stickers[look.name].Hidden {
			continue
		}
		prefix, _ := splitPictureName(look.name, declared)
		if pl, ok := portraits.Placement[prefix]; ok && pl.Sticker != nil && isValidCutSquare(*pl.Sticker) {
			add(look.name, look, true, pl.Sticker, squaresFile, true)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name+"." < out[j].Name+"." })
	return out
}

func stickerFromCut(c CutSticker, manifest Manifest, declared map[string]string, set StickerSet) Sticker {
	outfitWord, rest := splitPictureName(c.Name, declared)
	mood := strings.ReplaceAll(rest, "-", " ")
	outfit := ""
	if outfitWord != "" {
		outfit = declared[outfitWord]
		if outfit != "" {
			set.Outfits[outfitWord] = outfit
		}
	}
	look := mood
	if entryLook := strings.TrimSpace(manifest.Stickers[c.Name].Look); entryLook != "" {
		look = entryLook
	}
	cutCopy := c.Cut
	return Sticker{
		Name:        c.Name,
		File:        c.File,
		ContentType: c.ContentType,
		Modified:    c.Modified,
		Version:     strconv.FormatInt(c.Modified, 36),
		Look:        look,
		Outfit:      outfit,
		OutfitWord:  outfitWord,
		Patch:       c.Patch,
		Cut:         &cutCopy,
	}
}
