package custom

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"orq/cli/custom/auth"
	"orq/cli/custom/commands"
	"orq/cli/custom/launch"
	"orq/cli/custom/skills"

	colorable "github.com/mattn/go-colorable"
	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	gentlemancontext "gopkg.in/h2non/gentleman.v2/context"
)

// apiKeyEnvVars mirrors the env vars bartolo's apikey handler looks up for the
// `Authorization` bearer flow (see apikey.InitBearer in the generated client).
// One list shared with the commands package: two copies is how `orq status`
// and `--project` each ended up blind to every spelling but ORQ_API_KEY.
var apiKeyEnvVars = commands.APIKeyEnvVars

var (
	stdoutIsTerminal = commands.StdoutIsTerminal
	stderrIsTerminal = commands.StderrIsTerminal
)

// helpFooter is appended to the root help output (clig.dev: help should say
// where the docs live and where to report problems).
const helpFooter = "Docs:   https://docs.orq.ai\nIssues: https://github.com/orq-ai/orq-cli/issues"

const noAPIKeyNoticeEnvVar = "ORQ_NO_API_KEY_NOTICE"

// profileExemptCommands keep working when the selected profile does not
// exist: the commands that create, list or unselect one, and the commands that
// never call the orq API. Everything else is stopped by rejectUnknownProfile,
// because bartolo will not fall through from a selected profile to an ambient
// key — it aborts with "no authentication handler configured", which names
// neither the profile nor where it was selected.
var profileExemptCommands = map[string]bool{
	"auth login":           true,
	"auth logout":          true,
	"setup":                true,
	"threads":              true,
	"threads git":          true,
	"threads git setup":    true,
	"threads git remove":   true,
	"threads git status":   true,
	"threads git notes":    true,
	"auth setup":           true,
	"auth profile add":     true,
	"auth profile list":    true, // listing profiles is how you diagnose an unknown one
	"auth sessions":        true, // as is listing logins, which no profile selects
	"auth profile current": true,
	"auth profile use":     true,
	"auth profile clear":   true,
	"auth profile remove":  true, // deleting the broken profile is the fix for an unknown one
	"doctor":               true,
	"update":               true, // updating must work without a credential; it touches no orq API
	"orqi":                 true, // installs and launches orqi; touches no orq API
	"version":              true, // reports build info only; never calls the API
	"commands":             true, // walks the local command tree; never calls the API
	"help":                 true,
	"completion":           true,
	"man-pages":            true,
}

// interactiveWizardCommands are bartolo-owned commands whose prompts run
// through bartolo's own TTY check, which knows nothing about --no-input.
// Refusing them up front keeps the "--no-input never prompts" promise honest.
//
// Keyed by command PATH, not name, matching commandPath(cmd) below: an entry
// then names one bartolo command rather than every command sharing a leaf
// name. orq's own commands honor --no-input themselves and never belong here.
//
// The map is a workaround with a scheduled death: bartolo already has the
// right non-interactive behaviour on every one of these paths, it just gates
// on a TTY (cli.isInteractive) rather than on --no-input, so it prompts anyway
// when a terminal is attached. Once bartolo lets a downstream CLI replace that
// check — an exported hook standing in for hasInteractiveInput is enough —
// delete the map, `wizard` and the guard in installSessionPreRun together.
// RES-1571.
var interactiveWizardCommands = map[string]wizard{
	// Prompts only for a key it was not given, so the CI form (a key argument
	// or --api-key-file, usually under a job-wide ORQ_NO_INPUT) keeps working.
	"auth profile add": {
		wouldPrompt: profileAddWouldPrompt,
		hint:        "pass the key with --api-key-file <path>",
	},
}

type wizard struct {
	// wouldPrompt reports whether this invocation reaches a prompt. Nil means
	// it always does, which is both the safe default and the shorter literal.
	wouldPrompt func(cmd *cobra.Command, args []string) bool
	hint        string
}

func (w wizard) prompts(cmd *cobra.Command, args []string) bool {
	return w.wouldPrompt == nil || w.wouldPrompt(cmd, args)
}

// profileAddWouldPrompt mirrors bartolo's resolveProfileValue for the one
// profile key this CLI has: api_key comes from --api-key-file, then the
// positional after the profile name, then a prompt.
//
// Deliberately concrete rather than a walk over the handler's ProfileKeys():
// the generated client registers a single-key bearer handler, a generic walk
// would have to filter RequiredProfileKeys() to stay correct for an optional
// key bartolo never prompts for, and the whole function disappears with the
// map above.
func profileAddWouldPrompt(cmd *cobra.Command, args []string) bool {
	file, _ := cmd.Flags().GetString("api-key-file")
	return file == "" && len(args) < 2
}

// commandPath is the command's path with the root binary name removed, so the
// maps above read as the user types them ("auth setup", not "orq auth setup").
func commandPath(cmd *cobra.Command) string {
	return strings.TrimPrefix(cmd.CommandPath(), cmd.Root().Name()+" ")
}

// Register wires custom commands and session-aware auth onto the provided root
// command. Must be called after generated.Register so that the
// bartolo `auth` parent command exists for our subcommands to attach onto.
func Register(root *cobra.Command, api commands.GeneratedAPI) {
	if root == nil {
		root = bartolocli.Root
	}
	// Bartolo routes everything to stdout; errors belong on stderr so
	// `orq ... | jq` never gets Go error text piped into it (clig.dev).
	root.SetErr(bartolocli.Stderr)
	// On error, print the error and point at --help instead of dumping the
	// full usage block after every runtime failure.
	root.SilenceUsage = true
	registerGlobalFlags()
	installSessionPreRun()
	installHumanFormatter()
	installAPIKeyUsageNotice()
	installStaleTokenRetry()
	registerCommands(root, api)
	// Help presentation: runs last so it sees the complete tree.
	applyCommandGroups(root)
	annotateGlobalFlagEnvVars(root)
	appendHelpFooter(root)
	installUpdateNoticeHelp(root)
	installHelpIndex(root)
	// Before improveArgErrors, so the NoArgs it installs is wrapped too.
	rejectUnexpectedArgs(root)
	improveArgErrors(root)
	configureSubcommandSuggestions(root)
	explainAPIErrors(root)
}

func registerGlobalFlags() {
	// AddGlobalFlag binds through viper, and bartolo's env replacer maps
	// `-` to `_`, so these also honor ORQ_NO_INPUT / ORQ_NO_COLOR / ORQ_WORKSPACE.
	bartolocli.AddGlobalFlag("no-input", "", "Never prompt; fail instead of asking questions", false)
	bartolocli.AddGlobalFlag("no-color", "", "Disable colored output (NO_COLOR is also honored)", false)
	bartolocli.AddGlobalFlag("workspace", "", "Workspace key to use for this invocation (overrides the session's active workspace)", "")
	bartolocli.AddGlobalFlag("project", "", "Project id, key or name to use for this invocation (overrides the session's active project; with an API key, only commands that have --project-id use it)", "")
}

// annotateGlobalFlagEnvVars only labels the ORQ_* binding registerGlobalFlags already describes; nothing is bound here.
func annotateGlobalFlagEnvVars(root *cobra.Command) {
	root.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		f.Usage += fmt.Sprintf(" [env: ORQ_%s]", strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_")))
	})
}

func appendHelpFooter(root *cobra.Command) {
	// Extend the help TEMPLATE, not root.Long: Long renders above `Usage:`,
	// which turns the footer into a header. clig.dev wants Docs/Issues as a
	// trailer after the flag list.
	root.SetHelpTemplate(root.HelpTemplate() + "\n" + helpFooter + "\n")
}

// installUpdateNoticeHelp puts the notice on the help path too. Cobra returns
// before any PersistentPreRunE for `--help` and for a root with no Run of its
// own, so the pre-run hook alone left `orq` and `orq --help` — the two runs
// someone makes when they are working out what the CLI can do, and the best
// moment to learn it is a version behind — as the only silent ones.
func installUpdateNoticeHelp(root *cobra.Command) {
	help := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		printUpdateNoticeOnce(cmd)
		help(cmd, args)
	})
}

