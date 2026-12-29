package scene

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

var allowedRaster = map[string]string{
	".webp": "image/webp",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".avif": "image/avif",
}

// TimeOfDay maps simulated UTC hour to Kazusa's scene lighting phase.
func TimeOfDay(simTimeMS int64) string {
	hr := time.UnixMilli(simTimeMS).UTC().Hour()
	switch {
	case hr >= 5 && hr < 11:
		return "morning"
	case hr >= 11 && hr < 17:
		return "day"
	case hr >= 17 && hr < 21:
		return "evening"
	default:
		return "night"
	}
}

// FindAsset safely locates a character avatar, sticker, or portrait file inside workspaceDir.
// Only raster extensions are allowed so no SVG script can execute on origin.
func FindAsset(workspacesDir, agentID, subdir, name string) (fullPath, contentType string, ok bool) {
	if strings.Contains(agentID, "..") || strings.Contains(name, "..") || strings.ContainsAny(agentID+name, "/\\") {
		return "", "", false
	}
	base := filepath.Join(workspacesDir, agentID)
	if subdir != "" {
		base = filepath.Join(base, subdir)
	}
	for ext, ct := range allowedRaster {
		p := filepath.Join(base, name+ext)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, ct, true
		}
	}
	return "", "", false
}

// ListAssets returns available asset names (without extensions) inside a character's subdir (e.g. "stickers", "portraits").
func ListAssets(workspacesDir, agentID, subdir string) []string {
	if strings.Contains(agentID, "..") || strings.ContainsAny(agentID, "/\\") {
		return nil
	}
	dir := filepath.Join(workspacesDir, agentID, subdir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if _, ok := allowedRaster[ext]; ok {
			names = append(names, strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())))
		}
	}
	return names
}
