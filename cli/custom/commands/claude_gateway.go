package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
	"orq/cli/custom/skills"
)

// Claude Code has no provider config: it reads its endpoint and credential from
// the environment. The persistent gateway therefore writes the variables
// `orq launch claude` sets for one session into the env block of Claude's user
// settings.json, which Claude applies to every session it starts.
//
// Ownership is per key. Before the first write of a key the value it replaces
// is recorded beside settings.json, so `orq disconnect claude gateway` puts
// back exactly what was there, and a key the user edited after connect is
// theirs again: connect refuses to overwrite it and disconnect leaves it be,
// unless the edit is itself an orq route (see removeClaudeGateway).

const (
	claudeEnvBaseURL    = "ANTHROPIC_BASE_URL"
	claudeEnvAuthToken  = "ANTHROPIC_AUTH_TOKEN"
	claudeEnvAPIKey     = "ANTHROPIC_API_KEY"
	claudeEnvToolSearch = "ENABLE_TOOL_SEARCH"
)

// claudeGatewayKeys is every env key the gateway leg may own.
var claudeGatewayKeys = []string{claudeEnvBaseURL, claudeEnvAuthToken, claudeEnvAPIKey, launch.ClaudeHeadersEnv, claudeEnvToolSearch}

// claudeGatewayChangedKey names an owned key whose current value is no longer
// the one connect wrote, or "".
func claudeGatewayChangedKey(o *launch.ClaudeGatewayOwnership, env map[string]any) string {
	keys := make([]string, 0, len(o.Written))
	for k := range o.Written {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if got, ok := env[k].(string); !ok || got != o.Written[k] {
			return k
		}
	}
	return ""
}

// claudeGatewayConflict refuses settings that would take the route over: a
// provider switch sends Claude to Bedrock or Vertex instead of the gateway, and
// an apiKeyHelper replaces the credential connect writes.
func claudeGatewayConflict(cfg, env map[string]any, subscription bool) error {
	for _, k := range launch.ClaudeProviderSwitches() {
		if v, ok := env[k].(string); ok && launch.ClaudeEnvOn(k, v) {
			return fmt.Errorf("%s in Claude's settings sends it to that provider, so the gateway would route nothing; remove it before connecting", k)
		}
	}
	if !subscription {
		if helper, ok := cfg["apiKeyHelper"].(string); ok && strings.TrimSpace(helper) != "" {
			return errors.New("apiKeyHelper in Claude's settings replaces the orq API key; remove it before connecting")
		}
	}
	return nil
}

// claudeGatewayValues is the env the route needs. Workspace billing sends the
// orq key as the bearer. Subscription billing blanks the token so Claude keeps
// its own login as the bearer, and moves the orq key into a header.
// ENABLE_TOOL_SEARCH is only claimed when nothing else set it, because a value
// the user chose wins, as it does under `orq launch`.
func claudeGatewayValues(o *launch.ClaudeGatewayOwnership, env map[string]any, baseURL, apiKey string, subscription bool) map[string]string {
	want := map[string]string{
		claudeEnvBaseURL:   baseURL,
		claudeEnvAPIKey:    "",
		claudeEnvAuthToken: apiKey,
	}
	if subscription {
		want[claudeEnvAuthToken] = ""
		want[launch.ClaudeHeadersEnv] = mergeOrqKeyHeader(claudeGatewayPrior(o, env, launch.ClaudeHeadersEnv), apiKey)
	}
	if _, owned := o.Written[claudeEnvToolSearch]; owned {
		want[claudeEnvToolSearch] = "true"
	} else if _, set := env[claudeEnvToolSearch]; !set {
		want[claudeEnvToolSearch] = "true"
	}
	return want
}

