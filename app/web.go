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
	// inWeb is whether the server has it now.
	inWeb bool
	// url is the page to open; empty when the user is in the page already.
	url string
	// fromPage means errors are shown in the page too.
	fromPage bool
	err      error
}

// webBrowserMsg reports opening the browser, which can take a while on WSL.
type webBrowserMsg struct {
	instance *session.Instance
	err      error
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

// webStoppedMsg reports the end of the web side of a session that was paused or archived
// from the page.
type webStoppedMsg struct {
	instance  *session.Instance
	archive   bool
	sessionID string
	err       error
}

type webPollTickMsg struct{}

type webPollDoneMsg struct {
	started  time.Time
	sessions []webclient.Session
	wanted   []webclient.Wanted
	// unsent are the notices of a sync that failed.
	unsent []webclient.Notice
	err    error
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
	move := func() tea.Cmd { return tea.Batch(m.moveToWeb(inst, false), m.instanceChanged()) }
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
// it, unless the page asked. If the web side cannot start, the session resumes in the
// terminal.
func (m *home) moveToWeb(inst *session.Instance, fromPage bool) tea.Cmd {
	reason := "w key"
	if fromPage {
		reason = "Continue here in the page"
	}
	log.InfoLog.Printf("%s: moving to the web UI (%s)", inst.Title, reason)
	inst.Pausing = true
	inst.InWeb = true
	inst.WebState = ""
	m.tabbedWindow.CleanupTerminalForInstance(inst.Title)
	web, req, wasPaused := m.web, webOpenRequest(inst), inst.Paused()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 90*time.Second)
		defer cancel()
		msg := webOpenedMsg{instance: inst, fromPage: fromPage}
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
		if !fromPage {
			msg.url = url
		}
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
		msg.url, msg.err = web.client.Open(ctx, req)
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
		if msg.fromPage {
			m.webNotice(inst, msg.err.Error())
		}
		if !msg.inWeb && !inst.Paused() {
			cmds = append(cmds, tea.WindowSize())
		}
	case moving:
		log.InfoLog.Printf("%s: in the web UI", inst.Title)
	}
	if msg.url != "" {
		web := m.web
		cmds = append(cmds, func() tea.Msg {
			return webBrowserMsg{instance: inst, err: web.open(m.ctx, msg.url)}
		})
	}
	if err := m.saveInstances(); err != nil {
		cmds = append(cmds, m.handleError(err))
	}
	return tea.Batch(cmds...)
}

func (m *home) handleWebBrowser(msg webBrowserMsg) tea.Cmd {
	if msg.err == nil {
		return nil
	}
	return m.handleError(fmt.Errorf("%s is in the web UI, but the browser did not open (enter tries again): %w", msg.instance.Title, msg.err))
}

// webNotice shows text in the pages, with the next sync.
func (m *home) webNotice(inst *session.Instance, text string) {
	if m.web == nil {
		return
	}
	m.webNotices = append(m.webNotices, webclient.Notice{Name: inst.Title, Text: text})
}

// webRow is how the page lists a session.
func webRow(inst *session.Instance) webclient.Row {
	r := webclient.Row{
		Name:      inst.Title,
		ID:        inst.Title,
		Title:     inst.IssueTitle,
		News:      !inst.NewsAt.IsZero(),
		Moving:    inst.Restoring || inst.Pausing || inst.Status == session.Loading,
		SessionID: inst.ClaudeSessionID,
	}
	if inst.Started() {
		r.Cwd = inst.GetWorktreePath()
	}
	if inst.IsTicket() {
		r.ID, r.TicketState, r.TicketURL, r.Due = inst.IssueID, inst.IssueState, inst.IssueURL, inst.IssueDueDate
	}
	if inst.ForReview {
		r.ReviewPR = inst.ReviewPR
	}
	switch {
	case r.Moving, inst.Status == session.Running:
		r.State = webclient.RowWorking
	case inst.Status == session.Blocked:
		r.State = webclient.RowNeedsYou
	case inst.Status == session.Paused:
		r.State = webclient.RowPaused
	case inst.Status == session.Done:
		r.State = webclient.RowDone
	default:
		r.State = webclient.RowIdle
	}
	return r
}

