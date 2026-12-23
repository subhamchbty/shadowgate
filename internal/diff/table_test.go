package diff

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// f builds an expected Field; values are written as JSON so numbers compare as the comparator keeps them.
func f(path string, kind Kind, primary, shadow string) Field {
	return Field{Path: path, Kind: kind, Primary: jsonValue(primary), Shadow: jsonValue(shadow)}
}

func jsonValue(s string) any {
	if s == "" {
		return nil
	}
	v, ok := decodeJSON([]byte(s))
	if !ok {
		panic("bad JSON in test: " + s)
	}
	return v
}

func TestCompareBodies(t *testing.T) {
	cases := []struct {
		name    string
		primary string
		shadow  string
		ignore  []string
		want    []Field
	}{
		// Equal documents.
		{name: "identical", primary: `{"a":1,"b":[1,2]}`, shadow: `{"a":1,"b":[1,2]}`},
		{name: "key order does not matter", primary: `{"a":1,"b":2}`, shadow: `{"b":2,"a":1}`},
		{name: "whitespace does not matter", primary: "{\"a\": [1, 2]}\n", shadow: `{"a":[1,2]}`},
		{name: "number forms are equal", primary: `{"n":1,"m":0.5,"e":100}`, shadow: `{"n":1.0,"m":5e-1,"e":1e2}`},
		{name: "both empty", primary: ``, shadow: ``},

		// Scalars.
		{name: "changed string", primary: `{"a":"x"}`, shadow: `{"a":"y"}`, want: []Field{f("a", Changed, `"x"`, `"y"`)}},
		{name: "changed number", primary: `{"a":1}`, shadow: `{"a":2}`, want: []Field{f("a", Changed, `1`, `2`)}},
		{name: "large integers keep precision", primary: `{"id":9007199254740993}`, shadow: `{"id":9007199254740992}`,
			want: []Field{f("id", Changed, `9007199254740993`, `9007199254740992`)}},
		{name: "number versus string", primary: `{"a":1}`, shadow: `{"a":"1"}`, want: []Field{f("a", Changed, `1`, `"1"`)}},
		{name: "bool changed", primary: `{"a":true}`, shadow: `{"a":false}`, want: []Field{f("a", Changed, `true`, `false`)}},
		{name: "null versus missing", primary: `{"a":null}`, shadow: `{}`, want: []Field{{Path: "a", Kind: Removed}}},
		{name: "null versus value", primary: `{"a":null}`, shadow: `{"a":0}`, want: []Field{f("a", Changed, ``, `0`)}},

		// Objects.
		{name: "added and removed keys, sorted by path", primary: `{"b":1,"z":2}`, shadow: `{"a":0,"b":1}`,
			want: []Field{f("a", Added, ``, `0`), f("z", Removed, `2`, ``)}},
		{name: "nested change", primary: `{"user":{"address":{"city":"A"}}}`, shadow: `{"user":{"address":{"city":"B"}}}`,
			want: []Field{f("user.address.city", Changed, `"A"`, `"B"`)}},
		{name: "removed subtree is one field", primary: `{"user":{"a":1,"b":2}}`, shadow: `{}`,
			want: []Field{f("user", Removed, `{"a":1,"b":2}`, ``)}},
		{name: "object versus array", primary: `{"a":{}}`, shadow: `{"a":[]}`, want: []Field{f("a", Changed, `{}`, `[]`)}},
		{name: "object versus scalar", primary: `{"a":{"b":1}}`, shadow: `{"a":1}`, want: []Field{f("a", Changed, `{"b":1}`, `1`)}},

		// Arrays.
		{name: "element changed", primary: `{"a":[1,2,3]}`, shadow: `{"a":[1,9,3]}`, want: []Field{f("a[1]", Changed, `2`, `9`)}},
		{name: "element appended", primary: `{"a":[1]}`, shadow: `{"a":[1,2]}`, want: []Field{f("a[1]", Added, ``, `2`)}},
		{name: "elements removed from the end", primary: `{"a":[1,2,3]}`, shadow: `{"a":[1]}`,
			want: []Field{f("a[1]", Removed, `2`, ``), f("a[2]", Removed, `3`, ``)}},
		{name: "insertion at the front shifts every position", primary: `{"a":[1,2]}`, shadow: `{"a":[0,1,2]}`,
			want: []Field{f("a[0]", Changed, `1`, `0`), f("a[1]", Changed, `2`, `1`), f("a[2]", Added, ``, `2`)}},
		{name: "objects inside arrays", primary: `{"items":[{"id":1,"qty":2}]}`, shadow: `{"items":[{"id":1,"qty":3}]}`,
			want: []Field{f("items[0].qty", Changed, `2`, `3`)}},
		{name: "nested arrays", primary: `[[1,2],[3]]`, shadow: `[[1,2],[4]]`, want: []Field{f("[1][0]", Changed, `3`, `4`)}},
		{name: "document is an array", primary: `[{"id":1}]`, shadow: `[{"id":2}]`, want: []Field{f("[0].id", Changed, `1`, `2`)}},
		{name: "root type changed", primary: `{"a":1}`, shadow: `[1]`, want: []Field{f("$", Changed, `{"a":1}`, `[1]`)}},

		// Ignored fields.
		{name: "ignore a top-level key", primary: `{"t":1,"a":1}`, shadow: `{"t":2,"a":1}`, ignore: []string{"t"}},
		{name: "ignore covers the subtree", primary: `{"meta":{"a":1,"b":{"c":1}}}`, shadow: `{"meta":{"a":2,"b":{"c":2}}}`, ignore: []string{"meta"}},
		{name: "ignore an added key", primary: `{}`, shadow: `{"debug":true}`, ignore: []string{"debug"}},
		{name: "ignore a removed key", primary: `{"debug":true}`, shadow: `{}`, ignore: []string{"debug"}},
		{name: "key wildcard", primary: `{"users":{"a":{"at":1},"b":{"at":1}}}`, shadow: `{"users":{"a":{"at":2},"b":{"at":3}}}`,
			ignore: []string{"users.*.at"}},
		{name: "index wildcard", primary: `{"items":[{"id":1,"n":1},{"id":2,"n":1}]}`, shadow: `{"items":[{"id":7,"n":1},{"id":8,"n":2}]}`,
			ignore: []string{"items[*].id"}, want: []Field{f("items[1].n", Changed, `1`, `2`)}},
		{name: "index wildcard ignores added elements", primary: `{"a":[1]}`, shadow: `{"a":[1,2]}`, ignore: []string{"a[*]"}},
		{name: "specific index only", primary: `{"a":[1,1]}`, shadow: `{"a":[2,2]}`, ignore: []string{"a[0]"},
			want: []Field{f("a[1]", Changed, `1`, `2`)}},
		{name: "[*] does not match an object key", primary: `{"a":{"x":1}}`, shadow: `{"a":{"x":2}}`, ignore: []string{"a[*]"},
			want: []Field{f("a.x", Changed, `1`, `2`)}},
		{name: "* matches an index", primary: `{"a":[1]}`, shadow: `{"a":[2]}`, ignore: []string{"a.*"}},
		{name: "a pattern deeper than the difference does not hide it", primary: `{"a":1}`, shadow: `{"a":{"b":1}}`, ignore: []string{"a.b"},
			want: []Field{f("a", Changed, `1`, `{"b":1}`)}},
		{name: "ignoring a sibling keeps the rest", primary: `{"a":1,"b":1}`, shadow: `{"a":2,"b":2}`, ignore: []string{"a"},
			want: []Field{f("b", Changed, `1`, `2`)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Options{Ignore: tc.ignore})
			if err != nil {
				t.Fatal(err)
			}
			r := c.Compare(side(200, tc.primary), side(200, tc.shadow))

			if len(r.Fields) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(r.Fields, tc.want) {
				t.Errorf("Fields:\n got %s\nwant %s", show(r.Fields), show(tc.want))
			}
		})
	}
}

