package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDiffScheduleIdleInstanceNeverRefreshes(t *testing.T) {
	i := &Instance{}
	t0 := time.Unix(1_000_000, 0)
	assert.True(t, i.DiffDue(t0, false), "never computed")
	i.NoteDiffActivity(false, 100)
	i.MarkDiffComputed(t0, false)

	for _, d := range []time.Duration{time.Second, DiffMinInterval, time.Minute, 24 * time.Hour} {
		i.NoteDiffActivity(false, 100)
		assert.False(t, i.DiffDue(t0.Add(d), false), "idle at %v", d)
	}
}

func TestDiffScheduleHookActivityRefreshesAtMostEveryMinInterval(t *testing.T) {
	i := &Instance{}
	t0 := time.Unix(1_000_000, 0)
	i.NoteDiffActivity(false, 100)
	i.MarkDiffComputed(t0, false)

	i.NoteDiffActivity(false, 101)
	assert.False(t, i.DiffDue(t0.Add(2*time.Second), false), "too soon")
	// The activity is kept until the gap has passed, so the last edit is never missed.
	i.NoteDiffActivity(false, 101)
	assert.True(t, i.DiffDue(t0.Add(DiffMinInterval), false))

	i.MarkDiffComputed(t0.Add(DiffMinInterval), false)
	i.NoteDiffActivity(false, 101)
	assert.False(t, i.DiffDue(t0.Add(time.Hour), false), "activity was consumed")
}

func TestDiffScheduleHookedInstanceIgnoresPaneChanges(t *testing.T) {
	i := &Instance{}
	t0 := time.Unix(1_000_000, 0)
	i.NoteDiffActivity(false, 100)
	i.MarkDiffComputed(t0, false)

	i.NoteDiffActivity(true, 100)
	assert.False(t, i.DiffDue(t0.Add(time.Hour), false), "spinner output is not a file change")
}

func TestDiffScheduleProgramWithoutHooksUsesPaneChanges(t *testing.T) {
	i := &Instance{}
	t0 := time.Unix(1_000_000, 0)
	i.MarkDiffComputed(t0, false)

	i.NoteDiffActivity(false, 0)
	assert.False(t, i.DiffDue(t0.Add(time.Hour), false), "no activity")
	i.NoteDiffActivity(true, 0)
	assert.True(t, i.DiffDue(t0.Add(time.Hour), false))
}

func TestDiffScheduleSelectedInstance(t *testing.T) {
	i := &Instance{}
	t0 := time.Unix(1_000_000, 0)
	i.NoteDiffActivity(false, 100)
	i.MarkDiffComputed(t0, false)

	assert.True(t, i.DiffDue(t0.Add(time.Second), true), "newly selected: needs full content now")
	i.MarkDiffComputed(t0.Add(time.Second), true)

	i.NoteDiffActivity(false, 100)
	assert.False(t, i.DiffDue(t0.Add(time.Hour), true), "selected but idle: content is still current")
	i.NoteDiffActivity(false, 101)
	assert.True(t, i.DiffDue(t0.Add(time.Second+DiffMinInterval), true))
}
