package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/rs/zerolog"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"orq/cli/custom/auth"
	"orq/cli/custom/skills"
)

// chdir moves into dir for the duration of the test.
func chdir(t *testing.T, dir string) {
	t.Helper()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
}

// Tokens are echoed to the terminal and into scrollback; only a prefix should
// ever appear.
func TestMaskToken(t *testing.T) {
	const token = "sk-orq-abcdefghijklmnop-secretpart"
	masked := maskToken(token)
	if strings.Contains(masked, "secretpart") {
		t.Errorf("masked token still contains the secret: %q", masked)
	}
	if len(masked) > 16 {
		t.Errorf("masked token is too long: %q", masked)
	}
	if short := maskToken("sk-orq-tiny"); strings.Contains(short, "tiny") {
		t.Errorf("short token was not masked: %q", short)
	}
}

// Every provider config reaches the credential from an absolute path: codex
// through env_key, opencode and kilo through {env:ORQ_API_KEY}, kimi literally.
// opencode discards a project config containing env references entirely and
// then silently answers from whatever other provider it can find, while kilo
// reports the file as invalid — so a project-relative copy would be written and
// never used.
func TestProviderConfigsResolveToOneAbsolutePath(t *testing.T) {
	for _, spec := range agentRegistry() {
		if spec.providerConfig == nil {
			continue
		}
		project, err := spec.providerConfig(false)
		if err != nil {
			t.Fatal(err)
		}
		global, err := spec.providerConfig(true)
		if err != nil {
			t.Fatal(err)
		}
		if project != global {
			t.Errorf("%s: project path %q != global path %q", spec.ID, project, global)
		}
		if !filepath.IsAbs(global) {
			t.Errorf("%s: path %q is not absolute", spec.ID, global)
		}
	}
}

func TestAgentRegistryIsComplete(t *testing.T) {
	want := []string{"claude", "codex", "opencode", "antigravity", "kimi", "kilo", "pi", "omp", "cursor"}
	got := agentIDs()
	if len(got) != len(want) {
		t.Fatalf("registry has %d agents, want %d", len(got), len(want))
	}
	for i, id := range want {
		if got[i] != id {
			t.Errorf("agent[%d] = %q, want %q", i, got[i], id)
		}
	}
	for _, id := range want {
		spec, ok := lookupAgent(id)
		if !ok {
			t.Fatalf("%s not found", id)
		}
		if spec.Label == "" {
			t.Errorf("%s has no label", id)
		}
	}
}

// Project names are user-supplied and the key name has validation rules we do
// not control, so anything exotic must be stripped before it is sent.
func TestSanitizeKeyName(t *testing.T) {
	cases := map[string]string{
		"orq-cli host · project":   "orq-cli host project",
		"orq-cli host  My Project": "orq-cli host My Project",
		"emoji 🚀 name":             "emoji name",
		"  padded  ":               "padded",
		"···":                      "orq-cli",
		"":                         "orq-cli",
	}
	for in, want := range cases {
		if got := sanitizeKeyName(in); got != want {
			t.Errorf("sanitizeKeyName(%q) = %q, want %q", in, got, want)
		}
	}
	long := sanitizeKeyName(strings.Repeat("a", 200))
	if len(long) > 64 {
		t.Errorf("length %d exceeds 64", len(long))
	}
}

// The providers step exists to tell "no provider connected" apart from "the
// catalogue is full of models nobody enabled". is_active is true for every
// entry the gateway knows about, so counting it reported hundreds of models on
// a workspace with nothing connected and the warning could never fire. The
// count also requires function calling, or "N models available" precedes
// "no models to offer" from the same catalogue.
func TestCountEnabledModelsIgnoresInactive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v2/models") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		// /v2/models answers with a bare array, not a {data: []} envelope.
		fmt.Fprint(w, `[{"provider":"openai","model_id":"gpt-5-mini","model_type":"chat","is_active":true,"enabled":true,"has_functions":true},
		                {"provider":"openai","model_id":"gpt-4","model_type":"chat","is_active":true,"enabled":false,"has_functions":true},
		                {"provider":"openai","model_id":"old-chat","model_type":"chat","is_active":true,"enabled":true},
		                {"provider":"openai","model_id":"dall-e","model_type":"image","is_active":true,"enabled":true}]`)
	}))
	defer srv.Close()

	got, err := listEnabledModels(auth.NewClient(srv.URL), &authState{apiBase: srv.URL, bearer: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Fatalf("counted %d enabled models, want 1", got)
	}
}

// /v2/projects pages at 25 by default. Stopping at page one makes a name
// lookup miss an existing project and create a duplicate instead of reusing it.
func TestListProjectsFollowsPages(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Query().Get("starting_after"))
		switch r.URL.Query().Get("starting_after") {
		case "":
			fmt.Fprint(w, `{"data":[{"project_id":"p1","name":"first"},{"project_id":"p2","name":"second"}],"has_more":true}`)
		case "p2":
			fmt.Fprint(w, `{"data":[{"project_id":"p3","name":"Ferranti"}],"has_more":false}`)
		default:
			t.Errorf("unexpected cursor %q", r.URL.Query().Get("starting_after"))
		}
	}))
	defer srv.Close()

	projects, err := auth.NewClient(srv.URL).ListProjects("t")
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 3 {
		t.Fatalf("got %d projects, want 3 across both pages", len(projects))
	}
	if projects[2].Name != "Ferranti" {
		t.Errorf("second page missing: %+v", projects)
	}
	if len(seen) != 2 || seen[1] != "p2" {
		t.Errorf("cursor walk: %v", seen)
	}
}

// Every dashboard settings page lives under the workspace key. An unprefixed
// link — which is what setup printed on every run — lands on a route that does
// not exist, and a self-hosted install has no dashboard URL at all, so both
// cases have to degrade to something that still helps.
func TestWorkspaceURLPrefixesTheWorkspaceOrFallsBackToDocs(t *testing.T) {
	t.Setenv("ORQ_WEB_BASE_URL", "")
	key := "acme"
	signedIn := &authState{
		apiBase: auth.DefaultAPIBaseURL,
		session: &auth.Session{ActiveWorkspaceKey: &key},
	}

	if got, want := workspaceURL(signedIn, providersPath), defaultWebBaseURL+"/acme/router/providers"; got != want {
		t.Errorf("BYOK link: got %s, want %s", got, want)
	}
	if got, want := workspaceURL(signedIn, creditsPath), defaultWebBaseURL+"/acme/admin/credits"; got != want {
		t.Errorf("credits link: got %s, want %s", got, want)
	}

	// No session means no workspace to name — an --api-key run. Emitting the
	// unprefixed page would be worse than sending them to the docs.
	if got := workspaceURL(&authState{apiBase: auth.DefaultAPIBaseURL}, providersPath); !strings.HasPrefix(got, docsURL) {
		t.Errorf("keyless: got %s, want a docs link", got)
	}
	if got := workspaceURL(&authState{apiBase: "https://orq.internal"}, providersPath); !strings.HasPrefix(got, docsURL) {
		t.Errorf("self-hosted: got %s, want a docs link", got)
	}

	t.Setenv("ORQ_WEB_BASE_URL", "https://orq.internal/app/")
	selfHosted := &authState{apiBase: "https://orq.internal", session: &auth.Session{ActiveWorkspaceKey: &key}}
	if got, want := workspaceURL(selfHosted, providersPath), "https://orq.internal/app/acme/router/providers"; got != want {
		t.Errorf("override: got %s, want %s", got, want)
	}
}

// Agent configs reference ORQ_API_KEY instead of inlining the key, so setup has
// to leave something behind that actually puts it in the environment — in the
// syntax of the user's shell, since fish cannot parse `export VAR=value`. The
// file holds a live credential, so it must not be world-readable.
func TestWriteShellEnvFile(t *testing.T) {
	cases := []struct {
		shell    string
		wantFile string
		wantLine string
	}{
		{"/bin/zsh", "env", "export ORQ_API_KEY=test-token-value"},
		{"/bin/bash", "env", "export ORQ_API_KEY=test-token-value"},
		{"/opt/homebrew/bin/fish", "env.fish", "set -gx ORQ_API_KEY test-token-value"},
		{"/bin/sh", "env", "export ORQ_API_KEY=test-token-value"},
		{"/usr/bin/some-future-shell", "env", "export ORQ_API_KEY=test-token-value"},
		{"", "env", "export ORQ_API_KEY=test-token-value"},
	}
	for _, tc := range cases {
		t.Run(tc.shell, func(t *testing.T) {
			dir := t.TempDir()
			viper.Set("config-directory", dir)
			t.Cleanup(func() { viper.Set("config-directory", "") })
			t.Setenv("SHELL", tc.shell)

			path, err := writeShellEnvFile(newReporter(true), "test-token-value")
			if err != nil {
				t.Fatalf("writeShellEnvFile: %v", err)
			}
			if got := filepath.Base(path); got != tc.wantFile {
				t.Errorf("file = %q, want %q", got, tc.wantFile)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), tc.wantLine) {
				t.Errorf("env file lacks %q:\n%s", tc.wantLine, body)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode != 0o600 {
				t.Errorf("mode = %o, want 600", mode)
			}
		})
	}
}

