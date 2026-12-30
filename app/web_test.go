package app

import (
	"claude-squad/config"
	"claude-squad/linear"
	"claude-squad/session"
	"claude-squad/ui"
	"claude-squad/webclient"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeWebUI answers like the web UI server and records the release requests.
func fakeWebUI(t *testing.T, h *home, releaseID string) *[]map[string]any {
	t.Helper()
	var releases []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/ctl/release" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		releases = append(releases, body)
		_ = json.NewEncoder(w).Encode(map[string]any{"session_id": releaseID})
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "webui-token"), []byte("tok\n"), 0o600))
	h.web = &webUI{client: &webclient.Client{StateDir: dir, Port: port},
		open: func(context.Context, string) error { return nil }}
	return &releases
}

func inWeb(id string) *session.Instance {
	inst := ticket(id, session.Paused, true)
	inst.InWeb = true
	inst.IssueUUID = id + "-uuid"
	inst.ClaudeSessionID = "c1"
	return inst
}

func TestSessionInWebIsLeftAlone(t *testing.T) {
	h := newPollHome(t)
	h.dispatcher.cfg.Linear.WatchUpdates = true
	h.dispatcher.cfg.Linear.MaxConcurrent = 5
	inst := inWeb("TSA-1")
	inst.LinearSeenAt = time.Now().Add(-time.Hour)
	h.list.AddInstance(inst)
	path, err := QueueMessage("TSA-1", "hello", "terminal", false)
	require.NoError(t, err)

	// Its ticket left the view, has a new comment, and a message waits for it.
	h.handlePollDone(linearPollDoneMsg{view: issues(), comments: []linear.Comment{{IssueID: "TSA-1-uuid", CreatedAt: time.Now()}}})
	assert.Same(t, inst, h.list.FindByTitle("TSA-1"), "not archived")
	assert.False(t, inst.Restoring, "not resumed")
	assert.True(t, inst.NewsAt.IsZero())
	assert.FileExists(t, path, "the message waits")

	for _, k := range "pD" {
		press(h, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{k}})
		assert.Equal(t, stateDefault, h.state, "%c asks nothing", k)
		assert.False(t, inst.Pausing)
		assert.Contains(t, h.errBox.String(), "web UI")
		h.errBox.Clear()
	}

	// Once back, all of it catches up.
	inst.InWeb = false
	h.handlePollDone(linearPollDoneMsg{view: issues()})
	assert.Nil(t, h.list.FindByTitle("TSA-1"))
}

func TestWebPollFollowsTheServer(t *testing.T) {
	h := newPollHome(t)
	releases := fakeWebUI(t, h, "c3")
	inst := inWeb("TSA-1")
	h.list.AddInstance(inst)
	poll := func(s ...webclient.Session) { h.handleWebPollDone(webPollDoneMsg{sessions: s}) }

	poll(webclient.Session{Name: "TSA-1", Status: "open", Busy: true, SessionID: "c2"})
	assert.Equal(t, session.WebWorking, inst.WebState)
	assert.Equal(t, "c2", inst.ClaudeSessionID, "follows /clear")
	poll(webclient.Session{Name: "TSA-1", Status: "open", Busy: true, Waiting: true})
	assert.Equal(t, session.WebNeedsYou, inst.WebState)
	poll(webclient.Session{Name: "TSA-1", Status: "open"})
	assert.Equal(t, session.WebIdle, inst.WebState)
	h.handleWebPollDone(webPollDoneMsg{err: webclient.ErrNotRunning})
	assert.Equal(t, session.WebStopped, inst.WebState)
	assert.True(t, inst.InWeb)

	poll(webclient.Session{Name: "TSA-1", Status: "returned"})
	assert.True(t, inst.Restoring)
	poll(webclient.Session{Name: "TSA-1", Status: "returned"})
	assert.Empty(t, *releases, "the work is in the Cmd")

	msg := h.bringBackFromWeb(inst, true)().(webReturnedMsg)
	require.Len(t, *releases, 1)
	assert.Equal(t, false, (*releases)[0]["force"])
	assert.True(t, msg.released)
	assert.Equal(t, "c3", inst.ClaudeSessionID)
	// This bare instance cannot really resume; it is back in cs all the same, paused.
	require.Error(t, msg.err)
	h.handleWebReturned(msg)
	assert.False(t, inst.InWeb)
	assert.False(t, inst.Restoring)
	assert.True(t, inst.Paused())
}

