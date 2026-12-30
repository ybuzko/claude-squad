package app

import (
	"claude-squad/config"
	"claude-squad/keys"
	"claude-squad/linear"
	"claude-squad/log"
	"claude-squad/notify"
	"claude-squad/session"
	"claude-squad/session/git"
	"claude-squad/session/tmux"
	"claude-squad/status"
	"claude-squad/termio"
	"claude-squad/ui"
	"claude-squad/ui/overlay"
	"claude-squad/webclient"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
)

// Run is the main entrypoint into the application. forceLinear enables the Linear
// dispatcher regardless of the config file (the --linear flag).
func Run(ctx context.Context, program string, autoYes bool, forceLinear bool) error {
	h, err := newHome(ctx, program, autoYes, forceLinear)
	if err != nil {
		return err
	}
	// Start from sane terminal modes; an earlier attach may have left them changed.
	os.Stdout.WriteString(tmux.ResetTerminalModes)
	// cs reads the terminal itself and passes input on to Bubble Tea, so an open session
	// can take the input while the TUI keeps polling and spawning (see termio).
	input, output, stopInput, err := termio.Start()
	if err != nil {
		return fmt.Errorf("taking over terminal input: %w", err)
	}
	defer stopInput()
	p := tea.NewProgram(
		h,
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(), // Mouse scroll
		tea.WithInput(input),
		tea.WithOutput(output),
	)
	_, err = p.Run()
	return err
}

type state int

const (
	stateDefault state = iota
	// stateNew is the state when the user is creating a new instance.
	stateNew
	// statePrompt is the state when the user is entering a prompt.
	statePrompt
	// stateHelp is the state when a help screen is displayed.
	stateHelp
	// stateConfirm is the state when a confirmation modal is displayed.
	stateConfirm
	// stateTicket is the state when the user is entering a Linear issue id.
	stateTicket
)

type home struct {
	ctx context.Context

	// attachedTitle is the session open in the terminal, for the log line on detach.
	attachedTitle string

	// -- Storage and Configuration --

	program string
	autoYes bool

	// storage is the interface for saving/loading data to/from the app's state
	storage *session.Storage
	// appConfig stores persistent application configuration
	appConfig *config.Config
	// appState stores persistent application state like seen help screens
	appState config.AppState
	// dispatcher polls Linear and spawns ticket sessions. nil when Linear is disabled.
	dispatcher *dispatcher
	// prWatch follows the PRs sessions open. nil when pr_watch is disabled.
	prWatch *prWatcher
	// slackWatch polls the Slack threads sessions wait on. nil when slack_watch is disabled.
	slackWatch *slackWatcher
	// reviews has other people's PRs reviewed. nil when review_watch is disabled.
	reviews *reviewWatcher
	// outboxWarned holds the queued messages already reported as having no session.
	outboxWarned map[string]bool
	// notifier shows desktop notifications. nil when notify is "off".
	notifier *notifier
	// delivering holds sessions a prompt is being typed into by the Linear update or PR
	// watcher, so the two never type over each other.
	delivering map[*session.Instance]bool
	// archive holds archived ticket sessions; showArchive puts it in the left pane.
	archive     *ui.List
	showArchive bool
	// confirmedCmd is the Cmd produced by a confirmThen action, run once the dialog closes.
	confirmedCmd tea.Cmd
	// termWidth and termHeight are the terminal size from the last WindowSizeMsg.
	termWidth, termHeight int
	// resizeSeq numbers size events so only the last of a burst resizes tmux.
	resizeSeq int
	// ss3Pending is set after an alt+O key, the first half of an SS3 sequence.
	ss3Pending bool
	// listWidth is the width of the session list column and contentHeight the height
	// of the list and preview panes, for mapping mouse events.
	listWidth, contentHeight int
	// repaintPending asks for a full repaint after the next update: set when returning
	// from an attached session, whose tmux client drew over the screen.
	repaintPending bool
	// detachWait is set when a session was just opened; Update turns it into a Cmd
	// that reports the detach (sessionDetachedMsg). The TUI keeps running meanwhile.
	detachWait chan struct{}
	// web moves sessions to the web UI. nil when it is not configured.
	web *webUI
	// webPollErr is the last error of the web UI poll, logged once.
	webPollErr string
	// webNotices wait for the next sync with the web UI server. webStarted is set once cs
	// has made sure that server runs.
	webNotices []webclient.Notice
	// webArchive is the archive list that server has, as JSON.
	webArchive string
	webStarted bool
	// webReleasedAt is when a session left the web UI, to tell a list the server sent
	// before that from a later one.
	webReleasedAt map[*session.Instance]time.Time
	// focusRequest is where a clicked notification names its session; see focus.go.
	focusRequest string

	// -- State --

	// state is the current discrete state of the application
	state state
	// naming is the unstarted session whose title is being typed (stateNew) or whose
	// prompt is being entered (statePrompt after N); nil otherwise. The list re-sorts, so
	// its position cannot be relied on.
	naming *session.Instance
	// newInstanceFinalizer is called when the state is stateNew and then you press enter.
	// It registers the new instance in the list after the instance has been started.
	newInstanceFinalizer func()

	// promptAfterName tracks if we should enter prompt mode after naming
	promptAfterName bool

	// keySent is used to manage underlining menu items
	keySent bool

	// instanceStarting is true while a background instance start is in progress.
	// Prevents double-submission and guards against interacting with a not-yet-started instance.
	instanceStarting bool
	// startingInstance holds a reference to the instance being started in the background.
	startingInstance *session.Instance

	// -- UI Components --

	// list displays the list of instances
	list *ui.List
	// menu displays the bottom menu
	menu *ui.Menu
	// tabbedWindow displays the tabbed window with preview and diff panes
	tabbedWindow *ui.TabbedWindow
	// errBox displays error messages
	errBox *ui.ErrBox
	// global spinner instance. we plumb this down to where it's needed
	spinner spinner.Model
	// textInputOverlay handles text input with state
	textInputOverlay *overlay.TextInputOverlay
	// textOverlay displays text information
	textOverlay *overlay.TextOverlay
	// confirmationOverlay displays confirmation modals
	confirmationOverlay *overlay.ConfirmationOverlay
}

