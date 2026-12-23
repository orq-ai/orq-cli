package commands

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"

	"orq/cli/custom/launch"
)

const localDesktopOrg = "00000000-0000-4000-8000-000000000001"

var desktopUUID = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

func claudeDesktopRoot(home string) string {
	return filepath.Join(home, "Library", "Application Support", "Claude-3p")
}

func loadDesktopProfile() (*desktopProfile, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	return readDesktopProfile(claudeDesktopRoot(home), "/Library/Managed Preferences", u.Username)
}

func claudeDesktopTarget(dry, enable bool) (*launch.DesktopStore, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("Desktop history import currently supports local macOS gateway profiles")
	}
	return desktopTarget(loadDesktopProfile, requireDesktopClosed, dry, enable, os.Stderr)
}

func desktopTarget(load func() (*desktopProfile, error), requireClosed func() error, dry, enable bool, out io.Writer) (*launch.DesktopStore, error) {
	profile, err := load()
	if err != nil {
		return nil, err
	}
	if !dry {
		if err := requireClosed(); err != nil {
			return nil, err
		}
	}
	fmt.Fprintf(out, "Claude Desktop gateway: %s\n", profile.host)
	if !profile.importConfigured() {
		if dry {
			fmt.Fprintln(out, "Local import is unset in this profile. Restoring new chats needs --enable-desktop-import, which turns it on.")
		} else if !enable {
			return nil, errors.New("local import is unset. Add --enable-desktop-import to enable it for this profile")
		}
	}
	return &launch.DesktopStore{Directory: profile.store, Prepare: func() error {
		if err := requireClosed(); err != nil {
			return err
		}
		current, err := load()
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(profile, current) {
			return errors.New("Claude Desktop profile changed during conversion. Retry the import")
		}
		if current.importConfigured() {
			return nil
		}
		current.settings["claudeAiImport"] = map[string]any{"enabled": true}
		if err := writeJSONConfig(current.path, current.settings); err != nil {
			return err
		}
		fmt.Fprintln(out, "Enabled local import in this Claude Desktop gateway profile.")
		return nil
	}}, nil
}

func requireDesktopClosed() error {
	err := exec.Command("/usr/bin/pgrep", "-x", "Claude").Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil
	}
	return errors.New("quit Claude Desktop before importing chats")
}

type desktopProfile struct {
	path, store, host string
	settings          map[string]any
}

// importConfigured reports whether the profile already decides on local import,
// either way.
func (p *desktopProfile) importConfigured() bool {
	_, ok := p.settings["claudeAiImport"]
	return ok
}

func readDesktopProfile(root, managed, username string) (*desktopProfile, error) {
	for _, dir := range []string{managed, filepath.Join(managed, username)} {
		if _, err := os.Lstat(filepath.Join(dir, "com.anthropic.claudefordesktop.plist")); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("managed Claude Desktop profiles require administrator-approved import")
		}
	}
	cfg, err := readJSONConfig(filepath.Join(root, "claude_desktop_config.json"))
	if err != nil {
		return nil, err
	}
	if cfg["deploymentMode"] != "3p" {
		return nil, errors.New("launch Claude Desktop with your gateway profile once, then quit it")
	}
	library := filepath.Join(root, "configLibrary")
	meta, err := readJSONConfig(filepath.Join(library, "_meta.json"))
	if err != nil {
		return nil, err
	}
	id, _ := meta["appliedId"].(string)
	if !desktopUUID.MatchString(id) {
		return nil, errors.New("no active local Claude Desktop profile")
	}
	path := filepath.Join(library, id+".json")
	profile, err := readJSONConfig(path)
	if err != nil {
		return nil, err
	}
	if profile["inferenceProvider"] != "gateway" || profile["bootstrapUrl"] != nil || profile["bootstrapEnabled"] != nil || profile["deploymentOrganizationUuid"] != nil {
		return nil, errors.New("expected an unmanaged local Claude Desktop gateway profile")
	}
	gatewayURL, _ := profile["inferenceGatewayBaseUrl"].(string)
	gateway, err := url.Parse(gatewayURL)
	if err != nil || gateway.Scheme != "https" || gateway.Hostname() == "" || gateway.User != nil || profile["chatTabEnabled"] == false {
		return nil, errors.New("expected a Claude Desktop profile with Chat and an HTTPS gateway")
	}
	if raw, ok := profile["claudeAiImport"]; ok {
		policy, _ := raw.(map[string]any)
		if policy["enabled"] != true || policy["allowedOrganizationUuids"] != nil {
			return nil, errors.New("Claude Desktop policy does not allow local ZIP imports")
		}
	} else if profile["inferenceCredentialKind"] != "helper-script" {
		return nil, errors.New("enable Claude.ai data import in the local gateway profile first")
	}
	state, err := readJSONConfig(filepath.Join(root, "config.json"))
	if err != nil {
		return nil, err
	}
	account, _ := state["lastKnownAccountUuid"].(string)
	did, err := os.ReadFile(filepath.Join(root, "ant-did"))
	if err != nil {
		return nil, err
	}
	device, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(did)))
	if err != nil || !desktopUUID.MatchString(account) || string(device) != account {
		return nil, errors.New("cannot verify the active local Claude Desktop account")
	}
	origin, err := readJSONConfig(filepath.Join(root, "claude-code-sessions", account, localDesktopOrg+".profile-origin.json"))
	if err != nil {
		return nil, err
	}
	if origin["mode"] != "local" || origin["org"] != localDesktopOrg {
		return nil, errors.New("could not verify Claude Desktop local profile ownership")
	}
	base := filepath.Join(root, "local-agent-mode-sessions")
	var store string
	for _, dir := range []string{filepath.Join(base, account[:8], localDesktopOrg[:8]), filepath.Join(base, account, localDesktopOrg)} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() || store != "" {
			return nil, errors.New("ambiguous Claude Desktop session directory")
		}
		store = dir
	}
	if store == "" {
		return nil, errors.New("open Claude Desktop in gateway mode once to initialize local chat storage")
	}
	for _, p := range []string{store, path} {
		actual, err := filepath.EvalSymlinks(p)
		if err != nil || actual != p {
			return nil, errors.New("expected a local Claude Desktop directory without links")
		}
	}
	return &desktopProfile{path, store, gateway.Host, profile}, nil
}
