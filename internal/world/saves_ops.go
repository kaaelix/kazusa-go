package world

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

var (
	worldTrackedParts = []string{"package.json", "shared", "workspaces"}
	sqliteLogSuffixes = []string{"-wal", "-shm", "-journal", ""}
	reHandMergeFile   = regexp.MustCompile(`^(?:rebase-.+|sequencer|(?:MERGE|CHERRY_PICK|REVERT)_HEAD)$`)
	reLooseSize       = regexp.MustCompile(`(?m)^size: (\d+)$`)
	machineScopes     = []struct {
		what  string
		table string
		where string
	}{
		{what: "provider keys and machine state", table: "config_machine_state", where: "1"},
		{
			what:  "model, context and provider settings",
			table: "plugin_state_entries",
			where: "plugin_id = 'kazusa' AND namespace IN ('@retained.models', '@retained.embedding', '@retained.contextSettings', '@retained.providerSettings')",
		},
		{
			what:  "Discord links and each person's own settings",
			table: "plugin_state_entries",
			where: "plugin_id = 'kazusa' AND namespace IN ('@retained.bridges', '@retained.userSettings')",
		},
	}
)

const sharedStateDBRel = ".state/state/openclaw.sqlite"

func runGitWithIndex(g GitBinary, dir, indexPath string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command(g.Binary, args...)
	cmd.Dir = dir
	env := append(append([]string(nil), g.Env...),
		"GIT_DIR="+filepath.Join(dir, ".git"),
		"GIT_WORK_TREE="+dir,
		"GIT_LITERAL_PATHSPECS=1",
	)
	if indexPath != "" {
		env = append(env, "GIT_INDEX_FILE="+indexPath)
	}
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// SettleDatabases checkpoints WAL logs into each SQLite database (`world/saves.ts`).
func SettleDatabases(worldDir string) error {
	for _, dbRel := range StateDatabases(worldDir) {
		file := filepath.Join(worldDir, filepath.FromSlash(dbRel))
		if _, err := os.Stat(file + "-wal"); err != nil {
			continue
		}
		db, err := sql.Open("sqlite", file)
		if err != nil {
			return err
		}
		var busy, logPages, ckpt int
		err = db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logPages, &ckpt)
		_ = db.Close()
		if err != nil {
			return err
		}
		if busy != 0 {
			return fmt.Errorf("%s is still open elsewhere.", dbRel)
		}
	}
	return nil
}

type machineRowSet struct {
	cols []string
	rows [][]any
}

func readMachineState(worldDir string) []*machineRowSet {
	file := filepath.Join(worldDir, filepath.FromSlash(sharedStateDBRel))
	if _, err := os.Stat(file); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", "file:"+file+"?mode=ro")
	if err != nil {
		return nil
	}
	defer db.Close()
	out := make([]*machineRowSet, len(machineScopes))
	for i, ms := range machineScopes {
		rows, err := db.Query(`SELECT * FROM ` + ms.table + ` WHERE ` + ms.where)
		if err != nil {
			continue
		}
		cols, err := rows.Columns()
		if err != nil {
			_ = rows.Close()
			continue
		}
		rs := &machineRowSet{cols: cols}
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for j := range vals {
				ptrs[j] = &vals[j]
			}
			if err := rows.Scan(ptrs...); err == nil {
				rs.rows = append(rs.rows, vals)
			}
		}
		_ = rows.Close()
		out[i] = rs
	}
	return out
}

func writeMachineState(worldDir string, carried []*machineRowSet) []string {
	file := filepath.Join(worldDir, filepath.FromSlash(sharedStateDBRel))
	if carried == nil {
		return nil
	}
	if _, err := os.Stat(file); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", file)
	if err != nil {
		return nil
	}
	defer db.Close()
	var warnings []string
	for i, ms := range machineScopes {
		rs := carried[i]
		if rs == nil {
			warnings = append(warnings, fmt.Sprintf("This machine's %s couldn't be read, so the save's are back.", ms.what))
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("This machine's %s couldn't be kept, so the save's are back: %v", ms.what, err))
			continue
		}
		if _, err := tx.Exec(`DELETE FROM ` + ms.table + ` WHERE ` + ms.where); err != nil {
			_ = tx.Rollback()
			warnings = append(warnings, fmt.Sprintf("This machine's %s couldn't be kept, so the save's are back: %v", ms.what, err))
			continue
		}
		ph := make([]string, len(rs.cols))
		for j := range ph {
			ph[j] = "?"
		}
		insSQL := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, ms.table, strings.Join(rs.cols, ", "), strings.Join(ph, ", "))
		failed := false
		for _, r := range rs.rows {
			if _, err := tx.Exec(insSQL, r...); err != nil {
				_ = tx.Rollback()
				warnings = append(warnings, fmt.Sprintf("This machine's %s couldn't be kept, so the save's are back: %v", ms.what, err))
				failed = true
				break
			}
		}
		if !failed {
			if err := tx.Commit(); err != nil {
				warnings = append(warnings, fmt.Sprintf("This machine's %s couldn't be kept, so the save's are back: %v", ms.what, err))
			}
		}
	}
	return warnings
}

