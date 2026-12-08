package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/viper"
	"gopkg.in/h2non/gentleman.v2"

	"orq/cli/custom/commands"
)

// TestTraceAPIWiresEveryOperation fails when commands.TraceAPI grows a field
// this binary does not fill: an unfilled one is not a compile error, it is a
// feature the stable build silently lacks at runtime.
func TestTraceAPIWiresEveryOperation(t *testing.T) {
	api := reflect.ValueOf(traceAPI())
	for index := 0; index < api.NumField(); index++ {
		if api.Field(index).IsNil() {
			t.Errorf("TraceAPI.%s is nil", api.Type().Field(index).Name)
		}
	}
}

// TestSearchAPIWiresEveryType fails when `orq search` knows a type this binary
// gives no list operation, or the wrong one: the map is keyed by string, so a
// missing key or a swapped operation compiles.
func TestSearchAPIWiresEveryType(t *testing.T) {
	want := map[string]string{
		"project":      "/v2/projects",
		"agent":        "/v2/agents",
		"deployment":   "/v2/deployments",
		"prompt":       "/v2/prompts",
		"dataset":      "/v2/datasets",
		"experiment":   "/v3/experiments",
		"evaluator":    "/v2/evaluators",
		"knowledge":    "/v2/knowledge",
		"memory_store": "/v2/memory-stores",
		"skill":        "/v2/skills",
	}
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[],"has_more":false}`))
	}))
	t.Cleanup(srv.Close)
	previousClient, previousServer := bartolocli.Client, viper.Get("server")
	bartolocli.Client = gentleman.New()
	viper.Set("server", srv.URL)
	t.Cleanup(func() {
		bartolocli.Client = previousClient
		viper.Set("server", previousServer)
	})

	api := searchAPI()
	types := commands.SearchTypes()
	for _, st := range types {
		list := api[st.Name]
		if list == nil {
			t.Errorf("searchAPI has no %q", st.Name)
			continue
		}
		gotPath = ""
		if _, err := list(viper.New()); err != nil {
			t.Errorf("%s: %v", st.Name, err)
			continue
		}
		if gotPath != want[st.Name] {
			t.Errorf("%s lists %q, want %q", st.Name, gotPath, want[st.Name])
		}
	}
	if len(api) != len(types) || len(want) != len(types) {
		t.Errorf("searchAPI has %d entries, this test %d, `orq search` %d types", len(api), len(want), len(types))
	}
}
