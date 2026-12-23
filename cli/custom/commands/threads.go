package commands

import (
	"fmt"
	"os"
	"strings"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"

	"orq/cli/custom/gitlink"
)

func NewThreadsCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "threads",
		Short: "Work with coding-agent threads",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	root.AddCommand(newThreadsGitCommand())
	return root
}

func newThreadsGitCommand() *cobra.Command {
	var repo string
	cmd := &cobra.Command{
		Use:   "git",
		Short: "Link a repo's commits and merges to the coding-agent threads that made them",
		Long: `Links commits and local merges to the coding-agent thread open in the repo at
the time. A linked commit gets an orq:<thread id> note under refs/notes/orq.

Every subcommand runs against the current directory's repository, or the one
named by --repo.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.PersistentFlags().StringVar(&repo, "repo", "", "Run against this repository instead of the current directory")
	cmd.AddCommand(
		newThreadsGitSetupCommand(&repo),
		newThreadsGitRemoveCommand(&repo),
		newThreadsGitStatusCommand(&repo),
		newThreadsGitNotesCommand(&repo),
	)
	return cmd
}

func newThreadsGitSetupCommand(repo *string) *cobra.Command {
	var pushNotes, dryRun bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Install the git hooks that link commits and merges to threads",
		Long: `Installs post-commit, pre-merge-commit, post-merge and pre-push hooks in the
repository. A commit or local merge made while a coding-agent session is open
in the repo is linked to that session's thread, and the commit gets an
orq:<thread id> note under refs/notes/orq.

A hook that already exists is kept: orq appends a delimited block to it, and
re-running replaces only that block. If the repository sets core.hooksPath
(Husky, lefthook), no file is edited and the lines to add are printed instead.

Notes stay local unless --push-notes is set, which pushes refs/notes/orq along
with each git push. --dry-run prints every hook file and git config change
without writing anything.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			binary, _ := os.Executable()
			report, err := gitlink.Install(cmd.Context(), *repo, binary, dryRun)
			if err != nil {
				return err
			}
			if pushNotes {
				change, err := gitlink.SetPushNotes(cmd.Context(), *repo, true, dryRun)
				if err != nil {
					return fmt.Errorf("could not set %s: %w", gitlink.PushNotesConfig, err)
				}
				report.Config = append(report.Config, change)
			}
			return reportGitChanges(cmd, report, false)
		},
	}
	cmd.Flags().BoolVar(&pushNotes, "push-notes", false, "Push refs/notes/orq along with git push")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the hook files and git config changes without writing them")
	return cmd
}

func newThreadsGitRemoveCommand(repo *string) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Remove the orq blocks from the repository's git hooks",
		Long: `Removes only the delimited orq blocks from the repository's hooks, and deletes a
hook file that held nothing else. Notes already written stay in refs/notes/orq.
--dry-run prints what would be removed without writing anything.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := gitlink.Uninstall(cmd.Context(), *repo, dryRun)
			if err != nil {
				return err
			}
			return reportGitChanges(cmd, report, true)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print what would be removed without writing anything")
	return cmd
}

func newThreadsGitStatusCommand(repo *string) *cobra.Command {
	return &cobra.Command{
		Use:          "status",
		Short:        "Show which git hooks link commits to threads in this repository",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := gitlink.Status(cmd.Context(), *repo)
			if err != nil {
				return err
			}
			if !wantsHumanView(cmd) {
				return emit(report)
			}
			rep := newReporter(false)
			rep.w = bartolocli.Stdout
			rep.info("hooks directory: %s", report.HooksDir)
			if report.HooksPath != "" {
				rep.info("core.hooksPath is set (%s); orq does not edit hooks there", report.HooksPath)
			}
			for _, h := range report.Hooks {
				printGitHookState(rep, h)
			}
			if report.PushNotes {
				rep.ok("refs/notes/orq is pushed along with git push (git config %s)", gitlink.PushNotesConfig)
			} else {
				rep.info("notes stay local (git config %s is off)", gitlink.PushNotesConfig)
			}
			return nil
		},
	}
}

func newThreadsGitNotesCommand(repo *string) *cobra.Command {
	var commit string
	cmd := &cobra.Command{
		Use:   "notes",
		Short: "List the commits that carry an orq thread note",
		Long: `Lists the commits that have an entry under refs/notes/orq with the thread ids
each one links to. --commit shows one commit's note instead.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := gitlink.Notes(cmd.Context(), *repo, commit)
			if err != nil {
				return err
			}
			if !wantsHumanView(cmd) {
				return emit(report)
			}
			if len(report.Entries) == 0 {
				newReporter(false).info("no commits carry an orq note")
				return nil
			}
			for _, e := range report.Entries {
				threads := "no orq note"
				if len(e.Threads) > 0 {
					threads = strings.Join(e.Threads, ", ")
				}
				fmt.Fprintf(bartolocli.Stdout, "%s  %s  %s\n", e.Short, e.Subject, threads)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&commit, "commit", "", "Show the note on this commit instead of listing every note")
	return cmd
}

