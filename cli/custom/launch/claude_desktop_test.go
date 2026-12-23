package launch

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDesktopHistoryFlags(t *testing.T) {
	opts := claudeAgent()
	args := []string{"--import-desktop-history", "a.zip", "--import-desktop-history=b.zip", "--enable-desktop-import", "--dry-run"}
	flags, rest, err := ParseArgv(args, opts.ParseOptions())
	if err != nil || len(rest) != 0 || !flags.DesktopHistory || !flags.EnableDesktopImport || !flags.DryRun || len(flags.HistoryZips) != 2 {
		t.Fatalf("%+v %v %v", flags, rest, err)
	}
	if _, _, err := ParseArgv([]string{"--enable-desktop-import"}, opts.ParseOptions()); err == nil {
		t.Fatal("enabled import without ZIP")
	}
	for _, arg := range []string{"--import-history=x.zip", "--model=x", "-p"} {
		if _, _, err := ParseArgv(append(args, arg), opts.ParseOptions()); err == nil {
			t.Fatalf("accepted %s", arg)
		}
	}
}

func TestDesktopHistoryRestore(t *testing.T) {
	scratch := t.TempDir()
	const id = "aabbccdd-1111-5222-aaaa-123456789abc"
	project := filepath.Join(scratch, "projects", "-test")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(project, id+".jsonl")
	const body = "{\"type\":\"user\",\"message\":{\"content\":\"hello\"}}\n"
	if err := os.WriteFile(transcript, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	var part historySummary
	if err := json.Unmarshal([]byte(`{"counts":{"conversations":1},"titles":["Pilot chat"],"createdAts":[123],"updatedAts":[456]}`), &part); err != nil {
		t.Fatal(err)
	}
	part.SessionIDs = []string{id}
	part.JSONLPaths = []string{transcript}
	prepared := 0
	store := DesktopStore{Directory: t.TempDir(), Prepare: func() error { prepared++; return nil }}
	run := func(dry bool) string {
		t.Helper()
		var out bytes.Buffer
		if err := store.restore(scratch, []historySummary{part, part}, dry, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if !strings.Contains(run(true), "New chats 1") || prepared != 0 {
		t.Fatal("preview mutated Desktop")
	}
	if entries, err := os.ReadDir(store.Directory); err != nil || len(entries) != 0 {
		t.Fatal("preview wrote files")
	}
	if !strings.Contains(run(false), "Restored 1 chats") || prepared != 1 {
		t.Fatal("unexpected restore count")
	}
	dir := filepath.Join(store.Directory, "local_"+id)
	data, err := os.ReadFile(dir + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{"sessionId": "local_" + id, "cliSessionId": id, "sessionType": "chat", "importedFrom": "claude-ai-chat", "title": "Pilot chat", "lastActivityAt": float64(456), "resumeConfirmed": nil, "isArchived": false, "cwd": filepath.Join(dir, "outputs")} {
		if row[k] != v {
			t.Errorf("%s = %v, want %v", k, row[k], v)
		}
	}
	path := filepath.Join(dir, ".claude", "projects", "session", id+".jsonl")
	if b, err := os.ReadFile(path); err != nil || string(b) != body {
		t.Fatalf("transcript: %v", err)
	}
	if err := os.WriteFile(path, []byte("continued"), 0600); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(run(false), "Restored 0 chats") || prepared != 1 {
		t.Fatal("reimported existing session")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "continued" {
		t.Fatal("replaced existing session")
	}
	// Killed between creating the directory and linking the record.
	if err := os.Remove(dir + ".json"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(run(false), "Restored 1 chats") {
		t.Fatal("leftover session directory blocked the retry")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != body {
		t.Fatalf("retry kept the leftover transcript: %q %v", b, err)
	}
	if _, err := os.Stat(dir + ".json"); err != nil {
		t.Fatal(err)
	}
	store.Directory = t.TempDir()
	store.Prepare = func() error { return errors.New("profile changed") }
	if err := store.restore(scratch, []historySummary{part}, false, io.Discard); err == nil {
		t.Fatal("ignored profile change")
	}
	store.Prepare = func() error { return nil }
	part.JSONLPaths[0] = filepath.Join(t.TempDir(), id+".jsonl")
	if err := store.restore(scratch, []historySummary{part}, false, io.Discard); err == nil {
		t.Fatal("accepted out-of-tree transcript")
	}
	part.SessionIDs[0] = "../escape"
	if err := store.restore(scratch, []historySummary{part}, false, io.Discard); err == nil {
		t.Fatal("accepted invalid id")
	}
}
