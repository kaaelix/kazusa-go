package world

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	RefAutosave     = "refs/saves/autosave"
	RefBeforeUpdate = "refs/saves/before-update"
	SavesPrefix     = "refs/saves/"
	WorldStartName  = "World start"
	FollowedBranch  = "main"
)

var (
	reSaveTrailer = regexp.MustCompile(`^([A-Za-z][\w-]*):\s?(.*)$`)
	reMultiWS     = regexp.MustCompile(`\s+`)
)

// GameSave mirrors `GameSave` in kazusa-ref `world/saves.ts`.
type GameSave struct {
	Ref           string `json:"ref"`
	Commit        string `json:"commit"`
	Base          string `json:"base"`
	Name          string `json:"name,omitempty"`
	Kind          string `json:"kind"` // "save" | "autosave"
	SavedAt       string `json:"savedAt"`
	SimTime       *int64 `json:"simTime,omitempty"`
	Version       string `json:"version,omitempty"`
	Branch        string `json:"branch,omitempty"`
	KazusaVersion string `json:"kazusaVersion,omitempty"`
}

// ToWire returns the exact `@kazusa/client` `GameSaveSchema` JSON shape with explicit nulls.
func (s GameSave) ToWire() map[string]any {
	var name, ver, br, kver any
	if s.Name != "" {
		name = s.Name
	}
	if s.Version != "" {
		ver = s.Version
	}
	if s.Branch != "" {
		br = s.Branch
	}
	if s.KazusaVersion != "" {
		kver = s.KazusaVersion
	}
	var sim any
	if s.SimTime != nil {
		sim = *s.SimTime
	}
	return map[string]any{
		"ref":           s.Ref,
		"commit":        s.Commit,
		"base":          s.Base,
		"name":          name,
		"kind":          s.Kind,
		"savedAt":       s.SavedAt,
		"simTime":       sim,
		"version":       ver,
		"branch":        br,
		"kazusaVersion": kver,
	}
}

// SaveRequest mirrors `SaveRequest` in kazusa-ref `world/saves.ts`.
type SaveRequest struct {
	ID       string   `json:"id"`
	Op       string   `json:"op"` // "save" | "load"
	Name     string   `json:"name,omitempty"`
	Ref      string   `json:"ref,omitempty"`
	Kind     string   `json:"kind,omitempty"`
	Phase    string   `json:"phase"` // "waiting" | "pausing" | "stopping" | "saving" | "loading" | "starting" | "done" | "failed"
	At       int64    `json:"at"`
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	Speed    *float64 `json:"speed,omitempty"`
}

// IsSaveRef mirrors `isSaveRef` in `world/saves.ts`.
func IsSaveRef(ref string) bool {
	return strings.HasPrefix(ref, SavesPrefix) && !strings.Contains(strings.TrimPrefix(ref, SavesPrefix), "..")
}

// NewSaveRef mirrors `newSaveRef` in `world/saves.ts`.
func NewSaveRef(git GitBinary, repoDir string, now time.Time) string {
	stamp := strings.ReplaceAll(now.UTC().Format("2006-01-02T15:04:05Z"), ":", "-")
	ref := SavesPrefix + stamp
	for n := 2; CommitOf(git, repoDir, ref) != ""; n++ {
		ref = fmt.Sprintf("%s%s-%d", SavesPrefix, stamp, n)
	}
	return ref
}

// TrailersOf mirrors `trailersOf` in `world/saves.ts`.
func TrailersOf(message string) map[string]string {
	out := map[string]string{}
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return out
	}
	parts := regexp.MustCompile(`\n\s*\n`).Split(trimmed, -1)
	last := parts[len(parts)-1]
	for _, line := range strings.Split(last, "\n") {
		if m := reSaveTrailer.FindStringSubmatch(line); len(m) == 3 {
			out[m[1]] = strings.TrimSpace(m[2])
		}
	}
	return out
}