func newHome(ctx context.Context, program string, autoYes bool, forceLinear bool) (*home, error) {
	// Load application config
	appConfig := config.LoadConfig()
	if forceLinear {
		appConfig.Linear.Enabled = true
	}
	session.SetAppendedSystemPrompt(appConfig.AppendedSystemPrompt())

	dispatcher, err := newDispatcher(appConfig)
	if err != nil {
		return nil, err
	}

	reviews, err := newReviewWatcher(appConfig, dispatcher)
	if err != nil {
		return nil, err
	}

	// Load application state
	appState := config.LoadState()

	// Initialize storage
	storage, err := session.NewStorage(appState)
	if err != nil {
		fmt.Printf("Failed to initialize storage: %v\n", err)
		os.Exit(1)
	}

	h := &home{
		ctx:          ctx,
		spinner:      spinner.New(spinner.WithSpinner(spinner.MiniDot)),
		menu:         ui.NewMenu(),
		tabbedWindow: ui.NewTabbedWindow(ui.NewPreviewPane(), ui.NewDiffPane(), ui.NewTerminalPane()),
		errBox:       ui.NewErrBox(),
		storage:      storage,
		appConfig:    appConfig,
		program:      program,
		autoYes:      autoYes,
		state:        stateDefault,
		appState:     appState,
		dispatcher:   dispatcher,
		prWatch:      newPRWatcher(appConfig),
		slackWatch:   newSlackWatcher(appConfig),
		reviews:      reviews,
		notifier:     newNotifier(appConfig),
		focusRequest: focusRequestPath(),
		web:          newWebUI(appConfig),
		delivering:   make(map[*session.Instance]bool),
	}
	h.list = ui.NewList(&h.spinner, autoYes)
	h.list.SetLinearMode(dispatcher != nil)
	h.menu.SetLinearMode(dispatcher != nil)
	h.menu.SetWebEnabled(h.web != nil)
	h.archive = ui.NewList(&h.spinner, false)
	h.archive.SetTitle(" Archive ")

	// Load saved instances
	instances, err := storage.LoadInstances()
	if err != nil {
		fmt.Printf("Failed to load instances: %v\n", err)
		os.Exit(1)
	}

	// Add loaded instances to the list
	for _, instance := range instances {
		if instance.Archived {
			h.archive.AddInstance(instance)()
			continue
		}
		// Call the finalizer immediately.
		h.list.AddInstance(instance)()
		if autoYes {
			instance.AutoYes = true
		}
	}

	return h, nil
}

// updateHandleWindowSizeEvent sets the sizes of the components.
// The components will try to render inside their bounds.
func (m *home) updateHandleWindowSizeEvent(msg tea.WindowSizeMsg) {
	m.termWidth, m.termHeight = msg.Width, msg.Height

	// Lay out one column narrower than the terminal. A line exactly as wide as the
	// terminal wraps if the terminal draws any character on it wider than Go measures it
	// (Windows Terminal draws some emoji-capable symbols two columns wide), and one
	// wrapped line shifts everything below it.
	width := msg.Width - 1
	if width < 1 {
		width = msg.Width
	}

	// List takes 30% of width, preview takes 70%
	listWidth := int(float32(width) * 0.3)
	tabsWidth := width - listWidth
	m.listWidth = listWidth

	// Menu takes 10% of height, list and window take 90%. Two more rows go to the error
	// box and the padding above the panes in View, so the frame is exactly msg.Height.
	contentHeight := int(float32(msg.Height) * 0.9)
	menuHeight := msg.Height - contentHeight - 2
	if menuHeight < 1 {
		menuHeight = 1
		contentHeight = msg.Height - menuHeight - 2
	}
	m.contentHeight = contentHeight
	m.errBox.SetSize(int(float32(width)*0.9), 1) // error box takes 1 row

	m.tabbedWindow.SetSize(tabsWidth, contentHeight)
	m.list.SetSize(listWidth, contentHeight)
	m.archive.SetSize(listWidth, contentHeight)

	if m.textInputOverlay != nil {
		m.textInputOverlay.SetSize(int(float32(msg.Width)*0.6), int(float32(msg.Height)*0.4))
	}
	if m.textOverlay != nil {
		m.textOverlay.SetWidth(int(float32(msg.Width) * 0.6))
	}

	m.menu.SetSize(width, menuHeight)
}

// translateSS3 turns ESC O H / ESC O F, which terminals in application cursor mode send
// for Home/End and which bubbletea reads as alt+O followed by H or F, back into
// Home/End. Returns false for a key that should be dropped (the alt+O half).
func (m *home) translateSS3(msg tea.KeyMsg) (tea.KeyMsg, bool) {
	if m.ss3Pending {
		m.ss3Pending = false
		switch msg.String() {
		case "H":
			return tea.KeyMsg{Type: tea.KeyHome}, true
		case "F":
			return tea.KeyMsg{Type: tea.KeyEnd}, true
		}
		return msg, true
	}
	if msg.String() == "alt+O" {
		m.ss3Pending = true
		return msg, false
	}
	return msg, true
}

// resizeSettle is how long the terminal size must hold still before the tmux sessions
// are resized. A drag-resize sends a burst of size events; resizing every session on
// each one makes every Claude TUI redraw over and over.
const resizeSettle = 200 * time.Millisecond

// resizeSessionsMsg resizes the tmux sessions if no newer size event arrived since.
type resizeSessionsMsg struct{ seq int }

// resizeSessions gives every session's tmux window the preview pane's size.
func (m *home) resizeSessions() {
	previewWidth, previewHeight := m.tabbedWindow.GetPreviewSize()
	if err := m.list.SetSessionPreviewSize(previewWidth, previewHeight); err != nil {
		log.ErrorLog.Print(err)
	}
}

func (m *home) Init() tea.Cmd {
	// Upon starting, we want to start the spinner. Whenever we get a spinner.TickMsg, we
	// update the spinner, which sends a new spinner.TickMsg. I think this lasts forever lol.
	return tea.Batch(
		m.spinner.Tick,
		func() tea.Msg {
			time.Sleep(100 * time.Millisecond)
			return previewTickMsg{}
		},
		tickUpdateMetadataCmd(m.snapshotActiveInstances(), m.list.GetSelectedInstance()),
		// First Linear poll runs immediately; subsequent ones follow the configured interval.
		m.runPollCmd(),
		m.runPRPollCmd(),
		m.runReviewPollCmd(),
		m.runSlackPollCmd(),
		m.scheduleWebPollCmd(),
		// A notification click finds the cs window by this title.
		tea.SetWindowTitle(notify.WindowTitle),
		m.setupClickCmd(),
	)
}

func (m *home) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	model, cmd := m.update(msg)
	if ch := m.detachWait; ch != nil {
		m.detachWait = nil
		cmd = tea.Batch(cmd, func() tea.Msg {
			<-ch
			return sessionDetachedMsg{}
		})
	}
	if m.repaintPending {
		m.repaintPending = false
		cmd = tea.Batch(cmd, tea.ClearScreen)
	}
	return model, cmd
}

