package stickers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/draw"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
)

var stickerPictureNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// StickersProblem validates a raw `stickers.json` manifest object (`stickersProblem` in `stickers/stickers.ts`).
func StickersProblem(val any) string {
	obj, ok := val.(map[string]any)
	if !ok {
		return "stickers.json must be a JSON object."
	}
	if outfits, has := obj["outfits"]; has && outfits != nil {
		om, ok := outfits.(map[string]any)
		if !ok {
			return "outfits must be an object mapping outfit name to description."
		}
		for k, v := range om {
			if !stickerPictureNameRe.MatchString(k) {
				return fmt.Sprintf("invalid outfit name %q.", k)
			}
			if sv, ok := v.(string); !ok || strings.TrimSpace(sv) == "" {
				return fmt.Sprintf("outfit %q needs a non-empty description.", k)
			}
		}
	}
	if st, has := obj["stickers"]; has && st != nil {
		sm, ok := st.(map[string]any)
		if !ok {
			return "stickers must be an object."
		}
		for k, v := range sm {
			if !stickerPictureNameRe.MatchString(k) {
				return fmt.Sprintf("invalid sticker name %q.", k)
			}
			if _, ok := v.(map[string]any); !ok {
				return fmt.Sprintf("sticker %q must be an object.", k)
			}
		}
	}
	return ""
}

type CutSpec struct {
	Portrait string `json:"portrait"`
	Square   [3]int `json:"square"`
}

type ManifestEntry struct {
	Look   string   `json:"look,omitempty"`
	Hidden bool     `json:"hidden,omitempty"`
	Cut    *CutSpec `json:"cut,omitempty"`
}

type Manifest struct {
	Outfits  map[string]string        `json:"outfits,omitempty"`
	Stickers map[string]ManifestEntry `json:"stickers,omitempty"`
}

type Sticker struct {
	Name        string            `json:"name"`
	File        string            `json:"file"`
	ContentType string            `json:"contentType"`
	Modified    int64             `json:"modified,omitempty"`
	Version     string            `json:"version"`
	Look        string            `json:"look"`
	Outfit      string            `json:"outfit,omitempty"`
	OutfitWord  string            `json:"outfitWord,omitempty"`
	Patch       *draw.PatchSource `json:"patch,omitempty"`
	Cut         *[3]int           `json:"cut,omitempty"`
}

type StickerSet struct {
	Stickers map[string]Sticker
	Order    []string
	Outfits  map[string]string
}

var contentTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
	".avif": "image/avif",
}

func readManifest(path string) Manifest {
	var m Manifest
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func DeclaredOutfits(workspace string) map[string]string {
	m := readManifest(filepath.Join(workspace, "stickers", "stickers.json"))
	out := make(map[string]string)
	for k, v := range m.Outfits {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			out[k] = v
		}
	}
	return out
}