// claudeGatewayPrior is the value a key would have without orq: the recorded
// original for an owned key, the current value otherwise.
func claudeGatewayPrior(o *launch.ClaudeGatewayOwnership, env map[string]any, key string) string {
	if raw, owned := o.Original[key]; owned {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	s, _ := env[key].(string)
	return s
}

// mergeOrqKeyHeader keeps the user's own custom headers and replaces any
// x-orq-api-key line among them. Claude separates entries with newlines.
func mergeOrqKeyHeader(existing, apiKey string) string {
	rest := withoutOrqKeyHeader(existing)
	if rest != "" {
		rest += "\n"
	}
	return rest + launch.OrqAPIKeyHeader + ": " + apiKey
}

func withoutOrqKeyHeader(headers string) string {
	_, rest, _ := launch.SplitOrqKeyHeader(headers)
	return rest
}

// writeClaudeGateway is claude's writeProvider. The catalogue is not written
// anywhere: Claude resolves its own model ids and the gateway serves them.
func writeClaudeGateway(path, routerURL, apiKey string, models []auth.RouterModel, _ string) (int, error) {
	return writeClaudeGatewaySettings(path, routerURL, apiKey, false)
}

// writeClaudeGatewaySubscription is claude's subscription writer. A Claude
// subscription serves only anthropic/ models, so a workspace without one has
// nothing this route can reach.
func writeClaudeGatewaySubscription(path, routerURL, apiKey string, models []auth.RouterModel, _ string) (int, error) {
	anthropic := false
	for _, m := range models {
		anthropic = anthropic || m.Provider == "anthropic"
	}
	if !anthropic {
		return 0, errors.New("a Claude subscription serves only anthropic/ models, and this workspace has none enabled")
	}
	return writeClaudeGatewaySettings(path, routerURL, apiKey, true)
}

func writeClaudeGatewaySettings(path, routerURL, apiKey string, subscription bool) (int, error) {
	if strings.TrimSpace(apiKey) == "" {
		return 0, errors.New("no API key to write")
	}
	_, statErr := os.Stat(path)
	cfg, err := readJSONConfig(path)
	if err != nil {
		return 0, err
	}
	env, err := claudeSettingsEnv(cfg)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	createdEnv := env == nil
	if env == nil {
		env = map[string]any{}
	}
	if err := claudeGatewayConflict(cfg, env, subscription); err != nil {
		return 0, err
	}
	o, err := launch.ReadClaudeGatewayOwnership(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		o = &launch.ClaudeGatewayOwnership{
			Version: 1, Original: map[string]json.RawMessage{}, Written: map[string]string{},
			CreatedFile: errors.Is(statErr, os.ErrNotExist), CreatedEnv: createdEnv,
		}
		// An orq route with no record (its record lost, or written before
		// there was one) is not the user's original: taking it as one would
		// make disconnect put the route straight back.
		stripClaudeOrqRoute(env)
	case err != nil:
		return 0, err
	}
	if k := claudeGatewayChangedKey(o, env); k != "" {
		return 0, fmt.Errorf("%s in Claude's settings was changed after orq connected; run 'orq disconnect claude gateway' before reconnecting", k)
	}

	baseURL := launch.ClaudeGatewayURL(strings.TrimSuffix(routerURL, "/v3/router"), os.Getenv)
	want := claudeGatewayValues(o, env, baseURL, apiKey, subscription)
	for _, k := range claudeGatewayKeys {
		v, wanted := want[k]
		_, owned := o.Written[k]
		switch {
		case wanted:
			if !owned {
				prior, err := json.Marshal(env[k]) // an absent key marshals to null
				if err != nil {
					return 0, err
				}
				o.Original[k] = prior
			}
			env[k] = v
			o.Written[k] = v
		case owned:
			// Switching billing mode releases a key the other mode needed.
			restoreClaudeEnvKey(env, k, o.Original[k])
			delete(o.Original, k)
			delete(o.Written, k)
		}
	}
	o.Subscription = subscription
	cfg["env"] = env

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}
	// Ownership first: a settings write that lands without its record could
	// never be undone, while a record without the write is harmless.
	if err := launch.WriteClaudeGatewayOwnership(path, o); err != nil {
		return 0, err
	}
	if err := writeJSONConfig(path, cfg); err != nil {
		return 0, err
	}
	return 0, nil
}

func restoreClaudeEnvKey(env map[string]any, k string, original json.RawMessage) {
	if len(original) == 0 || bytes.Equal(original, []byte("null")) {
		delete(env, k)
		return
	}
	var v any
	if json.Unmarshal(original, &v) == nil {
		env[k] = v
	}
}