func (m *home) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case hideErrMsg:
		m.errBox.Clear()
	case previewTickMsg:
		cmd := m.instanceChanged()
		return m, tea.Batch(
			cmd,
			func() tea.Msg {
				time.Sleep(100 * time.Millisecond)
				return previewTickMsg{}
			},
		)
	case keyupMsg:
		m.menu.ClearKeydown()
		return m, nil
	case sessionDetachedMsg:
		log.InfoLog.Printf("%s: closed", m.attachedTitle)
		m.attachedTitle = ""
		m.state = stateDefault
		m.repaintPending = true
		// The session may have retitled the terminal while it was open.
		return m, tea.Batch(tea.WindowSize(), m.instanceChanged(), tea.SetWindowTitle(notify.WindowTitle))
	case clickSetupMsg:
		m.handleClickSetup(msg)
		return m, nil
	case instanceStartDoneMsg:
		m.instanceStarting = false
		inst := msg.instance
		m.startingInstance = nil

		if msg.err != nil {
			// Start failed — remove the instance from the list and show the error.
			log.ErrorLog.Printf("%s: start failed, removed: %v", inst.Title, msg.err)
			m.list.Kill()
			return m, tea.Batch(tea.WindowSize(), m.instanceChanged(), m.handleError(msg.err))
		}

		log.InfoLog.Printf("%s: started (branch %s)", inst.Title, inst.Branch)
		// Save after successful start.
		if err := m.saveInstances(); err != nil {
			return m, m.handleError(err)
		}

		if m.promptAfterName {
			m.state = statePrompt
			m.menu.SetState(ui.StatePrompt)
			m.textInputOverlay = overlay.NewTextInputOverlay("Enter prompt", "")
			m.promptAfterName = false
		} else {
			m.showHelpScreen(helpStart(inst), nil)
		}

		return m, tea.Batch(tea.WindowSize(), m.instanceChanged())
	case metadataUpdateDoneMsg:
		persist := false
		notifyCmds := []tea.Cmd{m.takeFocusRequest()}
		for _, r := range msg.results {
			// Skip instances that were paused while metadata was being computed
			if r.instance.Status == session.Paused {
				continue
			}
			switch {
			case r.instance.Status == session.Done:
				// Done comes from Linear and outlives whatever the session is doing.
			case r.hook != nil:
				// An explicit hook signal beats the pane-diff heuristic.
				if applyHookStatus(r.instance, r.hook) {
					persist = true
				}
			case r.updated:
				r.instance.SetStatus(session.Running)
			case r.hasPrompt:
				r.instance.TapEnter()
			default:
				r.instance.SetStatus(session.Ready)
			}
			notifyCmds = append(notifyCmds, m.noteHookStatus(r.instance, r.hook))
			if !r.diffComputed {
				continue
			}
			if r.diffStats != nil && r.diffStats.Error != nil {
				if !strings.Contains(r.diffStats.Error.Error(), "base commit SHA not set") {
					log.WarningLog.Printf("could not update diff stats: %v", r.diffStats.Error)
				}
				r.instance.SetDiffStats(nil)
			} else {
				r.instance.SetDiffStats(r.diffStats)
			}
		}
		cmds := notifyCmds
		// Not while a new session is being named: its row would jump under the cursor.
		listMoved := m.naming == nil && m.list.Resort()
		if m.archive.Resort() || listMoved {
			cmds = append(cmds, m.instanceChanged())
		}
		if m.dispatcher != nil {
			cmds = append(cmds, m.drainPending()...)
		}
		if persist {
			if err := m.saveInstances(); err != nil {
				cmds = append(cmds, m.handleError(err))
			}
		}
		cmds = append(cmds, tickUpdateMetadataCmd(m.snapshotActiveInstances(), m.list.GetSelectedInstance()))
		return m, tea.Batch(cmds...)
	case linearPollTickMsg:
		return m, m.runPollCmd()
	case linearPollDoneMsg:
		return m, m.handlePollDone(msg)
	case trustPromptCheckMsg:
		return m, m.handleTrustPromptCheck(msg)
	case sessionArchivedMsg:
		return m, m.handleSessionArchived(msg)
	case resumeDoneMsg:
		return m, m.handleResumeDone(msg)
	case webOpenedMsg:
		return m, m.handleWebOpened(msg)
	case webBrowserMsg:
		return m, m.handleWebBrowser(msg)
	case webStoppedMsg:
		return m, m.handleWebStopped(msg)
	case webReturnedMsg:
		return m, m.handleWebReturned(msg)
	case webPollTickMsg:
		return m, m.runWebPollCmd()
	case webPollDoneMsg:
		return m, m.handleWebPollDone(msg)
	case pauseDoneMsg:
		return m, m.handlePauseDone(msg)
	case resumePromptMsg:
		return m, m.handleResumePrompt(msg)
	case prPollTickMsg:
		return m, m.runPRPollCmd()
	case prPollDoneMsg:
		return m, m.handlePRPollDone(msg)
	case slackPollTickMsg:
		return m, m.runSlackPollCmd()
	case slackPollDoneMsg:
		return m, m.handleSlackPollDone(msg)
	case reviewPollTickMsg:
		return m, m.runReviewPollCmd()
	case reviewPollDoneMsg:
		return m, m.handleReviewPollDone(msg)
	case reviewSentMsg:
		return m, m.handleReviewSent(msg)
	case notifyFlushMsg:
		return m, m.handleNotifyFlush()
	case notifySentMsg:
		return m, m.handleNotifySent(msg)
	case prNewsSentMsg:
		return m, m.handlePRNewsSent(msg)
	case ticketUpdateSentMsg:
		return m, m.handleTicketUpdateSent(msg)
	case outboxSentMsg:
		return m, m.handleOutboxSent(msg)
	case archivedDeletedMsg:
		if msg.err != nil {
			return m, m.handleError(fmt.Errorf("deleting %s: %w", msg.title, msg.err))
		}
		log.InfoLog.Printf("%s: deleted", msg.title)
		return m, nil
	case ticketLookupDoneMsg:
		if msg.err != nil {
			return m, m.handleError(msg.err)
		}
		// One session per ticket, matched by Linear UUID so a ticket that moved teams is
		// found under its old id too: an archived one comes back with its context, an
		// active one is shown.
		if inst, archived := m.findTicketSession(msg.issue); inst != nil {
			moved := refreshTicketDetails([]linear.Issue{msg.issue}, []*session.Instance{inst})
			if archived {
				reopen(inst)
				restore := m.restoreSession(inst, m.resumePrompt(inst.IssueID), "t lookup")
				m.list.SelectInstance(inst)
				var back tea.Cmd
				if m.showArchive {
					back = m.toggleArchive()
				}
				return m, tea.Batch(restore, back, m.instanceChanged())
			}
			log.InfoLog.Printf("%s: t %s: already has this session; selecting it", inst.Title, msg.issue.Identifier)
			cmds := []tea.Cmd{m.instanceChanged()}
			if moved {
				if err := m.saveInstances(); err != nil {
					cmds = append(cmds, m.handleError(err))
				}
			}
			if m.showArchive {
				cmds = append(cmds, m.toggleArchive())
			}
			m.list.SelectInstance(inst)
			return m, tea.Batch(cmds...)
		}
		cmd, err := m.spawnTicket(msg.issue, false)
		if err != nil {
			return m, m.handleError(err)
		}
		return m, tea.Batch(cmd, m.instanceChanged())
	case tea.MouseMsg:
		// A left click on a session in the list selects it. The list is drawn one row
		// below the top of the frame (see render).
		if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft &&
			m.state == stateDefault && msg.X < m.listWidth {
			if idx, ok := m.activeList().ItemAtRow(msg.Y - 1); ok {
				m.activeList().SetSelectedInstance(idx)
				return m, m.instanceChanged()
			}
			return m, nil
		}
		// The wheel scrolls the pane under the pointer: the session list (without
		// changing the selection) or the preview/diff pane. Both start one row below
		// the top of the frame; ticks over the menu and error rows are ignored.
		if msg.Action == tea.MouseActionPress &&
			(msg.Button == tea.MouseButtonWheelDown || msg.Button == tea.MouseButtonWheelUp) &&
			msg.Y >= 1 && msg.Y <= m.contentHeight {
			delta := 1
			if msg.Button == tea.MouseButtonWheelUp {
				delta = -1
			}
			if msg.X < m.listWidth {
				if m.state == stateDefault {
					m.activeList().ScrollBy(delta)
				}
				return m, nil
			}
			selected := m.activeList().GetSelectedInstance()
			if selected == nil || selected.Status == session.Paused {
				return m, nil
			}
			if delta < 0 {
				m.tabbedWindow.ScrollUp()
			} else {
				m.tabbedWindow.ScrollDown()
			}
		}
		return m, nil
	case branchSearchDebounceMsg:
		// Debounce timer fired — check if this is still the current filter version
		if m.textInputOverlay == nil {
			return m, nil
		}
		if msg.version != m.textInputOverlay.BranchFilterVersion() {
			return m, nil // stale, a newer debounce is pending
		}
		return m, m.runBranchSearch(msg.filter, msg.version)
	case branchSearchResultMsg:
		if m.textInputOverlay != nil {
			m.textInputOverlay.SetBranchResults(msg.branches, msg.version)
		}
		return m, nil
	case tea.KeyMsg:
		key, ok := m.translateSS3(msg)
		if !ok {
			return m, nil
		}
		return m.handleKeyPress(key)
	case tea.WindowSizeMsg:
		m.updateHandleWindowSizeEvent(msg)
		m.resizeSeq++
		seq := m.resizeSeq
		return m, tea.Tick(resizeSettle, func(time.Time) tea.Msg { return resizeSessionsMsg{seq: seq} })
	case resizeSessionsMsg:
		if msg.seq != m.resizeSeq {
			return m, nil
		}
		m.resizeSessions()
		// Windows Terminal (through ConPTY) reflows its own copy of the screen on a
		// resize, and bubbletea only rewrites lines it thinks changed, so stale fragments
		// survive. Once the size has settled, clear and repaint everything.
		return m, tea.ClearScreen
	case error:
		// Handle errors from confirmation actions
		return m, m.handleError(msg)
	case instanceChangedMsg:
		// Handle instance changed after confirmation action
		return m, m.instanceChanged()
	case instanceStartedMsg:
		if msg.err != nil {
			log.ErrorLog.Printf("%s: start failed, removed: %v", msg.instance.Title, msg.err)
		} else {
			log.InfoLog.Printf("%s: started (branch %s)", msg.instance.Title, msg.instance.Branch)
		}
		if msg.autoSpawned {
			reviewCmd := m.reviewStarted(msg.instance, msg.err)
			// Ticket sessions must not hijack what the user is looking at: keep the
			// current selection, skip the help overlay, and just dismiss Claude's trust
			// prompt so the triage command gets through.
			if msg.err != nil {
				previous := m.list.GetSelectedInstance()
				m.list.SelectInstance(msg.instance)
				m.list.Kill()
				if previous != nil && previous != msg.instance {
					m.list.SelectInstance(previous)
				}
				return m, tea.Batch(reviewCmd, m.handleError(msg.err), m.instanceChanged())
			}
			if err := m.saveInstances(); err != nil {
				return m, tea.Batch(reviewCmd, m.handleError(err))
			}
			return m, tea.Batch(reviewCmd, tea.WindowSize(), m.instanceChanged(), m.trustPromptCheckCmd(msg.instance, 0))
		}

		// Select the instance that just started (or failed)
		m.list.SelectInstance(msg.instance)

		if msg.err != nil {
			m.list.Kill()
			return m, tea.Batch(m.handleError(msg.err), m.instanceChanged())
		}

		// Save after successful start
		if err := m.saveInstances(); err != nil {
			return m, m.handleError(err)
		}
		if m.autoYes {
			msg.instance.AutoYes = true
		}

		if msg.promptAfterName {
			m.state = statePrompt
			m.menu.SetState(ui.StatePrompt)
			m.textInputOverlay = m.newPromptOverlay()
		} else {
			// If instance has a prompt (set from Shift+N flow), send it now
			if msg.instance.Prompt != "" {
				if err := msg.instance.SendPrompt(msg.instance.Prompt); err != nil {
					log.ErrorLog.Printf("failed to send prompt: %v", err)
				}
				msg.instance.Prompt = ""
			}
			m.menu.SetState(ui.StateDefault)
			m.showHelpScreen(helpStart(msg.instance), nil)
		}

		return m, tea.Batch(tea.WindowSize(), m.instanceChanged())
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *home) handleQuit() (tea.Model, tea.Cmd) {
	if err := m.saveInstances(); err != nil {
		return m, m.handleError(err)
	}
	return m, tea.Quit
}

