package launch

import (
	"slices"
	"strings"
	"testing"
)

func claudeCtx(envMap map[string]string, flags GatewayFlags) *AgentContext {
	return &AgentContext{
		Creds:  &Credentials{APIKey: "orq-key", APIBaseURL: DefaultGatewayAPIBaseURL, Kind: CredentialAPIKey},
		Getenv: env(envMap),
		Flags:  flags,
	}
}

func routerFlags(f GatewayFlags) GatewayFlags {
	f.Router = true
	return f
}

func TestClaudeLaunchRoutesByDefaultAndHonorsOptOut(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		wantRouter bool
	}{
		{[]string{"--no-otel"}, true},
		{[]string{"--no-otel", "--gateway"}, true},
		{[]string{"--no-otel", "--no-gateway"}, false},
	} {
		flags, rest, err := ParseArgv(tc.args, ParseArgvOptions{AllowTrace: true})
		if err != nil || len(rest) != 0 {
			t.Fatalf("%v: flags=%+v rest=%v err=%v", tc.args, flags, rest, err)
		}
		plan, err := resolveClaude(claudeCtx(nil, flags))
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if plan.Cleanup != nil {
			plan.Cleanup()
		}
		_, routed := plan.Env["ANTHROPIC_BASE_URL"]
		if routed != tc.wantRouter {
			t.Errorf("%v: routed=%v, want %v", tc.args, routed, tc.wantRouter)
		}
	}
}

// --no-gateway leaves claude on the user's own login and picks no model.
func TestClaudeNoGatewayDoesNotRoute(t *testing.T) {
	plan, err := resolveClaude(claudeCtx(nil, GatewayFlags{}))
	if err != nil {
		t.Fatal(err)
	}
	for k := range plan.Env {
		if strings.HasPrefix(k, "ANTHROPIC_") {
			t.Errorf("--no-gateway launch exports %s=%q", k, plan.Env[k])
		}
	}
	if plan.Env["ORQ_API_KEY"] != "orq-key" {
		t.Errorf("ORQ_API_KEY: %q", plan.Env["ORQ_API_KEY"])
	}
	if len(plan.Warnings) != 0 {
		t.Fatalf("warnings: %v", plan.Warnings)
	}
}

func TestClaudeNoGatewayForwardsAnExplicitModel(t *testing.T) {
	plan, _ := resolveClaude(claudeCtx(nil, GatewayFlags{Model: "opus"}))
	if plan.Env["ANTHROPIC_MODEL"] != "opus" {
		t.Fatalf("ANTHROPIC_MODEL: %q", plan.Env["ANTHROPIC_MODEL"])
	}
	// The user's own environment reaches claude untouched, so it is not copied.
	plan, _ = resolveClaude(claudeCtx(map[string]string{"ANTHROPIC_MODEL": "sonnet"}, GatewayFlags{}))
	if _, set := plan.Env["ANTHROPIC_MODEL"]; set {
		t.Fatalf("env model must not be re-exported: %v", plan.Env)
	}
}

func TestClaudeRouter(t *testing.T) {
	ctx := claudeCtx(nil, routerFlags(GatewayFlags{}))
	ctx.Creds.Workspace = "acme"
	plan, err := resolveClaude(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"ANTHROPIC_BASE_URL":   DefaultClaudeGatewayURL,
		"ANTHROPIC_AUTH_TOKEN": "orq-key",
		"ANTHROPIC_API_KEY":    "",
		"ORQ_API_KEY":          "orq-key",
	}
	for k, v := range want {
		got, present := plan.Env[k]
		if !present || got != v {
			t.Fatalf("%s: got %q (present=%v), want %q", k, got, present, v)
		}
	}
	// Not asked for, so not forced.
	for _, k := range []string{"ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL"} {
		if _, set := plan.Env[k]; set {
			t.Errorf("%s exported without being asked for", k)
		}
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "acme") {
		t.Fatalf("router must name the billed workspace: %v", plan.Warnings)
	}
}

