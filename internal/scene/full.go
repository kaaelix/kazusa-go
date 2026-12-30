package scene

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/draw"
	"github.com/f1yingbanana/kazusa-go/internal/editor"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/stickers"
)

// BackdropLibrary mirrors `BackdropLibrary` in kazusa-ref `scene/backdrops.ts`.
type BackdropLibrary struct {
	Sets  map[string]BackdropSet
	Order []string
	Key   string
}

func ReadBackdrops(libraryDir string) BackdropLibrary {
	lib := BackdropLibrary{Sets: make(map[string]BackdropSet)}
	entries, err := os.ReadDir(libraryDir)
	if err != nil {
		lib.Key = "[]"
		return lib
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	var keys []any
	for _, name := range names {
		set, ok := ReadBackdropSet(libraryDir, name)
		if !ok {
			continue
		}
		lib.Sets[name] = set
		lib.Order = append(lib.Order, name)
		var fileStamps []string
		for _, fn := range set.Order {
			f := set.Files[fn]
			fileStamps = append(fileStamps, f.Name+":"+f.Version)
		}
		keys = append(keys, map[string]any{"set": name, "files": fileStamps, "states": set.States})
	}
	kb, _ := json.Marshal(keys)
	lib.Key = string(kb)
	return lib
}

func BackdropsOnWire(lib BackdropLibrary) map[string]any {
	wire := make(map[string]any, len(lib.Sets))
	for _, name := range lib.Order {
		set := lib.Sets[name]
		files := make([]map[string]any, 0, len(set.Order))
		for _, fn := range set.Order {
			f := set.Files[fn]
			item := map[string]any{
				"name": f.Name,
				"url":  BackdropURL(name, f),
				"time": f.Time,
			}
			if f.State != "" {
				item["state"] = f.State
			}
			files = append(files, item)
		}
		entry := map[string]any{"files": files}
		if len(set.States) > 0 {
			entry["states"] = set.States
		}
		wire[name] = entry
	}
	return wire
}

// PortraitPlacement mirrors `PortraitPlacement` in `scene/portrait-files.ts`.
type PortraitPlacement struct {
	Centre  *float64    `json:"centre,omitempty"`
	Floor   *float64    `json:"floor,omitempty"`
	Eyes    *float64    `json:"eyes,omitempty"`
	Scale   *float64    `json:"scale,omitempty"`
	Offset  *[2]float64 `json:"offset,omitempty"`
	Sticker *[3]int     `json:"sticker,omitempty"`
}

func (p PortraitPlacement) hasLayoutFields() bool {
	return p.Centre != nil || p.Floor != nil || p.Eyes != nil || p.Scale != nil || p.Offset != nil
}

type PatchSpec struct {
	On string  `json:"on"`
	At *[2]int `json:"at,omitempty"`
}

type PortraitsManifest struct {
	Size      *[2]float64                  `json:"size,omitempty"`
	Eyeline   *float64                     `json:"eyeline,omitempty"`
	Placement map[string]PortraitPlacement `json:"placement,omitempty"`
	Patches   map[string]PatchSpec         `json:"patches,omitempty"`
}

type PatchSource struct {
	File string `json:"file"`
	At   [2]int `json:"at"`
}

type PortraitFull struct {
	PortraitItem
	Modified  int64              `json:"modified"`
	Patch     *PatchSource       `json:"patch,omitempty"`
	Placement *PortraitPlacement `json:"placement,omitempty"`
}

type PortraitSet struct {
	Portraits map[string]PortraitFull
	Order     []string
	Default   string
	Size      *[2]float64
	Eyeline   *float64
}

func PortraitsDir(workspace string) string {
	return filepath.Join(workspace, "portraits")
}

func IsPacked(workspace string, file string) bool {
	return filepath.Dir(file) != PortraitsDir(workspace)
}

func fileMtimeMS(p string) (int64, bool) {
	fi, err := os.Stat(p)
	if err != nil {
		return 0, false
	}
	return fi.ModTime().UnixMilli(), true
}

func readPicturesDir(dir string) []PortraitFull {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []PortraitFull
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		ct, ok := sceneImgTypes[ext]
		if !ok {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ext)
		if !pictureNameRe.MatchString(name) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		mod := fi.ModTime().UnixMilli()
		out = append(out, PortraitFull{
			PortraitItem: PortraitItem{
				Name:        name,
				File:        filepath.Join(dir, e.Name()),
				ContentType: ct,
				Version:     strconv.FormatInt(mod, 36),
			},
			Modified: mod,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name+"." < out[j].Name+"." })
	return out
}

func ReadPortraitsManifest(workspace string) PortraitsManifest {
	raw, err := os.ReadFile(filepath.Join(PortraitsDir(workspace), "portraits.json"))
	if err != nil {
		return PortraitsManifest{}
	}
	var m PortraitsManifest
	if err := json.Unmarshal(raw, &m); err == nil {
		return m
	}
	// Per-field fallback (`scene/portrait-files.ts`): a single invalid layout hint must not drop `patches`.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return PortraitsManifest{}
	}
	if b, ok := obj["size"]; ok {
		_ = json.Unmarshal(b, &m.Size)
	}
	if b, ok := obj["eyeline"]; ok {
		_ = json.Unmarshal(b, &m.Eyeline)
	}
	if b, ok := obj["placement"]; ok {
		_ = json.Unmarshal(b, &m.Placement)
	}
	if b, ok := obj["patches"]; ok {
		_ = json.Unmarshal(b, &m.Patches)
	}
	return m
}

