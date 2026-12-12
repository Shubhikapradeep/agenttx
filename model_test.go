package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A stand-in endpoint: replies with the clause it was given, after a delay.
func fakeModel(t *testing.T) *Model {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		time.Sleep(20 * time.Millisecond)
		reply := "unknown"
		for _, c := range clauses {
			if _, after, ok := strings.Cut(string(body), "Your clause:"); ok && strings.Contains(after, c.text) {
				reply = c.text
			}
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"- `+reply+`"}}],"usage":{"total_tokens":7}}`)
	}))
	t.Cleanup(srv.Close)
	return &Model{BaseURL: srv.URL, Name: "fake", HTTP: srv.Client()}
}

func TestModelAgentsKeepEveryLineWithVersions(t *testing.T) {
	m := fakeModel(t)
	r := run(&Versioned{}, 6, 10*time.Millisecond, m.Think)
	if r.Errors != 0 || r.Kept != 6 || m.Tokens.Load() != 7*m.Calls.Load() {
		t.Fatalf("kept %d, errors %d, calls %d", r.Kept, r.Errors, m.Calls.Load())
	}
}

func TestModelFailureIsCountedNotHidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	r := run(&Versioned{}, 3, 10*time.Millisecond, (&Model{BaseURL: srv.URL, HTTP: srv.Client()}).Think)
	if r.Errors != 3 || r.Kept != 0 {
		t.Fatalf("kept %d, errors %d", r.Kept, r.Errors)
	}
}

func TestCoveredCountsClausesNotLines(t *testing.T) {
	repeated := []string{"Renews yearly.", "Renews yearly; 60 days notice.", "Renews yearly."}
	if got := Covered(repeated, 6); got != 2 {
		t.Fatalf("covered %d clauses, want 2", got)
	}
}

// rewriteModel answers rewrite prompts: it returns the brief it was given plus
// the agent's clause. With lossy set it leaves out the first existing line.
func rewriteModel(t *testing.T, lossy bool) *Model {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct{ Messages []struct{ Content string } }
		json.Unmarshal(raw, &req)
		prompt := req.Messages[0].Content
		brief, rest, _ := strings.Cut(strings.TrimPrefix(prompt, "Shared contract brief so far:\n"), "\n\nYour clause:\n")
		clause, _, _ := strings.Cut(rest, "\n\n")
		var lines []string
		if brief != "(empty)" {
			lines = strings.Split(brief, "\n")
			if lossy {
				lines = lines[1:]
			}
		}
		lines = append(lines, "- "+clause)
		reply, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": strings.Join(lines, "\n")}}}, "usage": map[string]int{"total_tokens": 5}})
		w.Write(reply)
	}))
	t.Cleanup(srv.Close)
	return &Model{BaseURL: srv.URL, Name: "fake", HTTP: srv.Client()}
}

func TestHonestRewriterDropsNothingWithVersions(t *testing.T) {
	m := rewriteModel(t, false)
	r := runEdit(&Versioned{}, 6, 10*time.Millisecond, m.Rewrite)
	if got := Dropped(r.Events, 6); r.Errors != 0 || len(got) != 0 {
		t.Fatalf("errors %d, drops %v", r.Errors, got)
	}
	if got := Covered(r.Events[len(r.Events)-1].Facts, 6); got != 6 {
		t.Fatalf("covered %d of 6", got)
	}
}

func TestLossyRewriterIsCaughtEvenWithVersions(t *testing.T) {
	m := rewriteModel(t, true)
	store := &Versioned{}
	r := runEdit(store, 6, 10*time.Millisecond, m.Rewrite)
	if len(Dropped(r.Events, 6)) == 0 || Covered(store.Read().Facts, 6) == 6 {
		t.Fatalf("a version check cannot stop a writer leaving lines out, but nothing was reported")
	}
}

func TestDroppedFindsClausesThatDisappear(t *testing.T) {
	ev := []Event{
		{Kind: "read"},
		{Kind: "saved", Agent: 0, Version: 1, Facts: []string{"pay in 30 days"}},
		{Kind: "rejected", Agent: 1, Version: 1},
		{Kind: "saved", Agent: 1, Version: 2, Facts: []string{"renews each year"}}, // 30 is gone
	}
	got := Dropped(ev, 3)
	if len(got) != 1 || got[0].Agent != 2 || got[0].Version != 2 || len(got[0].Clauses) != 1 || got[0].Clauses[0] != 1 {
		t.Fatalf("got %+v", got)
	}
}
