package world

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// PublishError mirrors `PublishError` in kazusa-ref `world/publish.ts`.
type PublishError struct {
	Message string
	Problem string // "not-yours"|"updating"|"behind"|"unnamed"|"too-big"|"too-low"|"changed"
	Version string
	Limit   *OverLimit
}

func (e *PublishError) Error() string { return e.Message }

var (
	reSecret = regexp.MustCompile(strings.Join([]string{
		`\bsk-[A-Za-z0-9_-]{20,}`,
		`\b[sr]k_live_[A-Za-z0-9]{20,}`,
		`\bgh[pousr]_[A-Za-z0-9]{30,}`,
		`\bgithub_pat_\w{30,}`,
		`\bAIza[\w-]{30,}`,
		`\bxox[abpr]-[\w-]{20,}`,
		`\b(?:xai-|gsk_|hf_)[A-Za-z0-9]{30,}`,
		`\bAKIA[A-Z0-9]{16}\b`,
		`\b[MNO][A-Za-z\d_-]{23,27}\.[\w-]{6}\.[\w-]{27,}`,
		`-----BEGIN [A-Z ]*PRIVATE KEY-----`,
	}, "|"))
	reNamedSecretKey = regexp.MustCompile(`(?i)"[^"]*(?:api_?key|token|secret|password)"\s*:\s*"`)
	reNoteLine       = regexp.MustCompile(`^- \d{4}-\d{2}-\d{2} \((.+?), (?:sure|think so|suspect|doubt it)\): `)
	reHeading2       = regexp.MustCompile(`^## (.+?)\s*$`)
	reEmptyNotesSec  = regexp.MustCompile(`(?m)^## Notes\s*(?:## |$)`)
)

// BlobID computes git's SHA-1 blob id for `content` (`blobId` in `world/publish.ts`).
func BlobID(content []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

// ReleaseFile mirrors `ReleaseFile` in `world/publish.ts`.
type ReleaseFile struct {
	Path    string
	Bytes   int64
	Content []byte
	HasData bool
	Blob    string
	Seen    string
}

// ReleaseContents mirrors the return shape of `contentsOf`.
type ReleaseContents struct {
	Pages    int   `json:"pages"`
	Pictures int   `json:"pictures"`
	Voices   int   `json:"voices"`
	Bytes    int64 `json:"bytes"`
}

// ContentsOf mirrors `contentsOf` in `world/publish.ts`.
func ContentsOf(files []ReleaseFile) ReleaseContents {
	var c ReleaseContents
	for _, f := range files {
		c.Bytes += f.Bytes
		if r, ok := LookupReleaseRule(f.Path); ok {
			switch r.Kind {
			case "page":
				c.Pages++
			case "picture":
				c.Pictures++
			case "voice":
				c.Voices++
			}
		}
	}
	return c
}

// RefuseSecrets rejects content containing credentials or private keys.
func RefuseSecrets(file, content string) error {
	if reSecret.MatchString(content) {
		return fmt.Errorf("%s holds what looks like a key or password. Take it out, then publish.", file)
	}
	return nil
}

func hasNamedSecret(rawJSON string) bool {
	locs := reNamedSecretKey.FindAllStringIndex(rawJSON, -1)
	for _, loc := range locs {
		rest := rawJSON[loc[1]:]
		if strings.HasPrefix(rest, "${") {
			continue
		}
		if end := strings.IndexByte(rest, '"'); end >= 8 {
			return true
		}
	}
	return false
}

// AuthoredPage strips play-time notes, `seen:`, and recorded plans from a character's page.
// Mirrors `authoredPage` in kazusa-ref `world/publish.ts`.
func AuthoredPage(raw string) (string, bool) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if m := reOpeningFMWorld.FindStringSubmatch(norm); len(m) == 2 {
		reLearned := regexp.MustCompile(`(?m)^learned:\s*(.+?)\s*$`)
		if lm := reLearned.FindStringSubmatch(m[1]); len(lm) == 2 {
			clean := strings.Trim(lm[1], `"'`)
			if clean != "always known" {
				return "", false
			}
		}
	}
	var kept []string
	section := ""
	dropping := false
	inFront := false
	inChats := false
	for i, line := range strings.Split(norm, "\n") {
		if line == "---" && (i == 0 || inFront) {
			inFront = i == 0
		}
		inChats = inFront && (strings.HasPrefix(line, "seen:") || strings.HasPrefix(line, "said:") ||
			(inChats && (line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || line == "-" || strings.HasPrefix(line, "- "))))
		if inChats {
			continue
		}
		if hm := reHeading2.FindStringSubmatch(line); len(hm) == 2 {
			section = hm[1]
			dropping = strings.HasPrefix(section, "Plans recorded for ")
		} else if section == "Notes" && strings.TrimSpace(line) != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			if nm := reNoteLine.FindStringSubmatch(line); len(nm) == 2 {
				dropping = nm[1] != "always known"
			} else {
				dropping = true
			}
		}
		if !dropping {
			kept = append(kept, line)
		}
	}
	joined := strings.Join(kept, "\n")
	joined = reEmptyNotesSec.ReplaceAllStringFunc(joined, func(m string) string {
		if strings.HasSuffix(m, "## ") {
			return "## "
		}
		return ""
	})
	return strings.TrimRight(joined, " \t\n") + "\n", true
}

