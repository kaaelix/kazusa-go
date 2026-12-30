package editor

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/google/uuid"
)

type EditedText struct {
	Text string  `json:"text"`
	Hash *string `json:"hash"`
}

type EditConflictError struct {
	Current EditedText
}

func (e *EditConflictError) Error() string {
	return "This changed since you opened it, perhaps in a night's sleep. Your words are kept here; copy what you need and reload."
}

func hashText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func ReadText(file string) EditedText {
	b, err := os.ReadFile(file)
	if err != nil {
		return EditedText{Text: "", Hash: nil}
	}
	t := string(b)
	h := hashText(t)
	return EditedText{Text: t, Hash: &h}
}

func ReadJSONObject(file string) (map[string]any, bool, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, errors.Is(err, os.ErrNotExist), err
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, false, fmt.Errorf("isn't valid JSON (%w)", err)
	}
	if obj == nil {
		return nil, false, errors.New("isn't a JSON object")
	}
	return obj, false, nil
}

func WriteWhole(file string, data []byte) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%s.tmp", filepath.Base(file), uuid.NewString()))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, file)
}

func WriteTextOver(file, text string, base *string) (EditedText, error) {
	cur := ReadText(file)
	sameHash := (cur.Hash == nil && base == nil) || (cur.Hash != nil && base != nil && *cur.Hash == *base)
	if !sameHash {
		return EditedText{}, &EditConflictError{Current: cur}
	}
	whole := text
	if !strings.HasSuffix(whole, "\n") {
		whole += "\n"
	}
	if err := WriteWhole(file, []byte(whole)); err != nil {
		return EditedText{}, err
	}
	recorder.NoteWrite(file, whole)
	return ReadText(file), nil
}

// PictureType verifies raster magic bytes against an optional claimed MIME type (`editor/files.ts`).
func PictureType(data []byte, claimed string) (mimeType, ext string, ok bool) {
	switch {
	case len(data) > 8 && bytes.Equal(data[:8], []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}):
		mimeType, ext = "image/png", "png"
	case len(data) > 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		mimeType, ext = "image/jpeg", "jpg"
	case len(data) > 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		mimeType, ext = "image/webp", "webp"
	case len(data) > 6 && string(data[:4]) == "GIF8":
		mimeType, ext = "image/gif", "gif"
	case len(data) > 12 && string(data[4:8]) == "ftyp" && (string(data[8:12]) == "avif" || string(data[8:12]) == "avis"):
		mimeType, ext = "image/avif", "avif"
	default:
		return "", "", false
	}
	if claimed != "" {
		sent := strings.ToLower(strings.TrimSpace(strings.Split(claimed, ";")[0]))
		if sent != mimeType {
			return "", "", false
		}
	}
	return mimeType, ext, true
}

var rasterExts = map[string]bool{
	"webp": true, "png": true, "jpg": true, "jpeg": true, "gif": true, "avif": true,
}

func sameStemFiles(dir, stem string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if ext == "" {
			continue
		}
		if strings.TrimSuffix(e.Name(), ext) == stem && rasterExts[strings.ToLower(ext[1:])] {
			out = append(out, e.Name())
		}
	}
	return out
}

func PutPicture(dir, stem string, data []byte, ext string) (string, error) {
	entry := stem + "." + ext
	if err := WriteWhole(filepath.Join(dir, entry), data); err != nil {
		return "", err
	}
	for _, other := range sameStemFiles(dir, stem) {
		if other != entry {
			_ = os.Remove(filepath.Join(dir, other))
		}
	}
	return entry, nil
}

func RemovePicture(dir, stem string) int {
	found := sameStemFiles(dir, stem)
	for _, e := range found {
		_ = os.Remove(filepath.Join(dir, e))
	}
	return len(found)
}
