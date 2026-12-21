package launch

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func openCodeCtx(flags GatewayFlags, version string, probeErr error) *AgentContext {
	flags.Model = "openai/gpt-5-mini"
	return &AgentContext{
		Creds:  &Credentials{APIKey: "orq-key", APIBaseURL: DefaultGatewayAPIBaseURL, Kind: CredentialAPIKey},
		Getenv: env(nil),
		Flags:  flags,
		Fetch:  fetcherOf("openai/gpt-5-mini"),
		ExecProbe: func(string, ...string) (string, error) {
			return version, probeErr
		},
		HomeDir: func() (string, error) { return "", errors.New("no home in tests") },
	}
}

func resolveOpenCodeLaunch(t *testing.T, agent AgentDef, ctx *AgentContext) (*LaunchPlan, map[string]any) {
	t.Helper()
	plan, err := agent.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if plan.Cleanup != nil {
			plan.Cleanup()
		}
	})
	var config map[string]any
	for _, key := range []string{"OPENCODE_CONFIG_CONTENT", "KILO_CONFIG_CONTENT"} {
		if raw, ok := plan.Env[key]; ok {
			if err := json.Unmarshal([]byte(raw), &config); err != nil {
				t.Fatal(err)
			}
		}
	}
	return plan, config
}

func TestOpenCodeLaunchAddsSessionPlugin(t *testing.T) {
	plan, config := resolveOpenCodeLaunch(t, opencodeAgent(), openCodeCtx(GatewayFlags{Trace: true}, "2.4.4\n", nil))
	if !slices.Equal(plan.PreArgs, []string{"--standalone"}) {
		t.Fatalf("PreArgs = %v", plan.PreArgs)
	}
	plugins, _ := config["plugins"].([]any)
	if len(plugins) != 1 {
		t.Fatalf("plugins = %v", config["plugins"])
	}
	dir, _ := plugins[0].(string)
	if _, err := os.Stat(filepath.Join(dir, "index.js")); err != nil {
		t.Fatalf("plugin dir has no index.js: %v", err)
	}
	if plan.Env["ORQ_OTLP_ENDPOINT"] != OTLPEndpoint(DefaultGatewayAPIBaseURL) {
		t.Fatalf("ORQ_OTLP_ENDPOINT = %q", plan.Env["ORQ_OTLP_ENDPOINT"])
	}
	if len(plan.Warnings) != 0 {
		t.Fatalf("warnings = %v", plan.Warnings)
	}
	plan.Cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("cleanup left %s behind", dir)
	}
}

func TestOpenCodeLaunchSetsActiveProfile(t *testing.T) {
	plan, _ := resolveOpenCodeLaunch(t, opencodeAgent(), openCodeCtx(GatewayFlags{Trace: true}, "2.4.4", nil))
	if _, set := plan.Env["ORQ_ACTIVE_PROFILE"]; set {
		t.Fatalf("no profile: ORQ_ACTIVE_PROFILE = %q, want unset", plan.Env["ORQ_ACTIVE_PROFILE"])
	}
	ctx := openCodeCtx(GatewayFlags{Trace: true}, "2.4.4", nil)
	ctx.Creds.Profile = "work"
	plan, _ = resolveOpenCodeLaunch(t, opencodeAgent(), ctx)
	if plan.Env["ORQ_ACTIVE_PROFILE"] != "work" {
		t.Fatalf("ORQ_ACTIVE_PROFILE = %q, want work", plan.Env["ORQ_ACTIVE_PROFILE"])
	}
}

