package commands

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
)

const testRouter = "https://api.orq.ai/v3/router"

func anthropicModels() []auth.RouterModel {
	return []auth.RouterModel{{ModelID: "claude-sonnet-5-5", Provider: "anthropic"}}
}

func writeSettings(t *testing.T, path string, cfg map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func settingsEnv(t *testing.T, path string) map[string]any {
	t.Helper()
	cfg, err := readJSONConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	env, _ := cfg["env"].(map[string]any)
	return env
}

func TestClaudeGatewayWorkspaceWriteAndRestore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeSettings(t, path, map[string]any{
		"model": "opus",
		"env":   map[string]any{"ANTHROPIC_BASE_URL": "https://mine.example", "KEEP": "1", "ENABLE_TOOL_SEARCH": "false"},
	})

	if _, err := writeClaudeGateway(path, testRouter, "orq-key-1", anthropicModels(), ""); err != nil {
		t.Fatalf("write: %v", err)
	}
	env := settingsEnv(t, path)
	if env["ANTHROPIC_BASE_URL"] != launch.DefaultClaudeGatewayURL || env["ANTHROPIC_AUTH_TOKEN"] != "orq-key-1" || env["ANTHROPIC_API_KEY"] != "" {
		t.Fatalf("route not written: %v", env)
	}
	if env["ENABLE_TOOL_SEARCH"] != "false" {
		t.Fatalf("a user's ENABLE_TOOL_SEARCH must win, got %v", env["ENABLE_TOOL_SEARCH"])
	}
	if _, ok := env[launch.ClaudeHeadersEnv]; ok {
		t.Fatalf("workspace billing must not write custom headers")
	}
	if !claudeGatewayPresent(path) || claudeGatewayKey(path) != "orq-key-1" {
		t.Fatalf("read side disagrees: present=%v key=%q", claudeGatewayPresent(path), claudeGatewayKey(path))
	}

	changed, err := removeClaudeGateway(path)
	if err != nil || !changed {
		t.Fatalf("remove: changed=%v err=%v", changed, err)
	}
	env = settingsEnv(t, path)
	want := map[string]any{"ANTHROPIC_BASE_URL": "https://mine.example", "KEEP": "1", "ENABLE_TOOL_SEARCH": "false"}
	if len(env) != len(want) {
		t.Fatalf("restore left %v, want %v", env, want)
	}
	for k, v := range want {
		if env[k] != v {
			t.Fatalf("restore left %s=%v, want %v", k, env[k], v)
		}
	}
	if _, err := os.Stat(launch.ClaudeSettingsGatewayOwnershipPath(path)); !os.IsNotExist(err) {
		t.Fatalf("ownership record outlived disconnect: %v", err)
	}
	if claudeGatewayPresent(path) {
		t.Fatal("still reported present after disconnect")
	}
}