func TestClaudeBaseURLPriority(t *testing.T) {
	plan, _ := resolveClaude(claudeCtx(
		map[string]string{"ORQ_ANTHROPIC_BASE_URL": "https://env.example/v3/anthropic"},
		routerFlags(GatewayFlags{BaseURL: "https://flag.example/v3/anthropic"}),
	))
	if plan.Env["ANTHROPIC_BASE_URL"] != "https://flag.example/v3/anthropic" {
		t.Fatalf("flag should win: %v", plan.Env["ANTHROPIC_BASE_URL"])
	}

	plan, _ = resolveClaude(claudeCtx(
		map[string]string{"ORQ_ANTHROPIC_BASE_URL": "https://env.example/v3/anthropic"}, routerFlags(GatewayFlags{})))
	if plan.Env["ANTHROPIC_BASE_URL"] != "https://env.example/v3/anthropic" {
		t.Fatalf("env should win over default: %v", plan.Env["ANTHROPIC_BASE_URL"])
	}

	// The OpenAI-shaped shared router var must NOT reach claude — it speaks
	// the Anthropic-native API (review finding: silent misroute).
	plan, _ = resolveClaude(claudeCtx(
		map[string]string{"ORQ_GATEWAY_URL": "https://api.orq.ai/v3/router"}, routerFlags(GatewayFlags{})))
	if plan.Env["ANTHROPIC_BASE_URL"] != DefaultClaudeGatewayURL {
		t.Fatalf("ORQ_GATEWAY_URL must be ignored by claude: %v", plan.Env["ANTHROPIC_BASE_URL"])
	}
}

func TestClaudeRouterModelFlag(t *testing.T) {
	plan, _ := resolveClaude(claudeCtx(nil, routerFlags(GatewayFlags{Model: "anthropic/flag-model"})))
	if plan.Env["ANTHROPIC_MODEL"] != "anthropic/flag-model" {
		t.Fatalf("model: %v", plan.Env["ANTHROPIC_MODEL"])
	}
}

func TestClaudeGatewayAcceptsBareModel(t *testing.T) {
	plan, _ := resolveClaude(claudeCtx(nil, routerFlags(GatewayFlags{Model: "claude-sonnet-4-6"})))
	if plan.Env["ANTHROPIC_MODEL"] != "claude-sonnet-4-6" || warningsContain(plan, "provider/") {
		t.Fatalf("bare model should reach the gateway unchanged: env=%v warnings=%v", plan.Env, plan.Warnings)
	}
	// With --no-gateway the bare id is what Anthropic expects too.
	plan, _ = resolveClaude(claudeCtx(nil, GatewayFlags{Model: "claude-sonnet-4-6"}))
	if len(plan.Warnings) != 0 {
		t.Fatalf("warnings: %v", plan.Warnings)
	}
}

// The /model tiers are Claude Code's to resolve: it maps opus, sonnet and haiku
// to current model ids itself, and the gateway serves them. A pin here went
// stale with every new tier, so the launcher sets none, with or without
// gateway routing.
func TestClaudeLeavesTheModelTiersToClaudeCode(t *testing.T) {
	tiers := []string{"ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL"}
	for name, ctx := range map[string]*AgentContext{
		"gateway":    claudeCtx(nil, routerFlags(GatewayFlags{})),
		"no gateway": claudeCtx(nil, GatewayFlags{}),
	} {
		plan, err := resolveClaude(ctx)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, tier := range tiers {
			if got, set := plan.Env[tier]; set {
				t.Errorf("%s: launcher set %s=%q", name, tier, got)
			}
		}
		if plan.Cleanup != nil {
			plan.Cleanup()
		}
	}
}

