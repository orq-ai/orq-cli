package commands

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/viper"
)

// fakeList is one list endpoint: it serves items a page at a time, honouring
// limit and starting-after the way the API does, and records what it was asked.
type fakeList struct {
	mu      sync.Mutex
	items   []map[string]any
	idField string
	err     error
	calls   []map[string]any
}

func (f *fakeList) list(params *viper.Viper) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, map[string]any{
		"limit":          params.GetInt("limit"),
		"starting-after": params.GetString("starting-after"),
		"search":         params.GetString("search"),
	})
	if f.err != nil {
		return nil, f.err
	}
	items := f.items
	start := 0
	if after := params.GetString("starting-after"); after != "" {
		for i, item := range items {
			if item[f.idField] == after {
				start = i + 1
			}
		}
	}
	end := min(start+params.GetInt("limit"), len(items))
	data := make([]any, 0, end-start)
	for _, item := range items[start:end] {
		data = append(data, item)
	}
	return map[string]any{"object": "list", "data": data, "has_more": end < len(items)}, nil
}

func agents(n int) []map[string]any {
	items := make([]map[string]any, n)
	for i := range items {
		items[i] = map[string]any{"_id": fmt.Sprintf("ag_%03d", i), "key": fmt.Sprintf("agent-%03d", i), "display_name": fmt.Sprintf("Agent %03d", i)}
	}
	return items
}

func mustSearchType(t *testing.T, name string) searchType {
	t.Helper()
	for _, st := range searchTypes {
		if st.name == name {
			return st
		}
	}
	t.Fatalf("no search type %q", name)
	return searchType{}
}

func ids(rows []searchRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.ID
	}
	return out
}

// Every page has to be read: a match on the third page is still found, and the cursor is the last id of each page.
func TestSearchPagesAndFiltersLocally(t *testing.T) {
	items := agents(450)
	items[410]["display_name"] = "Customer Support Bot"
	items[5]["key"] = "support-router"
	items[220]["description"] = "Escalates SUPPORT tickets"
	fake := &fakeList{items: items, idField: "_id"}

	rows, state, err := searchOneType(SearchAPI{"agent": fake.list}, mustSearchType(t, "agent"), "support", 50)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ag_005", "ag_220", "ag_410"}; !slices.Equal(ids(rows), want) {
		t.Errorf("ids = %v, want %v (display name, key and description, case-insensitive)", ids(rows), want)
	}
	if state != searchComplete {
		t.Errorf("state = %v, want complete: the whole list was read", state)
	}
	if len(fake.calls) != 3 {
		t.Fatalf("calls = %d, want 3 pages of 200", len(fake.calls))
	}
	for i, wantAfter := range []string{"", "ag_199", "ag_399"} {
		call := fake.calls[i]
		if call["limit"] != 200 || call["starting-after"] != wantAfter || call["search"] != "" {
			t.Errorf("call %d = %v, want limit 200, starting-after %q and no search param", i, call, wantAfter)
		}
	}
}

// The API's own search on these types matches other fields (knowledge bases on
// key only), so the query is matched here, the same way for every type, and is
// never sent to the endpoint.
func TestSearchMatchesEveryTypeTheSameWay(t *testing.T) {
	fake := &fakeList{idField: "_id", items: []map[string]any{
		{"_id": "kb_1", "key": "kb-1", "display_name": "Support docs", "project_id": "proj_1"},
		{"_id": "kb_2", "key": "kb-2", "description": "support runbooks"},
		{"_id": "kb_3", "key": "billing"},
	}}
	rows, state, err := searchOneType(SearchAPI{"knowledge": fake.list}, mustSearchType(t, "knowledge"), "Support", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(rows), []string{"kb_1", "kb_2"}) || state != searchComplete {
		t.Errorf("rows = %v state = %v, want kb_1 by name and kb_2 by description", ids(rows), state)
	}
	if rows[0].ProjectID != "proj_1" {
		t.Errorf("row = %+v, want the project carried over", rows[0])
	}
	for _, call := range fake.calls {
		if call["search"] != "" {
			t.Errorf("call %v sent search; the API's matching differs per type", call)
		}
	}
}

