package launch

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// openCodeSessionPlugin is the orq-trace-opencode plugin vendored from
// orq-ai/assistant-plugins. Its SOURCE.json records the plugin ref.
//
//go:embed all:assets/orq-trace-opencode
var openCodeSessionPlugin embed.FS

// OpenCodeSessionPlugin returns the embedded plugin with index.js at its root.
func OpenCodeSessionPlugin() fs.FS {
	plugin, err := fs.Sub(openCodeSessionPlugin, "assets/orq-trace-opencode")
	if err != nil {
		panic(err)
	}
	return plugin
}

const (
	DefaultOpenCodeModel = "openai/gpt-5.6-terra"

	// OpenCode loads one AI SDK package per provider (no per-model override),
	// so we expose two: openai models go through the Responses API (function
	// tools + reasoning_effort are rejected on /chat/completions for gpt-5.x),
	// the rest stay on chat completions.
	OpenCodeChatProvider      = "orq"
	OpenCodeResponsesProvider = "orq-openai"
)

var opencodeNormalize = MakeNormalizeModel([]string{OpenCodeResponsesProvider, OpenCodeChatProvider})

// openCodeFamily names the differences between OpenCode and its Kilo fork:
// identical config schema and {env:VAR} interpolation, only the binary and the
// inline-config env var differ.
type openCodeFamily struct {
	name         string
	binary       string
	label        string
	configEnvVar string
	installHint  string
	// sessionPlugin loads the orq-trace-opencode plugin; Kilo's config schema
	// is OpenCode V1's and does not know the plugins key.
	sessionPlugin bool
}

func opencodeAgent() AgentDef {
	return openCodeFamilyAgent(openCodeFamily{
		name:          "opencode",
		binary:        "opencode",
		label:         "OpenCode",
		configEnvVar:  "OPENCODE_CONFIG_CONTENT",
		installHint:   "https://opencode.ai/docs",
		sessionPlugin: true,
	})
}

func kiloAgent() AgentDef {
	return openCodeFamilyAgent(openCodeFamily{
		name:         "kilo",
		binary:       "kilo",
		label:        "Kilo CLI",
		configEnvVar: "KILO_CONFIG_CONTENT",
		installHint:  "npm install -g @kilocode/cli (https://kilo.ai/docs/cli)",
	})
}

const openCodeCaptureHelp = `  --capture <mode>      workspace (default): capture the session as an orq thread,
                        loading the orq-trace-opencode plugin for this session only
                        (OpenCode 2.3.1 or later). off: the plugin sends nothing
`

func openCodeFamilyAgent(family openCodeFamily) AgentDef {
	captureHelp := ""
	if family.sessionPlugin {
		captureHelp = openCodeCaptureHelp
	}
	return AgentDef{
		Name:           family.name,
		Binary:         family.binary,
		Label:          family.label,
		InstallHint:    family.installHint,
		FetchesModels:  true,
		AllowModels:    true,
		MCPEnvAuth:     true,
		RequestHeaders: true,
		Capturable:     family.sessionPlugin,
		CaptureHelp:    captureHelp,
		Prompt: &PromptMapping{
			Flags:  []string{"-p", "--prompt"},
			ToArgs: func(v string) []string { return []string{"run", v} },
		},
		Resolve: func(ctx *AgentContext) (*LaunchPlan, error) {
			return resolveOpenCodeFamily(ctx, family)
		},
	}
}

// ToOpenCodeModel maps a gateway id onto the right inline provider. isResponses
// must be the same predicate used to split the model map, or the default model
// names a provider that does not list it.
func ToOpenCodeModel(isResponses func(string) bool, model string) string {
	gatewayModel := opencodeNormalize(model)
	if isResponses(gatewayModel) {
		return OpenCodeResponsesProvider + "/" + gatewayModel
	}
	return OpenCodeChatProvider + "/" + gatewayModel
}

