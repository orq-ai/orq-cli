package launch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"orq/cli/custom/auth"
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
// keeps beside settings.json: what it wrote and what it replaced. It decides
// what disconnect may restore, never whether a route is in force; that is read
// from settings.json itself (ClaudeEnvOrqRoute).
func ClaudeSettingsGatewayOwnershipPath(settingsPath string) string {
	return settingsPath + ".orq-gateway.json"
}

// ClaudeEnvOrqRoute reports whether a Claude settings env block sends model
// calls through the orq gateway, and whether it is the subscription form. It
// reads the values only, so a route whose ownership record was lost or never
// written still counts: the record is bookkeeping, the env is what Claude obeys.
//
// A base URL is required, since without one the headers go to Anthropic. It is
// orq's when it carries the x-orq-api-key header, or when it is an orq
// anthropic endpoint: ORQ_ANTHROPIC_BASE_URL, or any URL ending in
// /v3/anthropic, which covers the hosted and self-hosted forms.
func ClaudeEnvOrqRoute(env map[string]any, getenv func(string) string) (route, subscription bool) {
	base, _ := env["ANTHROPIC_BASE_URL"].(string)
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return false, false
	}
	headers, _ := env[claudeHeadersEnv].(string)
	subscription = HeadersCarryOrqKey(headers)
	route = subscription || ClaudeBaseIsOrq(base, getenv)
	return route, route && subscription
}

// ClaudeBaseIsOrq reports whether base is an orq anthropic endpoint:
// ORQ_ANTHROPIC_BASE_URL, or any URL ending in /v3/anthropic.
func ClaudeBaseIsOrq(base string, getenv func(string) string) bool {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return false
	}
	custom := strings.TrimRight(strings.TrimSpace(getenv("ORQ_ANTHROPIC_BASE_URL")), "/")
	return (custom != "" && base == custom) || strings.HasSuffix(base, "/v3/anthropic")
}

// HeadersCarryOrqKey reports whether a newline-separated Claude custom-headers
// value holds an x-orq-api-key entry.
func HeadersCarryOrqKey(headers string) bool {
	_, _, ok := SplitOrqKeyHeader(headers)
	return ok
}

// SplitOrqKeyHeader parses a newline-separated Claude custom-headers value:
// the x-orq-api-key value, the other non-blank lines, and whether the key was there.
func SplitOrqKeyHeader(headers string) (key, rest string, ok bool) {
	var lines []string
	for _, line := range strings.Split(headers, "\n") {
		name, value, _ := strings.Cut(line, ":")
		switch {
		case strings.TrimSpace(line) == "":
		case strings.EqualFold(strings.TrimSpace(name), orqAPIKeyHeader):
			key, ok = strings.TrimSpace(value), true
		default:
			lines = append(lines, line)
		}
	}
	return key, strings.Join(lines, "\n"), ok
}

// ClaudeGatewayOwnership is the record `orq connect claude gateway` keeps
// beside settings.json.
type ClaudeGatewayOwnership struct {
	Version int `json:"version"`
	// Original holds the JSON value a key had before connect first wrote it;
	// JSON null means the key was absent. Only owned keys have an entry.
	Original map[string]json.RawMessage `json:"original"`
	// Written is the value connect last wrote for each owned key.
	Written      map[string]string `json:"written"`
	Subscription bool              `json:"subscription,omitempty"`
	// CreatedFile and CreatedEnv record what connect brought into existence,
	// so disconnect removes those too rather than leaving an empty shell.
	CreatedFile bool `json:"created_file,omitempty"`
	CreatedEnv  bool `json:"created_env,omitempty"`
}

// ReadClaudeGatewayOwnership reads the record beside the settings file at
// settingsPath; a missing record is an os.ErrNotExist error.
func ReadClaudeGatewayOwnership(settingsPath string) (*ClaudeGatewayOwnership, error) {
	path := ClaudeSettingsGatewayOwnershipPath(settingsPath)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var o ClaudeGatewayOwnership
	if err := json.Unmarshal(raw, &o); err != nil || o.Version != 1 || o.Original == nil || o.Written == nil {
		return nil, fmt.Errorf("%s: invalid gateway ownership file", path)
	}
	return &o, nil
}

// WriteClaudeGatewayOwnership writes o beside the settings file at
// settingsPath, with a key file's mode since it holds the key that was written.
func WriteClaudeGatewayOwnership(settingsPath string, o *ClaudeGatewayOwnership) error {
	raw, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return auth.WriteSecretFile(ClaudeSettingsGatewayOwnershipPath(settingsPath), raw)
}

func recordedBaseURL(settingsPath, base string) bool {
	o, err := ReadClaudeGatewayOwnership(settingsPath)
	return err == nil && o.Written["ANTHROPIC_BASE_URL"] == base
}

// persistentClaudeGateway reports an orq gateway route in Claude's
// settings.json, and whether it is the subscription form. Claude Code applies
// that file's env block over the environment it was started with, so such a
// route outlives anything a launch sets or clears.
func persistentClaudeGateway(getenv func(string) string) (wired, subscription bool) {
	path, err := ClaudeSettingsPath(getenv)
	if err != nil {
		return false, false
	}
	return ClaudeSettingsOrqRoute(path, getenv)
}

// ClaudeSettingsOrqRoute is ClaudeEnvOrqRoute for the settings file at path.
// A route on a base URL this shell cannot recognise, such as one written under
// an ORQ_ANTHROPIC_BASE_URL no longer exported, still counts while it holds the
// base URL the ownership record says connect wrote.
func ClaudeSettingsOrqRoute(path string, getenv func(string) string) (route, subscription bool) {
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
	if route, subscription = ClaudeEnvOrqRoute(cfg.Env, getenv); route {
		return route, subscription
	}
	base, _ := cfg.Env["ANTHROPIC_BASE_URL"].(string)
	if base == "" || !recordedBaseURL(path, base) {
		return false, false
	}
	return true, false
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