// SignedIn returns a `GitBinary` configured with a registry token for one repository only.
func SignedIn(bin GitBinary, repository, key string) GitBinary {
	login := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + key))
	return bin.WithConfig(map[string]string{
		"http." + repository + ".extraHeader": "Authorization: Basic " + login,
		"credential.helper":                   "",
		"url." + repository + ".insteadOf":    repository,
		"url." + repository + ".pushInsteadOf": repository,
		"http." + repository + ".followRedirects": "false",
	})
}

// GoesOnFrom mirrors `goesOnFrom` in `world/publish.ts`.
func GoesOnFrom(git GitBinary, repoDir, commit string) bool {
	return ContainsCommit(git, repoDir, PlayBranch, commit) ||
		(ContainsCommit(git, repoDir, RefSent, commit) && !ContainsCommit(git, repoDir, RefOver, commit))
}

// StoreRelease writes blobs for all release files without existing blob IDs.
func StoreRelease(git GitBinary, worldDir string, files []ReleaseFile) ([]ReleaseFile, error) {
	tmpDir := filepath.Join(worldDir, ".git", "kazusa-publish")
	_ = os.RemoveAll(tmpDir)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	var waiting []int
	var sources []string
	for i, f := range files {
		if f.Blob != "" {
			continue
		}
		waiting = append(waiting, i)
		if f.HasData {
			rel := fmt.Sprintf(".git/kazusa-publish/%d", i)
			if err := os.WriteFile(filepath.Join(worldDir, filepath.FromSlash(rel)), f.Content, 0o644); err != nil {
				return nil, err
			}
			sources = append(sources, rel)
		} else {
			sources = append(sources, f.Path)
		}
	}
	stored := map[int]string{}
	if len(sources) > 0 {
		out, err := runGitWithIndex(git, worldDir, "", []byte(strings.Join(sources, "\n")+"\n"), "hash-object", "-w", "--no-filters", "--stdin-paths")
		if err != nil {
			return nil, err
		}
		ids := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(ids) != len(waiting) {
			return nil, errors.New("unexpected git hash-object output count")
		}
		for pos, idx := range waiting {
			if files[idx].Seen != "" && files[idx].Seen != ids[pos] {
				return nil, fmt.Errorf("%s changed meanwhile. Publish again.", files[idx].Path)
			}
			stored[idx] = ids[pos]
		}
	}
	out := make([]ReleaseFile, len(files))
	for i, f := range files {
		if f.Blob == "" {
			f.Blob = stored[i]
		}
		out[i] = f
	}
	return out, nil
}