func TestClaudeGatewaySubscriptionKeepsLoginAndUserHeaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeSettings(t, path, map[string]any{"env": map[string]any{launch.ClaudeHeadersEnv: "x-team: research"}})

	// Workspace first, then a switch to the subscription: the switch must blank
	// the token rather than leave the workspace key as the bearer.
	if _, err := writeClaudeGateway(path, testRouter, "orq-key-1", anthropicModels(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := writeClaudeGatewaySubscription(path, testRouter, "orq-key-1", anthropicModels(), ""); err != nil {
		t.Fatalf("subscription write: %v", err)
	}
	env := settingsEnv(t, path)
	if env["ANTHROPIC_AUTH_TOKEN"] != "" {
		t.Fatalf("subscription must leave Claude on its own login, token=%v", env["ANTHROPIC_AUTH_TOKEN"])
	}
	headers, _ := env[launch.ClaudeHeadersEnv].(string)
	if headers != "x-team: research\nx-orq-api-key: orq-key-1" {
		t.Fatalf("headers = %q", headers)
	}
	if strings.Count(headers, "orq-key-1") != 1 {
		t.Fatalf("key written more than once: %q", headers)
	}
	if claudeGatewayKey(path) != "orq-key-1" {
		t.Fatalf("key not readable from header: %q", claudeGatewayKey(path))
	}

	// And back: the header is released to the user's own value.
	if _, err := writeClaudeGateway(path, testRouter, "orq-key-1", anthropicModels(), ""); err != nil {
		t.Fatal(err)
	}
	if got := settingsEnv(t, path)[launch.ClaudeHeadersEnv]; got != "x-team: research" {
		t.Fatalf("switching back left headers %q", got)
	}

	if _, err := removeClaudeGateway(path); err != nil {
		t.Fatal(err)
	}
	env = settingsEnv(t, path)
	if env[launch.ClaudeHeadersEnv] != "x-team: research" || len(env) != 1 {
		t.Fatalf("restore left %v", env)
	}
}

func TestClaudeGatewayRefusesEditedKeyAndLeavesItOnDisconnect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if _, err := writeClaudeGateway(path, testRouter, "orq-key-1", anthropicModels(), ""); err != nil {
		t.Fatal(err)
	}
	cfg, _ := readJSONConfig(path)
	cfg["env"].(map[string]any)["ANTHROPIC_BASE_URL"] = "https://edited.example"
	if err := writeJSONConfig(path, cfg); err != nil {
		t.Fatal(err)
	}

	_, err := writeClaudeGateway(path, testRouter, "orq-key-2", anthropicModels(), "")
	if err == nil || !strings.Contains(err.Error(), "ANTHROPIC_BASE_URL") {
		t.Fatalf("rewrite over a user edit should refuse, got %v", err)
	}
	if _, err := removeClaudeGateway(path); err != nil {
		t.Fatal(err)
	}
	env := settingsEnv(t, path)
	if env["ANTHROPIC_BASE_URL"] != "https://edited.example" {
		t.Fatalf("disconnect clobbered the user's edit: %v", env)
	}
	if _, ok := env["ANTHROPIC_AUTH_TOKEN"]; ok {
		t.Fatalf("the unedited token should be removed: %v", env)
	}
}

func TestClaudeGatewayConflicts(t *testing.T) {
	cases := map[string]struct {
		cfg          map[string]any
		subscription bool
		want         string
	}{
		"bedrock switch": {map[string]any{"env": map[string]any{"CLAUDE_CODE_USE_BEDROCK": "1"}}, false, "CLAUDE_CODE_USE_BEDROCK"},
		"api key helper": {map[string]any{"apiKeyHelper": "/bin/key"}, false, "apiKeyHelper"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			writeSettings(t, path, tc.cfg)
			_, err := writeClaudeGatewaySettings(path, testRouter, "k", tc.subscription)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error naming %s, got %v", tc.want, err)
			}
			if _, statErr := os.Stat(launch.ClaudeSettingsGatewayOwnershipPath(path)); !os.IsNotExist(statErr) {
				t.Fatal("a refused write left an ownership record")
			}
		})
	}
	// The subscription bearer is Claude's own login, so a helper does not compete with it.
	path := filepath.Join(t.TempDir(), "settings.json")
	writeSettings(t, path, map[string]any{"apiKeyHelper": "/bin/key"})
	if _, err := writeClaudeGatewaySettings(path, testRouter, "k", true); err != nil {
		t.Fatalf("subscription with apiKeyHelper: %v", err)
	}
}

func TestClaudeGatewaySubscriptionNeedsAnthropicModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	_, err := writeClaudeGatewaySubscription(path, testRouter, "k", []auth.RouterModel{{ModelID: "gpt-5", Provider: "openai"}}, "")
	if err == nil || !strings.Contains(err.Error(), "anthropic/") {
		t.Fatalf("got %v", err)
	}
}

func TestClaudeGatewayFollowsSelfHostedBase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if _, err := writeClaudeGateway(path, "https://orq.internal.example/v3/router", "k", anthropicModels(), ""); err != nil {
		t.Fatal(err)
	}
	if got := settingsEnv(t, path)["ANTHROPIC_BASE_URL"]; got != "https://orq.internal.example/v3/anthropic" {
		t.Fatalf("base = %v", got)
	}
}

