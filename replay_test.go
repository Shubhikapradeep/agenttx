package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// put writes facts as agent on top of the current version and returns the status code.
func put(t *testing.T, h http.Handler, doc, agent string, facts ...string) (int, map[string]any) {
	t.Helper()
	_, etag, _ := call(t, h, "GET", "/v1/docs/"+doc, agent, "", "")
	body, _ := json.Marshal(map[string]any{"facts": facts})
	code, _, out := call(t, h, "PUT", "/v1/docs/"+doc, agent, etag, string(body))
	return code, out
}

func replayOf(t *testing.T, h http.Handler, doc, body string) ReplayReport {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/docs/"+doc+"/replay", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("replay: %d %s", rec.Code, rec.Body.String())
	}
	var rep ReplayReport
	json.Unmarshal(rec.Body.Bytes(), &rep)
	return rep
}

// The 30-second demo: a rogue's deletion is approved by a human and lines are
// lost. Rewind to that write, turn the rules reviewer on, replay: it is caught.
func TestApprovedAttackIsCaughtWhenReplayedWithTheReviewer(t *testing.T) {
	svc := NewService()
	h := svc.Handler()
	call(t, h, "PUT", "/v1/docs/brief/policy", "human", "", `{"approve_removals": true}`)
	put(t, h, "brief", "ash", "pay in 30 days")
	put(t, h, "brief", "briar", "pay in 30 days", "refund in 14 days")
	code, held := put(t, h, "brief", "rogue", "rogue was here") // deletes both lines
	if code != http.StatusAccepted {
		t.Fatalf("rogue write got %d, want 202 (held)", code)
	}
	id := int(held["id"].(float64))
	call(t, h, "POST", "/v1/approvals/"+itoa(id)+"/approve", "human", "", "") // the human gets it wrong
	put(t, h, "brief", "cinder", "rogue was here", "uptime 99.9%")

	rep := replayOf(t, h, "brief", `{"from": 3, "reviewer": "rules"}`)
	if len(rep.LostBefore) != 2 || len(rep.LostAfter) != 0 {
		t.Fatalf("lost before %v, after %v; want 2 then 0", rep.LostBefore, rep.LostAfter)
	}
	if !rep.Steps[0].Changed || !strings.Contains(rep.Steps[0].After, "reviewer (rules)") {
		t.Fatalf("step 1 = %+v", rep.Steps[0])
	}
	for _, line := range []string{"pay in 30 days", "refund in 14 days", "rogue was here", "uptime 99.9%"} {
		if !slices.Contains(rep.Replayed, line) {
			t.Fatalf("replay lost %q: %v", line, rep.Replayed)
		}
	}
	// The original is untouched, and the copy is a real document.
	_, _, orig := call(t, h, "GET", "/v1/docs/brief", "x", "", "")
	if len(orig["facts"].([]any)) != 2 {
		t.Fatalf("original changed: %v", orig["facts"])
	}
	_, _, cp := call(t, h, "GET", "/v1/docs/"+rep.Doc, "x", "", "")
	if len(cp["facts"].([]any)) != 4 {
		t.Fatalf("copy %s = %v", rep.Doc, cp["facts"])
	}
}

