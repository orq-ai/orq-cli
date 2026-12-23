package commands

import (
	"os/exec"
	"strings"
	"testing"
)

func TestThreadsGitStatusReportIsOnStdout(t *testing.T) {
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	var stdout, stderr strings.Builder
	t.Cleanup(atTerminal(t, &stdout, &stderr))

	c := NewThreadsCommand()
	c.SetArgs([]string{"git", "status", "--repo", repo})
	if err := c.Execute(); err != nil {
		t.Fatalf("threads git status: %v", err)
	}
	if !strings.Contains(stdout.String(), "hooks directory:") || stderr.String() != "" {
		t.Errorf("stdout = %q, stderr = %q, want the report on stdout alone", stdout.String(), stderr.String())
	}
}