// Gateway routing turns tool search back on: the gateway is not a first-party
// host, so Claude Code would otherwise disable it and send every tool up front.
// CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS must never be set, since it forces
// search back off.
func TestClaudeEnablesToolSearchWithGateway(t *testing.T) {
	plan, err := resolveClaude(claudeCtx(nil, routerFlags(GatewayFlags{})))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Cleanup != nil {
		defer plan.Cleanup()
	}
	if got := plan.Env["ENABLE_TOOL_SEARCH"]; got != "true" {
		t.Errorf("ENABLE_TOOL_SEARCH = %q, want true", got)
	}
	if _, set := plan.Env["CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"]; set {
		t.Error("CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS set; it forces tool search off")
	}
}

// A user who exported ENABLE_TOOL_SEARCH keeps their value.
func TestClaudeToolSearchHonoursTheEnvironment(t *testing.T) {
	ctx := claudeCtx(map[string]string{"ENABLE_TOOL_SEARCH": "auto:3"}, routerFlags(GatewayFlags{}))
	plan, err := resolveClaude(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Cleanup != nil {
		defer plan.Cleanup()
	}
	if got := plan.Env["ENABLE_TOOL_SEARCH"]; got != "auto:3" {
		t.Errorf("exported ENABLE_TOOL_SEARCH ignored: got %q", got)
	}
}

// Without gateway routing Claude Code talks to Anthropic directly, a first-party
// host where it enables tool search itself, so launch leaves the var unset.
func TestClaudeNoGatewayLeavesToolSearchUnset(t *testing.T) {
	plan, err := resolveClaude(claudeCtx(nil, GatewayFlags{}))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Cleanup != nil {
		defer plan.Cleanup()
	}
	if _, set := plan.Env["ENABLE_TOOL_SEARCH"]; set {
		t.Error("ENABLE_TOOL_SEARCH set without gateway routing")
	}
}

// A launch on a Claude model forces the full system prompt, routed or not,
// unless the user exported their own choice. Other models are left alone.
func TestClaudeForcesFullSystemPrompt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   map[string]string
		flags GatewayFlags
		want  string
	}{
		{"gateway", nil, routerFlags(GatewayFlags{}), "0"},
		{"subscription", nil, routerFlags(GatewayFlags{Subscription: true}), "0"},
		{"no gateway", nil, GatewayFlags{}, "0"},
		{"provider switch", map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}, routerFlags(GatewayFlags{}), "0"},
		{"exported lean", map[string]string{"CLAUDE_CODE_SIMPLE_SYSTEM_PROMPT": "1"}, routerFlags(GatewayFlags{}), "1"},
		{"exported lean, no gateway", map[string]string{"CLAUDE_CODE_SIMPLE_SYSTEM_PROMPT": "true"}, GatewayFlags{}, "true"},
		{"anthropic ref", nil, routerFlags(GatewayFlags{Model: "anthropic/claude-sonnet-4-6"}), "0"},
		{"bedrock id", nil, GatewayFlags{Model: "us.anthropic.claude-opus-5-5-v1:0"}, "0"},
		{"alias", nil, GatewayFlags{Model: "Opus[1m]"}, "0"},
		{"exported claude model", map[string]string{"ANTHROPIC_MODEL": "claude-haiku-5-5"}, GatewayFlags{}, "0"},
		{"other model", nil, routerFlags(GatewayFlags{Model: "openai/gpt-5"}), ""},
		{"exported other model", map[string]string{"ANTHROPIC_MODEL": "google/gemini-3-pro"}, routerFlags(GatewayFlags{}), ""},
		{"flag beats exported model", map[string]string{"ANTHROPIC_MODEL": "claude-opus-5-5"}, routerFlags(GatewayFlags{Model: "openai/gpt-5"}), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := resolveClaude(claudeCtx(tc.env, tc.flags))
			if err != nil {
				t.Fatal(err)
			}
			if plan.Cleanup != nil {
				defer plan.Cleanup()
			}
			got, set := plan.Env["CLAUDE_CODE_SIMPLE_SYSTEM_PROMPT"]
			if got != tc.want || set != (tc.want != "") {
				t.Errorf("CLAUDE_CODE_SIMPLE_SYSTEM_PROMPT = %q (set %v), want %q", got, set, tc.want)
			}
		})
	}
}

