package commands

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// ListFunc is one generated list operation, reduced to its decoded response.
type ListFunc func(params *viper.Viper) (map[string]any, error)

// ListOp adapts a generated list operation to a ListFunc. It is generic over
// the response type so this package does not import the HTTP client.
func ListOp[R any](op func(*viper.Viper) (R, map[string]any, error)) ListFunc {
	return func(params *viper.Viper) (map[string]any, error) {
		_, decoded, err := op(params)
		return decoded, err
	}
}

// SearchAPI maps an entity type name to its list operation. A type with no
// entry is reported as unavailable in that build.
type SearchAPI map[string]ListFunc

// GeneratedAPI is every schema-generated operation the hand-written commands
// call. The stable and rc binaries each fill it from their own generated
// client; the zero value is valid and leaves those commands unavailable.
type GeneratedAPI struct {
	Trace  TraceAPI
	Search SearchAPI
}

type searchType struct {
	// name is the orq MCP's `search_entities` type name.
	name string
	// group is the CLI command group that lists the type, accepted for --type
	// beside name.
	group string
	// pageSize is the largest `limit` the endpoint accepts.
	pageSize int
	// idField is the item field holding the id, which is also the paging
	// cursor.
	idField string
}

// searchTypes is in output order.
var searchTypes = []searchType{
	{name: "project", group: "projects", pageSize: 200, idField: "project_id"},
	{name: "agent", group: "agents", pageSize: 200, idField: "_id"},
	{name: "deployment", group: "deployments", pageSize: 50, idField: "id"},
	{name: "prompt", group: "prompts", pageSize: 200, idField: "_id"},
	{name: "dataset", group: "datasets", pageSize: 50, idField: "_id"},
	{name: "experiment", group: "experiments", pageSize: 200, idField: "experiment_id"},
	{name: "evaluator", group: "evals", pageSize: 200, idField: "_id"},
	{name: "knowledge", group: "knowledge-bases", pageSize: 300, idField: "_id"},
	{name: "memory_store", group: "memory-stores", pageSize: 200, idField: "_id"},
	{name: "skill", group: "skills", pageSize: 200, idField: "skill_id"},
}

// SearchTypeInfo is what a test outside this package needs to hold searchTypes
// to the generated command tree.
type SearchTypeInfo struct {
	Name, Group string
}

func SearchTypes() []SearchTypeInfo {
	infos := make([]SearchTypeInfo, len(searchTypes))
	for i, t := range searchTypes {
		infos[i] = SearchTypeInfo{Name: t.name, Group: t.group}
	}
	return infos
}

const (
	searchDefaultLimit = 50
	searchMaxLimit     = 100
	searchConcurrency  = 5
	// searchScanBudget bounds the items one type's scan reads, so a query in a
	// large workspace returns instead of paging indefinitely. A type that hits
	// it is reported as incomplete rather than as having no further matches.
	searchScanBudget = 2000
)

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
	Truncated []string `json:"truncated,omitempty"`
	// Incomplete names the types whose scan stopped at searchScanBudget items
	// before the end of the list, so matches past that point were not seen.
	Incomplete []string          `json:"incomplete,omitempty"`
	Errors     []searchTypeError `json:"errors,omitempty"`
}

// searchState is how one type's search ended.
type searchState int

const (
	searchComplete searchState = iota
	searchTruncated
	searchIncomplete
)

