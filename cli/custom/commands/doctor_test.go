package commands

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"orq/cli/custom/auth"
	"orq/cli/custom/skills"

	"github.com/orq-ai/bartolo/apikey"
	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// The human view keeps one row per fault and one coding_agents summary;
// healthy per-agent rows only exist in `-o json`. The predicate is the status,
// never the message.
func TestDoctorSummaryCollapsesHealthyAgentRows(t *testing.T) {
	checks := []doctorCheck{
		{ID: "session_file", Status: "pass", Message: "Session file loaded"},
		{ID: "coding_agent_claude", Status: "pass", Message: "Claude Code is wired to orq"},
		{ID: "coding_agent_kimi", Status: "info", Message: "Kimi Code detected but not wired"},
		{ID: "coding_agent_opencode", Status: "warn", Message: "opencode is partially wired"},
		{ID: "coding_agents", Status: "info", Message: "1 of 3 wired: claude"},
	}
	out := captureStdout(t, func() { printDoctorSummary("authenticated", "u@x.dev", "https://my.orq.ai", checks) })

	for _, dropped := range []string{"coding_agent_claude", "coding_agent_kimi"} {
		if strings.Contains(out, dropped) {
			t.Errorf("healthy row %s survived the collapse:\n%s", dropped, out)
		}
	}
	for _, kept := range []string{"coding_agent_opencode", "coding_agents", "session_file"} {
		if !strings.Contains(out, kept) {
			t.Errorf("row %s missing:\n%s", kept, out)
		}
	}

	// The column adapts to the longest printed ID: every message starts where
	// the header's RESULT does, including on the 21-rune opencode row.
	lines := strings.Split(out, "\n")
	resultCol := -1
	for _, line := range lines {
		if i := strings.Index(line, "RESULT"); i >= 0 {
			resultCol = i
			break
		}
	}
	if resultCol < 0 {
		t.Fatalf("no header row:\n%s", out)
	}
	for _, want := range []struct{ id, msg string }{
		{"coding_agent_opencode", "opencode is partially wired"},
		{"coding_agents", "1 of 3 wired: claude"},
	} {
		for _, line := range lines {
			if !strings.Contains(line, want.msg) {
				continue
			}
			if got := strings.Index(line, want.msg); got != resultCol {
				t.Errorf("%s message starts at column %d, header RESULT at %d:\n%s", want.id, got, resultCol, out)
			}
		}
	}
}

// The pinned-workspace row (see codingAgentChecks) exists to tell a person
// their agent is wired to a different workspace and how to move it. Its ID
// deliberately sits outside the "coding_agent_" namespace the collapse above
// strips, so — despite being status "info" — it must still render in the
// default human view, not just in `-o json`.
func TestDoctorSummaryKeepsPinnedWorkspaceRow(t *testing.T) {
	checks := []doctorCheck{
		{ID: "session_file", Status: "pass", Message: "Session file loaded"},
		{ID: "coding_agent_kimi", Status: "pass", Message: "Kimi Code is wired to orq (workspace acme)"},
		// AlwaysShow is what keeps this row out of the collapse, not its ID: it
		// deliberately shares the "coding_agent_" prefix and a pass/info status
		// with the row above, which does collapse.
		{ID: "coding_agent_kimi_workspace", Status: "info", AlwaysShow: true, Message: "Kimi Code is pinned to workspace acme — run 'orq connect kimi' to move it to beta"},
	}
	out := captureStdout(t, func() { printDoctorSummary("authenticated", "u@x.dev", "https://my.orq.ai", checks) })

	if strings.Contains(out, "is wired to orq (workspace acme)") {
		t.Errorf("healthy coding_agent row without AlwaysShow should have collapsed:\n%s", out)
	}
	if !strings.Contains(out, "coding_agent_kimi_workspace") {
		t.Errorf("AlwaysShow row missing from human doctor output:\n%s", out)
	}
	if !strings.Contains(out, "pinned to workspace acme") {
		t.Errorf("pinned-workspace message missing from human doctor output:\n%s", out)
	}
}

func TestCodingAgentsSummaryStates(t *testing.T) {
	if c := codingAgentsSummary(2, 0, nil); c.Status != "info" || !strings.Contains(c.Message, "0 of 2 wired — run 'orq connect'") {
		t.Errorf("none wired: %+v", c)
	}
	if c := codingAgentsSummary(3, 2, []string{"claude", "kimi"}); c.Status != "info" || !strings.Contains(c.Message, "2 of 3 wired: claude, kimi") {
		t.Errorf("some wired: %+v", c)
	}
	if c := codingAgentsSummary(2, 2, []string{"claude", "kimi"}); c.Status != "pass" || !strings.Contains(c.Message, "2 of 2 wired: claude, kimi") {
		t.Errorf("all wired: %+v", c)
	}
}

func TestMCPCheckPassNamesEntryAndLoginCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "") // a developer's own codex dir must not leak in

	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"orq-workspace":{"type":"http","url":"https://api.orq.ai/v2/mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	check, ok := mcpCheck()
	if !ok || check.Status != "pass" {
		t.Fatalf("got ok=%v status=%q, want a pass", ok, check.Status)
	}
	if !strings.Contains(check.Message, "entry present") {
		t.Errorf("pass message does not use entry-present wording: %q", check.Message)
	}
	if strings.Contains(check.Message, "MCP works") {
		t.Errorf("pass message makes an MCP health claim: %q", check.Message)
	}
	if !strings.Contains(check.Message, "run /mcp in Claude Code, or 'claude mcp login orq-workspace'") {
		t.Errorf("pass message does not name Claude's login command: %q", check.Message)
	}
}

