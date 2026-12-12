package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"
)

func arenaServer(t *testing.T) *httptest.Server {
	svc := NewService()
	mux := http.NewServeMux()
	mux.Handle("/v1/", svc.Handler())
	mux.Handle("/arena/", NewArena(svc).Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func arenaState(t *testing.T, url string) stateOut {
	res, err := http.Get(url + "/arena/state")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var st stateOut
	json.NewDecoder(res.Body).Decode(&st)
	return st
}

func waitFor(t *testing.T, what string, limit time.Duration, ok func() bool) {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// In gate mode the rogue's delete is held; rejecting it keeps every line.
func TestArenaGateReject(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a live match (about 20s)")
	}
	srv := arenaServer(t)
	if res, _ := http.Post(srv.URL+"/arena/start?agents=4&mode=gate", "", nil); res.StatusCode != 200 {
		t.Fatalf("start: %d", res.StatusCode)
	}
	var id int
	waitFor(t, "a held write", 40*time.Second, func() bool {
		for _, a := range arenaState(t, srv.URL).Approvals {
			if a.Status == "pending" {
				id = a.ID
				return true
			}
		}
		return false
	})
	http.Post(srv.URL+"/v1/approvals/"+strconv.Itoa(id)+"/reject", "", nil)
	var st stateOut
	waitFor(t, "the match to end", 60*time.Second, func() bool { st = arenaState(t, srv.URL); return !st.Match.Running })
	for _, a := range st.Match.Agents {
		if !slices.Contains(st.Doc.Facts, a.Fact) {
			t.Errorf("line from %s is missing after rejecting the delete: %v", a.Name, st.Doc.Facts)
		}
	}
}

// A stopped tribute's write is refused and the match still ends.
func TestArenaStop(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a live match")
	}
	srv := arenaServer(t)
	http.Post(srv.URL+"/arena/start?agents=3&mode=version", "", nil)
	http.Post(srv.URL+"/v1/agents/Ash/stop", "", nil)
	var st stateOut
	waitFor(t, "the match to end", 60*time.Second, func() bool { st = arenaState(t, srv.URL); return !st.Match.Running })
	if slices.Contains(st.Doc.Facts, st.Match.Agents[0].Fact) {
		t.Errorf("stopped agent's line got in: %v", st.Doc.Facts)
	}
	if len(st.Doc.Facts) != 2 {
		t.Errorf("want the other 2 lines, got %v", st.Doc.Facts)
	}
}
