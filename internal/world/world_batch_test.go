package world_test

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/world"
)

func makeChunk(name string, data []byte) []byte {
	out := make([]byte, 12+len(data))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(data)))
	copy(out[4:8], name)
	copy(out[8:8+len(data)], data)
	binary.BigEndian.PutUint32(out[8+len(data):], crc32.ChecksumIEEE(out[4:8+len(data)]))
	return out
}

func TestPlainPictureStripsPNGText(t *testing.T) {
	sig := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	var src []byte
	src = append(src, sig...)
	src = append(src, makeChunk("IHDR", make([]byte, 13))...)
	src = append(src, makeChunk("tEXt", []byte("prompt\x00secret prompt"))...)
	src = append(src, makeChunk("IDAT", []byte{1, 2, 3})...)
	src = append(src, makeChunk("IEND", nil)...)

	out, err := world.PlainPicture(src)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("secret prompt")) || !bytes.Contains(out, []byte("IDAT")) {
		t.Fatalf("expected tEXt stripped and IDAT kept")
	}
}

func TestReleaseRulesAndIncludes(t *testing.T) {
	if r, ok := world.LookupReleaseRule("shared/wiki/characters/kazusa.md"); !ok || r.Kind != "page" {
		t.Fatalf("expected page rule, got %+v ok=%v", r, ok)
	}
	if _, ok := world.LookupReleaseRule("workspaces/kazusa/wiki/days/2026-12-01.md"); ok {
		t.Fatal("days diary must be rejected from release")
	}
	if r, ok := world.LookupReleaseRule("shared/memory-vectors.sqlite"); !ok || r.Kind != "other" {
		t.Fatalf("expected shared/memory-vectors.sqlite allowed as other, got %+v ok=%v", r, ok)
	}
	if !world.IsPageID("kazusa") || world.IsPageID("../evil") || world.IsPageID("CON") {
		t.Fatal("unexpected IsPageID behavior")
	}
	inc := world.IncludesOf([]string{"workspaces/kazusa/skills/sing/run.py"}, false)
	if len(inc) != 2 || inc[0] != "code" || inc[1] != "skills" {
		t.Fatalf("expected [code skills], got %v", inc)
	}
}

func TestWriteAndDropStart(t *testing.T) {
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "MEMORY.md"), []byte("initial"), 0o644)
	_ = os.MkdirAll(filepath.Join(ws, "wiki", "concepts"), 0o755)
	_ = os.MkdirAll(filepath.Join(ws, "wiki", "days"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, "wiki", "concepts", "club.md"), []byte("club"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "wiki", "days", "2026-12-01.md"), []byte("diary"), 0o644)

	override := "original"
	if err := world.WriteStart(ws, map[string]*string{"wiki/concepts/club.md": &override}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(ws, ".start", "wiki", "concepts", "club.md"))
	if err != nil || string(raw) != "original" {
		t.Fatalf("unexpected .start club.md: %q err=%v", string(raw), err)
	}
	if _, err := os.Stat(filepath.Join(ws, ".start", "wiki", "days")); err == nil {
		t.Fatal("days diary must not be copied into .start")
	}
	if err := world.DropStart(ws); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws, ".start")); err == nil {
		t.Fatal(".start should be removed")
	}
	if _, err := os.Stat(filepath.Join(ws, "wiki", "days", ".gitkeep")); err != nil {
		t.Fatal("expected .gitkeep in wiki/days")
	}
}
