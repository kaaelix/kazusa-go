package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/draw"
	"github.com/f1yingbanana/kazusa-go/internal/editor"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/stickers"
)

const wikiMaxPictureBytes = 20 * 1024 * 1024

type wikiRefusal struct{ msg string }

func (e wikiRefusal) Error() string { return e.msg }

func splitPictureNameGo(name string, outfits map[string]string) (prefix, rest string) {
	for word := range outfits {
		if word != "" && strings.HasPrefix(name, word+"-") {
			return word, name[len(word)+1:]
		}
	}
	return "", name
}

func takenByOutfit(word string, existing map[string]string, names []string) string {
	prefix := word + "-"
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		cur, _ := splitPictureNameGo(name, existing)
		if cur == "" {
			return name
		}
	}
	return ""
}

func readStickersFileEditor(workspace string, forSave bool) (map[string]any, error) {
	file := filepath.Join(workspace, "stickers", "stickers.json")
	obj, missing, err := editor.ReadJSONObject(file)
	if err == nil {
		if rawSt, exists := obj["stickers"]; exists && rawSt != nil {
			if _, ok := rawSt.(map[string]any); !ok {
				if forSave {
					return nil, wikiRefusal{msg: "stickers/stickers.json has an invalid 'stickers' field. Mend it first: saving now would lose what it holds."}
				}
				return map[string]any{}, nil
			}
		}
		return obj, nil
	}
	if missing || !forSave {
		return map[string]any{}, nil
	}
	return nil, wikiRefusal{msg: fmt.Sprintf("stickers/stickers.json %v. Mend it first: saving now would lose what it holds.", err)}
}

func writeStickersFileEditor(workspace string, val map[string]any) error {
	b, err := json.MarshalIndent(val, "", "  ")
	if err != nil {
		return err
	}
	return editor.WriteWhole(filepath.Join(workspace, "stickers", "stickers.json"), append(b, '\n'))
}

func dropCutEditor(workspace, name string, hidden bool) error {
	manifest, err := readStickersFileEditor(workspace, true)
	if err != nil {
		return err
	}
	stickersMap, _ := manifest["stickers"].(map[string]any)
	if stickersMap == nil {
		stickersMap = map[string]any{}
	}
	entry, _ := stickersMap[name].(map[string]any)
	if entry == nil {
		entry = map[string]any{}
	}
	_, hadCut := entry["cut"]
	if !hadCut && !hidden {
		return nil
	}
	nextEntry := make(map[string]any, len(entry)+1)
	for k, v := range entry {
		if k != "cut" {
			nextEntry[k] = v
		}
	}
	if hidden {
		nextEntry["hidden"] = true
	}
	stickersMap[name] = nextEntry
	manifest["stickers"] = stickersMap
	return writeStickersFileEditor(workspace, manifest)
}

func hideStickerEditor(workspace, name string) (int, error) {
	set := stickers.ReadStickers(workspace)
	if _, ok := set.Stickers[name]; !ok {
		return 0, nil
	}
	if err := dropCutEditor(workspace, name, true); err != nil {
		return 0, err
	}
	return 1, nil
}

func validStickerSquare(sq [3]int) bool {
	return sq[0] >= 0 && sq[1] >= 0 && sq[2] > 0
}