func splitPictureName(name string, outfits map[string]string) (prefix, rest string) {
	// Deterministic longest-prefix match instead of randomized map iteration.
	keys := make([]string, 0, len(outfits))
	for word := range outfits {
		keys = append(keys, word)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	for _, word := range keys {
		if strings.HasPrefix(name, word+"-") {
			return word, name[len(word)+1:]
		}
	}
	return "", name
}

// ReadStickers mirrors `readStickers` in kazusa-ref `stickers/stickers.ts`,
// including both standalone files and stickers cut from portraits.
func ReadStickers(workspace string) StickerSet {
	dir := filepath.Join(workspace, "stickers")
	entries, _ := os.ReadDir(dir)
	manifest := readManifest(filepath.Join(dir, "stickers.json"))
	declared := DeclaredOutfits(workspace)
	set := StickerSet{
		Stickers: make(map[string]Sticker),
		Outfits:  make(map[string]string),
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		ct, ok := contentTypes[ext]
		if !ok {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ext)
		if !stickerPictureNameRe.MatchString(name) {
			continue
		}
		full := filepath.Join(dir, e.Name())
		fi, err := e.Info()
		if err != nil {
			continue
		}
		mod := fi.ModTime().UnixMilli()
		outfitWord, rest := splitPictureName(name, declared)
		mood := strings.ReplaceAll(rest, "-", " ")
		outfit := ""
		if outfitWord != "" {
			outfit = declared[outfitWord]
			if outfit != "" {
				set.Outfits[outfitWord] = outfit
			}
		}
		look := mood
		if entryLook := strings.TrimSpace(manifest.Stickers[name].Look); entryLook != "" {
			look = entryLook
		}
		set.Stickers[name] = Sticker{
			Name:        name,
			File:        full,
			ContentType: ct,
			Modified:    mod,
			Version:     strconv.FormatInt(mod, 36),
			Look:        look,
			Outfit:      outfit,
			OutfitWord:  outfitWord,
		}
		set.Order = append(set.Order, name)
	}
	// Portrait-cut stickers fill names without a standalone file.
	for _, c := range CutStickers(workspace) {
		if _, exists := set.Stickers[c.Name]; exists {
			continue
		}
		set.Stickers[c.Name] = stickerFromCut(c, manifest, declared, set)
		set.Order = append(set.Order, c.Name)
	}
	sort.Strings(set.Order)
	return set
}

// WornStickers returns stickers matching `worn`, or default-outfit stickers when none match.
func WornStickers(set StickerSet, worn string) []Sticker {
	filter := func(outfit string) []Sticker {
		var out []Sticker
		for _, name := range set.Order {
			if s := set.Stickers[name]; s.OutfitWord == outfit {
				out = append(out, s)
			}
		}
		return out
	}
	if theirs := filter(worn); len(theirs) > 0 {
		return theirs
	}
	return filter("")
}

// StickerText formats the frozen text description (`stickers/stickers.ts`).
func StickerText(senderName string, s Sticker) string {
	parts := []string{senderName, s.Look}
	if s.Outfit != "" {
		parts = append(parts, "in "+s.Outfit)
	}
	return strings.Join(parts, ", ")
}

func StickerURL(agentID string, s Sticker) string {
	q := url.Values{}
	q.Set("id", agentID)
	q.Set("name", s.Name)
	if s.Version != "" {
		q.Set("v", s.Version)
	}
	return "/kazusa/sticker?" + q.Encode()
}

// RegisterHTTP mounts `GET /kazusa/sticker?id=&name=&v=` mirroring `stickers/http.ts`.
func RegisterHTTP(mux *http.ServeMux, workspaceOf func(id string) (string, bool)) {
	mux.HandleFunc("GET /kazusa/sticker", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		name := r.URL.Query().Get("name")
		ws, ok := workspaceOf(id)
		if !ok || name == "" {
			httphelper.SendJSON(w, 404, map[string]any{"error": fmt.Sprintf("Sticker not found: %s/%s", id, name)})
			return
		}
		st, ok := ReadStickers(ws).Stickers[name]
		if !ok {
			httphelper.SendJSON(w, 404, map[string]any{"error": fmt.Sprintf("Sticker not found: %s/%s", id, name)})
			return
		}
		if st.Patch != nil || st.Cut != nil {
			src := draw.PictureSource{
				File:        st.File,
				ContentType: st.ContentType,
				Modified:    st.Modified,
				Patch:       st.Patch,
				Cut:         st.Cut,
			}
			data, ok := draw.PictureBytes(src)
			if !ok || !httphelper.SendPictureBytes(w, data, st.ContentType) {
				httphelper.SendJSON(w, 404, map[string]any{"error": fmt.Sprintf("Sticker not found: %s/%s", id, name)})
			}
			return
		}
		if !httphelper.SendPicture(w, st.File, st.ContentType) {
			httphelper.SendJSON(w, 404, map[string]any{"error": fmt.Sprintf("Sticker not found: %s/%s", id, name)})
		}
	})
}
