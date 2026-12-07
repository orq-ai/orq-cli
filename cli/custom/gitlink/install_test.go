package gitlink

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func newRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return repo
}

func TestAutoInstallWritesHooksInARepoWithoutAny(t *testing.T) {
	repo := newRepo(t)
	report, skipped, err := AutoInstall(context.Background(), repo, "", false)
	if err != nil || skipped != "" {
		t.Fatalf("skipped=%q err=%v", skipped, err)
	}
	for _, h := range report.Hooks {
		if h.Status != StatusInstalled {
			t.Fatalf("%s: %s", h.Hook, h.Status)
		}
	}
	// A second run finds only its own blocks and changes nothing.
	report, skipped, err = AutoInstall(context.Background(), repo, "", false)
	if err != nil || skipped != "" {
		t.Fatalf("rerun skipped=%q err=%v", skipped, err)
	}
	for _, h := range report.Hooks {
		if h.Status != StatusUnchanged {
			t.Fatalf("rerun %s: %s", h.Hook, h.Status)
		}
	}
}

func TestAutoInstallLeavesTheUsersOwnHooksAlone(t *testing.T) {
	repo := newRepo(t)
	own := filepath.Join(repo, ".git", "hooks", "pre-push")
	if err := os.WriteFile(own, []byte("#!/bin/sh\nnpm test\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, skipped, err := AutoInstall(context.Background(), repo, "", false)
	if err != nil || !strings.Contains(skipped, "pre-push") {
		t.Fatalf("skipped=%q err=%v", skipped, err)
	}
	if data, _ := os.ReadFile(own); string(data) != "#!/bin/sh\nnpm test\n" {
		t.Fatalf("the user's hook changed:\n%s", data)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "hooks", "post-commit")); !os.IsNotExist(err) {
		t.Fatalf("wrote post-commit although it skipped: %v", err)
	}
}

func TestAutoInstallSkipsHuskyAndNamesIt(t *testing.T) {
	repo := newRepo(t)
	if out, err := exec.Command("git", "-C", repo, "config", "core.hooksPath", ".husky/_").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	report, skipped, err := AutoInstall(context.Background(), repo, "", false)
	if err != nil || skipped == "" || report.Manager != ManagerHusky {
		t.Fatalf("skipped=%q manager=%q err=%v", skipped, report.Manager, err)
	}
	if text := ManagerInstructions(ManagerHusky); !strings.Contains(text, ".husky/post-commit") || !strings.Contains(text, ManualLine("post-commit")) {
		t.Fatalf("husky instructions:\n%s", text)
	}
}

func TestInstallLeavesALefthookHookToLefthook(t *testing.T) {
	repo := newRepo(t)
	path := filepath.Join(repo, ".git", "hooks", "post-commit")
	generated := "#!/bin/sh\ncall_lefthook()\n{\n  lefthook run \"post-commit\" \"$@\"\n}\ncall_lefthook\n"
	if err := os.WriteFile(path, []byte(generated), 0o755); err != nil {
		t.Fatal(err)
	}
	report, err := Install(context.Background(), repo, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if report.Manager != ManagerLefthook {
		t.Fatalf("manager=%q", report.Manager)
	}
	if data, _ := os.ReadFile(path); string(data) != generated {
		t.Fatalf("edited the lefthook hook:\n%s", data)
	}
	if text := ManagerInstructions(ManagerLefthook); !strings.Contains(text, "orq hook pre-push {1}") {
		t.Fatalf("lefthook instructions:\n%s", text)
	}
}

func TestInstalledFindsTheOrqBlock(t *testing.T) {
	repo := newRepo(t)
	if _, installed := Installed(context.Background(), repo); installed {
		t.Fatal("a fresh repo reports hooks")
	}
	if _, err := Install(context.Background(), repo, "", false); err != nil {
		t.Fatal(err)
	}
	if _, installed := Installed(context.Background(), repo); !installed {
		t.Fatal("installed hooks not found")
	}
}
