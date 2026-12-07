package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
)

// Claude Code has no provider config: it reads its endpoint and credential from
// the environment. The persistent gateway therefore writes the variables
// `orq launch claude` sets for one session into the env block of Claude's user
// settings.json, which Claude applies to every session it starts.
//
// Ownership is per key. Before the first write of a key the value it replaces
// is recorded beside settings.json, so `orq disconnect claude gateway` puts
// back exactly what was there, and a key the user edited after connect is
// theirs again: connect refuses to overwrite it and disconnect leaves it be.

const (
	claudeEnvBaseURL    = "ANTHROPIC_BASE_URL"
	claudeEnvAuthToken  = "ANTHROPIC_AUTH_TOKEN"
	claudeEnvAPIKey     = "ANTHROPIC_API_KEY"
	claudeEnvToolSearch = "ENABLE_TOOL_SEARCH"
)

// claudeGatewayKeys is every env key the gateway leg may own.
var claudeGatewayKeys = []string{claudeEnvBaseURL, claudeEnvAuthToken, claudeEnvAPIKey, launch.ClaudeHeadersEnv, claudeEnvToolSearch}

type claudeGatewayOwnership struct {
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

func readClaudeGatewayOwnership(path string) (*claudeGatewayOwnership, error) {
	raw, err := os.ReadFile(launch.ClaudeSettingsGatewayOwnershipPath(path))
	if err != nil {
		return nil, err
	}
	var o claudeGatewayOwnership
	if err := json.Unmarshal(raw, &o); err != nil || o.Version != 1 || o.Original == nil || o.Written == nil {
		return nil, fmt.Errorf("%s: invalid gateway ownership file", launch.ClaudeSettingsGatewayOwnershipPath(path))
	}
	return &o, nil
}

func writeClaudeGatewayOwnership(path string, o *claudeGatewayOwnership) error {
	raw, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	// It holds the key that was written, so it gets the same mode as a key file.
	return auth.WriteSecretFile(launch.ClaudeSettingsGatewayOwnershipPath(path), raw)
}

// claudeGatewayChangedKey names an owned key whose current value is no longer
// the one connect wrote, or "".
func claudeGatewayChangedKey(o *claudeGatewayOwnership, env map[string]any) string {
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
func claudeGatewayValues(o *claudeGatewayOwnership, env map[string]any, baseURL, apiKey string, subscription bool) map[string]string {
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
func claudeGatewayPrior(o *claudeGatewayOwnership, env map[string]any, key string) string {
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

// withoutOrqKeyHeader drops x-orq-api-key and blank lines from a custom-headers value.
func withoutOrqKeyHeader(headers string) string {
	var lines []string
	for _, line := range strings.Split(headers, "\n") {
		name, _, _ := strings.Cut(line, ":")
		if strings.TrimSpace(line) == "" || strings.EqualFold(strings.TrimSpace(name), launch.OrqAPIKeyHeader) {
			continue
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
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
	o, err := readClaudeGatewayOwnership(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		o = &claudeGatewayOwnership{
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
	if err := writeClaudeGatewayOwnership(path, o); err != nil {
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

// claudeGatewayWarning explains a route in force that the record does not
// account for, or "" when the record and settings.json agree.
func claudeGatewayWarning(path string) string {
	if !claudeGatewayPresent(path) {
		return ""
	}
	o, err := readClaudeGatewayOwnership(path)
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

// stripClaudeOrqRoute removes an orq route from env: the base URL, the bearer
// it carries under workspace billing, the blank ANTHROPIC_API_KEY that keeps a
// user key from overriding it, and the x-orq-api-key header line, keeping any
// other headers. It acts only on what reads as orq's (launch.ClaudeEnvOrqRoute),
// so a user's own endpoint is never touched. Reports whether env changed.
func stripClaudeOrqRoute(env map[string]any) bool {
	if route, _ := launch.ClaudeEnvOrqRoute(env, os.Getenv); !route {
		return false
	}
	delete(env, claudeEnvBaseURL)
	delete(env, claudeEnvAuthToken)
	if v, ok := env[claudeEnvAPIKey].(string); ok && v == "" {
		delete(env, claudeEnvAPIKey)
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
	for _, line := range strings.Split(headers, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(name), launch.OrqAPIKeyHeader) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// removeClaudeGateway restores every owned key that still holds what connect
// wrote; a key the user changed since is theirs and stays as it is. Whatever
// is left must not route through orq, record or not: an orq route that
// survives the restore, because the record was lost or because its original
// was itself an orq route, is stripped too, so disconnect never reports
// success over a route still in force.
func removeClaudeGateway(path string) (bool, error) {
	o, err := readClaudeGatewayOwnership(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		o = nil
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
		if o != nil {
			for k, written := range o.Written {
				if got, ok := env[k].(string); ok && got == written {
					restoreClaudeEnvKey(env, k, o.Original[k])
					changed = true
				}
			}
		}
		if stripClaudeOrqRoute(env) {
			changed = true
		}
		if o != nil && o.CreatedEnv && len(env) == 0 {
			delete(cfg, "env")
		}
		switch {
		case o != nil && o.CreatedFile && len(cfg) == 0:
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
		case changed:
			if err := writeJSONConfig(path, cfg); err != nil {
				return false, err
			}
		}
	}
	if o == nil {
		return changed, nil
	}
	if err := os.Remove(launch.ClaudeSettingsGatewayOwnershipPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return changed, err
	}
	return changed, nil
}
