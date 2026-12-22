package app

import (
	"claude-squad/config"
	"claude-squad/log"
	"claude-squad/notify"
	"claude-squad/session"
	"claude-squad/status"
	"claude-squad/webclient"
	"context"
	"errors"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// `w` moves a session to the web UI (webui/) and back. Moving it out ends its tmux
// session and has the web UI server continue the same conversation in the same
// worktree; moving it back is a resume. While it is out the session is Paused with
// InWeb set, and everything that would resume, type into or archive it leaves it alone
// until it is back. The server is asked every webPollInterval what it holds, which is
// also how "Back to cs" in the page arrives.

const webPollInterval = time.Second

type webUI struct {
	client *webclient.Client
	open   func(ctx context.Context, url string) error
}

func newWebUI(cfg *config.Config) *webUI {
	dir, err := config.GetConfigDir()
	if err != nil || cfg.Web.Dir == "" {
		return nil
	}
	return &webUI{
		client: &webclient.Client{Dir: cfg.Web.Dir, StateDir: dir, Port: cfg.Web.Port},
		open:   notify.OpenURL,
	}
}

// webOpenedMsg reports the background half of moving a session to the web, or of
// showing one that is there.
type webOpenedMsg struct {
	instance *session.Instance
	// inWeb is whether the server has it now; browserErr is not worth undoing that for.
	inWeb           bool
	err, browserErr error
}

// webReturnedMsg reports the background half of bringing a session back.
type webReturnedMsg struct {
	instance *session.Instance
	// fromPage is set when the user asked for it in the page, and so expects to see the
	// session: it is opened, not just selected.
	fromPage bool
	// released is set once the web side has let go; err may still be a failed resume.
	released  bool
	sessionID string
	err       error
}

type webPollTickMsg struct{}

type webPollDoneMsg struct {
	sessions []webclient.Session
	err      error
}

// errInWeb explains why a key does nothing on a session that is in the web UI.
func errInWeb(inst *session.Instance) error {
	return fmt.Errorf("%s is open in the web UI; press w to bring it back first", inst.Title)
}

// handleWebKey is `w`: to the web, or back.
func (m *home) handleWebKey(inst *session.Instance) tea.Cmd {
	if m.web == nil {
		return m.handleError(errors.New(`the web UI is off: set "web": {"dir": ".../claude-squad/webui"} in config.json`))
	}
	if inst == nil || inst.Restoring || inst.Pausing || inst.Status == session.Loading || m.delivering[inst] {
		return nil
	}
	if inst.InWeb {
		back := func() tea.Cmd { return tea.Batch(m.bringBackFromWeb(inst, false), m.instanceChanged()) }
		if inst.WebState == session.WebWorking || inst.WebState == session.WebNeedsYou {
			return m.confirmThen(fmt.Sprintf("[!] '%s' is mid-turn in the web UI. Bring it back anyway? (stops Claude mid-turn)", inst.Title), back)
		}
		return back()
	}
	if inst.ClaudeSessionID == "" {
		return m.handleError(fmt.Errorf("%s has no known Claude conversation to continue in the web UI", inst.Title))
	}
	move := func() tea.Cmd { return tea.Batch(m.moveToWeb(inst, "w key"), m.instanceChanged()) }
	if inst.Status == session.Running || inst.Status == session.Blocked {
		return m.confirmThen(fmt.Sprintf("[!] '%s' is mid-turn. Move it to the web UI anyway? (stops Claude mid-turn)", inst.Title), move)
	}
	return move()
}

func webOpenRequest(inst *session.Instance) webclient.OpenRequest {
	return webclient.OpenRequest{
		Name:               inst.Title,
		Title:              inst.IssueTitle,
		Cwd:                inst.GetWorktreePath(),
		SessionID:          inst.ClaudeSessionID,
		AppendSystemPrompt: session.AppendedSystemPrompt(),
		Env:                inst.Env(),
	}
}

// moveToWeb hands the session to the web UI in the background and opens the browser on
// it. If the web side cannot start, the session resumes in the terminal.
func (m *home) moveToWeb(inst *session.Instance, reason string) tea.Cmd {
	log.InfoLog.Printf("%s: moving to the web UI (%s)", inst.Title, reason)
	inst.Pausing = true
	inst.InWeb = true
	inst.WebState = ""
	m.tabbedWindow.CleanupTerminalForInstance(inst.Title)
	web, req, wasPaused := m.web, webOpenRequest(inst), inst.Paused()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 90*time.Second)
		defer cancel()
		msg := webOpenedMsg{instance: inst}
		// Before anything is closed.
		if msg.err = web.client.EnsureRunning(ctx); msg.err != nil {
			return msg
		}
		var url string
		if msg.err = inst.CloseForWeb(); msg.err == nil {
			url, msg.err = web.client.Open(ctx, req)
		}
		if msg.err != nil {
			if inst.Paused() && !wasPaused {
				// The server may have started it after all, e.g. when only the reply was lost.
				if _, err := web.client.Release(context.WithoutCancel(ctx), inst.Title, true); err != nil {
					log.WarningLog.Printf("%s: %v", inst.Title, err)
				}
				if err := resumeFree(inst); err != nil {
					msg.err = fmt.Errorf("%w; and resuming it in the terminal failed: %v", msg.err, err)
				}
			}
			return msg
		}
		msg.inWeb = true
		msg.browserErr = web.open(ctx, url)
		return msg
	}
}

