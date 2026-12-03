package gitlink

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	blockBegin = "# >>> orq git hooks (managed by `orq threads git setup`) >>>"
	blockEnd   = "# <<< orq git hooks <<<"
	blockMark  = "# >>> orq git hooks"
	shebang    = "#!/bin/sh"
)

var HookNames = []string{"post-commit", "pre-merge-commit", "post-merge", "pre-push"}

var shellInterpreters = []string{"sh", "bash", "dash", "zsh", "ksh", "ash"}

type HookStatus string

const (
	StatusInstalled HookStatus = "installed"
	StatusUpdated   HookStatus = "updated"
	StatusUnchanged HookStatus = "unchanged"
	StatusRemoved   HookStatus = "removed"
	StatusAbsent    HookStatus = "absent"
	StatusManual    HookStatus = "manual"
	StatusMissing   HookStatus = "missing"
	StatusSkipped   HookStatus = "skipped"
)

type HookResult struct {
	Hook   string     `json:"hook"`
	Path   string     `json:"path"`
	Status HookStatus `json:"status"`
	Reason string     `json:"reason,omitempty"`
	Block  string     `json:"block,omitempty"`
}

type ConfigChange struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type Report struct {
	Repo       string         `json:"repo"`
	DryRun     bool           `json:"dry_run"`
	HooksDir   string         `json:"hooks_dir"`
	HooksPath  string         `json:"core_hooks_path,omitempty"`
	Hooks      []HookResult   `json:"hooks"`
	Config     []ConfigChange `json:"config_changes,omitempty"`
	ManualLine []string       `json:"manual_lines,omitempty"`
}

type StatusReport struct {
	Repo      string       `json:"repo"`
	HooksDir  string       `json:"hooks_dir"`
	HooksPath string       `json:"core_hooks_path,omitempty"`
	Hooks     []HookResult `json:"hooks"`
	PushNotes bool         `json:"push_notes"`
}

func ManualLine(hook string) string {
	return fmt.Sprintf(`command -v orq >/dev/null 2>&1 && orq hook %s "$@" </dev/null >/dev/null 2>&1 || true`, hook)
}

func Install(ctx context.Context, repo, binary string, dryRun bool) (*Report, error) {
	return apply(ctx, repo, true, dryRun, func(path, hook string) HookResult { return installHook(path, hook, binary, dryRun) })
}

func Uninstall(ctx context.Context, repo string, dryRun bool) (*Report, error) {
	return apply(ctx, repo, false, dryRun, func(path, hook string) HookResult { return uninstallHook(path, hook, dryRun) })
}

func SetPushNotes(ctx context.Context, repo string, enabled, dryRun bool) (ConfigChange, error) {
	value := "false"
	if enabled {
		value = "true"
	}
	change := ConfigChange{Key: PushNotesConfig, Value: value}
	if dryRun {
		return change, nil
	}
	_, err := gitOutput(ctx, repo, "config", "--type=bool", PushNotesConfig, value)
	return change, err
}

func PushNotesEnabled(ctx context.Context, repo string) bool {
	value, err := gitOutput(ctx, repo, "config", "--type=bool", "--get", PushNotesConfig)
	return err == nil && value == "true"
}

func apply(ctx context.Context, repo string, install, dryRun bool, op func(path, hook string) HookResult) (*Report, error) {
	top, hooksDir, err := locate(ctx, repo)
	if err != nil {
		return nil, err
	}
	report := &Report{Repo: top, DryRun: dryRun, HooksDir: hooksDir}
	if configured := configuredHooksPath(ctx, repo); configured != "" {
		report.HooksPath = configured
		for _, hook := range HookNames {
			report.Hooks = append(report.Hooks, HookResult{Hook: hook, Path: filepath.Join(hooksDir, hook), Status: StatusManual, Reason: "core.hooksPath is set"})
			report.ManualLine = append(report.ManualLine, ManualLine(hook))
		}
		return report, nil
	}
	for _, hook := range HookNames {
		result := op(filepath.Join(hooksDir, hook), hook)
		if install && result.Status == StatusManual {
			report.ManualLine = append(report.ManualLine, ManualLine(hook))
		}
		report.Hooks = append(report.Hooks, result)
	}
	return report, nil
}

