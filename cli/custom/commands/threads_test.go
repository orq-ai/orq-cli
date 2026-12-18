package commands

import (
	"os/exec"
	"strings"
	"testing"

	bartolocli "github.com/orq-ai/bartolo/cli"
)

func TestThreadsGitStatusReportIsOnStdout(t *testing.T) {
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	var stdout, stderr strings.Builder
	prevOut, prevErr, prevHuman := bartolocli.Stdout, bartolocli.Stderr, humanOutput
	bartolocli.Stdout, bartolocli.Stderr, humanOutput = &stdout, &stderr, func() bool { return true }
	t.Cleanup(func() { bartolocli.Stdout, bartolocli.Stderr, humanOutput = prevOut, prevErr, prevHuman })

	c := NewThreadsCommand()
	c.SetArgs([]string{"git", "status", "--repo", repo})
	if err := c.Execute(); err != nil {
		t.Fatalf("threads git status: %v", err)
	}
	if !strings.Contains(stdout.String(), "hooks directory:") || stderr.String() != "" {
		t.Errorf("stdout = %q, stderr = %q, want the report on stdout alone", stdout.String(), stderr.String())
	}
}