func resolveOpenCodeFamily(ctx *AgentContext, family openCodeFamily) (*LaunchPlan, error) {
	resolved, err := ResolveGatewayConfig(ResolveInput{
		AuthToken:     ctx.Creds.APIKey,
		APIBaseURL:    ctx.Creds.APIBaseURL,
		Getenv:        ctx.Getenv,
		Flags:         ctx.Flags,
		Fetch:         ctx.Fetch,
		Normalize:     opencodeNormalize,
		DefaultModel:  DefaultOpenCodeModel,
		BaseURLEnvKey: "ORQ_OPENCODE_BASE_URL",
		ModelEnvKey:   "OPENCODE_MODEL",
		ModelsEnvKey:  "OPENCODE_MODELS",
		// Needed for the chat/responses provider split, not for caps: opencode
		// takes model names only.
		CollectModelInfos: true,
	})
	if err != nil {
		return nil, err
	}

	plan := &LaunchPlan{
		Env: map[string]string{
			"ORQ_API_KEY": ctx.Creds.APIKey,
			"ORQ_SERVER":  ctx.Creds.APIBaseURL,
		},
	}
	if ctx.Creds.Profile != "" {
		plan.Env["ORQ_ACTIVE_PROFILE"] = ctx.Creds.Profile
	}
	var plugins []string
	if family.sessionPlugin {
		pluginDir, err := wireOpenCodeSession(ctx, plan)
		if err != nil {
			return nil, err
		}
		if pluginDir != "" {
			plugins = []string{pluginDir}
		}
	}

	headers := threadHeaders(ctx.Flags)
	if ctx.GitRemote != nil {
		if remote := ctx.GitRemote(); remote != "" {
			headers = append(headers, RequestHeader{Name: gitRemoteHeader, Value: remote})
		}
	}
	configJSON, err := buildOpenCodeConfigContent(resolved.BaseURL, resolved.GatewayModel, resolved.GatewayModels, resolved.Infos,
		sessionMCPURL(ctx, family.name), ctx.Flags.MCPEnvAuth, headers, plugins)
	if err != nil {
		return nil, err
	}
	plan.Env[family.configEnvVar] = configJSON
	appendModelWarnings(plan, resolved, opencodeNormalize, "openai/gpt-5-mini")
	// Both members of the family read the shared ~/.agents/skills, which is in
	// the real home and cannot be redirected by any config env var they take.
	maybeInstallSessionSkills(ctx, plan, family.name)
	return plan, nil
}

const (
	OpenCodeSessionMinVersion = "2.3.1"

	openCodeSessionPluginName = "orq-trace-opencode"

	OpenCodeVersionUnreadableWarning = "Could not read the OpenCode version, so its sessions are not captured."
)

// ParseOpenCodeVersion returns the X.Y.Z in `opencode --version` output.
func ParseOpenCodeVersion(output string) (string, bool) {
	version := firstSemver(output)
	return version, version != ""
}

// OpenCodeSupportsSessionPlugin reports whether the version has the V2
// plugins config key. A version with no X.Y.Z in it is not supported.
func OpenCodeSupportsSessionPlugin(version string) bool {
	return firstSemver(version) != "" && !versionBelow(version, OpenCodeSessionMinVersion)
}

func OpenCodeSessionTooOldWarning(version string) string {
	return fmt.Sprintf("OpenCode %s is older than %s, so its sessions are not captured. Upgrade OpenCode to capture them.",
		version, OpenCodeSessionMinVersion)
}

func openCodeVersion(ctx *AgentContext) (string, bool) {
	if ctx.ExecProbe == nil {
		return "", false
	}
	out, err := ctx.ExecProbe("opencode", "--version")
	if err != nil {
		return "", false
	}
	return ParseOpenCodeVersion(out)
}