func configuredHooksPath(ctx context.Context, repo string) string {
	configured, err := gitOutput(ctx, repo, "config", "--get", "core.hooksPath")
	if err != nil {
		return ""
	}
	return configured
}

func workDir(repo string) (string, error) {
	if repo == "" {
		return os.Getwd()
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("--repo %s is not a directory", repo)
	}
	return abs, nil
}

// RepoRoot is the top of the git repository holding repo, or the working
// directory when repo is empty.
func RepoRoot(ctx context.Context, repo string) (string, error) {
	top, _, err := locate(ctx, repo)
	return top, err
}

func locate(ctx context.Context, repo string) (top, hooksDir string, err error) {
	wd, err := workDir(repo)
	if err != nil {
		return "", "", err
	}
	if !gitSucceeds(ctx, wd, "rev-parse", "--git-dir") {
		return "", "", errors.New("not inside a git repository")
	}
	top, _ = gitOutput(ctx, wd, "rev-parse", "--show-toplevel")
	if top == "" {
		top = wd
	}
	dir, err := gitOutput(ctx, wd, "rev-parse", "--git-path", "hooks")
	if err != nil || dir == "" {
		return "", "", errors.New("could not locate the hooks directory")
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(wd, dir)
	}
	return top, filepath.Clean(dir), nil
}

func hookBlock(hook, binary string) string {
	lines := []string{
		blockBegin,
		"__orq_rc=$?",
		"__orq_bin=$(command -v orq 2>/dev/null || true)",
	}
	if binary != "" {
		lines = append(lines, fmt.Sprintf("[ -n \"$__orq_bin\" ] || __orq_bin=%s", shellQuote(binary)))
	}
	lines = append(lines,
		fmt.Sprintf(`[ -x "$__orq_bin" ] && "$__orq_bin" hook %s "$@" </dev/null >/dev/null 2>&1 || :`, hook),
		`(exit "$__orq_rc")`,
		blockEnd,
	)
	return strings.Join(lines, "\n") + "\n"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func installHook(path, hook, binary string, dryRun bool) HookResult {
	result := HookResult{Hook: hook, Path: path}
	block := hookBlock(hook, binary)
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if !dryRun {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return failed(result, err)
			}
			if err := writeFileAtomic(path, []byte(shebang+"\n"+block), 0o755); err != nil {
				return failed(result, err)
			}
		}
		result.Status = StatusInstalled
		if dryRun {
			result.Block = block
		}
		return result
	case err != nil:
		return failed(result, err)
	case info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular():
		result.Status, result.Reason = StatusManual, "the hook is a symlink"
		return result
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return failed(result, err)
	}
	content := string(data)
	if !isShellScript(content) {
		result.Status, result.Reason = StatusManual, "the hook is not a shell script"
		return result
	}
	updated, found, err := replaceBlock(content, block)
	if err != nil {
		return failed(result, err)
	}
	if !found {
		updated = appendBlock(content, block)
	}
	if updated == content {
		result.Status = StatusUnchanged
		return result
	}
	if !dryRun {
		if err := writeFileAtomic(path, []byte(updated), info.Mode().Perm()); err != nil {
			return failed(result, err)
		}
	}
	result.Status = StatusUpdated
	if dryRun {
		result.Block = block
	}
	if info.Mode().Perm()&0o111 == 0 {
		result.Reason = "the hook file is not executable, so git skips it"
	}
	return result
}

func uninstallHook(path, hook string, dryRun bool) HookResult {
	result := HookResult{Hook: hook, Path: path}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		result.Status = StatusAbsent
		return result
	}
	if err != nil {
		return failed(result, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		result.Status = StatusAbsent
		return result
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return failed(result, err)
	}
	content := string(data)
	remaining, found, err := removeBlock(content)
	if err != nil {
		return failed(result, err)
	}
	if !found {
		result.Status = StatusAbsent
		return result
	}
	result.Status = StatusRemoved
	if dryRun {
		if onlyShebang(remaining) {
			result.Reason = "the hook file would be deleted"
		}
		return result
	}
	if onlyShebang(remaining) {
		if err := os.Remove(path); err != nil {
			return failed(result, err)
		}
		return result
	}
	if err := writeFileAtomic(path, []byte(remaining), info.Mode().Perm()); err != nil {
		return failed(result, err)
	}
	return result
}

