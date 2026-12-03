package gitlink

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	activeFileName  = "orq-open-threads.json"
	activeVersion   = 1
	activeMaxAge    = 24 * time.Hour
	activeIdleLimit = 2 * time.Hour
)

var sessionIDEnvVars = []string{"CLAUDE_CODE_SESSION_ID", "CODEX_SESSION_ID", "OPENCODE_SESSION_ID", "ORQ_THREAD_ID"}

type ActiveThread struct {
	ID        string
	Profile   string
	UpdatedAt time.Time
}

type activeFile struct {
	Version int                    `json:"version"`
	Threads map[string]activeEntry `json:"threads"`
}

type activeEntry struct {
	Profile   string `json:"profile"`
	UpdatedAt string `json:"updated_at"`
}

func readActiveThreads(gitDir string, now time.Time) []ActiveThread {
	data, err := os.ReadFile(filepath.Join(gitDir, activeFileName))
	if err != nil {
		return nil
	}
	var file activeFile
	if json.Unmarshal(data, &file) != nil || file.Version != activeVersion {
		return nil
	}
	var threads []ActiveThread
	for id, entry := range file.Threads {
		updated, err := time.Parse(time.RFC3339, entry.UpdatedAt)
		if err != nil || now.Sub(updated) > activeMaxAge {
			continue
		}
		threads = append(threads, ActiveThread{ID: id, Profile: entry.Profile, UpdatedAt: updated})
	}
	sort.Slice(threads, func(i, j int) bool { return threads[i].ID < threads[j].ID })
	return threads
}

// threadsToLink picks the session making the commit. A Codex or OpenCode
// session started inside Claude Code inherits CLAUDE_CODE_SESSION_ID, so every
// session variable set is a candidate and the registered one updated last wins.
func threadsToLink(gitDir string, now time.Time, getenv func(string) string) []ActiveThread {
	threads := readActiveThreads(gitDir, now)
	if sessionIDs := committingSessionIDs(getenv); len(sessionIDs) > 0 {
		var latest *ActiveThread
		for i := range threads {
			thread := &threads[i]
			if !slices.Contains(sessionIDs, thread.ID) {
				continue
			}
			if latest == nil || thread.UpdatedAt.After(latest.UpdatedAt) {
				latest = thread
			}
		}
		if latest == nil {
			return nil
		}
		return []ActiveThread{*latest}
	}
	var latest *ActiveThread
	for i := range threads {
		thread := &threads[i]
		if now.Sub(thread.UpdatedAt) > activeIdleLimit {
			continue
		}
		if latest == nil || thread.UpdatedAt.After(latest.UpdatedAt) {
			latest = thread
		}
	}
	if latest == nil {
		return nil
	}
	return []ActiveThread{*latest}
}

func committingSessionIDs(getenv func(string) string) []string {
	var ids []string
	for _, name := range sessionIDEnvVars {
		if value := strings.TrimSpace(getenv(name)); value != "" && !slices.Contains(ids, value) {
			ids = append(ids, value)
		}
	}
	return ids
}
