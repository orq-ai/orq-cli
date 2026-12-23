package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
	"orq/cli/custom/skills"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

func TestPartitionConnectArgs(t *testing.T) {
	for name, tc := range map[string]struct {
		args    []string
		agents  []string
		caps    []string
		wantErr bool
	}{
		"empty":        {args: nil},
		"agents only":  {args: []string{"claude", "kimi"}, agents: []string{"claude", "kimi"}},
		"caps only":    {args: []string{"gateway", "capture"}, caps: []string{"gateway", "capture"}},
		"otel alias":   {args: []string{"otel", "capture"}, caps: []string{"capture"}},
		"mixed":        {args: []string{"claude", "gateway"}, agents: []string{"claude"}, caps: []string{"gateway"}},
		"tracing gone": {args: []string{"tracing"}, wantErr: true},
		"case folded":  {args: []string{"Claude", "GATEWAY"}, agents: []string{"claude"}, caps: []string{"gateway"}},
		"dedup":        {args: []string{"claude", "claude"}, agents: []string{"claude"}},
		"garbage":      {args: []string{"clod"}, wantErr: true},
		"flag-like":    {args: []string{"--gateway"}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			agents, caps, err := partitionConnectArgs(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if strings.Join(agents, ",") != strings.Join(tc.agents, ",") {
				t.Errorf("agents = %v, want %v", agents, tc.agents)
			}
			if strings.Join(caps, ",") != strings.Join(tc.caps, ",") {
				t.Errorf("caps = %v, want %v", caps, tc.caps)
			}
		})
	}
}

// codingModelCatalogueJSON is the one model the fixture servers below hand
// back for a /models call: enough for writeProvider to have something to wire.
const codingModelCatalogueJSON = `[{"provider":"anthropic","model_id":"claude-sonnet-4-6","refId":"anthropic/claude-sonnet-4-6",
 "model_type":"chat","enabled":true,"is_active":true,"has_functions":true,
 "metadata":{"context_window":200000,"max_output_tokens":64000}}]`

// connectHarness sets up an isolated $HOME, credentials store, and formatter
// for a connect/disconnect test against srv, and returns the temp $HOME so
// callers can inspect what got written into an agent's config file.
func connectHarness(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	home := connectStatusHarness(t)
	viper.Set("profile", "")
	t.Setenv("ORQ_API_BASE_URL", srv.URL)
	origServer, origSource := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "env")
	t.Cleanup(func() { auth.SetServer(origServer, origSource) })
	return home
}

func saveConnectSession(t *testing.T, apiBase, workspace, gatewayKey, gatewayWorkspace string) {
	t.Helper()
	expiresAt := time.Now().Add(time.Hour).Format(time.RFC3339)
	if err := auth.SaveSession(&auth.Session{
		Version: 1, APIBaseURL: apiBase, V1BaseURL: apiBase, AuthBaseURL: apiBase, ProfileBaseURL: apiBase,
		User: &auth.SessionUser{ID: "u1", Email: "user@example.com"}, Workspaces: []map[string]any{{"key": workspace}},
		ActiveWorkspaceKey: &workspace, RefreshToken: "refresh-token",
		BootstrapToken:  auth.StoredAccessToken{Token: "bootstrap-token", ExpiresAt: expiresAt},
		WorkspaceTokens: map[string]auth.StoredAccessToken{workspace: {Token: "session-token-" + workspace, ExpiresAt: expiresAt}},
		GatewayKey:      gatewayKey, GatewayWorkspace: gatewayWorkspace,
	}); err != nil {
		t.Fatal(err)
	}
}

// The subcommand's documented case, through the new verb: a saved key and no
// --api-key wires the provider with the saved key.
func TestConnectWiresTheSavedKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "ProfileService") {
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"user@example.com","workspaces":[{"key":"acme"}]}}`)
			return
		}
		if strings.Contains(r.URL.Path, "model") {
			fmt.Fprint(w, codingModelCatalogueJSON)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	home := connectHarness(t, srv)
	saveConnectSession(t, srv.URL, "acme", "sk-orq-SAVED", "")

	cmd := NewConnectCommand()
	cmd.SetArgs([]string{"kimi"})
	out := captureOutput(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Fatalf("connect: %v", err)
		}
	})
	if !strings.Contains(out, "workspace acme") {
		t.Errorf("piped connect suppressed progress output:\n%s", out)
	}

	data, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if err != nil {
		t.Fatalf("provider not wired: %v", err)
	}
	if !strings.Contains(string(data), "sk-orq-SAVED") {
		t.Error("saved key did not reach the config")
	}

	// The inverse: disconnect removes both halves and reports them.
	dcmd := NewDisconnectCommand()
	dcmd.SetArgs([]string{"kimi"})
	if err := dcmd.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".kimi-code", "config.toml")); !os.IsNotExist(err) {
		t.Error("provider config survives disconnect")
	}
}

// connect is the only place the provider config is written, so it is the only
// place that can record which workspace an agent was wired for.
func TestConnectRecordsAgentWiring(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "ProfileService") {
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"user@example.com","workspaces":[{"key":"acme"}]}}`)
			return
		}
		if strings.Contains(r.URL.Path, "model") {
			fmt.Fprint(w, codingModelCatalogueJSON)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	connectHarness(t, srv)
	saveConnectSession(t, srv.URL, "acme", "sk-orq-SAVED", "acme")

	cmd := NewConnectCommand()
	cmd.SetArgs([]string{"kimi"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}

	if ws, _ := agentWiring("kimi"); ws != "acme" {
		t.Errorf("agentWiring workspace = %q, want acme", ws)
	}

	// disconnect removes the provider config, so the wiring record must go
	// with it: otherwise a stale record outlives the config it described.
	dcmd := NewDisconnectCommand()
	dcmd.SetArgs([]string{"kimi"})
	if err := dcmd.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if ws, keyID := agentWiring("kimi"); ws != "" || keyID != "" {
		t.Errorf("agentWiring after disconnect = (%q, %q), want empty", ws, keyID)
	}
}

// --api-key supplies a bearer with no resolvable workspace, so the record must
// be empty rather than the saved key's workspace, which this run did not use.
func TestConnectWithAPIKeyRecordsEmptyWorkspace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "ProfileService") {
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"user@example.com","workspaces":[{"key":"acme"}]}}`)
			return
		}
		if strings.Contains(r.URL.Path, "model") {
			fmt.Fprint(w, codingModelCatalogueJSON)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	connectHarness(t, srv)
	// A saved key with a workspace exists, but --api-key below must win as the
	// bearer, and the record must reflect that this run used a key that is not it.
	saveConnectSession(t, srv.URL, "acme", "sk-orq-SAVED", "acme")

	cmd := NewConnectCommand()
	cmd.SetArgs([]string{"kimi", "--api-key", "sk-orq-SUPPLIED"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}

	if ws, _ := agentWiring("kimi"); ws != "" {
		t.Errorf("agentWiring workspace = %q, want empty for an --api-key run", ws)
	}
}

// TestWorkspaceSupersessionEndToEnd walks the whole flow in one process, where
// the other tests each cover a single seam: connect records workspace A, the
// session moves to B, ResolveCredentials returns B's token, and
// codingAgentChecks reports the agent still pinned to A.
func TestWorkspaceSupersessionEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "ProfileService"):
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"user@example.com","workspaces":[{"key":"A"},{"key":"B"}]}}`)
		case strings.Contains(r.URL.Path, "model"):
			fmt.Fprint(w, codingModelCatalogueJSON)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	connectHarness(t, srv)
	saveConnectSession(t, srv.URL, "A", "sk-orq-SAVED", "A")

	// Connect against workspace A using the gateway key stored on that
	// resolved-server session, and record the key's own workspace.
	cmd := NewConnectCommand()
	cmd.SetArgs([]string{"kimi"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if ws, _ := agentWiring("kimi"); ws != "A" {
		t.Fatalf("agentWiring after connect = %q, want A", ws)
	}

	// The session moves to B — 'orq workspace use B' — without anyone rewiring
	// kimi. sk-orq-SAVED, minted for A, is what's still exported.
	session, err := auth.ReadSession()
	if err != nil || session == nil {
		t.Fatalf("session missing: %v", err)
	}
	workspaceB := "B"
	session.ActiveWorkspaceKey = &workspaceB
	session.Workspaces = []map[string]any{{"key": "A"}, {"key": "B"}}
	session.WorkspaceTokens["B"] = auth.StoredAccessToken{Token: "session-token-B", ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339)}
	if err := auth.SaveSession(session); err != nil {
		t.Fatal(err)
	}

	// A nested `orq launch` (or the doctor check below) must follow the
	// session, not the exported key still sitting in the shell.
	getenv := func(k string) string {
		if k == "ORQ_API_KEY" {
			return "sk-orq-SAVED"
		}
		return ""
	}
	creds, err := launch.ResolveCredentials(getenv)
	if err != nil {
		t.Fatalf("ResolveCredentials: %v", err)
	}
	if creds.APIKey != "session-token-B" || creds.Kind != launch.CredentialSessionToken {
		t.Errorf("credentials did not follow the session: %+v", creds)
	}
	if creds.Workspace != "B" {
		t.Errorf("Workspace = %q, want B", creds.Workspace)
	}
	if creds.SupersededWorkspace != "A" {
		t.Errorf("SupersededWorkspace = %q, want A", creds.SupersededWorkspace)
	}

	// kimi's own config is untouched — still pinned to A — so doctor must
	// name exactly one info row for it, never a warn.
	var infoRows, warnRows int
	for _, c := range codingAgentChecks("B") {
		if c.ID != "agent_workspace_kimi" {
			continue
		}
		switch c.Status {
		case "info":
			infoRows++
		case "warn":
			warnRows++
		}
	}
	if infoRows != 1 || warnRows != 0 {
		t.Errorf("agent_workspace_kimi rows: info=%d warn=%d, want info=1 warn=0", infoRows, warnRows)
	}
}

// connectStatusHarness sets up bartolo state without a network round trip,
// for status tests that only need agentWiring's record and files already on
// disk — the full connect flow that writes both is exercised elsewhere.
func connectStatusHarness(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	viper.Set("config-directory", t.TempDir())
	t.Cleanup(func() { viper.Set("config-directory", "") })
	if bartolocli.Creds == nil {
		bartolocli.Creds = newTestCreds(t)
		t.Cleanup(func() { bartolocli.Creds = nil })
	} else {
		// Package tests run sequentially against a shared bartolocli.Creds, and
		// callers may write a real API-key profile afterward. When this call did
		// not create the store fresh, that write would otherwise leak into the
		// next test.
		prevAPIKey := bartolocli.Creds.GetString("profiles.default.api_key")
		t.Cleanup(func() {
			bartolocli.Creds.Set("profiles.default.api_key", prevAPIKey)
		})
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)
	return home
}

