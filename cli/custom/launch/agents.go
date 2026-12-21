package launch

import (
	"fmt"
	"slices"
	"strings"
)

// AgentContext is everything an agent's Resolve needs, with injectable seams
// for environment, home, filesystem, and network behavior.
type AgentContext struct {
	Creds       *Credentials
	Getenv      func(string) string
	Flags       GatewayFlags
	Passthrough []string     // arguments forwarded to the agent
	Fetch       ModelFetcher // nil → FetchEnabledModels

	// ExecProbe runs a helper command and returns its stdout (codex model
	// catalog).
	ExecProbe func(binary string, args ...string) (string, error)
	HomeDir   func() (string, error)
	Symlink   func(oldname, newname string) error
	Hooks     Hooks
	// GitRemote returns the working directory's origin with credentials
	// removed; nil sends no repository header.
	GitRemote func() string
}

// TempDir is a host directory holding config the agent reads. Declaring it lets
// the dry-run report it and Cleanup remove it.
type TempDir struct {
	HostPath string
}

// LaunchPlan is a fully resolved agent invocation.
type LaunchPlan struct {
	PreArgs  []string          // inserted before user args (codex -c overrides)
	Env      map[string]string // exact env; empty-string values are preserved
	TempDirs []TempDir
	Warnings []string
	// Capture is the session capture mode a dry run reports; empty for agents
	// without --capture.
	Capture string
	// Notes describe what a real run would do that this one did not. Only
	// --dry-run fills them in, and only printDryRun prints them.
	Notes   []string
	Cleanup func()
}

// AddCleanup chains a cleanup onto whatever the plan already has. Assigning
// Cleanup directly drops the previous one, which is how a temp directory gets
// left behind.
func (p *LaunchPlan) AddCleanup(fn func()) {
	if fn == nil {
		return
	}
	prev := p.Cleanup
	p.Cleanup = func() {
		fn()
		if prev != nil {
			prev()
		}
	}
}

// AgentDef describes one launchable coding agent.
type AgentDef struct {
	Name string
	// Aliases are other names the agent answers to in launch and connect,
	// such as its binary's name.
	Aliases     []string
	Binary      string
	Label       string
	InstallHint string
	AllowModels bool
	// FetchesModels reports whether Resolve reads the gateway catalogue, and
	// therefore whether --no-fetch-models does anything. claude speaks the
	// anthropic-native endpoint and resolves its model from env/defaults, so
	// advertising the flag for it promised a knob that did nothing.
	FetchesModels bool
	// Traceable agents capture the session into orq unless --no-otel declines
	// it, and route through the gateway unless --no-gateway is set. claude is
	// the only one today, and the help text for both flags is written for it:
	// a second agent setting this has to move that copy onto AgentDef first.
	Traceable bool
	// Capturable agents take only --capture/--otel/--no-otel, on by default, with
	// CaptureHelp as their help text: the Traceable copy is Claude's.
	Capturable  bool
	CaptureHelp string
	// SubscriptionAuth agents accept --subscription: the agent keeps its own subscription login (ChatGPT, Claude) as the model credential and calls still go through the gateway.
	SubscriptionAuth bool
	// SubscriptionServes is the model prefix that subscription can bill, for
	// the --subscription help of a SubscriptionAuth agent.
	SubscriptionServes string
	// MCPEnvAuth agents accept --mcp-auth env: launch can write their session MCP entry with a reference to ORQ_API_KEY.
	MCPEnvAuth bool
	// RequestHeaders agents accept --thread-id and --metadata: launch can make them send those headers on their model calls.
	RequestHeaders bool
	// HelpRoute and HelpModel name the router surface an agent speaks in
	// `orq launch <agent> --help`, for the two that are not on the shared
	// OpenAI-compatible one (claude, gemini). Build HelpRoute with helpRoute
	// rather than spelling the path out, so the help cannot go on naming a
	// route the agent no longer resolves.
	HelpRoute string
	HelpModel string
	Prompt    *PromptMapping
	Resolve   func(*AgentContext) (*LaunchPlan, error)
}

// ParseOptions is the one mapping from an agent to its parser options, so the
// launch itself, the help check and the completion test cannot disagree.
func (def *AgentDef) ParseOptions() ParseArgvOptions {
	return ParseArgvOptions{
		Prompt:              def.Prompt,
		AllowModels:         def.AllowModels,
		AllowTrace:          def.Traceable,
		AllowCapture:        def.Capturable,
		AllowSubscription:   def.SubscriptionAuth,
		AllowMCPAuth:        def.MCPEnvAuth,
		AllowRequestHeaders: def.RequestHeaders,
	}
}

// helpRoute names a native API surface on the orq.ai AI Router, deriving the
// path from the gateway URL the agent actually resolves to.
func helpRoute(api, gatewayURL string) string {
	return fmt.Sprintf("the orq.ai AI Router, %s-native API (%s)", api, strings.TrimPrefix(gatewayURL, DefaultGatewayAPIBaseURL))
}

// Agents returns the registry, ordered for help output.
func Agents() []AgentDef {
	return []AgentDef{
		claudeAgent(),
		codexAgent(),
		opencodeAgent(),
		kiloAgent(),
		kimiAgent(),
		piAgent(),
		ompAgent(),
		copilotAgent(),
		geminiAgent(),
		antigravityAgent(),
	}
}

// FindAgent looks up an agent by name.
func FindAgent(name string) *AgentDef {
	for _, def := range Agents() {
		if def.Name == name || slices.Contains(def.Aliases, name) {
			return &def
		}
	}
	return nil
}