func TestWebKeyAsksMidTurn(t *testing.T) {
	h := newPollHome(t)
	inst := ticket("TSA-1", session.Running, true)
	inst.ClaudeSessionID = "c1"
	h.list.AddInstance(inst)

	press(h, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'w'}})
	assert.Contains(t, h.errBox.String(), "web UI is off")

	fakeWebUI(t, h, "")
	press(h, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'w'}})
	assert.Equal(t, stateConfirm, h.state)
	assert.False(t, inst.InWeb)
	press(h, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	assert.True(t, inst.InWeb)
	assert.True(t, inst.Pausing)

	h.handleWebOpened(webOpenedMsg{instance: inst, err: assert.AnError})
	assert.False(t, inst.InWeb, "a failed move leaves it in cs")
	assert.Equal(t, session.Running, inst.Status)
}

func TestWebIsOffWithoutConfig(t *testing.T) {
	assert.Nil(t, newWebUI(config.DefaultConfig()))
	m := ui.NewMenu()
	m.SetWebEnabled(true)
	m.SetInstance(inWeb("TSA-1"))
	m.SetSize(200, 1)
	assert.Contains(t, m.String(), "back from web")
}

func TestWebPageAsksToMoveASession(t *testing.T) {
	h := newPollHome(t)
	fakeWebUI(t, h, "")
	inst := ticket("TSA-1", session.Running, true)
	inst.ClaudeSessionID = "c1"
	inst.NewsAt = time.Now()
	h.list.AddInstance(inst)
	want := func(w webclient.Wanted) {
		w.Name = "TSA-1"
		h.handleWebPollDone(webPollDoneMsg{wanted: []webclient.Wanted{w, {Name: "gone", Move: true}}})
	}

	assert.Equal(t, webclient.RowWorking, webRow(inst).State)
	assert.True(t, webRow(inst).News)
	want(webclient.Wanted{Seen: true})
	assert.False(t, webRow(inst).News)
	assert.False(t, inst.InWeb)

	want(webclient.Wanted{Move: true})
	assert.False(t, inst.InWeb, "not mid-turn unless told to")
	require.Len(t, h.webNotices, 1)
	want(webclient.Wanted{Move: true, Force: true})
	assert.True(t, inst.InWeb)
	assert.True(t, webRow(inst).Moving)

	// An error reaches the page, also when the next sync does not.
	h.webNotices = nil
	h.handleWebOpened(webOpenedMsg{instance: inst, fromPage: true, err: assert.AnError})
	require.Len(t, h.webNotices, 1)
	sent := h.webNotices
	h.webNotices = nil
	h.handleWebPollDone(webPollDoneMsg{err: webclient.ErrNotRunning, unsent: sent})
	assert.Equal(t, sent, h.webNotices)
}

func TestWebPagePausesAndArchives(t *testing.T) {
	h := newPollHome(t)
	releases := fakeWebUI(t, h, "c2")
	want := func(name string, w webclient.Wanted) tea.Cmd {
		w.Name = name
		return h.handleWebWanted(w)
	}

	// In the terminal.
	live := ticket("TSA-1", session.Running, true)
	h.list.AddInstance(live)
	want("TSA-1", webclient.Wanted{Pause: true})
	assert.False(t, live.Pausing, "not mid-turn unless told to")
	require.Len(t, h.webNotices, 1)
	want("TSA-1", webclient.Wanted{Pause: true, Force: true})
	assert.True(t, live.Pausing)
	h.webNotices = nil
	h.handlePauseDone(pauseDoneMsg{instance: live, err: assert.AnError})
	require.Len(t, h.webNotices, 1, "the page hears of a failure")
	want("TSA-1", webclient.Wanted{Archive: true, Force: true})
	assert.True(t, live.Archived)

	// In the web UI: that side ends first.
	held := inWeb("TSA-2")
	h.list.AddInstance(held)
	assert.NotNil(t, want("TSA-2", webclient.Wanted{Pause: true}))
	assert.True(t, held.Pausing)
	started := time.Now()
	msg := h.stopInWeb(held, webStop{})().(webStoppedMsg)
	require.NoError(t, msg.err)
	require.Len(t, *releases, 1)
	h.handleWebStopped(msg)
	assert.False(t, held.InWeb)
	assert.False(t, held.Pausing)
	assert.True(t, held.Paused())
	assert.Equal(t, "c2", held.ClaudeSessionID)
	assert.True(t, started.Before(h.webReleasedAt[held]), "a list from before then is out of date")

	assert.Nil(t, want("TSA-2", webclient.Wanted{Pause: true}), "already paused")
	h.handleWebStopped(webStoppedMsg{instance: held, webStop: webStop{archive: true}})
	assert.True(t, held.Archived)

	stuck := inWeb("TSA-3")
	h.list.AddInstance(stuck)
	h.handleWebStopped(webStoppedMsg{instance: stuck, webStop: webStop{archive: true}, err: assert.AnError})
	assert.True(t, stuck.InWeb)
	assert.False(t, stuck.Archived)
}

