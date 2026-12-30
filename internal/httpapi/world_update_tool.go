package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/world"
	"github.com/f1yingbanana/kazusa-go/internal/worldupdate"
)

func wuCapped(list []string, limit int) []string {
	if limit <= 0 {
		limit = 40
	}
	if len(list) <= limit {
		return list
	}
	out := append([]string(nil), list[:limit]...)
	return append(out, fmt.Sprintf("…and %d more", len(list)-limit))
}

func wuShort(s string, limit int) string {
	if limit <= 0 {
		limit = 400
	}
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "…"
}

func wuCommitLabel(gb world.GitBinary, repoDir, commit, version string) string {
	if version != "" {
		return version
	}
	date := ""
	if out, err := gb.RunRepoGit(repoDir, "log", "-1", "--format=%cI", commit); err == nil {
		s := strings.TrimSpace(string(out))
		if len(s) >= 10 {
			date = s[:10]
		}
	}
	short := commit
	if len(short) > 7 {
		short = short[:7]
	}
	if date != "" {
		return short + ", " + date
	}
	return short
}

func wuSummary(plan worldupdate.Plan, versions map[string]any, acts []string) map[string]any {
	counts := make(map[string]int)
	byOutcome := make(map[worldupdate.Outcome][]string)
	var orphaned []string
	hasNewOrphan := false
	for _, ch := range plan.Changes {
		counts[string(ch.Outcome)]++
		byOutcome[ch.Outcome] = append(byOutcome[ch.Outcome], ch.Path)
		if ch.Outcome == worldupdate.OutcomeOrphaned {
			orphaned = append(orphaned, fmt.Sprintf("%s: %s", ch.Path, ch.Reason))
			if !ch.BeforeThisUpdate {
				hasNewOrphan = true
			}
		}
	}
	framing := len(plan.PendingRenames) > 0 ||
		len(plan.NewCharacters) > 0 ||
		len(plan.RemovedCharacters) > 0 ||
		counts[string(worldupdate.OutcomeConflict)] > 0 ||
		counts[string(worldupdate.OutcomeRemoved)] > 0 ||
		counts[string(worldupdate.OutcomeKeptDeleted)] > 0 ||
		counts[string(worldupdate.OutcomeForgotten)] > 0 ||
		hasNewOrphan
	var ask []string
	if framing {
		ask = append(ask, "framing")
	}
	if plan.ArrangedMoved > 0 {
		ask = append(ask, "layout")
	}
	next := "Nothing here needs the user's choices: it only adds or updates files. If the user asked for this update, tell them what it brings (from `areas`) and apply; if they didn't, ask whether to. Follow the world-update skill (skills_read it now if you haven't for this update)."
	if len(ask) > 0 {
		next = fmt.Sprintf("Follow the world-update skill (skills_read it now if you haven't for this update): tell the user what this brings, ask %s in one message, save your job file, then END YOUR TURN. Never apply in the turn you ask.", strings.Join(ask, ", "))
	}
	return map[string]any{
		"version":                       versions,
		"counts":                        counts,
		"areas":                         plan.Areas,
		"changesTo":                     acts,
		"keptTheirs":                    plan.KeptTheirs,
		"arrangedPlaces":                plan.Arranged,
		"arrangedPlacesTheCreatorMoved": plan.ArrangedMoved,
		"renames":                       plan.PendingRenames,
		"newCharacters":                 plan.NewCharacters,
		"removedCharacters":             plan.RemovedCharacters,
		"conflicts":                     wuCapped(byOutcome[worldupdate.OutcomeConflict], 40),
		"orphaned":                      wuCapped(orphaned, 40),
		"keptDeleted":                   wuCapped(byOutcome[worldupdate.OutcomeKeptDeleted], 40),
		"forgotten":                     wuCapped(byOutcome[worldupdate.OutcomeForgotten], 40),
		"ask":                           ask,
		"next":                          next,
	}
}

