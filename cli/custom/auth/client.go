package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	bartolocli "github.com/orq-ai/bartolo/cli"
)

// ErrNotLoggedIn is returned by every command that needs a browser login and
// finds none. The text names the fix, since it is the whole error a person sees.
var ErrNotLoggedIn = errors.New("you are not logged in; run `orq auth login`")

type Client struct {
	URLs       URLs
	HTTPClient *http.Client
	// ctx cancels in-flight requests. Set via WithContext(cmd.Context()) so a
	// Ctrl+C during a slow call (device-login start, profile fetch) returns
	// immediately instead of hanging until the 30s HTTP timeout.
	ctx context.Context
	// projectID narrows every access token this client mints to one project.
	// Empty means all projects the user can see.
	projectID string
	// profileTransport is the profile endpoint this host is known to serve,
	// carried across invocations on the session so a host without the identity
	// RPC does not pay a failing request before every profile fetch.
	profileTransport string
}

func NewClient(apiBase string) *Client {
	return &Client{
		URLs:       ResolveURLs(apiBase),
		HTTPClient: NewHTTPClient(30 * time.Second),
	}
}

// WithContext binds a cancellation context to every request this client makes.
// Returns the client for chaining.
func (c *Client) WithContext(ctx context.Context) *Client {
	c.ctx = ctx
	return c
}

// WithProfileTransport tells the client which profile endpoint this host was
// last seen to serve, so it starts with that one. Returns the client for
// chaining.
func (c *Client) WithProfileTransport(transport string) *Client {
	if transport == ProfileTransportRPC || transport == ProfileTransportREST {
		c.profileTransport = transport
	}
	return c
}

// ProfileTransport names the profile endpoint that last answered, "" until one
// has. Callers holding a session persist it so the next invocation skips the
// endpoint this host does not route.
func (c *Client) ProfileTransport() string { return c.profileTransport }

// WithProject narrows the access tokens this client mints to one project, so
// the server scopes both reads and creates to it. Returns the client for
// chaining.
func (c *Client) WithProject(projectID string) *Client {
	c.projectID = strings.TrimSpace(projectID)
	return c
}

// TokenCacheKey is the WorkspaceTokens cache key for a workspace/project pair.
// An unscoped token keeps the bare workspace key, so sessions written before
// project scoping stay valid.
//
// Exported because three packages read this map and each one spelled the
// separator itself. When project scoping landed, the two that were not updated
// stopped finding the active token and resurrected a credential warning that
// had already been fixed once.
func TokenCacheKey(workspaceKey, projectID string) string {
	if strings.TrimSpace(projectID) == "" {
		return workspaceKey
	}
	return workspaceKey + "#" + strings.TrimSpace(projectID)
}

// TokenCacheKeyWorkspace returns the workspace a cache key belongs to,
// whichever project it is scoped to.
func TokenCacheKeyWorkspace(cacheKey string) string {
	key, _ := ParseTokenCacheKey(cacheKey)
	return key
}

// ParseTokenCacheKey splits a WorkspaceTokens cache key back into the
// workspace/project pair TokenCacheKey built it from.
func ParseTokenCacheKey(cacheKey string) (workspaceKey, projectID string) {
	workspaceKey, projectID, _ = strings.Cut(cacheKey, "#")
	return workspaceKey, projectID
}

func (c *Client) tokenKey(workspaceKey string) string {
	return TokenCacheKey(workspaceKey, c.projectID)
}

func (c *Client) reqContext() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

// ============================================================================
// Device login
// ============================================================================

type DeviceLoginStart struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

const defaultDevicePollInterval = 5

type ApprovedDeviceLogin struct {
	RefreshToken string
	AccessToken  string
	ExpiresIn    int
}

func (c *Client) StartDeviceLogin(clientName string) (*DeviceLoginStart, error) {
	if clientName == "" {
		clientName = "orq-cli"
	}
	// RFC 8628 makes interval optional and requires clients to use five seconds
	// when it is absent. Initializing before unmarshal preserves that distinction:
	// an explicit zero still reaches pollInterval's defensive one-second floor.
	resp := DeviceLoginStart{Interval: defaultDevicePollInterval}
	err := c.jsonRequest(
		http.MethodPost,
		c.URLs.AuthBaseURL+"/cli/device/start",
		"",
		map[string]any{
			"client_name": clientName,
			// Request MCP scopes and audience up front so the session's access
			// tokens can authenticate against the orq MCP server; without them
			// every MCP call fails with insufficient_scope / invalid_token.
			// Platform and gateway auth ignore both claims.
			"scope":    []string{"mcp:tools", "mcp:resources"},
			"audience": strings.TrimRight(c.URLs.APIBaseURL, "/") + "/v2/mcp",
		},
		&resp,
	)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

type devicePollResult struct {
	Status   string // "approved", "pending", "slow_down"
	Approved *ApprovedDeviceLogin
	Interval int
}

func (c *Client) PollDeviceLogin(ctx context.Context, deviceCode string, interval int) (*devicePollResult, error) {
	body, _ := json.Marshal(map[string]string{"device_code": deviceCode})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URLs.AuthBaseURL+"/cli/device/token", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var data struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error,omitempty"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("invalid device token response: %w", err)
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 && data.Error == "" {
		return &devicePollResult{
			Status: "approved",
			Approved: &ApprovedDeviceLogin{
				RefreshToken: data.RefreshToken,
				AccessToken:  data.AccessToken,
				ExpiresIn:    data.ExpiresIn,
			},
		}, nil
	}
	switch data.Error {
	case "authorization_pending":
		return &devicePollResult{Status: "pending", Interval: interval}, nil
	case "slow_down":
		return &devicePollResult{Status: "slow_down", Interval: interval + 5}, nil
	case "expired_token":
		return nil, errors.New("device login expired")
	case "":
		return nil, errors.New("device login returned an invalid response")
	default:
		return nil, errors.New("device login was denied")
	}
}

// pollInterval floors the server's cadence at a second. The value is taken from
// the device-login response, and a zero there made time.After fire at once — one
// login then meant thousands of requests over the device code's lifetime.
func pollInterval(seconds int) int {
	if seconds < 1 {
		return 1
	}
	return seconds
}

// AwaitDeviceApproval polls until the browser approves the device login. It
// honors ctx between polls and inside the HTTP request, so Ctrl+C interrupts
// the wait immediately instead of only once the device code expires.
func (c *Client) AwaitDeviceApproval(ctx context.Context, deviceCode string, expiresIn, initialInterval int) (*ApprovedDeviceLogin, error) {
	deadline := time.Now().Add(time.Duration(expiresIn) * time.Second)
	interval := pollInterval(initialInterval)
	for time.Now().Before(deadline) {
		result, err := c.PollDeviceLogin(ctx, deviceCode, interval)
		if err != nil {
			return nil, err
		}
		if result.Status == "approved" {
			return result.Approved, nil
		}
		// PollDeviceLogin returns either the already-normalized cadence or that
		// cadence plus five seconds for slow_down, so it cannot fall below one.
		interval = result.Interval
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(interval) * time.Second):
		}
	}
	return nil, errors.New("timed out waiting for browser approval")
}

