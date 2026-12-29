package characters

import (
	"regexp"
	"strings"
	"testing"
)

const testFoldPage = `---
pageType: entity
character_id: yuuka
name: Yuuka
school: Millennium
club: Seminar
home: room_yuuka
year: 2nd
---

# Yuuka

The treasurer.
  A wrapped line kept as it was.

## Rumours

People say she never sleeps.
`

const testFoldIdentity = `---
agent_id: yuuka
name: Yuuka
---

# Yuuka

The treasurer.

## Appearance

Navy hair.

## Rumours

A different rumour section.
`

const testFoldSoul = `# Yuuka

Stern, secretly kind.

## Voice

Short sentences.
`

func TestConvertPageKeepsOriginalTextAndAddsCard(t *testing.T) {
	after := ConvertPage(testFoldPage, FoldKindPerson, "yuuka", Card{
		Identity: testFoldIdentity,
		Soul:     testFoldSoul,
	})
	body := strings.TrimRight(testFoldPage[strings.Index(testFoldPage, "# Yuuka"):], "\n")
	for _, want := range []string{
		body,
		"## Appearance\n\nNavy hair.",
		"## Rumours (2)\n\nA different rumour section.",
		"## Inner voice\n\nKnown by: yuuka\n\nStern, secretly kind.",
		"## Voice\n\nKnown by: yuuka\n\nShort sentences.",
		"## Details\n\n- Year: 2nd",
		"groups:\n  Seminar: close\n  Millennium: member\n",
	} {
		if !strings.Contains(after, want) {
			t.Fatalf("expected output to contain %q\ngot:\n%s", want, after)
		}
	}
	reRemoved := regexp.MustCompile(`school:|club:|pageType|character_id`)
	if reRemoved.MatchString(after) {
		t.Fatalf("expected removed fields absent:\n%s", after)
	}
}

func TestConvertPageIdempotent(t *testing.T) {
	card := Card{Identity: testFoldIdentity, Soul: testFoldSoul}
	once := ConvertPage(testFoldPage, FoldKindPerson, "yuuka", card)
	twice := ConvertPage(once, FoldKindPerson, "yuuka", card)
	if twice != once {
		t.Fatalf("expected idempotent fold:\nONCE:\n%s\nTWICE:\n%s", once, twice)
	}
}

func TestConvertPagePreservesBrokenFrontmatter(t *testing.T) {
	broken := "---\nname: Noa\nknown: [Seminar\n---\n"
	after := ConvertPage(broken+"\n# Noa\n\nKeeps the minutes.\n", FoldKindPerson, "noa", Card{Soul: testFoldSoul})
	if !strings.HasPrefix(after, broken) {
		t.Fatalf("expected broken front matter preserved:\n%s", after)
	}
	if !strings.Contains(after, "# Noa\n\nKeeps the minutes.") {
		t.Fatalf("expected body preserved:\n%s", after)
	}
	if !strings.Contains(after, "Known by: noa\n\nStern, secretly kind.") {
		t.Fatalf("expected soul folded:\n%s", after)
	}
}

func TestConvertPageUntouchedWhenNoChangesNeeded(t *testing.T) {
	page := "---\nname: Noa\ngroups: [Seminar]\n---\n\n# Noa\n\nKeeps the minutes.\n"
	if got := ConvertPage(page, FoldKindPerson, "noa", Card{}); got != page {
		t.Fatalf("expected untouched page:\ngot:\n%s\nwant:\n%s", got, page)
	}
}

func TestFoldKindAndAliasesAndFences(t *testing.T) {
	if FoldKindFromPath("days/2026-12-28.md") != FoldKindDay ||
		FoldKindFromPath("characters/yuuka.md") != FoldKindPerson ||
		FoldKindFromPath("entities/places/cafe.md") != FoldKindPlace ||
		FoldKindFromPath("entities/characters/noa.md") != FoldKindPerson ||
		FoldKindFromPath("concepts/club.md") != FoldKindConcept {
		t.Fatal("FoldKindFromPath mismatch")
	}

	page := "---\nname: Yuuka\nfull_name: Yuuka Hayase (早瀬ユウカ)\nhandle: '@yuuka'\n---\n\n# Yuuka\n\n```md\n## NotASection\n```\n"
	out := ConvertPage(page, FoldKindPerson, "yuuka", Card{})
	for _, want := range []string{"@yuuka", "Yuuka Hayase", "早瀬ユウカ"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected alias %q in:\n%s", want, out)
		}
	}
	if sec := SectionsOf("# Title\n\n```md\n## InsideFence\n```\n\n## Real\nBody"); len(sec.Sections) != 1 || sec.Sections[0].Title != "Real" {
		t.Fatalf("expected fenced ## ignored, got %+v", sec.Sections)
	}
}
