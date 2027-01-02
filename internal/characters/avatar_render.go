package characters

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
)

// AvatarType pairs a raster file extension with its MIME Content-Type.
// Raster formats only: an SVG opened directly could run script on our origin.
type AvatarType struct {
	Ext         string
	ContentType string
}

// AvatarTypes mirrors `AVATAR_TYPES` in kazusa-ref `characters/avatar.ts`.
var AvatarTypes = []AvatarType{
	{Ext: "webp", ContentType: "image/webp"},
	{Ext: "png", ContentType: "image/png"},
	{Ext: "jpg", ContentType: "image/jpeg"},
	{Ext: "jpeg", ContentType: "image/jpeg"},
	{Ext: "gif", ContentType: "image/gif"},
	{Ext: "avif", ContentType: "image/avif"},
}

// AvatarFile describes a resolved workspace avatar image file.
type AvatarFile struct {
	File        string
	ContentType string
	Size        int64
	MtimeMS     int64
}

// FindAvatarFile returns the first `avatar.<ext>` in an agent's workspace, if any.
func FindAvatarFile(workspaceDir string) (AvatarFile, bool) {
	if workspaceDir == "" {
		return AvatarFile{}, false
	}
	for _, t := range AvatarTypes {
		file := filepath.Join(workspaceDir, "avatar."+t.Ext)
		info, err := os.Stat(file)
		if err == nil && info.Mode().IsRegular() {
			return AvatarFile{
				File:        file,
				ContentType: t.ContentType,
				Size:        info.Size(),
				MtimeMS:     info.ModTime().UnixMilli(),
			}, true
		}
	}
	return AvatarFile{}, false
}

// LocalAvatarURL mirrors `localAvatarUrl` in kazusa-ref `characters/avatar.ts`.
// The version tracks the file's mtime in base36 so replacing the image yields a
// new URL and the old one can be cached forever.
func LocalAvatarURL(agentID, workspaceDir string) (string, bool) {
	avatar, ok := FindAvatarFile(workspaceDir)
	if !ok {
		return "", false
	}
	q := url.Values{}
	q.Set("id", agentID)
	q.Set("v", strconv.FormatInt(avatar.MtimeMS, 36))
	return "/kazusa/avatar?" + q.Encode(), true
}

// AvatarDeps supplies roster & workspace resolution for `GET /kazusa/avatar`.
type AvatarDeps struct {
	AgentIDs     func() []string
	WorkspaceDir func(agentID string) string
}

// RegisterAvatarHTTP mounts `GET /kazusa/avatar` matching `characters/avatar.ts`.
func RegisterAvatarHTTP(mux *http.ServeMux, deps AvatarDeps) {
	mux.HandleFunc("GET /kazusa/avatar", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		// Only roster ids reach the filesystem, so the id cannot escape a workspace.
		if id == "" || !containsString(deps.AgentIDs(), id) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("Avatar not found: %s", id),
			})
			return
		}
		avatar, ok := FindAvatarFile(deps.WorkspaceDir(id))
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("Avatar not found: %s", id),
			})
			return
		}
		f, err := os.Open(avatar.File)
		if err != nil {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("Avatar not found: %s", id),
			})
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", avatar.ContentType)
		w.Header().Set("Content-Length", strconv.FormatInt(avatar.Size, 10))
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, f)
	})
}

var wikilinkRe = regexp.MustCompile(`\[\[([^\]|]+)(?:\|([^\]]*))?\]\]`)

// RenderAuthoredPage mirrors `renderAuthoredPage` in kazusa-ref `characters/render.ts`.
// Preserves every authored byte except wikilink syntax. Prefers the actual page
// name, including for aliased links; an unresolved link keeps its authored label.
func RenderAuthoredPage(text string, nameOf func(id string) (string, bool)) string {
	return wikilinkRe.ReplaceAllStringFunc(text, func(match string) string {
		sub := wikilinkRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		target := strings.TrimSpace(sub[1])
		id := target
		anchor := ""
		if sep := strings.IndexByte(target, '#'); sep != -1 {
			id = target[:sep]
			anchor = target[sep+1:]
		}
		if nameOf != nil {
			if name, ok := nameOf(id); ok && name != "" {
				if anchor != "" {
					return name + " (" + anchor + ")"
				}
				return name
			}
		}
		if len(sub) >= 3 {
			if label := strings.TrimSpace(sub[2]); label != "" {
				return label
			}
		}
		return target
	})
}

func containsString(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
