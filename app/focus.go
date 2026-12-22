package app

import (
	"claude-squad/config"
	"claude-squad/log"
	"claude-squad/notify"
	"context"
	"os"
	"path/filepath"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// Clicking a desktop notification selects its session (see notify.SetupClick): the
// click writes the session's name to the focus request file, and the metadata tick
// picks it up.

const focusRequestName = "focus-request"

// focusRequestTTL drops a request the running cs never read (written while cs was
// down, or by an older cs), so a later start does not jump somewhere unasked.
const focusRequestTTL = time.Minute

func focusRequestPath() string {
	dir, err := config.GetConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, focusRequestName)
}

type clickSetupMsg struct{ err error }

// setupClickCmd registers the notification click handler in the background (Windows
// via WSL only; elsewhere notifications stay as they were).
func (m *home) setupClickCmd() tea.Cmd {
	if m.notifier == nil && m.web == nil || !notify.ClickSupported() || m.focusRequest == "" {
		return nil
	}
	path := m.focusRequest
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, time.Minute)
		defer cancel()
		return clickSetupMsg{err: notify.SetupClick(ctx, filepath.Dir(path), path)}
	}
}

func (m *home) handleClickSetup(msg clickSetupMsg) {
	if msg.err != nil {
		log.WarningLog.Printf("notification clicks off: %v", msg.err)
		return
	}
	log.InfoLog.Printf("notification clicks on: cs-focus: registered")
}

// takeFocusRequest selects the session a clicked notification was about.
func (m *home) takeFocusRequest() tea.Cmd {
	if m.focusRequest == "" {
		return nil
	}
	info, err := os.Stat(m.focusRequest)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(m.focusRequest)
	if err != nil {
		return nil
	}
	if err := os.Remove(m.focusRequest); err != nil {
		log.WarningLog.Printf("focus request: %v", err)
	}
	if time.Since(info.ModTime()) > focusRequestTTL {
		return nil
	}
	name := notify.DecodeClickRequest(data)
	inst := m.outboxTarget(name)
	if inst == nil {
		log.InfoLog.Printf("focus request: no active session %q", name)
		return nil
	}
	// Keys go to the session being named; leave the selection alone until it is done.
	if m.naming != nil {
		return nil
	}
	log.InfoLog.Printf("%s: selected (notification click, or Back to cs in the web UI)", inst.Title)
	m.list.SelectInstance(inst)
	cmds := []tea.Cmd{m.instanceChanged()}
	if m.showArchive {
		cmds = append(cmds, m.toggleArchive())
	}
	return tea.Batch(cmds...)
}