func TestOpenCodeLaunchSkipsCopyWhenConnectOwnsTheEntry(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, ".config", "opencode")
	pluginDir := filepath.Join(configDir, "orq", "orq-trace-opencode")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "opencode.json")
	config := `{"plugins":[{"package":"` + pluginDir + `","options":{"endpoint":"https://api.orq.ai/v2/otel"}}]}`
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	sidecar := `{"version":1,"plugin_dir":"` + pluginDir + `","entry":true}`
	if err := os.WriteFile(configPath+".orq-session-plugin.json", []byte(sidecar), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := openCodeCtx(GatewayFlags{Trace: true}, "2.4.4", nil)
	ctx.HomeDir = func() (string, error) { return home, nil }
	plan, launchConfig := resolveOpenCodeLaunch(t, opencodeAgent(), ctx)
	if _, ok := launchConfig["plugins"]; ok {
		t.Fatalf("plugins should be absent when connect owns the entry: %v", launchConfig["plugins"])
	}
	if plan.Env["ORQ_OTLP_ENDPOINT"] != OTLPEndpoint(DefaultGatewayAPIBaseURL) {
		t.Fatalf("ORQ_OTLP_ENDPOINT = %q", plan.Env["ORQ_OTLP_ENDPOINT"])
	}

	if err := os.WriteFile(configPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, launchConfig = resolveOpenCodeLaunch(t, opencodeAgent(), ctx)
	if plugins, _ := launchConfig["plugins"].([]any); len(plugins) != 1 {
		t.Fatalf("a sidecar whose entry was removed should not stop the launch copy: %v", launchConfig["plugins"])
	}
}

func TestOpenCodeLaunchSkipsPluginOnV1(t *testing.T) {
	plan, config := resolveOpenCodeLaunch(t, opencodeAgent(), openCodeCtx(GatewayFlags{Trace: true}, "1.19.6", nil))
	if _, ok := config["plugins"]; ok {
		t.Fatalf("plugins should be absent: %v", config["plugins"])
	}
	if len(plan.Warnings) != 1 || plan.Warnings[0] != OpenCodeSessionTooOldWarning("1.19.6") {
		t.Fatalf("warnings = %v", plan.Warnings)
	}
}

func TestOpenCodeLaunchSkipsPluginWhenVersionUnreadable(t *testing.T) {
	cases := map[string]*AgentContext{
		"probe fails": openCodeCtx(GatewayFlags{Trace: true}, "", errors.New("not found")),
		"no semver":   openCodeCtx(GatewayFlags{Trace: true}, "dev", nil),
	}
	for name, ctx := range cases {
		plan, config := resolveOpenCodeLaunch(t, opencodeAgent(), ctx)
		if _, ok := config["plugins"]; ok {
			t.Fatalf("%s: plugins should be absent", name)
		}
		if len(plan.Warnings) != 1 || plan.Warnings[0] != OpenCodeVersionUnreadableWarning {
			t.Fatalf("%s: warnings = %v", name, plan.Warnings)
		}
	}
}

func TestOpenCodeServerSelection(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		args          []string
		standalone    bool
	}{
		{"v1", "1.17.18", nil, false},
		{"v2 before capture support", "2.0.0", nil, true},
		{"v2 run", "opencode v2.5.1", []string{"run", "hello"}, true},
		{"completions", "2.5.1", []string{"--completions", "bash", "serve"}, false},
		{"inline completions", "2.5.1", []string{"--completions=bash", "run"}, false},
		{"serve", "2.5.1", []string{"serve", "--help"}, false},
		{"global option before serve", "2.5.1", []string{"--log-level", "debug", "serve"}, false},
		{"upgrade alias", "2.5.1", []string{"update"}, false},
		{"run prompt named serve", "2.5.1", []string{"run", "serve"}, true},
		{"tui prompt", "2.5.1", []string{"--prompt", "serve"}, true},
		{"explicit standalone", "2.5.1", []string{"--standalone", "run"}, false},
		{"explicit server", "2.5.1", []string{"--server", "http://localhost:4096"}, false},
		{"inline server", "2.5.1", []string{"--server=http://localhost:4096"}, false},
		{"literal prompt", "2.5.1", []string{"run", "--", "--server"}, true},
		{"unknown", "dev", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := openCodeCtx(GatewayFlags{}, tc.version, nil)
			ctx.Passthrough = tc.args
			plan, _ := resolveOpenCodeLaunch(t, opencodeAgent(), ctx)
			var want []string
			if tc.standalone {
				want = []string{"--standalone"}
			}
			if !slices.Equal(plan.PreArgs, want) {
				t.Fatalf("PreArgs = %v, want %v", plan.PreArgs, want)
			}
			if (len(plan.Warnings) > 0) != (tc.version == "dev") {
				t.Fatalf("warnings = %v", plan.Warnings)
			}
		})
	}
}