func ReadPortraitFiles(workspace string, manifest PortraitsManifest) []PortraitFull {
	dir := PortraitsDir(workspace)
	whole := readPicturesDir(dir)
	if len(manifest.Patches) == 0 {
		return whole
	}
	names := make(map[string]bool, len(whole))
	for _, p := range whole {
		names[p.Name] = true
	}
	bodies := make(map[string]PortraitFull)
	for _, p := range readPicturesDir(filepath.Join(dir, "bodies")) {
		bodies[p.Name] = p
	}
	patches := make(map[string]PortraitFull)
	for _, p := range readPicturesDir(filepath.Join(dir, "patches")) {
		patches[p.Name] = p
	}
	written, _ := fileMtimeMS(filepath.Join(dir, "portraits.json"))

	out := append([]PortraitFull(nil), whole...)
	for name, look := range manifest.Patches {
		if names[name] || !pictureNameRe.MatchString(name) {
			continue
		}
		body, ok := bodies[look.On]
		if !ok {
			continue
		}
		if look.At == nil {
			mod := body.Modified
			if written > mod {
				mod = written
			}
			out = append(out, PortraitFull{
				PortraitItem: PortraitItem{
					Name: name, File: body.File, ContentType: body.ContentType,
					Version: strconv.FormatInt(mod, 36),
				},
				Modified: mod,
			})
			continue
		}
		patch, ok := patches[name]
		if !ok {
			continue
		}
		mod := body.Modified
		if patch.Modified > mod {
			mod = patch.Modified
		}
		if written > mod {
			mod = written
		}
		out = append(out, PortraitFull{
			PortraitItem: PortraitItem{
				Name: name, File: body.File, ContentType: "image/webp",
				Version: strconv.FormatInt(mod, 36),
			},
			Modified: mod,
			Patch:    &PatchSource{File: patch.File, At: *look.At},
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name+"." < out[j].Name+"." })
	return out
}

func ReadPortraitsJSON(workspace string) (map[string]any, error) {
	file := filepath.Join(PortraitsDir(workspace), "portraits.json")
	raw, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func WritePortraitsJSON(workspace string, data map[string]any) error {
	dir := PortraitsDir(workspace)
	usedBodies := make(map[string]bool)
	usedPatches := make(map[string]bool)
	if rawPatches, ok := data["patches"]; ok && rawPatches != nil {
		b, _ := json.Marshal(rawPatches)
		var pm map[string]PatchSpec
		if err := json.Unmarshal(b, &pm); err == nil {
			if len(pm) == 0 {
				delete(data, "patches")
			} else {
				for name, spec := range pm {
					usedBodies[spec.On] = true
					if spec.At != nil {
						usedPatches[name] = true
					}
				}
			}
		}
	}
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	if err := editor.WriteWhole(filepath.Join(dir, "portraits.json"), append(b, '\n')); err != nil {
		return err
	}
	prune := func(folder string, keep map[string]bool) {
		for _, p := range readPicturesDir(filepath.Join(dir, folder)) {
			if !keep[p.Name] {
				_ = os.Remove(p.File)
			}
		}
	}
	prune("bodies", usedBodies)
	prune("patches", usedPatches)
	return nil
}

func RemovePatch(workspace, name string) (bool, error) {
	m := ReadPortraitsManifest(workspace)
	if _, ok := m.Patches[name]; !ok {
		return false, nil
	}
	raw, err := ReadPortraitsJSON(workspace)
	if err != nil {
		return false, err
	}
	if pm, ok := raw["patches"].(map[string]any); ok {
		delete(pm, name)
		raw["patches"] = pm
	}
	if err := WritePortraitsJSON(workspace, raw); err != nil {
		return false, err
	}
	return true, nil
}

func splitOutfitMood(name string, outfits map[string]bool) (outfit, mood string) {
	// Longest-prefix-first matching (`scene/portraits.ts`) so overlapping outfit names are deterministic.
	best := ""
	for o := range outfits {
		if strings.HasPrefix(name, o+"-") && (len(o) > len(best) || (len(o) == len(best) && o < best)) {
			best = o
		}
	}
	if best != "" {
		return best, name[len(best)+1:]
	}
	return "", name
}

// ReadPortraits mirrors `readPortraits` in `scene/portraits.ts`.
func ReadPortraits(workspace string) PortraitSet {
	manifest := ReadPortraitsManifest(workspace)
	pics := ReadPortraitFiles(workspace, manifest)
	set := PortraitSet{
		Portraits: make(map[string]PortraitFull, len(pics)),
		Size:      manifest.Size,
		Eyeline:   manifest.Eyeline,
	}
	if len(pics) == 0 {
		return set
	}
	outfits := make(map[string]bool)
	for o := range stickers.DeclaredOutfits(workspace) {
		outfits[o] = true
	}
	items := make([]PortraitItem, 0, len(pics))
	for _, p := range pics {
		outfit, mood := splitOutfitMood(p.Name, outfits)
		p.Outfit = outfit
		p.Mood = mood
		if pl, ok := manifest.Placement[p.Name]; ok && pl.hasLayoutFields() {
			cp := pl
			p.Placement = &cp
		} else if pl, ok := manifest.Placement[outfit]; ok && pl.hasLayoutFields() {
			// Match scene/portraits.ts:59-71: fall back to placement[""] for usual clothes too.
			cp := pl
			p.Placement = &cp
		}
		set.Portraits[p.Name] = p
		set.Order = append(set.Order, p.Name)
		items = append(items, p.PortraitItem)
	}
	if def, ok := RestingPortrait(items); ok {
		set.Default = def.Name
	}
	return set
}

func PortraitURL(agentID, name, version string) string {
	q := url.Values{}
	q.Set("id", agentID)
	q.Set("name", name)
	q.Set("v", version)
	return "/kazusa/portrait?" + q.Encode()
}

func PortraitsOnWire(agentID string, set PortraitSet) map[string]any {
	list := make([]map[string]any, 0, len(set.Order))
	for _, name := range set.Order {
		p := set.Portraits[name]
		item := map[string]any{
			"name": p.Name,
			"url":  PortraitURL(agentID, p.Name, p.Version),
			"mood": p.Mood,
		}
		if p.Outfit != "" {
			item["outfit"] = p.Outfit
		}
		if p.Placement != nil {
			// Match scene/portraits.ts:91: strip `sticker` crop box from wire placement.
			wirePl := *p.Placement
			wirePl.Sticker = nil
			item["placement"] = &wirePl
		}
		list = append(list, item)
	}
	out := map[string]any{"portraits": list}
	if set.Default != "" {
		out["default"] = set.Default
	}
	if set.Size != nil {
		out["size"] = *set.Size
	}
	if set.Eyeline != nil {
		out["eyeline"] = *set.Eyeline
	}
	return out
}

type cachedDefault struct {
	key      string
	portrait *PortraitFull
}

var (
	defCacheMu sync.Mutex
	defCache   = make(map[string]cachedDefault)
)

// DefaultPortraitURL mirrors `defaultPortraitUrl` with mtime-keyed caching.
func DefaultPortraitURL(agentID, workspace string) string {
	dir := PortraitsDir(workspace)
	listed, ok := fileMtimeMS(dir)
	if !ok {
		return ""
	}
	written, _ := fileMtimeMS(filepath.Join(dir, "portraits.json"))
	patchesM, _ := fileMtimeMS(filepath.Join(dir, "patches"))
	bodiesM, _ := fileMtimeMS(filepath.Join(dir, "bodies"))
	stickersM, _ := fileMtimeMS(filepath.Join(workspace, "stickers", "stickers.json"))
	key := strconv.FormatInt(listed, 10) + ":" + strconv.FormatInt(patchesM, 10) + ":" +
		strconv.FormatInt(bodiesM, 10) + ":" + strconv.FormatInt(written, 10) + ":" + strconv.FormatInt(stickersM, 10)

	defCacheMu.Lock()
	c, hit := defCache[dir]
	if !hit || c.key != key {
		set := ReadPortraits(workspace)
		var dp *PortraitFull
		if set.Default != "" {
			p := set.Portraits[set.Default]
			dp = &p
		}
		c = cachedDefault{key: key, portrait: dp}
		defCache[dir] = c
	}
	defCacheMu.Unlock()

	if c.portrait == nil {
		return ""
	}
	latest, ok := fileMtimeMS(c.portrait.File)
	if !ok {
		defCacheMu.Lock()
		delete(defCache, dir)
		defCacheMu.Unlock()
		return ""
	}
	if c.portrait.Patch != nil {
		pm, ok := fileMtimeMS(c.portrait.Patch.File)
		if !ok {
			defCacheMu.Lock()
			delete(defCache, dir)
			defCacheMu.Unlock()
			return ""
		}
		if pm > latest {
			latest = pm
		}
	}
	if IsPacked(workspace, c.portrait.File) && written > latest {
		latest = written
	}
	return PortraitURL(agentID, c.portrait.Name, strconv.FormatInt(latest, 36))
}

// HTTPDeps configures `/kazusa/portraits`, `/kazusa/portrait`, and `/kazusa/backdrop`.
type HTTPDeps struct {
	BackdropsDir string
	WorkspaceOf  func(agentID string) (string, bool)
}

func RegisterHTTP(mux *http.ServeMux, deps HTTPDeps) {
	mux.HandleFunc("GET /kazusa/portraits", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing required id query parameter."})
			return
		}
		ws, ok := "", false
		if deps.WorkspaceOf != nil {
			ws, ok = deps.WorkspaceOf(id)
		}
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Character not found: " + id})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, PortraitsOnWire(id, ReadPortraits(ws)))
	})
	mux.HandleFunc("GET /kazusa/portrait", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		name := r.URL.Query().Get("name")
		ws, ok := "", false
		if deps.WorkspaceOf != nil && id != "" && name != "" {
			ws, ok = deps.WorkspaceOf(id)
		}
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Portrait not found: " + id + "/" + name})
			return
		}
		p, found := ReadPortraits(ws).Portraits[name]
		if !found {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Portrait not found: " + id + "/" + name})
			return
		}
		if p.Patch != nil {
			src := draw.PictureSource{
				File:        p.File,
				ContentType: p.ContentType,
				Modified:    p.Modified,
				Patch:       &draw.PatchSource{File: p.Patch.File, At: p.Patch.At},
			}
			data, ok := draw.PictureBytes(src)
			if !ok || !httphelper.SendPictureBytes(w, data, p.ContentType) {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Portrait not found: " + id + "/" + name})
			}
			return
		}
		if !httphelper.SendPicture(w, p.File, p.ContentType) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Portrait not found: " + id + "/" + name})
		}
	})
	mux.HandleFunc("GET /kazusa/backdrop", func(w http.ResponseWriter, r *http.Request) {
		setName := r.URL.Query().Get("set")
		name := r.URL.Query().Get("name")
		set, ok := ReadBackdropSet(deps.BackdropsDir, setName)
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Backdrop not found: " + setName + "/" + name})
			return
		}
		f, found := set.Files[name]
		if !found || !httphelper.SendPicture(w, f.File, f.ContentType) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Backdrop not found: " + setName + "/" + name})
		}
	})
}
