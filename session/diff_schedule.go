package session

import "time"

// Diff stats cost a `git add -N .` plus a `git diff` in the worktree. Both stat every
// tracked file (~74k in backend), so refreshing every worktree on a timer kept millions
// of inodes and dentries hot in the kernel: a full CPU of git, and enough unmovable
// slab that WSL could no longer allocate the 512 KB vsock rings it needs to talk to
// Windows. In a Claude session only Claude changes the worktree, and every tool call,
// prompt and stop rewrites its hook status file, so a diff is refreshed only after the
// status file changed. Nothing is refreshed on a timer.
const (
	// DiffMinInterval is the shortest gap between two diff refreshes of one instance;
	// activity inside it is kept and picked up once the gap has passed.
	DiffMinInterval = 5 * time.Second
)

// diffSchedule tracks when an instance's diff stats were last computed and whether
// anything happened since. Only the metadata tick's goroutine for this instance
// touches it, and ticks never overlap.
type diffSchedule struct {
	last     time.Time
	lastFull bool
	activity bool
	hookTS   int64
	// hooked is true once the instance has a hook status file. From then on only the
	// hook drives refreshes; pane changes are ignored.
	hooked bool
}

// NoteDiffActivity records signs that the instance may have changed files since the
// last refresh: its Claude Code hook status was rewritten (hookTS is the status file's
// timestamp, 0 when there is none), or, for a program without hooks, its pane output
// changed.
func (i *Instance) NoteDiffActivity(paneChanged bool, hookTS int64) {
	s := &i.diffSched
	if hookTS != 0 {
		s.hooked = true
		if hookTS != s.hookTS {
			s.hookTS = hookTS
			s.activity = true
		}
		return
	}
	if paneChanged && !s.hooked {
		s.activity = true
	}
}

// DiffDue reports whether the diff stats should be recomputed now: on the first tick,
// when the instance becomes selected without full content (the diff pane needs it),
// and after activity, at most every DiffMinInterval.
func (i *Instance) DiffDue(now time.Time, selected bool) bool {
	s := &i.diffSched
	if s.last.IsZero() || (selected && !s.lastFull) {
		return true
	}
	return s.activity && now.Sub(s.last) >= DiffMinInterval
}

// MarkDiffComputed records a refresh; full is true for a diff with content (selected).
func (i *Instance) MarkDiffComputed(now time.Time, full bool) {
	i.diffSched = diffSchedule{last: now, lastFull: full, hookTS: i.diffSched.hookTS, hooked: i.diffSched.hooked}
}