func TestOpenCodeLaunchWithCaptureOffDisablesTrace(t *testing.T) {
	probed := false
	ctx := openCodeCtx(GatewayFlags{}, "2.4.4", nil)
	ctx.ExecProbe = func(string, ...string) (string, error) { probed = true; return "2.4.4", nil }
	plan, config := resolveOpenCodeLaunch(t, opencodeAgent(), ctx)
	if _, ok := config["plugins"]; ok || !probed || len(plan.Warnings) != 0 {
		t.Fatalf("capture off: plugins %v, probed %v, warnings %v", config["plugins"], probed, plan.Warnings)
	}
	if plan.Env["ORQ_TRACE_DISABLED"] != "1" {
		t.Fatalf("env = %v", plan.Env)
	}
}

func TestKiloLaunchHasNoSessionPlugin(t *testing.T) {
	probed := false
	ctx := openCodeCtx(GatewayFlags{Trace: true}, "2.4.4", nil)
	ctx.ExecProbe = func(string, ...string) (string, error) { probed = true; return "2.4.4", nil }
	plan, config := resolveOpenCodeLaunch(t, kiloAgent(), ctx)
	if _, ok := config["plugins"]; ok || probed || len(plan.Warnings) != 0 {
		t.Fatalf("kilo: plugins %v, probed %v, warnings %v", config["plugins"], probed, plan.Warnings)
	}
	if _, ok := plan.Env["ORQ_TRACE_DISABLED"]; ok {
		t.Fatalf("kilo should not set ORQ_TRACE_DISABLED: %v", plan.Env)
	}
}

func TestOpenCodeLaunchSendsGitRemote(t *testing.T) {
	remote := "https://github.com/orq-ai/orq-cli"
	for _, agent := range []AgentDef{opencodeAgent(), kiloAgent()} {
		ctx := openCodeCtx(GatewayFlags{Trace: true}, "2.4.4", nil)
		ctx.GitRemote = func() string { return remote }
		_, config := resolveOpenCodeLaunch(t, agent, ctx)
		provider := config["provider"].(map[string]any)["orq"].(map[string]any)
		headers := provider["options"].(map[string]any)["headers"].(map[string]any)
		if headers[gitRemoteHeader] != remote {
			t.Fatalf("%s: headers = %v", agent.Name, headers)
		}
	}
}

func TestOpenCodeSupportsSessionPlugin(t *testing.T) {
	cases := map[string]bool{"2.3.1": true, "v2.4.4": true, "2.3.0": false, "1.19.6": false, "": false, "dev": false}
	for version, want := range cases {
		if got := OpenCodeSupportsSessionPlugin(version); got != want {
			t.Errorf("OpenCodeSupportsSessionPlugin(%q) = %v", version, got)
		}
	}
}

func TestToOpenCodeModel(t *testing.T) {
	if ToOpenCodeModel(IsResponsesModel, "openai/gpt-5-mini") != "orq-openai/openai/gpt-5-mini" {
		t.Fatal("openai should map to responses provider")
	}
	if ToOpenCodeModel(IsResponsesModel, "anthropic/claude-sonnet-4-6") != "orq/anthropic/claude-sonnet-4-6" {
		t.Fatal("non-openai should map to chat provider")
	}
	if ToOpenCodeModel(IsResponsesModel, "orq/anthropic/claude-sonnet-4-6") != "orq/anthropic/claude-sonnet-4-6" {
		t.Fatal("already-prefixed id should normalize first")
	}
}