func TestResolveConnectCaps(t *testing.T) {
	sel := func(include, exclude []string) *capabilitySelection {
		s := &capabilitySelection{include: map[string]*bool{}, exclude: map[string]*bool{}}
		for _, c := range connectCapabilities {
			in, ex := slices.Contains(include, c), slices.Contains(exclude, c)
			s.include[c], s.exclude[c] = &in, &ex
		}
		return s
	}
	cases := []struct {
		name               string
		positional         []string
		include, exclude   []string
		want               []string
		explicit, wantsErr bool
	}{
		{name: "nothing said", want: connectCapabilities},
		{name: "only exclusions", exclude: []string{capCapture}, want: []string{capGateway, capSkills, capMCP}, explicit: true},
		{name: "ticket example", include: []string{capGateway, capMCP}, exclude: []string{capCapture}, want: []string{capGateway, capMCP}, explicit: true},
		{name: "positional and flag", positional: []string{capSkills}, include: []string{capMCP}, want: []string{capSkills, capMCP}, explicit: true},
		{name: "both ways", include: []string{capCapture}, exclude: []string{capCapture}, wantsErr: true},
		{name: "positional excluded", positional: []string{capMCP}, exclude: []string{capMCP}, wantsErr: true},
		{name: "everything excluded", exclude: connectCapabilities, wantsErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, explicit, err := resolveConnectCaps(tc.positional, sel(tc.include, tc.exclude))
			if tc.wantsErr {
				if err == nil {
					t.Fatalf("want an error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) || explicit != tc.explicit {
				t.Fatalf("got %v explicit=%v, want %v explicit=%v", got, explicit, tc.want, tc.explicit)
			}
		})
	}
}

func TestConnectMenuLeavesClaudeGatewayUntickedAndAsksWhoPays(t *testing.T) {
	var offered, ticked []string
	opts := &setupOptions{
		pickCapsFn: func(_ string, options, defaults []string) ([]string, error) {
			offered, ticked = options, defaults
			return []string{capabilityLabels()[capGateway], capabilityLabels()[capMCP]}, nil
		},
		chooseFn: func(_ string, options []string) int { return 1 },
	}
	caps, err := promptConnectCapabilities(newReporter(true), opts, []string{"claude"})
	if err != nil {
		t.Fatal(err)
	}
	labels := capabilityLabels()
	if !slices.Contains(offered, labels[capGateway]) {
		t.Fatalf("claude's gateway should be offered: %v", offered)
	}
	if slices.Contains(ticked, labels[capGateway]) || !slices.Contains(ticked, labels[capMCP]) {
		t.Fatalf("defaults = %v: gateway must start unticked for claude, the rest ticked", ticked)
	}
	if !slices.Equal(caps, []string{capGateway, capMCP}) || !opts.gatewayExplicit || !opts.subscription {
		t.Fatalf("caps=%v explicit=%v subscription=%v", caps, opts.gatewayExplicit, opts.subscription)
	}
}

func TestConnectMenuTicksGatewayForProviderAgents(t *testing.T) {
	var ticked []string
	opts := &setupOptions{pickCapsFn: func(_ string, _, defaults []string) ([]string, error) {
		ticked = defaults
		return nil, nil
	}}
	if _, err := promptConnectCapabilities(newReporter(true), opts, []string{"claude", "opencode"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ticked, capabilityLabels()[capGateway]) {
		t.Fatalf("with a non-opt-in agent selected the gateway should start ticked: %v", ticked)
	}
}

// With codex in the set the gateway box starts ticked, so it cannot be Claude's
// opt-in: Claude gets its own question, and a no leaves Claude out of both the
// wire and the billing question.
func TestConnectMenuAsksSeparatelyAboutClaudeInAMixedSet(t *testing.T) {
	var asked []string
	var billing []string
	opts := &setupOptions{
		agentsChosen: true,
		pickCapsFn: func(_ string, _, defaults []string) ([]string, error) {
			return defaults, nil // just press enter
		},
		confirmFn: func(message string, def bool) bool {
			asked = append(asked, message)
			if def {
				t.Errorf("the Claude question must default to no: %q", message)
			}
			return false
		},
		chooseFn: func(_ string, options []string) int {
			billing = options
			return 0
		},
	}
	caps, err := promptConnectCapabilities(newReporter(true), opts, []string{"claude", "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasCap(caps, capGateway) || len(asked) != 1 || !strings.Contains(asked[0], "Claude Code") {
		t.Fatalf("caps=%v asked=%v", caps, asked)
	}
	claude, _ := lookupAgent("claude")
	codex, _ := lookupAgent("codex")
	if !gatewayOptedOut(claude, opts) || gatewayOptedOut(codex, opts) {
		t.Fatalf("after a no, claude must be skipped and codex wired")
	}
	if len(billing) == 0 || strings.Contains(strings.Join(billing, " "), "Claude") {
		t.Fatalf("billing question should only name ChatGPT now: %v", billing)
	}
}

// unrecordedRoute is an orq route in settings.json with no ownership record
// beside it: the state a lost record, or a route written before records
// existed, leaves behind.
func unrecordedRoute(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	writeSettings(t, path, map[string]any{"env": map[string]any{
		"ANTHROPIC_BASE_URL":    launch.DefaultClaudeGatewayURL,
		launch.ClaudeHeadersEnv: "x-team: research\nx-orq-api-key: orq-key-0",
		"KEEP":                  "1",
	}})
	return path
}

func TestClaudeGatewayUnrecordedRouteIsReportedAndRemoved(t *testing.T) {
	path := unrecordedRoute(t)
	if !claudeGatewayPresent(path) {
		t.Fatal("a route Claude obeys was reported absent because its record is missing")
	}
	if w := claudeGatewayWarning(path); !strings.Contains(w, "no record") {
		t.Fatalf("warning = %q, want it to name the missing record", w)
	}
	changed, err := removeClaudeGateway(path)
	if err != nil || !changed {
		t.Fatalf("remove: changed=%v err=%v", changed, err)
	}
	env := settingsEnv(t, path)
	if len(env) != 2 || env["KEEP"] != "1" || env[launch.ClaudeHeadersEnv] != "x-team: research" {
		t.Fatalf("remove left %v, want only the user's own keys", env)
	}
	if claudeGatewayPresent(path) {
		t.Fatal("route still in force after disconnect")
	}
}

// Connecting over an unrecorded route must not record it as the original, or
// disconnect puts the route straight back.
func TestClaudeGatewayConnectOverUnrecordedRouteDisconnectsClean(t *testing.T) {
	path := unrecordedRoute(t)
	if _, err := writeClaudeGatewaySubscription(path, testRouter, "orq-key-1", anthropicModels(), ""); err != nil {
		t.Fatal(err)
	}
	if w := claudeGatewayWarning(path); w != "" {
		t.Fatalf("freshly connected route warns: %q", w)
	}
	if _, err := removeClaudeGateway(path); err != nil {
		t.Fatal(err)
	}
	env := settingsEnv(t, path)
	if len(env) != 2 || env["KEEP"] != "1" || env[launch.ClaudeHeadersEnv] != "x-team: research" {
		t.Fatalf("disconnect left %v", env)
	}
}

// A record written before this fix can hold an orq route as the original.
func TestClaudeGatewayDisconnectNeverRestoresAnOrqRoute(t *testing.T) {
	path := unrecordedRoute(t)
	if _, err := writeClaudeGatewaySubscription(path, testRouter, "orq-key-1", anthropicModels(), ""); err != nil {
		t.Fatal(err)
	}
	o, err := launch.ReadClaudeGatewayOwnership(path)
	if err != nil {
		t.Fatal(err)
	}
	o.Original["ANTHROPIC_BASE_URL"] = json.RawMessage(`"` + launch.DefaultClaudeGatewayURL + `"`)
	o.Original[launch.ClaudeHeadersEnv] = json.RawMessage(`"x-orq-api-key: orq-key-0"`)
	if err := launch.WriteClaudeGatewayOwnership(path, o); err != nil {
		t.Fatal(err)
	}
	if _, err := removeClaudeGateway(path); err != nil {
		t.Fatal(err)
	}
	if claudeGatewayPresent(path) {
		t.Fatalf("disconnect restored an orq route: %v", settingsEnv(t, path))
	}
}

func TestClaudeGatewayChangedRouteWarnsAndIsRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if _, err := writeClaudeGateway(path, testRouter, "orq-key-1", anthropicModels(), ""); err != nil {
		t.Fatal(err)
	}
	cfg, _ := readJSONConfig(path)
	cfg["env"].(map[string]any)["ANTHROPIC_BASE_URL"] = "https://staging.orq.example/v3/anthropic"
	if err := writeJSONConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	if w := claudeGatewayWarning(path); !strings.Contains(w, "ANTHROPIC_BASE_URL changed") {
		t.Fatalf("warning = %q", w)
	}
	if _, err := removeClaudeGateway(path); err != nil {
		t.Fatal(err)
	}
	if env := settingsEnv(t, path); claudeGatewayPresent(path) || env["ANTHROPIC_AUTH_TOKEN"] != nil {
		t.Fatalf("route or its bearer survived disconnect: %v", env)
	}
}

func TestConnectStatusReportsUnrecordedClaudeRoute(t *testing.T) {
	home := connectStatusHarness(t)
	dir := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, filepath.Join(dir, "settings.json"), map[string]any{"env": map[string]any{
		"ANTHROPIC_BASE_URL": launch.DefaultClaudeGatewayURL, launch.ClaudeHeadersEnv: "x-orq-api-key: k",
	}})
	got := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"--status", "claude", "gateway"})
		if err := c.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(got, "nothing wired") || strings.Contains(got, "not wired") {
		t.Fatalf("status denies a route Claude obeys:\n%s", got)
	}
	if !strings.Contains(got, "no record") {
		t.Fatalf("status does not explain the missing record:\n%s", got)
	}
}

