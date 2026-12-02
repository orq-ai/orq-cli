package commands

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/viper"
)

// fakeList is one list endpoint: it serves items a page at a time, honouring
// limit and starting-after the way the API does, and records what it was asked.
// With serverSearch it applies `search` to display_name, as the real endpoints
// that take the parameter do.
type fakeList struct {
	mu           sync.Mutex
	items        []map[string]any
	idField      string
	serverSearch bool
	err          error
	calls        []map[string]any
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
	if search := strings.ToLower(params.GetString("search")); f.serverSearch && search != "" {
		items = nil
		for _, item := range f.items {
			if name, _ := item["display_name"].(string); strings.Contains(strings.ToLower(name), search) {
				items = append(items, item)
			}
		}
	}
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

func searchType_(t *testing.T, name string) searchType {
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

// Agents have no server-side search, so every page has to be read: a match on
// the third page is still found, and the cursor is the last id of each page.
func TestSearchPagesAndFiltersLocallyWithoutServerSearch(t *testing.T) {
	items := agents(450)
	items[410]["display_name"] = "Customer Support Bot"
	items[5]["key"] = "support-router"
	items[220]["description"] = "Escalates SUPPORT tickets"
	fake := &fakeList{items: items, idField: "_id"}

	rows, truncated, err := searchOneType(SearchAPI{"agent": fake.list}, searchType_(t, "agent"), "support", 50)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ag_005", "ag_220", "ag_410"}; !slices.Equal(ids(rows), want) {
		t.Errorf("ids = %v, want %v (display name, key and description, case-insensitive)", ids(rows), want)
	}
	if truncated {
		t.Error("truncated = true, want false: the whole list was read")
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

// Where the API filters, the query goes to it and nothing is re-filtered here:
// the server may match fields this command never sees.
func TestSearchSendsQueryToEndpointsThatFilter(t *testing.T) {
	fake := &fakeList{idField: "_id", serverSearch: true, items: []map[string]any{
		{"_id": "ds_1", "display_name": "Support tickets", "project_id": "proj_1"},
		{"_id": "ds_2", "display_name": "Billing"},
	}}
	rows, truncated, err := searchOneType(SearchAPI{"dataset": fake.list}, searchType_(t, "dataset"), "support", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(rows), []string{"ds_1"}) || truncated {
		t.Errorf("rows = %+v truncated = %v, want only ds_1", rows, truncated)
	}
	if rows[0].ProjectID != "proj_1" || rows[0].DisplayName != "Support tickets" {
		t.Errorf("row = %+v, want project and display name carried over", rows[0])
	}
	if len(fake.calls) != 1 || fake.calls[0]["search"] != "support" || fake.calls[0]["limit"] != 10 {
		t.Errorf("calls = %v, want one call with search=support and limit=10", fake.calls)
	}
}

func TestSearchReportsTruncationAtTheLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		query     string
		limit     int
		wantRows  int
		truncated bool
	}{
		{"listing stops at the limit", "", 20, 20, true},
		{"listing that fits", "", 100, 60, false},
		{"filtered matches beyond the limit", "agent", 20, 20, true},
		{"limit larger than a page", "", 100, 60, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeList{items: agents(60), idField: "_id"}
			rows, truncated, err := searchOneType(SearchAPI{"agent": fake.list}, searchType_(t, "agent"), tc.query, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != tc.wantRows || truncated != tc.truncated {
				t.Errorf("rows = %d truncated = %v, want %d and %v", len(rows), truncated, tc.wantRows, tc.truncated)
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
	rows, truncated, err := searchOneType(SearchAPI{"deployment": fake.list}, searchType_(t, "deployment"), "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 100 || !truncated {
		t.Errorf("rows = %d truncated = %v, want 100 and true", len(rows), truncated)
	}
	for _, call := range fake.calls {
		if call["limit"].(int) > 50 {
			t.Errorf("asked for limit %v, above the endpoint's 50", call["limit"])
		}
	}
}

// The list endpoints name the id four ways and the display name two.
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
		// A project's project_id is its id, not a parent.
		{"project", map[string]any{"project_id": "p1", "name": "Default", "key": "default"},
			searchRow{Type: "project", ID: "p1", Key: "default", DisplayName: "Default"}},
		// description is null on a prompt that has none.
		{"prompt", map[string]any{"_id": "pr1", "display_name": "N", "description": nil},
			searchRow{Type: "prompt", ID: "pr1", DisplayName: "N"}},
	} {
		if got := newSearchRow(tc.typ, tc.item); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.typ, got, tc.want)
		}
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

func TestSearchTypeNamesAcceptCLISpellings(t *testing.T) {
	for value, want := range map[string]string{
		"agent":           "agent",
		"Agents":          "agent",
		"memory_store":    "memory_store",
		"memory-stores":   "memory_store",
		"knowledge":       "knowledge",
		"knowledge-bases": "knowledge",
		"evals":           "evaluator",
		"evaluators":      "evaluator",
		"skills":          "skill",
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
