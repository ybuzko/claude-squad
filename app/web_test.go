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
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeWebUI answers like the web UI server and records the release and send requests.
func fakeWebUI(t *testing.T, h *home, releaseID string) *[]map[string]any {
	t.Helper()
	var releases []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/ctl/release" && r.URL.Path != "/ctl/send" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		releases = append(releases, body)
		_ = json.NewEncoder(w).Encode(map[string]any{"session_id": releaseID, "sent": true})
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

// runDeliveries runs a Cmd and the ones batched in it, and feeds the messages of this package
// that report a delivery back to h.
func runDeliveries(h *home, cmds ...tea.Cmd) {
	for _, cmd := range cmds {
		if cmd == nil {
			continue
		}
		switch msg := cmd().(type) {
		case tea.BatchMsg:
			runDeliveries(h, msg...)
		case outboxSentMsg:
			h.handleOutboxSent(msg)
		case ticketUpdateSentMsg:
			h.handleTicketUpdateSent(msg)
		case prNewsSentMsg:
			h.handlePRNewsSent(msg)
		}
	}
}

func TestMessagesReachASessionInWeb(t *testing.T) {
	h := newPollHome(t)
	h.dispatcher.cfg.Linear.WatchUpdates = true
	h.dispatcher.cfg.Linear.MaxConcurrent = 5
	calls := fakeWebUI(t, h, "")
	inst := inWeb("TSA-1")
	inst.LinearSeenAt = time.Now().Add(-time.Hour)
	h.list.AddInstance(inst)
	path, err := QueueMessage("TSA-1", "hello\n- a\n- b\n", "terminal", false)
	require.NoError(t, err)
	comments := []linear.Comment{{IssueID: "TSA-1-uuid", CreatedAt: time.Now(), Author: "Ann"}}

	for _, state := range []string{"", session.WebWorking, session.WebNeedsYou} {
		inst.WebState = state
		assert.Empty(t, h.deliverTicketUpdates(comments), state)
		assert.Empty(t, h.deliverOutbox(), state)
	}
	inst.WebState = session.WebIdle
	h.web.client.Port++ // not reachable: kept for later
	runDeliveries(h, h.deliverOutbox()...)
	assert.FileExists(t, path)
	h.web.client.Port--

	runDeliveries(h, h.deliverOutbox()...)
	require.Len(t, *calls, 1)
	assert.Equal(t, map[string]any{"name": "TSA-1", "text": "hello\n- a\n- b"}, (*calls)[0], "keeps its lines")
	assert.NoFileExists(t, path)
	assert.False(t, inst.NewsAt.IsZero())
	assert.True(t, inst.InWeb, "not resumed in the terminal")
	assert.False(t, inst.Restoring)

	inst.NewsAt, inst.WebViewed = time.Time{}, true
	runDeliveries(h, h.deliverTicketUpdates(comments)...)
	require.Len(t, *calls, 2)
	assert.Contains(t, (*calls)[1]["text"], "Ann")
	assert.Equal(t, comments[0].CreatedAt, inst.LinearSeenAt)
	assert.True(t, inst.NewsAt.IsZero(), "no news mark on what is on screen")
	assert.Empty(t, h.deliverTicketUpdates(comments), "told once")

	for _, k := range "pD" {
		press(h, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{k}})
		assert.Equal(t, stateDefault, h.state, "%c asks nothing", k)
		assert.Contains(t, h.errBox.String(), "web UI")
		h.errBox.Clear()
	}
}

