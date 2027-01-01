// Package webclient talks to the web UI server (webui/), which runs sessions cs hands
// over to the browser.
package webclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Session is a session the server holds.
type Session struct {
	Name string `json:"name"`
	// Status is "open", "starting", "released" (Claude is not running) or "returned"
	// (the user sent it back to cs from the page; cs has yet to collect it).
	Status string `json:"status"`
	Busy   bool   `json:"busy"`
	// Waiting means Claude waits for an approval or an answer.
	Waiting bool `json:"waiting"`
	// SessionID is the Claude conversation; /clear in the page changes it.
	SessionID string `json:"session_id"`
	// Viewed means a browser tab in view shows it.
	Viewed bool `json:"viewed"`
	// Turns counts the turns that ran to their end since the server started it, Ask is
	// the id of the approval or question Claude waits for, and Reason is that question,
	// or else the last line Claude said.
	Turns  int    `json:"turns"`
	Ask    string `json:"ask"`
	Reason string `json:"reason"`
}

const (
	StatusOpen     = "open"
	StatusStarting = "starting"
	StatusReturned = "returned"
)

// OpenRequest is what the server needs to continue a session.
type OpenRequest struct {
	Name               string            `json:"name"`
	Title              string            `json:"title,omitempty"`
	Cwd                string            `json:"cwd"`
	SessionID          string            `json:"session_id"`
	AppendSystemPrompt string            `json:"append_system_prompt,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
}

// ErrNotRunning means no server is listening.
var ErrNotRunning = errors.New("the web UI server is not running")

// Client reaches the server on this machine.
type Client struct {
	// Dir is the webui directory of a claude-squad checkout, StateDir where the server
	// keeps its token (~/.claude-squad).
	Dir, StateDir string
	Port          int
}

func (c *Client) base() string { return fmt.Sprintf("http://localhost:%d", c.Port) }

func (c *Client) call(ctx context.Context, method, action string, body, out any) error {
	token, err := os.ReadFile(filepath.Join(c.StateDir, "webui-token"))
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotRunning
		}
		return err
	}
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d/ctl/%s", c.Port, action), payload)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return ErrNotRunning
		}
		return fmt.Errorf("web UI: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("web UI: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = fmt.Sprintf("%s (is something else, or an older web UI, on port %d?)", res.Status, c.Port)
		}
		return fmt.Errorf("web UI: %s", e.Error)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("web UI: %w", err)
	}
	return nil
}

// Row is a session as the page lists it, in the order sent.
type Row struct {
	Name string `json:"name"`
	// ID is the ticket id, or the name for other sessions.
	ID    string `json:"id"`
	Title string `json:"title"`
	// State is one of the Row states below.
	State       string `json:"state"`
	TicketState string `json:"ticket_state,omitempty"`
	TicketURL   string `json:"ticket_url,omitempty"`
	Due         string `json:"due,omitempty"`
	ReviewPR    int    `json:"review_pr,omitempty"`
	ReviewNote  string `json:"review_note,omitempty"`
	News        bool   `json:"news,omitempty"`
	// Moving means cs is moving, resuming or pausing it.
	Moving bool `json:"moving,omitempty"`
	// Updated is when an archived session was archived, in Unix milliseconds.
	Updated   int64  `json:"updated,omitempty"`
	SessionID string `json:"session_id"`
	Cwd       string `json:"cwd"`
}

const (
	RowWorking  = "working"
	RowNeedsYou = "needs_you"
	RowIdle     = "idle"
	RowPaused   = "paused"
	RowDone     = "done"
	RowArchived = "archived"
)

// Notice is something to tell the page about a session.
type Notice struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// Wanted is what the user did in the page that cs has to act on.
type Wanted struct {
	Name string `json:"name"`
	// Move asks for the session to be moved to the web UI. Force is for all of these:
	// even mid-turn.
	Move  bool `json:"move"`
	Force bool `json:"force"`
	// Pause and Archive are the buttons of that name, for a session on either side.
	Pause   bool `json:"pause"`
	Archive bool `json:"archive"`
	// Restore asks for an archived session back, in the web UI.
	Restore bool `json:"restore"`
	// Seen means the user opened the session in the page.
	Seen bool `json:"seen"`
}

// Synced is what the server answers to Sync.
type Synced struct {
	// Sessions are those the server holds, Wanted what the user asked for since the
	// last call.
	Sessions []Session `json:"sessions"`
	Wanted   []Wanted  `json:"wanted"`
	// NeedArchive means the server has no archive list, e.g. after a restart.
	NeedArchive bool `json:"need_archive"`
}

// Sync sends the session list. archive is the list of archived sessions, nil when it has
// not changed since it was last sent.
func (c *Client) Sync(ctx context.Context, rows, archive []Row, notices []Notice) (Synced, error) {
	var out Synced
	if rows == nil {
		rows = []Row{}
	}
	if notices == nil {
		notices = []Notice{}
	}
	body := map[string]any{"sessions": rows, "notices": notices}
	if archive != nil {
		body["archive"] = archive
	}
	err := c.call(ctx, http.MethodPost, "sync", body, &out)
	return out, err
}

// Sessions lists what the server holds.
func (c *Client) Sessions(ctx context.Context) ([]Session, error) {
	var out struct {
		Sessions []Session `json:"sessions"`
	}
	err := c.call(ctx, http.MethodGet, "sessions", nil, &out)
	return out.Sessions, err
}

// Open has the server continue a session, unless it already does, and returns a link
// that signs the browser in and shows it. The link works for a minute.
func (c *Client) Open(ctx context.Context, r OpenRequest) (string, error) {
	var out struct {
		Path string `json:"path"`
	}
	if err := c.call(ctx, http.MethodPost, "open", r, &out); err != nil {
		return "", err
	}
	return c.base() + out.Path, nil
}

// Link is the page of a session, for a browser that has signed in before.
func (c *Client) Link(name string) string { return c.base() + "/s/" + url.PathEscape(name) }

// Send hands a session a message if Claude is waiting for one there; it reports whether
// it did.
func (c *Client) Send(ctx context.Context, name, text string) (bool, error) {
	var out struct {
		Sent bool `json:"sent"`
	}
	err := c.call(ctx, http.MethodPost, "send", map[string]any{"name": name, "text": text}, &out)
	return out.Sent, err
}

// Release ends the web side of a session and returns the conversation to resume, "" if
// the server does not have the session. Without force it refuses mid-turn.
func (c *Client) Release(ctx context.Context, name string, force bool) (string, error) {
	var out struct {
		SessionID *string `json:"session_id"`
	}
	err := c.call(ctx, http.MethodPost, "release", map[string]any{"name": name, "force": force}, &out)
	if err != nil || out.SessionID == nil {
		return "", err
	}
	return *out.SessionID, nil
}

// EnsureRunning starts the server if none is listening. The server outlives cs.
func (c *Client) EnsureRunning(ctx context.Context) error {
	if _, err := c.Sessions(ctx); !errors.Is(err, ErrNotRunning) {
		return err
	}
	if _, err := os.Stat(filepath.Join(c.Dir, "dist", "app.js")); err != nil {
		return fmt.Errorf("the web UI is not built: run `npm install && npm run build` in %s", c.Dir)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return fmt.Errorf("the web UI needs node: %w", err)
	}
	logPath := filepath.Join(c.StateDir, "logs", "webui.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.Command(node, filepath.Join(c.Dir, "server.mjs"), "--port", fmt.Sprint(c.Port), "--state-dir", c.StateDir)
	cmd.Dir = c.Dir
	cmd.Stdout, cmd.Stderr = logFile, logFile
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the web UI: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the web UI did not start in time, see %s", logPath)
		case err := <-exited:
			return fmt.Errorf("the web UI stopped at once (%v), see %s", err, logPath)
		case <-time.After(200 * time.Millisecond):
			if _, err := c.Sessions(ctx); !errors.Is(err, ErrNotRunning) {
				return err
			}
		}
	}
}
