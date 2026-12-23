package commands

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"

	"orq/cli/custom/cmdtree"
)

// Index is what `orq commands` prints. Flags every command accepts are listed
// once in GlobalFlags, and the request-body input flags once in BodyFlags,
// rather than on each entry. Empty values are omitted.
type Index struct {
	GlobalFlags []IndexFlag  `json:"global_flags"`
	BodyFlags   []IndexFlag  `json:"body_flags"`
	Commands    []IndexEntry `json:"commands"`
}

// IndexEntry is one command in the index. A slim entry carries only Path and
// Short; a full one carries the rest, with Flags holding the command's own.
type IndexEntry struct {
	Path string `json:"path"`
	Use  string `json:"use,omitempty"`
	// Args is the Use line after the command name. Cobra validates arity with
	// a function that cannot be inspected, so the usage line is the spec.
	Args       string   `json:"args,omitempty"`
	Short      string   `json:"short"`
	Aliases    []string `json:"aliases,omitempty"`
	Group      string   `json:"group,omitempty"`
	Runnable   bool     `json:"runnable,omitempty"`
	Deprecated string   `json:"deprecated,omitempty"`
	// BodyInput means the command accepts every flag in Index.BodyFlags.
	BodyInput bool        `json:"body_input,omitempty"`
	Flags     []IndexFlag `json:"flags,omitempty"`
}

// IndexFlag is one flag a command accepts. A bool's "false" default is
// omitted along with every other empty value.
type IndexFlag struct {
	Name      string `json:"name"`
	Shorthand string `json:"shorthand,omitempty"`
	Type      string `json:"type"`
	Default   string `json:"default,omitempty"`
	Usage     string `json:"usage"`
}

// NewCommandsCommand lists the commands for scripts and agents: a slim list of
// every runnable command by default, full detail for one command on request.
func NewCommandsCommand() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "commands [command-path...]",
		Short: "List the commands and their flags, for scripts and agents",
		Long: "List every runnable command with its path and short help.\n\n" +
			"Pass the path of one command for its full entry: usage line, aliases, help group and flags, " +
			"e.g. `orq commands traces list-spans`. A group path such as `orq commands traces` lists that " +
			"subtree the slim way; a command that also runs on its own, such as `orq commands connect`, " +
			"keeps its full entry. --flags gives the full entry for every command listed.\n\n" +
			"With -o json the result is an object: `global_flags`, accepted by every command, " +
			"`body_flags`, accepted by every command marked `body_input`, and `commands`. " +
			"`orq --help -o json` and `orq <cmd> --help -o json` print the same index.",
		Example: "  orq commands -o json | jq -r '.commands[].path'\n" +
			"  orq commands traces list-spans -o json\n" +
			"  orq commands --flags -o json",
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
			return WriteIndex(cmd, target, all)
		},
	}
	cmd.Flags().BoolVar(&all, "flags", false, "Give the full entry, flags included, for every command listed")
	return cmd
}

// WriteIndex renders target's part of the index: the friendly list for a
// person at a terminal, otherwise the structured index through the configured
// formatter. `orq --help -o json` reaches it too, through the help function. A
// hidden target is a usage error on both paths, since the index leaves it out.
func WriteIndex(cmd, target *cobra.Command, all bool) error {
	for c := target; c != nil; c = c.Parent() {
		if c.Hidden {
			return noCommandAt(strings.TrimPrefix(cmdtree.Path(target), cmdtree.RootName+" "))
		}
	}
	index := CommandIndex(target, all || !hasVisibleChildren(target))
	if !wantsHumanView(cmd) {
		return emit(index)
	}
	w := tabwriter.NewWriter(bartolocli.Stdout, 0, 0, 2, ' ', 0)
	for _, e := range index.Commands {
		fmt.Fprintf(w, "%s\t%s\n", e.Path, e.Short)
	}
	return w.Flush()
}

func hasVisibleChildren(c *cobra.Command) bool {
	for _, child := range c.Commands() {
		if !child.Hidden {
			return true
		}
	}
	return false
}

func noCommandAt(path string) error {
	return bartolocli.NewUsageError(fmt.Errorf(
		"no command at %q; run `orq commands` for the full list", path))
}

