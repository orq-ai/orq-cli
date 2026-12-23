package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
	"orq/cli/custom/skills"

	survey "github.com/AlecAivazis/survey/v2"
	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

const (
	// A key living in cleartext in another program's config is the highest-risk
	// class PCI DSS 8.6.2 describes; 8.6.3 wants rotation at least annually and
	// sooner by risk. Renewal starts early enough that the replacement is wired
	// before the old key lapses.
	gatewayKeyLifetime    = 90 * 24 * time.Hour
	gatewayKeyRenewWindow = 30 * 24 * time.Hour

	defaultWebBaseURL = "https://my.orq.ai"
	docsURL           = "https://docs.orq.ai"
	setupSteps        = 4
)

type setupOptions struct {
	interactive bool
	workspace   string
	// project is --project / ORQ_PROJECT: the project to activate, by id, key
	// or name. noProject skips the step outright.
	project   string
	noProject bool
	// pickProjectFn overrides the picker in tests; the same seam as confirmFn.
	pickProjectFn func([]auth.Project) (*auth.Project, error)
	apiKey        string
	agents        []string
	caps          []string
	noGateway     bool
	// gatewayExplicit marks a run whose gateway capability the user chose, by
	// name, flag or menu tick, rather than one that came with the defaults.
	// Only then does an opt-in agent (claude) get its gateway wired.
	gatewayExplicit bool
	// agentsChosen marks agents the user named or picked, as opposed to every
	// detected agent a --yes run takes. Opt-in agents need both.
	agentsChosen bool
	// optInGatewayDeclined is a "no" to routing an opt-in agent picked
	// alongside provider agents in the menu.
	optInGatewayDeclined bool
	// subscription is --subscription: the agent keeps its own subscription login (ChatGPT for codex, Claude for claude) so model calls run on the user's subscription.
	subscription bool
	noInput      bool
	// unattended is an explicit --no-input/ORQ_NO_INPUT, as opposed to the
	// noInput a missing TTY forces. A pipe means "cannot prompt" and is how
	// every coding agent runs; the flag means "nobody is watching". Only the
	// second is a reason to refuse a device login rather than start one.
	unattended bool
	yes        bool
	// persistKey allows --api-key to replace the saved credential; only 'orq setup' sets it.
	persistKey bool
	// finalScreen marks a run that ends in printFinalScreen, which reports every
	// wire per agent. The per-agent progress lines are that same report, so the
	// two together printed each wire twice; only 'orq setup' sets it.
	finalScreen bool
	// scope is --global / --local: where a write lands for the capabilities
	// that have two places to put it (mcp today, skills next). Three-valued,
	// not two bools: "neither named" is its own answer — global for a write,
	// both scopes for a removal — and a pair of bools can also represent
	// "both named", which is not an answer at all.
	scope configScope
	// confirmFn overrides the prompt, for tests. Every branch guarded by a
	// confirm is otherwise reachable only through noInput, which takes the
	// default — so the answer the user is most likely to regret (declining a
	// replacement, accepting a workspace switch) had no way to be exercised.
	confirmFn func(message string, def bool) bool
	// chooseFn overrides the single-choice prompt, for tests.
	chooseFn func(message string, options []string) int
	// useLoginToken lets otel write the login session's hour-long token when
	// no durable key exists: --use-login-token, or picked at the key prompt.
	useLoginToken bool
	// noLoginToken hides the login-token choice: setup exists to create the durable key.
	noLoginToken bool
	// onConnectSuccess runs setup persistence after a real connect completes,
	// before connect emits its machine-readable success result.
	onConnectSuccess func(*reporter) error
	// capSel is connect's --gateway/--no-gateway family; nil on every other entry point.
	capSel *capabilitySelection
	// pickCapsFn overrides the capability multi-select, for tests.
	pickCapsFn func(message string, options, defaults []string) ([]string, error)
	// skillsInstalled records actual links written during this connect call;
	// a target directory alone does not mean a foreign conflict was replaced.
	skillsInstalled bool
}

// configScope is where a scope-capable capability writes. scopeUnset is the
// third state the flags can leave behind, and it is not the same as scopeGlobal:
// an unset removal covers both scopes so a project entry cannot outlive every
// `orq disconnect` run by whoever forgot which scope it landed in.
type configScope int

const (
	scopeUnset configScope = iota
	scopeGlobal
	scopeLocal
)

// scopeFlag binds --global and --local to one configScope, so naming both is a
// parse error at the flag layer rather than a check every entry point has to
// remember, and no downstream reader can see the two set at once.
type scopeFlag struct {
	target *configScope
	sets   configScope
}

func (s *scopeFlag) String() string { return strconv.FormatBool(*s.target == s.sets) }
func (s *scopeFlag) Type() string   { return "bool" }

func (s *scopeFlag) Set(v string) error {
	on, err := strconv.ParseBool(v)
	if err != nil {
		return err
	}
	if !on {
		return nil
	}
	if *s.target != scopeUnset && *s.target != s.sets {
		return errors.New("--global and --local ask for opposite things — name one")
	}
	*s.target = s.sets
	return nil
}

// --yes takes the affirmative without asking; --no-input or no TTY takes the default rather than blocking a script.
// A prompt that was drawn and then failed (Ctrl-C, closed terminal) is a decline, never the default: at a true-default
// prompt the default is "yes", and taking an abort as consent mints keys and edits shell profiles the user backed out of.
func (o *setupOptions) confirm(message string, def bool) bool {
	if o.confirmFn != nil {
		return o.confirmFn(message, def)
	}
	if o.yes {
		return true
	}
	if o.noInput {
		return def
	}
	answer := def
	if err := survey.AskOne(&survey.Confirm{Message: message, Default: def}, &answer, promptStdio()); err != nil {
		return false
	}
	return answer
}

// choose asks for one of options and returns its index; -1 means no answer was
// given: the prompt was abandoned, or --yes / an unattended run, which must
// never pick an option that creates something.
func (o *setupOptions) choose(message string, options []string) int {
	switch {
	case o.chooseFn != nil:
		return o.chooseFn(message, options)
	case o.yes || o.noInput:
		return -1
	}
	picked := 0
	if err := survey.AskOne(&survey.Select{Message: message, Options: options}, &picked, promptStdio()); err != nil {
		return -1
	}
	return picked
}

// keyChoice is the answer to the key prompt connect and launch share.
type keyChoice int

const (
	keyCreate keyChoice = iota
	keySession
	keyOther
	keyAborted
)

const loginTokenLabel = "Use my login token (expires in about an hour)"

// askKey offers: create a durable key, use the login token, or the caller's
// own way out (other).
func askKey(opts *setupOptions, message, session, other string) keyChoice {
	switch opts.choose(message, []string{
		fmt.Sprintf("Create a %d-day API key", int(gatewayKeyLifetime.Hours()/24)),
		session,
		other,
	}) {
	case 0:
		return keyCreate
	case 1:
		return keySession
	case 2:
		return keyOther
	}
	return keyAborted
}

// confirmPersistent is confirm for a change that outlives the run. --yes does
// not grant it: answering yes to every prompt is a statement about this
// invocation, and moving the active workspace redirects every later command.
// An unattended run declines, exactly as --no-input does.
func (o *setupOptions) confirmPersistent(message string) bool {
	// Checked ahead of confirmFn, not after: a seam that answers a prompt
	// production never draws reports a branch no user can reach.
	if o.yes || o.noInput {
		return false
	}
	return o.confirm(message, false)
}

func (o *setupOptions) pickProject(projects []auth.Project) (*auth.Project, error) {
	if o.pickProjectFn != nil {
		return o.pickProjectFn(projects)
	}
	return pickProject(projects)
}

// setupComplete is the run's verdict, and drives both the final screen and the
// setup_complete field. verified is one narrow fact — the API answered — so on
// its own it printed a green "Setup complete" directly above an agent that
// failed to wire, and told a CI job keying on the field that the run succeeded.
//
// Skipped counts with Error: an agent the run declined to wire is one the user
// asked for and did not get, so claiming completion above it is the same lie in
// a quieter voice. A run that never reached the agent step is a different thing
// and stays complete: --no-input stops after the key and reports no agents at
// all, having promised none.
func setupComplete(verified bool, agents []agentResult) bool {
	if !verified {
		return false
	}
	for _, a := range agents {
		if a.Error != "" || a.Skipped != "" || a.MCPError != "" || a.OtelError != "" {
			return false
		}
	}
	return true
}

type agentResult struct {
	Agent      string `json:"agent"`
	Provider   string `json:"provider,omitempty"`
	ModelCount int    `json:"model_count,omitempty"`
	// Skills is the directory this agent's skills landed in, empty when the
	// capability was not requested. The final screen reports per agent, so a
	// skills-only run has something to show even with no gateway wire.
	Skills string `json:"skills,omitempty"`
	// MCP is the config file the orq-workspace entry landed in, empty when the
	// capability was not requested. One field per capability, like Skills: the
	// final screen labels each row with the capability that produced it, so a
	// shared field would make it name the wrong one.
	MCP string `json:"mcp,omitempty"`
	// Otel is the native telemetry config path when setup selected tracing. A
	// write failure needs its own field so it cannot overwrite a gateway or
	// MCP failure on the same agent.
	Otel      string `json:"otel,omitempty"`
	OtelError string `json:"otel_error,omitempty"`
	// OtelPlugin is the orq-trace plugin installed with otel, as a one-line
	// outcome; OtelPluginError is its failure or skip.
	OtelPlugin      string `json:"otel_plugin,omitempty"`
	OtelPluginError string `json:"otel_plugin_error,omitempty"`
	Error           string `json:"error,omitempty"`
	// MCPError is an MCP write that was attempted and failed. Separate from
	// Error because Error is the gateway's — the final screen renders it under
	// that label — and one agent can lose both wires in the same run. Folding
	// them together printed the MCP failure as a gateway one, or, when the
	// gateway had already failed, dropped it from the screen and the JSON
	// entirely.
	MCPError string `json:"mcp_error,omitempty"`
	// Skipped is the wire that was never attempted, as opposed to Error's wire
	// that was attempted and failed. Set only when nothing on disk wires the
	// agent afterwards: an earlier run's provider block surviving is not a skip.
	Skipped string `json:"skipped,omitempty"`
}

func NewSetupCommand() *cobra.Command {
	opts := setupOptions{noLoginToken: true}

	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Authenticate and wire up your coding agents",
		Long: bartolocli.Markdown(`Gets a new machine from zero to working: signs you in, creates a ` +
			`workspace API key, and wires your coding agents to orq: model calls through the orq AI Gateway
for the agents that have a provider config, and skills and the orq MCP server for the rest too.

Run it bare for guided setup, with ` + "`-i`" + ` to revisit inferred workspace and API-key choices,
or fully flagged with ` + "`--no-input`" + ` for CI.

Supported agents: ` + strings.Join(agentIDs(), ", ") + `.

Credential order is ` + "`--api-key`" + ` → profile in force → login session →
` + "`ORQ_API_KEY`" + `. A profile selected by ` + "`--profile`" + `, ` + "`ORQ_PROFILE`" + ` or
` + "`orq auth profile use`" + ` is authoritative, so setup does not consult the login session.
With no profile in force, the workspace picked in ` + "`orq auth login`" + ` wins over a key
left exported in your shell because setup writes persistent configuration.`),
		// A failure here is a runtime problem, not a usage problem.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.persistKey = true
			return runSetup(cmd, &opts)
		},
	}

	f := cmd.Flags()
	f.BoolVarP(&opts.interactive, "interactive", "i", false, "Revisit inferred workspace and API-key choices")
	f.StringVar(&opts.apiKey, "api-key", "", "Use this API key instead of logging in and creating one")
	f.BoolVarP(&opts.yes, "yes", "y", false, "Answer yes to every confirmation instead of being asked (except switching workspace, which always needs a person)")
	f.StringSliceVar(&opts.caps, "capability", nil,
		"Capabilities to connect ("+strings.Join(availableCapabilities(), ", ")+"); repeatable")
	// The same pair connect and disconnect carry, for the same capabilities.
	// On setup they pre-answer the wizard's scope question, which is how a
	// non-interactive run — install.sh, CI — names a scope at all.
	addScopeFlags(f, &opts)
	f.BoolVar(&opts.noProject, "no-project", false, "Skip the project step and leave the session unscoped")
	f.BoolVar(&opts.subscription, "subscription", false, subscriptionFlagHelp())
	return cmd
}