// showInWeb opens the browser on a session that is in the web UI, starting the server
// or the session there again if need be.
func (m *home) showInWeb(inst *session.Instance) tea.Cmd {
	log.InfoLog.Printf("%s: opening the browser on it (enter key)", inst.Title)
	web, req := m.web, webOpenRequest(inst)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 90*time.Second)
		defer cancel()
		msg := webOpenedMsg{instance: inst, inWeb: true}
		if msg.err = web.client.EnsureRunning(ctx); msg.err != nil {
			return msg
		}
		var url string
		if url, msg.err = web.client.Open(ctx, req); msg.err == nil {
			msg.browserErr = web.open(ctx, url)
		}
		return msg
	}
}

func (m *home) handleWebOpened(msg webOpenedMsg) tea.Cmd {
	inst := msg.instance
	moving := inst.Pausing
	inst.Pausing = false
	inst.InWeb = msg.inWeb
	cmds := []tea.Cmd{m.instanceChanged()}
	switch {
	case msg.err != nil:
		cmds = append(cmds, m.handleError(fmt.Errorf("opening %s in the web UI: %w", inst.Title, msg.err)))
		if !msg.inWeb && !inst.Paused() {
			cmds = append(cmds, tea.WindowSize())
		}
	case moving:
		log.InfoLog.Printf("%s: in the web UI", inst.Title)
	}
	if msg.browserErr != nil {
		cmds = append(cmds, m.handleError(fmt.Errorf("%s is in the web UI, but the browser did not open: %w", inst.Title, msg.browserErr)))
	}
	if err := m.saveInstances(); err != nil {
		cmds = append(cmds, m.handleError(err))
	}
	return tea.Batch(cmds...)
}

// resumeFree resumes a session once nothing else has its conversation open.
func resumeFree(inst *session.Instance) error {
	if err := session.WaitConversationFree(inst.ClaudeSessionID, 15*time.Second); err != nil {
		return err
	}
	return inst.Resume()
}

// bringBackFromWeb ends the web side and resumes the session in the terminal.
func (m *home) bringBackFromWeb(inst *session.Instance, fromPage bool) tea.Cmd {
	reason := "w key"
	if fromPage {
		reason = "Back to cs in the page"
	}
	log.InfoLog.Printf("%s: bringing back from the web UI (%s)", inst.Title, reason)
	inst.Restoring = true
	if err := status.Remove(inst.StatusKey()); err != nil {
		log.WarningLog.Printf("could not remove stale status for %s: %v", inst.Title, err)
	}
	web := m.web
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		defer cancel()
		msg := webReturnedMsg{instance: inst, fromPage: fromPage}
		id, err := web.client.Release(ctx, inst.Title, !fromPage)
		// With no server there is nothing to end; resumeFree still checks.
		if err != nil && !errors.Is(err, webclient.ErrNotRunning) {
			msg.err = err
			return msg
		}
		msg.released, msg.sessionID = true, id
		if id != "" {
			inst.ClaudeSessionID = id
		}
		msg.err = resumeFree(inst)
		return msg
	}
}

