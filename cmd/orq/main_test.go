package main

import (
	"reflect"
	"testing"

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
// gives no list operation: the map is keyed by string, so a missing or
// misspelt key compiles and only shows as "not available in this build".
func TestSearchAPIWiresEveryType(t *testing.T) {
	api := searchAPI()
	types := commands.SearchTypes()
	for _, st := range types {
		if api[st.Name] == nil {
			t.Errorf("searchAPI has no %q", st.Name)
		}
	}
	if len(api) != len(types) {
		t.Errorf("searchAPI has %d entries, `orq search` has %d types", len(api), len(types))
	}
}