// A query that matches nothing in a large workspace reads at most the budget,
// and says so, instead of reporting a clean miss.
func TestSearchStopsAtTheScanBudgetAndReportsIt(t *testing.T) {
	fake := &fakeList{items: agents(searchScanBudget + 500), idField: "_id"}
	rows, state, err := searchOneType(SearchAPI{"agent": fake.list}, mustSearchType(t, "agent"), "no such agent", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || state != searchIncomplete {
		t.Errorf("rows = %d state = %v, want none and incomplete", len(rows), state)
	}
	if want := searchScanBudget / 200; len(fake.calls) != want {
		t.Errorf("calls = %d, want %d pages of 200", len(fake.calls), want)
	}

	// A list that ends exactly at the budget was read to the end.
	fake = &fakeList{items: agents(searchScanBudget), idField: "_id"}
	if _, state, _ := searchOneType(SearchAPI{"agent": fake.list}, mustSearchType(t, "agent"), "no such agent", 50); state != searchComplete {
		t.Errorf("state = %v for a list of exactly the budget, want complete", state)
	}

	// With --limit already filled, the budget only hides whether more exist.
	fake = &fakeList{items: agents(searchScanBudget + 500), idField: "_id"}
	rows, state, _ = searchOneType(SearchAPI{"agent": fake.list}, mustSearchType(t, "agent"), "agent 000", 1)
	if len(rows) != 1 || state != searchTruncated {
		t.Errorf("rows = %d state = %v, want 1 and truncated", len(rows), state)
	}
}

func TestStrictReportsPartialResults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result searchResult
		want   string
	}{
		{"complete", searchResult{Truncated: []string{"agent"}}, ""},
		{"failed type", searchResult{Errors: []searchTypeError{{Type: "dataset", Error: "HTTP 500"}}}, "could not be searched: dataset"},
		{"incomplete scan", searchResult{Incomplete: []string{"agent", "prompt"}}, "scan incomplete: agent, prompt"},
	} {
		err := tc.result.partialError()
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

// --strict still prints what was found before failing, so a script gets the
// partial data and the exit status.
func TestStrictPrintsResultsThenExitsWithAnError(t *testing.T) {
	var out strings.Builder
	origOut, origHuman := bartolocli.Stdout, humanOutput
	bartolocli.Stdout, humanOutput = &out, func() bool { return true }
	t.Cleanup(func() { bartolocli.Stdout, humanOutput = origOut, origHuman })
	t.Setenv("NO_COLOR", "1")

	api := SearchAPI{
		"agent":   (&fakeList{items: agents(2), idField: "_id"}).list,
		"dataset": (&fakeList{err: errors.New("HTTP 500")}).list,
	}
	for _, strict := range []bool{false, true} {
		out.Reset()
		cmd := NewSearchCommand(api)
		args := []string{"agent", "--type", "agent,dataset"}
		if strict {
			args = append(args, "--strict")
		}
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.Execute()
		if strict != (err != nil) {
			t.Errorf("strict=%v: err = %v", strict, err)
		}
		if !strings.Contains(out.String(), "ag_000") {
			t.Errorf("strict=%v: output %q lacks the agent that was found", strict, out.String())
		}
	}
}

func TestSearchReportsTruncationAtTheLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		query    string
		limit    int
		wantRows int
		state    searchState
	}{
		{"listing stops at the limit", "", 20, 20, searchTruncated},
		{"listing that fits", "", 100, 60, searchComplete},
		{"filtered matches beyond the limit", "agent", 20, 20, searchTruncated},
		{"exactly the limit", "", 60, 60, searchComplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeList{items: agents(60), idField: "_id"}
			rows, state, err := searchOneType(SearchAPI{"agent": fake.list}, mustSearchType(t, "agent"), tc.query, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != tc.wantRows || state != tc.state {
				t.Errorf("rows = %d state = %v, want %d and %v", len(rows), state, tc.wantRows, tc.state)
			}
		})
	}
}

