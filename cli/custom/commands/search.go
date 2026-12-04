package commands

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// SearchAPI maps an entity type to its generated list operation. Stable and rc
// binaries inject wrappers for their own generated client, as with TraceAPI, so
// the command compiles against both schemas. A type with no entry is reported
// as unavailable in that build rather than panicking.
type SearchAPI map[string]func(params *viper.Viper) (map[string]any, error)

// searchType describes how one entity type is listed. The names are the orq
// MCP's `search_entities` types, so an agent moving between the two keeps its
// vocabulary.
type searchType struct {
	name string
	// serverSearch is set when the list endpoint takes a `search` parameter.
	// The others are paged in full and matched here, until BACK-2485 gives
	// them the parameter.
	serverSearch bool
	// pageSize is the largest `limit` the endpoint accepts, used when paging a
	// list that is filtered client side.
	pageSize int
}

// searchTypes is in output order: the order `orq search` reports types in when
// none is named.
var searchTypes = []searchType{
	{name: "project", pageSize: 200},
	{name: "agent", pageSize: 200},
	{name: "deployment", pageSize: 50},
	{name: "prompt", pageSize: 200},
	{name: "dataset", serverSearch: true, pageSize: 50},
	{name: "experiment", pageSize: 50},
	{name: "evaluator", serverSearch: true, pageSize: 200},
	{name: "knowledge", serverSearch: true, pageSize: 300},
	{name: "memory_store", serverSearch: true, pageSize: 200},
	{name: "skill", serverSearch: true, pageSize: 50},
}

// searchTypeAliases accepts the CLI's own group names beside the MCP's type
// names, since `orq search --type evals` is what the rest of the CLI suggests.
var searchTypeAliases = map[string]string{
	"eval":           "evaluator",
	"knowledge_base": "knowledge",
	"kb":             "knowledge",
	"memory":         "memory_store",
}

const (
	searchDefaultLimit = 50
	searchMaxLimit     = 100
	searchConcurrency  = 5
)