func TestSessionInWebIsArchivedWhenItsTicketLeavesTheView(t *testing.T) {
	h := newPollHome(t)
	releases := fakeWebUI(t, h, "c2")
	inst := inWeb("TSA-1")
	h.list.AddInstance(inst)
	poll := func(s webclient.Session) {
		s.Name, s.Status = "TSA-1", "open"
		h.handleWebPollDone(webPollDoneMsg{sessions: []webclient.Session{s}})
		h.handlePollDone(linearPollDoneMsg{view: issues()})
	}

	poll(webclient.Session{Busy: true})
	assert.False(t, inst.Pausing, "mid-turn")
	poll(webclient.Session{Waiting: true})
	assert.False(t, inst.Pausing, "waiting for an answer")
	poll(webclient.Session{Viewed: true})
	assert.False(t, inst.Pausing, "on screen")
	poll(webclient.Session{})
	assert.True(t, inst.Pausing)

	// A turn that began meanwhile: tried again later, without a word in the page.
	why := webStop{reason: "ticket left the view", archive: true, auto: true}
	h.handleWebStopped(webStoppedMsg{instance: inst, webStop: why, err: assert.AnError})
	assert.True(t, inst.InWeb)
	assert.False(t, inst.Archived)
	assert.Empty(t, h.webNotices)

	msg := h.stopInWeb(inst, why)().(webStoppedMsg)
	assert.Equal(t, false, (*releases)[0]["force"])
	h.handleWebStopped(msg)
	assert.True(t, inst.Archived)
	assert.False(t, inst.InView, "restored when the ticket comes back")
	assert.False(t, inst.InWeb)
}

func TestWebPageRestoresFromTheArchive(t *testing.T) {
	h := newPollHome(t)
	fakeWebUI(t, h, "")
	old := ticket("TSA-1", session.Paused, false)
	old.Archived, old.ArchivedAt, old.ClaudeSessionID = true, time.Now(), "c1"
	h.archive.AddInstance(old)
	assert.Equal(t, webclient.RowArchived, webRow(old).State)
	assert.Equal(t, old.ArchivedAt.UnixMilli(), webRow(old).Updated)

	h.handleWebWanted(webclient.Wanted{Name: "TSA-1", Move: true})
	assert.True(t, old.Archived, "only Restore brings it back")
	old.Pausing = true
	h.handleWebWanted(webclient.Wanted{Name: "TSA-1", Restore: true})
	assert.True(t, old.Archived, "its worktree is still being removed")
	require.Len(t, h.webNotices, 1)
	old.Pausing, h.webNotices = false, nil
	h.handleWebWanted(webclient.Wanted{Name: "TSA-1", Restore: true})
	assert.False(t, old.Archived)
	assert.Same(t, old, h.list.FindByTitle("TSA-1"))
	assert.Nil(t, h.archive.FindByTitle("TSA-1"))
	assert.True(t, old.InWeb)
	assert.True(t, old.Reopened)

	h.handleWebOpened(webOpenedMsg{instance: old, fromPage: true, err: assert.AnError})
	assert.True(t, old.Paused(), "a failed restore leaves it paused in the list")
	require.Len(t, h.webNotices, 1)

	// Without a conversation there is nothing to continue in the page.
	bare := ticket("TSA-2", session.Paused, false)
	bare.Archived = true
	h.archive.AddInstance(bare)
	h.handleWebWanted(webclient.Wanted{Name: "TSA-2", Restore: true})
	assert.True(t, bare.Restoring)
	assert.False(t, bare.InWeb)
}
