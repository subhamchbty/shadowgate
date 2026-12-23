package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestParseSetFields(t *testing.T) {
	got, err := parseSetFields(`user.id=2, user.role=admin, flag=true, name="quoted", gone=null`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"user.id": 2.0, "user.role": "admin", "flag": true, "name": "quoted", "gone": nil}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseSetFields() = %v, want %v", got, want)
	}

	for _, bad := range []string{"noequals", "=1", "a..b=1"} {
		if _, err := parseSetFields(bad); err == nil {
			t.Errorf("parseSetFields(%q) error = nil, want an error", bad)
		}
	}
}

func TestHomeHandlerInjectsDifferences(t *testing.T) {
	setFields, _ := parseSetFields("user.id=2,extra=1")
	app := &application{config: config{
		version:    "v2",
		dropFields: []string{"user.name", "path"},
		setFields:  setFields,
		status:     http.StatusServiceUnavailable,
		bugRate:    1,
	}}

	rec := httptest.NewRecorder()
	app.homeHandler(rec, httptest.NewRequest(http.MethodGet, "/x", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	user := got["user"].(map[string]any)
	if _, ok := user["name"]; ok {
		t.Error("user.name is present, want it dropped")
	}
	if _, ok := got["path"]; ok {
		t.Error("path is present, want it dropped")
	}
	if user["id"] != 2.0 || got["extra"] != 1.0 {
		t.Errorf("user.id = %v, extra = %v, want 2 and 1", user["id"], got["extra"])
	}
}

func TestHomeHandlerWithoutBugs(t *testing.T) {
	app := &application{config: config{version: "v1", status: http.StatusOK, bugRate: 1}}

	rec := httptest.NewRecorder()
	app.homeHandler(rec, httptest.NewRequest(http.MethodGet, "/x", nil))

	var got UpstreamResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || got.User.Name != "John Doe" || got.Path != "/x" {
		t.Errorf("got %d %+v, want 200 with the normal response", rec.Code, got)
	}
}
