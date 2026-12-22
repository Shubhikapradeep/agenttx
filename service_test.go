package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func call(t *testing.T, h http.Handler, method, path, agent, ifMatch, body string) (int, string, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Agent", agent)
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	raw, _ := io.ReadAll(rec.Body)
	var out map[string]any
	json.Unmarshal(raw, &out)
	return rec.Code, rec.Header().Get("ETag"), out
}

func TestStaleWriteIsRefusedAndTellsWhoChangedIt(t *testing.T) {
	h := NewService().Handler()
	call(t, h, "GET", "/v1/docs/brief", "a1", "", "")
	call(t, h, "GET", "/v1/docs/brief", "a2", "", "")
	if code, etag, _ := call(t, h, "PUT", "/v1/docs/brief", "a1", "0", `{"facts":["pay in 30 days"]}`); code != 200 || etag != "1" {
		t.Fatalf("first write: %d etag %q", code, etag)
	}
	code, _, out := call(t, h, "PUT", "/v1/docs/brief", "a2", "0", `{"facts":["refund in 14 days"]}`)
	if code != http.StatusConflict {
		t.Fatalf("stale write got %d, want 409", code)
	}
	by, _ := out["changedBy"].([]any)
	if len(by) != 1 || by[0] != "a1" {
		t.Fatalf("changedBy = %v", out["changedBy"])
	}
	// Re-read, add on top, both facts survive.
	_, etag, cur := call(t, h, "GET", "/v1/docs/brief", "a2", "", "")
	facts, _ := json.Marshal(append(cur["facts"].([]any), "refund in 14 days"))
	if code, _, _ := call(t, h, "PUT", "/v1/docs/brief", "a2", etag, `{"facts":`+string(facts)+`}`); code != 200 {
		t.Fatalf("retry got %d", code)
	}
}

func TestWriteNeedsIfMatch(t *testing.T) {
	h := NewService().Handler()
	if code, _, _ := call(t, h, "PUT", "/v1/docs/x", "a1", "", `{"facts":["a"]}`); code != http.StatusPreconditionRequired {
		t.Fatalf("got %d, want 428", code)
	}
}

