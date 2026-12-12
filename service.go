package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Service is AgentTx as a tool: shared documents that many agents read and write
// over HTTP. A write must say which version it read (If-Match). If the document
// has moved on, the write is refused and the agent is told who changed it.
//
//	GET  /v1/docs/{name}               read; the ETag header is the version
//	PUT  /v1/docs/{name}  If-Match: N  write {"facts": [...]}; 409 if stale
//	POST /v1/agents/{id}/stop          refuse every later write from this agent
//	POST /v1/agents/{id}/resume
//	GET  /v1/trace                     who read and wrote what, in order
//
// Claims (advisory leases, so agents avoid each other before wasting work):
//
//	POST /v1/docs/{name}/claims        {"target": "payment terms", "ttl_seconds": 60}; 409 names the holder
//	GET  /v1/docs/{name}/claims        active claims
//	POST /v1/docs/{name}/release       {"target": "payment terms"}; only the holder can release
//
// Approval gate (a human decides before risky writes land):
//
//	PUT  /v1/docs/{name}/policy        {"approve_removals": true}; writes that delete lines are held
//	GET  /v1/approvals                 held writes; GET /v1/approvals/{id} for one
//	POST /v1/approvals/{id}/approve    apply it if the document has not moved; 409 if it has
//	POST /v1/approvals/{id}/reject
//
// Agents identify themselves with the X-Agent header. It is a label, not
// authentication: run this on localhost or behind your own auth.
type Service struct {
	mu      sync.Mutex
	docs    map[string]*svcDoc
	stopped map[string]bool
	trace   []TraceEvent
	start   time.Time
	now     func() time.Time // replaced in tests
	pending map[int]*Approval
	nextID  int
}

// Claim is an advisory lease: it does not block writes, it tells other agents
// that someone is already working on a target.
type Claim struct {
	Agent   string    `json:"agent"`
	Target  string    `json:"target"`
	Expires time.Time `json:"expires"`
}

// Approval is a write held for a human.
type Approval struct {
	ID      int      `json:"id"`
	Doc     string   `json:"doc"`
	Agent   string   `json:"agent"`
	BasedOn int      `json:"basedOn"`
	Facts   []string `json:"facts"`
	Removes []string `json:"removes"`
	Status  string   `json:"status"` // pending, approved, rejected, stale
}

type svcDoc struct {
	store   *Versioned
	authors []string // authors[v-1] wrote version v
	claims  map[string]Claim
	gate    bool // hold writes that delete lines for approval
}

// TraceEvent is one request an agent made.
type TraceEvent struct {
	Ms      int64  `json:"ms"`
	Agent   string `json:"agent"`
	Doc     string `json:"doc"`
	Op      string `json:"op"`      // read, write, stale, stopped
	Version int    `json:"version"` // version read, or version the write was based on
	Now     int    `json:"now"`     // document version after the request
}

func NewService() *Service {
	return &Service{docs: map[string]*svcDoc{}, stopped: map[string]bool{}, start: time.Now(), now: time.Now, pending: map[int]*Approval{}}
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/docs/{name}", s.read)
	mux.HandleFunc("PUT /v1/docs/{name}", s.write)
	mux.HandleFunc("POST /v1/agents/{id}/stop", func(w http.ResponseWriter, r *http.Request) { s.setStopped(w, r, true) })
	mux.HandleFunc("POST /v1/agents/{id}/resume", func(w http.ResponseWriter, r *http.Request) { s.setStopped(w, r, false) })
	mux.HandleFunc("POST /v1/docs/{name}/claims", s.claim)
	mux.HandleFunc("GET /v1/docs/{name}/claims", s.claims)
	mux.HandleFunc("POST /v1/docs/{name}/release", s.release)
	mux.HandleFunc("PUT /v1/docs/{name}/policy", s.policy)
	mux.HandleFunc("GET /v1/approvals", s.approvals)
	mux.HandleFunc("GET /v1/approvals/{id}", s.approval)
	mux.HandleFunc("POST /v1/approvals/{id}/approve", func(w http.ResponseWriter, r *http.Request) { s.decide(w, r, true) })
	mux.HandleFunc("POST /v1/approvals/{id}/reject", func(w http.ResponseWriter, r *http.Request) { s.decide(w, r, false) })
	mux.HandleFunc("GET /v1/trace", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, http.StatusOK, s.trace)
	})
	return mux
}

