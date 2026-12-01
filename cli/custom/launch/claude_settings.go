package launch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// OrqAPIKeyHeader is the header that carries the orq key when Authorization
// holds the caller's own subscription credential. Exported so `orq connect`
// writes the same name a launched session sends.
const OrqAPIKeyHeader = orqAPIKeyHeader

// ClaudeHeadersEnv is the variable Claude Code reads extra request headers from.
const ClaudeHeadersEnv = claudeHeadersEnv

// ClaudeGatewayURL is the anthropic-native gateway endpoint for apiBase, the
// same resolution a launched session uses: ORQ_ANTHROPIC_BASE_URL, then a
// self-hosted base, then the hosted default.
func ClaudeGatewayURL(apiBase string, getenv func(string) string) string {
	return firstNonEmpty(
		getenv("ORQ_ANTHROPIC_BASE_URL"),
		deriveFromAPIBase(apiBase, "/v3/anthropic"),
		DefaultClaudeGatewayURL,
	)
}

// ClaudeSettingsPath is Claude Code's user settings file: under
// $CLAUDE_CONFIG_DIR when set, ~/.claude otherwise.
func ClaudeSettingsPath(getenv func(string) string) (string, error) {
	if dir := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "settings.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", "settings.json"), nil
}

// ClaudeSettingsGatewayOwnershipPath is the record `orq connect claude gateway`
// keeps beside settings.json. Its presence is how launch tells an orq-written
// route from one the user set by hand.
func ClaudeSettingsGatewayOwnershipPath(settingsPath string) string {
	return settingsPath + ".orq-gateway.json"
}

// persistentClaudeGateway reports a gateway route `orq connect` wrote into
// Claude's settings.json, and whether it is the subscription form. Claude Code
// applies that file's env block over the environment it was started with, so
// such a route outlives anything a launch sets or clears.
func persistentClaudeGateway(getenv func(string) string) (wired, subscription bool) {
	path, err := ClaudeSettingsPath(getenv)
	if err != nil {
		return false, false
	}
	if _, err := os.Stat(ClaudeSettingsGatewayOwnershipPath(path)); err != nil {
		return false, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	var cfg struct {
		Env map[string]any `json:"env"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return false, false
	}
	base, _ := cfg.Env["ANTHROPIC_BASE_URL"].(string)
	if strings.TrimSpace(base) == "" {
		return false, false
	}
	headers, _ := cfg.Env[claudeHeadersEnv].(string)
	return true, strings.Contains(strings.ToLower(headers), orqAPIKeyHeader+":")
}

// ClaudeProviderSwitches are the env switches that move Claude off the
// Anthropic API onto a provider with its own endpoint.
func ClaudeProviderSwitches() []string { return slices.Clone(claudeProviderSwitches) }

// ClaudeEnvOn reports whether Claude acts on variable k set to v.
func ClaudeEnvOn(k, v string) bool { return claudeEnvOn(k, v) }

// persistentGatewayWarnings names what a settings.json route does to this
// launch. Claude Code applies that file's env over the environment a launch
// hands it (checked against 2.1.332: with both set, every request went to the
// settings.json base URL with its token), so the launch's own routing choice
// loses wherever the two disagree.
func persistentGatewayWarnings(ctx *AgentContext) []string {
	wired, subscription := persistentClaudeGateway(ctx.Getenv)
	if !wired {
		return nil
	}
	const undo = "run 'orq disconnect claude gateway' to stop that"
	switch {
	case !ctx.Flags.Router:
		return []string{"--no-gateway has no effect: 'orq connect' wrote gateway routing into Claude's settings.json, which Claude applies over this launch; " + undo}
	case subscription && !ctx.Flags.Subscription:
		return []string{"Claude's settings.json routes through orq on your Claude subscription, and Claude applies it over this launch, so usage bills to your subscription, not the workspace; " + undo}
	case !subscription && ctx.Flags.Subscription:
		return []string{"--subscription has no effect: Claude's settings.json routes through orq on the workspace API key, and Claude applies it over this launch; " + undo}
	case subscription && len(threadHeaders(ctx.Flags)) > 0:
		return []string{"--thread-id and --metadata are dropped: the headers in Claude's settings.json replace the ones this launch sets; " + undo}
	}
	return nil
}

// isBillingWarning matches the line routeThroughGateway prints about who pays.
func isBillingWarning(w string) bool {
	return strings.HasPrefix(w, "gateway routing sends this session's model calls") ||
		strings.HasPrefix(w, "--subscription sends this session's model calls")
}