// installHelpIndex makes `orq --help -o json` (and `orq help -o json`, and
// the same for any subcommand) print the `orq commands` index for that subtree
// instead of the text page. Only a machine format typed as -o on this command
// line counts, read from the command's own -o where it has one: an exported
// ORQ_OUTPUT_FORMAT or a saved default-format is a standing choice for results,
// and must not turn every --help into JSON.
func installHelpIndex(root *cobra.Command) {
	help := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		format, ok := commands.TypedMachineFormat(cmd)
		if !ok {
			help(cmd, args)
			return
		}
		restore, err := bartolocli.SetOutputFormat(format)
		if err != nil {
			err = bartolocli.NewUsageError(err)
		} else {
			defer restore()
			err = commands.WriteIndex(cmd, cmd, false)
		}
		if err != nil {
			commands.PrintError(bartolocli.Stderr, err, format == "json")
			// Cobra's help path has no error return, so a bad -o or a hidden
			// command exits here.
			os.Exit(bartolocli.ExitCodeFor(err))
		}
	})
}

// chainPreRun appends a step to bartolo's single package-level PreRun hook,
// which is the only seam there is: bartolo's Init owns root.PersistentPreRunE
// and calls this hook from it, and cobra never looks at a PersistentPreRun on
// the same command that has a PersistentPreRunE. Steps run in registration
// order, so an installer that depends on an earlier one's work registers after
// it.
func chainPreRun(step func(cmd *cobra.Command, args []string) error) {
	prev := bartolocli.PreRun
	bartolocli.PreRun = func(cmd *cobra.Command, args []string) error {
		if rootLevelName(cmd) == "hook" {
			return nil
		}
		if prev != nil {
			if err := prev(cmd, args); err != nil {
				return err
			}
		}
		return step(cmd, args)
	}
}

// installSessionPreRun runs once per invocation, after cobra parsed flags and
// before the handler. It decides the server, brings ~/.orq up to date, and —
// only when no user-supplied API key is in force — authenticates generated
// commands as the login session by minting the active workspace/project token
// into ORQ_API_KEY. Bartolo resolves profiles and explicit keys itself.
func installSessionPreRun() {
	chainPreRun(func(cmd *cobra.Command, args []string) error {
		applyNoColor()
		commands.SetUserEnvAPIKey(os.Getenv("ORQ_API_KEY"))
		if w, ok := interactiveWizardCommands[commandPath(cmd)]; ok && viper.GetBool("no-input") && w.prompts(cmd, args) {
			return fmt.Errorf("`%s` would prompt and --no-input/ORQ_NO_INPUT is set; %s", commandPath(cmd), w.hint)
		}
		resolveServer(cmd)
		// Migration reassigns bartolocli.Creds, so it has to finish before
		// the profile reads below pick up a handle to the old file.
		if err := auth.MigrateLayout(viper.GetString("config-directory")); err != nil {
			return fmt.Errorf("could not migrate ~/.orq: %w", err)
		}
		// An agent `orq launch` started with a session token keeps that token
		// in ORQ_API_KEY after the session replaced it as stale; send the
		// replacement instead of paying a 401 on every invocation.
		if key := os.Getenv("ORQ_API_KEY"); key != "" {
			if current := auth.CurrentToken(key); current != key {
				os.Setenv("ORQ_API_KEY", current)
				commands.SetUserEnvAPIKey(current)
			}
		}
		if err := rejectUnknownProfile(cmd); err != nil {
			return err
		}
		applyProfileAPIKey(!credentialIrrelevant(cmd))
		// An `orq auth login --api-key` credential is injected here, before the
		// precedence below reads the environment, so a stored api-key login is
		// the credential every later command authenticates with — the login the
		// user performed actually taking effect. It defers to anything more
		// explicit: a user-supplied env key or a selected profile is already in
		// the environment / creds and applyStoredAPIKeyLogin leaves it alone, so
		// those stay authoritative. The return value marks this login as active
		// so a browser session does not replace it below. The environment notice
		// still consults the original user environment snapshot.
		storedLoginActive := applyStoredAPIKeyLogin()
		// A profile in force is a complete credential on its own, so the
		// session is never consulted for it — including when its key is
		// missing, which bartolo refuses to reach past rather than falling
		// back. Otherwise: a sourced gateway key written by this CLI defers to
		// its session; every user-supplied env key remains authoritative.
		explicitKey := profileInForce() || storedLoginActive || (apiKeyConfigured() && !ownExportedKey() && !auth.IsSessionMinted(configuredAPIKey()))
		commands.SetExplicitAPIKey(explicitKey)
		commands.SetSessionScope("", "")
		override := strings.TrimSpace(viper.GetString("workspace"))
		// Warn about a shadowed --workspace before anything else, so the no-op
		// is surfaced even when there is no session at all (API-key-only use).
		if override != "" && explicitKey {
			if storedLoginActive {
				commands.Warn("--workspace has no effect because your API-key login takes precedence over the browser session")
			} else {
				commands.Warn("--workspace has no effect because an explicit API key (ORQ_API_KEY or a credentials profile) is configured and takes precedence")
			}
		}
		session, err := auth.ReadSession()
		configureAPIKeyUsageNotice(cmd, explicitKey)
		if err != nil || session == nil {
			// No session to narrow, so --project can only be a request
			// parameter. API-key-only users live entirely on this path.
			return bridgeProjectFlag(cmd, nil)
		}
		if explicitKey {
			// An explicit key carries its own scope, so there is no token to
			// narrow. --project still has to mean something, so it is passed
			// through as the request's project_id.
			return bridgeProjectFlag(cmd, session)
		}
		projectID, err := resolveProjectID(cmd, session, override)
		if err != nil {
			return err
		}
		if override != "" {
			commands.SetSessionScope(override, projectID)
			client := auth.NewClient(session.APIBaseURL).WithContext(cmd.Context()).WithProject(projectID)
			token, err := client.WorkspaceToken(session, override)
			if err != nil {
				return fmt.Errorf("workspace %q: %w", override, err)
			}
			os.Setenv("ORQ_API_KEY", token)
			return nil
		}
		if session.ActiveWorkspaceKey != nil && *session.ActiveWorkspaceKey != "" {
			commands.SetSessionScope(*session.ActiveWorkspaceKey, projectID)
		}
		if token := activeWorkspaceToken(cmd.Context(), projectID); token != "" {
			os.Setenv("ORQ_API_KEY", token)
		}
		return nil
	})
}

// resolveServer decides the one host this invocation talks to, and records
// where it came from. Every layer used to read its own env var — auth read
// ORQ_API_BASE_URL, the generated commands read viper's `server`, launch read
// the env directly — so the same run could reach two hosts. One decision here,
// mirrored into viper for the generated commands and into auth for everything
// else, is what makes --server mean the same thing everywhere.
func resolveServer(cmd *cobra.Command) {
	envServer, envVar := auth.ServerFromEnv(os.Getenv)
	switch {
	case cmd.Root().PersistentFlags().Changed("server"):
		// Read the flag, not viper's key: an explicitly typed --server has to
		// win over anything else that lands on the same key.
		auth.SetServer(cmd.Root().PersistentFlags().Lookup("server").Value.String(), auth.SourceFlag)
	case cmd.Flags().Changed("api-base-url"):
		// The pre-4.15 flag on the six auth/workspace/doctor commands, kept for
		// one release (commands.DeprecatedAPIBaseFlag).
		// Lookup, not GetString: the latter returns an error this branch would
		// have to swallow, and swallowing it would drop a host the user typed.
		commands.Warn("--api-base-url is deprecated and will be removed in a future release; use --server instead")
		auth.SetServer(cmd.Flags().Lookup("api-base-url").Value.String(), auth.SourceFlag)
	case commands.ProfileServer() != "":
		// A profile binds a key and server as one credential. Letting an ambient
		// ORQ_SERVER replace only its host can send that key to another backend.
		auth.SetServer(commands.ProfileServer(), auth.SourceProfile)
	case envServer != "":
		if envVar == auth.DeprecatedServerEnvVar {
			commands.Warn("ORQ_API_BASE_URL is deprecated and will be removed in a future release; use ORQ_SERVER (or --server) instead")
		}
		auth.SetServer(envServer, auth.SourceEnv)
	case persistedServer() != "":
		auth.SetServer(persistedServer(), auth.SourceConfig) // persisted `orq server set`
	default:
		// Assign in every branch: the resolver decides the host, it does not
		// leave behind whatever a previous call happened to store.
		auth.SetServer("", auth.SourceDefault)
	}
	mirrorServerToViper()
}

