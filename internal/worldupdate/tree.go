package worldupdate

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/world"
)

func runGit(repoDir string, args []string, stdin []byte) ([]byte, error) {
	gb, ok := world.FindGit(repoDir)
	if !ok {
		return nil, fmt.Errorf("git not found")
	}
	cmd := exec.Command(gb.Binary, args...)
	cmd.Dir = repoDir
	cmd.Env = append(append([]string(nil), gb.Env...),
		"GIT_DIR="+filepath.Join(repoDir, ".git"),
		"GIT_WORK_TREE="+repoDir,
		"GIT_LITERAL_PATHSPECS=1",
	)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

var (
	reWorldFile = regexp.MustCompile(`^(shared|workspaces)/|^package\.json$`)
	reSkipped   = regexp.MustCompile(`(^|/)\.DS_Store$|\.tmp$`)
	reTextExt   = regexp.MustCompile(`\.(md|json|txt)$`)
)

// Tree abstracts one side of a world update (a folder or a git commit).
type Tree interface {
	IDs() map[string]string
	Text(file string) (string, bool)
	Copy(files []string, liveDir string) error
}

// BlobID matches git's blob SHA-1 id (`world.BlobID`).
func BlobID(data []byte) string { return world.BlobID(data) }

// FilesOf returns sorted world-relative paths (`shared/`, `workspaces/`, `package.json`).
func FilesOf(root string) []string {
	var out []string
	for _, part := range []string{"shared", "workspaces"} {
		base := filepath.Join(root, part)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.Name() == ".DS_Store" || strings.HasSuffix(d.Name(), ".tmp") {
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			if !d.IsDir() {
				rel, err := filepath.Rel(root, p)
				if err == nil {
					out = append(out, filepath.ToSlash(rel))
				}
			}
			return nil
		})
	}
	if fi, err := os.Stat(filepath.Join(root, "package.json")); err == nil && !fi.IsDir() {
		out = append(out, "package.json")
	}
	sort.Strings(out)
	return out
}

// FolderTree wraps a directory on disk as a Tree (`folderTree` in `world-update/tree.ts`).
func FolderTree(dir string) Tree {
	ids := make(map[string]string)
	for _, f := range FilesOf(dir) {
		raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err == nil {
			ids[f] = BlobID(raw)
		}
	}
	return &folderTree{dir: dir, ids: ids}
}

type folderTree struct {
	dir string
	ids map[string]string
}

func (ft *folderTree) IDs() map[string]string { return ft.ids }

func (ft *folderTree) Text(file string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(ft.dir, filepath.FromSlash(file)))
	if err != nil {
		return "", false
	}
	return string(raw), true
}

func (ft *folderTree) Copy(files []string, liveDir string) error {
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Join(ft.dir, filepath.FromSlash(f)))
		if err != nil {
			return err
		}
		dst := filepath.Join(liveDir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// FilesAt lists a git commit's world files (`shared/`, `workspaces/`, `package.json`) with blob IDs.
func FilesAt(repoDir, commit string) (map[string]string, error) {
	out, err := runGit(repoDir, []string{"ls-tree", "-r", "-z", "--full-tree", commit}, nil)
	if err != nil {
		return nil, err
	}
	files := make(map[string]string)
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		tab := bytes.IndexByte(entry, '\t')
		if tab < 0 {
			continue
		}
		meta := strings.Split(string(entry[:tab]), " ")
		if len(meta) < 3 {
			continue
		}
		mode, typ, id := meta[0], meta[1], meta[2]
		file := string(entry[tab+1:])
		if typ != "blob" || mode == "120000" {
			continue
		}
		if strings.Contains(file, "../") || file == ".." || strings.HasSuffix(file, "/..") {
			continue
		}
		if reWorldFile.MatchString(file) && !reSkipped.MatchString(file) {
			files[file] = id
		}
	}
	return files, nil
}

// ReadBlobs reads many blobs via `git cat-file --batch`.
func ReadBlobs(repoDir string, ids []string) (map[string][]byte, error) {
	out := make(map[string][]byte)
	seen := make(map[string]bool)
	var uniq []string
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	for start := 0; start < len(uniq); start += 2000 {
		end := start + 2000
		if end > len(uniq) {
			end = len(uniq)
		}
		chunk := uniq[start:end]
		input := []byte(strings.Join(chunk, "\n") + "\n")
		batch, err := runGit(repoDir, []string{"cat-file", "--batch"}, input)
		if err != nil {
			return nil, err
		}
		at := 0
		for _, id := range chunk {
			nl := bytes.IndexByte(batch[at:], '\n')
			if nl < 0 {
				break
			}
			hdr := strings.Split(string(batch[at:at+nl]), " ")
			at += nl + 1
			if len(hdr) < 3 {
				continue
			}
			sz, err := strconv.Atoi(hdr[2])
			if err != nil || at+sz > len(batch) {
				break
			}
			cp := make([]byte, sz)
			copy(cp, batch[at:at+sz])
			out[id] = cp
			at += sz + 1
		}
	}
	return out, nil
}

// CommitTree wraps a git commit as a Tree (`commitTree` in `world-update/tree.ts`).
func CommitTree(repoDir, commit string) (Tree, error) {
	ids, err := FilesAt(repoDir, commit)
	if err != nil {
		return nil, err
	}
	return &commitTree{repoDir: repoDir, commit: commit, ids: ids}, nil
}

type commitTree struct {
	repoDir string
	commit  string
	ids     map[string]string
	texts   map[string][]byte
}

func (ct *commitTree) IDs() map[string]string { return ct.ids }

func (ct *commitTree) Text(file string) (string, bool) {
	id, ok := ct.ids[file]
	if !ok {
		return "", false
	}
	if ct.texts == nil {
		var textIDs []string
		for name, bid := range ct.ids {
			if reTextExt.MatchString(name) {
				textIDs = append(textIDs, bid)
			}
		}
		if loaded, err := ReadBlobs(ct.repoDir, textIDs); err == nil {
			ct.texts = loaded
		} else {
			ct.texts = make(map[string][]byte)
		}
	}
	if raw, ok := ct.texts[id]; ok {
		return string(raw), true
	}
	if loaded, err := ReadBlobs(ct.repoDir, []string{id}); err == nil {
		if raw, ok := loaded[id]; ok {
			ct.texts[id] = raw
			return string(raw), true
		}
	}
	return "", false
}

func (ct *commitTree) Copy(files []string, liveDir string) error {
	if len(files) == 0 {
		return nil
	}
	input := []byte(strings.Join(files, "\x00"))
	_, err := runGit(liveDir, []string{"restore", "--source=" + ct.commit, "--worktree", "--pathspec-from-file=-", "--pathspec-file-nul"}, input)
	return err
}
