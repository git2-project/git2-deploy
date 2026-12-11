package backup_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/git2-project/git2-deploy/internal/backup"
)

// fakeClock jumps to the end of every wait at once. After stop it never
// fires again, so Run can only return through ctx.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waits   int
	stopped bool
	// early makes the next wait end this much before its time, as when
	// the wall clock is set back while the scheduler sleeps.
	early time.Duration
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return nil
	}
	c.waits++
	c.now = c.now.Add(d - c.early)
	c.early = 0
	ch := make(chan time.Time, 1)
	ch <- c.now
	return ch
}

func (c *fakeClock) advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }
func (c *fakeClock) stop()                   { c.mu.Lock(); c.stopped = true; c.mu.Unlock() }

// run drives a Scheduler until job has run n times (or the clock has waited
// maxWaits times) and returns when each run started.
func run(t *testing.T, schedule string, start time.Time, n, maxWaits int, job func(c *fakeClock) error) []time.Time {
	t.Helper()
	return runOn(t, &fakeClock{now: start}, schedule, n, maxWaits, job)
}

func runOn(t *testing.T, clock *fakeClock, schedule string, n, maxWaits int, job func(c *fakeClock) error) []time.Time {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var runs []time.Time
	s := &backup.Scheduler{
		Schedule: func() string {
			if clock.waits >= maxWaits {
				clock.stop()
				cancel()
			}
			return schedule
		},
		Job: func(context.Context) error {
			runs = append(runs, clock.Now())
			if len(runs) == n {
				clock.stop()
				cancel()
			}
			return job(clock)
		},
		Now: clock.Now, After: clock.After,
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	return runs
}

func at(day, hour, min int) time.Time { return time.Date(2026, 12, day, hour, min, 0, 0, time.UTC) }

func TestNightlyRuns(t *testing.T) {
	runs := run(t, backup.DefaultSchedule, at(8, 15, 30), 3, 100, func(*fakeClock) error { return nil })
	want := []time.Time{at(9, 2, 0), at(10, 2, 0), at(11, 2, 0)}
	if len(runs) != len(want) {
		t.Fatalf("runs = %v, want %v", runs, want)
	}
	for i := range want {
		if !runs[i].Equal(want[i]) {
			t.Errorf("run %d at %v, want %v", i, runs[i], want[i])
		}
	}
}

// One snapshot at a time: a run that outlasts the next scheduled time does
// not overlap with it, and the times it covered are skipped, not queued.
func TestLongRunSkipsMissedTimes(t *testing.T) {
	runs := run(t, "0 * * * *", at(8, 0, 30), 2, 100, func(c *fakeClock) error {
		c.advance(150 * time.Minute) // covers 02:00 and 03:00
		return nil
	})
	if len(runs) != 2 || !runs[0].Equal(at(8, 1, 0)) || !runs[1].Equal(at(8, 4, 0)) {
		t.Errorf("runs = %v, want 01:00 then 04:00", runs)
	}
}

// A wait that ends early (the clock was set back) runs nothing; the
// scheduler waits again for the scheduled time.
func TestEarlyWakeWaitsAgain(t *testing.T) {
	clock := &fakeClock{now: at(8, 15, 0), early: time.Hour}
	runs := runOn(t, clock, backup.DefaultSchedule, 1, 100, func(*fakeClock) error { return nil })
	if len(runs) != 1 || !runs[0].Equal(at(9, 2, 0)) {
		t.Errorf("runs = %v, want one at 02:00", runs)
	}
}

func TestFailedRunKeepsSchedule(t *testing.T) {
	runs := run(t, backup.DefaultSchedule, at(8, 15, 0), 2, 100, func(*fakeClock) error { return errors.New("bucket unreachable") })
	if len(runs) != 2 {
		t.Errorf("runs = %v, want two despite the failures", runs)
	}
}

func TestEmptyOrBadScheduleNeverRuns(t *testing.T) {
	for _, s := range []string{"", "not cron", "TZ=UTC 0 2 * * *", "0 0 31 2 *"} {
		runs := run(t, s, at(8, 1, 59), 1, 5, func(*fakeClock) error { return nil })
		if len(runs) != 0 {
			t.Errorf("schedule %q ran at %v", s, runs)
		}
	}
}

// The schedule is UTC whatever the server's zone: robfig/cron would
// otherwise read it in time.Local.
func TestScheduleIsUTC(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("UTC+3", 3*3600)
	defer func() { time.Local = saved }()
	s, err := backup.ParseSchedule(backup.DefaultSchedule)
	if err != nil {
		t.Fatal(err)
	}
	// A caller passing a local time still gets 02:00 UTC.
	if got := s.Next(at(8, 15, 0).In(time.Local)); !got.Equal(at(9, 2, 0)) {
		t.Errorf("next = %v, want 02:00 UTC", got)
	}
}