func TestNotificationsForSessionsInWeb(t *testing.T) {
	h, sent := newNotifyHome(t, true)
	var links []string
	send := h.notifier.send
	h.notifier.send = func(ctx context.Context, title, body, link string) error {
		links = append(links, link)
		return send(ctx, title, body, link)
	}
	fakeWebUI(t, h, "")
	h.web.client.Port = 7433
	inst := inWeb("TSA-1")
	h.list.AddInstance(inst)
	poll := func(s webclient.Session) {
		s.Name, s.Status = "TSA-1", "open"
		h.handleWebPollDone(webPollDoneMsg{sessions: []webclient.Session{s}})
		flush(t, h)
	}
	poll(webclient.Session{Turns: 3, Reason: "old"})
	poll(webclient.Session{Turns: 3, Busy: true})
	assert.Empty(t, *sent)
	poll(webclient.Session{Turns: 4, Reason: "TL;DR: done"})
	require.Equal(t, []sentNote{{"TSA-1 finished", "TL;DR: done"}}, *sent)
	assert.Equal(t, []string{"http://localhost:7433/s/TSA-1"}, links)
	ask := webclient.Session{Turns: 4, Busy: true, Waiting: true, Ask: "a", Reason: "Which one?"}
	poll(ask)
	poll(ask)
	require.Len(t, *sent, 2)
	assert.Equal(t, sentNote{"TSA-1 needs you", "Which one?"}, (*sent)[1])
	poll(webclient.Session{Turns: 5, Viewed: true})
	poll(webclient.Session{Turns: 0})
	assert.Len(t, *sent, 2, "nothing for what is on screen, or a restarted server")
}

func TestArchiveOnRequest(t *testing.T) {
	h := newPollHome(t)
	fakeWebUI(t, h, "")
	busy, paused, web := ticket("TSA-1", session.Running, true), ticket("TSA-2", session.Paused, true), inWeb("TSA-3")
	for _, inst := range []*session.Instance{busy, paused, web} {
		h.list.AddInstance(inst)
		_, err := QueueArchive(inst.Title, "session-Other issues", false)
		require.NoError(t, err)
	}
	web.WebState = session.WebNeedsYou
	h.deliverOutbox()
	assert.False(t, busy.Archived, "mid-turn")
	assert.True(t, paused.Archived)
	assert.True(t, paused.InView, "as by hand: not brought back while its ticket stays in the view")
	assert.False(t, web.Pausing, "waits for an answer")

	_, err := QueueArchive("tsa-1", "x", true)
	require.NoError(t, err)
	web.WebState, web.WebViewed = session.WebIdle, true
	for _, cmd := range h.deliverOutbox() {
		if cmd == nil {
			continue
		}
		if msg, ok := cmd().(webStoppedMsg); ok {
			h.handleWebStopped(msg)
		}
	}
	assert.True(t, busy.Archived, "--force")
	assert.True(t, web.Archived, "asked for, so also when on screen")
	assert.True(t, web.InView)

	// Requests left behind are filed, and do not touch the archived sessions.
	h.deliverOutbox()
	dir, err := OutboxDir()
	require.NoError(t, err)
	left, _ := filepath.Glob(filepath.Join(dir, "*.archive"))
	assert.Empty(t, left)
}

func TestArchiveCommandSaysWhatHappened(t *testing.T) {
	newPollHome(t)
	all := []session.InstanceData{{Title: "TSA-1", IssueID: "TSA-1"}, {Title: "TSA-2", IssueID: "TSA-2", Archived: true}, {Title: "Other issues"}}
	run := func(from string, names ...string) (string, error) {
		var out strings.Builder
		loads := 0
		err := requestArchive(names, from, false, &out, 20*time.Millisecond, func() ([]session.InstanceData, error) {
			now := append([]session.InstanceData{}, all...)
			if loads++; loads > 1 && names[0] == "tsa-1" {
				now[0].Archived = true
			}
			return now, nil
		})
		return out.String(), err
	}
	out, err := run("terminal", "nope", "TSA-1")
	assert.ErrorContains(t, err, "nope")
	assert.Empty(t, out)
	out, err = run("terminal", "tsa-1", "TSA-2")
	require.NoError(t, err)
	assert.Contains(t, out, "TSA-1: archived")
	assert.Contains(t, out, "TSA-2: already archived")
	out, err = run("session-Other issues", "Other issues")
	require.NoError(t, err)
	assert.Contains(t, out, "once this turn ends")
	out, err = run("terminal", "TSA-1")
	assert.Error(t, err)
	assert.Contains(t, out, "not archived yet")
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
	why := webStop{reason: "ticket left the view", archive: true, auto: true, retried: true}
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