func failed(result HookResult, err error) HookResult {
	result.Status, result.Reason = StatusManual, err.Error()
	return result
}

func isShellScript(content string) bool {
	first, _, _ := strings.Cut(content, "\n")
	first = strings.TrimSpace(first)
	if !strings.HasPrefix(first, "#!") {
		return true
	}
	fields := strings.Fields(strings.TrimPrefix(first, "#!"))
	for i, field := range fields {
		base := filepath.Base(field)
		if base == "env" {
			continue
		}
		if strings.HasPrefix(field, "-") && i > 0 {
			continue
		}
		for _, shell := range shellInterpreters {
			if base == shell {
				return true
			}
		}
		return false
	}
	return false
}

func blockBounds(lines []string) (begin, end int, err error) {
	begin, end = -1, -1
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, blockMark) && begin == -1:
			begin = i
		case line == blockEnd && begin != -1:
			end = i
		}
	}
	if begin != -1 && end == -1 {
		return 0, 0, errors.New("found the opening orq marker without its closing marker")
	}
	return begin, end, nil
}

func replaceBlock(content, block string) (string, bool, error) {
	lines := strings.SplitAfter(content, "\n")
	trimmed := trimLineEnds(lines)
	begin, end, err := blockBounds(trimmed)
	if err != nil || begin == -1 {
		return content, false, err
	}
	var b strings.Builder
	b.WriteString(strings.Join(lines[:begin], ""))
	b.WriteString(block)
	b.WriteString(strings.Join(lines[end+1:], ""))
	return b.String(), true, nil
}

func removeBlock(content string) (string, bool, error) {
	lines := strings.SplitAfter(content, "\n")
	trimmed := trimLineEnds(lines)
	begin, end, err := blockBounds(trimmed)
	if err != nil || begin == -1 {
		return content, false, err
	}
	if begin > 0 && trimmed[begin-1] == "" {
		begin--
	}
	return strings.Join(lines[:begin], "") + strings.Join(lines[end+1:], ""), true, nil
}

func trimLineEnds(lines []string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = strings.TrimRight(line, "\r\n")
	}
	return out
}

func appendBlock(content, block string) string {
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return content + "\n" + block
}

func onlyShebang(content string) bool {
	trimmed := strings.TrimSpace(content)
	return trimmed == "" || (strings.HasPrefix(trimmed, "#!") && !strings.Contains(trimmed, "\n"))
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".orq-hook-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func Status(ctx context.Context, repo string) (*StatusReport, error) {
	top, hooksDir, err := locate(ctx, repo)
	if err != nil {
		return nil, err
	}
	report := &StatusReport{Repo: top, HooksDir: hooksDir, HooksPath: configuredHooksPath(ctx, repo), PushNotes: PushNotesEnabled(ctx, repo)}
	for _, hook := range HookNames {
		report.Hooks = append(report.Hooks, inspectHook(filepath.Join(hooksDir, hook), hook, report.HooksPath != ""))
	}
	return report, nil
}

func inspectHook(path, hook string, hooksPathSet bool) HookResult {
	result := HookResult{Hook: hook, Path: path}
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return missingHook(result, hooksPathSet)
	case err != nil:
		result.Status, result.Reason = StatusSkipped, err.Error()
		return result
	case info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular():
		result.Status, result.Reason = StatusSkipped, "the hook is a symlink"
		return result
	}
	data, err := os.ReadFile(path)
	if err != nil {
		result.Status, result.Reason = StatusSkipped, err.Error()
		return result
	}
	content := string(data)
	if !isShellScript(content) {
		result.Status, result.Reason = StatusSkipped, "the hook is not a shell script"
		return result
	}
	begin, _, err := blockBounds(trimLineEnds(strings.SplitAfter(content, "\n")))
	switch {
	case err != nil:
		result.Status, result.Reason = StatusSkipped, err.Error()
	case begin != -1:
		result.Status = StatusInstalled
	case strings.Contains(content, "orq hook "+hook):
		result.Status, result.Reason = StatusInstalled, "added by hand"
	default:
		return missingHook(result, hooksPathSet)
	}
	return result
}

func missingHook(result HookResult, hooksPathSet bool) HookResult {
	result.Status = StatusMissing
	if hooksPathSet {
		result.Reason = "core.hooksPath is set; add the line yourself"
	}
	return result
}
