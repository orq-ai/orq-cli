package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
	"orq/cli/custom/skills"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

const (
	capGateway = "gateway"
	// capCapture matches `orq launch --capture`, so connect, setup and launch
	// use one word for session capture. capOtelAlias is the old name, still
	// accepted as a positional and as --otel/--no-otel so scripts keep working.
	capCapture   = "capture"
	capOtelAlias = "otel"
	capSkills    = "skills"
	capMCP       = "mcp"
)

var connectCapabilities = []string{capGateway, capCapture, capSkills, capMCP}

// partitionConnectArgs splits positional args into agent IDs and capability
// names. The registry owns the agent namespace, so the two sets cannot collide.
func partitionConnectArgs(args []string) (agents, caps []string, err error) {
	known := map[string]bool{}
	for _, id := range agentIDs() {
		known[id] = true
	}
	aliasOf := map[string]string{}
	for _, def := range launch.Agents() {
		for _, alias := range def.Aliases {
			if known[def.Name] {
				aliasOf[alias] = def.Name
			}
		}
	}
	isCap := map[string]bool{}
	for _, c := range connectCapabilities {
		isCap[c] = true
	}
	seen := map[string]bool{}
	for _, a := range args {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == capOtelAlias {
			a = capCapture
		}
		if id, ok := aliasOf[a]; ok {
			a = id
		}
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		switch {
		case known[a]:
			agents = append(agents, a)
		case isCap[a]:
			caps = append(caps, a)
		default:
			return nil, nil, fmt.Errorf("%q is neither an agent (%s) nor a capability (%s)",
				a, strings.Join(agentIDs(), ", "), strings.Join(connectCapabilities, ", "))
		}
	}
	return agents, caps, nil
}

// availableCapabilities is what a bare `orq connect`, `connect status` or
// `orq disconnect` covers: every capability that is actually built. Naming no
// capability asks about the machine, not about the gateway — a bare
// status that reports only the gateway makes a false statement about a
// machine carrying installed skills, and a bare `disconnect` that removes only
// the gateway cannot undo what a bare `connect` wrote.
//
// Every capability the commands parse is built, so this is the parse
// vocabulary itself, copied because callers narrow the slice they get.
func availableCapabilities() []string { return slices.Clone(connectCapabilities) }

// detectedAgents lists the agents on this machine that connect can act on for
// the gateway. claude is installed on plenty of machines and has no gateway
// provider config — it reads the endpoint from its environment — so offering
// it, or reporting it as "not wired", promises a wire that cannot exist.
func detectedAgents() []string {
	var out []string
	for _, spec := range agentRegistry() {
		if spec.writeProvider != nil && spec.detect() && (!spec.gatewayOptIn || gatewayWired(spec)) {
			out = append(out, spec.ID)
		}
	}
	return out
}

// agentReceives answers "can this agent receive one of these capabilities?",
// which is a different question per capability: the gateway needs a provider
// config to write, skills need a directory the agent reads, mcp needs an entry
// writer. Filtering all three on writeProvider left claude — the one agent that
// receives skills and an MCP entry but has no provider config, and the most
// common machine there is — out of every bare skills or mcp run.
//
// Shared with setup's agent picker so the wizard and the bare command offer the
// same set; two copies of this rule drifted into exactly the bug above.
func agentReceives(spec agentSpec, caps []string) bool {
	return (hasCap(caps, capGateway) && spec.writeProvider != nil) ||
		(hasCap(caps, capSkills) && skills.Receives(spec.ID)) ||
		(hasCap(caps, capMCP) && spec.writeMCP != nil) ||
		(hasCap(caps, capCapture) && spec.receivesOtel())
}

// agentReceivesByDefault is agentReceives for a run that did not name the
// agent: an opt-in agent's gateway only counts once it is already wired, so
// status and disconnect still find it and nothing else volunteers it.
func agentReceivesByDefault(spec agentSpec, caps []string) bool {
	if spec.gatewayOptIn && hasCap(caps, capGateway) && !gatewayWired(spec) {
		caps = slices.DeleteFunc(slices.Clone(caps), func(c string) bool { return c == capGateway })
	}
	return agentReceives(spec, caps)
}

func gatewayWired(spec agentSpec) bool {
	_, wired := wiredPath(spec.providerConfig, spec.providerPresent)
	return wired
}

// agentsToConnect is the agent set a bare command writes to.
func agentsToConnect(caps []string) []string {
	var out []string
	for _, spec := range agentRegistry() {
		if spec.detect() && agentReceivesByDefault(spec, caps) {
			out = append(out, spec.ID)
		}
	}
	return out
}

// agentsToInspect is the agent set a bare `connect status` or `disconnect` acts on:
// what agentsToConnect would write to, plus what the manifest says was already
// written. Detection answers "what can I add to"; only the manifest answers
// "what have I got", and an agent that received skills and was then
// uninstalled must stay removable rather than becoming permanently orphaned.
//
// The union is deliberately one-directional: the manifest never widens the set
// connect writes to, so a recorded-but-uninstalled agent can be inspected and
// removed without a bare `orq connect` reviving config for a tool the user no
// longer has.
func agentsToInspect(caps []string) []string {
	out := agentsToConnect(caps)
	if !hasCap(caps, capSkills) {
		return out
	}
	seen := map[string]bool{}
	for _, id := range out {
		seen[id] = true
	}
	for _, id := range manifestSkillAgents() {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// manifestSkillAgents lists the agents the manifest records non-session skill
// links for. A link with an empty Agent is the shared agents-spec directory,
// which no single agent owns; it is attributed to every shared reader, since
// naming any one of them is what reaches it (the same membership rule Remove
// and reportBrokenSkillLinks apply).
func manifestSkillAgents() []string {
	m, err := skills.LoadManifest()
	if err != nil || m == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, l := range m.Links {
		if l.Session {
			continue
		}
		if l.Agent != "" {
			add(l.Agent)
			continue
		}
		for _, id := range agentIDs() {
			if skills.SharedReader(id) {
				add(id)
			}
		}
	}
	return out
}

// credentialFreeCaps is what is left of a request once the credential is known
// to be unavailable: everything this binary can still do from its own contents.
func credentialFreeCaps(caps []string) []string {
	var out []string
	for _, c := range caps {
		if credentialFreeCap(c) {
			out = append(out, c)
		}
	}
	return out
}

// capCapture joins them: the settings write is local file I/O and remains useful
// offline even when no durable credential is available.
func credentialFreeCap(c string) bool { return c == capSkills || c == capMCP || c == capCapture }

// capsNeedCredential reports whether any requested capability talks to orq.
// Skills are embedded in this binary and unpack onto the local filesystem, so
// asking for a credential before installing them stands a network prompt in
// front of an operation that is pure file I/O — and makes the offline install
// the spec promises impossible. An MCP entry is credential-free for a different
// reason: it is a URL and nothing else, and the agent logs in to that server
// itself over OAuth, so nothing this command writes needs a key either. Native
// telemetry can also write its non-secret exporter settings without a key, then
// warns when no durable auth value can be configured.
func capsNeedCredential(caps []string) bool {
	for _, c := range caps {
		if !credentialFreeCap(c) {
			return true
		}
	}
	return false
}

// validateCapabilities checks `orq setup --capability` values against the same
// grammar `orq connect` enforces on its positional arguments. It reuses
// partitionConnectArgs rather than repeating the capability list, so the two
// entry points cannot drift: `orq connect claude bogus` errored while
// `orq setup --capability bogus` accepted the value and then silently wired
// nothing at all.
//
// An agent name is rejected too: the flag names capabilities, and `--capability
// claude` would otherwise parse into an empty capability set and connect
// nothing, which is the same silent no-op by another route.
func validateCapabilities(caps []string) ([]string, error) {
	agents, out, err := partitionConnectArgs(caps)
	if err != nil {
		return nil, err
	}
	if len(agents) > 0 {
		return nil, fmt.Errorf("--capability takes a capability (%s), not an agent: %s",
			strings.Join(connectCapabilities, ", "), strings.Join(agents, ", "))
	}
	return out, nil
}

// nothingWired keeps the claim as narrow as the question: naming agents asks
// about those agents, so answering "nothing wired on this machine" overstates
// what was looked at.
func nothingWired(named bool, agents []string) string {
	if !named {
		return "nothing wired on this machine"
	}
	return "nothing wired for " + strings.Join(agents, ", ")
}

// reportUnwirableAgents warns about the named agents that cannot receive a
// requested capability — claude has no provider config, pi has no MCP support —
// so a request never says nothing and never falls through to "detected but not
// wired" for a wire that cannot exist. The same messages runConnect prints, for
// the same reason.
//
// It only drops the agent from the returned set when every requested capability
// is one that agent cannot receive: then there is nothing left to do for it, so
// dropping it is the whole story. A request combining an unreachable capability
// with a reachable one — claude with gateway and skills, most concretely — must
// keep the agent in play; each capability's own per-agent logic already no-ops
// cleanly on a nil writer (see wiredPath). Dropping the agent there would
// silently discard the capabilities it can receive along with the one it cannot.
func reportUnwirableAgents(rep *reporter, agents, caps []string) []string {
	var out []string
	for _, id := range agents {
		gaps := capabilityGaps(id, caps)
		for _, gap := range gaps {
			rep.info("%-8s %s — nothing to configure", id, gap.reason)
		}
		// Each gap is a requested capability, so as many gaps as capabilities
		// means nothing is left for this agent.
		if len(gaps) > 0 && len(gaps) == len(caps) {
			continue
		}
		out = append(out, id)
	}
	return out
}

// capabilityGap is a requested capability an agent has nothing to configure for.
type capabilityGap struct {
	Agent      string `json:"agent"`
	Capability string `json:"capability"`
	reason     string
}

func capabilityGaps(id string, caps []string) []capabilityGap {
	spec, ok := lookupAgent(id)
	if !ok {
		return nil
	}
	var gaps []capabilityGap
	add := func(capability string, lacking bool, reason string) {
		if lacking && hasCap(caps, capability) {
			gaps = append(gaps, capabilityGap{Agent: id, Capability: capability, reason: reason})
		}
	}
	add(capGateway, spec.writeProvider == nil, "no gateway provider config for this agent")
	add(capMCP, spec.writeMCP == nil, "no MCP support in this agent")
	add(capCapture, !spec.receivesOtel(), "no native OTel settings for this agent")
	return gaps
}

func NewConnectCommand() *cobra.Command {
	opts := setupOptions{}
	dryRun := false
	status := false
	var capSel *capabilitySelection

	cmd := &cobra.Command{
		Use:   "connect [agent...] [capability...]",
		Short: "Wire coding agents to orq permanently",
		Long: bartolocli.Markdown(`Registers orq with the coding agents on this machine. No agents ` +
			`named means every detected agent; no capability named means every capability below.

Capabilities:

  gateway   Routes the agent's model calls through the orq AI Gateway, by writing a
            provider entry into the agent's own config file. Needs a credential.
  skills    Installs the orq skills — the instructions that teach an agent how to
            use orq — into the skills directory that agent reads (~/.claude/skills
            and the equivalents). They ship inside this binary, so this needs no
            credential and works offline.
  mcp       Registers the orq MCP server in the agent's own MCP config, so every
            session can reach your workspace's tools. The entry is a URL and
            nothing else: the agent logs in to the server itself, over OAuth, so
            this needs no credential either.
  capture   Captures coding sessions as orq threads ('otel' still works). For Claude Code it configures
            the native metrics and logs exporters and installs the orq-trace
            plugin; for Codex it installs the orq-trace-codex plugin and stores its
            API key under CODEX_HOME; for OpenCode it lists the orq-trace-opencode
            plugin in opencode.json; for Pi it installs the orq-trace-pi extension
            with 'pi install' and stores its API key in pi's agent dir; for
            Antigravity it copies the orq-trace-antigravity plugin into
            ~/.gemini/config/plugins and stores its API key in ~/.gemini/orq. All
            five need a durable credential; without one, nothing is written.
            Inside a git repository it also offers
            'orq threads git setup', which links commits to the captured threads.

` + "`mcp`" + ` is written machine-wide by default. ` + "`--local`" + ` writes it into this project
instead, for the agents that read a project config (Claude Code, Codex, Kimi Code, OpenCode, Kilo and Cursor).

` + "`orq skills`" + ` is a different command and a different noun: it manages skill entities on the
orq platform. The ` + "`skills`" + ` capability here installs files into your agents' own skills
directories.

Each capability also has a flag pair, so one command can choose everything
without the menu an interactive run shows: ` + "`--gateway`" + ` adds one, ` + "`--no-capture`" + ` leaves
one out. Named capabilities are the whole set; with none named, every
capability is, minus the ` + "`--no-`" + ` ones:

  orq connect claude --gateway --subscription --no-capture --mcp

Claude's gateway is never part of the default set. It writes the routing
` + "`orq launch claude`" + ` sets per session into ~/.claude/settings.json, which every
Claude Code session reads, so it is wired only when asked for. With
` + "`--subscription`" + ` Claude keeps its own login and its subscription pays; without
it, the API key's workspace does. Only agents with a supported subscription (` + subscriptionAgentList() + `)
honor ` + "`--subscription`" + `; every other agent bills to the orq workspace.

Reuses the credential from ` + "`orq setup`" + ` when there is one. With no credential at all, an ` +
			`interactive run offers to log in and mint one. Undo with ` + "`orq disconnect`" + `. ` +
			`For a single throwaway session, use ` + "`orq launch`" + `.

Agents: ` + strings.Join(agentIDs(), ", ") + `.`),
		// Stated because of the status subcommand: run as a root, cobra would
		// otherwise read an agent name as an unknown subcommand.
		Args:         cobra.ArbitraryArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if status {
				Warn("`orq connect --status` is deprecated and will be removed in a future release; use `orq connect status` instead")
				return runConnectStatus(cmd, &opts, args)
			}
			opts.capSel = capSel
			return runConnect(cmd, &opts, args, dryRun)
		},
	}
	capSel = addCapabilityFlags(cmd.Flags())

	f := cmd.Flags()
	f.StringVar(&opts.apiKey, "api-key", "", "Use this API key instead of the saved one. Gateway wiring may save a copy for the agent.")
	f.BoolVarP(&opts.yes, "yes", "y", false, "Answer yes to every confirmation instead of being asked")
	f.BoolVar(&opts.useLoginToken, "use-login-token", false, "capture: with no durable API key, write the login token instead (traces stop when it expires, in about an hour)")
	f.BoolVar(&dryRun, "dry-run", false, "Show the files that would change, write nothing")
	f.BoolVar(&status, "status", false, "Deprecated: use `orq connect status`")
	_ = f.MarkHidden("status")
	f.BoolVar(&opts.subscription, "subscription", false, subscriptionFlagHelp())
	addScopeFlags(f, &opts)
	cmd.AddCommand(newConnectStatusCommand())
	return cmd
}

func newConnectStatusCommand() *cobra.Command {
	opts := setupOptions{}
	cmd := &cobra.Command{
		Use:   "status [agent...] [capability...]",
		Short: "Show what is wired on this machine, change nothing",
		Long: bartolocli.Markdown(`Shows which coding agents orq is wired into, from both scopes. Name agents or ` +
			`capabilities to narrow it: ` + "`orq connect status claude mcp`" + `.

Agents: ` + strings.Join(agentIDs(), ", ") + `.

Capabilities: ` + strings.Join(availableCapabilities(), ", ") + `.

With ` + "`-o json`" + `, or off a terminal, the result is ` +
			"`{\"wired\": [{agent, capability, scope, workspace, path, status, warning}], \"unwired\": [agent], " +
			"\"unsupported\": [{agent, capability}], \"warnings\": [message]}`" + `. ` +
			`A wired agent is "shared" for the skills directory no single agent owns. status is pass or warn, ` +
			`and empty row fields are left out. warnings says why a row is warn; they are also written to stderr. ` +
			"`--jmespath` filters this object, at a terminal too."),
		Args:         cobra.ArbitraryArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConnectStatus(cmd, &opts, args)
		},
	}
	// Accepted so that `connect --status --local` still parses in its new
	// spelling. Neither filters the report, so help does not offer them.
	addScopeFlags(cmd.Flags(), &opts)
	_ = cmd.Flags().MarkHidden("global")
	_ = cmd.Flags().MarkHidden("local")
	return cmd
}