// ============================================================================
// Profile
// ============================================================================

type Profile struct {
	ID          string           `json:"id"`
	Email       string           `json:"email"`
	DisplayName string           `json:"display_name"`
	Workspaces  []map[string]any `json:"workspaces"`
	Preferences struct {
		ActiveWorkspace string `json:"active_workspace"`
	} `json:"preferences"`
}

// Which profile endpoint a host serves. `orq doctor` reports it and the
// session stores it, so both spell it the same way.
const (
	ProfileTransportRPC  = "rpc"
	ProfileTransportREST = "rest"
)

// FetchProfile reads the profile from whichever endpoint this host serves: the
// identity-api ProfileService.GetProfile Connect RPC, or the REST endpoint it
// replaced (GET <v1>/me). Both are live — api/my.orq.ai route the RPC, while a
// deployment whose ingress has no /v3/rpc route answers the POST with a 404/405
// from the proxy, which used to end setup right after the browser approval.
//
// The endpoint that answered is recorded on the client and persisted by the
// session, so the wrong one is attempted at most once per host rather than
// before every profile fetch — this runs on `whoami`, `workspace use` and every
// command that resolves a workspace token, not only on setup.
func (c *Client) FetchProfile(accessToken string) (*Profile, error) {
	first, second := ProfileTransportRPC, ProfileTransportREST
	if c.profileTransport == ProfileTransportREST {
		first, second = second, first
	}
	profile, firstErr := c.fetchProfileVia(first, accessToken)
	if firstErr == nil {
		c.profileTransport = first
		return profile, nil
	}
	// Only a routing answer means "this host does not serve that endpoint". A
	// 401 or a 5xx is the service itself talking, and retrying the other
	// endpoint would trade a precise error for a confusing one.
	if !isRoutingError(firstErr) {
		return nil, firstErr
	}
	profile, secondErr := c.fetchProfileVia(second, accessToken)
	if secondErr == nil {
		c.profileTransport = second
		return profile, nil
	}
	// Statuses and URLs only. Both errors carry whatever body the proxy sent,
	// and folding two of those into one message is how this bug looked to the
	// user in the first place: a page of nginx markup where an error belongs.
	return nil, fmt.Errorf("could not read your profile from %s: neither endpoint answered (%s; %s)",
		c.URLs.APIBaseURL,
		describeProfileAttempt(c.ProfileURL(first), firstErr),
		describeProfileAttempt(c.ProfileURL(second), secondErr))
}

// isRoutingError reports whether err is the host saying it has no such route,
// rather than the service behind it answering.
func isRoutingError(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) &&
		(apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusMethodNotAllowed)
}

// describeProfileAttempt renders one failed attempt without its response body,
// which on a misrouted host is a proxy's HTML error page.
func describeProfileAttempt(url string, err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return fmt.Sprintf("%s: HTTP %d", url, apiErr.Status)
	}
	return fmt.Sprintf("%s: %v", url, err)
}

// ProfileURL is the endpoint a transport reads the profile from. Exported so
// `orq doctor` probes the same URLs this client calls rather than rebuilding
// them.
func (c *Client) ProfileURL(transport string) string {
	if transport == ProfileTransportREST {
		return c.URLs.V1BaseURL + "/me"
	}
	return c.URLs.ProfileBaseURL
}

func (c *Client) fetchProfileVia(transport, accessToken string) (*Profile, error) {
	if transport == ProfileTransportREST {
		return c.fetchProfileREST(accessToken)
	}
	return c.fetchProfileRPC(accessToken)
}

