// Package watch keeps the queue of Slack threads sessions are waiting on. A session
// registers a thread when it drafts or posts a Slack message (through `cs hook`, see
// FromHook) or by hand with `cs watch add <permalink>`; the running cs polls the active
// watches (app/slackwatch.go) and wakes the session when someone replies.
//
// The queue is one JSON file, ~/.claude-squad/watches.json, written by several
// processes (cs hook, cs watch, the TUI), so every change goes through Update, which
// holds an exclusive lock on watches.lock while it reads, changes and writes the file.
package watch

import (
	"claude-squad/config"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	fileName = "watches.json"
	lockName = "watches.lock"

	// PhaseDraft waits for the user to post the drafted message; PhaseReplies waits for
	// replies after it.
	PhaseDraft   = "draft"
	PhaseReplies = "replies"

	StateActive   = "active"
	StateDone     = "done"     // closed by the session (`cs watch done`)
	StateInactive = "inactive" // its session was archived or deleted
	StateExpired  = "expired"

	// DraftTTL is how long a draft may wait to be posted; ReplyTTL how long a posted
	// question is watched for replies.
	DraftTTL = 3 * 24 * time.Hour
	ReplyTTL = 7 * 24 * time.Hour
)

// Watch is one Slack conversation a session is waiting on.
type Watch struct {
	ID string `json:"id"`
	// SessionKey is the session's CS_STATUS_KEY; Title is its title, which names its
	// outbox file.
	SessionKey string `json:"session_key"`
	Title      string `json:"title"`
	Channel    string `json:"channel"`
	// ThreadTS is the thread's parent message. It is empty while a draft for a new
	// top-level message has not been posted yet.
	ThreadTS string `json:"thread_ts,omitempty"`
	Phase    string `json:"phase"`
	// DraftText is the drafted message, to recognise it once posted (it may be edited).
	DraftText string `json:"draft_text,omitempty"`
	// PostedTS is the user's posted message, once found.
	PostedTS string `json:"posted_ts,omitempty"`
	// AfterTS: only messages newer than this count (the draft's creation, then the
	// posted message, then the last reply seen).
	AfterTS   string    `json:"after_ts"`
	Link      string    `json:"link,omitempty"`
	Note      string    `json:"note,omitempty"`
	Source    string    `json:"source"`
	State     string    `json:"state"`
	Ended     string    `json:"ended,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Active reports whether the watch is still being polled.
func (w Watch) Active() bool { return w.State == StateActive }

// Where says where the watched conversation is, for prompts and logs: the link when
// known, else the channel and thread.
func (w Watch) Where() string {
	if w.Link != "" {
		return w.Link
	}
	if w.ThreadTS != "" {
		return fmt.Sprintf("Slack channel %s, thread %s", w.Channel, w.ThreadTS)
	}
	return fmt.Sprintf("Slack channel %s (a new message, not yet posted)", w.Channel)
}

// Path is the queue file.
func Path() (string, error) {
	dir, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fileName), nil
}

// Load reads the queue without locking; for display only.
func Load() ([]Watch, error) {
	p, err := Path()
	if err != nil {
		return nil, err
	}
	return read(p)
}

func read(p string) ([]Watch, error) {
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ws []Watch
	if err := json.Unmarshal(raw, &ws); err != nil {
		return nil, fmt.Errorf("parse %s: %w", p, err)
	}
	return ws, nil
}

// Update changes the queue under the lock: fn gets the current watches and may change
// them; they are written back unless it returns an error.
func Update(fn func(ws []Watch) ([]Watch, error)) error {
	p, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	unlock, err := lock(filepath.Join(filepath.Dir(p), lockName))
	if err != nil {
		return err
	}
	defer unlock()
	ws, err := read(p)
	if err != nil {
		return err
	}
	ws, err = fn(ws)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(ws, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Add registers w, filling in its id, state and dates. An active watch of the same
// session on the same conversation is reused instead: a newer draft replaces the draft
// text it waits for. It returns the watch as stored and whether it is new.
func Add(w Watch, now time.Time) (Watch, bool, error) {
	var out Watch
	var added bool
	err := Update(func(ws []Watch) ([]Watch, error) {
		for i := range ws {
			e := &ws[i]
			if !e.Active() || e.SessionKey != w.SessionKey || e.Channel != w.Channel || e.ThreadTS != w.ThreadTS {
				continue
			}
			if e.ThreadTS == "" && w.Phase == PhaseDraft {
				// Two top-level drafts in one channel are different messages, unless the
				// first was never posted: then the newer draft is what will be posted.
				if e.Phase != PhaseDraft {
					continue
				}
			}
			if e.Phase == PhaseDraft && w.Phase == PhaseDraft {
				e.DraftText = w.DraftText
				e.AfterTS = w.AfterTS
				e.ExpiresAt = now.Add(DraftTTL)
			}
			if w.Note != "" {
				e.Note = w.Note
			}
			if e.Link == "" {
				e.Link = w.Link
			}
			e.UpdatedAt = now
			out = *e
			return ws, nil
		}
		w.ID = newID(ws)
		w.State = StateActive
		w.CreatedAt, w.UpdatedAt = now, now
		if w.Phase == PhaseDraft {
			w.ExpiresAt = now.Add(DraftTTL)
		} else {
			w.ExpiresAt = now.Add(ReplyTTL)
		}
		out, added = w, true
		return append(ws, w), nil
	})
	return out, added, err
}

// End closes the active watch with that id, if sessionKey is empty or owns it. It
// returns the watch as it was.
func End(id, sessionKey, state, reason string, now time.Time) (Watch, error) {
	var out Watch
	err := Update(func(ws []Watch) ([]Watch, error) {
		for i := range ws {
			if ws[i].ID != id {
				continue
			}
			if sessionKey != "" && ws[i].SessionKey != sessionKey {
				return nil, fmt.Errorf("watch %s belongs to %s, not %s", id, ws[i].Title, sessionKey)
			}
			if !ws[i].Active() {
				return nil, fmt.Errorf("watch %s is already %s", id, ws[i].State)
			}
			out = ws[i]
			ws[i].State, ws[i].Ended, ws[i].UpdatedAt = state, reason, now
			return ws, nil
		}
		return nil, fmt.Errorf("no watch %s", id)
	})
	return out, err
}

// EndSession closes every active watch of the session with that key and returns them.
func EndSession(sessionKey, state, reason string, now time.Time) ([]Watch, error) {
	var ended []Watch
	err := Update(func(ws []Watch) ([]Watch, error) {
		for i := range ws {
			if ws[i].Active() && ws[i].SessionKey == sessionKey {
				ended = append(ended, ws[i])
				ws[i].State, ws[i].Ended, ws[i].UpdatedAt = state, reason, now
			}
		}
		return ws, nil
	})
	return ended, err
}

func newID(ws []Watch) string {
	for {
		b := make([]byte, 3)
		_, _ = rand.Read(b)
		id := "w" + hex.EncodeToString(b)
		taken := false
		for _, w := range ws {
			taken = taken || w.ID == id
		}
		if !taken {
			return id
		}
	}
}

// TitleForKey turns a CS_STATUS_KEY into the session title: ticket sessions use the
// title itself, others "session-<title>" (see session.Instance.StatusKey).
func TitleForKey(key string) string {
	return strings.TrimPrefix(key, "session-")
}

// TS formats a time as a Slack timestamp.
func TS(t time.Time) string {
	return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000)
}

// TSAfter reports whether Slack timestamp a is later than b. A malformed a is never
// later; an empty b is earlier than everything.
func TSAfter(a, b string) bool {
	as, au, ok := splitTS(a)
	if !ok {
		return false
	}
	bs, bu, ok := splitTS(b)
	if !ok {
		return true
	}
	return as > bs || (as == bs && au > bu)
}

func splitTS(ts string) (int64, int64, bool) {
	sec, frac, _ := strings.Cut(strings.TrimSpace(ts), ".")
	s, err := strconv.ParseInt(sec, 10, 64)
	if err != nil || s <= 0 {
		return 0, 0, false
	}
	frac = (frac + "000000")[:6]
	u, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return s, u, true
}

var permalinkRE = regexp.MustCompile(`^https://[^/]+\.slack\.com/archives/([A-Z0-9]+)/p(\d{16})`)

// ParsePermalink reads a Slack message permalink: the channel, the message's ts, and
// the thread it is in (the message itself when it starts a thread or is not in one).
func ParsePermalink(link string) (channel, ts, thread string, err error) {
	link = strings.TrimSpace(link)
	m := permalinkRE.FindStringSubmatch(link)
	if m == nil {
		return "", "", "", fmt.Errorf("not a Slack message link: %q", link)
	}
	channel, ts = m[1], m[2][:10]+"."+m[2][10:]
	thread = ts
	if u, perr := url.Parse(link); perr == nil {
		if t := u.Query().Get("thread_ts"); t != "" {
			if _, _, ok := splitTS(t); ok {
				thread = t
			}
		}
	}
	return channel, ts, thread, nil
}
