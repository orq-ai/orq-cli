package launch

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinkCommitsInstallsOnceAndSaysSo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	t.Chdir(repo)

	var dry strings.Builder
	linkCommits(&dry, true)
	if !strings.Contains(dry.String(), "would install") {
		t.Fatalf("dry run said:\n%s", dry.String())
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "hooks", "post-commit")); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote a hook: %v", err)
	}

	var first strings.Builder
	linkCommits(&first, false)
	if !strings.Contains(first.String(), "installed git hooks") || !strings.Contains(first.String(), "orq threads git remove") {
		t.Fatalf("first launch said:\n%s", first.String())
	}
	var second strings.Builder
	linkCommits(&second, false)
	if second.String() != "" {
		t.Fatalf("a launch with the hooks in place should say nothing, said:\n%s", second.String())
	}
}

func TestLinkCommitsNamesSetupWhenTheRepoHasItsOwnHooks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "post-commit"), []byte("#!/bin/sh\necho mine\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	var out strings.Builder
	linkCommits(&out, false)
	if !strings.Contains(out.String(), "orq threads git setup") {
		t.Fatalf("said:\n%s", out.String())
	}
}

func TestLinkCommitsOutsideARepoIsSilent(t *testing.T) {
	t.Chdir(t.TempDir())
	var out strings.Builder
	linkCommits(&out, false)
	if out.String() != "" {
		t.Fatalf("said:\n%s", out.String())
	}
}
