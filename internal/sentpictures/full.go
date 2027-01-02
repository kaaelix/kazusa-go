package sentpictures

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/editor"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/models"
)

// SentPicturesRelPath mirrors `SENT_PICTURES` in kazusa-ref `sent-pictures/place.ts`.
const SentPicturesRelPath = ".state/kazusa/sent-pictures"

const (
	SentPictureMaxBytes = 10 * 1024 * 1024
	MaxDescriptionChars = 1_200
	KeptDescriptions    = 200
	ModelOff            = "off"
)

var contentTypes = map[string]string{
	"webp": "image/webp",
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"gif":  "image/gif",
	"avif": "image/avif",
}

var (
	reSentPicName = regexp.MustCompile(`^([a-f0-9]{64})\.(webp|png|jpg|gif|avif)$`)
	reListPrefix  = regexp.MustCompile(`(?m)^\s*(?:[-*+]|\d+[.)])\s+`)
	reHeadingPref = regexp.MustCompile(`(?m)^#+\s*`)
)

// Ref identifies a stored sent picture by its SHA-256 hex digest and file extension.
type Ref struct {
	ID  string
	Ext string
}

// SentPicturesDir mirrors `sentPicturesDir` in `sent-pictures/place.ts`.
func SentPicturesDir(stateDir string) string {
	return filepath.Join(stateDir, "kazusa", "sent-pictures")
}

func SentPictureType(ref Ref) string { return contentTypes[ref.Ext] }
func SentPictureName(ref Ref) string { return ref.ID + "." + ref.Ext }
func SentPictureFile(ref Ref, dir string) string {
	return filepath.Join(dir, SentPictureName(ref))
}

func ParseSentPictureName(name string) (Ref, bool) {
	m := reSentPicName.FindStringSubmatch(name)
	if len(m) != 3 {
		return Ref{}, false
	}
	return Ref{ID: m[1], Ext: m[2]}, true
}

func SentPictureURL(ref Ref) string {
	q := url.Values{}
	q.Set("id", SentPictureName(ref))
	return "/kazusa/sent-picture?" + q.Encode()
}

// KeepSentPicture mirrors `keepSentPicture` in `sent-pictures/store.ts`, validating magic bytes.
func KeepSentPicture(data []byte, claimed, dir string) (Ref, bool, error) {
	_, ext, ok := editor.PictureType(data, claimed)
	if !ok {
		return Ref{}, false, nil
	}
	sum := sha256.Sum256(data)
	ref := Ref{ID: hex.EncodeToString(sum[:]), Ext: ext}
	file := SentPictureFile(ref, dir)
	if _, err := os.Stat(file); err != nil {
		if err := editor.WriteWhole(file, data); err != nil {
			return Ref{}, false, err
		}
	}
	return ref, true, nil
}

// PlainDescription mirrors `plainDescription` in `sent-pictures/register.ts`.
func PlainDescription(text string) string {
	s := reListPrefix.ReplaceAllString(text, "")
	s = reHeadingPref.ReplaceAllString(s, "")
	s = strings.NewReplacer("**", "", "__", "", "`", "").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > MaxDescriptionChars {
		return strings.TrimSpace(string(runes[:MaxDescriptionChars-1])) + "…"
	}
	return s
}

// FormatDescribePrompt formats the picture-description prompt with optional caption.
func FormatDescribePrompt(prompt, captionLine, caption string) string {
	words := strings.TrimSpace(caption)
	if words == "" {
		return prompt
	}
	if captionLine == "" {
		captionLine = "Caption: " + words
	} else {
		captionLine = strings.ReplaceAll(captionLine, "{caption}", words)
	}
	return prompt + "\n\n" + captionLine
}

// PictureModelFor mirrors `pictureModelFor` in `sent-pictures/register.ts`.
func PictureModelFor(
	options []models.PictureModel,
	picked string,
	worldModel string,
	wanted []string,
	providers []string,
) (current *models.PictureModel, configured *models.PictureModel) {
	var usable []models.PictureModel
	var cands []models.Candidate
	byRef := make(map[string]models.PictureModel)
	for _, o := range options {
		if !o.Available {
			continue
		}
		usable = append(usable, o)
		byRef[o.Ref] = o
		cands = append(cands, models.Candidate{Ref: o.Ref, Provider: o.Provider})
	}
	if c, ok := models.Preferred(cands, wanted, providers); ok {
		pm := byRef[c.Ref]
		configured = &pm
	} else {
		for _, o := range usable {
			if o.Ref == worldModel {
				pm := o
				configured = &pm
				break
			}
		}
	}
	if picked == ModelOff {
		return nil, configured
	}
	for _, o := range usable {
		if o.Ref == picked {
			pm := o
			return &pm, configured
		}
	}
	return configured, configured
}

// DescriptionCache caches picture descriptions keyed by `<name>\0<caption>` up to KeptDescriptions.
type DescriptionCache struct {
	mu    sync.Mutex
	order []string
	data  map[string]string
}