func TestMCPCheckReadsProjectScope(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	t.Chdir(project)

	if err := os.Mkdir(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".mcp.json"), []byte(`{"mcpServers":{"orq-workspace":{"type":"http","url":"https://api.orq.ai/v2/mcp"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	check, ok := mcpCheck()
	if !ok || check.Status != "pass" {
		t.Fatalf("got ok=%v status=%q, want a pass from project-scoped entry", ok, check.Status)
	}
}

func TestMCPCheckWarnsUnwiredAgentAndOmitsPi(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "") // a developer's own codex dir must not leak in

	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}

	check, ok := mcpCheck()
	if !ok || check.Status != "warn" {
		t.Fatalf("got ok=%v status=%q, want an unwired-agent warning", ok, check.Status)
	}
	if !strings.Contains(check.Message, "orq connect claude mcp") {
		t.Errorf("warning does not name the remedy: %q", check.Message)
	}
	if strings.Contains(check.Message, "pi") {
		t.Errorf("warning reports pi even though it has no MCP support: %q", check.Message)
	}
}

// A mixed machine gets one short row with one fix naming only the missing
// agent. The structured details retain which agents were already present.
func TestMCPCheckMixedNamesOnlyTheMissingAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"orq-workspace":{"type":"http","url":"https://api.orq.ai/v2/mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}

	check, ok := mcpCheck()
	if !ok || check.Status != "warn" {
		t.Fatalf("got ok=%v status=%q, want a warning", ok, check.Status)
	}
	for _, want := range []string{"orq connect codex mcp"} {
		if !strings.Contains(check.Message, want) {
			t.Errorf("missing %q in %q", want, check.Message)
		}
	}
	if strings.Contains(check.Message, "connect claude") {
		t.Errorf("fix re-wires the agent that is already wired: %q", check.Message)
	}
	if strings.Contains(check.Message, "claude MCP entry present") {
		t.Errorf("warning includes the wired agent's separate login command: %q", check.Message)
	}
	present, ok := check.Details["present_agents"].([]string)
	if !ok || len(present) != 1 || present[0] != "claude" {
		t.Errorf("details.present_agents = %#v, want [claude]", check.Details["present_agents"])
	}
}

// refresh converges the skill set, not the files: a skill the user deleted by
// hand stays deleted, because silently recreating it on the next `orq --help`
// would fight the user. doctor is where that state gets named.
func TestSkillsCheck(t *testing.T) {
	const testSkillsVersion = "0123456789abcdef0123456789abcdef01234567"
	// A present link is a real symlink into a real snapshot, because that is
	// what ownership means. A bare directory at the path is what a user who
	// took the path over leaves behind, and doctor has to tell the two apart.
	newManifest := func(t *testing.T, dir string, present, absent, foreign int) {
		t.Helper()
		orq, err := skills.Home()
		if err != nil {
			t.Fatal(err)
		}
		gen := filepath.Join(orq, "snapshot", "gen-test")
		if err := os.MkdirAll(gen, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gen, "SOURCE.json"), []byte("{\"commit\":\""+testSkillsVersion+"\"}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		m := &skills.Manifest{Version: 1, Fingerprint: skills.Fingerprint(), Generation: gen}
		for i := 0; i < present; i++ {
			name := fmt.Sprintf("orq-present-%d", i)
			src := filepath.Join(gen, name)
			if err := os.MkdirAll(src, 0o755); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, name)
			if err := os.Symlink(src, p); err != nil {
				t.Fatal(err)
			}
			m.AddLink(skills.Link{Path: p, Agent: "claude", Skill: name, Mode: skills.ModeSymlink})
		}
		for i := 0; i < absent; i++ {
			p := filepath.Join(dir, fmt.Sprintf("orq-absent-%d", i))
			m.AddLink(skills.Link{Path: p, Agent: "claude", Skill: filepath.Base(p), Mode: skills.ModeSymlink})
		}
		for i := 0; i < foreign; i++ {
			p := filepath.Join(dir, fmt.Sprintf("orq-foreign-%d", i))
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			m.AddLink(skills.Link{Path: p, Agent: "claude", Skill: filepath.Base(p), Mode: skills.ModeSymlink})
		}
		if err := skills.SaveManifest(m); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("no manifest says nothing", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		if _, ok := skillsCheck(); ok {
			t.Error("reported a check on a machine that never connected")
		}
	})

	t.Run("all present passes", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".claude", "skills")
		newManifest(t, dir, 2, 0, 0)
		check, ok := skillsCheck()
		if !ok || check.Status != "pass" {
			t.Fatalf("got ok=%v status=%q, want a pass", ok, check.Status)
		}
		if check.Details["version"] != testSkillsVersion {
			t.Errorf("version = %v, want %s", check.Details["version"], testSkillsVersion)
		}
		if !strings.Contains(check.Message, "version "+testSkillsVersion[:7]) {
			t.Errorf("human message does not include the short version: %q", check.Message)
		}
	})

	t.Run("missing links warn with the remedy", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".claude", "skills")
		newManifest(t, dir, 1, 2, 0)
		check, ok := skillsCheck()
		if !ok || check.Status != "warn" {
			t.Fatalf("got ok=%v status=%q, want a warn", ok, check.Status)
		}
		if !strings.Contains(check.Message, "orq connect skills") {
			t.Errorf("message names no remedy: %q", check.Message)
		}
		if check.Details["missing"] != 2 || check.Details["recorded"] != 3 {
			t.Errorf("details = %v, want missing=2 recorded=3", check.Details)
		}
	})

	t.Run("a missing local install points at connect --local, elsewhere is counted", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		project := t.TempDir()
		other := t.TempDir()
		t.Chdir(project)
		newManifest(t, filepath.Join(project, ".claude", "skills"), 0, 2, 0)
		m, err := skills.LoadManifest()
		if err != nil {
			t.Fatal(err)
		}
		m.AddLink(skills.Link{Path: filepath.Join(other, ".claude", "skills", "orq-far"), Agent: "claude", Skill: "orq-far", Mode: skills.ModeSymlink})
		if err := skills.SaveManifest(m); err != nil {
			t.Fatal(err)
		}
		check, ok := skillsCheck()
		if !ok || check.Status != "warn" {
			t.Fatalf("got ok=%v status=%q, want a warn", ok, check.Status)
		}
		if !strings.Contains(check.Message, "--local") {
			t.Errorf("a missing local install must point at connect --local: %s", check.Message)
		}
		if check.Details["elsewhere"] != 1 {
			t.Errorf("elsewhere = %v, want 1", check.Details["elsewhere"])
		}
	})

	t.Run("an install from an older CLI is stale", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".claude", "skills")
		newManifest(t, dir, 2, 0, 0)
		m, err := skills.LoadManifest()
		if err != nil || m == nil {
			t.Fatal(err)
		}
		m.Fingerprint = "an-older-release"
		if err := skills.SaveManifest(m); err != nil {
			t.Fatal(err)
		}
		check, ok := skillsCheck()
		if !ok || check.Status != "warn" {
			t.Fatalf("got ok=%v status=%q, want a warn", ok, check.Status)
		}
		if !strings.Contains(check.Message, "older CLI version") {
			t.Errorf("message does not say the install is stale: %q", check.Message)
		}
		if !strings.Contains(check.Message, "version "+testSkillsVersion[:7]) {
			t.Errorf("stale message does not include the installed version: %q", check.Message)
		}
	})

	// The state that used to read as healthy: the path exists, so an
	// existence check passes it, but refresh will never touch it again.
	t.Run("a path taken over by the user is not installed", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(home, ".claude", "skills")
		newManifest(t, dir, 1, 0, 2)
		check, ok := skillsCheck()
		if !ok || check.Status != "warn" {
			t.Fatalf("got ok=%v status=%q, want a warn", ok, check.Status)
		}
		if check.Details["foreign"] != 2 {
			t.Errorf("details = %v, want foreign=2", check.Details)
		}
		if !strings.Contains(check.Message, "no longer ours") {
			t.Errorf("message does not say the paths are not ours: %q", check.Message)
		}
	})

	// A manifest that will not load breaks every skills command. doctor is
	// where the user comes to find out why, so it is the one place that must
	// not answer by saying nothing at all.
	t.Run("an unreadable manifest is reported, not swallowed", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		orq, err := skills.Home()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(orq, "materialized-skills.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		check, ok := skillsCheck()
		if !ok || check.Status != "fail" {
			t.Fatalf("got ok=%v status=%q, want a fail", ok, check.Status)
		}
	})

	t.Run("session links are not breakage", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		m := &skills.Manifest{Version: 1}
		m.AddLink(skills.Link{Path: filepath.Join(home, ".claude", "skills", "orq-x"), Skill: "orq-x", Session: true})
		if err := skills.SaveManifest(m); err != nil {
			t.Fatal(err)
		}
		if _, ok := skillsCheck(); ok {
			t.Error("a session link between launches was reported as a problem")
		}
	})
}

// TestCredentialPermsCheck exercises the loose-permission diagnostic on
// Unix; the check is entirely absent on Windows, where these bits do not
// mean anything.
func TestCredentialPermsCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("credentialPermsCheck is absent on windows")
	}

	// setupConfig points both viper's config-directory and the auth
	// package's HOME-derived sessions dir at a fresh temp tree, and returns
	// the config directory and the directory containing every server-named
	// session file.
	setupConfig := func(t *testing.T) (dir, sessionsDir string) {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir = t.TempDir()
		viper.Set("config-directory", dir)
		t.Cleanup(func() { viper.Set("config-directory", "") })
		return dir, auth.SessionsDir()
	}

	t.Run("loose credentials.json warns and names the fix", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		credPath := filepath.Join(dir, "credentials.json")
		if err := os.WriteFile(credPath, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Explicit chmod: the process umask can mask bits requested via
		// WriteFile's mode argument, so this pins the fixture's actual mode
		// rather than trusting whatever the umask happened to leave.
		if err := os.Chmod(credPath, 0o644); err != nil {
			t.Fatal(err)
		}
		check, ok, _ := credentialPermsCheck(false)
		if !ok || check.Status != "warn" {
			t.Fatalf("got ok=%v status=%q, want a warn", ok, check.Status)
		}
		if !strings.Contains(check.Message, credPath) {
			t.Errorf("message does not name %s: %q", credPath, check.Message)
		}
		if !strings.Contains(check.Message, "chmod 600 "+credPath) {
			t.Errorf("message missing the chmod 600 remedy: %q", check.Message)
		}
		if !strings.Contains(check.Message, "revoke it in the orq dashboard") || !strings.Contains(check.Message, "orq setup") {
			t.Errorf("message does not mention revoking the key before rotating via orq setup: %q", check.Message)
		}
		// Only a symlink has a second path worth naming.
		if strings.Contains(check.Message, "a symlink to") {
			t.Errorf("a plain file grew a resolved-path disclosure: %q", check.Message)
		}
		loose, _ := check.Details["loose"].([]map[string]any)
		if len(loose) == 0 {
			t.Fatalf("details[loose] = %v, want the finding", check.Details["loose"])
		}
		for _, entry := range loose {
			if _, ok := entry["resolved_path"]; ok {
				t.Errorf("a plain file carries a resolved_path: %v", entry)
			}
		}
	})

	t.Run("0600 credentials.json in a 0700 dir passes", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		credPath := filepath.Join(dir, "credentials.json")
		if err := os.WriteFile(credPath, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(credPath, 0o600); err != nil {
			t.Fatal(err)
		}
		check, ok, err := credentialPermsCheck(false)
		if !ok || err != nil || check.Status != "pass" {
			t.Fatalf("clean tree = ok=%v check=%+v err=%v, want structured pass", ok, check, err)
		}
	})

	for _, mode := range []os.FileMode{0o604, 0o701} {
		t.Run(fmt.Sprintf("mode %04o is reported", mode), func(t *testing.T) {
			dir, _ := setupConfig(t)
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "credentials.json")
			if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			check, ok, err := credentialPermsCheck(false)
			if !ok || err != nil || check.Status != "warn" {
				t.Fatalf("mode %04o = ok=%v check=%+v err=%v, want warn", mode, ok, check, err)
			}
		})
	}

	t.Run("a loose session file is reported", func(t *testing.T) {
		dir, sessionsDir := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		sessionPath := auth.SessionFilePath()
		if err := os.WriteFile(sessionPath, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sessionPath, 0o644); err != nil {
			t.Fatal(err)
		}
		check, ok, _ := credentialPermsCheck(false)
		if !ok || check.Status != "warn" {
			t.Fatalf("got ok=%v status=%q, want a warn", ok, check.Status)
		}
		// The message prints the human-facing (tilde'd, shell-quoted) path;
		// the raw absolute path is what the `-o json` Details carries.
		if !strings.Contains(check.Message, tilde(sessionPath)) {
			t.Errorf("message does not name the loose session file %s: %q", tilde(sessionPath), check.Message)
		}
		loose, ok := check.Details["loose"].([]map[string]any)
		if !ok || len(loose) != 1 || loose[0]["path"] != sessionPath {
			t.Errorf("details[loose] = %v, want raw path %s", check.Details["loose"], sessionPath)
		}
		// A session file holds refresh and access tokens, not an API key:
		// logout revokes them, `orq setup` does not.
		if !strings.Contains(check.Message, "orq auth logout") {
			t.Errorf("session finding does not point at logout: %q", check.Message)
		}
		if strings.Contains(check.Message, "orq setup") {
			t.Errorf("session finding offers the API-key rotation route: %q", check.Message)
		}
	})

	t.Run("a loose config directory is reported with chmod 700", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		check, ok, _ := credentialPermsCheck(false)
		if !ok || check.Status != "warn" {
			t.Fatalf("got ok=%v status=%q, want a warn", ok, check.Status)
		}
		if !strings.Contains(check.Message, "chmod 700 "+dir) {
			t.Errorf("message missing the chmod 700 remedy for %s: %q", dir, check.Message)
		}
	})

	t.Run("an empty config dir with no credential files passes", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		check, ok, err := credentialPermsCheck(false)
		if !ok || err != nil || check.Status != "pass" {
			t.Fatalf("empty config dir = ok=%v check=%+v err=%v, want structured pass", ok, check, err)
		}
	})

	t.Run("two loose files are both named in the one message", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		credPath := filepath.Join(dir, "credentials.json")
		envPath := filepath.Join(dir, "env")
		if err := os.WriteFile(credPath, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(credPath, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(envPath, []byte(""), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(envPath, 0o640); err != nil {
			t.Fatal(err)
		}
		check, ok, _ := credentialPermsCheck(false)
		if !ok || check.Status != "warn" {
			t.Fatalf("got ok=%v status=%q, want a warn", ok, check.Status)
		}
		for _, p := range []string{credPath, envPath} {
			if !strings.Contains(check.Message, p) {
				t.Errorf("message does not name %s: %q", p, check.Message)
			}
		}
		loose, ok := check.Details["loose"].([]map[string]any)
		if !ok || len(loose) != 2 {
			t.Fatalf("details[loose] = %v, want 2 entries", check.Details["loose"])
		}
	})

	t.Run("a symlinked credentials.json is judged on its target", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		targetDir := t.TempDir()
		target := filepath.Join(targetDir, "creds.json")
		if err := os.WriteFile(target, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o644); err != nil {
			t.Fatal(err)
		}
		credPath := filepath.Join(dir, "credentials.json")
		if err := os.Symlink(target, credPath); err != nil {
			t.Fatal(err)
		}
		check, ok, _ := credentialPermsCheck(false)
		if !ok || check.Status != "warn" {
			t.Fatalf("got ok=%v status=%q, want a warn for the symlink target", ok, check.Status)
		}
		// chmod follows the link, so the printed remedy stays on the path the
		// user recognizes — but the file actually judged has to be named too.
		if !strings.Contains(check.Message, "chmod 600 "+credPath) {
			t.Errorf("message does not name the symlink path: %q", check.Message)
		}
		real, err := filepath.EvalSymlinks(target)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(check.Message, real) {
			t.Errorf("message hides the resolved target %s: %q", real, check.Message)
		}
		loose, _ := check.Details["loose"].([]map[string]any)
		if len(loose) != 1 || loose[0]["resolved_path"] != real {
			t.Errorf("details[loose] = %v, want resolved_path=%s", check.Details["loose"], real)
		}
	})

	t.Run("a broken symlink leaves a structured clean result", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(t.TempDir(), "gone.json"), filepath.Join(dir, "credentials.json")); err != nil {
			t.Fatal(err)
		}
		check, ok, err := credentialPermsCheck(false)
		if !ok || err != nil || check.Status != "pass" {
			t.Fatalf("broken symlink result = ok=%v check=%+v err=%v, want structured pass", ok, check, err)
		}
	})

	t.Run("fix chmods the loose paths and still says rotate", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		credPath := filepath.Join(dir, "credentials.json")
		if err := os.WriteFile(credPath, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(credPath, 0o644); err != nil {
			t.Fatal(err)
		}
		check, ok, _ := credentialPermsCheck(true)
		if !ok {
			t.Fatal("fix run reported nothing")
		}
		if check.Status != "warn" {
			t.Errorf("status = %q, want warn", check.Status)
		}
		if !strings.Contains(check.Message, "revoke it in the orq dashboard") {
			t.Errorf("repaired run dropped the rotation advice: %q", check.Message)
		}
		for _, want := range []struct {
			path string
			mode os.FileMode
		}{{credPath, 0o600}, {dir, 0o700}} {
			info, err := os.Stat(want.path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != want.mode {
				t.Errorf("%s is mode %04o after --fix, want %04o", want.path, info.Mode().Perm(), want.mode)
			}
		}
		fixed, ok := check.Details["fixed"].([]map[string]any)
		if !ok || len(fixed) != 2 {
			t.Fatalf("details[fixed] = %v, want 2 entries", check.Details["fixed"])
		}
		loose, ok := check.Details["loose"].([]map[string]any)
		if !ok || len(loose) != 0 {
			t.Errorf("details[loose] = %v, want empty after a successful fix", check.Details["loose"])
		}
		again, ok, err := credentialPermsCheck(false)
		if !ok || err != nil || again.Status != "pass" {
			t.Errorf("a re-run after --fix = ok=%v check=%+v err=%v, want structured pass", ok, again, err)
		}
	})

	t.Run("a credentials.json that is a directory is a finding, not silence", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		credPath := filepath.Join(dir, "credentials.json")
		if err := os.Mkdir(credPath, 0o700); err != nil {
			t.Fatal(err)
		}
		check, ok, err := credentialPermsCheck(true)
		if !ok || err == nil || check.Status != "fail" {
			t.Fatalf("got ok=%v status=%q err=%v, want a failed repair", ok, check.Status, err)
		}
		if !strings.Contains(check.Message, credPath) || !strings.Contains(check.Message, "a directory") {
			t.Errorf("message does not name the path and what it is: %q", check.Message)
		}
		if _, ok := check.Details["invalid_type"].([]string); !ok {
			t.Errorf("details[invalid_type] = %v, want the finding", check.Details["invalid_type"])
		}
		if fixed, ok := check.Details["fixed"]; ok {
			t.Errorf("--fix chmodded a non-regular target: %v", fixed)
		}
	})

	t.Run("a config directory with a space prints a runnable chmod", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir := filepath.Join(t.TempDir(), "space dir")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		viper.Set("config-directory", dir)
		t.Cleanup(func() { viper.Set("config-directory", "") })
		credPath := filepath.Join(dir, "credentials.json")
		if err := os.WriteFile(credPath, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(credPath, 0o644); err != nil {
			t.Fatal(err)
		}
		check, ok, _ := credentialPermsCheck(false)
		if !ok {
			t.Fatal("a loose file under a path with a space reported nothing")
		}
		// The chmod is printed unwrapped: the path already carries its own
		// quotes, and a second layer of quotes makes it unrunnable.
		want := "run chmod 600 '" + credPath + "'"
		if !strings.Contains(check.Message, want) {
			t.Errorf("message = %q, want it to contain %q", check.Message, want)
		}
		if strings.Contains(check.Message, "run '") {
			t.Errorf("message double-quotes the chmod: %q", check.Message)
		}
	})

	t.Run("a sessions directory that cannot be listed is reported", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root can read a directory with no read bit")
		}
		dir, sessionsDir := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Write-and-search only: the mode is tight, so the directory itself is
		// not a finding — only the listing that failed is.
		if err := os.Chmod(sessionsDir, 0o300); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sessionsDir, 0o700) })
		check, ok, _ := credentialPermsCheck(false)
		if !ok {
			t.Fatal("an unlistable sessions directory reported nothing")
		}
		if !strings.Contains(check.Message, "could not be inspected") || !strings.Contains(check.Message, tilde(sessionsDir)) {
			t.Errorf("message does not report the failed listing: %q", check.Message)
		}
	})

	t.Run("fix on a symlink chmods the target", func(t *testing.T) {
		dir, _ := setupConfig(t)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "creds.json")
		if err := os.WriteFile(target, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "credentials.json")); err != nil {
			t.Fatal(err)
		}
		check, ok, _ := credentialPermsCheck(true)
		if !ok {
			t.Fatal("fix run reported nothing")
		}
		// The repaired file is outside the config directory: a message that
		// named only ~/.orq/credentials.json would hide which file was chmodded.
		real, err := filepath.EvalSymlinks(target)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(check.Message, filepath.Join(dir, "credentials.json")) || !strings.Contains(check.Message, real) {
			t.Errorf("message does not name both the link and its target %s: %q", real, check.Message)
		}
		fixed, _ := check.Details["fixed"].([]map[string]any)
		var disclosed bool
		for _, entry := range fixed {
			if entry["path"] == filepath.Join(dir, "credentials.json") && entry["resolved_path"] == real {
				disclosed = true
			}
		}
		if !disclosed {
			t.Errorf("details[fixed] does not disclose the resolved target %s: %v", real, check.Details["fixed"])
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("symlink target is mode %04o after --fix, want 0600", info.Mode().Perm())
		}
	})
}

// runDoctorJSON runs the real `orq doctor` the way a script does — through
// cobra, with the process-wide formatter — and returns the decoded report.
// No `-o`: that flag lives on bartolo's root command, and a non-TTY run
// already gets the structured report, which is the contract scripts use.
func runDoctorJSON(t *testing.T, args ...string) map[string]any {
	t.Helper()
	return runDoctor(t, false, args...)
}

// runDoctor is runDoctorJSON with an expectation about the returned error, so
// a test can assert both the exit-code behaviour and the report that had to be
// printed before it.
func runDoctor(t *testing.T, wantErr bool, args ...string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	origStdout, origFormatter := bartolocli.Stdout, bartolocli.Formatter
	t.Cleanup(func() { bartolocli.Stdout, bartolocli.Formatter = origStdout, origFormatter })
	bartolocli.Stdout = &out
	bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
	viper.Set("output-format", "json")
	t.Cleanup(func() { viper.Set("output-format", "") })

	// doctor stamps the report with bartolo's root command version, so the
	// command under test hangs off that same root, as it does in the binary.
	root := &cobra.Command{Use: "orq", Version: "test"}
	origRoot := bartolocli.Root
	bartolocli.Root = root
	t.Cleanup(func() { bartolocli.Root = origRoot })
	root.AddCommand(NewDoctorCommand())
	root.SetArgs(append([]string{"doctor"}, args...))
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	runErr := root.Execute()
	if runErr != nil && !wantErr {
		t.Fatalf("orq doctor %v: %v", args, runErr)
	}
	if runErr == nil && wantErr {
		t.Fatalf("orq doctor %v returned nil, want an error", args)
	}
	var report map[string]any
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("doctor output is not JSON (%v): %s", err, out.String())
	}
	if wantErr {
		if login := findCheck(t, report, "login"); login != nil && login["status"] == "fail" && !strings.Contains(runErr.Error(), "login") {
			t.Fatalf("doctor error %q must name the failing login check", runErr)
		}
	}
	return report
}

// doctorAuthHarness isolates the two real credential stores doctor reads:
// bartolo's API-key profiles and auth's server-named OAuth sessions.
func doctorAuthHarness(t *testing.T, profile string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, name := range APIKeyEnvVars {
		t.Setenv(name, "")
	}

	dir := t.TempDir()
	creds, err := bartolocli.NewCredentialsFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	origCreds, origHandlers := bartolocli.Creds, bartolocli.AuthHandlers
	bartolocli.Creds = creds
	bartolocli.AuthHandlers = map[string]bartolocli.AuthHandler{
		"apikey": &apikey.Handler{Name: "Authorization", In: apikey.LocationHeader},
	}
	viper.Set("config-directory", dir)
	viper.Set("profile", profile)
	viper.Set("profile-selected", "")
	t.Cleanup(func() {
		bartolocli.Creds, bartolocli.AuthHandlers = origCreds, origHandlers
		viper.Set("config-directory", "")
		viper.Set("profile", "")
		viper.Set("profile-selected", "")
	})
}

func saveDoctorSession(t *testing.T, apiBase, email, workspace string) {
	t.Helper()
	urls := auth.ResolveURLs(apiBase)
	if err := auth.SaveSession(&auth.Session{
		Version:            1,
		APIBaseURL:         urls.APIBaseURL,
		V1BaseURL:          urls.V1BaseURL,
		AuthBaseURL:        urls.AuthBaseURL,
		ProfileBaseURL:     urls.ProfileBaseURL,
		User:               &auth.SessionUser{ID: "user-1", Email: email},
		Workspaces:         []map[string]any{{"key": workspace}},
		ActiveWorkspaceKey: &workspace,
		RefreshToken:       "refresh-token",
		BootstrapToken: auth.StoredAccessToken{
			Token:     "bootstrap-token",
			ExpiresAt: "2099-01-01T00:00:00Z",
		},
		WorkspaceTokens: map[string]auth.StoredAccessToken{},
	}); err != nil {
		t.Fatalf("save doctor session: %v", err)
	}
}

func doctorSection(t *testing.T, report map[string]any, name string) map[string]any {
	t.Helper()
	section, ok := report[name].(map[string]any)
	if !ok {
		t.Fatalf("doctor report has no %s object: %v", name, report[name])
	}
	return section
}

func TestDoctorReportPrefersActiveAPIKeyProfileOverExistingSession(t *testing.T) {
	doctorAuthHarness(t, "work")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	origServer, origSource := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer(origServer, origSource) })

	if err := saveAPIKeyProfile("sk-orq-profile"); err != nil {
		t.Fatalf("save API-key profile: %v", err)
	}
	t.Setenv("ORQ_API_KEY", "sk-orq-environment")
	saveDoctorSession(t, srv.URL, "session@example.com", "session-workspace")

	report := runDoctorJSON(t)
	authReport := doctorSection(t, report, "auth")
	if authReport["status"] != "authenticated" || authReport["source"] != "credentials.json:work" {
		t.Errorf("auth = %v, want the active API-key profile", authReport)
	}
	if authReport["user_email"] != "" || authReport["active_workspace_key"] != nil || authReport["workspace_count"] != float64(0) {
		t.Errorf("auth leaked identity from the ignored session: %v", authReport)
	}
	if profile := doctorSection(t, report, "config")["profile"]; profile != "work" {
		t.Errorf("config.profile = %v, want work", profile)
	}
	if check := findCheck(t, report, "bootstrap_token"); check != nil {
		t.Errorf("doctor reported the ignored session's bootstrap token: %v", check)
	}
	if check := findCheck(t, report, "session_file"); check == nil || check["message"] != "No session file (authenticated with an API key)" {
		t.Errorf("session_file check = %v, want the API-key-only result", check)
	}
}

func TestDoctorReportNamesResolvedSessionHostAndTableOutput(t *testing.T) {
	doctorAuthHarness(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	origServer, origSource := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer(origServer, origSource) })
	saveDoctorSession(t, srv.URL, "login@example.com", "login-workspace")

	report := runDoctorJSON(t)
	config := doctorSection(t, report, "config")
	if config["profile"] != "" {
		t.Errorf("config.profile = %v, want no profile", config["profile"])
	}
	if got, want := config["session_host"], auth.SessionHost(srv.URL); got != want {
		t.Errorf("config.session_host = %v, want %q", got, want)
	}
	authReport := doctorSection(t, report, "auth")
	if authReport["source"] != "session-file" || authReport["user_email"] != "login@example.com" {
		t.Errorf("auth = %v, want the resolved-host session", authReport)
	}

	output := doctorSection(t, report, "output")
	if output["default_format"] != "table" {
		t.Errorf("output.default_format = %v, want table", output["default_format"])
	}
	formats, ok := output["supported_formats"].([]any)
	if !ok {
		t.Fatalf("output.supported_formats = %T, want an array", output["supported_formats"])
	}
	var hasTable bool
	for _, format := range formats {
		if format == "table" {
			hasTable = true
		}
	}
	if !hasTable {
		t.Errorf("output.supported_formats = %v, want table included", formats)
	}
}

// findCheck returns the check with the given id, or nil when the report has none.
func findCheck(t *testing.T, report map[string]any, id string) map[string]any {
	t.Helper()
	checks, ok := report["checks"].([]any)
	if !ok {
		t.Fatalf("report has no checks array: %v", report["checks"])
	}
	for _, raw := range checks {
		check, ok := raw.(map[string]any)
		if ok && check["id"] == id {
			return check
		}
	}
	return nil
}

// TestDoctorReportsAndFixesCredentialPermissions drives the actual command,
// not credentialPermsCheck: a check that never got wired into RunE, or a
// --fix flag that was never bound to it, passes every direct-call test in
// this file and fails this one.
func TestDoctorReportsAndFixesCredentialPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("credentialPermsCheck is absent on windows")
	}
	// The report probes its base URLs; pointing them at a local server keeps
	// the test off the network without stubbing the probe itself out.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)
	t.Setenv("ORQ_SERVER", srv.URL)
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	viper.Set("config-directory", dir)
	t.Cleanup(func() { viper.Set("config-directory", "") })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	credPath := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(credPath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(credPath, 0o644); err != nil {
		t.Fatal(err)
	}

	// The real binary initializes the credentials file at startup; the
	// gateway-key checks in the same report dereference it.
	creds, err := bartolocli.NewCredentialsFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	origCreds := bartolocli.Creds
	bartolocli.Creds = creds
	t.Cleanup(func() { bartolocli.Creds = origCreds })

	check := findCheck(t, runDoctorJSON(t), "credential_permissions")
	if check == nil {
		t.Fatal("orq doctor carries no credential_permissions check")
	}
	if check["status"] != "warn" {
		t.Errorf("status = %v, want warn", check["status"])
	}
	details, _ := check["details"].(map[string]any)
	loose, _ := details["loose"].([]any)
	if len(loose) != 1 {
		t.Fatalf("details.loose = %v, want 1 entry", details["loose"])
	}
	if entry, _ := loose[0].(map[string]any); entry["path"] != credPath {
		t.Errorf("loose entry = %v, want path=%s", loose[0], credPath)
	}

	fixed := findCheck(t, runDoctorJSON(t, "--fix"), "credential_permissions")
	if fixed == nil {
		t.Fatal("orq doctor --fix carries no credential_permissions check")
	}
	if info, err := os.Stat(credPath); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials.json is %04o after --fix, want 0600", info.Mode().Perm())
	}

	again := findCheck(t, runDoctorJSON(t), "credential_permissions")
	if again == nil || again["status"] != "pass" {
		t.Errorf("a repaired tree returned %v, want a structured pass", again)
	}
}

func TestShellQuotePathKeepsTildeExpandable(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"~/.orq/credentials.json", "~/.orq/credentials.json"},
		{"~/.orq dir/credentials.json", "~/'.orq dir/credentials.json'"},
		{"/Users/Alice Smith/.orq/env", "'/Users/Alice Smith/.orq/env'"},
	} {
		if got := shellQuotePath(tc.in); got != tc.want {
			t.Errorf("shellQuotePath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// A --fix run is an action, and an action that failed must not report success:
// scripts chaining `orq doctor --fix && ...` would carry on over an
// unrepaired credential. Every other doctor outcome still exits 0.
func TestDoctorFixExitCodeOnlyFollowsAFailedRepair(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("credentialPermsCheck is absent on windows")
	}
	// The chmod is indirected rather than staged on disk: no path makes chmod
	// fail for its owner on every platform these tests run on, and a test that
	// only fails on one is worse than none.
	failChmod := func(t *testing.T) {
		t.Helper()
		orig := credPermChmod
		credPermChmod = func(*os.File, os.FileMode) error { return errors.New("chmod refused") }
		t.Cleanup(func() { credPermChmod = orig })
	}
	loose := func(t *testing.T) string {
		t.Helper()
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		viper.Set("config-directory", dir)
		t.Cleanup(func() { viper.Set("config-directory", "") })
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		credPath := filepath.Join(dir, "credentials.json")
		if err := os.WriteFile(credPath, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(credPath, 0o644); err != nil {
			t.Fatal(err)
		}
		return credPath
	}

	t.Run("failed fix errors", func(t *testing.T) {
		loose(t)
		failChmod(t)
		check, ok, err := credentialPermsCheck(true)
		if !ok || err == nil {
			t.Fatalf("ok=%v err=%v, want a reported failure", ok, err)
		}
		if check.Status != "fail" || !strings.Contains(check.Message, "chmod refused") {
			t.Errorf("check does not carry the failed repair: %+v", check)
		}
	})

	t.Run("successful fix and a plain report do not", func(t *testing.T) {
		loose(t)
		if _, _, err := credentialPermsCheck(false); err != nil {
			t.Errorf("a report run returned %v, want nil", err)
		}
		if _, _, err := credentialPermsCheck(true); err != nil {
			t.Errorf("a successful --fix returned %v, want nil", err)
		}
	})

	t.Run("the command prints the report before failing", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		t.Cleanup(srv.Close)
		t.Setenv("ORQ_SERVER", srv.URL)
		credPath := loose(t)
		creds, err := bartolocli.NewCredentialsFile(filepath.Dir(credPath))
		if err != nil {
			t.Fatal(err)
		}
		origCreds := bartolocli.Creds
		bartolocli.Creds = creds
		t.Cleanup(func() { bartolocli.Creds = origCreds })
		failChmod(t)

		check := findCheck(t, runDoctor(t, true, "--fix"), "credential_permissions")
		if check == nil {
			t.Fatal("the failing --fix run emitted no credential_permissions check")
		}
		if check["status"] != "fail" {
			t.Errorf("status = %v, want fail", check["status"])
		}
	})
}

// The flag is registered everywhere so the platform-neutral surface manifest
// stays true; Windows rejects it at run time instead.
func TestDoctorFixFlagIsRegisteredOnEveryPlatform(t *testing.T) {
	if NewDoctorCommand().Flags().Lookup("fix") == nil {
		t.Error("doctor has no --fix flag")
	}
}

func TestCredentialPermissionsCleanResultIsStructuredButHumanSilent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("credentialPermsCheck is absent on windows")
	}
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	viper.Set("config-directory", dir)
	t.Cleanup(func() { viper.Set("config-directory", "") })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	check, ok, err := credentialPermsCheck(false)
	if err != nil || !ok {
		t.Fatalf("credentialPermsCheck() = ok=%v err=%v, want a clean result", ok, err)
	}
	if check.Status != "pass" || check.Details["checked"] == nil {
		t.Fatalf("clean check = %+v, want pass with checked detail", check)
	}
	out := captureStdout(t, func() {
		printDoctorSummary("missing", "", "https://my.orq.ai", []doctorCheck{check})
	})
	if strings.Contains(out, "credential_permissions") {
		t.Fatalf("human summary exposed clean credential row: %s", out)
	}
}

func TestCredentialPermissionsFixFailsForUnreadablePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("credentialPermsCheck is absent on windows")
	}
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	viper.Set("config-directory", dir)
	t.Cleanup(func() { viper.Set("config-directory", "") })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "credentials.json")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	check, ok, err := credentialPermsCheck(true)
	if !ok || err == nil || check.Status != "fail" {
		t.Fatalf("wrong-type --fix = ok=%v status=%q err=%v, want failure", ok, check.Status, err)
	}
}

// RES-1465: the key `orq setup` mints and exports no longer outranks the
// session, so telling that user their commands "will be refused" and to unset
// ORQ_API_KEY described a state they were not in and prescribed a no-op. The
// warning still belongs to the shells that earn it: a session-less machine,
// and a key that outranks the login for real.
func TestGatewayKeyExportedDescribesWhichCredentialWins(t *testing.T) {
	credsHarness(t)
	prevExplicit := explicitAPIKey
	prevEnv, prevTaken := userEnvAPIKey, userEnvAPIKeyTaken
	t.Cleanup(func() {
		explicitAPIKey = prevExplicit
		userEnvAPIKey, userEnvAPIKeyTaken = prevEnv, prevTaken
	})
	loggedIn := auth.SessionInspectResult{Status: auth.StatusOK, Session: &auth.Session{GatewayKey: "sk-orq-MINTED"}}
	loggedOut := auth.SessionInspectResult{Status: auth.StatusMissing}

	for name, tc := range map[string]struct {
		inspect auth.SessionInspectResult
		exported,
		profileKey string
		otherEnv   map[string]string
		explicit   bool
		wantRow    bool
		wantStatus string
		wantSaid   string
	}{
		"our key defers to the session": {
			inspect: loggedIn, exported: "sk-orq-MINTED",
			wantRow: true, wantStatus: "pass", wantSaid: "login session instead",
		},
		// Gateway metadata belongs to the session now. Without one, doctor
		// cannot identify an opaque exported key as one setup minted.
		"no session means no gateway identity to compare": {
			inspect: loggedOut, exported: "sk-orq-MINTED",
		},
		"a key that really outranks the login": {
			inspect: loggedIn, exported: "sk-orq-MINTED", explicit: true,
			wantRow: true, wantStatus: "warn", wantSaid: "unset ORQ_API_KEY",
		},
		// Prescribing the unset is only honest when nothing is queued behind
		// it: ORQ_TOKEN would take over the moment ORQ_API_KEY went away and
		// still outrank the login, so the remedy has to name it instead.
		"another env spelling waits behind ORQ_API_KEY": {
			inspect: loggedIn, exported: "sk-orq-MINTED", explicit: true,
			otherEnv: map[string]string{"ORQ_TOKEN": "sk-orq-SOMEONE-ELSES"},
			wantRow:  true, wantStatus: "warn", wantSaid: "ORQ_TOKEN also takes precedence",
		},
		"a profile api_key makes the exported gateway key irrelevant": {
			inspect: loggedIn, exported: "sk-orq-MINTED", explicit: true,
			profileKey: "sk-orq-PROFILE",
		},
		"a key we did not mint is not this row's business": {
			inspect: loggedIn, exported: "sk-orq-SOMEONE-ELSES", explicit: true,
		},
		"nothing exported": {inspect: loggedIn},
	} {
		t.Run(name, func(t *testing.T) {
			for _, envVar := range []string{"ORQ_TOKEN", "ORQ_AUTHORIZATION"} {
				t.Setenv(envVar, tc.otherEnv[envVar])
			}
			if tc.profileKey != "" {
				bartolocli.Creds.Set("profiles.default.api_key", tc.profileKey)
				viper.Set("profile", "default")
				t.Cleanup(func() {
					bartolocli.Creds.Set("profiles.default.api_key", "")
					viper.Set("profile", "")
				})
			}
			SetUserEnvAPIKey(tc.exported)
			SetExplicitAPIKey(tc.explicit)
			check, ok := gatewayKeyShadowsSessionCheck(tc.inspect)
			if ok != tc.wantRow {
				t.Fatalf("row emitted = %v, want %v (%+v)", ok, tc.wantRow, check)
			}
			if !tc.wantRow {
				return
			}
			if check.Status != tc.wantStatus {
				t.Errorf("status = %q, want %q (%s)", check.Status, tc.wantStatus, check.Message)
			}
			if !strings.Contains(check.Message, tc.wantSaid) {
				t.Errorf("message %q does not say %q", check.Message, tc.wantSaid)
			}
			if strings.Contains(check.Message, "sk-orq-MINTED") {
				t.Error("the check printed the credential")
			}
		})
	}
}

// A profile with no api_key authenticates nothing, and bartolo will not fall
// through to an ambient key: reporting "authenticated / env:ORQ_API_KEY" on the
// one screen people open when nothing works is the worst possible answer.
func TestDoctorReportsAKeylessProfileAsMisconfigured(t *testing.T) {
	doctorAuthHarness(t, "work")
	bartolocli.Creds.Set("profiles.work.type", "apikey")
	t.Setenv("ORQ_API_KEY", "sk-orq-environment")

	report := runDoctorJSON(t)
	authReport := doctorSection(t, report, "auth")
	if authReport["status"] != "misconfigured" {
		t.Errorf("auth = %v, want a keyless profile reported as misconfigured", authReport)
	}
	if source, _ := authReport["source"].(string); !strings.Contains(source, "work") {
		t.Errorf("auth source = %q, want the profile named", source)
	}
}

func TestDoctorSummaryPrintsBaseURLOnce(t *testing.T) {
	checks := []doctorCheck{
		{ID: "api_base_url", Status: "pass", Message: "Reachable"},
		{ID: "auth_base_url", Status: "pass", Message: "Reachable"},
	}
	out := captureStdout(t, func() {
		printDoctorSummary("authenticated", "u@x.dev", "https://my.orq.ai", checks)
	})
	if n := strings.Count(out, "https://my.orq.ai"); n != 1 {
		t.Fatalf("base URL printed %d times, want 1:\n%s", n, out)
	}
	if !strings.Contains(out[strings.Index(out, "auth_base_url"):], "Base URL: https://my.orq.ai") {
		t.Fatalf("base URL does not follow the *_base_url rows:\n%s", out)
	}
}

// TestGatewayKeyServerCheck covers doctor validating the gateway key against the
// server, not just its recorded expiry. A revoked key 401s and must read as
// fail; a live key passes; a key without workspace read permission 403s and
// passes too, because the server authenticated it before refusing the route;
// an unreachable server is a warn, not a verdict; and no gateway key means no
// check.
func TestGatewayKeyServerCheck(t *testing.T) {
	const grpcDenied = `{"code":7,"message":"not authorized for this endpoint (requires the workspace read permission)","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"orq.ai","reason":"AUTHZ_NOT_AUTHORIZED_REQUIRES_READ_PERMISSION"}]}`
	for _, tc := range []struct {
		name       string
		code       int
		body       string
		wantStatus string
	}{
		{"revoked key is fail", http.StatusUnauthorized, `{"message":"API key is not valid for this workspace"}`, "fail"},
		{"live key is pass", http.StatusOK, `{"settings":{"key":"acme"}}`, "pass"},
		{"invocation-only key is pass", http.StatusForbidden, grpcDenied, "pass"},
		{"server error is warn", http.StatusInternalServerError, `{}`, "warn"},
		{"server error with a details body is a one-line warn", http.StatusInternalServerError, strings.Replace(grpcDenied, `"code":7`, `"code":13`, 1), "warn"},
		{"403 from a proxy, not the API, is warn", http.StatusForbidden, `<html>Forbidden</html>`, "warn"},
		{"403 from the API for another reason is warn", http.StatusForbidden, strings.Replace(grpcDenied, "REQUIRES_READ_PERMISSION", "KEY_TYPE", 1), "warn"},
		{"403 with details as one object is pass", http.StatusForbidden, `{"message":"not authorized","details":{"reason":"AUTHZ_NOT_AUTHORIZED_REQUIRES_READ_PERMISSION"}}`, "pass"},
		{"not found is warn", http.StatusNotFound, `{"message":"route not found"}`, "warn"},
		{"rate limited is warn", http.StatusTooManyRequests, `{"message":"slow down"}`, "warn"},
		{"200 without a workspace is warn", http.StatusOK, `{"settings":{}}`, "warn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			inspect := auth.SessionInspectResult{Status: auth.StatusOK, Session: &auth.Session{GatewayKey: "gw-key"}}
			check, ok := gatewayKeyServerCheck(auth.NewClient(srv.URL), inspect)
			if !ok {
				t.Fatal("want a gateway_key_valid check")
			}
			if check.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q (message %q)", check.Status, tc.wantStatus, check.Message)
			}
			if strings.ContainsAny(check.Message, "\n{") || strings.Contains(check.Message, "googleapis") {
				t.Fatalf("message carries the raw error body: %q", check.Message)
			}
		})
	}

	// A server that cannot be reached is not a verdict on the key.
	unreachable := auth.SessionInspectResult{Status: auth.StatusOK, Session: &auth.Session{GatewayKey: "gw-key"}}
	if check, ok := gatewayKeyServerCheck(auth.NewClient("http://127.0.0.1:1"), unreachable); !ok || check.Status != "warn" || strings.Contains(check.Message, "\n") {
		t.Fatalf("unreachable server: ok=%v status=%q message=%q; want a one-line warn", ok, check.Status, check.Message)
	}

	// No gateway key on the session: no check at all.
	if _, ok := gatewayKeyServerCheck(auth.NewClient("http://127.0.0.1:0"), auth.SessionInspectResult{Status: auth.StatusOK, Session: &auth.Session{}}); ok {
		t.Fatal("a session with no gateway key should produce no check")
	}
}

