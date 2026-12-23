package launch

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const codexTemplateCatalog = `{"models":[{"slug":"gpt-5.4","display_name":"GPT-5.4","base_instructions":"You are Codex.","priority":1000}]}`

func codexCtx(envMap map[string]string, flags GatewayFlags, probe func(string, ...string) (string, error)) *AgentContext {
	return &AgentContext{
		Creds:     &Credentials{APIKey: "orq-key", APIBaseURL: DefaultGatewayAPIBaseURL, Kind: CredentialAPIKey},
		Getenv:    env(envMap),
		Flags:     flags,
		Fetch:     fetcherOf("openai/gpt-5.4"),
		ExecProbe: probe,
	}
}

func okProbe(_ string, _ ...string) (string, error) {
	return "some log line\n" + codexTemplateCatalog, nil
}

func TestCodexOverrideArgs(t *testing.T) {
	got := BuildCodexOverrideArgs("openai/gpt-5.4", "https://api.orq.ai/v3/router", "")
	want := []string{
		"-c", `model="openai/gpt-5.4"`,
		"-c", `model_provider="orq"`,
		"-c", `model_providers.orq.name="Orq AI Gateway"`,
		"-c", `model_providers.orq.base_url="https://api.orq.ai/v3/router"`,
		"-c", `model_providers.orq.env_key="ORQ_API_KEY"`,
		"-c", `model_providers.orq.wire_api="responses"`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}

	got = BuildCodexOverrideArgs("openai/gpt-5.4", "https://api.orq.ai/v3/router", "/tmp/cat.json")
	if got[len(got)-1] != `model_catalog_json="/tmp/cat.json"` {
		t.Fatalf("catalog arg: %v", got[len(got)-1])
	}
}

func TestCodexModelCatalog(t *testing.T) {
	catalogJSON, err := BuildCodexModelCatalog(codexTemplateCatalog, []string{"openai/gpt-5.4", "anthropic/claude-sonnet-4-6"})
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal([]byte(catalogJSON), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Models) != 2 ||
		parsed.Models[0]["slug"] != "openai/gpt-5.4" ||
		parsed.Models[1]["slug"] != "anthropic/claude-sonnet-4-6" {
		t.Fatalf("models: %+v", parsed.Models)
	}
	if parsed.Models[0]["base_instructions"] != "You are Codex." {
		t.Fatalf("template fields not inherited: %+v", parsed.Models[0])
	}
	if parsed.Models[0]["priority"].(float64) <= parsed.Models[1]["priority"].(float64) {
		t.Fatal("priority should decrease")
	}

	if _, err := BuildCodexModelCatalog(`{"models":[]}`, []string{"x"}); err == nil {
		t.Fatal("empty template should error")
	}
}

func TestExtractJSONFromCodexOutput(t *testing.T) {
	got, err := ExtractJSONFromCodexOutput("log\nmore log\n{\"models\":[]}")
	if err != nil || got != `{"models":[]}` {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := ExtractJSONFromCodexOutput("no json here"); err == nil {
		t.Fatal("want error")
	}
}

func TestCodexResolve(t *testing.T) {
	plan, err := resolveCodex(codexCtx(nil, GatewayFlags{}, okProbe))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Cleanup != nil {
		defer plan.Cleanup()
	}
	if plan.Env["ORQ_API_KEY"] != "orq-key" || plan.Env["ORQ_SERVER"] != "https://my.orq.ai" || plan.Env["ORQ_TRACE_DISABLED"] != "1" || len(plan.Env) != 4 {
		t.Fatalf("env: %v", plan.Env)
	}
	joined := strings.Join(plan.PreArgs, " ")
	if !strings.Contains(joined, `model="openai/gpt-5.4"`) || !strings.Contains(joined, "model_catalog_json=") {
		t.Fatalf("preargs: %v", plan.PreArgs)
	}
	if len(plan.TempDirs) != 1 {
		t.Fatalf("tempdirs: %v", plan.TempDirs)
	}
	if _, err := os.Stat(plan.TempDirs[0].HostPath); err != nil {
		t.Fatalf("catalog dir missing: %v", err)
	}
}

func TestCodexResolveCatalogFailureWarns(t *testing.T) {
	plan, err := resolveCodex(codexCtx(nil, GatewayFlags{},
		func(_ string, _ ...string) (string, error) { return "", errors.New("codex missing") }))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plan.Warnings, "\n"), "could not build codex model catalog") {
		t.Fatalf("warnings: %v", plan.Warnings)
	}
	if strings.Contains(strings.Join(plan.PreArgs, " "), "model_catalog_json") {
		t.Fatal("catalog arg must be absent on failure")
	}
}