func NewDescriptionCache() *DescriptionCache {
	return &DescriptionCache{data: make(map[string]string)}
}

func (c *DescriptionCache) key(ref Ref, caption string) string {
	return SentPictureName(ref) + "\x00" + strings.TrimSpace(caption)
}

func (c *DescriptionCache) Get(ref Ref, caption string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[c.key(ref, caption)]
	return v, ok
}

func (c *DescriptionCache) Set(ref Ref, caption, desc string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.key(ref, caption)
	if _, ok := c.data[k]; !ok {
		c.order = append(c.order, k)
	}
	c.data[k] = desc
	for len(c.order) > KeptDescriptions {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.data, oldest)
	}
}

// HTTPDeps configures `/kazusa/sent-picture*` and `/kazusa/models/picture*` routes.
type HTTPDeps struct {
	Dir        string
	Options    func(fresh bool) []models.PictureModel
	GetPicked  func() string
	SetPicked  func(ref string) error
	WorldModel func() string
	Wanted     []string
	Providers  []string
	Describer  *Describer
}

// RegisterHTTP wires sent-picture upload/serve and picture model selection routes.
func RegisterHTTP(mux *http.ServeMux, deps HTTPDeps) {
	response := func(fresh bool) map[string]any {
		var opts []models.PictureModel
		if deps.Options != nil {
			opts = deps.Options(fresh)
		}
		picked, worldModel := "", ""
		if deps.GetPicked != nil {
			picked = deps.GetPicked()
		}
		if deps.WorldModel != nil {
			worldModel = deps.WorldModel()
		}
		cur, conf := PictureModelFor(opts, picked, worldModel, deps.Wanted, deps.Providers)
		outOpts := make([]map[string]any, 0, len(opts))
		for _, o := range opts {
			name := o.Name
			if o.Alias != "" {
				name = o.Alias
			}
			outOpts = append(outOpts, map[string]any{
				"ref":       o.Ref,
				"provider":  o.Provider,
				"name":      name,
				"available": o.Available,
			})
		}
		resp := map[string]any{"options": outOpts}
		if cur != nil {
			resp["current"] = cur.Ref
		}
		if conf != nil {
			resp["configured"] = conf.Ref
		}
		return resp
	}

	mux.HandleFunc("POST /kazusa/sent-picture/upload", func(w http.ResponseWriter, r *http.Request) {
		bytes, err := httphelper.ReadBytes(r.Body, SentPictureMaxBytes)
		if err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "That picture is larger than 10 MB."})
			return
		}
		ref, ok, err := KeepSentPicture(bytes, r.Header.Get("Content-Type"), deps.Dir)
		if err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if !ok {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "That isn't a picture that can be sent: use WebP, PNG, JPEG, GIF or AVIF."})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"id": SentPictureName(ref)})
	})

	mux.HandleFunc("GET /kazusa/sent-picture", func(w http.ResponseWriter, r *http.Request) {
		ref, ok := ParseSentPictureName(r.URL.Query().Get("id"))
		if !ok || !httphelper.SendPicturePrivate(w, SentPictureFile(ref, deps.Dir), SentPictureType(ref)) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "No such picture."})
		}
	})

	if deps.Describer != nil {
		mux.HandleFunc("POST /kazusa/sent-picture/describe", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				ID      string `json:"id"`
				Caption string `json:"caption"`
			}
			if err := httphelper.ReadJSONBody(r, &body, 64_000); err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
				return
			}
			ref, ok := ParseSentPictureName(body.ID)
			if !ok {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "No such picture."})
				return
			}
			if _, err := os.Stat(SentPictureFile(ref, deps.Dir)); os.IsNotExist(err) {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "No such picture."})
				return
			}
			desc, err := deps.Describer.Describe(r.Context(), ref, body.Caption)
			if err != nil {
				httphelper.SendJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
			httphelper.SendJSON(w, http.StatusOK, map[string]any{"id": body.ID, "description": desc})
		})
	}

	mux.HandleFunc("GET /kazusa/models/picture", func(w http.ResponseWriter, _ *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, response(true))
	})

	mux.HandleFunc("POST /kazusa/models/picture/select", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Ref *string `json:"ref"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 64_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		ref := ""
		if body.Ref != nil {
			ref = *body.Ref
		}
		if ref != "" && ref != ModelOff {
			var found *models.PictureModel
			if deps.Options != nil {
				for _, o := range deps.Options(true) {
					if o.Ref == ref {
						cp := o
						found = &cp
						break
					}
				}
			}
			if found == nil {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": ref + " can't look at pictures."})
				return
			}
			if !found.Available {
				name := found.Name
				if found.Alias != "" {
					name = found.Alias
				}
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": name + " through " + found.Provider + " needs its key first."})
				return
			}
		}
		if deps.SetPicked != nil {
			if err := deps.SetPicked(ref); err != nil {
				httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
		}
		httphelper.SendJSON(w, http.StatusOK, response(false))
	})
}
