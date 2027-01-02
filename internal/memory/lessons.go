package memory

import (
	"regexp"
	"strings"
)

// SectionLearned is the markdown `##` heading holding lessons learned (`memory/lessons.ts`).
const SectionLearned = "What I learned"

const lessonsKept = 6

// Lesson is one dated lesson learned by a character.
type Lesson struct {
	Date string `json:"date"`
	Text string `json:"text"`
}

// StoryRef identifies a story page by id and display name for wikilinks.
type StoryRef struct {
	ID   string
	Name string
}

var reLessonLine = regexp.MustCompile(`^- (\d{4}-\d{2}-\d{2}): (.+?)(?: \(from \[\[.*\]\]\))?$`)

func lessonOf(line string) (Lesson, bool) {
	m := reLessonLine.FindStringSubmatch(strings.TrimSpace(line))
	if len(m) != 3 || m[2] == "" {
		return Lesson{}, false
	}
	return Lesson{Date: m[1], Text: m[2]}, true
}

// LessonsIn returns all lessons parsed from a section's body (`lessonsIn` in `memory/lessons.ts`).
func LessonsIn(body string) []Lesson {
	out := make([]Lesson, 0)
	for _, line := range strings.Split(body, "\n") {
		if l, ok := lessonOf(line); ok {
			out = append(out, l)
		}
	}
	return out
}

// WithLesson adds a lesson to the page's `## What I learned` section unless already present (`withLesson`).
func WithLesson(raw string, lesson Lesson, from []StoryRef) string {
	lines := strings.Split(SectionOf(raw, SectionLearned), "\n")
	for _, line := range lines {
		if l, ok := lessonOf(line); ok && l.Text == lesson.Text {
			return raw
		}
	}
	linkParts := make([]string, 0, len(from))
	for _, ref := range from {
		linkParts = append(linkParts, LinkTo(ref.ID, ref.Name))
	}
	links := strings.Join(linkParts, ", ")
	line := "- " + lesson.Date + ": " + lesson.Text
	if links != "" {
		line += " (from " + links + ")"
	}
	first := -1
	for i, l := range lines {
		if _, ok := lessonOf(l); ok {
			first = i
			break
		}
	}
	kept := 1
	var left []string
	for _, l := range lines {
		if _, ok := lessonOf(l); !ok {
			left = append(left, l)
		} else {
			kept++
			if kept <= lessonsKept {
				left = append(left, l)
			}
		}
	}
	insertAt := len(left)
	if first >= 0 && first <= len(left) {
		insertAt = first
	}
	result := make([]string, 0, len(left)+1)
	result = append(result, left[:insertAt]...)
	result = append(result, line)
	result = append(result, left[insertAt:]...)
	return WithSection(raw, SectionLearned, strings.TrimSpace(strings.Join(result, "\n")))
}