func blockingIDs(checks []doctorCheck, strict bool) []string {
	var ids []string
	for _, c := range blockingChecks(checks, strict) {
		ids = append(ids, c.ID)
	}
	return ids
}

func TestBlockingChecks(t *testing.T) {
	checks := []doctorCheck{
		{ID: "api_base_url", Status: "pass"},
		{ID: "login", Status: "fail"},
		{ID: "session_file", Status: "warn", NoCredential: true},
		{ID: "gateway_key", Status: "fail"},
		// A transient failure (unreachable server / 5xx) shows as fail but must
		// not block the exit, so being offline does not read as a broken setup.
		{ID: "auth_base_url", Status: "fail", Transient: true},
		// Advisory and offline warnings never block, even under --strict.
		{ID: "mcp", Status: "warn"},
		{ID: "login_verify", Status: "warn"},
	}
	if got := blockingIDs(checks, false); !slices.Equal(got, []string{"login", "gateway_key"}) {
		t.Fatalf("blockingChecks = %v, want [login gateway_key]", got)
	}
	if ids := blockingIDs([]doctorCheck{{ID: "ok", Status: "pass"}}, false); len(ids) != 0 {
		t.Fatalf("blockingChecks with no fail = %v, want empty", ids)
	}
	if ids := blockingIDs([]doctorCheck{{ID: "net", Status: "fail", Transient: true}}, false); len(ids) != 0 {
		t.Fatalf("blockingChecks with only a transient fail = %v, want empty", ids)
	}
	if got := blockingIDs(checks, true); !slices.Equal(got, []string{"login", "session_file", "gateway_key"}) {
		t.Fatalf("strict blockingChecks = %v, want [login session_file gateway_key]", got)
	}
}

