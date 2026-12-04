package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"claude-squad/session"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotificationClickTargetsTheFirstSessionListed(t *testing.T) {
	a := &session.Instance{Title: "TSA-1"}
	b := &session.Instance{Title: "TSA-2"}
	_, _, target := notification([]notifyEvent{{inst: a}})
	assert.Equal(t, "TSA-1", target)
	_, _, target = notification([]notifyEvent{{inst: a}, {inst: b, blocked: true}})
	assert.Equal(t, "TSA-2", target, "the one that needs you is listed first")
}

func TestFocusRequestSelectsTheSession(t *testing.T) {
	h := newPollHome(t)
	h.focusRequest = filepath.Join(t.TempDir(), focusRequestName)
	a := ticket("TSA-1", session.Ready, true)
	b := ticket("TSA-450", session.Ready, true)
	h.list.AddInstance(a)
	h.list.AddInstance(b)
	h.list.SelectInstance(a)

	assert.Nil(t, h.takeFocusRequest(), "no request")

	// What the click script writes: UTF-16LE with a byte order mark.
	require.NoError(t, os.WriteFile(h.focusRequest, []byte{0xFF, 0xFE, 't', 0, 's', 0, 'a', 0, '-', 0, '4', 0, '5', 0, '0', 0}, 0o644))
	h.takeFocusRequest()
	assert.Same(t, b, h.list.GetSelectedInstance())
	assert.NoFileExists(t, h.focusRequest, "taken once")

	// One left over from before cs started is dropped.
	h.list.SelectInstance(a)
	require.NoError(t, os.WriteFile(h.focusRequest, []byte("TSA-450"), 0o644))
	old := time.Now().Add(-2 * focusRequestTTL)
	require.NoError(t, os.Chtimes(h.focusRequest, old, old))
	assert.Nil(t, h.takeFocusRequest())
	assert.Same(t, a, h.list.GetSelectedInstance())
	assert.NoFileExists(t, h.focusRequest)
}
