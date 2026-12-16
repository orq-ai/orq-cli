package launch

import (
	"bytes"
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
