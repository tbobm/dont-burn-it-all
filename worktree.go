package main

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// git runs one git command in dir and returns its trimmed output.
func git(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, text)
	}
	return text, nil
}

// addWorktree checks out a fresh worktree of repo under parent for one item, so
// an unattended session never works in the user's own checkout. It starts from
// the remote's default branch, or from the repo's HEAD when it has no remote.
func addWorktree(repo, parent, key string) (dir, base string, err error) {
	ref := "HEAD"
	if _, err := git(repo, "remote", "get-url", "origin"); err == nil {
		if _, err := git(repo, "fetch", "--quiet", "origin"); err != nil {
			return "", "", err
		}
		// Falling back to HEAD here would put the user's own unpushed commits
		// into the pull request.
		if _, err := git(repo, "rev-parse", "--verify", "--quiet", "origin/HEAD"); err != nil {
			return "", "", fmt.Errorf("origin's default branch is unknown; run: git -C %s remote set-head origin -a", repo)
		}
		ref = "origin/HEAD"
	}
	if base, err = git(repo, "rev-parse", ref); err != nil {
		return "", "", err
	}
	dir = filepath.Join(parent, fmt.Sprintf("%s-%d", filepath.Base(key), time.Now().UnixNano()))
	_, err = git(repo, "worktree", "add", "--quiet", "--detach", dir, base)
	return dir, base, err
}

// removeWorktree deletes a finished item's worktree unless that would lose
// work: uncommitted files (git itself refuses), commits on no branch, or another
// worktree inside it. Gitignored files go with it. It reports why the worktree
// was kept, or nil once it is gone.
func removeWorktree(repo, dir, base string) error {
	loose, err := git(dir, "rev-list", "--max-count=1", "HEAD", "^"+base, "--not", "--branches", "--remotes")
	if err != nil {
		return err
	}
	if loose != "" {
		return fmt.Errorf("it has commits on no branch")
	}
	top, err := git(dir, "rev-parse", "--show-toplevel") // symlinks resolved, as in the list
	if err != nil {
		return err
	}
	all, err := git(repo, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	if strings.Contains(all, "worktree "+top+"/") {
		return fmt.Errorf("it has another worktree inside it")
	}
	// The user's config may hide untracked files, which git would then delete.
	_, err = git(repo, "-c", "status.showUntrackedFiles=normal", "worktree", "remove", dir)
	return err
}
