package session

import (
	"claude-squad/status"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A session open in the web UI is paused as far as the terminal side goes (no tmux
// session), but its worktree stays and Claude runs under the web UI server. InWeb
// tells it apart from a plain paused one, which anything may resume or archive.

// Web states, as shown in the list.
const (
	WebWorking  = "working"
	WebNeedsYou = "needs you"
	WebIdle     = "idle"
	WebStopped  = "not running"
)

// Pause ends the tmux session, and Claude with it, which frees its memory. The worktree
// is left as it is, uncommitted work included, so Resume is quick. It returns once Claude
// has let go of the conversation.
func (i *Instance) Pause() error {
	if !i.started {
		return fmt.Errorf("%s has not been started", i.Title)
	}
	if i.Status == Paused {
		return fmt.Errorf("%s is already paused", i.Title)
	}
	// Text typed but not sent would be lost. An unreadable box does not block.
	if hs, err := status.Read(i.StatusKey()); err == nil && hs != nil && hs.AcceptsPrompt() {
		if empty, err := i.InputBoxEmpty(); err == nil && !empty {
			return fmt.Errorf("%s has unsent text in its input box; send or clear it first", i.Title)
		}
	}
	pid := conversationPID(i.ClaudeSessionID)
	if err := i.CloseTmux(); err != nil {
		return err
	}
	i.SetStatus(Paused)
	// Claude drops its session file a little before it exits, so watch the process too.
	for end := time.Now().Add(15 * time.Second); pid != 0 && procArgs(pid) != nil; {
		if time.Now().After(end) {
			return fmt.Errorf("Claude (pid %d) did not exit", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return WaitConversationFree(i.ClaudeSessionID, 15*time.Second)
}

// CloseForWeb frees the conversation for the web UI, with its worktree on disk.
func (i *Instance) CloseForWeb() error {
	if i.gitWorktree == nil {
		return fmt.Errorf("%s has not been started", i.Title)
	}
	if i.Status != Paused {
		return i.Pause()
	}
	if err := i.prepareWorktree(); err != nil {
		return err
	}
	return WaitConversationFree(i.ClaudeSessionID, 15*time.Second)
}

// HasWorktree reports whether the session's worktree is on disk.
func (i *Instance) HasWorktree() bool {
	if i.gitWorktree == nil {
		return false
	}
	valid, err := i.gitWorktree.IsValidWorktree()
	return err == nil && valid
}

// Env is what cs sets for the session's Claude, for its hooks.
func (i *Instance) Env() map[string]string {
	env := map[string]string{status.KeyEnv: i.StatusKey()}
	if i.IsTicket() {
		env[status.IssueIDEnv] = i.IssueID
	}
	return env
}

// AppendedSystemPrompt is the text set with SetAppendedSystemPrompt.
func AppendedSystemPrompt() string { return appendedSystemPrompt }

// WaitConversationFree waits until no Claude Code process has the conversation open:
// two of them writing to one transcript lose messages.
func WaitConversationFree(sessionID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		pid := conversationPID(sessionID)
		if pid == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the conversation is still open in another Claude (pid %d)", pid)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// conversationPID finds the running Claude Code process that has the conversation open,
// 0 if none. Claude Code keeps sessions/<pid>.json for each of its processes; the command
// line covers the moments when that file is not there yet or already gone.
func conversationPID(sessionID string) int {
	if sessionID == "" {
		return 0
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return 0
		}
		dir = filepath.Join(home, ".claude")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "sessions", "*.json"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s struct {
			PID       int    `json:"pid"`
			SessionID string `json:"sessionId"`
			ProcStart string `json:"procStart"`
		}
		if json.Unmarshal(data, &s) != nil || s.SessionID != sessionID {
			continue
		}
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(s.PID) + "/stat")
		if err != nil {
			continue
		}
		// The start time tells it from a later process with the same pid.
		text := string(stat)
		fields := strings.Fields(text[strings.LastIndex(text, ")")+1:])
		if s.ProcStart == "" || len(fields) > 19 && fields[19] == s.ProcStart {
			return s.PID
		}
	}
	procs, _ := filepath.Glob("/proc/[0-9]*")
	for _, p := range procs {
		pid, _ := strconv.Atoi(filepath.Base(p))
		args := procArgs(pid)
		if len(args) == 0 {
			continue
		}
		if exe := filepath.Base(args[0]); (exe == "claude" || exe == "node") && slices.Contains(args, sessionID) {
			return pid
		}
	}
	return 0
}

// procArgs is a process's command line, nil once it has exited (or without /proc).
func procArgs(pid int) []string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
}