// claudeGatewayPresent is the read side: settings.json routes Claude through
// orq, whether or not the ownership record survived. The record decides what
// disconnect restores; it is not evidence of what Claude does.
func claudeGatewayPresent(path string) bool {
	route, _ := launch.ClaudeSettingsOrqRoute(path, os.Getenv)
	return route
}

// claudeGatewaySubscription reports whether the route bills to the Claude subscription.
func claudeGatewaySubscription(path string) bool {
	_, sub := launch.ClaudeSettingsOrqRoute(path, os.Getenv)
	return sub
}

// claudeGatewayWarning explains a route in force that the record does not
// account for, or "" when the record and settings.json agree.
func claudeGatewayWarning(path string) string {
	if !claudeGatewayPresent(path) {
		return ""
	}
	o, err := launch.ReadClaudeGatewayOwnership(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "settings.json routes through orq, but orq connect has no record of writing it; 'orq disconnect claude gateway' removes it"
	case err != nil:
		return err.Error()
	}
	cfg, err := readJSONConfig(path)
	if err != nil {
		return err.Error()
	}
	env, _ := claudeSettingsEnv(cfg)
	if k := claudeGatewayChangedKey(o, env); k != "" {
		return k + " changed since orq connect wrote it; 'orq disconnect claude gateway' removes the route"
	}
	return ""
}

// stripClaudeOrqRoute removes an orq route from env: the x-orq-api-key header
// line, keeping any other headers, and, when the base URL is orq's own, that
// base URL, the bearer it carries under workspace billing and the blank
// ANTHROPIC_API_KEY that keeps a user key from overriding it. A route that is
// orq's only by its header keeps its base URL: that endpoint is the user's
// proxy. Reports whether env changed.
func stripClaudeOrqRoute(env map[string]any) bool {
	if route, _ := launch.ClaudeEnvOrqRoute(env, os.Getenv); !route {
		return false
	}
	if base, _ := env[claudeEnvBaseURL].(string); launch.ClaudeBaseIsOrq(base, os.Getenv) {
		delete(env, claudeEnvBaseURL)
		delete(env, claudeEnvAuthToken)
		if v, ok := env[claudeEnvAPIKey].(string); ok && v == "" {
			delete(env, claudeEnvAPIKey)
		}
	}
	if headers, ok := env[launch.ClaudeHeadersEnv].(string); ok {
		if rest := withoutOrqKeyHeader(headers); rest == "" {
			delete(env, launch.ClaudeHeadersEnv)
		} else {
			env[launch.ClaudeHeadersEnv] = rest
		}
	}
	return true
}

// claudeGatewayKey reads back the orq key the route carries, for doctor's
// stale-key check: the bearer under workspace billing, the header otherwise.
func claudeGatewayKey(path string) string {
	cfg, err := readJSONConfig(path)
	if err != nil {
		return ""
	}
	env, _ := claudeSettingsEnv(cfg)
	if token, _ := env[claudeEnvAuthToken].(string); token != "" {
		return token
	}
	headers, _ := env[launch.ClaudeHeadersEnv].(string)
	key, _, _ := launch.SplitOrqKeyHeader(headers)
	return key
}

// removeClaudeGateway restores every owned key that still holds what connect
// wrote; a key the user changed since is theirs and stays as it is, unless it
// still routes through orq. Whatever is left must not route through orq,
// record or not: an orq route that survives the restore, because the record
// was lost, its original was itself an orq route, or the user edited it to
// another orq endpoint, is stripped too, so disconnect never reports success
// over a route still in force. A hand-edited orq base URL is lost with it.
func removeClaudeGateway(path string) (bool, error) {
	o, err := launch.ReadClaudeGatewayOwnership(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		o = &launch.ClaudeGatewayOwnership{}
	case err != nil:
		return false, err
	}
	cfg, err := readJSONConfig(path)
	if err != nil {
		return false, err
	}
	env, err := claudeSettingsEnv(cfg)
	if err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	changed := false
	if env != nil {
		for k, written := range o.Written {
			if got, ok := env[k].(string); ok && got == written {
				restoreClaudeEnvKey(env, k, o.Original[k])
				changed = true
			}
		}
		if stripClaudeOrqRoute(env) {
			changed = true
		}
		if o.CreatedEnv && len(env) == 0 {
			delete(cfg, "env")
		}
		switch {
		case o.CreatedFile && len(cfg) == 0:
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
		case changed:
			if err := writeJSONConfig(path, cfg); err != nil {
				return false, err
			}
		}
	}
	if err := os.Remove(launch.ClaudeSettingsGatewayOwnershipPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return changed, err
	}
	return changed, nil
}

