package world

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	PlayBranch    = "play"
	StarterOrigin = "https://github.com/f1yingbanana/kazusa-new-world.git"
	RefOwn        = "refs/kazusa/own/"
	RefReleased   = "refs/kazusa/released/"
	RefPublishing = "refs/kazusa/publishing"
	RefSent       = "refs/kazusa/sent"
	RefOver       = "refs/kazusa/over"
	RefIncoming   = "refs/kazusa/incoming"
	StaleLockAge  = 10 * time.Minute
)

var (
	ReleaseTagRe = regexp.MustCompile(`^v?\d+(\.\d+)*$`)
	reOriginSec  = regexp.MustCompile(`(?m)^\[remote "origin"\]`)
	reGithubRepo = regexp.MustCompile(`^(?:[a-z+]+://)?(?:[^/@]+@)?(?:www\.)?github\.com[/:]([^/]+/[^/]+?)(?:\.git)?/?$`)
)

// IsClone mirrors `isClone` in kazusa-ref `world/repo.ts`.
func IsClone(worldDir string) bool {
	raw, err := os.ReadFile(filepath.Join(worldDir, ".git", "config"))
	if err != nil {
		return false
	}
	return reOriginSec.Match(raw)
}

// ClearStaleLocks mirrors `clearStaleLocks` in `world/repo.ts`.
func ClearStaleLocks(worldDir string) {
	root := filepath.Join(worldDir, ".git")
	objDir := filepath.Join(root, "objects")
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p == objDir {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".lock") {
			if info, sErr := d.Info(); sErr == nil && time.Since(info.ModTime()) > StaleLockAge {
				_ = os.Remove(p)
			}
		}
		return nil
	})
}

// GithubRepo mirrors `githubRepo` in `world/repo.ts`.
func GithubRepo(rawURL string) string {
	m := reGithubRepo.FindStringSubmatch(rawURL)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}

// ReleasePage mirrors `releasePage` in `world/repo.ts`.
func ReleasePage(rawURL, tag string) string {
	repo := GithubRepo(rawURL)
	if repo == "" {
		return ""
	}
	return "https://github.com/" + repo + "/releases/tag/" + url.PathEscape(tag)
}

// PublicAddress mirrors `publicAddress` in `world/repo.ts`.
func PublicAddress(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil {
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		if repo := GithubRepo(u.String()); repo != "" {
			return "https://github.com/" + repo
		}
		if u.Scheme == "https" {
			return u.String()
		}
		return ""
	}
	if repo := GithubRepo(rawURL); repo != "" {
		return "https://github.com/" + repo
	}
	return ""
}

// RepoRelease mirrors `Release` in `world/repo.ts`.
type RepoRelease struct {
	Tag     string `json:"tag"`
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// DownloadedReleaseInfo mirrors `DownloadedRelease` in `world/repo.ts`.
type DownloadedReleaseInfo struct {
	RepoRelease
	Notes string `json:"notes,omitempty"`
	Date  string `json:"date,omitempty"`
	URL   string `json:"url,omitempty"`
}

// CommitOf mirrors `commitOf` in `world/repo.ts`.
func CommitOf(git GitBinary, repoDir, ref string) string {
	out, err := git.RunRepoGit(repoDir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ContainsCommit mirrors `contains` in `world/repo.ts`.
func ContainsCommit(git GitBinary, repoDir, of, ancestor string) bool {
	_, err := git.RunRepoGit(repoDir, "merge-base", "--is-ancestor", ancestor, of)
	return err == nil
}

// OriginOf mirrors `originOf` in `world/repo.ts`.
func OriginOf(git GitBinary, repoDir string) string {
	out, err := git.RunRepoGit(repoDir, "config", "remote.origin.url")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ReleasesHere mirrors `releasesHere` in `world/repo.ts`.
func ReleasesHere(git GitBinary, repoDir string, refsPrefix string, extraArgs ...string) []RepoRelease {
	args := append([]string{"for-each-ref", "--format=%(refname)%00%(objectname)%00%(*objectname)"}, extraArgs...)
	args = append(args, refsPrefix)
	raw, err := git.RunRepoGit(repoDir, args...)
	if err != nil {
		return nil
	}
	var out []RepoRelease
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\x00")
		if len(parts) < 3 {
			continue
		}
		tag := strings.TrimPrefix(parts[0], refsPrefix)
		if !ReleaseTagRe.MatchString(tag) {
			continue
		}
		commit := parts[2]
		if commit == "" {
			commit = parts[1]
		}
		out = append(out, RepoRelease{
			Tag:     tag,
			Version: strings.TrimPrefix(tag, "v"),
			Commit:  commit,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return CompareVersions(out[j].Tag, out[i].Tag) < 0
	})
	return out
}

// StandOn mirrors `standOn` in `world/repo.ts`.
func StandOn(git GitBinary, repoDir, commit string) error {
	if _, err := git.RunRepoGit(repoDir, "update-ref", "refs/heads/"+PlayBranch, commit); err != nil {
		return err
	}
	if _, err := git.RunRepoGit(repoDir, "read-tree", commit); err != nil {
		return err
	}
	LeaveSent(git, repoDir)
	return nil
}

// LeaveSent mirrors `leaveSent` in `world/repo.ts`.
func LeaveSent(git GitBinary, repoDir string) {
	for _, ref := range []string{RefPublishing, RefSent, RefOver} {
		_, _ = git.RunRepoGit(repoDir, "update-ref", "-d", ref)
	}
}

// DownloadedRelease mirrors `downloadedRelease` in `world/repo.ts:621-632`.
func DownloadedRelease(git GitBinary, repoDir string) *DownloadedReleaseInfo {
	rels := ReleasesHere(git, repoDir, RefReleased)
	if len(rels) == 0 {
		rels = ReleasesHere(git, repoDir, "refs/tags/")
	}
	if len(rels) == 0 {
		return nil
	}
	newest := rels[0]
	head := CommitOf(git, repoDir, PlayBranch)
	if head != "" && ContainsCommit(git, repoDir, head, newest.Commit) {
		return nil
	}
	info := &DownloadedReleaseInfo{RepoRelease: newest}
	if out, err := git.RunRepoGit(repoDir, "for-each-ref", "--format=%(contents)", RefReleased+newest.Tag); err == nil {
		info.Notes = strings.TrimSpace(string(out))
	}
	if info.Notes == "" {
		if out, err := git.RunRepoGit(repoDir, "tag", "-l", "--format=%(contents)", newest.Tag); err == nil {
			info.Notes = strings.TrimSpace(string(out))
		}
	}
	if out, err := git.RunRepoGit(repoDir, "log", "-1", "--format=%cI", newest.Commit); err == nil {
		info.Date = strings.TrimSpace(string(out))
	}
	if origin := OriginOf(git, repoDir); origin != "" {
		info.URL = ReleasePage(origin, newest.Tag)
	}
	return info
}

// VersionOf mirrors `versionOf` in `world/repo.ts:635-644`.
func VersionOf(git GitBinary, repoDir string) string {
	if rels := ReleasesHere(git, repoDir, RefReleased, "--points-at="+PlayBranch); len(rels) > 0 {
		return rels[0].Version
	}
	if out, err := git.RunRepoGit(repoDir, "describe", "--tags", "--exact-match", PlayBranch); err == nil {
		tag := strings.TrimSpace(string(out))
		if ReleaseTagRe.MatchString(tag) {
			return strings.TrimPrefix(tag, "v")
		}
	}
	return ""
}