func wuConflictView(worldDir string, rep *worldupdate.Report) map[string]any {
	currentBlob := func(file string) (string, bool) {
		raw, err := os.ReadFile(filepath.Join(worldDir, filepath.FromSlash(file)))
		if err != nil {
			return "", false
		}
		return worldupdate.BlobID(raw), true
	}
	files := make([]map[string]any, 0, len(rep.Conflicts))
	for _, c := range rep.Conflicts {
		cur, ok := currentBlob(c.Path)
		parts := make([]map[string]any, 0, len(c.Parts))
		for _, p := range c.Parts {
			pm := map[string]any{"part": p.Part}
			if p.Base != "" {
				pm["base"] = wuShort(p.Base, 400)
			}
			if p.Template != "" {
				pm["template"] = wuShort(p.Template, 400)
			}
			if p.Live != "" {
				pm["live"] = wuShort(p.Live, 400)
			}
			parts = append(parts, pm)
		}
		files = append(files, map[string]any{
			"path":             c.Path,
			"editedSinceApply": !ok || cur != c.Written,
			"parts":            parts,
		})
	}
	orphaned := make([]map[string]any, 0, len(rep.Orphaned))
	for _, o := range rep.Orphaned {
		_, exists := currentBlob(o.Path)
		orphaned = append(orphaned, map[string]any{
			"path":       o.Path,
			"reason":     o.Reason,
			"stillThere": exists,
		})
	}
	return map[string]any{
		"files":       files,
		"orphaned":    orphaned,
		"keptDeleted": rep.KeptDeleted,
		"note":        "The parts are as `apply` found them; `editedSinceApply` says whether you've changed the file since, `stillThere` whether an orphan is. Read a file's other versions in full with `show` (`version`: new or old).",
	}
}

var (
	reWUOChars = regexp.MustCompile(`/wiki/characters/`)
	reWUOConc  = regexp.MustCompile(`/wiki/concepts/`)
)

