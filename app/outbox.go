package app

import (
	"claude-squad/config"
	"claude-squad/log"
	"claude-squad/session"
	"claude-squad/watch"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// The outbox lets something outside the TUI (`cs send`, a script, another Claude
// session) hand a prompt to a session: one file per session in
// ~/.claude-squad/outbox, named after the session title or ticket id. Each Linear poll
// delivers what it can the way ticket updates are delivered: paused sessions are
// resumed with the prompt, idle ones get it typed in, busy ones wait. Delivered files
// move to outbox/sent.
//
// An empty <name>.resume file (`cs resume`) resumes a paused session without a prompt,
// as `r` does; an archived one is restored, as `r` in the archive does. It does not count
// against max_concurrent, since the resumed Claude sits idle, but at most resumeLimit
// sessions are restored at once: each one rebuilds a worktree and runs its setup command.
//
// A <name>.archive file (`cs archive`) archives a session once it is idle.

const (
	outboxDirName   = "outbox"
	outboxSentName  = "sent"
	outboxFileExt   = ".md"
	outboxResumeExt = ".resume"
	// outboxArchiveExt is a request to archive the session (`cs archive`).
	outboxArchiveExt = ".archive"
	// outboxWatchSep joins a session title and a watch id in a wake-up's file name:
	// <title>~watch-<id>.md. It sorts after ".", so a session's own message goes first.
	outboxWatchSep = "~watch-"
	resumeLimit    = 3
)

// OutboxDir is where queued messages wait.
func OutboxDir() (string, error) {
	dir, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, outboxDirName), nil
}

// outboxHeader is the first line of a queued message: who queued it and when, so a
// sender that finds a message already waiting can see whose it is. It is never typed in.
var outboxHeaderRE = regexp.MustCompile(`^<!-- cs-send from="([^"]*)" queued="([^"]*)" -->\n?`)

// QueuedMessage is a message waiting in the outbox.
type QueuedMessage struct {
	Path     string
	From     string
	QueuedAt time.Time
	Text     string
}

// QueuedError is returned when a message is already waiting for the session: a new one
// is refused unless forced, so nothing queued is silently dropped.
type QueuedError struct{ Existing QueuedMessage }

func (e *QueuedError) Error() string {
	q := e.Existing
	when := "at an unknown time"
	if !q.QueuedAt.IsZero() {
		when = q.QueuedAt.Format("2006-01-02 15:04:05 MST")
	}
	from := q.From
	if from == "" {
		from = "unknown"
	}
	return fmt.Sprintf("a message is already queued for this session (from %s, %s; %s):\n\n%s\n\n"+
		"Not replaced. To send yours instead, or a version that merges both, run cs send again with --force; "+
		"to drop the waiting one, cs send --cancel; or wait until it is delivered.", from, when, q.Path, q.Text)
}

// QueueMessage stores a prompt for the session with that title or ticket id; the
// running cs delivers it on a later poll. from says who queued it (a session key, or
// "terminal"). A message already waiting for the session is kept and a *QueuedError
// returned, unless force is set: then the new message replaces it. It returns the file
// written.
func QueueMessage(name, prompt, from string, force bool) (string, error) {
	path, err := outboxPath(name, outboxFileExt)
	if err != nil {
		return "", err
	}
	if flattenPrompt(prompt) == "" {
		return "", fmt.Errorf("empty message for %s", name)
	}
	created, err := writeOutboxFile(path, prompt, from, force)
	if err != nil {
		return "", err
	}
	if !created {
		existing, rerr := readOutboxFile(path)
		if rerr != nil {
			return "", rerr
		}
		return "", &QueuedError{Existing: existing}
	}
	return path, nil
}

// QueuedFor returns the message waiting for the session, or nil.
func QueuedFor(name string) (*QueuedMessage, error) {
	path, err := outboxPath(name, outboxFileExt)
	if err != nil {
		return nil, err
	}
	q, err := readOutboxFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &q, nil
}

// CancelQueued drops the message waiting for the session, filing it under outbox/sent
// as cancelled. It returns the message, or nil when none was waiting.
func CancelQueued(name string) (*QueuedMessage, error) {
	q, err := QueuedFor(name)
	if err != nil || q == nil {
		return nil, err
	}
	fileOutbox(q.Path, "-cancelled")
	return q, nil
}