// applyGlobalFlags folds the viper-bound global flags (--no-input, --workspace)
// into opts once for every entry point, and forces --no-input without a TTY so
// an interactive prompt can never block a pipeline.
func applyGlobalFlags(opts *setupOptions) error {
	opts.noInput = viper.GetBool("no-input")
	// Read before the TTY override below, which is what makes the two distinguishable.
	opts.unattended = opts.noInput
	if ws := strings.TrimSpace(viper.GetString("workspace")); ws != "" {
		opts.workspace = ws
	}
	if p := strings.TrimSpace(viper.GetString("project")); p != "" {
		opts.project = p
	}
	if !hasInteractiveTTY() {
		opts.noInput = true
	}
	if opts.noInput {
		opts.interactive = false
	}
	return nil
}

func runSetup(cmd *cobra.Command, opts *setupOptions) error {
	// --no-input and --workspace are global flags (registerGlobalFlags), read from viper in applyGlobalFlags.
	if err := applyGlobalFlags(opts); err != nil {
		return err
	}
	// Before anything else: a mistyped capability must not cost a full
	// authentication round trip before it is noticed, and it must not be
	// noticed only as a wizard that quietly connects nothing.
	if len(opts.caps) > 0 {
		caps, err := validateCapabilities(opts.caps)
		if err != nil {
			return err
		}
		opts.caps = caps
	}

	// A skills-only run unpacks files out of this binary and touches nothing
	// else: no key to mint, no workspace to pick, nothing to verify against the
	// API. Sending it through steps 1 and 2 charged it a full authentication —
	// once a hard failure without a TTY, now a device login it has no use for.
	// connect already is that run, credential gate and all, so hand it over
	// rather than growing a second credential-free path here.
	if len(opts.caps) > 0 && !capsNeedCredential(opts.caps) {
		opts.onConnectSuccess = func(rep *reporter) error { return persistSetupServer(rep, true) }
		if !opts.noInput {
			return runCredentialFreeSetup(cmd, opts)
		}
		return runConnect(cmd, opts, opts.caps, false)
	}

	// unattended, not noInput: a missing TTY forces noInput, so keying quiet to
	// it silenced every agent run — the callers with the most need of the
	// narration, and no prompt of their own to be spared.
	rep := newReporter(opts.unattended)
	printSplash(bartolocli.Stderr, cmd.Root().Version)

	result := map[string]any{}

	// --- Step 1: authenticate ------------------------------------------------
	rep.step(1, setupSteps, "Authenticate")
	authState, err := resolveAuth(cmd.Context(), rep, opts)
	if err != nil {
		return err
	}
	result["profile"] = setupResultProfile(opts)

	client := auth.NewClient(authState.apiBase)

	// --- Step 2: project -----------------------------------------------------
	// Before the key step, deliberately: state.bearer is still the session
	// token here, and useDurableKey swaps it for the minted key below.
	rep.step(2, setupSteps, "Project")
	project, err := resolveProjectStep(rep, client, authState, opts)
	if err != nil {
		return err
	}
	if project != nil {
		result["project"] = map[string]any{"id": project.ProjectID, "name": project.Name, "key": project.Key}
	}

	// --- Step 3: API key -----------------------------------------------------
	rep.step(3, setupSteps, "API key")
	keyInfo, mintedToken, mintedThisRun, err := resolveAPIKey(rep, client, authState, opts)
	if err != nil {
		return err
	}
	result["api_key"] = keyInfo
	// Verify with the credential the agents will use, not this run's session token.
	if mintedToken != "" {
		authState.useDurableKey(mintedToken)
	}

	rep.step(4, setupSteps, "Coding agents")
	agentResults, err := setupConnectStep(rep, client, authState, opts)
	if err != nil {
		return err
	}
	result["coding_agents"] = agentResults
	if n, counted := authState.enabledModels, authState.enabledModelsCounted; counted {
		result["models_enabled"] = n
	}

	// Reachability only: a model call would spend the user's credits and write a trace into their workspace.
	rep.blank()

	// Only a key minted this run needs the retry window; anything else that
	// fails is failing for good and the wait is pure dead time. resolveAPIKey
	// returns the fact itself: mintedToken is also set for a REUSED key, so
	// testing it kept the six seconds on exactly the runs that do not need them.
	verified := verifySetup(rep, client, authState, opts, mintedThisRun)
	result["verified"] = verified

	links := buildLinks(authState)
	if len(links) > 0 {
		result["links"] = links
	}
	complete := setupComplete(verified, agentResults)
	result["setup_complete"] = complete
	if err := persistUnselectedSetupKey(rep, authState, opts, complete); err != nil {
		return err
	}
	if err := persistSetupServer(rep, complete); err != nil {
		return err
	}

	printFinalScreen(rep, agentResults, links, complete, opts)

	if !wantsHumanView(cmd) {
		if err := emit(result); err != nil {
			return err
		}
	}
	if !complete && verified {
		return errAgentFailed
	}
	if !verified {
		return errors.New("setup finished but the verification call failed")
	}
	return nil
}

var errAgentFailed = errors.New("one or more coding agents could not be configured")

// ============================================================================
// Step 1 — authentication
// ============================================================================

type authState struct {
	apiBase string
	session *auth.Session
	// bearer authenticates the API calls setup makes on the user's behalf.
	bearer string
	// suppliedKey is set when the user brought their own key; we never mint then.
	suppliedKey string
	// durableKey is set whenever an API key becomes the bearer — minted this run or reused from a previous one.
	durableKey bool
	// skipDurableKey is set when the user declines the replacement prompt after
	// a saved key was rejected. It prevents the generic mint confirmation below
	// from silently creating the key anyway.
	skipDurableKey bool
	// replaceUnscopedKey has a saved key that belongs to no project replaced by
	// one for projectID. Set when a project change moves the agents' key; setup
	// and connect leave it unset and keep such a key until it expires.
	replaceUnscopedKey bool
	// projectID is the project chosen in step 2. It scopes the key minted for
	// the coding agents, so a config file another program reads cannot reach
	// the rest of the workspace.
	projectID string
	// sessionBearer keeps the workspace access token after a key takes over as bearer.
	sessionBearer        string
	enabledModels        int
	enabledModelsCounted bool
}

// useDurableKey makes an API key the bearer. Durability and the bearer move
// together: a second assignment site that sets one without the other is how a
// valid key ends up reported as "no durable API key".
func (s *authState) useDurableKey(key string) {
	// The session token is the only credential that can read an api-key record,
	// which is what turns a rejected key into a diagnosis.
	if s.session != nil {
		s.sessionBearer = s.bearer
	}
	s.bearer = key
	s.durableKey = true
}

// durableBearer reports whether bearer is an API key rather than the session's
// expiring access token. Only a key may be wired into agent configs: kimi
// embeds the literal value, and a session token 401s within the hour.
func (s *authState) durableBearer() bool {
	// A bearer must exist before it can be durable: session == nil is a proxy for
	// "an API key is the bearer", and on its own it makes the zero value report a
	// credential it does not have, writing api_key = "" into every agent config.
	if s.bearer == "" {
		return false
	}
	return s.suppliedKey != "" || s.durableKey || s.session == nil
}

func resolveAuth(ctx context.Context, rep *reporter, opts *setupOptions) (*authState, error) {
	// An explicit key wins; it carries no provenance, so it is saved with no workspace.
	// persistKey is false on connect: saving there replaces a credential the user
	// did not ask to replace, and blanks its recorded workspace, which disables
	// the mismatch guard permanently.
	if key := strings.TrimSpace(opts.apiKey); key != "" {
		// Persist the key the same way `orq auth login --api-key` now does, so it
		// resolves on the next command instead of vanishing when the process exits.
		//
		// A profile SELECTED by name (--profile / ORQ_PROFILE / `orq auth profile
		// use`) is written as that named profile, whether or not it existed yet:
		// `orq setup --profile new --api-key` is meant to create it. Keyed on the
		// name being selected, not on profileInForce() — the latter is false for a
		// name with no entry, so it never created the profile the user asked for.
		//
		// With NO profile selected, the key becomes a host-keyed api-key login
		// after setup succeeds. Saving it here would replace a working login even
		// when verification or a later setup step fails.
		//
		// persistKey is false on connect: it must not replace a credential the user
		// did not ask to replace, so there the key is used for this run only.
		switch {
		case opts.persistKey && bartoloProfileName() != "":
			if err := saveAPIKeyProfile(key); err != nil {
				return nil, err
			}
			rep.ok("saved the key you passed to profile %s, in %s", bartoloProfileName(), profileKeyLocation())
			if fellBack := savedKeyFellBack(); fellBack != "" {
				rep.warn("%s", fellBack)
			}
		case opts.persistKey:
			rep.ok("using the key you passed")
		default:
			rep.ok("api key from --api-key (not saved)")
		}
		return &authState{apiBase: apiBaseFromEnv(), bearer: key, suppliedKey: key}, nil
	}
	if profileInForce() {
		key, err := auth.ProfileAPIKey()
		if err != nil {
			return nil, err
		}
		if key == "" {
			name := bartoloProfileName()
			// `auth profile add` rather than a wizard: --api-key-file feeds it
			// the key from disk — off the argv, where `ps` would show it — so a
			// CI run under --no-input can follow the advice.
			return nil, fmt.Errorf("profile %q has no API key; run `orq auth profile add %s --api-key-file <file>`", name, name)
		}
		rep.ok("using the API key from profile %s", bartoloProfileName())
		return &authState{apiBase: apiBaseFromEnv(), bearer: key}, nil
	}

	session, err := auth.ReadSession()
	if err != nil {
		return nil, err
	}

	// Under $ORQ_DOTENV=1 bartolo imports ./.env at startup, so "unset ORQ_API_KEY" is wrong advice when a file re-injects it every run.
	if envKey := UserEnvAPIKey(); envKey != "" && session == nil {
		if file := dotEnvOrigin("ORQ_API_KEY"); file != "" {
			// Naming the file is the action: unsetting the shell variable will not help.
			rep.ok("using the API key from ./%s", file)
		} else {
			rep.ok("using the API key from ORQ_API_KEY")
		}
		return &authState{apiBase: apiBaseFromEnv(), bearer: envKey, suppliedKey: envKey}, nil
	}

	if session != nil {
		envKey := UserEnvAPIKey()
		savedKey, savedWS := savedAPIKey()
		if auth.EnvKeyShadowsWorkspace(envKey, savedKey, savedWS, activeWorkspaceKey(session)) {
			// Which one won is the fact; why lives in 'orq doctor'.
			rep.info("following your login, not the exported ORQ_API_KEY")
		}
	}

	if session == nil {
		// A device login waits for a human to approve it. Nobody asked to be
		// waited on here, so fail now rather than at the device code's expiry.
		if opts.unattended {
			return nil, errors.New("--no-input given and no credential is available\n  Pass --api-key <key> or set ORQ_API_KEY, then re-run")
		}
		session, err = deviceLogin(ctx, rep, opts)
		if err != nil {
			return nil, err
		}

	}
	// A refresh token the server refuses means the stored login is dead. Sign in
	// again here, once, rather than telling the person to run another command.
	for relogin := false; ; relogin = true {
		signedInAs := "current user"
		if session.User != nil && session.User.Email != "" {
			signedInAs = session.User.Email
		}

		// The resolved server outranks the host the session was authenticated
		// against, so `orq setup --server <url>` diverts this run instead of
		// silently writing the session's host into every agent config.
		apiBase := sessionAPIBase(session)
		client := auth.NewClient(apiBase)
		resolved, err := resolveWorkspace(rep, client, session, opts, signedInAs)
		var active *auth.ActiveAccessToken
		if err == nil {
			session = resolved
			active, err = client.GetActiveWorkspaceAccessToken()
		}
		if err == nil {
			return &authState{apiBase: apiBase, session: session, bearer: active.AccessToken}, nil
		}
		if relogin || opts.unattended || !auth.RefreshRejected(err) {
			return nil, err
		}
		rep.info("Your login has expired or was revoked; signing in again.")
		if session, err = deviceLogin(ctx, rep, opts); err != nil {
			return nil, err
		}
	}
}

