package gitlink

import (
	"encoding/json"
	"os"
	"path/filepath"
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

func threadsToLink(gitDir string, now time.Time, getenv func(string) string) []ActiveThread {
	threads := readActiveThreads(gitDir, now)
	if sessionID := committingSessionID(getenv); sessionID != "" {
		for _, thread := range threads {
			if thread.ID == sessionID {
				return []ActiveThread{thread}
			}
		}
		return nil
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

func committingSessionID(getenv func(string) string) string {
	for _, name := range sessionIDEnvVars {
		if value := strings.TrimSpace(getenv(name)); value != "" {
			return value
		}
	}
	return ""
}