// --base-url only has a target when claude is pointed at the gateway. Applying
// it silently to a direct session would be worse, so it is reported.
func TestClaudeWarnsBaseURLWithoutRouter(t *testing.T) {
	plan, err := resolveClaude(claudeCtx(nil, GatewayFlags{BaseURL: "https://flag.example/v3/anthropic"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, set := plan.Env["ANTHROPIC_BASE_URL"]; set {
		t.Fatal("--base-url must not route a session on the user's own login")
	}
	if !warningsContain(plan, "--base-url") {
		t.Fatalf("warnings: %v", plan.Warnings)
	}
}

// A gateway ref reaching Anthropic directly is rejected by Anthropic, and the
// error it returns says nothing about --no-gateway.
func TestClaudeWarnsGatewayRefWithoutRouter(t *testing.T) {
	plan, _ := resolveClaude(claudeCtx(nil, GatewayFlags{Model: "anthropic/claude-opus-5"}))
	if !warningsContain(plan, "--no-gateway") {
		t.Fatalf("warnings: %v", plan.Warnings)
	}
	// Left over in the shell from a routed setup, it reaches claude the same way.
	plan, _ = resolveClaude(claudeCtx(map[string]string{"ANTHROPIC_MODEL": "anthropic/claude-opus-5"}, GatewayFlags{}))
	if !warningsContain(plan, "--no-gateway") {
		t.Fatalf("inherited ref, warnings: %v", plan.Warnings)
	}
}

// Without gateway routing the launcher sets no Anthropic variables, so an inherited
// ANTHROPIC_BASE_URL silently keeps billing someone other than the user's own
// login, which is the surprise the flag split exists to remove.
func TestClaudeWarnsAboutInheritedAnthropicRouting(t *testing.T) {
	ctx := claudeCtx(map[string]string{"ANTHROPIC_BASE_URL": "https://someone-elses.example/v3/anthropic"}, GatewayFlags{DryRun: true})
	plan, err := resolveClaude(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !warningsContain(plan, "ANTHROPIC_BASE_URL") {
		t.Fatalf("warnings: %v", plan.Warnings)
	}
	// An API key bills the API account, not the subscription.
	plan, _ = resolveClaude(claudeCtx(map[string]string{"ANTHROPIC_API_KEY": "sk-ant"}, GatewayFlags{DryRun: true}))
	if !warningsContain(plan, "ANTHROPIC_API_KEY") {
		t.Fatalf("api key, warnings: %v", plan.Warnings)
	}
}

// Gateway routing points claude at the gateway through ANTHROPIC_BASE_URL, which
// claude does not read once a provider switch selects Bedrock, Vertex or any
// of their siblings. The switch is the user's own and stays in force, so
// the launch has to say it routes nothing rather than claim workspace billing.
func TestRouterWarnsAboutProviderSwitches(t *testing.T) {
	plan, err := resolveClaude(claudeCtx(map[string]string{
		"CLAUDE_CODE_USE_BEDROCK": "1",
		"CLAUDE_CODE_USE_VERTEX":  "true",
	}, routerFlags(GatewayFlags{Trace: true, DryRun: true})))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range claudeProviderSwitches {
		if _, ok := plan.Env[k]; ok {
			t.Errorf("%s overridden to %q; the shell's choice must stand", k, plan.Env[k])
		}
	}
	var said bool
	for _, w := range plan.Warnings {
		if strings.Contains(w, "CLAUDE_CODE_USE_BEDROCK") && strings.Contains(w, "CLAUDE_CODE_USE_VERTEX") && strings.Contains(w, "does nothing") {
			said = true
		}
	}
	if !said {
		t.Errorf("no warning naming the switches that defeat gateway routing: %v", plan.Warnings)
	}
	if warningsContain(plan, "usage bills to") {
		t.Errorf("provider switch defeated routing, but a warning still claims workspace billing: %v", plan.Warnings)
	}
	if warningsContain(plan, "twice") {
		t.Errorf("provider switch defeated routing, but a warning still claims double counting: %v", plan.Warnings)
	}
}

// Without gateway routing claude stays on the user's own login, and a provider switch
// there is their own arrangement: clearing it would move the session off the
// provider they chose.
func TestDefaultLaunchLeavesProviderSwitchesAlone(t *testing.T) {
	plan, err := resolveClaude(claudeCtx(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}, GatewayFlags{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plan.Env["CLAUDE_CODE_USE_BEDROCK"]; ok {
		t.Errorf("a default launch touched the provider switch: %v", plan.Env)
	}
}

func TestClaudeSubscriptionKeepsOwnLogin(t *testing.T) {
	flags := routerFlags(GatewayFlags{Subscription: true})
	plan, err := resolveClaude(claudeCtx(nil, flags))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Cleanup != nil {
		plan.Cleanup()
	}
	if v, ok := plan.Env["ANTHROPIC_AUTH_TOKEN"]; !ok || v != "" {
		t.Fatalf("auth token must be set empty, got %q", v)
	}
	if plan.Env["ANTHROPIC_CUSTOM_HEADERS"] != "x-orq-api-key: orq-key" {
		t.Fatalf("headers: %q", plan.Env["ANTHROPIC_CUSTOM_HEADERS"])
	}
	flags.Model = "openai/gpt-5.4"
	if _, err := resolveClaude(claudeCtx(nil, flags)); err == nil {
		t.Fatal("non-anthropic model should be rejected")
	}
	if _, err := resolveClaude(claudeCtx(nil, GatewayFlags{Subscription: true})); err == nil {
		t.Fatal("--subscription with --no-gateway should be rejected")
	}
}

// claude itself reads 0 or false on these as off, so launch must too, or a shell
// that turned Bedrock off would lose its thread flags to a refusal.
func TestProviderSwitchesReadLikeClaude(t *testing.T) {
	for _, k := range claudeProviderSwitches {
		if k == "CLAUDE_CODE_USE_GATEWAY" {
			continue
		}
		for v, want := range map[string]bool{"1": true, "TRUE": true, " yes ": true, "on": true, "0": false, "false": false, "no": false, "": false} {
			if got := len(claudeProviderSwitchesSet(env(map[string]string{k: v}))) > 0; got != want {
				t.Errorf("%s=%q: on = %v, want %v", k, v, got, want)
			}
		}
	}
	if len(claudeProviderSwitchesSet(env(map[string]string{"CLAUDE_CODE_USE_GATEWAY": "0"}))) == 0 {
		t.Error("CLAUDE_CODE_USE_GATEWAY=0: claude reads any non-empty value as on")
	}
}

// --no-gateway names what takes claude off the user's own login, with the same
// reading of the switches.
func TestNoGatewayIgnoresASwitchTurnedOff(t *testing.T) {
	warns := func(shell map[string]string) bool {
		plan, err := resolveClaude(claudeCtx(shell, GatewayFlags{DryRun: true}))
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, "CLAUDE_CODE_USE_BEDROCK") })
	}
	if warns(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "0"}) {
		t.Error("warned about a switch set to 0")
	}
	if !warns(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}) {
		t.Error("no warning about a switch set to 1")
	}
}

func TestNoGatewayNamesEveryLoginOverride(t *testing.T) {
	for _, k := range append([]string{"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"}, claudeProviderSwitches...) {
		plan, err := resolveClaude(claudeCtx(map[string]string{k: "1"}, GatewayFlags{DryRun: true}))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, k) }) {
			t.Errorf("%s=1: no warning, got %v", k, plan.Warnings)
		}
	}
	// Only the CLAUDE_CODE_USE_* switches have an off value; a key set to 0 is a key.
	plan, err := resolveClaude(claudeCtx(map[string]string{"ANTHROPIC_API_KEY": "0"}, GatewayFlags{DryRun: true}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, "ANTHROPIC_API_KEY") }) {
		t.Errorf("ANTHROPIC_API_KEY=0: no warning, got %v", plan.Warnings)
	}
}
