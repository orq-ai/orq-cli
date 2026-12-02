package custom

import (
	"fmt"
	neturl "net/url"
	"strings"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// passThroughExportFiles makes `experiments export-run --format jsonl|csv`
// print the file the API sends, ending in a newline. The generated operation decodes every body as
// one JSON document before any after-handler runs, so jsonl fails on its second
// record and csv on its content type (#179). json keeps the generated path.
func passThroughExportFiles(root *cobra.Command) {
	cmd := commandAt(root, "experiments", "export-run")
	if cmd == nil || cmd.RunE == nil {
		return
	}
	run := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		format, _ := c.Flags().GetString("format")
		format = strings.ToLower(strings.TrimSpace(format))
		if (format != "jsonl" && format != "csv") || len(args) < 2 {
			return run(c, args)
		}
		url := bartolocli.ResolveServer() + "/v3/experiments/" + neturl.PathEscape(args[0]) +
			"/runs/" + neturl.PathEscape(args[1]) + "/export"
		req := bartolocli.Client.Get().URL(url).AddQuery("format", format)
		bartolocli.HandleBefore("experiments export-run experiment-id run-id", viper.New(), req)
		resp, err := req.Do()
		if err != nil {
			return bartolocli.OperationError(fmt.Errorf("request failed: %w", err))
		}
		if resp.StatusCode >= 400 {
			return bartolocli.OperationError(bartolocli.ResponseError(resp))
		}
		body := resp.Bytes()
		// The API ends the last record without a newline; add one so `wc -l` and
		// line readers count every record.
		if len(body) > 0 && body[len(body)-1] != '\n' {
			body = append(body, '\n')
		}
		_, err = bartolocli.Stdout.Write(body)
		return err
	}
}
