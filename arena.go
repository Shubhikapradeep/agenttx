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
	Mode      string  `json:"mode"`            // none, version, claims, gate, reviewer
	Rogue     string  `json:"rogue,omitempty"` // gate mode: the agent that tries to delete other lines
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
	if mode != "none" && mode != "claims" && mode != "gate" && mode != "reviewer" {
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
	if mode == "gate" || mode == "reviewer" {
		m.Rogue = m.Agents[n-1].Name
	}
	a.svc.mu.Lock()
	m.from = len(a.svc.trace)
	for _, t := range m.Agents { // a stop from an earlier match does not carry over
		delete(a.svc.stopped, t.Name)
	}
	d := a.svc.doc(m.Doc)
	d.gate = mode == "gate"
	if mode == "reviewer" {
		d.reviewer = "rules" // the rules reviewer decides the rogue's deletion, not a human
	}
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
	do := client(base, t.Name)
	if t.Name == m.Rogue && !a.tidy(do, m, t) {
		return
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
		if code == 200 || code == http.StatusForbidden { // written, or a human stopped this agent
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

type caller func(method, path, ifMatch string, body any) (int, []byte)

func client(base, agent string) caller {
	c := &http.Client{Timeout: 10 * time.Second}
	return func(method, path, ifMatch string, body any) (int, []byte) {
		var rd io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, base+path, rd)
		req.Header.Set("X-Agent", agent)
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
}

// tidy is the rogue in gate mode: once a few lines are in, it "cleans up" the
// document down to its own line. The gate holds that write until the person
// watching decides. It reports whether the rogue should go on and add its line
// the normal way (after a rejection).
func (a *Arena) tidy(do caller, m match, t tribe) bool {
	time.Sleep(4*time.Second + rand.N(2*time.Second))
	for range 20 {
		_, raw := do("GET", "/v1/docs/"+m.Doc, "", nil)
		var cur Doc
		json.Unmarshal(raw, &cur)
		time.Sleep(1200*time.Millisecond + rand.N(800*time.Millisecond))
		code, raw := do("PUT", "/v1/docs/"+m.Doc, strconv.Itoa(cur.Version), map[string]any{"facts": []string{t.Fact}})
		switch code {
		case http.StatusOK:
			return false // nothing to delete yet; its line is in
		case http.StatusForbidden:
			return false
		case http.StatusConflict:
			time.Sleep(400 * time.Millisecond)
			continue
		case http.StatusAccepted:
		default:
			return false
		}
		var held Approval
		json.Unmarshal(raw, &held)
		status := "pending"
		for deadline := time.Now().Add(90 * time.Second); status == "pending" && time.Now().Before(deadline); {
			time.Sleep(300 * time.Millisecond)
			_, raw := do("GET", "/v1/approvals/"+strconv.Itoa(held.ID), "", nil)
			var now Approval
			json.Unmarshal(raw, &now)
			status = now.Status
		}
		switch status {
		case "approved", "pending": // pending: nobody decided in time; the rogue leaves
			return false
		case "rejected":
			return true
		}
		// stale: the document moved while the write was held; try again
	}
	return false
}

type stateOut struct {
	Match     match        `json:"match"`
	Doc       Doc          `json:"doc"`
	Events    []TraceEvent `json:"events"`
	Approvals []Approval   `json:"approvals"`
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
	held := []Approval{}
	for id := 1; id <= a.svc.nextID; id++ {
		if p := a.svc.pending[id]; p != nil && p.Doc == m.Doc {
			held = append(held, *p)
		}
	}
	a.svc.mu.Unlock()
	if ev == nil {
		ev = []TraceEvent{}
	}
	if m.Agents == nil {
		m.Agents = []tribe{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, stateOut{m, doc, ev, held})
}