// OpenCode v2 accepts --standalone on the TUI and client commands.
// Commands that manage or start a server can reject it even before --help.
func openCodeNeedsStandalone(args []string) bool {
	commandSeen := false
	for i := 0; i < len(args); i++ {
		name, _, inline := strings.Cut(args[i], "=")
		switch name {
		case "--":
			return true
		case "--standalone", "--server", "--completions":
			return false
		case "--log-level", "--session", "-s", "--prompt", "-p":
			if !inline {
				i++
			}
			continue
		}
		if commandSeen || strings.HasPrefix(name, "-") {
			continue
		}
		commandSeen = true
		switch name {
		case "serve", "service", "acp", "upgrade", "update", "uninstall", "debug", "mcp", "plugin", "pair":
			return false
		}
	}
	return true
}

// wireOpenCodeSession returns the directory of the extracted orq-trace-opencode
// plugin, or "" when the session is not captured: capture is off, or the
// installed OpenCode cannot load it.
func wireOpenCodeSession(ctx *AgentContext, plan *LaunchPlan) (string, error) {
	plan.Capture = CaptureMode(ctx.Flags)
	// V2's shared server can predate this launch and miss both ORQ_API_KEY
	// and OPENCODE_CONFIG_CONTENT, even when capture is disabled.
	version, ok := openCodeVersion(ctx)
	if openCodeNeedsStandalone(ctx.Passthrough) {
		if strings.HasPrefix(version, "2.") {
			plan.PreArgs = append(plan.PreArgs, "--standalone")
		} else if !ok && plan.Capture == CaptureOff {
			plan.Warnings = append(plan.Warnings, "Could not read the OpenCode version. On v2, pass -- --standalone to use this launch's credentials.")
		}
	}
	if plan.Capture == CaptureOff {
		plan.Env["ORQ_TRACE_DISABLED"] = "1"
		return "", nil
	}
	if !ok {
		plan.Warnings = append(plan.Warnings, OpenCodeVersionUnreadableWarning)
		return "", nil
	}
	if !OpenCodeSupportsSessionPlugin(version) {
		plan.Warnings = append(plan.Warnings, OpenCodeSessionTooOldWarning(version))
		return "", nil
	}
	plan.Env["ORQ_OTLP_ENDPOINT"] = OTLPEndpoint(ctx.Creds.APIBaseURL)
	if openCodeSessionConnected(ctx) {
		return "", nil
	}
	if ctx.Flags.DryRun {
		return filepath.Join("<session tempdir>", openCodeSessionPluginName), nil
	}
	dir, err := os.MkdirTemp("", "orq-trace-opencode-")
	if err != nil {
		return "", err
	}
	plan.AddCleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: the session plugin directory is still on disk (%v); it holds a copy of the orq-trace-opencode plugin\n", err)
		}
	})
	plan.TempDirs = append(plan.TempDirs, TempDir{HostPath: dir})
	pluginDir := filepath.Join(dir, openCodeSessionPluginName)
	if err := os.CopyFS(pluginDir, OpenCodeSessionPlugin()); err != nil {
		return "", err
	}
	return pluginDir, nil
}

// openCodeSessionConnected reports the entry `orq connect opencode capture` owns
// in the global opencode.json: its sidecar claims the entry and the entry is
// still listed. OpenCode would load a launch copy as a second plugin, so every
// fact would be sent twice.
func openCodeSessionConnected(ctx *AgentContext) bool {
	home := ctx.HomeDir
	if home == nil {
		home = os.UserHomeDir
	}
	homeDir, err := home()
	if err != nil || homeDir == "" {
		return false
	}
	configPath := filepath.Join(homeDir, ".config", "opencode", "opencode.json")
	raw, err := os.ReadFile(configPath + ".orq-session-plugin.json")
	if err != nil {
		return false
	}
	var owned struct {
		Version   int    `json:"version"`
		PluginDir string `json:"plugin_dir"`
		Entry     bool   `json:"entry"`
	}
	if json.Unmarshal(raw, &owned) != nil || owned.Version != 1 || !owned.Entry {
		return false
	}
	pluginDir := owned.PluginDir
	if pluginDir == "" {
		pluginDir = filepath.Join(filepath.Dir(configPath), "orq", openCodeSessionPluginName)
	}
	raw, err = os.ReadFile(configPath)
	if err != nil {
		return false
	}
	var config struct {
		Plugins []any `json:"plugins"`
	}
	if json.Unmarshal(raw, &config) != nil {
		return false
	}
	return slices.ContainsFunc(config.Plugins, func(entry any) bool {
		target, _ := entry.(string)
		if object, ok := entry.(map[string]any); ok {
			target, _ = object["package"].(string)
		}
		return target != "" && filepath.Clean(target) == filepath.Clean(pluginDir)
	})
}