// --strict is the setup gate RES-2030 asks for: with no credential at all the
// only finding is a warning, which exits 0 by default and 1 under --strict.
func TestDoctorStrictFailsWithoutCredential(t *testing.T) {
	doctorAuthHarness(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(srv.Close)
	previous, source := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer(previous, source) })

	if check := findCheck(t, runDoctor(t, false), "session_file"); check == nil || check["status"] != "warn" {
		t.Fatalf("session_file = %v, want warn without credentials", check)
	}
	runDoctor(t, true, "--strict")

	t.Setenv("ORQ_API_KEY", "test-key")
	runDoctor(t, false, "--strict")
}

// A signed-out session with a bootstrap token that has NOT locally expired must
// still read as a failing login, from the recorded mark and WITHOUT a network
// call (RES-1692's first acceptance bullet). An unreachable host proves it is
// local: a network-dependent verdict would be a "could not reach" warn, not a
// signed-out fail. A fail check also makes doctor exit non-zero.
func TestDoctorReportsSignedOutSessionWithoutNetworkCall(t *testing.T) {
	doctorAuthHarness(t, "")
	host := "http://127.0.0.1:1" // nothing listening
	origServer, origSource := auth.Server(), auth.ServerSource()
	auth.SetServer(host, "flag")
	t.Cleanup(func() { auth.SetServer(origServer, origSource) })

	urls := auth.ResolveURLs(host)
	ws := "ws"
	if err := auth.SaveSession(&auth.Session{
		Version: 1, APIBaseURL: urls.APIBaseURL, V1BaseURL: urls.V1BaseURL,
		AuthBaseURL: urls.AuthBaseURL, ProfileBaseURL: urls.ProfileBaseURL,
		User:               &auth.SessionUser{ID: "user-1", Email: "dead@example.com"},
		Workspaces:         []map[string]any{{"key": ws}},
		ActiveWorkspaceKey: &ws,
		RefreshToken:       "refresh-token",
		BootstrapToken:     auth.StoredAccessToken{Token: "boot", ExpiresAt: "2099-01-01T00:00:00Z"},
		WorkspaceTokens:    map[string]auth.StoredAccessToken{},
		SignedOut:          true,
	}); err != nil {
		t.Fatalf("save signed-out session: %v", err)
	}

	report := runDoctor(t, true) // a fail check exits non-zero
	login := findCheck(t, report, "login")
	if login == nil || login["status"] != "fail" {
		t.Fatalf("login check = %v, want a fail from the signed-out mark", login)
	}
	if msg, _ := login["message"].(string); !strings.Contains(msg, "signed out") {
		t.Errorf("login message = %q, want the signed-out message, not a network warn", msg)
	}
	if st := doctorSection(t, report, "auth")["status"]; st != "signed-out" {
		t.Errorf("auth.status = %v, want signed-out (not authenticated)", st)
	}
}

