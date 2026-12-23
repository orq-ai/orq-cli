package launch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	toml "github.com/pelletier/go-toml"
)

const DefaultCodexModel = "openai/gpt-5.6-terra"

var codexNormalize = MakeNormalizeModel([]string{"orq"})

const codexCaptureHelp = `  --capture <mode>      workspace (default): capture the session as an orq thread
                        through the orq-trace-codex plugin, which 'orq connect codex capture'
                        installs and you trust once in Codex's /hooks.
                        off: orq-trace-codex sends nothing for this session
`

func codexAgent() AgentDef {
	return AgentDef{
		Name:               "codex",
		Binary:             "codex",
		Label:              "OpenAI Codex CLI",
		InstallHint:        "npm install -g @openai/codex",
		FetchesModels:      true,
		AllowModels:        false,
		SubscriptionAuth:   true,
		SubscriptionServes: "openai/",
		MCPEnvAuth:         true,
		RequestHeaders:     true,
		Capturable:         true,
		CaptureHelp:        codexCaptureHelp,
		Prompt: &PromptMapping{
			Flags: []string{"-p", "--prompt"},
			// Only the subcommand, no approval or sandbox flag: those are
			// codex's own policy knobs and the user's to set. Pass them after
			// -- if you want them.
			ToArgs: func(v string) []string { return []string{"exec", v} },
		},
		Resolve: resolveCodex,
	}
}

// resolveCodex configures codex with the router base URL via -c TOML
// overrides, and rewrites the bundled model catalog so the picker lists
// gateway models. Catalog failures degrade to a warning.
func resolveCodex(ctx *AgentContext) (*LaunchPlan, error) {
	input := ResolveInput{
		AuthToken:     ctx.Creds.APIKey,
		APIBaseURL:    ctx.Creds.APIBaseURL,
		Getenv:        ctx.Getenv,
		Flags:         ctx.Flags,
		Fetch:         ctx.Fetch,
		Normalize:     codexNormalize,
		DefaultModel:  DefaultCodexModel,
		BaseURLEnvKey: "ORQ_CODEX_BASE_URL",
		ModelEnvKey:   "CODEX_MODEL",
	}
	if ctx.Flags.Subscription {
		// Narrowed before the default falls back, or a workspace without the
		// default model would fall back to a non-OpenAI one and be refused.
		input.ServesModel = isOpenAIModel
	}
	resolved, err := ResolveGatewayConfig(input)
	if err != nil {
		return nil, err
	}
	if ctx.Flags.Subscription {
		if err := restrictToOpenAIModels(&resolved.GatewayConfig); err != nil {
			return nil, err
		}
	}

	plan := &LaunchPlan{
		Env: map[string]string{
			"ORQ_API_KEY":       ctx.Creds.APIKey,
			"ORQ_SERVER":        ctx.Creds.APIBaseURL,
			"ORQ_OTLP_ENDPOINT": OTLPEndpoint(ctx.Creds.APIBaseURL),
		},
	}
	if ctx.Creds.Profile != "" {
		plan.Env["ORQ_ACTIVE_PROFILE"] = ctx.Creds.Profile
	}
	plan.Capture = CaptureMode(ctx.Flags)
	appendModelWarnings(plan, resolved, codexNormalize, "openai/gpt-5.4")

	catalogPath := ""
	if ctx.ExecProbe == nil {
		// No probe available, so the catalog step is skipped — say so, or the
		// printed command silently differs from a real run.
		plan.Warnings = append(plan.Warnings, "codex model catalog skipped (no exec probe); a real run adds -c model_catalog_json=…")
	} else if path, cleanup, err := writeCodexCatalog(ctx, resolved.GatewayModels); err != nil {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf(
			"could not build codex model catalog (model picker will show bundled models): %v", err))
	} else {
		catalogPath = path
		plan.TempDirs = append(plan.TempDirs, TempDir{HostPath: filepath.Dir(path)})
		plan.AddCleanup(cleanup)
	}

	buildOverrideArgs := BuildCodexOverrideArgs
	if ctx.Flags.Subscription {
		buildOverrideArgs = BuildCodexChatGPTOverrideArgs
	}
	plan.PreArgs = buildOverrideArgs(resolved.GatewayModel, resolved.BaseURL, catalogPath)
	if url := sessionMCPURL(ctx, "codex"); url != "" {
		plan.PreArgs = append(plan.PreArgs, codexMCPArgs(url)...)
		if ctx.Flags.MCPEnvAuth {
			plan.PreArgs = append(plan.PreArgs, codexMCPEnvAuthArgs()...)
		}
	}
	headers := threadHeaders(ctx.Flags)
	if ctx.GitRemote != nil {
		if remote := ctx.GitRemote(); remote != "" {
			headers = append(headers, RequestHeader{Name: gitRemoteHeader, Value: remote})
		}
	}
	plan.PreArgs = append(plan.PreArgs, codexHeaderArgs(headers)...)
	wireCodexTrace(ctx, plan)
	maybeInstallSessionSkills(ctx, plan, "codex")
	return plan, nil
}