// CommandIndex returns the shared flags and target's subtree in path order. A
// hidden command is left out along with its subtree. With full, every visible
// command gets its full entry; without it, only runnable commands are listed,
// each with just its path and short help. A target that runs on its own keeps
// its full entry either way, so giving a command its first subcommand does not
// take its flags out of the index.
func CommandIndex(target *cobra.Command, full bool) Index {
	root := target.Root()
	index := Index{GlobalFlags: []IndexFlag{helpFlag}, BodyFlags: bodyFlags(root), Commands: []IndexEntry{}}
	for _, f := range cmdtree.LocalFlags(root) {
		if f.Global && !f.Hidden {
			index.GlobalFlags = append(index.GlobalFlags, indexFlag(f))
		}
	}
	sortFlags(index.GlobalFlags)
	visibleWalk(target, func(c *cobra.Command, path string) {
		if !full && !(c == target && c.HasParent() && c.Runnable()) {
			if c.Runnable() {
				index.Commands = append(index.Commands, IndexEntry{Path: path, Short: c.Short})
			}
			return
		}
		use := cmdtree.Use(c)
		args := ""
		if i := strings.IndexByte(use, ' '); i >= 0 {
			args = strings.TrimSpace(use[i+1:])
		}
		flags, bodyInput := foldBodyFlags(indexFlags(c), index.BodyFlags)
		index.Commands = append(index.Commands, IndexEntry{
			Path:       path,
			Use:        use,
			Args:       args,
			Short:      c.Short,
			Aliases:    c.Aliases,
			Group:      sectionOf(c),
			Runnable:   c.Runnable(),
			Deprecated: c.Deprecated,
			BodyInput:  bodyInput,
			Flags:      flags,
		})
	})
	return index
}

// sectionOf is the help section a command belongs to: its own, or that of the
// nearest parent that has one. Bartolo sections a generated group, not the
// commands inside it.
func sectionOf(c *cobra.Command) string {
	for ; c != nil; c = c.Parent() {
		if c.GroupID != "" {
			return c.GroupID
		}
	}
	return ""
}

func visibleWalk(target *cobra.Command, visit func(*cobra.Command, string)) {
	cmdtree.Walk(target, func(c *cobra.Command, path string) bool {
		if c.Hidden {
			return false
		}
		visit(c, path)
		return true
	})
}

// bodyFlagNames are bartolo's request-body input flags, which every generated
// command that sends a body carries with the same usage text.
var bodyFlagNames = []string{"example", "from-file", "stdin"}

// bodyFlags returns the definition of each body-input flag that most commands
// share, taken from the whole tree so every subtree reports the same list. It
// is empty unless all of bodyFlagNames are found.
func bodyFlags(root *cobra.Command) []IndexFlag {
	counts := map[IndexFlag]int{}
	visibleWalk(root, func(c *cobra.Command, _ string) {
		for _, f := range indexFlags(c) {
			if slices.Contains(bodyFlagNames, f.Name) {
				counts[f]++
			}
		}
	})
	out := []IndexFlag{}
	for _, name := range bodyFlagNames {
		var best IndexFlag
		for f, n := range counts {
			if f.Name == name && (n > counts[best] || n == counts[best] && f.Usage < best.Usage) {
				best = f
			}
		}
		if best.Name == "" {
			return []IndexFlag{}
		}
		out = append(out, best)
	}
	return out
}

// foldBodyFlags drops the body flags from flags when the command carries every
// one of them exactly as listed, and reports whether it did. A command whose
// copy differs in any way keeps all of its flags.
func foldBodyFlags(flags, body []IndexFlag) ([]IndexFlag, bool) {
	if len(body) == 0 {
		return flags, false
	}
	for _, b := range body {
		if !slices.Contains(flags, b) {
			return flags, false
		}
	}
	kept := []IndexFlag{}
	for _, f := range flags {
		if !slices.Contains(body, f) {
			kept = append(kept, f)
		}
	}
	return kept, true
}

// helpFlag is cobra's -h/--help, which every command accepts. Cobra adds it
// only to the command that executes, so it is described here, once, among the
// global flags.
var helpFlag = IndexFlag{Name: "help", Shorthand: "h", Type: "bool", Usage: "help for the command"}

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
	return IndexFlag{Name: "version", Shorthand: short, Type: "bool", Usage: "version for " + cmdtree.RootName}, true
}

func sortFlags(flags []IndexFlag) {
	sort.Slice(flags, func(i, j int) bool { return flags[i].Name < flags[j].Name })
}

func indexFlag(f cmdtree.Flag) IndexFlag {
	def := f.Default
	if f.Type == "bool" && def == "false" {
		def = ""
	}
	return IndexFlag{Name: f.Name, Shorthand: f.Shorthand, Type: f.Type, Default: def, Usage: f.Usage}
}