// apiBaseFromEnv is the no-session fallback. It goes through ResolveURLs rather
// than reading an env var here, so the resolved --server, the env spellings and
// the default are decided in exactly one place.
func apiBaseFromEnv() string {
	return auth.ResolveURLs(serverURL()).APIBaseURL
}

func deviceLogin(ctx context.Context, rep *reporter, opts *setupOptions) (*auth.Session, error) {
	// Open the browser either way. A piped run is usually an agent on the user's
	// own desktop, where the tab is what they want, and OpenBrowser reports a
	// failure rather than blocking on a machine that has none.
	result, err := runDeviceLogin(ctx, rep, serverURL(), opts.workspace, true)
	if err != nil {
		return nil, err
	}
	if result.Session.User != nil {
		rep.ok("signed in as %s", result.Session.User.Email)
	}
	return result.Session, nil
}

// deviceLoginResult carries the session plus the activation details auth login emits in JSON.
type deviceLoginResult struct {
	Session         *auth.Session
	VerificationURI string
	UserCode        string
	BrowserOpened   bool
}

// runDeviceLogin is the shared device-login flow; callers report success their own way.
// openBrowserFn is the one seam every browser launch goes through, so a test
// can take them all out at once: `go test` used to open real tabs at the
// fixtures' URLs. Nothing here may call auth.OpenBrowser directly.
var openBrowserFn = auth.OpenBrowser

func runDeviceLogin(ctx context.Context, rep *reporter, apiBase, workspace string, openBrowser bool) (*deviceLoginResult, error) {
	// Context-aware so Ctrl-C cancels the poll instead of waiting out the device-code expiry.
	client := auth.NewClient(apiBase).WithContext(ctx)
	start, err := client.StartDeviceLogin("orq-cli")
	if err != nil {
		return nil, err
	}
	// info, not note: this is the whole login, not progress alongside it. A run
	// that suppresses these has no way to be approved and can only time out.
	rep.info("Open: %s", start.VerificationURIComplete)
	rep.info("Code: %s", start.UserCode)
	browserOpened := false
	if openBrowser {
		browserOpened = openBrowserFn(start.VerificationURIComplete)
		if !browserOpened {
			rep.info("Could not open the browser automatically. Open the URL manually.")
		}
	}
	rep.info("Waiting for browser approval...")

	approved, err := client.AwaitDeviceApproval(ctx, start.DeviceCode, start.ExpiresIn, start.Interval)
	if err != nil {
		return nil, err
	}
	profile, err := client.FetchProfile(approved.AccessToken)
	if err != nil {
		return nil, loginStepError(loginStepProfile, err)
	}
	if workspace == "" && len(profile.Workspaces) > 1 && hasInteractiveTTY() {
		workspace, err = selectWorkspace(profile.Workspaces, "Choose an active workspace")
		if err != nil {
			return nil, err
		}
	}
	session, err := client.CreateSessionFromDeviceApproval(approved, profile, workspace)
	if err != nil {
		return nil, loginStepError("getting an access token for the workspace", err)
	}
	return &deviceLoginResult{
		Session:         session,
		VerificationURI: start.VerificationURIComplete,
		UserCode:        start.UserCode,
		BrowserOpened:   browserOpened,
	}, nil
}

// loginStepError says which request failed after the browser approval went
// through. The API answers a refused token with a bare "not authorized", which
// reads as if the approval itself had failed. The profile read comes before any
// workspace is chosen, so a refusal there is about the token, not membership.
func loginStepError(step string, err error) error {
	var apiErr *auth.APIError
	if !errors.As(err, &apiErr) || (apiErr.Status != http.StatusUnauthorized && apiErr.Status != http.StatusForbidden) {
		return err
	}
	var hint string
	if step == loginStepProfile {
		hint = "The API rejected the token the browser login just issued, before any workspace was chosen, so this is not a workspace-membership problem. " +
			"Run `orq auth login` once more; if it repeats, `orq server current` shows the server the token was requested from, and the request_id below (if any) lets support find it."
	} else {
		hint = "The token was accepted, but the workspace refused it: the account may have lost access to it, or it belongs to another server. " +
			"Try `orq auth login --workspace <key>` for a workspace you belong to, or ask a workspace admin to confirm your membership."
	}
	return fmt.Errorf("browser approval succeeded, but %s was refused (HTTP %d).\n%s\n\nAPI response: %w", step, apiErr.Status, hint, err)
}

const loginStepProfile = "reading your profile"

func resolveWorkspace(rep *reporter, client *auth.Client, session *auth.Session, opts *setupOptions, signedInAs string) (*auth.Session, error) {
	key := opts.workspace
	if key == "" && session.ActiveWorkspaceKey != nil {
		key = *session.ActiveWorkspaceKey
	}
	if key == "" || (opts.interactive && opts.workspace == "") {
		chosen, err := selectWorkspace(session.Workspaces, "Which workspace?")
		if err != nil {
			return nil, err
		}
		key = chosen
	}
	if key == "" {
		return nil, errors.New("no workspace is available for this user")
	}
	updated, err := client.UseWorkspace(key)
	if err != nil {
		return nil, err
	}
	if signedInAs != "" {
		rep.ok("%s · workspace %s", signedInAs, key)
	} else {
		rep.ok("workspace %s", key)
	}
	return updated, nil
}

// displayLine shortens the env file to ~ so the printed command stays paste-able; the written file keeps the absolute path.
func (s shellSetup) displayLine() string {
	return strings.Replace(s.Line, s.EnvFile, tilde(s.EnvFile), 1)
}

// shellSetup describes how to give the user's shell the key.
type shellSetup struct {
	EnvFile string // file orq writes, holding the export
	Profile string // user's profile file, "" when the shell is unrecognised
	Line    string // line to add to that profile
}

// Mirrors install.sh's profile_for_shell, except zsh: agents may start from non-interactive shells, which read .zshenv but not .zshrc. fish cannot parse 'export VAR=value'.
func detectShell(dir string) shellSetup {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "~"
	}
	posix := shellSetup{EnvFile: filepath.Join(dir, "env")}
	switch filepath.Base(strings.TrimSpace(os.Getenv("SHELL"))) {
	case "zsh":
		posix.Profile = filepath.Join(home, ".zshenv")
	case "bash":
		// macOS login shells read .bash_profile; Linux ones read .bashrc.
		if runtime.GOOS == "darwin" {
			if _, err := os.Stat(filepath.Join(home, ".bash_profile")); err == nil {
				posix.Profile = filepath.Join(home, ".bash_profile")
				break
			}
		}
		posix.Profile = filepath.Join(home, ".bashrc")
	case "fish":
		return shellSetup{
			EnvFile: filepath.Join(dir, "env.fish"),
			Profile: filepath.Join(home, ".config", "fish", "config.fish"),
			Line:    "source " + filepath.Join(dir, "env.fish"),
		}
	case "sh", "dash", "ksh":
		posix.Profile = filepath.Join(home, ".profile")
	}
	// Set even for an unrecognised shell: there is still a line to run, just no profile to name.
	posix.Line = ". " + posix.EnvFile
	return posix
}

func fileMissing(path string) bool {
	_, err := os.Stat(path)
	return err != nil
}

func tilde(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || !strings.HasPrefix(path, home+string(os.PathSeparator)) {
		return path
	}
	return "~" + path[len(home):]
}