const (
	CodexTracePluginRef  = "orq-trace-codex@orq-marketplace"
	CodexMarketplaceName = "orq-marketplace"
	CodexTraceMinVersion = "0.148.0"

	codexTraceTrustKey = CodexTracePluginRef + ":hooks/hooks.json:session_start:0:0"
)

type codexTraceState int

const (
	codexTraceMissing codexTraceState = iota
	codexTraceUntrusted
	codexTraceReady
)

var semverPattern = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

func firstSemver(text string) string { return semverPattern.FindString(text) }

func wireCodexTrace(ctx *AgentContext, plan *LaunchPlan) {
	if plan.Capture == CaptureOff {
		plan.Env["ORQ_TRACE_DISABLED"] = "1"
		return
	}
	if ctx.ExecProbe == nil {
		return
	}
	if version, ok := codexVersion(ctx); ok && versionBelow(version, CodexTraceMinVersion) {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf(
			"Codex %s is older than 0.148, so its sessions are not captured.", version))
		return
	}
	switch codexTraceStatus(ctx, CodexHomeDir(ctx.Getenv)) {
	case codexTraceMissing:
		plan.Warnings = append(plan.Warnings, "Run `orq connect codex capture` to capture Codex sessions as orq threads.")
	case codexTraceUntrusted:
		plan.Warnings = append(plan.Warnings, "Trust orq-trace-codex once in Codex: type /hooks and approve it.")
	}
}

func CodexHomeDir(getenv func(string) string) string {
	if home := strings.TrimSpace(getenv("CODEX_HOME")); home != "" {
		return home
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(userHome, ".codex")
}

func codexVersion(ctx *AgentContext) (string, bool) {
	if ctx.ExecProbe == nil {
		return "", false
	}
	out, err := ctx.ExecProbe("codex", "--version")
	if err != nil {
		return "", false
	}
	match := firstSemver(out)
	return match, match != ""
}

func versionBelow(version, minimum string) bool {
	have := semverPattern.FindStringSubmatch(version)
	want := semverPattern.FindStringSubmatch(minimum)
	if have == nil || want == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		h, _ := strconv.Atoi(have[i])
		w, _ := strconv.Atoi(want[i])
		if h != w {
			return h < w
		}
	}
	return false
}

func codexTraceStatus(ctx *AgentContext, codexHome string) codexTraceState {
	if ctx.ExecProbe == nil || !codexTraceInstalled(ctx) {
		return codexTraceMissing
	}
	tree, err := toml.LoadFile(filepath.Join(codexHome, "config.toml"))
	if err != nil {
		return codexTraceUntrusted
	}
	hash, _ := tree.GetPath([]string{"hooks", "state", codexTraceTrustKey, "trusted_hash"}).(string)
	if hash == "" {
		return codexTraceUntrusted
	}
	return codexTraceReady
}

