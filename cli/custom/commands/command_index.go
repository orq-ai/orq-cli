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
				if err != nil || len(rest) > 0 {
					return noCommandAt(strings.Join(args, " "))
				}
				target = found
			}
			return WriteIndex(cmd, target)
		},
	}
}

// WriteIndex renders target's subtree: the friendly list for a person at a
// terminal, otherwise the structured index through the configured formatter.
// `orq --help -o json` reaches it too, through the help function. A hidden
// target is a usage error on both paths, since the index leaves it out.
func WriteIndex(cmd, target *cobra.Command) error {
	for c := target; c != nil; c = c.Parent() {
		if c.Hidden {
			return noCommandAt(strings.TrimPrefix(cmdtree.Path(target), cmdtree.RootName+" "))
		}
	}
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

func noCommandAt(path string) error {
	return bartolocli.NewUsageError(fmt.Errorf(
		"no command at %q; run `orq commands` for the full list", path))
}

// CommandIndex returns the global flags, and target and every visible command
// under it in path order. A hidden command is left out along with its subtree.
func CommandIndex(target *cobra.Command) Index {
	index := Index{GlobalFlags: []IndexFlag{helpFlag}, Commands: []IndexEntry{}}
	for _, f := range cmdtree.LocalFlags(target.Root()) {
		if f.Global && !f.Hidden {
			index.GlobalFlags = append(index.GlobalFlags, indexFlag(f))
		}
	}
	sortFlags(index.GlobalFlags)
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

// helpFlag is cobra's -h/--help, which every command accepts. Cobra adds it
// only to the command that executes, so it is described here, once, among the
// global flags.
var helpFlag = IndexFlag{Name: "help", Shorthand: "h", Type: "bool", Default: "false", Usage: "help for the command"}

func indexFlags(c *cobra.Command) []IndexFlag {
	out := []IndexFlag{}
	for _, f := range cmdtree.LocalFlags(c) {
		if !f.Global && !f.Hidden && f.Name != helpFlag.Name {
			out = append(out, indexFlag(f))
		}
	}
	if v, ok := versionFlag(c); ok {
		out = append(out, v)
	}
	sortFlags(out)
	return out
}

// versionFlag describes the root's --version, which cobra adds only when the
// root executes, so the root's entry does not depend on which command ran.
func versionFlag(c *cobra.Command) (IndexFlag, bool) {
	if c.HasParent() || c.Version == "" || c.Flags().Lookup("version") != nil {
		return IndexFlag{}, false
	}
	short := "v"
	if c.Flags().ShorthandLookup("v") != nil {
		short = ""
	}
	return IndexFlag{Name: "version", Shorthand: short, Type: "bool", Default: "false", Usage: "version for " + cmdtree.RootName}, true
}

func sortFlags(flags []IndexFlag) {
	sort.Slice(flags, func(i, j int) bool { return flags[i].Name < flags[j].Name })
}

func indexFlag(f cmdtree.Flag) IndexFlag {
	return IndexFlag{Name: f.Name, Shorthand: f.Shorthand, Type: f.Type, Default: f.Default, Usage: f.Usage}
}
