// Package diff compares a shadow response with the primary response for the same request: status code, latency,
// and the JSON body field by field.
package diff

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"slices"
	"time"
)

// MaxFields is the most differing fields a Report lists; the rest are only counted, so that one very different
// response cannot flood the logs.
const MaxFields = 100

// Side is one response as the comparator sees it.
type Side struct {
	Status    int
	Body      []byte
	Truncated bool // Body is not the whole body, so it cannot be compared
	Latency   time.Duration
	Err       error // there was no response
}

// Kind says how a field differs.
type Kind string

const (
	Added   Kind = "added"   // only in the shadow
	Removed Kind = "removed" // only in the primary
	Changed Kind = "changed" // in both, with different values (or different types)
)

// Field is one difference. Primary or Shadow is nil when the field is missing on that side.
type Field struct {
	Path    string
	Kind    Kind
	Primary any
	Shadow  any
}

// Skip reasons, for a Report whose body (or whole comparison) could not be made.
const (
	SkipPrimaryError = "primary_error" // the primary gave no response; nothing is compared
	SkipShadowError  = "shadow_error"  // the shadow gave no response; nothing is compared
	SkipTruncated    = "truncated"     // a body was not kept whole; status and latency are still compared
	SkipBodyDisabled = "body_disabled" // body comparison is turned off; status and latency are still compared
)

// Report is the outcome of one comparison.
type Report struct {
	Skipped       string // "" when everything was compared, otherwise one of the Skip reasons
	PrimaryStatus int
	ShadowStatus  int
	LatencyDelta  time.Duration // shadow minus primary; positive means the shadow was slower
	Fields        []Field       // body differences, at most MaxFields, in path order
	MoreFields    int           // differences beyond MaxFields
}

// StatusMismatch reports whether the status codes differ.
func (r Report) StatusMismatch() bool {
	return r.Skipped != SkipPrimaryError && r.Skipped != SkipShadowError && r.PrimaryStatus != r.ShadowStatus
}

// BodyMismatch reports whether the bodies were compared and differ.
func (r Report) BodyMismatch() bool { return len(r.Fields) > 0 }

// Mismatch reports whether anything compared differs.
func (r Report) Mismatch() bool { return r.StatusMismatch() || r.BodyMismatch() }

// Comparator compares responses, leaving out the ignored fields.
type Comparator struct {
	ignore     []Pattern
	skipBodies bool
}

// Options configures a Comparator.
type Options struct {
	Ignore     []string // fields left out of the body comparison (see ParsePattern)
	SkipBodies bool     // compare status and latency only, reporting SkipBodyDisabled
}

// New returns a Comparator for opts.
func New(opts Options) (*Comparator, error) {
	c := &Comparator{skipBodies: opts.SkipBodies}
	var errs []error
	for _, s := range opts.Ignore {
		p, err := ParsePattern(s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		c.ignore = append(c.ignore, p)
	}
	return c, errors.Join(errs...)
}

// Compare compares the shadow's response with the primary's.
func (c *Comparator) Compare(primary, shadow Side) Report {
	switch {
	case primary.Err != nil:
		return Report{Skipped: SkipPrimaryError}
	case shadow.Err != nil:
		return Report{Skipped: SkipShadowError}
	}

	r := Report{
		PrimaryStatus: primary.Status,
		ShadowStatus:  shadow.Status,
		LatencyDelta:  shadow.Latency - primary.Latency,
	}
	if c.skipBodies {
		r.Skipped = SkipBodyDisabled
		return r
	}
	if primary.Truncated || shadow.Truncated {
		r.Skipped = SkipTruncated
		return r
	}

	w := walker{c: c}
	pv, pJSON := decodeJSON(primary.Body)
	sv, sJSON := decodeJSON(shadow.Body)
	switch {
	case pJSON && sJSON:
		w.walk(nil, pv, sv)
	case !bytes.Equal(primary.Body, shadow.Body):
		// Not both JSON: all that can be said is that the bodies differ.
		w.add(nil, Changed, string(primary.Body), string(shadow.Body))
	}
	r.Fields, r.MoreFields = w.fields, w.more
	return r
}

// decodeJSON parses b as one JSON value. Numbers are kept as written, so that large integers lose nothing.
func decodeJSON(b []byte) (any, bool) {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	// Anything after the first value means b is not a single JSON document.
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

type walker struct {
	c      *Comparator
	fields []Field
	more   int
}

func (w *walker) ignored(path []segment) bool {
	for _, p := range w.c.ignore {
		if p.matches(path) {
			return true
		}
	}
	return false
}

func (w *walker) add(path []segment, kind Kind, primary, shadow any) {
	if len(w.fields) == MaxFields {
		w.more++
		return
	}
	w.fields = append(w.fields, Field{Path: formatPath(path), Kind: kind, Primary: primary, Shadow: shadow})
}

// walk compares p and s at path. path is only read during the call, never kept, so siblings may share its
// backing array.
func (w *walker) walk(path []segment, p, s any) {
	if w.ignored(path) {
		return
	}
	switch pv := p.(type) {
	case map[string]any:
		sv, ok := s.(map[string]any)
		if !ok {
			w.add(path, Changed, p, s)
			return
		}
		keys := make([]string, 0, len(pv)+len(sv))
		for k := range pv {
			keys = append(keys, k)
		}
		for k := range sv {
			if _, ok := pv[k]; !ok {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			w.child(append(path, segment{key: k}), pv, sv, k)
		}
	case []any:
		sv, ok := s.([]any)
		if !ok {
			w.add(path, Changed, p, s)
			return
		}
		// Elements are compared by position; an insertion shows up as changes from that point on.
		for i := range max(len(pv), len(sv)) {
			child := append(path, segment{index: i})
			switch {
			case i >= len(sv):
				w.addUnlessIgnored(child, Removed, pv[i], nil)
			case i >= len(pv):
				w.addUnlessIgnored(child, Added, nil, sv[i])
			default:
				w.walk(child, pv[i], sv[i])
			}
		}
	default:
		if !equalScalar(p, s) {
			w.add(path, Changed, p, s)
		}
	}
}

func (w *walker) child(path []segment, p, s map[string]any, key string) {
	pv, inP := p[key]
	sv, inS := s[key]
	switch {
	case !inS:
		w.addUnlessIgnored(path, Removed, pv, nil)
	case !inP:
		w.addUnlessIgnored(path, Added, nil, sv)
	default:
		w.walk(path, pv, sv)
	}
}

func (w *walker) addUnlessIgnored(path []segment, kind Kind, p, s any) {
	if !w.ignored(path) {
		w.add(path, kind, p, s)
	}
}

// equalScalar compares two JSON scalars. Numbers are equal when their values are, however they are written.
func equalScalar(p, s any) bool {
	pn, pIsNum := p.(json.Number)
	sn, sIsNum := s.(json.Number)
	if pIsNum && sIsNum {
		if pn == sn {
			return true
		}
		a, okA := new(big.Rat).SetString(string(pn))
		b, okB := new(big.Rat).SetString(string(sn))
		return okA && okB && a.Cmp(b) == 0
	}
	return p == s
}