// registerEditorRoutes mirrors all 6 routes in kazusa-ref `editor/register.ts`.
func (s *Server) registerEditorRoutes(mux *http.ServeMux, backdropsDir string, workspaceOf func(id string) (string, bool)) {
	times, _ := scene.ValidateSceneTimes(nil)
	timeNames := make([]string, len(times))
	for i, t := range times {
		timeNames[i] = t.Name
	}

	writeEditorErr := func(w http.ResponseWriter, err error) {
		var conflict *editor.EditConflictError
		if errors.As(err, &conflict) {
			httphelper.SendJSON(w, http.StatusConflict, map[string]any{
				"error":   conflict.Error(),
				"current": conflict.Current,
			})
			return
		}
		var ref wikiRefusal
		if errors.As(err, &ref) {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": ref.msg})
			return
		}
		httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
	}

	needWS := func(id string) (string, error) {
		if id == "" {
			return "", wikiRefusal{msg: "Say which character."}
		}
		ws, ok := workspaceOf(id)
		if !ok {
			return "", wikiRefusal{msg: id + " isn't a character in this world."}
		}
		return ws, nil
	}

	placeOf := func(kind, owner, setName, name string) (dir, stem string, err error) {
		switch kind {
		case "avatar":
			ws, err := needWS(owner)
			return ws, "avatar", err
		case "portrait":
			if name == "" || !core.IsPictureName(name) {
				return "", "", wikiRefusal{msg: "Say which look."}
			}
			ws, err := needWS(owner)
			return filepath.Join(ws, "portraits"), name, err
		case "sticker":
			if name == "" || !core.IsPictureName(name) {
				return "", "", wikiRefusal{msg: "Say which sticker."}
			}
			ws, err := needWS(owner)
			return filepath.Join(ws, "stickers"), name, err
		case "backdrop":
			if setName == "" || !core.IsPictureName(setName) {
				return "", "", wikiRefusal{msg: "Say which backdrop set."}
			}
			if name == "" || !core.IsPictureName(name) {
				return "", "", wikiRefusal{msg: "Say which time of day."}
			}
			return filepath.Join(backdropsDir, setName), name, nil
		default:
			return "", "", wikiRefusal{msg: "That isn't a kind of picture."}
		}
	}

	checkOutfit := func(name, mood string, outfits map[string]string) error {
		prefix, rest := splitPictureNameGo(name, outfits)
		if rest != mood {
			if prefix != "" {
				return wikiRefusal{msg: fmt.Sprintf("Names that start with %s belong to that outfit.", prefix)}
			}
			return wikiRefusal{msg: "That outfit isn't there any more."}
		}
		return nil
	}

	changePortrait := func(workspace, portrait string, change func() (any, error)) (any, error) {
		if _, err := readStickersFileEditor(workspace, true); err != nil {
			return nil, err
		}
		if scene.ReadPortraitsManifest(workspace).Patches[portrait].On != "" {
			if _, err := scene.ReadPortraitsJSON(workspace); err != nil {
				return nil, wikiRefusal{msg: "Kazusa can't read all of portraits/portraits.json. Mend it first."}
			}
		}
		drawn := make(map[string][]byte)
		for {
			cuts := stickers.CutStickers(workspace)
			var relevant []stickers.CutSticker
			for _, c := range cuts {
				if c.Portrait == portrait {
					relevant = append(relevant, c)
				}
			}
			waiting := false
			for _, c := range relevant {
				key := fmt.Sprintf("%s:%d:%v", c.Name, c.Modified, c.Cut)
				if _, ok := drawn[key]; ok {
					continue
				}
				waiting = true
				cut := c.Cut
				b, _ := draw.PictureBytes(draw.PictureSource{
					File:        c.File,
					ContentType: c.ContentType,
					Modified:    c.Modified,
					Patch:       c.Patch,
					Cut:         &cut,
				})
				drawn[key] = b
			}
			if waiting {
				continue
			}
			stickersDir := filepath.Join(workspace, "stickers")
			for _, c := range relevant {
				key := fmt.Sprintf("%s:%d:%v", c.Name, c.Modified, c.Cut)
				b := drawn[key]
				if len(b) == 0 {
					continue
				}
				if _, err := editor.PutPicture(stickersDir, c.Name, b, "webp"); err != nil {
					return nil, err
				}
				if err := dropCutEditor(workspace, c.Name, false); err != nil {
					return nil, err
				}
			}
			return change()
		}
	}

	// 1. GET /kazusa/wiki/character?id=
	mux.HandleFunc("GET /kazusa/wiki/character", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if s.refuseSystemAgent(w, r, id) {
			return
		}
		ws, err := needWS(id)
		if err != nil {
			writeEditorErr(w, err)
			return
		}
		name := id
		if s.wikiDir != "" {
			if card, ok := characters.ReadCharacterCard(s.wikiDir, id); ok && card.Page.Name != "" {
				name = card.Page.Name
			}
		}
		outfits := stickers.DeclaredOutfits(ws)
		manifest, _ := readStickersFileEditor(ws, false)
		looksMap, _ := manifest["stickers"].(map[string]any)

		pSet := scene.ReadPortraits(ws)
		portraits := make([]map[string]any, 0, len(pSet.Order))
		for _, pn := range pSet.Order {
			p := pSet.Portraits[pn]
			item := map[string]any{
				"name": p.Name,
				"url":  scene.PortraitURL(id, p.Name, p.Version),
				"mood": p.Mood,
			}
			if p.Outfit != "" {
				item["outfit"] = p.Outfit
			}
			portraits = append(portraits, item)
		}

		cutByName := make(map[string]stickers.CutSticker)
		for _, c := range stickers.CutStickers(ws) {
			cutByName[c.Name] = c
		}
		sSet := stickers.ReadStickers(ws)
		stickerList := make([]map[string]any, 0, len(sSet.Order))
		for _, sn := range sSet.Order {
			st := sSet.Stickers[sn]
			prefix, rest := splitPictureNameGo(st.Name, outfits)
			item := map[string]any{
				"name": st.Name,
				"url":  stickers.StickerURL(id, st),
				"mood": rest,
			}
			if prefix != "" {
				item["outfit"] = prefix
			}
			if entry, ok := looksMap[st.Name].(map[string]any); ok {
				if lk, ok := entry["look"].(string); ok && lk != "" {
					item["look"] = lk
				}
			}
			if st.Cut != nil {
				if cs, ok := cutByName[st.Name]; ok {
					item["cut"] = map[string]any{
						"portrait": cs.Portrait,
						"square":   []int{cs.Cut[0], cs.Cut[1], cs.Cut[2]},
						"outfit":   cs.Shared,
					}
				}
			}
			stickerList = append(stickerList, item)
		}

		resp := map[string]any{
			"id":        id,
			"name":      name,
			"memory":    editor.ReadText(filepath.Join(ws, "MEMORY.md")),
			"outfits":   outfits,
			"portraits": portraits,
			"stickers":  stickerList,
			"times":     timeNames,
		}
		if _, _, ok := scene.FindAsset(s.workspacesDir, id, "", "avatar"); ok {
			resp["avatarUrl"] = "/kazusa/avatar?id=" + id
		}
		httphelper.SendJSON(w, http.StatusOK, resp)
	})

	// 2. POST /kazusa/wiki/memory/save
	mux.HandleFunc("POST /kazusa/wiki/memory/save", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ID   string  `json:"id"`
			Text string  `json:"text"`
			Base *string `json:"base"`
		}
		if err := httphelper.ReadJSONBody(r, &payload, httphelper.TextBodyBytes); err != nil {
			writeEditorErr(w, wikiRefusal{msg: "That isn't something the Wiki can save."})
			return
		}
		ws, err := needWS(payload.ID)
		if err != nil {
			writeEditorErr(w, err)
			return
		}
		saved, err := editor.WriteTextOver(filepath.Join(ws, "MEMORY.md"), payload.Text, payload.Base)
		if err != nil {
			writeEditorErr(w, err)
			return
		}
		httphelper.SendJSON(w, http.StatusOK, saved)
	})

	// 3. POST /kazusa/wiki/picture
	mux.HandleFunc("POST /kazusa/wiki/picture", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		kind := q.Get("kind")
		owner := q.Get("owner")
		setName := q.Get("set")
		name := q.Get("name")
		mood := q.Get("mood")
		dir, stem, err := placeOf(kind, owner, setName, name)
		if err != nil {
			writeEditorErr(w, err)
			return
		}
		if mood != "" && name != "" {
			ws, err := needWS(owner)
			if err != nil {
				writeEditorErr(w, err)
				return
			}
			if err := checkOutfit(name, mood, stickers.DeclaredOutfits(ws)); err != nil {
				writeEditorErr(w, err)
				return
			}
		}
		data, err := httphelper.ReadBytes(r.Body, wikiMaxPictureBytes)
		if err != nil {
			writeEditorErr(w, wikiRefusal{msg: "That picture is larger than 20 MB."})
			return
		}
		_, ext, ok := editor.PictureType(data, r.Header.Get("Content-Type"))
		if !ok {
			writeEditorErr(w, wikiRefusal{msg: "That isn't a picture the Wiki takes: use WebP, PNG, JPEG, GIF or AVIF."})
			return
		}
		var file string
		switch kind {
		case "portrait":
			ws, _ := needWS(owner)
			res, err := changePortrait(ws, stem, func() (any, error) {
				written, err := editor.PutPicture(dir, stem, data, ext)
				if err != nil {
					return nil, err
				}
				_, _ = scene.RemovePatch(ws, stem)
				return written, nil
			})
			if err != nil {
				writeEditorErr(w, err)
				return
			}
			file, _ = res.(string)
		case "sticker":
			ws, _ := needWS(owner)
			if _, err := readStickersFileEditor(ws, true); err != nil {
				writeEditorErr(w, err)
				return
			}
			file, err = editor.PutPicture(dir, stem, data, ext)
			if err != nil {
				writeEditorErr(w, err)
				return
			}
			if err := dropCutEditor(ws, stem, false); err != nil {
				writeEditorErr(w, err)
				return
			}
		default:
			file, err = editor.PutPicture(dir, stem, data, ext)
			if err != nil {
				writeEditorErr(w, err)
				return
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"file": file})
	})

	// 4. POST /kazusa/wiki/picture/remove
	mux.HandleFunc("POST /kazusa/wiki/picture/remove", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Kind  string `json:"kind"`
			Owner string `json:"owner"`
			Set   string `json:"set"`
			Name  string `json:"name"`
		}
		if err := httphelper.ReadJSONBody(r, &payload, 64_000); err != nil {
			writeEditorErr(w, wikiRefusal{msg: "That isn't something the Wiki can save."})
			return
		}
		name := payload.Name
		if payload.Kind == "avatar" {
			name = ""
		}
		dir, stem, err := placeOf(payload.Kind, payload.Owner, payload.Set, name)
		if err != nil {
			writeEditorErr(w, err)
			return
		}
		removed := 0
		switch payload.Kind {
		case "portrait":
			ws, _ := needWS(payload.Owner)
			res, err := changePortrait(ws, stem, func() (any, error) {
				had, _ := scene.RemovePatch(ws, stem)
				n := editor.RemovePicture(dir, stem)
				if had {
					n++
				}
				return n, nil
			})
			if err != nil {
				writeEditorErr(w, err)
				return
			}
			removed, _ = res.(int)
		case "sticker":
			ws, _ := needWS(payload.Owner)
			if _, err := readStickersFileEditor(ws, true); err != nil {
				writeEditorErr(w, err)
				return
			}
			n := editor.RemovePicture(dir, stem)
			h, err := hideStickerEditor(ws, stem)
			if err != nil {
				writeEditorErr(w, err)
				return
			}
			removed = n + h
		default:
			removed = editor.RemovePicture(dir, stem)
		}
		if removed == 0 {
			writeEditorErr(w, wikiRefusal{msg: "There is no such picture."})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"removed": removed})
	})

	// 5. POST /kazusa/wiki/stickers/save
	mux.HandleFunc("POST /kazusa/wiki/stickers/save", func(w http.ResponseWriter, r *http.Request) {
		type cutReq struct {
			Portrait string `json:"portrait"`
			Square   [3]int `json:"square"`
			Outfit   bool   `json:"outfit,omitempty"`
			Mood     string `json:"mood,omitempty"`
		}
		var payload struct {
			ID      string             `json:"id"`
			Outfits map[string]*string `json:"outfits"`
			Looks   map[string]*string `json:"looks"`
			Cuts    map[string]cutReq  `json:"cuts"`
		}
		if err := httphelper.ReadJSONBody(r, &payload, 256_000); err != nil {
			writeEditorErr(w, wikiRefusal{msg: "That isn't something the Wiki can save."})
			return
		}
		ws, err := needWS(payload.ID)
		if err != nil {
			writeEditorErr(w, err)
			return
		}
		looksMap := func() map[string]scene.PortraitFull {
			m := scene.ReadPortraitsManifest(ws)
			list := scene.ReadPortraitFiles(ws, m)
			out := make(map[string]scene.PortraitFull, len(list))
			for _, l := range list {
				out[l.Name] = l
			}
			return out
		}
		drawnFrom := make(map[string]string, len(payload.Cuts))
		firstLooks := looksMap()
		for name, req := range payload.Cuts {
			look, ok := firstLooks[req.Portrait]
			if !ok {
				writeEditorErr(w, wikiRefusal{msg: fmt.Sprintf("The %s look isn't there any more.", req.Portrait)})
				return
			}
			jb, _ := json.Marshal(look)
			drawnFrom[name] = string(jb)
			sq := req.Square
			var patch *draw.PatchSource
			if look.Patch != nil {
				patch = &draw.PatchSource{File: look.Patch.File, At: look.Patch.At}
			}
			if !validStickerSquare(sq) {
				writeEditorErr(w, wikiRefusal{msg: fmt.Sprintf("The %s look is too large to cut a sticker from.", req.Portrait)})
				return
			}
			if _, ok := draw.PictureBytes(draw.PictureSource{
				File: look.File, ContentType: look.ContentType, Modified: look.Modified, Patch: patch, Cut: &sq,
			}); !ok {
				writeEditorErr(w, wikiRefusal{msg: fmt.Sprintf("The %s look is too large to cut a sticker from.", req.Portrait)})
				return
			}
		}

		manifest, err := readStickersFileEditor(ws, true)
		if err != nil {
			writeEditorErr(w, err)
			return
		}
		outfits := make(map[string]string)
		if curO, ok := manifest["outfits"].(map[string]any); ok {
			for k, v := range curO {
				if sv, ok := v.(string); ok {
					outfits[k] = sv
				}
			}
		}
		var allNames []string
		for _, l := range firstLooks {
			allNames = append(allNames, l.Name)
		}
		for _, sn := range stickers.ReadStickers(ws).Order {
			allNames = append(allNames, sn)
		}
		for word, worn := range payload.Outfits {
			if worn == nil {
				delete(outfits, word)
				continue
			}
			if _, exists := outfits[word]; !exists {
				if moved := takenByOutfit(word, outfits, allNames); moved != "" {
					writeEditorErr(w, wikiRefusal{msg: fmt.Sprintf("The %s picture would move into the %s outfit. Use another name.", moved, word)})
					return
				}
			}
			outfits[word] = *worn
		}

		stickersMap := make(map[string]any)
		if curS, ok := manifest["stickers"].(map[string]any); ok {
			for k, v := range curS {
				stickersMap[k] = v
			}
		}
		for name, look := range payload.Looks {
			entry, _ := stickersMap[name].(map[string]any)
			next := make(map[string]any, len(entry))
			for k, v := range entry {
				if k != "look" {
					next[k] = v
				}
			}
			if look == nil || *look == "" {
				if len(next) > 0 {
					stickersMap[name] = next
				} else {
					delete(stickersMap, name)
				}
			} else {
				next["look"] = *look
				stickersMap[name] = next
			}
		}

		if len(payload.Cuts) > 0 {
			secondLooks := looksMap()
			pJSON, err := scene.ReadPortraitsJSON(ws)
			if err != nil {
				writeEditorErr(w, wikiRefusal{msg: "Kazusa can't read all of portraits/portraits.json. Mend it first."})
				return
			}
			placement := make(map[string]map[string]any)
			if curP, ok := pJSON["placement"].(map[string]any); ok {
				for k, v := range curP {
					if vm, ok := v.(map[string]any); ok {
						cp := make(map[string]any, len(vm))
						for pk, pv := range vm {
							cp[pk] = pv
						}
						placement[k] = cp
					}
				}
			}
			wrotePlacement := false
			for name, req := range payload.Cuts {
				look, ok := secondLooks[req.Portrait]
				if !ok {
					writeEditorErr(w, wikiRefusal{msg: fmt.Sprintf("The %s look isn't there any more.", req.Portrait)})
					return
				}
				jb, _ := json.Marshal(look)
				if string(jb) != drawnFrom[name] {
					writeEditorErr(w, wikiRefusal{msg: fmt.Sprintf("The %s look was changed just now. Try again.", req.Portrait)})
					return
				}
				if req.Mood != "" {
					if err := checkOutfit(name, req.Mood, outfits); err != nil {
						writeEditorErr(w, err)
						return
					}
				}
				entry, _ := stickersMap[name].(map[string]any)
				next := make(map[string]any, len(entry)+1)
				for k, v := range entry {
					if k != "cut" && k != "hidden" {
						next[k] = v
					}
				}
				if req.Outfit {
					prefix, _ := splitPictureNameGo(name, outfits)
					pl := placement[prefix]
					if pl == nil {
						pl = map[string]any{}
					}
					pl["sticker"] = []int{req.Square[0], req.Square[1], req.Square[2]}
					placement[prefix] = pl
					wrotePlacement = true
				}
				if !req.Outfit || req.Portrait != name || !scene.IsPacked(ws, look.File) {
					next["cut"] = map[string]any{
						"portrait": req.Portrait,
						"square":   []int{req.Square[0], req.Square[1], req.Square[2]},
					}
					stickersMap[name] = next
				} else if len(next) > 0 {
					stickersMap[name] = next
				} else {
					delete(stickersMap, name)
				}
			}
			if wrotePlacement {
				pJSON["placement"] = placement
				if err := scene.WritePortraitsJSON(ws, pJSON); err != nil {
					writeEditorErr(w, err)
					return
				}
			}
		}

		if len(outfits) > 0 {
			manifest["outfits"] = outfits
		} else {
			delete(manifest, "outfits")
		}
		if len(stickersMap) > 0 {
			manifest["stickers"] = stickersMap
		} else {
			delete(manifest, "stickers")
		}
		if err := writeStickersFileEditor(ws, manifest); err != nil {
			writeEditorErr(w, err)
			return
		}
		for name := range payload.Cuts {
			editor.RemovePicture(filepath.Join(ws, "stickers"), name)
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// 6. GET /kazusa/wiki/backdrops
	mux.HandleFunc("GET /kazusa/wiki/backdrops", func(w http.ResponseWriter, _ *http.Request) {
		lib := scene.ReadBackdrops(backdropsDir)
		placesByBD := make(map[string][]map[string]string)
		if s.wikiDir != "" {
			bdSet := make(map[string]bool, len(lib.Order))
			for _, name := range lib.Order {
				bdSet[name] = true
			}
			if wf, err := location.LoadWorld(s.wikiDir, bdSet); err == nil && wf != nil && wf.Map != nil {
				for id, p := range wf.Map.Places {
					if p.Backdrop != "" {
						placesByBD[p.Backdrop] = append(placesByBD[p.Backdrop], map[string]string{
							"id": id, "name": p.Name,
						})
					}
				}
				for k := range placesByBD {
					sort.Slice(placesByBD[k], func(i, j int) bool {
						return placesByBD[k][i]["id"] < placesByBD[k][j]["id"]
					})
				}
			}
		}
		sets := make([]map[string]any, 0, len(lib.Order))
		for _, name := range lib.Order {
			set := lib.Sets[name]
			files := make([]map[string]any, 0, len(set.Order))
			for _, fn := range set.Order {
				f := set.Files[fn]
				item := map[string]any{
					"name": f.Name,
					"url":  scene.BackdropURL(name, f),
					"time": f.Time,
				}
				if f.State != "" {
					item["state"] = f.State
				}
				files = append(files, item)
			}
			pl := placesByBD[name]
			if pl == nil {
				pl = []map[string]string{}
			}
			sets = append(sets, map[string]any{
				"name":   name,
				"files":  files,
				"states": set.States,
				"places": pl,
			})
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"sets":  sets,
			"times": timeNames,
		})
	})
}

var _ = strconv.Itoa