func (m *home) handleMenuHighlighting(msg tea.KeyMsg) (cmd tea.Cmd, returnEarly bool) {
	// Handle menu highlighting when you press a button. We intercept it here and immediately return to
	// update the ui while re-sending the keypress. Then, on the next call to this, we actually handle the keypress.
	if m.keySent {
		m.keySent = false
		return nil, false
	}
	if m.state == statePrompt || m.state == stateHelp || m.state == stateConfirm || m.state == stateTicket {
		return nil, false
	}
	// If it's in the global keymap, we should try to highlight it.
	name, ok := keys.GlobalKeyStringsMap[msg.String()]
	if !ok {
		return nil, false
	}

	if m.list.GetSelectedInstance() != nil && m.list.GetSelectedInstance().Paused() && name == keys.KeyEnter {
		return nil, false
	}
	if name == keys.KeyShiftDown || name == keys.KeyShiftUp {
		return nil, false
	}

	// Skip the menu highlighting if the key is not in the map or we are using the shift up and down keys.
	// TODO: cleanup: when you press enter on stateNew, we use keys.KeySubmitName. We should unify the keymap.
	if name == keys.KeyEnter && m.state == stateNew {
		name = keys.KeySubmitName
	}
	m.keySent = true
	return tea.Batch(
		func() tea.Msg { return msg },
		m.keydownCallback(name)), true
}