func codexTraceInstalled(ctx *AgentContext) bool {
	out, err := ctx.ExecProbe("codex", "plugin", "list", "--json")
	if err != nil {
		return false
	}
	installed, err := ParseCodexInstalledPlugins(out)
	if err != nil {
		return false
	}
	for _, plugin := range installed {
		if plugin.PluginID == CodexTracePluginRef && plugin.Active() {
			return true
		}
	}
	return false
}

type CodexInstalledPlugin struct {
	PluginID string `json:"pluginId"`
	Enabled  *bool  `json:"enabled"`
}

func (p CodexInstalledPlugin) Active() bool { return p.Enabled == nil || *p.Enabled }

func ParseCodexInstalledPlugins(out string) ([]CodexInstalledPlugin, error) {
	var list struct {
		Installed []CodexInstalledPlugin `json:"installed"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
	}
	return list.Installed, nil
}

// restrictToOpenAIModels keeps a --subscription launch on models a ChatGPT subscription can serve; the gateway rejects any other.
func restrictToOpenAIModels(resolved *GatewayConfig) error {
	if !isOpenAIModel(resolved.GatewayModel) {
		return fmt.Errorf("--subscription bills calls to your ChatGPT subscription, which serves only openai/ models; got %q", resolved.GatewayModel)
	}
	openAI := resolved.GatewayModels[:0:0]
	for _, model := range resolved.GatewayModels {
		if isOpenAIModel(model) {
			openAI = append(openAI, model)
		}
	}
	resolved.GatewayModels = openAI
	return nil
}

func isOpenAIModel(id string) bool { return strings.HasPrefix(id, "openai/") }

func tomlOverride(key, value string) string {
	return key + "=" + TOMLString(value)
}

// CodexProvider is the key codex registers the orq gateway under.
const CodexProvider = "orq"

const codexProviderKey = "model_providers." + CodexProvider

// codexHeaderArgs wires launch's headers as -c overrides. Session-only, so it
// stays out of CodexProviderSettings, which `orq setup` persists. The value is
// always a TOML string, or a thread id of 123 would become an integer in a
// string table; the name is safe as a bare key because addMetadata's pattern
// allows only letters, digits and hyphens.
func codexHeaderArgs(headers []RequestHeader) []string {
	var args []string
	for _, h := range headers {
		args = append(args, "-c", tomlOverride(codexProviderKey+".http_headers."+h.Name, h.Value))
	}
	return args
}

// CodexProviderSettings is the codex configuration that points it at the orq
// gateway, as ordered dotted-key/value pairs with TOML-encoded values.
//
// Two commands deliver these differently — launch as `-c key=value` overrides
// on the argv, setup as TOML in a profile file — so the settings themselves
// live in one place and each command only formats them. An empty model or
// modelCatalogPath omits that key rather than writing a blank one.
//
// chatGPT (--subscription) keeps codex's own ChatGPT login as the model
// credential, so calls run on the user's subscription; the orq key then rides
// in x-orq-api-key.
func CodexProviderSettings(model, baseURL, modelCatalogPath string, chatGPT bool) [][2]string {
	settings := [][2]string{}
	if model != "" {
		settings = append(settings, [2]string{"model", TOMLString(model)})
	}
	provider := codexProviderKey
	settings = append(settings,
		[2]string{"model_provider", TOMLString(CodexProvider)},
		[2]string{provider + ".name", TOMLString(ProviderDisplayName)},
		[2]string{provider + ".base_url", TOMLString(baseURL)},
	)
	if chatGPT {
		settings = append(settings,
			[2]string{provider + ".requires_openai_auth", "true"},
			[2]string{provider + ".env_http_headers." + orqAPIKeyHeader, TOMLString("ORQ_API_KEY")},
		)
	} else {
		settings = append(settings, [2]string{provider + ".env_key", TOMLString("ORQ_API_KEY")})
	}
	// codex removed chat/completions support (hard error since Feb 2026);
	// "responses" is the only valid wire_api, and it is per-provider only
	// — a second chat-shaped provider like opencode's is not an option.
	settings = append(settings, [2]string{provider + ".wire_api", TOMLString("responses")})
	if modelCatalogPath != "" {
		settings = append(settings, [2]string{"model_catalog_json", TOMLString(modelCatalogPath)})
	}
	return settings
}

// orqAPIKeyHeader carries the orq key when the Authorization header holds the caller's own provider credential.
const orqAPIKeyHeader = "x-orq-api-key"

// BuildCodexOverrideArgs builds the -c TOML override argv prefix.
func BuildCodexOverrideArgs(model, baseURL, modelCatalogPath string) []string {
	return codexOverrideArgs(CodexProviderSettings(model, baseURL, modelCatalogPath, false))
}

// BuildCodexChatGPTOverrideArgs is BuildCodexOverrideArgs for --subscription.
func BuildCodexChatGPTOverrideArgs(model, baseURL, modelCatalogPath string) []string {
	return codexOverrideArgs(CodexProviderSettings(model, baseURL, modelCatalogPath, true))
}

func codexOverrideArgs(settings [][2]string) []string {
	var args []string
	for _, kv := range settings {
		args = append(args, "-c", kv[0]+"="+kv[1])
	}
	return args
}

// BuildCodexModelCatalog rewrites codex's bundled catalog template so every
// gateway model appears in the picker, reusing the first bundled entry's
// capability fields.
func BuildCodexModelCatalog(templateCatalogJSON string, models []string) (string, error) {
	var template struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal([]byte(templateCatalogJSON), &template); err != nil {
		return "", err
	}
	if len(template.Models) == 0 {
		return "", fmt.Errorf("codex model catalog is empty")
	}
	base := template.Models[0]

	deduped := DedupeModels(models, codexNormalize)
	out := struct {
		Models []map[string]any `json:"models"`
	}{Models: make([]map[string]any, 0, len(deduped))}

	for i, model := range deduped {
		entry := make(map[string]any, len(base)+6)
		for k, v := range base {
			entry[k] = v
		}
		entry["slug"] = model
		entry["display_name"] = model
		entry["description"] = "Available through " + ProviderDisplayName + ": " + model
		priority := 1000 - i
		if priority < 1 {
			priority = 1
		}
		entry["priority"] = priority
		entry["availability_nux"] = nil
		entry["upgrade"] = nil
		out.Models = append(out.Models, entry)
	}

	encoded, err := json.Marshal(out)
	return string(encoded), err
}

// ExtractJSONFromCodexOutput finds the last JSON line in `codex debug models
// --bundled` output (codex prints log noise before it).
func ExtractJSONFromCodexOutput(output string) (string, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
			return lines[i], nil
		}
	}
	return "", fmt.Errorf("codex did not return a JSON model catalog")
}

func writeCodexCatalog(ctx *AgentContext, models []string) (path string, cleanup func(), err error) {
	output, err := ctx.ExecProbe("codex", "debug", "models", "--bundled")
	if err != nil {
		return "", nil, err
	}
	templateJSON, err := ExtractJSONFromCodexOutput(output)
	if err != nil {
		return "", nil, err
	}
	catalogJSON, err := BuildCodexModelCatalog(templateJSON, models)
	if err != nil {
		return "", nil, err
	}

	dir, err := os.MkdirTemp("", "orq-codex-catalog-")
	if err != nil {
		return "", nil, err
	}
	path = filepath.Join(dir, "model-catalog.json")
	if err := os.WriteFile(path, []byte(catalogJSON), 0o600); err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	return path, func() { os.RemoveAll(dir) }, nil
}