func TestWriteShellEnvFileTightensBeforeWritingExistingFile(t *testing.T) {
	dir := t.TempDir()
	viper.Set("config-directory", dir)
	t.Cleanup(func() { viper.Set("config-directory", "") })
	t.Setenv("SHELL", "/bin/zsh")
	path := filepath.Join(dir, "env")
	if err := os.WriteFile(path, []byte("export ORQ_API_KEY=old-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := writeShellEnvFile(&reporter{w: &out}, "new-token"); err != nil {
		t.Fatalf("writeShellEnvFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %o, want 600", got)
	}
	if !strings.Contains(out.String(), "treat the exposed API key as compromised") {
		t.Errorf("warning = %q, want exposure warning", out.String())
	}
}

// An unrecognised shell must still get a runnable command; only the profile
// file is unknown. Printing an empty line would leave the user with nothing.
func TestDetectShellAlwaysGivesACommand(t *testing.T) {
	t.Setenv("SHELL", "/usr/bin/some-future-shell")
	sh := detectShell("/tmp/orqcfg")
	if sh.Profile != "" {
		t.Errorf("Profile = %q, want empty for an unknown shell", sh.Profile)
	}
	if sh.Line == "" {
		t.Error("Line is empty; the user would be told to run nothing")
	}
}

// fakeAuthHandler stands in for the generated client's bearer handler, which is
// registered by initGeneratedRuntime and so is absent in unit tests.
type fakeAuthHandler struct{}

func (fakeAuthHandler) ProfileKeys() []string { return []string{"api_key"} }
func (fakeAuthHandler) OnRequest(*zerolog.Logger, *http.Request) error {
	return nil
}

// bartolo resolves a profile's "type" against its handler registry verbatim, so
// a profile whose type names no handler authenticates nothing: every generated
// command aborts with "no authentication handler configured". The type we write
// must be one the registry answers to.
func TestWriteAPIKeyProfileWritesAResolvableType(t *testing.T) {
	restore := bartolocli.AuthHandlers
	t.Cleanup(func() { bartolocli.AuthHandlers = restore })
	if bartolocli.Creds == nil {
		// initAuth, which normally creates this, runs from the generated
		// runtime that unit tests do not start.
		bartolocli.Creds = newTestCreds(t)
		t.Cleanup(func() { bartolocli.Creds = nil })
	}

	for _, registered := range []string{"", "apikey"} {
		t.Run("handler registered as "+strconv.Quote(registered), func(t *testing.T) {
			bartolocli.AuthHandlers = map[string]bartolocli.AuthHandler{
				registered: fakeAuthHandler{},
			}
			dir := t.TempDir()
			viper.Set("config-directory", dir)
			// saveAPIKeyProfile only writes a named, selected profile now
			//: there is no `default` fallback, so select one.
			viper.Set("profile", "named")
			t.Cleanup(func() { viper.Set("config-directory", ""); viper.Set("profile", "") })

			if err := saveAPIKeyProfile("a-key"); err != nil {
				t.Fatalf("saveAPIKeyProfile: %v", err)
			}
			written := bartolocli.Creds.GetString("profiles.named.type")
			if _, ok := bartolocli.AuthHandlers[written]; !ok {
				t.Errorf("wrote type %q, which resolves to no handler", written)
			}
		})
	}
}

// credsHarness points bartolo's credential store and the config directory at
// throwaway state so profile reads and writes never touch the real machine.
func credsHarness(t *testing.T) {
	t.Helper()
	restoreCreds, restoreHandlers := bartolocli.Creds, bartolocli.AuthHandlers
	// Restore the previous values rather than zeroing them: these viper keys are
	// process globals shared with every other test in the package, and zeroing
	// them has broken unrelated tests here before.
	prevDir, prevProfile := viper.GetString("config-directory"), viper.GetString("profile")
	bartolocli.Creds = newTestCreds(t)
	bartolocli.AuthHandlers = map[string]bartolocli.AuthHandler{"apikey": fakeAuthHandler{}}
	// Preserve an explicit temp HOME a caller prepared for provider fixtures;
	// otherwise keep session writes away from the developer's real ~/.orq.
	home := filepath.Clean(os.Getenv("HOME"))
	tempRoot := filepath.Clean(os.TempDir()) + string(os.PathSeparator)
	if home == "." || !strings.HasPrefix(home+string(os.PathSeparator), tempRoot) {
		t.Setenv("HOME", t.TempDir())
	}
	viper.Set("config-directory", t.TempDir())
	origServer, origSource := auth.Server(), auth.ServerSource()
	auth.SetServer("", "default")
	urls := auth.ResolveURLs("")
	if err := auth.SaveSession(&auth.Session{
		Version:         1,
		APIBaseURL:      urls.APIBaseURL,
		V1BaseURL:       urls.V1BaseURL,
		AuthBaseURL:     urls.AuthBaseURL,
		ProfileBaseURL:  urls.ProfileBaseURL,
		RefreshToken:    "refresh-token",
		BootstrapToken:  auth.StoredAccessToken{Token: "bootstrap-token", ExpiresAt: "2099-01-01T00:00:00Z"},
		WorkspaceTokens: map[string]auth.StoredAccessToken{},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bartolocli.Creds, bartolocli.AuthHandlers = restoreCreds, restoreHandlers
		viper.Set("config-directory", prevDir)
		viper.Set("profile", prevProfile)
		auth.SetServer(origServer, origSource)
	})
}

func TestResolveAuthPersistsSuppliedKeyToSelectedProfile(t *testing.T) {
	credsHarness(t)
	viper.Set("profile", "new")
	state, err := resolveAuth(context.Background(), &reporter{w: io.Discard}, &setupOptions{
		apiKey: "sk-orq-profile", persistKey: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.bearer != "sk-orq-profile" || bartolocli.Creds.GetString("profiles.new.api_key") != "sk-orq-profile" {
		t.Errorf("supplied key was not saved to the selected profile: state=%+v", state)
	}
	login, err := auth.ReadAPIKeyLogin()
	if err != nil || login != nil {
		t.Errorf("selected profile also wrote a host-keyed login: %+v, %v", login, err)
	}
}

func TestResolveAuthDefersUnselectedKeyUntilSetupCompletes(t *testing.T) {
	credsHarness(t)
	viper.Set("profile", "")
	if err := auth.ClearSession(); err != nil {
		t.Fatal(err)
	}
	if err := auth.SaveAPIKeyLogin(&auth.APIKeyLogin{APIKey: "sk-orq-existing"}); err != nil {
		t.Fatal(err)
	}
	opts := &setupOptions{apiKey: "sk-orq-login", persistKey: true}
	rep := &reporter{w: io.Discard}
	state, err := resolveAuth(context.Background(), rep, opts)
	if err != nil {
		t.Fatal(err)
	}
	if state.bearer != "sk-orq-login" || bartolocli.ProfileExists("default") {
		t.Errorf("unselected key wrote a profile or did not resolve: state=%+v", state)
	}
	login, err := auth.ReadAPIKeyLogin()
	if err != nil || login == nil || login.APIKey != "sk-orq-existing" {
		t.Fatalf("resolveAuth replaced the previous login before setup completed: %+v, err = %v", login, err)
	}
	if err := persistUnselectedSetupKey(rep, state, opts, false); err != nil {
		t.Fatal(err)
	}
	login, err = auth.ReadAPIKeyLogin()
	if err != nil || login == nil || login.APIKey != "sk-orq-existing" {
		t.Fatalf("failed setup replaced the previous login: %+v, err = %v", login, err)
	}
	if err := persistUnselectedSetupKey(rep, state, opts, true); err != nil {
		t.Fatal(err)
	}
	login, err = auth.ReadAPIKeyLogin()
	if err != nil || login == nil || login.APIKey != "sk-orq-login" {
		t.Errorf("successful setup did not save the supplied key: %+v, err = %v", login, err)
	}
}

// Setup keys its login to the --server host, so a later bare launch or connect
// must resolve that host too.
func TestSetupPersistsTypedServerOnlyWhenComplete(t *testing.T) {
	credsHarness(t)
	t.Cleanup(func() { viper.Set("server-default", ""); viper.Set("server", "") })
	viper.Set("server-default", "")
	configPath := filepath.Join(viper.GetString("config-directory"), "config.json")
	if err := os.WriteFile(configPath, []byte(`{"server":"https://legacy.example","profile-selected":"ci"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := &reporter{w: io.Discard}

	auth.SetServer("https://env.example", "env")
	if err := persistSetupServer(rep, true); err != nil {
		t.Fatal(err)
	}
	auth.SetServer("https://self.example", "flag")
	if err := persistSetupServer(rep, false); err != nil {
		t.Fatal(err)
	}
	if got := viper.GetString("server-default"); got != "" {
		t.Fatalf("env host or incomplete setup persisted %q", got)
	}
	auth.SetServer("https://profile.example", "profile")
	if err := persistSetupServer(rep, true); err != nil {
		t.Fatal(err)
	}
	if got := viper.GetString("server-default"); got != "" {
		t.Fatalf("profile host was persisted as a default: %q", got)
	}

	auth.SetServer("https://self.example", "flag")
	if err := persistSetupServer(rep, true); err != nil {
		t.Fatal(err)
	}
	if got := viper.GetString("server-default"); got != "https://self.example" {
		t.Errorf("server-default = %q, want the typed host", got)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	if config["server-default"] != "https://self.example" || config["profile-selected"] != "ci" {
		t.Errorf("config.json = %s, want server-default written and other keys kept", raw)
	}
	if _, ok := config["server"]; ok {
		t.Errorf("config.json kept the legacy server key: %s", raw)
	}
}

func TestCredentialFreeSetupPersistsTypedServerBeforeReturning(t *testing.T) {
	_, _ = mcpMachine(t, ".claude")
	settings := filepath.Join(os.Getenv("HOME"), ".claude", "settings.json")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(settings))
	t.Setenv("ORQ_API_KEY", "")
	ResetUserEnvAPIKey()
	t.Cleanup(ResetUserEnvAPIKey)
	prevNoInput := viper.Get("no-input")
	viper.Set("no-input", true)
	t.Cleanup(func() { viper.Set("no-input", prevNoInput) })
	prevDir, prevDefault := viper.GetString("config-directory"), viper.GetString("server-default")
	prevProfile := viper.GetString("profile")
	viper.Set("config-directory", t.TempDir())
	viper.Set("server-default", "")
	viper.Set("profile", "ci")
	bartolocli.Creds.Set("profiles.ci.api_key", "sk-ci")
	bartolocli.Creds.Set("profiles.ci.type", "apikey")
	if err := saveCreds(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		viper.Set("config-directory", prevDir)
		viper.Set("server-default", prevDefault)
		viper.Set("profile", prevProfile)
	})
	auth.SetServer("https://self.example", "flag")
	t.Cleanup(func() { auth.SetServer("", "default") })

	cmd := &cobra.Command{Use: "orq", Version: "test"}
	err := runSetup(cmd, &setupOptions{caps: []string{capCapture}, yes: true})
	if err != nil {
		t.Fatalf("credential-free setup: %v", err)
	}
	if _, err := os.Stat(settings); err != nil {
		t.Fatalf("setup did not write the requested telemetry config: %v", err)
	}
	if got := viper.GetString("server-default"); got != "https://self.example" {
		t.Fatalf("server-default = %q, want typed server", got)
	}
	if got := bartolocli.Creds.GetString("profiles.ci.server"); got != "https://self.example" {
		t.Fatalf("active profile server = %q, want typed server", got)
	}
	config, err := os.ReadFile(filepath.Join(viper.GetString("config-directory"), "config.json"))
	var saved map[string]string
	if err == nil {
		err = json.Unmarshal(config, &saved)
	}
	if err != nil || saved["server-default"] != "https://self.example" {
		t.Fatalf("follow-up server config = %s, err=%v", config, err)
	}
}

func TestCredentialFreeConnectFinalizesOnlyAfterSuccessfulWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dryRun bool
		badCfg bool
	}{
		{name: "dry run", dryRun: true},
		{name: "failed write", badCfg: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _ = mcpMachine(t, ".claude")
			settings := filepath.Join(os.Getenv("HOME"), ".claude", "settings.json")
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(settings))
			if tc.badCfg {
				if err := os.WriteFile(settings, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			called := false
			opts := &setupOptions{yes: true, onConnectSuccess: func(*reporter) error { called = true; return nil }}
			cmd := &cobra.Command{Use: "connect"}
			args := []string{"claude", capCapture}
			err := runConnect(cmd, opts, args, tc.dryRun)
			if tc.badCfg && err == nil {
				t.Fatal("connect with invalid settings succeeded")
			}
			if called {
				t.Fatal("setup finalizer ran without a successful actual write")
			}
		})
	}
}

func TestCredentialFreeConnectReportsWiringWhenServerSaveFails(t *testing.T) {
	_, _ = mcpMachine(t, ".claude")
	settings := filepath.Join(os.Getenv("HOME"), ".claude", "settings.json")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(settings))
	// otel writes nothing without a durable key; give it one so the save-failure path runs.
	t.Setenv("ORQ_API_KEY", "")
	SetUserEnvAPIKey("sk-live")
	t.Cleanup(ResetUserEnvAPIKey)
	wantErr := errors.New("server configuration is not writable")
	opts := &setupOptions{yes: true, onConnectSuccess: func(*reporter) error { return wantErr }}
	var gotErr error
	out := captureStdout(t, func() {
		gotErr = runConnect(&cobra.Command{Use: "setup"}, opts, []string{"claude", capCapture}, false)
	})
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("connect error = %v, want persistence error", gotErr)
	}
	if _, err := os.Stat(settings); err != nil {
		t.Fatalf("successful wiring was lost: %v", err)
	}
	if !strings.Contains(out, "capture") || !strings.Contains(out, "settings.json") {
		t.Fatalf("result omitted the wiring left on disk after server save failed: %s", out)
	}
}

func TestCredentialFreeConnectDoesNotFinalizeSkippedSkills(t *testing.T) {
	home, _ := mcpMachine(t, ".claude")
	names, err := skills.Names()
	if err != nil || len(names) == 0 {
		t.Fatalf("skill names: %v, %v", names, err)
	}
	for _, name := range names {
		foreign := filepath.Join(home, ".claude", "skills", name)
		if err := os.MkdirAll(foreign, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(foreign, "SKILL.md"), []byte("user-owned"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	called := false
	opts := &setupOptions{
		scope: scopeGlobal, confirmFn: func(string, bool) bool { return false },
		onConnectSuccess: func(*reporter) error { called = true; return nil },
	}
	if err := runConnect(&cobra.Command{Use: "setup"}, opts, []string{"claude", capSkills}, false); err != nil {
		t.Fatalf("skipped skills changed connect exit behavior: %v", err)
	}
	if called {
		t.Fatal("setup finalized despite every requested skill being skipped")
	}
}

func TestResolveAuthNonpersistentKeyLeavesStoredLoginUntouched(t *testing.T) {
	credsHarness(t)
	viper.Set("profile", "")
	if err := auth.SaveAPIKeyLogin(&auth.APIKeyLogin{APIKey: "sk-orq-existing"}); err != nil {
		t.Fatal(err)
	}
	state, err := resolveAuth(context.Background(), &reporter{w: io.Discard}, &setupOptions{
		apiKey: "sk-orq-temporary", persistKey: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.bearer != "sk-orq-temporary" {
		t.Errorf("current run used %q, want temporary key", state.bearer)
	}
	login, err := auth.ReadAPIKeyLogin()
	if err != nil || login == nil || login.APIKey != "sk-orq-existing" {
		t.Errorf("nonpersistent key changed stored login: %+v, err = %v", login, err)
	}
}

func TestFailedSetupLeavesPreviousAPIKeyLogin(t *testing.T) {
	credsHarness(t)
	ensureFormatter(t)
	viper.Set("profile", "")
	if err := auth.ClearSession(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	auth.SetServer(srv.URL, "test")
	if err := auth.SaveAPIKeyLogin(&auth.APIKeyLogin{APIKey: "sk-orq-existing"}); err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{Use: "setup"}
	cmd.Version = "test"
	err := runSetup(cmd, &setupOptions{apiKey: "sk-orq-rejected", persistKey: true, noProject: true})
	if err == nil {
		t.Fatal("setup with a rejected key succeeded")
	}
	login, readErr := auth.ReadAPIKeyLogin()
	if readErr != nil || login == nil || login.APIKey != "sk-orq-existing" {
		t.Errorf("failed setup replaced the previous login: %+v, err = %v", login, readErr)
	}
}

func saveTestGatewayKey(t *testing.T, key, workspace string) {
	t.Helper()
	session, err := auth.ReadSession()
	if err != nil || session == nil {
		t.Fatalf("session missing: %v", err)
	}
	session.GatewayKey = key
	session.GatewayWorkspace = workspace
	if err := auth.SaveSession(session); err != nil {
		t.Fatal(err)
	}
}

// An API key is minted against whatever workspace is active at mint time and
// stays scoped to it forever. Reusing it after the session resolved a different
// workspace wires every agent config — kimi holds the literal key — to the
// workspace the user just switched away from, and verification passes because
// the key is valid there. So the profile records the key's workspace, and reuse
// requires a match: a provable mismatch re-mints, and an unrecorded workspace
// (keys saved before the field existed, or brought via --api-key) is settled by
// asking the API which workspace the key belongs to.
func TestSavedKeyIsReusedOnlyForItsOwnWorkspace(t *testing.T) {
	wsA, wsB := "workspace-a", "workspace-b"
	cases := map[string]struct {
		storedWS string
		// keyWS is what the API says the saved key belongs to; empty means wsB.
		keyWS     string
		wantMints int64
	}{
		"same workspace reuses":                               {storedWS: wsB, wantMints: 0},
		"unrecorded workspace reuses on match":                {storedWS: "", wantMints: 0},
		"unrecorded workspace mints on API-reported mismatch": {storedWS: "", keyWS: wsA, wantMints: 1},
		"other workspace mints for it":                        {storedWS: wsA, wantMints: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			credsHarness(t)
			var mints int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/workspace-settings" {
					keyWS := tc.keyWS
					if keyWS == "" {
						keyWS = wsB
					}
					fmt.Fprintf(w, `{"settings":{"key":%q}}`, keyWS)
					return
				}
				if r.URL.Path == "/v2/api-keys/capabilities" {
					fmt.Fprint(w, `{"domains":[{"id":"chat_completions","group":3,"writable":true}]}`)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/v2/api-keys" {
					t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
				}
				atomic.AddInt64(&mints, 1)
				fmt.Fprint(w, `{"token":"sk-orq-fresh"}`)
			}))
			defer srv.Close()

			session, err := auth.ReadSession()
			if err != nil || session == nil {
				t.Fatalf("session missing: %v", err)
			}
			session.GatewayKey = "sk-orq-old"
			session.GatewayWorkspace = tc.storedWS
			if err := auth.SaveSession(session); err != nil {
				t.Fatal(err)
			}
			state := &authState{
				apiBase: srv.URL,
				bearer:  "session-token",
				session: onDiskLogin(t, &auth.Session{ActiveWorkspaceKey: &wsB, User: &auth.SessionUser{ID: "u1"}}),
			}
			// noInput skips every confirm.
			opts := &setupOptions{noInput: true}
			_, _, _, err = resolveAPIKey(newReporter(true), auth.NewClient(srv.URL), state, opts)
			if err != nil {
				t.Fatal(err)
			}
			if got := atomic.LoadInt64(&mints); got != tc.wantMints {
				t.Fatalf("minted %d keys, want %d", got, tc.wantMints)
			}

			wantKey := "sk-orq-old"
			if tc.wantMints > 0 {
				wantKey = "sk-orq-fresh"
			}
			// Every case ends recording workspace B, by one of two routes: a
			// replacement records the workspace it was minted for, and a reused
			// key has its workspace backfilled from the API's answer. The
			// backfill is what stops an unrecorded workspace staying unrecorded
			// forever, blinding `orq connect`, `orq launch` and `orq doctor`.
			if key, ws := savedAPIKey(); key != wantKey || ws != wsB {
				t.Errorf("profile holds (%q, %q), want (%q, %q)", key, ws, wantKey, wsB)
			}
		})
	}
}

// The subcommand never mints, so on a mismatch it must refuse — wiring with the
// saved key would silently point every agent at the key's workspace, not the
// one the session just resolved.
func TestKeyWorkspaceMismatch(t *testing.T) {
	cases := map[string]struct {
		saved, active string
		want          bool
	}{
		"different workspaces": {"ws-a", "ws-b", true},
		"same workspace":       {"ws-a", "ws-a", false},
		"saved unrecorded":     {"", "ws-b", false},
		"no session workspace": {"ws-a", "", false},
	}
	for name, tc := range cases {
		if got := keyWorkspaceMismatch(tc.saved, tc.active); got != tc.want {
			t.Errorf("%s: keyWorkspaceMismatch(%q, %q) = %v, want %v", name, tc.saved, tc.active, got, tc.want)
		}
	}
}

// Re-running setup must not stack duplicate source lines in the profile,
// however the user phrased the existing one.
func TestProfileSourcesEnvFileDetectsAnyPhrasing(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, ".zshenv")
	sh := shellSetup{EnvFile: "/home/u/.orq/env", Profile: profile, Line: ". /home/u/.orq/env"}

	if profileSourcesEnvFile(sh) {
		t.Error("missing profile reported as sourcing the env file")
	}
	if err := os.WriteFile(profile, []byte("source /home/u/.orq/env  # by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !profileSourcesEnvFile(sh) {
		t.Error("hand-written source line was not detected")
	}
}

// $HOME- and ~-relative spellings reference the same file; an absolute-path
// comparison missed them and stacked a duplicate source line.
func TestProfileSourcesEnvFileDetectsHomeRelativeSpelling(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(t.TempDir(), ".zshenv")
	sh := shellSetup{
		EnvFile: filepath.Join(home, ".orq", "env"),
		Profile: profile,
		Line:    ". " + filepath.Join(home, ".orq", "env"),
	}
	if err := os.WriteFile(profile, []byte(`[ -f "$HOME/.orq/env" ] && . "$HOME/.orq/env"`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !profileSourcesEnvFile(sh) {
		t.Error(`"$HOME/.orq/env" spelling was not detected`)
	}
}

// The tilde spelling is how users hand-write the line; the suffix match must
// cover it like the $HOME form.
func TestProfileSourcesEnvFileDetectsTildeSpelling(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(t.TempDir(), ".zshenv")
	sh := shellSetup{
		EnvFile: filepath.Join(home, ".orq", "env"),
		Profile: profile,
		Line:    ". " + filepath.Join(home, ".orq", "env"),
	}
	if err := os.WriteFile(profile, []byte(". ~/.orq/env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !profileSourcesEnvFile(sh) {
		t.Error("~/.orq/env spelling was not detected")
	}
}

// Terminals differ in color depth; emitting a truecolor sequence on a basic
// terminal prints garbage instead of a color, so the palette must degrade.
func TestBrandPaletteDegradesWithTerminal(t *testing.T) {
	env := func(vals map[string]string) func(string) string {
		return func(k string) string { return vals[k] }
	}
	brand, ok, _ := brandPalette(env(map[string]string{"COLORTERM": "truecolor"}))
	if !strings.Contains(brand, "38;2;223;83;37") || !strings.Contains(ok, "38;2;0;255;221") {
		t.Errorf("truecolor tier missing brand hexes: %q %q", brand, ok)
	}
	brand, ok, _ = brandPalette(env(map[string]string{"TERM": "xterm-256color"}))
	if !strings.Contains(brand, "38;5;166") || !strings.Contains(ok, "38;5;50") {
		t.Errorf("256-color tier wrong: %q %q", brand, ok)
	}
	brand, ok, _ = brandPalette(env(map[string]string{"TERM": "vt100"}))
	if strings.Contains(brand, "38;") || strings.Contains(ok, "38;") {
		t.Errorf("basic tier leaked extended sequences: %q %q", brand, ok)
	}
}

// Nothing selected short-circuits before any agent work; a selected agent
// enters the gateway branch. The branch's marker is its own per-agent "no
// models to offer" line — the client is empty, so entering the branch always
// ends there, and unlike the list-models warning it is not memoized.
func TestGatewayWiringBranch(t *testing.T) {
	// Without this the test reads whatever the memos were left holding and
	// passes only because it happens to run before the tests that set them.
	resetSetupMemos(t)

	for _, tc := range []struct {
		name        string
		noGateway   bool
		wantGateway bool
	}{
		{name: "selected → gateway", wantGateway: true},
		{name: "--no-gateway → nothing", noGateway: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			chdir(t, t.TempDir())
			var out strings.Builder
			rep := &reporter{w: &out}
			opts := &setupOptions{noGateway: tc.noGateway, noInput: true, agents: []string{"kimi"}}
			srv := emptyCatalogueServer(t)
			results, err := instrumentAgents(rep, auth.NewClient(srv.URL), &authState{apiBase: srv.URL, bearer: "sk-orq-fixture"}, opts)
			if err != nil {
				t.Fatalf("instrumentAgents: %v", err)
			}
			if !tc.wantGateway {
				// Length, not nil: the no-gateway path still returns one result
				// per agent whose skills landed, and returns an empty slice when
				// none did.
				if len(results) != 0 {
					t.Fatalf("nothing-to-wire returned %d results, want none", len(results))
				}
				return
			}
			if !strings.Contains(out.String(), "no models to offer") {
				t.Errorf("gateway branch not entered\noutput:\n%s", out.String())
			}
		})
	}
}

func TestSkillInstallAsksBeforeOverwritingExistingSkills(t *testing.T) {
	for _, tc := range []struct {
		name      string
		overwrite bool
	}{
		{name: "accepted", overwrite: true},
		{name: "declined", overwrite: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			chdir(t, t.TempDir())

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

			asked := 0
			opts := &setupOptions{
				noInput:   true,
				noGateway: true,
				agents:    []string{"codex"},
				caps:      []string{capSkills},
				confirmFn: func(message string, def bool) bool {
					asked++
					if !strings.Contains(message, "existing skill") || def {
						t.Errorf("confirmation = %q (default %v), want an existing-skills prompt defaulting to no", message, def)
					}
					return tc.overwrite
				},
			}
			if _, err := instrumentAgents(&reporter{w: &strings.Builder{}}, nil, nil, opts); err != nil {
				t.Fatalf("instrumentAgents: %v", err)
			}
			if asked != 1 {
				t.Fatalf("prompted %d times, want once", asked)
			}

			if tc.overwrite {
				if got := string(mustRead(t, foreignFile)); got == "user-owned" {
					t.Errorf("accepted overwrite left the foreign skill in place")
				}
			} else {
				info, err := os.Lstat(foreign)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode()&os.ModeSymlink != 0 {
					t.Errorf("declined overwrite replaced the foreign directory")
				}
				if got := string(mustRead(t, foreignFile)); got != "user-owned" {
					t.Errorf("declined overwrite changed the foreign skill to %q", got)
				}
			}
		})
	}
}

// A provider write the user consented to and did not get is an agent failure,
// not a warning: it must reach the exit code (via errAgentFailed on the agent's
// Error) and the JSON. It used to evaporate — rep.warn, exit 0, success in `-o json`.
func TestProviderWriteFailureIsAnAgentError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"provider":"anthropic","model_id":"claude-sonnet-4-6","refId":"anthropic/claude-sonnet-4-6",
		 "model_type":"chat","enabled":true,"is_active":true,"has_functions":true,
		 "metadata":{"context_window":200000,"max_output_tokens":64000}}]`)
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	// ~/.kimi-code as a file: the provider write cannot create config.toml under it.
	if err := os.WriteFile(filepath.Join(home, ".kimi-code"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	chdir(t, t.TempDir())

	// codingModels memoizes per process; an earlier test's empty catalogue
	// would short-circuit this one into "no models to offer".
	resetSetupMemos(t)

	var out strings.Builder
	rep := &reporter{w: &out}
	opts := &setupOptions{noInput: true, agents: []string{"kimi"}}
	results, err := instrumentAgents(rep, auth.NewClient(srv.URL), &authState{apiBase: srv.URL, bearer: "t"}, opts)
	if err != nil {
		t.Fatalf("instrumentAgents: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	if results[0].Error == "" {
		t.Errorf("provider write failed but agent Error is empty — the failure would exit 0; output:\n%s", out.String())
	}
}

// Non-interactive setup mints and saves the key, wires nothing, and points at
// connect; connect then wires with the key setup saved. The pair is the CI
// composition and covers the mint-to-config chain end to end.
func TestSetupMintsThenConnectWires(t *testing.T) {
	prevDefault := viper.GetString("server-default")
	t.Cleanup(func() { viper.Set("server-default", prevDefault) })
	const minted = "sk-orq-MINTED-THIS-RUN"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "ProfileService"):
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"a@b.c","display_name":"A",
			 "workspaces":[{"key":"acme","name":"Acme"}],"preferences":{"active_workspace":"acme"}}}`)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "api-keys"):
			fmt.Fprintf(w, `{"token":%q}`, minted)
		case strings.Contains(r.URL.Path, "model"):
			fmt.Fprint(w, `[{"provider":"anthropic","model_id":"claude-sonnet-4-6","refId":"anthropic/claude-sonnet-4-6",
			 "model_type":"chat","enabled":true,"is_active":true,"has_functions":true,
			 "metadata":{"context_window":200000,"max_output_tokens":64000}}]`)
		case strings.HasSuffix(r.URL.Path, "/v2/credits"):
			fmt.Fprint(w, `{"balance":25,"currency":"usd"}`)
		case r.URL.Path == "/v2/workspace-settings":
			fmt.Fprint(w, `{"settings":{"key":"acme"}}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Setenv("ORQ_API_BASE_URL", "")
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer("", "default") })
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}
	viper.Set("config-directory", t.TempDir())
	viper.Set("no-input", true)
	t.Cleanup(func() { viper.Set("config-directory", ""); viper.Set("no-input", false) })
	if bartolocli.Creds == nil {
		bartolocli.Creds = newTestCreds(t)
		t.Cleanup(func() { bartolocli.Creds = nil })
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	key := "acme"
	exp := time.Now().Add(time.Hour).Format(time.RFC3339)
	if err := auth.SaveSession(&auth.Session{
		Version: 1, APIBaseURL: srv.URL, AuthBaseURL: srv.URL, V1BaseURL: srv.URL, ProfileBaseURL: srv.URL,
		RefreshToken: "refresh", BootstrapToken: auth.StoredAccessToken{Token: "bootstrap", ExpiresAt: exp},
		ActiveWorkspaceKey: &key,
		WorkspaceTokens:    map[string]auth.StoredAccessToken{key: {Token: "session-token", ExpiresAt: exp}},
	}); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	setup := NewSetupCommand()
	setup.SetArgs([]string{})
	if err := setup.Execute(); err != nil {
		t.Fatalf("setup: %v", err)
	}
	configJSON, err := os.ReadFile(filepath.Join(viper.GetString("config-directory"), "config.json"))
	if err != nil {
		t.Fatalf("setup did not persist config.json: %v", err)
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(configJSON, &config); err != nil {
		t.Fatalf("config.json: %v", err)
	}
	var savedServer string
	if err := json.Unmarshal(config["server-default"], &savedServer); err != nil || savedServer != srv.URL {
		t.Fatalf("server-default=%q, err=%v; want completed --server host %q", savedServer, err, srv.URL)
	}
	if saved, _ := savedAPIKey(); saved != minted {
		t.Fatalf("saved key = %q, want the minted one", saved)
	}
	if _, err := os.Stat(filepath.Join(home, ".kimi-code", "config.toml")); !os.IsNotExist(err) {
		t.Error("non-interactive setup wired an agent")
	}

	resetSetupMemos(t)
	connect := NewConnectCommand()
	connect.SetArgs([]string{"kimi"})
	if err := connect.Execute(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if err != nil {
		t.Fatalf("provider not wired: %v", err)
	}
	if !strings.Contains(string(data), minted) {
		t.Error("the minted key did not reach the agent config")
	}
	if strings.Contains(string(data), "session-token") {
		t.Error("the session token reached an agent config")
	}
}

// verified only says the API answered. Deriving the verdict from it alone
// printed "✓ Setup complete" and "setup_complete": true directly above an agent
// that failed to wire — the exit code was right, so a human saw a green verdict
// and CI keying on the field read success.
func TestSetupCompleteRequiresBothHalves(t *testing.T) {
	wired := agentResult{Agent: "kimi", Provider: "/x/config.toml"}
	failed := agentResult{Agent: "kimi", Error: "permission denied"}
	for name, tc := range map[string]struct {
		verified bool
		agents   []agentResult
		want     bool
	}{
		"verified, all wired":      {true, []agentResult{wired}, true},
		"verified, one failed":     {true, []agentResult{wired, failed}, false},
		"verified, nothing to do":  {true, nil, true},
		"unverified, all wired":    {false, []agentResult{wired}, false},
		"unverified and a failure": {false, []agentResult{failed}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := setupComplete(tc.verified, tc.agents); got != tc.want {
				t.Errorf("setupComplete(%v, %d agents) = %v, want %v", tc.verified, len(tc.agents), got, tc.want)
			}
		})
	}

	// The screen renders the same verdict it is given.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ORQ_API_KEY", "sk-orq-set")
	var out strings.Builder
	printFinalScreen(&reporter{w: &out}, []agentResult{failed}, map[string]string{},
		setupComplete(true, []agentResult{failed}), &setupOptions{})
	if strings.Contains(out.String(), "Setup complete") {
		t.Errorf("a run with a failed agent claimed completion:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "failed checks") {
		t.Errorf("a failed run did not say so:\n%s", out.String())
	}
}

// agentResult.Error must become a non-zero exit: "wire failed, exit 0" is the
// regression this pins. connect is the wiring path drivable without a TTY.
func TestAFailedWireExitsNonZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"provider":"anthropic","model_id":"claude-sonnet-4-6","refId":"anthropic/claude-sonnet-4-6",
		 "model_type":"chat","enabled":true,"is_active":true,"has_functions":true,
		 "metadata":{"context_window":200000,"max_output_tokens":64000}}]`)
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Setenv("ORQ_API_BASE_URL", srv.URL)
	t.Chdir(t.TempDir())
	// ~/.kimi-code as a regular file: the provider write cannot succeed under it.
	if err := os.WriteFile(filepath.Join(home, ".kimi-code"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	viper.Set("config-directory", t.TempDir())
	t.Cleanup(func() { viper.Set("config-directory", "") })
	if bartolocli.Creds == nil {
		bartolocli.Creds = newTestCreds(t)
		t.Cleanup(func() { bartolocli.Creds = nil })
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	resetSetupMemos(t)

	cmd := NewConnectCommand()
	// gateway named explicitly: a bare run now covers every built capability,
	// and ~/.kimi-code being a regular file fails the skills leg first, which
	// is a different (also fatal) error than the provider write under test.
	cmd.SetArgs([]string{"kimi", "gateway", "--api-key", "sk-orq-x"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("a failed provider write exited 0")
	}
	if !errors.Is(err, errAgentFailed) {
		t.Errorf("error = %v, want errAgentFailed", err)
	}
}

// Codex resolves its config directory from $CODEX_HOME, falling back to
// ~/.codex. Setup must write where codex will read: a profile under a
// hardcoded ~/.codex on a machine that sets CODEX_HOME is never loaded, and
// the printed `codex --profile orq` hint sends the user to a profile codex
// cannot find.
func TestCodexPathsHonorCodexHome(t *testing.T) {
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "codex-home"))
	codex, _ := lookupAgent("codex")
	for kind, resolve := range map[string]func(bool) (string, error){
		"provider": codex.providerConfig,
	} {
		got, err := resolve(false)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(got, os.Getenv("CODEX_HOME")+string(os.PathSeparator)) {
			t.Errorf("%s path %q ignores CODEX_HOME", kind, got)
		}
	}
}

// Pins connect's and disconnect's shape. No provider config is project-scoped,
// so neither verb carries --global or --local: a flag that cannot change where
// a file lands is a lie.
func TestConnectCommandShape(t *testing.T) {
	c := NewConnectCommand()
	if c.Name() != "connect" {
		t.Fatalf("command is %q", c.Name())
	}
	for _, flag := range []string{"api-key", "yes", "dry-run", "status"} {
		if c.Flags().Lookup(flag) == nil {
			t.Errorf("connect missing flag --%s", flag)
		}
	}
	d := NewDisconnectCommand()
	if d.Name() != "disconnect" {
		t.Fatalf("command is %q", d.Name())
	}
	for _, flag := range []string{"yes", "dry-run"} {
		if d.Flags().Lookup(flag) == nil {
			t.Errorf("disconnect missing flag --%s", flag)
		}
	}
	// Both verbs carry the scope pair, declared once for every capability that
	// has two scopes: naming it on one verb and not the other would leave a
	// project-scoped wire that connect could write and disconnect could not
	// narrow.
	for _, cmd := range []*cobra.Command{c, d} {
		for _, flag := range []string{"global", "local"} {
			if cmd.Flags().Lookup(flag) == nil {
				t.Errorf("%s missing flag --%s", cmd.Name(), flag)
			}
		}
	}
}

// setup owns the machine, not the agents: it carries no agent flags at all.
// The v4.13 spellings and the interim --coding-agent must fail at parse time
// rather than be silently ignored; agent selection lives on connect as
// positional arguments.
//
// --global/--local are not on that list: they name a scope, not an agent, and
// they are the only way a non-interactive setup answers the wizard's scope
// question.
func TestSetupHasNoAgentFlags(t *testing.T) {
	f := NewSetupCommand().Flags()
	for _, name := range []string{"agent", "no-agent", "coding-agent", "no-coding-agents", "no-gateway"} {
		if f.Lookup(name) != nil {
			t.Errorf("setup still has --%s", name)
		}
	}
	for _, name := range []string{"global", "local"} {
		if f.Lookup(name) == nil {
			t.Errorf("setup missing the scope flag --%s", name)
		}
	}
	cmd := NewSetupCommand()
	cmd.SetArgs([]string{"--coding-agent", "kimi"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil {
		t.Error("--coding-agent was accepted after removal")
	}
}

func TestSetupInteractiveFlagDescribesItsRemainingChoices(t *testing.T) {
	cmd := NewSetupCommand()
	flag := cmd.Flags().Lookup("interactive")
	if flag == nil {
		t.Fatal("setup missing --interactive")
	}
	// -i no longer gates the project step, so what matters is that neither the
	// flag nor the long help still claims it covers every choice. Pinning the
	// exact sentence only breaks on copy edits.
	if strings.Contains(strings.ToLower(flag.Usage), "every choice") {
		t.Errorf("--interactive help still claims it covers every choice: %q", flag.Usage)
	}
	if !strings.Contains(strings.ToLower(flag.Usage), "workspace") {
		t.Errorf("--interactive help does not name what it still revisits: %q", flag.Usage)
	}
	if strings.Contains(cmd.Long, "asked about every choice") {
		t.Errorf("setup long help still claims -i asks about every choice:\n%s", cmd.Long)
	}
	for _, phrase := range []string{"`-i`", "`--no-input`"} {
		if !strings.Contains(cmd.Long, phrase) {
			t.Errorf("setup long help does not contain %q:\n%s", phrase, cmd.Long)
		}
	}
}

// applyGlobalFlags is the only thing between a piped `orq setup` and a blocking
// picker: resolveProjectStep prompts whenever noInput is false, so the "no TTY"
// fold has to happen here. `go test` never holds a terminal on stdin.
func TestApplyGlobalFlagsForcesNoInputWithoutATTY(t *testing.T) {
	opts := &setupOptions{interactive: true}
	if err := applyGlobalFlags(opts); err != nil {
		t.Fatalf("applyGlobalFlags: %v", err)
	}
	if !opts.noInput {
		t.Error("no TTY did not force --no-input; a piped setup would block on the project picker")
	}
	if opts.interactive {
		t.Error("--no-input did not clear -i")
	}
	if opts.unattended {
		t.Error("a missing TTY set unattended; only an explicit --no-input means nobody is watching")
	}
}

// The flag and the TTY fold set the same noInput, and resolveAuth has to tell
// them apart: a pipe gets a device login, an explicit --no-input gets the fast
// failure. Nothing else records which one spoke.
func TestApplyGlobalFlagsMarksExplicitNoInputUnattended(t *testing.T) {
	viper.Set("no-input", true)
	t.Cleanup(func() { viper.Set("no-input", false) })
	opts := &setupOptions{}
	if err := applyGlobalFlags(opts); err != nil {
		t.Fatalf("applyGlobalFlags: %v", err)
	}
	if !opts.unattended {
		t.Error("explicit --no-input did not set unattended")
	}
}

func TestRunSetupReportsDeviceLoginWithoutATTY(t *testing.T) {
	previousNoInput := viper.GetBool("no-input")
	viper.Set("no-input", false)
	t.Cleanup(func() { viper.Set("no-input", previousNoInput) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/cli/device/start"):
			fmt.Fprint(w, `{"device_code":"device","user_code":"ABCD-EFGH","verification_uri":"https://login.example",`+
				`"verification_uri_complete":"https://login.example/device","expires_in":60,"interval":1}`)
		case strings.HasSuffix(r.URL.Path, "/cli/device/token"):
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"access_denied"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("HOME", t.TempDir())
	for _, name := range APIKeyEnvVars {
		t.Setenv(name, "")
	}
	previousCreds := bartolocli.Creds
	bartolocli.Creds = newTestCreds(t)
	t.Cleanup(func() { bartolocli.Creds = previousCreds })
	previousServer, previousSource := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer(previousServer, previousSource) })
	previousOpen := openBrowserFn
	openBrowserFn = func(string) bool { return true }
	t.Cleanup(func() { openBrowserFn = previousOpen })

	cmd := NewSetupCommand()
	cmd.SetContext(context.Background())
	out := captureOutput(t, func() {
		err := runSetup(cmd, &setupOptions{})
		if err == nil || !strings.Contains(err.Error(), "device login was denied") {
			t.Fatalf("runSetup error = %v, want device login denial", err)
		}
	})
	for _, want := range []string{"Step 1/4", "https://login.example/device", "ABCD-EFGH"} {
		if !strings.Contains(out, want) {
			t.Errorf("piped setup did not print %q:\n%s", want, out)
		}
	}
}

func TestRunSetupExplicitNoInputFailsQuietlyBeforeDeviceLogin(t *testing.T) {
	requests := atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	t.Setenv("HOME", t.TempDir())
	for _, name := range APIKeyEnvVars {
		t.Setenv(name, "")
	}
	previousCreds := bartolocli.Creds
	bartolocli.Creds = newTestCreds(t)
	t.Cleanup(func() { bartolocli.Creds = previousCreds })
	previousServer, previousSource := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer(previousServer, previousSource) })
	previousNoInput := viper.GetBool("no-input")
	viper.Set("no-input", true)
	t.Cleanup(func() { viper.Set("no-input", previousNoInput) })

	cmd := NewSetupCommand()
	cmd.SetContext(context.Background())
	out := captureOutput(t, func() {
		err := runSetup(cmd, &setupOptions{})
		if err == nil || !strings.Contains(err.Error(), "--no-input given") {
			t.Fatalf("runSetup error = %v, want explicit --no-input failure", err)
		}
	})
	if requests.Load() != 0 {
		t.Errorf("explicit --no-input made %d network requests, want 0", requests.Load())
	}
	if out != "" {
		t.Errorf("explicit --no-input wrote progress output:\n%s", out)
	}
}

// Device login is a URL, a code and a poll; none of those needs a terminal.
// A coding agent starts setup through a pipe, so a forced noInput must still
// reach the login that creates the credential setup needs.
func TestResolveAuthStartsDeviceLoginWithoutATTY(t *testing.T) {
	const token = "eyJhbGciOiJIUzI1NiJ9.eyJleHAiOjQxMDI0NDQ4MDB9.sig"
	var starts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/cli/device/start"):
			starts.Add(1)
			fmt.Fprint(w, `{"device_code":"device","user_code":"ABCD-EFGH","verification_uri":"https://login.example",`+
				`"verification_uri_complete":"https://login.example/device","expires_in":60,"interval":0}`)
		case strings.HasSuffix(r.URL.Path, "/cli/device/token"):
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"refresh","expires_in":3600}`, token)
		case r.URL.Path == auth.ProfileRPCPath:
			fmt.Fprint(w, `{"profile":{"id":"user","email":"agent@example.com","display_name":"Agent",`+
				`"workspaces":[{"key":"acme","name":"Acme"}],"preferences":{"active_workspace":"acme"}}}`)
		case strings.HasSuffix(r.URL.Path, "/access-token"):
			fmt.Fprintf(w, `{"access_token":%q}`, token)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("HOME", t.TempDir())
	for _, name := range APIKeyEnvVars {
		t.Setenv(name, "")
	}
	previousCreds := bartolocli.Creds
	bartolocli.Creds = newTestCreds(t)
	t.Cleanup(func() { bartolocli.Creds = previousCreds })
	previousServer, previousSource := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer(previousServer, previousSource) })

	var opened []string
	previousOpen := openBrowserFn
	openBrowserFn = func(url string) bool {
		opened = append(opened, url)
		return true
	}
	t.Cleanup(func() { openBrowserFn = previousOpen })

	var out strings.Builder
	state, err := resolveAuth(context.Background(), &reporter{w: &out}, &setupOptions{noInput: true})
	if err != nil {
		t.Fatalf("resolveAuth: %v", err)
	}
	if starts.Load() != 1 {
		t.Fatalf("device login starts = %d, want 1", starts.Load())
	}
	for _, want := range []string{"https://login.example/device", "ABCD-EFGH", "Waiting for browser approval"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("headless login did not print %q:\n%s", want, out.String())
		}
	}
	if state.session == nil || state.bearer != token {
		t.Fatalf("state after login = %+v", state)
	}
	saved, err := auth.ReadSession()
	if err != nil || saved == nil || saved.User == nil || saved.User.Email != "agent@example.com" {
		t.Fatalf("saved session = %+v, err = %v", saved, err)
	}
	// A pipe is usually an agent on the user's own desktop, so the tab is still
	// wanted — but a test must never be the thing that opens it.
	if len(opened) != 1 || opened[0] != "https://login.example/device" {
		t.Errorf("browser launches = %v, want one for the verification URL", opened)
	}
}

