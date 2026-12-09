package backup

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// cronFields is the standard five-field cron (minute hour day month
// weekday), without @daily-style descriptors, as backup.v1 documents it.
var cronFields = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ParseSchedule parses a five-field cron expression evaluated in UTC. An
// empty string is a nil schedule: scheduled snapshots are off.
func ParseSchedule(expr string) (cron.Schedule, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, nil
	}
	// robfig/cron reads a "TZ=" or "CRON_TZ=" prefix whatever the parser
	// options; the schedule is UTC by contract, so a zone is refused.
	if strings.HasPrefix(expr, "TZ=") || strings.HasPrefix(expr, "CRON_TZ=") {
		return nil, fmt.Errorf("backup schedule %q: no time zone, the schedule is always UTC", expr)
	}
	s, err := cronFields.Parse(expr)
	if err != nil {
		return nil, fmt.Errorf("backup schedule %q is not a five-field cron expression: %w", expr, err)
	}
	// Without a zone prefix robfig/cron evaluates in time.Local, the
	// server's zone: pin it to UTC.
	if spec, ok := s.(*cron.SpecSchedule); ok {
		spec.Location = time.UTC
	}
	// A date that never comes ("0 0 31 2 *") has a zero Next: the
	// scheduler would read that as "now" and run back to back.
	if s.Next(time.Now().UTC()).IsZero() {
		return nil, fmt.Errorf("backup schedule %q never runs", expr)
	}
	return s, nil
}

// idleRecheck is how often a Scheduler with no schedule, or a bad one, reads
// it again.
const idleRecheck = time.Minute

// Scheduler takes a snapshot at the times its schedule names, one at a
// time: Job runs in the scheduler's own loop, so the next run is computed
// only after the previous one returned, and times missed while it ran are
// skipped, not queued.
type Scheduler struct {
	// Schedule returns the current cron expression: git2.yaml's
	// backup.schedule, and backup_settings once #40 stores it. It is read
	// again before every wait, so a change applies from the next run.
	Schedule func() string
	Job      func(ctx context.Context) error
	Log      *slog.Logger
	// Now and After are the clock; tests replace them.
	Now   func() time.Time
	After func(time.Duration) <-chan time.Time
}

// Run waits for each scheduled time and runs Job, until ctx is done. A
// failed run is logged and the schedule goes on.
func (s *Scheduler) Run(ctx context.Context) error {
	now, after := s.Now, s.After
	if now == nil {
		now = time.Now
	}
	if after == nil {
		after = time.After
	}
	log := s.Log
	if log == nil {
		log = slog.Default()
	}
	for {
		wait := idleRecheck
		expr := s.Schedule()
		sched, err := ParseSchedule(expr)
		if err != nil {
			log.Error("backup schedule ignored", "error", err)
		}
		var at time.Time
		if sched != nil {
			at = sched.Next(now().UTC())
		}
		if !at.IsZero() {
			wait = at.Sub(now())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-after(wait):
		}
		if at.IsZero() || now().Before(at) {
			continue
		}
		log.Info("scheduled snapshot starting", "scheduled_for", at)
		if err := s.Job(ctx); err != nil {
			log.Error("scheduled snapshot failed", "error", err)
		}
	}
}