// fetchProfileRPC is the Connect unary call: a POST with a JSON request
// message, answering with the profile wrapped in a GetProfileResponse envelope.
func (c *Client) fetchProfileRPC(accessToken string) (*Profile, error) {
	var resp struct {
		Profile Profile `json:"profile"`
	}
	err := c.jsonRequest(http.MethodPost, c.URLs.ProfileBaseURL, accessToken, map[string]any{}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Profile.Workspaces == nil {
		return nil, fmt.Errorf("invalid profile response from %s", c.URLs.ProfileBaseURL)
	}
	return &resp.Profile, nil
}

// fetchProfileREST is the pre-identity-api endpoint: a GET answering with the
// profile unwrapped.
func (c *Client) fetchProfileREST(accessToken string) (*Profile, error) {
	url := c.ProfileURL(ProfileTransportREST)
	var profile Profile
	if err := c.jsonRequest(http.MethodGet, url, accessToken, nil, &profile); err != nil {
		return nil, err
	}
	if profile.Workspaces == nil {
		return nil, fmt.Errorf("invalid profile response from %s", url)
	}
	return &profile, nil
}

// ============================================================================
// Token exchange
// ============================================================================

func (c *Client) ExchangeAccessToken(refreshToken, workspaceKey string) (StoredAccessToken, error) {
	body := map[string]string{"refresh_token": refreshToken}
	if workspaceKey != "" {
		body["workspace_key"] = workspaceKey
	}
	if c.projectID != "" {
		body["project_id"] = c.projectID
	}
	var resp struct {
		AccessToken string `json:"access_token"`
	}
	if err := c.jsonRequest(http.MethodPost, c.URLs.AuthBaseURL+"/access-token", "", body, &resp); err != nil {
		return StoredAccessToken{}, withRefreshTokenRemedy(err, c.URLs.APIBaseURL)
	}
	exp, err := decodeJWTExpiry(resp.AccessToken)
	if err != nil {
		return StoredAccessToken{}, err
	}
	return StoredAccessToken{
		Token:     resp.AccessToken,
		ExpiresAt: formatISO(exp),
	}, nil
}

// withRefreshTokenRemedy appends the one fix for a refresh token the server
// refuses. The API answers a session that expired, was revoked by a logout
// elsewhere, or belongs to another host with a bare "Invalid refresh token!",
// which names no next step — and every command that resolves a workspace token
// hits it, so the remedy belongs here rather than at each call site. The
// server is named because "belongs to another host" is the case the user
// cannot otherwise see: --server, ORQ_SERVER and `orq server use` all move the
// call away from the host the session was minted on. The APIError is preserved
// so RefreshRejected still reads the status and message.
func withRefreshTokenRemedy(err error, server string) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	if !RefreshRejected(err) || apiErr.Status == http.StatusForbidden {
		return err
	}
	where := strings.TrimSpace(server)
	if where == "" {
		where = "this server"
	}
	out := *apiErr
	out.Remedy = fmt.Sprintf("Your login for %s has expired or was revoked — run 'orq auth login'.", where)
	return &out
}

func (c *Client) Logout(refreshToken string) error {
	body, _ := json.Marshal(map[string]string{"refresh_token": refreshToken})
	req, err := http.NewRequestWithContext(c.reqContext(), http.MethodDelete, c.URLs.AuthBaseURL+"/refresh-token", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("logout failed with status %d", res.StatusCode)
	}
	return nil
}

// ============================================================================
// Session lifecycle
// ============================================================================

func resolveDisplayName(p *Profile) string {
	if name := strings.TrimSpace(p.DisplayName); name != "" {
		return name
	}
	return p.Email
}

func resolveWorkspaceKey(p *Profile, preferred string) string {
	if preferred != "" {
		return preferred
	}
	if p.Preferences.ActiveWorkspace != "" {
		return p.Preferences.ActiveWorkspace
	}
	if len(p.Workspaces) > 0 {
		if k, ok := p.Workspaces[0]["key"].(string); ok {
			return k
		}
	}
	return ""
}