// addScopeFlags declares --global/--local once for both verbs. The mcp
// capability writes into the scope they name today, and RES-1437 gives skills
// the same treatment through these same flags rather than a second pair.
func addScopeFlags(f *pflag.FlagSet, opts *setupOptions) {
	// Var, not BoolVar: both flags drive one tri-state field, so "--global
	// --local" fails at parse time and no reader downstream can observe a
	// scope that is two things at once. NoOptDefVal keeps them boolean flags
	// the user types bare.
	f.Var(&scopeFlag{&opts.scope, scopeGlobal}, "global", "Write to the machine-wide config (the default)")
	f.Var(&scopeFlag{&opts.scope, scopeLocal}, "local", "Write to this project only")
	f.Lookup("global").NoOptDefVal = "true"
	f.Lookup("local").NoOptDefVal = "true"
}

// statusEntry is one row of `connect status -o json`. Agent is "shared" for the
// agents-spec skills directory, which no single agent owns.
type statusEntry struct {
	Agent      string `json:"agent"`
	Capability string `json:"capability"`
	Scope      string `json:"scope,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	Path       string `json:"path"`
	Status     string `json:"status"`
	Warning    string `json:"warning,omitempty"`
}

type statusReport struct {
	Wired       []statusEntry   `json:"wired"`
	Unwired     []string        `json:"unwired"`
	Unsupported []capabilityGap `json:"unsupported"`
	// Warnings is every warning the run printed, so a warn row has its reason.
	Warnings []string `json:"warnings"`
}

// runConnectStatus is the read-only view of on-disk wiring. It never prompts and
// never authenticates; it exits non-zero only on an argument it cannot parse.
//
// A person gets the report on stdout. A script gets statusReport there instead,
// with the warnings repeated on stderr.
func runConnectStatus(cmd *cobra.Command, opts *setupOptions, args []string) error {
	if err := applyGlobalFlags(opts); err != nil {
		return err
	}
	rep := newReporter(opts.unattended)
	agents, caps, err := partitionConnectArgs(args)
	if err != nil {
		return err
	}
	namedCaps := caps
	if len(caps) == 0 {
		caps = availableCapabilities()
	}
	// Before the report moves to stdout: a complaint about a flag is not part of it.
	if err := checkScopeFlags(rep, opts, caps); err != nil {
		return err
	}
	flagWarnings := len(rep.warnings)
	human := wantsHumanView(cmd)
	if human {
		rep.w = bartolocli.Stdout
	}
	report := statusReport{Wired: []statusEntry{}, Unwired: []string{}, Unsupported: []capabilityGap{}, Warnings: []string{}}
	named := len(agents) > 0
	if !named {
		agents = agentsToInspect(caps)
	} else {
		for _, id := range agents {
			report.Unsupported = append(report.Unsupported, capabilityGaps(id, caps)...)
		}
		if agents = reportUnwirableAgents(rep, agents, caps); len(agents) == 0 {
			if !human {
				return emit(report)
			}
			return nil
		}
	}
	// Status is a read operation: report entries from both scopes regardless of
	// which write scope flags the caller supplied. The flags are still validated
	// above so contradictory input cannot silently win by precedence.
	statusOpts := *opts
	statusOpts.scope = scopeUnset
	wired := wiredTargets(agents, caps, &statusOpts)
	override := claudeRouteOverride(agents, caps)
	for i := range wired {
		if override != "" && wired[i].agent == "claude" && wired[i].capability == capGateway {
			wired[i].status = "warn"
		}
	}
	if len(wired) == 0 && human {
		rep.info(nothingWired(named, agents))
	}
	byAgent := map[string][]wiredTarget{}
	var order []string
	for _, w := range wired {
		// The shared agents-spec directory has no single owner, so it is
		// reported under its own heading rather than attributed to one agent.
		key := w.agent
		if key == "" {
			key = "shared"
		}
		if _, seen := byAgent[key]; !seen {
			order = append(order, key)
		}
		byAgent[key] = append(byAgent[key], w)
		report.Wired = append(report.Wired, statusEntry{Agent: key, Capability: w.capability, Scope: w.scope,
			Workspace: w.workspace, Path: w.path, Status: w.status, Warning: w.warning})
	}
	if human {
		printWiredTable(rep, order, byAgent)
	}
	// Scoped like the rest of this function: `connect status kimi` naming only
	// kimi, or a run that never asked about skills at all, must not surface
	// another agent's or another capability's broken links.
	if hasCap(caps, capSkills) {
		if human {
			reportSkillsVersion(rep, agents)
		}
		reportBrokenSkillLinks(rep, agents)
	}
	if hasCap(caps, capGateway) {
		reportGatewayWarnings(rep, wired, override)
	}
	if hasCap(caps, capCapture) {
		reportOtelWarnings(rep, agents)
	}
	isWired := map[string]bool{}
	for _, w := range wired {
		if w.agent != "" {
			isWired[w.agent] = true
			continue
		}
		// The shared skills row wires every shared reader that was asked about.
		for _, id := range agents {
			if skills.SharedReader(id) {
				isWired[id] = true
			}
		}
	}
	// Scoped to what was asked about: `connect status codex` reporting on kimi is an
	// answer to a question nobody asked.
	var unwired []string
	for _, id := range agents {
		if !isWired[id] {
			unwired = append(unwired, id)
		}
	}
	if !human {
		report.Unwired = append(report.Unwired, unwired...)
		report.Warnings = append(report.Warnings, rep.warnings[flagWarnings:]...)
		return emit(report)
	}
	if len(unwired) > 0 {
		if len(wired) > 0 {
			rep.blank()
		}
		// No agent named on the command means every detected agent. The
		// capabilities asked about carry over, so the fix wires only those.
		target := ""
		if named || len(unwired) < len(agents) {
			target = " " + strings.Join(unwired, " ")
		}
		if len(namedCaps) > 0 {
			target += " " + strings.Join(namedCaps, " ")
		}
		rep.info("detected but not wired: %s. Run `orq connect%s` to wire them", strings.Join(unwired, ", "), target)
	}
	return nil
}

// loginTokenConfigured is the status of an exporter whose bearer is the login
// session's token.
const loginTokenConfigured = "configured with a login token, which stops working about an hour after it was written — rerun with a durable key"

// reportOtelWarnings names why an otel row carries a warn glyph (an unreadable
// config or a login-token bearer), the way reportBrokenSkillLinks does for skills. The table has room for a state
// but not a cause, and a warned row without one is a warning nobody can act
// on.
func reportOtelWarnings(rep *reporter, agents []string) {
	for _, id := range agents {
		spec, ok := lookupAgent(id)
		if !ok || spec.otelConfig == nil {
			continue
		}
		path, err := spec.otelConfig(true)
		if err != nil || path == "" {
			continue
		}
		if spec.otelPresent != nil {
			on, err := spec.otelPresent(path)
			switch {
			case err != nil:
				rep.warn("%-8s %-9s %v", id, capCapture, err)
			case on && otelLoginToken(path):
				rep.warn("%-8s %-9s %s", id, capCapture, loginTokenConfigured)
			}
		}
		if spec.tracePluginWired != nil {
			if _, err := spec.tracePluginWired(path); err != nil {
				rep.warn("%-8s %-9s %v", id, capCapture, err)
			}
		}
	}
}

// claudeRouteOverride is the warning for a settings source that overrides
// Claude's route, wired or not. "" when there is none or it was not asked about.
func claudeRouteOverride(agents, caps []string) string {
	if !hasCap(caps, capGateway) || !slices.Contains(agents, "claude") {
		return ""
	}
	path, err := launch.ClaudeSettingsPath(os.Getenv)
	if err != nil {
		return ""
	}
	return claudeBaseURLOverrideWarning(path)
}

// reportGatewayWarnings says why a gateway row carries a warning.
func reportGatewayWarnings(rep *reporter, wired []wiredTarget, override string) {
	for _, w := range wired {
		if w.capability == capGateway && w.warning != "" {
			rep.warn("%-8s %-9s %s", w.agent, capGateway, w.warning)
		}
	}
	if override != "" {
		rep.warn("%-8s %-9s %s", "claude", capGateway, override)
	}
}

// printWiredTable prints one row per capability, with the agent name on the
// first of its group: repeating it on every row is noise the alignment already
// carries.
func printWiredTable(rep *reporter, order []string, byAgent map[string][]wiredTarget) {
	if len(order) == 0 {
		return
	}
	// gateway carries no scope, and only gateway carries a workspace, so a
	// machine wired for one alone gets no empty column for the other.
	scoped, workspaced := false, false
	for _, agent := range order {
		for _, w := range byAgent[agent] {
			if w.scope != "" {
				scoped = true
			}
			if w.workspace != "" {
				workspaced = true
			}
		}
	}
	headers := []string{"AGENT", "CAPABILITY"}
	if scoped {
		headers = append(headers, "SCOPE")
	}
	if workspaced {
		headers = append(headers, "WORKSPACE")
	}
	headers = append(headers, "LOCATION")
	var rows []tableRow
	for _, agent := range order {
		for i, w := range byAgent[agent] {
			name := agent
			if i > 0 {
				name = ""
			}
			cells := []string{name, w.capability}
			if scoped {
				cells = append(cells, w.scope)
			}
			if workspaced {
				cells = append(cells, w.workspace)
			}
			cells = append(cells, tilde(w.path))
			rows = append(rows, tableRow{marker: statusGlyph(w.status), cells: cells})
		}
	}
	printTable(rep.w, headers, rows)
}

func runConnect(cmd *cobra.Command, opts *setupOptions, args []string, dryRun bool) error {
	if err := applyGlobalFlags(opts); err != nil {
		return err
	}
	rep := newReporter(opts.unattended)

	agents, positional, err := partitionConnectArgs(args)
	if err != nil {
		return err
	}
	caps, explicit, err := resolveConnectCaps(positional, opts.capSel)
	if err != nil {
		return err
	}
	opts.gatewayExplicit = gatewayNamed(positional, opts.capSel)
	// --subscription is a statement about the gateway, so it asks for one.
	if opts.subscription {
		if explicit && !hasCap(caps, capGateway) {
			return fmt.Errorf("--subscription bills routed model calls, so it needs the gateway; drop --no-gateway or add --gateway")
		}
		opts.gatewayExplicit = true
		explicit = true
	}
	// Anything said about capabilities on the command line is the answer;
	// only a run that said nothing, and can ask, gets the menu.
	menu := !explicit && !opts.yes && !opts.noInput && !dryRun && canOfferPrompts(cmd)
	if !menu {
		if err := checkScopeFlags(rep, opts, caps); err != nil {
			return err
		}
	}
	// Naming an agent is the intent; leaving it bare is not, so ask rather than
	// act on every agent the machine happens to have.
	opts.agentsChosen = len(agents) > 0
	if len(agents) == 0 {
		detected := agentsToConnect(caps)
		if len(detected) == 0 {
			rep.info("no coding agents detected — name one: orq connect <%s>", strings.Join(agentIDs(), "|"))
			return nil
		}
		switch {
		case opts.yes || dryRun:
			agents = detected
		case opts.noInput:
			return fmt.Errorf("name the agents to connect (%s), or pass --yes to connect all detected",
				strings.Join(detected, ", "))
		default:
			// The ask must not surprise anyone after two selections. Only
			// when something in this run actually needs a credential:
			// warning a skills-only run about a key it will never ask for
			// is the same false network dependency, stated in advance.
			if cred, err := durableCredential(opts); capsNeedCredential(caps) && err == nil && cred.key == "" {
				rep.info("no API key on this machine — you'll be asked to set one up before wiring")
			}
			agents, err = promptForAgents(rep, caps)
			if err != nil {
				return fmt.Errorf("cancelled at the agent selection: %w", err)
			}
			opts.agentsChosen = true
			if len(agents) == 0 {
				rep.info("nothing selected")
				return nil
			}
		}
	}
	if menu {
		caps, err = promptConnectCapabilities(rep, opts, agents)
		if err != nil {
			return fmt.Errorf("cancelled at the capability selection: %w", err)
		}
		if len(caps) == 0 {
			rep.info("nothing selected")
			return nil
		}
		if err := checkScopeFlags(rep, opts, caps); err != nil {
			return err
		}
	}
	return connectSelected(cmd, rep, opts, agents, caps, dryRun)
}

func connectSelected(cmd *cobra.Command, rep *reporter, opts *setupOptions, agents, caps []string, dryRun bool) error {
	opts.skillsInstalled = false
	opts.agents = agents
	opts.caps = caps
	opts.noGateway = !hasCap(caps, capGateway)
	// A default gateway for opt-in agents only is no gateway at all: dropping
	// it here keeps the run from asking for a credential it will not use.
	if hasCap(caps, capGateway) && !dryRun && allGatewayOptedOut(agents, opts) {
		for _, id := range agents {
			rep.info("%s", gatewayOptInNote(id))
		}
		caps = slices.DeleteFunc(slices.Clone(caps), func(c string) bool { return c == capGateway })
		opts.caps = caps
		opts.noGateway = true
	}

	if dryRun {
		return dryRunConnect(rep, opts, agents, caps)
	}
	if len(caps) == 0 {
		return nil
	}

	// The credential gate belongs to the capabilities that need one. Skills
	// unpack from this binary onto the local filesystem, so a skills-only run
	// must never demand a key, prompt for a login, or fail without one.
	var state *authState
	var client *auth.Client
	if capsNeedCredential(caps) || otelWantsKey(opts, agents, caps) {
		var err error
		state, client, err = resolveConnectAuth(cmd, rep, opts)
		switch {
		case err != nil && len(credentialFreeCaps(caps)) > 0:
			// A missing credential costs this run the gateway, not everything
			// it could still do. Losing the offline skills install because the
			// gateway leg — which may have nothing to do anyway, claude has no
			// provider config — could not find a key is the whole credential
			// coupling this branch set out to remove, reintroduced one level
			// up by the bare capability set.
			declined := errors.Is(err, errLoginDeclined)
			useLogin := errors.Is(err, errUseLoginToken)
			if useLogin {
				opts.useLoginToken = true
			}
			switch {
			case !hasCap(caps, capGateway):
				// The otel leg names the missing header itself; only a fault needs saying.
				if !declined && !useLogin {
					rep.warn("could not get an API key for %s: %v", capCapture, err)
				}
			case useLogin:
				rep.info("gateway skipped: it needs a durable API key — run 'orq setup' when ready, or pass --api-key")
			case declined:
				rep.info("gateway skipped: no credential — run 'orq setup' when ready, or pass --api-key")
			default:
				rep.warn("gateway skipped: %v", err)
			}
			caps = credentialFreeCaps(caps)
			opts.caps = caps
			opts.noGateway = true
			state, client = nil, nil
		case errors.Is(err, errLoginDeclined):
			rep.info("nothing wired — run 'orq setup' when ready, or pass --api-key")
			return nil
		case err != nil:
			return err
		}
	}
	agentResults, err := instrumentAgents(rep, client, state, opts)
	if err != nil {
		return err
	}
	// After the gateway, not before: the credential branch above can still drop
	// capabilities from this run, and an MCP entry written against a caps list
	// that no longer holds mcp would be a wire nobody asked for.
	var mcpResults []mcpResult
	mcpFailed := false
	if hasCap(caps, capMCP) {
		mcpResults, mcpFailed = connectMCP(rep, opts, agents)
	}
	var otelResults []otelResult
	otelFailed := false
	if hasCap(caps, capCapture) {
		otelResults, otelFailed = connectOtel(rep, opts, agents)
		if !dryRun && canOfferPrompts(cmd) {
			offerGitLinking(rep, opts, otelResults)
		}
	}
	failed := mcpFailed || otelFailed
	completedCapability := false
	for _, a := range agentResults {
		failed = failed || a.Error != ""
		completedCapability = completedCapability || (hasCap(caps, capGateway) && a.Provider != "")
	}
	completedCapability = completedCapability || (hasCap(caps, capSkills) && opts.skillsInstalled)
	for _, result := range mcpResults {
		completedCapability = completedCapability || result.Path != ""
	}
	for _, result := range otelResults {
		completedCapability = completedCapability || result.Path != "" || result.Plugin != ""
	}
	var finalizeErr error
	if opts.onConnectSuccess != nil && !failed && completedCapability {
		finalizeErr = opts.onConnectSuccess(rep)
	}
	if !wantsHumanView(cmd) {
		payload := map[string]any{"coding_agents": agentResults}
		// Credential-free capabilities report their results in JSON because
		// informational progress is sent to stderr, outside the result shape.
		if hasCap(caps, capSkills) {
			payload[capSkills] = skillsPayload(agents, skillsWriteScope(opts))
		}
		if hasCap(caps, capMCP) {
			payload[capMCP] = mcpResults
		}
		if hasCap(caps, capCapture) {
			payload[capCapture] = otelResults
			// The old key, kept for one release so scripts reading .otel keep working.
			payload[capOtelAlias] = otelResults
		}
		if err := emit(payload); err != nil {
			return err
		}
	}
	if failed {
		return errAgentFailed
	}
	return finalizeErr
}

// withOtelAlias adds the old capability name after capture, kept for one
// release so scripts matching "otel" in `orq disconnect -o json` keep working.
func withOtelAlias(removed []string) []string {
	if slices.Contains(removed, capCapture) {
		return append(removed, capOtelAlias)
	}
	return removed
}

// mcpResult is one agent's MCP outcome for `-o json`. It is not folded into
// agentResult: that struct describes the gateway wire, and an MCP entry has no
// credential, no model count, and a scope of its own.
type mcpResult struct {
	Agent string `json:"agent"`
	Path  string `json:"path,omitempty"`
	Scope string `json:"scope,omitempty"`
	Error string `json:"error,omitempty"`
	// Skipped is the entry that was never attempted — pi has no MCP support —
	// as opposed to Error's entry that was attempted and failed.
	Skipped string `json:"skipped,omitempty"`
}

// connectMCP registers the orq MCP server for each selected agent, in the scope
// this run chose. No credential is passed, and none is available: writeMCP takes
// a URL and nothing else, and each agent authenticates to that server itself,
// which is what the login line after every write is for.
func connectMCP(rep *reporter, opts *setupOptions, agents []string) (results []mcpResult, failed bool) {
	// launch.APIBaseFor, not apiBaseFromEnv: the entry has to name the same
	// server the session would, and a self-hosted login keeps its base in the
	// session rather than in the environment.
	url := launch.MCPURLFor(launch.APIBaseFor(os.Getenv))
	global := mcpWriteScope(opts)
	for _, id := range agents {
		spec, ok := lookupAgent(id)
		if !ok {
			continue
		}
		if spec.writeMCP == nil || spec.mcpConfig == nil {
			// Same shape as the gateway's "nothing to configure": silence here
			// would read as a wire that happened.
			rep.info("%-8s %-9s no MCP support in this agent — nothing to configure", id, capMCP)
			results = append(results, mcpResult{Agent: id, Skipped: "no MCP support in this agent"})
			continue
		}
		scopeAware := mcpScopeAware(spec)
		path, err := spec.mcpConfig(global)
		switch {
		case err != nil:
			rep.fail("%-8s %-9s %v", id, capMCP, err)
			results = append(results, mcpResult{Agent: id, Error: err.Error()})
			failed = true
		case path == "":
			rep.fail("%-8s %-9s no MCP config path for this agent", id, capMCP)
			results = append(results, mcpResult{Agent: id, Error: "mcp config path resolved empty"})
			failed = true
		default:
			replaced := spec.mcpReplaces != nil && spec.mcpReplaces(path, url)
			if werr := spec.writeMCP(path, url); werr != nil {
				rep.fail("%-8s %-9s %v", id, capMCP, werr)
				results = append(results, mcpResult{Agent: id, Error: werr.Error()})
				failed = true
				continue
			}
			// setup ends on the final screen, which lists this same wire per
			// agent; connect has no screen and keeps the line. Same split
			// instrumentAgents makes for skills.
			if !opts.finalScreen {
				rep.ok("%-8s %-9s %s", id, capMCP, tilde(path))
			}
			if replaced {
				rep.warn("%-8s %-9s replaced the %s entry that was already in %s: its headers and other keys are gone. The file as it was before orq first wrote to it is %s", id, capMCP, launch.MCPServerName, tilde(path), tilde(path+".orq-bak"))
			}
			if line := spec.mcpLogin; line != "" {
				rep.info("%-8s %-9s %s", id, capMCP, line)
			}
			if id == "codex" && !global {
				// Not written by orq: elevating a repository's trust is the
				// user's decision, and codex ignores the project file until
				// they make it.
				rep.info("%-8s %-9s codex loads a project config only when %s marks this repository trusted: [projects.\"<repo root>\"] trust_level = \"trusted\"", id, capMCP, tilde(codexBaseConfigPath()))
			}
			results = append(results, mcpResult{Agent: id, Path: path, Scope: scopeLabel(global || !scopeAware)})
		}
	}
	return results, failed
}

// envFileExports reports whether the setup orq itself wrote will carry
// ORQ_API_KEY into a new shell: the profile has to source the env file and the
// file has to still hold the key, since either one alone exports nothing. The
// content check is the load-bearing half after `orq auth logout`, which leaves
// the file in place holding only a comment.
//
// False is not proof that the shell exports nothing, only that orq cannot see
// where it would come from: a key exported from .zshrc, direnv or a secrets
// manager is invisible here, and `os.Getenv` cannot stand in because the CLI
// sets ORQ_API_KEY in its own process from the saved login. The caller words
// the warning to match what this can and cannot tell.
func envFileExports(sh shellSetup) bool {
	data, err := os.ReadFile(sh.EnvFile)
	if err != nil || !strings.Contains(string(data), "ORQ_API_KEY") {
		return false
	}
	return profileSourcesEnvFile(sh)
}

// otelResult is one agent's native telemetry outcome for `-o json`. Path is the
// settings file the agent reads, which is also what `connect status` inspects.
type otelResult struct {
	Agent string `json:"agent"`
	Path  string `json:"path,omitempty"`
	Error string `json:"error,omitempty"`
	// Already reports whether native settings already matched this server.
	Already bool `json:"already_installed,omitempty"`
	// ShellExportsKey reports the shell export separately from native auth,
	// which may use a durable saved credential.
	ShellExportsKey bool `json:"shell_exports_key"`
	// Skipped is the entry that was never attempted, as opposed to Error's
	// entry that was attempted and failed.
	Skipped string `json:"skipped,omitempty"`
	// LoginToken is set when the bearer written is the login token, which expires within the hour.
	LoginToken bool `json:"login_token,omitempty"`
	// Plugin is the orq-trace plugin leg for an agent that installs it:
	// installed, already_installed or installed_by_you.
	Plugin        string `json:"plugin,omitempty"`
	PluginVersion string `json:"plugin_version,omitempty"`
	PluginNoKey   bool   `json:"plugin_no_key,omitempty"`
	PluginSkipped string `json:"plugin_skipped,omitempty"`
	PluginError   string `json:"plugin_error,omitempty"`
}

// connectOtel configures Claude Code's native metrics and logs exporters in
// the user's settings file, then installs the orq-trace plugin through
// Claude's plugin manager so sessions outside `orq launch` become threads.
func connectOtel(rep *reporter, opts *setupOptions, agents []string) (results []otelResult, failed bool) {
	cred, credErr := durableCredential(opts)
	if credErr == nil && cred.key == "" && opts.useLoginToken {
		cred, credErr = sessionCredential()
	} else if credErr == nil && cred.key != "" && opts.useLoginToken {
		rep.info("%-8s using the durable API key (%s); --use-login-token is ignored", capCapture, cred.source)
	}
	for _, id := range agents {
		spec, ok := lookupAgent(id)
		if !ok {
			continue
		}
		if !spec.receivesOtel() {
			rep.info("%-8s %-9s native OTel settings are not supported for this agent", id, capCapture)
			results = append(results, otelResult{Agent: id, Skipped: "native OTel settings are not supported for this agent"})
			continue
		}
		path, err := spec.otelConfig(true)
		if err != nil || path == "" {
			if err == nil {
				err = errors.New("OTel settings path resolved empty")
			}
			rep.fail("%-8s %-9s %v", id, capCapture, err)
			results = append(results, otelResult{Agent: id, Error: err.Error()})
			failed = true
			continue
		}
		// Validate the document before deciding whether to update it. A host or
		// auth mismatch is repairable; unreadable JSON is not safe to overwrite.
		if spec.nativeOtel() {
			if _, err := readJSONConfig(path); err != nil {
				rep.fail("%-8s %-9s %v", id, capCapture, err)
				results = append(results, otelResult{Agent: id, Error: err.Error()})
				failed = true
				continue
			}
		}
		if credErr != nil {
			rep.fail("%-8s %-9s %v", id, capCapture, credErr)
			results = append(results, otelResult{Agent: id, Error: credErr.Error()})
			failed = true
			continue
		}
		// An exporter without an Authorization header only collects rejections,
		// so no key means nothing is written.
		if cred.key == "" {
			rep.warn("%-8s %-9s skipped: no durable Orq API key — %s", id, capCapture, otelKeyRemedy(id))
			results = append(results, otelResult{Agent: id, Skipped: "no durable Orq API key"})
			continue
		}
		endpoint := launch.OTLPEndpoint(launch.APIBaseFor(os.Getenv))
		result := otelResult{Agent: id}
		if spec.nativeOtel() {
			// Already means the header holds this exact key: a login token swapped
			// for a durable key is a change.
			present, _ := spec.otelPresent(path)
			already := present && otelBearer(path) == cred.key
			err = spec.writeOtel(path, claudeNativeOtelEnv(endpoint, cred.key))
			if err == nil {
				err = setOtelLoginToken(path, cred.source == sessionTokenSource)
			}
			if err != nil {
				rep.fail("%-8s %-9s %v", id, capCapture, err)
				results = append(results, otelResult{Agent: id, Error: err.Error()})
				failed = true
				continue
			}
			if !opts.finalScreen {
				if already {
					rep.ok("%-8s %-9s %s  (already configured)", id, capCapture, tilde(path))
				} else {
					rep.ok("%-8s %-9s %s", id, capCapture, tilde(path))
				}
			}
			if cred.source == sessionTokenSource {
				rep.warn("%-8s %-9s uses your login token: traces stop when it expires, in about an hour — %s", id, capCapture, otelKeyRemedy(id))
			}
			sh := detectShell(viper.GetString("config-directory"))
			result = otelResult{
				Agent: id, Path: path, Already: already, ShellExportsKey: envFileExports(sh) && cred.source != sessionTokenSource, LoginToken: cred.source == sessionTokenSource,
			}
		}
		if spec.connectTracePlugin != nil {
			plugin := func() tracePluginOutcome {
				stop := rep.busy("%-8s %-9s %s plugin", id, capCapture, spec.tracePluginName)
				defer stop()
				return spec.connectTracePlugin(path, cred.key, endpoint, cred.source == sessionTokenSource)
			}()
			result.Plugin, result.PluginVersion, result.PluginNoKey = plugin.State, plugin.Version, plugin.NoKey
			result.PluginSkipped, result.PluginError = plugin.Skipped, plugin.Error
			switch {
			case plugin.Error != "":
				rep.fail("%-8s %-9s %s plugin: %s", id, capCapture, spec.tracePluginName, plugin.Error)
				failed = true
			case plugin.Skipped != "":
				rep.warn("%-8s %-9s %s plugin skipped: %s; sessions run outside 'orq launch %s' are not captured", id, capCapture, spec.tracePluginName, plugin.Skipped, id)
			case !opts.finalScreen:
				rep.ok("%-8s %-9s %s plugin %s", id, capCapture, spec.tracePluginName, tracePluginDetail(plugin))
			}
			if plugin.Error == "" && plugin.Skipped == "" && spec.tracePluginHint != "" {
				rep.info("%-8s %-9s %s", id, capCapture, spec.tracePluginHint)
			}
		}
		results = append(results, result)
	}
	return results, failed
}

// otelWantsKey puts the otel leg behind connect's credential gate when it would
// otherwise write an exporter with no Authorization header. The gateway key is
// enough: OTLP ingest checks no permission domain, only that the key is valid.
// Unattended runs never mint: otel then skips its agents and names the fix.
func otelWantsKey(opts *setupOptions, agents, caps []string) bool {
	if !hasCap(caps, capCapture) || opts.noInput || opts.yes || opts.useLoginToken || !anyOtelAgent(agents) {
		return false
	}
	cred, err := durableCredential(opts)
	return err == nil && cred.key == ""
}

func anyOtelAgent(agents []string) bool {
	for _, id := range agents {
		if spec, ok := lookupAgent(id); ok && spec.receivesOtel() {
			return true
		}
	}
	return false
}

// otelKeyRemedy is the fix for a missing otel key, as a clause.
func otelKeyRemedy(agent string) string {
	return "export ORQ_API_KEY=<durable key> and rerun 'orq connect " + agent + " capture', or run 'orq setup' to create one"
}

// credential is the durable API key connect wires into agent configs, and
// where it came from.
type credential struct{ key, source string }

const (
	savedKeySource     = "saved key"
	sessionTokenSource = "login token"
)

func loginTokenProfileError() error {
	name, _, _ := ProfileSelection()
	return fmt.Errorf("the login token cannot be used under profile %q — add a key to the profile or pass --profile \"\"", name)
}

// sessionCredential is the login session's workspace token, which otel writes
// only when the user asked for it. A rerun with a durable key overwrites it.
func sessionCredential() (credential, error) {
	// The login session may belong to another workspace than the profile's key.
	if profileInForce() {
		return credential{}, loginTokenProfileError()
	}
	active, err := auth.NewClient(apiBaseFromEnv()).GetActiveWorkspaceAccessToken()
	if err != nil {
		return credential{}, fmt.Errorf("could not get the login token: %w — run 'orq auth login'", err)
	}
	return credential{active.AccessToken, sessionTokenSource}, nil
}

// durableCredential is connect's one answer to "which API key do the agents
// get": --api-key, then (under a profile, only) the profile's key, then the
// saved key, then an exported key, then an api-key login. The login session's
// hour-long token never counts, so finding nothing means "offer to mint".
func durableCredential(opts *setupOptions) (credential, error) {
	if auth.IsDurableKey(opts.apiKey) {
		return credential{strings.TrimSpace(opts.apiKey), "--api-key"}, nil
	}
	if profileInForce() {
		// A key in a store this process cannot read is not missing: saying so
		// would send the user to set up a key that replaces it.
		if _, err := auth.ProfileAPIKey(); err != nil {
			return credential{}, err
		}
		if key, source := ConfiguredCredential(); auth.IsDurableKey(key) {
			return credential{key, source}, nil
		}
		return credential{}, nil
	}
	if saved, _ := savedAPIKey(); auth.IsDurableKey(saved) {
		return credential{strings.TrimSpace(saved), savedKeySource}, nil
	}
	if key, source := ConfiguredCredential(); auth.IsDurableKey(key) {
		return credential{key, source}, nil
	}
	login, err := auth.ReadAPIKeyLogin()
	if err != nil {
		return credential{}, fmt.Errorf("could not read the saved API-key login: %w", err)
	}
	if login != nil && auth.IsDurableKey(login.APIKey) {
		return credential{strings.TrimSpace(login.APIKey), "api-key login"}, nil
	}
	return credential{}, nil
}

// mcpEntryPresent answers launch's "is this agent already wired?" from the
// registry, across both scopes — the same reader `connect status`, `doctor` and
// `disconnect` use, so launch cannot disagree with them about what is on disk.
func mcpEntryPresent(agent string) bool {
	spec, ok := lookupAgent(agent)
	if !ok || spec.mcpConfig == nil || spec.mcpPresent == nil {
		return false
	}
	for _, path := range bothScopePaths(spec.mcpConfig) {
		if spec.mcpPresent(path) {
			return true
		}
	}
	return false
}

// mcpScopeAware reports whether the agent has a project scope at all. The
// global-only resolvers return the same path for both answers, so asking the
// resolver is the test — a second registry field could disagree with it.
func mcpScopeAware(spec agentSpec) bool {
	if spec.mcpConfig == nil {
		return false
	}
	local, lerr := spec.mcpConfig(false)
	global, gerr := spec.mcpConfig(true)
	return lerr == nil && gerr == nil && local != global
}

// skillsPayload is the machine-readable view of an install: the directories
// that received the set, their scope, and how many skills the set holds.
func skillsPayload(agents []string, scope skills.Scope) map[string]any {
	targets := skillTargetsFor(agents, scope)
	dirs := make([]map[string]any, 0, len(targets))
	for _, t := range targets {
		entry := map[string]any{"path": t.Dir, "scope": scopeLabel(t.Global)}
		if t.Agent != "" {
			entry["agent"] = t.Agent
		}
		dirs = append(dirs, entry)
	}
	payload := map[string]any{"directories": dirs}
	if names, err := skills.Names(); err == nil {
		payload["count"] = len(names)
	}
	return payload
}

func hasCap(caps []string, c string) bool {
	for _, x := range caps {
		if x == c {
			return true
		}
	}
	return false
}

// dryRunConnect prints the files each selected capability would touch. Paths
// only, not content: the writers resolve content against the live catalogue.
func dryRunConnect(rep *reporter, opts *setupOptions, agents, caps []string) error {
	rep.info("dry run — files that would change, nothing written")
	for _, id := range agents {
		spec, ok := lookupAgent(id)
		if !ok {
			continue
		}
		if hasCap(caps, capGateway) {
			switch {
			case spec.writeProvider == nil:
				rep.info("%-8s gateway   no gateway provider config for this agent", id)
			case gatewayOptedOut(spec, opts):
				rep.info("%s", gatewayOptInNote(id))
			default:
				if path, err := spec.providerConfig(false); err == nil && path != "" {
					rep.info("%-8s gateway   %s", id, tilde(path))
					if id == "opencode" {
						rep.info("%-8s gateway   %s (owner-only API key file)", id, tilde(filepath.Join(filepath.Dir(path), "orq-gateway-*.key")))
					}
				}
			}
		}
		if hasCap(caps, capMCP) {
			switch {
			case spec.writeMCP == nil || spec.mcpConfig == nil:
				rep.info("%-8s mcp       no MCP support in this agent", id)
			default:
				if path, err := spec.mcpConfig(mcpWriteScope(opts)); err == nil && path != "" {
					rep.info("%-8s mcp       %s", id, tilde(path))
				}
			}
		}
		if hasCap(caps, capCapture) {
			switch {
			case !spec.receivesOtel():
				rep.info("%-8s capture   native OTel settings are not supported for this agent", id)
			default:
				path, err := spec.otelConfig(true)
				switch {
				case err != nil:
					// The real run fails on this rather than installing, so a
					// preview that left the row out would promise a step that
					// is not going to happen.
					rep.warn("%-8s capture   %v", id, err)
				case path == "":
					rep.warn("%-8s capture   no config path for this agent", id)
				case !spec.nativeOtel() && spec.tracePluginDryRun != "":
					rep.info("%-8s capture   %s  (%s)", id, tilde(path), spec.tracePluginDryRun)
				case !spec.nativeOtel():
					rep.info("%-8s capture   %s  (%s)", id, tilde(path), fmt.Sprintf("installs %s from %s and stores its API key", spec.tracePluginName, launch.TraceMarketplaceRepo))
				default:
					what := "writes Claude native OTel exporter settings"
					if spec.otelPresent != nil {
						if on, perr := spec.otelPresent(path); perr != nil {
							what = "native OTel check: " + perr.Error()
						} else if on {
							// The rule connectOtel uses: the stored bearer is the key it would write.
							cred, _ := durableCredential(opts)
							switch {
							case cred.key != "" && otelBearer(path) == cred.key:
								what = "native OTel settings are already configured for this server"
							case cred.key == "" && otelLoginToken(path):
								what = loginTokenConfigured
							}
						}
					}
					rep.info("%-8s capture   %s  (%s)", id, tilde(path), what)
					if spec.connectTracePlugin != nil {
						rep.info("%-8s capture   installs the %s plugin (claude plugin install %s --marketplace %s) and sets its API key", id, spec.tracePluginName, spec.tracePluginName, launch.TraceMarketplaceRepo)
					}
				}
			}
		}
	}
	if hasCap(caps, capSkills) {
		for _, target := range skillTargetsFor(agents, skillsWriteScope(opts)) {
			rep.info("%-8s skills    %s", target.Agent, tilde(target.Dir))
		}
	}
	return nil
}

// errLoginDeclined marks the user's "no" to the inline login offer: not a
// fault, so the caller turns it into a hint and exit 0.
var errLoginDeclined = errors.New("login declined")

// errUseLoginToken is the answer "write the login token for otel": --use-login-token
// or the third choice at the key prompt. Not a fault; the caller drops what needs a durable key.
var errUseLoginToken = errors.New("use the login token")

// resolveConnectAuth is connect's credential path. It reuses the durable key
// durableCredential finds, and when there is none an interactive run offers to
// log in and mint one right here, so the selection already made is never
// wasted. Non-interactive runs never create a first key, but any run replaces a
// saved key that is not for the active project, as `orq switch` does.
func resolveConnectAuth(cmd *cobra.Command, rep *reporter, opts *setupOptions) (*authState, *auth.Client, error) {
	cred, err := durableCredential(opts)
	if err != nil {
		return nil, nil, err
	}
	if cred.key == "" {
		if opts.useLoginToken {
			return nil, nil, errUseLoginToken
		}
		if opts.noInput || opts.yes {
			return nil, nil, errors.New("no saved API key — run 'orq setup' once to create one, or pass --api-key")
		}
		session, _ := auth.ReadSession()
		offerLogin := session != nil && !opts.noLoginToken && !profileInForce() &&
			hasCap(opts.caps, capCapture) && anyOtelAgent(opts.agents)
		switch {
		case offerLogin:
			// otel alone can take the login token; the gateway still skips.
			skip := "Skip otel"
			loginLabel := "Use my login token for otel (expires in about an hour)"
			if hasCap(opts.caps, capGateway) {
				loginLabel, skip = "Use my login token for otel only (gateway is skipped)", "Skip otel and gateway"
			}
			switch askKey(opts, "No durable API key — what should otel use?", loginLabel, skip) {
			case keyCreate:
			case keySession:
				return nil, nil, errUseLoginToken
			default:
				return nil, nil, errLoginDeclined
			}
		case session != nil:
			if !opts.confirm("No durable API key on this machine — create one now?", true) {
				return nil, nil, errLoginDeclined
			}
		default:
			if !opts.confirm("No durable API key on this machine — log in now?", true) {
				return nil, nil, errLoginDeclined
			}
		}
	}
	// A saved key with no session must not fall into resolveAuth's login path:
	// the credential exists, so nothing may prompt for another.
	if cred.source == savedKeySource {
		if session, _ := auth.ReadSession(); session == nil {
			rep.ok("using your saved key")
			state := &authState{apiBase: apiBaseFromEnv()}
			state.useDurableKey(cred.key)
			return state, auth.NewClient(state.apiBase), nil
		}
	}
	state, err := resolveAuth(cmd.Context(), rep, opts)
	if err != nil {
		return nil, nil, err
	}
	client := auth.NewClient(state.apiBase)
	saved, savedWS := savedAPIKey()
	if active := activeWorkspaceKey(state.session); auth.IsDurableKey(saved) && keyWorkspaceMismatch(savedWS, active) {
		return nil, nil, fmt.Errorf("saved API key belongs to workspace %s, but the active workspace is %s — run 'orq setup --workspace %s' to create one for it", savedWS, active, active)
	}
	if auth.IsDurableKey(state.suppliedKey) {
		return state, client, nil
	}
	if cred.source == savedKeySource && agentKeyOutsideProject(state.session) {
		state.projectID = state.session.ActiveProjectID
		// The agents this run wires get the new key from the run itself.
		wiredByThisRun := func(spec agentSpec) bool {
			return hasCap(opts.caps, capGateway) && slices.Contains(opts.agents, spec.ID) && !gatewayOptedOut(spec, opts)
		}
		if _, err := moveAgentKey(rep, client, state, wiredByThisRun); err != nil {
			return nil, nil, fmt.Errorf("the saved key is not for the active project, and a key for it could not be created: %w", err)
		}
		return state, client, nil
	}
	key := cred.key
	if key == "" { // the user accepted the offer above
		if key, err = mintDurableKey(rep, client, state, opts); err != nil {
			return nil, nil, err
		}
	}
	state.useDurableKey(key)
	return state, client, nil
}

// mintDurableKey mints and persists the durable key the wiring writes against,
// exactly as setup would, plus the env file that exports it. No shell profile
// prompt here — doctor names the source line if it's missing. There is no
// project step on this path, so the key takes the login's active project.
func mintDurableKey(rep *reporter, client *auth.Client, state *authState, opts *setupOptions) (string, error) {
	if state.projectID == "" && state.session != nil {
		state.projectID = state.session.ActiveProjectID
	}
	token, _, err := ensureDurableKey(rep, client, state, opts)
	if err != nil || token == "" {
		return token, err
	}
	if path, err := writeShellEnvFile(rep, token); err != nil {
		rep.warn("could not write the shell env file: %v", err)
	} else {
		rep.ok("env file    %s  → exports ORQ_API_KEY", tilde(path))
	}
	return token, nil
}

func NewDisconnectCommand() *cobra.Command {
	opts := setupOptions{}
	dryRun := false

	cmd := &cobra.Command{
		Use:   "disconnect [agent...] [capability...]",
		Short: "Remove what orq connect wrote",
		Long: bartolocli.Markdown(`Removes what ` + "`orq connect`" + ` (or ` + "`orq setup`" + `) ` +
			`wrote, and nothing else: the ` + "`gateway`" + ` provider entries in your agents' own ` +
			`config files, the ` + "`skills`" + ` this CLI installed into your agents' skills ` +
			`directories, the ` + "`mcp`" + ` server entry named ` + "`" + launch.MCPServerName + "`" + `, ` +
			`and Claude Code's native ` + "`otel`" + ` exporter settings. ` +
			`Only paths this CLI recorded are ever touched — a skill you installed ` +
			`yourself, or one of ours you have since replaced, is reported and left alone.

The ` + "`mcp`" + ` entry is removed from both scopes — machine-wide and this project — unless ` +
			"`--global`" + ` or ` + "`--local`" + ` names one, because a project-scoped entry would ` +
			`otherwise be unremovable by anyone who does not remember which scope it landed in.

` + "`orq skills`" + `, the platform skill entities, is a different noun and is not affected.

Naming agents removes from those; naming a capability (` + strings.Join(availableCapabilities(), ", ") +
			`) removes only that one. A bare ` + "`orq disconnect`" + ` targets every detected agent ` +
			`and every capability, and lists what it would remove before asking. ` + "`--dry-run`" +
			` shows the list and stops.`),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDisconnect(cmd, &opts, args, dryRun)
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&opts.yes, "yes", "y", false, "Remove without confirming")
	f.BoolVar(&dryRun, "dry-run", false, "Show what would be removed, remove nothing")
	addScopeFlags(f, &opts)
	return cmd
}

