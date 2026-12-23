package resilience

import (
	"testing"
	"time"
)

func TestWindowSlides(t *testing.T) {
	w := newWindow(10 * time.Second) // 1s buckets
	start := time.Unix(1000, 0)
	at := func(d time.Duration) time.Time { return start.Add(d) }

	w.record(at(0), counts{total: 1, failed: 1})
	w.record(at(500*time.Millisecond), counts{total: 1})
	w.record(at(3*time.Second), counts{total: 1, overP95: 1})

	if got := w.sum(at(3 * time.Second)); got != (counts{total: 3, failed: 1, overP95: 1}) {
		t.Errorf("sum at 3s = %+v, want all three outcomes", got)
	}
	// At 10s the bucket for [0s, 1s) has left the window.
	if got := w.sum(at(10 * time.Second)); got != (counts{total: 1, overP95: 1}) {
		t.Errorf("sum at 10s = %+v, want only the outcome at 3s", got)
	}
	// A record that lands on a reused slot clears what that slot held.
	w.record(at(13*time.Second), counts{total: 1})
	if got := w.sum(at(13 * time.Second)); got != (counts{total: 1}) {
		t.Errorf("sum at 13s = %+v, want only the new outcome", got)
	}
	if got := w.sum(at(time.Hour)); got != (counts{}) {
		t.Errorf("sum an hour later = %+v, want nothing", got)
	}
}

func TestOverPercentile(t *testing.T) {
	cases := []struct {
		over, total int
		q           float64
		want        bool
	}{
		{over: 1, total: 20, q: 0.95, want: false}, // the 19th fastest sample is still within the limit
		{over: 2, total: 20, q: 0.95, want: true},
		{over: 0, total: 100, q: 0.99, want: false},
		{over: 1, total: 100, q: 0.99, want: false},
		{over: 2, total: 100, q: 0.99, want: true},
		{over: 1, total: 10, q: 0.99, want: true}, // ceil(9.9) = 10: the slowest sample is the p99
		{over: 1, total: 1, q: 0.95, want: true},
	}
	for _, tc := range cases {
		if got := overPercentile(tc.over, tc.total, tc.q); got != tc.want {
			t.Errorf("overPercentile(%d, %d, %v) = %v, want %v", tc.over, tc.total, tc.q, got, tc.want)
		}
	}
}