// handleWorldUpdateTool is a full 1:1 Go port of `world-update/register.ts:253-423`.
func (s *Server) handleWorldUpdateTool(_ context.Context, args map[string]any) (string, error) {
	action, _ := args["action"].(string)
	action = strings.TrimSpace(action)
	if action == "" {
		action = "check"
	}
	layout, _ := args["layout"].(string)
	if layout != "reset" {
		layout = "keep"
	}
	rehome, _ := args["rehome"].(string)
	if rehome != "all" {
		rehome = "stale"
	}
	versionParam, _ := args["version"].(string)
	if versionParam == "" {
		versionParam = "new"
	}
	worldDir := s.worldRootDir()
	if worldDir == "" {
		return "", fmt.Errorf("world directory not configured")
	}
	gb, hasGit := world.FindGit(worldDir)
	if !hasGit || !world.IsClone(worldDir) {
		return "", fmt.Errorf("This world isn't a git clone, so it can't take updates. If Kazusa says git is missing, the user needs to install it.")
	}
	requirePaused := func() error {
		speed := 0.0
		if s.clk != nil {
			speed = s.clk.Now().Speed
		} else if s.world != nil {
			if running, sp, _ := s.world.State(); running {
				speed = sp
			}
		}
		if speed != 0 {
			return fmt.Errorf("Pause the clock first (clock_set_speed 0): nobody may act while the world changes.")
		}
		return nil
	}
	open, err := worldupdate.ReadReport(worldDir)
	if err != nil {
		return "", err
	}
	playCommit := world.CommitOf(gb, worldDir, world.PlayBranch)
	cutShort := open != nil && playCommit != open.To
	fromRef := ""
	if open != nil {
		fromRef = open.From
	}
	before := world.SaveBeforeUpdate(gb, worldDir, fromRef)
	backWay := "The user made no save before the update, so there is no way back."
	if before != nil {
		backWay = fmt.Sprintf("Ask the user to load “%s”, saved %s (Saves, beside the clock): it puts everything back as it was then.", before.Name, before.SavedAt)
	}
	halfDone := "The last `apply` was cut short, so the world is half updated. `apply` again: it merges what's left."
	if before != nil {
		halfDone = "The last `apply` was cut short, so the world is half updated. " + backWay + " Or `apply` again, which merges what's left."
	}
	release := world.DownloadedRelease(gb, worldDir)

	marshal := func(v any) (string, error) {
		b, merr := json.MarshalIndent(v, "", " ")
		if merr != nil {
			return "", merr
		}
		return string(b), nil
	}

	switch action {
	case "show":
		file, _ := args["path"].(string)
		file = strings.TrimSpace(file)
		if file == "" {
			return "", fmt.Errorf("`show` needs a `path`.")
		}
		if versionParam == "update" {
			if open != nil || release == nil || playCommit == "" {
				return marshal(map[string]any{"note": "`update` previews an update not yet applied: there is none to preview."})
			}
			tmpl, err := worldupdate.CommitTree(worldDir, release.Commit)
			if err != nil {
				return "", err
			}
			stood, err := worldupdate.CommitTree(worldDir, playCommit)
			if err != nil {
				return "", err
			}
			plan := worldupdate.PlanUpdate(worldDir, tmpl, stood, layout)
			for _, ch := range plan.Changes {
				if ch.Path == file || ch.From == file {
					out := map[string]any{"path": ch.Path, "outcome": ch.Outcome}
					if ch.From != "" {
						out["from"] = ch.From
					}
					if len(ch.Conflicts) > 0 {
						out["conflicts"] = ch.Conflicts
					}
					if ch.Reason != "" {
						out["reason"] = ch.Reason
					}
					if ch.Text != nil {
						out["text"] = *ch.Text
					} else if ch.CopyFromTemplate {
						txt, _ := tmpl.Text(ch.Path)
						out["text"] = txt
					}
					return marshal(out)
				}
			}
			return marshal(map[string]any{"path": file, "note": "The update leaves this file as it is."})
		}
		commit := ""
		if versionParam == "old" {
			if open != nil && open.From != "" {
				commit = open.From
			} else {
				commit = playCommit
			}
		} else {
			if open != nil && open.To != "" {
				commit = open.To
			} else if release != nil {
				commit = release.Commit
			}
		}
		if commit == "" {
			return marshal(map[string]any{"note": fmt.Sprintf("There's no %s version to show.", versionParam)})
		}
		candidates := []string{file}
		if versionParam == "old" {
			candidates = append(candidates,
				reWUOChars.ReplaceAllString(file, "/wiki/entities/characters/"),
				reWUOConc.ReplaceAllString(file, "/wiki/entities/places/"),
				reWUOConc.ReplaceAllString(file, "/wiki/groups/"),
				reWUOConc.ReplaceAllString(file, "/wiki/entities/concepts/"),
			)
		}
		seen := make(map[string]bool)
		for _, at := range candidates {
			if seen[at] {
				continue
			}
			seen[at] = true
			if out, err := gb.RunRepoGit(worldDir, "show", commit+":"+at); err == nil {
				return marshal(map[string]any{"path": at, "version": versionParam, "text": string(out)})
			}
		}
		return marshal(map[string]any{"path": file, "note": fmt.Sprintf("The %s version has no such file.", versionParam)})

	case "conflicts":
		if open == nil {
			return marshal(map[string]any{"note": "No update is open."})
		}
		if cutShort {
			return "", fmt.Errorf("%s", halfDone)
		}
		return marshal(wuConflictView(worldDir, open))

	case "finish":
		if err := requirePaused(); err != nil {
			return "", err
		}
		if open == nil {
			return "", fmt.Errorf("No update is open to finish.")
		}
		if cutShort {
			return "", fmt.Errorf("%s", halfDone)
		}
		wikiPath := filepath.Join(worldDir, "shared", "wiki")
		problems := location.LintMap(wikiPath)
		if len(problems) > 0 {
			return marshal(map[string]any{"finished": false, "problems": problems})
		}
		// Repair stale positions matching world-update/register.ts:195-234.
		moved := make([]map[string]any, 0)
		if fresh, lerr := location.LoadWorld(wikiPath, nil); lerr == nil && fresh != nil {
			s.invalidateFullMap()
			invalidatePlacesCache()
			s.invalidateFullMemoryIndex()
			meta := s.loadWorldMeta()
			nowMS := s.currentSimMS()
			for id := range s.allRosterMap() {
				if id == meta.SystemAgent || id == "owner" || id == meta.UserID || strings.HasPrefix(id, "user:") {
					continue
				}
				home := fresh.Homes[id]
				if home == "" {
					continue
				}
				var rec location.LocationRecord
				hasRec := s.store != nil && s.store.GetAgentJSON(id, "location", &rec)
				_, hasCurPlace := fresh.Map.Places[rec.PlaceID]
				stale := !hasRec || !hasCurPlace
				if !stale && rec.Trip != nil {
					if _, ok := fresh.Map.Places[rec.Trip.To]; !ok {
						stale = true
					}
					for _, leg := range rec.Trip.Legs {
						if _, ok := fresh.Map.Places[leg.PlaceID]; !ok {
							stale = true
							break
						}
					}
				}
				if rehome == "all" || stale {
					if hasRec && rec.PlaceID == home && rec.Trip == nil {
						continue
					}
					oldPlace := ""
					if hasRec {
						if pos := location.PositionAt(rec, nowMS); pos.Kind == "at" {
							oldPlace = pos.PlaceID
						}
					}
					newRec := location.LocationRecord{PlaceID: home, Since: nowMS}
					if s.store != nil {
						_ = s.store.SetAgentJSON(id, "location", newRec)
						_ = s.store.MoveCharacter(id, home)
					}
					s.scheduleTripArrival(id, nil)
					s.onLocationMoved(id, newRec, oldPlace, nowMS)
					if s.world != nil {
						s.world.Broadcast("move", []string{id}, map[string]any{"location": home})
					}
					entry := map[string]any{"id": id, "to": home}
					if hasRec && rec.PlaceID != "" {
						entry["was"] = rec.PlaceID
					}
					moved = append(moved, entry)
				}
			}
		}
		rep, err := worldupdate.FinishUpdate(worldDir)
		if err != nil {
			return "", err
		}
		if s.world != nil {
			s.world.Broadcast("world", nil, map[string]any{"version": rep.Version})
		}
		roster := s.allRosterMap()
		unregistered := make([]string, 0)
		for _, who := range rep.NewCharacters {
			if !roster[who] {
				unregistered = append(unregistered, who)
			}
		}
		return marshal(map[string]any{
			"finished":     true,
			"version":      rep.Version,
			"note":         "The update is closed. " + backWay,
			"moved":        moved,
			"unregistered": unregistered,
		})

	case "check", "apply":
		if open != nil && !(cutShort && action == "apply") {
			if cutShort {
				return "", fmt.Errorf("%s", halfDone)
			}
			return "", fmt.Errorf("An update is open: resolve what `conflicts` lists, then `finish` it. To abandon it: %s", backWay)
		}
		if playCommit == "" {
			return "", fmt.Errorf("This world isn't standing on a release of its own.")
		}
		if release == nil {
			return marshal(map[string]any{
				"upToDate": true,
				"version":  map[string]any{"world": wuCommitLabel(gb, worldDir, playCommit, world.VersionOf(gb, worldDir))},
				"note":     "No newer release is downloaded. If the user expects one, they can download it in Settings → Updates → World.",
			})
		}
		tmpl, err := worldupdate.CommitTree(worldDir, release.Commit)
		if err != nil {
			return "", err
		}
		stood, err := worldupdate.CommitTree(worldDir, playCommit)
		if err != nil {
			return "", err
		}
		versions := map[string]any{
			"world":    wuCommitLabel(gb, worldDir, playCommit, world.VersionOf(gb, worldDir)),
			"template": wuCommitLabel(gb, worldDir, release.Commit, release.Version),
		}
		if release.Notes != "" {
			versions["notes"] = release.Notes
		}
		plan := worldupdate.PlanUpdate(worldDir, tmpl, stood, layout)
		var acts []string
		if world.ExplainedAt(gb, worldDir, release.Commit) == "" {
			acts = world.IncludesChanged(gb, worldDir, playCommit, release.Commit)
		}
		planned := wuSummary(plan, versions, acts)
		if before != nil {
			planned["saved"] = map[string]any{"name": before.Name, "at": before.SavedAt}
		} else {
			planned["saved"] = nil
			planned["note"] = "The user made no save before this update, so there will be no way back. If they want one, they save first (Saves, beside the clock)."
		}
		if action == "check" {
			return marshal(planned)
		}
		if err := requirePaused(); err != nil {
			return "", err
		}
		if _, err := worldupdate.OpenReport(worldDir, plan, layout, playCommit, release.Commit, release.Version); err != nil {
			return "", err
		}
		if err := worldupdate.ApplyUpdate(worldDir, tmpl, plan, stood); err != nil {
			return "", err
		}
		// Migrate character locations and huddles across pending place renames (`world-update/register.ts:409`).
		if len(plan.PendingRenames) > 0 && s.store != nil {
			for fromID, toID := range plan.PendingRenames {
				if fromID == "" || toID == "" || fromID == toID {
					continue
				}
				if s.msgSvc != nil {
					s.msgSvc.RenamePlace(fromID, toID)
				}
			}
			for _, id := range s.store.ListAgentIDs("location") {
				var rec location.LocationRecord
				if !s.store.GetAgentJSON(id, "location", &rec) {
					continue
				}
				changed := false
				if to, ok := plan.PendingRenames[rec.PlaceID]; ok && to != "" {
					rec.PlaceID = to
					changed = true
				}
				if rec.Trip != nil {
					if to, ok := plan.PendingRenames[rec.Trip.To]; ok && to != "" {
						rec.Trip.To = to
						changed = true
					}
					for i := range rec.Trip.Legs {
						if to, ok := plan.PendingRenames[rec.Trip.Legs[i].PlaceID]; ok && to != "" {
							rec.Trip.Legs[i].PlaceID = to
							changed = true
						}
					}
				}
				if changed {
					_ = s.store.SetAgentJSON(id, "location", rec)
					if rec.Trip == nil && rec.PlaceID != "" {
						_ = s.store.MoveCharacter(id, rec.PlaceID)
					}
				}
			}
		}
		if err := world.StandOn(gb, worldDir, release.Commit); err != nil {
			return "", err
		}
		s.invalidateFullMap()
		invalidatePlacesCache()
		s.invalidateFullMemoryIndex()
		if s.world != nil {
			s.world.Broadcast("world", nil, map[string]any{"version": release.Version})
		}
		planned["next"] = fmt.Sprintf("Resolve every conflict and orphan (`conflicts` lists them) before `finish`, then check the result and tell the user what changed. If anything goes wrong: %s", backWay)
		return marshal(planned)

	default:
		return "", fmt.Errorf("invalid world_update action %q: must be check, apply, conflicts, show, or finish", action)
	}
}