func runDisconnect(cmd *cobra.Command, opts *setupOptions, args []string, dryRun bool) error {
	if err := applyGlobalFlags(opts); err != nil {
		return err
	}
	rep := newReporter(opts.unattended)

	agents, caps, err := partitionConnectArgs(args)
	if err != nil {
		return err
	}
	if len(caps) == 0 {
		caps = availableCapabilities()
	}
	if err := checkScopeFlags(rep, opts, caps); err != nil {
		return err
	}
	namedAgents := len(agents) > 0
	if !namedAgents {
		agents = agentsToInspect(caps)
	} else if agents = reportUnwirableAgents(rep, agents, caps); len(agents) == 0 {
		return nil
	}

	// Removal is the one destructive verb, so it says what it will remove
	// before it does. Naming agents is intent; a bare run is not.
	wired := wiredTargets(agents, caps, opts)
	if len(wired) == 0 {
		rep.info(nothingWired(namedAgents, agents))
		if hasCap(caps, capSkills) {
			if status, err := skills.ReadStatus(); err == nil && status != nil {
				reportSkillsElsewhere(rep, status, agents)
			}
		}
		return nil
	}
	sharedSkills := sharedSkillsWarning(agents, wired)
	if dryRun {
		rep.info("dry run — what would be removed, nothing changed")
		for _, w := range wired {
			rep.info("%-8s %-9s %s", w.agent, w.capability, tilde(w.path))
		}
		if sharedSkills != "" {
			rep.warn("%s", sharedSkills)
		}
		return nil
	}
	if sharedSkills != "" {
		rep.warn("%s", sharedSkills)
	}
	previewed := false
	if !opts.yes && !namedAgents {
		previewed = true
		rep.warn("about to remove orq from:")
		for _, w := range wired {
			rep.warn("  %s", tilde(w.path))
		}
		if opts.noInput {
			return errors.New("refusing to remove from every detected agent without confirmation; name the agents, or pass --yes")
		}
		if !opts.confirm("Remove these?", false) {
			rep.info("nothing removed")
			return nil
		}
	}

	rows, skillsRemoved, failed := removeWiring(rep, agents, caps, opts, previewed)
	reportCredentialSurvives(rep)
	if hasCap(caps, capCapture) && canOfferPrompts(cmd) {
		offerGitUnlinking(rep, opts, !namedAgents)
	}

	if !wantsHumanView(cmd) {
		payload := map[string]any{"coding_agents": rows}
		// Same reason as connect's: without this the removal of a whole skill
		// set is invisible to anything reading the output.
		if hasCap(caps, capSkills) {
			payload[capSkills] = map[string]any{"removed": len(skillsRemoved)}
		}
		// The terminal gets this as an advisory line; a script needs it too, or
		// `-o json` reads as a clean removal.
		if saved, _ := savedAPIKey(); saved != "" {
			retained := map[string]any{"retained": true}
			if id := savedGatewayKeyID(); id != "" {
				retained["key_id"] = id
			}
			payload["api_key"] = retained
		}
		if err := emit(payload); err != nil {
			return err
		}
	}
	if failed {
		return errAgentFailed
	}
	return nil
}