func TestOpenCodeConfigSplitsProviders(t *testing.T) {
	content, err := BuildOpenCodeConfigContent(
		"https://api.orq.ai/v3/router",
		"openai/gpt-5-mini",
		[]string{"openai/gpt-5-mini", "anthropic/claude-sonnet-4-6"}, nil,
		"",
	)
	if err != nil {
		t.Fatal(err)
	}

	var parsed struct {
		Schema   string `json:"$schema"`
		Provider map[string]struct {
			Npm     string                    `json:"npm"`
			Options map[string]string         `json:"options"`
			Models  map[string]map[string]any `json:"models"`
		} `json:"provider"`
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		t.Fatal(err)
	}

	if parsed.Schema != "https://opencode.ai/config.json" {
		t.Fatalf("schema: %s", parsed.Schema)
	}
	chat := parsed.Provider["orq"]
	if chat.Npm != "@ai-sdk/openai-compatible" ||
		chat.Options["baseURL"] != "https://api.orq.ai/v3/router" ||
		chat.Options["apiKey"] != "{env:ORQ_API_KEY}" {
		t.Fatalf("chat provider: %+v", chat)
	}
	if _, ok := chat.Models["anthropic/claude-sonnet-4-6"]; !ok || len(chat.Models) != 1 {
		t.Fatalf("chat models: %v", chat.Models)
	}
	responses := parsed.Provider["orq-openai"]
	if responses.Npm != "@ai-sdk/openai" {
		t.Fatalf("responses provider: %+v", responses)
	}
	if _, ok := responses.Models["openai/gpt-5-mini"]; !ok || len(responses.Models) != 1 {
		t.Fatalf("responses models: %v", responses.Models)
	}
	if parsed.Model != "orq-openai/openai/gpt-5-mini" {
		t.Fatalf("model: %s", parsed.Model)
	}
}

func TestOpenCodeConfigOmitsEmptyProvider(t *testing.T) {
	content, _ := BuildOpenCodeConfigContent(
		"https://api.orq.ai/v3/router",
		"anthropic/claude-sonnet-4-6",
		[]string{"anthropic/claude-sonnet-4-6"}, nil,
		"",
	)
	if strings.Contains(content, "orq-openai") {
		t.Fatalf("responses provider should be absent: %s", content)
	}
}

func TestOpenCodeResolvePlan(t *testing.T) {
	def := opencodeAgent()
	plan, err := def.Resolve(&AgentContext{
		Creds:  &Credentials{APIKey: "orq-key", APIBaseURL: DefaultGatewayAPIBaseURL, Kind: CredentialAPIKey},
		Getenv: env(nil),
		Flags:  GatewayFlags{},
		Fetch:  fetcherOf("openai/gpt-5-mini"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Env["ORQ_API_KEY"] != "orq-key" {
		t.Fatalf("env: %v", plan.Env)
	}
	config := plan.Env["OPENCODE_CONFIG_CONTENT"]
	if config == "" || strings.Contains(config, "orq-key") {
		t.Fatalf("config missing or leaks key: %s", config)
	}
}

func TestKiloUsesOwnConfigEnvVar(t *testing.T) {
	def := kiloAgent()
	plan, err := def.Resolve(&AgentContext{
		Creds:  &Credentials{APIKey: "orq-key", APIBaseURL: DefaultGatewayAPIBaseURL, Kind: CredentialAPIKey},
		Getenv: env(nil),
		Flags:  GatewayFlags{},
		Fetch:  fetcherOf("openai/gpt-5-mini"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Env["KILO_CONFIG_CONTENT"] == "" {
		t.Fatalf("kilo config env missing: %v", plan.Env)
	}
	if _, present := plan.Env["OPENCODE_CONFIG_CONTENT"]; present {
		t.Fatal("kilo must not set the opencode env var")
	}
}