// Agent configs reference ORQ_API_KEY rather than inlining it, and nothing else exported it: agents came up with an empty bearer.
func writeShellEnvFile(rep *reporter, token string) (string, error) {
	dir := viper.GetString("config-directory")
	if dir == "" {
		return "", errors.New("no config directory configured")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sh := detectShell(dir)
	assign := "export ORQ_API_KEY=" + token
	if strings.HasSuffix(sh.EnvFile, ".fish") {
		assign = "set -gx ORQ_API_KEY " + token
	}
	header := "# Written by 'orq setup'.\n"
	if sh.Line != "" {
		header += "# Add to " + sh.Profile + ":\n#     " + sh.Line + "\n"
	}
	warnIfEnvFileWasExposed(rep, sh.EnvFile)
	f, err := os.OpenFile(sh.EnvFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// OpenFile's mode is only applied when creating a file. Tighten the
	// descriptor before writing the new token so an existing loose file never
	// briefly exposes the freshly minted key.
	if err := f.Chmod(0o600); err != nil {
		return "", err
	}
	if _, err := io.WriteString(f, header+assign+"\n"); err != nil {
		return "", err
	}
	return sh.EnvFile, nil
}

// warnIfEnvFileWasExposed says so before the chmod below tightens a
// pre-existing env file. Silently repairing it destroys the only evidence
// doctor's permissions check would ever have had, and the key inside was
// already readable by every other account on the machine by then.
//
// Unix only: Windows ACLs do not map onto these bits, so there is nothing to
// judge there — the same reason doctor's check is absent on Windows.
func warnIfEnvFileWasExposed(rep *reporter, path string) {
	if rep == nil || runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 == 0 {
		return
	}
	rep.warn("%s was mode %04o — readable by other accounts on this machine. Tightening it to 0600, but %s",
		tilde(path), info.Mode().Perm(), exposedAPIKeyAdvice(""))
}

func offerProfileSourceLine(rep *reporter, opts *setupOptions) {
	if opts.noInput {
		return
	}
	sh := detectShell(viper.GetString("config-directory"))
	if sh.Profile == "" || sh.Line == "" {
		return // unrecognised shell: the final screen prints the manual line
	}
	if profileSourcesEnvFile(sh) {
		return
	}
	if !opts.confirm(fmt.Sprintf("Add '%s' to %s so agents always see ORQ_API_KEY?", sh.displayLine(), tilde(sh.Profile)), true) {
		return
	}
	f, err := os.OpenFile(sh.Profile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		rep.warn("could not update %s: %v", sh.Profile, err)
		return
	}
	defer f.Close()
	if _, err := f.WriteString("\n# Added by 'orq setup' — exports ORQ_API_KEY for coding agents.\n" + sh.Line + "\n"); err != nil {
		rep.warn("could not update %s: %v", sh.Profile, err)
		return
	}
	rep.ok("updated     %s — new shells only; run '%s' here", tilde(sh.Profile), sh.displayLine())
}

// Matches the home-relative suffix so "$HOME/.orq/env" and "~/.orq/env" count too; re-appending stacks duplicates.
func profileSourcesEnvFile(sh shellSetup) bool {
	data, err := os.ReadFile(sh.Profile)
	if err != nil {
		return false
	}
	needle := sh.EnvFile
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(needle, home+string(os.PathSeparator)) {
		needle = strings.TrimPrefix(needle, home+string(os.PathSeparator))
	}
	return strings.Contains(string(data), needle)
}

// saveAPIKeyProfile stores a key the user brought as a bartolo profile: key,
// handler type and the resolved server, nothing of ours. bartolo resolves it
// from here on. SetProfile moves the key into the OS secure store and leaves an
// api_key_store marker; with no store available the key stays in the 0600
// file. Only ever writes a named, selected profile — an unselected one is
// unreachable, so a caller with no profile in force must not reach here.
func saveAPIKeyProfile(key string) error {
	name := bartoloProfileName()
	if name == "" {
		return errors.New("cannot save an API-key profile without a selected profile (--profile / ORQ_PROFILE / `orq auth profile use`)")
	}
	fields := map[string]string{"api_key": key, "type": BartoloAuthType()}
	if server := auth.Server(); server != "" {
		fields["server"] = server
	}
	bartolocli.Creds.SetProfile(name, fields)
	return saveCreds()
}

// saveSuppliedAPIKeyLogin stores a key `orq setup --api-key` was given, with no
// profile selected, as a host-keyed api-key login — the same store and shape
// `orq auth login --api-key` writes. applyStoredAPIKeyLogin injects it on every
// later command, so the key the user passed is durable and actually resolves,
// rather than living only for this process. The server travels with it so a key
// set up against one host never authenticates a call to another.
func saveSuppliedAPIKeyLogin(key string) error {
	return auth.SaveAPIKeyLogin(&auth.APIKeyLogin{
		APIBaseURL: auth.ResolveURLs(serverURL()).APIBaseURL,
		Source:     auth.APIKeyLoginSource,
		APIKey:     key,
	})
}

// persistUnselectedSetupKey commits a supplied key only after setup has
// verified it and completed every requested agent write. A failed run leaves
// the previous host login in place for later commands.
func persistUnselectedSetupKey(rep *reporter, state *authState, opts *setupOptions, complete bool) error {
	if !complete || !opts.persistKey || state.suppliedKey == "" || bartoloProfileName() != "" {
		return nil
	}
	if err := saveSuppliedAPIKeyLogin(state.suppliedKey); err != nil {
		return err
	}
	rep.ok("saved the key you passed")
	return nil
}

// persistSetupServer makes a typed --server the default once setup completes,
// because the login, gateway key and agent configs it wrote are keyed to that
// host. An env or profile host already applies on every run that has it.
func persistSetupServer(rep *reporter, complete bool) error {
	host := auth.Server()
	if !complete || auth.ServerSource() != auth.SourceFlag || host == "" {
		return nil
	}
	profileName := ""
	if profileInForce() {
		profileName = bartoloProfileName()
		if strings.TrimSpace(bartolocli.GetProfile()["server"]) != host {
			bartolocli.Creds.Set("profiles."+profileName+".server", host)
			if err := saveCreds(); err != nil {
				return err
			}
		}
	}
	if err := persistServerDefault(host); err != nil {
		return err
	}
	rep.info("saved %s as the default server; run `orq server clear` to clear it", host)
	if profileName != "" {
		rep.info("saved %s on profile %s; `orq server clear` only clears the default", host, profileName)
	}
	return nil
}

var errNoLoginForGatewayKey = errors.New("no login session to record the gateway key on; run `orq login`, then retry")

// saveGatewayKeyProfile records the minted key on the login it was minted
// from. Its refusals (an API-key profile in force, no login) come after the
// mint, so a caller checks profileInForce() and the login before minting, as
// ensureDurableKey does, or it leaves a live key nothing points at. It is gateway-scoped, so it never becomes a bartolo profile: a profile
// that cannot authenticate the platform API is exactly what bartolo refuses to
// fall back from. login must be read before the mint: a login replaced during
// the mint then fails here instead of receiving the previous login's key.
func saveGatewayKeyProfile(login *auth.Session, key, keyID string, expiresAt time.Time, workspace, projectID string) error {
	if profileInForce() {
		return errors.New("cannot record a gateway key while an API-key profile is in force")
	}
	if login == nil {
		return errNoLoginForGatewayKey
	}
	return auth.UpdateSession(login, func(current *auth.Session) {
		current.GatewayKey = key
		current.GatewayKeyID = keyID
		current.GatewayKeyExpiresAt = expiresAt.UTC().Format(time.RFC3339)
		current.GatewayWorkspace = workspace
		current.GatewayProject = projectID
	})
}

// gatewaySession is the login the gateway key lives on, or nil when there is
// none to read: no session, an unreadable one, or a profile in force, which
// owns the credential instead. One accessor rather than the same three-line
// prologue in every reader, so the profile guard cannot drift between them.
func gatewaySession() *auth.Session {
	if profileInForce() {
		return nil
	}
	session, err := auth.ReadSession()
	if err != nil {
		return nil
	}
	return session
}

// gatewayKeyExpiry reports when the saved key expires. Not-ok means no expiry
// is recorded, and callers must treat that as "unknown", never as "expired".
func gatewayKeyExpiry() (time.Time, bool) { return gatewaySession().GatewayKeyExpiry() }

// gatewayKeyDueForRenewal reports whether the saved key is close enough to
// expiry to replace now, so an agent never meets the 401 itself.
func gatewayKeyDueForRenewal(now time.Time) bool {
	at, ok := gatewayKeyExpiry()
	return ok && at.Sub(now) < gatewayKeyRenewWindow
}

func savedAPIKey() (key, workspace string) { return auth.SavedAgentKey() }

// savedGatewayKeyID is the handle for revoking the minted key; logout prints
// it because logout cannot revoke the key itself.
func savedGatewayKeyID() string {
	if session := gatewaySession(); session != nil {
		return session.GatewayKeyID
	}
	return ""
}

// recordAgentWiring notes which workspace an agent was wired against. Stored at
// agents.<id>, not per profile: the config connect writes is machine-global.
// Holds no key material.
func recordAgentWiring(id, workspace, keyID string) error {
	if bartolocli.Creds == nil {
		return nil
	}
	bartolocli.Creds.Set("agents."+id+".workspace", workspace)
	bartolocli.Creds.Set("agents."+id+".gateway_key_id", keyID)
	bartolocli.Creds.Set("agents."+id+".wired_at", time.Now().UTC().Format(time.RFC3339))
	return saveCreds()
}

// agentWiring reads back what recordAgentWiring stored. Empty means unrecorded,
// which callers must treat as unknown rather than as a mismatch.
func agentWiring(id string) (workspace, keyID string) {
	if bartolocli.Creds == nil {
		return "", ""
	}
	return strings.TrimSpace(bartolocli.Creds.GetString("agents." + id + ".workspace")),
		strings.TrimSpace(bartolocli.Creds.GetString("agents." + id + ".gateway_key_id"))
}

// clearAgentWiring drops the record when disconnect removes a provider config.
// Blanks the fields rather than deleting the block, so readers treat an
// existing-but-empty record as unconfigured.
func clearAgentWiring(id string) error {
	if bartolocli.Creds == nil {
		return nil
	}
	bartolocli.Creds.Set("agents."+id+".workspace", "")
	bartolocli.Creds.Set("agents."+id+".gateway_key_id", "")
	bartolocli.Creds.Set("agents."+id+".wired_at", "")
	return saveCreds()
}

func activeWorkspaceKey(session *auth.Session) string {
	if session != nil && session.ActiveWorkspaceKey != nil {
		return strings.TrimSpace(*session.ActiveWorkspaceKey)
	}
	return ""
}

// wiredWorkspace names the workspace the bearer authenticates against: the
// saved key's own workspace when that key is the bearer, the session's active
// workspace otherwise. An exported ORQ_API_KEY returns "" — its workspace is
// unknowable, and naming the login's would be a confident wrong answer.
func wiredWorkspace(state *authState) string {
	if saved, savedWS := savedAPIKey(); saved != "" && state.bearer == saved {
		return savedWS
	}
	if envKey := UserEnvAPIKey(); envKey != "" && state.bearer == envKey {
		return ""
	}
	return activeWorkspaceKey(state.session)
}

// Either side unknown means no mismatch: an unrecorded workspace (pre-field keys, --api-key) must not invalidate a working credential.
func keyWorkspaceMismatch(savedWS, active string) bool {
	return savedWS != "" && active != "" && savedWS != active
}

// savedKeyProject is the project the saved gateway key was minted for. Empty
// means workspace-wide, or minted before scoping existed.
func savedKeyProject() string {
	if session := gatewaySession(); session != nil {
		return session.GatewayProject
	}
	return ""
}

// keyProjectMismatch reports whether the saved key belongs to a different
// project than the one now active. An unknown side is never a mismatch, so a
// key minted before scoping existed keeps working until it expires.
func keyProjectMismatch(savedProject, active string) bool {
	return savedProject != active && savedProject != "" && active != ""
}

// bartolo's resolveAuthHandler looks a profile type up verbatim and falls back to the sole handler only when empty, so a descriptive type breaks every generated command; the name is read back from the registry.
func BartoloAuthType() string {
	if _, ok := bartolocli.AuthHandlers["apikey"]; ok {
		return "apikey"
	}
	if len(bartolocli.AuthHandlers) == 1 {
		for name := range bartolocli.AuthHandlers {
			return name
		}
	}
	return ""
}

// profileSelected reports whether a profile NAME is in force (--profile,
// ORQ_PROFILE or `auth profile use`), whether or not it resolves to an entry.
// This is the question `auth login`/`auth logout` ask: those refuse the flag
// itself, not the credential behind it.
func profileSelected() bool { return bartolocli.ActiveProfileName() != "" }

// profileInForce reports whether bartolo will authenticate with a saved API
// key on this call: a name is selected AND credentials.json has that entry.
// When it does, the login session is not consulted at all. A selected name
// with no entry is nobody's credential — custom.rejectUnknownProfile stops
// those commands up front, and the ones it exempts fall back to the session.
func profileInForce() bool {
	name := bartolocli.ActiveProfileName()
	return name != "" && bartolocli.ProfileExists(name)
}

// ProfileSelection reports the profile name in force, where it was selected
// and how to unselect it, so an error can name the thing the user actually
// typed. Bartolo's precedence chain is unexported, so this mirrors it:
// --profile, then ORQ_PROFILE, then the persisted `auth profile use` choice.
func ProfileSelection() (name, source, drop string) {
	name = bartolocli.ActiveProfileName()
	if name == "" {
		return "", "", ""
	}
	if f := rootProfileFlag(); f != nil && f.Changed {
		return name, "--profile", "drop --profile"
	}
	if strings.TrimSpace(viper.GetString("profile")) != "" {
		return name, "ORQ_PROFILE", "unset ORQ_PROFILE"
	}
	return name, "`orq auth profile use`", "run `orq auth profile clear`"
}

// rootProfileFlag is the ROOT persistent --profile. A generated command may
// define a local --profile request field that shadows it; that is request
// data, not a credentials selection.
func rootProfileFlag() *pflag.Flag {
	if bartolocli.Root == nil {
		return nil
	}
	return bartolocli.Root.PersistentFlags().Lookup("profile")
}

// bartoloProfileName is the profile an API-key write lands in: the one the user
// selected explicitly (--profile, ORQ_PROFILE, `orq auth profile use`), or ""
// when none is. There is no `default` fallback: a browser or api-key login is
// not a profile, and writing one under a name nothing selects left the key
// unreachable — bartolo does not resolve an unselected profile.
func bartoloProfileName() string {
	return bartolocli.ActiveProfileName()
}

// setupResultProfile names a bartolo profile only when the user selected one.
// An explicit key persisted without a profile is stored as a host-keyed login,
// so it reports "" — as do session and environment
// credentials, which are not profiles either.
func setupResultProfile(opts *setupOptions) string {
	return bartolocli.ActiveProfileName()
}

// shellEnvFileNames are the shell-integration files `orq setup` writes under
// the config directory: "env" for POSIX shells, "env.fish" for fish. Anything
// that enumerates them (clearShellEnvFile, doctor's permission check) ranges
// over this one slice, so a third shell variant can't be added to one caller
// and forgotten in the other.
var shellEnvFileNames = []string{"env", "env.fish"}

var writeSecretFile = auth.WriteSecretFile

// clearShellEnvFile removes the exported key from the file `orq setup` wrote,
// leaving the file itself in place: a shell profile may carry `. ~/.orq/env`,
// and deleting the target would make every new shell report a missing file.
// Both spellings are cleared — a user who changed shells since setup has the
// other one still sitting there.
func clearShellEnvFile() ([]string, error) {
	dir := viper.GetString("config-directory")
	if dir == "" {
		return nil, nil
	}
	var cleared []string
	var clearErrors []error
	for _, name := range shellEnvFileNames {
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), "ORQ_API_KEY") {
			continue
		}
		body := "# Cleared by 'orq auth logout'. Run 'orq setup' to create a new key.\n"
		if err := writeSecretFile(path, []byte(body)); err != nil {
			clearErrors = append(clearErrors, fmt.Errorf("clear %s: %w", path, err))
			continue
		}
		cleared = append(cleared, path)
	}
	return cleared, errors.Join(clearErrors...)
}

// profileKeyLocation names where the in-force profile's API key is kept: the
// secure store bartolo moved it to, or credentials.json. Call after GetProfile.
func profileKeyLocation() string {
	name := bartolocli.ActiveProfileName()
	if store := strings.TrimSpace(bartolocli.Creds.GetStringMapString("profiles." + name)["api_key_store"]); store != "" {
		return store
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv(auth.CredentialStoreEnv)), "file") {
		return "credentials.json (" + auth.CredentialStoreEnv + "=file)"
	}
	return "credentials.json"
}

// savedKeyFellBack warns when saveAPIKeyProfile left the key in the 0600 file
// although nobody asked for that: bartolo falls back silently when no OS
// keychain takes it. Empty when the key is in a store, or the file was forced.
func savedKeyFellBack() string {
	if profileKeyLocation() != "credentials.json" {
		return ""
	}
	return "no OS keychain took the key, so it is in the 0600 credentials.json"
}

