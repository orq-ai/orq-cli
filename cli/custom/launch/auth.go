package launch

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	bartolocli "github.com/orq-ai/bartolo/cli"

	"orq/cli/custom/auth"
)

// CredentialKind is what ResolveCredentials decided the key is. The zero value
// is unknown on purpose: a credential nobody resolved must not claim a
// capability. This was two bools, where "real API key" was the zero value of
// FromSession, so a Credentials nobody filled in reported that it could reach
// the MCP server — which is how the pre-MCP-scopes warning stopped firing once
// the CLI began injecting its own session token into ORQ_API_KEY.
type CredentialKind int

const (
	CredentialUnknown CredentialKind = iota
	// CredentialAPIKey is a key the user exported or brought.
	CredentialAPIKey
	// CredentialSessionToken is a workspace token from the login session.
	CredentialSessionToken
)

// Credentials is the resolved auth pair every launch needs.
type Credentials struct {
	APIKey     string
	APIBaseURL string
	Kind       CredentialKind
	// Profile is the CLI profile the key came from; empty for every other source.
	Profile string
	// ShadowsSession is set when ORQ_API_KEY won over an existing login
	// session. The workspace the key belongs to is then in force instead of
	// the one picked at login — invisible unless we say so.
	ShadowsSession bool
	// Workspace is the workspace this credential belongs to, when known.
	Workspace string
	// SupersededWorkspace names the workspace an exported key was minted for, when the session's
	// workspace was used instead.
	SupersededWorkspace string
}

// isSessionWorkspaceToken reports whether ORQ_API_KEY holds one of the
// session's own tokens for its active workspace rather than a key the user
// exported. Every cache entry for that workspace is compared, not only the one
// under the bare key: auth.Client.tokenKey now files a project-scoped token
// under a composite workspace/project key, so the exact-key lookup found nothing the
// moment a project was selected and resurrected the "may not belong to the
// workspace" false positive this function exists to prevent.
func isSessionWorkspaceToken(key string, session *auth.Session) bool {
	if session == nil || session.ActiveWorkspaceKey == nil {
		return false
	}
	active := strings.TrimSpace(*session.ActiveWorkspaceKey)
	if active == "" {
		return false
	}
	for cacheKey, tok := range session.WorkspaceTokens {
		if auth.TokenCacheKeyWorkspace(cacheKey) != active {
			continue
		}
		if strings.TrimSpace(tok.Token) == key {
			return true
		}
	}
	return false
}

// shadowsSession reports whether the env key provably belongs to a different
// workspace than the session. Coexistence alone is not a conflict: setup writes
// ~/.orq/env exporting the key it minted for the workspace resolved at login,
// so the ordinary machine has both, pointing at the same place.
func shadowsSession(key string, session *auth.Session) bool {
	if session == nil || session.ActiveWorkspaceKey == nil {
		return false
	}
	active := strings.TrimSpace(*session.ActiveWorkspaceKey)
	if active == "" {
		return false
	}
	// installSessionPreRun injects the session's own workspace token into
	// ORQ_API_KEY whenever no api_key is configured, which is now the ordinary
	// state. That token is ours, not a key the user exported, so comparing it to
	// the saved key reported a mismatch on every single launch. Shared with
	// isSessionWorkspaceToken so the two cannot answer differently.
	if isSessionWorkspaceToken(key, session) {
		return false
	}
	// auth.SavedAgentKey, not a local profile read: the minted key moved to
	// gateway_key and this copy kept reading api_key, so an empty savedKey made
	// every launch report a mismatch that was not there either.
	savedKey, savedWS := auth.SavedAgentKey()
	return auth.EnvKeyShadowsWorkspace(key, savedKey, savedWS, active)
}