func TestCodexCleanupRemovesTempDir(t *testing.T) {
	plan, err := resolveCodex(codexCtx(nil, GatewayFlags{}, okProbe))
	if err != nil {
		t.Fatal(err)
	}
	dir := plan.TempDirs[0].HostPath
	plan.Cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("tempdir not removed: %v", err)
	}
}

func TestCodexResolveSubscription(t *testing.T) {
	ctx := codexCtx(nil, GatewayFlags{Subscription: true}, okProbe)
	// The default model is not enabled and a non-OpenAI model comes first:
	// the fallback must still land on an OpenAI one.
	ctx.Fetch = fetcherOf("google-ai/gemini-3.5-flash", "openai/gpt-5.5")
	plan, err := resolveCodex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Cleanup != nil {
		defer plan.Cleanup()
	}
	joined := strings.Join(plan.PreArgs, " ")
	for _, want := range []string{
		`model="openai/gpt-5.5"`,
		`model_providers.orq.requires_openai_auth=true`,
		`model_providers.orq.env_http_headers.x-orq-api-key="ORQ_API_KEY"`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %s in preargs: %v", want, plan.PreArgs)
		}
	}
	if strings.Contains(joined, "env_key") {
		t.Fatalf("subscription mode must not send the orq key as the model credential: %v", plan.PreArgs)
	}

	ctx = codexCtx(nil, GatewayFlags{Subscription: true, Model: "anthropic/claude-sonnet-5"}, okProbe)
	if _, err := resolveCodex(ctx); err == nil || !strings.Contains(err.Error(), "openai/") {
		t.Fatalf("non-OpenAI model under --subscription: err = %v", err)
	} else if strings.Contains(err.Error(), "--chatgpt") {
		t.Fatalf("subscription guard still names the old --chatgpt flag: %v", err)
	} else if !strings.Contains(err.Error(), "--subscription") {
		t.Fatalf("subscription guard does not name --subscription: %v", err)
	}
}

const codexTraceListJSON = `{"installed":[{"pluginId":"orq-trace-codex@orq-marketplace","enabled":true}],"available":[]}`

func codexTraceProbe(version, pluginList string) func(string, ...string) (string, error) {
	return func(_ string, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "--version":
			return version + "\n", nil
		case "plugin list --json":
			return pluginList, nil
		}
		return okProbe("", args...)
	}
}

func codexHomeWith(t *testing.T, config string) map[string]string {
	t.Helper()
	home := t.TempDir()
	if config != "" {
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]string{"CODEX_HOME": home}
}

func resolveCodexTraced(t *testing.T, ctx *AgentContext) *LaunchPlan {
	t.Helper()
	plan, err := resolveCodex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Cleanup != nil {
		t.Cleanup(plan.Cleanup)
	}
	return plan
}

func TestCodexLaunchPassesOTLPEndpoint(t *testing.T) {
	probe := codexTraceProbe("codex-cli 0.173.0", codexTraceListJSON)
	plan := resolveCodexTraced(t, codexCtx(codexHomeWith(t, ""), GatewayFlags{Trace: true, Model: "openai/gpt-5.4"}, probe))
	if got, want := plan.Env["ORQ_OTLP_ENDPOINT"], OTLPEndpoint(DefaultGatewayAPIBaseURL); got == "" || got != want {
		t.Fatalf("ORQ_OTLP_ENDPOINT = %q, want %q", got, want)
	}
	if _, disabled := plan.Env["ORQ_TRACE_DISABLED"]; disabled {
		t.Fatal("capture on must not disable the plugin")
	}

	plan = resolveCodexTraced(t, codexCtx(codexHomeWith(t, ""), GatewayFlags{Model: "openai/gpt-5.4"}, probe))
	if plan.Env["ORQ_TRACE_DISABLED"] != "1" {
		t.Fatalf("capture off should set ORQ_TRACE_DISABLED, env: %v", plan.Env)
	}
	if len(plan.Warnings) != 0 {
		t.Fatalf("capture off should show no plugin warnings, got %v", plan.Warnings)
	}
}