// QueueWatchWake queues the prompt that wakes a session for watch id. Each watch has its
// own file, so wake-ups never collide with other messages; one already waiting for the
// same watch is the same prompt, so it is left alone. It reports whether a file was
// written.
func QueueWatchWake(title, id, prompt string) (bool, error) {
	path, err := outboxPath(title+outboxWatchSep+id, outboxFileExt)
	if err != nil {
		return false, err
	}
	return writeOutboxFile(path, prompt, "slack watch "+id, false)
}

// DropWatchWakes removes the wake-ups waiting for a session, e.g. when it is archived.
// It returns how many there were.
func DropWatchWakes(title string) int {
	dir, err := OutboxDir()
	if err != nil {
		return 0
	}
	matches, _ := filepath.Glob(filepath.Join(dir, globEscape(title)+outboxWatchSep+"*"+outboxFileExt))
	for _, p := range matches {
		fileOutbox(p, "-dropped")
	}
	return len(matches)
}

func globEscape(s string) string {
	r := strings.NewReplacer(`*`, `\*`, `?`, `\?`, `[`, `\[`, `\`, `\\`)
	return r.Replace(s)
}

// outboxPath validates a session name and returns its outbox file, creating the dir.
func outboxPath(name, ext string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("invalid session name %q", name)
	}
	dir, err := OutboxDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(dir, name+ext), nil
}

// writeOutboxFile writes the message with its header. Without force it only creates
// the file (atomically: two senders cannot both win) and reports false when one is
// already there.
func writeOutboxFile(path, prompt, from string, force bool) (bool, error) {
	if from == "" {
		from = "unknown"
	}
	header := fmt.Sprintf("<!-- cs-send from=%q queued=%q -->\n", strings.ReplaceAll(from, `"`, "'"), time.Now().Format(time.RFC3339))
	tmp, err := os.CreateTemp(filepath.Dir(path), ".queue-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(header + prompt); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	_ = os.Chmod(tmp.Name(), 0o644)
	if force {
		return true, os.Rename(tmp.Name(), path)
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// readOutboxFile reads a queued message, header split off. Files written before the
// header existed are all text.
func readOutboxFile(path string) (QueuedMessage, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return QueuedMessage{}, err
	}
	q := QueuedMessage{Path: path, Text: string(raw)}
	if m := outboxHeaderRE.FindStringSubmatch(q.Text); m != nil {
		q.From = m[1]
		q.QueuedAt, _ = time.Parse(time.RFC3339, m[2])
		q.Text = q.Text[len(m[0]):]
	}
	return q, nil
}

// QueueResume asks the running cs to resume the paused session with that title or
// ticket id, without a prompt. It returns the file written.
func QueueResume(name string) (string, error) {
	path, err := outboxPath(name, outboxResumeExt)
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path, nil, 0o644)
}

// archiveForce is the text of a request to archive a session even mid-turn.
const archiveForce = "force"

// QueueArchive asks the running cs to archive the session with that title or ticket id,
// once it is idle, or even mid-turn with force. from is as for QueueMessage.
func QueueArchive(name, from string, force bool) (string, error) {
	path, err := outboxPath(name, outboxArchiveExt)
	if err != nil {
		return "", err
	}
	text := ""
	if force {
		text = archiveForce
	}
	_, err = writeOutboxFile(path, text, from, true)
	return path, err
}

// CancelArchive drops a waiting request to archive a session; it reports whether there
// was one.
func CancelArchive(name string) (bool, error) {
	path, err := outboxPath(name, outboxArchiveExt)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(path); err != nil {
		return false, nil
	}
	fileOutbox(path, "-cancelled")
	return true, nil
}

// archiveOnRequest does what `cs archive` asked for, or leaves it for a later poll while
// the session is busy or open in the terminal. inst is nil when it is not in the list.
func (m *home) archiveOnRequest(path, name string, inst *session.Instance) tea.Cmd {
	if inst == nil {
		// Archived by now, or never there.
		if findSession(m.archive.GetInstances(), name) == nil {
			log.WarningLog.Printf("outbox: no session %s to archive", name)
		}
		markOutboxSent(path)
		return nil
	}
	q, err := readOutboxFile(path)
	if err != nil {
		log.WarningLog.Printf("outbox: reading %s: %v", filepath.Base(path), err)
		return nil
	}
	force := strings.TrimSpace(q.Text) == archiveForce
	reason := "cs archive from " + q.From
	if inst.Restoring || inst.Pausing || inst.Status == session.Loading || inst.Attached() || m.delivering[inst] {
		return nil
	}
	if inst.InWeb {
		if !force && inst.WebState != session.WebIdle && inst.WebState != session.WebStopped {
			return nil
		}
		// The request is filed once the session is in the archive.
		return m.stopInWeb(inst, webStop{reason: reason, archive: true, force: force, retried: true})
	}
	if !force && !inst.Paused() {
		if !acceptsPrompt(inst) {
			return nil
		}
		// Text typed but not sent would be lost.
		if empty, err := inst.InputBoxEmpty(); err == nil && !empty {
			return nil
		}
	}
	markOutboxSent(path)
	return tea.Batch(m.archiveSession(inst, reason, false), m.instanceChanged())
}

// flattenPrompt makes a message one line: a newline typed into the input box would
// submit the prompt half way.
func flattenPrompt(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// outboxSentMsg reports a queued message typed into an idle session; see
// ticketUpdateSentMsg.
type outboxSentMsg struct {
	instance *session.Instance
	path     string
	skipped  bool
	err      error
}

// outboxTarget finds the active session a queued file is for, by title or ticket id.
func (m *home) outboxTarget(name string) *session.Instance {
	return findSession(m.list.GetInstances(), name)
}

// findSession finds the session with that title or ticket id, whatever the case.
func findSession(instances []*session.Instance, name string) *session.Instance {
	for _, inst := range instances {
		if strings.EqualFold(inst.Title, name) || (inst.IssueID != "" && strings.EqualFold(inst.IssueID, name)) {
			return inst
		}
	}
	return nil
}

// deliverOutbox hands queued messages to their sessions. A message puts its session to
// work, so no more are started than max_concurrent leaves room for; the rest wait for
// a later poll, as do messages for busy sessions and for sessions that are not in the
// active list (archived ones are not woken).
func (m *home) deliverOutbox() []tea.Cmd {
	dir, err := OutboxDir()
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	sort.SliceStable(entries, func(a, b int) bool {
		return strings.ToLower(entries[a].Name()) < strings.ToLower(entries[b].Name())
	})

	room := 1 << 30
	if m.dispatcher != nil && m.dispatcher.cfg.Linear.MaxConcurrent > 0 {
		room = m.dispatcher.cfg.Linear.MaxConcurrent - m.workingCount()
		// Deliveries still in flight are about to turn their sessions busy.
		for inst := range m.delivering {
			if !isBusy(inst) {
				room--
			}
		}
	}

	restoring := 0
	for _, inst := range m.list.GetInstances() {
		if inst.Restoring {
			restoring++
		}
	}

	var cmds []tea.Cmd
	persist := false
	// One message per session per poll: a session's own message goes first (it sorts
	// first), a watch wake-up at its next idle moment.
	served := make(map[*session.Instance]bool)
	var watches []watch.Watch
	watchesLoaded := false
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if e.IsDir() || (ext != outboxFileExt && ext != outboxResumeExt && ext != outboxArchiveExt) {
			continue
		}
		if ext == outboxFileExt && room <= 0 {
			continue
		}
		path := filepath.Join(dir, e.Name())
		title, watchID := strings.TrimSuffix(e.Name(), ext), ""
		if i := strings.Index(title, outboxWatchSep); i > 0 && ext == outboxFileExt {
			title, watchID = title[:i], title[i+len(outboxWatchSep):]
		}
		inst := m.outboxTarget(title)
		if ext == outboxArchiveExt {
			cmds = append(cmds, m.archiveOnRequest(path, title, inst))
			continue
		}
		if inst == nil && ext == outboxResumeExt {
			// An archived session comes back as `r` in the archive brings it.
			if archived := findSession(m.archive.GetInstances(), strings.TrimSuffix(e.Name(), ext)); archived != nil {
				if restoring >= resumeLimit {
					continue
				}
				markOutboxSent(path)
				restoring++
				reopen(archived)
				cmds = append(cmds, m.restoreSession(archived, "", "cs resume"))
				continue
			}
		}
		if inst == nil {
			if !m.outboxWarned[path] {
				if m.outboxWarned == nil {
					m.outboxWarned = make(map[string]bool)
				}
				m.outboxWarned[path] = true
				log.WarningLog.Printf("outbox: no active session for %s; the message waits", e.Name())
			}
			continue
		}
		if served[inst] || m.delivering[inst] || inst.Restoring || inst.Pausing || inst.Status == session.Loading || inst.Attached() {
			continue
		}
		if ext == outboxResumeExt {
			if !inst.Paused() || inst.InWeb {
				markOutboxSent(path) // already running: nothing to do
				continue
			}
			if restoring >= resumeLimit {
				continue
			}
			markOutboxSent(path)
			restoring++
			cmds = append(cmds, m.resumeInBackground(inst, "", "cs resume"))
			continue
		}
		q, err := readOutboxFile(path)
		if err != nil {
			log.WarningLog.Printf("outbox: reading %s: %v", e.Name(), err)
			continue
		}
		prompt := flattenPrompt(q.Text)
		if inst.InWeb {
			prompt = strings.TrimSpace(q.Text) // no input box: keep its lines
		}
		if prompt == "" {
			markOutboxSent(path)
			continue
		}
		if watchID != "" {
			if !watchesLoaded {
				watches, _ = watch.Load()
				watchesLoaded = true
			}
			if !watchActive(watches, watchID) {
				// Closed since it was queued (answered, archived, expired): nothing to wake for.
				log.InfoLog.Printf("%s: dropping the wake-up for watch %s, which is no longer active", inst.Title, watchID)
				fileOutbox(path, "-stale")
				continue
			}
		}
		served[inst] = true
		if inst.Paused() && !inst.InWeb {
			// Filed as sent before the resume starts, so a slow resume cannot deliver twice.
			markOutboxSent(path)
			inst.NewsAt = time.Now()
			persist = true
			cmds = append(cmds, m.resumeInBackground(inst, prompt, "queued message "+e.Name()))
			room--
			continue
		}
		if !takesPrompt(inst) {
			continue
		}
		m.delivering[inst] = true
		room--
		send := m.sender(inst, prompt)
		cmds = append(cmds, func() tea.Msg {
			skipped, err := send()
			return outboxSentMsg{instance: inst, path: path, skipped: skipped && err == nil, err: err}
		})
	}
	if persist {
		if err := m.saveInstances(); err != nil {
			cmds = append(cmds, m.handleError(err))
		}
	}
	return cmds
}

func (m *home) handleOutboxSent(msg outboxSentMsg) tea.Cmd {
	inst := msg.instance
	delete(m.delivering, inst)
	if msg.skipped {
		return nil
	}
	if msg.err != nil {
		return m.handleError(fmt.Errorf("sending queued message to %s: %w", inst.Title, msg.err))
	}
	log.InfoLog.Printf("%s: sent queued message %s", inst.Title, filepath.Base(msg.path))
	markOutboxSent(msg.path)
	markNews(inst)
	if err := m.saveInstances(); err != nil {
		return m.handleError(err)
	}
	return nil
}

func watchActive(ws []watch.Watch, id string) bool {
	for _, w := range ws {
		if w.ID == id {
			return w.Active()
		}
	}
	return false
}

// markOutboxSent moves a delivered message to outbox/sent, stamped with the time.
func markOutboxSent(path string) { fileOutbox(path, "") }

// fileOutbox moves a queued file to outbox/sent, stamped with the time and suffix
// ("-cancelled", "-dropped", ...), so the outbox keeps a record of everything queued.
func fileOutbox(path, suffix string) {
	sent := filepath.Join(filepath.Dir(path), outboxSentName)
	if err := os.MkdirAll(sent, 0o755); err != nil {
		log.WarningLog.Printf("outbox: %v", err)
	}
	ext := filepath.Ext(path)
	name := strings.TrimSuffix(filepath.Base(path), ext)
	dest := filepath.Join(sent, name+"-"+time.Now().Format("20060102-150405")+suffix+ext)
	if err := os.Rename(path, dest); err != nil {
		log.WarningLog.Printf("outbox: filing %s as sent: %v", filepath.Base(path), err)
		// Never leave it to be delivered again.
		_ = os.Remove(path)
	}
}
