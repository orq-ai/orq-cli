package gitlink

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

type NoteEntry struct {
	Commit  string   `json:"commit"`
	Short   string   `json:"short"`
	Subject string   `json:"subject"`
	Threads []string `json:"threads"`
}

type NotesReport struct {
	Repo    string      `json:"repo"`
	Entries []NoteEntry `json:"entries"`
}

const (
	fieldSep  = "\x1f"
	recordSep = "\x1e"
)

func Notes(ctx context.Context, repo, commit string) (*NotesReport, error) {
	top, _, err := locate(ctx, repo)
	if err != nil {
		return nil, err
	}
	wd, err := workDir(repo)
	if err != nil {
		return nil, err
	}
	report := &NotesReport{Repo: top, Entries: []NoteEntry{}}
	var shas []string
	if commit != "" {
		sha, err := gitOutput(ctx, wd, "rev-parse", "--verify", "-q", commit+"^{commit}")
		if err != nil || sha == "" {
			return nil, fmt.Errorf("%q is not a commit in this repository", commit)
		}
		shas = []string{sha}
	} else {
		listed, err := gitOutput(ctx, wd, "notes", "--ref=orq", "list")
		if err != nil || listed == "" {
			return report, nil
		}
		for _, line := range strings.Split(listed, "\n") {
			if _, object, ok := strings.Cut(line, " "); ok {
				shas = append(shas, object)
			}
		}
	}
	entries, err := readNotes(ctx, wd, shas)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if commit != "" || len(e.Threads) > 0 {
			report.Entries = append(report.Entries, e)
		}
	}
	return report, nil
}

func readNotes(ctx context.Context, wd string, shas []string) ([]NoteEntry, error) {
	if len(shas) == 0 {
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, "git", "log", "--no-walk", "--stdin", "--notes=orq",
		"--format=%H"+fieldSep+"%h"+fieldSep+"%s"+fieldSep+"%N"+recordSep)
	cmd.Dir = wd
	cmd.Stdin = strings.NewReader(strings.Join(shas, "\n") + "\n")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, errors.New("could not read the commits: " + strings.TrimSpace(stderr.String()))
	}
	var entries []NoteEntry
	for _, record := range strings.Split(out.String(), recordSep) {
		fields := strings.SplitN(strings.TrimLeft(record, "\n"), fieldSep, 4)
		if len(fields) != 4 {
			continue
		}
		entries = append(entries, NoteEntry{Commit: fields[0], Short: fields[1], Subject: fields[2], Threads: threadIDs(fields[3])})
	}
	return entries, nil
}

func threadIDs(note string) []string {
	ids := []string{}
	for _, line := range strings.Split(note, "\n") {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "orq:"); ok && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
