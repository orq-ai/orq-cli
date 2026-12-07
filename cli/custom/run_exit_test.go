package custom

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// run.go must route the top-level error through bartolo's exit-code mapping, so
// a usage error (bad flag value, unknown command) exits 2 and a genuine request
// failure exits 1 — the distinction scripts branch on. Pins RES-1502 so a future
// run.go edit cannot flatten usage errors back to 1.
func TestExitCodeUsageVsFailure(t *testing.T) {
	bin := buildOrqBinary(t)
	home := t.TempDir()

	exitCodeOf := func(t *testing.T, env []string, args ...string) int {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		err := cmd.Run()
		if err == nil {
			return 0
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		t.Fatalf("running %v: %v", args, err)
		return -1
	}

	noAuth := append(os.Environ(), "HOME="+home, "ORQ_API_KEY=", "ORQ_TOKEN=", "ORQ_AUTHORIZATION=", "ORQ_PROFILE=")

	// Usage errors -> 2. A bad --from value fails bartolo's local validation
	// before any request (the ExecuteContextC path), and an unknown command is
	// cobra's own usage error.
	if code := exitCodeOf(t, noAuth, "traces", "search", "--from", "banana", "--to", "now"); code != 2 {
		t.Errorf("bad --from value exit = %d, want 2 (usage error)", code)
	}
	if code := exitCodeOf(t, noAuth, "definitely-not-a-real-command"); code != 2 {
		t.Errorf("unknown command exit = %d, want 2 (usage error)", code)
	}
	// A destructive command without --force in a non-interactive shell is
	// refused before any request (a *UsageError), so it exits 2. This is the
	// RES-1502 acceptance path most likely to regress, since it depends on the
	// refusal staying a usage error rather than a plain failure.
	if code := exitCodeOf(t, noAuth, "datasets", "delete", "abc", "--no-input"); code != 2 {
		t.Errorf("destructive delete without --force exit = %d, want 2 (usage error)", code)
	}
	// A group command with an unknown subcommand is caught by the unknownSubcommand
	// check in Run, a different exit site than the main execute path above. Pins it
	// so that site cannot regress to exit 1 unnoticed.
	if code := exitCodeOf(t, noAuth, "traces", "bogus"); code != 2 {
		t.Errorf("unknown group subcommand exit = %d, want 2 (usage error)", code)
	}
	// A wrong argument count is caught by the command's Args validator, which
	// improveArgErrors wraps. Missing and extra positionals both exit 2.
	if code := exitCodeOf(t, noAuth, "traces", "list-spans"); code != 2 {
		t.Errorf("missing positional exit = %d, want 2 (usage error)", code)
	}
	if code := exitCodeOf(t, noAuth, "version", "extra"); code != 2 {
		t.Errorf("extra positional exit = %d, want 2 (usage error)", code)
	}
	// A command with no Args validator of its own gets cobra.NoArgs from
	// rejectUnexpectedArgs, so it refuses a stray positional too (RES-2030).
	if code := exitCodeOf(t, noAuth, "doctor", "extra"); code != 2 {
		t.Errorf("doctor with extra positional exit = %d, want 2 (usage error)", code)
	}
	// Passthroughs are exempt: launch's help still renders, and an agent
	// subcommand's -h reaches launch's own parser rather than cobra's NoArgs.
	if code := exitCodeOf(t, noAuth, "launch", "--help"); code != 0 {
		t.Errorf("launch --help exit = %d, want 0", code)
	}
	if code := exitCodeOf(t, noAuth, "launch", "claude", "--help"); code != 0 {
		t.Errorf("launch claude --help exit = %d, want 0", code)
	}
	// A malformed global flag typed before a passthrough command (launch/orqi) is
	// parsed by the PersistentFlags().Parse branch in Run, before the command runs,
	// the third exit site.
	if code := exitCodeOf(t, noAuth, "--no-input=notabool", "launch", "echo", "hi"); code != 2 {
		t.Errorf("bad global flag before launch exit = %d, want 2 (usage error)", code)
	}

	// A genuine request failure (dead server, with a key so it skips the session
	// and calls the API) stays 1 — not flattened into the usage code.
	dead := append(os.Environ(), "HOME="+home, "ORQ_API_KEY=sk-dummy",
		"ORQ_SERVER=http://127.0.0.1:1", "ORQ_TOKEN=", "ORQ_AUTHORIZATION=", "ORQ_PROFILE=")
	if code := exitCodeOf(t, dead, "-o", "json", "projects", "list"); code != 1 {
		t.Errorf("connection-refused exit = %d, want 1 (request failure)", code)
	}
}

// orq runs Root.ExecuteContextC itself, not bartolo's ExecuteContext, so a
// usage error's own usage block is never printed: the usage line improveArgErrors
// appends is the only one. Pins that, and that nothing leaks to stdout.
func TestArityErrorPrintsUsageOnce(t *testing.T) {
	bin := buildOrqBinary(t)
	for _, args := range [][]string{
		{"traces", "list-spans"},
		{"doctor", "extra"},
	} {
		cmd := exec.Command(bin, args...)
		// A text format: off a terminal the default is JSON, whose error has no usage block.
		cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "ORQ_API_KEY=", "ORQ_TOKEN=", "ORQ_AUTHORIZATION=", "ORQ_PROFILE=", "ORQ_OUTPUT_FORMAT=toon")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		_ = cmd.Run()
		if n := strings.Count(stderr.String(), "Usage:"); n != 1 {
			t.Errorf("%v: stderr has %d usage blocks, want 1:\n%s", args, n, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Errorf("%v: stdout = %q, want empty", args, stdout.String())
		}
	}
}