// searchRow is one match, the same shape whichever list it came from.
type searchRow struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	Key         string `json:"key,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
	ProjectID   string `json:"project_id,omitempty"`
	Path        string `json:"path,omitempty"`
}

type searchTypeError struct {
	Type  string `json:"type"`
	Error string `json:"error"`
}

type searchResult struct {
	Object string      `json:"object"`
	Data   []searchRow `json:"data"`
	// Truncated names the types that have more matches than --limit returned.
	Truncated []string          `json:"truncated,omitempty"`
	Errors    []searchTypeError `json:"errors,omitempty"`
}

// NewSearchCommand builds `orq search`, the CLI counterpart of the orq MCP's
// `search_entities`.
func NewSearchCommand(api SearchAPI) *cobra.Command {
	var types []string
	limit := searchDefaultLimit
	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Find workspace entities by name, key or description",
		Long: strings.Join([]string{
			"Find projects, agents, deployments, prompts, datasets, experiments, evaluators, knowledge bases, memory stores and skills by name.",
			"",
			"The query is a case-insensitive substring matched against display name, key and description. With no query, every entity of the selected types is listed. With no --type, all ten types are searched.",
			"",
			"--limit applies per type. A type with more matches than that is named in `truncated`; narrow the query or raise --limit. When several types are searched and one cannot be read (for example a key without access to it), the others are still returned and the failure is listed in `errors`.",
			"",
			"Datasets, evaluators, knowledge bases, memory stores and skills are filtered by the API. The other types have no server-side search yet, so their full list is paged through and matched locally, which is slower in a large workspace.",
			"",
			"Types: " + strings.Join(searchTypeNames(), ", ") + ".",
		}, "\n"),
		Example: strings.Join([]string{
			"  orq search support",
			"  orq search support --type agent",
			"  orq search --type agent,deployment -o json -j 'data[].{type:type,key:key,id:id}'",
		}, "\n"),
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			selected, err := resolveSearchTypes(types)
			if err != nil {
				return bartolocli.NewUsageError(err)
			}
			if limit < 1 || limit > searchMaxLimit {
				return bartolocli.NewUsageError(fmt.Errorf("--limit must be between 1 and %d", searchMaxLimit))
			}
			query := ""
			if len(args) == 1 {
				query = strings.TrimSpace(args[0])
			}
			result, err := runSearch(api, selected, query, limit)
			if err != nil {
				return err
			}
			for _, e := range result.Errors {
				Warn("could not search %s: %s", e.Type, e.Error)
			}
			if wantsHumanView(cmd) {
				printSearchResult(result, query)
				return nil
			}
			return emit(result)
		},
	}
	cmd.Flags().StringSliceVar(&types, "type", nil, "Entity type to search; repeat or comma-separate for several (default: all)")
	cmd.Flags().IntVar(&limit, "limit", searchDefaultLimit, fmt.Sprintf("Maximum matches per type (1-%d)", searchMaxLimit))
	return cmd
}

func searchTypeNames() []string {
	names := make([]string, len(searchTypes))
	for i, t := range searchTypes {
		names[i] = t.name
	}
	return names
}

// resolveSearchTypes turns the --type values into search types, in the fixed
// output order and without duplicates. No value selects every type.
func resolveSearchTypes(values []string) ([]searchType, error) {
	if len(values) == 0 {
		return searchTypes, nil
	}
	wanted := map[string]bool{}
	for _, value := range values {
		name := normalizeSearchType(value)
		if name == "" {
			return nil, fmt.Errorf("unknown --type %q; valid types: %s", value, strings.Join(searchTypeNames(), ", "))
		}
		wanted[name] = true
	}
	selected := make([]searchType, 0, len(wanted))
	for _, t := range searchTypes {
		if wanted[t.name] {
			selected = append(selected, t)
		}
	}
	return selected, nil
}

// normalizeSearchType maps what a user would plausibly type (`agents`,
// `memory-stores`, `evals`) to a type name, or "" when nothing matches.
func normalizeSearchType(value string) string {
	name := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "-", "_")
	for _, candidate := range []string{name, strings.TrimSuffix(name, "s")} {
		if alias, ok := searchTypeAliases[candidate]; ok {
			candidate = alias
		}
		for _, t := range searchTypes {
			if t.name == candidate {
				return candidate
			}
		}
	}
	return ""
}

// runSearch searches each type concurrently and merges the results in type
// order. A failing type does not fail the others; the command only errors when
// nothing could be read at all.
func runSearch(api SearchAPI, types []searchType, query string, limit int) (searchResult, error) {
	type outcome struct {
		rows      []searchRow
		truncated bool
		err       error
	}
	outcomes := make([]outcome, len(types))
	sem := make(chan struct{}, searchConcurrency)
	var wg sync.WaitGroup
	for i, t := range types {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, t searchType) {
			defer wg.Done()
			defer func() { <-sem }()
			rows, truncated, err := searchOneType(api, t, query, limit)
			outcomes[i] = outcome{rows, truncated, err}
		}(i, t)
	}
	wg.Wait()

	result := searchResult{Object: "list", Data: []searchRow{}}
	var firstErr error
	for i, o := range outcomes {
		if o.err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("search %s: %w", types[i].name, o.err)
			}
			result.Errors = append(result.Errors, searchTypeError{Type: types[i].name, Error: o.err.Error()})
			continue
		}
		result.Data = append(result.Data, o.rows...)
		if o.truncated {
			result.Truncated = append(result.Truncated, types[i].name)
		}
	}
	if len(result.Errors) == len(types) {
		return searchResult{}, firstErr
	}
	return result, nil
}

// searchOneType returns up to limit matches of one type, and whether more
// exist. With server-side search the API does the matching and one page is
// usually enough; otherwise the list is paged until limit matches are found or
// it ends.
func searchOneType(api SearchAPI, t searchType, query string, limit int) ([]searchRow, bool, error) {
	list := api[t.name]
	if list == nil {
		return nil, false, errors.New("not available in this build")
	}
	filterHere := query != "" && !t.serverSearch
	needle := strings.ToLower(query)
	rows := []searchRow{}
	params := viper.New()
	if query != "" && t.serverSearch {
		params.Set("search", query)
	}
	seen := map[string]bool{}
	for {
		size := t.pageSize
		if !filterHere {
			size = min(size, limit-len(rows))
		}
		params.Set("limit", size)
		response, err := list(params)
		if err != nil {
			return nil, false, err
		}
		page := listEnvelopeData(response)
		hasMore, _ := response["has_more"].(bool)
		cursor := ""
		for i, item := range page {
			row := newSearchRow(t.name, item)
			cursor = row.ID
			if filterHere && !row.matches(needle) {
				continue
			}
			if len(rows) == limit {
				return rows, true, nil
			}
			rows = append(rows, row)
			if len(rows) == limit && !filterHere {
				return rows, hasMore || i < len(page)-1, nil
			}
		}
		// A repeated or missing cursor would loop forever on a server that
		// ignores starting_after.
		if !hasMore || cursor == "" || seen[cursor] {
			return rows, false, nil
		}
		seen[cursor] = true
		params.Set("starting-after", cursor)
	}
}

// newSearchRow reads the fields the list endpoints spell differently: the id is
// `_id`, `id` or `<type>_id`, and the name is `display_name` or `name`.
func newSearchRow(typeName string, item map[string]any) searchRow {
	str := func(keys ...string) string {
		for _, key := range keys {
			if s, ok := item[key].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	row := searchRow{
		Type:        typeName,
		ID:          str("_id", "id", typeName+"_id"),
		Key:         str("key"),
		DisplayName: str("display_name", "name"),
		Description: str("description"),
		Path:        str("path"),
	}
	if typeName != "project" {
		row.ProjectID = str("project_id")
	}
	return row
}

func (r searchRow) matches(needle string) bool {
	for _, field := range []string{r.DisplayName, r.Key, r.Description} {
		if strings.Contains(strings.ToLower(field), needle) {
			return true
		}
	}
	return false
}

// name is what a person recognises the entity by: its display name, or its key
// for the types that have no separate name.
func (r searchRow) name() string {
	if r.DisplayName != "" {
		return r.DisplayName
	}
	return r.Key
}

func printSearchResult(result searchResult, query string) {
	out := bartolocli.Stdout
	if len(result.Data) == 0 {
		if query == "" {
			fmt.Fprintln(out, "No entities found.")
		} else {
			fmt.Fprintf(out, "No entities match %q.\n", query)
		}
		return
	}
	table := make([]tableRow, 0, len(result.Data))
	for _, r := range result.Data {
		key := r.Key
		if key == r.name() {
			key = ""
		}
		table = append(table, tableRow{cells: []string{r.Type, r.name(), key, paint(ansiDim, r.ID)}})
	}
	printTable(out, []string{"TYPE", "NAME", "KEY", "ID"}, table)
	if len(result.Truncated) > 0 {
		fmt.Fprintln(out, paint(ansiDim, "\nMore matches exist for: "+strings.Join(result.Truncated, ", ")+". Narrow the query or raise --limit."))
	}
}
