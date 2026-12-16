package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	survey "github.com/AlecAivazis/survey/v2"
	"github.com/spf13/viper"

	"orq/cli/custom/auth"
)

func offerClaudeHistory() (string, bool) {
	dir := viper.GetString("config-directory")
	if dir == "" || !StdoutIsTerminal() {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	desktop := false
	if runtime.GOOS == "darwin" {
		cfg, err := readJSONConfig(filepath.Join(claudeDesktopRoot(home), "claude_desktop_config.json"))
		desktop = err == nil && cfg["deploymentMode"] == "3p"
	}
	if _, err := os.Stat(filepath.Join(home, ".orq-claude-history")); !desktop && err == nil {
		return "", false
	}
	marker := filepath.Join(dir, "claude-history.offered")
	if desktop {
		marker = filepath.Join(dir, "claude-desktop-history.offered")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if desktop {
		fmt.Fprintln(os.Stderr, "Restore your own claude.ai chats to Claude Desktop on this Mac. Quit Desktop first. This enables local import if unset. Resuming sends chat history to the Desktop gateway.")
		fmt.Fprintln(os.Stderr, "Already imported in Desktop? Press Enter to skip. To get a ZIP, choose Settings > Privacy > Export data on claude.ai and download it from the email.")
		fmt.Fprintln(os.Stderr, "To import later, run orq launch claude --import-desktop-history <export.zip> --enable-desktop-import.")
	} else {
		fmt.Fprintln(os.Stderr, "Import your own claude.ai chats into Claude Code locally. Resuming a chat can send its history to the gateway and workspace traces.")
		fmt.Fprintln(os.Stderr, "To import later, run orq launch claude --import-history <export.zip>.")
	}
	message := "Export ZIP path (Enter to skip)"
	if desktop && os.Getenv("ORQ_CLAUDE_EXPORT_CLIENT_ID") != "" {
		message = "Type auto to authorize a one-time Claude export, or enter a ZIP path (Enter to skip)"
	}
	var path string
	if err := survey.AskOne(&survey.Input{Message: message}, &path, promptStdio()); err != nil {
		return "", false
	}
	if err := auth.WriteSecretFile(marker, nil); err != nil {
		Warn("could not save the import prompt preference")
	}
	return strings.TrimSpace(path), desktop
}