// sharedSkillsWarning names the other detected agents that read the shared skills
// directory when this removal takes it away. Empty when nothing shared is removed or
// nobody else reads it.
func sharedSkillsWarning(agents []string, wired []wiredTarget) string {
	removesShared := false
	for _, w := range wired {
		// The shared directory's links carry no agent of their own.
		if w.capability == capSkills && w.agent == "" {
			removesShared = true
		}
	}
	if !removesShared {
		return ""
	}
	var others []string
	for _, id := range detectedAgents() {
		if skills.SharedReader(id) && !slices.Contains(agents, id) {
			others = append(others, id)
		}
	}
	if len(others) == 0 {
		return ""
	}
	return fmt.Sprintf("%-8s the skills directory is shared: %s %s it too and will lose the orq skills. Run 'orq connect %s skills' afterwards to put them back", capSkills, strings.Join(others, ", "), plural(len(others), "reads", "read"), others[0])
}

// wiredTarget is one agent's capability and the file holding it. scope is set
// only for the capabilities that have two, so a report can say which of them an
// entry was found in; the file alone does not always say. workspace is set
// only for capGateway rows: MCP and skills carry no gateway credential, so
// agentWiring's record says nothing about them.
// status is a statusGlyph state: "pass" or "warn".
type wiredTarget struct{ agent, capability, path, scope, workspace, status, warning string }

