package main

import (
	generated "orq-rc/cli/generated"
	custom "orq/cli/custom"
	"orq/cli/custom/commands"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"gopkg.in/h2non/gentleman.v2"
)

// version is overwritten at release build time via
// `-ldflags "-X main.version=<semver>"`. Local dev builds report "dev".
var version = "dev"

// apiVersion is the orq API version the generated commands were built from —
// for this module, the staging (prerelease) schema line.
var apiVersion = "unknown"

// main defers to custom.Run (shared with the stable cmd/orq main) so the two
// modules keep identical signal handling and exit-code behavior; only the
// generated command tree differs.
func main() {
	custom.Run(version, apiVersion, traceAPI(), searchAPI(), func(root *cobra.Command) { generated.Register(root) })
}

func traceAPI() commands.TraceAPI {
	return commands.TraceAPI{
		GetTrace: func(traceID string, params *viper.Viper) (map[string]any, error) {
			_, decoded, err := generated.OpenapiTracesGet(traceID, params)
			return decoded, err
		},
		GetSpan: func(traceID, spanID string, params *viper.Viper) (map[string]any, error) {
			_, decoded, err := generated.OpenapiTracesGetSpan(traceID, spanID, params)
			return decoded, err
		},
		ListSpans: func(traceID string, params *viper.Viper) (map[string]any, error) {
			_, decoded, err := generated.OpenapiTracesListSpans(traceID, params)
			return decoded, err
		},
		GetResponse: func(responseID string, params *viper.Viper) (map[string]any, error) {
			_, decoded, err := generated.OpenapiRetrieveResponse(responseID, params)
			return decoded, err
		},
	}
}

// searchAPI lists each entity type `orq search` covers. The keys are the
// command's type names.
func searchAPI() commands.SearchAPI {
	list := func(op func(*viper.Viper) (*gentleman.Response, map[string]any, error)) func(*viper.Viper) (map[string]any, error) {
		return func(params *viper.Viper) (map[string]any, error) {
			_, decoded, err := op(params)
			return decoded, err
		}
	}
	return commands.SearchAPI{
		"project":      list(generated.OpenapiProjectList),
		"agent":        list(generated.OpenapiListAgents),
		"deployment":   list(generated.OpenapiDeployments),
		"prompt":       list(generated.OpenapiGetAllPrompts),
		"dataset":      list(generated.OpenapiListDatasets),
		"experiment":   list(generated.OpenapiExperimentList),
		"evaluator":    list(generated.OpenapiGetEvals),
		"knowledge":    list(generated.OpenapiListKnowledgeBases),
		"memory_store": list(generated.OpenapiGetAllMemoryStores),
		"skill":        list(generated.OpenapiSkillList),
	}
}
