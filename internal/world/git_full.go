package world

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// GitProgress mirrors `GitProgress` in kazusa-ref `world/git.ts`.
type GitProgress struct {
	Stage   string `json:"stage"`
	Percent int    `json:"percent"`
}

type gitStageSpec struct {
	re    *regexp.Regexp
	stage string
	from  int
	to    int
}

var (
	gitStages = []gitStageSpec{
		{re: regexp.MustCompile(`^Receiving objects`), stage: "receiving", from: 0, to: 85},
		{re: regexp.MustCompile(`^Resolving deltas`), stage: "resolving", from: 85, to: 92},
		{re: regexp.MustCompile(`^(?:Updating|Checking out) files`), stage: "updating", from: 92, to: 100},
		{re: regexp.MustCompile(`^Writing objects`), stage: "sending", from: 0, to: 100},
	}
	reGitProgress = regexp.MustCompile(`^(?:remote: )?([A-Za-z ]+):\s+(\d+)%`)
	reCloningInto = regexp.MustCompile(`^Cloning into `)
)

// WithConfig mirrors `withConfig` in kazusa-ref `world/git.ts`.
func (g GitBinary) WithConfig(cfg map[string]string) GitBinary {
	given := 0
	for _, kv := range g.Env {
		if strings.HasPrefix(kv, "GIT_CONFIG_COUNT=") {
			if n, err := strconv.Atoi(strings.TrimPrefix(kv, "GIT_CONFIG_COUNT=")); err == nil {
				given = n
			}
		}
	}
	env := make([]string, 0, len(g.Env)+len(cfg)*2+1)
	for _, kv := range g.Env {
		if !strings.HasPrefix(kv, "GIT_CONFIG_COUNT=") {
			env = append(env, kv)
		}
	}
	i := given
	for k, v := range cfg {
		env = append(env,
			"GIT_CONFIG_KEY_"+strconv.Itoa(i)+"="+k,
			"GIT_CONFIG_VALUE_"+strconv.Itoa(i)+"="+v,
		)
		i++
	}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(i))
	return GitBinary{Binary: g.Binary, Env: env}
}

// RunPlainGit runs git outside any repository (`ls-remote`, etc.).
func (g GitBinary) RunPlainGit(args ...string) ([]byte, error) {
	cmd := exec.Command(g.Binary, args...)
	cmd.Dir = os.TempDir()
	cmd.Env = g.Env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

// StreamGit mirrors `streamGit` in kazusa-ref `world/git.ts`.
func (g GitBinary) StreamGit(ctx context.Context, cwd, repo string, args []string, onProgress func(GitProgress)) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cmd := exec.CommandContext(ctx, g.Binary, args...)
	cmd.Dir = cwd
	env := append([]string(nil), g.Env...)
	if repo != "" {
		env = append(env,
			"GIT_DIR="+filepath.Join(repo, ".git"),
			"GIT_WORK_TREE="+repo,
			"GIT_LITERAL_PATHSPECS=1",
		)
	}
	cmd.Env = env
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	buf := make([]byte, 4096)
	pending := ""
	percent := 0
	var reported time.Time
	var messages []string
	processLine := func(raw string) {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return
		}
		m := reGitProgress.FindStringSubmatch(entry)
		if len(m) != 3 {
			if !reCloningInto.MatchString(entry) {
				messages = append(messages, entry)
			}
			return
		}
		done, _ := strconv.Atoi(m[2])
		stageName := "preparing"
		next := percent
		for _, st := range gitStages {
			if st.re.MatchString(m[1]) {
				stageName = st.stage
				next = st.from + ((st.to-st.from)*done+50)/100
				break
			}
		}
		if next > percent {
			percent = next
		}
		if onProgress == nil {
			return
		}
		if time.Since(reported) < 250*time.Millisecond && done != 100 {
			return
		}
		reported = time.Now()
		onProgress(GitProgress{Stage: stageName, Percent: percent})
	}
	for {
		n, rErr := stderr.Read(buf)
		if n > 0 {
			chunk := pending + string(buf[:n])
			chunk = strings.ReplaceAll(chunk, "\r", "\n")
			parts := strings.Split(chunk, "\n")
			pending = parts[len(parts)-1]
			for _, p := range parts[:len(parts)-1] {
				processLine(p)
			}
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			break
		}
	}
	processLine(pending)
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}
