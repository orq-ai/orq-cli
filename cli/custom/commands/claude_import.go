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
	"orq/cli/custom/launch"
)

// desktopImportConsent asks before the first-launch import turns on a setting in
// the Desktop profile, and returns whether to enable it and whether to go on.
// A profile that cannot be read is not asked about: the import reports why.
func desktopImportConsent(load func() (*desktopProfile, error), ask func(string) (bool, error)) (enable, proceed bool, err error) {
	profile, err := load()
	if err != nil || profile.importConfigured() {
		return false, true, nil
	}
	enable, err = ask(fmt.Sprintf("Local import is not enabled in the Claude Desktop profile for %s. Enable it?", profile.host))
	return enable, enable && err == nil, err
}

func offerClaudeHistory() launch.HistoryOffer {
	dir := viper.GetString("config-directory")
	if dir == "" || !StdoutIsTerminal() {
		return launch.HistoryOffer{}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return launch.HistoryOffer{}
	}
	desktop := false
	if runtime.GOOS == "darwin" {
		cfg, err := readJSONConfig(filepath.Join(claudeDesktopRoot(home), "claude_desktop_config.json"))
		desktop = err == nil && cfg["deploymentMode"] == "3p"
	}
	if _, err := os.Stat(filepath.Join(home, ".orq-claude-history")); !desktop && err == nil {
		return launch.HistoryOffer{}
	}
	marker := filepath.Join(dir, "claude-history.offered")
	if desktop {
		marker = filepath.Join(dir, "claude-desktop-history.offered")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		return launch.HistoryOffer{}
	}
	if desktop {
		fmt.Fprintln(os.Stderr, "Restore your own claude.ai chats to Claude Desktop on this Mac. Quit Desktop first. Resuming sends chat history to the Desktop gateway.")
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
		return launch.HistoryOffer{}
	}
	done := func() {
		if err := auth.WriteSecretFile(marker, nil); err != nil {
			Warn("could not save the import prompt preference")
		}
	}
	path = strings.TrimSpace(path)
	if path == "" {
		done()
		return launch.HistoryOffer{}
	}
	enable := false
	if desktop {
		var proceed bool
		enable, proceed, err = desktopImportConsent(loadDesktopProfile, func(message string) (bool, error) {
			answer := false
			err := survey.AskOne(&survey.Confirm{Message: message}, &answer, promptStdio())
			return answer, err
		})
		if err != nil {
			return launch.HistoryOffer{}
		}
		if !proceed {
			done()
			fmt.Fprintln(os.Stderr, "Skipped the import. The Claude Desktop profile is unchanged.")
			return launch.HistoryOffer{}
		}
	}
	return launch.HistoryOffer{Zip: path, Desktop: desktop, EnableDesktopImport: enable, Done: done}
}