func (m *home) handleWebReturned(msg webReturnedMsg) tea.Cmd {
	inst := msg.instance
	if msg.released {
		inst.InWeb = false
		inst.WebState = ""
	} else {
		inst.Restoring = false
		return tea.Batch(m.handleError(fmt.Errorf("bringing %s back: %w", inst.Title, msg.err)), m.instanceChanged())
	}
	cmd := m.handleResumeDone(resumeDoneMsg{instance: inst, err: msg.err})
	if msg.fromPage && msg.err == nil && m.attachedTitle == "" && m.state == stateDefault && m.naming == nil {
		if m.showArchive {
			cmd = tea.Batch(cmd, m.toggleArchive())
		}
		m.list.SelectInstance(inst)
		m.openSession(inst)
	}
	return cmd
}

func (m *home) scheduleWebPollCmd() tea.Cmd {
	if m.web == nil {
		return nil
	}
	return tea.Tick(webPollInterval, func(time.Time) tea.Msg { return webPollTickMsg{} })
}

func (m *home) runWebPollCmd() tea.Cmd {
	web := m.web
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		sessions, err := web.client.Sessions(ctx)
		return webPollDoneMsg{sessions: sessions, err: err}
	}
}

// handleWebPollDone brings the list in line with what the server holds. It always
// reschedules.
func (m *home) handleWebPollDone(msg webPollDoneMsg) tea.Cmd {
	cmds := []tea.Cmd{m.scheduleWebPollCmd()}
	if msg.err != nil && !errors.Is(msg.err, webclient.ErrNotRunning) {
		if text := msg.err.Error(); text != m.webPollErr {
			m.webPollErr = text
			log.WarningLog.Printf("%s", text)
		}
		return tea.Batch(cmds...)
	}
	m.webPollErr = ""
	held := make(map[string]webclient.Session, len(msg.sessions))
	for _, s := range msg.sessions {
		held[s.Name] = s
	}
	persist := false
	for _, inst := range m.list.GetInstances() {
		if inst.Pausing || inst.Restoring {
			continue
		}
		s, ok := held[inst.Title]
		if ok && !inst.InWeb && inst.Paused() && inst.HasWorktree() {
			// Handed over by an earlier cs that did not get to save it.
			log.InfoLog.Printf("%s: the web UI has it; marking it", inst.Title)
			inst.InWeb = true
			persist = true
		}
		if !inst.InWeb {
			continue
		}
		if ok && s.SessionID != "" && s.SessionID != inst.ClaudeSessionID {
			inst.ClaudeSessionID = s.SessionID
			persist = true
		}
		if ok && s.Status == webclient.StatusReturned {
			cmds = append(cmds, m.bringBackFromWeb(inst, true), m.instanceChanged())
			continue
		}
		state := session.WebStopped
		switch {
		case !ok || s.Status != webclient.StatusOpen && s.Status != webclient.StatusStarting:
		case s.Waiting:
			state = session.WebNeedsYou
		case s.Busy || s.Status == webclient.StatusStarting:
			state = session.WebWorking
		default:
			state = session.WebIdle
		}
		if state != inst.WebState {
			inst.WebState = state
			inst.StatusChangedAt = time.Now()
			cmds = append(cmds, m.instanceChanged())
		}
	}
	if persist {
		if err := m.saveInstances(); err != nil {
			cmds = append(cmds, m.handleError(err))
		}
	}
	return tea.Batch(cmds...)
}