// wiredMCPTargets lists the scopes holding this agent's MCP entry. wiredPath
// answers "is it wired at all" and stops at the first hit, which is right for
// the gateway; a bare disconnect removes an MCP entry from both scopes, and a
// preview that named only the first would understate what it is about to do.
//
// It is filtered through scopedPaths, the same resolution removeWiring uses, or
// the destructive verb would list a file it is not going to touch: `orq
// disconnect claude mcp --global` previewed the project entry too, asked
// "Remove these?", and then removed only the global one.
func wiredMCPTargets(id string, spec agentSpec, opts *setupOptions) []wiredTarget {
	if spec.mcpConfig == nil || spec.mcpPresent == nil {
		return nil
	}
	inScope := map[string]bool{}
	for _, path := range scopedPaths(capMCP, spec.mcpConfig, opts) {
		inScope[path] = true
	}
	var out []wiredTarget
	seen := map[string]bool{}
	// Global first: the global-only agents resolve both scopes to one file, and
	// probing local first would label that shared file "local".
	for _, global := range []bool{true, false} {
		path, err := spec.mcpConfig(global)
		if err != nil || path == "" || seen[path] || !inScope[path] || !spec.mcpPresent(path) {
			continue
		}
		seen[path] = true
		out = append(out, wiredTarget{agent: id, capability: capMCP, path: path, scope: scopeLabel(global), status: "pass"})
	}
	return out
}

