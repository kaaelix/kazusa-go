package sentpictures

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

var allowedExts = map[string]bool{
	"webp": true,
	"png":  true,
	"jpg":  true,
	"gif":  true,
	"avif": true,
}

type Ref struct {
	ID  string `json:"id"`
	Ext string `json:"ext"`
}

// Save stores image bytes content-addressed under `<dataDir>/sent-pictures/<sha256>.<ext>`.
func Save(dataDir, ext string, data []byte) (Ref, error) {
	if !allowedExts[ext] {
		return Ref{}, fmt.Errorf("unsupported picture extension %q", ext)
	}
	sum := sha256.Sum256(data)
	id := hex.EncodeToString(sum[:])
	dir := filepath.Join(dataDir, "sent-pictures")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Ref{}, err
	}
	target := filepath.Join(dir, id+"."+ext)
	if _, err := os.Stat(target); err != nil {
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return Ref{}, err
		}
	}
	return Ref{ID: id, Ext: ext}, nil
}
