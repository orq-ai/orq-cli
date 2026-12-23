package launch

import (
	"fmt"
	"slices"
	"strings"
)

// PromptMapping maps an agent-agnostic prompt flag (-p/--prompt) to the
// agent's own CLI syntax (e.g. `run "..."` for opencode, `exec ...` for
// codex). Agents without a mapping (claude) pass -p straight through.
type PromptMapping struct {
	Flags  []string
	ToArgs func(value string) []string
}

// ParseArgvOptions controls per-agent parsing behavior.
type ParseArgvOptions struct {
	Prompt              *PromptMapping
	AllowModels         bool
	AllowTrace          bool // capture flags plus Claude's --gateway/--no-gateway
	AllowCapture        bool // capture flags only: --capture, --otel, --no-otel
	AllowSubscription   bool
	AllowMCPAuth        bool // --mcp-auth env
	AllowRequestHeaders bool // --thread-id and --metadata
}

// CompletionFlags returns the launcher-owned flags matching toComplete for
// shell completion (cobra flag parsing is disabled, so cobra can't enumerate
// them itself). The list mirrors ParseArgv's cases; TestCompletionFlagsMatchParser
// asserts every entry is actually consumed by ParseArgv. Returns nil unless
// toComplete looks like a flag — anything else belongs to the agent's own CLI.
func CompletionFlags(def *AgentDef, toComplete string) []string {
	if !strings.HasPrefix(toComplete, "-") {
		return nil
	}
	flags := []string{"--model", "--base-url", "--no-fetch-models", "--mcp", "--no-mcp",
		"--no-skills", "--dry-run", "--help"}
	if def.AllowModels {
		flags = append(flags, "--models")
	}
	if def.Traceable {
		flags = append(flags, "--gateway", "--no-gateway", "--import-history", "--import-desktop-history", "--enable-desktop-import")
	}
	if def.Traceable || def.Capturable {
		flags = append(flags, "--capture", "--otel", "--no-otel", "--link-commits", "--no-link-commits")
	}
	if def.SubscriptionAuth {
		flags = append(flags, "--subscription")
	}
	if def.MCPEnvAuth {
		flags = append(flags, "--mcp-auth")
	}
	if def.RequestHeaders {
		flags = append(flags, "--thread-id", "--metadata")
	}
	if def.Prompt != nil {
		flags = append(flags, def.Prompt.Flags...)
	}
	var out []string
	for _, f := range flags {
		if strings.HasPrefix(f, toComplete) {
			out = append(out, f)
		}
	}
	return out
}