// wiredTargets is what disconnect would act on: only capabilities actually
// present on disk, so the preview never lists a file it will not touch.
func wiredTargets(agents, caps []string, opts *setupOptions) []wiredTarget {
	var out []wiredTarget
	for _, id := range agents {
		spec, ok := lookupAgent(id)
		if !ok {
			continue
		}
		if hasCap(caps, capGateway) {
			if path, ok := wiredPath(spec.providerConfig, spec.providerPresent); ok {
				ws, _ := agentWiring(id)
				t := wiredTarget{agent: id, capability: capGateway, path: path, workspace: ws, status: "pass"}
				if spec.providerWarning != nil {
					if t.warning = spec.providerWarning(path); t.warning != "" {
						t.status = "warn"
					}
				}
				out = append(out, t)
			}
		}
		if hasCap(caps, capMCP) {
			out = append(out, wiredMCPTargets(id, spec, opts)...)
		}
		if hasCap(caps, capCapture) && spec.otelConfig != nil {
			path, err := spec.otelConfig(true)
			if err == nil && path != "" {
				if spec.otelPresent != nil {
					switch on, err := spec.otelPresent(path); {
					case err != nil:
						// Listed, so a disconnect reaches the read and reports it.
						// Left out, an unreadable config exits the run clean over a
						// possibly active exporter.
						out = append(out, wiredTarget{agent: id, capability: capCapture, path: path, status: "warn"})
					case on:
						status := "pass"
						if otelLoginToken(path) {
							status = "warn"
						}
						out = append(out, wiredTarget{agent: id, capability: capCapture, path: path, status: status})
					}
				}
				if spec.tracePluginWired != nil {
					switch wired, err := spec.tracePluginWired(path); {
					case err != nil:
						out = append(out, wiredTarget{agent: id, capability: capCapture, path: spec.tracePluginRef, status: "warn"})
					case wired:
						out = append(out, wiredTarget{agent: id, capability: capCapture, path: spec.tracePluginRef, status: "pass"})
					}
				}
			}
		}
	}
	if hasCap(caps, capSkills) {
		// A skills row carries the same ✓ the disk-probed rows do, so it rests
		// on the same kind of evidence: ReadStatus probes each recorded link
		// rather than trusting the manifest that records it. Rows are the
		// global set and this directory's local set, narrowed to the scope
		// the flags name so the preview never lists a directory disconnect
		// will not touch; a local install made elsewhere is counted by
		// reportBrokenSkillLinks, not listed.
		status, err := skills.ReadStatus()
		if err == nil && status != nil {
			idx := map[string]int{}
			for _, l := range status.Links {
				if !skills.Belongs(l.Agent, agents) || !placeInScope(l.Place, skillsRemoveScope(opts)) {
					continue
				}
				dir := filepath.Dir(l.Path)
				i, seen := idx[dir]
				if !seen {
					out = append(out, wiredTarget{agent: l.Agent, capability: capSkills, path: dir, scope: string(l.Place), status: "pass"})
					i = len(out) - 1
					idx[dir] = i
				}
				if l.State != skills.LinkInstalled || status.Stale {
					out[i].status = "warn"
				}
			}
		}
	}
	return out
}

func placeInScope(p skills.Place, scope skills.Scope) bool {
	switch scope {
	case skills.ScopeGlobal:
		return p == skills.PlaceGlobal
	case skills.ScopeLocal:
		return p == skills.PlaceLocal
	}
	return p != skills.PlaceElsewhere
}

// countDirs is (links, directories) for a set of link paths.
func countDirs(paths []string) (int, int) {
	dirs := map[string]bool{}
	for _, p := range paths {
		dirs[filepath.Dir(p)] = true
	}
	return len(paths), len(dirs)
}

// reportSkillsVersion names the bundle behind permanent links visible to this
// request. Other projects and session-only links do not make it appear.
func reportSkillsVersion(rep *reporter, agents []string) {
	status, err := skills.ReadStatus()
	if err != nil || status == nil || status.Version == "" {
		return
	}
	for _, link := range status.Links {
		if skills.Belongs(link.Agent, agents) && link.Place != skills.PlaceElsewhere {
			rep.info("skills version %s", shortSkillsVersion(status.Version))
			return
		}
	}
}