// --status renders the recorded workspace, but only for a
// gateway row with a record — an agent wired with no record (wired before
// this field existed, or via --api-key) gets an empty cell, not a guess, and
// a machine with no recorded workspace at all gets no column.
func TestConnectStatusShowsWorkspaceColumn(t *testing.T) {
	home := connectStatusHarness(t)
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config", "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	kimiPath := filepath.Join(home, ".kimi-code", "config.toml")
	if _, err := writeKimiProviderTOML(kimiPath, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}
	if err := recordAgentWiring("kimi", "acme", "KEYID"); err != nil {
		t.Fatal(err)
	}
	ocPath := filepath.Join(home, ".config", "opencode", "opencode.json")
	if _, err := writeOpenCodeProviderJSON(ocPath, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}
	// opencode is wired but carries no record — the "no record" case.

	out := captureStatus(t, func() {
		cmd := NewConnectCommand()
		cmd.SetArgs([]string{"--status"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if !strings.Contains(out, "WORKSPACE") {
		t.Fatalf("no WORKSPACE column with a recorded workspace present:\n%s", out)
	}
	if !strings.Contains(out, "acme") {
		t.Errorf("kimi's recorded workspace not shown:\n%s", out)
	}
	// opencode is wired too, but carries no record, so it must render no
	// workspace value of its own — "acme" appearing more than once would mean
	// opencode's empty cell leaked kimi's value into its row.
	if n := strings.Count(out, "acme"); n != 1 {
		t.Errorf("\"acme\" appears %d times, want exactly 1 (opencode's row should render no workspace):\n%s", n, out)
	}
}

// A wholly unwired-for-workspace machine (no agent has a record) renders
// neither the column nor a value: the conditional is per-table, not per-row.
func TestConnectStatusOmitsWorkspaceColumnWithNoRecords(t *testing.T) {
	home := connectStatusHarness(t)
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	kimiPath := filepath.Join(home, ".kimi-code", "config.toml")
	if _, err := writeKimiProviderTOML(kimiPath, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}

	out := captureStatus(t, func() {
		cmd := NewConnectCommand()
		cmd.SetArgs([]string{"--status"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if strings.Contains(out, "WORKSPACE") {
		t.Errorf("WORKSPACE column rendered with no agent carrying a record:\n%s", out)
	}
}

// --dry-run resolves paths and writes nothing.
func TestConnectDryRunWritesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	cmd := NewConnectCommand()
	cmd.SetArgs([]string{"kimi", "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".kimi-code", "config.toml")); !os.IsNotExist(err) {
		t.Error("dry run wrote the provider config")
	}
}

// Naming agents is intent; a bare invocation is not. Without a TTY to ask,
// both verbs refuse rather than act on every agent the machine happens to
// have — and disconnect, the destructive one, refuses even after listing.
func TestBareInvocationsRefuseToActWithoutConsent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	for _, d := range []string{".claude", ".kimi-code"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// kimi wired, so disconnect has something to find.
	if _, err := writeKimiProviderTOML(filepath.Join(home, ".kimi-code", "config.toml"),
		"https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{})
	err := c.Execute()
	if err == nil || !strings.Contains(err.Error(), "name the agents") {
		t.Errorf("bare connect without a TTY: err = %v, want a refusal naming the agents", err)
	}

	d := NewDisconnectCommand()
	d.SetArgs([]string{})
	err = d.Execute()
	if err == nil || !strings.Contains(err.Error(), "without confirmation") {
		t.Errorf("bare disconnect without a TTY: err = %v, want a refusal", err)
	}
	// It refused, so the config survives.
	data, readErr := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if readErr != nil || !strings.Contains(string(data), launch.KimiChatProvider) {
		t.Error("a refused disconnect still removed the entry")
	}
}

// --dry-run previews without needing consent, and changes nothing.
func TestDisconnectDryRunRemovesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".kimi-code", "config.toml")
	if _, err := writeKimiProviderTOML(path, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}
	before := string(mustRead(t, path))
	resetSetupMemos(t)

	cmd := NewDisconnectCommand()
	cmd.SetArgs([]string{"--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if got := string(mustRead(t, path)); got != before {
		t.Errorf("dry run changed the file:\n%s", got)
	}
}

// Non-interactive runs never create credentials: no key and no TTY (or --yes)
// keeps the hard error naming the one-command fix.
func TestConnectNoCredentialNonInteractiveKeepsTheError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	viper.Set("config-directory", t.TempDir())
	t.Cleanup(func() { viper.Set("config-directory", "") })
	ensureCreds(t)
	resetSetupMemos(t)

	// gateway named explicitly: a request that also carries skills degrades to
	// the skills leg rather than failing, because that leg needs no credential
	// (TestKeylessBareConnectStillInstallsSkills). The hard error belongs to a
	// request that has nothing left to do without a key, which is this one.
	for _, args := range [][]string{{"kimi", "gateway"}, {"kimi", "gateway", "--yes"}} {
		cmd := NewConnectCommand()
		cmd.SetArgs(args)
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "no saved API key") {
			t.Errorf("connect %v: err = %v, want the no-saved-key error", args, err)
		}
	}
}

// Declining the inline login offer is a clean exit, not a fault: nothing
// written, nothing wired, exit 0.
func TestConnectLoginDeclinedIsACleanExit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	viper.Set("config-directory", t.TempDir())
	t.Cleanup(func() { viper.Set("config-directory", "") })
	ensureCreds(t)
	resetSetupMemos(t)

	// noInput false forces the offer; the survey prompt fails without a TTY,
	// which the CLI treats as a decline everywhere.
	opts := &setupOptions{}
	rep := newReporter(true)
	_, _, err := resolveConnectAuth(NewConnectCommand(), rep, opts)
	if !errors.Is(err, errLoginDeclined) {
		t.Fatalf("err = %v, want errLoginDeclined", err)
	}

	// The caller maps the decline to success with nothing written.
	if err := connectSelected(NewConnectCommand(), rep, opts, []string{"kimi"}, []string{capGateway}, false); err != nil {
		t.Fatalf("declined login should exit clean, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".kimi-code", "config.toml")); !os.IsNotExist(err) {
		t.Error("declined login still wired the provider")
	}
}

// ensureCreds gives bartolocli a credentials store when the test process has
// none, so savedAPIKey reads an empty profile instead of panicking.
func ensureCreds(t *testing.T) {
	t.Helper()
	if bartolocli.Creds == nil {
		bartolocli.Creds = newTestCreds(t)
		t.Cleanup(func() { bartolocli.Creds = nil })
	}
}

// --status is the read-only question disconnect --dry-run used to answer with
// a destructive verb: no prompt, no auth, no writes, exit 0 either way.
func TestConnectStatusIsReadOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	for _, d := range []string{".claude", ".kimi-code"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	resetSetupMemos(t)

	var out strings.Builder
	t.Cleanup(atTerminal(t, &out, &out))

	// Bare and without a TTY, where plain connect refuses: status just answers.
	cmd := NewConnectCommand()
	cmd.SetArgs([]string{"--status"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status on an unwired machine: %v", err)
	}
	if !strings.Contains(out.String(), "nothing wired") {
		t.Errorf("unwired machine not reported:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "detected but not wired") {
		t.Errorf("detected agents not named:\n%s", out.String())
	}
	// A header with no rows under it is a table claiming to list something.
	if strings.Contains(out.String(), "CAPABILITY") {
		t.Errorf("an unwired machine got a table header with no rows:\n%s", out.String())
	}

	path := filepath.Join(home, ".kimi-code", "config.toml")
	if _, err := writeKimiProviderTOML(path, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}
	before := string(mustRead(t, path))
	out.Reset()
	cmd = NewConnectCommand()
	cmd.SetArgs([]string{"--status"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status on a wired machine: %v", err)
	}
	if !strings.Contains(out.String(), "kimi") || !strings.Contains(out.String(), "config.toml") {
		t.Errorf("wired path not shown:\n%s", out.String())
	}
	// The glyph is set where the target is built, from the probe that found
	// the file; a row rendering the unknown-state marker means no probe
	// reached it.
	if got := statusRow(t, out.String(), "config.toml"); !strings.HasPrefix(got, "  ✓  ") {
		t.Errorf("a probed gateway did not render the pass glyph: %q", got)
	}
	if got := string(mustRead(t, path)); got != before {
		t.Errorf("--status changed a config file:\n%s", got)
	}
}

// An unwired machine gets one line, not one per registered agent.
func TestDisconnectOnAnUnwiredMachineIsQuiet(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	for _, d := range []string{".claude", ".kimi-code", ".config/opencode"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	resetSetupMemos(t)

	var out strings.Builder
	prev := bartolocli.Stderr
	bartolocli.Stderr = &out
	t.Cleanup(func() { bartolocli.Stderr = prev })

	cmd := NewDisconnectCommand()
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if n := strings.Count(out.String(), "nothing"); n > 1 {
		t.Errorf("one line expected, got %d:\n%s", n, out.String())
	}
}

// An MCP entry this CLI did not write — an old "orq" key from v4.13.10, or a
// server the user added themselves — is not ours to touch. connect and
// disconnect share those config files, and both must leave every key but
// orq-workspace exactly as they found it. An agent that was never named is not
// touched at all.
func TestForeignMCPEntriesSurviveConnectAndDisconnect(t *testing.T) {
	srv := emptyCatalogueServer(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-EXPORTED")
	t.Setenv("ORQ_API_BASE_URL", srv.URL)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	ensureCreds(t)
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	claudeConfig := filepath.Join(home, ".claude.json")
	kimiConfig := filepath.Join(home, ".kimi-code", "mcp.json")
	untouched := `{"mcpServers":{"orq":{"type":"http","url":"https://api.orq.ai/v2/mcp"}}}`
	if err := os.WriteFile(claudeConfig, []byte(untouched), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kimiConfig, []byte(`{"mcpServers":{"orq":{"url":"https://api.orq.ai/v2/mcp","bearerTokenEnvVar":"ORQ_API_KEY"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Compared field by field, not just for presence: a write that kept the key
	// and mangled the value inside it — dropping bearerTokenEnvVar, rewriting
	// the url — is the corruption this test exists to catch.
	foreign := mcpServersIn(t, kimiConfig)["orq"]

	// Twice: the second write must be idempotent, not a second entry.
	for range 2 {
		cmd := NewConnectCommand()
		cmd.SetArgs([]string{"kimi"})
		_ = cmd.Execute() // the catalogue is empty, so the gateway leg fails; the MCP leg must not
	}
	if servers := mcpServersIn(t, kimiConfig); servers[launch.MCPServerName] == nil {
		t.Errorf("connect did not write %s: %v", launch.MCPServerName, servers)
	} else if !reflect.DeepEqual(servers["orq"], foreign) {
		t.Errorf("connect changed the foreign entry:\n got: %v\nwant: %v", servers["orq"], foreign)
	}

	d := NewDisconnectCommand()
	d.SetArgs([]string{"kimi"})
	_ = d.Execute()

	servers := mcpServersIn(t, kimiConfig)
	if servers[launch.MCPServerName] != nil {
		t.Errorf("disconnect left %s behind: %v", launch.MCPServerName, servers)
	}
	if !reflect.DeepEqual(servers["orq"], foreign) {
		t.Errorf("disconnect changed the foreign entry:\n got: %v\nwant: %v", servers["orq"], foreign)
	}
	// claude was never named, so nothing in this run may have opened its config.
	if got := string(mustRead(t, claudeConfig)); got != untouched {
		t.Errorf("claude config changed:\n got: %s\nwant: %s", got, untouched)
	}
}

// mcpServersIn reads the mcpServers map out of a JSON config, so a test can ask
// which entries survived rather than compare bytes a rewrite reformats.
func mcpServersIn(t *testing.T, path string) map[string]any {
	t.Helper()
	var cfg struct {
		MCPServers map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(mustRead(t, path), &cfg); err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return cfg.MCPServers
}

// claude has no gateway provider config — it reads the endpoint from its
// environment — so connect cannot wire it. Offering it, or reporting it as
// "detected but not wired", promises a wire that cannot exist.
func TestUnconnectableAgentsAreNotOffered(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	for _, d := range []string{".claude", ".kimi-code"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	resetSetupMemos(t)

	got := detectedAgents()
	if len(got) != 1 || got[0] != "kimi" {
		t.Errorf("detected = %v, want only the connectable agent", got)
	}
	// Still addressable by name, so `orq connect claude` explains itself
	// instead of failing at parse time with "not an agent".
	if _, _, err := partitionConnectArgs([]string{"claude"}); err != nil {
		t.Errorf("claude stopped parsing as an agent: %v", err)
	}
}

// Removing the config removes the wire, not the credential. Saying only
// "removed" leaves the user modelling a machine with no orq credential on it,
// while the key stays valid and saved.
func TestDisconnectSaysTheKeySurvives(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := writeKimiProviderTOML(filepath.Join(home, ".kimi-code", "config.toml"),
		"https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}
	credsHarness(t)
	ensureFormatter(t)
	if err := saveGatewayKeyProfile(diskLogin(t), "sk-orq-SAVED", "01HZXW2K7Y8Q9M0N1P2R3S4T5V", time.Now().Add(90*24*time.Hour), "acme", ""); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	var out strings.Builder
	prev := bartolocli.Stderr
	bartolocli.Stderr = &out
	t.Cleanup(func() { bartolocli.Stderr = prev })

	cmd := NewDisconnectCommand()
	cmd.SetArgs([]string{"kimi"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "not revoked") {
		t.Errorf("disconnect implied the credential went with the config:\n%s", got)
	}
	// The remedy names the key it would remove, so it can be acted on.
	if !strings.Contains(got, "orq api-keys delete 01HZXW2K7Y8Q9M0N1P2R3S4T5V") {
		t.Errorf("no actionable way to revoke the surviving key:\n%s", got)
	}
}

// With no key saved there is nothing surviving to warn about, and a note about
// a credential the machine does not have is noise.
func TestDisconnectStaysQuietWithNoSavedKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := writeKimiProviderTOML(filepath.Join(home, ".kimi-code", "config.toml"),
		"https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}
	credsHarness(t)
	ensureFormatter(t)
	resetSetupMemos(t)

	var out strings.Builder
	prev := bartolocli.Stderr
	bartolocli.Stderr = &out
	t.Cleanup(func() { bartolocli.Stderr = prev })

	cmd := NewDisconnectCommand()
	cmd.SetArgs([]string{"kimi"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if strings.Contains(out.String(), "not revoked") {
		t.Errorf("warned about a key that does not exist:\n%s", out.String())
	}
}

// ensureFormatter gives bartolocli an output formatter when the test process
// has none, so emit does not nil-panic.
func ensureFormatter(t *testing.T) {
	t.Helper()
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
}

// "agents" is orq's own entity — the platform Agents you build and invoke.
// Using it for coding agents made `orq disconnect -o json` read like a listing of
// those. The payload also has to carry the surviving key, or a script sees a
// clean removal where the terminal was told a live credential remains.
func TestDisconnectPayloadNamesCodingAgentsAndTheRetainedKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := writeKimiProviderTOML(filepath.Join(home, ".kimi-code", "config.toml"),
		"https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}
	credsHarness(t)
	ensureFormatter(t)
	if err := saveGatewayKeyProfile(diskLogin(t), "sk-orq-SAVED", "01HZXW2K7Y8Q9M0N1P2R3S4T5V", time.Now().Add(90*24*time.Hour), "acme", ""); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	var out strings.Builder
	prev := bartolocli.Stdout
	bartolocli.Stdout = &out
	t.Cleanup(func() { bartolocli.Stdout = prev })

	// `-o` is a root flag; a subcommand run standalone has no TTY, so emit
	// produces the structured payload anyway.
	cmd := NewDisconnectCommand()
	cmd.SetArgs([]string{"kimi"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}

	var payload struct {
		CodingAgents []struct {
			Agent   string   `json:"agent"`
			Removed []string `json:"removed"`
		} `json:"coding_agents"`
		Agents any `json:"agents"`
		APIKey struct {
			Retained bool   `json:"retained"`
			KeyID    string `json:"key_id"`
		} `json:"api_key"`
	}
	if err := json.Unmarshal([]byte(out.String()), &payload); err != nil {
		t.Fatalf("payload is not JSON: %v\n%s", err, out.String())
	}
	if payload.Agents != nil {
		t.Error("payload still uses 'agents', which is the orq Agents entity")
	}
	if len(payload.CodingAgents) != 1 || payload.CodingAgents[0].Agent != "kimi" {
		t.Fatalf("coding_agents = %+v", payload.CodingAgents)
	}
	// A list, not "gateway+mcp": a caller should not have to split on a
	// separator we invented.
	if len(payload.CodingAgents[0].Removed) != 1 || payload.CodingAgents[0].Removed[0] != "gateway" {
		t.Errorf("removed = %v, want a list of capability names", payload.CodingAgents[0].Removed)
	}
	if !payload.APIKey.Retained || payload.APIKey.KeyID != "01HZXW2K7Y8Q9M0N1P2R3S4T5V" {
		t.Errorf("api_key = %+v, want the surviving key named", payload.APIKey)
	}
}

// The two filters connect and disconnect already applied, missed on --status:
// a tracing-only run left caps as ["tracing"] and found no gateway target, and
// a named claude fell through to "detected but not wired" for a wire that
// cannot exist.
func TestConnectStatusAppliesTheSameFiltersAsConnect(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	for _, d := range []string{".claude", ".kimi-code"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	resetSetupMemos(t)
	path := filepath.Join(home, ".kimi-code", "config.toml")
	if _, err := writeKimiProviderTOML(path, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	t.Cleanup(atTerminal(t, &out, &out))

	run := func(args ...string) string {
		out.Reset()
		cmd := NewConnectCommand()
		cmd.SetArgs(append([]string{"--status"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("status %v: %v", args, err)
		}
		return out.String()
	}

	// Scoped to one capability, the answer is about that capability: the kimi
	// gateway on this machine is not an otel wire and must not be reported as
	// one.
	if got := run("otel"); !strings.Contains(got, "nothing wired") {
		t.Errorf("--status otel counted another capability's wire:\n%s", got)
	}
	// claude's gateway is opt-in but real: asked about by name, the remedy is
	// the command that wires it.
	if got := run("claude", "gateway"); !strings.Contains(got, "orq connect claude gateway") {
		t.Errorf("claude's unwired gateway should point at the command that wires it:\n%s", got)
	}
}

// Naming an agent asks about that agent, so a machine-wide verdict overstates
// what was looked at.
func TestNothingWiredIsScopedToTheAgentsNamed(t *testing.T) {
	if got := nothingWired(false, []string{"kimi"}); got != "nothing wired on this machine" {
		t.Errorf("bare run: %q", got)
	}
	if got := nothingWired(true, []string{"codex"}); got != "nothing wired for codex" {
		t.Errorf("named run: %q", got)
	}
}

// Logout leaves kimi's config holding the key literally, and until now only
// printed a line telling the user to run disconnect themselves. The offer is
// default-no and skipped without a TTY: signing out is routine, rewriting
// another program's config on the way past is not.
func TestDisconnectOnLogoutNeedsConsent(t *testing.T) {
	wire := func(t *testing.T) (home, path string) {
		t.Helper()
		home = t.TempDir()
		t.Setenv("HOME", home)
		t.Chdir(t.TempDir())
		resetSetupMemos(t)
		path = filepath.Join(home, ".kimi-code", "config.toml")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := writeKimiProviderTOML(path, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
			t.Fatal(err)
		}
		return home, path
	}

	t.Run("no TTY leaves the config alone", func(t *testing.T) {
		_, path := wire(t)
		if rows, _ := disconnectOnLogout(&setupOptions{noInput: true}, false); rows != nil {
			t.Errorf("removed without consent: %+v", rows)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("config removed in a non-interactive logout: %v", err)
		}
	})

	t.Run("--disconnect removes without asking", func(t *testing.T) {
		_, path := wire(t)
		rows, _ := disconnectOnLogout(&setupOptions{noInput: true}, true)
		if len(rows) == 0 {
			t.Fatal("--disconnect removed nothing")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("config survived --disconnect: %v", err)
		}
	})

	// --yes means "do not ask me about signing out". Reading it as consent to
	// rewrite another program's config would be a far larger yes than the one
	// given; asking anyway hung every script that passes it.
	t.Run("--yes suppresses the question rather than answering it", func(t *testing.T) {
		_, path := wire(t)
		if rows, _ := disconnectOnLogout(&setupOptions{yes: true}, false); rows != nil {
			t.Errorf("--yes was taken as consent to remove: %+v", rows)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("config removed under --yes: %v", err)
		}
	})

	t.Run("nothing wired asks nothing", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Chdir(t.TempDir())
		resetSetupMemos(t)
		// noInput false and no TTY in tests: reaching the prompt at all would hang
		// or return the default, so a nil here proves the wired check ran first.
		if rows, _ := disconnectOnLogout(&setupOptions{}, false); rows != nil {
			t.Errorf("offered a removal with nothing wired: %+v", rows)
		}
	})
}

// disconnectOnLogout was widened from gateway-only to every available
// capability, so it now deletes MCP entries and installed skills too. The
// preview the user consents to lists all three; so must the removal.
func TestDisconnectOnLogoutCoversEveryCapability(t *testing.T) {
	wire := func(t *testing.T) (mcpPath, providerPath string) {
		t.Helper()
		home, _ := mcpMachine(t, ".kimi-code")
		providerPath = filepath.Join(home, ".kimi-code", "config.toml")
		if _, err := writeKimiProviderTOML(providerPath, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
			t.Fatal(err)
		}
		kimi, ok := lookupAgent("kimi")
		if !ok {
			t.Fatal("kimi not in registry")
		}
		mcpPath, err := kimi.mcpConfig(true)
		if err != nil {
			t.Fatal(err)
		}
		if err := kimi.writeMCP(mcpPath, launch.DefaultMCPURL); err != nil {
			t.Fatal(err)
		}
		return mcpPath, providerPath
	}

	t.Run("--disconnect removes the mcp entry as well as the gateway", func(t *testing.T) {
		mcpPath, providerPath := wire(t)
		rows, _ := disconnectOnLogout(&setupOptions{noInput: true}, true)
		if len(rows) == 0 {
			t.Fatal("--disconnect removed nothing")
		}
		if _, err := os.Stat(providerPath); !os.IsNotExist(err) {
			t.Errorf("gateway config survived --disconnect: %v", err)
		}
		kimi, _ := lookupAgent("kimi")
		if kimi.mcpPresent(mcpPath) {
			t.Error("the MCP entry survived --disconnect")
		}
	})

	t.Run("a refusal leaves the mcp entry alone", func(t *testing.T) {
		mcpPath, _ := wire(t)
		if rows, _ := disconnectOnLogout(&setupOptions{yes: true}, false); rows != nil {
			t.Errorf("--yes was taken as consent: %+v", rows)
		}
		kimi, _ := lookupAgent("kimi")
		if !kimi.mcpPresent(mcpPath) {
			t.Error("the MCP entry was removed by a logout nobody consented to")
		}
	})
}

// "opencode removed" reads as though the agent itself had been uninstalled.
// orq is what is removed; the agent is where from.
func TestRemovalNamesOrqAsTheThingRemoved(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	resetSetupMemos(t)
	path := filepath.Join(home, ".kimi-code", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := writeKimiProviderTOML(path, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	removeWiring(&reporter{w: &out}, []string{"kimi"}, []string{capGateway}, &setupOptions{}, false)
	got := out.String()
	if !strings.HasPrefix(strings.TrimSpace(got), "✓ orq removed from") {
		t.Errorf("the agent reads as the thing removed:\n%s", got)
	}
	// No preview ran, so this line is the only record of where it came from.
	if !strings.Contains(got, "config.toml") {
		t.Errorf("nothing said where orq was removed from:\n%s", got)
	}
}

func TestConnectSkillsInstallsAndDisconnectRemoves(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect claude skills: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".claude", "skills"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("no skills installed: %v %d", err, len(entries))
	}

	d := NewDisconnectCommand()
	d.SetArgs([]string{"claude", "skills", "--yes"})
	if err := d.Execute(); err != nil {
		t.Fatalf("disconnect claude skills: %v", err)
	}
	entries, err = os.ReadDir(filepath.Join(home, ".claude", "skills"))
	if err == nil && len(entries) != 0 {
		t.Errorf("disconnect left %d entries behind", len(entries))
	}
}

// claude has no gateway provider config, so naming it alongside "gateway" and
// "skills" must not lose the skills leg: reportUnwirableAgents used to drop
// the whole agent whenever gateway was requested at all, which silently
// skipped skills removal for an agent combining a real capability with an
// unwirable one.
func TestDisconnectCombinesGatewayAndSkillsForClaude(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect claude skills: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".claude", "skills"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("no skills installed: %v %d", err, len(entries))
	}

	d := NewDisconnectCommand()
	d.SetArgs([]string{"claude", "gateway", "skills", "--yes"})
	if err := d.Execute(); err != nil {
		t.Fatalf("disconnect claude gateway skills: %v", err)
	}
	entries, err = os.ReadDir(filepath.Join(home, ".claude", "skills"))
	if err == nil && len(entries) != 0 {
		t.Errorf("gateway+skills disconnect left %d skill entries behind", len(entries))
	}
}

// The status equivalent of the disconnect case above: claude's missing
// gateway config must not suppress the skills it does carry.
func TestConnectStatusReportsSkillsAlongsideAnUnwirableGateway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect claude skills: %v", err)
	}

	var out strings.Builder
	t.Cleanup(atTerminal(t, &out, &out))

	status := NewConnectCommand()
	status.SetArgs([]string{"--status", "claude", "gateway", "skills"})
	if err := status.Execute(); err != nil {
		t.Fatalf("status claude gateway skills: %v", err)
	}
	got := out.String()
	if strings.Contains(got, "not wired") {
		t.Errorf("skills wiring went unreported, claude read as entirely unwired:\n%s", got)
	}
	if !strings.Contains(got, "skills") {
		t.Errorf("status did not report the skills capability:\n%s", got)
	}
}

// At a terminal the friendly report cannot be filtered, so --jmespath has to
// reach the formatter; -o table asks for what a plain run already shows.
func TestConnectStatusAtATerminalHonoursJMESPathAndTable(t *testing.T) {
	connectStatusHarness(t)
	t.Setenv(outputFormatEnvVar, "")
	wire := NewConnectCommand()
	wire.SetArgs([]string{"claude", "skills"})
	if err := wire.Execute(); err != nil {
		t.Fatalf("connect claude skills: %v", err)
	}

	// The global flags, registered by bartolo's own function so that they
	// reach viper the way they do in the real CLI.
	previousRoot := bartolocli.Root
	newRoot := func() *cobra.Command {
		bartolocli.Root = &cobra.Command{Use: "orq"}
		bartolocli.AddGlobalFlag("output-format", "o", "", "")
		bartolocli.AddGlobalFlag("jmespath", "j", "", "")
		connect := NewConnectCommand()
		bartolocli.Root.AddCommand(connect)
		return bartolocli.Root
	}
	t.Cleanup(func() {
		newRoot() // leaves viper bound to flags nothing has set
		bartolocli.Root = previousRoot
	})
	status := func(flags ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		defer atTerminal(t, &stdout, &stderr)()
		root := newRoot()
		root.SetArgs(append([]string{"connect", "status", "claude", "skills"}, flags...))
		if err := root.Execute(); err != nil {
			t.Fatalf("status %v: %v", flags, err)
		}
		return stdout.String()
	}

	plain := status()
	if !strings.Contains(plain, "CAPABILITY") {
		t.Fatalf("plain run is not the friendly report:\n%s", plain)
	}
	if table := status("-o", "table"); table != plain {
		t.Errorf("-o table = %q, want the plain run %q", table, plain)
	}
	filtered := status("--jmespath", "wired[].agent")
	var agents []string
	if err := json.Unmarshal([]byte(filtered), &agents); err != nil || !slices.Equal(agents, []string{"claude"}) {
		t.Errorf("--jmespath stdout = %q, want only [\"claude\"] (%v)", filtered, err)
	}
}

// --jmespath shapes what is printed; it must not answer the questions that
// decide what gets written.
func TestConnectJMESPathStillAsksAtATerminal(t *testing.T) {
	otelMachine(t)
	useFakeClaudePlugins(t, &fakeClaudePlugins{})
	t.Chdir(gitRepo(t))
	previousTTY := hasInteractiveTTY
	hasInteractiveTTY = func() bool { return true }
	t.Cleanup(func() { hasInteractiveTTY = previousTTY })
	viper.Set("jmespath", "length(@) > `0`")
	t.Cleanup(func() { viper.Set("jmespath", nil) })

	var asked []string
	opts := &setupOptions{
		pickCapsFn: func(q string, _, _ []string) ([]string, error) {
			asked = append(asked, q)
			return []string{capabilityLabels()[capCapture]}, nil
		},
		confirmFn: func(q string, _ bool) bool {
			asked = append(asked, q)
			return true
		},
	}
	var stdout, stderr bytes.Buffer
	defer atTerminal(t, &stdout, &stderr)()

	if err := runConnect(NewConnectCommand(), opts, []string{"claude"}, false); err != nil {
		t.Fatalf("connect: %v\n%s", err, stderr.String())
	}
	if len(asked) != 2 || !strings.Contains(asked[0], "What should orq connect") || !strings.Contains(asked[1], "Link commits in") {
		t.Fatalf("connect asked %q, want the capability menu then git linking", asked)
	}
	if got := strings.TrimSpace(stdout.String()); got != "true" {
		t.Errorf("connect stdout = %q, want the filtered result", got)
	}

	asked = nil
	stdout.Reset()
	if err := runDisconnect(NewDisconnectCommand(), opts, []string{"claude", "capture"}, false); err != nil {
		t.Fatalf("disconnect: %v\n%s", err, stderr.String())
	}
	if len(asked) != 1 || !strings.Contains(asked[0], "Remove the orq git hooks") {
		t.Fatalf("disconnect asked %q, want the git unlinking offer", asked)
	}
	if got := strings.TrimSpace(stdout.String()); got != "true" {
		t.Errorf("disconnect stdout = %q, want the filtered result", got)
	}
}

func TestConnectSkillsDryRunWritesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills", "--dry-run"})
	if err := c.Execute(); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills")); !os.IsNotExist(err) {
		t.Error("dry run created the skills directory")
	}
}

// captureOutput collects what a command's reporter writes, so a test can
// assert on the report rather than on the filesystem. connect and disconnect
// report on bartolocli.Stderr (see splash.go's newReporter), so this redirects
// that stream rather than piping the process's real stdout.
func captureOutput(t *testing.T, fn func()) string {
	t.Helper()
	var out strings.Builder
	prev := bartolocli.Stderr
	bartolocli.Stderr = &out
	t.Cleanup(func() { bartolocli.Stderr = prev })
	fn()
	return out.String()
}

// atTerminal reads the two streams as a person at a terminal would, with colour
// off so a row can be matched on its glyph. It returns the undo.
func atTerminal(t *testing.T, stdout, stderr io.Writer) (restore func()) {
	t.Setenv("NO_COLOR", "1")
	prevOut, prevErr, prevHuman := bartolocli.Stdout, bartolocli.Stderr, humanOutput
	bartolocli.Stdout, bartolocli.Stderr, humanOutput = stdout, stderr, func() bool { return true }
	return func() { bartolocli.Stdout, bartolocli.Stderr, humanOutput = prevOut, prevErr, prevHuman }
}

// captureStatus is captureOutput for a status report.
func captureStatus(t *testing.T, fn func()) string {
	t.Helper()
	var out strings.Builder
	defer atTerminal(t, &out, &out)()
	fn()
	return out.String()
}

func TestConnectStatusGroupsByAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Connecting skills, unlike --status, needs a resolvable credential (see
	// resolveConnectAuth): the other "claude skills" connect fixtures in this
	// file all set a fake key rather than leaving ORQ_API_KEY empty.
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	status, err := skills.ReadStatus()
	if err != nil || status == nil {
		t.Fatalf("ReadStatus() = %+v, %v", status, err)
	}
	wantVersion := status.Version
	if len(wantVersion) > 7 {
		wantVersion = wantVersion[:7]
	}

	out := captureStatus(t, func() {
		s := NewConnectCommand()
		// caps defaults to gateway alone when none are named (see
		// runConnectStatus), so skills must be named explicitly to show up —
		// same as TestConnectStatusReportsSkillsAlongsideAnUnwirableGateway.
		s.SetArgs([]string{"claude", "skills", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if !strings.Contains(out, "claude") || !strings.Contains(out, "skills") {
		t.Errorf("status did not report claude's skills:\n%s", out)
	}
	if !strings.Contains(out, "skills version "+wantVersion) {
		t.Errorf("status did not report installed skills version %q:\n%s", wantVersion, out)
	}
}

func TestConnectStatusOmitsSkillsVersionWhenSkillsWereNotRequested(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}

	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"claude", "mcp", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if strings.Contains(out, "skills version") {
		t.Errorf("MCP-only status reported unrelated skills metadata:\n%s", out)
	}
}

// A manifest entry whose path no longer exists is a broken link: the skill
// stopped working silently until something happens to look. --status must
// surface it as a warning instead of staying quiet.
func TestConnectStatusWarnsAboutMissingSkillLinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}

	m, err := skills.LoadManifest()
	if err != nil || m == nil || len(m.Links) == 0 {
		t.Fatalf("expected a populated manifest, got %+v, err=%v", m, err)
	}
	broken := m.Links[0]
	if err := os.RemoveAll(broken.Path); err != nil {
		t.Fatal(err)
	}

	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"claude", "skills", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if !strings.Contains(out, "recorded but not installed") {
		t.Errorf("status did not warn about the missing link:\n%s", out)
	}
	if !strings.Contains(out, "orq connect skills") {
		t.Errorf("status did not point at the fix:\n%s", out)
	}
	if got := statusRow(t, out, "~/.claude/skills"); !strings.HasPrefix(got, "  !  ") {
		t.Errorf("skills row did not carry the warn glyph: %q", got)
	}
}

// statusRow returns the --status table row naming want. Table rows are
// indented under the marker gutter and the reporter's own warn/info lines
// start at column zero, so an assertion that greps the whole capture for a
// glyph cannot tell the two apart — and would go green on a hardcoded row
// glyph the moment the reporter's lines are indented to match the table.
func statusRow(t *testing.T, out, want string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "  ") && strings.Contains(line, want) {
			return line
		}
	}
	t.Fatalf("no table row naming %q:\n%s", want, out)
	return ""
}

// A foreign link is the case with no warning line at all: the missing-link
// report covers only LinkMissing, so the table row's glyph is the sole place
// the breakage can surface. It must warn, not claim health nobody measured.
//
// A gateway is wired alongside it to pin the other half of the rule: one bad
// skills directory taints its own row and no other, and a row whose probe did
// succeed still says so.
func TestConnectStatusWarnsAboutForeignSkillLinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	for _, d := range []string{".claude", ".kimi-code"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	gateway := filepath.Join(home, ".kimi-code", "config.toml")
	if _, err := writeKimiProviderTOML(gateway, "https://api.orq.ai/v3/router", "sk-k", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}

	m, err := skills.LoadManifest()
	if err != nil || m == nil || len(m.Links) == 0 {
		t.Fatalf("expected a populated manifest, got %+v, err=%v", m, err)
	}
	taken := m.Links[0]
	if err := os.RemoveAll(taken.Path); err != nil {
		t.Fatal(err)
	}
	// Something else now occupies the recorded path: neither our symlink nor
	// a copy carrying our marker.
	if err := os.MkdirAll(taken.Path, 0o755); err != nil {
		t.Fatal(err)
	}

	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if strings.Contains(out, "recorded but not installed") {
		t.Fatalf("a foreign link is not a missing one; the premise of this test is off:\n%s", out)
	}
	if got := statusRow(t, out, "~/.claude/skills"); !strings.HasPrefix(got, "  !  ") {
		t.Errorf("skills row did not carry the warn glyph: %q", got)
	}
	if got := statusRow(t, out, "config.toml"); !strings.HasPrefix(got, "  ✓  ") {
		t.Errorf("a probed gateway lost its pass glyph to another row's breakage: %q", got)
	}
	// A warned row without a reason is a warning the user cannot act on.
	if !strings.Contains(out, "orq did not put there") {
		t.Errorf("the foreign link got a warn glyph but no cause:\n%s", out)
	}
	if !strings.Contains(out, "orq disconnect skills") {
		t.Errorf("the foreign link got no remedy — connect cannot repair a path orq does not own:\n%s", out)
	}

	// The foreign report is scoped like the missing one: kimi is not a shared
	// reader, so naming it must not surface claude's broken link.
	scoped := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"kimi", "skills", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status kimi skills: %v", err)
		}
	})
	if strings.Contains(scoped, "orq did not put there") {
		t.Errorf("status kimi surfaced claude's foreign link:\n%s", scoped)
	}
}

// A stale fingerprint means the installed set is from an older CLI. It is the
// third state that must not read as healthy, and unlike missing and foreign it
// taints every recorded directory at once rather than one of them.
func TestConnectStatusWarnsAboutStaleSkillInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	m, err := skills.LoadManifest()
	if err != nil || m == nil {
		t.Fatalf("expected a manifest, got %+v, err=%v", m, err)
	}
	m.Fingerprint = "an-older-release"
	if err := skills.SaveManifest(m); err != nil {
		t.Fatal(err)
	}

	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"claude", "skills", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	// Every link is still installed and ours: staleness is the only thing
	// wrong, so a glyph derived from link state alone would read as healthy.
	if got := statusRow(t, out, "~/.claude/skills"); !strings.HasPrefix(got, "  !  ") {
		t.Errorf("a stale install read as healthy: %q", got)
	}
	if !strings.Contains(out, "older CLI version") {
		t.Errorf("the stale install got a warn glyph but no cause:\n%s", out)
	}
	// Nothing is missing, so the missing-link wording must not appear.
	if strings.Contains(out, "recorded but not installed") {
		t.Errorf("a stale install was reported as a missing one:\n%s", out)
	}
}

// Session-scoped links belong to a live `orq launch` and are created and torn
// down by that process; --status must not treat their absence between
// sessions as breakage.
func TestConnectStatusIgnoresMissingSessionLinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	m := &skills.Manifest{Fingerprint: "test", Generation: "test"}
	m.AddLink(skills.Link{
		Path:    filepath.Join(home, ".claude", "skills", "gone-session-link"),
		Agent:   "claude",
		Skill:   "example",
		Mode:    skills.ModeSymlink,
		Session: true,
	})
	if err := skills.SaveManifest(m); err != nil {
		t.Fatal(err)
	}

	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"claude", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if strings.Contains(out, "recorded but not installed") {
		t.Errorf("status warned about a session-scoped link:\n%s", out)
	}
}

// `--status kimi` naming only kimi must not surface claude's broken links,
// and a run that never asked about the skills capability at all must not
// surface skills breakage regardless of which agent is named — the same
// scoping the rest of runConnectStatus already applies to gateway targets.
func TestConnectStatusMissingLinkWarningsAreScoped(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	for _, d := range []string{".claude", ".kimi-code"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	resetSetupMemos(t)

	claudePath := filepath.Join(home, ".claude", "skills", "gone-claude-skill")
	// kimi reads the shared directory, so its link has no agent of its own.
	kimiPath := filepath.Join(home, ".agents", "skills", "gone-kimi-skill")
	m := &skills.Manifest{Fingerprint: "test", Generation: "test"}
	m.AddLink(skills.Link{Path: claudePath, Agent: "claude", Skill: "a", Mode: skills.ModeSymlink})
	m.AddLink(skills.Link{Path: kimiPath, Skill: "b", Mode: skills.ModeSymlink})
	if err := skills.SaveManifest(m); err != nil {
		t.Fatal(err)
	}

	// Naming only kimi, for skills, must report kimi's break and not claude's.
	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"kimi", "skills", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status kimi skills: %v", err)
		}
	})
	if !strings.Contains(out, "gone-kimi-skill") {
		t.Errorf("kimi's own missing link went unreported:\n%s", out)
	}
	if strings.Contains(out, "gone-claude-skill") {
		t.Errorf("status kimi reported claude's missing link, which was never asked about:\n%s", out)
	}

	// Naming kimi for gateway only must not mention skills breakage at all,
	// kimi's or anyone else's. The capability is named explicitly: a bare
	// `--status` now asks about every built capability, because a status that
	// silently omits installed skills makes a false statement about the
	// machine (see availableCapabilities).
	out = captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"kimi", "gateway", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status kimi: %v", err)
		}
	})
	if strings.Contains(out, "recorded but not installed") || strings.Contains(out, "recorded skills are not installed") {
		t.Errorf("status kimi (gateway only) reported skills breakage that was never asked about:\n%s", out)
	}
}

// Deleting a whole skills directory records a dozen missing links pointing
// at the same remedy. One line naming the directory and a count is the right
// shape; a dozen identical lines would tell the user nothing more.
func TestConnectStatusCollapsesMissingLinksPerDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	dir := filepath.Join(home, ".claude", "skills")
	m := &skills.Manifest{Fingerprint: "test", Generation: "test"}
	for _, name := range []string{"one", "two", "three"} {
		m.AddLink(skills.Link{Path: filepath.Join(dir, name), Agent: "claude", Skill: name, Mode: skills.ModeSymlink})
	}
	if err := skills.SaveManifest(m); err != nil {
		t.Fatal(err)
	}

	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"claude", "skills", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if n := strings.Count(out, "recorded but not installed"); n != 0 {
		t.Errorf("expected the per-file phrasing to be collapsed, got %d occurrences:\n%s", n, out)
	}
	if !strings.Contains(out, "3 recorded skills are not installed") {
		t.Errorf("expected a single proportionate line naming the directory and a count of 3:\n%s", out)
	}
	if !strings.Contains(out, "orq connect skills") {
		t.Errorf("status did not point at the fix:\n%s", out)
	}
}

func TestAnUpdatedBinaryRelinksOnTheNextCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	before, err := skills.LoadManifest()
	if err != nil || before == nil {
		t.Fatalf("manifest after connect: %v %v", before, err)
	}

	// skills.SetFingerprintForTest lives in export_test.go, which is scoped to
	// the skills package's own tests and is not linkable from here. Simulating
	// "an older binary installed this" by staling the recorded fingerprint
	// directly has the same effect on Refresh's decision (it only ever
	// compares the manifest's recorded fingerprint against the live one) and
	// needs no new exported production API.
	before.Fingerprint = "a-previous-release"
	if err := skills.SaveManifest(before); err != nil {
		t.Fatalf("seed stale manifest: %v", err)
	}

	if _, err := skills.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	after, err := skills.LoadManifest()
	if err != nil || after == nil {
		t.Fatalf("manifest after refresh: %v %v", after, err)
	}
	if after.Fingerprint != skills.Fingerprint() {
		t.Errorf("fingerprint = %q, want it corrected to the current build's %q", after.Fingerprint, skills.Fingerprint())
	}
	names, _ := skills.Names()
	for _, n := range names {
		p := filepath.Join(home, ".claude", "skills", n, "SKILL.md")
		if _, statErr := os.Stat(p); statErr != nil {
			t.Errorf("%s unreadable after refresh: %v", n, statErr)
		}
	}
}

// C1. A claude-only machine is the single most common configuration this
// feature ships into, and claude has no gateway provider config. Selecting the
// agent set on `writeProvider != nil` therefore made a skills installation
// invisible to a bare `--status` and unreachable from a bare `disconnect`: the
// user could install fourteen skills and then neither see nor remove them.
func TestBareStatusAndDisconnectSeeSkillsOnAClaudeOnlyMachine(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect claude skills: %v", err)
	}
	installed := filepath.Join(home, ".claude", "skills")
	if entries, err := os.ReadDir(installed); err != nil || len(entries) == 0 {
		t.Fatalf("no skills installed: %v", err)
	}

	got := captureStatus(t, func() {
		status := NewConnectCommand()
		status.SetArgs([]string{"--status"})
		if err := status.Execute(); err != nil {
			t.Fatalf("bare --status: %v", err)
		}
	})
	if strings.Contains(got, "nothing wired on this machine") {
		t.Errorf("bare --status called a machine with 14 installed skills empty:\n%s", got)
	}
	if !strings.Contains(got, "skills") {
		t.Errorf("bare --status never mentioned the skills it can see:\n%s", got)
	}

	d := NewDisconnectCommand()
	d.SetArgs([]string{"--yes"})
	if err := d.Execute(); err != nil {
		t.Fatalf("bare disconnect: %v", err)
	}
	if entries, err := os.ReadDir(installed); err == nil && len(entries) != 0 {
		t.Errorf("bare disconnect left %d skills installed", len(entries))
	}
}

// The same category error one step further out: an agent that received skills
// and was then uninstalled goes undetected, and its skills become unreachable
// from every bare command. The manifest, not the machine, is the authority on
// what was installed.
func TestBareDisconnectReachesSkillsForAnUndetectedAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"codex", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect codex skills: %v", err)
	}
	installed := filepath.Join(home, ".agents", "skills")
	if entries, err := os.ReadDir(installed); err != nil || len(entries) == 0 {
		t.Fatalf("no skills installed: %v", err)
	}
	// codex is now "uninstalled": detect() looks at ~/.codex, and the skills
	// directory is all that is left of it.
	for _, name := range []string{"config.toml", "auth.json"} {
		os.Remove(filepath.Join(home, ".codex", name))
	}
	resetSetupMemos(t)

	agents := agentsToInspect([]string{capSkills})
	found := false
	for _, id := range agents {
		if id == "codex" {
			found = true
		}
	}
	if !found {
		t.Fatalf("codex's recorded skills are unreachable from a bare command: %v", agents)
	}
}

// C2. The skills ship inside the binary. Requiring a network credential to
// unpack an embedded tree onto the local filesystem defeats the whole premise,
// and the spec asks for it to work on a plane.
func TestConnectSkillsNeedsNoCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills", "--yes"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect claude skills with no credential: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".claude", "skills"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("offline skills install wrote nothing: %v", err)
	}
}

// ...and the credential gate stays exactly where it was for the capability
// that actually talks to orq. A request that has nothing left to do without a
// key still fails loudly; one that also carries skills degrades to the leg it
// can still complete (TestKeylessBareConnectStillInstallsSkills).
func TestConnectGatewayStillNeedsACredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	c := NewConnectCommand()
	c.SetArgs([]string{"kimi", "gateway", "--yes"})
	err := c.Execute()
	if err == nil || !strings.Contains(err.Error(), "no saved API key") {
		t.Fatalf("gateway without a credential: err = %v, want the saved-key error", err)
	}
}

// I5. `orq connect claude bogus` errors; `orq setup --capability bogus` used to
// accept it and silently wire nothing. One grammar, one validator.
func TestSetupCapabilityFlagIsValidated(t *testing.T) {
	if _, err := validateCapabilities([]string{"bogus"}); err == nil {
		t.Error("--capability bogus was accepted")
	}
	if _, err := validateCapabilities([]string{"claude"}); err == nil {
		t.Error("--capability claude (an agent) was accepted")
	}
	caps, err := validateCapabilities([]string{"Skills", " gateway "})
	if err != nil {
		t.Fatalf("valid capabilities rejected: %v", err)
	}
	if strings.Join(caps, ",") != "skills,gateway" {
		t.Errorf("caps = %v, want the partitioner's normalized values in order", caps)
	}
}

// The validation has to sit in front of the wizard, not inside it, or a
// mistyped capability costs a full authentication round trip first.
func TestSetupRejectsAnUnknownCapabilityBeforeDoingAnything(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	resetSetupMemos(t)

	cmd := NewSetupCommand()
	cmd.SetArgs([]string{"--capability", "bogus", "--yes"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("setup --capability bogus: err = %v, want a refusal naming bogus", err)
	}
}

// The capability is spelled after the flag that declines it (--no-otel), and
// "tracing", which an earlier revision parsed and then refused, is gone. A
// stale spelling that still parsed would connect nothing and say nothing.
func TestSetupRejectsTheOldTracingSpelling(t *testing.T) {
	if _, err := validateCapabilities([]string{"tracing"}); err == nil {
		t.Error("tracing still parses as a capability")
	}
	caps, err := validateCapabilities([]string{"otel"})
	if err != nil || len(caps) != 1 || caps[0] != capCapture {
		t.Errorf("validateCapabilities(otel) = %v, %v", caps, err)
	}
}

// I3. The help is the only place a user learns the capability vocabulary, and
// `orq skills` is a different noun that happens to share the word.
func TestConnectHelpExplainsCapabilitiesAndDisambiguatesOrqSkills(t *testing.T) {
	for _, cmd := range []*cobra.Command{NewConnectCommand(), NewDisconnectCommand()} {
		long := cmd.Long
		for _, want := range []string{"capabilit", capGateway, capSkills, "orq skills"} {
			if !strings.Contains(long, want) {
				t.Errorf("%s help never mentions %q:\n%s", cmd.Name(), want, long)
			}
		}
	}
}

// M1. rep.ok is suppressed without a TTY, and the emitted payload had no
// skills key, so a non-interactive `orq connect claude skills` created
// fourteen symlinks in the user's home and reported `coding_agents: null`.
// Anything scripting the CLI could not observe the capability at all.
func TestSkillsAreVisibleInTheMachineReadableOutput(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	payload := map[string]any{}
	emitted := func(t *testing.T, run func()) map[string]any {
		t.Helper()
		var buf strings.Builder
		prev := bartolocli.Stdout
		bartolocli.Stdout = &buf
		defer func() { bartolocli.Stdout = prev }()
		run()
		out := buf.String()
		got := map[string]any{}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("output is not JSON (%v):\n%s", err, out)
		}
		return got
	}

	viper.Set("output-format", "json")
	t.Cleanup(func() { viper.Set("output-format", "") })

	payload = emitted(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "skills", "--yes"})
		if err := c.Execute(); err != nil {
			t.Fatalf("connect claude skills: %v", err)
		}
	})
	if payload["skills"] == nil {
		t.Fatalf("connect's payload never mentions the skills it installed: %v", payload)
	}

	payload = emitted(t, func() {
		d := NewDisconnectCommand()
		d.SetArgs([]string{"claude", "skills", "--yes"})
		if err := d.Execute(); err != nil {
			t.Fatalf("disconnect claude skills: %v", err)
		}
	})
	removed, _ := payload["skills"].(map[string]any)
	if removed == nil || removed["removed"] == nil {
		t.Fatalf("disconnect's payload never mentions the skills it removed: %v", payload)
	}
}

// A bare `orq connect` on a machine with no credential must still install the
// skills it can install offline. Widening the bare capability set to
// {gateway, skills} put the two fixes in each other's way: the credential gate
// fires for the whole run if any capability needs one, so a missing key aborted
// a run whose skills leg needed nothing. The gateway leg is the part that needs
// a credential; only it should be lost.
func TestKeylessBareConnectStillInstallsSkills(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"--yes"})
		if err := c.Execute(); err != nil {
			t.Fatalf("keyless bare connect: %v", err)
		}
	})
	entries, err := os.ReadDir(filepath.Join(home, ".claude", "skills"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("keyless bare connect installed nothing: %v", err)
	}
	if !strings.Contains(out, "gateway") {
		t.Errorf("the gateway leg was dropped without saying so:\n%s", out)
	}
}

// The same degradation on the interactive path: declining the login offer must
// cost the user the gateway, not the skills. connectSelected is driven directly
// because reaching the offer needs an interactive opts, which the command-level
// entry point forces off without a TTY.
func TestDecliningTheLoginStillInstallsSkills(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	// noInput false and yes false: resolveConnectAuth offers the login, and
	// opts.confirm fails closed (no TTY in a test), which is the decline.
	opts := &setupOptions{}
	cmd := NewConnectCommand()
	out := captureOutput(t, func() {
		if err := connectSelected(cmd, newReporter(false), opts,
			[]string{"claude"}, []string{capGateway, capSkills}, false); err != nil {
			t.Fatalf("declined login: %v", err)
		}
	})
	entries, err := os.ReadDir(filepath.Join(home, ".claude", "skills"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("declining the login cost the user the skills too: %v", err)
	}
	if !strings.Contains(out, "gateway") {
		t.Errorf("the gateway leg was dropped without saying so:\n%s", out)
	}
}

// Skills unpack out of this binary onto the local filesystem, so a skills-only
// run has nothing to authenticate. `orq setup --capability skills` still walked
// through step 1 on a machine with no saved credential, where it once died
// outright without a TTY and would now sit in a device login it does not need.
func TestSetupSkillsOnlyNeedsNoCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	resetSetupMemos(t)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}

	cmd := NewSetupCommand()
	cmd.SetArgs([]string{"--capability", "skills", "--yes"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup --capability skills: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".claude", "skills"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("no skills installed: %d entries, err = %v", len(entries), err)
	}
}

// The credential-free setup path has already collected the agent, capability,
// and scope selections when it hands off to connect. That must not be confused
// with consent to a later destructive question: an existing skill still needs
// its own confirmation before it can be replaced.
func TestCredentialFreeSetupDoesNotInventOverwriteConsent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	resetSetupMemos(t)
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}

	names, err := skills.Names()
	if err != nil || len(names) == 0 {
		t.Fatalf("skills.Names: %v %v", names, err)
	}
	foreign := filepath.Join(home, ".agents", "skills", names[0])
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	foreignFile := filepath.Join(foreign, "SKILL.md")
	if err := os.WriteFile(foreignFile, []byte("user-owned"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := connectCredentialFreeSelection(NewSetupCommand(), &setupOptions{scope: scopeGlobal},
		[]string{"codex"}, []string{capSkills}); err != nil {
		t.Fatalf("credential-free setup handoff: %v", err)
	}
	if got := string(mustRead(t, foreignFile)); got != "user-owned" {
		t.Errorf("setup replaced an existing skill without overwrite consent: %q", got)
	}
}

// mcpMachine is a machine with one agent's directory and nothing else, ready
// for a run that needs no credential: an MCP entry is a URL, so nothing in
// these tests may reach for a key.
func mcpMachine(t *testing.T, dirs ...string) (home, project string) {
	t.Helper()
	home = t.TempDir()
	project = t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(project)
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ensureCreds(t)
	ensureFormatter(t)
	resetSetupMemos(t)
	return home, project
}

// claude has no gateway provider config, so a set selected on writeProvider
// alone is empty on the most common machine there is — and `orq connect mcp`
// would report no agents on a machine that plainly has one.
func TestBareMCPRunSelectsClaude(t *testing.T) {
	mcpMachine(t, ".claude")

	if got := agentsToConnect([]string{capMCP}); len(got) != 1 || got[0] != "claude" {
		t.Errorf("agentsToConnect(mcp) = %v, want [claude]", got)
	}
	// The gateway question is unchanged by this: claude still cannot receive one.
	if got := agentsToConnect([]string{capGateway}); len(got) != 0 {
		t.Errorf("agentsToConnect(gateway) = %v, want none", got)
	}
}

// pi is detected for the gateway and has no MCP support at all. Saying nothing
// would read as an entry that was written.
func TestConnectPiMCPReportsUnsupportedAndWritesNothing(t *testing.T) {
	home, project := mcpMachine(t, filepath.Join(".pi", "agent"))

	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"pi", "mcp"})
		if err := c.Execute(); err != nil {
			t.Fatalf("connect: %v", err)
		}
	})
	if !strings.Contains(out, "no MCP support") {
		t.Errorf("pi's lack of MCP support was not reported:\n%s", out)
	}
	for _, path := range []string{
		filepath.Join(project, ".mcp.json"),
		filepath.Join(home, ".pi", "agent", "models.json"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s was written", path)
		}
	}
}

// The scope flags decide where a write lands, and only where: the scope not
// chosen must come out of the run exactly as it went in.
func TestMCPScopeFlagsChooseOneFileEach(t *testing.T) {
	for _, tc := range []struct {
		flag         string
		wants, spare func(home, project string) string
	}{
		{
			flag:  "--local",
			wants: func(_, project string) string { return filepath.Join(project, ".mcp.json") },
			spare: func(home, _ string) string { return filepath.Join(home, ".claude.json") },
		},
		{
			flag:  "--global",
			wants: func(home, _ string) string { return filepath.Join(home, ".claude.json") },
			spare: func(_, project string) string { return filepath.Join(project, ".mcp.json") },
		},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			home, project := mcpMachine(t, ".claude")

			c := NewConnectCommand()
			c.SetArgs([]string{"claude", "mcp", tc.flag})
			if err := c.Execute(); err != nil {
				t.Fatalf("connect: %v", err)
			}
			if servers := mcpServersIn(t, tc.wants(home, project)); servers[launch.MCPServerName] == nil {
				t.Errorf("%s wrote no entry: %v", tc.flag, servers)
			}
			if _, err := os.Stat(tc.spare(home, project)); !os.IsNotExist(err) {
				t.Errorf("%s also touched the other scope", tc.flag)
			}
		})
	}
}

// The pair is mutually exclusive with a message rather than a silent precedence
// rule, and --local from $HOME is refused: the ~/.mcp.json it would produce is
// not project config, and Claude never reads it.
func TestScopeFlagsRejectWhatTheyCannotMean(t *testing.T) {
	t.Run("both named", func(t *testing.T) {
		mcpMachine(t, ".claude")
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "mcp", "--local", "--global"})
		err := c.Execute()
		if err == nil || !strings.Contains(err.Error(), "opposite") {
			t.Fatalf("err = %v, want the mutually-exclusive message", err)
		}
	})
	t.Run("local from home", func(t *testing.T) {
		home, _ := mcpMachine(t, ".claude")
		t.Chdir(home)
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "mcp", "--local"})
		err := c.Execute()
		if err == nil || !strings.Contains(err.Error(), "home directory") {
			t.Fatalf("err = %v, want the refusal naming the home directory", err)
		}
		if _, serr := os.Stat(filepath.Join(home, ".mcp.json")); !os.IsNotExist(serr) {
			t.Error("the refused run still wrote ~/.mcp.json")
		}
	})
}

// The preview and the write must resolve the same file, in whichever scope was
// named — a dry run that shows one path and a real run that writes another is
// the mismatch --dry-run exists to rule out. Asserted as a property rather than
// as strings, so it cannot drift when the output format changes.
func TestConnectDryRunPreviewsThePathItWouldWrite(t *testing.T) {
	for _, scope := range []string{"--local", "--global"} {
		t.Run(scope, func(t *testing.T) {
			home, project := mcpMachine(t, ".claude")

			out := captureOutput(t, func() {
				c := NewConnectCommand()
				c.SetArgs([]string{"claude", "mcp", scope, "--dry-run"})
				if err := c.Execute(); err != nil {
					t.Fatalf("dry run: %v", err)
				}
			})
			want := filepath.Join(project, ".mcp.json")
			if scope == "--global" {
				want = filepath.Join(home, ".claude.json")
			}
			if !strings.Contains(out, tilde(want)) {
				t.Fatalf("dry run did not preview %s:\n%s", tilde(want), out)
			}
			for _, path := range []string{filepath.Join(project, ".mcp.json"), filepath.Join(home, ".claude.json")} {
				if _, err := os.Stat(path); err == nil {
					t.Fatalf("the dry run wrote %s", path)
				}
			}

			c := NewConnectCommand()
			c.SetArgs([]string{"claude", "mcp", scope})
			if err := c.Execute(); err != nil {
				t.Fatalf("connect: %v", err)
			}
			if _, err := os.Stat(want); err != nil {
				t.Fatalf("the previewed path is not the one written: %v", err)
			}
		})
	}
}

// An agent that can receive some of what was asked for is kept, not dropped:
// dropping it would silently discard the capabilities it can receive. The
// arithmetic in reportUnwirableAgents is the load-bearing part, and only the
// all-unreachable case was covered.
func TestPartlyUnwirableAgentsAreKept(t *testing.T) {
	mcpMachine(t, ".claude", ".pi/agent", ".omp/agent", ".cursor")
	cases := []struct {
		agent string
		caps  []string
		kept  bool
	}{
		// pi has no MCP; claude has no gateway provider config.
		{"pi", []string{capMCP}, false},
		{"pi", []string{capGateway, capMCP}, true},
		{"pi", []string{capGateway, capSkills, capMCP}, true},
		// claude's gateway is opt-in, but named it is reachable.
		{"claude", []string{capGateway}, true},
		{"claude", []string{capGateway, capMCP}, true},
		// omp has both a gateway provider config and an MCP config.
		{"omp", []string{capMCP}, true},
		{"omp", []string{capGateway}, true},
		{"omp", []string{capGateway, capSkills, capMCP}, true},
		// cursor has an MCP config and reads the shared skills directory, and no gateway provider config.
		{"cursor", []string{capGateway}, false},
		{"cursor", []string{capMCP}, true},
		{"cursor", []string{capSkills}, true},
		{"cursor", []string{capGateway, capMCP}, true},
	}
	for _, tc := range cases {
		got := reportUnwirableAgents(newReporter(true), []string{tc.agent}, tc.caps)
		if kept := len(got) == 1; kept != tc.kept {
			t.Errorf("%s %v: kept = %v, want %v", tc.agent, tc.caps, kept, tc.kept)
		}
	}
}

// The kept agent then has to actually receive the capability it was kept for.
func TestAKeptAgentStillGetsItsMCPEntry(t *testing.T) {
	home, _ := mcpMachine(t, ".claude")
	agents := reportUnwirableAgents(newReporter(true), []string{"claude"}, []string{capGateway, capMCP})
	if _, failed := connectMCP(newReporter(true), &setupOptions{noInput: true}, agents); failed {
		t.Fatal("connectMCP failed")
	}
	claude, _ := lookupAgent("claude")
	if !claude.mcpPresent(filepath.Join(home, ".claude.json")) {
		t.Error("claude's MCP entry was not written on a gateway+mcp run")
	}
}

// A removal that took only the global scope would leave a project entry that
// nobody can remove without remembering which scope it landed in. --status
// finds either scope and says which.
func TestDisconnectRemovesMCPFromBothScopes(t *testing.T) {
	home, project := mcpMachine(t, ".claude")

	for _, scope := range []string{"--local", "--global"} {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "mcp", scope})
		if err := c.Execute(); err != nil {
			t.Fatalf("connect %s: %v", scope, err)
		}
	}
	local := filepath.Join(project, ".mcp.json")
	global := filepath.Join(home, ".claude.json")

	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"claude", "mcp", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	for _, want := range []string{"local", "global"} {
		if !strings.Contains(out, want) {
			t.Errorf("status did not name the %s scope:\n%s", want, out)
		}
		// Both rows exist because mcpPresent found the entry, so both say so.
		if got := statusRow(t, out, want); !strings.HasPrefix(got, "  ✓  ") {
			t.Errorf("the %s MCP row did not render the pass glyph: %q", want, got)
		}
	}

	d := NewDisconnectCommand()
	d.SetArgs([]string{"claude", "mcp"})
	if err := d.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	for _, path := range []string{local, global} {
		// A config with nothing left in it is removed outright, so an absent
		// file is the strongest form of "the entry is gone".
		if _, err := os.Stat(path); os.IsNotExist(err) {
			continue
		}
		if servers := mcpServersIn(t, path); servers[launch.MCPServerName] != nil {
			t.Errorf("%s still holds the entry: %v", path, servers)
		}
	}
}

// A self-hosted or regional install points ORQ_API_BASE_URL somewhere else, and
// the entry must follow it rather than silently staying on production. One
// derivation, shared with `orq launch`.
func TestMCPEntryFollowsTheAPIBase(t *testing.T) {
	_, project := mcpMachine(t, ".claude")
	t.Setenv("ORQ_API_BASE_URL", "https://eu.example.internal")

	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "mcp", "--local"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	entry, _ := mcpServersIn(t, filepath.Join(project, ".mcp.json"))[launch.MCPServerName].(map[string]any)
	if entry["url"] != "https://eu.example.internal/v2/mcp" {
		t.Errorf("url = %v, want the derived endpoint", entry["url"])
	}
}

func TestLocalMCPWritesCodexProjectConfigAndPrintsTheTrustLine(t *testing.T) {
	home, project := mcpMachine(t, ".codex")
	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"codex", "mcp", "--local"})
		if err := c.Execute(); err != nil {
			t.Fatalf("connect: %v", err)
		}
	})
	local := filepath.Join(project, ".codex", "config.toml")
	if !strings.Contains(string(mustRead(t, local)), launch.MCPServerName) {
		t.Error("the entry did not land in the project config")
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "config.toml")); !os.IsNotExist(err) {
		t.Error("--local also wrote the global config")
	}
	if !strings.Contains(out, "trust_level") {
		t.Errorf("no trust line for a local codex write:\n%s", out)
	}
	assertNoCredential(t, local)
}

// The preview is a promise: wiredTargets says it "never lists a file it will
// not touch", so a scoped removal must leave the other scope's entry alone.
func TestScopedDisconnectLeavesTheOtherScope(t *testing.T) {
	home, project := mcpMachine(t, ".codex")
	for _, args := range [][]string{{"codex", "mcp"}, {"codex", "mcp", "--local"}} {
		c := NewConnectCommand()
		c.SetArgs(args)
		if err := c.Execute(); err != nil {
			t.Fatalf("connect %v: %v", args, err)
		}
	}
	d := NewDisconnectCommand()
	d.SetArgs([]string{"codex", "mcp", "--local", "--yes"})
	if err := d.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	// The project file held only our table, so the remover deletes it outright.
	if data, err := os.ReadFile(filepath.Join(project, ".codex", "config.toml")); err == nil && strings.Contains(string(data), launch.MCPServerName) {
		t.Error("the project entry survived --local removal")
	}
	if !strings.Contains(string(mustRead(t, filepath.Join(home, ".codex", "config.toml"))), launch.MCPServerName) {
		t.Error("--local removed the global entry too")
	}
}

// --local on a skills run installs into the current directory and touches
// nothing under $HOME.
func TestLocalSkillsInstallIntoTheCurrentDirectory(t *testing.T) {
	home, project := mcpMachine(t, ".claude")
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")

	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "skills", "--local"})
		if err := c.Execute(); err != nil {
			t.Fatalf("connect: %v", err)
		}
	})
	if strings.Contains(out, "nothing to scope") {
		t.Errorf("--local was reported as a no-op for skills:\n%s", out)
	}
	names, _ := skills.Names()
	if _, err := os.Stat(filepath.Join(project, ".claude", "skills", names[0])); err != nil {
		t.Errorf("no local link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills")); !os.IsNotExist(err) {
		t.Error("--local wrote into $HOME")
	}
	// Not a repository: nothing to gitignore.
	if strings.Contains(out, ".gitignore") {
		t.Errorf("gitignore hint outside a repository:\n%s", out)
	}
}

// gateway is the one capability without a project scope; the warning names it
// and does not pretend mcp is the only scoped capability.
func TestLocalWithGatewayAndSkillsWarnsAboutGatewayOnly(t *testing.T) {
	mcpMachine(t, ".claude")
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "gateway", "skills", "--local"})
		_ = c.Execute()
	})
	if strings.Contains(out, "only the mcp capability") || strings.Contains(out, "scopes mcp only") {
		t.Errorf("stale mcp-only wording:\n%s", out)
	}
	if !strings.Contains(out, "gateway is machine-wide") {
		t.Errorf("gateway was not named as the unscoped capability:\n%s", out)
	}
}

func TestBareDisconnectRemovesSkillsFromBothScopesAndCountsOthers(t *testing.T) {
	home, project := mcpMachine(t, ".claude")
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	other := t.TempDir()
	run := func(dir string, args ...string) {
		t.Chdir(dir)
		c := NewConnectCommand()
		c.SetArgs(args)
		if err := c.Execute(); err != nil {
			t.Fatalf("connect %v: %v", args, err)
		}
	}
	run(project, "claude", "skills")
	run(project, "claude", "skills", "--local")
	run(other, "claude", "skills", "--local")

	t.Chdir(project)
	out := captureOutput(t, func() {
		d := NewDisconnectCommand()
		d.SetArgs([]string{"claude", "skills", "--yes"})
		if err := d.Execute(); err != nil {
			t.Fatalf("disconnect: %v", err)
		}
	})
	names, _ := skills.Names()
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills", names[0])); !os.IsNotExist(err) {
		t.Error("global link survived a bare disconnect")
	}
	if _, err := os.Stat(filepath.Join(project, ".claude", "skills", names[0])); !os.IsNotExist(err) {
		t.Error("local link survived a bare disconnect")
	}
	if _, err := os.Stat(filepath.Join(other, ".claude", "skills", names[0])); err != nil {
		t.Error("a local install in another directory was removed")
	}
	if !strings.Contains(out, "other director") {
		t.Errorf("links elsewhere were not counted:\n%s", out)
	}
}

func TestStatusShowsSkillsScopeAndHidesOtherDirectories(t *testing.T) {
	_, project := mcpMachine(t, ".claude")
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	other := t.TempDir()
	connect := func(dir string, args ...string) {
		t.Chdir(dir)
		c := NewConnectCommand()
		c.SetArgs(args)
		if err := c.Execute(); err != nil {
			t.Fatalf("connect %v: %v", args, err)
		}
	}
	connect(project, "claude", "skills")
	connect(project, "claude", "skills", "--local")
	connect(other, "claude", "skills", "--local")

	t.Chdir(project)
	out := captureStatus(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "skills", "--status"})
		if err := c.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if !strings.Contains(out, "global") || !strings.Contains(out, "local") {
		t.Errorf("status rows carry no scope:\n%s", out)
	}
	if strings.Contains(out, other) || strings.Contains(out, tilde(other)) {
		t.Errorf("status listed a local install from another directory:\n%s", out)
	}
	if !strings.Contains(out, "other director") {
		t.Errorf("status did not count the install elsewhere:\n%s", out)
	}
}

// The whole local-install summary in one place, so the warning, the
// gitignore line and the pi line are reviewed in a diff rather than by hand.
func TestLocalSkillsSummaryGolden(t *testing.T) {
	_, project := mcpMachine(t, ".claude", ".pi/agent", ".omp/agent", ".kimi-code")
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(project, "packages", "api")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "pi", "omp", "kimi", "skills", "--local"})
		if err := c.Execute(); err != nil {
			t.Fatalf("connect: %v", err)
		}
	})
	for _, want := range []string{
		"repository root is",
		"kimi reads project skills from the root only",
		"add .agents/skills/ and .claude/skills/ to .gitignore",
		"pi loads project skills only for a trusted project",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "loads project skills only for a trusted project"); n != 1 {
		t.Errorf("want exactly one pi project-skills note, got %d in:\n%s", n, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "omp") && strings.Contains(line, "project skills") {
			t.Errorf("omp has no project-trust gating, yet a skills line names it:\n%s", line)
		}
	}
	if strings.Contains(out, "trust_level") {
		t.Errorf("a skills run printed codex's MCP trust line:\n%s", out)
	}
}

// A failed MCP write used to render under the gateway's label, because
// printFinalScreen hardcoded capGateway for any agentResult.Error and
// applyMCPResults' predecessor wrote the MCP failure into that field. The row
// must name the capability that actually failed, or the screen sends the user
// to fix the wrong file.
func TestFinalScreenNamesTheCapabilityThatFailed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ORQ_API_KEY", "sk-orq-set")
	failed := []agentResult{{Agent: "claude", MCPError: "permission denied"}}

	var out strings.Builder
	printFinalScreen(&reporter{w: &out}, failed, map[string]string{},
		setupComplete(true, failed), &setupOptions{})
	screen := out.String()

	if !strings.Contains(screen, capMCP) || !strings.Contains(screen, "permission denied") {
		t.Errorf("the MCP failure was not reported under its own label:\n%s", screen)
	}
	if strings.Contains(screen, capGateway) {
		t.Errorf("an MCP-only failure was labelled gateway:\n%s", screen)
	}
	if setupComplete(true, failed) {
		t.Error("a run that lost the MCP entry claimed completion")
	}
}

// One agent can lose both wires in one run. Folding both into agentResult.Error
// dropped the second one from the screen and from the JSON, so the user was
// never told the MCP write had failed at all.
func TestFinalScreenReportsBothFailuresOnOneAgent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ORQ_API_KEY", "sk-orq-set")

	results := applyMCPResults(
		[]agentResult{{Agent: "kimi", Error: "gateway is unreachable"}},
		[]mcpResult{{Agent: "kimi", Error: "mcp config is read-only"}},
	)
	if len(results) != 1 {
		t.Fatalf("results = %v, want the one agent's row", results)
	}
	if results[0].Error != "gateway is unreachable" {
		t.Errorf("the gateway failure was overwritten: %q", results[0].Error)
	}
	if results[0].MCPError != "mcp config is read-only" {
		t.Errorf("the MCP failure was dropped: %q", results[0].MCPError)
	}

	var out strings.Builder
	printFinalScreen(&reporter{w: &out}, results, map[string]string{},
		setupComplete(true, results), &setupOptions{})
	screen := out.String()
	for _, want := range []string{"gateway is unreachable", "mcp config is read-only", capGateway, capMCP} {
		if !strings.Contains(screen, want) {
			t.Errorf("the screen never mentioned %q:\n%s", want, screen)
		}
	}
}

// An agent the gateway leg produced no row for — claude has no provider config —
// must still carry its MCP outcome, or the entry reaches neither the screen nor
// setup_complete.
func TestMCPResultsReachAnAgentWithNoGatewayRow(t *testing.T) {
	results := applyMCPResults(nil, []mcpResult{{Agent: "claude", Path: "/tmp/.mcp.json"}})
	if len(results) != 1 || results[0].Agent != "claude" || results[0].MCP != "/tmp/.mcp.json" {
		t.Fatalf("results = %v, want claude's MCP row", results)
	}
	if !setupComplete(true, results) {
		t.Error("a successful MCP write was counted as a failure")
	}
	// A skipped entry — pi has no MCP support — is neither, and adds no row.
	if got := applyMCPResults(nil, []mcpResult{{Agent: "pi", Skipped: "no MCP support in this agent"}}); len(got) != 0 {
		t.Errorf("an unsupported agent got a row: %v", got)
	}
}

func TestSetupConnectsOtelAndReportsItOnTheFinalScreen(t *testing.T) {
	settings := otelMachine(t)
	SetUserEnvAPIKey("sk-live")
	t.Cleanup(ResetUserEnvAPIKey)
	opts := &setupOptions{caps: []string{capCapture}, finalScreen: true}
	var progress strings.Builder
	results := connectSetupCapabilities(&reporter{w: &progress}, opts, []string{"claude"}, nil)
	if len(results) != 1 || results[0].Agent != "claude" || results[0].Otel != settings {
		t.Fatalf("setup omitted the native telemetry result: %+v", results)
	}
	if !setupComplete(true, results) {
		t.Fatal("successful native telemetry config marked setup incomplete")
	}
	var screen strings.Builder
	printFinalScreen(&reporter{w: &screen}, results, nil, true, opts)
	if !strings.Contains(screen.String(), capCapture) || !strings.Contains(screen.String(), tilde(settings)) {
		t.Fatalf("setup's final screen omitted tracing: %s", screen.String())
	}
}

func TestSetupSkipsOtelWithoutCredential(t *testing.T) {
	settings := otelMachine(t)
	ResetUserEnvAPIKey()
	opts := &setupOptions{caps: []string{capCapture}, finalScreen: true}
	var progress strings.Builder
	results := connectSetupCapabilities(&reporter{w: &progress}, opts, []string{"claude"}, nil)
	if len(results) != 0 {
		t.Fatalf("a skipped otel leg reached setup's results: %+v", results)
	}
	if !setupComplete(true, results) {
		t.Fatal("a skipped otel leg marked setup incomplete")
	}
	if !strings.Contains(progress.String(), "skipped: no durable Orq API key") {
		t.Errorf("setup did not say why otel was skipped:\n%s", progress.String())
	}
	assertNoOtelExporter(t, settings)
}

func TestScopedDisconnectPreviewListsOnlyThatScope(t *testing.T) {
	home, project := mcpMachine(t, ".claude")
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	run := func(args ...string) {
		c := NewConnectCommand()
		c.SetArgs(args)
		if err := c.Execute(); err != nil {
			t.Fatalf("connect %v: %v", args, err)
		}
	}
	t.Chdir(project)
	run("claude", "skills")
	run("claude", "skills", "--local")

	out := captureOutput(t, func() {
		d := NewDisconnectCommand()
		d.SetArgs([]string{"claude", "skills", "--local", "--dry-run"})
		if err := d.Execute(); err != nil {
			t.Fatalf("disconnect: %v", err)
		}
	})
	if !strings.Contains(out, tilde(filepath.Join(project, ".claude", "skills"))) {
		t.Errorf("local directory not previewed:\n%s", out)
	}
	if strings.Contains(out, tilde(filepath.Join(home, ".claude", "skills"))) {
		t.Errorf("--local preview listed the global directory it will not remove:\n%s", out)
	}
}

func TestDisconnectCountsInstallsElsewhereWhenNothingIsWiredHere(t *testing.T) {
	_, project := mcpMachine(t, ".claude")
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	other := t.TempDir()
	t.Chdir(other)
	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "skills", "--local"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}

	t.Chdir(project)
	out := captureOutput(t, func() {
		d := NewDisconnectCommand()
		d.SetArgs([]string{"claude", "skills", "--yes"})
		if err := d.Execute(); err != nil {
			t.Fatalf("disconnect: %v", err)
		}
	})
	if !strings.Contains(out, "other director") {
		t.Errorf("an install elsewhere was not counted:\n%s", out)
	}
}

func TestStatusCountsSharedSkillsAsWiredForEveryReader(t *testing.T) {
	_, project := mcpMachine(t, ".codex")
	t.Setenv("ORQ_API_KEY", "sk-orq-TEST")
	t.Chdir(project)
	c := NewConnectCommand()
	c.SetArgs([]string{"codex", "skills"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"codex", "skills", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if strings.Contains(out, "not wired") {
		t.Errorf("codex reads the shared directory and is wired:\n%s", out)
	}
}

// otelMachine creates an isolated Claude settings file and a durable test key.
// OTel configuration is native to Claude Code, so these tests never invoke its
// CLI or alter enabled plugins and hooks.
func otelMachine(t *testing.T) (settings string) {
	t.Helper()
	home, _ := mcpMachine(t, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("ORQ_API_KEY", "")
	SetUserEnvAPIKey("sk-live")
	t.Cleanup(ResetUserEnvAPIKey)
	previousServer, previousSource := auth.Server(), auth.ServerSource()
	auth.SetServer("https://api.example.test", "test")
	t.Cleanup(func() { auth.SetServer(previousServer, previousSource) })
	return filepath.Join(home, ".claude", "settings.json")
}

func claudeSettings(t *testing.T, path string) (map[string]any, map[string]any) {
	t.Helper()
	cfg, err := readJSONConfig(path)
	if err != nil {
		t.Fatalf("read Claude settings: %v", err)
	}
	env, err := claudeSettingsEnv(cfg)
	if err != nil {
		t.Fatalf("read Claude settings env: %v", err)
	}
	if env == nil {
		env = map[string]any{}
	}
	return cfg, env
}

func TestConnectOtelWritesNativeExporterSettingsAndPreservesClaudeConfig(t *testing.T) {
	settings := otelMachine(t)
	initial := `{"env":{"CUSTOM_SETTING":"keep","OTEL_METRICS_EXPORTER":"console","OTEL_EXPORTER_OTLP_ENDPOINT":"https://collector.example/v1"},"enabledPlugins":{"user-plugin@market":true},"hooks":{"PostToolUse":[{"command":"user-hook"}]}}`
	if err := os.WriteFile(settings, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "otel"})
		if err := c.Execute(); err != nil {
			t.Fatalf("connect: %v", err)
		}
	})
	cfg, env := claudeSettings(t, settings)
	endpoint := launch.OTLPEndpoint(auth.Server())
	for key, want := range claudeNativeOtelEnv(endpoint, "sk-live") {
		if got := env[key]; got != want {
			t.Errorf("settings env[%q] = %v, want %q", key, got, want)
		}
	}
	if env["OTEL_TRACES_EXPORTER"] != "none" {
		t.Errorf("native Claude traces were not disabled: env=%#v", env)
	}
	if env["CUSTOM_SETTING"] != "keep" {
		t.Errorf("unrelated env setting was lost: %#v", env)
	}
	if cfg["enabledPlugins"] == nil || cfg["hooks"] == nil {
		t.Errorf("native telemetry changed plugins or hooks: %#v", cfg)
	}
	if strings.Contains(string(mustRead(t, settings)), launch.TracePluginRef) {
		t.Errorf("native telemetry wrote the old trace plugin reference:\n%s", mustRead(t, settings))
	}
	if !strings.Contains(out, tilde(settings)) {
		t.Errorf("connect did not report the native settings path:\n%s", out)
	}
}

func TestConnectOtelRepairsEndpointAndAuthorizationHeader(t *testing.T) {
	settings := otelMachine(t)
	connect := func() {
		t.Helper()
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "otel"})
		if err := c.Execute(); err != nil {
			t.Fatalf("connect: %v", err)
		}
	}
	connect()
	// Changing the resolved server and credential is a legitimate rerun when
	// the current settings still match the Orq-owned tuple.
	auth.SetServer("https://staging.example", "test")
	SetUserEnvAPIKey("sk-staging")
	connect()

	_, env := claudeSettings(t, settings)
	if got, want := env["OTEL_EXPORTER_OTLP_ENDPOINT"], launch.OTLPEndpoint(auth.Server()); got != want {
		t.Errorf("repaired endpoint = %v, want %q", got, want)
	}
	if got, want := env["OTEL_EXPORTER_OTLP_HEADERS"], "Authorization=Bearer sk-staging"; got != want {
		t.Errorf("repaired Authorization header = %v, want %q", got, want)
	}
}

func TestConnectOtelWithoutCredentialWritesNothingAndWarns(t *testing.T) {
	settings := otelMachine(t)
	ResetUserEnvAPIKey()
	t.Setenv("ORQ_API_KEY", "")
	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "otel"})
		if err := c.Execute(); err != nil {
			t.Fatalf("a missing key should skip otel, not fail connect: %v", err)
		}
	})
	assertNoOtelExporter(t, settings)
	if !strings.Contains(out, "skipped: no durable Orq API key") || !strings.Contains(out, "ORQ_API_KEY") {
		t.Errorf("missing-key warning was absent or named no fix:\n%s", out)
	}
	if strings.Contains(out, "login") {
		t.Errorf("an unattended connect offered a login:\n%s", out)
	}
}

// assertNoOtelExporter fails when Claude's settings carry an OTLP exporter:
// without a key it would only collect rejected exports.
func assertNoOtelExporter(t *testing.T, settings string) {
	t.Helper()
	data, err := os.ReadFile(settings)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "OTEL_EXPORTER_OTLP_ENDPOINT") {
		t.Errorf("an exporter was written without a key:\n%s", data)
	}
}

func TestOtelWantsKey(t *testing.T) {
	for _, tc := range []struct {
		name     string
		agents   []string
		envKey   string
		savedKey string
		opts     setupOptions
		want     bool
	}{
		{name: "no key, interactive", want: true},
		{name: "durable key present", envKey: "sk-live"},
		// The login session's own workspace token expires within the hour, so
		// exporting it does not count as having a key.
		{name: "only the session token", envKey: "session-token-acme", want: true},
		{name: "saved key is the session token", savedKey: "session-token-acme", want: true},
		{name: "durable saved key", savedKey: "sk-saved"},
		{name: "no-input", opts: setupOptions{noInput: true}},
		{name: "yes", opts: setupOptions{yes: true}},
		{name: "no agent writes otel", agents: []string{"kimi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ORQ_API_KEY", "")
			ResetUserEnvAPIKey()
			if tc.envKey != "" {
				SetUserEnvAPIKey(tc.envKey)
			}
			t.Cleanup(ResetUserEnvAPIKey)
			ensureCreds(t)
			resetSetupMemos(t)
			saveConnectSession(t, "https://api.example.test", "acme", tc.savedKey, "acme")
			agents := tc.agents
			if agents == nil {
				agents = []string{"claude"}
			}
			if got := otelWantsKey(&tc.opts, agents, []string{capCapture}); got != tc.want {
				t.Errorf("otelWantsKey = %v, want %v", got, tc.want)
			}
		})
	}
}

// Declining the login connect offers for otel writes no exporter, and says
// nothing about a gateway the run never asked for.
func TestConnectOtelDeclinedOfferWritesNothing(t *testing.T) {
	settings := otelMachine(t)
	ResetUserEnvAPIKey()
	ensureCreds(t)
	resetSetupMemos(t)
	asked := false
	opts := &setupOptions{confirmFn: func(string, bool) bool { asked = true; return false }}
	var out strings.Builder
	if err := connectSelected(NewConnectCommand(), &reporter{w: &out}, opts, []string{"claude"}, []string{capCapture}, false); err != nil {
		t.Fatalf("declined otel offer: %v\n%s", err, out.String())
	}
	if !asked {
		t.Fatalf("otel with no key did not offer one:\n%s", out.String())
	}
	assertNoOtelExporter(t, settings)
	if strings.Contains(out.String(), "gateway") {
		t.Errorf("otel-only run reported a gateway it never asked for:\n%s", out.String())
	}
}

// connect requires a long-lived key for otel: with no key, or with only the
// login session's hour-long token exported, it mints one and writes that.
func TestConnectOtelOfferMintsKeyIntoSettings(t *testing.T) {
	for _, envKey := range []string{"", "session-token-acme"} {
		t.Run("env="+envKey, func(t *testing.T) { testConnectOtelMints(t, envKey) })
	}
}

func testConnectOtelMints(t *testing.T, envKey string) {
	const minted = "sk-orq-MINTED-FOR-OTEL"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "ProfileService"):
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"user@example.com","workspaces":[{"key":"acme"}]}}`)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "api-keys"):
			fmt.Fprintf(w, `{"token":%q}`, minted)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()
	home := connectHarness(t, srv)
	saveConnectSession(t, srv.URL, "acme", "", "")
	t.Setenv("ORQ_API_KEY", "")
	ResetUserEnvAPIKey()
	if envKey != "" {
		SetUserEnvAPIKey(envKey)
	}
	t.Cleanup(ResetUserEnvAPIKey)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	opts := &setupOptions{noProject: true, chooseFn: func(string, []string) int { return int(keyCreate) }}
	var out strings.Builder
	if err := connectSelected(NewConnectCommand(), &reporter{w: &out}, opts, []string{"claude"}, []string{capCapture}, false); err != nil {
		t.Fatalf("connect otel: %v\n%s", err, out.String())
	}
	_, env := claudeSettings(t, filepath.Join(home, ".claude", "settings.json"))
	if got, want := env["OTEL_EXPORTER_OTLP_HEADERS"], "Authorization=Bearer "+minted; got != want {
		t.Errorf("Authorization header = %v, want %q\n%s", got, want, out.String())
	}
}

func TestConnectOtelSkipsUnsupportedAgent(t *testing.T) {
	var out strings.Builder
	results, failed := connectOtel(&reporter{w: &out}, &setupOptions{}, []string{"kimi"})
	if failed {
		t.Fatal("an agent without native OTel support failed connect")
	}
	if len(results) != 1 || results[0].Agent != "kimi" || results[0].Skipped == "" || results[0].Path != "" {
		t.Fatalf("unsupported agent result = %+v, want an informational skip", results)
	}
	if !strings.Contains(out.String(), "not supported") {
		t.Errorf("unsupported native OTel was not explained: %s", out.String())
	}
}

func TestConnectOtelIsIdempotent(t *testing.T) {
	settings := otelMachine(t)
	run := func() string {
		t.Helper()
		return captureOutput(t, func() {
			c := NewConnectCommand()
			c.SetArgs([]string{"claude", "otel"})
			if err := c.Execute(); err != nil {
				t.Fatalf("connect: %v", err)
			}
		})
	}
	run()
	out := run()
	if !strings.Contains(out, "already configured") {
		t.Errorf("an existing native configuration was not reported as such:\n%s", out)
	}
	if on, err := claudeNativeOtelState(settings, launch.OTLPEndpoint(auth.Server())); err != nil || !on {
		t.Errorf("rerun left native telemetry unconfigured: on=%v err=%v", on, err)
	}
}

func TestConnectOtelJSONKeepsResultFieldsAndDoesNotExposeKey(t *testing.T) {
	settings := otelMachine(t)
	viper.Set("output-format", "json")
	t.Cleanup(func() { viper.Set("output-format", "") })
	run := func() string {
		t.Helper()
		return captureStdout(t, func() {
			c := NewConnectCommand()
			c.SetArgs([]string{"claude", "otel"})
			if err := c.Execute(); err != nil {
				t.Fatalf("connect: %v", err)
			}
		})
	}
	decode := func(out string) otelResult {
		t.Helper()
		var payload struct {
			Otel []otelResult `json:"capture"`
		}
		if err := json.Unmarshal([]byte(jsonPayload(t, out)), &payload); err != nil {
			t.Fatalf("invalid connect JSON: %v\n%s", err, out)
		}
		if len(payload.Otel) != 1 {
			t.Fatalf("got %d OTel results, want 1:\n%s", len(payload.Otel), out)
		}
		var shape struct {
			Otel []map[string]json.RawMessage `json:"capture"`
		}
		if err := json.Unmarshal([]byte(jsonPayload(t, out)), &shape); err != nil {
			t.Fatalf("invalid result shape: %v", err)
		}
		if _, ok := shape.Otel[0]["shell_exports_key"]; !ok {
			t.Errorf("native result dropped shell_exports_key: %s", jsonPayload(t, out))
		}
		return payload.Otel[0]
	}
	first := run()
	row := decode(first)
	if row.Agent != "claude" || row.Path != settings || row.Already || row.ShellExportsKey {
		t.Errorf("first native OTel JSON row = %+v", row)
	}
	if strings.Contains(first, "sk-live") {
		t.Errorf("machine-readable result exposed the key:\n%s", first)
	}
	if row = decode(run()); !row.Already {
		t.Errorf("rerun JSON row did not report already configured: %+v", row)
	}
}

func TestConnectOtelDryRunDoesNotWriteOrLeakCredential(t *testing.T) {
	settings := otelMachine(t)
	_, err := os.ReadFile(settings)
	if !os.IsNotExist(err) {
		t.Fatalf("settings unexpectedly exist before dry run: err=%v", err)
	}
	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "otel", "--dry-run"})
		if err := c.Execute(); err != nil {
			t.Fatalf("dry run: %v", err)
		}
	})
	if _, err := os.Stat(settings); !os.IsNotExist(err) {
		t.Errorf("dry run wrote Claude settings: err=%v", err)
	}
	if strings.Contains(out, "sk-live") {
		t.Errorf("dry run exposed the durable key:\n%s", out)
	}
	if !strings.Contains(out, tilde(settings)) || !strings.Contains(out, "native OTel exporter settings") {
		t.Errorf("dry run did not preview the native settings path and action:\n%s", out)
	}
}

func TestConnectOtelFailsOnUnreadableConfig(t *testing.T) {
	settings := otelMachine(t)
	if err := os.WriteFile(settings, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "otel"})
		if err := c.Execute(); err == nil {
			t.Fatal("an unreadable config connected successfully")
		}
	})
	if !strings.Contains(out, "not valid JSON") {
		t.Fatalf("connect did not explain the unreadable config:\n%s", out)
	}
	if got := string(mustRead(t, settings)); got != "{not json" {
		t.Errorf("connect changed the unreadable settings: %q", got)
	}
}

func TestConnectOtelReportsAndPreservesInvalidEnvSetting(t *testing.T) {
	settings := otelMachine(t)
	initial := `{"env":["not","an","object"],"keep":"untouched"}`
	if err := os.WriteFile(settings, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "otel"})
		if err := c.Execute(); err == nil {
			t.Fatal("connect rewrote an env value that is not an object")
		}
	})
	if !strings.Contains(out, "env setting is not an object") {
		t.Fatalf("connect did not explain why writing was refused:\n%s", out)
	}
	if got := string(mustRead(t, settings)); got != initial {
		t.Errorf("connect changed the invalid env setting: %s", got)
	}
}

func TestDisconnectOtelReportsUnreadableConfig(t *testing.T) {
	settings := otelMachine(t)
	connect := NewConnectCommand()
	connect.SetArgs([]string{"claude", "otel"})
	if err := connect.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := os.WriteFile(settings, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureOutput(t, func() {
		c := NewDisconnectCommand()
		c.SetArgs([]string{"claude", "otel", "--yes"})
		if err := c.Execute(); err == nil {
			t.Fatal("an unreadable config disconnected successfully")
		}
	})
	if !strings.Contains(out, "not valid JSON") {
		t.Fatalf("disconnect did not explain the unreadable config:\n%s", out)
	}
}

func TestStatusOtelWarnsOnUnreadableOrIncompleteConfig(t *testing.T) {
	settings := otelMachine(t)
	connect := NewConnectCommand()
	connect.SetArgs([]string{"claude", "otel"})
	if err := connect.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := os.WriteFile(settings, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"claude", "otel", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if !strings.Contains(out, "is not valid JSON") || !strings.Contains(out, "!") {
		t.Errorf("status did not explain the unreadable settings warning:\n%s", out)
	}

	settings = otelMachine(t)
	connect = NewConnectCommand()
	connect.SetArgs([]string{"claude", "otel"})
	if err := connect.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	cfg, env := claudeSettings(t, settings)
	delete(env, "OTEL_EXPORTER_OTLP_HEADERS")
	cfg["env"] = env
	if err := writeJSONConfig(settings, cfg); err != nil {
		t.Fatal(err)
	}
	out = captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"claude", "otel", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if !strings.Contains(out, "OTEL_EXPORTER_OTLP_HEADERS") || !strings.Contains(out, "changed") || !strings.Contains(out, "!") {
		t.Errorf("status did not explain incomplete native settings:\n%s", out)
	}
}

func TestStatusOtelReportsNativeSettingsAsWired(t *testing.T) {
	settings := otelMachine(t)
	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "otel"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	out := captureStatus(t, func() {
		s := NewConnectCommand()
		s.SetArgs([]string{"claude", "otel", "--status"})
		if err := s.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if !strings.Contains(out, capCapture) || !strings.Contains(out, tilde(settings)) || strings.Contains(out, "nothing wired") || strings.Contains(out, "!") {
		t.Errorf("status did not report clean native telemetry wiring:\n%s", out)
	}
}

func TestDisconnectOtelRestoresOnlyOrqNativeSettings(t *testing.T) {
	settings := otelMachine(t)
	initial := `{"env":{"CUSTOM_SETTING":"keep","OTEL_METRICS_EXPORTER":"console","OTEL_LOGS_EXPORTER":"console","OTEL_TRACES_EXPORTER":"otlp","OTEL_EXPORTER_OTLP_ENDPOINT":"https://collector.example/v1","OTEL_EXPORTER_OTLP_HEADERS":"Authorization=Bearer user-owned"},"enabledPlugins":{"user-plugin@market":true},"hooks":{"PostToolUse":[{"command":"user-hook"}]}}`
	if err := os.WriteFile(settings, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	connect := NewConnectCommand()
	connect.SetArgs([]string{"claude", "otel"})
	if err := connect.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	_, connectedEnv := claudeSettings(t, settings)
	if connectedEnv["OTEL_TRACES_EXPORTER"] != "none" {
		t.Errorf("connect left native trace export active: %#v", connectedEnv)
	}

	disconnect := NewDisconnectCommand()
	disconnect.SetArgs([]string{"claude", "otel", "--yes"})
	if err := disconnect.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	cfg, env := claudeSettings(t, settings)
	if env["CUSTOM_SETTING"] != "keep" || env["OTEL_METRICS_EXPORTER"] != "console" || env["OTEL_LOGS_EXPORTER"] != "console" || env["OTEL_TRACES_EXPORTER"] != "otlp" || env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://collector.example/v1" || env["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer user-owned" {
		t.Errorf("disconnect did not restore the user's previous env values: %#v", env)
	}
	if cfg["enabledPlugins"] == nil || cfg["hooks"] == nil {
		t.Errorf("disconnect changed plugins or hooks: %#v", cfg)
	}
	if _, err := os.Stat(settings + ".orq-bak"); err != nil {
		t.Errorf("disconnect unexpectedly removed the safety backup: %v", err)
	}
}

func TestDisconnectOtelLeavesCustomCollectorAlone(t *testing.T) {
	settings := otelMachine(t)
	initial := `{"env":{"OTEL_METRICS_EXPORTER":"otlp","OTEL_EXPORTER_OTLP_ENDPOINT":"https://collector.example/v2/otel","OTEL_EXPORTER_OTLP_HEADERS":"Authorization=Bearer user-owned"}}`
	if err := os.WriteFile(settings, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	spec, ok := lookupAgent("claude")
	if !ok {
		t.Fatal("claude agent spec is missing")
	}
	if on, err := spec.otelPresent(settings); err != nil || on {
		t.Errorf("unowned custom collector state = (%v, %v), want (false, nil)", on, err)
	}
	status := captureStatus(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "otel", "--status"})
		if err := c.Execute(); err != nil {
			t.Fatalf("status: %v", err)
		}
	})
	if !strings.Contains(status, "nothing wired for claude") || strings.Contains(status, "!") || strings.Contains(status, "expected https://") {
		t.Errorf("status treated an unowned collector as Orq wiring or warned about it:\n%s", status)
	}
	c := NewDisconnectCommand()
	c.SetArgs([]string{"claude", "otel", "--yes"})
	if err := c.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	_, env := claudeSettings(t, settings)
	if env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://collector.example/v2/otel" || env["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer user-owned" || env["OTEL_METRICS_EXPORTER"] != "otlp" {
		t.Errorf("disconnect removed the user's custom collector: %#v", env)
	}
}

func TestConnectOtelReconnectRefusesDriftUntilDisconnect(t *testing.T) {
	settings := otelMachine(t)
	initial := `{"env":{"OTEL_METRICS_EXPORTER":"otlp","OTEL_LOGS_EXPORTER":"otlp","OTEL_TRACES_EXPORTER":"otlp","OTEL_EXPORTER_OTLP_ENDPOINT":"https://original.example/v1/otel","OTEL_EXPORTER_OTLP_HEADERS":"Authorization=Bearer original-user-secret"}}`
	if err := os.WriteFile(settings, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	connect := func() {
		t.Helper()
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "otel"})
		if err := c.Execute(); err != nil {
			t.Fatalf("connect: %v", err)
		}
	}
	connect()

	// Simulate the user editing the managed exporter tuple after the first
	// connect. A repair run must make these edits the new restore point.
	cfg, env := claudeSettings(t, settings)
	env["OTEL_EXPORTER_OTLP_ENDPOINT"] = "https://collector.example/v2/otel"
	env["OTEL_EXPORTER_OTLP_HEADERS"] = "Authorization=Bearer user-updated"
	cfg["env"] = env
	if err := writeJSONConfig(settings, cfg); err != nil {
		t.Fatal(err)
	}
	beforeSettings := string(mustRead(t, settings))
	marker := claudeOtelOwnershipPath(settings)
	beforeMarker := string(mustRead(t, marker))
	var connectErr error
	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"claude", "otel"})
		connectErr = c.Execute()
	})
	if connectErr == nil {
		t.Fatal("reconnect silently rebased the changed endpoint and header")
	}
	for _, want := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "disconnect", "reconnect"} {
		if !strings.Contains(out, want) {
			t.Errorf("refusal did not name %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{"collector.example", "user-updated", "sk-live"} {
		if strings.Contains(out, secret) {
			t.Errorf("refusal exposed a managed value:\n%s", out)
		}
	}
	if got := string(mustRead(t, settings)); got != beforeSettings {
		t.Errorf("refused reconnect changed settings:\nbefore=%s\nafter=%s", beforeSettings, got)
	}
	if got := string(mustRead(t, marker)); got != beforeMarker {
		t.Errorf("refused reconnect changed ownership snapshot:\nbefore=%s\nafter=%s", beforeMarker, got)
	}

	disconnect := NewDisconnectCommand()
	disconnect.SetArgs([]string{"claude", "otel", "--yes"})
	if err := disconnect.Execute(); err == nil {
		t.Fatal("disconnect silently retired ownership after endpoint and header drift")
	}
	_, safeEnv := claudeSettings(t, settings)
	if safeEnv["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://collector.example/v2/otel" || safeEnv["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer user-updated" {
		t.Errorf("conflict did not preserve the user's edits: %#v", safeEnv)
	}
	if safeEnv["OTEL_EXPORTER_OTLP_HEADERS"] == "Authorization=Bearer original-user-secret" {
		t.Fatal("conflict restored the original credential")
	}
	if safeEnv["OTEL_METRICS_EXPORTER"] != "none" || safeEnv["OTEL_LOGS_EXPORTER"] != "none" || safeEnv["OTEL_TRACES_EXPORTER"] != "none" || safeEnv["CLAUDE_CODE_ENABLE_TELEMETRY"] != "0" {
		t.Errorf("conflict did not explicitly disable native telemetry: %#v", safeEnv)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("conflict did not retain ownership for recovery: %v", err)
	}
	// A second attempt remains safe and retains the snapshot until the user
	// restores the connected destination and credential recorded in it.
	retry := NewDisconnectCommand()
	retry.SetArgs([]string{"claude", "otel", "--yes"})
	if err := retry.Execute(); err == nil {
		t.Fatal("repeated conflict unexpectedly retired ownership")
	}
	_, safeEnv = claudeSettings(t, settings)
	if safeEnv["OTEL_EXPORTER_OTLP_HEADERS"] == "Authorization=Bearer original-user-secret" || safeEnv["OTEL_METRICS_EXPORTER"] != "none" {
		t.Fatalf("repeated conflict restored the original credential or enabled exporting: %#v", safeEnv)
	}
	// Resolve the conflict using the recorded Orq tuple, then retry. Only now
	// is it safe to restore the original active collector and credential.
	ownership, _, err := readClaudeOtelOwnership(settings)
	if err != nil {
		t.Fatal(err)
	}
	cfg, safeEnv = claudeSettings(t, settings)
	safeEnv["OTEL_EXPORTER_OTLP_ENDPOINT"] = *ownership.Written["OTEL_EXPORTER_OTLP_ENDPOINT"]
	safeEnv["OTEL_EXPORTER_OTLP_HEADERS"] = *ownership.Written["OTEL_EXPORTER_OTLP_HEADERS"]
	cfg["env"] = safeEnv
	if err := writeJSONConfig(settings, cfg); err != nil {
		t.Fatal(err)
	}
	disconnect = NewDisconnectCommand()
	disconnect.SetArgs([]string{"claude", "otel", "--yes"})
	if err := disconnect.Execute(); err != nil {
		t.Fatalf("resolved disconnect: %v", err)
	}
	_, restoredEnv := claudeSettings(t, settings)
	if restoredEnv["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://original.example/v1/otel" || restoredEnv["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer original-user-secret" || restoredEnv["OTEL_METRICS_EXPORTER"] != "otlp" || restoredEnv["OTEL_LOGS_EXPORTER"] != "otlp" || restoredEnv["OTEL_TRACES_EXPORTER"] != "otlp" {
		t.Errorf("resolved disconnect did not restore the original active tuple: %#v", restoredEnv)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("disconnect left ownership marker: %v", err)
	}
	connect()
	disconnect = NewDisconnectCommand()
	disconnect.SetArgs([]string{"claude", "otel", "--yes"})
	if err := disconnect.Execute(); err != nil {
		t.Fatalf("second disconnect: %v", err)
	}
	_, restoredEnv = claudeSettings(t, settings)
	if restoredEnv["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://original.example/v1/otel" || restoredEnv["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer original-user-secret" {
		t.Errorf("disconnect after explicit reconnect did not restore the user's prior settings: %#v", restoredEnv)
	}
}

func TestDisconnectOtelRetiresOwnershipAfterEnvWasDeleted(t *testing.T) {
	settings := otelMachine(t)
	connect := NewConnectCommand()
	connect.SetArgs([]string{"claude", "otel"})
	if err := connect.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}

	cfg, err := readJSONConfig(settings)
	if err != nil {
		t.Fatal(err)
	}
	delete(cfg, "env")
	if err := writeJSONConfig(settings, cfg); err != nil {
		t.Fatal(err)
	}
	disconnect := NewDisconnectCommand()
	disconnect.SetArgs([]string{"claude", "otel", "--yes"})
	if err := disconnect.Execute(); err != nil {
		t.Fatalf("disconnect after env deletion: %v", err)
	}
	if _, err := os.Stat(claudeOtelOwnershipPath(settings)); !os.IsNotExist(err) {
		t.Errorf("disconnect left ownership after env deletion: err=%v", err)
	}
	// Later user settings must not be compared with the retired snapshot.
	if err := writeJSONConfig(settings, map[string]any{"env": map[string]any{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://collector.example/v2/otel",
		"OTEL_EXPORTER_OTLP_HEADERS":  "Authorization=Bearer later-user-value",
	}}); err != nil {
		t.Fatal(err)
	}
	disconnect = NewDisconnectCommand()
	disconnect.SetArgs([]string{"claude", "otel", "--yes"})
	if err := disconnect.Execute(); err != nil {
		t.Fatalf("second disconnect: %v", err)
	}
	_, env := claudeSettings(t, settings)
	if env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://collector.example/v2/otel" || env["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer later-user-value" {
		t.Errorf("retired ownership restored stale state over later user settings: %#v", env)
	}
}

func TestDisconnectOtelDisablesExportersForSingleTupleDrift(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
	}{
		{"endpoint edited", func(env map[string]any) { env["OTEL_EXPORTER_OTLP_ENDPOINT"] = "https://user.example/otel" }},
		{"header edited", func(env map[string]any) { env["OTEL_EXPORTER_OTLP_HEADERS"] = "Authorization=Bearer user-edited" }},
		{"endpoint removed", func(env map[string]any) { delete(env, "OTEL_EXPORTER_OTLP_ENDPOINT") }},
		{"header removed", func(env map[string]any) { delete(env, "OTEL_EXPORTER_OTLP_HEADERS") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := filepath.Join(t.TempDir(), "settings.json")
			if err := writeClaudeNativeOtel(settings, claudeNativeOtelEnv("https://orq.example/otel", "sk-test")); err != nil {
				t.Fatal(err)
			}
			cfg, env := claudeSettings(t, settings)
			tc.edit(env)
			cfg["env"] = env
			if err := writeJSONConfig(settings, cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := removeClaudeNativeOtel(settings); err == nil {
				t.Fatal("disconnect did not report tuple drift")
			}
			_, env = claudeSettings(t, settings)
			for key, want := range map[string]string{"OTEL_METRICS_EXPORTER": "none", "OTEL_LOGS_EXPORTER": "none", "OTEL_TRACES_EXPORTER": "none", "CLAUDE_CODE_ENABLE_TELEMETRY": "0"} {
				if env[key] != want {
					t.Errorf("%s = %v, want %q", key, env[key], want)
				}
			}
			if _, err := os.Stat(claudeOtelOwnershipPath(settings)); err != nil {
				t.Errorf("ownership was not retained: %v", err)
			}
			if tc.name == "endpoint edited" && env["OTEL_EXPORTER_OTLP_HEADERS"] != nil {
				t.Errorf("endpoint drift retained the still-Orq-owned credential: %#v", env)
			}
		})
	}
}

func TestDisconnectOtelRestoresStateFromBeforeConnectDespiteGenericBackup(t *testing.T) {
	settings := otelMachine(t)
	initial := `{"env":{"CUSTOM_SETTING":"keep","OTEL_METRICS_EXPORTER":"otlp","OTEL_EXPORTER_OTLP_ENDPOINT":"https://collector.example/v2/otel","OTEL_EXPORTER_OTLP_HEADERS":"Authorization=Bearer user-owned"},"hooks":{"PostToolUse":[{"command":"user-hook"}]}}`
	if err := os.WriteFile(settings, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	// This generic backup may have been created by another capability before
	// the user added the collector above. Native OTel ownership must snapshot
	// the settings as they stood immediately before its own write.
	genericBackup := `{"env":{"OLD":"from earlier MCP backup"}}`
	if err := os.WriteFile(settings+".orq-bak", []byte(genericBackup), 0o600); err != nil {
		t.Fatal(err)
	}
	connect := NewConnectCommand()
	connect.SetArgs([]string{"claude", "otel"})
	if err := connect.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	_, connectedEnv := claudeSettings(t, settings)
	if connectedEnv["OTEL_EXPORTER_OTLP_ENDPOINT"] != launch.OTLPEndpoint(auth.Server()) {
		t.Fatalf("connect did not select the resolved Orq endpoint: %#v", connectedEnv)
	}
	disconnect := NewDisconnectCommand()
	disconnect.SetArgs([]string{"claude", "otel", "--yes"})
	if err := disconnect.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	cfg, env := claudeSettings(t, settings)
	if env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://collector.example/v2/otel" || env["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer user-owned" || env["CUSTOM_SETTING"] != "keep" {
		t.Errorf("disconnect did not restore the immediate pre-connect settings: %#v", env)
	}
	if cfg["hooks"] == nil {
		t.Errorf("disconnect changed the pre-existing hooks: %#v", cfg)
	}
	if got := string(mustRead(t, settings+".orq-bak")); got != genericBackup {
		t.Errorf("native disconnect changed the generic backup: %q", got)
	}
}

func TestDisconnectOtelDryRunLeavesNativeSettings(t *testing.T) {
	settings := otelMachine(t)
	c := NewConnectCommand()
	c.SetArgs([]string{"claude", "otel"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	before := string(mustRead(t, settings))
	out := captureOutput(t, func() {
		d := NewDisconnectCommand()
		d.SetArgs([]string{"claude", "otel", "--dry-run"})
		if err := d.Execute(); err != nil {
			t.Fatalf("dry run: %v", err)
		}
	})
	if got := string(mustRead(t, settings)); got != before {
		t.Errorf("disconnect dry run changed Claude settings:\nbefore=%s\nafter=%s", before, got)
	}
	if !strings.Contains(out, tilde(settings)) {
		t.Errorf("disconnect dry run omitted the native settings path:\n%s", out)
	}
}

func TestOtelRegistrySpecsAreComplete(t *testing.T) {
	for _, spec := range agentRegistry() {
		if spec.writeOtel == nil {
			continue
		}
		if spec.otelConfig == nil {
			t.Errorf("%s writes native OTel settings but names no config", spec.ID)
		}
		if spec.otelPresent == nil {
			t.Errorf("%s writes native OTel settings but cannot read them back", spec.ID)
		}
		if spec.removeOtel == nil {
			t.Errorf("%s writes native OTel settings but cannot remove them", spec.ID)
		}
	}
}

// jsonPayload slices the `-o json` body out of a captured report, which a
// non-TTY run prints after the human lines.
func jsonPayload(t *testing.T, out string) string {
	t.Helper()
	i := strings.Index(out, "{\n  \"")
	if i < 0 {
		t.Fatalf("no json payload in the output:\n%s", out)
	}
	return out[i:]
}

// The fix the unwired line prints must repeat the capabilities asked about:
// `orq connect` alone would wire everything, not what --status was scoped to.
func TestConnectStatusHintKeepsTheNamedCapabilities(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	var out strings.Builder
	t.Cleanup(atTerminal(t, &out, &out))

	cmd := NewConnectCommand()
	cmd.SetArgs([]string{"--status", "mcp"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(out.String(), "`orq connect mcp`") {
		t.Errorf("hint dropped the named capability:\n%s", out.String())
	}
}

// durableCredential is the one order every connect leg reads: --api-key, the
// saved key, an exported key, then an api-key login. A session token never
// counts at any level, so the next source is tried instead.
func TestDurableCredentialPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		flag, saved, env, login string
		want, source            string
	}{
		{name: "flag wins", flag: "sk-flag", saved: "sk-saved", env: "sk-env", login: "sk-login", want: "sk-flag", source: "--api-key"},
		{name: "saved before env", saved: "sk-saved", env: "sk-env", login: "sk-login", want: "sk-saved", source: savedKeySource},
		{name: "env before login", env: "sk-env", login: "sk-login", want: "sk-env", source: "ORQ_API_KEY"},
		{name: "login last", login: "sk-login", want: "sk-login", source: "api-key login"},
		{name: "session tokens skipped", flag: "session-token-acme", saved: "session-token-acme", env: "sk-env", want: "sk-env", source: "ORQ_API_KEY"},
		{name: "only session tokens", saved: "session-token-acme", env: "session-token-acme"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ORQ_API_KEY", "")
			ensureCreds(t)
			saveConnectSession(t, "https://api.example.test", "acme", tc.saved, "acme")
			ResetUserEnvAPIKey()
			if tc.env != "" {
				SetUserEnvAPIKey(tc.env)
			}
			t.Cleanup(ResetUserEnvAPIKey)
			if tc.login != "" {
				if err := auth.SaveAPIKeyLogin(&auth.APIKeyLogin{Version: 1, APIBaseURL: auth.ResolveURLs("").APIBaseURL, APIKey: tc.login}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := durableCredential(&setupOptions{apiKey: tc.flag})
			if err != nil {
				t.Fatal(err)
			}
			if got.key != tc.want || got.source != tc.source {
				t.Errorf("durableCredential = %+v, want {%s %s}", got, tc.want, tc.source)
			}
		})
	}
}

// keyMintServer answers connect's login-and-mint calls and counts the mints.
func keyMintServer(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	mints := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "ProfileService"):
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"user@example.com","workspaces":[{"key":"acme"}]}}`)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "api-keys"):
			mints++
			fmt.Fprint(w, `{"token":"sk-orq-MINTED"}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &mints
}

// A durable key from an api-key login is a credential: connect must use it,
// not ask to create another and mint one behind it.
func TestConnectReusesAPIKeyLoginWithoutMinting(t *testing.T) {
	srv, mints := keyMintServer(t)
	connectHarness(t, srv)
	saveConnectSession(t, srv.URL, "acme", "", "")
	t.Setenv("ORQ_API_KEY", "")
	ResetUserEnvAPIKey()
	t.Cleanup(ResetUserEnvAPIKey)
	resetSetupMemos(t)
	if err := auth.SaveAPIKeyLogin(&auth.APIKeyLogin{Version: 1, APIBaseURL: auth.ResolveURLs("").APIBaseURL, APIKey: "sk-login"}); err != nil {
		t.Fatal(err)
	}
	opts := &setupOptions{noProject: true, confirmFn: func(q string, _ bool) bool { t.Fatalf("asked %q with a key present", q); return false }}
	var out strings.Builder
	state, _, err := resolveConnectAuth(NewConnectCommand(), &reporter{w: &out}, opts)
	if err != nil {
		t.Fatalf("resolveConnectAuth: %v\n%s", err, out.String())
	}
	if state.bearer != "sk-login" || *mints != 0 {
		t.Errorf("bearer = %q, mints = %d; want the login key and no mint\n%s", state.bearer, *mints, out.String())
	}
}

// Unattended runs never create a key, and with none to use otel writes nothing.
func TestConnectOtelUnattendedNeverMints(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts setupOptions
	}{
		{"yes", setupOptions{yes: true}},
		{"no-input", setupOptions{noInput: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, mints := keyMintServer(t)
			home := connectHarness(t, srv)
			saveConnectSession(t, srv.URL, "acme", "", "")
			t.Setenv("ORQ_API_KEY", "")
			ResetUserEnvAPIKey()
			t.Cleanup(ResetUserEnvAPIKey)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
			if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
				t.Fatal(err)
			}
			resetSetupMemos(t)
			opts := tc.opts
			opts.confirmFn = func(q string, _ bool) bool { t.Fatalf("an unattended run asked %q", q); return false }
			var out strings.Builder
			if err := connectSelected(NewConnectCommand(), &reporter{w: &out}, &opts, []string{"claude"}, []string{capCapture}, false); err != nil {
				t.Fatalf("connect otel: %v\n%s", err, out.String())
			}
			if *mints != 0 {
				t.Errorf("an unattended run minted %d keys", *mints)
			}
			assertNoOtelExporter(t, filepath.Join(home, ".claude", "settings.json"))
			if !strings.Contains(out.String(), "skipped: no durable Orq API key") {
				t.Errorf("skip not reported:\n%s", out.String())
			}
		})
	}
}

// The login token is written only when asked for, at the prompt or with
// --use-login-token, and says it expires.
func TestConnectOtelLoginTokenOptIn(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts setupOptions
	}{
		{"picked", setupOptions{chooseFn: func(string, []string) int { return int(keySession) }}},
		{"flag", setupOptions{noInput: true, useLoginToken: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, mints := keyMintServer(t)
			home := connectHarness(t, srv)
			saveConnectSession(t, srv.URL, "acme", "", "")
			t.Setenv("ORQ_API_KEY", "")
			ResetUserEnvAPIKey()
			t.Cleanup(ResetUserEnvAPIKey)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
			if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
				t.Fatal(err)
			}
			resetSetupMemos(t)
			settings := filepath.Join(home, ".claude", "settings.json")
			opts := tc.opts
			opts.noProject = true
			var out strings.Builder
			if err := connectSelected(NewConnectCommand(), &reporter{w: &out}, &opts, []string{"claude"}, []string{capCapture}, false); err != nil {
				t.Fatalf("connect otel: %v\n%s", err, out.String())
			}
			_, env := claudeSettings(t, settings)
			if got, want := env["OTEL_EXPORTER_OTLP_HEADERS"], "Authorization=Bearer session-token-acme"; got != want || *mints != 0 {
				t.Errorf("header = %v, mints = %d; want %q and no mint\n%s", got, *mints, want, out.String())
			}
			if !strings.Contains(out.String(), "uses your login token") {
				t.Errorf("expiry not warned:\n%s", out.String())
			}
		})
	}
}

// sessionOtelHarness is a logged-in machine with no durable key and a Claude
// config directory: the setup the login-token paths start from.
func sessionOtelHarness(t *testing.T, srv *httptest.Server) (settings string) {
	t.Helper()
	home := connectHarness(t, srv)
	saveConnectSession(t, srv.URL, "acme", "", "")
	t.Setenv("ORQ_API_KEY", "")
	ResetUserEnvAPIKey()
	t.Cleanup(ResetUserEnvAPIKey)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)
	return filepath.Join(home, ".claude", "settings.json")
}

