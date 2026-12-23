package commands

import (
	"fmt"

	"orq/cli/custom/auth"
)

// projectStepOptions is what a project step was told. setup and login fill it
// from the same flags, so the two cannot disagree on what --project,
// --no-project or a missing terminal mean.
type projectStepOptions struct {
	// project is --project / ORQ_PROJECT: the project to activate, by id, key
	// or name.
	project string
	// noProject is --no-project: skip the step and leave the session unscoped.
	noProject bool
	// noInput means there is nobody to ask: --no-input, or no terminal.
	noInput bool
	// pick is the interactive picker; tests replace it.
	pick func([]auth.Project) (*auth.Project, error)
}

// resolveProjectStep picks the project this machine works in and persists it on
// the session, so every later command mints its access token scoped to that
// project. Returns nil when the step was skipped, which is never fatal: a
// project-less session falls back to the workspace default.
//
// Runs before the key step on purpose. The selected project also scopes the
// key setup mints for the coding agents, and by the time that key exists it has
// already replaced the session token as the bearer.
func resolveProjectStep(rep *reporter, client *auth.Client, state *authState, opts *setupOptions) (*auth.Project, error) {
	if !opts.noProject {
		// An --api-key / ORQ_API_KEY run has no session to persist into, and the
		// key carries its own scope anyway.
		if state.session == nil {
			rep.note("no session to record a project on — run `orq projects use <project>` after logging in")
			return nil, nil
		}
		// Inherit what the session already claims before anything can fail. Every
		// branch that returns without choosing — list failure, no selectable
		// projects, no default — used to leave this empty, so the next step minted
		// a workspace-wide key for a session that still named a project: the
		// session promised a scope the key did not have.
		state.projectID = state.session.ActiveProjectID
	}
	chosen, err := selectProject(rep, client, state.bearer, state.session, projectStepOptions{
		project:   opts.project,
		noProject: opts.noProject,
		noInput:   opts.noInput,
		pick:      opts.pickProject,
	})
	if err != nil || chosen == nil {
		return chosen, err
	}
	state.projectID = chosen.ProjectID
	return chosen, nil
}

// selectProject is the project step itself, shared by setup and login: list the
// workspace's projects with bearer, choose one, and record it on session.
// Returns nil when nothing was chosen.
func selectProject(rep *reporter, client *auth.Client, bearer string, session *auth.Session, opts projectStepOptions) (*auth.Project, error) {
	if opts.noProject {
		// "Leaves the session unscoped" is what the flag promises, so a project
		// left over from an earlier run has to go: returning early kept the old
		// project active and made --no-project a no-op for exactly the users who
		// had one to clear.
		if session != nil && session.ActiveProjectID != "" {
			if err := recordActiveProject(session, "", ""); err != nil {
				return nil, fmt.Errorf("could not clear the active project: %w", err)
			}
		}
		rep.ok("skipped choosing a project")
		return nil, nil
	}

	projects, err := client.ListProjects(bearer)
	if err != nil {
		// A workspace we cannot list is not a reason to abandon a run that
		// otherwise works; the session simply stays on the workspace default.
		rep.warn("could not list projects (%v) — continuing without one", err)
		return nil, nil
	}
	projects = selectableProjects(projects)

	var chosen *auth.Project
	switch {
	case len(projects) == 0:
		// Free-tier workspaces cannot create projects, so offering to make one
		// here would dead-end the run.
		rep.ok("no projects in this workspace")
		return nil, nil
	case opts.project != "":
		chosen, err = auth.ResolveProject(projects, opts.project)
		if err != nil {
			return nil, err
		}
	case len(projects) == 1:
		chosen = &projects[0]
	// noInput, not interactive: callers fold both --no-input and "no TTY" into
	// noInput, so a run reaching here has a terminal to prompt on.
	case !opts.noInput:
		pick := opts.pick
		if pick == nil {
			pick = pickProject
		}
		chosen, err = pick(projects)
		if err != nil {
			return nil, err
		}
	default:
		// Non-interactive with nothing named: record the workspace default.
		// Leaving the session unscoped does not mean "the default" — the
		// server attributes a project-less call to a project of its own
		// choosing, which need not be the default — so naming one here is
		// what makes the outcome predictable and visible.
		chosen = auth.DefaultProject(projects)
		if chosen == nil {
			rep.ok("no default project — continuing without one")
			return nil, nil
		}
	}

	if err := recordActiveProject(session, chosen.ProjectID, chosen.Name); err != nil {
		return nil, fmt.Errorf("could not record the active project: %w", err)
	}
	rep.ok("project %s", chosen.Key)
	return chosen, nil
}