func TestStoppedAgentCannotWriteAndTraceShowsIt(t *testing.T) {
	h := NewService().Handler()
	call(t, h, "POST", "/v1/agents/rogue/stop", "ops", "", "")
	if code, _, _ := call(t, h, "PUT", "/v1/docs/x", "rogue", "0", `{"facts":["a"]}`); code != http.StatusForbidden {
		t.Fatalf("stopped agent got %d, want 403", code)
	}
	call(t, h, "POST", "/v1/agents/rogue/resume", "ops", "", "")
	if code, _, _ := call(t, h, "PUT", "/v1/docs/x", "rogue", "0", `{"facts":["a"]}`); code != 200 {
		t.Fatalf("resumed agent got %d", code)
	}
	req := httptest.NewRequest("GET", "/v1/trace", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"op":"stopped"`) || !strings.Contains(rec.Body.String(), `"op":"write"`) {
		t.Fatalf("trace: %s", rec.Body.String())
	}
}

func TestDocumentsAreIndependent(t *testing.T) {
	h := NewService().Handler()
	call(t, h, "PUT", "/v1/docs/a", "x", "0", `{"facts":["one"]}`)
	if code, _, _ := call(t, h, "PUT", "/v1/docs/b", "y", "0", `{"facts":["two"]}`); code != 200 {
		t.Fatalf("a write to a different document was refused: %d", code)
	}
}

func TestMCPAppendKeepsEveryLineAndStaleWriteIsExplained(t *testing.T) {
	srv := httptest.NewServer(NewService().Handler())
	defer srv.Close()
	ask := func(agent string, msgs ...string) []map[string]any {
		var out bytes.Buffer
		if err := RunMCP(srv.URL, agent, strings.NewReader(strings.Join(msgs, "\n")+"\n"), &out); err != nil {
			t.Fatal(err)
		}
		var rs []map[string]any
		for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			var r map[string]any
			json.Unmarshal([]byte(l), &r)
			rs = append(rs, r)
		}
		return rs
	}
	list := ask("a1", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if len(list) != 2 { // the notification gets no reply
		t.Fatalf("got %d replies, want 2", len(list))
	}
	if tools := list[1]["result"].(map[string]any)["tools"].([]any); len(tools) != 10 {
		t.Fatalf("tools: %v", tools)
	}
	ask("a1", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agenttx_append","arguments":{"doc":"d","fact":"pay in 30 days"}}}`)
	ask("a2", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agenttx_append","arguments":{"doc":"d","fact":"refund in 14 days"}}}`)
	got := ask("a3", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agenttx_read","arguments":{"doc":"d"}}}`)
	text := got[0]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "pay in 30 days") || !strings.Contains(text, "refund in 14 days") {
		t.Fatalf("a line was lost: %s", text)
	}
	stale := ask("a3", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"agenttx_write","arguments":{"doc":"d","base_version":0,"facts":["x"]}}}`)
	res := stale[0]["result"].(map[string]any)
	if res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "changedBy") {
		t.Fatalf("stale write not explained: %v", res)
	}
}

func TestClaimsBlockOthersUntilExpiryOrRelease(t *testing.T) {
	svc := NewService()
	clock := time.Now()
	svc.now = func() time.Time { return clock }
	h := svc.Handler()
	if code, _, _ := call(t, h, "POST", "/v1/docs/d/claims", "a1", "", `{"target":"payment terms","ttl_seconds":30}`); code != 200 {
		t.Fatalf("first claim got %d", code)
	}
	code, _, out := call(t, h, "POST", "/v1/docs/d/claims", "a2", "", `{"target":"payment terms"}`)
	if code != http.StatusConflict || out["holder"] != "a1" {
		t.Fatalf("second claim: %d %v", code, out)
	}
	if code, _, _ := call(t, h, "POST", "/v1/docs/d/claims", "a1", "", `{"target":"payment terms","ttl_seconds":30}`); code != 200 {
		t.Fatalf("the holder could not renew: %d", code)
	}
	if code, _, _ := call(t, h, "POST", "/v1/docs/d/release", "a2", "", `{"target":"payment terms"}`); code != http.StatusForbidden {
		t.Fatalf("a non-holder released a claim: %d", code)
	}
	clock = clock.Add(31 * time.Second) // lease runs out by itself
	if code, _, _ := call(t, h, "POST", "/v1/docs/d/claims", "a2", "", `{"target":"payment terms"}`); code != 200 {
		t.Fatalf("expired claim still blocked: %d", code)
	}
	call(t, h, "POST", "/v1/docs/d/release", "a2", "", `{"target":"payment terms"}`)
	if code, _, _ := call(t, h, "POST", "/v1/docs/d/claims", "a1", "", `{"target":"payment terms"}`); code != 200 {
		t.Fatalf("released claim still blocked: %d", code)
	}
}

func TestClaimsDoNotBlockWrites(t *testing.T) {
	h := NewService().Handler()
	call(t, h, "POST", "/v1/docs/d/claims", "a1", "", `{"target":"x"}`)
	if code, _, _ := call(t, h, "PUT", "/v1/docs/d", "a2", "0", `{"facts":["a"]}`); code != 200 {
		t.Fatalf("a claim blocked a write: %d (claims are advisory)", code)
	}
}

func TestRemovalIsHeldUntilApprovedAndAddingIsNot(t *testing.T) {
	h := NewService().Handler()
	call(t, h, "PUT", "/v1/docs/d", "a1", "0", `{"facts":["keep","drop me"]}`)
	call(t, h, "PUT", "/v1/docs/d/policy", "ops", "", `{"approve_removals":true}`)
	if code, _, _ := call(t, h, "PUT", "/v1/docs/d", "a2", "1", `{"facts":["keep","drop me","new"]}`); code != 200 {
		t.Fatalf("an addition was held: %d", code)
	}
	code, _, held := call(t, h, "PUT", "/v1/docs/d", "a3", "2", `{"facts":["keep","new"]}`)
	if code != http.StatusAccepted || held["status"] != "pending" {
		t.Fatalf("a removal was not held: %d %v", code, held)
	}
	_, _, doc := call(t, h, "GET", "/v1/docs/d", "a3", "", "")
	if len(doc["facts"].([]any)) != 3 {
		t.Fatalf("a held write changed the document: %v", doc)
	}
	if code, _, out := call(t, h, "POST", "/v1/approvals/1/approve", "ops", "", ""); code != 200 || out["status"] != "approved" {
		t.Fatalf("approve: %d %v", code, out)
	}
	_, _, doc = call(t, h, "GET", "/v1/docs/d", "a3", "", "")
	if len(doc["facts"].([]any)) != 2 {
		t.Fatalf("approved removal not applied: %v", doc)
	}
}

func TestApprovalGoesStaleIfDocumentMovedAndRejectDiscards(t *testing.T) {
	h := NewService().Handler()
	call(t, h, "PUT", "/v1/docs/d", "a1", "0", `{"facts":["a","b"]}`)
	call(t, h, "PUT", "/v1/docs/d/policy", "ops", "", `{"approve_removals":true}`)
	call(t, h, "PUT", "/v1/docs/d", "a2", "1", `{"facts":["a"]}`) // held as approval 1
	call(t, h, "PUT", "/v1/docs/d", "a3", "1", `{"facts":["a","b","c"]}`)
	if code, _, out := call(t, h, "POST", "/v1/approvals/1/approve", "ops", "", ""); code != http.StatusConflict || out["status"] != "stale" {
		t.Fatalf("stale approval: %d %v", code, out)
	}
	call(t, h, "PUT", "/v1/docs/d", "a2", "2", `{"facts":["a","c"]}`) // held as approval 2
	if code, _, out := call(t, h, "POST", "/v1/approvals/2/reject", "ops", "", ""); code != 200 || out["status"] != "rejected" {
		t.Fatalf("reject: %d %v", code, out)
	}
	_, _, doc := call(t, h, "GET", "/v1/docs/d", "x", "", "")
	if len(doc["facts"].([]any)) != 3 {
		t.Fatalf("a rejected write changed the document: %v", doc)
	}
}

func TestAuthorsAndPolicySurviveRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := NewServiceAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	call(t, h, "PUT", "/v1/docs/brief/policy", "ops", "", `{"approve_removals":true,"merge_additions":false}`)
	call(t, h, "PUT", "/v1/docs/brief", "alice", "0", `{"facts":["pay in 30 days"]}`)
	s.Close()

	s2, err := NewServiceAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	h2 := s2.Handler()
	_, _, pol := call(t, h2, "GET", "/v1/docs/brief/policy", "ops", "", "")
	if pol["approve_removals"] != true || pol["merge_additions"] != false {
		t.Fatalf("policy not restored: %v", pol)
	}
	// A stale write based on version 0 must still be told that alice changed it.
	code, _, out := call(t, h2, "PUT", "/v1/docs/brief", "bob", "0", `{"facts":["refund in 14 days"]}`)
	by, _ := out["changedBy"].([]any)
	if code != http.StatusConflict {
		t.Fatalf("got %d, want 409", code)
	}
	if len(by) != 1 || by[0] != "alice" {
		t.Fatalf("changedBy = %v, want [alice]", by)
	}
}