// persistedServer reads the host `orq server set` stored. bartolo writes it
// under server-default and migrates an older `server` key into that on first
// run, but a config.json the migration could not rewrite is still honoured.
func persistedServer() string {
	if v := strings.TrimSpace(viper.GetString("server-default")); v != "" {
		return v
	}
	return strings.TrimSpace(viper.GetString("server"))
}

// mirrorServerToViper hands the resolved host to the generated commands, which
// read viper's `server` key directly (bartolo cli.ResolveServer). They cannot
// see the session host, --api-base-url or ORQ_API_BASE_URL; the mirror is the
// only way those sources reach them. (The plain defaults now agree — the
// OpenAPI server list and auth.DefaultAPIBaseURL are both my.orq.ai.)
func mirrorServerToViper() {
	if s := auth.Server(); s != "" && viper.GetString("server") != s {
		viper.Set("server", s)
	}
}

// applyNoColor is the orq-cli-side stopgap for --no-color and the NO_COLOR
// convention (https://no-color.org). Bartolo decides color support in Init(),
// before flags are parsed, so a flag cannot influence that decision upstream;
// here we swap the writers for ANSI-stripping ones and rebuild the formatter
// without colour while preserving whether stdout is a terminal. The root-cause
// fix (honoring NO_COLOR/TERM in bartolo's color gate) is tracked in the sibling
// bartolo ticket.
func applyNoColor() {
	if !viper.GetBool("no-color") && os.Getenv("NO_COLOR") == "" {
		return
	}
	bartolocli.Stdout = colorable.NewNonColorable(os.Stdout)
	bartolocli.Stderr = colorable.NewNonColorable(os.Stderr)
	// The first argument controls colour; the second controls terminal-only
	// table rendering. NO_COLOR must change only the former.
	bartolocli.Formatter = bartolocli.NewDefaultFormatter(false, stdoutIsTerminal())
}

// profileInForce reports whether bartolo will authenticate this call with a
// saved API key: a profile is selected AND credentials.json has that entry.
func profileInForce() bool {
	name := bartolocli.ActiveProfileName()
	return name != "" && bartolocli.ProfileExists(name)
}

// applyProfileAPIKey exports the in-force profile's key as ORQ_API_KEY, so the
// programs this CLI starts — a coding agent under `orq launch`, orqi, a nested
// orq — authenticate as the same credential the parent did. bartolo resolves
// the profile itself for its own requests; a child process cannot, and reading
// the session instead would wire an agent with a credential the user did not
// select. Unlike the pre-#70 version this fires for any in-force profile, not
// only the flag: ORQ_PROFILE and `orq auth profile use` select just as much.
//
// The other key variables are cleared, not left beside it: bartolo ranks them
// itself, and leaving a losing key in the environment lets a child pick a
// credential the parent already decided against.
func applyProfileAPIKey(announce bool) {
	if !profileInForce() {
		return
	}
	key, _ := auth.ProfileAPIKey()
	if key == "" {
		// Missing, or in a store this process can't read: nothing to export
		// and nothing to clear. bartolo fails the call itself, naming the
		// store, and doctor reports it; unsetting would hide what the user set.
		return
	}
	var shadowed []string
	for _, envVar := range apiKeyEnvVars {
		if v := strings.TrimSpace(os.Getenv(envVar)); v != "" && v != key {
			shadowed = append(shadowed, envVar)
		}
		os.Unsetenv(envVar)
	}
	if len(shadowed) > 0 && announce {
		// Say it once, and say which key won: silently swapping credentials is
		// the failure this whole ordering exists to prevent.
		name, source, drop := commands.ProfileSelection()
		commands.Warn("using the API key from profile %q (selected by %s), ignoring %s. To use the environment key instead, %s", name, source, strings.Join(shadowed, " and "), drop)
	}
	os.Setenv(apiKeyEnvVars[0], key)
}

// applyStoredAPIKeyLogin exports the key from an `orq auth login --api-key`
// credential as ORQ_API_KEY, so every later command in this invocation — and
// any program this CLI starts — authenticates as that login. Without it the key
// sits on disk unreachable and the user is not actually logged in.
//
// It defers to anything more explicit, so it never overrides a deliberate
// choice:
//   - a selected profile is a complete credential bartolo resolves itself, and
//     applyProfileAPIKey already exported its key; injecting under it would fight
//     that, so a profile in force short-circuits here.
//   - a user-supplied API key already in the environment (any of the aliases
//     bartolo honors, and not the exact key we would inject) is an override the
//     user typed; leave it untouched so it stays authoritative.
//   - a gateway key sourced from ~/.orq/env belongs to the browser session,
//     not to a user override. A later API-key login supersedes it on this host.
//     A later browser login clears the stored API-key login.
//
// A corrupt login file is warned about, not swallowed: ReadAPIKeyLogin promises
// an error rather than "absent" for a file that will not decode, and a user
// whose login stopped working needs to know why. It is only a warning here —
// this runs in PreRun before every command, and a broken credential file must
// not take down `orq doctor` or `orq auth logout`, the commands someone reaches
// for to fix it. whoami/status and logout surface the same error outright.
//
// The stored key is written into the first alias, matching applyProfileAPIKey,
// so ownExportedKey recognizes it as ours and the env-usage notice stays silent.
func applyStoredAPIKeyLogin() bool {
	if profileInForce() {
		return false
	}
	login, err := auth.ReadAPIKeyLogin()
	if err != nil {
		fmt.Fprintf(bartolocli.Stderr, "Warning: could not read the stored API-key login: %v\n", err)
		return false
	}
	if login == nil {
		return false
	}
	key := strings.TrimSpace(login.APIKey)
	if key == "" {
		return false
	}
	gatewayKey := ""
	if session, err := auth.ReadSession(); err == nil && session != nil {
		gatewayKey = strings.TrimSpace(session.GatewayKey)
	}
	for _, envVar := range apiKeyEnvVars {
		if v := strings.TrimSpace(os.Getenv(envVar)); v != "" && v != key && v != gatewayKey && !auth.IsSessionMinted(v) {
			// A key the user put in the environment themselves outranks the
			// stored login; do not displace it.
			return false
		}
	}
	os.Setenv(apiKeyEnvVars[0], key)
	return true
}

// quietCredentialCommands never use the selected orq credential, so which key
// would win says nothing about what they do. Printing it there made the note
// appear on every `orq version`. status, whoami and doctor are left out: they
// are where a person goes to find out which credential is in use.
var quietCredentialCommands = []string{
	"version", "commands", "help", "help-config", "help-input", "default-format", "completion",
	"__complete", "__completeNoDesc", "man-pages",
	"auth profile", "auth sessions", "server", "update", "connect status", "disconnect", "threads git",
}

func credentialIrrelevant(cmd *cobra.Command) bool {
	path := commandPath(cmd)
	if path == "connect" {
		// Status reads only the agents' local config. Flags are parsed before
		// PreRun, so this mode can be classified without re-parsing argv.
		status, _ := cmd.Flags().GetBool("status")
		if status {
			return true
		}
	}
	for _, quiet := range quietCredentialCommands {
		if path == quiet || strings.HasPrefix(path, quiet+" ") {
			return true
		}
	}
	return false
}

