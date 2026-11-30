package gitlink

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	activeFileName = "orq-open-threads.json"
	activeVersion  = 1
	activeMaxAge   = 24 * time.Hour
)

type ActiveThread struct {
	ID      string
	Profile string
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
		threads = append(threads, ActiveThread{ID: id, Profile: entry.Profile})
	}
	sort.Slice(threads, func(i, j int) bool { return threads[i].ID < threads[j].ID })
	return threads
}
