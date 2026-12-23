package launch

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// antigravityTracePlugin is the orq-trace-antigravity plugin vendored from
// orq-ai/assistant-plugins. Its SOURCE.json records the plugin ref.
//
//go:embed all:assets/orq-trace-antigravity
var antigravityTracePlugin embed.FS

// AntigravityTracePlugin returns the embedded plugin with plugin.json at its root.
func AntigravityTracePlugin() fs.FS {
	plugin, err := fs.Sub(antigravityTracePlugin, "assets/orq-trace-antigravity")
	if err != nil {
		panic(err)
	}
	return plugin
}

const (
	// agy's gateway mode speaks the Gemini-native wire to
	// <url>/v1beta/models/<model>:streamGenerateContent, the shape
	// /v3/google serves for any provider, so Claude and GPT models work too.
	DefaultAntigravityGatewayURL = DefaultGatewayAPIBaseURL + "/v3/google"

	// agy's own default model, provider-qualified as the router catalogue
	// carries it; agy sends the id verbatim in the request path.
	DefaultAntigravityModel = "google/gemini-3.1-pro-preview"
)

const antigravityCaptureHelp = `  --capture <mode>      workspace (default): the orq-trace-antigravity plugin, which
                        'orq connect antigravity capture' installs, adds its session facts and
                        commit links to the launch's thread, and orq's git hooks link the
                        commits made in this repository to it.
                        off: the plugin sends nothing for this session and no git hooks are added
`

func antigravityAgent() AgentDef {
	return AgentDef{
		Name:           "antigravity",
		Aliases:        []string{"agy"},
		Binary:         "agy",
		Label:          "Antigravity CLI",
		InstallHint:    "Install the Antigravity CLI from https://antigravity.google/docs/cli",
		FetchesModels:  true,
		RequestHeaders: true,
		Capturable:     true,
		CaptureHelp:    antigravityCaptureHelp,
		HelpRoute:      helpRoute("Gemini", DefaultAntigravityGatewayURL),
		HelpModel:      "provider-qualified model id (e.g. google/gemini-3.1-pro-preview, anthropic/claude-sonnet-4-6)",
		// AGY_LLM_GATEWAY_MODELS is agy's model picker list.
		AllowModels: true,
		Prompt: &PromptMapping{
			Flags:  []string{"-p", "--prompt"},
			ToArgs: func(v string) []string { return []string{"-p", v} },
		},
		Resolve: resolveAntigravity,
	}
}

