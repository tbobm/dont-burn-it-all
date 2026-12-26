package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// testRepo is a clone whose checkout sits on a dirty side branch.
func testRepo(t *testing.T) string {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_SYSTEM": os.DevNull,
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com",
	} {
		t.Setenv(k, v)
	}
	root := t.TempDir()
	up, repo := filepath.Join(root, "up"), filepath.Join(root, "repo")
	mustGit(t, root, "init", "--quiet", "-b", "main", up)
	mustGit(t, up, "commit", "--quiet", "--allow-empty", "-m", "one")
	mustGit(t, root, "clone", "--quiet", up, repo)
	mustGit(t, up, "commit", "--quiet", "--allow-empty", "-m", "two")
	mustGit(t, repo, "switch", "--quiet", "-c", "mine")
	if err := os.WriteFile(filepath.Join(repo, "wip"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestWorktreeLifecycle(t *testing.T) {
	repo, parent := testRepo(t), t.TempDir()
	add := func() (string, string) {
		dir, base, err := addWorktree(repo, parent, "DEMO-1")
		if err != nil {
			t.Fatal(err)
		}
		return dir, base
	}

	dir, base := add()
	if got := mustGit(t, dir, "log", "-1", "--format=%s"); got != "two" {
		t.Fatalf("started from %q, want the remote's latest commit", got)
	}
	if err := removeWorktree(repo, dir, base); err != nil || fileExists(dir) {
		t.Fatalf("an untouched worktree should go: %v", err)
	}

	dir, base = add()
	mustGit(t, dir, "switch", "--quiet", "-c", "claude/DEMO-1-x")
	mustGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "work")
	if err := removeWorktree(repo, dir, base); err != nil || fileExists(dir) {
		t.Fatalf("work on a branch survives the worktree, so it should go: %v", err)
	}
	mustGit(t, repo, "rev-parse", "--verify", "claude/DEMO-1-x")

	dir, base = add()
	mustGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "loose")
	if err := removeWorktree(repo, dir, base); err == nil || !fileExists(dir) {
		t.Fatal("commits on no branch must be kept")
	}

	dir, base = add()
	if err := os.WriteFile(filepath.Join(dir, "new"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeWorktree(repo, dir, base); err == nil || !fileExists(dir) {
		t.Fatal("uncommitted files must be kept")
	}
}

// Each case is work that a plain check misses and a removal would destroy.
func TestRemoveWorktreeKeepsHiddenWork(t *testing.T) {
	repo, parent := testRepo(t), t.TempDir()
	write := func(path string) {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, work := range map[string]func(dir string){
		"commit made after detaching from a branch": func(dir string) {
			mustGit(t, dir, "switch", "--quiet", "-c", "claude/detached")
			mustGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "a")
			mustGit(t, dir, "checkout", "--quiet", "--detach", "claude/detached")
			mustGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "b")
		},
		"untracked file hidden by the user's config": func(dir string) {
			mustGit(t, repo, "config", "status.showUntrackedFiles", "no")
			write(filepath.Join(dir, "new"))
		},
		"nested worktree under an ignored path": func(dir string) {
			if err := os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte("nested/\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			mustGit(t, dir, "worktree", "add", "--quiet", "--detach", filepath.Join(dir, "nested", "wt"))
			write(filepath.Join(dir, "nested", "wt", "new"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, base, err := addWorktree(repo, parent, "DEMO-1")
			if err != nil {
				t.Fatal(err)
			}
			work(dir)
			if err := removeWorktree(repo, dir, base); err == nil || !fileExists(dir) {
				t.Fatal("the worktree was removed and the work lost")
			}
		})
	}
}

func TestAddWorktreeNeedsTheRemoteDefaultBranch(t *testing.T) {
	repo := testRepo(t)
	mustGit(t, repo, "config", "remote.origin.followRemoteHEAD", "never")
	mustGit(t, repo, "remote", "set-head", "origin", "--delete")
	if _, _, err := addWorktree(repo, t.TempDir(), "DEMO-1"); err == nil || !strings.Contains(err.Error(), "set-head") {
		t.Fatalf("starting from the user's own HEAD would leak their commits: %v", err)
	}
}

func TestImplementRunsInAWorktree(t *testing.T) {
	repo := testRepo(t)
	// The fake session reports its directory and whether the prompt names it.
	pc, uc, store := fakeClaude(t, `case "$2" in *"$(pwd -P)"*) in=yes;; *) in=no;; esac
echo "{\"result\":\"GUESS: $(pwd -P) $in\"}"`+"\n")
	pc.Mode, pc.Run.Repo, pc.Run.Workdir = modeImplement, repo, repo
	// macOS temp dirs are symlinks; resolve so the prompt and pwd -P agree.
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	worktrees := filepath.Join(home, ".burn", "worktrees")

	d, err := processItems(pc, uc, store, "q", []WorkItem{{Key: "DEMO-1"}}, 0, "")
	if err != nil || len(d.Items) != 1 || len(d.Items[0].Guesses) != 1 {
		t.Fatalf("got %+v, %v", d.Items, err)
	}
	got := d.Items[0].Guesses[0]
	if !strings.HasPrefix(got, filepath.Join(worktrees, "DEMO-1-")) || !strings.HasSuffix(got, " yes") {
		t.Fatalf("session ran in %q", got)
	}
	if left, _ := os.ReadDir(worktrees); len(left) != 0 {
		t.Fatalf("worktree left behind: %v", left)
	}
}

func TestKeptWorktreeIsInTheDigest(t *testing.T) {
	repo := testRepo(t)
	pc, uc, store := fakeClaude(t, "touch unsaved\necho '{\"result\":\"SUMMARY: x\"}'\n")
	pc.Mode, pc.Run.Repo, pc.Run.Workdir = modeImplement, repo, repo
	t.Setenv("HOME", t.TempDir())
	d, err := processItems(pc, uc, store, "q", []WorkItem{{Key: "DEMO-1"}}, 0, "")
	if err != nil || !strings.Contains(formatDigest(d), "- DEMO-1: unsaved work kept in ") {
		t.Fatalf("got %+v, %v", d.Items, err)
	}
}
