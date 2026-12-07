// Package cmdtree walks the registered cobra command tree. It is shared by
// cmd/surface-dump (the surface.json gate) and `orq commands` (the
// machine-readable index), so the two can never disagree on which commands
// exist, in what order, under which path, or with which flags.
package cmdtree

import (
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// RootName is the name every path starts with. The root command's own name
// and Use come from argv, which would make a path depend on how the binary
// was invoked (`go run`, `/tmp/sd`, an npm shim); both are pinned to this.
const RootName = "orq"

// Path is cmd's space-separated path from the root, rooted at RootName.
func Path(cmd *cobra.Command) string {
	if !cmd.HasParent() {
		return RootName
	}
	return Path(cmd.Parent()) + " " + cmd.Name()
}

// Use is cmd's usage line, with the root's argv-derived Use pinned to RootName.
func Use(cmd *cobra.Command) string {
	if !cmd.HasParent() {
		return RootName
	}
	return cmd.Use
}

// Walk visits cmd and then its descendants depth-first, children in name
// order, passing each command's Path. Returning false from visit skips that
// command's subtree. Hidden commands are visited: filtering is the caller's.
func Walk(cmd *cobra.Command, visit func(c *cobra.Command, path string) bool) {
	walk(cmd, Path(cmd), visit)
}

func walk(cmd *cobra.Command, path string, visit func(*cobra.Command, string) bool) {
	if !visit(cmd, path) {
		return
	}
	children := append([]*cobra.Command(nil), cmd.Commands()...)
	sort.Slice(children, func(i, j int) bool { return children[i].Name() < children[j].Name() })
	for _, c := range children {
		walk(c, strings.TrimSpace(path+" "+c.Name()), visit)
	}
}

// Flag describes one flag as a command accepts it.
type Flag struct {
	Name      string
	Shorthand string
	Type      string
	Default   string
	Usage     string
	// Required is cobra's MarkFlagRequired annotation. Generated commands
	// state required body fields in their help text instead, so this is set
	// only for flags a command enforces through cobra.
	Required bool
	Hidden   bool
	// Inherited is true for a persistent flag declared on an ancestor.
	Inherited bool
	// Global is true for a persistent flag declared on the root, which every
	// command accepts. It is set on the root's own entry too.
	Global bool
}

// LocalFlags are the flags declared on cmd itself, persistent ones included,
// sorted by name.
func LocalFlags(cmd *cobra.Command) []Flag {
	return collect(cmd, cmd.LocalFlags(), false)
}

// InheritedFlags are the persistent flags cmd takes from its ancestors,
// sorted by name. The root's are marked Global.
func InheritedFlags(cmd *cobra.Command) []Flag {
	return collect(cmd, cmd.InheritedFlags(), true)
}

func collect(cmd *cobra.Command, fs *pflag.FlagSet, inherited bool) []Flag {
	globals := cmd.Root().PersistentFlags()
	var out []Flag
	fs.VisitAll(func(f *pflag.Flag) {
		req := f.Annotations[cobra.BashCompOneRequiredFlag]
		out = append(out, Flag{
			Name:      f.Name,
			Shorthand: f.Shorthand,
			Type:      f.Value.Type(),
			Default:   f.DefValue,
			Usage:     f.Usage,
			Required:  len(req) > 0 && req[0] == "true",
			Hidden:    f.Hidden,
			Inherited: inherited,
			Global:    globals.Lookup(f.Name) == f,
		})
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