// handleWebWanted does what the user asked for in the page.
func (m *home) handleWebWanted(w webclient.Wanted) tea.Cmd {
	inst := m.list.FindByTitle(w.Name)
	if inst == nil {
		return nil
	}
	if w.Seen {
		if !inst.NewsAt.IsZero() {
			log.InfoLog.Printf("%s: news seen (opened in the web page)", inst.Title)
			inst.NewsAt = time.Time{}
		}
		m.noteReviewOpened(inst)
	}
	stop := w.Pause || w.Archive
	if !stop && (!w.Move || inst.InWeb) || w.Pause && !w.Archive && inst.Paused() && !inst.InWeb {
		return nil
	}
	switch {
	case inst.Restoring || inst.Pausing || inst.Status == session.Loading || m.delivering[inst]:
		m.webNotice(inst, "cs is busy with this session. Try again in a moment.")
	case inst.Attached():
		m.webNotice(inst, "This session is open in the cs terminal. Close it there first (ctrl-q).")
	case inst.InWeb:
		return tea.Batch(m.stopInWeb(inst, w.Archive, w.Force), m.instanceChanged())
	case !stop && inst.ClaudeSessionID == "":
		m.webNotice(inst, "This session has no conversation yet.")
	case !w.Force && (inst.Status == session.Running || inst.Status == session.Blocked):
		m.webNotice(inst, "Claude is in the middle of a turn. This would stop it.")
	case w.Archive:
		return tea.Batch(m.archiveSession(inst, archiveFromPage, false), m.instanceChanged())
	case w.Pause:
		return tea.Batch(m.pauseInBackground(inst, "Pause in the page"), m.instanceChanged())
	default:
		return tea.Batch(m.moveToWeb(inst, true), m.instanceChanged())
	}
	return nil
}

const archiveFromPage = "Archive in the page"

// stopInWeb ends the web side of a session, which leaves it paused in cs, and then
// archives it if asked to.
func (m *home) stopInWeb(inst *session.Instance, archive, force bool) tea.Cmd {
	reason := "Pause in the page"
	if archive {
		reason = archiveFromPage
	}
	log.InfoLog.Printf("%s: ending its web side (%s)", inst.Title, reason)
	inst.Pausing = true
	web := m.web
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		defer cancel()
		msg := webStoppedMsg{instance: inst, archive: archive}
		msg.sessionID, msg.err = web.client.Release(ctx, inst.Title, force)
		if errors.Is(msg.err, webclient.ErrNotRunning) {
			msg.err = nil
		}
		if msg.err == nil {
			msg.err = session.WaitConversationFree(inst.ClaudeSessionID, 15*time.Second)
		}
		return msg
	}
}

func (m *home) handleWebStopped(msg webStoppedMsg) tea.Cmd {
	inst := msg.instance
	inst.Pausing = false
	if msg.err != nil {
		m.webNotice(inst, msg.err.Error())
		return tea.Batch(m.handleError(fmt.Errorf("stopping %s in the web UI: %w", inst.Title, msg.err)), m.instanceChanged())
	}
	m.leftWeb(inst)
	if msg.sessionID != "" {
		inst.ClaudeSessionID = msg.sessionID
	}
	log.InfoLog.Printf("%s: paused", inst.Title)
	if msg.archive {
		return tea.Batch(m.archiveSession(inst, archiveFromPage, false), m.instanceChanged())
	}
	cmds := []tea.Cmd{m.instanceChanged()}
	if err := m.saveInstances(); err != nil {
		cmds = append(cmds, m.handleError(err))
	}
	return tea.Batch(cmds...)
}

func (m *home) leftWeb(inst *session.Instance) {
	inst.InWeb = false
	inst.WebState = ""
	if m.webReleasedAt == nil {
		m.webReleasedAt = map[*session.Instance]time.Time{}
	}
	m.webReleasedAt[inst] = time.Now()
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
		m.leftWeb(inst)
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
	web, notices, start := m.web, m.webNotices, !m.webStarted
	m.webNotices, m.webStarted = nil, true
	started := time.Now()
	instances := m.list.GetInstances()
	rows := make([]webclient.Row, len(instances))
	for k, inst := range instances {
		rows[k] = webRow(inst)
	}
	return func() tea.Msg {
		if start {
			// So that the page is there without moving a session first.
			ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
			defer cancel()
			if err := web.client.EnsureRunning(ctx); err != nil {
				return webPollDoneMsg{err: err}
			}
		}
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		sessions, wanted, err := web.client.Sync(ctx, rows, notices)
		msg := webPollDoneMsg{started: started, sessions: sessions, wanted: wanted, err: err}
		if err != nil {
			msg.unsent = notices
		}
		return msg
	}
}

// handleWebPollDone brings the list in line with what the server holds. It always
// reschedules.
func (m *home) handleWebPollDone(msg webPollDoneMsg) tea.Cmd {
	cmds := []tea.Cmd{m.scheduleWebPollCmd()}
	m.webNotices = append(msg.unsent, m.webNotices...)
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
		if ok && !inst.InWeb && inst.Paused() && inst.HasWorktree() && !msg.started.Before(m.webReleasedAt[inst]) {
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
	for _, w := range msg.wanted {
		cmds = append(cmds, m.handleWebWanted(w))
	}
	return tea.Batch(cmds...)
}
