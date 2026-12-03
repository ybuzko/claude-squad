package ui

import (
	"claude-squad/session"
	"testing"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/stretchr/testify/assert"
)

func titledList(linear bool, titles ...string) (*List, []*session.Instance) {
	sp := spinner.New()
	l := NewList(&sp, false)
	l.SetLinearMode(linear)
	var items []*session.Instance
	for _, title := range titles {
		inst := &session.Instance{Title: title, Status: session.Ready}
		items = append(items, inst)
		l.AddInstance(inst)
	}
	return l, items
}

func titles(items []*session.Instance) []string {
	var out []string
	for _, inst := range items {
		out = append(out, inst.Title)
	}
	return out
}

func TestNaturalLessComparesNumbersByValue(t *testing.T) {
	assert.True(t, naturalLess("TSA-99", "TSA-100"))
	assert.False(t, naturalLess("TSA-100", "TSA-99"))
	assert.True(t, naturalLess("tsa-5", "TSA-6"), "case-insensitive")
	assert.True(t, naturalLess("Aritzia tracker", "TSA-1"))
	assert.True(t, naturalLess("TSA-1", "TSA-1b"))
	assert.False(t, naturalLess("TSA-7", "TSA-007"))
	assert.False(t, naturalLess("TSA-007", "TSA-7"))
}

func TestCycleSortGoesAZThenZAThenBack(t *testing.T) {
	l, items := titledList(false, "TSA-420", "bombardier", "TSA-99", "TSA-100")
	l.SelectInstance(items[2])

	assert.Equal(t, SortAZ, l.CycleSort())
	assert.Equal(t, []string{"bombardier", "TSA-99", "TSA-100", "TSA-420"}, titles(l.GetInstances()))
	assert.Same(t, items[2], l.GetSelectedInstance(), "selection follows the session")
	assert.Contains(t, l.String(), "(A-Z)")

	assert.Equal(t, SortZA, l.CycleSort())
	assert.Equal(t, []string{"TSA-420", "TSA-100", "TSA-99", "bombardier"}, titles(l.GetInstances()))
	assert.Contains(t, l.String(), "(Z-A)")

	assert.Equal(t, SortDefault, l.CycleSort())
	assert.Equal(t, []string{"TSA-420", "bombardier", "TSA-99", "TSA-100"}, titles(l.GetInstances()),
		"the hand-made order comes back")
	assert.Same(t, items[2], l.GetSelectedInstance())
	assert.NotContains(t, l.String(), "(A-Z)")
}

func TestSavedOrderKeepsHandMadeOrderWhileSortedAndPlacesNewSessions(t *testing.T) {
	l, _ := titledList(false, "c", "a", "b")
	l.CycleSort()
	l.AddInstance(&session.Instance{Title: "aa", Status: session.Ready})
	assert.Equal(t, []string{"c", "a", "b", "aa"}, titles(l.SavedOrder()))

	assert.True(t, l.Resort(), "the new session is sorted in")
	assert.Equal(t, []string{"a", "aa", "b", "c"}, titles(l.GetInstances()))

	l.CycleSort() // Z-A
	l.CycleSort() // back to default
	assert.Equal(t, []string{"c", "a", "b", "aa"}, titles(l.GetInstances()))
	assert.Equal(t, titles(l.GetInstances()), titles(l.SavedOrder()))
}

func TestDefaultSortInLinearModeIsUrgency(t *testing.T) {
	l, items := titledList(true, "TSA-2", "TSA-1")
	items[0].Status = session.Paused
	l.CycleSort() // A-Z
	assert.Equal(t, []string{"TSA-1", "TSA-2"}, titles(l.GetInstances()))
	items[0].Status = session.Running
	assert.False(t, l.Resort(), "A-Z ignores status")

	l.CycleSort() // Z-A
	l.CycleSort() // default: urgency, the working one first
	assert.Equal(t, []string{"TSA-2", "TSA-1"}, titles(l.GetInstances()))
	items[0].Status = session.Paused
	assert.True(t, l.Resort())
	assert.Equal(t, []string{"TSA-1", "TSA-2"}, titles(l.GetInstances()))
}