func (m *home) handleKeyPress(msg tea.KeyMsg) (mod tea.Model, cmd tea.Cmd) {
	cmd, returnEarly := m.handleMenuHighlighting(msg)
	if returnEarly {
		return m, cmd
	}

	if m.state == stateHelp {
		return m.handleHelpState(msg)
	}

	if m.state == stateTicket {
		if msg.String() == "ctrl+c" {
			return m, m.closeTicketOverlay()
		}
		// An issue id is a single line, so Enter submits instead of inserting a newline.
		if msg.Type != tea.KeyEnter {
			shouldClose, _ := m.textInputOverlay.HandleKeyPress(msg)
			if !shouldClose {
				return m, nil
			}
			if m.textInputOverlay.IsCanceled() {
				return m, m.closeTicketOverlay()
			}
		}
		identifier := strings.ToUpper(strings.TrimSpace(m.textInputOverlay.GetValue()))
		closeCmd := m.closeTicketOverlay()
		if identifier == "" {
			return m, closeCmd
		}
		// The ticket already has a session: `t` doubles as "go to ticket".
		if inst := m.list.FindByTitle(identifier); inst != nil {
			m.list.SelectInstance(inst)
			cmds := []tea.Cmd{closeCmd, m.instanceChanged()}
			if m.showArchive {
				cmds = append(cmds, m.toggleArchive())
			}
			return m, tea.Batch(cmds...)
		}
		log.InfoLog.Printf("t key: looking up %s", identifier)
		return m, tea.Batch(closeCmd, m.lookupTicketCmd(identifier))
	}

	if m.state == stateNew {
		// Handle quit commands first. Don't handle q because the user might want to type that.
		if msg.String() == "ctrl+c" {
			m.state = stateDefault
			m.promptAfterName = false
			m.discardNaming()
			return m, tea.Sequence(
				tea.WindowSize(),
				func() tea.Msg {
					m.menu.SetState(ui.StateDefault)
					return nil
				},
			)
		}

		instance := m.naming
		if instance == nil {
			m.state = stateDefault
			m.menu.SetState(ui.StateDefault)
			return m, nil
		}
		switch msg.Type {
		// Start the instance (enable previews etc) and go back to the main menu state.
		case tea.KeyEnter:
			if len(instance.Title) == 0 {
				return m, m.handleError(fmt.Errorf("title cannot be empty"))
			}

			// If promptAfterName, show prompt+branch overlay before starting
			if m.promptAfterName {
				m.promptAfterName = false
				m.state = statePrompt
				m.menu.SetState(ui.StatePrompt)
				m.textInputOverlay = m.newPromptOverlay()
				// Trigger initial branch search (no debounce, version 0)
				initialSearch := m.runBranchSearch("", m.textInputOverlay.BranchFilterVersion())
				return m, tea.Batch(tea.WindowSize(), initialSearch)
			}

			log.InfoLog.Printf("%s: creating (n key)", instance.Title)
			// Set Loading status and finalize into the list immediately
			instance.SetStatus(session.Loading)
			m.newInstanceFinalizer()
			m.naming = nil
			m.promptAfterName = false
			m.state = stateDefault
			m.menu.SetState(ui.StateDefault)

			// Return a tea.Cmd that runs instance.Start in the background
			startCmd := func() tea.Msg {
				err := instance.Start(true)
				return instanceStartedMsg{
					instance:        instance,
					err:             err,
					promptAfterName: false,
				}
			}

			return m, tea.Batch(tea.WindowSize(), m.instanceChanged(), startCmd)
		case tea.KeyRunes:
			if runewidth.StringWidth(instance.Title) >= 32 {
				return m, m.handleError(fmt.Errorf("title cannot be longer than 32 characters"))
			}
			if err := instance.SetTitle(instance.Title + string(msg.Runes)); err != nil {
				return m, m.handleError(err)
			}
		case tea.KeyBackspace:
			runes := []rune(instance.Title)
			if len(runes) == 0 {
				return m, nil
			}
			if err := instance.SetTitle(string(runes[:len(runes)-1])); err != nil {
				return m, m.handleError(err)
			}
		case tea.KeySpace:
			if err := instance.SetTitle(instance.Title + " "); err != nil {
				return m, m.handleError(err)
			}
		case tea.KeyEsc:
			m.discardNaming()
			m.state = stateDefault
			m.instanceChanged()

			return m, tea.Sequence(
				tea.WindowSize(),
				func() tea.Msg {
					m.menu.SetState(ui.StateDefault)
					return nil
				},
			)
		default:
		}
		return m, nil
	} else if m.state == statePrompt {
		// Handle cancel via ctrl+c before delegating to the overlay
		if msg.String() == "ctrl+c" {
			return m, m.cancelPromptOverlay()
		}

		// Use the new TextInputOverlay component to handle all key events
		shouldClose, branchFilterChanged := m.textInputOverlay.HandleKeyPress(msg)

		// Check if the form was submitted or canceled
		if shouldClose {
			selected := m.list.GetSelectedInstance()
			if m.naming != nil {
				selected = m.naming
			}
			if selected == nil {
				return m, nil
			}

			if m.textInputOverlay.IsCanceled() {
				return m, m.cancelPromptOverlay()
			}

			if m.textInputOverlay.IsSubmitted() {
				prompt := m.textInputOverlay.GetValue()
				selectedBranch := m.textInputOverlay.GetSelectedBranch()
				selectedProgram := m.textInputOverlay.GetSelectedProgram()

				if !selected.Started() {
					// Shift+N flow: instance not started yet — set branch, start, then send prompt
					if selectedBranch != "" {
						selected.SetSelectedBranch(selectedBranch)
					}
					if selectedProgram != "" {
						selected.Program = selectedProgram
					}
					selected.Prompt = prompt
					// The prompt itself lands in the session's transcript.
					log.InfoLog.Printf("%s: creating (N key; branch %q, program %q, prompt of %d chars)",
						selected.Title, selectedBranch, selected.Program, len(prompt))

					// Finalize into list and start
					selected.SetStatus(session.Loading)
					m.newInstanceFinalizer()
					m.naming = nil
					m.textInputOverlay = nil
					m.state = stateDefault
					m.menu.SetState(ui.StateDefault)

					startCmd := func() tea.Msg {
						err := selected.Start(true)
						return instanceStartedMsg{
							instance:        selected,
							err:             err,
							promptAfterName: false,
							selectedBranch:  selectedBranch,
						}
					}

					return m, tea.Batch(tea.WindowSize(), m.instanceChanged(), startCmd)
				}

				// Regular flow: instance already running, just send prompt
				log.InfoLog.Printf("%s: sending a prompt of %d chars (prompt box)", selected.Title, len(prompt))
				if err := selected.SendPrompt(prompt); err != nil {
					return m, m.handleError(err)
				}
			}

			// Close the overlay and reset state
			m.textInputOverlay = nil
			m.state = stateDefault
			return m, tea.Sequence(
				tea.WindowSize(),
				func() tea.Msg {
					m.menu.SetState(ui.StateDefault)
					m.showHelpScreen(helpStart(selected), nil)
					return nil
				},
			)
		}

		// Schedule a debounced branch search if the filter changed
		if branchFilterChanged {
			filter := m.textInputOverlay.BranchFilter()
			version := m.textInputOverlay.BranchFilterVersion()
			return m, m.scheduleBranchSearch(filter, version)
		}

		return m, nil
	}

	// Handle confirmation state
	if m.state == stateConfirm {
		shouldClose := m.confirmationOverlay.HandleKeyPress(msg)
		if shouldClose {
			m.state = stateDefault
			m.confirmationOverlay = nil
			cmd := m.confirmedCmd
			m.confirmedCmd = nil
			return m, cmd
		}
		return m, nil
	}

	// ctrl+l repaints the whole screen, as in most terminal programs.
	if msg.String() == "ctrl+l" {
		return m, tea.ClearScreen
	}

	if m.showArchive {
		return m.handleArchiveKey(msg)
	}

	// Exit scrolling mode when ESC is pressed and preview pane is in scrolling mode
	// Check if Escape key was pressed and we're not in the diff tab (meaning we're in preview tab)
	// Always check for escape key first to ensure it doesn't get intercepted elsewhere
	if msg.Type == tea.KeyEsc {
		// If in preview tab and in scroll mode, exit scroll mode
		if m.tabbedWindow.IsInPreviewTab() && m.tabbedWindow.IsPreviewInScrollMode() {
			// Use the selected instance from the list
			selected := m.list.GetSelectedInstance()
			err := m.tabbedWindow.ResetPreviewToNormalMode(selected)
			if err != nil {
				return m, m.handleError(err)
			}
			return m, m.instanceChanged()
		}
		// If in terminal tab and in scroll mode, exit scroll mode
		if m.tabbedWindow.IsInTerminalTab() && m.tabbedWindow.IsTerminalInScrollMode() {
			m.tabbedWindow.ResetTerminalToNormalMode()
			return m, m.instanceChanged()
		}
	}

	// Handle quit commands first
	if msg.String() == "ctrl+c" || msg.String() == "q" {
		return m.handleQuit()
	}

	name, ok := keys.GlobalKeyStringsMap[msg.String()]
	if !ok {
		return m, nil
	}

	switch name {
	case keys.KeyHelp:
		return m.showHelpScreen(helpTypeGeneral{}, nil)
	case keys.KeyArchiveView:
		return m, m.toggleArchive()
	case keys.KeyTicket:
		if m.dispatcher == nil {
			return m, nil
		}
		m.state = stateTicket
		m.menu.SetState(ui.StatePrompt)
		m.textInputOverlay = overlay.NewTextInputOverlay("Linear issue id (e.g. TSA-123)", "")
		return m, tea.WindowSize()
	case keys.KeyPrompt:

		// Start a background fetch so branches are up to date by the time the picker opens
		fetchCmd := func() tea.Msg {
			currentDir, _ := os.Getwd()
			git.FetchBranches(currentDir)
			return nil
		}

		instance, err := session.NewInstance(session.InstanceOptions{
			Title:        "",
			Path:         m.workPath(),
			Program:      m.program,
			SetupCommand: m.setupCommand(),
		})
		if err != nil {
			return m, m.handleError(err)
		}

		m.newInstanceFinalizer = m.list.AddInstance(instance)
		m.list.SetSelectedInstance(m.list.NumInstances() - 1)
		m.naming = instance
		m.state = stateNew
		m.menu.SetState(ui.StateNewInstance)
		m.promptAfterName = true

		return m, fetchCmd
	case keys.KeyNew:
		instance, err := session.NewInstance(session.InstanceOptions{
			Title:        "",
			Path:         m.workPath(),
			Program:      m.program,
			SetupCommand: m.setupCommand(),
		})
		if err != nil {
			return m, m.handleError(err)
		}

		m.newInstanceFinalizer = m.list.AddInstance(instance)
		m.list.SetSelectedInstance(m.list.NumInstances() - 1)
		m.naming = instance
		m.state = stateNew
		m.menu.SetState(ui.StateNewInstance)

		return m, nil
	case keys.KeyUp:
		m.list.Up()
		return m, m.instanceChanged()
	case keys.KeyHome:
		m.list.First()
		return m, m.instanceChanged()
	case keys.KeyEnd:
		m.list.Last()
		return m, m.instanceChanged()
	case keys.KeyDown:
		m.list.Down()
		return m, m.instanceChanged()
	case keys.KeyShiftUp:
		m.tabbedWindow.ScrollUp()
		return m, m.instanceChanged()
	case keys.KeyShiftDown:
		m.tabbedWindow.ScrollDown()
		return m, m.instanceChanged()
	case keys.KeyTab:
		m.tabbedWindow.Toggle()
		m.menu.SetActiveTab(m.tabbedWindow.GetActiveTab())
		return m, m.instanceChanged()
	case keys.KeyKill:
		selected := m.list.GetSelectedInstance()
		if selected == nil || selected.Status == session.Loading || selected.Restoring || selected.Pausing {
			return m, nil
		}
		if selected.InWeb {
			return m, m.handleError(errInWeb(selected))
		}

		// Sessions are archived, never deleted from here: the branch, worktree path and
		// Claude conversation are kept so the work can pick up where it left off.
		// Permanent deletion lives in the archive view.
		message := fmt.Sprintf("[!] Archive session '%s'? (context kept; `a` shows the archive)", selected.Title)
		return m, m.confirmThen(message, func() tea.Cmd {
			return tea.Batch(m.archiveSession(selected, "D key", false), m.instanceChanged())
		})
	case keys.KeySubmit:
		selected := m.list.GetSelectedInstance()
		if selected == nil || selected.Status == session.Loading {
			return m, nil
		}

		// Create the push action as a tea.Cmd
		pushAction := func() tea.Msg {
			log.InfoLog.Printf("%s: committing and pushing branch %s (P key)", selected.Title, selected.Branch)
			// Default commit message with timestamp
			commitMsg := fmt.Sprintf("[claudesquad] update from '%s' on %s", selected.Title, time.Now().Format(time.RFC822))
			worktree, err := selected.GetGitWorktree()
			if err != nil {
				return err
			}
			if err = worktree.PushChanges(commitMsg, true); err != nil {
				return err
			}
			log.InfoLog.Printf("%s: pushed branch %s", selected.Title, selected.Branch)
			return nil
		}

		// Show confirmation modal
		message := fmt.Sprintf("[!] Push changes from session '%s'?", selected.Title)
		return m, m.confirmAction(message, pushAction)
	case keys.KeySort:
		m.list.CycleSort()
		if err := m.saveInstances(); err != nil {
			return m, m.handleError(err)
		}
		return m, m.instanceChanged()
	case keys.KeyMoveUp:
		// J/K reorder by hand; an A-Z or Z-A view would undo it on the next tick.
		if m.list.SortMode() != ui.SortDefault {
			return m, nil
		}
		if m.list.MoveUp() {
			if err := m.saveInstances(); err != nil {
				return m, m.handleError(err)
			}
			return m, m.instanceChanged()
		}
		return m, nil
	case keys.KeyMoveDown:
		if m.list.SortMode() != ui.SortDefault {
			return m, nil
		}
		if m.list.MoveDown() {
			if err := m.saveInstances(); err != nil {
				return m, m.handleError(err)
			}
			return m, m.instanceChanged()
		}
		return m, nil
	case keys.KeyWeb:
		return m, m.handleWebKey(m.list.GetSelectedInstance())
	case keys.KeyPause:
		selected := m.list.GetSelectedInstance()
		if selected != nil && selected.InWeb {
			return m, m.handleError(errInWeb(selected))
		}
		if selected == nil || selected.Paused() || selected.Status == session.Loading || selected.Restoring ||
			selected.Pausing {
			return m, nil
		}
		pause := func() tea.Cmd { return tea.Batch(m.pauseInBackground(selected, "p key"), m.instanceChanged()) }
		if selected.Status == session.Running {
			message := fmt.Sprintf("[!] '%s' is working. Pause it anyway? (stops Claude mid-turn)", selected.Title)
			return m, m.confirmThen(message, pause)
		}
		return m, pause()
	case keys.KeyResume:
		selected := m.list.GetSelectedInstance()
		if selected == nil || selected.Restoring || selected.Pausing {
			return m, nil
		}
		if selected.InWeb {
			return m, m.handleWebKey(selected)
		}
		if selected.Status == session.Done {
			// A live session whose ticket is done: back to showing what it is doing.
			log.InfoLog.Printf("%s: reopened (r key on a done session)", selected.Title)
			reopen(selected)
			if err := m.saveInstances(); err != nil {
				return m, m.handleError(err)
			}
			return m, m.instanceChanged()
		}
		if !selected.Paused() {
			return m, nil
		}
		reopen(selected)
		return m, tea.Batch(m.resumeInBackground(selected, "", "r key"), m.instanceChanged())
	case keys.KeyEnter:
		if m.list.NumInstances() == 0 {
			return m, nil
		}
		selected := m.list.GetSelectedInstance()
		if selected != nil && selected.InWeb && m.web != nil && !selected.Pausing && !selected.Restoring {
			return m, m.showInWeb(selected)
		}
		if selected == nil || selected.Paused() || selected.Status == session.Loading || !selected.TmuxAlive() {
			return m, nil
		}
		// Terminal tab: attach to terminal session
		if m.tabbedWindow.IsInTerminalTab() {
			m.showHelpScreen(helpTypeInstanceAttach{}, func() {
				ch, err := m.tabbedWindow.AttachTerminal()
				if err != nil {
					m.handleError(err)
					return
				}
				log.InfoLog.Printf("%s: opened its terminal tab", selected.Title)
				m.attachedTitle = selected.Title
				m.detachWait = ch
			})
			return m, nil
		}
		m.openSession(selected)
		return m, nil
	default:
		return m, nil
	}
}