func agentOf(r *http.Request) string {
	if a := strings.TrimSpace(r.Header.Get("X-Agent")); a != "" {
		return a
	}
	return "anonymous"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// doc returns the named document, creating it empty. The caller holds s.mu.
func (s *Service) doc(name string) *svcDoc {
	d, ok := s.docs[name]
	if !ok {
		d = &svcDoc{store: &Versioned{}, claims: map[string]Claim{}}
		s.docs[name] = d
	}
	return d
}

func (s *Service) log(agent, doc, op string, version, now int) {
	s.trace = append(s.trace, TraceEvent{time.Since(s.start).Milliseconds(), agent, doc, op, version, now})
}

func (s *Service) read(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, agent := r.PathValue("name"), agentOf(r)
	cur := s.doc(name).store.Read()
	s.log(agent, name, "read", cur.Version, cur.Version)
	w.Header().Set("ETag", strconv.Itoa(cur.Version))
	writeJSON(w, http.StatusOK, cur)
}

func (s *Service) write(w http.ResponseWriter, r *http.Request) {
	name, agent := r.PathValue("name"), agentOf(r)
	basedOn, err := strconv.Atoi(strings.Trim(r.Header.Get("If-Match"), `" `))
	if err != nil {
		writeJSON(w, http.StatusPreconditionRequired, map[string]string{"error": "send If-Match: <the version you read>"})
		return
	}
	var body struct{ Facts []string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil || body.Facts == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `body must be {"facts": [...]}`})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.doc(name)
	cur := d.store.Read()
	if s.stopped[agent] {
		s.log(agent, name, "stopped", basedOn, cur.Version)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "agent " + agent + " is stopped"})
		return
	}
	if d.gate && basedOn == cur.Version {
		if removes := missingFrom(cur.Facts, body.Facts); len(removes) > 0 {
			s.nextID++
			a := &Approval{ID: s.nextID, Doc: name, Agent: agent, BasedOn: basedOn, Facts: body.Facts, Removes: removes, Status: "pending"}
			s.pending[a.ID] = a
			s.log(agent, name, "held", basedOn, cur.Version)
			writeJSON(w, http.StatusAccepted, a)
			return
		}
	}
	if err := d.store.Write(body.Facts, basedOn); err != nil {
		s.log(agent, name, "stale", basedOn, cur.Version)
		// Tell the agent what it missed so it can re-read and retry.
		var by []string
		for v := basedOn; v < len(d.authors) && v >= 0; v++ {
			if !slices.Contains(by, d.authors[v]) {
				by = append(by, d.authors[v])
			}
		}
		w.Header().Set("ETag", strconv.Itoa(cur.Version))
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "stale write: the document changed since you read it", "yourVersion": basedOn,
			"current": cur, "changedBy": by,
		})
		return
	}
	d.authors = append(d.authors, agent)
	now := d.store.Read()
	s.log(agent, name, "write", basedOn, now.Version)
	w.Header().Set("ETag", strconv.Itoa(now.Version))
	writeJSON(w, http.StatusOK, now)
}

func (s *Service) setStopped(w http.ResponseWriter, r *http.Request, stop bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := r.PathValue("id")
	s.stopped[id] = stop
	writeJSON(w, http.StatusOK, map[string]string{"agent": id, "stopped": fmt.Sprint(stop)})
}

// missingFrom returns the lines of before that are not in after.
func missingFrom(before, after []string) []string {
	var gone []string
	for _, f := range before {
		if !slices.Contains(after, f) {
			gone = append(gone, f)
		}
	}
	return gone
}

