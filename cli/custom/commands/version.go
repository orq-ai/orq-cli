package commands

import (
	"fmt"
	"os"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
)

// apiVersion is the orq API line this build's generated commands came from,
// stamped at build time and handed over by custom.Run. "unknown" in a build
// that was not produced by the release pipeline.
var apiVersion = "unknown"

// versionFlagFunc is the template func behind `orq --version`. The text is
// built in Go, never concatenated into the template: the API version comes from
// another repo's workflow, and a stray "{{" would panic template.Must.
const versionFlagFunc = "orqVersionFlag"

// SetAPIVersion is called once from custom.Run, before any command runs, and
// installs the `orq --version` template alongside the value so the flag and the
// `orq version` command can only ever render the same sentence.
func SetAPIVersion(root *cobra.Command, v string) {
	if v != "" {
		apiVersion = v
	}
	cobra.AddTemplateFunc(versionFlagFunc, renderVersionFlag)
	root.SetVersionTemplate("{{" + versionFlagFunc + " .}}")
}

// renderVersionFlag renders `orq --version`: the version sentence, or with a machine
// format typed as -o, the same payload as `orq version -o json`.
func renderVersionFlag(cmd *cobra.Command) (string, error) {
	format, ok := TypedMachineFormat(cmd)
	if !ok {
		return fmt.Sprintf("%s version %s\n%s\n", cmd.Name(), cmd.Version, APIVersionLine()), nil
	}
	restore, err := bartolocli.SetOutputFormat(format)
	if err != nil {
		// Returned, cobra would print it twice inside a template trace, so a
		// bad -o exits here, as it does on the --help path.
		fmt.Fprintf(bartolocli.Stderr, "Error: %v\n", err)
		os.Exit(bartolocli.ExitCodeFor(bartolocli.NewUsageError(err)))
	}
	defer restore()
	return "", emit(versionPayload(cmd))
}

func versionPayload(cmd *cobra.Command) map[string]any {
	installMethod, _ := detectInstallMethod()
	return map[string]any{
		"cli":            currentVersion(cmd),
		"api_version":    apiVersion,
		"install_method": string(installMethod),
	}
}

// APIVersionLine is the single rendering of which orq API this build speaks,
// used by both `orq --version` and `orq version` so the two cannot drift into
// two different wordings of the same fact.
func APIVersionLine() string {
	return "built against orq API " + apiVersion
}

// NewVersionCommand reports the CLI version and the orq API version it was
// generated against. The tag alone no longer says which API a binary speaks,
// and support questions start with exactly that.
func NewVersionCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Show the CLI version and the orq API version it was built against",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !wantsHumanView(cmd) {
				return emit(versionPayload(cmd))
			}
			installMethod, _ := detectInstallMethod()
			fmt.Fprintf(bartolocli.Stdout, "%s version %s\n%s\ninstalled via %s\n",
				cmd.Root().Name(), currentVersion(cmd), APIVersionLine(), installMethod)
			return nil
		},
	}
}