// supersededBySession reports the workspace an exported ORQ_API_KEY was minted
// for, when the session has since moved elsewhere. Launch configures one
// throwaway process, so the current workspace wins and nothing on disk changes.
// A key we did not mint has an unknowable workspace, so it keeps winning.
func supersededBySession(key string, session *auth.Session, savedKey, savedWS string) (mintedFor string, superseded bool) {
	if session == nil || session.ActiveWorkspaceKey == nil {
		return "", false
	}
	active := strings.TrimSpace(*session.ActiveWorkspaceKey)
	if active == "" {
		return "", false
	}
	if isSessionWorkspaceToken(key, session) {
		return "", false
	}
	if savedWS == "" || savedKey != key {
		return "", false
	}
	if savedWS == active {
		return "", false
	}
	return savedWS, true
}

// RemedyForWorkspace is the one source for the fix-it command, so the launch
// note and doctor's pinned-elsewhere row cannot drift. 'orq connect' only
// rewires against a key that already exists for the active workspace, so a
// saved key from elsewhere needs 'orq setup' first.
func RemedyForWorkspace(id, savedWS, active string) string {
	if savedWS != "" && savedWS != active {
		return fmt.Sprintf("orq setup --workspace %s", active)
	}
	return fmt.Sprintf("orq connect %s", id)
}

// APIBaseFor is the API base a persistent artifact should be written against:
// the server resolved by the root command, then the env fallback for callers
// without its PreRun, then the saved login session's own base, then the hosted
// default. This keeps `orq connect mcp` aligned with the server used by the
// command even when the user has configured it with `orq server set`.
func APIBaseFor(getenv func(string) string) string {
	if server := strings.TrimSpace(auth.Server()); server != "" {
		return server
	}
	if server, _ := auth.ServerFromEnv(getenv); server != "" {
		return server
	}
	if session, err := auth.ReadSession(); err == nil && session != nil {
		if base := strings.TrimSpace(session.APIBaseURL); base != "" {
			return base
		}
	}
	return DefaultGatewayAPIBaseURL
}

