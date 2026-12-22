package keys

import (
	"github.com/charmbracelet/bubbles/key"
)

type KeyName int

const (
	KeyUp KeyName = iota
	KeyDown
	KeyEnter
	KeyNew
	KeyKill
	KeyQuit
	KeyReview
	KeyPush
	KeySubmit
	// KeyPause stops a session (worktree removed, Claude stopped) until `r` or a
	// ticket update resumes it.
	KeyPause

	KeyTab        // Tab is a special keybinding for switching between panes.
	KeySubmitName // SubmitName is a special keybinding for submitting the name of a new instance.

	KeyResume
	KeyPrompt // New key for entering a prompt
	KeyHelp   // Key for showing help screen

	// Diff keybindings
	KeyShiftUp
	KeyShiftDown

	// Reorder keybindings
	KeyMoveUp
	KeyMoveDown

	// KeyTicket starts a session for a Linear ticket by id (Linear mode only).
	KeyTicket
	// KeyArchiveView toggles the archive of sessions.
	KeyArchiveView
	// KeyHome and KeyEnd jump to the first and last session in the list.
	KeyHome
	KeyEnd
	// KeySort cycles the session order: default, A-Z, Z-A.
	KeySort
	// KeyWeb moves a session to the web UI, or back.
	KeyWeb

	// Menu-only labels for keys whose meaning changes with context. They share a key
	// with an entry above and are not in GlobalKeyStringsMap.
	KeyRestore       // r in the archive
	KeyDeleteForever // D in the archive
	KeyArchiveBack   // a in the archive
	KeyWebBack       // w on a session in the web UI
	KeyWebOpen       // enter on a session in the web UI
)

// GlobalKeyStringsMap is a global, immutable map string to keybinding.
var GlobalKeyStringsMap = map[string]KeyName{
	"up":         KeyUp,
	"k":          KeyUp,
	"down":       KeyDown,
	"j":          KeyDown,
	"shift+up":   KeyShiftUp,
	"shift+down": KeyShiftDown,
	"J":          KeyMoveDown,
	"K":          KeyMoveUp,
	"N":          KeyPrompt,
	"enter":      KeyEnter,
	"o":          KeyEnter,
	"n":          KeyNew,
	"D":          KeyKill,
	"q":          KeyQuit,
	"tab":        KeyTab,
	"r":          KeyResume,
	"p":          KeyPause,
	"P":          KeySubmit,
	"?":          KeyHelp,
	"t":          KeyTicket,
	"a":          KeyArchiveView,
	"home":       KeyHome,
	"end":        KeyEnd,
	"s":          KeySort,
	"w":          KeyWeb,
}

// GlobalkeyBindings is a global, immutable map of KeyName tot keybinding.
var GlobalkeyBindings = map[KeyName]key.Binding{
	KeyUp: key.NewBinding(
		key.WithKeys("up", "k"),
		key.WithHelp("↑/k", "up"),
	),
	KeyDown: key.NewBinding(
		key.WithKeys("down", "j"),
		key.WithHelp("↓/j", "down"),
	),
	KeyShiftUp: key.NewBinding(
		key.WithKeys("shift+up"),
		key.WithHelp("shift+↑", "scroll"),
	),
	KeyShiftDown: key.NewBinding(
		key.WithKeys("shift+down"),
		key.WithHelp("shift+↓", "scroll"),
	),
	KeyEnter: key.NewBinding(
		key.WithKeys("enter", "o"),
		key.WithHelp("↵/o", "open"),
	),
	KeyNew: key.NewBinding(
		key.WithKeys("n"),
		key.WithHelp("n", "new"),
	),
	// KeyKill archives the selected session (see KeyDeleteForever for the archive view).
	KeyKill: key.NewBinding(
		key.WithKeys("D"),
		key.WithHelp("D", "archive"),
	),
	KeyHelp: key.NewBinding(
		key.WithKeys("?"),
		key.WithHelp("?", "help"),
	),
	KeyQuit: key.NewBinding(
		key.WithKeys("q"),
		key.WithHelp("q", "quit"),
	),
	KeySubmit: key.NewBinding(
		key.WithKeys("P"),
		key.WithHelp("P", "push branch"),
	),
	KeyPause: key.NewBinding(
		key.WithKeys("p"),
		key.WithHelp("p", "pause"),
	),
	KeyPrompt: key.NewBinding(
		key.WithKeys("N"),
		key.WithHelp("N", "new with prompt"),
	),
	KeyTab: key.NewBinding(
		key.WithKeys("tab"),
		key.WithHelp("tab", "switch tab"),
	),
	KeyResume: key.NewBinding(
		key.WithKeys("r"),
		key.WithHelp("r", "resume"),
	),

	KeyMoveUp: key.NewBinding(
		key.WithKeys("K"),
		key.WithHelp("K", "move up"),
	),
	KeyMoveDown: key.NewBinding(
		key.WithKeys("J"),
		key.WithHelp("J", "move down"),
	),
	KeyTicket: key.NewBinding(
		key.WithKeys("t"),
		key.WithHelp("t", "new ticket"),
	),
	KeyHome: key.NewBinding(
		key.WithKeys("home"),
		key.WithHelp("home", "first"),
	),
	KeyEnd: key.NewBinding(
		key.WithKeys("end"),
		key.WithHelp("end", "last"),
	),
	KeySort: key.NewBinding(
		key.WithKeys("s"),
		key.WithHelp("s", "sort"),
	),
	KeyWeb: key.NewBinding(
		key.WithKeys("w"),
		key.WithHelp("w", "web"),
	),
	KeyWebBack: key.NewBinding(
		key.WithKeys("w"),
		key.WithHelp("w", "back from web"),
	),
	KeyWebOpen: key.NewBinding(
		key.WithKeys("enter", "o"),
		key.WithHelp("↵/o", "open browser"),
	),
	KeyArchiveView: key.NewBinding(
		key.WithKeys("a"),
		key.WithHelp("a", "archived"),
	),
	KeyRestore: key.NewBinding(
		key.WithKeys("r"),
		key.WithHelp("r", "restore"),
	),
	KeyDeleteForever: key.NewBinding(
		key.WithKeys("D"),
		key.WithHelp("D", "delete forever"),
	),
	KeyArchiveBack: key.NewBinding(
		key.WithKeys("a", "esc"),
		key.WithHelp("a/esc", "back"),
	),

	// -- Special keybindings --

	KeySubmitName: key.NewBinding(
		key.WithKeys("enter"),
		key.WithHelp("enter", "submit name"),
	),
}