// The other half of that split: an explicit --no-input says nobody is watching,
// and a device login is a wait for a human. Fail on the spot with the remedy
// rather than at the device code's expiry, with nothing said in between.
func TestResolveAuthRefusesDeviceLoginWhenUnattended(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unattended run reached %s; it must not start a login nobody will approve", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	t.Setenv("HOME", t.TempDir())
	for _, name := range APIKeyEnvVars {
		t.Setenv(name, "")
	}
	previousCreds := bartolocli.Creds
	bartolocli.Creds = newTestCreds(t)
	t.Cleanup(func() { bartolocli.Creds = previousCreds })
	previousServer, previousSource := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer(previousServer, previousSource) })

	var out strings.Builder
	opts := &setupOptions{noInput: true, unattended: true}
	_, err := resolveAuth(context.Background(), &reporter{w: &out}, opts)
	if err == nil {
		t.Fatal("unattended resolveAuth succeeded; it should refuse before the device flow")
	}
	// The remedy is the whole point: the old message pointed at --api-key, and
	// losing it is what turned a clear failure into a silent wait.
	for _, want := range []string{"--api-key", "ORQ_API_KEY"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s:\n%v", want, err)
		}
	}
}

// The final screen must not tell the user to append a source line to a profile
// that already has one. The "is it exported here" check is always false on the
// run that just wrote the profile — the edit lands in new shells, not this one
// — so gating the append instruction on the environment alone printed
// `echo … >> ~/.zshenv` right under `✓ updated ~/.zshenv`. A user who followed
// both stacked a duplicate line per setup run.
func TestFinalScreenNeverReAppendsAWiredProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("ORQ_API_KEY", "")
	dir := filepath.Join(home, ".orq")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The mint wrote the env file; without it the screen points at 'orq setup' instead.
	if err := os.WriteFile(filepath.Join(dir, "env"), []byte("export ORQ_API_KEY=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	viper.Set("config-directory", dir)
	t.Cleanup(func() { viper.Set("config-directory", "") })

	agents := []agentResult{{Agent: "kimi", Provider: filepath.Join(home, ".kimi-code", "config.toml")}}
	render := func() string {
		var out strings.Builder
		printFinalScreen(&reporter{w: &out}, agents, map[string]string{"docs": "https://docs.orq.ai"}, true, &setupOptions{})
		return out.String()
	}

	// Profile not wired: the append command is the right advice, and it names
	// the ~ form, which every shell expands in a source argument.
	if got := render(); !strings.Contains(got, "echo '. ~/.orq/env'") {
		t.Fatalf("unwired profile should offer the append command, got:\n%s", got)
	}

	// Profile already sources the env file — as it does on every run where the
	// user accepted the step-2 offer.
	profile := filepath.Join(home, ".zshenv")
	if err := os.WriteFile(profile, []byte(". "+filepath.Join(dir, "env")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := render()
	if strings.Contains(got, "echo '") {
		t.Errorf("wired profile still told to append:\n%s", got)
	}
	if !strings.Contains(got, ". ~/.orq/env") {
		t.Errorf("wired profile should still name the line to run in this shell:\n%s", got)
	}
}

// Setup prints the same few paths a dozen times; under a throwaway HOME the
// absolute form wraps the terminal, which is exactly the case every test run
// and every trial install hits.
func TestTildeShortensHomePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, want := tilde(filepath.Join(home, ".orq", "env")), filepath.Join("~", ".orq", "env"); got != want {
		t.Errorf("tilde() = %q, want %q", got, want)
	}
	// Outside $HOME, and $HOME itself, are left exactly as they are: a prefix
	// match on the bare home string would turn /tmp/homework into ~work.
	for _, p := range []string{"/etc/orq/env", home, home + "work/.orq/env"} {
		if got := tilde(p); got != p {
			t.Errorf("tilde(%q) = %q, want it unchanged", p, got)
		}
	}
}

// The flag help promises "use this API key instead of the one a previous
// setup saved" — so the key that lands in the agent configs must be the
// supplied one. It used to be split-brain: resolveAuth persisted the new key
// to credentials.json, then the agent-wiring step put the stale saved key back
// into the bearer, and every agent was wired to the old credential.
func TestCodingAgentsUsesTheSuppliedAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
			return
		}
		fmt.Fprint(w, `[{"provider":"anthropic","model_id":"claude-sonnet-4-6","refId":"anthropic/claude-sonnet-4-6",
		 "model_type":"chat","enabled":true,"is_active":true,"has_functions":true,
		 "metadata":{"context_window":200000,"max_output_tokens":64000}}]`)
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Setenv("ORQ_API_BASE_URL", srv.URL)
	t.Chdir(t.TempDir()) // no project markers: scope inference picks $HOME

	viper.Set("config-directory", t.TempDir())
	t.Cleanup(func() { viper.Set("config-directory", "") })
	if bartolocli.Creds == nil {
		// initAuth, which normally creates this, runs from the generated
		// runtime that unit tests do not start.
		bartolocli.Creds = newTestCreds(t)
		t.Cleanup(func() { bartolocli.Creds = nil })
	}
	urls := auth.ResolveURLs("")
	if err := auth.SaveSession(&auth.Session{
		Version: 1, APIBaseURL: urls.APIBaseURL, V1BaseURL: urls.V1BaseURL, AuthBaseURL: urls.AuthBaseURL, ProfileBaseURL: urls.ProfileBaseURL,
		RefreshToken: "refresh-token", BootstrapToken: auth.StoredAccessToken{Token: "bootstrap-token", ExpiresAt: "2099-01-01T00:00:00Z"},
		WorkspaceTokens: map[string]auth.StoredAccessToken{}, GatewayKey: "sk-orq-OLD-STALE",
	}); err != nil {
		t.Fatal(err)
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}

	resetSetupMemos(t)

	sub := NewConnectCommand()
	sub.SetArgs([]string{"kimi", "--api-key", "sk-orq-NEW-SUPPLIED"})
	if err := sub.Execute(); err != nil {
		t.Fatalf("coding-agents: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if err != nil {
		t.Fatalf("kimi config not written: %v", err)
	}
	tree := mustParseKimiTOML(t, string(data))
	got, _ := tree.Get("providers.orq.api_key").(string)
	if got != "sk-orq-NEW-SUPPLIED" {
		t.Errorf("agent config carries api_key %q, want the supplied key — the saved key overrode --api-key", got)
	}
}

// durableBearer answers "may this credential be written into an agent config".
// Both halves matter: a bearer that exists, and evidence it is a key rather
// than a session token. Reporting the zero value as durable writes api_key = ""
// into every config, and the agent then 401s while doctor calls it wired.
// A prompt that could not be drawn is not consent. Under test there is no TTY,
// so survey fails and the interactive path takes the error branch: at a
// true-default prompt, returning the default would mint keys and edit shell
// profiles for a user who pressed Ctrl-C. --yes and --no-input are unaffected,
// because both decide before a prompt is drawn.
func TestConfirmFailsClosedWhenThePromptCannotBeAsked(t *testing.T) {
	if got := (&setupOptions{}).confirm("mint a key?", true); got {
		t.Error("a prompt that failed to ask was taken as yes")
	}
	if got := (&setupOptions{yes: true}).confirm("mint a key?", true); !got {
		t.Error("--yes must still answer yes without asking")
	}
	if got := (&setupOptions{noInput: true}).confirm("mint a key?", true); !got {
		t.Error("--no-input must take the default, which is decided before any prompt")
	}
}

// Our own PreRun writes the session token into ORQ_API_KEY, so the environment
// cannot answer "did the user export a key". Reading it there told every
// logged-in user their shell was already exporting the key, suppressing the one
// hint that explains why their agents come up with an empty bearer.
func TestAgentKeyExportedReadsTheSnapshotNotTheInjection(t *testing.T) {
	t.Setenv("ORQ_API_KEY", "injected-session-token")
	prev, prevTaken := userEnvAPIKey, userEnvAPIKeyTaken
	t.Cleanup(func() { userEnvAPIKey, userEnvAPIKeyTaken = prev, prevTaken })

	SetUserEnvAPIKey("") // the user exported nothing
	if agentKeyExported() {
		t.Error("the injected session token was read as a user-exported key")
	}
	SetUserEnvAPIKey("sk-orq-real")
	if !agentKeyExported() {
		t.Error("a real exported key was not seen")
	}
}

func TestDurableBearerNeedsBothABearerAndItsProvenance(t *testing.T) {
	session := &auth.Session{}
	for name, tc := range map[string]struct {
		state *authState
		want  bool
	}{
		"zero value":            {&authState{}, false},
		"no session, no bearer": {&authState{apiBase: "x"}, false},
		"durableKey, no bearer": {&authState{durableKey: true}, false},
		"session token only":    {&authState{bearer: "sess", session: session}, false},
		"supplied key":          {&authState{bearer: "k", suppliedKey: "k", session: session}, true},
		"adopted or minted key": {&authState{bearer: "k", durableKey: true, session: session}, true},
		"api-key run":           {&authState{bearer: "k"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tc.state.durableBearer(); got != tc.want {
				t.Errorf("durableBearer() = %v, want %v", got, tc.want)
			}
		})
	}
}

// wiredWorkspace must never guess: resolveConnectAuth can make the exported
// ORQ_API_KEY the bearer while a login session still sits on state (no saved
// key, no --api-key, ORQ_API_KEY set, and a session exists — see
// auth.EnvKeyShadowsWorkspace). That key's workspace is unknowable, and
// falling through to activeWorkspaceKey(state.session) would record the
// login's workspace for a bearer that never used it. "" is the honest record.
func TestWiredWorkspaceIsHonestAboutTheExportedKey(t *testing.T) {
	credsHarness(t)
	prev, prevTaken := userEnvAPIKey, userEnvAPIKeyTaken
	t.Cleanup(func() { userEnvAPIKey, userEnvAPIKeyTaken = prev, prevTaken })

	loginWS := "login-workspace"
	session := &auth.Session{ActiveWorkspaceKey: &loginWS}

	for name, tc := range map[string]struct {
		saved, savedWS string
		envKey         string
		bearer         string
		want           string
	}{
		"bearer is the saved key": {
			saved: "sk-orq-SAVED", savedWS: "acme", bearer: "sk-orq-SAVED", want: "acme",
		},
		"bearer is the exported key shadowing a live session, no saved key": {
			envKey: "sk-orq-ENV", bearer: "sk-orq-ENV", want: "",
		},
		"bearer is the session token, no exported key": {
			bearer: "session-token", want: loginWS,
		},
	} {
		t.Run(name, func(t *testing.T) {
			saveTestGatewayKey(t, tc.saved, tc.savedWS)
			SetUserEnvAPIKey(tc.envKey)
			state := &authState{bearer: tc.bearer, session: session}
			if got := wiredWorkspace(state); got != tc.want {
				t.Errorf("wiredWorkspace = %q, want %q", got, tc.want)
			}
		})
	}
}

// Setup admits a run when ORQ_API_KEY is exported, so the wiring must
// accept the same credential. resolveAuth ranks the session above the env key,
// which left the run admitted and then skipping every provider write — the
// failure the skip message itself tells the user to fix by re-running setup.
func TestCodingAgentsWiresTheExportedKeyWhenLoggedIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "ProfileService"):
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"a@b.c","display_name":"A",
			 "workspaces":[{"key":"acme","name":"Acme"}],"preferences":{"active_workspace":"acme"}}}`)
		case r.Method == http.MethodPost:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
		case strings.Contains(r.URL.Path, "model"):
			fmt.Fprint(w, `[{"provider":"anthropic","model_id":"claude-sonnet-4-6","refId":"anthropic/claude-sonnet-4-6",
			 "model_type":"chat","enabled":true,"is_active":true,"has_functions":true,
			 "metadata":{"context_window":200000,"max_output_tokens":64000}}]`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_BASE_URL", srv.URL)
	t.Chdir(t.TempDir())
	// The shape PreRun leaves behind: the user exported a key, and no profile was saved.
	t.Setenv("ORQ_API_KEY", "sk-orq-EXPORTED")

	viper.Set("config-directory", t.TempDir())
	t.Cleanup(func() { viper.Set("config-directory", "") })
	if bartolocli.Creds == nil {
		bartolocli.Creds = newTestCreds(t)
		t.Cleanup(func() { bartolocli.Creds = nil })
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	key := "acme"
	exp := time.Now().Add(time.Hour).Format(time.RFC3339)
	if err := auth.SaveSession(&auth.Session{
		Version: 1, APIBaseURL: srv.URL, AuthBaseURL: srv.URL, V1BaseURL: srv.URL, ProfileBaseURL: srv.URL,
		RefreshToken: "refresh", BootstrapToken: auth.StoredAccessToken{Token: "bootstrap", ExpiresAt: exp},
		ActiveWorkspaceKey: &key,
		WorkspaceTokens:    map[string]auth.StoredAccessToken{key: {Token: "session-token", ExpiresAt: exp}},
	}); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	sub := NewConnectCommand()
	sub.SetArgs([]string{"kimi"})
	if err := sub.Execute(); err != nil {
		t.Fatalf("coding-agents: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if err != nil {
		t.Fatalf("provider not wired at all: %v", err)
	}
	tree := mustParseKimiTOML(t, string(data))
	got, _ := tree.Get("providers.orq.api_key").(string)
	if got != "sk-orq-EXPORTED" {
		t.Errorf("agent config carries api_key %q, want the exported key", got)
	}
	if strings.Contains(string(data), "session-token") {
		t.Error("the session token reached an agent config")
	}
}

// The subcommand's documented case: a logged-in user with a saved key and no
// --api-key. The saved key is durable, so the provider must be wired with it —
// not skipped as "no durable API key", which is what happened when adopting
// the key set the bearer without its durability.
func TestCodingAgentsWiresTheSavedKeyForALoggedInUser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "ProfileService"):
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"a@b.c","display_name":"A",
			 "workspaces":[{"key":"acme","name":"Acme"}],"preferences":{"active_workspace":"acme"}}}`)
		case r.Method == http.MethodPost:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
		case strings.Contains(r.URL.Path, "model"):
			fmt.Fprint(w, `[{"provider":"anthropic","model_id":"claude-sonnet-4-6","refId":"anthropic/claude-sonnet-4-6",
			 "model_type":"chat","enabled":true,"is_active":true,"has_functions":true,
			 "metadata":{"context_window":200000,"max_output_tokens":64000}}]`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Setenv("ORQ_API_BASE_URL", srv.URL)
	t.Chdir(t.TempDir())

	viper.Set("config-directory", t.TempDir())
	t.Cleanup(func() { viper.Set("config-directory", "") })
	if bartolocli.Creds == nil {
		bartolocli.Creds = newTestCreds(t)
		t.Cleanup(func() { bartolocli.Creds = nil })
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	key := "acme"
	exp := time.Now().Add(time.Hour).Format(time.RFC3339)
	if err := auth.SaveSession(&auth.Session{
		Version:            1,
		APIBaseURL:         srv.URL,
		AuthBaseURL:        srv.URL,
		V1BaseURL:          srv.URL,
		ProfileBaseURL:     srv.URL,
		RefreshToken:       "refresh",
		BootstrapToken:     auth.StoredAccessToken{Token: "bootstrap", ExpiresAt: exp},
		ActiveWorkspaceKey: &key,
		WorkspaceTokens: map[string]auth.StoredAccessToken{
			key: {Token: "session-token", ExpiresAt: exp},
		},
		GatewayKey:       "sk-orq-SAVED-DURABLE",
		GatewayWorkspace: "acme",
	}); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	sub := NewConnectCommand()
	sub.SetArgs([]string{"kimi"})
	if err := sub.Execute(); err != nil {
		t.Fatalf("coding-agents: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if err != nil {
		t.Fatalf("provider not wired at all: %v", err)
	}
	tree := mustParseKimiTOML(t, string(data))
	got, _ := tree.Get("providers.orq.api_key").(string)
	if got != "sk-orq-SAVED-DURABLE" {
		t.Errorf("agent config carries api_key %q, want the saved key", got)
	}
}

func resetSetupMemos(t *testing.T) {
	t.Helper()
	reset := func() {
		codingModelsFetched, cachedCodingModels = false, nil
	}
	reset()
	t.Cleanup(reset)
}

// gatewayFixture serves a catalogue, a credit balance, and counts every router
// call. The POST counter is the point: setup must never make one.
func gatewayFixture(t *testing.T, balance string, catalogue string) (*httptest.Server, *int64) {
	t.Helper()
	var routerCalls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			atomic.AddInt64(&routerCalls, 1)
			fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
		case strings.HasSuffix(r.URL.Path, "/v2/credits"):
			if balance == "" {
				http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
				return
			}
			fmt.Fprintf(w, `{"balance":%s,"currency":"usd"}`, balance)
		default:
			fmt.Fprint(w, catalogue)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &routerCalls
}

const oneChatModel = `[{"provider":"openai","model_id":"gpt-5.4","model_type":"chat","enabled":true,"has_functions":true}]`

// wiringHarness isolates the filesystem writes instrumentAgents performs.
// Every agent resolves its provider config under $HOME, so without this the
// config lands in the package source tree, which is how a test-server URL got
// committed once.
func wiringHarness(t *testing.T) {
	t.Helper()
	resetSetupMemos(t)
	t.Setenv("HOME", t.TempDir())
	chdir(t, t.TempDir())
	// Names a dashboard for the test server: workspaceLink builds no URL without
	// one, so the "Enable models" remedy would never render.
	t.Setenv("ORQ_WEB_BASE_URL", "https://my.orq.ai")
}

// Setup writes configuration. It does not send a model call to prove that
// configuration works, because a router request bills the user's credits and
// opens a span in their workspace, the first trace a brand-new account would
// ever see, for a request they did not make. The proof was also thinner than it
// looked: the probe sent no tools, so it passed on exactly the models that then
// failed an agent's real traffic.
func TestSetupMakesNoRouterCall(t *testing.T) {
	srv, routerCalls := gatewayFixture(t, "25", oneChatModel)
	wiringHarness(t)

	rep := &reporter{w: &strings.Builder{}}
	state := sessionWithToken(srv.URL)
	state.bearer = "t"
	instrumentAgents(rep, auth.NewClient(srv.URL), state, &setupOptions{noInput: true, agents: []string{"kimi"}})

	if n := atomic.LoadInt64(routerCalls); n != 0 {
		t.Fatalf("setup made %d router calls, want 0", n)
	}
	// A default is still chosen, from the catalogue ranking rather than a probe.
	cfg := filepath.Join(os.Getenv("HOME"), ".kimi-code", "config.toml")
	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("provider config not written: %v", err)
	}
	if !strings.Contains(string(data), "openai/gpt-5.4") {
		t.Errorf("no default model written without a probe:\n%s", data)
	}
}

// pi resolves its provider config from $PI_CODING_AGENT_DIR, unlike every other
// agent in the registry, so it gets its own pass through the shared loop.
func TestInstrumentAgentsWiresPi(t *testing.T) {
	srv, _ := gatewayFixture(t, "25", oneChatModel)
	wiringHarness(t)

	var out strings.Builder
	rep := &reporter{w: &out}
	state := sessionWithToken(srv.URL)
	state.bearer = "t"
	results, err := instrumentAgents(rep, auth.NewClient(srv.URL), state, &setupOptions{noInput: true, agents: []string{"pi"}})
	if err != nil {
		t.Fatalf("instrumentAgents: %v", err)
	}

	cfg := filepath.Join(os.Getenv("HOME"), ".pi", "agent", "models.json")
	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("provider config not written: %v", err)
	}
	if !strings.Contains(string(data), `"openai/gpt-5.4"`) {
		t.Errorf("catalogue model missing from models.json:\n%s", data)
	}
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("pi result carries an error: %+v", results)
	}
	if results[0].Provider == "" {
		t.Errorf("provider not reported as wired: %+v", results[0])
	}
}