type openCodeProvider struct {
	Npm     string                    `json:"npm"`
	Name    string                    `json:"name"`
	Options map[string]any            `json:"options"`
	Models  map[string]map[string]any `json:"models"`
}

// BuildOpenCodeConfigContent serializes the inline OpenCode/Kilo config JSON.
// The api key stays out of the file via {env:ORQ_API_KEY} interpolation.
// A non-empty mcpServerURL adds the orq MCP server as a remote entry.
func BuildOpenCodeConfigContent(baseURL, gatewayModel string, gatewayModels []string, infos []ModelInfo, mcpServerURL string) (string, error) {
	return buildOpenCodeConfigContent(baseURL, gatewayModel, gatewayModels, infos, mcpServerURL, false, nil, nil)
}

// buildOpenCodeConfigContent adds what only a launch sets: --mcp-auth env and
// request headers. `orq connect` writes through the exported form, so neither
// can reach a persisted config.
func buildOpenCodeConfigContent(baseURL, gatewayModel string, gatewayModels []string, infos []ModelInfo, mcpServerURL string, mcpEnvAuth bool, headers []RequestHeader, plugins []string) (string, error) {
	options := map[string]any{"baseURL": baseURL, "apiKey": "{env:ORQ_API_KEY}"}
	if len(headers) > 0 {
		options["headers"] = headerMap(headers)
	}
	toModelMap := func(models []string) map[string]map[string]any {
		out := make(map[string]map[string]any, len(models))
		for _, m := range models {
			out[m] = map[string]any{"name": m}
		}
		return out
	}

	isResponses := ResponsesModelSet(infos)
	var chatModels, responsesModels []string
	for _, m := range gatewayModels {
		if isResponses(m) {
			responsesModels = append(responsesModels, m)
		} else {
			chatModels = append(chatModels, m)
		}
	}

	provider := map[string]openCodeProvider{}
	if len(chatModels) > 0 {
		provider[OpenCodeChatProvider] = openCodeProvider{
			Npm:     "@ai-sdk/openai-compatible",
			Name:    ProviderDisplayName,
			Options: options,
			Models:  toModelMap(chatModels),
		}
	}
	if len(responsesModels) > 0 {
		provider[OpenCodeResponsesProvider] = openCodeProvider{
			Npm:     "@ai-sdk/openai",
			Name:    ProviderResponsesDisplayName,
			Options: options,
			Models:  toModelMap(responsesModels),
		}
	}

	var mcp map[string]any
	if mcpServerURL != "" {
		mcp = openCodeMCPBlock(mcpServerURL)
		if mcpEnvAuth {
			mcp = openCodeMCPEnvAuthBlock(mcpServerURL)
		}
	}

	encoded, err := json.Marshal(struct {
		Schema   string                      `json:"$schema"`
		Provider map[string]openCodeProvider `json:"provider"`
		Model    string                      `json:"model"`
		MCP      map[string]any              `json:"mcp,omitempty"`
		Plugins  []string                    `json:"plugins,omitempty"`
	}{
		Schema:   "https://opencode.ai/config.json",
		Provider: provider,
		Model:    ToOpenCodeModel(isResponses, gatewayModel),
		MCP:      mcp,
		Plugins:  plugins,
	})
	return string(encoded), err
}
