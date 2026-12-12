package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// The arena is a live match: several scripted agents write one shared document
// through the real AgentTx service over HTTP, and the page shows what happens.
// The agents are scripted (no model); only the protection differs per match.

var tributes = []string{"Ash", "Briar", "Cinder", "Dusk", "Ember", "Flint", "Gale", "Haze", "Ivy", "Jett", "Kestrel", "Lark"}

type Arena struct {
	svc  *Service
	mu   sync.Mutex
	m    match
	next int
}

type match struct {
	ID        int     `json:"id"`
	Doc       string  `json:"doc"`
	Mode      string  `json:"mode"` // none, version, claims
	Agents    []tribe `json:"agents"`
	Running   bool    `json:"running"`
	from      int     // index into the service trace where this match starts
	remaining int
}

type tribe struct {
	Name string `json:"name"`
	Fact string `json:"fact"`
}

func NewArena(svc *Service) *Arena { return &Arena{svc: svc} }

func (a *Arena) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /arena/start", a.start)
	mux.HandleFunc("GET /arena/state", a.state)
	return mux
}

func (a *Arena) start(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.URL.Query().Get("agents"))
	if err != nil || n < 2 || n > len(tributes) {
		n = 6
	}
	mode := r.URL.Query().Get("mode")
	if mode != "none" && mode != "claims" {
		mode = "version"
	}
	a.mu.Lock()
	if a.m.Running {
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a match is already running"})
		return
	}
	a.next++
	m := match{ID: a.next, Doc: fmt.Sprintf("arena-%d", a.next), Mode: mode, Running: true, remaining: n}
	for i := range n {
		m.Agents = append(m.Agents, tribe{tributes[i], factName(i)})
	}
	a.svc.mu.Lock()
	m.from = len(a.svc.trace)
	a.svc.mu.Unlock()
	a.m = m
	a.mu.Unlock()
	base := "http://" + r.Host
	for _, t := range m.Agents {
		go a.play(base, m, t)
	}
	writeJSON(w, http.StatusOK, m)
}

// play is one agent. In "none" mode it behaves like an unprotected store: it
// reads, thinks, then writes its stale copy on top of whatever is current.
func (a *Arena) play(base string, m match, t tribe) {
	defer func() {
		a.mu.Lock()
		if a.m.ID == m.ID {
			if a.m.remaining--; a.m.remaining == 0 {
				a.m.Running = false
			}
		}
		a.mu.Unlock()
	}()
	c := &http.Client{Timeout: 10 * time.Second}
	do := func(method, path, ifMatch string, body any) (int, []byte) {
		var rd io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, base+path, rd)
		req.Header.Set("X-Agent", t.Name)
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		res, err := c.Do(req)
		if err != nil {
			return 0, nil
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, data
	}
	time.Sleep(rand.N(3 * time.Second))
	for range 60 {
		if m.Mode == "claims" { // one token at a time: whoever holds the flag writes
			if code, _ := do("POST", "/v1/docs/"+m.Doc+"/claims", "", map[string]any{"target": "the pen", "ttl_seconds": 10}); code != 200 {
				time.Sleep(250*time.Millisecond + rand.N(250*time.Millisecond))
				continue
			}
		}
		_, raw := do("GET", "/v1/docs/"+m.Doc, "", nil)
		var cur Doc
		json.Unmarshal(raw, &cur)
		time.Sleep(1800*time.Millisecond + rand.N(2200*time.Millisecond)) // thinking, slow enough to watch
		write := cur.Version
		if m.Mode == "none" {
			_, raw := do("GET", "/v1/docs/"+m.Doc, "", nil) // take whatever version is current
			var now Doc
			json.Unmarshal(raw, &now)
			write = now.Version
		}
		code, _ := do("PUT", "/v1/docs/"+m.Doc, strconv.Itoa(write), map[string]any{"facts": append(cur.Facts, t.Fact)})
		if m.Mode == "claims" {
			do("POST", "/v1/docs/"+m.Doc+"/release", "", map[string]any{"target": "the pen"})
		}
		if code == 200 {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

type stateOut struct {
	Match  match        `json:"match"`
	Doc    Doc          `json:"doc"`
	Events []TraceEvent `json:"events"`
}

func (a *Arena) state(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	m := a.m
	a.mu.Unlock()
	if m.ID == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"match": nil})
		return
	}
	a.svc.mu.Lock()
	var ev []TraceEvent
	for _, e := range a.svc.trace[m.from:] {
		if e.Doc == m.Doc {
			ev = append(ev, e)
		}
	}
	doc := a.svc.doc(m.Doc).store.Read()
	a.svc.mu.Unlock()
	if ev == nil {
		ev = []TraceEvent{}
	}
	if m.Agents == nil {
		m.Agents = []tribe{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, stateOut{m, doc, ev})
}