// storedAPIKeyProfile reports whether a bartolo profile in force holds a key.
func storedAPIKeyProfile() bool {
	key, _ := auth.ProfileAPIKey()
	return key != ""
}

// dotEnvOrigin names the dotenv file a variable was imported from, or "".
// Bartolo imports one only under $ORQ_DOTENV=1; with loading off a .env line is
// inert, so nothing here may claim the file supplied the key. Indirected for
// the tests, which cannot reach bartolo's origin map.
var dotEnvOrigin = bartolocli.DotEnvOrigin

// warnLingeringAPIKeys names the credentials logout cannot clear, or the next command silently authenticates again.
func warnLingeringAPIKeys() {
	for _, name := range APIKeyEnvVars {
		if file := dotEnvOrigin(name); file != "" {
			Warn("./%s still sets %s and $ORQ_DOTENV=1 loads it — remove that line to fully sign out", file, name)
		}
	}
	// explicitAPIKey is snapshotted before our PreRun injects a token.
	if explicitAPIKey {
		var exported []string
		for _, name := range APIKeyEnvVars {
			value := strings.TrimSpace(os.Getenv(name))
			if name == "ORQ_API_KEY" {
				value = UserEnvAPIKey()
			}
			if value == "" {
				continue
			}
			// A value bartolo imported from a dotenv file is warned about above, and 'unset' would not fix it.
			if dotEnvOrigin(name) != "" {
				continue
			}
			exported = append(exported, name)
		}
		// Name the variables actually set, not ORQ_API_KEY: a user whose key
		// lives in ORQ_TOKEN was told to unset a variable they never set, and
		// the next command authenticated again anyway.
		if len(exported) > 0 {
			Warn("still exported in this shell: %s — logout cannot unset shell variables; run: unset %s",
				strings.Join(exported, ", "), strings.Join(exported, " "))
		}
	}
	for _, spec := range agentRegistry() {
		if _, prov := wiredPath(spec.providerConfig, spec.providerPresent); prov {
			Warn("coding agents keep their orq config after logout — 'orq disconnect' removes it")
			return
		}
	}
}

// APIKeyEnvVars are the variables bartolo's apikey handler reads, in the order
// it reads them. One list: every place that has to answer "is a key set" or
// "keep the key away from here" gets the same answer.
var APIKeyEnvVars = []string{"ORQ_API_KEY", "ORQ_TOKEN", "ORQ_AUTHORIZATION"}

// envAPIKeySet reports only that a key is set, never which value.
func envAPIKeySet() bool {
	for _, name := range APIKeyEnvVars {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			return true
		}
	}
	return false
}

// ============================================================================
// Step 2 — API key
// ============================================================================

// resolveAPIKey returns the payload summary, the raw token the agents will use
// (minted or reused), and whether this run minted it. The last is separate
// because only a fresh key needs the verification retry window.
func resolveAPIKey(rep *reporter, client *auth.Client, state *authState, opts *setupOptions) (map[string]any, string, bool, error) {
	info := map[string]any{"created": false, "profile": setupResultProfile(opts)}

	if state.suppliedKey != "" {
		rep.ok("using the API key you passed")
		return info, "", false, nil
	}

	token, created, err := ensureDurableKey(rep, client, state, opts)
	if err != nil {
		return nil, "", false, err
	}
	info["created"] = created
	if token == "" {
		return info, "", false, nil
	}
	if _, err := writeShellEnvFile(rep, token); err != nil {
		// Not fatal: the key is saved, and the final screen still shows how to export it.
		rep.warn("could not write the shell env file: %v", err)
	} else {
		// The prompt is the point; naming the file we wrote is not.
		offerProfileSourceLine(rep, opts)
	}

	return info, token, created, nil
}

// ensureDurableKey reuses the saved workspace key or mints and persists a new
// one. Reuse is workspace-scoped: keys are minted per workspace, and minting
// per run orphaned every copy of the old one. An interactive setup may decline
// the mint, which returns an empty token.
func ensureDurableKey(rep *reporter, client *auth.Client, state *authState, opts *setupOptions) (token string, created bool, err error) {
	token, tokenWS := savedAPIKey()
	active := activeWorkspaceKey(state.session)
	switch {
	case token == "":
		// nothing saved — fall through to mint
	case keyWorkspaceMismatch(tokenWS, active):
		rep.info("creating a key for workspace %s", active)
		token = ""
	case keyProjectMismatch(savedKeyProject(), state.projectID),
		state.replaceUnscopedKey && savedKeyProject() == "" && state.projectID != "":
		// One key per project: reusing another project's key would leave the
		// agents authenticated against a project the user just left.
		rep.info("creating a key for this project")
		token = ""
	case gatewayKeyDueForRenewal(time.Now()):
		// The superseded key is left alive until its own expiry: that overlap is
		// what keeps an agent config working until this run rewrites it.
		rep.info("saved key expires soon — creating its replacement; run 'orq connect' to rewire the agents")
		token = ""
	default:
		rep.ok("using your saved key")
		if !checkSavedKey(rep, client, state, opts, token) {
			token = ""
		}
	}
	if token != "" {
		return token, false, nil
	}
	if state.skipDurableKey {
		return "", false, nil
	}
	// Before the prompt: an API-key profile in force refuses the save
	// (saveGatewayKeyProfile), and a minted key nothing records stays live on the
	// platform. Asking first would have the user say yes to a key they cannot get.
	// Not higher: a working profile key is reused and returns above.
	if profileInForce() {
		return "", false, profileInForceError("create a gateway key")
	}
	// Also before the prompt, for the same reason. `orq connect` builds a state
	// with no session, yet the key still lands on the login on disk. With none, a
	// minted key could not be saved and would stay live on the platform with
	// nothing pointing at it.
	login := state.session
	if login == nil {
		if login, err = auth.ReadSession(); err != nil {
			return "", false, err
		}
		if login == nil {
			return "", false, errNoLoginForGatewayKey
		}
	}
	if opts.interactive && !opts.confirm("Create a workspace API key now?", true) {
		rep.ok("skipped creating an API key")
		return "", false, nil
	}

	// Plain ASCII: the dashboard echoes the name back and we do not know its validation rules.
	hostname, _ := os.Hostname()
	hostname = strings.TrimSuffix(hostname, ".local")
	if hostname == "" {
		hostname = "unknown-host"
	}
	// Purpose before hostname: the dashboard lists every restricted key as
	// "Restricted" without saying restricted to what, and sanitizeKeyName
	// truncates from the right, so a trailing purpose is what a long corporate
	// hostname would eat.
	keyName := sanitizeKeyName("orq-cli " + capGateway + " " + hostname)

	// Without a user id the API mints against a service account, which only admins may create.
	userID := ""
	if state.session != nil && state.session.User != nil {
		userID = state.session.User.ID
	}
	expiresAt := time.Now().Add(gatewayKeyLifetime)
	req, err := auth.NewAPIKeyRequest(keyName, auth.GatewayAccess(), expiresAt, auth.WithUser(userID), auth.WithProject(state.projectID))
	if err != nil {
		return "", false, err
	}
	minted, keyID, scopedToProject, err := client.CreateAPIKey(state.bearer, req)
	if err != nil {
		return "", false, err
	}
	// The API returns the raw token and its id once: persist before anything else can fail.
	if err := saveGatewayKeyProfile(login, minted, keyID, expiresAt, active, state.projectID); err != nil {
		return "", false, fmt.Errorf("created a key but could not save it: %w", err)
	}
	if scopedToProject {
		// Say what it is scoped to, because the dashboard lists it only as
		// "Restricted", and because a key that cannot see the rest of the
		// workspace is a surprise worth naming once.
		rep.info("the key is scoped to this project; it routes model calls for the coding agents and reaches nothing else")
	}
	rep.ok("gateway key created — expires in %d days", int(gatewayKeyLifetime.Hours()/24))
	return minted, true, nil
}

func sanitizeKeyName(name string) string {
	var b strings.Builder
	lastSpace := false
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
			lastSpace = false
		case r == ' ' || r == '\t':
			if !lastSpace && b.Len() > 0 {
				b.WriteRune(' ')
				lastSpace = true
			}
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > 64 {
		out = strings.TrimSpace(out[:64])
	}
	if out == "" {
		out = "orq-cli"
	}
	return out
}

func maskToken(token string) string {
	// An empty token must not render as a plausible-looking key: this is what
	// `whoami` prints, and a profile with no api_key is a real state.
	if token == "" {
		return ""
	}
	if len(token) <= 12 {
		return "sk-orq-…"
	}
	return token[:12] + "…"
}

// ============================================================================
// Gateway readiness helpers
// ============================================================================

const (
	modelsPath    = "/router/models"
	providersPath = "/router/providers"
	creditsPath   = "/admin/credits"
	// gatewayIntroPath needs no workspace key, so it doubles as the keyless answer.
	gatewayIntroPath = "/docs/ai-gateway/get-started/introduction"
)

// sessionWorkspaceToken returns a workspace-scoped session token, preferring the one already in memory.
func sessionWorkspaceToken(client *auth.Client, state *authState) string {
	// Without this, an --api-key run would refresh whatever session is on disk and read the wrong workspace.
	if state == nil || state.session == nil {
		return ""
	}
	if token := storedWorkspaceToken(state.session); token != "" {
		return token
	}
	// A refresh persists a new session: fine mid-setup, wrong from doctor, so it lives at the call site.
	active, err := client.GetActiveWorkspaceAccessToken()
	if err != nil || active == nil {
		return ""
	}
	return active.AccessToken
}

// storedWorkspaceToken returns a session's unexpired token for its active
// workspace. No network, no refresh, no writes.
//
// The cache is keyed on (workspace, project) — auth.Client.tokenKey files a
// project-scoped token under "<workspace>#<project>" — so the bare workspace
// key alone found nothing whenever a project was selected, and every caller
// silently fell back to treating the session as having no token. The active
// project's entry is preferred; the unscoped entry is the fallback, which is
// what a session written before project scoping carries.
func storedWorkspaceToken(session *auth.Session) string {
	if session == nil || session.ActiveWorkspaceKey == nil {
		return ""
	}
	active := strings.TrimSpace(*session.ActiveWorkspaceKey)
	if active == "" {
		return ""
	}
	// The project-scoped entry first, the bare workspace entry as the fallback
	// a pre-project session (or an unscoped one) still writes.
	cacheKeys := []string{active}
	if project := strings.TrimSpace(session.ActiveProjectID); project != "" {
		cacheKeys = []string{auth.TokenCacheKey(active, project), active}
	}
	for _, cacheKey := range cacheKeys {
		tok, ok := session.WorkspaceTokens[cacheKey]
		if ok && tok.Token != "" && !isTokenExpired(tok.ExpiresAt) {
			return tok.Token
		}
	}
	return ""
}

// Warn rather than note: notes are suppressed under --no-input.
func reportGatewayReadiness(rep *reporter, state *authState, opts *setupOptions, count int) {
	if count > 0 {
		// The per-agent line already carries the count; saying it twice is noise.
		return
	}
	models := workspaceLink(state, modelsPath)
	rep.warn("no models enabled for this workspace")
	if models != "" {
		rep.warn("    Enable models   %s", models)
	}
	rep.warn("    How it works    %s", docsURL+gatewayIntroPath)

	// Offered for zero models only. That state leaves nothing callable, so the
	// page is worth the interruption; a zero balance may block nothing at all,
	// and stopping every run to ask about it was the cost of not knowing.
	if models == "" || opts.noInput || !opts.confirm("Open the models page now?", true) {
		return
	}
	if !openBrowserFn(models) {
		rep.info("could not open a browser, the URL above is the one to visit")
	}
}

// listEnabledModels returns the enabled-model count, retrying because a freshly created key is not live yet.
func listEnabledModels(client *auth.Client, state *authState) (int, error) {
	var models []auth.RouterModel
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		if models, err = client.ListModels(state.bearer); err == nil {
			break
		}
	}
	if err != nil {
		return 0, err
	}
	// m.Enabled, not is_active: is_active covers the whole catalogue and reported hundreds of models on a workspace with no provider connected.
	enabled := 0
	for _, m := range models {
		if auth.UsableForCodingAgent(m) {
			enabled++
		}
	}
	return enabled, nil
}