// The models half of gateway readiness. The credit balance used to be reported
// here too and is gone: a zero balance blocks nothing on its own, and the four
// conditions that decide it — BYOK, private models, the recently-created flag,
// the subscription — are all unreadable from the CLI.
func TestGatewayReadinessStatesEachSayTheirPiece(t *testing.T) {
	cases := map[string]struct {
		balance, catalogue string
		selfHosted         bool
		wantFacts          []string
		wantAbsent         []string
		wantLinkBlocks     int
	}{
		"models available": {
			balance: "25", catalogue: oneChatModel,
			wantAbsent: []string{"Enable models", "credit", "refused", "available to coding agents"},
		},
		"no models": {
			balance: "25", catalogue: `[]`,
			wantFacts:      []string{"no models enabled for this workspace", "/acme/router/models"},
			wantAbsent:     []string{"credit", "refused", "0 models available"},
			wantLinkBlocks: 1,
		},
		// A zero balance is not a fact the CLI reports any more, in either state.
		"zero balance is silent, models present": {
			balance: "0", catalogue: oneChatModel,
			wantAbsent: []string{"credit", "refused", "/acme/admin/credits", "available to coding agents"},
		},
		"zero balance is silent, no models": {
			balance: "0", catalogue: `[]`,
			wantFacts:      []string{"no models enabled for this workspace", "/acme/router/models", "How it works"},
			wantAbsent:     []string{"credit", "refused", "/acme/admin/credits"},
			wantLinkBlocks: 1,
		},
		"self-hosted, no models": {
			balance: "25", catalogue: `[]`, selfHosted: true,
			wantFacts:  []string{"no models enabled for this workspace", "How it works"},
			wantAbsent: []string{"my.orq.ai", "credit"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v2/credits") {
					fmt.Fprintf(w, `{"balance":%s,"currency":"usd"}`, tc.balance)
					return
				}
				fmt.Fprint(w, tc.catalogue)
			}))
			defer srv.Close()
			wiringHarness(t)
			if tc.selfHosted {
				t.Setenv("ORQ_WEB_BASE_URL", "")
			}

			var out strings.Builder
			rep := &reporter{w: &out}
			state := sessionWithToken(srv.URL)
			state.bearer = "t"
			instrumentAgents(rep, auth.NewClient(srv.URL), state, &setupOptions{noInput: true, agents: []string{"kimi"}})

			got := out.String()
			for _, want := range tc.wantFacts {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q:\n%s", want, got)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(got, absent) {
					t.Errorf("unexpected %q:\n%s", absent, got)
				}
			}
			// Each fact carries its own remedy, but the docs pointer is the line
			// that used to repeat once per fact.
			if n := strings.Count(got, "Enable models"); n != tc.wantLinkBlocks {
				t.Errorf("the models remedy appeared %d times, want %d:\n%s", n, tc.wantLinkBlocks, got)
			}
			if n := strings.Count(got, "How it works"); n > 1 {
				t.Errorf("docs pointer repeated %d times, want at most 1:\n%s", n, got)
			}
		})
	}
}

// The final screen's job is to say what is wired for which agent: the agent
// name as a flush-left heading, one indented row per capability, each row
// carrying its own ✓ or ✗. It has no per-framework start commands — those told
// the user how to run each agent, which is not the question this screen
// answers. With nothing to report the screen says so and points at
// `orq connect`.
func TestFinalScreenHasTwoStates(t *testing.T) {
	cases := map[string]struct {
		agents     []agentResult
		want       []string
		wantAbsent []string
		// wantOnce pins the point of the heading shape: a name that appears
		// twice means the per-capability rows regrew their own agent column.
		wantOnce []string
	}{
		"one agent": {
			agents:     []agentResult{{Agent: "kimi", Provider: "~/.kimi-code/config.toml"}},
			want:       []string{"kimi\n✓ gateway   ~/.kimi-code/config.toml\n"},
			wantAbsent: []string{"Nothing is wired", "orq launch", "Start "},
		},
		// One row per agent, so a screen that reports only the first fails here.
		"two agents": {
			agents: []agentResult{
				{Agent: "claude", Provider: ".claude-provider"},
				{Agent: "kimi", Provider: "~/.kimi-code/config.toml"},
			},
			want: []string{
				"claude\n✓ gateway   .claude-provider\n",
				"kimi\n✓ gateway   ~/.kimi-code/config.toml\n",
			},
		},
		// Both capabilities on one agent get a row each: a skills-only run used
		// to fall through to the nothing-wired branch, which was the bug.
		"gateway and skills": {
			agents: []agentResult{{
				Agent:    "claude",
				Provider: "~/.claude/settings.json",
				Skills:   "/home/u/.claude/skills",
			}},
			// The name is the heading, written once for both rows.
			want: []string{
				"claude\n✓ gateway   ~/.claude/settings.json\n✓ skills    ",
			},
			wantOnce:   []string{"claude\n"},
			wantAbsent: []string{"Nothing is wired"},
		},
		"skills only": {
			agents:     []agentResult{{Agent: "codex", Skills: "/home/u/.agents/skills"}},
			want:       []string{"codex\n✓ skills    "},
			wantAbsent: []string{"Nothing is wired", "gateway"},
		},
		"nothing wired": {
			agents:     nil,
			want:       []string{"Nothing is wired on this machine yet.", "orq connect"},
			wantAbsent: []string{"gateway", "Start "},
		},
		// A failed wire gets a red cross and the reason, not silence: an agent
		// the user asked for and did not get is the one row they most need.
		"errored agent shows the failure": {
			agents:     []agentResult{{Agent: "kimi", Provider: "~/.kimi-code/config.toml", Error: "boom"}},
			want:       []string{"kimi\n✗ gateway   boom\n"},
			wantAbsent: []string{"Nothing is wired", "~/.kimi-code/config.toml"},
		},
		// Skipped is a wire that was never attempted; it is still a capability
		// the user asked for and did not get.
		"skipped wire shows the reason": {
			agents:     []agentResult{{Agent: "kimi", Skipped: "no models to offer"}},
			want:       []string{"kimi\n✗ gateway   no models to offer\n"},
			wantAbsent: []string{"Nothing is wired"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("CODEX_HOME", filepath.Join(home, "no-codex"))
			// Deterministic detection: kimi is the installed agent.
			if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
				t.Fatal(err)
			}
			// Silence the env-hint block so these cases assert only the branch
			// text; the ordering of hint vs suggestion has its own case below.
			t.Setenv("ORQ_API_KEY", "sk-orq-set")

			var out strings.Builder
			printFinalScreen(&reporter{w: &out}, tc.agents, map[string]string{}, true, &setupOptions{})
			got := out.String()
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q:\n%s", want, got)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(got, absent) {
					t.Errorf("unexpected %q:\n%s", absent, got)
				}
			}
			for _, once := range tc.wantOnce {
				if n := strings.Count(got, once); n != 1 {
					t.Errorf("%q appeared %d times, want 1:\n%s", once, n, got)
				}
			}
		})
	}
}