func TestDoctorTransientProbeDoesNotFailCommand(t *testing.T) {
	for _, status := range []int{0, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			doctorAuthHarness(t, "")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(srv.Close)
			if status == 0 {
				srv.Close()
			}
			previous, source := auth.Server(), auth.ServerSource()
			auth.SetServer(srv.URL, "flag")
			t.Cleanup(func() { auth.SetServer(previous, source) })
			report := runDoctor(t, false)
			check := findCheck(t, report, "api_base_url")
			if check == nil || check["status"] != "fail" {
				t.Fatalf("probe = %v, want visible fail beside exit zero", check)
			}
		})
	}
}

func TestTransientProbeError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		transient bool
	}{
		{"timeout", context.DeadlineExceeded, true},
		{"refused", &url.Error{Op: "Get", URL: "http://localhost", Err: syscall.ECONNREFUSED}, true},
		{"dns", &net.DNSError{Err: "no such host", Name: "wrong.invalid"}, false},
		{"dns timeout", &net.DNSError{Err: "timeout", IsTimeout: true}, false},
		{"tls", x509.UnknownAuthorityError{}, false},
		{"bad url", errors.New("unsupported protocol scheme"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transientProbeError(tc.err); got != tc.transient {
				t.Fatalf("transient = %v, want %v", got, tc.transient)
			}
		})
	}
}

