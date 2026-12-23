package custom

import (
	"errors"
	"sort"
	"testing"

	"orq/cli/custom/gitlink"
	"orq/cli/custom/launch"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
)

// takesAnyArgs is the whole list of runnable commands allowed to accept
// positionals without a validator. Kept apart from acceptsAnyArgs in
// register.go on purpose: widening that map has to be repeated here, with a
// reason, so a reviewer sees it.
func takesAnyArgs() map[string]string {
	m := map[string]string{
		"launch":         "group that prints help; its agent subcommands are the passthroughs",
		"orqi":           "passthrough: forwards its argv to orqi",
		"connect":        "takes any number of agent and capability names",
		"connect status": "takes any number of agent and capability names",
		"disconnect":     "takes any number of agent and capability names",
		"hook deliver":   "hidden git-hook plumbing: must never fail inside a hook",
	}
	for _, name := range gitlink.HookNames {
		m["hook "+name] = "passthrough: the installed git hook forwards git's \"$@\""
	}
	for _, def := range launch.Agents() {
		m["launch "+def.Name] = "passthrough: forwards its argv to the agent"
	}
	return m
}

// Cobra rejects stray positionals only at the root; any command below it with
// no Args validator accepts them, so `orq doctor extra` ran doctor and exited
// 0. Every runnable command must now state a policy, or be on the list above.
func TestEveryRunnableCommandHasAnArgsPolicy(t *testing.T) {
	root := buildRoot(t)
	allowed := takesAnyArgs()
	seen := map[string]bool{}

	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			walk(sub)
		}
		if !c.HasParent() || !c.Runnable() {
			return
		}
		path := commandPath(c)
		if _, ok := allowed[path]; ok {
			seen[path] = true
			if err := c.ValidateArgs([]string{"extra"}); err != nil {
				t.Errorf("%q is allowed any positionals but rejects one: %v", path, err)
			}
			return
		}
		if c.Args == nil {
			t.Errorf("%q has no Args validator and is not in takesAnyArgs: it would accept stray positionals and exit 0", path)
		}
	}
	walk(root)

	var stale []string
	for path := range allowed {
		if !seen[path] {
			stale = append(stale, path)
		}
	}
	sort.Strings(stale)
	for _, path := range stale {
		t.Errorf("takesAnyArgs lists %q, which is not a runnable command in the tree", path)
	}
}

// The commands the RES-2030 review found accepting anything now refuse an
// extra positional with a usage error, which run.go maps to exit 2.
func TestCommandsWithoutPositionalsRejectExtraArgs(t *testing.T) {
	root := buildRoot(t)
	for _, path := range [][]string{
		{"doctor"}, {"status"}, {"setup"}, {"man-pages"},
		{"auth", "login"}, {"auth", "logout"}, {"auth", "whoami"},
		{"workspace", "list"}, {"mcp"}, {"mcp", "list"},
	} {
		cmd, _, err := root.Find(path)
		if err != nil {
			t.Fatalf("find %v: %v", path, err)
		}
		err = cmd.ValidateArgs([]string{"extra"})
		var usage *bartolocli.UsageError
		if !errors.As(err, &usage) {
			t.Errorf("%q with an extra positional: err = %v, want a usage error", commandPath(cmd), err)
		}
	}
}
