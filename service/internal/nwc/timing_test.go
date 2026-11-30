package nwc

import (
	"testing"
	"time"
)

func TestRequestTiming(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	started := now.Add(-time.Hour)
	for _, c := range []struct {
		name    string
		created time.Time
		started time.Time
		want    string
	}{
		{"now", now, started, ""},
		{"at the old edge", now.Add(-RequestWindow), started, ""},
		{"past the old edge", now.Add(-RequestWindow - time.Second), started, "too old"},
		{"at the future edge", now.Add(RequestWindow), started, ""},
		{"past the future edge", now.Add(RequestWindow + time.Second), started, "dated in the future"},
		{"last month", now.Add(-30 * 24 * time.Hour), started, "too old"},
		{"the second the service started", now.Add(-time.Minute), now.Add(-time.Minute), ""},
		{"the second before the service started", now.Add(-time.Minute - time.Second), now.Add(-time.Minute), "from before this service started"},
	} {
		if got := requestTiming(c.created, now, c.started); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// The relay must be asked for every request handle() could run, and for
// enough beyond that for handle() to be the one that refuses, and logs, a
// request from a wallet whose clock is wrong. A filter narrower than the
// window makes the relay the judge, and it judges in silence.
func TestSubscriptionAsksForMoreThanItWillRun(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	since := subscribeSince(now).Time()
	if !since.Before(now.Add(-2 * RequestWindow)) {
		t.Fatalf("the subscription reaches back to %s; a request %s old would be dropped by the relay, unseen", now.Sub(since), 2*RequestWindow)
	}
	// Everything the filter admits beyond the window is refused by name.
	for _, age := range []time.Duration{RequestWindow + time.Second, 10 * time.Minute, SubscribeLookback} {
		if why := requestTiming(now.Add(-age), now, now.Add(-24*time.Hour)); why != "too old" {
			t.Errorf("a request %s old: %q, want \"too old\"", age, why)
		}
	}
}
