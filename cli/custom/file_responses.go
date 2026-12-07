package custom

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"gopkg.in/h2non/gentleman.v2"
	gcontext "gopkg.in/h2non/gentleman.v2/context"
)

// fileResponse is a generated operation whose success body is a file (jsonl,
// csv) rather than one JSON document. isFile reports, from the command's flags,
// whether this call returns one.
type fileResponse struct {
	command []string
	handler string
	isFile  func(format string) bool
}

var fileResponses = []fileResponse{
	{[]string{"experiments", "export-run"}, "experiments export-run experiment-id run-id",
		func(format string) bool { return format == "jsonl" || format == "csv" }},
	{[]string{"batches", "download-results"}, "batches download-results batch-id",
		func(string) bool { return true }},
}

var registerFileHooks sync.Once

// The generated ops decode every body as JSON (#179), so a file body is
// re-encoded as one JSON string first; that also fixes the MCP tools.
func passThroughFileResponses(root *cobra.Command) {
	registerFileHooks.Do(func() {
		for _, op := range fileResponses {
			isFile := op.isFile
			bartolocli.RegisterBefore(op.handler, func(_ string, params *viper.Viper, req *gentleman.Request) {
				if isFile(params.GetString("format")) {
					req.UseResponse(encodeBodyAsJSONString)
				}
			})
		}
	})
	for _, op := range fileResponses {
		wrapFileCommand(commandAt(root, op.command...), op.isFile)
	}
}

func encodeBodyAsJSONString(ctx *gcontext.Context, h gcontext.Handler) {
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
}

// wrapFileCommand prints a file body unquoted (the formatter does that only
// under --raw) and adds --output-file.
func wrapFileCommand(cmd *cobra.Command, isFile func(string) bool) {
	if cmd == nil || cmd.RunE == nil {
		return
	}
	cmd.Flags().String("output-file", "", "Write the result to this file instead of stdout")
	run := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		format, _ := c.Flags().GetString("format")
		file := isFile(format)
		if file {
			prev := viper.Get("raw")
			viper.Set("raw", true)
			defer viper.Set("raw", prev)
		}
		path, _ := c.Flags().GetString("output-file")
		if path == "" {
			return run(c, args)
		}
		return writeToFile(path, file, c, func() error { return run(c, args) })
	}
}

// writeToFile renders into a buffer with a non-terminal formatter (no colour,
// no table) and writes the file only when the command succeeded. A JSON
// result is written as JSON unless -o asks for another format.
func writeToFile(path string, file bool, c *cobra.Command, run func() error) error {
	if !file && !c.Flags().Changed("output-format") && os.Getenv("ORQ_OUTPUT_FORMAT") == "" {
		restore, err := bartolocli.SetOutputFormat("json")
		if err != nil {
			return err
		}
		defer restore()
	}
	var buf bytes.Buffer
	stdout, formatter := bartolocli.Stdout, bartolocli.Formatter
	bartolocli.Stdout, bartolocli.Formatter = &buf, bartolocli.NewDefaultFormatter(false, false)
	err := run()
	bartolocli.Stdout, bartolocli.Formatter = stdout, formatter
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(bartolocli.Stderr, "Wrote %d bytes to %s\n", buf.Len(), path)
	return nil
}
