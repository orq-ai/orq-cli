package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	survey "github.com/AlecAivazis/survey/v2"
	"github.com/spf13/viper"

	"orq/cli/custom/auth"
)

func offerClaudeHistory() string {
	dir := viper.GetString("config-directory")
	if dir == "" || !StdoutIsTerminal() {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if _, err := os.Stat(filepath.Join(home, ".orq-claude-history")); err == nil {
		return ""
	}
	marker := filepath.Join(dir, "claude-history.offered")
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		return ""
	}
	fmt.Fprintln(os.Stderr, "Import your own claude.ai chats into Claude Code locally. Resuming a chat can send its history to the gateway and workspace traces.")
	fmt.Fprintln(os.Stderr, "To import later, run orq launch claude --import-history <export.zip>.")
	var path string
	if err := survey.AskOne(&survey.Input{Message: "Export ZIP path (Enter to skip)"}, &path, promptStdio()); err != nil {
		return ""
	}
	if err := auth.WriteSecretFile(marker, nil); err != nil {
		Warn("could not save the import prompt preference")
	}
	return strings.TrimSpace(path)
}
