package editor

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEditorFilesConflictAndPictureType(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.md")
	res, err := WriteTextOver(p, "hello", nil)
	if err != nil || res.Hash == nil || res.Text != "hello\n" {
		t.Fatalf("unexpected write: %+v %v", res, err)
	}
	// Stale base hash triggers EditConflictError.
	bad := "stale"
	var conflict *EditConflictError
	if _, err := WriteTextOver(p, "next", &bad); !errors.As(err, &conflict) {
		t.Fatalf("expected EditConflictError, got %v", err)
	}
	// PNG magic bytes verified; SVG rejected.
	png := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00}
	if mt, ext, ok := PictureType(png, "image/png"); !ok || mt != "image/png" || ext != "png" {
		t.Fatalf("expected PNG accepted")
	}
	if _, _, ok := PictureType([]byte("<svg></svg>"), "image/png"); ok {
		t.Fatalf("expected SVG rejected")
	}
	_ = os.WriteFile(filepath.Join(dir, "hero.jpg"), []byte("old"), 0o644)
	if _, err := PutPicture(dir, "hero", png, "png"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hero.jpg")); err == nil {
		t.Fatalf("expected old hero.jpg replaced by hero.png")
	}
}