// reportBrokenSkillLinks warns about every recorded link the table renders a
// "!" for, so a warned row carries its cause and its remedy. The three states
// have three different remedies, and doctor's single check row can only name
// the first that applies; here they are separate lines and all of them print.
//
// Scoped to the agents actually asked about — the same membership rule
// skills.Remove applies to links whose Agent is empty (the shared agents-spec
// directory): they belong to the request whenever any named agent is a shared
// reader.
//
// Session-scoped links are excluded: they are created and destroyed by a
// live `orq launch` and their absence between sessions is not breakage.
func reportBrokenSkillLinks(rep *reporter, agents []string) {
	status, err := skills.ReadStatus()
	if err != nil {
		// Without the manifest no skills row is listed, which reads as not wired.
		rep.warn("skills   %v", err)
		return
	}
	if status == nil {
		return
	}
	inScope := func(l skills.LinkStatus) bool {
		return skills.Belongs(l.Agent, agents) && l.Place != skills.PlaceElsewhere
	}
	// Entries are collapsed per directory rather than printed one per file:
	// deleting a whole skills directory recorded a dozen links, and a dozen
	// identical warnings each pointing at the same remedy tell the user
	// nothing a single line with a count would not. A directory with exactly
	// one entry keeps the more specific phrasing — a count of one reads worse
	// than naming the thing that is actually broken.
	fold := func(state skills.LinkState) ([]string, map[string][]string) {
		var order []string
		byDir := map[string][]string{}
		for _, l := range status.Links {
			if !inScope(l) || l.State != state {
				continue
			}
			dir := filepath.Dir(l.Path)
			if _, seen := byDir[dir]; !seen {
				order = append(order, dir)
			}
			byDir[dir] = append(byDir[dir], l.Path)
		}
		return order, byDir
	}

	missingOrder, missingByDir := fold(skills.LinkMissing)
	for _, dir := range missingOrder {
		remedy := "orq connect skills"
		if skills.PlaceOf(dir) == skills.PlaceLocal {
			remedy += " --local"
		}
		if paths := missingByDir[dir]; len(paths) == 1 {
			// Not "restore": refresh does not respect a deletion, it
			// reprojects every recorded link on the next fingerprint change.
			// Saying restore promises the file stays gone until asked for.
			rep.warn("skills   %s is recorded but not installed — run '%s' to install it", tilde(paths[0]), remedy)
		} else {
			rep.warn("skills   %s: %d recorded skills are not installed — run '%s' to install them", tilde(dir), len(paths), remedy)
		}
	}

	foreignOrder, foreignByDir := fold(skills.LinkForeign)
	for _, dir := range foreignOrder {
		// disconnect, not connect: every projector refuses to touch a path it
		// does not own, so the only move orq has left is to stop recording it.
		if paths := foreignByDir[dir]; len(paths) == 1 {
			rep.warn("skills   %s holds something orq did not put there — orq will not update or delete it. Run 'orq disconnect skills' to stop tracking it", tilde(paths[0]))
		} else {
			rep.warn("skills   %s: %d recorded skills are no longer ours — orq will not update or delete them. Run 'orq disconnect skills' to stop tracking them", tilde(dir), len(paths))
		}
	}

	// Staleness is a property of the manifest, not of any one directory, so it
	// is one line rather than one per directory. It stays silent when the
	// request reaches no recorded link at all: nothing was warned about.
	if status.Stale {
		for _, l := range status.Links {
			if inScope(l) {
				rep.warn("skills   the installed skills are from an older CLI version — run 'orq connect skills' to update them")
				break
			}
		}
	}

	reportSkillsElsewhere(rep, status, agents)
}

// reportSkillsElsewhere counts local installs in other directories: one
// line, not rows. They are real, and the agents reading them from here
// (codex, opencode, pi, kilo walk up to the git root) may well load them,
// but the table describes what a disconnect run here can undo.
func reportSkillsElsewhere(rep *reporter, status *skills.Status, agents []string) {
	var paths []string
	for _, l := range status.Links {
		if l.Place == skills.PlaceElsewhere && skills.Belongs(l.Agent, agents) {
			paths = append(paths, l.Path)
		}
	}
	if total, n := countDirs(paths); n > 0 {
		rep.info("skills   %d links in %d other director%s are not shown — run from there to see or remove them", total, n, plural(n, "y", "ies"))
	}
}

// disconnectRow is one agent's removal outcome. Removed is a list, not a joined
// string: joining forces a caller to split on a separator we invented.
type disconnectRow struct {
	Agent   string   `json:"agent"`
	Removed []string `json:"removed,omitempty"`
	Error   string   `json:"error,omitempty"`
	// Skipped is the removal that was never attempted, as opposed to Error's
	// removal that was attempted and failed.
	Skipped string `json:"skipped,omitempty"`
}

// removeWiring is the removal itself, with no prompting, reporting of the
// surviving credential, or payload emission around it. Split out so `orq auth
// logout` can offer the same removal without inheriting disconnect's own
// confirmation or its `-o json` body.
//
// pathShown says a preview already listed the files, so the result names the
// agent instead of repeating the path the user just read and approved.
func removeWiring(rep *reporter, agents, caps []string, opts *setupOptions, pathShown bool) (rows []disconnectRow, skillsRemoved []string, failed bool) {
	for _, id := range agents {
		spec, ok := lookupAgent(id)
		if !ok {
			continue
		}
		r := disconnectRow{Agent: id}
		var removedFrom []string
		remove := func(cap string, resolve func(bool) (string, error), remover func(string) (bool, error)) {
			if resolve == nil || remover == nil {
				return
			}
			for _, path := range scopedPaths(cap, resolve, opts) {
				removed, err := remover(path)
				switch {
				case errors.Is(err, errAgentNotInstalled):
					// The agent is gone, so there is no executable needed to
					// complete this removal; that is not a failed disconnect.
					rep.info("%-8s %-9s %v, nothing to remove", id, cap, err)
					r.Skipped = err.Error()
				case err != nil:
					rep.fail("%-8s %-9s %v", id, cap, err)
					r.Error = err.Error()
					failed = true
				case removed:
					where := tilde(path)
					if pathShown {
						where = id
					}
					rep.ok("orq removed from %s", where)
					// Once per capability, not once per scope: an entry
					// removed from both scopes is still one capability gone.
					if !slices.Contains(removedFrom, cap) {
						removedFrom = append(removedFrom, cap)
					}
				}
			}
		}
		if hasCap(caps, capGateway) {
			remove(capGateway, spec.providerConfig, spec.removeProvider)
			// The provider config is gone, so a leftover wiring record would
			// report a workspace for an agent orq no longer speaks for.
			if slices.Contains(removedFrom, capGateway) {
				if err := clearAgentWiring(id); err != nil {
					rep.warn("%-8s %-9s could not clear the workspace record: %v", id, capGateway, err)
				}
			}
		}
		if hasCap(caps, capMCP) {
			remove(capMCP, spec.mcpConfig, spec.removeMCP)
		}
		if hasCap(caps, capCapture) {
			remove(capCapture, spec.otelConfig, spec.removeOtel)
			if spec.removeTracePlugin != nil && spec.otelConfig != nil {
				for _, path := range scopedPaths(capCapture, spec.otelConfig, opts) {
					switch removed, err := spec.removeTracePlugin(path); {
					case err != nil:
						rep.fail("%-8s %-9s %s plugin: %v", id, capCapture, spec.tracePluginName, err)
						r.Error = err.Error()
						failed = true
					case removed:
						rep.ok("orq removed the %s plugin from %s", spec.tracePluginName, id)
						if !slices.Contains(removedFrom, capCapture) {
							removedFrom = append(removedFrom, capCapture)
						}
					}
				}
			}
		}
		r.Removed = withOtelAlias(removedFrom)
		rows = append(rows, r)
	}
	if hasCap(caps, capSkills) {
		// skills.Remove always returns a non-nil *Result, even on error, so
		// res.Skipped below is safe to range over unconditionally.
		res, err := skills.Remove(agents, skillsRemoveScope(opts))
		switch {
		case err != nil:
			rep.fail("%-8s %-9s %v", "", capSkills, err)
			failed = true
		case len(res.Removed) > 0:
			rep.ok("orq skills removed (%d entries)", len(res.Removed))
		}
		skillsRemoved = res.Removed
		// "Stopped tracking", not "skipped": the record is gone too, so this
		// is the last time any orq command names the path.
		for _, path := range res.Skipped {
			rep.warn("%s is no longer ours — left in place, and orq has stopped tracking it", tilde(path))
		}
		if n, dirs := countDirs(res.Elsewhere); n > 0 {
			rep.info("%-8s %-9s left %d links in %d other director%s — run 'orq disconnect skills --local' from there", "", capSkills, n, dirs, plural(dirs, "y", "ies"))
		}
	}
	return rows, skillsRemoved, failed
}

// disconnectOnLogout offers to remove orq from the agents this machine wired.
// Logout otherwise leaves kimi's config holding the key literally, and today
// only prints a line telling the user to run disconnect themselves.
//
// Defaults to no, and is skipped without a TTY: signing out is routine, and
// rewriting another program's config on the way past is not. Runs after the
// credentials are cleared, which is safe because removal is pure filesystem.
//
// --yes suppresses the question rather than answering it. That flag means "do
// not ask me about signing out"; taking it as consent to rewrite another
// program's config would be a much larger yes than the one given, and asking
// anyway would hang the scripts that pass it. --disconnect is how a script
// opts in.
func disconnectOnLogout(opts *setupOptions, assumeYes bool) ([]disconnectRow, bool) {
	// Every capability this binary writes, not just the gateway: a logout that
	// removes the provider entry and leaves the MCP server and the skills behind
	// undoes half of what `orq connect` wrote. The agent set has to widen with
	// it — detectedAgents filters on writeProvider, which excludes claude, and
	// claude is the agent most likely to be carrying both of the other two.
	caps := availableCapabilities()
	wired := agentsToInspect(caps)
	targets := wiredTargets(wired, caps, opts)
	if len(targets) == 0 {
		return nil, false
	}
	rep := newReporter(false)
	if !assumeYes {
		if opts.noInput || opts.yes {
			return nil, false
		}
		names := make([]string, 0, len(targets))
		seen := map[string]bool{}
		for _, t := range targets {
			if !seen[t.agent] {
				seen[t.agent] = true
				names = append(names, t.agent)
			}
		}
		if !opts.confirm(fmt.Sprintf("Also remove orq from your coding agents (%s)?", strings.Join(names, ", ")), false) {
			return nil, false
		}
	}
	rows, _, failed := removeWiring(rep, wired, caps, opts, false)
	return rows, failed
}

// reportCredentialSurvives corrects the mental model disconnect otherwise
// leaves: this removed the wire, not the key. The key is still live in the
// workspace and still works anywhere else it was copied -- the shell env file,
// an agent not named in this run, a CI secret. It said "the API key is
// untouched -- still valid, and still saved for the next 'orq connect'", which
// mixed a convenience fact about local storage with a security one about the
// server, and the reassuring half is the half people read.
func reportCredentialSurvives(rep *reporter) {
	if saved, _ := savedAPIKey(); saved == "" {
		return
	}
	if id := savedGatewayKeyID(); id != "" {
		rep.info("not revoked: the key still works. To revoke it: orq api-keys delete %s", id)
		return
	}
	rep.info("not revoked: the key still works wherever else it was copied")
}

// checkScopeFlags rejects the two things --local can mean that the user cannot
// have. Naming both is already a parse error (scopeFlag), so what is left is
// --local from $HOME: $HOME is not a project, and the ~/.mcp.json it would
// produce follows the user into every session started from home instead of
// scoping anything.
//
// A --local run that scopes nothing is a warning, not a failure: the gateway is
// machine-wide for every agent (every provider resolver is home- or env-rooted),
// so the flag is ignorable rather than wrong.
func checkScopeFlags(rep *reporter, opts *setupOptions, caps []string) error {
	if opts.useLoginToken {
		if profileInForce() {
			return bartolocli.NewUsageError(loginTokenProfileError())
		}
		if !hasCap(caps, capCapture) {
			return bartolocli.NewUsageError(errors.New("--use-login-token applies to capture only; add capture to the capabilities"))
		}
		if session, _ := auth.ReadSession(); session == nil {
			return bartolocli.NewUsageError(errors.New("--use-login-token needs a login: run 'orq auth login'"))
		}
	}
	if opts.scope != scopeLocal {
		return nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		if cwd, cerr := os.Getwd(); cerr == nil && skills.SameDir(cwd, home) {
			return fmt.Errorf("--local writes project config into the current directory, and %s is your home directory, not a project — config written there applies to every session you start from home rather than to one project. Use --global", tilde(home))
		}
	}
	// Named per capability, not once for the run: everything unscoped in this
	// run is about to be written machine-wide despite the flag, and saying so
	// is the difference between a warning and a wire the user did not ask for.
	unscoped := unscopedCaps(caps)
	switch {
	case len(unscoped) == len(caps):
		rep.warn("--local has nothing to scope here: %s %s machine-wide", strings.Join(unscoped, " and "), plural(len(unscoped), "is", "are"))
	case len(unscoped) > 0:
		rep.warn("--local scopes mcp and skills only: %s %s machine-wide either way", strings.Join(unscoped, " and "), plural(len(unscoped), "is", "are"))
	}
	return nil
}

