package gitlink

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	NotesRef        = "refs/notes/orq"
	PushNotesConfig = "orq.pushNotes"

	mergeMarkerName = "orq-merge-marker.json"
	hookTimeout     = 5 * time.Second
)

type Runner struct {
	Version string
}

type mergeMarker struct {
	FirstParent string `json:"first_parent"`
	Tree        string `json:"tree"`
	Remote      bool   `json:"remote"`
}

func (r Runner) Run(ctx context.Context, hook string, args []string) {
	ctx, cancel := context.WithTimeout(ctx, hookTimeout)
	defer cancel()
	gitDir, err := gitOutput(ctx, "", "rev-parse", "--absolute-git-dir")
	if err != nil || gitDir == "" {
		return
	}
	switch hook {
	case "post-commit":
		r.postCommit(ctx, gitDir)
	case "pre-merge-commit":
		r.preMergeCommit(ctx, gitDir)
	case "post-merge":
		r.postMerge(ctx, gitDir)
	case "pre-push":
		prePush(ctx, args)
	}
}

func (r Runner) postCommit(ctx context.Context, gitDir string) {
	threads := threadsToLink(gitDir, time.Now(), os.Getenv)
	if len(threads) == 0 {
		return
	}
	head, err := gitOutput(ctx, "", "rev-parse", "HEAD")
	if err != nil || isMergeCommit(ctx, "", head) {
		return
	}
	r.recordLinks(ctx, threads, "commit", head)
}

func (r Runner) preMergeCommit(ctx context.Context, gitDir string) {
	if len(threadsToLink(gitDir, time.Now(), os.Getenv)) == 0 {
		return
	}
	firstParent, err := gitOutput(ctx, "", "rev-parse", "HEAD")
	if err != nil {
		return
	}
	tree, err := gitOutput(ctx, "", "write-tree")
	if err != nil {
		return
	}
	data, err := json.Marshal(mergeMarker{FirstParent: firstParent, Tree: tree, Remote: mergeCameFromRemote(ctx)})
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(gitDir, mergeMarkerName), data, 0o600)
}

func (r Runner) postMerge(ctx context.Context, gitDir string) {
	markerPath := filepath.Join(gitDir, mergeMarkerName)
	data, err := os.ReadFile(markerPath)
	_ = os.Remove(markerPath)
	if err != nil {
		return
	}
	var marker mergeMarker
	if json.Unmarshal(data, &marker) != nil || marker.Remote {
		return
	}
	threads := threadsToLink(gitDir, time.Now(), os.Getenv)
	if len(threads) == 0 {
		return
	}
	head, err := gitOutput(ctx, "", "rev-parse", "HEAD")
	if err != nil || !isMergeCommit(ctx, "", head) {
		return
	}
	firstParent, _ := gitOutput(ctx, "", "rev-parse", "HEAD^1")
	tree, _ := gitOutput(ctx, "", "rev-parse", "HEAD^{tree}")
	if firstParent != marker.FirstParent || tree != marker.Tree {
		return
	}
	r.recordLinks(ctx, threads, "merge", head)
}

func prePush(ctx context.Context, args []string) {
	if len(args) == 0 || args[0] == "" {
		return
	}
	if enabled, err := gitOutput(ctx, "", "config", "--type=bool", "--get", PushNotesConfig); err != nil || enabled != "true" {
		return
	}
	if !gitSucceeds(ctx, "", "rev-parse", "--verify", "-q", NotesRef) {
		return
	}
	_ = spawnDetached("git", []string{"GIT_TERMINAL_PROMPT=0"}, "push", "--no-verify", args[0], NotesRef)
}

func (r Runner) recordLinks(ctx context.Context, threads []ActiveThread, kind, ref string) {
	appendNotes(ctx, threads, ref)
	repo := RepoURL(ctx, "")
	branch := branchName(ctx, "")
	now := time.Now()
	grouped := map[string][]link{}
	var profiles []string
	for _, t := range threads {
		if _, seen := grouped[t.Profile]; !seen {
			profiles = append(profiles, t.Profile)
		}
		grouped[t.Profile] = append(grouped[t.Profile], link{threadID: t.ID, kind: kind, ref: ref})
	}
	for _, profile := range profiles {
		body, err := buildLogsRequest(r.Version, repo, branch, grouped[profile], now)
		if err != nil {
			continue
		}
		_ = spawnDelivery(Delivery{Profile: profile, Body: body})
	}
}

func appendNotes(ctx context.Context, threads []ActiveThread, sha string) {
	existing, _ := gitOutput(ctx, "", "notes", "--ref=orq", "show", sha)
	have := strings.Split(existing, "\n")
	var lines []string
	for _, t := range threads {
		line := "orq:" + t.ID
		if !slices.Contains(have, line) {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return
	}
	_, _ = gitOutput(ctx, "", "notes", "--ref=orq", "append", "-m", strings.Join(lines, "\n"), sha)
}

func mergeCameFromRemote(ctx context.Context) bool {
	action := strings.Fields(os.Getenv("GIT_REFLOG_ACTION"))
	if len(action) == 0 {
		return false
	}
	switch action[0] {
	case "pull":
		return true
	case "merge":
	default:
		return false
	}
	var named []string
	for _, word := range action[1:] {
		if !strings.HasPrefix(word, "-") {
			named = append(named, word)
		}
	}
	if len(named) == 0 {
		return true
	}
	for _, word := range named {
		if word == "FETCH_HEAD" {
			return true
		}
		if full, err := gitOutput(ctx, "", "rev-parse", "--symbolic-full-name", word); err == nil && strings.HasPrefix(full, "refs/remotes/") {
			return true
		}
	}
	return false
}