// Deployments page at 50, so a limit of 100 takes two requests and must not
// ask for more than the endpoint allows.
func TestSearchPagesWhenTheLimitExceedsThePageSize(t *testing.T) {
	items := make([]map[string]any, 120)
	for i := range items {
		items[i] = map[string]any{"id": fmt.Sprintf("dep_%03d", i), "key": fmt.Sprintf("dep-%03d", i)}
	}
	fake := &fakeList{items: items, idField: "id"}
	rows, state, err := searchOneType(SearchAPI{"deployment": fake.list}, mustSearchType(t, "deployment"), "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 100 || state != searchTruncated {
		t.Errorf("rows = %d state = %v, want 100 and truncated", len(rows), state)
	}
	for _, call := range fake.calls {
		if call["limit"].(int) > 50 {
			t.Errorf("asked for limit %v, above the endpoint's 50", call["limit"])
		}
	}
}

func TestSearchRowReadsEachEndpointsFieldNames(t *testing.T) {
	for _, tc := range []struct {
		typ  string
		item map[string]any
		want searchRow
	}{
		{"agent", map[string]any{"_id": "a1", "key": "k", "display_name": "N", "path": "Default/Agents"},
			searchRow{Type: "agent", ID: "a1", Key: "k", DisplayName: "N", Path: "Default/Agents"}},
		{"deployment", map[string]any{"id": "d1", "key": "k", "description": "D"},
			searchRow{Type: "deployment", ID: "d1", Key: "k", Description: "D"}},
		{"experiment", map[string]any{"experiment_id": "e1", "display_name": "N", "project_id": "p1"},
			searchRow{Type: "experiment", ID: "e1", DisplayName: "N", ProjectID: "p1"}},
		{"skill", map[string]any{"skill_id": "s1", "display_name": "N"},
			searchRow{Type: "skill", ID: "s1", DisplayName: "N"}},
		{"project", map[string]any{"project_id": "p1", "name": "Default", "key": "default"},
			searchRow{Type: "project", ID: "p1", Key: "default", DisplayName: "Default"}},
		// description is null on a prompt that has none; prompts and knowledge
		// bases name their project domain_id.
		{"prompt", map[string]any{"_id": "pr1", "display_name": "N", "description": nil, "domain_id": "p1"},
			searchRow{Type: "prompt", ID: "pr1", DisplayName: "N", ProjectID: "p1"}},
		{"dataset", map[string]any{"_id": "ds1", "display_name": "N", "project_id": "p1"},
			searchRow{Type: "dataset", ID: "ds1", DisplayName: "N", ProjectID: "p1"}},
		{"evaluator", map[string]any{"_id": "ev1", "key": "k", "project_id": "p1"},
			searchRow{Type: "evaluator", ID: "ev1", Key: "k", ProjectID: "p1"}},
		{"knowledge", map[string]any{"_id": "kb1", "key": "k", "path": "Default", "domain_id": "p1"},
			searchRow{Type: "knowledge", ID: "kb1", Key: "k", Path: "Default", ProjectID: "p1"}},
		{"memory_store", map[string]any{"_id": "ms1", "key": "k"},
			searchRow{Type: "memory_store", ID: "ms1", Key: "k"}},
	} {
		if got := newSearchRow(mustSearchType(t, tc.typ), tc.item); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.typ, got, tc.want)
		}
	}
}

// An id read from the wrong field would be an empty id on every row and a
// cursor that never advances.
func TestSearchFailsOnAnItemWithoutItsIDField(t *testing.T) {
	wrongField := func(*viper.Viper) (map[string]any, error) {
		return map[string]any{"data": []any{map[string]any{"id": "d1", "display_name": "N"}}, "has_more": false}, nil
	}
	if _, _, err := searchOneType(SearchAPI{"agent": wrongField}, mustSearchType(t, "agent"), "", 50); err == nil || !strings.Contains(err.Error(), "has no _id") {
		t.Errorf("err = %v, want the missing-id failure", err)
	}
}

