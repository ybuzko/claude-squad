package app

import (
	"claude-squad/config"
	"claude-squad/log"
	"claude-squad/session"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// archiveWait is how long `cs archive` waits for the sessions to be archived; cs looks
// for requests on each Linear poll, and removing a worktree can take a while.
const archiveWait = 60 * time.Second

// RequestArchive is `cs archive`: it queues a request for each session, waits for cs to
// act on them and writes what happened to w. It queues nothing if a name is unknown, and
// returns an error unless every session is archived or waits for its own turn to end.
func RequestArchive(names []string, from string, force bool, w io.Writer) error {
	return requestArchive(names, from, force, w, archiveWait, savedSessions)
}

func requestArchive(names []string, from string, force bool, w io.Writer, wait time.Duration, load func() ([]session.InstanceData, error)) error {
	all, err := load()
	if err != nil {
		return err
	}
	for _, name := range names {
		if findSaved(all, name) == nil {
			return fmt.Errorf("no session %q; nothing was archived", name)
		}
	}
	waiting := make(map[string]string) // by title, the request file
	for _, name := range names {
		d := findSaved(all, name)
		if d.Archived {
			fmt.Fprintf(w, "%s: already archived\n", d.Title)
			continue
		}
		path, err := QueueArchive(d.Title, from, force)
		if err != nil {
			return err
		}
		log.InfoLog.Printf("cs archive: queued %s from %s%s", d.Title, from, map[bool]string{true: " (--force)"}[force])
		if from == session.StatusKeyFor(d.Title, d.IssueID) && !force {
			fmt.Fprintf(w, "%s: this is the session you are in; it is archived once this turn ends\n", d.Title)
			continue
		}
		waiting[d.Title] = path
	}
	for end := time.Now().Add(wait); len(waiting) > 0 && time.Now().Before(end); time.Sleep(min(wait, 500*time.Millisecond)) {
		if all, err = load(); err != nil {
			continue // being written
		}
		for title := range waiting {
			d := findSaved(all, title)
			if d == nil || !d.Archived {
				continue
			}
			// The worktree goes last; if its work cannot be committed the session comes back.
			if _, err := os.Stat(d.Worktree.WorktreePath); err == nil && d.Worktree.WorktreePath != "" {
				continue
			}
			fmt.Fprintf(w, "%s: archived\n", title)
			delete(waiting, title)
		}
	}
	for title, path := range waiting {
		if _, err := os.Stat(path); err == nil {
			fmt.Fprintf(w, "%s: not archived yet. It is mid-turn, waiting for an answer, open in the terminal or has unsent text there, or cs is not running. "+
				"cs archives it when it is idle; --force does it now, --cancel drops the request\n", title)
		} else {
			fmt.Fprintf(w, "%s: cs took the request but has not finished; see ~/.claude-squad/logs\n", title)
		}
	}
	if len(waiting) > 0 {
		return fmt.Errorf("%d of %d not archived yet", len(waiting), len(names))
	}
	return nil
}

func savedSessions() ([]session.InstanceData, error) {
	var all []session.InstanceData
	if err := json.Unmarshal(config.LoadState().GetInstances(), &all); err != nil {
		return nil, fmt.Errorf("reading sessions: %w", err)
	}
	return all, nil
}

// findSaved finds a session by title or ticket id, an active one first.
func findSaved(all []session.InstanceData, name string) *session.InstanceData {
	var found *session.InstanceData
	for k := range all {
		d := &all[k]
		if (strings.EqualFold(d.Title, name) || d.IssueID != "" && strings.EqualFold(d.IssueID, name)) && (found == nil || found.Archived && !d.Archived) {
			found = d
		}
	}
	return found
}