// rejectUnknownProfile errors when a profile is selected but credentials.json
// has no such entry. It runs after MigrateLayout, which is itself a way to
// reach this state: a keyless profile this CLI wrote is deleted there, and an
// exported ORQ_PROFILE naming it survives the deletion.
func rejectUnknownProfile(cmd *cobra.Command) error {
	if profileExemptCommands[commandPath(cmd)] {
		return nil
	}
	name, source, drop := commands.ProfileSelection()
	if name == "" || bartolocli.ProfileExists(name) {
		return nil
	}
	return fmt.Errorf(
		"unknown profile %q (selected by %s): credentials.json has no entry of that name. "+
			"Add it with `orq auth profile add %s --api-key-file <file>`, see what exists with `orq auth profile list`, or %s. "+
			"A browser login is not a profile: it belongs to a server, and is selected with --server",
		name, source, name, drop,
	)
}

// apiKeyConfigured reports whether bartolo would already find an API key from
// the environment or the active credentials profile. When true we leave auth
// untouched so an explicit key always wins over the session token.
func apiKeyConfigured() bool {
	return configuredAPIKey() != ""
}

// configuredAPIKey returns the key bartolo would authenticate with. A selected
// profile is authoritative, including when it is invalid or keyless: bartolo
// does not fall through from that profile to an ambient environment key.
func configuredAPIKey() string {
	if bartolocli.ActiveProfileName() != "" {
		key, _ := auth.ProfileAPIKey()
		return key
	}
	for _, envVar := range apiKeyEnvVars {
		if v := strings.TrimSpace(os.Getenv(envVar)); v != "" {
			return v
		}
	}
	return ""
}

type apiKeyUsageNotice struct {
	authorization string
	source        string
	once          sync.Once
}

var pendingAPIKeyUsageNotice *apiKeyUsageNotice

func newAPIKeyUsageNotice(key, source string) *apiKeyUsageNotice {
	return &apiKeyUsageNotice{authorization: bearerAuthorization(key), source: source}
}

func bearerAuthorization(key string) string {
	authorization := strings.TrimSpace(key)
	if !strings.HasPrefix(authorization, "Bearer ") {
		authorization = "Bearer " + authorization
	}
	return authorization
}

// ignoredProjectWarning is what bridgeProjectFlag records when it cannot apply
// --project. Like the notice above, it prints only once the API key is on an
// outgoing generated request, so login, setup and local commands stay silent.
type ignoredProjectWarning struct {
	authorization string
	command       string
	once          sync.Once
}

var pendingIgnoredProjectWarning *ignoredProjectWarning

// configureAPIKeyUsageNotice records what an interactive invocation whose
// credential came from the environment would need to report. The request
// middleware below is the final authority: it emits only if Bartolo actually
// puts this credential on the outgoing request.
//
// Whether a login session exists is deliberately not a condition. The user who
// exported a key and never logged in is told the same thing as the one whose
// session it displaces: which variable is authenticating them. The gate is
// stderr's terminal, not stdout's — the line goes to stderr, and `orq x | jq`
// is a person reading stderr with stdout handed to a pipe.
func configureAPIKeyUsageNotice(cmd *cobra.Command, explicitKey bool) {
	pendingAPIKeyUsageNotice = nil
	if !explicitKey || !stderrIsTerminal() || commands.MachineFormatRequested(cmd) || os.Getenv(noAPIKeyNoticeEnvVar) != "" {
		return
	}
	// One resolver decides which credential wins; the notice fires only when
	// the winner is an environment variable, so a stored profile stays silent
	// without a second copy of the precedence rule here.
	key, source := commands.ConfiguredCredential()
	if key == "" || !slices.Contains(apiKeyEnvVars, source) {
		return
	}
	pendingAPIKeyUsageNotice = newAPIKeyUsageNotice(key, source)
}

// installStaleTokenRetry gives generated commands the auth.StaleRetryTransport
// retry on 401 authz_stale (RES-1636). gentleman builds a fresh http.Client per
// request, so the transport is wrapped once per request, never stacked.
func installStaleTokenRetry() {
	if bartolocli.Client != nil {
		bartolocli.Client.UseRequest(staleTokenRetryMiddleware)
	}
}

func staleTokenRetryMiddleware(ctx *gentlemancontext.Context, h gentlemancontext.Handler) {
	ctx.Client.Transport = &auth.StaleRetryTransport{Base: ctx.Client.Transport}
	h.Next(ctx)
}

func installAPIKeyUsageNotice() {
	if bartolocli.Client != nil {
		bartolocli.Client.UseHandler("before dial", apiKeyUsageNoticeBeforeDial)
		bartolocli.Client.UseHandler("before dial", ignoredProjectWarningBeforeDial)
	}
}

func apiKeyUsageNoticeBeforeDial(ctx *gentlemancontext.Context, h gentlemancontext.Handler) {
	notice := pendingAPIKeyUsageNotice
	if notice != nil && ctx.Request.Header.Get("Authorization") == notice.authorization {
		notice.once.Do(func() {
			commands.Notice("Using %s from environment", notice.source)
		})
	}
	h.Next(ctx)
}

func ignoredProjectWarningBeforeDial(ctx *gentlemancontext.Context, h gentlemancontext.Handler) {
	warning := pendingIgnoredProjectWarning
	if warning != nil && ctx.Request.Header.Get("Authorization") == warning.authorization {
		warning.once.Do(func() {
			commands.Warn("--project/ORQ_PROJECT has no effect on `orq %s` with an API key; use a key scoped to that project, or `orq auth login` without an API key", warning.command)
		})
	}
	h.Next(ctx)
}

// ownExportedKey reports whether the only API key in the environment is the one
// `orq setup` minted and wrote into ~/.orq/env, with a session available to use
// instead. That key is ours, not a deliberate override by the user, and letting
// it outrank the session made `orq workspace use` and `orq projects use` silent
// no-ops on every machine that had run setup and sourced the file (RES-1465).
// setup already applies this same rule to itself.
//
// Deliberately narrow: any key we did not mint, and any key in a credentials
// profile, still wins. Only the exact string we exported defers.
func ownExportedKey() bool {
	// A key in an unreadable store is still a profile key, so it wins too.
	if key, err := auth.ProfileAPIKey(); key != "" || err != nil {
		return false
	}
	// The two keys this CLI injects itself: the gateway key `orq setup` minted
	// onto the login session, and the `orq auth login --api-key` credential
	// applyStoredAPIKeyLogin exports. Either one in the environment is ours, not
	// a user override. The stored login remains active via the return value of
	// applyStoredAPIKeyLogin; this check only lets the gateway key defer to the
	// session and keeps the env-usage notice silent for CLI-injected keys.
	saved := ownExportedKeys()
	if len(saved) == 0 {
		return false
	}
	for _, envVar := range apiKeyEnvVars {
		v := strings.TrimSpace(os.Getenv(envVar))
		if v != "" && !slices.Contains(saved, v) {
			return false
		}
	}
	return true
}

