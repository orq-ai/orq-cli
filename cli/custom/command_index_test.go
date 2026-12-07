package custom

import (
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"orq/cli/custom/commands"
)

func indexEntry(entries []commands.IndexEntry, path string) *commands.IndexEntry {
	for i := range entries {
		if entries[i].Path == path {
			return &entries[i]
		}
	}
	return nil
}

func indexFlag(flags []commands.IndexFlag, name string) *commands.IndexFlag {
	for i := range flags {
		if flags[i].Name == name {
			return &flags[i]
		}
	}
	return nil
}

// The index is built from the real tree: almost all of it is generated, and a
// hand-built root would prove nothing about what `orq commands` prints.
func TestCommandIndexCoversGeneratedAndCustomCommands(t *testing.T) {
	root := buildRoot(t)
	index := commands.CommandIndex(root)
	entries := index.Commands

	// Generated from openapi.yaml.
	spans := indexEntry(entries, "orq traces list-spans")
	if spans == nil {
		t.Fatal("index has no `orq traces list-spans`")
	}
	if spans.Use != "list-spans trace-id" || spans.Args != "trace-id" || !spans.Runnable || spans.Group != groupObservability {
		t.Errorf("list-spans entry = %+v", spans)
	}
	if f := indexFlag(spans.Flags, "limit"); f == nil || f.Type != "int64" {
		t.Errorf("list-spans --limit = %+v, want an int64 flag", f)
	}
	if f := indexFlag(spans.Flags, "help"); f == nil || f.Shorthand != "h" {
		t.Errorf("list-spans --help = %+v, want -h listed although the command never ran", f)
	}
	// The root's persistent flags are listed once, not on every entry.
	if f := indexFlag(spans.Flags, "output-format"); f != nil {
		t.Errorf("list-spans repeats the global --output-format: %+v", f)
	}
	if f := indexFlag(index.GlobalFlags, "output-format"); f == nil || f.Shorthand != "o" {
		t.Errorf("global_flags --output-format = %+v, want -o", f)
	}

	// Hand-written in cli/custom.
	batch := indexEntry(entries, "orq traces get-batch")
	if batch == nil {
		t.Fatal("index has no `orq traces get-batch`")
	}
	if f := indexFlag(batch.Flags, "spans"); f == nil {
		t.Error("get-batch has no --spans")
	}
	if self := indexEntry(entries, "orq commands"); self == nil || self.Group != groupUtilities {
		t.Errorf("orq commands entry = %+v, want it listed under Utilities", self)
	}

	// Parents are listed, and are not runnable.
	if traces := indexEntry(entries, "orq traces"); traces == nil || traces.Runnable {
		t.Errorf("orq traces entry = %+v, want a non-runnable parent", traces)
	}
}

func TestCommandIndexLeavesOutHiddenCommands(t *testing.T) {
	root := buildRoot(t)
	login, _, err := root.Find([]string{"login"})
	if err != nil || login == root || !login.Hidden {
		t.Fatalf("expected `orq login` to be a hidden command (got %v, %v); pick another hidden one", login, err)
	}
	entries := commands.CommandIndex(root).Commands
	for _, e := range entries {
		if e.Path == "orq login" {
			t.Errorf("hidden command listed: %+v", e)
		}
		for _, f := range e.Flags {
			if f.Name == "" {
				t.Errorf("%s has a nameless flag", e.Path)
			}
		}
	}
	if indexEntry(entries, "orq auth login") == nil {
		t.Error("the visible `orq auth login` is missing")
	}
}

func TestCommandIndexFromTheBinary(t *testing.T) {
	binPath := buildOrqBinary(t)
	run := func(t *testing.T, args ...string) ([]commands.IndexEntry, string, int) {
		t.Helper()
		cmd := exec.Command(binPath, args...)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "ORQ_OUTPUT_FORMAT=", "NO_COLOR=1")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		code := 0
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else if err != nil {
			t.Fatalf("run orq %v: %v", args, err)
		}
		var index commands.Index
		if code == 0 {
			if err := json.Unmarshal(out, &index); err != nil {
				t.Fatalf("orq %v: not a command index: %v\n%s", args, err, out)
			}
		}
		return index.Commands, stderr.String(), code
	}
	pathsOf := func(entries []commands.IndexEntry) []string {
		var out []string
		for _, e := range entries {
			out = append(out, e.Path)
		}
		return out
	}

	all, _, code := run(t, "commands", "-o", "json")
	if code != 0 || indexEntry(all, "orq traces list-spans") == nil {
		t.Fatalf("orq commands -o json: exit %d, %d entries", code, len(all))
	}

	t.Run("prefix filter lists only the subtree", func(t *testing.T) {
		sub, _, code := run(t, "commands", "traces", "-o", "json")
		if code != 0 || len(sub) == 0 {
			t.Fatalf("exit %d, %d entries", code, len(sub))
		}
		for _, p := range pathsOf(sub) {
			if p != "orq traces" && !strings.HasPrefix(p, "orq traces ") {
				t.Errorf("entry %q is outside `orq traces`", p)
			}
		}
		if !slices.Contains(pathsOf(sub), "orq traces list-spans") || len(sub) >= len(all) {
			t.Errorf("subtree = %v", pathsOf(sub))
		}
	})

	t.Run("an unknown path is a usage error", func(t *testing.T) {
		_, stderr, code := run(t, "commands", "no-such-command", "-o", "json")
		if code != 2 || !strings.Contains(stderr, "no command at") {
			t.Errorf("exit %d, stderr %q", code, stderr)
		}
	})

	for _, args := range [][]string{{"--help", "-o", "json"}, {"help", "-o", "json"}, {"-o", "json", "--help"}} {
		t.Run("orq "+strings.Join(args, " ")+" prints the same index", func(t *testing.T) {
			got, stderr, code := run(t, args...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			if !slices.Equal(pathsOf(got), pathsOf(all)) {
				t.Errorf("paths differ from `orq commands`: %d vs %d entries", len(got), len(all))
			}
		})
	}

	t.Run("a bad -o on --help is a usage error", func(t *testing.T) {
		_, stderr, code := run(t, "--help", "-o", "jsn")
		if code != 2 || !strings.Contains(stderr, "jsn") {
			t.Errorf("exit %d, stderr %q", code, stderr)
		}
	})
}
