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
	index := commands.CommandIndex(root, true)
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
	// The root's persistent flags and -h/--help are listed once, not on every entry.
	for _, name := range []string{"output-format", "help"} {
		if f := indexFlag(spans.Flags, name); f != nil {
			t.Errorf("list-spans repeats the global --%s: %+v", name, f)
		}
	}
	if f := indexFlag(index.GlobalFlags, "output-format"); f == nil || f.Shorthand != "o" {
		t.Errorf("global_flags --output-format = %+v, want -o", f)
	}
	if f := indexFlag(index.GlobalFlags, "help"); f == nil || f.Shorthand != "h" {
		t.Errorf("global_flags --help = %+v, want -h", f)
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

// Bartolo sections a generated group, not the commands inside it, so a nested
// command has to take the section of its parent.
func TestCommandIndexGivesEveryCommandASection(t *testing.T) {
	root := buildRoot(t)
	for _, e := range commands.CommandIndex(root, true).Commands {
		if e.Path != "orq" && e.Group == "" {
			t.Errorf("%q has no section", e.Path)
		}
	}
}

func TestCommandIndexIsSlimByDefault(t *testing.T) {
	root := buildRoot(t)
	slim := commands.CommandIndex(root, false).Commands
	for _, e := range slim {
		if e.Use != "" || e.Flags != nil || e.Group != "" || e.Runnable {
			t.Fatalf("slim entry carries more than path and short: %+v", e)
		}
	}
	if indexEntry(slim, "orq traces list-spans") == nil {
		t.Error("slim index has no `orq traces list-spans`")
	}
	if indexEntry(slim, "orq traces") != nil {
		t.Error("slim index lists the non-runnable `orq traces`")
	}
}

// The body-input flags are listed once, and a command keeps its own copies
// unless it carries all of them exactly as listed.
func TestCommandIndexFoldsBodyFlags(t *testing.T) {
	root := buildRoot(t)
	index := commands.CommandIndex(root, true)
	var names []string
	for _, f := range index.BodyFlags {
		names = append(names, f.Name)
	}
	if !slices.Equal(names, []string{"example", "from-file", "stdin"}) {
		t.Fatalf("body_flags = %v", index.BodyFlags)
	}
	create := indexEntry(index.Commands, "orq agents create")
	if create == nil || !create.BodyInput || indexFlag(create.Flags, "stdin") != nil {
		t.Errorf("orq agents create = %+v, want body_input and no --stdin of its own", create)
	}
	kept := 0
	for _, e := range index.Commands {
		var own int
		for _, b := range index.BodyFlags {
			if slices.Contains(e.Flags, b) {
				own++
			}
		}
		if own == len(index.BodyFlags) || e.BodyInput && own > 0 {
			t.Errorf("%s: body_input %v with %d body flags of its own", e.Path, e.BodyInput, own)
		}
		if !e.BodyInput && indexFlag(e.Flags, "stdin") != nil {
			kept++
		}
	}
	if kept == 0 {
		t.Error("no command keeps its own --stdin; expected the ones without --example to")
	}
	data, err := json.Marshal(create)
	if err != nil {
		t.Fatal(err)
	}
	for _, empty := range []string{`"shorthand":""`, `"default":""`, `"default":"false"`, `"aliases":`, `"deprecated":`, `"args":`} {
		if strings.Contains(string(data), empty) {
			t.Errorf("orq agents create carries an empty %s: %s", empty, data)
		}
	}
}

func TestCommandIndexLeavesOutHiddenCommands(t *testing.T) {
	root := buildRoot(t)
	login, _, err := root.Find([]string{"login"})
	if err != nil || login == root || !login.Hidden {
		t.Fatalf("expected `orq login` to be a hidden command (got %v, %v); pick another hidden one", login, err)
	}
	entries := commands.CommandIndex(root, true).Commands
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

	t.Run("a command path gives its full entry", func(t *testing.T) {
		got, _, code := run(t, "commands", "traces", "list-spans", "-o", "json")
		if code != 0 || len(got) != 1 || got[0].Use != "list-spans trace-id" || indexFlag(got[0].Flags, "limit") == nil {
			t.Errorf("exit %d, entries %+v", code, got)
		}
	})

	t.Run("--flags gives every command its full entry", func(t *testing.T) {
		got, _, code := run(t, "commands", "--flags", "-o", "json")
		spans := indexEntry(got, "orq traces list-spans")
		if code != 0 || spans == nil || indexFlag(spans.Flags, "limit") == nil || indexEntry(got, "orq traces") == nil {
			t.Errorf("exit %d, %d entries, list-spans %+v", code, len(got), spans)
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

	for _, args := range [][]string{{"login", "--help", "-o", "json"}, {"help", "login", "-o", "json"}, {"commands", "login", "-o", "json"}} {
		t.Run("orq "+strings.Join(args, " ")+" rejects the hidden command", func(t *testing.T) {
			_, stderr, code := run(t, args...)
			if code != 2 || !strings.Contains(stderr, "no command at") {
				t.Errorf("exit %d, stderr %q", code, stderr)
			}
		})
	}

	// `orq traces conversation` has its own -o, which cobra parses instead of
	// the root's.
	t.Run("a command's own -o on --help prints its index", func(t *testing.T) {
		got, stderr, code := run(t, "traces", "conversation", "--help", "-o", "json")
		if code != 0 || len(got) != 1 || got[0].Path != "orq traces conversation" {
			t.Errorf("exit %d, entries %v, stderr %q", code, pathsOf(got), stderr)
		}
	})

	t.Run("--version -o json prints the orq version payload", func(t *testing.T) {
		cmd := exec.Command(binPath, "--version", "-o", "json")
		cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "ORQ_OUTPUT_FORMAT=")
		out, err := cmd.Output()
		var payload map[string]any
		if err != nil || json.Unmarshal(out, &payload) != nil || payload["cli"] == nil || payload["api_version"] == nil {
			t.Errorf("err %v, output %s", err, out)
		}
	})

	t.Run("a bad -o on --version is a usage error", func(t *testing.T) {
		_, stderr, code := run(t, "--version", "-o", "jsn")
		if code != 2 || !strings.Contains(stderr, "jsn") || strings.Contains(stderr, "template") {
			t.Errorf("exit %d, stderr %q", code, stderr)
		}
	})

	t.Run("a bad -o on --help is a usage error", func(t *testing.T) {
		_, stderr, code := run(t, "--help", "-o", "jsn")
		if code != 2 || !strings.Contains(stderr, "jsn") {
			t.Errorf("exit %d, stderr %q", code, stderr)
		}
	})
}

func TestARunnableParentKeepsItsFullIndexEntry(t *testing.T) {
	connect, _, err := buildRoot(t).Find([]string{"connect"})
	if err != nil {
		t.Fatal(err)
	}
	entries := commands.CommandIndex(connect, false).Commands
	if len(entries) != 2 || entries[0].Args == "" || len(entries[0].Flags) == 0 {
		t.Fatalf("index of orq connect = %+v, want its full entry and one subcommand", entries)
	}
	if status := entries[1]; status.Path != "orq connect status" || status.Flags != nil {
		t.Errorf("subcommand entry = %+v, want the slim one", status)
	}
}