// Dashboard paths must be prefixed with the workspace key; unprefixed ones 404. Keyless runs get the docs page.
func workspaceURL(state *authState, path string) string {
	if u := workspaceLink(state, path); u != "" {
		return u
	}
	apiBase := ""
	if state != nil {
		apiBase = state.apiBase
	}
	return dashboardURL(apiBase, "", path)
}

// dashboardURL is the one place a settings link is built.
func dashboardURL(apiBase, workspaceKey, path string) string {
	base := webBaseFor(apiBase)
	if base == "" || workspaceKey == "" {
		return docsURL + gatewayIntroPath
	}
	return base + "/" + workspaceKey + path
}

// workspaceLink is workspaceURL without the docs fallback: "" when there is no dashboard URL or key, so callers with several links omit what they cannot build.
func workspaceLink(state *authState, path string) string {
	key := ""
	apiBase := ""
	if state != nil {
		apiBase = state.apiBase
		if state.session != nil && state.session.ActiveWorkspaceKey != nil {
			key = *state.session.ActiveWorkspaceKey
		}
	}
	if webBaseFor(apiBase) == "" || key == "" {
		return ""
	}
	return dashboardURL(apiBase, key, path)
}

// ============================================================================
// Step 3 — coding agents
// ============================================================================

func instrumentAgents(rep *reporter, client *auth.Client, state *authState, opts *setupOptions) ([]agentResult, error) {
	selected := opts.agents
	skillDirs := map[string]string{}

	if len(selected) > 0 && hasCap(opts.caps, capSkills) {
		opts.skillsInstalled = false
		scope := skillsWriteScope(opts)
		conflicts, err := skills.Conflicts(selected, scope)
		if err != nil {
			return nil, fmt.Errorf("checking existing skills: %w", err)
		}
		overwrite := len(conflicts) > 0 && opts.confirm(
			fmt.Sprintf("%d existing skill%s detected. Overwrite %s with the versions bundled with orq?",
				len(conflicts), plural(len(conflicts), "", "s"), plural(len(conflicts), "it", "them")), false)
		var res *skills.Result
		if overwrite {
			res, err = skills.InstallReplacing(selected, scope, conflicts)
		} else {
			res, err = skills.Install(selected, scope)
		}
		if err != nil {
			// Connect's only job for this capability is the thing that just
			// failed, so it is fatal here. launch degrades instead.
			return nil, fmt.Errorf("installing skills: %w", err)
		}
		opts.skillsInstalled = len(res.Added) > 0
		targets := skillTargetsFor(selected, scope)
		if !opts.finalScreen {
			for _, target := range targets {
				rep.ok("%-8s %-9s %s", target.Agent, capSkills, tilde(target.Dir))
			}
		}
		for _, path := range res.Skipped {
			rep.warn("%-8s %-9s %s already exists and is not ours — left alone", "", capSkills, tilde(path))
		}
		if scope == skills.ScopeLocal {
			reportLocalSkillsNotes(rep, selected, targets)
		}
		// Resolved one agent at a time on purpose: a shared-directory reader
		// has no Target.Agent of its own, so the combined list cannot say
		// which agent a shared directory belongs to.
		for _, id := range selected {
			for _, t := range skillTargetsFor([]string{id}, scope) {
				skillDirs[id] = t.Dir
			}
		}
	}

	if len(selected) == 0 || opts.noGateway {
		// A skills-only run still wired something. Returning nil here is what
		// left the final screen with nothing to report but a gateway snippet.
		results := make([]agentResult, 0, len(skillDirs))
		for _, id := range selected {
			if dir, ok := skillDirs[id]; ok {
				results = append(results, agentResult{Agent: id, Skills: dir})
			}
		}
		return results, nil
	}

	if !opts.noGateway {
		if count, err := listEnabledModels(client, state); err != nil {
			rep.warn("could not list gateway models: %v", err)
		} else {
			state.enabledModels, state.enabledModelsCounted = count, true
			reportGatewayReadiness(rep, state, opts, count)
		}
	}

	results := make([]agentResult, 0, len(selected))

	for _, id := range selected {
		spec, ok := lookupAgent(id)
		if !ok {
			rep.fail("%s is not a supported agent (%s)", id, strings.Join(agentIDs(), ", "))
			results = append(results, agentResult{Agent: id, Error: "unsupported agent"})
			continue
		}
		res := agentResult{Agent: id, Skills: skillDirs[id]}

		switch {
		case spec.writeProvider == nil:
			// Saying nothing would read as a successful wire that never happened.
			rep.info("%-8s no gateway provider config for this agent — nothing to configure", id)
		case gatewayOptedOut(spec, opts):
			rep.info("%s", gatewayOptInNote(id))
		default:
			writeAgentProvider(rep, client, state, opts, spec, &res)
		}

		reportAgent(rep, spec, res, opts)
		results = append(results, res)
	}
	return results, nil
}

// skillTargetsFor is the reporting view of skills.Targets: resolution failures
// are already fatal in Install, so a second failure here is not worth a second
// error path.
func skillTargetsFor(agents []string, scope skills.Scope) []skills.Target {
	targets, err := skills.Targets(agents, scope)
	if err != nil {
		return nil
	}
	return targets
}

// reportLocalSkillsNotes is what a local install has to say and the global
// one does not: the directories are untracked files in the repo, kimi reads
// project skills from the repository root only, and pi loads them only for a
// trusted project. Each line prints only when it applies.
func reportLocalSkillsNotes(rep *reporter, agents []string, targets []skills.Target) {
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	root, inRepo := skills.RepoRoot(cwd)
	if inRepo && !skills.SameDir(root, cwd) && slices.Contains(agents, "kimi") {
		rep.warn("--local writes into %s, but the repository root is %s; kimi reads project skills from the root only", tilde(cwd), tilde(root))
	}
	if inRepo {
		var rels []string
		for _, t := range targets {
			if rel, err := filepath.Rel(cwd, t.Dir); err == nil {
				rels = append(rels, filepath.ToSlash(rel)+"/")
			}
		}
		if runtime.GOOS == "windows" {
			// Copy mode: real directories, and a committed one pins a
			// generation the CLI later expects to own.
			rep.info("add %s to .gitignore — orq manages these copies and replaces them on update", strings.Join(rels, " and "))
		} else {
			rep.info("add %s to .gitignore — the links point into ~/.orq and mean nothing to anyone else", strings.Join(rels, " and "))
		}
	}
	if slices.Contains(agents, "pi") {
		rep.info("%-8s %-9s pi loads project skills only for a trusted project — approve it in pi once", "pi", capSkills)
	}
}

// writeAgentProvider registers orq as a model provider for one agent, recording
// the outcome on res: an error only where the user consented to a wire that
// then failed, so the exit code and the JSON agree with the terminal.
func writeAgentProvider(rep *reporter, client *auth.Client, state *authState, opts *setupOptions, spec agentSpec, res *agentResult) {
	id := spec.ID
	path, perr := spec.providerConfig(false)
	switch {
	case perr != nil:
		rep.fail("%-8s provider  %v", id, perr)
		res.Error = perr.Error()
	case path == "":
		// No resolver returns ("", nil) today; silence here would read as success for a wire that never happened.
		rep.fail("%-8s provider  no config path for this agent", id)
		res.Error = "provider config path resolved empty"
	case !state.durableBearer():
		// Declining the mint is a choice, not an error. Same two states as the
		// empty-catalogue arm below: an earlier run's block still wires the
		// agent, an absent one leaves it unwired.
		rep.warn("%-8s provider  skipped: no durable API key to wire — re-run 'orq setup' to mint one", id)
		if spec.providerPresent == nil || !spec.providerPresent(path) {
			res.Skipped = "no durable API key"
		}
	default:
		models, merr := codingModels(rep, client, state)
		switch {
		case merr != nil:
			// An unreadable catalogue is a failed wire, not an empty workspace.
			rep.fail("%-8s provider  %v", id, merr)
			res.Error = merr.Error()
		case len(models) == 0:
			// Every writer clears its own keys before emitting, so writing an empty catalogue would delete a working provider block from an earlier run.
			// Say which of the two states this is: an earlier run's block still wires the agent, an absent one leaves it unwired.
			if spec.providerPresent != nil && spec.providerPresent(path) {
				rep.warn("%-8s no models to offer; kept the configuration already on this machine", id)
			} else {
				rep.warn("%-8s no models to offer; nothing written", id)
				res.Skipped = "no models to offer"
			}
		default:
			// Must match the [models."<key>"] form the writer emits: the full provider/model ref.
			defaultModel := ""
			if best, ok := defaultCodingModel(rep, client, state); ok {
				defaultModel = best.Ref()
			}
			// An empty defaultModel is fine: codex omits the model key, kimi omits default_model.
			writeProvider := spec.writeProvider
			// A run that never asked about the gateway keeps the billing mode
			// on disk rather than quietly moving a subscription to the workspace.
			keepSubscription := !opts.gatewayExplicit && spec.providerSubscription != nil && spec.providerSubscription(path)
			if opts.subscription || keepSubscription {
				if spec.writeSubscriptionProvider != nil {
					writeProvider = spec.writeSubscriptionProvider
				} else {
					rep.warn("%-8s provider  --subscription only applies to agents with a supported subscription (%s); this agent bills to the orq workspace", id, subscriptionAgentList())
				}
			}
			written, werr := writeProvider(path, client.RouterBaseURL(), state.bearer, models, defaultModel)
			if werr != nil {
				// A consented wire that failed must reach the exit code and the JSON.
				rep.fail("%-8s provider  %v", id, werr)
				res.Error = werr.Error()
			} else {
				res.Provider = path
				res.ModelCount = written
				// Record keeping, not the wire itself: the config is already on
				// disk, so a failure here is a warning, never res.Error.
				if err := recordAgentWiring(id, wiredWorkspace(state), savedGatewayKeyID()); err != nil {
					rep.warn("%-8s provider  wired, but could not record the workspace: %v", id, err)
				}
			}
		}
	}
}

func pluralModels(n int) string {
	if n == 1 {
		return "model"
	}
	return "models"
}

func reportAgent(rep *reporter, spec agentSpec, res agentResult, opts *setupOptions) {
	if res.Provider == "" || opts.finalScreen {
		return
	}
	// orq is the subject, the agent the object: "kimi  gateway" read as though
	// kimi supplied the gateway. The name matches the one the agent shows in its
	// own model list, so there is one name for one thing.
	line := launch.ProviderDisplayName + " configured for " + spec.ID
	// codex's profile names one default and takes its list from elsewhere, so only claim a count when there is one.
	if n := res.ModelCount; n > 0 {
		line += fmt.Sprintf("  (%d %s available)", n, pluralModels(n))
	}
	rep.ok("%s", line)
}

var cachedCodingModels []auth.RouterModel
var codingModelsFetched bool

// codingModels fetches the gateway catalogue once per run: the enabled chat models with function calling, the same pool 'orq launch' writes.
// The error is returned, not swallowed into an empty slice: a fetch that failed and a workspace with nothing enabled are different facts, and
// reporting the first as the second told users to go enable models in a workspace that already had them, then exited 0 having wired nothing.
func codingModels(rep *reporter, client *auth.Client, state *authState) ([]auth.RouterModel, error) {
	if codingModelsFetched {
		return cachedCodingModels, nil
	}

	all, err := client.ListModels(state.bearer)
	if err != nil {
		// Not memoized: one transient failure would otherwise poison every later agent in the loop.
		return nil, fmt.Errorf("could not list gateway models: %w", err)
	}
	codingModelsFetched = true
	for _, m := range all {
		if auth.UsableForCodingAgent(m) {
			cachedCodingModels = append(cachedCodingModels, m)
		}
	}
	return cachedCodingModels, nil
}

// defaultCodingModel picks by preference order, then anything enabled. No probe: it would bill a completion, and a tools-less probe passed models that later failed.
func defaultCodingModel(rep *reporter, client *auth.Client, state *authState) (auth.RouterModel, bool) {
	models, err := codingModels(rep, client, state)
	if err != nil || len(models) == 0 {
		return auth.RouterModel{}, false
	}

	for _, group := range auth.CandidateCodingModels(models, preferredCodingModels) {
		if len(group) > 0 {
			return group[0], true
		}
	}
	// No preferred family, but anything callable beats reporting none: on false
	// the caller leaves defaultModel empty, writers omit the key, and the agent
	// falls back to a bundled id the gateway cannot address.
	return models[0], true
}