// ParseArgv is the one arg parser for all agents (subcommands run with
// cobra DisableFlagParsing). Launcher-owned flags (--model/--models/
// --base-url/--no-fetch-models/--mcp/--no-mcp/--mcp-auth/--thread-id/--metadata/
// --no-skills/--dry-run/-h, plus --gateway/--no-gateway for traceable agents and
// --capture/--otel/--no-otel for traceable and capturable ones) are recognized
// only at the FRONT of argv: the first arg the launcher doesn't own ends launcher
// parsing and everything from there on belongs to the agent verbatim.
// This keeps agent flags that collide with ours (codex's -p profile) reachable:
// `orq launch codex exec -p work` passes both to codex. A
// leading `--` ends launcher parsing explicitly; a later `--` is the agent's.
// Prompt-mapped flags (-p/--prompt) expand to the agent's own syntax (e.g.
// `run <text>`) and land at the front of the agent argv by construction.
func ParseArgv(argv []string, opts ParseArgvOptions) (GatewayFlags, []string, error) {
	// MCP is on, gateway routing on for traceable agents and capture for capturing ones.
	// Apply those defaults here so the struct's zero value stays off for direct callers.
	allowCapture := opts.AllowTrace || opts.AllowCapture
	flags := GatewayFlags{MCP: true, Router: opts.AllowTrace, Trace: allowCapture}
	var prompt []string

	takeValue := func(arg string, i *int) (string, error) {
		*i++
		if *i >= len(argv) || argv[*i] == "" || strings.HasPrefix(argv[*i], "-") {
			return "", fmt.Errorf("flag %s expects a value", arg)
		}
		return argv[*i], nil
	}
	// eqValue handles the --flag=value form; empty values are an error, not
	// passthrough.
	eqValue := func(arg, prefix string) (string, bool, error) {
		v, ok := strings.CutPrefix(arg, prefix)
		if !ok {
			return "", false, nil
		}
		if v == "" {
			return "", true, fmt.Errorf("flag %s expects a value", strings.TrimSuffix(prefix, "="))
		}
		return v, true, nil
	}

	mcpAuthGiven := false
	subscriptionGiven := false
	captureGiven := ""
	var otelGiven *bool
	linkCommits := true
	setters := map[string]func(string) error{
		"--mcp-auth": func(v string) error {
			mcpAuthGiven = true
			return setMCPAuth(&flags, v)
		},
		"--thread-id": func(v string) error { return setThreadID(&flags, v) },
		"--metadata":  func(v string) error { return addMetadata(&flags, v) },
	}
	if opts.AllowTrace {
		for _, name := range []string{"--import-history", "--import-desktop-history"} {
			setters[name] = func(v string) error {
				desktop := name == "--import-desktop-history"
				if len(flags.HistoryZips) > 0 && flags.DesktopHistory != desktop {
					return fmt.Errorf("choose one import destination per command")
				}
				flags.DesktopHistory = desktop
				flags.HistoryZips = append(flags.HistoryZips, v)
				return nil
			}
		}
	}
	if allowCapture {
		setters["--capture"] = func(v string) error {
			mode, err := parseCaptureMode(v)
			captureGiven = mode
			return err
		}
	}

	importOnly := true
	i := 0
scan:
	for ; i < len(argv); i++ {
		arg := argv[i]

		name, value, hasValue := strings.Cut(arg, "=")
		if name != "--import-history" && name != "--import-desktop-history" && arg != "--enable-desktop-import" && arg != "--dry-run" {
			importOnly = false
		}
		if set, ok := setters[name]; ok {
			var err error
			if !hasValue {
				value, err = takeValue(arg, &i)
			} else if value == "" {
				err = fmt.Errorf("flag %s expects a value", name)
			}
			if err == nil {
				err = set(value)
			}
			if err != nil {
				return flags, nil, err
			}
			continue
		}

		if v, ok, err := eqValue(arg, "--model="); ok {
			if err != nil {
				return flags, nil, err
			}
			flags.Model = v
			continue
		}
		if opts.AllowModels {
			if v, ok, err := eqValue(arg, "--models="); ok {
				if err != nil {
					return flags, nil, err
				}
				flags.Models = v
				continue
			}
		}
		if v, ok, err := eqValue(arg, "--base-url="); ok {
			if err != nil {
				return flags, nil, err
			}
			flags.BaseURL = v
			continue
		}

		switch {
		case arg == "--":
			i++ // explicit end of launcher flags; rest is the agent's
			break scan
		case arg == "-h" || arg == "--help":
			flags.Help = true
		case arg == "--model":
			v, err := takeValue(arg, &i)
			if err != nil {
				return flags, nil, err
			}
			flags.Model = v
		case opts.AllowModels && arg == "--models":
			v, err := takeValue(arg, &i)
			if err != nil {
				return flags, nil, err
			}
			flags.Models = v
		case arg == "--base-url":
			v, err := takeValue(arg, &i)
			if err != nil {
				return flags, nil, err
			}
			flags.BaseURL = v
		case arg == "--no-fetch-models":
			flags.NoFetchModels = true
		case arg == "--mcp":
			flags.MCP = true
		case arg == "--no-mcp":
			flags.MCP = false
		case arg == "--no-skills":
			flags.NoSkills = true
		case arg == "--dry-run":
			flags.DryRun = true
		case opts.AllowTrace && arg == "--enable-desktop-import":
			flags.EnableDesktopImport = true
		case opts.AllowTrace && arg == "--gateway":
			flags.Router = true
		case opts.AllowTrace && arg == "--no-gateway":
			flags.Router = false
		case allowCapture && arg == "--otel":
			on := true
			otelGiven = &on
		case allowCapture && arg == "--no-otel":
			off := false
			otelGiven = &off
		case allowCapture && arg == "--link-commits":
			linkCommits = true
		case allowCapture && arg == "--no-link-commits":
			linkCommits = false
		case opts.AllowSubscription && arg == "--subscription":
			flags.Subscription = true
		case arg == "--subscription":
			// An agent without subscription support gets an orq-owned refusal
			// instead of the flag being forwarded to an agent CLI that rejects it.
			subscriptionGiven = true
		case opts.Prompt != nil && slices.Contains(opts.Prompt.Flags, arg):
			v, err := takeValue(arg, &i)
			if err != nil {
				return flags, nil, err
			}
			prompt = opts.Prompt.ToArgs(v)
		default:
			break scan // first agent-owned arg; stop consuming
		}
	}

	if allowCapture {
		mode, err := resolveCapture(captureGiven, otelGiven, flags.Help)
		if err != nil {
			return flags, nil, err
		}
		flags.Trace = mode == CaptureWorkspace
		flags.LinkCommits = flags.Trace && linkCommits
	}

	// Help wins over a conflict between flags; a bad flag value has already failed above.
	if !flags.Help {
		if slices.Contains(flags.HistoryZips, "auto") && (!flags.DesktopHistory || len(flags.HistoryZips) != 1 || flags.DryRun) {
			return flags, nil, fmt.Errorf("auto requires --import-desktop-history alone or with --enable-desktop-import. Use a local ZIP for --dry-run")
		}
		if flags.EnableDesktopImport && !flags.DesktopHistory {
			return flags, nil, fmt.Errorf("--enable-desktop-import requires --import-desktop-history <zip>")
		}
		if len(flags.HistoryZips) > 0 && !importOnly {
			return flags, nil, fmt.Errorf("use history import flags with only export ZIPs and optional --dry-run, separately from Claude Code arguments")
		}
		if err := checkSessionFlags(flags, mcpAuthGiven, subscriptionGiven, opts); err != nil {
			return flags, nil, err
		}
	}

	passthrough := append(prompt, argv[i:]...)
	if len(passthrough) == 0 {
		passthrough = nil
	}
	return flags, passthrough, nil
}