// SaveGameOptions mirrors options passed to `saveGame` in `world/saves.ts`.
type SaveGameOptions struct {
	Kind          string // "save" | "autosave"
	Name          string
	KazusaVersion string
	SimTime       *int64
}

// SaveGame creates an off-branch save commit under `ref` using a temporary git index.
// Mirrors `saveGame` in kazusa-ref `world/saves.ts`.
func SaveGame(git GitBinary, worldDir, ref string, opts SaveGameOptions) (string, error) {
	if !IsSaveRef(ref) {
		return "", fmt.Errorf("%s isn't a save.", ref)
	}
	if IsUpdating(worldDir) {
		return "", errors.New("A world update is still open. Finish it, or load a save, before saving.")
	}
	head := CommitOf(git, worldDir, PlayBranch)
	if head == "" {
		return "", errors.New("This world isn't standing on a release.")
	}
	if err := SettleDatabases(worldDir); err != nil {
		return "", err
	}
	name := strings.TrimSpace(reMultiWS.ReplaceAllString(opts.Name, " "))
	trailers := []string{"Kind: " + opts.Kind}
	if name != "" {
		trailers = append(trailers, "Name: "+name)
	}
	if opts.SimTime != nil {
		trailers = append(trailers, fmt.Sprintf("Sim-Time: %d", *opts.SimTime))
	}
	for _, r := range ReleasesHere(git, worldDir, "refs/tags/", "--points-at="+PlayBranch) {
		trailers = append(trailers, "World-Version: "+r.Version)
		break
	}
	trailers = append(trailers, "Branch: "+FollowedBranch)
	if opts.KazusaVersion != "" {
		trailers = append(trailers, "Kazusa-Version: "+opts.KazusaVersion)
	}

	index := filepath.Join(worldDir, ".git", "kazusa-save-index")
	_ = os.Remove(index)
	_ = os.Remove(index + ".lock")
	defer os.Remove(index)

	if _, err := runGitWithIndex(git, worldDir, index, nil, "read-tree", head); err != nil {
		return "", err
	}
	standing := map[string]bool{}
	if out, err := git.RunRepoGit(worldDir, "ls-tree", "--name-only", head); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line != "" {
				standing[line] = true
			}
		}
	}
	var parts []string
	for _, p := range worldTrackedParts {
		if standing[p] {
			parts = append(parts, p)
			continue
		}
		if _, err := os.Stat(filepath.Join(worldDir, p)); err == nil {
			parts = append(parts, p)
		}
	}
	if len(parts) > 0 {
		args := append([]string{"add", "--all", "--"}, parts...)
		if _, err := runGitWithIndex(git, worldDir, index, nil, args...); err != nil {
			return "", err
		}
	}
	var extras []string
	if _, err := os.Stat(filepath.Join(worldDir, "openclaw.json")); err == nil {
		extras = append(extras, "openclaw.json")
	}
	extras = append(extras, StateDatabases(worldDir)...)
	extras = append(extras, SentPictureFiles(worldDir)...)
	if len(extras) > 0 {
		nulList := []byte(strings.Join(extras, "\x00"))
		if _, err := runGitWithIndex(git, worldDir, index, nulList, "add", "--force", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return "", err
		}
	}
	treeRaw, err := runGitWithIndex(git, worldDir, index, nil, "write-tree")
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(string(treeRaw))
	subject := name
	if subject == "" {
		if opts.Kind == "autosave" {
			subject = "Autosave"
		} else {
			subject = "Save"
		}
	}
	msg := subject + "\n\n" + strings.Join(trailers, "\n") + "\n"
	commitRaw, err := git.RunRepoGit(worldDir, "commit-tree", tree, "-p", head, "-m", msg)
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(commitRaw))
	if _, err := git.RunRepoGit(worldDir, "update-ref", ref, commit); err != nil {
		return "", err
	}
	return commit, nil
}

// AutosaveStart mirrors `autosaveStart` in `world/saves.ts`.
func AutosaveStart(git GitBinary, worldDir, kazusaVersion string) (bool, error) {
	if CommitOf(git, worldDir, RefAutosave) != "" {
		return false, nil
	}
	for _, db := range StateDatabases(worldDir) {
		if strings.HasPrefix(db, ".state/agents/") {
			return false, nil
		}
	}
	_, err := SaveGame(git, worldDir, RefAutosave, SaveGameOptions{
		Kind:          "autosave",
		Name:          WorldStartName,
		KazusaVersion: kazusaVersion,
	})
	return err == nil, err
}