func TestCompareNonJSONBodies(t *testing.T) {
	cases := []struct {
		name, primary, shadow string
		wantMismatch          bool
	}{
		{name: "same text", primary: "OK", shadow: "OK"},
		{name: "different text", primary: "OK", shadow: "Error", wantMismatch: true},
		{name: "JSON versus text", primary: `{"a":1}`, shadow: "oops", wantMismatch: true},
		{name: "JSON versus empty", primary: `{"a":1}`, shadow: "", wantMismatch: true},
		{name: "two JSON values is not JSON", primary: `{"a":1}{"b":2}`, shadow: `{"a":1}{"b":2}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := mustNew(t).Compare(side(200, tc.primary), side(200, tc.shadow))
			if r.BodyMismatch() != tc.wantMismatch {
				t.Fatalf("BodyMismatch() = %v, want %v (fields %s)", r.BodyMismatch(), tc.wantMismatch, show(r.Fields))
			}
			if tc.wantMismatch {
				want := []Field{{Path: "$", Kind: Changed, Primary: tc.primary, Shadow: tc.shadow}}
				if !reflect.DeepEqual(r.Fields, want) {
					t.Errorf("Fields = %s, want the whole body as one change at $", show(r.Fields))
				}
			}
		})
	}
}

func TestCompareCapsFields(t *testing.T) {
	var p, s strings.Builder
	p.WriteString("{")
	s.WriteString("{")
	for i := range MaxFields + 5 {
		if i > 0 {
			p.WriteString(",")
			s.WriteString(",")
		}
		fmt.Fprintf(&p, `"k%03d":1`, i)
		fmt.Fprintf(&s, `"k%03d":2`, i)
	}
	p.WriteString("}")
	s.WriteString("}")

	r := mustNew(t).Compare(side(200, p.String()), side(200, s.String()))

	if len(r.Fields) != MaxFields || r.MoreFields != 5 {
		t.Errorf("listed %d fields with %d more, want %d and 5", len(r.Fields), r.MoreFields, MaxFields)
	}
	if r.Fields[0].Path != "k000" || r.Fields[MaxFields-1].Path != fmt.Sprintf("k%03d", MaxFields-1) {
		t.Errorf("listed %s..%s, want the first %d in path order", r.Fields[0].Path, r.Fields[MaxFields-1].Path, MaxFields)
	}
}

func TestParsePatternAndMatch(t *testing.T) {
	path := func(segs ...any) []segment {
		var out []segment
		for _, s := range segs {
			switch s := s.(type) {
			case string:
				out = append(out, segment{key: s})
			case int:
				out = append(out, segment{index: s})
			}
		}
		return out
	}
	cases := []struct {
		pattern string
		path    []segment
		want    bool
	}{
		{"a", path("a"), true},
		{"a", path("a", "b"), true}, // below what the pattern names
		{"a.b", path("a"), false},   // above it
		{"a", path("b"), false},
		{"a.*.c", path("a", "x", "c"), true},
		{"a.*.c", path("a", 3, "c"), true},
		{"a[*].c", path("a", 3, "c"), true},
		{"a[*].c", path("a", "x", "c"), false},
		{"a[2]", path("a", 2), true},
		{"a[2]", path("a", 1), false},
		{"a[0][1]", path("a", 0, 1), true},
		{"[*].id", path(0, "id"), true},
		{"*", path("anything", "below"), true},
	}
	for _, tc := range cases {
		p, err := ParsePattern(tc.pattern)
		if err != nil {
			t.Fatalf("ParsePattern(%q) error = %v", tc.pattern, err)
		}
		if got := p.matches(tc.path); got != tc.want {
			t.Errorf("%q matches %s = %v, want %v", tc.pattern, formatPath(tc.path), got, tc.want)
		}
	}
}

func TestFormatPath(t *testing.T) {
	cases := map[string][]segment{
		"$":            nil,
		"a":            {{key: "a"}},
		"a.b":          {{key: "a"}, {key: "b"}},
		"a[0].b":       {{key: "a"}, {index: 0}, {key: "b"}},
		"[1][2]":       {{index: 1}, {index: 2}},
		"items[10].id": {{key: "items"}, {index: 10}, {key: "id"}},
	}
	for want, segs := range cases {
		if got := formatPath(segs); got != want {
			t.Errorf("formatPath(%v) = %q, want %q", segs, got, want)
		}
	}
}

func show(fields []Field) string {
	b, _ := json.Marshal(fields)
	return string(b)
}
