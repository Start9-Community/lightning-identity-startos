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