// claudeManagedDir is where Claude Code reads file-based managed settings.
var claudeManagedDir = func() string {
	switch runtime.GOOS {
	case "darwin":
		return "/Library/Application Support/ClaudeCode"
	case "windows":
		return `C:\Program Files\ClaudeCode`
	default:
		return "/etc/claude-code"
	}
}()

// claudeBaseURLOverride reports the source that sets the ANTHROPIC_BASE_URL a
// Claude session started in dir obeys, when that is not userPath and the value
// differs from userPath's. Claude Code applies the settings files' env over the
// shell, highest first: managed (managed-settings.json, then managed-settings.d
// in name order, later files winning), the project local file at the git root,
// then in dir (the root's wins), shared project in dir, user. The shell counts
// only when no file sets the key.
//
// ponytail: file sources only. MDM profiles, server-managed settings and
// --settings are invisible from here, and the local file is read from dir and
// its git root, not a worktree's main checkout.
func claudeBaseURLOverride(userPath, dir, managedDir string, getenv func(string) string) (source, base string) {
	userBase := claudeEnvString(userPath, claudeEnvBaseURL)
	dropIns, _ := filepath.Glob(filepath.Join(managedDir, "managed-settings.d", "*.json"))
	slices.Reverse(dropIns)
	chain := append(dropIns, filepath.Join(managedDir, "managed-settings.json"))
	if root, ok := skills.RepoRoot(dir); ok {
		chain = append(chain, filepath.Join(root, ".claude", "settings.local.json"))
	}
	chain = append(chain, filepath.Join(dir, ".claude", "settings.local.json"), filepath.Join(dir, ".claude", "settings.json"))
	for _, p := range chain {
		if filepath.Clean(p) == filepath.Clean(userPath) {
			break
		}
		if v := claudeEnvString(p, claudeEnvBaseURL); v != "" {
			source, base = p, v
			break
		}
	}
	if source == "" && userBase == "" {
		source, base = "the shell's "+claudeEnvBaseURL, getenv(claudeEnvBaseURL)
	}
	if base == "" || strings.TrimRight(base, "/") == strings.TrimRight(userBase, "/") {
		return "", ""
	}
	return source, base
}

func claudeEnvString(path, key string) string {
	cfg, err := readJSONConfig(path)
	if err != nil {
		return ""
	}
	env, _ := claudeSettingsEnv(cfg)
	v, _ := env[key].(string)
	return strings.TrimSpace(v)
}

// claudeBaseURLOverrideWarning is the status and doctor line for
// claudeBaseURLOverride when orq is on either side of it, or "".
func claudeBaseURLOverrideWarning(userPath string) string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	source, base := claudeBaseURLOverride(userPath, dir, claudeManagedDir, os.Getenv)
	if source == "" {
		return ""
	}
	toOrq := launch.ClaudeBaseIsOrq(base, os.Getenv)
	switch {
	case claudeGatewayPresent(userPath):
		via := "a non-orq endpoint"
		if toOrq {
			via = "another orq endpoint"
		}
		return fmt.Sprintf("%s sets %s=%s, so Claude started here routes through %s instead of the orq route in %s", source, claudeEnvBaseURL, base, via, userPath)
	case toOrq:
		return fmt.Sprintf("%s sets %s=%s, so Claude started here routes through orq although %s has no orq route", source, claudeEnvBaseURL, base, userPath)
	}
	return ""
}
