package custom

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"sync"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"gopkg.in/h2non/gentleman.v2"
	gcontext "gopkg.in/h2non/gentleman.v2/context"
)

func exportFileFormat(format string) bool {
	return format == "jsonl" || format == "csv"
}

var registerExportBefore sync.Once

// The generated export-run op decodes every body as JSON (#179), so for jsonl
// and csv the body is re-encoded as one JSON string, which also fixes the MCP tool.
func passThroughExportFiles(root *cobra.Command) {
	registerExportBefore.Do(func() {
		bartolocli.RegisterBefore("experiments export-run experiment-id run-id",
			func(_ string, params *viper.Viper, req *gentleman.Request) {
				if !exportFileFormat(params.GetString("format")) {
					return
				}
				req.UseResponse(func(ctx *gcontext.Context, h gcontext.Handler) {
					defer h.Next(ctx)
					resp := ctx.Response
					if resp == nil || resp.StatusCode >= 400 || resp.Body == nil {
						return
					}
					body, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if err != nil {
						ctx.Error = err
						return
					}
					encoded, _ := json.Marshal(string(body))
					resp.Body = io.NopCloser(bytes.NewReader(encoded))
					resp.ContentLength = int64(len(encoded))
					resp.Header.Set("Content-Type", "application/json")
					resp.Header.Set("Content-Length", strconv.Itoa(len(encoded)))
					resp.Header.Del("Content-Encoding")
				})
			})
	})

	// The formatter prints a string unquoted only under --raw.
	cmd := commandAt(root, "experiments", "export-run")
	if cmd == nil || cmd.RunE == nil {
		return
	}
	run := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		format, _ := c.Flags().GetString("format")
		if exportFileFormat(format) {
			prev := viper.Get("raw")
			viper.Set("raw", true)
			defer viper.Set("raw", prev)
		}
		return run(c, args)
	}
}