// A run that never named the gateway rewrites a wired route in place; it must
// keep the subscription billing on disk rather than move it to the workspace.
func TestBareConnectKeepsClaudeSubscriptionBilling(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	resetSetupMemos(t)
	codingModelsFetched, cachedCodingModels = true, anthropicModels()
	path := filepath.Join(dir, "settings.json")
	writeSettings(t, path, map[string]any{"env": map[string]any{
		"ANTHROPIC_BASE_URL": launch.DefaultClaudeGatewayURL, launch.ClaudeHeadersEnv: "x-orq-api-key: old",
	}})
	spec, _ := lookupAgent("claude")
	var res agentResult
	writeAgentProvider(&reporter{w: io.Discard}, auth.NewClient("https://api.orq.ai"), &authState{bearer: "orq-key-1", durableKey: true}, &setupOptions{}, spec, &res)
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	env := settingsEnv(t, path)
	if env["ANTHROPIC_AUTH_TOKEN"] != "" || env[launch.ClaudeHeadersEnv] != "x-orq-api-key: orq-key-1" {
		t.Fatalf("bare connect moved the subscription route to workspace billing: %v", env)
	}
}

// A route that is orq's only by its header runs through the user's own proxy:
// disconnect drops the orq key and leaves the proxy and its bearer alone.
func TestClaudeGatewayDisconnectKeepsUserProxy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeSettings(t, path, map[string]any{"env": map[string]any{
		"ANTHROPIC_BASE_URL":    "https://proxy.example.com",
		"ANTHROPIC_AUTH_TOKEN":  "proxy-token",
		launch.ClaudeHeadersEnv: "x-orq-api-key: orq-key-0",
	}})
	if _, err := removeClaudeGateway(path); err != nil {
		t.Fatal(err)
	}
	env := settingsEnv(t, path)
	if len(env) != 2 || env["ANTHROPIC_BASE_URL"] != "https://proxy.example.com" || env["ANTHROPIC_AUTH_TOKEN"] != "proxy-token" {
		t.Fatalf("disconnect left %v, want the user's proxy and bearer only", env)
	}
}

