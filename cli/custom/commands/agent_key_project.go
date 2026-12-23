package commands

import (
	"context"
	"os"
	"strings"

	"orq/cli/custom/auth"

	"github.com/spf13/viper"
)

// followProjectWithAgentKey keeps the coding agents on the project the CLI has
// just moved to. The gateway key setup mints is scoped to one project. Some
// agents carry it in their own config; the others read ORQ_API_KEY, which the
// env file exports. A key left behind on a project change keeps every new agent
// session running in the old project.
//
// When the saved key belongs to another project or workspace than the session
// now has active, or to no project at all (minted before scoping existed, or by
// a setup without a project), whose calls land in a project the router picks,
// this mints one for the active pair (the same mint setup does)
// and rewrites only what already routes through the gateway: agents whose
// provider config is wired, and the env file if one exists. Nothing new is
// wired. The previous key is not revoked, so agent sessions already running keep
// working until it expires; only sessions started from here on use the new key.
//
// Never fails the caller: the project change it follows has already been saved.
// A key that cannot be minted or written is a warning pointing at `orq connect`.
func followProjectWithAgentKey(ctx context.Context, rep *reporter) []agentResult {
	// A profile in force owns the credential; there is no gateway key to move.
	session := gatewaySession()
	if session == nil || !auth.IsDurableKey(strings.TrimSpace(session.GatewayKey)) {
		return nil
	}
	active := activeWorkspaceKey(session)
	unscoped := session.GatewayProject == "" && session.ActiveProjectID != ""
	if !unscoped && !keyWorkspaceMismatch(session.GatewayWorkspace, active) && !keyProjectMismatch(session.GatewayProject, session.ActiveProjectID) {
		return nil
	}
	wired := gatewayWiredAgents()
	envFile := existingShellEnvFile()
	if len(wired) == 0 && envFile == "" {
		// Nothing carries the key, so a new one would be minted for nobody.
		return nil
	}
	if strings.TrimSpace(session.ActiveProjectID) == "" {
		// The agents' key is always scoped to one project, and there is none to
		// scope it to: `orq workspace use` clears the project when it moves, and
		// a workspace can have no projects at all. Minting here would hand the
		// agents a key for the whole workspace. The key moves with the next
		// project choice instead.
		rep.warn("the coding agents still use the key for workspace %s — choose a project with `orq projects use` and the key moves with it", session.GatewayWorkspace)
		return nil
	}

	client := auth.NewClient(sessionAPIBase(session)).WithContext(ctx)
	token, err := client.GetActiveWorkspaceAccessToken()
	if err != nil {
		rep.warn("the coding agents still use the previous project's key: %v — run `orq connect` to move them", err)
		return nil
	}
	state := &authState{
		apiBase:   sessionAPIBase(session),
		session:   token.Session,
		bearer:    token.AccessToken,
		projectID: token.Session.ActiveProjectID,

		replaceUnscopedKey: true,
	}
	opts := &setupOptions{noInput: true}
	key, created, err := ensureDurableKey(rep, client, state, opts)
	if err != nil || !created {
		if err != nil {
			rep.warn("the coding agents still use the previous project's key: %v — run `orq connect` to move them", err)
		}
		return nil
	}
	if envFile != "" {
		if path, err := writeShellEnvFile(rep, key); err != nil {
			rep.warn("could not update %s: %v", tilde(envFile), err)
		} else {
			rep.ok("env file    %s  → exports the new key; new shells pick it up", tilde(path))
		}
	}

	state.useDurableKey(key)
	// A key minted a moment ago is not live everywhere yet; this listing retries
	// until it is, so the per-agent catalogue reads below do not 401.
	if _, err := listEnabledModels(client, state); err != nil {
		rep.warn("could not list gateway models with the new key: %v", err)
	}
	results := make([]agentResult, 0, len(wired))
	for _, spec := range wired {
		res := agentResult{Agent: spec.ID}
		writeAgentProvider(rep, client, state, opts, spec, &res)
		reportAgent(rep, spec, res, opts)
		results = append(results, res)
	}
	if len(results) > 0 {
		rep.info("running agent sessions keep the previous key until it expires; new sessions use this project")
	}
	return results
}

// gatewayWiredAgents is every agent whose provider config currently routes
// through the orq gateway: the set a key change has to reach, and nothing more.
func gatewayWiredAgents() []agentSpec {
	var out []agentSpec
	for _, spec := range agentRegistry() {
		if spec.writeProvider != nil && gatewayWired(spec) {
			out = append(out, spec)
		}
	}
	return out
}

// existingShellEnvFile is the env file setup writes, when it exists. A key
// change rewrites it but never creates one: nobody sources a file they did not
// ask for.
func existingShellEnvFile() string {
	dir := viper.GetString("config-directory")
	if dir == "" {
		return ""
	}
	path := detectShell(dir).EnvFile
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}