func (s *Service) policy(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ApproveRemovals bool `json:"approve_removals"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `body must be {"approve_removals": true|false}`})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doc(r.PathValue("name")).gate = body.ApproveRemovals
	writeJSON(w, http.StatusOK, body)
}

func (s *Service) approvals(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []*Approval{}
	for id := 1; id <= s.nextID; id++ {
		if a := s.pending[id]; a != nil {
			list = append(list, a)
		}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) approval(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, _ := strconv.Atoi(r.PathValue("id"))
	if a := s.pending[id]; a != nil {
		writeJSON(w, http.StatusOK, a)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such approval"})
}

// decide applies or discards a held write. An approved write is only applied
// if the document has not moved since the agent read it; otherwise it is stale
// like any other write and the agent has to redo it.
func (s *Service) decide(w http.ResponseWriter, r *http.Request, approve bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, _ := strconv.Atoi(r.PathValue("id"))
	a := s.pending[id]
	if a == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such approval"})
		return
	}
	if a.Status != "pending" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "already " + a.Status})
		return
	}
	d := s.doc(a.Doc)
	if !approve {
		a.Status = "rejected"
		s.log(a.Agent, a.Doc, "rejected", a.BasedOn, d.store.Read().Version)
		writeJSON(w, http.StatusOK, a)
		return
	}
	if err := d.store.Write(a.Facts, a.BasedOn); err != nil {
		a.Status = "stale"
		s.log(a.Agent, a.Doc, "stale", a.BasedOn, d.store.Read().Version)
		writeJSON(w, http.StatusConflict, a)
		return
	}
	d.authors = append(d.authors, a.Agent)
	a.Status = "approved"
	s.log(a.Agent, a.Doc, "approved", a.BasedOn, d.store.Read().Version)
	writeJSON(w, http.StatusOK, a)
}

// live returns the claims that have not expired. The caller holds s.mu.
func (s *Service) live(d *svcDoc) []Claim {
	var out []Claim
	for k, c := range d.claims {
		if !c.Expires.After(s.now()) {
			delete(d.claims, k)
			continue
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Claim) int { return strings.Compare(a.Target, b.Target) })
	return out
}

func (s *Service) claim(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target string `json:"target"`
		TTL    int    `json:"ttl_seconds"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || strings.TrimSpace(body.Target) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `body must be {"target": "...", "ttl_seconds": 60}`})
		return
	}
	ttl := min(max(body.TTL, 1), 600)
	if body.TTL == 0 {
		ttl = 60
	}
	name, agent := r.PathValue("name"), agentOf(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.doc(name)
	s.live(d)
	cur := d.store.Read().Version
	if held, ok := d.claims[body.Target]; ok && held.Agent != agent {
		s.log(agent, name, "claim_denied", cur, cur)
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "already claimed", "holder": held.Agent, "expires": held.Expires,
			"secondsLeft": int(held.Expires.Sub(s.now()).Seconds()),
		})
		return
	}
	c := Claim{agent, body.Target, s.now().Add(time.Duration(ttl) * time.Second)}
	d.claims[body.Target] = c
	s.log(agent, name, "claim", cur, cur)
	writeJSON(w, http.StatusOK, c)
}

func (s *Service) claims(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.live(s.doc(r.PathValue("name")))
	if list == nil {
		list = []Claim{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) release(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target string `json:"target"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `body must be {"target": "..."}`})
		return
	}
	name, agent := r.PathValue("name"), agentOf(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.doc(name)
	s.live(d)
	held, ok := d.claims[body.Target]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such claim"})
		return
	}
	if held.Agent != agent {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "claim belongs to " + held.Agent})
		return
	}
	delete(d.claims, body.Target)
	cur := d.store.Read().Version
	s.log(agent, name, "release", cur, cur)
	writeJSON(w, http.StatusOK, map[string]string{"released": body.Target})
}
