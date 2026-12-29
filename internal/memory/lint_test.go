package memory

import (
	"slices"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

func TestLintWorldParity(t *testing.T) {
	wm := NewWorldModel([]markdown.Page{
		testGroup("crew", "name: crew"),
		testPerson("a", "in: [Nowhere]"),
		testConcept("b", "known: { everyone: knows }", "Lead.\n\n## Plot\n\nKnown by: a\n\nShh."),
		testConcept("c", "known: { everyone: heard of }", "See [[missing]]."),
		testConcept("d", "known: [c]"),
		testConcept("e", "name: e"),
		testConcept("g", "known: { b: knows }"),
		testPerson("f", "name: f", "Lead.\n\n## Voice\n\nKnown by: f\n\nMine."),
	})

	findings := LintWorld(wm)
	var msgs []string
	for _, f := range findings {
		msgs = append(msgs, f.Page+": "+f.Message)
	}
	if !slices.Contains(msgs, `world/a: `+"`in`"+` "Nowhere" resolves to no page`) {
		t.Fatalf("missing unresolved in error in %v", msgs)
	}
	if !slices.Contains(msgs, `world/c: link to unknown page "missing"`) {
		t.Fatalf("missing unknown link warning in %v", msgs)
	}
	hasPlotErr := false
	hasGErr := false
	hasF := false
	var nobody []string
	for _, m := range msgs {
		if strings.HasPrefix(m, `world/b: "Plot" is`) {
			hasPlotErr = true
		}
		if strings.HasPrefix(m, "world/g: `known` names b") {
			hasGErr = true
		}
		if strings.HasPrefix(m, "world/f:") {
			hasF = true
		}
		if strings.Contains(m, "nobody knows it") {
			nobody = append(nobody, m)
		}
	}
	if !hasPlotErr || !hasGErr || hasF {
		t.Fatalf("unexpected findings: plot=%v g=%v f=%v all=%v", hasPlotErr, hasGErr, hasF, msgs)
	}
	if len(nobody) != 1 || !strings.HasPrefix(nobody[0], "world/e: nobody knows it") {
		t.Fatalf("unexpected nobody knows it warnings: %v", nobody)
	}

	// Secret page held personally suppresses nobody-knows-it warning.
	secret := NewWorldModel([]markdown.Page{testConcept("e", "name: e")})
	for _, f := range LintWorld(secret, map[string]bool{"e": true}) {
		if strings.Contains(f.Message, "nobody knows it") {
			t.Fatalf("did not expect nobody knows it when held personally: %+v", f)
		}
	}

	// Reject non-group concepts in known, and people in in.
	invalidRefs := NewWorldModel([]markdown.Page{
		testConcept("note_a", ""),
		testConcept("secret", "known: { note_a: knows }"),
		testPerson("natsu", ""),
		testPerson("hifumi", "in: { natsu: close }"),
	})
	var errs []string
	for _, f := range LintWorld(invalidRefs) {
		if f.Level == "error" {
			errs = append(errs, f.Message)
		}
	}
	wantErrs := []string{
		"`known` names note_a, which isn't a group or person",
		"`in` names natsu, which isn't a group (`group: true`)",
	}
	if !slices.Equal(errs, wantErrs) {
		t.Fatalf("got errors %v, want %v", errs, wantErrs)
	}

	// Character card length > 20,000 chars and CJK token weighting.
	longChar := markdown.ParsePage("---\nname: Yuuka\n---\n\n# Yuuka\n\n"+strings.Repeat("Numbers. ", 2300), "characters/yuuka.md")
	found20k := false
	for _, f := range LintWorld(NewWorldModel([]markdown.Page{longChar})) {
		if strings.Contains(f.Message, "only the first 20,000") && strings.Contains(f.Message, "tokens") {
			found20k = true
		}
	}
	if !found20k {
		t.Fatalf("expected 20,000 char card warning")
	}

	zh := markdown.ParsePage("---\nname: 账本\n---\n\n# 账本\n\n"+strings.Repeat("数", 9000), "concepts/ledger.md")
	foundZH := false
	for _, f := range LintWorld(NewWorldModel([]markdown.Page{zh})) {
		if strings.Contains(f.Message, "long for a page read") {
			foundZH = true
		}
	}
	if !foundZH {
		t.Fatalf("expected CJK long page warning")
	}

	en := markdown.ParsePage("---\nname: Ledger\n---\n\n# Ledger\n\n"+strings.Repeat("ab ", 3000), "concepts/ledger.md")
	for _, f := range LintWorld(NewWorldModel([]markdown.Page{en})) {
		if strings.Contains(f.Message, "tokens") {
			t.Fatalf("did not expect token warning for short EN page: %+v", f)
		}
	}

	// LintPersonal warns when personal person/place has no world page.
	pf := LintPersonal("kazusa", []markdown.Page{
		testPerson("stranger", "name: Stranger"),
	}, NewWorldModel(nil))
	if len(pf) != 1 || pf[0].Page != "kazusa/stranger" || pf[0].Message != "no world person page with this id" {
		t.Fatalf("unexpected personal lint findings: %+v", pf)
	}
}
