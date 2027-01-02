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
			what:  "model, context, simulation and provider settings",
			table: "plugin_state_entries",
			where: "plugin_id = 'kazusa' AND namespace IN ('@retained.models', '@retained.embedding', '@retained.contextSettings', '@retained.simulationSettings', '@retained.providerSettings')",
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
	// DataDir optionally snapshots kazusa-go's standalone SQLite data dir (e.g. `kazusa.sqlite`, `messaging_v4.sqlite`,
	// `decisions.sqlite`, `memory_index.sqlite`, `messages.sqlite`, and `.state/kazusa/sent-pictures`) alongside the world.
	DataDir string
}

// EnsureWorldGitBase ensures `worldDir` is a git repo with an initial commit on `PlayBranch`
// so `SaveGame` works even on a freshly initialized world without prior commits.
func EnsureWorldGitBase(git GitBinary, worldDir string) error {
	if _, err := os.Stat(filepath.Join(worldDir, ".git")); err != nil {
		cmd := exec.Command(git.Binary, "init", "-b", PlayBranch)
		cmd.Dir = worldDir
		cmd.Env = git.Env
		if out, ierr := cmd.CombinedOutput(); ierr != nil {
			return fmt.Errorf("git init: %w: %s", ierr, strings.TrimSpace(string(out)))
		}
	}
	if CommitOf(git, worldDir, PlayBranch) != "" {
		return nil
	}
	_, _ = git.RunRepoGit(worldDir, "config", "user.name", "Kazusa")
	_, _ = git.RunRepoGit(worldDir, "config", "user.email", "kazusa@localhost")
	var parts []string
	for _, p := range worldTrackedParts {
		if _, err := os.Stat(filepath.Join(worldDir, p)); err == nil {
			parts = append(parts, p)
		}
	}
	if len(parts) > 0 {
		args := append([]string{"add", "--all", "--"}, parts...)
		if _, err := git.RunRepoGit(worldDir, args...); err != nil {
			return err
		}
	}
	if _, err := git.RunRepoGit(worldDir, "commit", "--allow-empty", "-m", "World initial base"); err != nil {
		return err
	}
	_, _ = git.RunRepoGit(worldDir, "branch", "-M", PlayBranch)
	return nil
}

// snapshotSQLiteSafe creates a consistent point-in-time copy of a live SQLite DB using `VACUUM INTO`.
func snapshotSQLiteSafe(src, dst string) error {
	_ = os.Remove(dst)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+src+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return err
	}
	defer db.Close()
	escaped := strings.ReplaceAll(dst, "'", "''")
	if _, err := db.Exec(`VACUUM INTO '` + escaped + `'`); err != nil {
		// Fallback to raw byte copy if VACUUM INTO isn't possible (e.g. empty file).
		raw, rerr := os.ReadFile(src)
		if rerr != nil {
			return err
		}
		return os.WriteFile(dst, raw, 0o644)
	}
	return nil
}

type kazusaGoMachineSnapshot struct {
	ProviderKeys [][]any
	WorldState   map[string]string
	UserSettings string
	HasUserSet   bool
}

var kazusaGoMachineWorldKeys = []string{
	"models",
	"model_selection",
	"model_starting",
	"model_starting_console",
	"context_settings",
	"simulation_settings",
	"embedding_model",
	"provider_addresses",
	"custom_providers",
	"provider_pause_on_problem",
	"discord_bot_token",
	"discord_links",
}

func readKazusaGoMachineState(dataDir string) *kazusaGoMachineSnapshot {
	if dataDir == "" {
		return nil
	}
	file := filepath.Join(dataDir, "kazusa.sqlite")
	if _, err := os.Stat(file); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", "file:"+file+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil
	}
	defer db.Close()
	snap := &kazusaGoMachineSnapshot{WorldState: make(map[string]string)}
	if rows, err := db.Query(`SELECT provider, api_key, base_url, model FROM provider_keys`); err == nil {
		for rows.Next() {
			var p, k, u, m string
			if rows.Scan(&p, &k, &u, &m) == nil {
				snap.ProviderKeys = append(snap.ProviderKeys, []any{p, k, u, m})
			}
		}
		_ = rows.Close()
	}
	for _, wk := range kazusaGoMachineWorldKeys {
		var val string
		if db.QueryRow(`SELECT value FROM world_state WHERE key = ?`, wk).Scan(&val) == nil {
			snap.WorldState[wk] = val
		}
	}
	// Preserve `user_settings` stored in `agent_state` under `__global__` (`core/core.go:207,216`).
	var usVal string
	if db.QueryRow(`SELECT value FROM agent_state WHERE agent_id = '__global__' AND kind = 'user_settings'`).Scan(&usVal) == nil {
		snap.UserSettings = usVal
		snap.HasUserSet = true
	}
	return snap
}