// gatewayMintServer is keyMintServer plus the model catalogue the gateway needs.
func gatewayMintServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "ProfileService"):
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"user@example.com","workspaces":[{"key":"acme"}]}}`)
		case strings.Contains(r.URL.Path, "model"):
			fmt.Fprint(w, codingModelCatalogueJSON)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestConnectGatewayAndOtelLoginTokenFlag(t *testing.T) {
	settings := sessionOtelHarness(t, gatewayMintServer(t))
	opts := setupOptions{noInput: true, noProject: true, useLoginToken: true,
		chooseFn: func(string, []string) int { t.Fatal("the flag must not prompt"); return -1 }}
	var out strings.Builder
	if err := connectSelected(NewConnectCommand(), &reporter{w: &out}, &opts, []string{"claude", "kimi"}, []string{capGateway, capCapture}, false); err != nil {
		t.Fatalf("connect: %v\n%s", err, out.String())
	}
	if _, env := claudeSettings(t, settings); env["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer session-token-acme" {
		t.Errorf("otel header = %v\n%s", env["OTEL_EXPORTER_OTLP_HEADERS"], out.String())
	}
	if !strings.Contains(out.String(), "gateway skipped: it needs a durable API key") || strings.Contains(out.String(), "no credential") {
		t.Errorf("gateway skip not reported:\n%s", out.String())
	}
}

func TestConnectGatewayAndOtelPromptLabelsAndChoices(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pick      keyChoice
		wantOtel  bool
		wantNoted string
	}{
		{"session", keySession, true, "gateway skipped: it needs a durable API key"},
		{"skip", keyOther, false, "gateway skipped: no credential"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := sessionOtelHarness(t, gatewayMintServer(t))
			var labels []string
			opts := setupOptions{noProject: true, chooseFn: func(_ string, options []string) int {
				labels = options
				return int(tc.pick)
			}}
			var out strings.Builder
			if err := connectSelected(NewConnectCommand(), &reporter{w: &out}, &opts, []string{"claude", "kimi"}, []string{capGateway, capCapture}, false); err != nil {
				t.Fatalf("connect: %v\n%s", err, out.String())
			}
			if len(labels) != 3 || !strings.Contains(labels[1], "gateway") || !strings.Contains(labels[2], "gateway") {
				t.Errorf("labels = %q", labels)
			}
			if !strings.Contains(out.String(), tc.wantNoted) {
				t.Errorf("missing %q:\n%s", tc.wantNoted, out.String())
			}
			if tc.wantOtel {
				if _, env := claudeSettings(t, settings); env["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer session-token-acme" {
					t.Errorf("otel header = %v", env["OTEL_EXPORTER_OTLP_HEADERS"])
				}
			} else {
				assertNoOtelExporter(t, settings)
			}
		})
	}
}

func TestConnectLoginTokenFlagNeedsOtel(t *testing.T) {
	srv, _ := keyMintServer(t)
	sessionOtelHarness(t, srv)
	cmd := NewConnectCommand()
	cmd.SetArgs([]string{"claude", "mcp", "--use-login-token", "--yes"})
	var errOut strings.Builder
	cmd.SetErr(&errOut)
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--use-login-token") {
		t.Fatalf("err = %v, want a usage error naming the flag", err)
	}
}

// --use-login-token is refused up front under a profile, and without a login
// session even when a durable key exists.
func TestConnectLoginTokenFlagRejectedEarly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
		want  string
	}{
		{"profile", func(t *testing.T) {
			ensureCreds(t)
			bartolocli.Creds.Set("profiles.work.type", "apikey")
			viper.Set("profile", "work")
			t.Cleanup(func() { viper.Set("profile", "") })
		}, `profile "work"`},
		{"no session", func(t *testing.T) {
			if err := auth.ClearSession(); err != nil {
				t.Fatal(err)
			}
			SetUserEnvAPIKey("sk-durable")
		}, "needs a login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := keyMintServer(t)
			settings := sessionOtelHarness(t, srv)
			tc.setup(t)
			cmd := NewConnectCommand()
			cmd.SetArgs([]string{"claude", "otel", "--use-login-token", "--yes"})
			var sink strings.Builder
			cmd.SetErr(&sink)
			cmd.SetOut(&sink)
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			assertNoOtelExporter(t, settings)
		})
	}
}

// writeLoginTokenOtel wires otel with the login token and returns the settings path.
func writeLoginTokenOtel(t *testing.T) string {
	t.Helper()
	srv, _ := keyMintServer(t)
	settings := sessionOtelHarness(t, srv)
	var out strings.Builder
	if err := connectSelected(NewConnectCommand(), &reporter{w: &out}, &setupOptions{noInput: true, noProject: true, useLoginToken: true}, []string{"claude"}, []string{capCapture}, false); err != nil {
		t.Fatalf("connect: %v\n%s", err, out.String())
	}
	return settings
}

func TestConnectOtelStatusWarnsOnLoginToken(t *testing.T) {
	writeLoginTokenOtel(t)
	var out strings.Builder
	reportOtelWarnings(&reporter{w: &out}, []string{"claude"})
	if !strings.Contains(out.String(), "login token") {
		t.Errorf("status did not flag the login token:\n%s", out.String())
	}
	if got := wiredTargets([]string{"claude"}, []string{capCapture}, &setupOptions{}); len(got) != 1 || got[0].status != "warn" {
		t.Errorf("wired row = %+v, want warn", got)
	}
}

// The record is written with the token, not derived from the session cache.
func TestConnectOtelStatusWarnsAfterSessionChanges(t *testing.T) {
	writeLoginTokenOtel(t)
	srv, _ := keyMintServer(t)
	saveConnectSession(t, srv.URL, "other", "", "")
	var out strings.Builder
	reportOtelWarnings(&reporter{w: &out}, []string{"claude"})
	if !strings.Contains(out.String(), "login token") {
		t.Errorf("status lost the login-token warning:\n%s", out.String())
	}
}

// Swapping the login token for a durable key is a change, not "already configured".
func TestConnectOtelDurableKeySwapIsNotAlready(t *testing.T) {
	settings := writeLoginTokenOtel(t)
	SetUserEnvAPIKey("sk-durable")
	var out strings.Builder
	results, failed := connectOtel(&reporter{w: &out}, &setupOptions{noInput: true, noProject: true}, []string{"claude"})
	if failed || len(results) != 1 || results[0].Already || results[0].LoginToken || strings.Contains(out.String(), "already configured") {
		t.Fatalf("swap reported already: %+v\n%s", results, out.String())
	}
	if _, env := claudeSettings(t, settings); env["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer sk-durable" {
		t.Errorf("header = %v", env["OTEL_EXPORTER_OTLP_HEADERS"])
	}
	if otelLoginToken(settings) {
		t.Error("login-token record survived a durable key")
	}
	out.Reset()
	if results, _ := connectOtel(&reporter{w: &out}, &setupOptions{noInput: true}, []string{"claude"}); len(results) != 1 || !results[0].Already {
		t.Errorf("same key rerun not already: %+v", results)
	}
}

func TestConnectOtelIgnoredLoginTokenFlagIsSaid(t *testing.T) {
	writeLoginTokenOtel(t)
	SetUserEnvAPIKey("sk-durable")
	var out strings.Builder
	connectOtel(&reporter{w: &out}, &setupOptions{noInput: true, noProject: true, useLoginToken: true}, []string{"claude"})
	if !strings.Contains(out.String(), "--use-login-token is ignored") {
		t.Errorf("ignored flag not mentioned:\n%s", out.String())
	}
}

// setup exists to create the durable key, so it never offers the login token.
func TestConnectAuthWithoutLoginTokenChoiceUsesConfirm(t *testing.T) {
	srv, _ := keyMintServer(t)
	sessionOtelHarness(t, srv)
	confirmed := 0
	opts := setupOptions{noProject: true, noLoginToken: true,
		chooseFn:  func(string, []string) int { t.Fatal("must not offer the login token"); return -1 },
		confirmFn: func(string, bool) bool { confirmed++; return false }}
	var out strings.Builder
	if err := connectSelected(NewConnectCommand(), &reporter{w: &out}, &opts, []string{"claude"}, []string{capCapture}, false); err != nil {
		t.Fatalf("connect: %v\n%s", err, out.String())
	}
	if confirmed != 1 {
		t.Errorf("confirm asked %d times, want 1", confirmed)
	}
}

func TestConnectLoginTokenRefusedUnderProfile(t *testing.T) {
	srv, _ := keyMintServer(t)
	settings := sessionOtelHarness(t, srv)
	ensureCreds(t)
	bartolocli.Creds.Set("profiles.work.type", "apikey")
	viper.Set("profile", "work")
	t.Cleanup(func() { viper.Set("profile", "") })
	var out strings.Builder
	results, failed := connectOtel(&reporter{w: &out}, &setupOptions{noInput: true, useLoginToken: true}, []string{"claude"})
	if !failed || len(results) != 1 || !strings.Contains(results[0].Error, `profile "work"`) {
		t.Fatalf("results = %+v failed = %v\n%s", results, failed, out.String())
	}
	assertNoOtelExporter(t, settings)
}

// Taking the login token at launch's prompt is for this run: it asks again.
func TestOfferLaunchKeyLoginTokenChoiceAsksAgain(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ensureCreds(t)
	t.Chdir(t.TempDir())
	asked := 0
	opts := &setupOptions{chooseFn: func(string, []string) int { asked++; return int(keySession) }}
	for range 2 {
		if key, err := offerLaunchKey(NewLaunchCommand(), opts); key != "" || err != nil {
			t.Fatalf("login token choice returned (%q, %v)", key, err)
		}
	}
	if asked != 2 {
		t.Fatalf("asked %d times, want 2: the login token choice must not silence the offer", asked)
	}
}

// Declining launch's key offer silences it for that directory only.
func TestOfferLaunchKeyRemembersDeclinePerDirectory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ensureCreds(t)
	prevDir := viper.GetString("config-directory")
	viper.Set("config-directory", t.TempDir())
	t.Cleanup(func() { viper.Set("config-directory", prevDir) })

	asked := 0
	opts := &setupOptions{chooseFn: func(string, []string) int { asked++; return int(keyOther) }}
	offer := func() {
		t.Helper()
		if key, err := offerLaunchKey(NewLaunchCommand(), opts); key != "" || err != nil {
			t.Fatalf("declined offer returned (%q, %v)", key, err)
		}
	}
	scratch, other := t.TempDir(), t.TempDir()
	t.Chdir(scratch)
	offer()
	offer()
	if asked != 1 {
		t.Fatalf("asked %d times in one directory, want once", asked)
	}
	t.Chdir(other)
	offer()
	if asked != 2 {
		t.Fatalf("a decline in one directory silenced another (asked %d)", asked)
	}
}

// The old otel flags still parse, as hidden aliases of the capture pair.
func TestOtelFlagsAreAliasesOfCapture(t *testing.T) {
	parse := func(args ...string) ([]string, error) {
		f := pflag.NewFlagSet("connect", pflag.ContinueOnError)
		sel := addCapabilityFlags(f)
		if err := f.Parse(args); err != nil {
			t.Fatal(err)
		}
		caps, _, err := resolveConnectCaps(nil, sel)
		return caps, err
	}
	caps, err := parse("--no-otel")
	if err != nil || slices.Contains(caps, capCapture) || len(caps) == 0 {
		t.Errorf("--no-otel: caps = %v, err = %v, want capture left out", caps, err)
	}
	caps, err = parse("--otel")
	if err != nil || !slices.Equal(caps, []string{capCapture}) {
		t.Errorf("--otel: caps = %v, err = %v, want only capture", caps, err)
	}
	if _, err := parse("--otel", "--no-capture"); err == nil || !strings.Contains(err.Error(), "both asked for and left out") {
		t.Errorf("--otel --no-capture: err = %v, want the conflict error", err)
	}
	for _, name := range []string{"otel", "no-otel"} {
		if fl := NewConnectCommand().Flags().Lookup(name); fl == nil || !fl.Hidden {
			t.Errorf("--%s missing or not hidden on orq connect", name)
		}
	}
}

// For one release, `orq connect -o json` reports capture under both names.
func TestConnectJSONReportsCaptureUnderTheOldKeyToo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	credsHarness(t)
	ensureFormatter(t)
	resetSetupMemos(t)
	var out strings.Builder
	prev := bartolocli.Stdout
	bartolocli.Stdout = &out
	t.Cleanup(func() { bartolocli.Stdout = prev })

	cmd := NewConnectCommand()
	cmd.SetArgs([]string{"kimi", "capture"})
	_ = cmd.Execute()
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(jsonPayload(t, out.String())), &payload); err != nil {
		t.Fatalf("payload is not JSON: %v\n%s", err, out.String())
	}
	if payload["capture"] == nil || string(payload["capture"]) != string(payload["otel"]) {
		t.Errorf("capture = %s, otel = %s, want the same results under both", payload["capture"], payload["otel"])
	}
}

func TestDisconnectJSONListsTheOldCaptureName(t *testing.T) {
	otelMachine(t)
	useFakeClaudePlugins(t, &fakeClaudePlugins{})
	ensureFormatter(t)
	if out, err := connectClaudeOtel(t); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}

	var out strings.Builder
	prev := bartolocli.Stdout
	bartolocli.Stdout = &out
	t.Cleanup(func() { bartolocli.Stdout = prev })
	cmd := NewDisconnectCommand()
	cmd.SetArgs([]string{"claude", "capture", "--yes"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}

	var payload struct {
		CodingAgents []struct {
			Agent   string   `json:"agent"`
			Removed []string `json:"removed"`
		} `json:"coding_agents"`
	}
	if err := json.Unmarshal([]byte(jsonPayload(t, out.String())), &payload); err != nil {
		t.Fatalf("payload is not JSON: %v\n%s", err, out.String())
	}
	if len(payload.CodingAgents) != 1 || !slices.Equal(payload.CodingAgents[0].Removed, []string{capCapture, capOtelAlias}) {
		t.Errorf("coding_agents = %+v, want claude with removed [capture otel]", payload.CodingAgents)
	}
}

func TestConnectStatusReportIsOnStdout(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	var stdout, stderr strings.Builder
	t.Cleanup(atTerminal(t, &stdout, &stderr))

	c := NewConnectCommand()
	c.SetArgs([]string{"status", "claude", "mcp"})
	if err := c.Execute(); err != nil {
		t.Fatalf("connect status: %v", err)
	}
	if !strings.Contains(stdout.String(), "nothing wired for claude") || stderr.String() != "" {
		t.Errorf("stdout = %q, stderr = %q, want the report on stdout alone", stdout.String(), stderr.String())
	}
}

// A script has only the payload to go on: every warn row needs its reason in it,
// and a capability an agent lacks must not vanish.
func TestConnectStatusJSONCarriesEveryReason(t *testing.T) {
	home := connectStatusHarness(t)
	dir := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("ANTHROPIC_BASE_URL", "")
	saved := claudeManagedDir
	claudeManagedDir = filepath.Join(home, "managed")
	t.Cleanup(func() { claudeManagedDir = saved })
	project := t.TempDir()
	for _, d := range []string{dir, filepath.Join(project, ".claude")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeSettings(t, filepath.Join(dir, "settings.json"), map[string]any{"env": map[string]any{"ANTHROPIC_BASE_URL": launch.DefaultClaudeGatewayURL}})
	writeSettings(t, filepath.Join(project, ".claude", "settings.json"), map[string]any{"env": map[string]any{"ANTHROPIC_BASE_URL": "https://proxy.example.com"}})
	t.Chdir(project)

	status := func(args ...string) (statusReport, string) {
		t.Helper()
		var stdout, stderr strings.Builder
		prevOut, prevErr := bartolocli.Stdout, bartolocli.Stderr
		bartolocli.Stdout, bartolocli.Stderr = &stdout, &stderr
		defer func() { bartolocli.Stdout, bartolocli.Stderr = prevOut, prevErr }()
		viper.Set("output-format", "json")
		defer viper.Set("output-format", "")
		c := NewConnectCommand()
		c.SetArgs(append([]string{"status"}, args...))
		if err := c.Execute(); err != nil {
			t.Fatalf("connect status %v: %v", args, err)
		}
		var report statusReport
		if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil {
			t.Fatalf("stdout is not one JSON document: %v\n%s", err, stdout.String())
		}
		return report, stderr.String()
	}

	report, stderr := status("claude", "gateway")
	if len(report.Wired) != 1 || report.Wired[0].Status != "warn" {
		t.Errorf("wired = %+v, want one warn row for the overridden route", report.Wired)
	}
	found := false
	for _, w := range report.Warnings {
		found = found || strings.Contains(w, "proxy.example.com")
	}
	if !found || !strings.Contains(stderr, "proxy.example.com") {
		t.Errorf("warnings = %q, stderr = %q, want the override in both", report.Warnings, stderr)
	}

	report, _ = status("pi", "mcp")
	want := []capabilityGap{{Agent: "pi", Capability: capMCP}}
	if !slices.Equal(report.Unsupported, want) || len(report.Wired) != 0 || len(report.Unwired) != 0 {
		t.Errorf("report = %+v, want only unsupported %+v", report, want)
	}
}