// The verdict line is the one row that says whether to trust the run, and the
// footer rows are the only way out of a bad one. Both were unasserted: swapping
// the verdict branches left the whole suite green, and links was an empty map in
// every other test, so the Workspace and Stuck? rows were never rendered at all.
//
// Every label row is anchored, so a label that outgrows labelWidth fails here
// rather than silently starting its value one column left of the others.
func TestFinalScreenFailedVerdictAndFooter(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-set")

	var out strings.Builder
	printFinalScreen(&reporter{w: &out},
		[]agentResult{{Agent: "kimi", Provider: "~/.kimi-code/config.toml"}},
		map[string]string{"workspace": "https://my.orq.ai/ws"},
		false, &setupOptions{})
	got := out.String()

	for _, want := range []string{
		"Setup finished with failed checks",
		"\nkimi\n✓ gateway   ~/.kimi-code/config.toml\n",
		"\nWorkspace   https://my.orq.ai/ws\n",
		"\nStuck?      orq doctor  ·  " + docsURL + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Setup complete") {
		t.Errorf("claimed success on a failed run:\n%s", got)
	}
}

// Everything above asserts the stripped rendering, because no test runs on a
// TTY. These goldens force the colour path through the humanOutput seam with a
// pinned palette, so recolouring the check, dropping the bold, or padding the
// painted label — mutations the stripped tests cannot see — fail on bytes.
func TestFinalScreenGoldens(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "sk-orq-set")
	t.Setenv("NO_COLOR", "")
	if err := os.MkdirAll(filepath.Join(home, ".kimi-code"), 0o755); err != nil {
		t.Fatal(err)
	}

	prevHuman := humanOutput
	prevBrand, prevOK, prevWarn := ansiBrand, ansiOK, ansiWarn
	t.Cleanup(func() {
		humanOutput = prevHuman
		ansiBrand, ansiOK, ansiWarn = prevBrand, prevOK, prevWarn
	})
	ansiBrand, ansiOK, ansiWarn = "\033[95m", "\033[92m", "\033[93m"

	wired := []agentResult{{Agent: "kimi", Provider: "~/.kimi-code/config.toml"}}
	links := map[string]string{"workspace": "https://my.orq.ai/ws"}

	for name, tc := range map[string]struct {
		colour   bool
		agents   []agentResult
		verified bool
		want     string
	}{
		"wired, colour off": {false, wired, true, "" +
			"\n✓ Setup complete\n\n" +
			"kimi\n✓ gateway   ~/.kimi-code/config.toml\n\n" +
			"Workspace   https://my.orq.ai/ws\n" +
			"Stuck?      orq doctor  ·  https://docs.orq.ai\n\n"},
		"wired, colour on": {true, wired, true, "" +
			"\n\033[92m✓\033[0m \033[1mSetup complete\033[0m\n\n" +
			"\033[1m\033[95mkimi\033[0m\033[0m\n" +
			"\033[92m✓\033[0m gateway   \033[2m~/.kimi-code/config.toml\033[0m\n\n" +
			"\033[2mWorkspace  \033[0m https://my.orq.ai/ws\n" +
			"\033[2mStuck?     \033[0m orq doctor  \033[2m·\033[0m  https://docs.orq.ai\n\n"},
		"nothing wired, failed, colour on": {true, nil, false, "" +
			"\n\033[93m!\033[0m \033[1mSetup finished with failed checks — see above\033[0m\n\n" +
			"Nothing is wired on this machine yet.\n" +
			"\033[2mWire       \033[0m orq connect\n\n" +
			"\033[2mWorkspace  \033[0m https://my.orq.ai/ws\n" +
			"\033[2mStuck?     \033[0m orq doctor  \033[2m·\033[0m  https://docs.orq.ai\n\n"},
	} {
		t.Run(name, func(t *testing.T) {
			humanOutput = func() bool { return tc.colour }
			var out strings.Builder
			printFinalScreen(&reporter{w: &out}, tc.agents, links, tc.verified, &setupOptions{})
			if got := out.String(); got != tc.want {
				t.Errorf("golden mismatch:\ngot:  %q\nwant: %q", got, tc.want)
			}
		})
	}
}

// A gateway wire is only live once ORQ_API_KEY is exported, so the screen that
// reports one must also say when this shell lacks it — and say it below the
// wire it qualifies, not above a list the user has not read yet.
func TestFinalScreenEnvWarningFollowsTheWiredList(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")

	var out strings.Builder
	printFinalScreen(&reporter{w: &out},
		[]agentResult{{Agent: "kimi", Provider: "~/.kimi-code/config.toml"}},
		map[string]string{}, true, &setupOptions{})
	got := out.String()

	warn := strings.Index(got, "agents inherit it from this shell")
	wire := strings.Index(got, "~/.kimi-code/config.toml")
	if warn == -1 || wire == -1 {
		t.Fatalf("expected both the wired row and the env warning:\n%s", got)
	}
	if warn < wire {
		t.Errorf("env warning printed above the wire it qualifies:\n%s", got)
	}
}

func sessionWithToken(apiBase string) *authState {
	key := "acme"
	return &authState{
		apiBase: apiBase,
		// By step 3 a real run has an API key as the bearer. Both fields, never
		// one: durableKey without a bearer is the illegal state useDurableKey exists to prevent.
		bearer:     "sk-orq-fixture",
		durableKey: true,
		session: &auth.Session{
			ActiveWorkspaceKey: &key,
			WorkspaceTokens: map[string]auth.StoredAccessToken{
				key: {Token: "session-token", ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339)},
			},
		},
	}
}

// emptyCatalogueServer answers /v2/models with an enabled-but-empty catalogue.
// Tests that mean "this workspace has no models" must use this rather than an
// unreachable client: a failed fetch is a different outcome and now reports as one.
func emptyCatalogueServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[]`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCodingAgentsDoesNotPersistASuppliedKey(t *testing.T) {
	srv := emptyCatalogueServer(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORQ_API_KEY", "")
	t.Setenv("ORQ_API_BASE_URL", srv.URL)
	t.Chdir(t.TempDir())

	viper.Set("config-directory", t.TempDir())
	t.Cleanup(func() { viper.Set("config-directory", "") })
	if bartolocli.Creds == nil {
		bartolocli.Creds = newTestCreds(t)
		t.Cleanup(func() { bartolocli.Creds = nil })
	}
	if bartolocli.Formatter == nil {
		bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, false)
		t.Cleanup(func() { bartolocli.Formatter = nil })
	}
	urls := auth.ResolveURLs("")
	if err := auth.SaveSession(&auth.Session{
		Version: 1, APIBaseURL: urls.APIBaseURL, V1BaseURL: urls.V1BaseURL, AuthBaseURL: urls.AuthBaseURL, ProfileBaseURL: urls.ProfileBaseURL,
		RefreshToken: "refresh-token", BootstrapToken: auth.StoredAccessToken{Token: "bootstrap-token", ExpiresAt: "2099-01-01T00:00:00Z"},
		WorkspaceTokens: map[string]auth.StoredAccessToken{}, GatewayKey: "sk-orq-SAVED", GatewayWorkspace: "acme",
	}); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)

	sub := NewConnectCommand()
	sub.SetArgs([]string{"kimi", "--api-key", "sk-orq-BORROWED"})
	_ = sub.Execute() // the wire outcome is another test's subject

	key, ws := savedAPIKey()
	if key != "sk-orq-SAVED" {
		t.Errorf("saved key is now %q — the borrowed key replaced it", key)
	}
	if ws != "acme" {
		t.Errorf("saved workspace is now %q — blanking it disables the mismatch guard", ws)
	}
}

// An unreachable gateway is not an empty workspace. Reporting the first as the
// second told users to go enable models in a workspace that already had them,
// recorded no error, and exited 0 having wired nothing — and because the
// catalogue is memoized per run, one transient failure did it for every agent.
func TestACatalogueFetchFailureIsAnAgentError(t *testing.T) {
	// Closed immediately: the port is dead, so ListModels fails at the transport.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	dead := srv.URL
	srv.Close()

	t.Setenv("HOME", t.TempDir())
	chdir(t, t.TempDir())
	resetSetupMemos(t)

	var out strings.Builder
	rep := &reporter{w: &out}
	opts := &setupOptions{noInput: true, agents: []string{"kimi"}}
	results, err := instrumentAgents(rep, auth.NewClient(dead), &authState{apiBase: dead, bearer: "sk-orq-fixture"}, opts)
	if err != nil {
		t.Fatalf("instrumentAgents: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	if results[0].Error == "" {
		t.Errorf("a failed catalogue fetch left Error empty — the run would exit 0:\n%s", out.String())
	}
	if strings.Contains(out.String(), "no models to offer") {
		t.Errorf("a fetch failure was reported as an empty workspace:\n%s", out.String())
	}
}

// claude has no provider config at all: it routes through the environment.
// Naming it must say so rather than print nothing and exit 0.
func TestDefaultGatewayOnClaudeSaysItIsOptIn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	chdir(t, t.TempDir())
	resetSetupMemos(t)

	srv := emptyCatalogueServer(t)
	var out strings.Builder
	rep := &reporter{w: &out}
	// gatewayExplicit unset: the gateway came with the defaults, not by name.
	opts := &setupOptions{noInput: true, agents: []string{"claude"}}
	results, err := instrumentAgents(rep, auth.NewClient(srv.URL), &authState{apiBase: srv.URL, bearer: "sk-orq-fixture"}, opts)
	if err != nil {
		t.Fatalf("instrumentAgents: %v", err)
	}
	if !strings.Contains(out.String(), "not wired by default") || !strings.Contains(out.String(), "--gateway") {
		t.Errorf("a default run on claude must say how to ask for the gateway:\n%q", out.String())
	}
	if len(results) != 1 || results[0].Provider != "" {
		t.Errorf("claude was routed without asking: %+v", results)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Errorf("a default run wrote Claude's settings: %v", err)
	}
}

// Skipping an empty catalogue protects a provider block an earlier run wrote,
// but "left unchanged" reads as "nothing is configured" — the state a user
// cannot tell apart by reading the file they were just told was untouched.
func TestEmptyCatalogueSaysWhetherAnEarlierWireSurvives(t *testing.T) {
	resetSetupMemos(t)
	kimi, _ := lookupAgent("kimi")

	for _, tc := range []struct {
		name   string
		wire   bool
		want   string
		unwant string
	}{
		{name: "nothing there", wire: false, want: "nothing written", unwant: "kept the"},
		{name: "earlier wire survives", wire: true, want: "kept the", unwant: "nothing written"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			chdir(t, t.TempDir())

			if tc.wire {
				path, err := kimi.providerConfig(true)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if _, err := writeKimiProviderTOML(path, "https://api.orq.ai/v3/router", "sk-k",
					[]auth.RouterModel{model("openai", "gpt-4o", 128000, true, true, "chat")}, ""); err != nil {
					t.Fatal(err)
				}
			}

			var out strings.Builder
			rep := &reporter{w: &out}
			opts := &setupOptions{noInput: true, agents: []string{"kimi"}}
			srv := emptyCatalogueServer(t)
			if _, err := instrumentAgents(rep, auth.NewClient(srv.URL), &authState{apiBase: srv.URL, bearer: "sk-orq-fixture"}, opts); err != nil {
				t.Fatalf("instrumentAgents: %v", err)
			}
			got := out.String()
			if !strings.Contains(got, tc.want) {
				t.Errorf("missing %q:\n%s", tc.want, got)
			}
			if strings.Contains(got, tc.unwant) {
				t.Errorf("unexpected %q:\n%s", tc.unwant, got)
			}
		})
	}
}

// Declining "Create a workspace API key now?" leaves authState.bearer as the
// session's expiring access token. That token must never be wired into agent
// configs: kimi embeds the literal value, and it 401s within the hour.
func TestSessionTokenIsNeverWiredIntoAgents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"provider":"anthropic","model_id":"claude-sonnet-4-6","refId":"anthropic/claude-sonnet-4-6",
		 "model_type":"chat","enabled":true,"is_active":true,"has_functions":true,
		 "metadata":{"context_window":200000,"max_output_tokens":64000}}]`)
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	chdir(t, t.TempDir())

	codingModelsFetched, cachedCodingModels = false, nil
	t.Cleanup(func() { codingModelsFetched, cachedCodingModels = false, nil })

	const sessionJWT = "eyJhbGciOiJIUzI1NiJ9.SESSION-ACCESS-TOKEN.sig"
	var out strings.Builder
	rep := &reporter{w: &out}
	opts := &setupOptions{noInput: true, agents: []string{"kimi"}}
	// The post-decline state: bearer is the session token, nothing durable.
	state := &authState{apiBase: srv.URL, bearer: sessionJWT, session: &auth.Session{}}

	results, err := instrumentAgents(rep, auth.NewClient(srv.URL), state, opts)
	if err != nil {
		t.Fatalf("instrumentAgents: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml")); err == nil &&
		strings.Contains(string(body), sessionJWT) {
		t.Fatalf("session token written literally into kimi's config:\n%s", body)
	}
	if len(results) != 1 || results[0].Provider != "" {
		t.Errorf("provider should be skipped without a durable key: %+v", results)
	}
	if !strings.Contains(out.String(), "no durable API key") {
		t.Errorf("skip reason missing from output:\n%s", out.String())
	}
}

// The minted key is written into another program's config file, so it must
// carry gateway verbs and nothing else. It is also stored under its own field:
// as api_key it would satisfy apiKeyConfigured, and every generated command
// would then authenticate with a gateway-scoped credential instead of the
// session that can actually reach the platform.
func TestMintedKeyIsGatewayScopedAndStoredSeparately(t *testing.T) {
	credsHarness(t)
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/api-keys/capabilities" {
			fmt.Fprint(w, `{"domains":[
			 {"id":"chat_completions","group":"DOMAIN_GROUP_GATEWAY","writable":true},
			 {"id":"model","group":"DOMAIN_GROUP_GATEWAY","readable":true},
			 {"id":"mcp_gateway","group":"DOMAIN_GROUP_GATEWAY","writable":true},
			 {"id":"member","group":"DOMAIN_GROUP_WORKSPACE_ADMIN","writable":true},
			 {"id":"prompt","group":"DOMAIN_GROUP_PLATFORM","writable":true}]}`)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fmt.Fprint(w, `{"token":"sk-orq-KEYID1-secret","api_key":{"id":"KEYID1"}}`)
	}))
	defer srv.Close()

	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "session-token",
		session: onDiskLogin(t, &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}})}
	token, created, err := ensureDurableKey(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true})
	if err != nil || !created || token == "" {
		t.Fatalf("mint: token=%q created=%v err=%v", token, created, err)
	}

	if body["permission_mode"] != "restricted" {
		t.Errorf("permission_mode = %v, want restricted", body["permission_mode"])
	}
	access, _ := body["access"].(map[string]any)
	for _, denied := range []string{"member", "prompt", "mcp_gateway"} {
		if _, granted := access[denied]; granted {
			t.Errorf("%s granted to a coding-agent key: %v", denied, access)
		}
	}
	if access["chat_completions"] != "write" || access["model"] != "read" {
		t.Errorf("gateway domains missing or mis-levelled: %v", access)
	}

	session, err := auth.ReadSession()
	if err != nil || session == nil {
		t.Fatalf("session missing after setup: %v", err)
	}
	if session.GatewayKey != token || session.GatewayKeyID != "KEYID1" {
		t.Errorf("session = %+v, want the key and its id under GatewayKey*", session)
	}
	if storedAPIKeyProfile() {
		t.Error("the minted key was stored as api_key and will shadow the session")
	}
	if got, _ := savedAPIKey(); got != token {
		t.Errorf("savedAPIKey = %q, want the gateway key", got)
	}
}

// There is no unrestricted path any more. The permission map is local, so a
// mint cannot fall back to full permissions the way it did while the map came
// from an endpoint that 404s in production.
func TestMintIsAlwaysRestricted(t *testing.T) {
	credsHarness(t)
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "capabilities") {
			t.Errorf("mint called the capability endpoint: %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fmt.Fprint(w, `{"token":"sk-orq-01HZXW2K7Y8Q9M0N1P2R3S4T5V-secret"}`)
	}))
	defer srv.Close()

	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "t",
		session: onDiskLogin(t, &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}})}
	token, created, err := ensureDurableKey(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true})
	if err != nil || !created {
		t.Fatalf("mint: created=%v err=%v", created, err)
	}
	if body["permission_mode"] != "restricted" {
		t.Errorf("permission_mode = %v, want restricted with no fallback", body["permission_mode"])
	}
	// No id in the response: it still comes back, parsed out of the token.
	if id := savedGatewayKeyID(); id != "01HZXW2K7Y8Q9M0N1P2R3S4T5V" {
		t.Errorf("gateway_key_id = %q, want the id parsed from %q", id, token)
	}
	// The live endpoint rejects the whole body over an undeclared field.
	if _, sent := body["source"]; sent {
		t.Errorf("source = %v, want it absent: the create endpoint answers 400 unknown field", body["source"])
	}
}

// Upgrading must not re-mint. A profile written before the split holds api_key
// and no gateway_key; that key is live and wired into agent configs.
func TestLegacyAPIKeyProfileIsReusedNotReminted(t *testing.T) {
	credsHarness(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// One identity call is expected: it is what proves the legacy key is for
		// this workspace. A mint is not.
		if r.URL.Path == "/v2/workspace-settings" {
			fmt.Fprint(w, `{"settings":{"key":"acme"}}`)
			return
		}
		t.Errorf("unexpected call %s %s — a legacy key was re-minted", r.Method, r.URL.Path)
	}))
	defer srv.Close()

	viper.Set("profile", "legacy")
	t.Cleanup(func() { viper.Set("profile", "") })
	if err := saveAPIKeyProfile("sk-orq-legacy"); err != nil {
		t.Fatal(err)
	}
	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "t",
		session: &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}}}
	token, created, err := ensureDurableKey(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true})
	if err != nil {
		t.Fatal(err)
	}
	if created || token != "sk-orq-legacy" {
		t.Errorf("token=%q created=%v, want the saved legacy key reused", token, created)
	}
}