func TestClaudeBaseURLOverride(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(root, "managed")
	user := filepath.Join(root, "home", "settings.json")
	repo := filepath.Join(root, "repo")
	dir := filepath.Join(repo, "sub")
	for _, d := range []string{filepath.Join(repo, ".git"), filepath.Join(dir, ".claude"), filepath.Join(repo, ".claude"), filepath.Join(managed, "managed-settings.d"), filepath.Dir(user)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	base := func(p, v string) {
		writeSettings(t, p, map[string]any{"env": map[string]any{"ANTHROPIC_BASE_URL": v}})
	}
	noShell := func(string) string { return "" }
	shell := func(k string) string {
		if k == "ANTHROPIC_BASE_URL" {
			return "https://shell.example.com"
		}
		return ""
	}
	check := func(name, wantSource, wantBase string, getenv func(string) string) {
		t.Helper()
		source, got := claudeBaseURLOverride(user, dir, managed, getenv)
		if source != wantSource || got != wantBase {
			t.Fatalf("%s: got (%q, %q), want (%q, %q)", name, source, got, wantSource, wantBase)
		}
	}

	check("no user base, shell sets it", "the shell's ANTHROPIC_BASE_URL", "https://shell.example.com", shell)
	base(user, launch.DefaultClaudeGatewayURL)
	check("user file beats the shell", "", "", shell)
	shared := filepath.Join(dir, ".claude", "settings.json")
	base(shared, launch.DefaultClaudeGatewayURL+"/")
	check("same value elsewhere is no override", "", "", noShell)
	base(shared, "https://team.example.com")
	check("shared project", shared, "https://team.example.com", noShell)
	local := filepath.Join(dir, ".claude", "settings.local.json")
	base(local, "https://local.example.com")
	check("local beats shared", local, "https://local.example.com", noShell)
	rootLocal := filepath.Join(repo, ".claude", "settings.local.json")
	base(rootLocal, "https://root.example.com")
	check("git root local beats the start directory's", rootLocal, "https://root.example.com", noShell)
	base(filepath.Join(managed, "managed-settings.json"), "https://managed-base.example.com")
	check("managed beats all", filepath.Join(managed, "managed-settings.json"), "https://managed-base.example.com", noShell)
	base(filepath.Join(managed, "managed-settings.d", "10-proxy.json"), "https://ten.example.com")
	later := filepath.Join(managed, "managed-settings.d", "20-proxy.json")
	base(later, "https://twenty.example.com")
	check("the last drop-in beats earlier ones and the base file", later, "https://twenty.example.com", noShell)
}

// An override with orq on neither side is the user's own business.
func TestClaudeBaseURLOverrideWarnsOnlyWhenOrqIsInvolved(t *testing.T) {
	home := t.TempDir()
	user := filepath.Join(home, "settings.json")
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := claudeManagedDir
	claudeManagedDir = filepath.Join(home, "managed")
	t.Cleanup(func() { claudeManagedDir = saved })
	t.Chdir(project)
	t.Setenv("ANTHROPIC_BASE_URL", "")
	writeSettings(t, filepath.Join(project, ".claude", "settings.json"), map[string]any{"env": map[string]any{"ANTHROPIC_BASE_URL": "https://proxy.example.com"}})
	if w := claudeBaseURLOverrideWarning(user); w != "" {
		t.Fatalf("warned with no orq route on either side: %q", w)
	}
	writeSettings(t, user, map[string]any{"env": map[string]any{"ANTHROPIC_BASE_URL": launch.DefaultClaudeGatewayURL}})
	if w := claudeBaseURLOverrideWarning(user); !strings.Contains(w, "instead of the orq route") {
		t.Fatalf("override of a wired route: warning = %q", w)
	}
}

func TestConnectStatusWarnsOnProjectBaseURLOverride(t *testing.T) {
	home := connectStatusHarness(t)
	dir := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	saved := claudeManagedDir
	claudeManagedDir = filepath.Join(home, "managed")
	t.Cleanup(func() { claudeManagedDir = saved })
	project := t.TempDir()
	for _, d := range []string{dir, filepath.Join(project, ".claude")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeSettings(t, filepath.Join(project, ".claude", "settings.json"), map[string]any{"env": map[string]any{
		"ANTHROPIC_BASE_URL": launch.DefaultClaudeGatewayURL,
	}})
	t.Chdir(project)
	got := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs([]string{"--status", "claude", "gateway"})
		if err := c.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(got, "routes through orq") || !strings.Contains(got, filepath.Join(".claude", "settings.json")) {
		t.Fatalf("status hides the project file that routes Claude:\n%s", got)
	}
}
