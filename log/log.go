package log

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	WarningLog *log.Logger
	InfoLog    *log.Logger
	ErrorLog   *log.Logger
)

// The log records everything cs does to sessions and tickets, and why: who or what
// triggered each create, archive, restore, pause, resume, delete, push and message. What
// the agents do inside a session is in Claude Code's own transcript, not here.
//
// It is kept forever: one file per month under ~/.claude-squad/logs (cs-2026-12.log,
// ...), never rotated away or deleted by cs. Every cs process (the TUI, the daemon,
// cs send, cs resume, cs reset) appends to the same file.
var logDir = defaultLogDir()

func defaultLogDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "claude-squad-logs")
	}
	return filepath.Join(home, ".claude-squad", "logs")
}

// Dir is where the monthly log files live.
func Dir() string { return logDir }

// FileFor is the log file that lines written at t go to.
func FileFor(t time.Time) string {
	return filepath.Join(logDir, "cs-"+t.Format("2006-01")+".log")
}

// monthlyFile appends each line to the current month's file. The file is opened for
// every write, so a month change, another cs process appending, or the file being
// moved aside never loses a line or sends it to a stale file.
type monthlyFile struct {
	mu  sync.Mutex
	now func() time.Time
}

func (w *monthlyFile) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(FileFor(w.now()), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	n, err := f.Write(p)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// InitializeForTest logs into a fresh temporary directory, so tests never write into
// the log of a cs that is running on the same machine.
func InitializeForTest() {
	if dir, err := os.MkdirTemp("", "claudesquad-test-"); err == nil {
		logDir = dir
	}
	Initialize(false)
}

// Initialize sets up logging; call it once at the start of the program.
func Initialize(daemon bool) {
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		panic(fmt.Sprintf("could not create log directory: %s", err))
	}
	w := &monthlyFile{now: time.Now}

	// Set log format to include timestamp and file/line number
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	fmtS := "%s"
	if daemon {
		fmtS = "[DAEMON] %s"
	}
	InfoLog = log.New(w, fmt.Sprintf(fmtS, "INFO:"), log.Ldate|log.Ltime|log.Lshortfile)
	WarningLog = log.New(w, fmt.Sprintf(fmtS, "WARNING:"), log.Ldate|log.Ltime|log.Lshortfile)
	ErrorLog = log.New(w, fmt.Sprintf(fmtS, "ERROR:"), log.Ldate|log.Ltime|log.Lshortfile)
}

// Close is kept for callers that defer it; there is no open file to close.
func Close() {}

// Every is used to log at most once every timeout duration.
type Every struct {
	timeout time.Duration
	timer   *time.Timer
}

func NewEvery(timeout time.Duration) *Every {
	return &Every{timeout: timeout}
}

// ShouldLog returns true if the timeout has passed since the last log.
func (e *Every) ShouldLog() bool {
	if e.timer == nil {
		e.timer = time.NewTimer(e.timeout)
		e.timer.Reset(e.timeout)
		return true
	}

	select {
	case <-e.timer.C:
		e.timer.Reset(e.timeout)
		return true
	default:
		return false
	}
}