func TestDoctorTLSFailureFailsCommand(t *testing.T) {
	doctorAuthHarness(t, "")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	previous, source := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer(previous, source) })
	report := runDoctor(t, true)
	if check := findCheck(t, report, "api_base_url"); check == nil || check["status"] != "fail" {
		t.Fatalf("TLS probe = %v, want fail", check)
	}
}

func TestDoctorReportsRejectedRefresh(t *testing.T) {
	for _, tc := range []struct {
		status  int
		message string
	}{
		{400, "Invalid refresh token!"}, {403, "Account has been deactivated"},
	} {
		t.Run(tc.message, func(t *testing.T) {
			doctorAuthHarness(t, "")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				json.NewEncoder(w).Encode(map[string]string{"message": tc.message})
			}))
			defer srv.Close()
			previous, source := auth.Server(), auth.ServerSource()
			auth.SetServer(srv.URL, "flag")
			t.Cleanup(func() { auth.SetServer(previous, source) })
			saveDoctorSession(t, srv.URL, "synthetic@example.com", "acme")
			session, err := auth.ReadSession()
			if err != nil {
				t.Fatal(err)
			}
			session.BootstrapToken.ExpiresAt = "2000-01-01T00:00:00Z"
			if err := auth.SaveSession(session); err != nil {
				t.Fatal(err)
			}
			report := runDoctor(t, true)
			login := findCheck(t, report, "login")
			if login == nil || login["status"] != "fail" || !strings.Contains(login["message"].(string), tc.message) {
				t.Fatalf("login = %v, want failing check preserving server cause", login)
			}
			if status := doctorSection(t, report, "auth")["status"]; status != "signed-out" {
				t.Fatalf("auth.status = %v", status)
			}
			if tc.status == 403 && strings.Contains(login["message"].(string), "revoked") {
				t.Fatalf("deactivation misreported as revoked token: %v", login)
			}
		})
	}
}