// LoadGame mirrors `loadGame` in `world/saves.ts`.
func LoadGame(git GitBinary, worldDir, ref string) ([]string, error) {
	var found *GameSave
	for _, s := range ListSaves(git, worldDir) {
		if s.Ref == ref {
			cp := s
			found = &cp
			break
		}
	}
	if found == nil {
		return nil, fmt.Errorf("There's no save %s.", ref)
	}
	head := CommitOf(git, worldDir, PlayBranch)
	if head == "" {
		return nil, errors.New("This world isn't standing on a release.")
	}
	LeaveSent(git, worldDir)
	machine := readMachineState(worldDir)
	for _, db := range StateDatabases(worldDir) {
		for _, suffix := range sqliteLogSuffixes {
			_ = os.Remove(filepath.Join(worldDir, filepath.FromSlash(db)+suffix))
		}
	}
	if _, err := git.RunRepoGit(worldDir, "read-tree", head); err != nil {
		return nil, err
	}
	var parts []string
	for _, p := range worldTrackedParts {
		if _, err := os.Stat(filepath.Join(worldDir, p)); err == nil {
			parts = append(parts, p)
		}
	}
	if len(parts) > 0 {
		args := append([]string{"clean", "-d", "--force", "--quiet", "--"}, parts...)
		if _, err := git.RunRepoGit(worldDir, args...); err != nil {
			return nil, err
		}
	}
	if _, err := git.RunRepoGit(worldDir, "read-tree", "-u", "--reset", found.Commit); err != nil {
		return nil, err
	}
	if err := StandOn(git, worldDir, found.Base); err != nil {
		return nil, err
	}
	_ = os.Remove(filepath.Join(worldDir, ".state", "kazusa", "world-update", "report.json"))
	return writeMachineState(worldDir, machine), nil
}

// DeleteSave mirrors `deleteSave` in `world/saves.ts`.
func DeleteSave(git GitBinary, worldDir, ref string) error {
	if IsRequestRunning(ReadSaveRequest(worldDir)) {
		return errors.New("The world is saving or loading. Delete once it's done.")
	}
	exists := false
	for _, s := range ListSaves(git, worldDir) {
		if s.Ref == ref {
			exists = true
			break
		}
	}
	if !exists {
		return fmt.Errorf("There's no save %s.", ref)
	}
	if _, err := git.RunRepoGit(worldDir, "update-ref", "-d", ref); err != nil {
		return err
	}
	_, _ = git.RunRepoGit(worldDir, "gc", "--prune=1.hour.ago", "--quiet")
	return nil
}

// SaveBeforeUpdate mirrors `saveBeforeUpdate` in `world/saves.ts`.
func SaveBeforeUpdate(git GitBinary, worldDir, base string) *GameSave {
	if base == "" {
		base = CommitOf(git, worldDir, PlayBranch)
	}
	for _, s := range ListSaves(git, worldDir) {
		if s.Ref == RefBeforeUpdate && s.Base == base {
			cp := s
			return &cp
		}
	}
	return nil
}

func openByHand(worldDir string) bool {
	dirs := []string{filepath.Join(worldDir, ".git")}
	wtRoot := filepath.Join(worldDir, ".git", "worktrees")
	if entries, err := os.ReadDir(wtRoot); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				dirs = append(dirs, filepath.Join(wtRoot, e.Name()))
			}
		}
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if reHandMergeFile.MatchString(e.Name()) {
				return true
			}
		}
	}
	return false
}

func looseBytes(git GitBinary, worldDir string) int64 {
	out, err := git.RunRepoGit(worldDir, "count-objects", "-v")
	if err != nil {
		return 0
	}
	m := reLooseSize.FindStringSubmatch(string(out))
	if len(m) != 2 {
		return 0
	}
	kb, _ := strconv.ParseInt(m[1], 10, 64)
	return kb * 1024
}

// FreeReplacedSaves mirrors `freeReplacedSaves` in `world/saves.ts`.
func FreeReplacedSaves(ctx context.Context, git GitBinary, worldDir string) (freed int64, cutShort bool, err error) {
	expire := "1.hour.ago"
	if out, cErr := git.RunRepoGit(worldDir, "config", "gc.pruneExpire"); cErr == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			expire = s
		}
	}
	if expire == "never" || IsUpdating(worldDir) || openByHand(worldDir) {
		return 0, false, nil
	}
	before := looseBytes(git, worldDir)
	if err := git.StreamGit(ctx, worldDir, worldDir, []string{"rev-list", "--objects", "--all", "--quiet"}, nil); err != nil {
		if ctx.Err() != nil {
			return 0, true, nil
		}
		return 0, false, err
	}
	if err := git.StreamGit(ctx, worldDir, worldDir, []string{"prune", "--expire=" + expire}, nil); err != nil {
		if ctx.Err() != nil {
			after := looseBytes(git, worldDir)
			diff := before - after
			if diff < 0 {
				diff = 0
			}
			return diff, true, nil
		}
		return 0, false, err
	}
	after := looseBytes(git, worldDir)
	if before > after {
		return before - after, false, nil
	}
	return 0, false, nil
}
