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
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// The notifier shows a desktop notification when a session needs you (a permission
// prompt or a question) and, with notify = "blocked+idle", when one finishes its turn.
// It goes by the Claude Code hooks (by the server for a session in the web UI), so sessions without a status file (a program other
// than Claude Code, or one started before cs exported CS_STATUS_KEY) never notify.
// Nothing is shown for the session you have open, and events that arrive close together
// go out as one notification.

// notifyDelay is how long the notifier gathers events before showing them. It also
// drops events that are already over: a finished session the update or PR watcher has
// handed more work, or a prompt answered from the Claude app.
const notifyDelay = 3 * time.Second

type notifier struct {
	idle bool // also notify when a session finishes its turn
	// last is the hook status each session had at the previous tick; a notification
	// goes out when it changes to a Notification or Stop event.
	last map[*session.Instance]hookSig
	// lastWeb is the same for sessions in the web UI, which the server tells about.
	lastWeb   map[*session.Instance]webSig
	pending   []notifyEvent
	scheduled bool
	send      func(ctx context.Context, title, body, link string) error
}

type hookSig struct {
	ts     int64
	event  string
	reason string
}

type webSig struct {
	turns int
	ask   string
}

type notifyEvent struct {
	inst    *session.Instance
	blocked bool
	reason  string
}

type notifyFlushMsg struct{}

type notifySentMsg struct{ err error }

func newNotifier(cfg *config.Config) *notifier {
	if cfg.Notify == config.NotifyOff {
		return nil
	}
	return &notifier{
		idle: cfg.Notify == config.NotifyBlockedIdle,
		last: make(map[*session.Instance]hookSig),
		send: notify.Send,
	}
}

// noteHookStatus is called on every metadata tick with the session's hook status (nil
// if it has none) and queues a notification when a new hook event calls for one.
func (m *home) noteHookStatus(inst *session.Instance, hs *status.Status) tea.Cmd {
	n := m.notifier
	if n == nil || hs == nil {
		return nil
	}
	sig := hookSig{ts: hs.TS, event: hs.Event, reason: hs.Reason}
	last, seen := n.last[inst]
	n.last[inst] = sig
	// The first look after cs starts only records where things are.
	if !seen || sig == last {
		return nil
	}
	ev := notifyEvent{inst: inst, reason: hs.Reason}
	switch {
	case hs.Event == "Notification" && hs.State == status.StateBlocked && hs.Notification != "idle_prompt":
		ev.blocked = true
	case hs.Event == "Stop" && hs.State == status.StateIdle && n.idle:
	default:
		return nil
	}
	return m.queueNotification(ev)
}

// noteWebStatus is noteHookStatus for a session in the web UI.
func (m *home) noteWebStatus(inst *session.Instance, s webclient.Session) tea.Cmd {
	n := m.notifier
	if n == nil {
		return nil
	}
	sig := webSig{turns: s.Turns, ask: s.Ask}
	last, seen := n.lastWeb[inst]
	if n.lastWeb == nil {
		n.lastWeb = make(map[*session.Instance]webSig)
	}
	n.lastWeb[inst] = sig
	if !seen {
		return nil
	}
	ev := notifyEvent{inst: inst, reason: s.Reason}
	switch {
	case s.Ask != "" && s.Ask != last.ask:
		ev.blocked = true
	case s.Turns > last.turns && !s.Busy && n.idle:
	default:
		return nil
	}
	return m.queueNotification(ev)
}

// queueNotification holds ev for a moment, see notifyDelay.
func (m *home) queueNotification(ev notifyEvent) tea.Cmd {
	n, inst := m.notifier, ev.inst
	if !notifyWanted(inst) {
		return nil
	}
	pending := n.pending[:0]
	for _, p := range n.pending {
		if p.inst != inst {
			pending = append(pending, p)
		}
	}
	n.pending = append(pending, ev)
	if n.scheduled {
		return nil
	}
	n.scheduled = true
	return func() tea.Msg {
		select {
		case <-m.ctx.Done():
			return nil
		case <-time.After(notifyDelay):
			return notifyFlushMsg{}
		}
	}
}