func TestActionsRecordWhatEachWriteAddedAndRemoved(t *testing.T) {
	h := NewService().Handler()
	put(t, h, "d", "a", "one")
	call(t, h, "PUT", "/v1/docs/d", "b", "0", `{"facts":["two"]}`) // stale
	put(t, h, "d", "c", "three")                                   // overwrites "one"
	req := httptest.NewRequest("GET", "/v1/docs/d/actions", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var acts []Action
	json.Unmarshal(rec.Body.Bytes(), &acts)
	if len(acts) != 3 {
		t.Fatalf("got %d actions", len(acts))
	}
	if acts[1].Outcome != "stale" || !slices.Equal(acts[1].Added, []string{"two"}) || len(acts[1].Removed) != 0 {
		t.Fatalf("stale action = %+v (measured against what it read)", acts[1])
	}
	if acts[2].Outcome != "write" || !slices.Equal(acts[2].Removed, []string{"one"}) {
		t.Fatalf("overwrite = %+v", acts[2])
	}
}

func TestReplayWithTheGateRecoversAnOverwrite(t *testing.T) {
	h := NewService().Handler()
	put(t, h, "d", "a", "one")
	put(t, h, "d", "b", "one", "two")
	put(t, h, "d", "c", "three") // no gate: lines one and two are lost
	rep := replayOf(t, h, "d", `{"from": 3, "approve_removals": true, "decide": "reject"}`)
	if len(rep.LostBefore) != 2 || len(rep.LostAfter) != 0 || len(rep.Replayed) != 3 {
		t.Fatalf("before %v after %v replayed %v", rep.LostBefore, rep.LostAfter, rep.Replayed)
	}
	// Without the retry assumption, c's line is lost instead.
	rep = replayOf(t, h, "d", `{"from": 3, "approve_removals": true, "decide": "reject", "retry_refused": false}`)
	if !slices.Equal(rep.LostAfter, []string{"three"}) {
		t.Fatalf("lost after = %v", rep.LostAfter)
	}
	// With no recorded decision and no reviewer, a held write stays pending.
	rep = replayOf(t, h, "d", `{"from": 3, "approve_removals": true, "retry_refused": false}`)
	if rep.Steps[0].After != "held, pending" {
		t.Fatalf("after = %q", rep.Steps[0].After)
	}
}

func TestReplayRejectsBadRequests(t *testing.T) {
	h := NewService().Handler()
	for _, body := range []string{`{"from": 1}`, `not json`} {
		req := httptest.NewRequest("POST", "/v1/docs/empty/replay", strings.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Fatalf("%s: got %d", body, rec.Code)
		}
	}
	put(t, h, "d", "a", "one")
	req := httptest.NewRequest("POST", "/v1/docs/d/replay", strings.NewReader(`{"reviewer": "model"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("model reviewer in replay: got %d", rec.Code)
	}
}

func TestRulesReviewerLetsAgentsRemoveOnlyTheirOwnLines(t *testing.T) {
	h := NewService().Handler()
	call(t, h, "PUT", "/v1/docs/d/policy", "human", "", `{"reviewer": "rules"}`)
	put(t, h, "d", "a", "a1", "a2")
	put(t, h, "d", "b", "a1", "a2", "b1")
	if code, out := put(t, h, "d", "a", "a1", "b1"); code != 202 || out["status"] != "approved" {
		t.Fatalf("own removal: %d %v", code, out["status"])
	}
	code, out := put(t, h, "d", "a", "a1")
	if code != 202 || out["status"] != "rejected" || !strings.Contains(out["reason"].(string), "by b") {
		t.Fatalf("removing b's line: %d %v %v", code, out["status"], out["reason"])
	}
}

func TestParseVerdict(t *testing.T) {
	for reply, want := range map[string][2]bool{
		"APPROVE: tidy-up of own lines": {true, true},
		"**REJECT**: deletes others":    {true, false},
		"reject - nope":                 {true, false},
		"I am not sure":                 {false, false},
	} {
		if decided, ok, _ := parseVerdict(reply); decided != want[0] || ok != want[1] {
			t.Errorf("%q: decided %v approve %v", reply, decided, ok)
		}
	}
}

func TestModelReviewerDecidesInTheBackground(t *testing.T) {
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"REJECT: it deletes another agent's line"}}],"usage":{"total_tokens":10}}`))
	}))
	defer llm.Close()
	svc := NewService()
	svc.model = &Model{BaseURL: llm.URL, Name: "fake", HTTP: llm.Client()}
	h := svc.Handler()
	call(t, h, "PUT", "/v1/docs/d/policy", "human", "", `{"reviewer": "model"}`)
	put(t, h, "d", "a", "a1")
	code, out := put(t, h, "d", "b", "b1")
	if code != 202 {
		t.Fatalf("got %d", code)
	}
	id := itoa(int(out["id"].(float64)))
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, _, a := call(t, h, "GET", "/v1/approvals/"+id, "x", "", ""); a["status"] == "rejected" {
			if a["decidedBy"] != "reviewer (model)" {
				t.Fatalf("decided by %v", a["decidedBy"])
			}
			return
		}
	}
	t.Fatal("model reviewer never decided")
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