// One unreadable type (a key scoped away from it, say) must not hide the rest.
func TestRunSearchKeepsGoingPastAFailingType(t *testing.T) {
	api := SearchAPI{
		"agent":      (&fakeList{items: agents(2), idField: "_id"}).list,
		"deployment": (&fakeList{err: errors.New("403 forbidden")}).list,
		"project":    (&fakeList{idField: "project_id", items: []map[string]any{{"project_id": "p1", "name": "Agent demos"}}}).list,
	}
	types, err := resolveSearchTypes([]string{"deployment", "agent", "project"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runSearch(api, types, "agent", 50)
	if err != nil {
		t.Fatal(err)
	}
	// Fixed type order, whatever order --type named them in.
	if want := []string{"p1", "ag_000", "ag_001"}; !slices.Equal(ids(result.Data), want) {
		t.Errorf("ids = %v, want %v", ids(result.Data), want)
	}
	if len(result.Errors) != 1 || result.Errors[0].Type != "deployment" || !strings.Contains(result.Errors[0].Error, "403") {
		t.Errorf("errors = %+v, want the deployment failure", result.Errors)
	}
}

func TestRunSearchFailsWhenNothingCouldBeRead(t *testing.T) {
	api := SearchAPI{"agent": (&fakeList{err: errors.New("401 unauthorized")}).list}
	types, _ := resolveSearchTypes([]string{"agent", "skill"}) // skill has no entry at all
	_, err := runSearch(api, types, "x", 50)
	if err == nil || !strings.Contains(err.Error(), "search agent: 401 unauthorized") {
		t.Errorf("err = %v, want the first type's failure", err)
	}
}

func TestSearchTypeIsNamedByTypeOrCommandGroup(t *testing.T) {
	for value, want := range map[string]string{
		"agent":           "agent",
		"Agents":          "agent",
		"memory_store":    "memory_store",
		"memory-stores":   "memory_store",
		"knowledge":       "knowledge",
		"knowledge-bases": "knowledge",
		"evals":           "evaluator",
		"evaluator":       "evaluator",
		"evaluators":      "",
		"traces":          "",
		"":                "",
	} {
		if got := normalizeSearchType(value); got != want {
			t.Errorf("normalizeSearchType(%q) = %q, want %q", value, got, want)
		}
	}
	if _, err := resolveSearchTypes([]string{"agent", "traces"}); err == nil || !strings.Contains(err.Error(), `unknown --type "traces"`) {
		t.Errorf("err = %v, want an unknown-type error naming traces", err)
	}
	all, err := resolveSearchTypes(nil)
	if err != nil || len(all) != 10 {
		t.Errorf("no --type selected %d types (err %v), want all 10", len(all), err)
	}
}

// A server that ignores starting-after would otherwise loop forever, or have
// its first page returned as the whole answer.
func TestSearchFailsWhenAListCannotBeContinued(t *testing.T) {
	sameCursor := func(*viper.Viper) (map[string]any, error) {
		return map[string]any{"data": []any{map[string]any{"_id": "ag_1"}}, "has_more": true}, nil
	}
	if _, _, err := searchOneType(SearchAPI{"agent": sameCursor}, mustSearchType(t, "agent"), "zzz", 50); err == nil || !strings.Contains(err.Error(), "no new cursor") {
		t.Errorf("err = %v, want the no-new-cursor failure", err)
	}
}

func TestSearchHumanViewNamesTypesThatCouldNotBeSearched(t *testing.T) {
	var out strings.Builder
	old := bartolocli.Stdout
	bartolocli.Stdout = &out
	defer func() { bartolocli.Stdout = old }()

	printSearchResult(searchResult{Errors: []searchTypeError{{Type: "dataset", Error: "HTTP 500"}}}, "support")
	if got := out.String(); !strings.Contains(got, `No entities match "support"`) || !strings.Contains(got, "not searched: dataset") {
		t.Errorf("output = %q, want the miss qualified by the type that failed", got)
	}
}

func TestSearchCommandRejectsBadUsageBeforeCallingTheAPI(t *testing.T) {
	fake := &fakeList{items: agents(1), idField: "_id"}
	for _, args := range [][]string{
		{"--type", "traces"},
		{"--limit", "0"},
		{"--limit", "101"},
		{"one", "two"},
	} {
		cmd := NewSearchCommand(SearchAPI{"agent": fake.list})
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil {
			t.Errorf("args %v: no error", args)
		}
	}
	if len(fake.calls) != 0 {
		t.Errorf("the API was called %d times for invalid usage", len(fake.calls))
	}
}
