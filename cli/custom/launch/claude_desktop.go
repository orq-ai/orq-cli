package launch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type DesktopStore struct {
	Directory string
	Prepare   func() error
}

var desktopID = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

type desktopChat struct {
	id, title, transcript string
	created, updated      int64
}

func (store *DesktopStore) restore(scratch string, parts []historySummary, dry bool, out io.Writer) error {
	seen := map[string]bool{}
	var chats []desktopChat
	skipped := 0
	for _, part := range parts {
		n := len(part.SessionIDs)
		if len(part.Titles) != n || len(part.JSONLPaths) != n || len(part.CreatedAts) != n || len(part.UpdatedAts) != n || n < part.Counts.Conversations {
			return errors.New("incomplete Claude Desktop conversion summary")
		}
		for i, id := range part.SessionIDs {
			if !desktopID.MatchString(id) {
				return errors.New("invalid converted conversation ID")
			}
			if seen[id] {
				skipped++
				continue
			}
			seen[id] = true
			exists, err := store.contains(id)
			if err != nil {
				return err
			}
			if exists {
				skipped++
				continue
			}
			rel, err := filepath.Rel(filepath.Join(scratch, "projects"), part.JSONLPaths[i])
			if err != nil || !filepath.IsLocal(rel) || filepath.Base(rel) != id+".jsonl" || strings.Count(rel, string(filepath.Separator)) != 1 {
				return errors.New("unexpected converted transcript path")
			}
			chats = append(chats, desktopChat{id, part.Titles[i], rel, part.CreatedAts[i], part.UpdatedAts[i]})
		}
	}
	if dry {
		fmt.Fprintf(out, "Claude Desktop preview · New chats %d · Already present or repeated %d\n", len(chats), skipped)
		return nil
	}
	if len(chats) > 0 {
		source, err := os.OpenRoot(filepath.Join(scratch, "projects"))
		if err != nil {
			return err
		}
		defer source.Close()
		if err := store.Prepare(); err != nil {
			return err
		}
		for i, chat := range chats {
			if err := store.publish(source, chat); err != nil {
				return fmt.Errorf("restored %d of %d Desktop chats. Retry with Claude Desktop closed: %w", i, len(chats), err)
			}
		}
	}
	fmt.Fprintf(out, "Claude Desktop · Restored %d chats · Already present or repeated %d\n", len(chats), skipped)
	fmt.Fprintln(out, "Reopen Claude Desktop in gateway mode. Review each chat before choosing Trust and resume.")
	return nil
}

func (store *DesktopStore) contains(id string) (bool, error) {
	for _, prefix := range []string{"", "agent"} {
		name := filepath.Join(store.Directory, prefix, "local_"+id)
		info, err := os.Lstat(name + ".json")
		if err == nil {
			if !info.Mode().IsRegular() {
				return false, errors.New("unexpected Desktop session record")
			}
			return true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func (store *DesktopStore) publish(source *os.Root, chat desktopChat) error {
	file, err := source.Open(chat.transcript)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("invalid converted transcript")
	}
	sid := "local_" + chat.id
	dir := filepath.Join(store.Directory, sid)
	// restore only publishes chats without a session record, and the record is
	// linked last. A directory here is what an import killed midway left behind.
	if info, err := os.Lstat(dir); err == nil {
		if !info.IsDir() {
			return errors.New("unexpected file at a Desktop session directory")
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			os.RemoveAll(dir)
		}
	}()
	project := filepath.Join(dir, ".claude", "projects", "session")
	if err := os.MkdirAll(project, 0700); err != nil {
		return err
	}
	outputs := filepath.Join(dir, "outputs")
	if err := os.Mkdir(outputs, 0700); err != nil {
		return err
	}
	dst, err := os.OpenFile(filepath.Join(project, chat.id+".jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, file)
	closeErr := dst.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if chat.created <= 0 {
		chat.created = time.Now().UnixMilli()
	}
	if chat.updated <= 0 {
		chat.updated = chat.created
	}
	if chat.title == "" {
		chat.title = "Imported conversation"
	}
	process := "orq-import-" + strings.ReplaceAll(chat.id, "-", "")[:20]
	record := map[string]any{
		"sessionId": sid, "cliSessionId": chat.id, "processName": process, "vmProcessName": process,
		"cwd": outputs, "sessionType": "chat", "importedFrom": "claude-ai-chat",
		"title": chat.title, "createdAt": chat.created, "lastActivityAt": chat.updated,
		"isArchived": false, "userSelectedFolders": []string{}, "folderMountNames": map[string]string{},
		"resolvedFolderKinds": []string{}, "pendingNotifications": []string{},
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	staging := filepath.Join(dir, ".orq-import")
	if err := os.WriteFile(staging, data, 0600); err != nil {
		return err
	}
	if err := os.Link(staging, dir+".json"); err != nil {
		return err
	}
	published = true
	return os.Remove(staging)
}