// Renewal exists so an agent never meets the 401 itself: the replacement is
// minted and wired while the old key is still valid. A key with no recorded
// expiry is one minted before expiry existed, or one the user brought — no
// expiry recorded means none known, and re-minting on that guess orphans a
// working credential.
func TestGatewayKeyRenewsBeforeExpiryOnly(t *testing.T) {
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		expiresAt string
		want      bool
	}{
		"31 days left":     {now.Add(31 * 24 * time.Hour).Format(time.RFC3339), false},
		"29 days left":     {now.Add(29 * 24 * time.Hour).Format(time.RFC3339), true},
		"already expired":  {now.Add(-time.Hour).Format(time.RFC3339), true},
		"no expiry stored": {"", false},
		"unparseable":      {"whenever", false},
	} {
		t.Run(name, func(t *testing.T) {
			credsHarness(t)
			if err := saveGatewayKeyProfile(diskLogin(t), "sk-orq-old", "KEYID", now.Add(90*24*time.Hour), "acme", ""); err != nil {
				t.Fatal(err)
			}
			session, err := auth.ReadSession()
			if err != nil || session == nil {
				t.Fatalf("session missing: %v", err)
			}
			session.GatewayKeyExpiresAt = tc.expiresAt
			if err := auth.SaveSession(session); err != nil {
				t.Fatal(err)
			}
			if got := gatewayKeyDueForRenewal(now); got != tc.want {
				t.Errorf("dueForRenewal = %v, want %v", got, tc.want)
			}
		})
	}
}

// The superseded key is deliberately not revoked: it stays valid until its own
// expiry, and that overlap is what keeps an agent config working until this run
// rewrites it.
func TestRenewalMintsWithoutRevokingTheOldKey(t *testing.T) {
	credsHarness(t)
	var mints int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			t.Errorf("renewal revoked the superseded key: %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Path == "/v2/api-keys/capabilities" {
			fmt.Fprint(w, `{"domains":[{"id":"chat_completions","group":3,"writable":true}]}`)
			return
		}
		atomic.AddInt64(&mints, 1)
		fmt.Fprint(w, `{"token":"sk-orq-NEWID-secret","api_key":{"id":"NEWID"}}`)
	}))
	defer srv.Close()

	if err := saveGatewayKeyProfile(diskLogin(t), "sk-orq-OLD", "OLDID", time.Now().Add(10*24*time.Hour), "acme", ""); err != nil {
		t.Fatal(err)
	}
	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "t",
		session: onDiskLogin(t, &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}})}
	token, created, err := ensureDurableKey(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true})
	if err != nil {
		t.Fatal(err)
	}
	if !created || token != "sk-orq-NEWID-secret" {
		t.Fatalf("token=%q created=%v, want a freshly minted key", token, created)
	}
	if n := atomic.LoadInt64(&mints); n != 1 {
		t.Errorf("minted %d keys, want 1", n)
	}
	session, err := auth.ReadSession()
	if err != nil || session == nil {
		t.Fatalf("session missing after setup: %v", err)
	}
	if session.GatewayKey != token || session.GatewayKeyID != "NEWID" {
		t.Errorf("session still holds the superseded key: %+v", session)
	}
	at, ok := gatewayKeyExpiry()
	if !ok || at.Before(time.Now().Add(80*24*time.Hour)) {
		t.Errorf("expiry = %v (recorded %v), want roughly 90 days out", at, ok)
	}
}

// The mint sends an expiry and records it locally, so the renewal check needs
// no network and works offline.
func TestMintRecordsExpiryLocallyAndRemotely(t *testing.T) {
	credsHarness(t)
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/api-keys/capabilities" {
			fmt.Fprint(w, `{"domains":[{"id":"chat_completions","group":3,"writable":true}]}`)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fmt.Fprint(w, `{"token":"sk-orq-KEYID-secret","api_key":{"id":"KEYID"}}`)
	}))
	defer srv.Close()

	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "t",
		session: onDiskLogin(t, &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}})}
	if _, _, err := ensureDurableKey(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true}); err != nil {
		t.Fatal(err)
	}

	sent, _ := body["expiration"].(string)
	at, err := time.Parse(time.RFC3339, sent)
	if err != nil {
		t.Fatalf("expiration %q is not RFC3339: %v", sent, err)
	}
	if days := time.Until(at).Hours() / 24; days < 89 || days > 91 {
		t.Errorf("expiry is %.1f days out, want 90", days)
	}
	stored, ok := gatewayKeyExpiry()
	if !ok || stored.Sub(at).Abs() > time.Minute {
		t.Errorf("stored expiry %v does not match the one sent %v", stored, at)
	}
}

// Wired agents all hold the same key, so the day it lapses they fail together.
// The countdown is what stops that being a surprise.
func TestGatewayKeyExpiryCheckBands(t *testing.T) {
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		expiresAt time.Time
		want      string
	}{
		"healthy": {now.Add(60 * 24 * time.Hour), "pass"},
		"soon":    {now.Add(29 * 24 * time.Hour), "warn"},
		"expired": {now.Add(-24 * time.Hour), "fail"},
	} {
		t.Run(name, func(t *testing.T) {
			credsHarness(t)
			if err := saveGatewayKeyProfile(diskLogin(t), "sk-orq-k", "KEYID", tc.expiresAt, "acme", ""); err != nil {
				t.Fatal(err)
			}
			check, ok := gatewayKeyExpiryCheck(now)
			if !ok {
				t.Fatal("no expiry row for a key that records one")
			}
			if check.Status != tc.want {
				t.Errorf("status = %q, want %q (%s)", check.Status, tc.want, check.Message)
			}
		})
	}

	// A key with no recorded expiry gets no row at all: silence is honest,
	// "expires in 0 days" would not be.
	credsHarness(t)
	saveTestGatewayKey(t, "sk-orq-legacy", "acme")
	if _, ok := gatewayKeyExpiryCheck(now); ok {
		t.Error("a key with no recorded expiry produced an expiry row")
	}
}

// recordAgentWiring/agentWiring is the storage half of "which workspace was
// this agent wired for": a plain round trip, and a second record for the same
// agent must overwrite rather than pile up.
func TestRecordAndReadAgentWiring(t *testing.T) {
	credsHarness(t)

	if ws, keyID := agentWiring("kimi"); ws != "" || keyID != "" {
		t.Fatalf("agentWiring before any record = (%q, %q), want empty", ws, keyID)
	}

	if err := recordAgentWiring("kimi", "acme", "KEYID_A"); err != nil {
		t.Fatal(err)
	}
	if ws, keyID := agentWiring("kimi"); ws != "acme" || keyID != "KEYID_A" {
		t.Errorf("agentWiring = (%q, %q), want (acme, KEYID_A)", ws, keyID)
	}

	// A second wire for the same agent — a workspace switch, or a re-mint —
	// replaces the record rather than appending to it.
	if err := recordAgentWiring("kimi", "beta", "KEYID_B"); err != nil {
		t.Fatal(err)
	}
	if ws, keyID := agentWiring("kimi"); ws != "beta" || keyID != "KEYID_B" {
		t.Errorf("agentWiring after overwrite = (%q, %q), want (beta, KEYID_B)", ws, keyID)
	}

	// A different agent is a separate record.
	if ws, _ := agentWiring("claude"); ws != "" {
		t.Errorf("claude's record = %q, want empty (unaffected by kimi's)", ws)
	}

	// wired_at is the one recorded field no helper reads back; assert it
	// parses as the RFC3339 timestamp recordAgentWiring promises to write.
	rawWiredAt := bartolocli.Creds.GetString("agents.kimi.wired_at")
	if _, err := time.Parse(time.RFC3339, rawWiredAt); err != nil {
		t.Errorf("agents.kimi.wired_at = %q, want RFC3339: %v", rawWiredAt, err)
	}

	// doctor reads this record in a fresh process, so the write must actually
	// reach credentials.json on disk, not just the in-memory viper tree.
	dir := viper.GetString("config-directory")
	onDisk, err := bartolocli.NewCredentialsFile(dir)
	if err != nil {
		t.Fatalf("NewCredentialsFile: %v", err)
	}
	if ws, keyID := onDisk.GetString("agents.kimi.workspace"), onDisk.GetString("agents.kimi.gateway_key_id"); ws != "beta" || keyID != "KEYID_B" {
		t.Errorf("on-disk agents.kimi = (%q, %q), want (beta, KEYID_B)", ws, keyID)
	}
}

// An empty workspace is a valid, honest record — a --api-key run, or a bearer
// this run never resolved a workspace for — and must read back as empty, not
// as some sentinel that looks like a mismatch to a later reader.
func TestRecordAgentWiringWithEmptyWorkspace(t *testing.T) {
	credsHarness(t)

	if err := recordAgentWiring("codex", "", "KEYID"); err != nil {
		t.Fatal(err)
	}
	if ws, keyID := agentWiring("codex"); ws != "" || keyID != "KEYID" {
		t.Errorf("agentWiring = (%q, %q), want (\"\", KEYID)", ws, keyID)
	}
}

// clearAgentWiring is what disconnect calls once an agent's provider config is
// gone: the record must go with it, or a later reader would report a
// workspace for an agent orq no longer speaks for.
func TestClearAgentWiring(t *testing.T) {
	credsHarness(t)

	if err := recordAgentWiring("kimi", "acme", "KEYID"); err != nil {
		t.Fatal(err)
	}
	if err := clearAgentWiring("kimi"); err != nil {
		t.Fatal(err)
	}
	if ws, keyID := agentWiring("kimi"); ws != "" || keyID != "" {
		t.Errorf("agentWiring after clear = (%q, %q), want empty", ws, keyID)
	}
}

// The config write is already on disk by the time recordAgentWiring runs, so a
// failure there must not turn a successful wire into a reported failure — only
// a warning. Breaking config-directory after credsHarness sets it up forces
// saveCreds (called by recordAgentWiring) to fail for real, through the same
// os.CreateTemp path production hits, rather than faking a mock that proves
// nothing about the real failure mode.
func TestInstrumentAgentsWarnsWhenWiringRecordFails(t *testing.T) {
	srv, _ := gatewayFixture(t, "25", oneChatModel)
	wiringHarness(t)
	credsHarness(t)
	// Provider configs are written under $HOME (wiringHarness), independent of
	// config-directory; only recordAgentWiring's saveCreds is affected.
	viper.Set("config-directory", filepath.Join(t.TempDir(), "does-not-exist"))

	var out strings.Builder
	rep := &reporter{w: &out}
	state := sessionWithToken(srv.URL)
	state.bearer = "t"
	results, err := instrumentAgents(rep, auth.NewClient(srv.URL), state, &setupOptions{noInput: true, agents: []string{"kimi"}})
	if err != nil {
		t.Fatalf("instrumentAgents: %v", err)
	}
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("a failed wiring record must not fail the wire: %+v", results)
	}
	if results[0].Provider == "" {
		t.Fatalf("provider config not reported written: %+v", results[0])
	}
	if !strings.Contains(out.String(), "could not record the workspace") {
		t.Errorf("no warning printed for the failed record:\n%s", out.String())
	}
}

// A spend cap that stops an agent mid-task is worse than the leak it prevents
// on a key that already expires, and budgets are a workspace-scope RPC a
// Developer is refused. So the mint recommends and never calls.
func TestMintNeverCallsTheBudgetAPI(t *testing.T) {
	credsHarness(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "budget") {
			t.Errorf("the mint path called the budget API: %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Path == "/v2/api-keys/capabilities" {
			fmt.Fprint(w, `{"domains":[{"id":"chat_completions","group":3,"writable":true}]}`)
			return
		}
		fmt.Fprint(w, `{"token":"sk-orq-KEYID-secret","api_key":{"id":"KEYID"}}`)
	}))
	defer srv.Close()

	var out strings.Builder
	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "t",
		session: onDiskLogin(t, &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}})}
	if _, _, err := ensureDurableKey(&reporter{w: &out}, auth.NewClient(srv.URL), state, &setupOptions{noInput: true}); err != nil {
		t.Fatal(err)
	}
	// The key id is deliberately not printed: it is a detail of our storage, and
	// 'orq api-keys list' is where someone who needs it looks.
	if got := out.String(); strings.Contains(got, "KEYID") {
		t.Errorf("mint leaked the key id to the terminal:\n%s", got)
	}
}

// The dashboard lists every restricted key as "Restricted" without saying
// restricted to what, so the name is the only place a gateway key is
// distinguishable from the MCP key that will sit beside it. sanitizeKeyName
// truncates from the right, so the purpose has to survive a long hostname.
func TestMintedKeyNameCarriesItsPurpose(t *testing.T) {
	credsHarness(t)
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/api-keys/capabilities" {
			fmt.Fprint(w, `{"domains":[{"id":"chat_completions","group":3,"writable":true}]}`)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fmt.Fprint(w, `{"token":"sk-orq-KEYID-secret","api_key":{"id":"KEYID"}}`)
	}))
	defer srv.Close()

	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "t",
		session: onDiskLogin(t, &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}})}
	if _, _, err := ensureDurableKey(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true}); err != nil {
		t.Fatal(err)
	}
	name, _ := body["name"].(string)
	if !strings.HasPrefix(name, "orq-cli gateway ") {
		t.Errorf("key name = %q, want it to lead with its purpose", name)
	}

	// A hostname long enough to hit the 64-char cap still leaves the purpose
	// readable — it is the hostname that gets cut, not the discriminator.
	long := sanitizeKeyName("orq-cli gateway " + strings.Repeat("prod-euw1-build-agent-pool-a", 4))
	if len(long) != 64 || !strings.HasPrefix(long, "orq-cli gateway ") {
		t.Errorf("truncated name = %q (%d chars), want the purpose preserved", long, len(long))
	}
}