func stringPtr(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

func (c *Client) CreateSessionFromDeviceApproval(approved *ApprovedDeviceLogin, profile *Profile, workspaceKey string) (*Session, error) {
	if profile == nil {
		var err error
		profile, err = c.FetchProfile(approved.AccessToken)
		if err != nil {
			return nil, err
		}
	}
	// Read before resolving the workspace: when the user chose none, the
	// previous session's active workspace is a better answer than the server
	// preference, which `orq workspace use` never PATCHes and which therefore
	// drifts. resolveWorkspace (setup.go) already prefers it this way.
	previous := c.previousSession(profile.ID, true)
	chosen := strings.TrimSpace(workspaceKey) != ""
	resolvedKey := resolveWorkspaceKey(profile, workspaceKey)
	if !chosen {
		if k := workspaceKeyOf(previous); k != "" {
			resolvedKey = k
		}
	}
	workspaceTokens := map[string]StoredAccessToken{}
	if resolvedKey != "" {
		tok, err := c.ExchangeAccessToken(approved.RefreshToken, resolvedKey)
		if err != nil {
			return nil, err
		}
		workspaceTokens[resolvedKey] = tok
	}
	bootstrapExp, err := decodeJWTExpiry(approved.AccessToken)
	if err != nil {
		return nil, err
	}
	// Re-read under the lock. The login blocks on browser approval, and an
	// `orq setup` landing in that window writes a gateway key this session was
	// built before; saving the older copy would lose it, which is the class of
	// loss this whole function exists to prevent. This is not UpdateSession
	// because a login may have no session to update, and it replaces the
	// refresh token that UpdateSession matches on.
	unlock, err := lockSessionUpdates()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if latest := c.previousSession(profile.ID, false); latest != nil {
		previous = latest
	}
	session := sessionForLogin(previous)
	session.Version = 1
	session.APIBaseURL = c.URLs.APIBaseURL
	session.V1BaseURL = c.URLs.V1BaseURL
	session.AuthBaseURL = c.URLs.AuthBaseURL
	session.ProfileBaseURL = c.URLs.ProfileBaseURL
	session.User = &SessionUser{
		ID:          profile.ID,
		Email:       profile.Email,
		DisplayName: resolveDisplayName(profile),
	}
	session.Workspaces = profile.Workspaces
	session.RefreshToken = approved.RefreshToken
	session.BootstrapToken = StoredAccessToken{
		Token:     approved.AccessToken,
		ExpiresAt: formatISO(bootstrapExp),
	}
	// Deliberately only the token this login just issued. The cached entries
	// were exchanged from the refresh token this login replaces, and carrying
	// them would leave later commands authenticating with a credential from
	// before the login the user just performed.
	session.WorkspaceTokens = workspaceTokens
	// The active project belongs to the workspace it was chosen in: UseWorkspace
	// clears the pair on a change and switch.go repeats the rule. Only a chosen
	// workspace can be a change — an unchosen one resolved to the previous
	// session's own key above, so there is nothing to move away from.
	if chosen && workspaceKeyOf(previous) != strings.TrimSpace(resolvedKey) {
		session.ActiveProjectID, session.ActiveProjectName = "", ""
	}
	session.ActiveWorkspaceKey = stringPtr(resolvedKey)
	session.ProfileTransport = c.profileTransport
	if err := writeSessionTo(SessionFilePath(), session); err != nil {
		return nil, err
	}
	return session, nil
}

// sessionForLogin is the session the login builds on. Starting from the
// previous one and overwriting what the login issues makes "kept" the default:
// the alternative, building from zero and copying seven fields back, regresses
// silently the next time anyone adds a durable field to Session.
func sessionForLogin(previous *Session) *Session {
	if previous == nil {
		return &Session{}
	}
	kept := *previous
	// A fresh login is a new credential, so it is not signed out — clear any mark a
	// prior rejected refresh left, otherwise the new working login still reads dead
	// (usableSessionStatus drops it, and CheckSession returns signed-out before it probes).
	kept.SignedOut = false
	return &kept
}

// previousSession is the session on disk this login may build on: the same
// user's, whatever state the file is in. Everything else returns nil, and the
// paths that discard a live gateway key say so — the key stays valid for 90
// days, and after the save there is nothing left on disk naming it.
//
// warn is false for the re-read immediately before the write, which must not
// repeat a message the first read already printed.
func (c *Client) previousSession(userID string, warn bool) *Session {
	host := SessionHost(c.URLs.APIBaseURL)
	r := InspectSession()
	var previous *Session
	switch r.Status {
	case StatusMissing:
		// A first login on this machine. Nothing to keep, nothing to lose.
		return nil
	case StatusOK:
		previous = r.Session
	case StatusInvalid:
		// Invalid for *use* is not invalid as a source: validateSession rejects
		// a session missing a URL, a refresh token or a bootstrap token, and
		// those are the fields this login supplies. Only bytes that do not
		// parse leave nothing to carry.
		var err error
		previous, err = readSessionFile(r.Path)
		if err != nil || previous == nil {
			if warn {
				reportUnreadableGatewayKey(host, r.Path)
			}
			return nil
		}
		// InspectSession hydrated before it judged the file invalid, so the
		// store answered; load the gateway key from it again for this copy.
		_ = hydrateSecrets(previous, r.Path)
	default: // StatusUnreadable
		if warn {
			reportUnreadableGatewayKey(host, r.Path)
		}
		return nil
	}
	if sameSessionUser(previous, userID) {
		return previous
	}
	if warn {
		// A different account. Inheriting the key would bill and scope its
		// calls to the previous user and make `logout` name a key id that is
		// not theirs, so it is dropped — out loud, because the save below is
		// what removes the last record of it.
		reportDroppedGatewayKey(host, previous.GatewayKey, previous.GatewayKeyID,
			"a different user signed in on this machine")
		reportSupersededExportedKey(previous)
	}
	return nil
}

// sameSessionUser requires both ids to be present. Two unknown users are not
// the same user, and treating them as one hands a minted key to whoever logs
// in next.
func sameSessionUser(previous *Session, userID string) bool {
	if previous == nil || previous.User == nil {
		return false
	}
	return previous.User.ID != "" && userID != "" && previous.User.ID == userID
}

func workspaceKeyOf(s *Session) string {
	if s == nil || s.ActiveWorkspaceKey == nil {
		return ""
	}
	return strings.TrimSpace(*s.ActiveWorkspaceKey)
}

func (c *Client) EnsureBootstrapToken(session *Session) (*Session, error) {
	if !isExpired(session.BootstrapToken.ExpiresAt, 60) {
		return session, nil
	}
	tok, err := c.ExchangeAccessToken(session.RefreshToken, "")
	if err != nil {
		// The server ending the login (refresh token rejected, account gone or
		// deactivated) is recorded so the login reads as dead without another
		// call. That answer is a 400/403, not a 401 (see RefreshRejected). A
		// transient failure leaves the status untouched.
		if RefreshRejected(err) {
			markSessionSignedOut(session)
		}
		return nil, err
	}
	session.BootstrapToken = tok
	session.SignedOut = false // a successful refresh clears any prior signed-out mark
	if err := mergeBootstrapToken(sessionPathFor(SessionHost(session.APIBaseURL)), session, tok); err != nil {
		return nil, err
	}
	return session, nil
}

func (c *Client) RefreshProfile(session *Session) (*Session, error) {
	session, err := c.EnsureBootstrapToken(session)
	if err != nil {
		return nil, err
	}
	c.WithProfileTransport(session.ProfileTransport)
	profile, err := c.FetchProfile(session.BootstrapToken.Token)
	if err != nil {
		return nil, err
	}
	applyProfile := func(target *Session) {
		target.ProfileTransport = c.profileTransport
		var activeKey *string
		if target.ActiveWorkspaceKey != nil {
			for _, w := range profile.Workspaces {
				if k, ok := w["key"].(string); ok && k == *target.ActiveWorkspaceKey {
					activeKey = target.ActiveWorkspaceKey
					break
				}
			}
		}
		if activeKey == nil {
			activeKey = stringPtr(resolveWorkspaceKey(profile, ""))
		}
		target.User = &SessionUser{
			ID:          profile.ID,
			Email:       profile.Email,
			DisplayName: resolveDisplayName(profile),
		}
		target.Workspaces = profile.Workspaces
		target.ActiveWorkspaceKey = activeKey
	}
	applyProfile(session)
	if err := updateSessionForLogin(sessionPathFor(SessionHost(session.APIBaseURL)), session.RefreshToken, func(current *Session) {
		applyProfile(current)
		*session = *current
	}); err != nil {
		return nil, err
	}
	return session, nil
}

func (c *Client) EnsureWorkspaceToken(session *Session, workspaceKey string) (*Session, error) {
	cacheKey := c.tokenKey(workspaceKey)
	current, cached := session.WorkspaceTokens[cacheKey]
	refreshed := !cached || current.Token == "" || isExpired(current.ExpiresAt, 60)
	if refreshed {
		tok, err := c.ExchangeAccessToken(session.RefreshToken, workspaceKey)
		if err != nil {
			if RefreshRejected(err) {
				markSessionSignedOut(session)
			}
			return nil, err
		}
		if session.WorkspaceTokens == nil {
			session.WorkspaceTokens = map[string]StoredAccessToken{}
		}
		session.WorkspaceTokens[cacheKey] = tok
		session.SignedOut = false // a successful refresh clears any prior signed-out mark
	}
	if workspaceKeyOf(session) != workspaceKey {
		session.ActiveProjectID, session.ActiveProjectName = "", ""
	}
	session.ActiveWorkspaceKey = stringPtr(workspaceKey)
	if err := updateSessionForLogin(sessionPathFor(SessionHost(session.APIBaseURL)), session.RefreshToken, func(current *Session) {
		if workspaceKeyOf(current) != workspaceKey {
			current.ActiveProjectID, current.ActiveProjectName = "", ""
		}
		current.ActiveWorkspaceKey = stringPtr(workspaceKey)
		if refreshed {
			current.WorkspaceTokens[cacheKey] = session.WorkspaceTokens[cacheKey]
			current.SignedOut = false
		}
	}); err != nil {
		return nil, err
	}
	return session, nil
}

// WorkspaceToken returns an access token for the given workspace WITHOUT
// changing the stored session's active workspace, so a per-invocation
// `--workspace`/`ORQ_WORKSPACE` override cannot flip another invocation's
// active-workspace state. The fetched token is cached by merging ONLY the new
// WorkspaceTokens entry onto the current on-disk session (re-read immediately
// before the write), never by saving the caller's start-of-process snapshot —
// so a concurrent `workspace use` that changed the active workspace between the
// caller's read and this cache write is not silently reverted. The write itself
// is atomic (temp file + rename), so no reader ever sees a torn file. Two
// concurrent token exchanges for different workspaces both survive; two for the
// SAME workspace last-writer-wins on that one entry, costing at most one extra
// exchange.
func (c *Client) WorkspaceToken(session *Session, workspaceKey string) (string, error) {
	cacheKey := c.tokenKey(workspaceKey)
	if tok, ok := session.WorkspaceTokens[cacheKey]; ok && tok.Token != "" && !isExpired(tok.ExpiresAt, 60) {
		return tok.Token, nil
	}
	tok, err := c.ExchangeAccessToken(session.RefreshToken, workspaceKey)
	if err != nil {
		if RefreshRejected(err) {
			markSessionSignedOut(session)
		}
		return "", err
	}
	// Keep the in-memory session usable for this invocation regardless of the
	// cache outcome.
	if session.WorkspaceTokens == nil {
		session.WorkspaceTokens = map[string]StoredAccessToken{}
	}
	session.WorkspaceTokens[cacheKey] = tok
	session.SignedOut = false
	if err := mergeWorkspaceToken(session, cacheKey, tok); err != nil {
		// Not fatal - the token works for this invocation - but a silent drop
		// (e.g. a read-only session dir) would re-exchange on every single call
		// with no explanation. Route through bartolo's writer so --no-color and
		// the ANSI-stripping swap still apply.
		fmt.Fprintf(bartolocli.Stderr, "warning: could not cache the workspace token (%v); it will be re-exchanged next invocation\n", err)
	}
	return tok.Token, nil
}

// RefreshWorkspaceToken exchanges a new token for the workspace even when the
// cached one has not expired, for a caller the server told its token is stale
// (authz_stale). The replaced token is recorded as stale, as the retry
// transport's own refresh does, so a process still sending it gets the new one.
func (c *Client) RefreshWorkspaceToken(session *Session, workspaceKey string) (StoredAccessToken, error) {
	cacheKey := c.tokenKey(workspaceKey)
	tok, err := c.ExchangeAccessToken(session.RefreshToken, workspaceKey)
	if err != nil {
		return StoredAccessToken{}, err
	}
	old := session.WorkspaceTokens[cacheKey].Token
	if session.WorkspaceTokens == nil {
		session.WorkspaceTokens = map[string]StoredAccessToken{}
	}
	session.WorkspaceTokens[cacheKey] = tok
	if old == "" {
		err = mergeWorkspaceToken(session, cacheKey, tok)
	} else {
		err = recordRefresh(cacheKey, old, tok)
	}
	if err != nil {
		fmt.Fprintf(bartolocli.Stderr, "warning: could not cache the refreshed workspace token (%v); it will be re-exchanged next invocation\n", err)
	}
	return tok, nil
}

// mergeWorkspaceToken persists a single workspace token by re-reading the
// on-disk session and writing back only the added entry, so a concurrent writer
// that changed the active workspace (or another token) is not clobbered. A
// session that vanished between read and now (e.g. a concurrent logout) is left
// alone rather than recreated.
func mergeWorkspaceToken(session *Session, workspaceKey string, tok StoredAccessToken) error {
	return updateSessionForLogin(sessionPathFor(SessionHost(session.APIBaseURL)), session.RefreshToken, func(current *Session) {
		current.WorkspaceTokens[workspaceKey] = tok
		current.SignedOut = false
	})
}

func (c *Client) UseWorkspace(workspaceKey string) (*Session, error) {
	session, err := ReadSession()
	if err != nil {
		return nil, err
	}
	if session == nil {
		return nil, ErrNotLoggedIn
	}
	session, err = c.RefreshProfile(session)
	if err != nil {
		return nil, err
	}
	found := false
	for _, w := range session.Workspaces {
		if k, ok := w["key"].(string); ok && k == workspaceKey {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("workspace %q is not available to this user", workspaceKey)
	}
	// The active project belongs to the workspace it was chosen in. Carrying it
	// across a move leaves every later command asking for a token narrowed to a
	// project the new workspace does not contain. Cleared here rather than in
	// each caller so `workspace use`, `switch` and `setup` cannot disagree.
	//
	// Only on an actual change: re-asserting the workspace already active is
	// not a reason to discard a project the user deliberately chose.
	if session.ActiveWorkspaceKey == nil || *session.ActiveWorkspaceKey != workspaceKey {
		session.ActiveProjectID, session.ActiveProjectName = "", ""
	}
	return c.EnsureWorkspaceToken(session, workspaceKey)
}

func (c *Client) WhoAmI() (*Session, error) {
	session, err := ReadSession()
	if err != nil {
		return nil, err
	}
	if session == nil {
		return nil, ErrNotLoggedIn
	}
	return c.RefreshProfile(session)
}

type ActiveAccessToken struct {
	AccessToken  string
	Session      *Session
	WorkspaceKey string
}

func (c *Client) GetActiveWorkspaceAccessToken() (*ActiveAccessToken, error) {
	session, err := ReadSession()
	if err != nil {
		return nil, err
	}
	if session == nil {
		return nil, ErrNotLoggedIn
	}
	session, err = c.RefreshProfile(session)
	if err != nil {
		return nil, err
	}
	if session.ActiveWorkspaceKey == nil || *session.ActiveWorkspaceKey == "" {
		return nil, errors.New("no active workspace selected. Run `orq workspace use <key>` first")
	}
	key := *session.ActiveWorkspaceKey
	token, err := c.WorkspaceToken(session, key)
	if err != nil {
		return nil, err
	}
	return &ActiveAccessToken{
		AccessToken:  token,
		Session:      session,
		WorkspaceKey: key,
	}, nil
}

func (c *Client) ClearLocalSession() error {
	return ClearSession()
}

func (c *Client) Login(ctx context.Context, workspaceKey, clientName string) (*Session, error) {
	start, err := c.StartDeviceLogin(clientName)
	if err != nil {
		return nil, err
	}
	approved, err := c.AwaitDeviceApproval(ctx, start.DeviceCode, start.ExpiresIn, start.Interval)
	if err != nil {
		return nil, err
	}
	return c.CreateSessionFromDeviceApproval(approved, nil, workspaceKey)
}

// ============================================================================
// Helpers
// ============================================================================

// APIError is a response the API rejected, carrying the status so callers can
// tell "your credential is refused" from "the host did not answer" — the two
// read identically once the body is flattened into a string.
type APIError struct {
	Status int
	Msg    string
	// Reason is the API's machine-readable reason, such as
	// AUTHZ_NOT_AUTHORIZED_REQUIRES_READ_PERMISSION. Empty when the body carried
	// none, which is how a proxy's or firewall's answer looks.
	Reason string
	// Body is the response read into its parts; Msg is rendered from it.
	Body APIErrorBody
	// Remedy is the next step, printed on its own line after Msg.
	Remedy string
}

func (e *APIError) Error() string {
	if e.Remedy == "" {
		return e.Msg
	}
	return e.Msg + "\n" + e.Remedy
}

// ErrNoWorkspaceKey is a 200 from /v2/workspace-settings that carried no
// workspace key. The key authenticated but maps to no workspace, so the launch
// reuse guard treats it as a verdict (do not reuse) rather than a transient blip.
var ErrNoWorkspaceKey = errors.New("workspace-settings returned no workspace key")

// Unauthorized reports whether err is the API refusing the credential itself.
//
// 401 only, and deliberately: measured against the live API, a revoked gateway
// key gets 401 from /v2/workspace-settings while a live one belonging to a
// different workspace gets 200 naming that workspace. So a 401 here means the
// key is gone, never that it belongs elsewhere — despite the message the server
// sends with it ("API key is not valid for this workspace").
//
// 403 is a different answer, see Forbidden.
func Unauthorized(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized
}

// RefreshRejected reports whether err is the auth server ending the login: the
// refresh token itself was invalid/revoked, or the account was deactivated.
//
// The /access-token endpoint can use 401. The hosted auth API also returns
// 400 "Invalid refresh token!" and a deactivated account 403 "Account has been
// deactivated". Match these responses too, so a rejected login does not
// silently read as merely needs-refresh.
//
// Deliberately NOT matched: the 400 "Account not found!" that the same endpoint
// returns when a valid, active login requests a workspace or project it cannot
// access (returned only after the refresh token has verified and the account is
// confirmed active). That is an authorization miss
// on the requested scope, not a dead login; signing the whole session out on it
// would wrongly kill a working login (e.g. a stale ActiveProjectID). The match
// is on the specific dead-login messages, not a bare "account" substring, and
// transient failures (5xx, timeouts, transport errors) are not APIErrors of
// this shape, so none of them sign the user out.
func RefreshRejected(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Status == http.StatusUnauthorized {
		return true
	}
	msg := strings.ToLower(apiErr.Msg)
	if apiErr.Status == http.StatusBadRequest {
		return strings.Contains(msg, "refresh token")
	}
	if apiErr.Status == http.StatusForbidden {
		return strings.Contains(msg, "deactivat")
	}
	return false
}

// Forbidden reports whether err is the API accepting the credential but
// refusing it for this route — "This API key type cannot access this endpoint",
// which is what a gateway key gets from /v2/api-keys/{id}. Folding it into
// Unauthorized would read a route the key may not use as a dead key, and every
// run would mint a replacement for a credential that works.
func Forbidden(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden
}

// Reason returns the API's machine-readable reason for err, or "" when err is
// not an API error or its body named none. A status alone cannot tell the API
// refusing a credential from a proxy in front of it answering with the same code.
func Reason(err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Reason
	}
	return ""
}

// apiErrorReason reads details.reason from an error body. The API sends details
// as a list of entries (the gRPC error shape) or as one object.
func apiErrorReason(raw []byte) string {
	var body struct {
		Details json.RawMessage `json:"details"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.Details) == 0 {
		return ""
	}
	type entry struct {
		Reason string `json:"reason"`
	}
	var list []entry
	if json.Unmarshal(body.Details, &list) == nil {
		for _, e := range list {
			if e.Reason != "" {
				return e.Reason
			}
		}
		return ""
	}
	var one entry
	if json.Unmarshal(body.Details, &one) == nil {
		return one.Reason
	}
	return ""
}

// NotFound reports whether err is the API saying the resource is not in this workspace.
func NotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

func (c *Client) jsonRequest(method, url, bearer string, body any, out any) error {
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(c.reqContext(), method, url, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 400 {
		body := ParseAPIErrorBody(res.StatusCode, raw)
		return &APIError{Status: res.StatusCode, Msg: body.String(), Reason: body.Reason, Body: body}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return err
		}
	}
	return nil
}

// UnreadableCredentialSummary replaces the API's 401 for a credential it cannot
// parse: "Authorization token format is invalid. Expected a valid JWT token."
// Not every orq key is a JWT (see the shapes in projects.go), so the JWT
// wording sends someone with a mistyped key looking for a token-format bug.
// Matching the server's prose is a stopgap until it returns a distinct code.
const UnreadableCredentialSummary = "the credential is not valid"

var unreadableCredentialPattern = regexp.MustCompile(`(?i)token format is invalid|expected a valid jwt`)

func unreadableCredential(status int, message string) bool {
	return status == http.StatusUnauthorized && unreadableCredentialPattern.MatchString(message)
}

// IsUnreadableCredential reports whether an error response is the API's
// cannot-parse-the-credential 401.
func IsUnreadableCredential(status int, raw []byte) bool {
	var body struct {
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
		Detail  string          `json:"detail"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	return unreadableCredential(status, firstNonEmpty(body.Message, errorFieldMessage(body.Error), body.Detail))
}

// DescribeAPIError turns an error response into something actionable. A bare
// "Request body failed validation." tells the user nothing, so any per-field
// detail the API returned is appended, then the doc link and the request id
// support needs to find the failure. commands.ExplainAPIError uses it for
// bartolo's generated commands, so both clients read the body the same way.
func DescribeAPIError(status int, raw []byte) string {
	return ParseAPIErrorBody(status, raw).String()
}

// APIErrorBody is an error response read into the parts a person or a program
// needs: what failed, the per-field detail, where it is documented, the id
// support traces it by, and the API's own machine-readable code.
type APIErrorBody struct {
	Summary   string
	Details   []string
	DocURL    string
	RequestID string
	// Code is the API's error code: the body's string `code`, else the one in
	// its `error` object, else the slug of a docs.orq.ai/errors/<code> link.
	// Empty when the response named none.
	Code string
	// Reason is the machine-readable details reason, such as
	// AUTHZ_NOT_AUTHORIZED_REQUIRES_READ_PERMISSION. Empty when none was sent.
	Reason string
	// Required is details.required of an insufficient_scope error: the
	// permission the credential lacks.
	Required string
}

// errorFieldMessage reads `error` as a string, or as the OpenAI-compatible
// routes' {"error": {"message": ...}} object.
func errorFieldMessage(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var nested struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &nested)
	return nested.Message
}

// errorFieldExtras reads an `error` object: its string code, and every non-empty
// field (code, param, type, the router's failures) as a "name: value" line. The
// message is left out only when it is already the summary.
func errorFieldExtras(raw json.RawMessage, summary string) (code string, lines []string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return "", nil
	}
	_ = json.Unmarshal(fields["code"], &code)
	for name, value := range fields {
		text := string(value)
		var s string
		if json.Unmarshal(value, &s) == nil {
			text = s // also turns null into ""
		}
		if strings.TrimSpace(text) != "" && !(name == "message" && text == summary) {
			lines = append(lines, name+": "+boundedText(text))
		}
	}
	sort.Strings(lines)
	return strings.TrimSpace(code), lines
}