func TestCodexLaunchSetsActiveProfile(t *testing.T) {
	probe := codexTraceProbe("codex-cli 0.173.0", codexTraceListJSON)
	plan := resolveCodexTraced(t, codexCtx(codexHomeWith(t, ""), GatewayFlags{Trace: true, Model: "openai/gpt-5.4"}, probe))
	if _, set := plan.Env["ORQ_ACTIVE_PROFILE"]; set {
		t.Fatalf("no profile: ORQ_ACTIVE_PROFILE = %q, want unset", plan.Env["ORQ_ACTIVE_PROFILE"])
	}
	ctx := codexCtx(codexHomeWith(t, ""), GatewayFlags{Trace: true, Model: "openai/gpt-5.4"}, probe)
	ctx.Creds.Profile = "work"
	plan = resolveCodexTraced(t, ctx)
	if plan.Env["ORQ_ACTIVE_PROFILE"] != "work" {
		t.Fatalf("ORQ_ACTIVE_PROFILE = %q, want work", plan.Env["ORQ_ACTIVE_PROFILE"])
	}
}

func TestCodexLaunchSendsGitRemoteHeader(t *testing.T) {
	probe := codexTraceProbe("codex-cli 0.173.0", codexTraceListJSON)
	ctx := codexCtx(codexHomeWith(t, ""), GatewayFlags{Trace: true, Model: "openai/gpt-5.4"}, probe)
	ctx.GitRemote = func() string { return "https://github.com/orq-ai/orq-cli" }
	plan := resolveCodexTraced(t, ctx)
	want := `model_providers.orq.http_headers.x-git-remote="https://github.com/orq-ai/orq-cli"`
	for i, arg := range plan.PreArgs {
		if arg == want && i > 0 && plan.PreArgs[i-1] == "-c" {
			return
		}
	}
	t.Fatalf("missing %s in %v", want, plan.PreArgs)
}

func TestCodexLaunchWarnsWhenTracePluginUntrusted(t *testing.T) {
	probe := codexTraceProbe("codex-cli 0.173.0", codexTraceListJSON)
	plan := resolveCodexTraced(t, codexCtx(codexHomeWith(t, "[hooks]\n"), GatewayFlags{Trace: true, Model: "openai/gpt-5.4"}, probe))
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "type /hooks") {
		t.Fatalf("want one trust warning, got %v", plan.Warnings)
	}

	trusted := "[hooks.state.\"" + codexTraceTrustKey + "\"]\ntrusted_hash = \"sha256:abc\"\n"
	plan = resolveCodexTraced(t, codexCtx(codexHomeWith(t, trusted), GatewayFlags{Trace: true, Model: "openai/gpt-5.4"}, probe))
	if len(plan.Warnings) != 0 {
		t.Fatalf("trusted plugin should not warn, got %v", plan.Warnings)
	}
}

func TestCodexLaunchWarnsWhenTracePluginDisabled(t *testing.T) {
	disabled := `{"installed":[{"pluginId":"orq-trace-codex@orq-marketplace","enabled":false}]}`
	probe := codexTraceProbe("codex-cli 0.173.0", disabled)
	plan := resolveCodexTraced(t, codexCtx(codexHomeWith(t, ""), GatewayFlags{Trace: true, Model: "openai/gpt-5.4"}, probe))
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "orq connect codex capture") {
		t.Fatalf("want the missing warning for a disabled plugin, got %v", plan.Warnings)
	}
}

func TestCodexLaunchWarnsOnOldCodex(t *testing.T) {
	probe := codexTraceProbe("codex-cli 0.147.0", `{"installed":[]}`)
	plan := resolveCodexTraced(t, codexCtx(codexHomeWith(t, ""), GatewayFlags{Trace: true, Model: "openai/gpt-5.4"}, probe))
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "Codex 0.147.0 is older than 0.148") {
		t.Fatalf("want only the version warning, got %v", plan.Warnings)
	}
}

func TestCodexHomeDirIgnoresWhitespaceOnlyCodexHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, want := CodexHomeDir(func(string) string { return "  \t" }), filepath.Join(home, ".codex"); got != want {
		t.Errorf("CodexHomeDir = %q, want %q", got, want)
	}
	if got := CodexHomeDir(func(string) string { return " /x/codex " }); got != "/x/codex" {
		t.Errorf("CodexHomeDir = %q, want the trimmed value", got)
	}
}