// CommitRelease builds an isolated release commit without touching live files or `play`.
func CommitRelease(git GitBinary, worldDir string, files []ReleaseFile, manifest, version, parent string) (string, error) {
	index := filepath.Join(worldDir, ".git", "kazusa-publish-index")
	_ = os.Remove(index)
	_ = os.Remove(index + ".lock")
	defer os.Remove(index)

	manifestBlobRaw, err := runGitWithIndex(git, worldDir, "", []byte(manifest), "hash-object", "-w", "--stdin")
	if err != nil {
		return "", err
	}
	manifestBlob := strings.TrimSpace(string(manifestBlobRaw))

	var info strings.Builder
	for _, f := range files {
		info.WriteString("100644 " + f.Blob + "\t" + f.Path + "\x00")
	}
	info.WriteString("100644 " + manifestBlob + "\tpackage.json\x00")

	if _, err := runGitWithIndex(git, worldDir, index, nil, "read-tree", "--empty"); err != nil {
		return "", err
	}
	if _, err := runGitWithIndex(git, worldDir, index, []byte(info.String()), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	treeRaw, err := runGitWithIndex(git, worldDir, index, nil, "write-tree")
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(string(treeRaw))
	args := []string{"commit-tree", tree}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	args = append(args, "-m", "Release "+version)

	envGit := GitBinary{
		Binary: git.Binary,
		Env: append(append([]string(nil), git.Env...),
			"TZ=UTC",
			"GIT_AUTHOR_NAME=Kazusa",
			"GIT_AUTHOR_EMAIL=kazusa@localhost",
			"GIT_COMMITTER_NAME=Kazusa",
			"GIT_COMMITTER_EMAIL=kazusa@localhost",
		),
	}
	commitRaw, err := envGit.RunRepoGit(worldDir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(commitRaw)), nil
}

// ReleaseManifest builds and validates the sanitized `package.json` for a published world.
func ReleaseManifest(worldDir, pkgName, version, repository, madeWith string, files []ReleaseFile) (string, error) {
	rawBytes, err := os.ReadFile(filepath.Join(worldDir, "package.json"))
	if err != nil {
		return "", err
	}
	var raw map[string]any
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return "", err
	}
	kaz := map[string]any{}
	if km, ok := raw["kazusa"].(map[string]any); ok {
		for k, v := range km {
			kaz[k] = v
		}
	}
	if madeWith != "" {
		kaz["madeWith"] = madeWith
	} else {
		delete(kaz, "madeWith")
	}
	hasFile := func(target string) bool {
		t := strings.TrimPrefix(target, "./")
		for _, f := range files {
			if f.Path == t {
				return true
			}
		}
		return false
	}
	for _, picKey := range []string{"cover", "avatar"} {
		if s, ok := kaz[picKey].(string); !ok || !hasFile(s) {
			delete(kaz, picKey)
		}
	}
	if plugins, ok := kaz["plugins"].(map[string]any); ok {
		if entries, ok := plugins["entries"].(map[string]any); ok {
			for id := range entries {
				if IsKazusa(id) {
					delete(entries, id)
				}
			}
		}
		pJSON, _ := json.Marshal(plugins)
		if hasNamedSecret(string(pJSON)) {
			return "", errors.New("package.json holds what looks like a key or password. Take it out, then publish.")
		}
	}
	cfg := map[string]any{}
	if cm, ok := kaz["config"].(map[string]any); ok {
		for k, v := range cm {
			cfg[k] = v
		}
	}
	user := map[string]any{"name": "Player", "id": "user:player"}
	if um, ok := cfg["user"].(map[string]any); ok {
		for k, v := range um {
			user[k] = v
		}
		if id, ok := user["id"].(string); !ok || !IsPlayerID(id) {
			user["id"] = "user:player"
		}
	}
	cfg["user"] = user
	kaz["config"] = cfg

	displayName, _ := raw["displayName"].(string)
	if strings.TrimSpace(displayName) == "" {
		displayName, _ = raw["name"].(string)
	}
	desc, _ := raw["description"].(string)
	outDoc := map[string]any{
		"name":        pkgName,
		"displayName": strings.TrimSpace(displayName),
		"version":     version,
		"description": strings.TrimSpace(desc),
		"repository":  map[string]string{"type": "git", "url": repository},
		"private":     true,
		"kazusa":      kaz,
	}
	b, err := json.MarshalIndent(outDoc, "", "  ")
	if err != nil {
		return "", err
	}
	manifest := string(b) + "\n"
	if _, ok := ValidateSettingsJSON("package.json", manifest); !ok {
		return "", errors.New("package.json has something a published world can't.")
	}
	if err := RefuseSecrets("package.json", manifest); err != nil {
		return "", err
	}
	return manifest, nil
}

// ReadReleaseFiles collects allowed publishable files under `shared/` and `workspaces/`.
func ReadReleaseFiles(worldDir string, limits ReleaseLimits) ([]ReleaseFile, []string, error) {
	var files []ReleaseFile
	var skipped []string
	rootReal, err := filepath.EvalSymlinks(worldDir)
	if err != nil {
		return nil, nil, err
	}
	addDir := func(sub string) error {
		abs := filepath.Join(worldDir, filepath.FromSlash(sub))
		if _, err := os.Stat(abs); err != nil {
			return nil
		}
		return filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") || strings.HasSuffix(d.Name(), ".tmp") {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			realP, rErr := filepath.EvalSymlinks(p)
			if rErr != nil {
				return nil
			}
			rel, rErr := filepath.Rel(rootReal, realP)
			if rErr != nil || strings.HasPrefix(rel, "..") {
				return nil
			}
			rel = filepath.ToSlash(rel)
			rule, ok := LookupReleaseRule(rel)
			if !ok {
				return nil
			}
			info, sErr := d.Info()
			if sErr != nil {
				return nil
			}
			if IsTooBig(rule, info.Size(), limits) {
				skipped = append(skipped, rel)
				return nil
			}
			if rule.Kind == "picture" || rule.Kind == "voice" {
				files = append(files, ReleaseFile{Path: rel, Bytes: info.Size()})
				return nil
			}
			raw, rdErr := os.ReadFile(p)
			if rdErr != nil {
				return nil
			}
			if rule.Kind == "settings" {
				if _, valid := ValidateSettingsJSON(rel, string(raw)); !valid {
					skipped = append(skipped, rel)
					return nil
				}
			}
			if err := RefuseSecrets(rel, string(raw)); err != nil {
				return err
			}
			files = append(files, ReleaseFile{Path: rel, Bytes: int64(len(raw)), Content: raw, HasData: true, Seen: BlobID(raw)})
			return nil
		})
	}
	for _, folder := range []string{"shared/wiki", "shared/backdrops", "shared/skills"} {
		if err := addDir(folder); err != nil {
			return nil, nil, err
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, skipped, nil
}