// The credential_store row describes the whole sessions directory, so it is
// reported whether or not the active session loads: a session that will not
// load because its secrets are in an unusable store is when it matters most.
func TestDoctorReportsTheCredentialStoreInEverySessionState(t *testing.T) {
	for _, inspect := range []auth.SessionInspectResult{
		{Status: auth.StatusOK, Session: &auth.Session{}},
		{Status: auth.StatusMissing},
		{Status: auth.StatusUnreadable, Code: "credential_store_error", Message: "secrets unreachable"},
	} {
		checks := buildSessionChecks(inspect)
		if len(checks) < 2 || checks[0].ID != "session_file" || checks[1].ID != "credential_store" {
			ids := make([]string, len(checks))
			for i, c := range checks {
				ids[i] = c.ID
			}
			t.Errorf("status %v: checks %v, want session_file then credential_store", inspect.Status, ids)
		}
	}
}

func TestDoctorReportsUnreadableProfileStore(t *testing.T) {
	doctorAuthHarness(t, "work")
	bartolocli.Creds.SetProfile("work", map[string]string{"type": "apikey", "api_key_store": "macOS Keychain"})

	report := runDoctor(t, true)
	authReport := doctorSection(t, report, "auth")
	if authReport["status"] != "profile-store-unreadable" {
		t.Errorf("auth status = %v, want profile-store-unreadable", authReport["status"])
	}
	if msg, _ := authReport["store_error"].(string); !strings.Contains(msg, "macOS Keychain") {
		t.Errorf("auth.store_error = %q, want the store named", msg)
	}
	if authReport["api_key_store"] != "macOS Keychain" {
		t.Errorf("auth.api_key_store = %v", authReport["api_key_store"])
	}
	check := findCheck(t, report, "api_key_store")
	if check == nil || check["status"] != "fail" {
		t.Errorf("api_key_store check = %v, want fail", check)
	}
	raw, _ := json.Marshal(report)
	for _, bad := range []string{"orq setup", "auth profile add"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("report offers %q as the fix: %s", bad, raw)
		}
	}
}

