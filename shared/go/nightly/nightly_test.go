package nightly

import (
	"context"
	"testing"
	"time"
)

func day(m, d int) time.Time { return time.Date(2026, time.Month(m), d, 0, 0, 0, 0, time.UTC) }

func TestDue(t *testing.T) {
	at := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 30, 0, 0, time.UTC) }
	cases := []struct {
		name string
		now  time.Time
		done map[time.Time]bool
		want []time.Time
	}{
		{"before the hour: up to yesterday", at(22, 22), map[time.Time]bool{day(12, 16): true, day(12, 17): true, day(12, 18): true, day(12, 19): true, day(12, 20): true, day(12, 21): true}, nil},
		{"at the hour: today's run (covers yesterday)", at(22, 23), map[time.Time]bool{day(12, 16): true, day(12, 17): true, day(12, 18): true, day(12, 19): true, day(12, 20): true, day(12, 21): true}, []time.Time{day(12, 22)}},
		{"two nights missed: caught up oldest first", at(22, 10), map[time.Time]bool{day(12, 16): true, day(12, 17): true, day(12, 18): true, day(12, 19): true}, []time.Time{day(12, 20), day(12, 21)}},
		{"never ran: last 7 days due", at(22, 23), nil, []time.Time{day(12, 16), day(12, 17), day(12, 18), day(12, 19), day(12, 20), day(12, 21), day(12, 22)}},
		{"month boundary", time.Date(2027, 1, 1, 23, 0, 0, 0, time.UTC), map[time.Time]bool{day(12, 26): true, day(12, 27): true, day(12, 28): true, day(12, 29): true, day(12, 30): true}, []time.Time{day(12, 31), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}},
	}
	for _, c := range cases {
		got := Due(c.now, 23, c.done)
		if len(got) != len(c.want) {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
		for i := range got {
			if !got[i].Equal(c.want[i]) {
				t.Fatalf("%s: got %v want %v", c.name, got, c.want)
			}
		}
	}
}

func TestRunRetriesUntilDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	now := func() time.Time { return time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC) }
	calls := map[time.Time]int{}
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	Run(ctx, now, 23, func(_ context.Context, from, to time.Time) bool {
		if !to.Equal(from.AddDate(0, 0, 1)) {
			t.Errorf("window %v..%v is not one day", from, to)
		}
		calls[to]++
		return to.Day() != 21 // the 21st fails and stays due
	})
	if len(calls) != 6 || calls[day(12, 21)] != 1 {
		t.Fatalf("calls: %v", calls)
	}
}