// notifyWanted reports whether a notification about inst would tell you anything: not
// while you have it open, or while cs is pausing or resuming it.
func notifyWanted(inst *session.Instance) bool {
	return !inst.Attached() && !inst.WebViewed && !inst.Restoring && !inst.Pausing && !inst.Archived
}

// current reports whether the session is still as the event found it.
func (ev notifyEvent) current() bool {
	if ev.inst.InWeb {
		if ev.blocked {
			return ev.inst.WebState == session.WebNeedsYou
		}
		return ev.inst.WebState == session.WebIdle
	}
	if ev.blocked {
		return ev.inst.Status == session.Blocked
	}
	return ev.inst.Status == session.Ready
}

// handleNotifyFlush shows the events gathered since the first one, minus those that are
// over by now.
func (m *home) handleNotifyFlush() tea.Cmd {
	n := m.notifier
	if n == nil {
		return nil
	}
	n.scheduled = false
	var events []notifyEvent
	for _, ev := range n.pending {
		if ev.current() && notifyWanted(ev.inst) && m.list.Contains(ev.inst) {
			events = append(events, ev)
		}
	}
	n.pending = nil
	for inst := range n.last {
		if !m.list.Contains(inst) && !m.archive.Contains(inst) {
			delete(n.last, inst)
		}
	}
	for inst := range n.lastWeb {
		if !inst.InWeb || !m.list.Contains(inst) {
			delete(n.lastWeb, inst)
		}
	}
	if len(events) == 0 {
		return nil
	}
	title, body, target := notification(events)
	click := notify.SessionLink(target)
	if inst := m.list.FindByTitle(target); m.web != nil && inst != nil && inst.InWeb {
		click = m.web.client.Link(target)
	}
	log.InfoLog.Printf("notify: %s: %s", title, strings.ReplaceAll(body, "\n", " | "))
	send := n.send
	return func() tea.Msg {
		return notifySentMsg{err: send(m.ctx, title, body, click)}
	}
}

func (m *home) handleNotifySent(msg notifySentMsg) tea.Cmd {
	if msg.err == nil {
		return nil
	}
	if errors.Is(msg.err, notify.ErrUnsupported) {
		log.WarningLog.Printf("desktop notifications off: %v", msg.err)
		m.notifier = nil
		return nil
	}
	log.WarningLog.Printf("desktop notification: %v", msg.err)
	return nil
}

// notification words the events as one notification, sessions that need you first.
// target is the session a click on it selects: the first one listed.
func notification(events []notifyEvent) (title, body, target string) {
	var blocked, idle []notifyEvent
	for _, ev := range events {
		if ev.blocked {
			blocked = append(blocked, ev)
		} else {
			idle = append(idle, ev)
		}
	}
	if len(events) == 1 {
		ev := events[0]
		title = sessionName(ev.inst) + " finished"
		if ev.blocked {
			title = sessionName(ev.inst) + " needs you"
		}
		lines := []string{ev.reason}
		if ev.inst.IsTicket() && ev.inst.IssueTitle != "" {
			lines = append(lines, ev.inst.IssueTitle)
		}
		return title, strings.TrimSpace(strings.Join(lines, "\n")), ev.inst.Title
	}
	var parts []string
	if len(blocked) > 0 {
		parts = append(parts, fmt.Sprintf("%d %s you", len(blocked), plural(len(blocked), "needs", "need")))
	}
	if len(idle) > 0 {
		parts = append(parts, fmt.Sprintf("%d finished", len(idle)))
	}
	title = strings.Join(parts, ", ")
	var lines []string
	ordered := append(blocked, idle...)
	for _, ev := range ordered {
		line := sessionName(ev.inst)
		if ev.reason != "" {
			line += ": " + ev.reason
		}
		lines = append(lines, truncate(line, 120))
	}
	return title, strings.Join(lines, "\n"), ordered[0].inst.Title
}

func sessionName(inst *session.Instance) string {
	if inst.IsTicket() {
		return inst.IssueID
	}
	return inst.Title
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}
