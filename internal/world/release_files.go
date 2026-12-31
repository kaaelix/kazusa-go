package world

import (
	"regexp"
	"strings"
)

var (
	reBadName      = regexp.MustCompile(`(?i)(?:^|/)(?:\.|(?:con|prn|aux|nul|conin\$|conout\$|(?:com|lpt)[\d¹²³]) *(?:\.|/|$))|[\\:*?"<>|\x00-\x1f]|[ .](?:/|$)`)
	rePluginFolder = regexp.MustCompile(`^\./shared/[^/]`)
	rePlayerID     = regexp.MustCompile(`^user:[\w-]+$`)
	reDataFile     = regexp.MustCompile(`(?i)\.(?:md|txt|json|jsonl|csv|tsv|ya?ml|toml|sqlite|webp|png|jpe?g|gif|avif|wav|mp3|ogg|opus|flac|m4a|mp4|webm)$`)
	reSkillsPath   = regexp.MustCompile(`(?i)^(?:shared|workspaces/[^/]+)/(?:\.agents/)?skills/.`)
	reInstructPath = regexp.MustCompile(`(?i)^workspaces/[^/]+/(?:[^/]+\.md)$`)
	rePrivatePath  = regexp.MustCompile(`(?i)^workspaces/[^/]+/wiki/(?:days|stories)/|^shared/stats\.json$|(?:^|/)openclaw\.json[^/]*$|\.(?:sqlite|db)(?:-\w+)?$`)
)

const vectorsSQLitePath = "shared/memory-vectors.sqlite"

// ReleaseRule describes one allowed file category in a world release.
type ReleaseRule struct {
	Path *regexp.Regexp
	Kind string // "page" | "memory" | "picture" | "voice" | "settings" | "skill" | "other"
}

var (
	releaseRules = []ReleaseRule{
		{Path: regexp.MustCompile(`^package\.json$`), Kind: "settings"},
		{Path: regexp.MustCompile(`^workspaces/[^/]+/stickers/stickers\.json$`), Kind: "settings"},
		{Path: regexp.MustCompile(`^workspaces/[^/]+/portraits/portraits\.json$`), Kind: "settings"},
		{Path: regexp.MustCompile(`^workspaces/[^/]+/voice/voice\.json$`), Kind: "settings"},
		{Path: regexp.MustCompile(`^shared/backdrops/[^/]+/backdrops\.json$`), Kind: "settings"},
		{Path: regexp.MustCompile(`^shared/wiki/.+\.md$`), Kind: "page"},
		{Path: regexp.MustCompile(`^workspaces/[^/]+/(?:MEMORY|wiki/(?:characters|concepts|entities)/.+)\.md$`), Kind: "memory"},
		{Path: regexp.MustCompile(`^(?:shared/(?:cover|avatar)|shared/backdrops/[^/]+/[^/]+|workspaces/[^/]+/(?:avatar|(?:stickers|portraits(?:/(?:bodies|patches))?)/[^/]+))\.(?:webp|png|jpe?g)$`), Kind: "picture"},
		{Path: regexp.MustCompile(`^workspaces/[^/]+/voice/reference\.wav$`), Kind: "voice"},
		{Path: regexp.MustCompile(`^(?:shared|workspaces/[^/]+)/skills/.`), Kind: "skill"},
	}
	releaseOtherRule = ReleaseRule{
		Path: regexp.MustCompile(`^(?:shared|workspaces/[^/]+)/.`),
		Kind: "other",
	}
	releaseAnyCase = func() []*regexp.Regexp {
		out := make([]*regexp.Regexp, len(releaseRules))
		for i, r := range releaseRules {
			out[i] = regexp.MustCompile("(?i)" + r.Path.String())
		}
		return out
	}()
)

// IsPageID mirrors `isPageId` in kazusa-ref `world/release-files.ts`.
func IsPageID(id string) bool {
	return !strings.Contains(id, "/") && !reBadName.MatchString(id+".md")
}

// IsPluginFolder mirrors `isPluginFolder` in kazusa-ref `world/release-files.ts`.
func IsPluginFolder(folder string) bool {
	if !rePluginFolder.MatchString(folder) {
		return false
	}
	trimmed := strings.TrimPrefix(folder, "./")
	trimmed = strings.TrimSuffix(trimmed, "/")
	return !reBadName.MatchString(trimmed)
}

// IsKazusa mirrors `isKazusa` in kazusa-ref `world/release-files.ts`.
func IsKazusa(id string) bool {
	return strings.EqualFold(strings.TrimSpace(id), "kazusa")
}

// IsPlayerID reports whether id matches `user:[\w-]+`.
func IsPlayerID(id string) bool {
	return rePlayerID.MatchString(id)
}

// IsCodeFile mirrors `isCode` in kazusa-ref `world/release-files.ts`.
func IsCodeFile(file string) bool {
	return !reDataFile.MatchString(file)
}

// LookupReleaseRule mirrors `releaseRule` in kazusa-ref `world/release-files.ts`.
func LookupReleaseRule(file string) (ReleaseRule, bool) {
	if reBadName.MatchString(file) {
		return ReleaseRule{}, false
	}
	if file != vectorsSQLitePath && rePrivatePath.MatchString(file) {
		return ReleaseRule{}, false
	}
	for _, r := range releaseRules {
		if r.Path.MatchString(file) {
			return r, true
		}
	}
	for _, ci := range releaseAnyCase {
		if ci.MatchString(file) {
			return ReleaseRule{}, false
		}
	}
	if releaseOtherRule.Path.MatchString(file) {
		return releaseOtherRule, true
	}
	return ReleaseRule{}, false
}

// IncludesOf mirrors `includesOf` in kazusa-ref `world/release-files.ts`.
// Reports whether a world includes "code" and/or "skills".
func IncludesOf(files []string, hasManifestPlugins bool) []string {
	code := hasManifestPlugins
	skills := false
	for _, file := range files {
		isSkill := reSkillsPath.MatchString(file)
		isInstr := false
		if reInstructPath.MatchString(file) {
			parts := strings.Split(file, "/")
			base := strings.ToUpper(parts[len(parts)-1])
			if base != "IDENTITY.MD" && base != "MEMORY.MD" && base != "SOUL.MD" {
				isInstr = true
			}
		}
		if isSkill || isInstr {
			skills = true
		}
		if rule, ok := LookupReleaseRule(file); (isSkill || (ok && rule.Kind == "other")) && IsCodeFile(file) {
			code = true
		}
	}
	var out []string
	if code {
		out = append(out, "code")
	}
	if skills {
		out = append(out, "skills")
	}
	return out
}
