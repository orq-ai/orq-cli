package gitlink

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestCommittingSessionIDsReadsCodexAndOpenCode(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want []string
	}{
		{name: "codex", env: map[string]string{"CODEX_SESSION_ID": "s1"}, want: []string{"s1"}},
		{name: "opencode", env: map[string]string{"OPENCODE_SESSION_ID": "ses_1"}, want: []string{"ses_1"}},
		{name: "nested", env: map[string]string{"CLAUDE_CODE_SESSION_ID": "c", "CODEX_SESSION_ID": "x"}, want: []string{"c", "x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getenv := func(name string) string { return tt.env[name] }
			if got := committingSessionIDs(getenv); !slices.Equal(got, tt.want) {
				t.Errorf("committingSessionIDs() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestThreadsToLinkMatchesCodexRootSession(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	gitDir := t.TempDir()
	content := `{"version":1,"threads":{` +
		`"s1":{"profile":"default","updated_at":"` + now.Add(-1*time.Minute).Format(time.RFC3339) + `"},` +
		`"s2":{"profile":"default","updated_at":"` + now.Add(-5*time.Minute).Format(time.RFC3339) + `"}` +
		`}}`
	if err := os.WriteFile(filepath.Join(gitDir, activeFileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}

	matched := threadsToLink(gitDir, now, env(map[string]string{"CODEX_SESSION_ID": "s2"}))
	if len(matched) != 1 || matched[0].ID != "s2" {
		t.Errorf("CODEX_SESSION_ID=s2: got %+v, want only s2", matched)
	}
	if missing := threadsToLink(gitDir, now, env(map[string]string{"CODEX_SESSION_ID": "s3"})); missing != nil {
		t.Errorf("CODEX_SESSION_ID=s3: got %+v, want nil", missing)
	}
	fallback := threadsToLink(gitDir, now, env(nil))
	if len(fallback) != 1 || fallback[0].ID != "s1" {
		t.Errorf("no session env: got %+v, want s1", fallback)
	}
}

func TestThreadsToLinkPicksTheLatestRegisteredNestedSession(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	writeThreads := func(t *testing.T, threads string) string {
		t.Helper()
		gitDir := t.TempDir()
		content := `{"version":1,"threads":{` + threads + `}}`
		if err := os.WriteFile(filepath.Join(gitDir, activeFileName), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return gitDir
	}
	entry := func(id string, age time.Duration) string {
		return `"` + id + `":{"profile":"","updated_at":"` + now.Add(-age).Format(time.RFC3339) + `"}`
	}
	nested := func(name string) string {
		return map[string]string{"CLAUDE_CODE_SESSION_ID": "c", "CODEX_SESSION_ID": "x"}[name]
	}

	both := writeThreads(t, entry("c", 10*time.Minute)+","+entry("x", time.Minute))
	if got := threadsToLink(both, now, nested); len(got) != 1 || got[0].ID != "x" {
		t.Errorf("both registered: got %+v, want only x", got)
	}
	onlyClaude := writeThreads(t, entry("c", 10*time.Minute))
	if got := threadsToLink(onlyClaude, now, nested); len(got) != 1 || got[0].ID != "c" {
		t.Errorf("only c registered: got %+v, want only c", got)
	}
	neither := writeThreads(t, entry("other", time.Minute))
	if got := threadsToLink(neither, now, nested); got != nil {
		t.Errorf("neither registered: got %+v, want nil", got)
	}
}
