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
// the remote's default branch when there is one, else from the repo's HEAD.
func addWorktree(repo, parent, key string) (dir, base string, err error) {
	ref := "HEAD"
	if _, err := git(repo, "remote", "get-url", "origin"); err == nil {
		if _, err := git(repo, "fetch", "--quiet", "origin"); err != nil {
			return "", "", err
		}
		if _, err := git(repo, "rev-parse", "--verify", "--quiet", "origin/HEAD"); err == nil {
			ref = "origin/HEAD"
		}
	}
	if base, err = git(repo, "rev-parse", ref); err != nil {
		return "", "", err
	}
	dir = filepath.Join(parent, fmt.Sprintf("%s-%d", filepath.Base(key), time.Now().UnixNano()))
	_, err = git(repo, "worktree", "add", "--quiet", "--detach", dir, base)
	return dir, base, err
}

// removeWorktree deletes a finished item's worktree unless that would lose
// work: uncommitted files (git itself refuses) or commits on no branch. It
// reports why the worktree was kept, or nil once it is gone.
func removeWorktree(repo, dir, base string) error {
	head, err := git(dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if head != base {
		on, err := git(dir, "branch", "--all", "--contains", head, "--format=%(refname)")
		if err != nil {
			return err
		}
		if !strings.Contains(on, "refs/") {
			return fmt.Errorf("it has commits on no branch")
		}
	}
	_, err = git(repo, "worktree", "remove", dir)
	return err
}
