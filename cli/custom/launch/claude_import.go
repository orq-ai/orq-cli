package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type historySummary struct {
	SessionIDs []string
	JSONLPaths []string
	Titles     []string
	CreatedAts []int64
	UpdatedAts []int64
	Counts     *struct {
		Conversations   int
		Projects        int
		Skipped         int
		Files           int
		FileEditsFailed int
	}
}

// HistoryOffer is the user's answer to the first-launch import prompt. An empty
// Zip means there is nothing to import.
type HistoryOffer struct {
	Zip     string
	Desktop bool
	// EnableDesktopImport is the user's separate consent to change the profile.
	EnableDesktopImport bool
	// Done records that the offer was taken up, so it is not made again.
	Done func()
}

// runHistoryOffer makes the first-launch offer. A failed import never blocks the
// launch. The offer is made again next time, except after a Claude Code import
// that already wrote files: ~/.orq-claude-history then stays and suppresses it,
// so that warning carries the retry command.
func (h Hooks) runHistoryOffer(binary string, out io.Writer) {
	offer := h.OfferClaudeHistory()
	if offer.Zip == "" {
		return
	}
	flags := GatewayFlags{HistoryZips: []string{offer.Zip}, DesktopHistory: offer.Desktop, EnableDesktopImport: offer.EnableDesktopImport}
	if err := h.importHistory(binary, flags); err != nil {
		fmt.Fprintf(out, "Warning: %v\n", err)
		if !offer.Desktop {
			fmt.Fprintf(out, "To retry, run orq launch claude --import-history %q\n", offer.Zip)
		}
		return
	}
	offer.Done()
}

func (h Hooks) importHistory(binary string, flags GatewayFlags) error {
	var store *DesktopStore
	if flags.DesktopHistory {
		if h.DesktopTarget == nil {
			return errors.New("Claude Desktop import unavailable")
		}
		var err error
		store, err = h.DesktopTarget(flags.DryRun, flags.EnableDesktopImport)
		if err != nil {
			return err
		}
	}
	ctx := h.ImportContext
	if ctx == nil {
		ctx = context.Background()
	}
	return importClaudeHistory(ctx, binary, flags.HistoryZips, flags.DryRun, os.Stderr, store)
}

func importClaudeHistory(parent context.Context, binary string, paths []string, dryRun bool, out io.Writer, store *DesktopStore) (failed error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	auto := store != nil && len(paths) == 1 && paths[0] == "auto"
	clientID := os.Getenv("ORQ_CLAUDE_EXPORT_CLIENT_ID")
	if auto && clientID == "" {
		return errors.New("auto requires ORQ_CLAUDE_EXPORT_CLIENT_ID approved for user:data_export. You can also import a local ZIP")
	}
	archives := paths
	if !auto {
		archives, err = historyArchives(home, paths)
		if err != nil {
			return err
		}
	}
	scratch, err := os.MkdirTemp("", "orq-claude-import-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	probe, stop := context.WithTimeout(parent, 30*time.Second)
	help, err := runImporter(probe, binary, scratch, scratch, "--help")
	stop()
	usage := string(help)
	if err != nil || !strings.Contains(usage, "import-conversations") ||
		!strings.Contains(usage, "--cwd") || !strings.Contains(usage, "--dry-run") {
		return errors.New("this Claude Code installation lacks import-conversations. Install or update Claude Code and retry")
	}
	work, config := scratch, scratch
	if store != nil {
		work = filepath.Join(scratch, "work")
		if err := os.Mkdir(work, 0700); err != nil {
			return err
		}
	} else if !dryRun {
		work = filepath.Join(home, ".orq-claude-history")
		settings, err := ClaudeSettingsPath(os.Getenv)
		if err != nil {
			return err
		}
		config, err = filepath.Abs(filepath.Dir(settings))
		if err != nil {
			return err
		}
		if err := os.Mkdir(work, 0o700); err == nil {
			// Its presence stops the first-launch offer. Remove deletes it only
			// while it is still empty, so a failed import can be offered again.
			defer func() {
				if failed != nil {
					os.Remove(work)
				}
			}()
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
		if info, err := os.Lstat(work); err != nil || !info.IsDir() {
			return errors.New("expected a local directory at ~/.orq-claude-history")
		}
	}
	if auto {
		archives, err = fetchClaudeExport(parent, scratch, out, clientID)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Minute)
	defer cancel()
	var converted []historySummary
	for i, path := range archives {
		args := []string{path, "--cwd", work}
		if dryRun {
			args = append(args, "--dry-run")
		}
		data, err := runImporter(ctx, binary, scratch, config, args...)
		if err != nil {
			return fmt.Errorf("Claude Code could not import ZIP %d of %d. Check your export and available disk space: %w", i+1, len(archives), err)
		}
		data = bytes.TrimSpace(data)
		data = data[bytes.LastIndexByte(data, '\n')+1:]
		var summary historySummary
		if err := json.Unmarshal(data, &summary); err != nil || summary.Counts == nil {
			return errors.New("Claude Code returned an unrecognized import summary. Check the archive before retrying")
		}
		c := summary.Counts
		if store != nil {
			converted = append(converted, summary)
			continue
		}
		label := "Imported"
		if dryRun {
			label = "Preview"
		}
		fmt.Fprintf(out, "%s %d/%d · Conversations %d · Projects %d · Files %d · Skipped %d\n",
			label, i+1, len(archives), c.Conversations, c.Projects, c.Files, c.Skipped)
		if c.FileEditsFailed > 0 {
			return fmt.Errorf("Claude Code reported %d failed file edits in ZIP %d", c.FileEditsFailed, i+1)
		}
	}
	if store != nil {
		return store.restore(scratch, converted, dryRun, out)
	}
	if !dryRun {
		fmt.Fprintln(out, "Review project files in ~/.orq-claude-history. To choose an imported conversation, run")
		fmt.Fprintln(out, "  cd ~/.orq-claude-history && orq launch claude --capture off -- --resume")
		fmt.Fprintln(out, "Resuming sends history to the configured model provider. Only resume conversations you trust.")
	}
	return nil
}

func historyArchives(home string, paths []string) ([]string, error) {
	var err error
	archives := make([]string, 0, len(paths))
	for _, path := range paths {
		if strings.HasPrefix(path, "~/") {
			path = filepath.Join(home, path[2:])
		}
		path, err = filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".zip") {
			return nil, fmt.Errorf("expected a claude.ai export ZIP, got %q", path)
		}
		archives = append(archives, path)
	}
	return archives, nil
}

func runImporter(ctx context.Context, binary, scratch, config string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, append([]string{"--setting-sources=", "import-conversations"}, args...)...)
	cmd.Dir = scratch
	for _, key := range []string{"HOME", "USERPROFILE", "PATH", "SystemRoot", "LOCALAPPDATA", "APPDATA", "TMP", "TEMP", "TMPDIR"} {
		if val, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+val)
		}
	}
	cmd.Env = append(cmd.Env,
		"CLAUDE_IMPORT_CONVERSATIONS=1",
		"CLAUDE_CONFIG_DIR="+config,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"ANTHROPIC_BASE_URL=http://127.0.0.1:1",
	)
	return cmd.Output()
}