// promptForAgents offers agents that can receive one of the available
// capabilities. The setup wizard asks this before functionality, so it cannot
// filter from the user's not-yet-selected capability set. Filtering on
// writeProvider alone — which it used to do —
// hid claude, the one agent with no gateway provider config and the most common
// MCP agent there is, from every picker; agentReceives is the same question
// agentsToConnect asks for the bare-connect path.
func promptForAgents(rep *reporter, caps []string) ([]string, error) {
	registry := agentRegistry()
	options := make([]string, 0, len(registry))
	byOption := map[string]string{}
	defaults := []string{}

	detected := []string{}
	for _, spec := range registry {
		if !agentReceives(spec, caps) {
			continue
		}
		label := fmt.Sprintf("%-9s %s", spec.ID, spec.Label)
		options = append(options, label)
		byOption[label] = spec.ID
		if spec.detect != nil && spec.detect() {
			defaults = append(defaults, label)
			detected = append(detected, spec.Label)
		}
	}
	if len(detected) > 0 {
		rep.note("Detected: %s", strings.Join(detected, ", "))
	}

	var chosen []string
	if err := survey.AskOne(&survey.MultiSelect{
		Message: "Instrument which agents?",
		Options: options,
		Default: defaults,
	}, &chosen, promptStdio()); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(chosen))
	for _, label := range chosen {
		ids = append(ids, byOption[label])
	}
	return ids, nil
}

// defaultCapabilities is what a bare `orq setup` connects: everything that is
// built, which is exactly what availableCapabilities means, so the two are one
// list rather than two that can drift.
func defaultCapabilities() []string {
	return availableCapabilities()
}

// resolveCapabilities decides what this run connects. An explicit --capability
// flag wins, a non-interactive run (or --yes) takes the defaults, and an
// interactive one asks.
func resolveCapabilities(rep *reporter, opts *setupOptions, agents []string) ([]string, error) {
	if len(opts.caps) > 0 {
		// Validated at the entry point (runSetup), against the same grammar
		// `orq connect` enforces.
		opts.gatewayExplicit = hasCap(opts.caps, capGateway) || opts.subscription
		return opts.caps, nil
	}
	if opts.noInput || opts.yes {
		opts.gatewayExplicit = opts.subscription
		return defaultCapabilities(), nil
	}
	return promptConnectCapabilities(rep, opts, agents)
}

// capabilityLabels is the one-line description the picker shows per capability.
// Its own function so a capability that reaches availableCapabilities without a
// label here is a test failure rather than a blank row in the picker.
//
// mcp names the login because the entry carries no credential: the agent
// authenticates to the server itself, and a user who expects the wire to be
// finished when setup exits would otherwise meet that step unannounced.
func capabilityLabels() map[string]string {
	return map[string]string{
		capGateway: fmt.Sprintf("%-9s route the agent's model calls through orq", capGateway),
		capCapture: fmt.Sprintf("%-9s capture the agent's sessions as orq threads", capCapture),
		capSkills:  fmt.Sprintf("%-9s install the orq skills so the agent knows how to use orq", capSkills),
		capMCP:     fmt.Sprintf("%-9s give the agent orq's MCP tools (the agent logs in itself)", capMCP),
	}
}

// resolveScope settles where the scope-capable capabilities write, before
// anything writes. A named flag is the answer, --yes and --no-input take the
// default, and only an otherwise-interactive run asks.
//
// Global is the default because every other artifact `orq setup` writes is
// machine-global, and install.sh runs setup non-interactively from wherever the
// user happens to be — a local default would give that one directory MCP tools
// and no other, silently. There is no inference: the working directory never
// decides this, only the prompt or the flag.
func resolveScope(rep *reporter, opts *setupOptions, caps []string) error {
	if opts.scope != scopeUnset || opts.noInput || opts.yes {
		return nil
	}
	if !scopeMatters(caps) {
		return nil
	}
	global, err := promptForScope(caps)
	if err != nil {
		return err
	}
	if global {
		opts.scope = scopeGlobal
	} else {
		opts.scope = scopeLocal
	}
	// The same refusal a typed --local gets: a project scope answered from a
	// directory that is not a project writes a file the agent never reads.
	return checkScopeFlags(rep, opts, caps)
}

// scopeMatters answers "would either answer change what this run writes?".
// Skills: any detected agent that receives them has two places to put them.
// MCP: only an agent with two config paths does. Anyone else is asked a
// question whose answer nothing consults.
func scopeMatters(caps []string) bool {
	for _, spec := range agentRegistry() {
		if !spec.detect() {
			continue
		}
		if hasCap(caps, capSkills) && skills.Receives(spec.ID) {
			return true
		}
		if hasCap(caps, capMCP) && spec.writeMCP != nil && mcpScopeAware(spec) {
			return true
		}
	}
	return false
}

// scopePrompt names only the capabilities this run writes: a skills-only run
// asked about "the MCP entry" is told something it did not ask for.
func scopePrompt(caps []string) string {
	var what []string
	if hasCap(caps, capMCP) {
		what = append(what, "the MCP entry")
	}
	if hasCap(caps, capSkills) {
		what = append(what, "skills")
	}
	return fmt.Sprintf("Where should %s go?", strings.Join(what, " and "))
}

// promptForScope is one question for every scope-capable capability rather than
// one each: the answer is the same kind of answer, and asking twice in a
// four-question wizard buys nothing. Global leads because it is the default.
func promptForScope(caps []string) (bool, error) {
	globalOption := fmt.Sprintf("%-9s every project on this machine", "global")
	localOption := fmt.Sprintf("%-9s this project only", "local")

	var chosen string
	if err := survey.AskOne(&survey.Select{
		Message: scopePrompt(caps),
		Options: []string{globalOption, localOption},
		Default: globalOption,
	}, &chosen, promptStdio()); err != nil {
		return false, err
	}
	return chosen == globalOption, nil
}

// ============================================================================
// Verification and the final screen
// ============================================================================

// verifySetup makes one authenticated call with the new credentials. Not whoami: an --api-key run has no session and whoami would report "not logged in".
func verifySetup(rep *reporter, client *auth.Client, state *authState, opts *setupOptions, mintedThisRun bool) bool {
	var err error
	if mintedThisRun {
		// Minted in the active workspace, which the mint already recorded, so
		// there is no mismatch to look for; and a project-scoped key is refused
		// workspace-settings. A freshly minted key is not accepted for a second
		// or two; without the retry a working setup reports as broken.
		for attempt := 0; attempt < 4; attempt++ {
			if attempt > 0 {
				time.Sleep(time.Duration(attempt) * time.Second)
			}
			if _, err = client.ListProjects(state.bearer); err == nil {
				return true
			}
		}
		if auth.Unauthorized(err) || auth.Forbidden(err) || auth.NotFound(err) {
			rep.fail("api key rejected  %s: %v", client.URLs.APIBaseURL, err)
			diagnoseRejectedKey(rep, client, state)
		} else {
			rep.fail("api unreachable  %s: %v", client.URLs.APIBaseURL, err)
		}
		return false
	}
	// workspace-settings over projects: same reachability signal, and it names
	// the workspace the credential actually belongs to.
	keyWS, err := client.KeyWorkspace(state.bearer)
	if err == nil {
		return reconcileKeyWorkspace(rep, client, state, opts, state.bearer, keyWS, false)
	}
	if auth.Unauthorized(err) {
		// 401 is a revoked key, not a workspace mismatch: a key from another
		// workspace answers 200 and is handled by reconcileKeyWorkspace above.
		rep.fail("api key rejected  %s: %v", client.URLs.APIBaseURL, err)
		diagnoseRejectedKey(rep, client, state)
		return false
	}
	if auth.Forbidden(err) || auth.NotFound(err) {
		// The route did not answer for this credential: a self-hosted base
		// without it, or a key type it does not serve. That says nothing about
		// whether the setup works, so prove it rather than assume either way.
		// This is the call verification used before workspace-settings replaced
		// it. "verified" is a machine contract; it must never be a guess.
		if _, perr := client.ListProjects(state.bearer); perr == nil {
			if !(auth.Forbidden(err) && recordedInActiveWorkspace(state, state.bearer)) {
				rep.warn("could not confirm the key's workspace: %v", err)
			}
			return true
		}
		rep.fail("api key rejected  %s: %v", client.URLs.APIBaseURL, err)
		diagnoseRejectedKey(rep, client, state)
		return false
	}
	rep.fail("api unreachable  %s: %v", client.URLs.APIBaseURL, err)
	return false
}

// diagnoseRejectedKey says why the key was refused, using the session token: a
// gateway key cannot read its own record, and the workspace-scoped route 404s
// for a key belonging to another workspace, which is the answer we want.
// Best effort — every path here is already reporting a failure.
func diagnoseRejectedKey(rep *reporter, client *auth.Client, state *authState) {
	if state.sessionBearer == "" {
		return
	}
	keyID := savedGatewayKeyID()
	if keyID == "" {
		keyID = auth.InspectToken(state.bearer).KeyID
	}
	if keyID == "" {
		// A project-scoped key carries no key_id claim at all, so the only way
		// back to its record is the masked token the list endpoint returns.
		keyID = client.KeyIDByToken(state.sessionBearer, state.bearer)
	}
	if keyID == "" {
		return
	}
	rec, err := client.GetAPIKey(state.sessionBearer, keyID)
	if auth.NotFound(err) {
		// The route is workspace-scoped, so 404 covers both "revoked" and "lives
		// in another workspace" — measured, a key deleted from this workspace and
		// a key that was never in it are the same 404. Name both; claiming either
		// one sends half the users down the wrong remedy.
		//
		// info, not note: note() is suppressed under --no-input, which is exactly
		// the run whose only output is the failure line this explains.
		rep.info("key %s was revoked, or belongs to a workspace other than %s — delete it from credentials.json to mint a new one",
			keyID, activeWorkspaceKey(state.session))
		return
	}
	if err != nil {
		return
	}
	if len(rec.Projects) > 0 {
		rep.info("key %s is scoped to project(s) %s", keyID, strings.Join(rec.Projects, ", "))
		return
	}
	if rec.Active != nil && !*rec.Active {
		rep.info("key %s is in this workspace but inactive", keyID)
	}
}

// checkSavedKey settles the reused key here, at the step that decides to reuse
// it, rather than at the verification call three steps later: by then the key
// is written into every agent config and the shell env file. One request, the
// same one verifySetup makes. Returns false when the key must not be reused,
// which falls through to minting a replacement.
func checkSavedKey(rep *reporter, client *auth.Client, state *authState, opts *setupOptions, token string) bool {
	keyWS, err := client.KeyWorkspace(token)
	if auth.Unauthorized(err) {
		return reconcileRejectedSavedKey(rep, state, opts)
	}
	if err != nil {
		// Anything short of a 401 leaves the key in place. A blip, a 5xx, a 404
		// on a self-hosted base without the route, or a 403 from a key type the
		// route does not serve are all "could not tell", and re-minting over any
		// of them orphans a working key. Say so: "✓ using your saved key" has
		// already printed, and unannounced this reads as a check that passed.
		if !(auth.Forbidden(err) && recordedInActiveWorkspace(state, token)) {
			rep.warn("could not confirm the saved key's workspace: %v — reusing it", err)
		}
		return true
	}
	return reconcileKeyWorkspace(rep, client, state, opts, token, keyWS, true)
}

// recordedInActiveWorkspace reports whether token is the saved key and was
// recorded, at mint, against the active workspace. A project-scoped key is
// refused workspace-settings (403), and for such a key that record is the answer.
func recordedInActiveWorkspace(state *authState, token string) bool {
	saved, ws := savedAPIKey()
	return token != "" && token == saved && ws != "" && ws == activeWorkspaceKey(state.session)
}