func TestDoctorReportsWhereProfileKeyIsStored(t *testing.T) {
	doctorAuthHarness(t, "work")
	bartolocli.Creds.Set("profiles", map[string]any{"work": map[string]any{
		"type": "apikey", "api_key": "sk-orq-x", "api_key_store": "macOS Keychain",
	}})

	report := runDoctorJSON(t)
	authReport := doctorSection(t, report, "auth")
	if authReport["status"] != "authenticated" || authReport["api_key_store"] != "macOS Keychain" {
		t.Errorf("auth = %v", authReport)
	}
	check := findCheck(t, report, "api_key_store")
	if check == nil || check["status"] != "pass" {
		t.Errorf("api_key_store check = %v, want pass", check)
	}
}

func TestDoctorReportsForcedFileKeyLocation(t *testing.T) {
	doctorAuthHarness(t, "work")
	t.Setenv("ORQ_CREDENTIAL_STORE", "file")
	bartolocli.Creds.Set("profiles.work.type", "apikey")
	bartolocli.Creds.Set("profiles.work.api_key", "sk-orq-x")

	report := runDoctorJSON(t)
	authReport := doctorSection(t, report, "auth")
	if want := "credentials.json (ORQ_CREDENTIAL_STORE=file)"; authReport["api_key_store"] != want {
		t.Errorf("auth.api_key_store = %v, want %q", authReport["api_key_store"], want)
	}
}