// openSession attaches the terminal to selected, the session selected in the list.
func (m *home) openSession(selected *session.Instance) {
	// Opening the session is the human touch the update marker waits for.
	selected.NewsAt = time.Time{}
	m.noteReviewOpened(selected)
	// Show help screen before attaching
	m.showHelpScreen(helpTypeInstanceAttach{}, func() {
		ch, err := m.list.Attach()
		if err != nil {
			m.handleError(err)
			return
		}
		// What is typed in there goes into the session's transcript.
		log.InfoLog.Printf("%s: opened", selected.Title)
		m.attachedTitle = selected.Title
		m.detachWait = ch
	})
}

// instanceChanged updates the preview pane, menu, and diff pane based on the selected instance. It returns an error
// Cmd if there was any error.
func (m *home) instanceChanged() tea.Cmd {
	// selected may be nil
	selected := m.activeList().GetSelectedInstance()

	m.tabbedWindow.UpdateDiff(selected)
	m.tabbedWindow.SetInstance(selected)
	// Update menu with current instance
	m.menu.SetInstance(selected)

	// If there's no selected instance, we don't need to update the preview.
	if err := m.tabbedWindow.UpdatePreview(selected); err != nil {
		return m.handleError(err)
	}
	if err := m.tabbedWindow.UpdateTerminal(selected); err != nil {
		return m.handleError(err)
	}
	return nil
}

