package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func factsOf(m map[string]any) []string {
	var out []string
	for _, f := range m["facts"].([]any) {
		out = append(out, f.(string))
	}
	return out
}

// With merge_additions on, a stale write that only adds lines lands on top of
// the current document; one that removes a line is still refused.
func TestMergeAdditions(t *testing.T) {
	h := NewService().Handler()
	call(t, h, "PUT", "/v1/docs/d", "a", "0", `{"facts":["one"]}`)
	if code, _, out := call(t, h, "PUT", "/v1/docs/d/policy", "", "", `{"merge_additions":true}`); code != 200 || out["approve_removals"] != false || out["merge_additions"] != true {
		t.Fatalf("policy: %d %v", code, out)
	}
	call(t, h, "PUT", "/v1/docs/d", "a", "1", `{"facts":["one","two"]}`)
	// b read version 1 and only adds "three"
	code, etag, out := call(t, h, "PUT", "/v1/docs/d", "b", "1", `{"facts":["one","three"]}`)
	if code != 200 || out["merged"] != true || etag != "3" {
		t.Fatalf("merge: %d %s %v", code, etag, out)
	}
	if got := factsOf(out); !slices.Equal(got, []string{"one", "two", "three"}) {
		t.Fatalf("merged doc: %v", got)
	}
	// c read version 1 and drops "one": not merged
	if code, _, _ := call(t, h, "PUT", "/v1/docs/d", "c", "1", `{"facts":["four"]}`); code != 409 {
		t.Fatalf("a stale removal was not refused: %d", code)
	}
	// setting one policy leaves the other alone
	call(t, h, "PUT", "/v1/docs/d/policy", "", "", `{"approve_removals":true}`)
	if _, _, out := call(t, h, "GET", "/v1/docs/d/policy", "", "", ""); out["merge_additions"] != true || out["approve_removals"] != true {
		t.Fatalf("policy after partial update: %v", out)
	}
}

func TestMergeIsOffByDefault(t *testing.T) {
	h := NewService().Handler()
	call(t, h, "PUT", "/v1/docs/d", "a", "0", `{"facts":["one"]}`)
	if code, _, _ := call(t, h, "PUT", "/v1/docs/d", "b", "0", `{"facts":["two"]}`); code != 409 {
		t.Fatalf("want 409, got %d", code)
	}
}

func TestHistoryShowsWhoAddedAndRemoved(t *testing.T) {
	srv := httptest.NewServer(NewService().Handler())
	defer srv.Close()
	h := srv.Config.Handler
	call(t, h, "PUT", "/v1/docs/d", "alice", "0", `{"facts":["one","two"]}`)
	call(t, h, "PUT", "/v1/docs/d", "bob", "1", `{"facts":["two","three"]}`)
	text := mcpText(t, srv.URL, "x", `{"name":"agenttx_history","arguments":{"doc":"d"}}`)
	want := `[{"version":1,"by":"alice","added":["one","two"],"removed":[]},{"version":2,"by":"bob","added":["three"],"removed":["one"]}]`
	if text != want {
		t.Fatalf("history:\n got %s\nwant %s", text, want)
	}
	if list := mcpText(t, srv.URL, "x", `{"name":"agenttx_list","arguments":{}}`); list != `[{"name":"d","version":2,"lines":2}]` {
		t.Fatalf("list: %s", list)
	}
}

func TestDocumentsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	s, err := NewServiceAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	call(t, h, "PUT", "/v1/docs/team%20plan", "alice", "0", `{"facts":["ship friday"]}`)
	call(t, h, "PUT", "/v1/docs/team%20plan", "bob", "1", `{"facts":["ship friday","tests first"]}`)
	s.Close()

	s, err = NewServiceAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h = s.Handler()
	code, etag, out := call(t, h, "GET", "/v1/docs/team%20plan", "carol", "", "")
	if code != 200 || etag != "2" || !slices.Equal(factsOf(out), []string{"ship friday", "tests first"}) {
		t.Fatalf("after restart: %d %s %v", code, etag, out)
	}
	// an old copy is still refused after the restart, and the reply works
	if code, _, out := call(t, h, "PUT", "/v1/docs/team%20plan", "carol", "1", `{"facts":["x"]}`); code != 409 || out["changedBy"] == nil {
		t.Fatalf("stale after restart: %d %v", code, out)
	}
	if code, _, _ := call(t, h, "PUT", "/v1/docs/team%20plan", "carol", "2", `{"facts":["ship friday","tests first","carol was here"]}`); code != 200 {
		t.Fatalf("write after restart: %d", code)
	}
}

func TestBadDocumentNamesAreRefused(t *testing.T) {
	h := NewService().Handler()
	long := make([]byte, 121)
	for i := range long {
		long[i] = 'a'
	}
	for _, p := range []string{"/v1/docs/" + string(long), "/v1/docs/a%0Ab"} {
		if code, _, _ := call(t, h, "GET", p, "", "", ""); code != 400 {
			t.Errorf("%q: want 400, got %d", p, code)
		}
	}
}

// mcpText runs one MCP tool call against url and returns the text it answered.
func mcpText(t *testing.T, url, agent, params string) string {
	t.Helper()
	var out bytes.Buffer
	if err := RunMCP(url, agent, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+"}\n"), &out); err != nil {
		t.Fatal(err)
	}
	var r struct {
		Result struct {
			Content []struct{ Text string }
		}
	}
	json.Unmarshal(out.Bytes(), &r)
	if len(r.Result.Content) == 0 {
		t.Fatalf("no content: %s", out.String())
	}
	return r.Result.Content[0].Text
}
