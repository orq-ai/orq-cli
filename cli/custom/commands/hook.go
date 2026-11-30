package commands

import (
	"context"
	"os"
	"strings"
	"time"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"

	"orq/cli/custom/gitlink"
	"orq/cli/custom/launch"
)

const hookDeliverTimeout = 15 * time.Second

func NewHookCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "hook",
		Short:         "Run by the git hooks that 'orq threads git setup' installs",
		Hidden:        true,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	for _, name := range gitlink.HookNames {
		name := name
		root.AddCommand(&cobra.Command{
			Use:                name,
			Short:              "Git " + name + " hook",
			Hidden:             true,
			DisableFlagParsing: true,
			SilenceUsage:       true,
			SilenceErrors:      true,
			RunE: func(cmd *cobra.Command, args []string) error {
				defer func() { _ = recover() }()
				gitlink.Runner{Version: currentVersion(cmd)}.Run(cmd.Context(), name, args)
				return nil
			},
		})
	}
	root.AddCommand(&cobra.Command{
		Use:                "deliver",
		Short:              "Send the link records piped on stdin",
		Hidden:             true,
		DisableFlagParsing: true,
		SilenceUsage:       true,
		SilenceErrors:      true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			defer func() { _ = recover() }()
			ctx, cancel := context.WithTimeout(cmd.Context(), hookDeliverTimeout)
			defer cancel()
			_ = gitlink.Deliver(ctx, os.Stdin, hookSender)
			return nil
		},
	})
	return root
}

var sessionOTLPEndpointEnvVars = []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "ORQ_OTLP_ENDPOINT"}

func hookSender(entryProfile string) (key, endpoint string) {
	if entryProfile != "" {
		if !bartolocli.ProfileExists(entryProfile) {
			return "", ""
		}
		bartolocli.SelectProfile(entryProfile)
	}
	key, _ = ConfiguredCredential()
	if key == "" {
		return "", ""
	}
	if profileInForce() {
		return key, launch.OTLPEndpoint(strings.TrimSpace(bartolocli.GetProfile()["server"]))
	}
	for _, envVar := range sessionOTLPEndpointEnvVars {
		if value := strings.TrimSpace(os.Getenv(envVar)); value != "" {
			return key, value
		}
	}
	return key, launch.OTLPEndpoint(launch.APIBaseFor(os.Getenv))
}
