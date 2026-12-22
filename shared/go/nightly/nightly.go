// Package nightly schedules a once-a-day job over the previous UTC day, with
// catch-up: a night missed because the service was down at the scheduled
// hour (deploy, crash) is run as soon as the service is back, for up to
// CatchUpDays days. The job itself must refuse a second run of the same day
// (the reconciliation runs do, with a unique index), so several replicas and
// restarts are safe.
package nightly

import (
	"context"
	"time"
)

// CatchUpDays is how far back a missed night is still run.
const CatchUpDays = 7

// Due returns the days (00:00 UTC, oldest first) whose job is due at now:
// day D covers [D-1, D) and is due from D at hour:00 UTC. Days in done are
// left out.
func Due(now time.Time, hour int, done map[time.Time]bool) []time.Time {
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var out []time.Time
	for k := CatchUpDays - 1; k >= 0; k-- {
		day := today.AddDate(0, 0, -k)
		if now.Before(day.Add(time.Duration(hour)*time.Hour)) || done[day] {
			continue
		}
		out = append(out, day)
	}
	return out
}

// Run calls job(from, to) for every due day once a minute until ctx ends.
// job returns true when the day needs no further attempt (finished, or
// already run elsewhere); false retries it on the next tick.
func Run(ctx context.Context, now func() time.Time, hour int, job func(ctx context.Context, from, to time.Time) bool) {
	done := map[time.Time]bool{}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		for _, day := range Due(now(), hour, done) {
			if ctx.Err() != nil {
				return
			}
			if job(ctx, day.AddDate(0, 0, -1), day) {
				done[day] = true
			}
		}
		// Forget days that fell out of the window.
		for d := range done {
			if now().Sub(d) > (CatchUpDays+1)*24*time.Hour {
				delete(done, d)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