// resolveAntigravity wires agy's gateway mode (AGY_LLM_GATEWAY_*), which needs
// no Google sign-in and leaves the user's ~/.gemini alone. Without a models
// list agy asks the gateway for GET /v1beta/models, which orq does not serve,
// so the list is always set. agy sends no session id the gateway reads, so a
// launch gets one thread id, which the orq-trace-antigravity plugin follows
// through ORQ_THREAD_ID; the plugin runs in facts mode because the gateway
// already records every model call.
func resolveAntigravity(ctx *AgentContext) (*LaunchPlan, error) {
	resolved, err := ResolveGatewayConfig(ResolveInput{
		AuthToken:     ctx.Creds.APIKey,
		APIBaseURL:    ctx.Creds.APIBaseURL,
		Getenv:        ctx.Getenv,
		Flags:         ctx.Flags,
		Fetch:         ctx.Fetch,
		Normalize:     noopNormalize,
		DefaultModel:  DefaultAntigravityModel,
		BaseURLEnvKey: "ORQ_ANTIGRAVITY_BASE_URL",
		ModelsEnvKey:  "AGY_LLM_GATEWAY_MODELS",
		// ORQ_GATEWAY_URL is the router URL; agy is on /v3/google.
		IgnoreSharedGatewayEnv: true,
		// Derived from the session's API base first, as gemini does, so an
		// on-prem deployment is not sent to the public host.
		DefaultBaseURL: firstNonEmpty(
			deriveFromAPIBase(ctx.Creds.APIBaseURL, "/v3/google"),
			DefaultAntigravityGatewayURL,
		),
	})
	if err != nil {
		return nil, err
	}

	exported := ctx.Getenv(antigravityHeadersEnv)
	// agy also takes the header list as a JSON object, which mergeHeaderEnv
	// cannot extend without corrupting it.
	if strings.HasPrefix(strings.TrimSpace(exported), "{") {
		return nil, fmt.Errorf("%s holds a JSON object; orq launch antigravity needs the \"Name: value\" form, comma-separated", antigravityHeadersEnv)
	}
	threadID := firstNonEmpty(ctx.Flags.ThreadID, exportedThreadID(exported))
	headers := threadHeaders(ctx.Flags)
	if ctx.GitRemote != nil {
		if remote := ctx.GitRemote(); remote != "" {
			headers = append(headers, RequestHeader{Name: gitRemoteHeader, Value: remote})
		}
	}
	var warnings []string
	if id := generatedThreadID(ctx.Flags, exported); id != "" {
		threadID = id
		headers = append(headers, RequestHeader{Name: threadIDHeader, Value: id})
		// Printed because it is the only way to look this run up afterwards.
		warnings = append(warnings, fmt.Sprintf(
			"agy sends no session id, so this launch groups its model calls under generated thread id %s; pass --thread-id to choose your own", id))
	}

	plan := &LaunchPlan{
		Env: map[string]string{
			"AGY_LLM_GATEWAY_URL":     resolved.BaseURL,
			"AGY_LLM_GATEWAY_API_KEY": ctx.Creds.APIKey,
			"AGY_LLM_GATEWAY_MODELS":  strings.Join(resolved.GatewayModels, ","),
			"ORQ_API_KEY":             ctx.Creds.APIKey,
			"ORQ_SERVER":              ctx.Creds.APIBaseURL,
			// The plugin uses ORQ_API_KEY only together with this endpoint;
			// without it the stored key file wins and facts can go to another workspace.
			"ORQ_OTLP_ENDPOINT": OTLPEndpoint(ctx.Creds.APIBaseURL),
			"ORQ_TRACE_MODE":    "facts",
			// ORQ_THREAD_ID is what orq's git hooks link commits to; the
			// plugin follows ORQ_ANTIGRAVITY_THREAD_ID, which only this
			// launcher sets, so an inherited ORQ_THREAD_ID cannot move an
			// unlaunched agy session onto another thread.
			"ORQ_THREAD_ID":             threadID,
			"ORQ_ANTIGRAVITY_THREAD_ID": threadID,
		},
		Warnings: append([]string{
			"Antigravity runs through orq with the orq API key; your Google plan and quota are not used.",
		}, warnings...),
		PreArgs: []string{"--model", resolved.GatewayModel},
	}
	if len(headers) > 0 {
		plan.Env[antigravityHeadersEnv] = mergeHeaderEnv(exported, ',', headers)
	}
	plan.Capture = CaptureMode(ctx.Flags)
	if plan.Capture == CaptureOff {
		plan.Env["ORQ_TRACE_DISABLED"] = "1"
	} else if !antigravityTracePluginInstalled(ctx.Getenv) {
		plan.Warnings = append(plan.Warnings, "Run `orq connect antigravity capture` to send session facts and commit links for Antigravity launches.")
	}
	if mcpURL(ctx) != "" {
		plan.Warnings = append(plan.Warnings, "the orq MCP server is not added for Antigravity launches; add it to agy's own MCP settings to use orq tools")
	}
	plan.Warnings = append(plan.Warnings, resolved.ModelWarnings...)
	return plan, nil
}

// antigravityTracePluginInstalled reports whether agy has the
// orq-trace-antigravity plugin, which sends a launch's facts and links.
func antigravityTracePluginInstalled(getenv func(string) string) bool {
	home := strings.TrimSpace(getenv("HOME"))
	if home == "" {
		var err error
		if home, err = os.UserHomeDir(); err != nil {
			return false
		}
	}
	_, err := os.Stat(filepath.Join(home, ".gemini", "config", "plugins", "orq-trace-antigravity", "hooks.json"))
	return err == nil
}