// capScoped reports whether a capability has a project scope at all. Scope is
// a property of the capability, not of the run, so `orq disconnect codex
// --local` cannot narrow to a project and then delete the machine-wide
// gateway anyway.
func capScoped(cap string) bool { return cap == capMCP || cap == capSkills }

// unscopedCaps is the requested capabilities a named scope cannot reach.
func unscopedCaps(caps []string) []string {
	var out []string
	for _, c := range caps {
		if !capScoped(c) {
			out = append(out, c)
		}
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// mcpWriteScope is the scope a write lands in: the flag when one was named,
// global otherwise. A write has to pick one, so scopeUnset resolves to global
// here — unlike a removal, which takes both.
func mcpWriteScope(opts *setupOptions) bool { return opts.scope != scopeLocal }

// skillsWriteScope mirrors mcpWriteScope for the skills package: a write picks
// one scope, and scopeUnset means global.
func skillsWriteScope(opts *setupOptions) skills.Scope {
	if opts.scope == scopeLocal {
		return skills.ScopeLocal
	}
	return skills.ScopeGlobal
}

// skillsRemoveScope mirrors scopedPaths: a named scope removes from that one,
// none removes from both.
func skillsRemoveScope(opts *setupOptions) skills.Scope {
	switch opts.scope {
	case scopeLocal:
		return skills.ScopeLocal
	case scopeGlobal:
		return skills.ScopeGlobal
	}
	return skills.ScopeBoth
}

// scopeLabel names a scope for the reader. "local" rather than "project"
// because that is the flag the user types to reach it.
func scopeLabel(global bool) string {
	if global {
		return "global"
	}
	return "local"
}

// scopedPaths is removeWiring's view of bothScopePaths: naming a scope removes
// from that one, naming none removes from both. Both is the default because a
// project-scoped entry would otherwise survive every `orq disconnect` run by
// anyone who does not remember which scope it landed in.
func scopedPaths(cap string, resolve func(bool) (string, error), opts *setupOptions) []string {
	scope := opts.scope
	// An unscoped capability ignores the flags entirely: its config is
	// machine-wide, and honouring --local here would be a removal narrowed to a
	// project that still deletes the only file there is.
	if !capScoped(cap) {
		scope = scopeUnset
	}
	if scope == scopeUnset {
		return bothScopePaths(resolve)
	}
	path, err := resolve(scope == scopeGlobal)
	if err != nil || path == "" {
		return nil
	}
	return []string{path}
}

// bothScopePaths resolves the project and global paths, deduplicated: many
// agents resolve both scopes to the same file.
func bothScopePaths(resolve func(bool) (string, error)) []string {
	seen := map[string]bool{}
	var out []string
	for _, global := range []bool{false, true} {
		if path, err := resolve(global); err == nil && path != "" && !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// runCredentialFreeSetup handles an explicitly selected skills/MCP setup
// without authentication. It keeps the interactive onboarding order identical
// to the authenticated path: agents, functionality, then scope.
func runCredentialFreeSetup(cmd *cobra.Command, opts *setupOptions) error {
	rep := newReporter(opts.unattended)
	agents, err := promptForAgents(rep, availableCapabilities())
	if err != nil {
		return fmt.Errorf("setup cancelled at the agent selection: %w", err)
	}
	if len(agents) == 0 {
		rep.info("nothing selected — orq connect wires an agent anytime")
		return nil
	}
	caps, err := resolveCapabilities(rep, opts, agents)
	if err != nil {
		return fmt.Errorf("setup cancelled at the capability selection: %w", err)
	}
	if len(caps) == 0 {
		rep.info("nothing selected — orq connect wires an agent anytime")
		return nil
	}
	if err := checkScopeFlags(rep, opts, caps); err != nil {
		return err
	}
	if err := resolveScope(rep, opts, caps); err != nil {
		return fmt.Errorf("setup cancelled at the scope selection: %w", err)
	}
	return connectCredentialFreeSelection(cmd, opts, agents, caps)
}

// connectCredentialFreeSelection hands the choices already made by setup to
// connect without asking for agents, capabilities, or scope a second time.
// The named args carry those answers; --yes must retain its original meaning
// so a later overwrite confirmation is never accepted implicitly.
func connectCredentialFreeSelection(cmd *cobra.Command, opts *setupOptions, agents, caps []string) error {
	args := append(append([]string{}, agents...), caps...)
	wireOpts := *opts
	return runConnect(cmd, &wireOpts, args, false)
}

// setupConnectStep is setup's step 3: a consent gate, then connect's
// interactive selection. Non-interactive runs wire nothing and point at
// `orq connect`, which composes with setup in CI.
func setupConnectStep(rep *reporter, client *auth.Client, state *authState, opts *setupOptions) ([]agentResult, error) {
	if opts.noInput {
		rep.info("Next: orq connect — wires the coding agents on this machine")
		return nil, nil
	}
	rep.note("Connecting routes an agent's model calls through the orq gateway.")
	if !opts.confirm("Connect your coding agents now?", true) {
		rep.info("Next: orq connect — anytime, same credential")
		return nil, nil
	}
	// The onboarding order is deliberate: choose the agents first, then what
	// they should receive, then where scope-capable configuration is installed.
	// The agent picker considers every available capability so the user can
	// make that choice without the capability question constraining it first.
	agents, err := promptForAgents(rep, availableCapabilities())
	if err != nil {
		return nil, fmt.Errorf("setup cancelled at the agent selection: %w", err)
	}
	if len(agents) == 0 {
		rep.info("nothing selected — orq connect wires an agent anytime")
		return nil, nil
	}
	caps, err := resolveCapabilities(rep, opts, agents)
	if err != nil {
		return nil, fmt.Errorf("setup cancelled at the capability selection: %w", err)
	}
	if len(caps) == 0 {
		rep.info("nothing selected — orq connect wires an agent anytime")
		return nil, nil
	}
	opts.caps = caps
	opts.noGateway = !hasCap(caps, capGateway)

	if err := checkScopeFlags(rep, opts, caps); err != nil {
		return nil, err
	}
	if err := resolveScope(rep, opts, caps); err != nil {
		return nil, fmt.Errorf("setup cancelled at the scope selection: %w", err)
	}
	opts.agents = agents
	opts.agentsChosen = true // picked in the wizard
	// setup ends on the final screen, which lists every wire per agent. The
	// per-agent progress lines say the same thing, so setup takes the screen
	// and connect — which has no screen — keeps the lines.
	opts.finalScreen = true
	results, err := instrumentAgents(rep, client, state, opts)
	if err != nil {
		return nil, err
	}
	return connectSetupCapabilities(rep, opts, agents, results), nil
}

// connectSetupCapabilities runs the credential-independent legs after setup's
// gateway work. Setup offers both in its picker, and its final screen must
// report their outcomes alongside the gateway wire.
func connectSetupCapabilities(rep *reporter, opts *setupOptions, agents []string, results []agentResult) []agentResult {
	if hasCap(opts.caps, capMCP) {
		mcpResults, _ := connectMCP(rep, opts, agents)
		results = applyMCPResults(results, mcpResults)
	}
	if hasCap(opts.caps, capCapture) {
		otelResults, _ := connectOtel(rep, opts, agents)
		results = applyOtelResults(results, otelResults)
		offerGitLinking(rep, opts, otelResults)
	}
	return results
}

// applyMCPResults folds the MCP leg into setup's per-agent results, so the final
// screen and setup_complete agree with the terminal: an entry the user asked for
// and did not get is not a complete setup.
//
// It writes MCP and MCPError, never Error: Error is the gateway's, and an agent
// that lost both wires in one run has two things to say. An agent with no row of
// its own — a gateway-less agent in a run that wrote nothing else for it — gets
// one, or its outcome would reach neither the screen nor the verdict.
func applyMCPResults(results []agentResult, mcp []mcpResult) []agentResult {
	for _, m := range mcp {
		if m.Error == "" && m.Path == "" {
			continue
		}
		found := false
		for i := range results {
			if results[i].Agent != m.Agent {
				continue
			}
			found = true
			results[i].MCP, results[i].MCPError = m.Path, m.Error
		}
		if !found {
			results = append(results, agentResult{Agent: m.Agent, MCP: m.Path, MCPError: m.Error})
		}
	}
	return results
}

// applyOtelResults preserves the gateway and MCP outcomes while adding the
// native telemetry write to setup's final screen and setup_complete verdict.
// A skip for an unsupported agent is informational, like connect.
func applyOtelResults(results []agentResult, otel []otelResult) []agentResult {
	for _, o := range otel {
		if o.Error == "" && o.Path == "" && o.Plugin == "" && o.PluginError == "" && o.PluginSkipped == "" {
			continue
		}
		found := false
		for i := range results {
			if results[i].Agent != o.Agent {
				continue
			}
			found = true
			results[i].Otel, results[i].OtelError = o.Path, o.Error
			results[i].OtelPlugin, results[i].OtelPluginError = otelPluginSummary(o)
		}
		if !found {
			plugin, pluginErr := otelPluginSummary(o)
			results = append(results, agentResult{Agent: o.Agent, Otel: o.Path, OtelError: o.Error, OtelPlugin: plugin, OtelPluginError: pluginErr})
		}
	}
	return results
}

// otelPluginSummary is the orq-trace row of setup's final screen: a skip is
// shown as a failure because the sessions it would capture are not captured.
func otelPluginSummary(o otelResult) (detail, failure string) {
	switch {
	case o.PluginError != "":
		return "", o.PluginError
	case o.PluginSkipped != "":
		return "", o.PluginSkipped
	}
	return tracePluginDetail(tracePluginOutcome{State: o.Plugin, Version: o.PluginVersion, NoKey: o.PluginNoKey}), ""
}

// gatewayOptedOut reports an opt-in agent whose gateway this run did not ask
// for. Both halves are needed: the gateway named, ticked or implied by
// --subscription, and the agent named or picked, so `orq connect --gateway
// --yes` routes the detected provider agents and leaves Claude alone.
func gatewayOptedOut(spec agentSpec, opts *setupOptions) bool {
	return spec.gatewayOptIn && (!(opts.gatewayExplicit && opts.agentsChosen) || opts.optInGatewayDeclined)
}

// allGatewayOptedOut reports whether no agent in this run gets the gateway.
func allGatewayOptedOut(agents []string, opts *setupOptions) bool {
	for _, id := range agents {
		if spec, ok := lookupAgent(id); !ok || !gatewayOptedOut(spec, opts) {
			return false
		}
	}
	return len(agents) > 0
}

// allGatewayOptIn reports whether every agent is opt-in for the gateway.
func allGatewayOptIn(agents []string) bool {
	for _, id := range agents {
		if spec, ok := lookupAgent(id); !ok || !spec.gatewayOptIn {
			return false
		}
	}
	return len(agents) > 0
}

func gatewayOptInNote(id string) string {
	return fmt.Sprintf("%-8s gateway   not wired by default: it changes where every %s session bills; pass --gateway to route it through orq", id, id)
}
