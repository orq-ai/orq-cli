package launch

import (
	"embed"
	"fmt"
	"io/fs"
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

func antigravityAgent() AgentDef {
	return AgentDef{
		Name:           "antigravity",
		Binary:         "agy",
		Label:          "Antigravity CLI",
		InstallHint:    "Install the Antigravity CLI from https://antigravity.google/docs/cli",
		FetchesModels:  true,
		RequestHeaders: true,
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
	threadID := firstNonEmpty(ctx.Flags.ThreadID, exportedThreadID(exported))
	headers := threadHeaders(ctx.Flags)
	if id := generatedThreadID(ctx.Flags, exported); id != "" {
		threadID = id
		headers = append(headers, RequestHeader{Name: threadIDHeader, Value: id})
	}

	plan := &LaunchPlan{
		Env: map[string]string{
			"AGY_LLM_GATEWAY_URL":     resolved.BaseURL,
			"AGY_LLM_GATEWAY_API_KEY": ctx.Creds.APIKey,
			"AGY_LLM_GATEWAY_MODELS":  strings.Join(resolved.GatewayModels, ","),
			"ORQ_API_KEY":             ctx.Creds.APIKey,
			"ORQ_SERVER":              ctx.Creds.APIBaseURL,
			"ORQ_TRACE_MODE":          "facts",
			"ORQ_THREAD_ID":           threadID,
		},
		Warnings: []string{
			"Antigravity runs through orq with the orq API key; your Google plan and quota are not used.",
			fmt.Sprintf("this launch groups its model calls under thread id %s; pass --thread-id to choose your own", threadID),
		},
		PreArgs: []string{"--model", resolved.GatewayModel},
	}
	if len(headers) > 0 {
		plan.Env[antigravityHeadersEnv] = mergeHeaderEnv(exported, ',', headers)
	}
	if mcpURL(ctx) != "" {
		plan.Warnings = append(plan.Warnings, "the orq MCP server is not added for Antigravity launches; add it to agy's own MCP settings to use orq tools")
	}
	plan.Warnings = append(plan.Warnings, resolved.ModelWarnings...)
	return plan, nil
}