// boundedText caps response text so it cannot flood the terminal.
func boundedText(text string) string {
	if len(text) > 400 {
		return text[:400] + "…"
	}
	return text
}

// DefaultAPIDocURL is the docs link shown when the response carried none.
const DefaultAPIDocURL = "https://docs.orq.ai/reference"

// errorDocSlug pulls the code out of a per-error docs link.
var errorDocSlug = regexp.MustCompile(`/errors/([A-Za-z0-9_.-]+)/?$`)

// ParseAPIErrorBody reads an error response. The API returns per-field
// problems under details.issues; older/other endpoints use a flat
// issues/errors array. All three are handled.
func ParseAPIErrorBody(status int, raw []byte) APIErrorBody {
	type issue struct {
		Path    []any    `json:"path"`
		Message string   `json:"message"`
		Values  []string `json:"values"`
	}
	var body struct {
		Code      json.RawMessage `json:"code"`
		Message   string          `json:"message"`
		Param     string          `json:"param"`
		Error     json.RawMessage `json:"error"`
		Detail    string          `json:"detail"`
		RequestID string          `json:"request_id"`
		DocURL    string          `json:"doc_url"`
		Issues    []issue         `json:"issues"`
		Errors    []issue         `json:"errors"`
		Details   struct {
			Issues   []issue `json:"issues"`
			Reason   string  `json:"reason"`
			Required string  `json:"required"`
		} `json:"details"`
	}
	parsed := json.Unmarshal(raw, &body) == nil
	out := APIErrorBody{Summary: firstNonEmpty(body.Message, errorFieldMessage(body.Error), body.Detail)}
	if out.Summary == "" && len(body.Error) > 0 && string(body.Error) != "null" {
		parsed = false
	}
	if out.Summary == "" {
		out.Summary = fmt.Sprintf("request failed with status %d", status)
	}
	if unreadableCredential(status, out.Summary) {
		out.Summary = UnreadableCredentialSummary
	}

	// Current API errors carry one problem as details.reason plus the
	// offending top-level field in param.
	if r := body.Details.Reason; r != "" {
		if body.Param != "" {
			r = body.Param + ": " + r
		}
		out.Details = append(out.Details, r)
	}
	all := append(append(append([]issue{}, body.Details.Issues...), body.Issues...), body.Errors...)
	for _, i := range all {
		line := joinPathMessage(i.Path, i.Message)
		if len(i.Values) > 0 {
			line += " (expected one of: " + strings.Join(i.Values, ", ") + ")"
		}
		out.Details = append(out.Details, line)
	}
	// A proxy or older endpoint may not return structured fields at all. Keep
	// a bounded copy of its response rather than flooding the terminal.
	trimmed := strings.TrimSpace(string(raw))
	if !parsed && trimmed != "" {
		out.Details = append(out.Details, boundedText(trimmed))
	}
	errorCode, errorLines := errorFieldExtras(body.Error, firstNonEmpty(body.Message, errorFieldMessage(body.Error)))
	if parsed {
		out.Details = append(out.Details, errorLines...)
	}
	out.DocURL = body.DocURL
	if out.DocURL == "" {
		out.DocURL = DefaultAPIDocURL
	}
	out.RequestID = body.RequestID
	out.Reason = apiErrorReason(raw)
	out.Required = body.Details.Required

	// `code` is a string slug on current endpoints and a number on older ones;
	// only the slug is a code a program can branch on.
	var code string
	if json.Unmarshal(body.Code, &code) == nil && strings.TrimSpace(code) != "" {
		out.Code = strings.TrimSpace(code)
	} else if errorCode != "" {
		out.Code = errorCode
	} else if m := errorDocSlug.FindStringSubmatch(body.DocURL); m != nil {
		out.Code = m[1]
	}
	return out
}

