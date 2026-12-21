package main

import (
	"context"

	"os"
	"time"

	"github.com/vibak-mutant/vedasila/internal/metrics"
)

func nextSmoke(now time.Time, offsetMinutes int) time.Time {
	offset := time.Duration(offsetMinutes) * time.Minute
	next := now.UTC().Truncate(30 * time.Minute).Add(offset)
	if !next.After(now) {
		next = next.Add(30 * time.Minute)
	}
	return next
}

// Each installation has a single server replica. Probe its own listener with
// its existing key. No health endpoint or user input can trigger these calls.
func scheduleSmoke(ctx context.Context, name, key string, profile smokeProfile, port int, ready func() bool) {
	profile = profile.loopback(port)
	for {
		t := time.NewTimer(time.Until(nextSmoke(time.Now(), *profile.ScheduleOffset)))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if !ready() {
			continue
		}
		run, cancel := context.WithTimeout(ctx, smokeTimeout)
		result := smokeRun(run, name, profile, key, os.Stdout)
		cancel()
		if ctx.Err() != nil {
			return
		}
		metrics.SmokeFailed.Set(float64(result))
		metrics.SmokeCompletion.SetToCurrentTime()
	}
}