// NewSearchCommand builds `orq search`, the CLI counterpart of the orq MCP's
// `search_entities`: that tool queries an internal store with no public route,
// so this goes through the list endpoints.
func NewSearchCommand(api SearchAPI) *cobra.Command {
	var types []string
	var strict bool
	limit := searchDefaultLimit
	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Find workspace entities by name or key",
		Long: strings.Join([]string{
			"Find projects, agents, deployments, prompts, datasets, experiments, evaluators, knowledge bases, memory stores and skills by name.",
			"",
			"The query is a case-insensitive substring of the display name, key or description, the same for every type. With no query, every entity of the selected types is listed. With no --type, all ten types are searched.",
			"",
			fmt.Sprintf("The list endpoints do not all search those fields, so each type's list is read and matched here. A scan stops after %d items of a type. If --limit is not filled by then, the type is named in `incomplete`, and matches further down its list were not seen; narrow it with --type, or use the type's own list command.", searchScanBudget),
			"",
			"--limit applies per type. A type with more matches than that is named in `truncated`; narrow the query or raise --limit. When several types are searched and one cannot be read (for example a key without access to it), the others are still returned and the failure is listed in `errors`. With --strict the command then exits 1 after printing what it found, as it does when a type is incomplete.",
			"",
			"Deployments and memory stores do not return their project, so their matches always have an empty project.",
			"",
			"Types, each also accepted by its command group name: " + strings.Join(searchTypeUsage(), ", ") + ".",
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
			} else if err := emit(result); err != nil {
				return err
			}
			if strict {
				return result.partialError()
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&types, "type", nil, "Entity type to search; repeat or comma-separate for several (default: all)")
	cmd.Flags().IntVar(&limit, "limit", searchDefaultLimit, fmt.Sprintf("Maximum matches per type (1-%d)", searchMaxLimit))
	cmd.Flags().BoolVar(&strict, "strict", false, "Exit 1 when any type could not be searched or its scan was incomplete")
	return cmd
}

func searchTypeNames() []string {
	names := make([]string, len(searchTypes))
	for i, t := range searchTypes {
		names[i] = t.name
	}
	return names
}

func searchTypeUsage() []string {
	usage := make([]string, len(searchTypes))
	for i, t := range searchTypes {
		usage[i] = fmt.Sprintf("%s (%s)", t.name, t.group)
	}
	return usage
}

// resolveSearchTypes returns the selected types in output order whatever order
// --type named them in. No value selects every type.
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

// normalizeSearchType returns the type a --type value names, by type name or
// command group, or "" when it names none.
func normalizeSearchType(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, t := range searchTypes {
		if value == t.name || value == t.group {
			return t.name
		}
	}
	return ""
}

// runSearch fails only when no type could be read; otherwise a failing type is
// reported in the result beside the others' matches.
func runSearch(api SearchAPI, types []searchType, query string, limit int) (searchResult, error) {
	type outcome struct {
		rows  []searchRow
		state searchState
		err   error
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
			rows, state, err := searchOneType(api, t, query, limit)
			outcomes[i] = outcome{rows, state, err}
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
		switch o.state {
		case searchTruncated:
			result.Truncated = append(result.Truncated, types[i].name)
		case searchIncomplete:
			result.Incomplete = append(result.Incomplete, types[i].name)
		}
	}
	if len(result.Errors) == len(types) {
		return searchResult{}, firstErr
	}
	return result, nil
}

// partialError is what --strict exits with: nil when every selected type was
// searched to the end of its list.
func (r searchResult) partialError() error {
	var parts []string
	if len(r.Errors) > 0 {
		failed := make([]string, len(r.Errors))
		for i, e := range r.Errors {
			failed[i] = e.Type
		}
		parts = append(parts, "could not be searched: "+strings.Join(failed, ", "))
	}
	if len(r.Incomplete) > 0 {
		parts = append(parts, "scan incomplete: "+strings.Join(r.Incomplete, ", "))
	}
	if len(parts) == 0 {
		return nil
	}
	return fmt.Errorf("partial search result (%s)", strings.Join(parts, "; "))
}

// searchOneType returns up to limit matches of one type and how the search
// ended. It collects one match past limit to learn whether more exist. With a
// query it reads whole pages and matches them here, up to searchScanBudget
// items.
func searchOneType(api SearchAPI, t searchType, query string, limit int) ([]searchRow, searchState, error) {
	list := api[t.name]
	if list == nil {
		return nil, searchComplete, errors.New("not available in this build")
	}
	params := viper.New()
	scanning := query != ""
	needle := strings.ToLower(query)
	rows := []searchRow{}
	seen := map[string]bool{}
	scanned := 0
	for {
		size := t.pageSize
		if !scanning {
			size = min(size, limit+1-len(rows))
		}
		params.Set("limit", size)
		response, err := list(params)
		if err != nil {
			return nil, searchComplete, err
		}
		page := listEnvelopeData(response)
		scanned += len(page)
		cursor := ""
		for _, item := range page {
			row := newSearchRow(t, item)
			if row.ID == "" {
				return nil, searchComplete, fmt.Errorf("a listed %s has no %s", t.name, t.idField)
			}
			cursor = row.ID
			if scanning && !row.matches(needle) {
				continue
			}
			if len(rows) == limit {
				return rows, searchTruncated, nil
			}
			rows = append(rows, row)
		}
		if hasMore, _ := response["has_more"].(bool); !hasMore {
			return rows, searchComplete, nil
		}
		if scanned >= searchScanBudget {
			// The caller already has every row it asked for; only whether
			// more exist is unknown.
			if len(rows) == limit {
				return rows, searchTruncated, nil
			}
			return rows, searchIncomplete, nil
		}
		// Stopping here instead would return the first page as if it were the
		// whole list.
		if cursor == "" || seen[cursor] {
			return nil, searchComplete, errors.New("the list reports more results but gives no new cursor to continue from")
		}
		seen[cursor] = true
		params.Set("starting-after", cursor)
	}
}

func newSearchRow(t searchType, item map[string]any) searchRow {
	str := func(keys ...string) string {
		for _, key := range keys {
			if s, ok := item[key].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	row := searchRow{
		Type:        t.name,
		ID:          str(t.idField),
		Key:         str("key"),
		DisplayName: str("display_name", "name"),
		Description: str("description"),
		Path:        str("path"),
	}
	// A project's project_id is its own id, not a parent. Prompts and knowledge
	// bases name their project domain_id.
	if t.name != "project" {
		row.ProjectID = str("project_id", "domain_id")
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

// Deployments, knowledge bases and memory stores have no display name.
func (r searchRow) name() string {
	if r.DisplayName != "" {
		return r.DisplayName
	}
	return r.Key
}

func printSearchResult(result searchResult, query string) {
	out := bartolocli.Stdout
	if len(result.Data) == 0 {
		message := "No entities found"
		if query != "" {
			message = fmt.Sprintf("No entities match %q", query)
		}
		if len(result.Errors) > 0 {
			failed := make([]string, len(result.Errors))
			for i, e := range result.Errors {
				failed[i] = e.Type
			}
			message += " in the types that could be searched (not searched: " + strings.Join(failed, ", ") + ")"
		}
		fmt.Fprintln(out, message+".")
		printIncomplete(out, result.Incomplete)
		return
	}
	table := make([]tableRow, 0, len(result.Data))
	for _, r := range result.Data {
		key := r.Key
		if key == r.name() {
			key = ""
		}
		table = append(table, tableRow{cells: []string{r.Type, r.name(), key, paint(ansiDim, r.ProjectID), paint(ansiDim, r.ID)}})
	}
	printTable(out, []string{"TYPE", "NAME", "KEY", "PROJECT", "ID"}, table)
	if len(result.Truncated) > 0 {
		fmt.Fprintln(out, paint(ansiDim, "\nMore matches exist for: "+strings.Join(result.Truncated, ", ")+". Narrow the query or raise --limit."))
	}
	printIncomplete(out, result.Incomplete)
}

func printIncomplete(out io.Writer, incomplete []string) {
	if len(incomplete) > 0 {
		fmt.Fprintln(out, paint(ansiDim, fmt.Sprintf("\nScan stopped after %d items, so later matches were not seen for: %s. Narrow it with --type or use the type's list command.", searchScanBudget, strings.Join(incomplete, ", "))))
	}
}
