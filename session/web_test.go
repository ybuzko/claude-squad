package session

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConversationIsBusyWhileAClaudeHasItOpen(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sessions"), 0o755))
	require.NoError(t, WaitConversationFree("conv-1", 0))

	// By session file.
	file := filepath.Join(dir, "sessions", "1.json")
	write := func(start string) {
		require.NoError(t, os.WriteFile(file, []byte(fmt.Sprintf(`{"pid":%d,"sessionId":"conv-1","procStart":%q}`, os.Getpid(), start)), 0o600))
	}
	write("")
	assert.Equal(t, os.Getpid(), conversationPID("conv-1"))
	assert.Zero(t, conversationPID("conv-2"))
	write("1")
	assert.Zero(t, conversationPID("conv-1"), "another process reuses the pid")

	// By command line: Claude removes its file shortly before it exits.
	claude := filepath.Join(dir, "claude")
	require.NoError(t, os.Symlink("/bin/sh", claude))
	cmd := exec.Command(claude, "-c", "sleep 0.6; :", "--resume", "conv-9")
	require.NoError(t, cmd.Start())
	go func() { _ = cmd.Wait() }()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, cmd.Process.Pid, conversationPID("conv-9"))
	assert.Error(t, WaitConversationFree("conv-9", 0))
	assert.NoError(t, WaitConversationFree("conv-9", 5*time.Second))
}

func TestInWebIsSaved(t *testing.T) {
	inst := &Instance{Title: "TSA-1", Status: Paused, InWeb: true}
	data, err := json.Marshal(inst.ToInstanceData())
	require.NoError(t, err)
	assert.Contains(t, string(data), `"in_web":true`)
}
