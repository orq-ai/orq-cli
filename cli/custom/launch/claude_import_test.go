package launch

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestHistoryFlags(t *testing.T) {
	opts := claudeAgent()
	args := []string{"--import-history", "first.zip", "--dry-run", "--import-history=second.zip"}
	flags, rest, err := ParseArgv(args, opts.ParseOptions())
	if err != nil || len(rest) != 0 || !flags.DryRun || !slices.Equal(flags.HistoryZips, []string{"first.zip", "second.zip"}) {
		t.Fatalf("%+v %v %v", flags, rest, err)
	}
	for _, args := range [][]string{{"--import-history"}, {"--import-history="}, {"--no-gateway", "--import-history=x.zip"}, {"--import-history=x.zip", "--", "-p", "hello"}} {
		if _, _, err := ParseArgv(args, opts.ParseOptions()); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, agent := range []string{"claude", "codex"} {
		args := []string{"--import-history=x.zip"}
		input := args
		if agent == "claude" {
			input = append([]string{"--"}, args...)
		}
		flags, rest, err := ParseArgv(input, FindAgent(agent).ParseOptions())
		if err != nil || len(flags.HistoryZips) > 0 || !slices.Equal(rest, args) {
			t.Fatalf("%s: %v %v", agent, rest, err)
		}
	}
}

func TestClaudeHistoryImport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	home := t.TempDir()
	config := filepath.Join(home, "custom")
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("ORQ_API_KEY", "private")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "private")
	binary := filepath.Join(home, "claude")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "my export.zip"), "fixture")
	write(binary, `#!/bin/sh
set -e
test "$1" = "--setting-sources="
test "$2" = "import-conversations"
test "$CLAUDE_IMPORT_CONVERSATIONS" = "1"
test "$CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC" = "1"
test -z "$ORQ_API_KEY" 2>/dev/null || exit 1
test -z "$ANTHROPIC_AUTH_TOKEN" 2>/dev/null || exit 1
if [ "$3" = --help ]; then
 echo "import-conversations --cwd --dry-run"
 exit 0
fi
test "$3" = "$HOME/my export.zip"
test "$4" = "--cwd"
if [ "$#" = 6 ]; then
 test "$6" = "--dry-run"
 test "$5" = "$CLAUDE_CONFIG_DIR"
 test "$5" != "$HOME/custom"
else
 test "$5" = "$HOME/.orq-claude-history"
 test "$CLAUDE_CONFIG_DIR" = "$HOME/custom"
fi
echo "imported: conversations=2"
echo '{"titles":["private"],"counts":{"conversations":2,"projects":1,"skipped":3}}'
`)
	for _, dry := range []bool{true, false} {
		var out bytes.Buffer
		if err := importClaudeHistory(t.Context(), binary, []string{"~/my export.zip"}, dry, &out, nil); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "private") || !strings.Contains(out.String(), "Conversations 2") || !strings.Contains(out.String(), "Skipped 3") {
			t.Fatal(out.String())
		}
		if _, err := os.Stat(filepath.Join(home, ".orq-claude-history")); os.IsNotExist(err) != dry {
			t.Fatalf("dry run %v: %v", dry, err)
		}
	}
	for _, body := range []string{"echo unsupported", "echo 'import-conversations --cwd --dry-run'", "echo 'import-conversations --cwd --dry-run'\nexit 1"} {
		write(binary, "#!/bin/sh\n"+body+"\n")
		if err := importClaudeHistory(t.Context(), binary, []string{"~/my export.zip"}, true, &bytes.Buffer{}, nil); err == nil {
			t.Fatal("expected importer failure")
		}
	}
}

func TestHistoryOfferStaysOpenUntilImported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "custom"))
	binary := filepath.Join(home, "claude")
	zip := filepath.Join(home, "export.zip")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(zip, "fixture")
	const help = "#!/bin/sh\nif [ \"$3\" = --help ]; then echo 'import-conversations --cwd --dry-run'; exit 0; fi\n"

	done := 0
	offer := HistoryOffer{Zip: zip, Done: func() { done++ }}
	var enabled []bool
	hooks := Hooks{
		OfferClaudeHistory: func() HistoryOffer { return offer },
		DesktopTarget: func(_, enable bool) (*DesktopStore, error) {
			enabled = append(enabled, enable)
			return nil, errors.New("quit Claude Desktop before importing chats")
		},
	}
	run := func() string {
		var out bytes.Buffer
		hooks.runHistoryOffer(binary, &out)
		return out.String()
	}

	write(binary, help+"exit 1\n")
	if out := run(); done != 0 || !strings.Contains(out, "Warning:") {
		t.Fatalf("failed import closed the offer: %d %q", done, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".orq-claude-history")); !os.IsNotExist(err) {
		t.Fatalf("failed import left the directory that suppresses the offer: %v", err)
	}

	write(binary, help+"echo partial > \"$5/project.md\"\necho '{\"counts\":{\"conversations\":1,\"fileEditsFailed\":1}}'\n")
	if out := run(); done != 0 || !strings.Contains(out, "failed file edits") || !strings.Contains(out, "--import-history \""+zip+"\"") {
		t.Fatalf("partial import gave no retry command: %d %q", done, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".orq-claude-history", "project.md")); err != nil {
		t.Fatalf("partial import lost its files: %v", err)
	}

	offer.Desktop = true
	for _, enable := range []bool{false, true} {
		offer.EnableDesktopImport = enable
		if out := run(); done != 0 || !strings.Contains(out, "quit Claude Desktop") {
			t.Fatalf("failed Desktop import closed the offer: %d %q", done, out)
		}
	}
	if !slices.Equal(enabled, []bool{false, true}) {
		t.Fatalf("consent not passed through: %v", enabled)
	}

	offer.Desktop = false
	write(binary, help+"echo '{\"counts\":{\"conversations\":1}}'\n")
	if out := run(); done != 1 || out != "" {
		t.Fatalf("successful import left the offer open: %d %q", done, out)
	}
}
