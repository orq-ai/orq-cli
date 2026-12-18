package commands

import (
	"fmt"
	"slices"
	"strings"

	"github.com/AlecAivazis/survey/v2"
	"github.com/spf13/pflag"
)

// capabilitySelection is the per-capability flag pair on `orq connect`:
// --gateway adds a capability, --no-gateway takes one away. It exists so one
// non-interactive command can say everything the menu asks, which is what an
// agent driving the CLI needs:
//
//	orq connect claude --gateway --subscription --no-capture --mcp
type capabilitySelection struct {
	include map[string]*bool
	exclude map[string]*bool
}

func addCapabilityFlags(f *pflag.FlagSet) *capabilitySelection {
	sel := &capabilitySelection{include: map[string]*bool{}, exclude: map[string]*bool{}}
	help := map[string]string{
		capGateway: "route model calls through the orq AI Gateway",
		capCapture: "capture coding sessions as orq threads",
		capSkills:  "install the orq skills",
		capMCP:     "register the orq MCP server",
	}
	for _, c := range connectCapabilities {
		sel.include[c] = f.Bool(c, false, "Connect "+c+": "+help[c])
		sel.exclude[c] = f.Bool("no-"+c, false, "Leave "+c+" out of this run")
	}
	// The old names keep working for scripts, out of help.
	f.BoolVar(sel.include[capCapture], capOtelAlias, false, "Same as --"+capCapture)
	f.BoolVar(sel.exclude[capCapture], "no-"+capOtelAlias, false, "Same as --no-"+capCapture)
	_ = f.MarkHidden(capOtelAlias)
	_ = f.MarkHidden("no-" + capOtelAlias)
	return sel
}

// resolveConnectCaps settles the capability set from positional names and the
// flag pair. Named capabilities (positional or --cap) are the whole set; with
// none named, every capability is, minus the --no- ones. explicit reports that
// the command line said anything at all about capabilities, which is what
// keeps the menu away.
func resolveConnectCaps(positional []string, sel *capabilitySelection) (caps []string, explicit bool, err error) {
	named := slices.Clone(positional)
	var excluded []string
	for _, c := range connectCapabilities {
		if sel == nil {
			break
		}
		if *sel.include[c] && !slices.Contains(named, c) {
			named = append(named, c)
		}
		if *sel.exclude[c] {
			excluded = append(excluded, c)
		}
	}
	for _, c := range excluded {
		if slices.Contains(named, c) {
			return nil, false, fmt.Errorf("%s is both asked for and left out (--no-%s); pick one", c, c)
		}
	}
	explicit = len(named) > 0 || len(excluded) > 0
	base := named
	if len(base) == 0 {
		base = availableCapabilities()
	}
	for _, c := range base {
		if !slices.Contains(excluded, c) {
			caps = append(caps, c)
		}
	}
	if len(caps) == 0 {
		return nil, true, fmt.Errorf("every capability is left out; nothing to connect")
	}
	return caps, explicit, nil
}

// gatewayNamed reports whether the command line named the gateway itself, as
// opposed to inheriting it from "everything but the --no- ones".
func gatewayNamed(positional []string, sel *capabilitySelection) bool {
	return slices.Contains(positional, capGateway) || (sel != nil && *sel.include[capGateway])
}

// capsReceivedBy keeps the capabilities at least one of agents can receive,
// in menu order. No agents means no filter.
func capsReceivedBy(agents []string) []string {
	if len(agents) == 0 {
		return availableCapabilities()
	}
	var out []string
	for _, c := range availableCapabilities() {
		for _, id := range agents {
			if spec, ok := lookupAgent(id); ok && agentReceives(spec, []string{c}) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// promptConnectCapabilities is the menu `orq connect` and `orq setup` share:
// which capabilities to wire for these agents and, when the gateway is ticked
// for an agent that can bill to its own subscription, who pays. Every answer
// is the user's own choice, so the gateway counts as asked for when ticked.
//
// The gateway starts unticked when every agent is opt-in (claude): pressing
// enter through the menu must not move the user's own Claude billing.
func promptConnectCapabilities(rep *reporter, opts *setupOptions, agents []string) ([]string, error) {
	// The menu only ever runs over agents the user named or picked.
	opts.agentsChosen = true
	offered := capsReceivedBy(agents)
	labels := capabilityLabels()
	display := make([]string, 0, len(offered))
	byLabel := map[string]string{}
	var defaults []string
	for _, c := range offered {
		display = append(display, labels[c])
		byLabel[labels[c]] = c
		if c == capGateway && allGatewayOptIn(agents) {
			continue
		}
		defaults = append(defaults, labels[c])
	}
	pick := opts.pickCapsFn
	if pick == nil {
		pick = func(message string, options, defaults []string) ([]string, error) {
			var chosen []string
			err := survey.AskOne(&survey.MultiSelect{Message: message, Options: options, Default: defaults}, &chosen, promptStdio())
			return chosen, err
		}
	}
	chosen, err := pick("What should orq connect?", display, defaults)
	if err != nil {
		return nil, err
	}
	caps := make([]string, 0, len(chosen))
	for _, label := range chosen {
		caps = append(caps, byLabel[label])
	}
	opts.gatewayExplicit = hasCap(caps, capGateway)
	// Ticked by default for the provider agents, the gateway box says nothing
	// about an opt-in agent picked alongside them. Ask about those by name,
	// defaulting to no, so pressing enter never moves Claude's billing.
	if opts.gatewayExplicit && !allGatewayOptIn(agents) {
		for _, id := range agents {
			spec, ok := lookupAgent(id)
			if !ok || !spec.gatewayOptIn || spec.writeProvider == nil {
				continue
			}
			if !opts.confirm(fmt.Sprintf("Also route %s through orq? Every %s session would then use the gateway", spec.Label, id), false) {
				opts.optInGatewayDeclined = true
			}
		}
	}
	if opts.gatewayExplicit && !opts.subscription {
		if subs := subscriptionAgents(gatewayAgents(agents, opts)); len(subs) > 0 {
			options := []string{
				"orq workspace: the API key's workspace pays for model calls",
				"my own subscription (" + strings.Join(subs, ", ") + "): the subscription pays for those agents; other agents bill to the workspace",
			}
			switch opts.choose("Who pays for routed model calls?", options) {
			case 1:
				opts.subscription = true
			case -1:
				return nil, fmt.Errorf("no billing choice made")
			}
		}
	}
	return caps, nil
}

// subscriptionAgents names the agents among these that can bill routed calls
// to their own subscription, with the models that subscription serves.
func subscriptionAgents(agents []string) []string {
	serves := map[string]string{"claude": "Claude: anthropic/ models", "codex": "ChatGPT: openai/ models"}
	var out []string
	for _, id := range agents {
		if spec, ok := lookupAgent(id); ok && spec.writeSubscriptionProvider != nil {
			if s := serves[id]; s != "" {
				out = append(out, s)
			} else {
				out = append(out, id)
			}
		}
	}
	return out
}

// gatewayAgents is the agents among these whose gateway this run will wire.
func gatewayAgents(agents []string, opts *setupOptions) []string {
	var out []string
	for _, id := range agents {
		if spec, ok := lookupAgent(id); ok && spec.writeProvider != nil && !gatewayOptedOut(spec, opts) {
			out = append(out, id)
		}
	}
	return out
}