func writeKazusaGoMachineStateToFile(file string, snap *kazusaGoMachineSnapshot) []string {
	if file == "" || snap == nil {
		return nil
	}
	if _, err := os.Stat(file); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", file+"?_busy_timeout=5000")
	if err != nil {
		return []string{"Could not reopen kazusa.sqlite to restore machine keys."}
	}
	defer db.Close()
	var warnings []string
	tx, err := db.Begin()
	if err != nil {
		return []string{"Could not preserve machine keys/settings: " + err.Error()}
	}
	if _, err := tx.Exec(`DELETE FROM provider_keys`); err == nil {
		for _, r := range snap.ProviderKeys {
			_, _ = tx.Exec(`INSERT OR REPLACE INTO provider_keys (provider, api_key, base_url, model) VALUES (?, ?, ?, ?)`, r...)
		}
	} else {
		warnings = append(warnings, "Could not preserve provider keys.")
	}
	for _, wk := range kazusaGoMachineWorldKeys {
		if val, ok := snap.WorldState[wk]; ok {
			_, _ = tx.Exec(`INSERT OR REPLACE INTO world_state (key, value) VALUES (?, ?)`, wk, val)
		}
	}
	if snap.HasUserSet {
		_, _ = tx.Exec(`INSERT OR REPLACE INTO agent_state (agent_id, kind, value) VALUES ('__global__', 'user_settings', ?)`, snap.UserSettings)
	}
	if err := tx.Commit(); err != nil {
		warnings = append(warnings, "Could not commit preserved machine state: "+err.Error())
	}
	return warnings
}

// SaveGame creates an off-branch save commit under `ref` using a temporary git index.
// Mirrors `saveGame` in kazusa-ref `world/saves.ts`, and additionally snapshots standalone `DataDir`
// SQLite databases + sent pictures when `opts.DataDir` is set.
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
	if opts.DataDir == "" {
		if err := SettleDatabases(worldDir); err != nil {
			return "", err
		}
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
	// Stage standalone kazusa-go SQLite databases & sent-pictures into temporary `.state/kazusa-go/` for git tree snapshot.
	var tempStageDir string
	if opts.DataDir != "" && filepath.Clean(opts.DataDir) != filepath.Clean(worldDir) {
		tempStageDir = filepath.Join(worldDir, ".state", "kazusa-go")
		_ = os.RemoveAll(tempStageDir)
		defer os.RemoveAll(tempStageDir)
		if entries, err := os.ReadDir(opts.DataDir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".sqlite") || e.Name() == "memory-vectors.sqlite" {
					continue
				}
				src := filepath.Join(opts.DataDir, e.Name())
				dst := filepath.Join(tempStageDir, e.Name())
				if serr := snapshotSQLiteSafe(src, dst); serr == nil {
					extras = append(extras, ".state/kazusa-go/"+e.Name())
				}
			}
		}
		picsSrc := filepath.Join(opts.DataDir, ".state", "kazusa", "sent-pictures")
		if pentries, err := os.ReadDir(picsSrc); err == nil {
			for _, pe := range pentries {
				if pe.IsDir() || strings.HasPrefix(pe.Name(), ".") {
					continue
				}
				if raw, rerr := os.ReadFile(filepath.Join(picsSrc, pe.Name())); rerr == nil {
					dst := filepath.Join(tempStageDir, "sent-pictures", pe.Name())
					if os.MkdirAll(filepath.Dir(dst), 0o755) == nil && os.WriteFile(dst, raw, 0o644) == nil {
						extras = append(extras, ".state/kazusa-go/sent-pictures/"+pe.Name())
					}
				}
			}
		}
	}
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
	return LoadGameWithDataDir(git, worldDir, "", ref)
}

// LoadGameWithDataDir restores a git save commit into `worldDir` and (when set) `dataDir`,
// preserving this machine's provider keys, model/context/provider settings, and Discord links.
func LoadGameWithDataDir(git GitBinary, worldDir, dataDir, ref string) ([]string, error) {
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
	goMachine := readKazusaGoMachineState(dataDir)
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
	warnings := writeMachineState(worldDir, machine)

	// Restore standalone kazusa-go databases & sent pictures atomically via `.tmp` rename
	// (applying preserved machine state to the temp copy BEFORE rename so live open handles never hit SQLITE_BUSY).
	stagedDir := filepath.Join(worldDir, ".state", "kazusa-go")
	if dataDir != "" && filepath.Clean(dataDir) != filepath.Clean(worldDir) {
		if entries, err := os.ReadDir(stagedDir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".sqlite") {
					continue
				}
				dst := filepath.Join(dataDir, e.Name())
				tmpDst := dst + ".restore.tmp"
				_ = os.Remove(tmpDst)
				if raw, rerr := os.ReadFile(filepath.Join(stagedDir, e.Name())); rerr == nil {
					if os.WriteFile(tmpDst, raw, 0o644) == nil {
						if e.Name() == "kazusa.sqlite" {
							warnings = append(warnings, writeKazusaGoMachineStateToFile(tmpDst, goMachine)...)
						}
						for _, suffix := range []string{"-wal", "-shm", "-journal"} {
							_ = os.Remove(dst + suffix)
						}
						_ = os.Rename(tmpDst, dst)
					}
				}
			}
		}
		stagedPics := filepath.Join(stagedDir, "sent-pictures")
		if pentries, err := os.ReadDir(stagedPics); err == nil {
			dstPics := filepath.Join(dataDir, ".state", "kazusa", "sent-pictures")
			_ = os.MkdirAll(dstPics, 0o755)
			for _, pe := range pentries {
				if pe.IsDir() {
					continue
				}
				if raw, rerr := os.ReadFile(filepath.Join(stagedPics, pe.Name())); rerr == nil {
					_ = os.WriteFile(filepath.Join(dstPics, pe.Name()), raw, 0o644)
				}
			}
		}
		_ = os.RemoveAll(stagedDir)
	}
	return warnings, nil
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