// ResolveCredentials resolves the orq API key and API base URL explicitly
// (not relying on the session PreRun env side effect): the API-key profile in
// force wins (the session is not read at all), then ORQ_API_KEY env, then the
// gateway key `orq setup` minted for the session's workspace, else the active
// workspace token from the login session. API base: the server the root PreRun resolved (--server,
// ORQ_SERVER, the deprecated ORQ_API_BASE_URL) → session APIBaseURL → default.
func ResolveCredentials(getenv func(string) string) (*Credentials, error) {
	// auth.Server() is empty when the PreRun did not run — the launch tests,
	// which drive this with an injected getenv. The env fallback goes through
	// the same ladder the PreRun uses, so the two cannot disagree.
	envServer, _ := auth.ServerFromEnv(getenv)
	resolved := firstNonEmpty(auth.Server(), envServer)
	apiBase := firstNonEmpty(resolved, DefaultGatewayAPIBaseURL)

	// A profile in force is the credential, full stop: bartolo does not fall
	// through from a selected profile to an ambient key, and neither does this.
	// The session is not read, so a profile with no login on this server still
	// launches, and errNotLoggedIn cannot send a profile user to a browser
	// login that the profile then refuses.
	if name, key, ok := profileKey(); ok {
		if key == "" {
			if _, err := auth.ProfileAPIKey(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("profile %q has no api_key; add one with 'orq auth profile add %s --api-key-file <file>' or pass --profile \"\" for this call", name, name)
		}
		return &Credentials{APIKey: key, APIBaseURL: apiBase, Kind: CredentialAPIKey, Profile: name}, nil
	}

	var supersededWorkspace string
	var injectedToken string
	var session *auth.Session
	if key := getenv("ORQ_API_KEY"); key != "" {
		// Error ignored here on purpose: an unreadable session must not block a
		// valid exported key from winning below.
		session, _ = auth.ReadSession()
		// PreRun's injected workspace token is not an explicit credential.
		// Normalize it before all saved-key candidates reach the same check.
		if session != nil && isSessionWorkspaceToken(key, session) {
			injectedToken = key
		} else {
			savedKey, savedWS := auth.SavedAgentKey()
			mintedFor, superseded := supersededBySession(key, session, savedKey, savedWS)
			if !superseded {
				creds := &Credentials{
					APIKey:         key,
					APIBaseURL:     apiBase,
					Kind:           CredentialAPIKey,
					ShadowsSession: shadowsSession(key, session),
				}
				if savedWS != "" && savedKey == key {
					creds.Workspace = savedWS
				}
				return creds, nil
			}
			// superseded implies session != nil, so the read below is skipped.
			supersededWorkspace = mintedFor
		}
	}

	if session == nil {
		var err error
		session, err = auth.ReadSession()
		if err != nil {
			// Unreadable or corrupt session ≠ not logged in — telling the user to
			// log in again would loop without surfacing the real cause.
			return nil, fmt.Errorf("cannot read login session: %w (fix the session file or export ORQ_API_KEY)", err)
		}
	}
	if session == nil {
		return nil, errNotLoggedIn
	}
	if session.APIBaseURL != "" && resolved == "" {
		apiBase = session.APIBaseURL
	}
	// The key `orq setup` minted lives for 90 days; the session token below
	// lives about an hour and is baked into the child process once, so an agent
	// running longer than that meets a 401.
	// apiBase, not session.APIBaseURL: an explicit --server diverts the token
	// fetch too, so one run cannot straddle two hosts.
	client := auth.NewClient(apiBase)
	if key, ws := savedKeyForWorkspace(session); key != "" {
		// Check revocation before launching. Only 401 is a verdict: this
		// endpoint returns 403 for valid project-scoped keys. Preserve the
		// saved key with a warning when the probe cannot establish validity.
		reuse, warn := reuseAfterCheck(validateReusableKey(client, key))
		if reuse {
			if warn != "" {
				fmt.Fprintf(os.Stderr, "orq: %s; using the saved key anyway\n", warn)
			}
			return &Credentials{
				APIKey:              key,
				APIBaseURL:          apiBase,
				Kind:                CredentialAPIKey,
				Workspace:           ws,
				SupersededWorkspace: supersededWorkspace,
			}, nil
		}
		// Rejected by the server: fall through to a fresh session token below.
	}
	if injectedToken != "" {
		return &Credentials{APIKey: injectedToken, APIBaseURL: apiBase, Kind: CredentialSessionToken}, nil
	}
	active, err := client.GetActiveWorkspaceAccessToken()
	if err != nil {
		// Only the superseded path earns the re-login advice: a working exported
		// key was set aside for the session, so its failure leaves no next step.
		// Elsewhere this call also fails for network, server and disk reasons,
		// which re-login does not fix.
		if supersededWorkspace != "" {
			return nil, fmt.Errorf("%w (run 'orq auth login' to re-authenticate)", err)
		}
		return nil, err
	}
	return &Credentials{
		APIKey:              active.AccessToken,
		APIBaseURL:          apiBase,
		Kind:                CredentialSessionToken,
		Workspace:           active.WorkspaceKey,
		SupersededWorkspace: supersededWorkspace,
	}, nil
}

// profileKey reports the API-key profile in force and its key. Same test as
// commands.profileInForce, which launch cannot import: a selected name that
// does not resolve is refused up front by rejectUnknownProfile.
func profileKey() (name, key string, ok bool) {
	name = bartolocli.ActiveProfileName()
	if name == "" || !bartolocli.ProfileExists(name) {
		return "", "", false
	}
	key, _ = auth.ProfileAPIKey()
	return name, key, true
}

// validateReusableKey verifies a saved gateway key against the server before
// launch reuses it. Swappable in tests. A nil error means the server accepts
// the key; auth.Unauthorized(err) means it was revoked or disabled.
var validateReusableKey = func(client *auth.Client, key string) error {
	_, err := client.KeyWorkspace(key)
	return err
}

// reasonNeedsReadPermission is the API's reason for refusing a route to a
// credential that lacks read access (orquesta-web message id
// authz.not_authorized_requires_read_permission). The API sends it only after
// it has authenticated the key.
const reasonNeedsReadPermission = "AUTHZ_NOT_AUTHORIZED_REQUIRES_READ_PERMISSION"

// reuseAfterCheck uses the same rejection rule as setup and doctor. Only a 401
// proves the key invalid. A 403 carrying the read-permission reason means the
// key is valid but this route is outside its scope (a project-scoped or
// invocation-only key), which is expected for a key that can still infer:
// reuse silently. Every other inconclusive check carries a warning.
func reuseAfterCheck(err error) (reuse bool, warn string) {
	if err == nil {
		return true, ""
	}
	if auth.Unauthorized(err) {
		return false, ""
	}
	if auth.Forbidden(err) && auth.Reason(err) == reasonNeedsReadPermission {
		return true, ""
	}
	return true, fmt.Sprintf("could not verify the saved key (%v)", err)
}

// savedKeyForWorkspace returns the saved agent key when it is recorded for the
// session's active workspace and has not expired. Only a key for that workspace
// qualifies: anything else would silently launch against a workspace the user
// did not pick. An unrecorded expiry is unknown, not expired.
func savedKeyForWorkspace(session *auth.Session) (key, workspace string) {
	if session == nil || session.ActiveWorkspaceKey == nil {
		return "", ""
	}
	active := strings.TrimSpace(*session.ActiveWorkspaceKey)
	key, workspace = auth.SavedAgentKey()
	if key == "" || active == "" || workspace != active {
		return "", ""
	}
	if at, ok := session.GatewayKeyExpiry(); ok && !at.After(time.Now()) {
		return "", ""
	}
	return key, workspace
}

// resolveCredentialsOrLogin is ResolveCredentials plus a recovery path: when
// the only problem is "not logged in" and a human is present, offer to run
// the device login right here instead of dead-ending on an error that tells
// them to run another command and come back.
func resolveCredentialsOrLogin(getenv func(string) string, hooks Hooks, allowPrompt bool) (*Credentials, error) {
	creds, err := ResolveCredentials(getenv)
	if err == nil || !errors.Is(err, errNotLoggedIn) || hooks.Login == nil || !allowPrompt {
		return creds, err
	}
	if !canPrompt(getenv, hooks) {
		return creds, err
	}

	fmt.Fprintln(os.Stderr, "Not logged in.")
	fmt.Fprint(os.Stderr, "Log in now via browser? [Y/n]: ")
	line, rerr := bufio.NewReader(os.Stdin).ReadString('\n')
	if rerr != nil {
		return nil, err // read failure falls back to the original error
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes", "":
	default:
		return nil, err
	}
	if lerr := hooks.Login(); lerr != nil {
		return nil, lerr
	}
	return ResolveCredentials(getenv)
}

// offerDurableKey swaps the login session's hour-long token for a durable key
// when someone is there to agree. Every other outcome keeps the session token,
// and reportCredentialNotices still explains what that costs.
func offerDurableKey(creds *Credentials, flags GatewayFlags, getenv func(string) string, hooks Hooks) *Credentials {
	// MCPEnvAuth hands the token to orq tools that the gateway key cannot use.
	if creds.Kind != CredentialSessionToken || !mayPromptLogin(flags) || hooks.DurableKey == nil || !canPrompt(getenv, hooks) {
		return creds
	}
	key, err := hooks.DurableKey()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not create an API key: %v\n", err)
	}
	if err != nil || key == "" {
		return creds
	}
	durable := *creds
	durable.APIKey, durable.Kind = key, CredentialAPIKey
	return &durable
}

// canPrompt is false under ORQ_LAUNCH_NON_INTERACTIVE=1, which scripts set
// even when they run on a terminal.
func canPrompt(getenv func(string) string, hooks Hooks) bool {
	return getenv("ORQ_LAUNCH_NON_INTERACTIVE") != "1" && hooks.Interactive != nil && hooks.Interactive()
}

var errNotLoggedIn = notLoggedInError{}

type notLoggedInError struct{}

func (notLoggedInError) Error() string {
	return "not logged in. Run 'orq auth login' or export ORQ_API_KEY"
}
