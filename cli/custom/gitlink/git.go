package gitlink

import (
	"bytes"
	"context"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
)

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func gitSucceeds(ctx context.Context, dir string, args ...string) bool {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	return cmd.Run() == nil
}

func RepoURL(ctx context.Context, dir string) string {
	raw, err := gitOutput(ctx, dir, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return stripCredentials(raw)
}

var scpLikeRemote = regexp.MustCompile(`^(?:[^@/\s]+@)?([^:/\s]{2,}):(.+)$`)

func stripCredentials(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		if err != nil || u.Scheme == "file" {
			return ""
		}
		// Rebuilt from the parts that name the repository: user info, query and
		// fragment can all carry a token.
		clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
		return strings.TrimSuffix(clean.String(), "/")
	}
	match := scpLikeRemote.FindStringSubmatch(value)
	if match == nil || strings.HasPrefix(match[2], "//") {
		return ""
	}
	return "ssh://" + match[1] + "/" + strings.TrimLeft(match[2], "/")
}

func branchName(ctx context.Context, dir string) string {
	name, err := gitOutput(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		return ""
	}
	return name
}

func isMergeCommit(ctx context.Context, dir, rev string) bool {
	return gitSucceeds(ctx, dir, "rev-parse", "--verify", "-q", rev+"^2")
}
