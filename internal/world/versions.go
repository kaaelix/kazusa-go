package world

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	reWorldVersion = regexp.MustCompile(`^(?:0|[1-9]\d{0,8})(?:\.(?:0|[1-9]\d{0,8})){2}$`)
	reKazusaRel    = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)(?:[^\d.]|$)`)
)

func IsValidWorldVersion(v string) bool {
	return reWorldVersion.MatchString(v)
}

func versionParts(v string) []int {
	clean := strings.TrimPrefix(v, "v")
	if idx := strings.IndexAny(clean, "-+"); idx >= 0 {
		clean = clean[:idx]
	}
	raw := strings.Split(clean, ".")
	parts := make([]int, len(raw))
	for i, p := range raw {
		n, _ := strconv.Atoi(p)
		parts[i] = n
	}
	return parts
}

func CompareVersions(a, b string) int {
	x, y := versionParts(a), versionParts(b)
	n := len(x)
	if len(y) > n {
		n = len(y)
	}
	for i := 0; i < n; i++ {
		xv, yv := 0, 0
		if i < len(x) {
			xv = x[i]
		}
		if i < len(y) {
			yv = y[i]
		}
		if xv < yv {
			return -1
		}
		if xv > yv {
			return 1
		}
	}
	return 0
}

func KazusaRelease(v string) string {
	m := reKazusaRel.FindStringSubmatch(v)
	if len(m) > 1 {
		return m[1]
	}
	return ""
}

func NewerKazusa(madeWith, running string) string {
	made := KazusaRelease(madeWith)
	mine := KazusaRelease(running)
	if made != "" && mine != "" && CompareVersions(made, mine) > 0 {
		return made
	}
	return ""
}

// NextVersion mirrors `nextVersion` in kazusa-ref `world/versions.ts`.
func NextVersion(last string, beforePaths, nowPaths []string) string {
	if last == "" {
		return "1.0.0"
	}
	p := versionParts(last)
	major, minor, patch := 0, 0, 0
	if len(p) > 0 {
		major = p[0]
	}
	if len(p) > 1 {
		minor = p[1]
	}
	if len(p) > 2 {
		patch = p[2]
	}

	had := wikiPathSet(beforePaths)
	has := wikiPathSet(nowPaths)
	for path := range had {
		if _, ok := has[path]; !ok {
			return fmt.Sprintf("%d.0.0", major+1)
		}
	}
	for path := range has {
		if _, ok := had[path]; !ok {
			return fmt.Sprintf("%d.%d.0", major, minor+1)
		}
	}
	return fmt.Sprintf("%d.%d.%d", major, minor, patch+1)
}

func wikiPathSet(paths []string) map[string]struct{} {
	s := make(map[string]struct{})
	for _, p := range paths {
		if strings.HasPrefix(p, "shared/wiki/") {
			s[p] = struct{}{}
		}
	}
	return s
}
