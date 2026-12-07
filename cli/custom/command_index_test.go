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

func indexFlag(e *commands.IndexEntry, name string) *commands.IndexFlag {
	for i := range e.Flags {
		if e.Flags[i].Name == name {
			return &e.Flags[i]
		}
	}
	return nil
}

// The index is built from the real tree: almost all of it is generated, and a
// hand-built root would prove nothing about what `orq commands` prints.
func TestCommandIndexCoversGeneratedAndCustomCommands(t *testing.T) {
	root := buildRoot(t)
	entries := commands.CommandIndex(root)

	// Generated from openapi.yaml.
	spans := indexEntry(entries, "orq traces list-spans")
	if spans == nil {
		t.Fatal("index has no `orq traces list-spans`")
	}
	if spans.Use != "list-spans trace-id" || spans.Args != "trace-id" || !spans.Runnable || spans.Group != groupObservability {
		t.Errorf("list-spans entry = %+v", spans)
	}
	if f := indexFlag(spans, "limit"); f == nil || f.Type != "int64" || f.Global {
		t.Errorf("list-spans --limit = %+v, want a local int64 flag", f)
	}
	if f := indexFlag(spans, "output-format"); f == nil || !f.Global || f.Shorthand != "o" {
		t.Errorf("list-spans --output-format = %+v, want the global -o", f)
	}

	// Hand-written in cli/custom.
	batch := indexEntry(entries, "orq traces get-batch")
	if batch == nil {
		t.Fatal("index has no `orq traces get-batch`")
	}
	if f := indexFlag(batch, "spans"); f == nil || f.Global {
		t.Errorf("get-batch --spans = %+v, want a local flag", f)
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
	entries := commands.CommandIndex(root)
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
		var entries []commands.IndexEntry
		if code == 0 {
			if err := json.Unmarshal(out, &entries); err != nil {
				t.Fatalf("orq %v: not a JSON array: %v\n%s", args, err, out)
			}
		}
		return entries, stderr.String(), code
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