// The env file is the one artefact that survived logout: a shell profile that
// sources it kept exporting a live key into every new shell, so "signed out"
// left the machine authenticated. It is emptied rather than deleted, because a
// profile carrying `. ~/.orq/env` would then error on every new shell.
func TestClearShellEnvFileEmptiesRatherThanDeletes(t *testing.T) {
	dir := t.TempDir()
	viper.Set("config-directory", dir)
	t.Cleanup(func() { viper.Set("config-directory", "") })

	posix := filepath.Join(dir, "env")
	fish := filepath.Join(dir, "env.fish")
	if err := os.WriteFile(posix, []byte("export ORQ_API_KEY=sk-orq-LIVE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A user who changed shells since setup has the other spelling lying around.
	if err := os.WriteFile(fish, []byte("set -gx ORQ_API_KEY sk-orq-LIVE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{posix, fish} {
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cleared, err := clearShellEnvFile()
	if err != nil {
		t.Fatal(err)
	}
	if len(cleared) != 2 {
		t.Fatalf("cleared %v, want both spellings", cleared)
	}
	for _, path := range []string{posix, fish} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was deleted; a profile sourcing it would now error: %v", path, err)
		}
		body := string(mustRead(t, path))
		if strings.Contains(body, "sk-orq-LIVE") || strings.Contains(body, "ORQ_API_KEY") {
			t.Errorf("%s still exports the key:\n%s", path, body)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v, want 0600", path, info)
		}
	}

	// Nothing to clear is not an error, and reports nothing.
	if got, err := clearShellEnvFile(); err != nil || len(got) != 0 {
		t.Errorf("second run reported %v, want nothing", got)
	}
}

func TestLogoutFailsWhenShellEnvironmentCannotBeCleared(t *testing.T) {
	credsHarness(t)
	dir := viper.GetString("config-directory")
	path := filepath.Join(dir, "env")
	if err := os.WriteFile(path, []byte("export ORQ_API_KEY=sk-orq-LIVE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fish := filepath.Join(dir, "env.fish")
	if err := os.WriteFile(fish, []byte("set -gx ORQ_API_KEY sk-orq-LIVE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := writeSecretFile
	t.Cleanup(func() { writeSecretFile = previous })
	want := errors.New("disk full")
	writeSecretFile = func(target string, data []byte) error {
		if target == path {
			return want
		}
		return auth.WriteSecretFile(target, data)
	}

	cleared, err := clearShellEnvFile()
	if !errors.Is(err, want) {
		t.Fatalf("clearShellEnvFile error = %v, want %v", err, want)
	}
	if len(cleared) != 1 || cleared[0] != fish {
		t.Fatalf("cleared = %v, want the unaffected fish file to be cleared", cleared)
	}
	if got := string(mustRead(t, path)); !strings.Contains(got, "sk-orq-LIVE") {
		t.Fatalf("failed write unexpectedly changed the previous file: %q", got)
	}
	if got := string(mustRead(t, fish)); strings.Contains(got, "ORQ_API_KEY") {
		t.Fatalf("failure in the first file prevented clearing the second: %q", got)
	}
}

// An API-key profile is authoritative only when selected; the gateway key and
// its revocation metadata remain attached to the independent login session.
func TestAPIKeyProfileTakesPrecedenceOverMintedSessionKey(t *testing.T) {
	credsHarness(t)
	if err := saveGatewayKeyProfile(diskLogin(t), "sk-orq-MINTED", "01HZXW2K7Y8Q9M0N1P2R3S4T5V", time.Now().Add(90*24*time.Hour), "acme", ""); err != nil {
		t.Fatal(err)
	}
	viper.Set("profile", "supplied")
	t.Cleanup(func() { viper.Set("profile", "") })
	if err := saveAPIKeyProfile("sk-orq-SUPPLIED"); err != nil {
		t.Fatal(err)
	}
	if key, _ := savedAPIKey(); key != "sk-orq-SUPPLIED" {
		t.Errorf("savedAPIKey = %q, want the selected profile key", key)
	}
	if id := savedGatewayKeyID(); id != "" {
		t.Errorf("savedGatewayKeyID = %q while a profile is in force, want hidden", id)
	}
	if _, ok := gatewayKeyExpiry(); ok {
		t.Error("session gateway expiry must not drive renewal while a profile is in force")
	}
}

func TestMintedSessionKeyDoesNotMutateAnAPIKeyProfile(t *testing.T) {
	credsHarness(t)
	viper.Set("profile", "profile")
	t.Cleanup(func() { viper.Set("profile", "") })
	if err := saveAPIKeyProfile("sk-orq-PROFILE"); err != nil {
		t.Fatal(err)
	}
	viper.Set("profile", "")
	if err := saveGatewayKeyProfile(diskLogin(t), "sk-orq-NEW-for-B", "01HZXW2K7Y8Q9M0N1P2R3S4T5V", time.Now().Add(90*24*time.Hour), "workspace-B", ""); err != nil {
		t.Fatal(err)
	}
	if key, ws := savedAPIKey(); key != "sk-orq-NEW-for-B" || ws != "workspace-B" {
		t.Errorf("savedAPIKey = (%q, %q), want the key just minted for workspace-B", key, ws)
	}
	viper.Set("profile", "profile")
	if key, _ := savedAPIKey(); key != "sk-orq-PROFILE" {
		t.Errorf("selected profile key = %q, want the API key left intact", key)
	}
}

// A gateway key authenticates no `orq <entity>` command, so counting it here
// made doctor answer "authenticated: credentials.json" on the one screen whose
// job is to explain why nothing works.
func TestStoredAPIKeyProfileIgnoresTheGatewayKey(t *testing.T) {
	credsHarness(t)
	if err := saveGatewayKeyProfile(diskLogin(t), "sk-orq-GATEWAY", "01HZXW2K7Y8Q9M0N1P2R3S4T5V", time.Now().Add(90*24*time.Hour), "acme", ""); err != nil {
		t.Fatal(err)
	}
	if storedAPIKeyProfile() {
		t.Error("a gateway-key-only profile reported as holding an authenticating key")
	}
	viper.Set("profile", "real")
	t.Cleanup(func() { viper.Set("profile", "") })
	if err := saveAPIKeyProfile("sk-orq-REAL"); err != nil {
		t.Fatal(err)
	}
	if !storedAPIKeyProfile() {
		t.Error("a profile holding api_key reported as holding none")
	}
}

// Declining the mint leaves the agent unwired, so the run did not do what it
// was asked. Reporting it complete printed a green verdict directly above the
// warning that nothing was written, and told a CI job the run succeeded.
func TestSetupIsNotCompleteWhenAnAgentWasSkipped(t *testing.T) {
	if setupComplete(true, []agentResult{{Agent: "kimi", Skipped: "no durable API key"}}) {
		t.Error("a skipped agent counted as a completed setup")
	}
	if setupComplete(true, []agentResult{{Agent: "codex", Provider: "/tmp/x"}, {Agent: "kimi", Skipped: "no models to offer"}}) {
		t.Error("one skipped agent among wired ones counted as a completed setup")
	}
	if !setupComplete(true, []agentResult{{Agent: "claude"}, {Agent: "codex", Provider: "/tmp/x"}}) {
		t.Error("claude has no provider config to write, so an empty result for it is not a skip")
	}
}

// A skip is only a skip when nothing on disk wires the agent afterwards.
// Declining the mint on a machine an earlier run already wired leaves that wire
// working, so failing the run would report a break that did not happen.
func TestDecliningTheMintIsNotASkipWhenAnEarlierWireSurvives(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	resetSetupMemos(t)
	path := filepath.Join(home, ".kimi-code", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	spec, ok := lookupAgent("kimi")
	if !ok {
		t.Fatal("no kimi spec")
	}
	state := &authState{}

	var res agentResult
	writeAgentProvider(&reporter{w: io.Discard}, nil, state, &setupOptions{}, spec, &res)
	if res.Skipped == "" {
		t.Error("no durable key and no provider config on disk: the agent is unwired, so this is a skip")
	}

	if _, err := writeKimiProviderTOML(path, "https://api.orq.ai/v3/router", "sk-old", openCodeModels(), ""); err != nil {
		t.Fatal(err)
	}
	res = agentResult{}
	writeAgentProvider(&reporter{w: io.Discard}, nil, state, &setupOptions{}, spec, &res)
	if res.Skipped != "" {
		t.Errorf("an earlier run's provider block still wires kimi, got Skipped=%q", res.Skipped)
	}
}

// --no-input stops after the key and reports no agents at all. It promised
// none, so it is complete; only a run that named agents and did not deliver
// them is not.
func TestARunThatNeverReachedTheAgentStepIsComplete(t *testing.T) {
	if !setupComplete(true, nil) {
		t.Error("a run reporting no agents was marked incomplete")
	}
}

// The rule the quiet pass encodes: a path or an id may appear only inside a
// command the user should run, never as a report of what the CLI just did.
// Wiring an agent used to print the config file it wrote, the credentials file,
// the env file and the key id; all of that lives in 'orq doctor' and
// 'orq connect --status' now. Asserting it here so the next verbose line fails
// rather than quietly landing.
func TestWiringReportsNoPathsOrIDs(t *testing.T) {
	var out strings.Builder
	rep := &reporter{w: &out}
	kimi, _ := lookupAgent("kimi")
	codex, _ := lookupAgent("codex")

	reportAgent(rep, kimi, agentResult{Agent: "kimi", Provider: "/home/u/.kimi-code/config.toml", ModelCount: 137}, &setupOptions{})
	reportAgent(rep, codex, agentResult{Agent: "codex", Provider: "/home/u/.codex/orq.config.toml"}, &setupOptions{})

	got := out.String()
	for _, leaked := range []string{"config.toml", "/home/u", "credentials.json", ".orq/env"} {
		if strings.Contains(got, leaked) {
			t.Errorf("wiring output names %q, which belongs in doctor:\n%s", leaked, got)
		}
	}
	// It still has to say what happened, and whose gateway it is.
	for _, want := range []string{"Orq AI Gateway", "kimi", "codex", "137 models available"} {
		if !strings.Contains(got, want) {
			t.Errorf("wiring output lost %q:\n%s", want, got)
		}
	}
	// codex takes its model list elsewhere, so it must not claim a count.
	if strings.Contains(got, "0 models") {
		t.Errorf("codex claimed a model count it does not have:\n%s", got)
	}
}

// ============================================================================
// Capability picker (Task 11)
// ============================================================================

func TestSetupDefaultCapabilitiesIncludeSkills(t *testing.T) {
	caps := defaultCapabilities()
	if !hasCap(caps, capSkills) {
		t.Errorf("defaults = %v, want skills included", caps)
	}
	if !hasCap(caps, capGateway) {
		t.Errorf("defaults = %v, want gateway included", caps)
	}
	if !hasCap(caps, capCapture) {
		t.Errorf("defaults = %v, want otel included", caps)
	}
}

func TestSetupNonInteractiveUsesTheDefaultCapabilities(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	resetSetupMemos(t)

	opts := &setupOptions{noInput: true}
	caps, err := resolveCapabilities(newReporter(true), opts, nil)
	if err != nil {
		t.Fatalf("resolveCapabilities: %v", err)
	}
	if !hasCap(caps, capSkills) {
		t.Errorf("caps = %v, want skills", caps)
	}
	if !hasCap(caps, capGateway) {
		t.Errorf("caps = %v, want gateway", caps)
	}
}

// An explicit --capability flag (opts.caps already set) wins over both the
// prompt and the defaults: it is the CI escape hatch, and must not block on a
// TTY that does not exist.
func TestSetupExplicitCapabilitiesWinOverDefaults(t *testing.T) {
	opts := &setupOptions{noInput: true, caps: []string{capSkills}}
	caps, err := resolveCapabilities(newReporter(true), opts, nil)
	if err != nil {
		t.Fatalf("resolveCapabilities: %v", err)
	}
	if len(caps) != 1 || caps[0] != capSkills {
		t.Errorf("caps = %v, want the explicit [skills] untouched", caps)
	}
}

// An explicit capability reaches the connect legs as given: nothing between
// the flag and the wiring filters it any more.
func TestSetupExplicitOtelSurvives(t *testing.T) {
	opts := &setupOptions{noInput: true, caps: []string{capCapture}}
	caps, err := resolveCapabilities(newReporter(true), opts, nil)
	if err != nil {
		t.Fatalf("resolveCapabilities: %v", err)
	}
	if len(caps) != 1 || caps[0] != capCapture {
		t.Errorf("caps = %v, want the explicit [otel] untouched", caps)
	}
}

// --yes takes the affirmative default without asking, same as opts.confirm.
func TestSetupYesUsesTheDefaultCapabilities(t *testing.T) {
	opts := &setupOptions{yes: true}
	caps, err := resolveCapabilities(newReporter(true), opts, nil)
	if err != nil {
		t.Fatalf("resolveCapabilities: %v", err)
	}
	if !hasCap(caps, capSkills) || !hasCap(caps, capGateway) {
		t.Errorf("caps = %v, want the defaults", caps)
	}
}

// setup's step 3 printed a line per wire and then the final screen printed the
// same wires again, so every agent was reported twice on one screenful. The
// progress lines belong to connect, which has no final screen; setup keeps the
// screen and the model count moves onto it.
func TestSetupDoesNotReportEachWireTwice(t *testing.T) {
	kimi, _ := lookupAgent("kimi")
	res := agentResult{Agent: "kimi", Provider: "/home/u/.kimi-code/config.toml", ModelCount: 137}

	var quiet strings.Builder
	reportAgent(&reporter{w: &quiet}, kimi, res, &setupOptions{finalScreen: true})
	if quiet.String() != "" {
		t.Errorf("a run that ends on the final screen still printed the wire:\n%s", quiet.String())
	}

	// connect has no final screen, so there the line is the only report.
	var loud strings.Builder
	reportAgent(&reporter{w: &loud}, kimi, res, &setupOptions{})
	if !strings.Contains(loud.String(), "137 models available") {
		t.Errorf("connect lost its only report of the wire:\n%s", loud.String())
	}

	t.Setenv("HOME", t.TempDir())
	t.Setenv("ORQ_API_KEY", "sk-orq-set")
	var screen strings.Builder
	printFinalScreen(&reporter{w: &screen}, []agentResult{res}, map[string]string{}, true, &setupOptions{})
	if !strings.Contains(screen.String(), "(137 models)") {
		t.Errorf("the count has nowhere left to appear:\n%s", screen.String())
	}
}

// ============================================================================
// The scope question (Task 3)
// ============================================================================

// Every capability the picker offers needs a label: an option built from a
// missing map entry renders as a blank row the user cannot tell apart.
func TestCapabilityPickerLabelsEveryOfferedCapability(t *testing.T) {
	labels := capabilityLabels()
	for _, c := range availableCapabilities() {
		if strings.TrimSpace(labels[c]) == "" {
			t.Errorf("capability %q has no picker label", c)
		}
		if !strings.HasPrefix(labels[c], c) {
			t.Errorf("label %q does not name %q first", labels[c], c)
		}
	}
	if !hasCap(availableCapabilities(), capMCP) {
		t.Error("the picker no longer offers mcp")
	}
}

// The prompt is a prompt, not output: a non-interactive run takes global and
// asks nothing. survey has no terminal here, so a prompt would fail the test
// rather than pass it quietly.
func TestSetupScopeDefaultsToGlobalWithoutAsking(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, opts := range []*setupOptions{{noInput: true}, {yes: true}} {
		if err := resolveScope(newReporter(true), opts, []string{capMCP}); err != nil {
			t.Fatalf("resolveScope: %v", err)
		}
		if opts.scope == scopeLocal {
			t.Errorf("opts %+v took a local scope nobody asked for", opts)
		}
		if !mcpWriteScope(opts) {
			t.Errorf("opts %+v does not write globally", opts)
		}
	}
}

// A named flag is the answer, so the prompt never runs and --local survives it.
func TestSetupScopeFlagPreAnswersThePrompt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}

	opts := &setupOptions{scope: scopeLocal}
	if err := resolveScope(newReporter(true), opts, []string{capMCP}); err != nil {
		t.Fatalf("resolveScope: %v", err)
	}
	if opts.scope != scopeLocal {
		t.Errorf("--local was not preserved: %+v", opts)
	}
	if mcpWriteScope(opts) {
		t.Error("--local still wrote globally")
	}
}

// gateway is the only capability that never reads a scope.
func TestSetupScopeIsNotAskedWhenNothingScopes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if scopeMatters([]string{capGateway}) {
		t.Error("a gateway-only run asked about scope")
	}
	if !scopeMatters([]string{capGateway, capSkills}) {
		t.Error("skills have a project scope and were not asked about")
	}
	opts := &setupOptions{}
	if err := resolveScope(newReporter(true), opts, []string{capGateway}); err != nil {
		t.Fatalf("resolveScope: %v", err)
	}
	if opts.scope != scopeUnset {
		t.Errorf("an unasked question still answered itself: %+v", opts)
	}
}

// mcp asks only when a detected agent has two config paths; skills ask when a
// detected agent receives them at all.
func TestSetupScopeMattersPerCapability(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if scopeMatters([]string{capMCP}) || scopeMatters([]string{capSkills}) {
		t.Error("scope mattered on a machine with no agent at all")
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !scopeMatters([]string{capMCP}) {
		t.Error("claude has two MCP scopes and was not asked about")
	}
	if !scopeMatters([]string{capSkills}) {
		t.Error("claude receives skills and was not asked about")
	}
}

// setup's agent picker offered only agents with a gateway provider config,
// which is every agent except claude — the one that receives an MCP entry and
// the most common MCP agent there is. It asks the same question connect does.
func TestSetupAgentPickerOffersClaudeForMCP(t *testing.T) {
	claude, ok := lookupAgent("claude")
	if !ok {
		t.Fatal("no claude in the registry")
	}
	if !agentReceives(claude, []string{capMCP}) {
		t.Error("claude cannot be offered an MCP entry it can receive")
	}
	// The gateway is offered (settings.json carries it); opt-in is enforced at write time.
	if !agentReceives(claude, []string{capGateway}) || !claude.gatewayOptIn {
		t.Error("claude should be offered the gateway, as an opt-in")
	}

	pi, ok := lookupAgent("pi")
	if !ok {
		t.Fatal("no pi in the registry")
	}
	if agentReceives(pi, []string{capMCP}) {
		t.Error("pi has no MCP writer and must not be offered for mcp")
	}
	if !agentReceives(pi, []string{capGateway}) {
		t.Error("pi lost the gateway it does receive")
	}
}

// A key that authenticates fine but against another workspace is the silent
// failure this call exists to catch, and one saved without a workspace field is
// exactly the case the local guard cannot see.
func TestVerifySetupFailsOnWorkspaceMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/workspace-settings" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		fmt.Fprint(w, `{"settings":{"key":"orq-research","display_name":"Research"}}`)
	}))
	defer srv.Close()

	other := "acme"
	state := &authState{bearer: "k", session: &auth.Session{ActiveWorkspaceKey: &other}}
	if verifySetup(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true}, false) {
		t.Fatal("verify passed with the key on a different workspace than the login")
	}

	match := "orq-research"
	state.session.ActiveWorkspaceKey = &match
	if !verifySetup(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true}, false) {
		t.Fatal("verify failed with the key on the workspace we are logged in to")
	}
}

// "api unreachable" for a key the API answered and refused sent people to
// check their network for a credential problem.
func TestVerifySetupNamesARejectedKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"message":"API key is not valid for this workspace."}`)
	}))
	defer srv.Close()

	var out bytes.Buffer
	rep := newReporter(true)
	rep.w = &out
	if verifySetup(rep, auth.NewClient(srv.URL), &authState{bearer: "k"}, &setupOptions{noInput: true}, false) {
		t.Fatal("verify passed on a 401")
	}
	if !strings.Contains(out.String(), "api key rejected") {
		t.Errorf("report = %q, want it to name the credential, not the network", out.String())
	}
}

// A saved key the API refuses is replaced at the step that considers it, not
// left to fail the run three steps later with every agent already wired to it.
func TestRejectedSavedKeyIsRemintedAtStepTwo(t *testing.T) {
	credsHarness(t)
	var mints int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/workspace-settings":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message":"API key is not valid for this workspace."}`)
		case r.URL.Path == "/v2/api-keys/capabilities":
			fmt.Fprint(w, `{"domains":[{"id":"chat_completions","group":3,"writable":true}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/api-keys":
			atomic.AddInt64(&mints, 1)
			fmt.Fprint(w, `{"token":"sk-orq-fresh"}`)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	saveTestGatewayKey(t, "sk-orq-dead", "acme")
	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "session-token",
		session: onDiskLogin(t, &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}})}
	if _, _, _, err := resolveAPIKey(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true}); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&mints); got != 1 {
		t.Fatalf("minted %d keys, want 1 replacing the rejected one", got)
	}
}

// Declining the replacement must not mint one anyway. The decline travels back
// as state.skipDurableKey, and the generic "Create a workspace API key now?"
// gate downstream would otherwise ask again and take its own true default.
func TestDecliningTheReplacementMintsNothing(t *testing.T) {
	credsHarness(t)
	var mints int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/workspace-settings":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message":"API key is not valid for this workspace."}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/api-keys":
			atomic.AddInt64(&mints, 1)
			fmt.Fprint(w, `{"token":"sk-orq-fresh"}`)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	saveTestGatewayKey(t, "sk-orq-dead", "acme")
	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "session-token",
		session: &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}}}
	// noInput takes the default at every prompt, and the replacement prompt
	// defaults to yes, so drive the decline through the confirm seam.
	opts := &setupOptions{noInput: true, confirmFn: func(string, bool) bool { return false }}
	if _, _, _, err := resolveAPIKey(newReporter(true), auth.NewClient(srv.URL), state, opts); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&mints); got != 0 {
		t.Fatalf("minted %d keys after the user declined, want 0", got)
	}
	if !state.skipDurableKey {
		t.Error("decline did not reach ensureDurableKey; the generic mint gate would ask again and default to yes")
	}
	if saved, _ := savedAPIKey(); saved != "sk-orq-dead" {
		t.Errorf("saved key = %q, want the rejected one left in place", saved)
	}
}

// A key the API answers 200 for, naming a workspace other than the active one,
// is a live key in the wrong place — never the revoked-key path. Measured
// against api.orq.ai, a cross-workspace key gets 200 naming its own workspace;
// only a revoked key gets 401.
func TestCrossWorkspaceKeyIsNotTreatedAsRevoked(t *testing.T) {
	credsHarness(t)
	var mints int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/workspace-settings":
			fmt.Fprint(w, `{"settings":{"key":"other-workspace"}}`)
		case r.URL.Path == "/v2/api-keys/capabilities":
			fmt.Fprint(w, `{"domains":[{"id":"chat_completions","group":3,"writable":true}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/api-keys":
			atomic.AddInt64(&mints, 1)
			fmt.Fprint(w, `{"token":"sk-orq-fresh"}`)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	saveTestGatewayKey(t, "sk-orq-elsewhere", "acme")
	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "session-token",
		session: onDiskLogin(t, &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}})}
	var out strings.Builder
	rep := &reporter{w: &out}
	// noInput declines the switch (it defaults to no), which falls through to a mint.
	if _, _, _, err := resolveAPIKey(rep, auth.NewClient(srv.URL), state, &setupOptions{noInput: true}); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&mints); got != 1 {
		t.Fatalf("minted %d keys, want 1 for the active workspace", got)
	}
	if strings.Contains(out.String(), "rejected") || strings.Contains(out.String(), "revoked") {
		t.Errorf("a live key in another workspace was reported as refused:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "other-workspace") {
		t.Errorf("report does not name the key's workspace:\n%s", out.String())
	}
}

// Anything short of a 401 means "could not tell", never "bad key": a blip, a
// 5xx, or a self-hosted base without the route. Re-minting over any of them
// orphans a key that still works and is still wired into every agent config.
func TestUnconfirmableWorkspaceReusesTheSavedKey(t *testing.T) {
	for name, status := range map[string]int{
		"server error": http.StatusInternalServerError,
		"route absent": http.StatusNotFound,
		"forbidden":    http.StatusForbidden,
	} {
		t.Run(name, func(t *testing.T) {
			credsHarness(t)
			var mints int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v2/api-keys" {
					atomic.AddInt64(&mints, 1)
					fmt.Fprint(w, `{"token":"sk-orq-fresh"}`)
					return
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()

			saveTestGatewayKey(t, "sk-orq-old", "")
			ws := "workspace-b"
			state := &authState{apiBase: srv.URL, bearer: "session-token",
				session: &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}}}
			var out strings.Builder
			if _, _, _, err := resolveAPIKey(&reporter{w: &out}, auth.NewClient(srv.URL), state,
				&setupOptions{noInput: true}); err != nil {
				t.Fatal(err)
			}
			if got := atomic.LoadInt64(&mints); got != 0 {
				t.Errorf("minted %d keys over an unconfirmable answer; the saved key still works", got)
			}
			if key, _ := savedAPIKey(); key != "sk-orq-old" {
				t.Errorf("saved key is now %q, want the original kept", key)
			}
			if !strings.Contains(out.String(), "could not confirm") {
				t.Errorf("reuse after an unreadable answer must say so:\n%s", out.String())
			}
		})
	}
}

// A base that does not serve workspace-settings says nothing about whether the
// credential works, so verification proves it with the call it used before
// rather than assuming either way. "verified" is a machine contract that
// scripts branch on; it must never be a guess in either direction.
func TestVerifySetupProvesTheKeyWhenTheWorkspaceIsUnconfirmable(t *testing.T) {
	for name, status := range map[string]int{
		"route absent": http.StatusNotFound,
		"forbidden":    http.StatusForbidden,
	} {
		t.Run(name+", credential works", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/projects" {
					fmt.Fprint(w, `{"data":[]}`)
					return
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()
			ws := "acme"
			state := &authState{bearer: "k", session: &auth.Session{ActiveWorkspaceKey: &ws}}
			var out strings.Builder
			if !verifySetup(&reporter{w: &out}, auth.NewClient(srv.URL), state, &setupOptions{noInput: true}, false) {
				t.Fatalf("a setup whose credential answers was reported as broken:\n%s", out.String())
			}
			if !strings.Contains(out.String(), "could not confirm") {
				t.Errorf("reusing an unconfirmed workspace must say so:\n%s", out.String())
			}
		})

		// A key minted this run belongs to the active workspace by construction,
		// so it is checked with projects alone and never warns.
		t.Run(name+", minted this run", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/projects" {
					fmt.Fprint(w, `{"data":[]}`)
					return
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()
			ws := "acme"
			state := &authState{bearer: "k", session: &auth.Session{ActiveWorkspaceKey: &ws}}
			var out strings.Builder
			if !verifySetup(&reporter{w: &out}, auth.NewClient(srv.URL), state, &setupOptions{noInput: true}, true) {
				t.Fatalf("a setup whose credential answers was reported as broken:\n%s", out.String())
			}
			if strings.Contains(out.String(), "could not confirm") {
				t.Errorf("a key minted this run needs no workspace warning:\n%s", out.String())
			}
		})

		t.Run(name+", credential does not work", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			defer srv.Close()
			ws := "acme"
			state := &authState{bearer: "k", session: &auth.Session{ActiveWorkspaceKey: &ws}}
			var out strings.Builder
			if verifySetup(&reporter{w: &out}, auth.NewClient(srv.URL), state, &setupOptions{noInput: true}, false) {
				t.Fatalf("reported verified against a host that never accepted the key:\n%s", out.String())
			}
		})
	}
}

