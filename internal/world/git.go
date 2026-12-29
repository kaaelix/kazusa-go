package world

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var guardedGitEnv = regexp.MustCompile(`(?i)^(GIT_.*|EDITOR|VISUAL|PAGER|PREFIX|SSH_ASKPASS)$`)

type GitBinary struct {
	Binary string
	Env    []string
}

// FindGit mirrors `findGit` in kazusa-ref `world/git.ts`: strips guarded env, disables system config & prompts.
func FindGit(root string) (GitBinary, bool) {
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || guardedGitEnv.MatchString(k) {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")

	if root != "" {
		shipped := filepath.Join(root, "git")
		if st, err := os.Stat(shipped); err == nil && st.IsDir() {
			bin := filepath.Join(shipped, "bin", "git")
			if _, err := os.Stat(bin); err == nil {
				env = append(env,
					"GIT_EXEC_PATH="+filepath.Join(shipped, "libexec", "git-core"),
					"GIT_TEMPLATE_DIR="+filepath.Join(shipped, "share", "git-core", "templates"),
				)
				return GitBinary{Binary: bin, Env: env}, true
			}
		}
	}

	cmd := exec.Command("git", "--version")
	cmd.Env = env
	if err := cmd.Run(); err != nil {
		return GitBinary{}, false
	}
	return GitBinary{Binary: "git", Env: env}, true
}

// RunRepoGit runs git pinned strictly to `dir` (so a partial `.git` never escapes to parent repos).
func (g GitBinary) RunRepoGit(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command(g.Binary, args...)
	cmd.Dir = dir
	cmd.Env = append(append([]string(nil), g.Env...),
		"GIT_DIR="+filepath.Join(dir, ".git"),
		"GIT_WORK_TREE="+dir,
		"GIT_LITERAL_PATHSPECS=1",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
