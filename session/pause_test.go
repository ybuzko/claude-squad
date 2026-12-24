package session

import (
	"claude-squad/cmd/cmd_test"
	"claude-squad/session/git"
	"claude-squad/session/tmux"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type brokenPtyFactory struct{}

func (brokenPtyFactory) Start(*exec.Cmd) (*os.File, error) { return nil, errors.New("no pty") }
func (brokenPtyFactory) Close()                            {}

func TestPauseKeepsUnfinishedWorkAndArchivingCommitsIt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for _, who := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+who+"_NAME", "t")
		t.Setenv("GIT_"+who+"_EMAIL", "t@example.com")
	}
	repo, wt := t.TempDir(), filepath.Join(t.TempDir(), "wt")
	run := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored\n"), 0o600))
	run("add", ".")
	run("commit", "-q", "-m", "one")
	run("worktree", "add", "-q", "-b", "work", wt)

	alive := true
	mock := cmd_test.MockCmdExec{RunFunc: func(cmd *exec.Cmd) error {
		if strings.Contains(cmd.String(), "kill-session") {
			alive = false
		}
		if strings.Contains(cmd.String(), "has-session") && !alive {
			return errors.New("no session")
		}
		return nil
	}}
	inst := &Instance{Title: "s1", Status: Ready, started: true, Program: "claude",
		gitWorktree: git.NewGitWorktreeFromStorage(repo, wt, "s1", "work", run("rev-parse", "HEAD"), false),
		tmuxSession: tmux.NewTmuxSessionWithDeps("s1", "claude", brokenPtyFactory{}, mock)}
	for _, f := range []string{"unfinished", "ignored"} {
		require.NoError(t, os.WriteFile(filepath.Join(wt, f), []byte("x"), 0o600))
	}

	require.NoError(t, inst.Pause())
	assert.True(t, inst.Paused())
	assert.False(t, alive, "Claude is stopped")
	assert.FileExists(t, filepath.Join(wt, "unfinished"))
	assert.FileExists(t, filepath.Join(wt, "ignored"))
	assert.Equal(t, "one", run("log", "-1", "--format=%s", "work"), "nothing is committed")

	// A resume that fails must not take the work with it.
	require.Error(t, inst.Resume())
	assert.True(t, inst.Paused())
	assert.FileExists(t, filepath.Join(wt, "unfinished"))
	run("rev-parse", "--verify", "work")

	// Archiving a paused session still commits and removes.
	require.NoError(t, inst.Stop())
	assert.NoDirExists(t, wt)
	assert.Contains(t, run("log", "-1", "--format=%s", "work"), "[claudesquad] update")
	assert.Equal(t, "x", run("show", "work:unfinished"))
}