// ownExportedKeys collects the keys this CLI mints and injects itself: the
// login session's gateway key and any stored api-key login for this host. Used
// by ownExportedKey to tell a key we exported from one the user set.
func ownExportedKeys() []string {
	var keys []string
	if session, err := auth.ReadSession(); err == nil && session != nil {
		if k := strings.TrimSpace(session.GatewayKey); k != "" {
			keys = append(keys, k)
		}
	}
	if login, err := auth.ReadAPIKeyLogin(); err == nil && login != nil {
		if k := strings.TrimSpace(login.APIKey); k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

func activeWorkspaceToken(ctx context.Context, projectID string) string {
	session, err := auth.ReadSession()
	if err != nil || session == nil {
		return ""
	}
	client := auth.NewClient(session.APIBaseURL).WithContext(ctx).WithProject(projectID)
	active, err := client.GetActiveWorkspaceAccessToken()
	if err != nil {
		return ""
	}
	return active.AccessToken
}

// projectStepCommands take --project / ORQ_PROJECT as the answer to their own
// project step, which runs after they sign in. Resolving it here as well looks
// the name up with the stored login before the command starts — and the stored
// login is often the expired one the command exists to replace, so the lookup
// failed the command before it could sign in.
var projectStepCommands = map[string]bool{
	"auth login": true,
	"setup":      true,
	"auth setup": true,
}

// projectRef is the --project / ORQ_PROJECT value: a project id, key or name.
func projectRef() string {
	return strings.TrimSpace(viper.GetString("project"))
}

// explicitProjectIDFlag returns the --project-id the user actually typed. The
// generator puts that flag on 31 commands, so its presence says nothing; only
// .Changed distinguishes a typed value from the empty default.
func explicitProjectIDFlag(cmd *cobra.Command) (string, bool) {
	f := cmd.Flags().Lookup("project-id")
	if f == nil || !f.Changed {
		return "", false
	}
	return strings.TrimSpace(f.Value.String()), true
}

// resolveProjectID decides which project this invocation runs against, highest
// precedence first: an explicitly typed --project-id, then --project /
// ORQ_PROJECT, then the session's active project. An id needs no lookup; a key
// or a name costs one /v2/projects call.
func resolveProjectID(cmd *cobra.Command, session *auth.Session, workspaceOverride string) (string, error) {
	ref := projectRef()
	if projectStepCommands[commandPath(cmd)] {
		ref = ""
	}
	// Narrow the token to an explicit --project-id rather than leaving it on
	// the session's active project: the projects claim is what the server
	// enforces on reads AND creates, so a token scoped to `banking` answers
	// `--project-id <marketing>` with banking's rows and files new rows in
	// banking. Narrowing to the id the user typed is the only outcome that is
	// right for both.
	if explicit, ok := explicitProjectIDFlag(cmd); ok {
		if ref != "" && ref != explicit {
			commands.Warn("--project-id %s takes precedence over --project/ORQ_PROJECT for this command", explicit)
		}
		// The token exchange takes a project UUID and nothing else. Narrowing
		// to the session's project instead would send a token for one project
		// alongside a project_id parameter for another, which is the mismatch
		// this whole branch exists to prevent — so leave the token
		// workspace-wide and let the flag travel as a request parameter.
		if !auth.LooksLikeProjectID(explicit) {
			return "", nil
		}
		return explicit, nil
	}
	if ref == "" {
		return session.ActiveProjectID, nil
	}
	if auth.LooksLikeProjectID(ref) {
		return ref, nil
	}
	workspaceKey := workspaceOverride
	if workspaceKey == "" && session.ActiveWorkspaceKey != nil {
		workspaceKey = *session.ActiveWorkspaceKey
	}
	client := auth.NewClient(session.APIBaseURL).WithContext(cmd.Context())
	bearer, err := client.WorkspaceToken(session, workspaceKey)
	if err != nil {
		return "", fmt.Errorf("project %q: %w", ref, err)
	}
	return lookupProjectID(client, bearer, ref)
}

func lookupProjectID(client *auth.Client, bearer, ref string) (string, error) {
	projects, err := client.ListProjects(bearer)
	if err != nil {
		return "", fmt.Errorf("project %q: %w", ref, err)
	}
	project, err := auth.ResolveProject(projects, ref)
	if err != nil {
		return "", err
	}
	return project.ProjectID, nil
}

// bridgeProjectFlag fills the generated commands' own --project-id from
// --project, for the API-key path where there is no session token to narrow.
// An explicit --project-id always wins. For a command without that flag it
// records a warning, printed if the command sends the API key (ENG-3868).
func bridgeProjectFlag(cmd *cobra.Command, session *auth.Session) error {
	pendingIgnoredProjectWarning = nil
	ref := projectRef()
	if ref == "" {
		return nil
	}
	flag := cmd.Flags().Lookup("project-id")
	if flag == nil {
		if key := configuredAPIKey(); key != "" {
			pendingIgnoredProjectWarning = &ignoredProjectWarning{authorization: bearerAuthorization(key), command: commandPath(cmd)}
		}
		return nil
	}
	if flag.Changed {
		return nil
	}
	id := ref
	if !auth.LooksLikeProjectID(ref) {
		base := auth.Server()
		if base == "" && session != nil {
			base = session.APIBaseURL
		}
		client := auth.NewClient(base).WithContext(cmd.Context())
		// configuredAPIKey, not ORQ_API_KEY: a user whose credential is
		// ORQ_TOKEN, ORQ_AUTHORIZATION or a credentials-profile api_key was
		// resolving `--project <key-or-name>` with an empty bearer and getting
		// a 401 out of a flag that should have cost them nothing.
		key := configuredAPIKey()
		if key == "" && profileInForce() {
			// An unreadable store, not a 401 from an empty bearer.
			if _, err := auth.ProfileAPIKey(); err != nil {
				return err
			}
		}
		resolved, err := lookupProjectID(client, key, ref)
		if err != nil {
			return err
		}
		id = resolved
	}
	return cmd.Flags().Set("project-id", id)
}

func registerCommands(root *cobra.Command, api commands.GeneratedAPI) {
	restoreAnonymousAuth(root)
	renamePreviewModelsList(root)
	renameSpanAnnotationCommands(root)
	replaceDoctor(root)
	attachAuthSubcommands(root)
	// whoami is deliberately absent: `orq status` carries it as an alias, and a
	// second root command of the same name would shadow it.
	addHiddenAliases(root, commands.NewLoginCommand, commands.NewLogoutCommand)
	root.AddCommand(commands.NewWorkspaceCommand())
	root.AddCommand(commands.NewStatusCommand())
	root.AddCommand(commands.NewSwitchCommand())
	root.AddCommand(commands.NewSearchCommand(api.Search))
	attachProjectsUse(root)
	widenServerUse(root)
	commands.HumanizeBuiltins(root)
	attachTracesThread(root, api.Trace)
	applyDefaultTimeWindow(root)
	applySessionDefaults(root)
	passThroughFileResponses(root)
	root.AddCommand(commands.NewManPagesCommand())
	root.AddCommand(commands.NewLaunchCommand())
	root.AddCommand(commands.NewOrqiCommand())
	root.AddCommand(commands.NewSetupCommand())
	root.AddCommand(commands.NewHookCommand())
	root.AddCommand(commands.NewThreadsCommand())
	root.AddCommand(commands.NewConnectCommand())
	root.AddCommand(commands.NewDisconnectCommand())
	root.AddCommand(commands.NewUpdateCommand())
	root.AddCommand(commands.NewVersionCommand())
	root.AddCommand(commands.NewCommandsCommand())
	installSkillsRefreshPreRun()
	installUpdateNoticePreRun()
}

// installUpdateNoticePreRun puts the "update available" notice ahead of the
// command's own output rather than after it, where it scrolled off the top of a
// long listing and went unread. It registers last because the notice depends on
// --no-color, the --json alias and the resolved output format, all of which the
// session step settles.
func installUpdateNoticePreRun() {
	chainPreRun(func(cmd *cobra.Command, _ []string) error {
		printUpdateNoticeOnce(cmd)
		return nil
	})
}

// printUpdateNoticeOnce is the guard for the two entry points below: `orq help
// models` reaches the pre-run hook on the help command AND the help renderer,
// and one invocation owes the user one line and one entry in the budget.
func printUpdateNoticeOnce(cmd *cobra.Command) {
	updateNoticeOnce.Do(func() { maybePrintUpdateNotice(cmd) })
}

var updateNoticeOnce sync.Once

// Variable so a test can prove the hook fires ahead of a real command body:
// the notice itself needs a TTY, which no test process has.
var maybePrintUpdateNotice = commands.MaybePrintUpdateNotice

// installSkillsRefreshPreRun keeps installed skills current with the running
// binary, and reclaims links left behind by launches that died without
// cleaning up after themselves.
//
// The two halves are scoped differently, because they cost and risk
// different things.
//
// Refresh is scoped to the commands that actually touch skills (see
// skillsCommand). It used to run on every `orq` invocation, on the reasoning
// that someone who updates the CLI and then opens their agent directly should
// not be left on the old set. That put a lock acquisition and a directory
// walk in front of `orq --help`, and made every bug in this path — a wedged
// lock, a bad prune — reachable from a command that has nothing to do with
// skills. The convergence it bought back is now doctor's job: it reports a
// stale or incomplete install and names the one command that fixes it.
//
// The sweep runs everywhere. It is neither expensive nor destructive: it
// reads the manifest, checks whether any recorded session PID is gone, and
// returns before taking the lock when none is. Scoping it too was collateral
// damage — links leaked by a killed `orq launch` were left for four commands
// to collect, and doctor excludes session links by design, so nothing
// reported them in the meantime.
//
// Both calls only ever touch what the manifest already records: a machine
// that never ran `orq connect` has no manifest, and Refresh and
// SweepDeadSessions both return before touching the filesystem in that case.
// Neither call may fail a command — an update or a dead-session sweep that
// cannot proceed (most likely because a concurrent `orq launch` or `orq
// connect` holds the manifest lock) is worth a warning, not a broken
// `orq --help`. The lock wait itself is capped (see lock.go's lockTimeout),
// and a failed Refresh skips the sweep rather than waiting out that same
// timeout twice, so a contended manifest costs this at most one lockTimeout
// (currently 2s), not a hang and not a doubled wait.
func installSkillsRefreshPreRun() {
	chainPreRun(func(cmd *cobra.Command, args []string) error {
		// The sweep runs everywhere, the refresh does not. A dead PID in the
		// manifest is an unambiguous fact and collecting it is one file read
		// plus one liveness check — SweepDeadSessions returns before locking
		// when nothing is dead. Scoping it to the skills commands left links
		// from a killed `orq launch` converged by four commands and reported
		// by none, since doctor excludes session links by design. Refresh is
		// the expensive, destructive half, and it stays behind the gate.
		if err := skills.SweepDeadSessions(); err != nil {
			fmt.Fprintf(bartolocli.Stderr, "Warning: could not clean up stale session skills: %v\n", err)
			// The sweep and Refresh each wait out the same lock (lockTimeout
			// in lock.go) before giving up, and a lock held a moment ago is
			// very likely held now: running the refresh anyway would make an
			// already-contended command wait out that timeout a second time
			// for almost no chance of success. Returning here caps the worst
			// case at one timeout instead of two.
			if errors.Is(err, skills.ErrManifestLocked) {
				return nil
			}
		}
		if !skillsCommand(cmd) || skipLaunchSkillsRefresh(cmd, args) {
			return nil
		}
		res, err := skills.Refresh()
		if err != nil {
			fmt.Fprintf(bartolocli.Stderr, "Warning: could not refresh orq skills: %v\n", err)
		} else {
			if len(res.Added) > 0 || len(res.Removed) > 0 {
				fmt.Fprintf(bartolocli.Stderr, "orq skills updated to match this CLI version (%d installed, %d removed)\n",
					len(res.Added), len(res.Removed))
			}
			// One line naming the remedy, not one raw Go error per broken
			// link. Refresh leaves the fingerprint stale while any link is
			// failing, so this repeats on every skills command until the user
			// repairs the directory — which is the point: a warning printed
			// once, about a link that stays broken, is a warning the user
			// will miss.
			if len(res.Failed) > 0 {
				fmt.Fprintf(bartolocli.Stderr, "Warning: %d orq skill link(s) could not be updated — run 'orq connect skills' to repair them\n",
					len(res.Failed))
			}
			// A path we stopped tracking without deleting is the one case the
			// user cannot discover afterwards: the record is gone, so
			// `orq disconnect skills` will never mention it either. Said once,
			// here, naming the paths, or not at all.
			if len(res.Disowned) > 0 {
				fmt.Fprintf(bartolocli.Stderr, "orq no longer manages %d path(s) in your skills directory and left them in place — remove them by hand if you no longer want them: %s\n",
					len(res.Disowned), strings.Join(res.Disowned, ", "))
			}
			// A path we skipped but still record is inert: refresh will refuse
			// to touch it on every future update, so the user's skills quietly
			// stop tracking this CLI and nothing says so. Disowned paths are
			// named above and are not repeated here.
			if skipped := stillRecorded(res); len(skipped) > 0 {
				fmt.Fprintf(bartolocli.Stderr, "Warning: orq did not update %d path(s) in your skills directory because something else now occupies them — run 'orq doctor' for the list\n",
					len(skipped))
			}
		}
		return nil
	})
}

// renamePreviewModelsList gives `GET /v3/router/models` its own name, since the
// schema names it `models list` too and cobra leaves one of the pair unreachable
// (ENG-2798). It belongs in openapi.yaml, which the publish job overwrites here.
// The router listing is the one renamed: four fields, no enablement, pricing,
// capabilities or model type, over a superset of the enabled models (ENG-2307).
func renamePreviewModelsList(root *cobra.Command) {
	models := childCommand(root, "models")
	if models == nil {
		return
	}
	for _, c := range models.Commands() {
		// Bartolo drops the operation id and path, so only the description differs.
		if c.Name() != "list" || !strings.Contains(c.Long, "Router") {
			continue
		}
		c.Use = "list-preview"
		c.Short = "Preview: list model ids the AI Router serves"
		c.Long = bartolocli.Markdown("Preview: lists the model ids the AI Router serves, in OpenAI-compatible shape.\n\n" +
			"This is not the workspace catalogue — it carries no enablement, pricing, " +
			"capability or model-type data, and lists more ids than the workspace has " +
			"enabled. Use `orq models list` for the catalogue.")
		// Cobra caches the sorted child order, so a rename alone leaves the
		// command in its old sort position.
		models.RemoveCommand(c)
		models.AddCommand(c)
		return
	}
}

// widenServerUse lets `orq server use my.orq.ai` mean what it reads like.
// Bartolo's `use` only matches the generated server list — one entry, the
// hosted default — so every self-hosted host, which is the only reason anyone
// changes servers, died on "could not match server". On a miss the argument is
// handed to the sibling `set`, which persists it. A numeric argument is left
// alone: that is an index, and a bad index must stay an index error rather
// than become the URL "https://9".
//
// The host is normalized here rather than downstream so bartolo's
// scheme-was-guessed WARN never fires, and for a person the machine-shaped
// "persisted: true" record is replaced by one sentence. `-o json`, the other
// serializations and --jmespath keep bartolo's output: the first are the script
// contract, and a filter needs the record to apply to.
func widenServerUse(root *cobra.Command) {
	server := childCommand(root, "server")
	if server == nil {
		return
	}
	use, set := childCommand(server, "use"), childCommand(server, "set")
	if use == nil || set == nil || use.RunE == nil || set.RunE == nil {
		return
	}
	use.Use = "use <index|url|description|host>"
	use.Short = "Select a generated server, or persist any host as the default"
	matchGenerated := use.RunE
	use.RunE = func(cmd *cobra.Command, args []string) error {
		target := args[0]
		_, isIndex := strconv.Atoi(target)
		if isIndex != nil {
			if normalized, _, err := bartolocli.NormalizeServerURL(target); err == nil {
				target = normalized
			}
		}
		args = []string{target}

		persist := func() error {
			if err := matchGenerated(cmd, args); err == nil || isIndex == nil {
				return err
			}
			return set.RunE(cmd, args)
		}

		if commands.MachineFormatRequested(cmd) || viper.GetString("jmespath") != "" {
			return persist()
		}
		// bartolo's own record of the write goes nowhere: what a person needs
		// is the host they are now pointed at, which ResolveServer reads back
		// from the config the write just updated.
		restore := bartolocli.Stdout
		bartolocli.Stdout = io.Discard
		err := persist()
		bartolocli.Stdout = restore
		if err != nil {
			return err
		}
		fmt.Fprintf(bartolocli.Stdout, "Now talking to %s.\n", bartolocli.ResolveServer())
		return nil
	}
}

// spanAnnotationRenames maps the schema's names for the two span annotation
// operations to names that say what they do: `orq traces create` reads as
// creating a trace. The schema sets the old names on purpose (x-cli-name in
// orquesta-web's traces.proto), so the lasting fix is there; openapi.yaml here
// is overwritten by the publish job, as with renamePreviewModelsList.
var spanAnnotationRenames = []struct{ old, name string }{
	{"create", "annotate"},
	{"delete", "remove-annotation"},
}

// isSpanAnnotation guards the rename: the schema may one day add a real trace
// create or delete, and that one must keep its name.
func isSpanAnnotation(c *cobra.Command) bool {
	return strings.Contains(c.Use, "span-id") && strings.Contains(strings.ToLower(c.Short), "annotat")
}

func renameSpanAnnotationCommands(root *cobra.Command) {
	traces := childCommand(root, "traces")
	if traces == nil {
		return
	}
	for _, r := range spanAnnotationRenames {
		c := childCommand(traces, r.name)
		if c == nil {
			if c = childCommand(traces, r.old); c == nil || !isSpanAnnotation(c) {
				continue
			}
			c.Use = r.name + strings.TrimPrefix(c.Use, r.old)
			c.Example = strings.ReplaceAll(c.Example, " "+r.old+" ", " "+r.name+" ")
			// Cobra caches the sorted child order, so a rename alone leaves the
			// command in its old sort position.
			traces.RemoveCommand(c)
			traces.AddCommand(c)
		}
		// Once the schema ships the new name itself, the command arrives already
		// renamed. The old name must still run for its deprecation release.
		if isSpanAnnotation(c) && childCommand(traces, r.old) == nil {
			traces.AddCommand(deprecatedSpanAnnotationCommand(c, r.old, strings.TrimPrefix(c.Use, r.name)))
		}
	}
}

// deprecatedSpanAnnotationCommand keeps the old name working for one release.
// It is a hidden command of its own, not an alias: cobra lists aliases in help
// and cannot warn on one. It shares the renamed command's flags, so the
// generated handler reads the same values whichever name was typed.
func deprecatedSpanAnnotationCommand(renamed *cobra.Command, old, args string) *cobra.Command {
	cmd := &cobra.Command{
		Use:    old + args,
		Short:  "Deprecated: use `orq traces " + renamed.Name() + "`",
		Hidden: true,
		Args:   renamed.Args,
		RunE: func(c *cobra.Command, a []string) error {
			commands.Warn("`orq traces %s` is deprecated and will be removed in a future release; use `orq traces %s` instead", old, renamed.Name())
			return renamed.RunE(c, a)
		},
	}
	cmd.Flags().AddFlagSet(renamed.Flags())
	return cmd
}

func childCommand(parent *cobra.Command, name string) *cobra.Command {
	for _, c := range parent.Commands() {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

func replaceDoctor(root *cobra.Command) {
	if c := childCommand(root, "doctor"); c != nil {
		root.RemoveCommand(c)
	}
	root.AddCommand(commands.NewDoctorCommand())
}

// attachProjectsUse hangs `use` off the generated `projects` group, so the
// active-project verb sits with list/get/create rather than at the root.
func attachProjectsUse(root *cobra.Command) {
	if projects := childCommand(root, "projects"); projects != nil {
		projects.AddCommand(commands.NewProjectsUseCommand())
	}
}

// attachTracesThread extends the generated parent rather than creating a
// parallel top-level command. Register accepts a zero TraceAPI in unit tests,
// so help and command-surface checks always see the command even without an
// executable generated client behind it.
func attachTracesThread(root *cobra.Command, api commands.TraceAPI) {
	for _, c := range root.Commands() {
		if c.Name() == "traces" {
			c.AddCommand(commands.NewTracesThreadCommand(api))
			c.AddCommand(commands.NewDeprecatedTracesThreadCommand(api))
			c.AddCommand(commands.NewTracesGetBatchCommand(api))
			return
		}
	}
}

func attachAuthSubcommands(root *cobra.Command) {
	authParent := childCommand(root, "auth")
	if authParent == nil {
		authParent = &cobra.Command{
			Use:   "auth",
			Short: "Authentication settings",
		}
		root.AddCommand(authParent)
	}
	// Bartolo's generic `auth setup` prompts for a profile name — this CLI
	// leaves you on none by default — and ships a `login` alias that shadows
	// our OAuth one. `orq setup` under the same path keeps the spelling
	// working for whoever types it.
	authParent.RemoveCommand(childCommand(authParent, "setup")) // nil-safe
	addHiddenAliases(authParent, commands.NewSetupCommand)
	authParent.AddCommand(commands.NewLoginCommand())
	authParent.AddCommand(commands.NewLogoutCommand())
	authParent.AddCommand(commands.NewWhoAmICommand())
	authParent.AddCommand(commands.NewTokenCommand())
	authParent.AddCommand(commands.NewSessionsCommand())
}

// addHiddenAliases mounts a second copy of each command on parent, out of the
// help. A copy rather than the command itself: cobra gives a command one
// parent, so sharing the instance would move it out of its own tree.
func addHiddenAliases(parent *cobra.Command, factories ...func() *cobra.Command) {
	for _, factory := range factories {
		alias := factory()
		alias.Hidden = true
		parent.AddCommand(alias)
	}
}

// stillRecorded returns the skipped paths whose manifest record survived, so
// the pre-run never names a path twice: Disowned is the subset that was
// skipped and dropped, and it gets its own, more final, message.
func stillRecorded(res *skills.Result) []string {
	dropped := map[string]bool{}
	for _, p := range res.Disowned {
		dropped[p] = true
	}
	var out []string
	for _, p := range res.Skipped {
		if !dropped[p] {
			out = append(out, p)
		}
	}
	return out
}

// rootLevelName is the name of the root-level command cmd sits under.
func rootLevelName(cmd *cobra.Command) string {
	top := cmd
	for top.Parent() != nil && top.Parent().Parent() != nil {
		top = top.Parent()
	}
	return top.Name()
}

// skillsCommand reports whether cmd is one whose job involves the skills on
// this machine, and therefore one that should converge them first.
//
// Matched on the root-level command, so subcommands and aliases ride along
// with their parent: `orq connect skills` and `orq launch claude` are both
// the same answer as their root.
func skillsCommand(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	switch rootLevelName(cmd) {
	// launch installs session links; connect and disconnect are the whole
	// point; setup installs skills itself (see instrumentAgents in
	// setup.go). doctor is deliberately absent: it reports
	// what is on disk, and a diagnostic that repairs the thing it is
	// diagnosing can never show you the state you called it about.
	case "launch", "connect", "disconnect", "setup":
		return true
	}
	return false
}

// skipLaunchSkillsRefresh reports whether this invocation only prints help or
// only imports history, and so should not converge anything on disk.
//
// Only the launch agent subcommands can reach a PreRun with help still
// pending: everything else parses flags, and cobra returns flag.ErrHelp before
// PersistentPreRunE runs. Those subcommands set DisableFlagParsing, so their
// -h arrives as a plain argument and launch.Run prints help itself — which is
// why the question is put to launch's own parser rather than answered again
// here. A second scan drifted from ParseArgv immediately: ParseArgv stops at
// the first agent-owned argument, so `orq launch codex exec -h` really does
// launch codex, and skipping the refresh for it was wrong.
//
// An import-only run exits without starting an agent, so no session would use
// the refreshed skills.
func skipLaunchSkillsRefresh(cmd *cobra.Command, args []string) bool {
	if cmd == nil {
		return false
	}
	def := launch.FindAgent(cmd.Name())
	if def == nil {
		return false
	}
	flags, _, err := launch.ParseArgv(args, def.ParseOptions())
	return err == nil && (flags.Help || len(flags.HistoryZips) > 0)
}

// acceptsAnyArgs names, by commandPath, the runnable commands that
// keep cobra's no-validator default of accepting any positionals. Everything
// else without an Args validator gets cobra.NoArgs from rejectUnexpectedArgs.
var acceptsAnyArgs = map[string]bool{
	// A group that prints help; its agent subcommands are passthroughs.
	"launch": true,
	// Any number of agent and capability names. connect states this on the
	// command itself.
	"disconnect": true,
}

// rejectUnexpectedArgs gives every runnable command with no Args validator
// cobra.NoArgs, so `orq doctor extra` is a usage error (exit 2) instead of a
// silent success. Cobra only rejects stray positionals at the root; below it,
// a nil Args accepts anything. Commands with DisableFlagParsing (launch's
// agents, orqi, hook's git-hook commands) are skipped: their flags arrive as
// positionals and are forwarded to a child program or hook handler.
func rejectUnexpectedArgs(cmd *cobra.Command) {
	for _, sub := range cmd.Commands() {
		rejectUnexpectedArgs(sub)
	}
	if !cmd.HasParent() || !cmd.Runnable() || cmd.Args != nil || cmd.DisableFlagParsing {
		return
	}
	if acceptsAnyArgs[commandPath(cmd)] {
		return
	}
	cmd.Args = cobra.NoArgs
}

// improveArgErrors rewrites cobra's bare arity errors ("accepts 2 arg(s),
// received 0") into a message that names the expected arguments, by appending
// the command's own usage line. Applied to the whole tree, so bartolo's
// generated commands get it too.
func improveArgErrors(cmd *cobra.Command) {
	if inner := cmd.Args; inner != nil {
		cmd.Args = func(c *cobra.Command, args []string) error {
			err := inner(c, args)
			if err == nil {
				return nil
			}
			return bartolocli.NewUsageError(fmt.Errorf("%w\n\nUsage:\n  %s\n\nRun '%s --help' for details.", err, c.UseLine(), c.CommandPath()))
		}
	}
	for _, sub := range cmd.Commands() {
		improveArgErrors(sub)
	}
}

// configureSubcommandSuggestions adds the spelling people reach for first and
// gives nested groups the same edit-distance default cobra applies at the root.
// Groups deliberately remain non-runnable: bare group help then stays ahead of
// PersistentPreRunE and gains no extra runnable form in its usage text.
func configureSubcommandSuggestions(cmd *cobra.Command) {
	for _, sub := range cmd.Commands() {
		if sub.Name() == "retrieve" && !slices.Contains(sub.SuggestFor, "get") {
			sub.SuggestFor = append(sub.SuggestFor, "get")
		}
		configureSubcommandSuggestions(sub)
	}
	if cmd.HasParent() && cmd.HasAvailableSubCommands() && cmd.SuggestionsMinimumDistance <= 0 {
		// SuggestionsFor does not default this; cobra's findSuggestions does,
		// and only for the root.
		cmd.SuggestionsMinimumDistance = 2
	}
}

// unknownSubcommand validates a group invocation before cobra runs persistent
// pre-runs. Cobra checks unknown commands only at the root; a nested,
// non-runnable group otherwise prints help and exits 0 for any trailing word.
// ParseFlags removes flags wherever they appear, leaving the first positional
// as the word to validate. Execute parses the same flags again afterwards.
func unknownSubcommand(root *cobra.Command, args []string) error {
	cmd, rest, err := root.Find(args)
	if err != nil || cmd == root || cmd.Runnable() || !cmd.HasAvailableSubCommands() {
		return nil
	}
	if err := cmd.ParseFlags(rest); err != nil {
		return nil // let cobra render its canonical flag error
	}
	positionals := cmd.Flags().Args()
	if len(positionals) == 0 || positionals[0] == "help" {
		return nil
	}
	word := positionals[0]
	msg := fmt.Sprintf("unknown command %q for %q", word, cmd.CommandPath())
	if suggestions := cmd.SuggestionsFor(word); len(suggestions) > 0 {
		msg += "\n\nDid you mean this?\n\t" + strings.Join(suggestions, "\n\t")
	}
	return bartolocli.NewUsageError(fmt.Errorf("%s\n\nRun '%s --help' for usage.", msg, cmd.CommandPath()))
}

// explainAPIErrors rewrites every API error for a person (ExplainAPIError) and
// appends the active project to a "not found". A read by id answers within one
// project, so an id from a sibling project comes back as a bare 404 that reads
// as "this does not exist", which is the one thing it does not mean. Applied to
// the whole tree, so the generated operations carry it too.
func explainAPIErrors(cmd *cobra.Command) {
	if run := cmd.RunE; run != nil {
		cmd.RunE = func(c *cobra.Command, args []string) error {
			err := commands.ExplainAPIError(run(c, args))
			hint := commands.NotFoundScopeHint(err)
			// A command that already named the scope itself — `traces conversation`
			// names the project holding the trace — needs no second copy.
			if hint == "" || strings.Contains(err.Error(), "orq projects use") {
				return err
			}
			return fmt.Errorf("%w%s", err, hint)
		}
	}
	for _, sub := range cmd.Commands() {
		explainAPIErrors(sub)
	}
}

// defaultTimeWindow is the window the time-scoped query commands assume when
// the caller names neither end. Their APIs require `from` and `to`, and "no
// window" is never what someone typing a bare search meant.
const defaultTimeWindow = "7d"

// timeWindowedCommands are the commands that take a `from`/`to` body window:
// every trace, log and reporting query. Listed by path rather than detected by
// flag name so a future generated command with an unrelated --from is not
// silently given a window it never asked for.
var timeWindowedCommands = [][]string{
	{"traces", "search"},
	{"traces", "query-oql"},
	{"traces", "aggregate"},
	{"logs", "search"},
	{"logs", "query"},
	{"logs", "aggregate"},
	{"logs", "get-patterns"},
	{"logs", "get-context"},
	{"reporting", "query"},
}

// applyDefaultTimeWindow gives those commands a default `from`/`to` of the last
// 7 days. Only when the body is being built from flags: a body piped in or read
// with --from-file is machine-written and sent as given, and an end the user
// named always wins.
func applyDefaultTimeWindow(root *cobra.Command) {
	for _, path := range timeWindowedCommands {
		defaultBodyFlags(root, path, map[string]string{"from": defaultTimeWindow, "to": "now"},
			"With no `from`/`to`, the window is the last 7 days. "+
				"A body piped in or read with --from-file is sent as given.")
	}
}

// filteredSessionCommands take a required `filters` object the API rejects
// when absent, though an empty one means "no filter".
var filteredSessionCommands = [][]string{
	{"sessions", "list"},
	{"sessions", "get-count"},
}

// applySessionDefaults sends `filters: {}` when none is given, and points
// anyone looking for their logins at `orq auth sessions`: the top-level
// `sessions` group is trace threads, which the shared name hides.
func applySessionDefaults(root *cobra.Command) {
	for _, path := range filteredSessionCommands {
		defaultBodyFlags(root, path, map[string]string{"filters": "{}"},
			"With no `filters`, every thread matches. "+
				"A body piped in or read with --from-file is sent as given.")
	}
	if sessions := childCommand(root, "sessions"); sessions != nil {
		sessions.Short = "Trace threads (saved logins: orq auth sessions)"
		sessions.Long = "Trace threads: conversations grouped from your workspace's traces.\n\n" +
			"Looking for the logins saved on this machine? Run `orq auth sessions`."
	}
}

// defaultBodyFlags sets the named body flags on the command at path when the
// user left them unset. Only when the body is being built from flags: a body
// piped in or read with --from-file is sent as given.
func defaultBodyFlags(root *cobra.Command, path []string, values map[string]string, note string) {
	cmd := root
	for _, name := range path {
		if cmd = childCommand(cmd, name); cmd == nil {
			return
		}
	}
	if cmd.RunE == nil {
		return
	}
	cmd.Long += "\n\n" + note
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !bodyFromFlagsOnly(cmd) {
			return run(cmd, args)
		}
		for name, value := range values {
			if f := cmd.Flags().Lookup(name); f != nil && !f.Changed {
				if err := cmd.Flags().Set(name, value); err != nil {
					return err
				}
			}
		}
		return run(cmd, args)
	}
}

// bodyFromFlagsOnly reports whether the request body will be assembled from
// flags alone — no --from-file, no piped or redirected stdin.
//
// Known limitation: an idle inherited pipe (a CI runner's or subprocess.Popen's
// stdin that nobody writes to) reads as a body here and skips the default
// window. Waiting to see whether a byte arrives is what breaks a slow producer:
// setting from/to marks them Changed, which flips bartolo's bodySuppliedElsewhere
// and turns its stdin read into a 250ms grace that discards a body arriving
// after it, so `(sleep 0.35; cat body.json) | orq traces search` would silently
// send the injected window instead of the user's query.
func bodyFromFlagsOnly(cmd *cobra.Command) bool {
	if f := cmd.Flags().Lookup("from-file"); f != nil && f.Changed {
		return false
	}
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
