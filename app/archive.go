package app

import (
	"claude-squad/keys"
	"claude-squad/log"
	"claude-squad/session"
	"claude-squad/status"
	"claude-squad/ui"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// The archive keeps sessions whose work is over for now: paused (worktree removed,
// branch kept), tmux and Claude stopped, out of the active list and out of
// instance_limit. Each keeps its worktree path (and, for tickets, its Claude session
// id), so restoring recreates the worktree where it was and `claude --resume` or
// `claude -c` continues the same conversation. Archived instances are persisted with
// the rest in state.json. `D` archives any session; deleting for good happens only
// from the archive view.

// sessionArchivedMsg reports the background half of archiving (Stop).
type sessionArchivedMsg struct {
	instance *session.Instance
	err      error
	// prevInView is restored if archiving fails, so an automatic archive is retried.
	prevInView bool
}

// resumeDoneMsg reports the background half of resuming (worktree, setup, tmux).
type resumeDoneMsg struct {
	instance *session.Instance
	prompt   string
	err      error
}

// pauseDoneMsg reports the background half of pausing (Stop).
type pauseDoneMsg struct {
	instance *session.Instance
	err      error
}

// resumePromptMsg re-checks whether a restored session is ready for its prompt.
type resumePromptMsg struct {
	instance *session.Instance
	prompt   string
	attempt  int
}

// archivedDeletedMsg reports the background half of a permanent delete.
type archivedDeletedMsg struct {
	title string
	err   error
}

// saveInstances persists the active list and the archive together.
func (m *home) saveInstances() error {
	all := append([]*session.Instance{}, m.list.SavedOrder()...)
	all = append(all, m.archive.SavedOrder()...)
	return m.storage.SaveInstances(all)
}

// activeList is the list on screen: the archive while it is shown, else the sessions.
func (m *home) activeList() *ui.List {
	if m.showArchive {
		return m.archive
	}
	return m.list
}

func (m *home) resumePrompt(issueID string) string {
	if m.dispatcher == nil {
		return ""
	}
	return strings.ReplaceAll(m.dispatcher.cfg.Spawn.ResumePrompt, "{ISSUE_ID}", issueID)
}

// archiveSession moves a session into the archive right away, then pauses it
// and stops its tmux session in the background. auto marks an archive triggered by
// the ticket leaving the view; a manual one keeps InView, so a ticket archived by hand
// while still in the view is not restored until it leaves and comes back. reason, what
// asked for the archive, goes to the log.
func (m *home) archiveSession(inst *session.Instance, reason string, auto bool) tea.Cmd {
	log.InfoLog.Printf("%s: archiving (%s)", inst.Title, reason)
	prevInView := inst.InView
	m.list.Remove(inst)
	inst.Archived = true
	inst.ArchivedAt = time.Now()
	inst.ForReview, inst.ReviewNote = false, ""
	inst.Pausing = true // until its worktree is gone
	if auto {
		inst.InView = false
	}
	m.archive.Prepend(inst)
	m.tabbedWindow.CleanupTerminalForInstance(inst.Title)
	// Nothing should wake an archived session, and restoring it does not bring them back.
	endSessionWatches(inst, "session archived ("+reason+")")

	var cmds []tea.Cmd
	if err := m.saveInstances(); err != nil {
		cmds = append(cmds, m.handleError(err))
	}
	cmds = append(cmds, func() tea.Msg {
		return sessionArchivedMsg{instance: inst, err: inst.Stop(), prevInView: prevInView}
	})
	return tea.Batch(cmds...)
}

// autoArchive archives a session whose work is over. One in the web UI ends there first.
func (m *home) autoArchive(inst *session.Instance, reason string) tea.Cmd {
	if inst.InWeb {
		return m.stopInWeb(inst, webStop{reason: reason, archive: true, auto: true, retried: true})
	}
	return m.archiveSession(inst, reason, true)
}

// unarchive moves an archived session back into the active list, still paused.
func (m *home) unarchive(inst *session.Instance) {
	m.archive.Remove(inst)
	inst.Archived = false
	inst.ArchivedAt = time.Time{}
	// The resume prompt has it re-read the ticket, comments included.
	inst.LinearSeenAt = time.Now()
	m.list.AddInstance(inst)()
}

// restoreSession moves an archived session back into the active list and resumes it in
// the background (see resumeInBackground). reason goes to the log.
func (m *home) restoreSession(inst *session.Instance, prompt, reason string) tea.Cmd {
	m.unarchive(inst)
	var cmds []tea.Cmd
	if err := m.saveInstances(); err != nil {
		cmds = append(cmds, m.handleError(err))
	}
	cmds = append(cmds, m.resumeInBackground(inst, prompt, "restoring from the archive: "+reason), m.instanceChanged())
	return tea.Batch(cmds...)
}

// resumeInBackground resumes a paused session off the UI goroutine: after the archive, worktree
// recreated at its old path, setup command, then the tmux session (for tickets,
// `claude --resume`). A non-empty prompt is sent once Claude has started. reason, what
// asked for the resume, goes to the log.
func (m *home) resumeInBackground(inst *session.Instance, prompt, reason string) tea.Cmd {
	log.InfoLog.Printf("%s: resuming (%s)", inst.Title, reason)
	inst.Restoring = true
	// The old status file describes the previous run; its absence until SessionStart
	// fires is how resumePromptMsg knows the resumed Claude is up.
	if err := status.Remove(inst.StatusKey()); err != nil {
		log.WarningLog.Printf("could not remove stale status for %s: %v", inst.Title, err)
	}
	return func() tea.Msg {
		return resumeDoneMsg{instance: inst, prompt: prompt, err: inst.Resume()}
	}
}

// pauseInBackground stops a session off the UI goroutine: tmux and Claude ended, the
// worktree left as it is. It stays in the list, paused;
// `r` resumes it, and so do new comments on its ticket (see deliverTicketUpdates).
// reason goes to the log.
func (m *home) pauseInBackground(inst *session.Instance, reason string) tea.Cmd {
	log.InfoLog.Printf("%s: pausing (%s)", inst.Title, reason)
	inst.Pausing = true
	m.tabbedWindow.CleanupTerminalForInstance(inst.Title)
	return func() tea.Msg {
		return pauseDoneMsg{instance: inst, err: inst.Pause()}
	}
}

func (m *home) handlePauseDone(msg pauseDoneMsg) tea.Cmd {
	inst := msg.instance
	inst.Pausing = false
	var cmds []tea.Cmd
	if msg.err != nil {
		log.ErrorLog.Printf("%s: pause failed: %v", inst.Title, msg.err)
		m.webNotice(inst, "Could not pause: "+msg.err.Error())
		cmds = append(cmds, m.handleError(fmt.Errorf("pausing %s: %w", inst.Title, msg.err)))
	} else {
		log.InfoLog.Printf("%s: paused", inst.Title)
	}
	if err := m.saveInstances(); err != nil {
		cmds = append(cmds, m.handleError(err))
	}
	return tea.Batch(append(cmds, m.instanceChanged())...)
}

func (m *home) handleSessionArchived(msg sessionArchivedMsg) tea.Cmd {
	msg.instance.Pausing = false
	var cmds []tea.Cmd
	if msg.err != nil {
		// Stop refuses to go on when it cannot commit the worktree, so the session may
		// still be running. Put it back where it is visible and can be retried.
		inst := msg.instance
		m.archive.Remove(inst)
		inst.Archived = false
		inst.ArchivedAt = time.Time{}
		inst.InView = msg.prevInView
		m.list.AddInstance(inst)()
		m.webNotice(inst, "Could not archive: "+msg.err.Error())
		cmds = append(cmds, m.handleError(fmt.Errorf("archiving %s failed, kept it active: %w", inst.Title, msg.err)))
	} else {
		log.InfoLog.Printf("%s: archived", msg.instance.Title)
	}
	if err := m.saveInstances(); err != nil {
		cmds = append(cmds, m.handleError(err))
	}
	return tea.Batch(append(cmds, m.instanceChanged())...)
}

func (m *home) handleResumeDone(msg resumeDoneMsg) tea.Cmd {
	inst := msg.instance
	inst.Restoring = false
	cmds := []tea.Cmd{m.reviewStarted(inst, msg.err)}
	if msg.err != nil {
		// The instance stays in the active list as paused; `r` retries.
		log.ErrorLog.Printf("%s: resume failed: %v", inst.Title, msg.err)
		cmds = append(cmds, m.handleError(fmt.Errorf("resuming %s: %w", inst.Title, msg.err)))
	} else {
		log.InfoLog.Printf("%s: resumed", inst.Title)
		cmds = append(cmds, tea.WindowSize(), m.trustPromptCheckCmd(inst, 0))
		if msg.prompt != "" {
			cmds = append(cmds, m.resumePromptCmd(inst, msg.prompt, 0))
		}
	}
	if err := m.saveInstances(); err != nil {
		cmds = append(cmds, m.handleError(err))
	}
	cmds = append(cmds, m.instanceChanged())
	cmds = append(cmds, m.drainPending()...)
	return tea.Batch(cmds...)
}

// resumePromptPoll is how often, and how many times, a restored session is checked
// for readiness before its prompt is sent anyway.
const (
	resumePromptPoll     = 1 * time.Second
	resumePromptAttempts = 40
)

func (m *home) resumePromptCmd(inst *session.Instance, prompt string, attempt int) tea.Cmd {
	return func() tea.Msg {
		select {
		case <-m.ctx.Done():
			return nil
		case <-time.After(resumePromptPoll):
			return resumePromptMsg{instance: inst, prompt: prompt, attempt: attempt}
		}
	}
}

// handleResumePrompt sends the prompt once the resumed Claude Code has reported in
// through its SessionStart hook (a status file reappears), or after a timeout.
func (m *home) handleResumePrompt(msg resumePromptMsg) tea.Cmd {
	inst := msg.instance
	if inst.Archived || inst.Paused() || !inst.Started() {
		return nil
	}
	hs, err := status.Read(inst.StatusKey())
	if err != nil {
		log.WarningLog.Printf("could not read hook status for %s: %v", inst.Title, err)
	}
	if hs == nil && msg.attempt < resumePromptAttempts {
		return m.resumePromptCmd(inst, msg.prompt, msg.attempt+1)
	}
	if hs == nil {
		log.WarningLog.Printf("%s: no SessionStart report after resume; sending the prompt anyway", inst.Title)
	}
	return func() tea.Msg {
		// SessionStart fires as the session loads; give the input box a moment.
		time.Sleep(time.Second)
		if err := inst.SendPrompt(msg.prompt); err != nil {
			return fmt.Errorf("sending resume prompt to %s: %w", inst.Title, err)
		}
		return nil
	}
}

// deleteArchived permanently removes an archived session: record, branch and status
// file. The Claude transcript under ~/.claude/projects is left alone.
func (m *home) deleteArchived(inst *session.Instance) tea.Cmd {
	log.InfoLog.Printf("%s: deleting for good (D in the archive; branch %s)", inst.Title, inst.Branch)
	m.archive.Remove(inst)
	if err := status.Remove(inst.StatusKey()); err != nil {
		log.WarningLog.Printf("could not remove status for %s: %v", inst.Title, err)
	}
	var cmds []tea.Cmd
	if err := m.saveInstances(); err != nil {
		cmds = append(cmds, m.handleError(err))
	}
	cmds = append(cmds, m.instanceChanged(), func() tea.Msg {
		return archivedDeletedMsg{title: inst.Title, err: inst.Kill()}
	})
	return tea.Batch(cmds...)
}

// confirmThen shows a confirmation dialog; on confirm, fn runs on the UI goroutine and
// the Cmd it returns is executed (unlike confirmAction, whose result is discarded).
func (m *home) confirmThen(message string, fn func() tea.Cmd) tea.Cmd {
	m.confirmAction(message, nil)
	m.confirmationOverlay.OnConfirm = func() {
		m.state = stateDefault
		m.confirmedCmd = fn()
	}
	return nil
}

// toggleArchive switches the left pane between the sessions and the archive.
func (m *home) toggleArchive() tea.Cmd {
	m.showArchive = !m.showArchive
	m.menu.SetArchiveMode(m.showArchive)
	return tea.Batch(tea.WindowSize(), m.instanceChanged())
}

// handleArchiveKey handles keys while the archive is shown: navigate, restore, delete
// for good, or go back. Everything else is ignored so nothing acts on a stopped session.
func (m *home) handleArchiveKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.Type == tea.KeyEsc {
		return m, m.toggleArchive()
	}
	name, ok := keys.GlobalKeyStringsMap[msg.String()]
	if !ok {
		return m, nil
	}
	selected := m.archive.GetSelectedInstance()
	switch name {
	case keys.KeyArchiveView:
		return m, m.toggleArchive()
	case keys.KeyUp:
		m.archive.Up()
		return m, m.instanceChanged()
	case keys.KeyDown:
		m.archive.Down()
		return m, m.instanceChanged()
	case keys.KeyHome:
		m.archive.First()
		return m, m.instanceChanged()
	case keys.KeyEnd:
		m.archive.Last()
		return m, m.instanceChanged()
	case keys.KeyHelp:
		return m.showHelpScreen(helpTypeGeneral{}, nil)
	case keys.KeyQuit:
		return m.handleQuit()
	case keys.KeySort:
		m.archive.CycleSort()
		if err := m.saveInstances(); err != nil {
			return m, m.handleError(err)
		}
		return m, m.instanceChanged()
	case keys.KeyResume:
		if selected == nil || selected.Pausing {
			return m, nil
		}
		reopen(selected)
		restore := m.restoreSession(selected, "", "r key")
		// Show the restored session where it now lives.
		m.list.SelectInstance(selected)
		return m, tea.Batch(restore, m.toggleArchive())
	case keys.KeyKill:
		if selected == nil || selected.Pausing {
			return m, nil
		}
		message := fmt.Sprintf("[!] Permanently delete '%s'? Its branch and record go; the Claude transcript stays on disk.", selected.Title)
		return m, m.confirmThen(message, func() tea.Cmd { return m.deleteArchived(selected) })
	}
	return m, nil
}