// reconcileRejectedSavedKey handles a saved key the API answered 401 to.
//
// That is a revoked or unknown key, and nothing else: measured against the live
// API, a key belonging to a different workspace gets a 200 from
// /v2/workspace-settings naming that workspace, so it never reaches here. The
// server's wording ("API key is not valid for this workspace") invites the
// opposite reading, which is why this says so — an earlier version offered to
// switch workspace and reuse the key, and a switch cannot revive a key the
// server has no record of.
//
// So the only choice worth offering is replace-or-keep. Never replace silently:
// bare setup mints without a prompt, but discarding a credential the user may
// have wired somewhere else is an exceptional, destructive transition.
func reconcileRejectedSavedKey(rep *reporter, state *authState, opts *setupOptions) bool {
	// Under an API-key profile there is no replacement to offer: ensureDurableKey
	// refuses the mint because the save would fail. Asking here would have the
	// user say yes to a key they cannot get.
	if profileInForce() {
		rep.warn("the profile's API key was rejected: it has been revoked or deleted")
		return false
	}
	_, savedWS := savedAPIKey()
	active := activeWorkspaceKey(state.session)
	where := active
	if where == "" {
		where = savedWS
	}
	prompt := "Saved key was rejected — it has been revoked or deleted. Create a new gateway key?"
	if where != "" {
		prompt = fmt.Sprintf("Saved key was rejected for workspace %s — it has been revoked or deleted. Create a new gateway key?", where)
	}
	if !opts.confirm(prompt, true) {
		state.skipDurableKey = true
		rep.info("kept the rejected saved key; no gateway key was created")
		return false
	}
	rep.info("saved key was rejected — creating a new key for %s", where)
	return false
}

// reconcileKeyWorkspace compares the workspace the API says the key belongs to
// against the one the user is logged in to and, on a mismatch, offers to move
// the login to the key's workspace. The local guard cannot see this case:
// profile["workspace"] is blank for keys minted before that field existed and
// for every --api-key run, and either side unknown means no mismatch.
// Only internal staff have a second workspace to be in the wrong one of.
// mayMint distinguishes the two call sites: step 2 falls through to minting a
// replacement, verification is the end of the run and creates nothing. Sharing
// one message told a user whose verification just failed that a key was being
// created for them, and said it with note(), which --no-input suppresses — so a
// CI run got "verified": false and not one line explaining why.
func reconcileKeyWorkspace(rep *reporter, client *auth.Client, state *authState, opts *setupOptions, probed, keyWS string, mayMint bool) bool {
	active := activeWorkspaceKey(state.session)
	if !keyWorkspaceMismatch(keyWS, active) {
		recordKeyWorkspace(rep, probed, keyWS)
		return true
	}
	if opts.confirmPersistent(fmt.Sprintf("Saved key is for workspace %s, you are in %s. Switch to %s?", keyWS, active, keyWS)) {
		updated, err := client.UseWorkspace(keyWS)
		if err != nil {
			rep.warn("could not switch to workspace %s: %v", keyWS, err)
			return false
		}
		state.session = updated
		// UseWorkspace cleared the session's project, since it belonged to the
		// workspace we just left. This copy has to go with it, or a later mint
		// would scope the key to a project of the previous workspace.
		state.projectID = ""
		recordKeyWorkspace(rep, probed, keyWS)
		rep.ok("switched to workspace %s", keyWS)
		return true
	}
	if mayMint {
		// info, not note: note is dropped by the quiet reporter, so --no-input
		// replaced the saved key with nothing on stderr explaining it.
		rep.info("key is for workspace %s — creating one for %s", keyWS, active)
	} else {
		rep.fail("api key belongs to workspace %s, this login is %s", keyWS, active)
	}
	return false
}

// recordKeyWorkspace persists the workspace the API just named for the saved
// key. Without it this check is a per-run diagnostic: profiles.<p>.workspace
// stays blank for every key minted before the field existed and for every
// --api-key run, so keyWorkspaceMismatch keeps reporting "no mismatch" and
// `orq connect`, `orq launch` and `orq doctor` stay blind to the very drift
// this function just resolved. It also stops the next run repeating the call.
//
// probed is the credential the workspace was resolved for, and it must be the
// saved key. Verification runs with the session token whenever no durable key
// was resolved (a declined mint, or --api-key), and recording the session's
// workspace beside a key that belongs elsewhere writes a match that is false,
// which is the drift this check exists to catch.
func recordKeyWorkspace(rep *reporter, probed, keyWS string) {
	// Creds nil is not an error here: bartolo's GetProfile dereferences the
	// global without a guard, and this is a best-effort backfill, not the
	// credential itself. ProfileServer guards the same way.
	if keyWS == "" || probed == "" || bartolocli.Creds == nil || profileInForce() {
		return
	}
	saved, recorded := savedAPIKey()
	if probed != saved || recorded == keyWS {
		return
	}
	session := gatewaySession()
	if session == nil {
		return
	}
	if err := auth.UpdateSession(session, func(current *auth.Session) { current.GatewayWorkspace = keyWS }); err != nil {
		// Not fatal: the key itself is fine, this only re-arms the local guard.
		rep.warn("could not record the key's workspace: %v", err)
	}
}

// webBaseURL is the dashboard origin, "" when self-hosted without ORQ_WEB_BASE_URL.
// webBaseFor derives the dashboard host, shared with doctor.
func webBaseFor(apiBase string) string {
	webBase := strings.TrimRight(os.Getenv("ORQ_WEB_BASE_URL"), "/")
	if webBase == "" && auth.IsHostedAPIBase(apiBase) {
		webBase = defaultWebBaseURL
	}
	return webBase
}

func buildLinks(state *authState) map[string]string {
	links := map[string]string{"docs": docsURL}
	apiBase := ""
	if state != nil {
		apiBase = state.apiBase
	}
	webBase := webBaseFor(apiBase)
	if webBase != "" && state.session != nil && state.session.ActiveWorkspaceKey != nil {
		links["workspace"] = webBase + "/" + *state.session.ActiveWorkspaceKey
	}
	// Outside the guard: workspaceURL degrades to the docs page, and keyless runs printed blank URLs when these sat inside it.
	links["models"] = workspaceURL(state, modelsPath)
	links["providers"] = workspaceURL(state, providersPath)
	links["credits"] = workspaceURL(state, creditsPath)
	return links
}

func printFinalScreen(rep *reporter, agents []agentResult, links map[string]string, verified bool, opts *setupOptions) {
	if opts.noInput {
		return
	}
	w := rep.w
	fmt.Fprintln(w)
	// The verdict and the agent names sit flush left; everything they own is
	// indented under them, so the screen has one column to scan down.
	if verified {
		fmt.Fprintf(w, "%s %s\n", paint(ansiOK, "✓"), bold("Setup complete"))
	} else {
		fmt.Fprintf(w, "%s %s\n", paint(ansiWarn, "!"), bold("Setup finished with failed checks — see above"))
	}
	fmt.Fprintln(w)

	// The agent is the heading and its capabilities are indented under it, so
	// the name is written once however many capabilities it got, and each row
	// carries its own verdict. No per-framework start commands: the question
	// this screen answers is what is wired, not how to run each agent.
	wiredAny := false
	for _, a := range agents {
		type capRow struct{ mark, label, detail string }
		rows := []capRow{}
		// One gateway row per agent, whichever way the wire went: a failure
		// that prints nothing reads as an agent nobody asked about. Error and
		// Skipped are the gateway's own; the MCP leg has its own pair below.
		switch {
		// Error before Provider: a failed wire can still carry the path it was
		// writing to, and reporting that path with a tick is the claim the
		// error exists to deny.
		case a.Error != "":
			rows = append(rows, capRow{paint(ansiRed, "✗"), capGateway, a.Error})
		case a.Provider != "":
			detail := tilde(a.Provider)
			// codex takes its list from elsewhere and reports no count, so only
			// claim one when there is one.
			if n := a.ModelCount; n > 0 {
				detail += fmt.Sprintf("  (%d %s)", n, pluralModels(n))
			}
			rows = append(rows, capRow{paint(ansiOK, "✓"), capGateway, detail})
		case a.Skipped != "":
			rows = append(rows, capRow{paint(ansiRed, "✗"), capGateway, a.Skipped})
		}
		if a.Skills != "" {
			rows = append(rows, capRow{paint(ansiOK, "✓"), capSkills, tilde(a.Skills)})
		}
		// Its own row, under its own label: an MCP failure rendered under the
		// gateway's told the user to go and fix the wrong file.
		switch {
		case a.MCPError != "":
			rows = append(rows, capRow{paint(ansiRed, "✗"), capMCP, a.MCPError})
		case a.MCP != "":
			rows = append(rows, capRow{paint(ansiOK, "✓"), capMCP, tilde(a.MCP)})
		}
		switch {
		case a.OtelError != "":
			rows = append(rows, capRow{paint(ansiRed, "✗"), capCapture, a.OtelError})
		case a.Otel != "":
			rows = append(rows, capRow{paint(ansiOK, "✓"), capCapture, tilde(a.Otel)})
		}
		spec, _ := lookupAgent(a.Agent)
		switch {
		case a.OtelPluginError != "":
			rows = append(rows, capRow{paint(ansiRed, "✗"), spec.tracePluginName, a.OtelPluginError})
		case a.OtelPlugin != "":
			rows = append(rows, capRow{paint(ansiOK, "✓"), spec.tracePluginName, a.OtelPlugin})
			if spec.tracePluginHint != "" {
				rows = append(rows, capRow{paint(ansiWarn, "!"), "", spec.tracePluginHint})
			}
		}
		if len(rows) == 0 {
			continue
		}
		if wiredAny {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "%s\n", bold(paint(ansiBrand, a.Agent)))
		for _, row := range rows {
			fmt.Fprintf(w, "%s %-9s %s\n", row.mark, row.label, paint(ansiDim, row.detail))
		}
		wiredAny = true
	}
	if !wiredAny {
		fmt.Fprintln(w, "Nothing is wired on this machine yet.")
		fmt.Fprintf(w, "%s orq connect\n", padLabel("Wire"))
	}
	keyReferenced := false
	for _, a := range agents {
		if a.Error == "" && a.Provider != "" && (a.Agent != "opencode" || a.OtelPlugin != "") {
			keyReferenced = true
		}
	}
	// The env var is empty in this shell even on a wired machine, so the branches below consult the profile: re-printing the append line stacks duplicates.
	if keyReferenced && UserEnvAPIKey() == "" {
		sh := detectShell(viper.GetString("config-directory"))
		fmt.Fprintln(w)
		fmt.Fprintf(w, "%s %s\n", paint(ansiWarn, "!"),
			"ORQ_API_KEY is not exported here, and agents inherit it from this shell.")
		switch {
		// A declined mint leaves no env file; sourcing it would be the remedy that fails.
		case fileMissing(sh.EnvFile):
			fmt.Fprintf(w, "%s\n", paint(ansiDim, "run 'orq setup' to create an API key and its env file"))
		case sh.Profile != "" && profileSourcesEnvFile(sh):
			fmt.Fprintf(w, "%s\n", sh.displayLine())
			fmt.Fprintf(w, "%s\n", paint(ansiDim, fmt.Sprintf("new shells already get it from %s", tilde(sh.Profile))))
		case sh.Profile == "":
			fmt.Fprintf(w, "%s\n", sh.displayLine())
			fmt.Fprintf(w, "%s\n", paint(ansiDim, "add that line to your shell profile so new shells get it too"))
		default:
			fmt.Fprintf(w, "echo '%s' >> %s && %s\n", sh.displayLine(), tilde(sh.Profile), sh.displayLine())
		}
	}
	fmt.Fprintln(w)
	if ws := links["workspace"]; ws != "" {
		fmt.Fprintf(w, "%s %s\n", padLabel("Workspace"), ws)
	}
	fmt.Fprintf(w, "%s orq doctor  %s  %s\n", padLabel("Stuck?"), paint(ansiDim, "·"), docsURL)
	fmt.Fprintln(w)
}

// labelWidth pads every action and link label; wide enough for "Workspace", the longest one printed.
const labelWidth = 11

func padLabel(s string) string {
	return paint(ansiDim, pad(s, labelWidth))
}

// subscriptionFlagHelp is the --subscription flag help for `orq setup` and
// `orq connect`. The capable agents come from the registry, so the flag help
// cannot drift from the agents that honor it.
func subscriptionFlagHelp() string {
	return "Bill routed model calls to your own subscription for agents that support one: " +
		subscriptionSummary() + ". Other agents bill to the orq workspace. Implies the gateway"
}