type keyupMsg struct{}

// keydownCallback clears the menu option highlighting after 500ms.
func (m *home) keydownCallback(name keys.KeyName) tea.Cmd {
	m.menu.Keydown(name)
	return func() tea.Msg {
		select {
		case <-m.ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}

		return keyupMsg{}
	}
}

// hideErrMsg implements tea.Msg and clears the error text from the screen.
type hideErrMsg struct{}

// previewTickMsg implements tea.Msg and triggers a preview update
type previewTickMsg struct{}

type instanceChangedMsg struct{}

// sessionDetachedMsg reports that the user left a session opened with Enter.
type sessionDetachedMsg struct{}

type instanceStartedMsg struct {
	instance        *session.Instance
	err             error
	promptAfterName bool
	selectedBranch  string
	// autoSpawned is true for instances created by the Linear dispatcher (or `t`), which
	// must not steal focus or show the first-start help overlay.
	autoSpawned bool
}

// branchSearchDebounceMsg fires after the debounce interval to trigger a search.
type branchSearchDebounceMsg struct {
	filter  string
	version uint64
}

// branchSearchResultMsg carries search results back to Update.
type branchSearchResultMsg struct {
	branches []string
	version  uint64
}

const branchSearchDebounce = 150 * time.Millisecond

// scheduleBranchSearch returns a debounced tea.Cmd: sleeps, then triggers a search message.
func (m *home) scheduleBranchSearch(filter string, version uint64) tea.Cmd {
	return func() tea.Msg {
		time.Sleep(branchSearchDebounce)
		return branchSearchDebounceMsg{filter: filter, version: version}
	}
}

// runBranchSearch returns a tea.Cmd that performs the git search in the background.
func (m *home) runBranchSearch(filter string, version uint64) tea.Cmd {
	return func() tea.Msg {
		currentDir, _ := os.Getwd()
		branches, err := git.SearchBranches(currentDir, filter)
		if err != nil {
			log.WarningLog.Printf("branch search failed: %v", err)
			return nil
		}
		return branchSearchResultMsg{branches: branches, version: version}
	}
}

// instanceMetaResult holds the results of a single instance's metadata update,
// computed in a background goroutine.
type instanceMetaResult struct {
	instance  *session.Instance
	updated   bool
	hasPrompt bool
	diffStats *git.DiffStats
	// diffComputed is false when this tick skipped the diff; the old stats stay.
	diffComputed bool
	// hook is the Claude Code hook status for ticket instances; nil when none exists.
	hook *status.Status
}

// metadataUpdateDoneMsg is sent when the background metadata update completes.
type metadataUpdateDoneMsg struct {
	results []instanceMetaResult
}

// instanceStartDoneMsg is sent when the background instance start completes.
type instanceStartDoneMsg struct {
	instance *session.Instance
	err      error
}

// runInstanceStartCmd returns a Cmd that performs the expensive instance.Start(true)
// in a background goroutine so the main event loop stays responsive.
func runInstanceStartCmd(instance *session.Instance) tea.Cmd {
	return func() tea.Msg {
		err := instance.Start(true)
		return instanceStartDoneMsg{instance: instance, err: err}
	}
}

// snapshotActiveInstances returns the currently active (started, not paused)
// instances. Called on the main thread so the filtering doesn't race with
// state mutations.
func (m *home) snapshotActiveInstances() []*session.Instance {
	var out []*session.Instance
	for _, inst := range m.list.GetInstances() {
		if inst.Started() && !inst.Paused() && !inst.Pausing {
			out = append(out, inst)
		}
	}
	return out
}

