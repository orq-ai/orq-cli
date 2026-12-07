package launch

import (
	"context"
	"fmt"
	"io"
	"os"

	"orq/cli/custom/gitlink"
)

// linkCommits installs the commit-linking git hooks in the repository launch
// runs in, but only where that edits no hook the user wrote. It prints one line
// when it installs them, and one when the repository needs them added by hand.
// Outside a repository it does nothing.
func linkCommits(w io.Writer, dryRun bool) {
	ctx := context.Background()
	binary, _ := os.Executable()
	report, skipped, err := gitlink.AutoInstall(ctx, "", binary, dryRun)
	if err != nil {
		return
	}
	if skipped != "" {
		if status, err := gitlink.Status(ctx, ""); err == nil && allLinked(status.Hooks) {
			return
		}
		fmt.Fprintf(w, "commit linking: not set up here (%s); run 'orq threads git setup' to add it\n", skipped)
		return
	}
	installed := false
	for _, h := range report.Hooks {
		switch h.Status {
		case gitlink.StatusInstalled, gitlink.StatusUpdated:
			installed = true
		case gitlink.StatusManual:
			fmt.Fprintf(w, "commit linking: could not write the %s hook (%s)\n", h.Hook, h.Reason)
		}
	}
	if !installed {
		return
	}
	verb := "installed"
	if dryRun {
		verb = "would install"
	}
	fmt.Fprintf(w, "commit linking: %s git hooks in %s (undo: orq threads git remove)\n", verb, report.Repo)
}

func allLinked(hooks []gitlink.HookResult) bool {
	for _, h := range hooks {
		if h.Status != gitlink.StatusInstalled {
			return false
		}
	}
	return len(hooks) > 0
}