// --yes answers this run's prompts. The active workspace outlives the run and
// redirects every later command, so an unattended run must never move it.
//
// The session is seeded on purpose: UseWorkspace reads it before calling the
// API, so without one the switch fails locally for an unrelated reason and this
// test passes whether or not --yes is guarded. It has to be able to succeed for
// its absence to mean anything.
func TestYesDoesNotSwitchWorkspace(t *testing.T) {
	for _, opts := range []*setupOptions{{yes: true}, {yes: true, noInput: true}, {noInput: true}} {
		// A --yes run also answers the "add the source line to your shell
		// profile?" prompt, which appends under $HOME. credsHarness isolates
		// config-directory but not $HOME, so without this the test edits the
		// developer's real ~/.zshenv.
		home := t.TempDir()
		t.Setenv("HOME", home)
		credsHarness(t)
		var mints, switches int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/v2/workspace-settings":
				fmt.Fprint(w, `{"settings":{"key":"other-workspace"}}`)
			case r.URL.Path == "/v2/api-keys/capabilities":
				fmt.Fprint(w, `{"domains":[{"id":"chat_completions","group":3,"writable":true}]}`)
			case r.Method == http.MethodPost && r.URL.Path == "/v2/api-keys":
				atomic.AddInt64(&mints, 1)
				fmt.Fprint(w, `{"token":"sk-orq-fresh"}`)
			default:
				// Every workspace-token exchange lands here; count it as an
				// attempted switch rather than failing, so the assertion below
				// reports the behaviour instead of the transport.
				atomic.AddInt64(&switches, 1)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ws := "acme"
		sess, err := auth.ReadSession()
		if err != nil || sess == nil {
			t.Fatalf("session missing: %v", err)
		}
		sess.APIBaseURL = srv.URL
		sess.ActiveWorkspaceKey = &ws
		sess.User = &auth.SessionUser{ID: "u1"}
		sess.Workspaces = []map[string]any{{"key": "acme"}, {"key": "other-workspace"}}
		if err := auth.SaveSession(sess); err != nil {
			t.Fatal(err)
		}
		saveTestGatewayKey(t, "sk-orq-elsewhere", "")
		state := &authState{apiBase: srv.URL, bearer: "session-token", session: sess}
		var out strings.Builder
		if _, _, _, err := resolveAPIKey(&reporter{w: &out}, auth.NewClient(srv.URL), state, opts); err != nil {
			t.Fatal(err)
		}
		if got := atomic.LoadInt64(&mints); got != 1 {
			t.Errorf("opts %+v: minted %d keys, want 1 for the active workspace", opts, got)
		}
		if got := atomic.LoadInt64(&switches); got != 0 {
			t.Errorf("opts %+v: attempted %d workspace switches, want 0", opts, got)
		}
		// Absence of both lines, not of a network call: UseWorkspace can fail
		// for its own reasons before reaching the wire, and then a test that
		// only watches the server passes whether or not the guard exists.
		// "could not switch" is what an ATTEMPTED switch prints when it fails,
		// so its absence proves the attempt never happened.
		if o := out.String(); strings.Contains(o, "switched to workspace") || strings.Contains(o, "could not switch") {
			t.Errorf("opts %+v: tried to move the active workspace with no human saying so:\n%s", opts, o)
		}
	}
}

// The guard itself, at the level it is written: --yes and --no-input decline a
// change that outlives the run, and neither may consult the prompt seam.
func TestConfirmPersistentNeverConsentsUnattended(t *testing.T) {
	for name, o := range map[string]*setupOptions{
		"yes":             {yes: true},
		"yes and noinput": {yes: true, noInput: true},
		"noinput":         {noInput: true},
	} {
		t.Run(name, func(t *testing.T) {
			asked := false
			o.confirmFn = func(string, bool) bool { asked = true; return true }
			if o.confirmPersistent("switch?") {
				t.Error("consented to a change that outlives the run")
			}
			if asked {
				t.Error("consulted the prompt on a run with no human at it")
			}
		})
	}
	// And it is not simply always false: an interactive run still decides.
	o := &setupOptions{confirmFn: func(string, bool) bool { return true }}
	if !o.confirmPersistent("switch?") {
		t.Error("an interactive yes must still be honoured")
	}
}

// The retry window exists for a key minted this run; a reused key fails for
// good and the wait is dead time.
func TestRetryWindowAppliesOnlyToAMintedKey(t *testing.T) {
	for name, tc := range map[string]struct {
		minted    bool
		wantCalls int64
	}{
		"reused key asks once": {minted: false, wantCalls: 1},
		"minted key retries":   {minted: true, wantCalls: 4},
	} {
		t.Run(name, func(t *testing.T) {
			var calls int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/workspace-settings" || r.URL.Path == "/v2/projects" {
					atomic.AddInt64(&calls, 1)
				}
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()
			ws := "acme"
			state := &authState{bearer: "k", session: &auth.Session{ActiveWorkspaceKey: &ws}}
			verifySetup(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true}, tc.minted)
			if got := atomic.LoadInt64(&calls); got != tc.wantCalls {
				t.Errorf("got %d calls, want %d", got, tc.wantCalls)
			}
		})
	}
}

// resolveAPIKey's third return means "minted this run", never "have a token":
// the reused-key path returns a token with created false.
func TestResolveAPIKeyReportsReuseAsNotMinted(t *testing.T) {
	credsHarness(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/workspace-settings" {
			fmt.Fprint(w, `{"settings":{"key":"acme"}}`)
			return
		}
		t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	saveTestGatewayKey(t, "sk-orq-saved", "acme")
	ws := "acme"
	state := &authState{apiBase: srv.URL, bearer: "session-token",
		session: &auth.Session{ActiveWorkspaceKey: &ws, User: &auth.SessionUser{ID: "u1"}}}
	_, token, created, err := resolveAPIKey(newReporter(true), auth.NewClient(srv.URL), state, &setupOptions{noInput: true})
	if err != nil {
		t.Fatal(err)
	}
	if token != "sk-orq-saved" || created {
		t.Errorf("got (token=%q, created=%v), want the saved token with created=false", token, created)
	}
}

// A pre-existing env file gets chmodded to 0600 on every `orq setup`. Doing
// that silently erases the only trace of an exposure doctor could have
// reported, so setup has to say so — and say what to do about the key.
func TestWriteShellEnvFileWarnsOnPreexistingLooseFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not meaningful on windows")
	}
	write := func(t *testing.T, prepare func(envFile string)) string {
		t.Helper()
		dir := t.TempDir()
		viper.Set("config-directory", dir)
		t.Cleanup(func() { viper.Set("config-directory", "") })
		t.Setenv("SHELL", "/bin/zsh")
		prepare(filepath.Join(dir, "env"))
		var out bytes.Buffer
		if _, err := writeShellEnvFile(&reporter{w: &out}, "test-token-value"); err != nil {
			t.Fatalf("writeShellEnvFile: %v", err)
		}
		return out.String()
	}

	t.Run("loose", func(t *testing.T) {
		out := write(t, func(envFile string) {
			if err := os.WriteFile(envFile, []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(envFile, 0o644); err != nil {
				t.Fatal(err)
			}
		})
		if !strings.Contains(out, "0644") || !strings.Contains(out, "treat the exposed API key as compromised") {
			t.Errorf("no exposure warning in:\n%s", out)
		}
	})

	t.Run("already 0600", func(t *testing.T) {
		out := write(t, func(envFile string) {
			if err := os.WriteFile(envFile, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(envFile, 0o600); err != nil {
				t.Fatal(err)
			}
		})
		if strings.Contains(out, "compromised") {
			t.Errorf("warned about a 0600 file:\n%s", out)
		}
	})

	t.Run("missing", func(t *testing.T) {
		if out := write(t, func(string) {}); strings.Contains(out, "compromised") {
			t.Errorf("warned about a file that did not exist:\n%s", out)
		}
	})
}

func TestScopePromptNamesOnlyTheCapabilitiesInTheRun(t *testing.T) {
	cases := map[string][]string{
		"Where should skills go?":                   {capSkills},
		"Where should the MCP entry go?":            {capMCP},
		"Where should the MCP entry and skills go?": {capMCP, capSkills},
	}
	for want, caps := range cases {
		if got := scopePrompt(caps); got != want {
			t.Errorf("scopePrompt(%v) = %q, want %q", caps, got, want)
		}
	}
}

// auth.Client.tokenKey files a project-scoped token under
// "<workspace>#<project>", so reading WorkspaceTokens[activeWorkspaceKey]
// found nothing the moment a project was selected: setup and every other
// caller then behaved as if the session held no token at all.
func TestStoredWorkspaceTokenFindsTheProjectScopedEntry(t *testing.T) {
	future := time.Now().Add(time.Hour).Format(time.RFC3339)
	past := time.Now().Add(-time.Hour).Format(time.RFC3339)
	active := "acme"

	for name, tc := range map[string]struct {
		projectID string
		tokens    map[string]auth.StoredAccessToken
		want      string
	}{
		"project scoped entry": {
			projectID: "proj1",
			tokens:    map[string]auth.StoredAccessToken{"acme#proj1": {Token: "scoped", ExpiresAt: future}},
			want:      "scoped",
		},
		"project active, only an unscoped entry": {
			projectID: "proj1",
			tokens:    map[string]auth.StoredAccessToken{"acme": {Token: "unscoped", ExpiresAt: future}},
			want:      "unscoped",
		},
		"the active project's entry wins": {
			projectID: "proj1",
			tokens: map[string]auth.StoredAccessToken{
				"acme":       {Token: "unscoped", ExpiresAt: future},
				"acme#proj1": {Token: "scoped", ExpiresAt: future},
			},
			want: "scoped",
		},
		"another project's entry is not ours": {
			projectID: "proj1",
			tokens:    map[string]auth.StoredAccessToken{"acme#proj2": {Token: "other", ExpiresAt: future}},
			want:      "",
		},
		"expired is no token": {
			projectID: "proj1",
			tokens:    map[string]auth.StoredAccessToken{"acme#proj1": {Token: "scoped", ExpiresAt: past}},
			want:      "",
		},
		"no project": {
			tokens: map[string]auth.StoredAccessToken{"acme": {Token: "unscoped", ExpiresAt: future}},
			want:   "unscoped",
		},
	} {
		t.Run(name, func(t *testing.T) {
			session := &auth.Session{
				ActiveWorkspaceKey: &active,
				ActiveProjectID:    tc.projectID,
				WorkspaceTokens:    tc.tokens,
			}
			if got := storedWorkspaceToken(session); got != tc.want {
				t.Errorf("storedWorkspaceToken = %q, want %q", got, tc.want)
			}
		})
	}
}

// No test may open a real browser. Both launches go through openBrowserFn for
// that reason, and this is what keeps a third one from reintroducing the tabs.
func TestNoDirectBrowserLaunchOutsideTheSeam(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		body := strings.ReplaceAll(string(src), "var openBrowserFn = auth.OpenBrowser", "")
		if strings.Contains(body, "auth.OpenBrowser(") {
			t.Errorf("%s calls auth.OpenBrowser directly; go through openBrowserFn so tests can stub it", name)
		}
	}
}

// A project-scoped key is refused workspace-settings. When the saved key was
// recorded against the active workspace, that record answers the question, so
// reusing it must not warn; any other key still says it could not tell.
func TestForbiddenWorkspaceProbeIsSilentForARecordedKey(t *testing.T) {
	credsHarness(t)
	if err := saveGatewayKeyProfile(diskLogin(t), "sk-orq-SCOPED", "KEYID", time.Now().Add(90*24*time.Hour), "acme", "proj"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/projects" {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	for name, tc := range map[string]struct {
		token    string
		wantWarn bool
	}{
		"recorded key":   {token: "sk-orq-SCOPED", wantWarn: false},
		"unrecorded key": {token: "sk-orq-OTHER", wantWarn: true},
	} {
		t.Run(name, func(t *testing.T) {
			ws := "acme"
			state := &authState{bearer: tc.token, session: &auth.Session{ActiveWorkspaceKey: &ws}}
			var out strings.Builder
			if !checkSavedKey(&reporter{w: &out}, auth.NewClient(srv.URL), state, &setupOptions{noInput: true}, tc.token) {
				t.Fatalf("a 403 must not refuse the saved key:\n%s", out.String())
			}
			if !verifySetup(&reporter{w: &out}, auth.NewClient(srv.URL), state, &setupOptions{noInput: true}, false) {
				t.Fatalf("a key that answers projects was reported as broken:\n%s", out.String())
			}
			if got := strings.Contains(out.String(), "could not confirm"); got != tc.wantWarn {
				t.Errorf("warned = %v, want %v:\n%s", got, tc.wantWarn, out.String())
			}
		})
	}
}

// A refresh token the server refuses means the stored login is dead. Setup
// signs in again instead of printing "run orq auth login" and stopping.
func TestResolveAuthRelogsInWhenTheRefreshTokenIsRejected(t *testing.T) {
	const token = "eyJhbGciOiJIUzI1NiJ9.eyJleHAiOjQxMDI0NDQ4MDB9.sig"
	var starts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/cli/device/start"):
			starts.Add(1)
			fmt.Fprint(w, `{"device_code":"device","user_code":"ABCD-EFGH","verification_uri":"https://login.example",`+
				`"verification_uri_complete":"https://login.example/device","expires_in":60,"interval":0}`)
		case strings.HasSuffix(r.URL.Path, "/cli/device/token"):
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"fresh","expires_in":3600}`, token)
		case r.URL.Path == auth.ProfileRPCPath:
			fmt.Fprint(w, `{"profile":{"id":"user","email":"agent@example.com","display_name":"Agent",`+
				`"workspaces":[{"key":"acme","name":"Acme"}],"preferences":{"active_workspace":"acme"}}}`)
		case strings.HasSuffix(r.URL.Path, "/access-token"):
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "stale") {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"message":"Invalid refresh token!"}`)
				return
			}
			fmt.Fprintf(w, `{"access_token":%q}`, token)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("HOME", t.TempDir())
	for _, name := range APIKeyEnvVars {
		t.Setenv(name, "")
	}
	previousCreds := bartolocli.Creds
	bartolocli.Creds = newTestCreds(t)
	t.Cleanup(func() { bartolocli.Creds = previousCreds })
	previousServer, previousSource := auth.Server(), auth.ServerSource()
	auth.SetServer(srv.URL, "flag")
	t.Cleanup(func() { auth.SetServer(previousServer, previousSource) })
	previousOpen := openBrowserFn
	openBrowserFn = func(string) bool { return true }
	t.Cleanup(func() { openBrowserFn = previousOpen })

	urls := auth.ResolveURLs(srv.URL)
	if err := auth.SaveSession(&auth.Session{
		Version: 1, APIBaseURL: urls.APIBaseURL, V1BaseURL: urls.V1BaseURL, AuthBaseURL: urls.AuthBaseURL, ProfileBaseURL: urls.ProfileBaseURL,
		RefreshToken: "stale", BootstrapToken: auth.StoredAccessToken{Token: "bootstrap", ExpiresAt: "2099-01-01T00:00:00Z"},
		WorkspaceTokens: map[string]auth.StoredAccessToken{},
		User:            &auth.SessionUser{ID: "user", Email: "agent@example.com"},
		Workspaces:      []map[string]any{{"key": "acme", "name": "Acme"}},
	}); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	state, err := resolveAuth(context.Background(), &reporter{w: &out}, &setupOptions{noInput: true})
	if err != nil {
		t.Fatalf("resolveAuth: %v\n%s", err, out.String())
	}
	if starts.Load() != 1 || state.bearer != token {
		t.Fatalf("device login starts = %d, state = %+v\n%s", starts.Load(), state, out.String())
	}
	if !strings.Contains(out.String(), "signing in again") {
		t.Errorf("relogin was not announced:\n%s", out.String())
	}
}

func TestLoginStepErrorNamesTheFailedStep(t *testing.T) {
	denied := &auth.APIError{Status: http.StatusForbidden, Msg: "You are not authorized to access this resource."}
	got := loginStepError("reading your profile", denied)
	for _, want := range []string{"browser approval succeeded", "reading your profile", "HTTP 403", "not a workspace-membership problem", "this is not a workspace-membership problem"} {
		if !strings.Contains(got.Error(), want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if !errors.Is(got, denied) {
		t.Error("wrapped error must keep the APIError")
	}
	other := errors.New("dial tcp: timeout")
	if loginStepError("reading your profile", other) != other {
		t.Error("non-auth errors pass through untouched")
	}
}

// seedMarkerOnlyProfile makes "work" a profile whose key was moved to a secure
// store (marker only) and puts it in force. Under go test secure stores are off,
// so the key always reads as unreadable.
func seedMarkerOnlyProfile(t *testing.T) {
	t.Helper()
	bartolocli.Creds.SetProfile("work", map[string]string{"type": "apikey", "api_key_store": "macOS Keychain"})
	viper.Set("profile", "work")
}

func TestSaveAPIKeyProfileDropsStaleStoreMarker(t *testing.T) {
	credsHarness(t)
	seedMarkerOnlyProfile(t)
	if err := saveAPIKeyProfile("sk-orq-new"); err != nil {
		t.Fatal(err)
	}
	if got := bartolocli.GetProfile()["api_key"]; got != "sk-orq-new" {
		t.Errorf("api_key = %q, want the new key", got)
	}
	if _, ok := bartolocli.Creds.GetStringMapString("profiles.work")["api_key_store"]; ok {
		t.Errorf("stale api_key_store marker survived: %v", bartolocli.Creds.GetStringMapString("profiles.work"))
	}
	if err := bartolocli.ProfileKeyUnreadable("work"); err != nil {
		t.Errorf("profile still reads as unreadable: %v", err)
	}
}

func TestResolveAuthReportsUnreadableProfileStore(t *testing.T) {
	credsHarness(t)
	seedMarkerOnlyProfile(t)
	_, err := resolveAuth(context.Background(), &reporter{w: io.Discard}, &setupOptions{})
	if err == nil {
		t.Fatal("want an error for an unreadable profile store")
	}
	for _, want := range []string{"macOS Keychain", "still stored"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "auth profile add") {
		t.Errorf("error tells the user to re-add the profile: %v", err)
	}
}

func TestUnreadableProfileStoreRemedyFitsTheCause(t *testing.T) {
	for _, tc := range []struct{ store, want, not string }{
		{store: "", want: "make that store readable", not: "unset"},
		{store: "file", want: "unset ORQ_CREDENTIAL_STORE", not: "unlock"},
	} {
		t.Run("store="+tc.store, func(t *testing.T) {
			credsHarness(t)
			seedMarkerOnlyProfile(t)
			t.Setenv(auth.CredentialStoreEnv, tc.store)
			key, err := auth.ProfileAPIKey()
			if key != "" || err == nil {
				t.Fatalf("ProfileAPIKey = %q, %v; want an unreadable-store error", key, err)
			}
			if msg := err.Error(); !strings.Contains(msg, tc.want) || strings.Contains(msg, tc.not) {
				t.Errorf("error = %q, want %q and not %q", msg, tc.want, tc.not)
			}
		})
	}
}

func TestDurableCredentialReportsUnreadableProfileStore(t *testing.T) {
	credsHarness(t)
	seedMarkerOnlyProfile(t)
	// connect must not call a stored key missing and offer to set up a new one.
	if cred, err := durableCredential(&setupOptions{}); err == nil || !strings.Contains(err.Error(), "still stored") {
		t.Fatalf("durableCredential = %+v, %v; want the unreadable-store error", cred, err)
	}
}
