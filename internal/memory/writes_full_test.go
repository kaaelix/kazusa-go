package memory_test

import (
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/memory"
)

func TestWithViewEditParity(t *testing.T) {
	// 1. Trailing punctuation stripped when replacing with full sentence.
	src := "# Yoshimi\n\n- Loves sweets.\n- Always argues.\n\n## Notes\n\n- 2026-12-01 (seen it, sure): Ate cake.\n"
	res := memory.WithViewEdit(src, memory.ViewEdit{Replace: "Loves sweets", HasWith: true, With: "Bakes cakes."})
	if res.Missing != "" || strings.Contains(res.Raw, "Bakes cakes..") || !strings.Contains(res.Raw, "- Bakes cakes.") {
		t.Fatalf("punctuation trim failed:\n%s", res.Raw)
	}

	// 2. Removing a list item removes its marker cleanly.
	res2 := memory.WithViewEdit(src, memory.ViewEdit{Replace: "Loves sweets", HasWith: true, With: ""})
	if res2.Missing != "" || strings.Contains(res2.Raw, "- .") || !strings.Contains(res2.Raw, "- Always argues.") {
		t.Fatalf("list marker removal failed:\n%s", res2.Raw)
	}

	// 3. CJK spaceless word boundary check does not block adding.
	cjk := "# Kazusa\n\nケーキが好き。\n"
	res3 := memory.WithViewEdit(cjk, memory.ViewEdit{Add: "好き"})
	if res3.Raw != cjk {
		// In spaceless CJK, "好き" IS already matched whole between "が" and "。"
		t.Fatalf("expected CJK whole match to deduplicate, got:\n%s", res3.Raw)
	}

	// 4. Latin word boundary prevents partial match blocking ("tea" vs "teaching").
	lat := "# Airi\n\nShe is teaching today.\n"
	res4 := memory.WithViewEdit(lat, memory.ViewEdit{Add: "tea"})
	if !strings.Contains(res4.Raw, "\n\ntea\n") {
		t.Fatalf("expected 'tea' added despite 'teaching', got:\n%s", res4.Raw)
	}
}