// Capture modes for --capture. Workspace sends the session to the orq
// workspace, off keeps it out, local is reserved for the local catalog.
const (
	CaptureWorkspace = "workspace"
	CaptureOff       = "off"
	CaptureLocal     = "local"
)

func parseCaptureMode(v string) (string, error) {
	switch v {
	case CaptureWorkspace, CaptureOff:
		return v, nil
	case CaptureLocal:
		return "", fmt.Errorf("local capture needs the local catalog; not available yet")
	}
	return "", fmt.Errorf("--capture expects workspace or off; got %q", v)
}

// resolveCapture picks the capture mode from --capture and the --otel/--no-otel
// compatibility flags, which map to workspace and off. Two that disagree are an
// error, except under --help.
func resolveCapture(capture string, otel *bool, help bool) (string, error) {
	fromOtel := ""
	if otel != nil {
		fromOtel = CaptureOff
		if *otel {
			fromOtel = CaptureWorkspace
		}
	}
	switch {
	case capture != "" && fromOtel != "" && capture != fromOtel && !help:
		flag := "--no-otel"
		if *otel {
			flag = "--otel"
		}
		return "", fmt.Errorf("--capture %s and %s disagree; drop one", capture, flag)
	case capture != "":
		return capture, nil
	case fromOtel != "":
		return fromOtel, nil
	}
	return CaptureWorkspace, nil
}

// CaptureMode is the capture mode a launch resolved to.
func CaptureMode(flags GatewayFlags) string {
	if flags.Trace {
		return CaptureWorkspace
	}
	return CaptureOff
}