func reportGitChanges(cmd *cobra.Command, report *gitlink.Report, remove bool) error {
	rep := newReporter(false)
	if report.DryRun {
		rep.info("dry run: nothing is written")
	}
	printGitHookReport(rep, report, remove)
	for _, c := range report.Config {
		if report.DryRun {
			rep.info("would run: git config %s %s", c.Key, c.Value)
		} else if c.Key == gitlink.PushNotesConfig {
			rep.ok("refs/notes/orq is pushed along with git push (git config %s)", gitlink.PushNotesConfig)
		}
	}
	if wantsHumanView(cmd) {
		return nil
	}
	return emit(report)
}

// printGitHookReport prints what an install or removal did to each hook.
func printGitHookReport(rep *reporter, report *gitlink.Report, remove bool) {
	if report.HooksPath != "" {
		printManualGitHooks(rep, report, remove)
	} else {
		for _, h := range report.Hooks {
			if report.Manager != "" && h.Status == gitlink.StatusManual {
				rep.warn("%s: not edited (%s)", h.Hook, h.Reason)
				continue
			}
			printGitHookResult(rep, h, report.DryRun)
		}
		if report.Manager != "" && !remove {
			fmt.Fprint(bartolocli.Stderr, gitlink.ManagerInstructions(report.Manager))
		}
	}
}

func printGitHookResult(rep *reporter, h gitlink.HookResult, dryRun bool) {
	if dryRun {
		printGitHookPlan(rep, h)
		return
	}
	switch h.Status {
	case gitlink.StatusInstalled, gitlink.StatusUpdated, gitlink.StatusUnchanged, gitlink.StatusRemoved:
		rep.ok("%s: %s", h.Hook, h.Status)
		if h.Reason != "" {
			rep.warn("%s: %s", h.Hook, h.Reason)
		}
	case gitlink.StatusAbsent:
		rep.info("%s: no orq block", h.Hook)
	case gitlink.StatusManual:
		printManualGitHook(rep, h)
	}
}

func printGitHookPlan(rep *reporter, h gitlink.HookResult) {
	switch h.Status {
	case gitlink.StatusInstalled:
		rep.info("%s: would create %s", h.Hook, h.Path)
	case gitlink.StatusUpdated:
		rep.info("%s: would add the orq block to %s", h.Hook, h.Path)
	case gitlink.StatusUnchanged:
		rep.info("%s: already up to date", h.Hook)
	case gitlink.StatusRemoved:
		if h.Reason != "" {
			rep.info("%s: would remove %s (%s)", h.Hook, h.Path, h.Reason)
		} else {
			rep.info("%s: would remove the orq block from %s", h.Hook, h.Path)
		}
	case gitlink.StatusAbsent:
		rep.info("%s: no orq block", h.Hook)
	case gitlink.StatusManual:
		printManualGitHook(rep, h)
	}
	if h.Block != "" {
		for _, line := range strings.Split(strings.TrimRight(h.Block, "\n"), "\n") {
			fmt.Fprintf(bartolocli.Stderr, "    %s\n", line)
		}
	}
}

func printManualGitHook(rep *reporter, h gitlink.HookResult) {
	rep.warn("%s: not edited (%s). Add this line to it yourself:", h.Hook, h.Reason)
	fmt.Fprintf(bartolocli.Stderr, "    %s\n", gitlink.ManualLine(h.Hook))
}

func printGitHookState(rep *reporter, h gitlink.HookResult) {
	detail := ""
	if h.Reason != "" {
		detail = " (" + h.Reason + ")"
	}
	if h.Status == gitlink.StatusInstalled {
		rep.ok("%s: installed%s", h.Hook, detail)
		return
	}
	rep.warn("%s: %s%s", h.Hook, h.Status, detail)
}

func printManualGitHooks(rep *reporter, report *gitlink.Report, remove bool) {
	action := "Add"
	if remove {
		action = "Remove"
	}
	if report.Manager != "" && !remove {
		rep.warn("core.hooksPath is set (%s, %s), so no hook file is edited.", report.HooksPath, report.Manager)
		fmt.Fprint(bartolocli.Stderr, gitlink.ManagerInstructions(report.Manager))
		return
	}
	rep.warn("core.hooksPath is set (%s), so no hook file is edited. %s these lines in your hook files:", report.HooksPath, action)
	for _, h := range report.Hooks {
		fmt.Fprintf(bartolocli.Stderr, "  %s:\n    %s\n", h.Hook, gitlink.ManualLine(h.Hook))
	}
}