// tickUpdateMetadataCmd returns a self-chaining Cmd that sleeps 500ms, then performs
// expensive metadata I/O (tmux capture, git diff) in parallel background goroutines.
// Because it only re-schedules after completing, overlapping ticks are impossible.
// The active instances slice should be snapshotted on the main thread via
// snapshotActiveInstances() before being passed here.
//
// Only the selected instance gets a full diff (with Content); the rest get a
// lightweight numstat-only summary. This keeps per-instance memory bounded
// since the diff pane only ever renders the selected one.
func tickUpdateMetadataCmd(active []*session.Instance, selected *session.Instance) tea.Cmd {
	return func() tea.Msg {
		time.Sleep(500 * time.Millisecond)

		if len(active) == 0 {
			return metadataUpdateDoneMsg{}
		}

		results := make([]instanceMetaResult, len(active))
		var wg sync.WaitGroup
		for idx, inst := range active {
			wg.Add(1)
			go func(i int, instance *session.Instance) {
				defer wg.Done()
				r := &results[i]
				r.instance = instance
				r.updated, r.hasPrompt = instance.HasUpdated()
				var hookTS int64
				hs, err := status.Read(instance.StatusKey())
				if err != nil {
					log.WarningLog.Printf("could not read hook status for %s: %v", instance.Title, err)
				}
				r.hook = hs
				if hs != nil {
					hookTS = hs.TS
				}
				// Diff stats are the expensive part (git add -N + git diff); refresh them
				// only when the instance may have changed. See session/diff_schedule.go.
				instance.NoteDiffActivity(r.updated, hookTS)
				now := time.Now()
				if instance.DiffDue(now, instance == selected) {
					if instance == selected {
						r.diffStats = instance.ComputeDiff()
					} else {
						r.diffStats = instance.ComputeDiffNumstat()
					}
					r.diffComputed = true
					instance.MarkDiffComputed(now, instance == selected)
				}
			}(idx, inst)
		}
		wg.Wait()

		return metadataUpdateDoneMsg{results: results}
	}
}

// handleError handles all errors which get bubbled up to the app. sets the error message. We return a callback tea.Cmd that returns a hideErrMsg message
// which clears the error message after 3 seconds.
func (m *home) handleError(err error) tea.Cmd {
	log.ErrorLog.Printf("%v", err)
	m.errBox.SetError(err)
	return func() tea.Msg {
		select {
		case <-m.ctx.Done():
		case <-time.After(3 * time.Second):
		}

		return hideErrMsg{}
	}
}

func (m *home) newPromptOverlay() *overlay.TextInputOverlay {
	return overlay.NewTextInputOverlayWithBranchPicker("Enter prompt", "", m.appConfig.GetProfiles())
}

// closeTicketOverlay dismisses the Linear issue id prompt.
func (m *home) closeTicketOverlay() tea.Cmd {
	m.textInputOverlay = nil
	m.state = stateDefault
	return tea.Sequence(
		tea.WindowSize(),
		func() tea.Msg {
			m.menu.SetState(ui.StateDefault)
			return nil
		},
	)
}

// discardNaming removes the unstarted session being named, if any, keeping the
// selection on whatever else was selected.
func (m *home) discardNaming() {
	inst := m.naming
	m.naming = nil
	if inst == nil || inst.Started() {
		return
	}
	previous := m.list.GetSelectedInstance()
	m.list.SelectInstance(inst)
	if m.list.GetSelectedInstance() != inst {
		return
	}
	m.list.Kill()
	if previous != nil && previous != inst {
		m.list.SelectInstance(previous)
	}
}

// cancelPromptOverlay cancels the prompt overlay, cleaning up unstarted instances.
func (m *home) cancelPromptOverlay() tea.Cmd {
	m.discardNaming()
	m.textInputOverlay = nil
	m.state = stateDefault
	return tea.Sequence(
		tea.WindowSize(),
		func() tea.Msg {
			m.menu.SetState(ui.StateDefault)
			return nil
		},
	)
}

// confirmAction shows a confirmation modal and stores the action to execute on confirm
func (m *home) confirmAction(message string, action tea.Cmd) tea.Cmd {
	m.state = stateConfirm

	// Create and show the confirmation overlay using ConfirmationOverlay
	m.confirmationOverlay = overlay.NewConfirmationOverlay(message)
	// Set a fixed width for consistent appearance
	m.confirmationOverlay.SetWidth(50)

	// Set callbacks for confirmation and cancellation
	m.confirmationOverlay.OnConfirm = func() {
		m.state = stateDefault
		// Execute the action if it exists
		if action != nil {
			_ = action()
		}
	}

	m.confirmationOverlay.OnCancel = func() {
		m.state = stateDefault
	}

	return nil
}

// View renders the frame and clips it to the terminal. bubbletea itself drops lines
// from the top of a frame that is too tall, which hides the header and makes the whole
// UI jump with every redraw; clipping here keeps the top in place.
func (m *home) View() string {
	// Every frame starts with the terminal-mode reset, at the top-left where bubbletea
	// begins drawing. It is zero-width and only re-sent when the first line is
	// redrawn, so each full repaint (startup, resize, ctrl+l, after a detach) also
	// repairs modes an attached tmux client left behind.
	return tmux.ResetTerminalModes + clipFrame(m.render(), m.termWidth, m.termHeight)
}

func clipFrame(frame string, width, height int) string {
	if width <= 0 || height <= 0 {
		return frame
	}
	lines := strings.Split(frame, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, width, "")
	}
	return strings.Join(lines, "\n")
}

func (m *home) render() string {
	listWithPadding := lipgloss.NewStyle().PaddingTop(1).Render(m.activeList().String())
	previewWithPadding := lipgloss.NewStyle().PaddingTop(1).Render(m.tabbedWindow.String())
	listAndPreview := lipgloss.JoinHorizontal(lipgloss.Top, listWithPadding, previewWithPadding)

	mainView := lipgloss.JoinVertical(
		lipgloss.Center,
		listAndPreview,
		m.menu.String(),
		m.errBox.String(),
	)

	if m.state == statePrompt || m.state == stateTicket {
		if m.textInputOverlay == nil {
			log.ErrorLog.Printf("text input overlay is nil")
		}
		return overlay.PlaceOverlay(0, 0, m.textInputOverlay.Render(), mainView, true, true)
	} else if m.state == stateHelp {
		if m.textOverlay == nil {
			log.ErrorLog.Printf("text overlay is nil")
		}
		return overlay.PlaceOverlay(0, 0, m.textOverlay.Render(), mainView, true, true)
	} else if m.state == stateConfirm {
		if m.confirmationOverlay == nil {
			log.ErrorLog.Printf("confirmation overlay is nil")
		}
		return overlay.PlaceOverlay(0, 0, m.confirmationOverlay.Render(), mainView, true, true)
	}

	return mainView
}
