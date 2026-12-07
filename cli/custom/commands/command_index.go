package commands

import (
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"

	"orq/cli/custom/cmdtree"
)

// Index is what `orq commands` prints. The root's persistent flags are
// accepted by every command, so they are listed once in GlobalFlags rather
// than on each entry. Every key is always present (empty string, false or []
// rather than omitted).
type Index struct {
	GlobalFlags []IndexFlag  `json:"global_flags"`
	Commands    []IndexEntry `json:"commands"`
}

// IndexEntry is one command in the index. Flags are the command's own.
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

// IndexFlag is one flag a command accepts.
type IndexFlag struct {
	Name      string `json:"name"`
	Shorthand string `json:"shorthand"`
	Type      string `json:"type"`
	Default   string `json:"default"`
	Usage     string `json:"usage"`
}

// NewCommandsCommand lists every visible command with its flags, so an agent
// can learn the whole CLI from one call instead of crawling --help pages.
func NewCommandsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "commands [command-path...]",
		Short: "List every command and its flags, for scripts and agents",
		Long: "List every visible command with its usage line, aliases, help group and flags.\n\n" +
			"Pass a command path to list only that subtree, e.g. `orq commands traces`.\n" +
			"With -o json the result is an object: `global_flags`, accepted by every command, " +
			"and `commands`, one object per command with its own flags; " +
			"`orq --help -o json` prints the same index.",
		Example: "  orq commands -o json | jq '.commands[].path'\n" +
			"  orq commands traces -o json | jq '.commands[] | select(.path==\"orq traces list-spans\")'",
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
	index := CommandIndex(target)
	if !wantsHumanView(cmd) {
		return emit(index)
	}
	w := tabwriter.NewWriter(bartolocli.Stdout, 0, 0, 2, ' ', 0)
	for _, e := range index.Commands {
		fmt.Fprintf(w, "%s\t%s\n", e.Path, e.Short)
	}
	return w.Flush()
}

// CommandIndex returns the global flags, and target and every visible command
// under it in path order. A hidden command is left out along with its subtree.
func CommandIndex(target *cobra.Command) Index {
	index := Index{GlobalFlags: []IndexFlag{}, Commands: []IndexEntry{}}
	for _, f := range cmdtree.LocalFlags(target.Root()) {
		if f.Global && !f.Hidden {
			index.GlobalFlags = append(index.GlobalFlags, indexFlag(f))
		}
	}
	cmdtree.Walk(target, func(c *cobra.Command, path string) bool {
		if c.Hidden {
			return false
		}
		use := cmdtree.Use(c)
		args := ""
		if i := strings.IndexByte(use, ' '); i >= 0 {
			args = strings.TrimSpace(use[i+1:])
		}
		index.Commands = append(index.Commands, IndexEntry{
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
	return index
}

func indexFlags(c *cobra.Command) []IndexFlag {
	out := []IndexFlag{}
	for _, f := range cmdtree.LocalFlags(c) {
		if !f.Global && !f.Hidden {
			out = append(out, indexFlag(f))
		}
	}
	out = append(out, implicitFlags(c)...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// implicitFlags are the flags cobra adds to a command only when that command
// executes: -h/--help on every command, --version on a root with a Version.
// They are described here rather than added, so building the index leaves the
// tree as it found it and lists them for every command, not just the one run.
func implicitFlags(c *cobra.Command) []IndexFlag {
	name := c.DisplayName()
	if !c.HasParent() {
		name = cmdtree.RootName
	}
	var out []IndexFlag
	if c.Flags().Lookup("help") == nil {
		out = append(out, IndexFlag{Name: "help", Shorthand: "h", Type: "bool", Default: "false", Usage: "help for " + name})
	}
	if !c.HasParent() && c.Version != "" && c.Flags().Lookup("version") == nil {
		short := "v"
		if c.Flags().ShorthandLookup("v") != nil {
			short = ""
		}
		out = append(out, IndexFlag{Name: "version", Shorthand: short, Type: "bool", Default: "false", Usage: "version for " + name})
	}
	return out
}

func indexFlag(f cmdtree.Flag) IndexFlag {
	return IndexFlag{Name: f.Name, Shorthand: f.Shorthand, Type: f.Type, Default: f.Default, Usage: f.Usage}
}