// ListSaves mirrors `listSaves` in `world/saves.ts`.
func ListSaves(git GitBinary, repoDir string) []GameSave {
	raw, err := git.RunRepoGit(repoDir, "for-each-ref", "--sort=-creatordate", "--format=%(refname)%00%(objectname)%00%(creatordate:iso-strict)%00%(parent)%00%(contents)%00", SavesPrefix)
	if err != nil {
		return nil
	}
	versions := map[string]string{}
	for _, r := range ReleasesHere(git, repoDir, "refs/tags/") {
		versions[r.Commit] = r.Version
	}
	var saves []GameSave
	for _, rec := range strings.Split(string(raw), "\x00\n") {
		fields := strings.Split(rec, "\x00")
		if len(fields) < 5 {
			continue
		}
		ref, commit, savedAt, parent, msg := fields[0], fields[1], fields[2], fields[3], fields[4]
		tr := TrailersOf(msg)
		kind := tr["Kind"]
		if ref == "" || (kind != "save" && kind != "autosave") {
			continue
		}
		base := ""
		if p := strings.Fields(parent); len(p) > 0 {
			base = p[0]
		}
		var simPtr *int64
		if rawST := tr["Sim-Time"]; rawST != "" {
			if n, err := strconv.ParseInt(rawST, 10, 64); err == nil {
				simPtr = &n
			}
		}
		ver := tr["World-Version"]
		if ver == "" {
			ver = versions[base]
		}
		saves = append(saves, GameSave{
			Ref:           ref,
			Commit:        commit,
			Base:          base,
			Name:          tr["Name"],
			Kind:          kind,
			SavedAt:       savedAt,
			SimTime:       simPtr,
			Version:       ver,
			Branch:        tr["Branch"],
			KazusaVersion: tr["Kazusa-Version"],
		})
	}
	return saves
}

func saveRequestPath(worldDir string) string {
	return filepath.Join(worldDir, ".state", "kazusa", "save-request.json")
}

func IsRequestRunning(req *SaveRequest) bool {
	return req != nil && req.Phase != "done" && req.Phase != "failed"
}

func ReadSaveRequest(worldDir string) *SaveRequest {
	raw, err := os.ReadFile(saveRequestPath(worldDir))
	if err != nil {
		return nil
	}
	var req SaveRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil
	}
	return &req
}

func WriteSaveRequest(worldDir string, req SaveRequest) error {
	p := saveRequestPath(worldDir)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// StageSaveRequest mirrors `stageRequest` in `world/saves.ts`.
func StageSaveRequest(git GitBinary, worldDir, op, name, ref string) (SaveRequest, error) {
	if IsRequestRunning(ReadSaveRequest(worldDir)) {
		return SaveRequest{}, fmt.Errorf("The world is already saving or loading.")
	}
	req := SaveRequest{
		ID:    uuid.NewString(),
		Op:    op,
		Phase: "waiting",
		At:    time.Now().UnixMilli(),
	}
	if op == "load" {
		var found *GameSave
		for _, s := range ListSaves(git, worldDir) {
			if s.Ref == ref {
				cp := s
				found = &cp
				break
			}
		}
		if found == nil {
			return SaveRequest{}, fmt.Errorf("That save is gone.")
		}
		req.Name = found.Name
		req.Ref = found.Ref
	} else {
		if IsUpdating(worldDir) {
			return SaveRequest{}, fmt.Errorf("A world update is still open. Finish it, or load a save, first.")
		}
		req.Name = strings.TrimSpace(reMultiWS.ReplaceAllString(name, " "))
		req.Ref = ref
	}
	if err := WriteSaveRequest(worldDir, req); err != nil {
		return SaveRequest{}, err
	}
	return req, nil
}

// StageBeforeUpdate mirrors `stageRequest(..., { op: "save", beforeUpdate: true })` (`world/saves.ts`).
func StageBeforeUpdate(git GitBinary, worldDir, targetVersion string) (SaveRequest, error) {
	label := "Before update"
	if strings.TrimSpace(targetVersion) != "" {
		label = "Before update to " + strings.TrimSpace(targetVersion)
	}
	req, err := StageSaveRequest(git, worldDir, "save", label, RefBeforeUpdate)
	if err != nil {
		return SaveRequest{}, err
	}
	req.Kind = "autosave"
	_ = WriteSaveRequest(worldDir, req)
	return req, nil
}

// WentOverADay mirrors `wentOverADay` in kazusa-ref `world/saves.ts:266-273`:
// true if the character's workspace contains at least one day page under `wiki/days/*.md`
// or session transcripts under `.state/agents/<id>/sessions/*.jsonl`.
func WentOverADay(workspace string) bool {
	return WentOverADayWithSleepRuns(workspace, 0)
}

// WentOverADayWithSleepRuns also considers persisted `sleep_runs` counts from SQLite.
func WentOverADayWithSleepRuns(workspace string, sleepRuns int) bool {
	if sleepRuns > 0 {
		return true
	}
	if workspace == "" {
		return false
	}
	if entries, err := os.ReadDir(filepath.Join(workspace, "wiki", "days")); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				return true
			}
		}
	}
	// Check sibling `.state/agents/<id>/sessions/*.jsonl` when workspace is `<worldDir>/workspaces/<id>`.
	id := filepath.Base(workspace)
	worldDir := filepath.Dir(filepath.Dir(workspace))
	if entries, err := os.ReadDir(filepath.Join(worldDir, ".state", "agents", id, "sessions")); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
				return true
			}
		}
	}
	return false
}
