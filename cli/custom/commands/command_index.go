package commands

import (
	"fmt"
	"strings"
	"text/tabwriter"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"

	"orq/cli/custom/cmdtree"
)

// IndexEntry is one command in `orq commands`. Every key is always present
// (empty string, false or [] rather than omitted), so a script can read any
// field of any entry without guarding for its absence.
type IndexEntry struct {
	Path string `json:"path"`
	Use  string `json:"use"`
	// Args is the Use line after the command name. Cobra validates arity with
	// a function that cannot be inspected, so the usage line is the spec.
	Args       string      `json:"args"`
	Short      string      `json:"short"`
	Aliases    []string    `json:"aliases"`
	Group      string      `json:"group"`
	Runnable   bool        `json:"runnable"`
	Deprecated string      `json:"deprecated"`
	Flags      []IndexFlag `json:"flags"`
}

// IndexFlag is one flag a command accepts, its own or inherited.
type IndexFlag struct {
	Name      string `json:"name"`
	Shorthand string `json:"shorthand"`
	Type      string `json:"type"`
	Default   string `json:"default"`
	Usage     string `json:"usage"`
	Required  bool   `json:"required"`
	// Global marks a persistent flag declared on the root, accepted by every
	// command.
	Global bool `json:"global"`
}

// NewCommandsCommand lists every visible command with its flags, so an agent
// can learn the whole CLI from one call instead of crawling --help pages.
func NewCommandsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "commands [command-path...]",
		Short: "List every command and its flags, for scripts and agents",
		Long: "List every visible command with its usage line, aliases, help group and flags.\n\n" +
			"Pass a command path to list only that subtree, e.g. `orq commands traces`.\n" +
			"With -o json the result is an array with one object per command; " +
			"`orq --help -o json` prints the same index.",
		Example: "  orq commands -o json | jq '.[].path'\n" +
			"  orq commands traces -o json | jq '.[] | select(.path==\"orq traces list-spans\")'",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			target := cmd.Root()
			if len(args) > 0 {
				found, rest, err := target.Find(args)
				if err != nil || len(rest) > 0 || found.Hidden {
					return bartolocli.NewUsageError(fmt.Errorf(
						"no command at %q; run `orq commands` for the full list", strings.Join(args, " ")))
				}
				target = found
			}
			return WriteIndex(cmd, target)
		},
	}
}

// WriteIndex renders target's subtree: the friendly list for a person at a
// terminal, otherwise the structured index through the configured formatter.
// `orq --help -o json` reaches it too, through the help function.
func WriteIndex(cmd, target *cobra.Command) error {
	entries := CommandIndex(target)
	if !wantsHumanView(cmd) {
		return emit(entries)
	}
	w := tabwriter.NewWriter(bartolocli.Stdout, 0, 0, 2, ' ', 0)
	for _, e := range entries {
		fmt.Fprintf(w, "%s\t%s\n", e.Path, e.Short)
	}
	return w.Flush()
}

// CommandIndex returns target and every visible command under it, in path
// order. A hidden command is left out along with its subtree.
func CommandIndex(target *cobra.Command) []IndexEntry {
	// Cobra adds --version to the root and -h/--help to a command only when
	// that command executes, so without this the index would list them for
	// whichever command happened to run. Every command accepts --help.
	target.Root().InitDefaultVersionFlag()
	entries := []IndexEntry{}
	cmdtree.Walk(target, func(c *cobra.Command, path string) bool {
		if c.Hidden {
			return false
		}
		c.InitDefaultHelpFlag()
		use := cmdtree.Use(c)
		args := ""
		if i := strings.IndexByte(use, ' '); i >= 0 {
			args = strings.TrimSpace(use[i+1:])
		}
		entries = append(entries, IndexEntry{
			Path:       path,
			Use:        use,
			Args:       args,
			Short:      c.Short,
			Aliases:    append([]string{}, c.Aliases...),
			Group:      c.GroupID,
			Runnable:   c.Runnable(),
			Deprecated: c.Deprecated,
			Flags:      indexFlags(c),
		})
		return true
	})
	return entries
}

func indexFlags(c *cobra.Command) []IndexFlag {
	out := []IndexFlag{}
	for _, set := range [][]cmdtree.Flag{cmdtree.LocalFlags(c), cmdtree.InheritedFlags(c)} {
		for _, f := range set {
			if f.Hidden {
				continue
			}
			out = append(out, IndexFlag{
				Name:      f.Name,
				Shorthand: f.Shorthand,
				Type:      f.Type,
				Default:   f.Default,
				Usage:     f.Usage,
				Required:  f.Required,
				Global:    f.Global,
			})
		}
	}
	return out
}
