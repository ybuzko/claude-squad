package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadReviewUse(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir, err := ClaudeProjectDir("/w/a")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	said := func(text string) string {
		return `{"type":"assistant","message":{"content":[{"type":"text","text":"` + text + `"}]}}`
	}
	wrote := func(text string) string {
		return `{"type":"user","origin":{"kind":"human"},"message":{"content":"` + text + `"}}`
	}
	lines := []string{
		wrote("triage this"),
		wrote("Use the skill to review o/pull/1, for TSA-1"),
		`{"type":"user","isMeta":true,"message":{"content":[{"type":"text","text":"Base directory"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"verdict: needs"}]}}`,
		`{"type":"user","isCompactSummary":true,"message":{"content":"This session is being continued"}}`,
		`{"type":"user","origin":{"kind":"task-notification"},"message":{"content":"<task-notification>"}}`,
		said(`**1. Verdict: Needs changes.** The PR is open`),
		`{"type":"user","message":{"content":[{"type":"text","text":"Use the skill to  review o/pull/12 for TSA-1"}]}}`,
		said(`**1. Verdict:** *Looks right*`),
		said(`I checked the verdict again; it needs nothing`),
		wrote("thanks"),
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "id.jsonl"), []byte(strings.Join(lines, "\n")), 0o644))
	uses, err := ReadReviewUse("/w/a", "id", "Use the skill to review ", []string{"o/pull/1", "o/pull/12", "o/pull/2"})
	require.NoError(t, err)
	assert.Equal(t, map[string]ReviewUse{
		"o/pull/1":  {Found: true, NeedsChanges: true},
		"o/pull/12": {Found: true, Wrote: true},
		"o/pull/2":  {Wrote: true},
	}, uses)
}