// Message is the summary and per-field detail, without the docs link and
// request id.
func (b APIErrorBody) Message() string {
	if len(b.Details) == 0 {
		return b.Summary
	}
	return b.Summary + "\n  " + strings.Join(b.Details, "\n  ")
}

// String is the full text DescribeAPIError prints.
func (b APIErrorBody) String() string {
	lines := append([]string{}, b.Details...)
	lines = append(lines, "docs: "+b.DocURL)
	if b.RequestID != "" {
		lines = append(lines, "request_id: "+b.RequestID)
	}
	return b.Summary + "\n  " + strings.Join(lines, "\n  ")
}

func joinPathMessage(path []any, message string) string {
	parts := make([]string, 0, len(path))
	for _, p := range path {
		parts = append(parts, fmt.Sprintf("%v", p))
	}
	rendered := strings.Join(parts, ".")
	if rendered == "" {
		return message
	}
	return rendered + ": " + message
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// KeyWorkspace returns the workspace slug the bearer belongs to. The mismatch
// guard in setup can only compare a workspace it recorded locally, which is
// blank for keys minted before that field existed and for --api-key runs; this
// asks the API instead.
//
// The route resolves the workspace from the credential alone — there is no
// session context in the request — so it answers for a session token and for a
// gateway key alike, and a key minted in another workspace gets a 200 naming
// that other workspace rather than a refusal. A project-scoped gateway key has
// no workspace read permission and gets a 403 here, while /v2/projects still
// answers 200.
func (c *Client) KeyWorkspace(bearer string) (string, error) {
	var resp struct {
		Settings struct {
			Key string `json:"key"`
		} `json:"settings"`
	}
	url := c.URLs.APIBaseURL + "/v2/workspace-settings"
	if err := c.jsonRequest(http.MethodGet, url, bearer, nil, &resp); err != nil {
		return "", err
	}
	// A 200 with no workspace key is a broken response, not an answer. Returning
	// "" instead would read as "no mismatch" to every caller, so a renamed field
	// would silently turn both the reuse guard and verification into no-ops that
	// still report success.
	ws := strings.TrimSpace(resp.Settings.Key)
	if ws == "" {
		return "", ErrNoWorkspaceKey
	}
	return ws, nil
}
