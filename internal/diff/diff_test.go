package diff

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func mustNew(t *testing.T, ignore ...string) *Comparator {
	t.Helper()
	c, err := New(Options{Ignore: ignore})
	if err != nil {
		t.Fatalf("New(%q) error = %v", ignore, err)
	}
	return c
}

func side(status int, body string) Side { return Side{Status: status, Body: []byte(body)} }

func TestCompareStatusAndLatency(t *testing.T) {
	p := Side{Status: 200, Body: []byte(`{}`), Latency: 40 * time.Millisecond}
	s := Side{Status: 500, Body: []byte(`{}`), Latency: 65 * time.Millisecond}

	r := mustNew(t).Compare(p, s)

	if !r.StatusMismatch() || r.PrimaryStatus != 200 || r.ShadowStatus != 500 {
		t.Errorf("status = %d vs %d, mismatch %v; want 200 vs 500, mismatch", r.PrimaryStatus, r.ShadowStatus, r.StatusMismatch())
	}
	if r.LatencyDelta != 25*time.Millisecond {
		t.Errorf("LatencyDelta = %v, want 25ms (shadow slower)", r.LatencyDelta)
	}
	if r.BodyMismatch() {
		t.Errorf("Fields = %v, want none for equal bodies", r.Fields)
	}
}

func TestCompareFields(t *testing.T) {
	p := side(200, `{"id": 1, "name": "a", "old": true}`)
	s := side(200, `{"id": 1, "name": "b", "new": 3}`)

	r := mustNew(t).Compare(p, s)

	want := []Field{
		{Path: "name", Kind: Changed, Primary: "a", Shadow: "b"},
		{Path: "new", Kind: Added, Shadow: json.Number("3")}, // numbers keep their written form
		{Path: "old", Kind: Removed, Primary: true},
	}
	if !reflect.DeepEqual(r.Fields, want) {
		t.Errorf("Fields = %+v\nwant     %+v", r.Fields, want)
	}
	if !r.Mismatch() {
		t.Error("Mismatch() = false, want true")
	}
}

func TestCompareIgnoresFields(t *testing.T) {
	p := side(200, `{"version": "v1", "user": {"name": "a", "seen_at": 1}}`)
	s := side(200, `{"version": "v2", "user": {"name": "a", "seen_at": 2}}`)

	r := mustNew(t, "version", "user.seen_at").Compare(p, s)

	if r.Mismatch() {
		t.Errorf("Fields = %v, want none: every difference is ignored", r.Fields)
	}
}

func TestCompareSkips(t *testing.T) {
	failed := Side{Err: errors.New("timeout")}
	ok := side(200, `{}`)
	cut := Side{Status: 200, Body: []byte(`{"a":`), Truncated: true}

	cases := []struct {
		name       string
		p, s       Side
		wantSkip   string
		wantStatus bool
	}{
		{name: "primary error", p: failed, s: ok, wantSkip: SkipPrimaryError},
		{name: "shadow error", p: ok, s: failed, wantSkip: SkipShadowError},
		{name: "truncated body still compares status", p: ok, s: Side{Status: 500, Truncated: true}, wantSkip: SkipTruncated, wantStatus: true},
		{name: "truncated primary", p: cut, s: ok, wantSkip: SkipTruncated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := mustNew(t).Compare(tc.p, tc.s)
			if r.Skipped != tc.wantSkip || r.StatusMismatch() != tc.wantStatus || r.BodyMismatch() {
				t.Errorf("Report = %+v, want Skipped %q, status mismatch %v, no fields", r, tc.wantSkip, tc.wantStatus)
			}
		})
	}
}

func TestCompareSkipBodies(t *testing.T) {
	c, err := New(Options{SkipBodies: true})
	if err != nil {
		t.Fatal(err)
	}

	r := c.Compare(side(200, `{"a":1}`), side(200, `{"a":2}`))
	if r.Skipped != SkipBodyDisabled || r.Mismatch() {
		t.Errorf("Report = %+v, want Skipped %q and no mismatch", r, SkipBodyDisabled)
	}
	// Statuses are still compared, and body_disabled wins over truncated: the bodies were never meant to be kept.
	r = c.Compare(side(200, ""), Side{Status: 500, Truncated: true})
	if r.Skipped != SkipBodyDisabled || !r.StatusMismatch() {
		t.Errorf("Report = %+v, want Skipped %q and a status mismatch", r, SkipBodyDisabled)
	}
}

func TestNewRejectsBadPatterns(t *testing.T) {
	for _, bad := range []string{"", "a..b", "items[", "items[x]", "items[-1]", "items[0]x", ".a", "a[*]b", "[x]"} {
		if _, err := New(Options{Ignore: []string{bad}}); err == nil {
			t.Errorf("New(%q) error = nil, want an error", bad)
		}
	}
}
