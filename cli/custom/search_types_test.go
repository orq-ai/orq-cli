package custom

import (
	"testing"

	"orq/cli/custom/commands"
)

// `orq search` hard-codes, per type, the command group that lists it, and pages
// that list with limit and starting-after. Those are facts of the schema, so
// this fails when a regeneration changes one.
func TestSearchTypesMatchTheGeneratedListCommands(t *testing.T) {
	root := buildRoot(t)
	for _, st := range commands.SearchTypes() {
		group := childCommand(root, st.Group)
		if group == nil {
			t.Errorf("%s: no `orq %s` command group", st.Name, st.Group)
			continue
		}
		list := childCommand(group, "list")
		if list == nil {
			// The evaluator listing is `all` until the schema renames it (RES-2007).
			list = childCommand(group, "all")
		}
		if list == nil {
			t.Errorf("%s: `orq %s` has no list command", st.Name, st.Group)
			continue
		}
		for _, flag := range []string{"limit", "starting-after"} {
			if list.Flags().Lookup(flag) == nil {
				t.Errorf("%s: `orq %s %s` has no --%s, which `orq search` pages with", st.Name, st.Group, list.Name(), flag)
			}
		}
	}
}
