package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
//	GET  /v1/docs                      every document with its version
//	GET  /v1/docs/{name}               read; the ETag header is the version
//	PUT  /v1/docs/{name}  If-Match: N  write {"facts": [...]}; 409 if stale
//	GET  /v1/docs/{name}/history       each version: who wrote it, lines added and removed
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
//	                                   {"merge_additions": true}; a stale write that only adds lines is merged
//	GET  /v1/docs/{name}/policy
//	GET  /v1/approvals                 held writes; GET /v1/approvals/{id} for one
//	POST /v1/approvals/{id}/approve    apply it if the document has not moved; 409 if it has
//	POST /v1/approvals/{id}/reject
//	PUT  /v1/docs/{name}/policy        {"reviewer": "rules"} or "model": a reviewer agent decides held writes
//
// Rewind and replay (see replay.go):
//
//	GET  /v1/docs/{name}/actions       every write attempt: who, lines added and removed, what happened
//	POST /v1/docs/{name}/replay        copy the document as it was before one action, re-apply the later
//	                                   actions under other settings, and compare the two runs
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
	dir     string // if set, each document is kept in dir/<name>.log and survives a restart
	model   *Model // if set, the "model" reviewer can be used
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
	Status  string   `json:"status"`              // pending, approved, rejected, stale
	By      string   `json:"decidedBy,omitempty"` // "human", "reviewer (rules)", "reviewer (model)"
	Reason  string   `json:"reason,omitempty"`
}

type svcDoc struct {
	store      *Versioned
	authors    []string // authors[v-1] wrote version v
	claims     map[string]Claim
	gate       bool     // hold writes that delete lines for approval
	merge      bool     // merge stale writes that only add lines
	reviewer   string   // "", "rules" or "model": decides held writes instead of a human
	reviewAdds bool     // also hold writes that add lines touching other agents' lines
	actions    []Action // every write attempt, for rewind and replay; kept in memory only
}

// TraceEvent is one request an agent made.
type TraceEvent struct {
	Ms      int64  `json:"ms"`
	Agent   string `json:"agent"`
	Doc     string `json:"doc"`
	Op      string `json:"op"`      // read, write, merged, stale, stopped, held, approved, rejected, claim, ...
	Version int    `json:"version"` // version read, or version the write was based on
	Now     int    `json:"now"`     // document version after the request
}

func NewService() *Service {
	return &Service{docs: map[string]*svcDoc{}, stopped: map[string]bool{}, start: time.Now(), now: time.Now, pending: map[int]*Approval{}}
}

// NewServiceAt keeps documents in dir, one log file each, and loads the ones
// already there. Who wrote each version and each document's policy are saved in
// a small file next to the log; versions logged before that existed are
// attributed to "(before restart)". Claims are short leases and are not saved.
func NewServiceAt(dir string) (*Service, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := NewService()
	s.dir = dir
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		name, err := url.PathUnescape(strings.TrimSuffix(filepath.Base(f), ".log"))
		if err != nil {
			continue
		}
		if _, err := s.open(name); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
	}
	return s, nil
}

// Close closes the documents' log files.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.docs {
		d.store.Close()
	}
	return nil
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/docs", s.list)
	mux.HandleFunc("GET /v1/docs/{name}/history", s.history)
	mux.HandleFunc("GET /v1/docs/{name}/policy", s.getPolicy)
	mux.HandleFunc("GET /v1/docs/{name}/actions", s.listActions)
	mux.HandleFunc("POST /v1/docs/{name}/replay", s.replay)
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
	return validNames(mux)
}

// validNames turns away document names that are empty, very long or unprintable,
// before they reach a handler (and, with -data, the file system).
func validNames(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/v1/docs/"); ok {
			name, _, _ := strings.Cut(rest, "/")
			if n, err := url.PathUnescape(name); err != nil || n == "" || len(n) > 120 || strings.ContainsFunc(n, func(c rune) bool { return c < 32 || c == 127 }) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "document names are 1 to 120 printable characters"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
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
// If its log file cannot be opened the document still works, in memory only.
func (s *Service) doc(name string) *svcDoc {
	d, err := s.open(name)
	if err != nil {
		log.Printf("agenttx: %s is in memory only: %v", name, err)
	}
	return d
}

func (s *Service) open(name string) (*svcDoc, error) {
	if d, ok := s.docs[name]; ok {
		return d, nil
	}
	d := &svcDoc{store: &Versioned{}, claims: map[string]Claim{}}
	var err error
	if s.dir != "" {
		var v *Versioned
		if v, err = Open(filepath.Join(s.dir, url.PathEscape(name)+".log")); err == nil {
			d.store = v
			var m docMeta
			if b, rerr := os.ReadFile(s.metaPath(name)); rerr == nil && json.Unmarshal(b, &m) == nil {
				d.authors, d.gate, d.merge, d.reviewer, d.reviewAdds = m.Authors, m.Gate, m.Merge, m.Reviewer, m.ReviewAdds
			}
			// Versions with no saved author (older logs) are labelled as such.
			for len(d.authors) < v.Read().Version {
				d.authors = append(d.authors, "(before restart)")
			}
			d.authors = d.authors[:v.Read().Version]
		}
	}
	s.docs[name] = d
	return d, err
}

// docMeta is what is saved next to a document's log: who wrote each version
// and the document's policy. Claims are short leases, so they are not saved.
type docMeta struct {
	Authors    []string `json:"authors"`
	Gate       bool     `json:"approve_removals"`
	Merge      bool     `json:"merge_additions"`
	Reviewer   string   `json:"reviewer,omitempty"`
	ReviewAdds bool     `json:"review_additions,omitempty"`
}

func (s *Service) metaPath(name string) string {
	return filepath.Join(s.dir, url.PathEscape(name)+".meta.json")
}

// saveMeta writes the document's authors and policy. The caller holds s.mu.
// It writes to a temporary file and renames it, so a crash leaves the old copy.
func (s *Service) saveMeta(name string, d *svcDoc) {
	if s.dir == "" {
		return
	}
	b, err := json.Marshal(docMeta{d.authors, d.gate, d.merge, d.reviewer, d.reviewAdds})
	if err != nil {
		return
	}
	tmp := s.metaPath(name) + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, s.metaPath(name))
	}
}

// addAuthor records who wrote the version just written.
func (s *Service) addAuthor(name string, d *svcDoc, agent string) {
	d.authors = append(d.authors, agent)
	s.saveMeta(name, d)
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
		s.record(d, agent, basedOn, cur, body.Facts, "stopped", 0)
		s.log(agent, name, "stopped", basedOn, cur.Version)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "agent " + agent + " is stopped"})
		return
	}
	if (d.gate || d.reviewer != "") && basedOn == cur.Version {
		removes, adds := missingFrom(cur.Facts, body.Facts), missingFrom(body.Facts, cur.Facts)
		if needsReview(agent, cur.Facts, removes, adds, lineAuthors(d), d.reviewAdds) {
			s.nextID++
			a := &Approval{ID: s.nextID, Doc: name, Agent: agent, BasedOn: basedOn, Facts: body.Facts, Removes: removes, Status: "pending"}
			s.pending[a.ID] = a
			s.record(d, agent, basedOn, cur, body.Facts, "held", a.ID)
			s.log(agent, name, "held", basedOn, cur.Version)
			s.review(name, d, a)
			writeJSON(w, http.StatusAccepted, a)
			return
		}
	}
	if basedOn != cur.Version && d.merge {
		if merged, ok := s.mergeAdditions(d, cur, basedOn, body.Facts); ok {
			if err := d.store.Write(merged, cur.Version); err == nil {
				s.record(d, agent, basedOn, cur, merged, "merged", 0)
				s.addAuthor(name, d, agent)
				now := d.store.Read()
				s.log(agent, name, "merged", basedOn, now.Version)
				w.Header().Set("ETag", strconv.Itoa(now.Version))
				writeJSON(w, http.StatusOK, map[string]any{"version": now.Version, "facts": now.Facts, "merged": true, "yourVersion": basedOn})
				return
			}
		}
	}
	if err := d.store.Write(body.Facts, basedOn); err != nil {
		s.record(d, agent, basedOn, cur, body.Facts, "stale", 0)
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
	s.record(d, agent, basedOn, cur, body.Facts, "write", 0)
	s.addAuthor(name, d, agent)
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

// mergeAdditions handles a stale write that only adds lines to the version it
// was based on: it puts the new lines on top of the current document. A write
// that removes or rewrites any line is not merged; the caller refuses it.
func (s *Service) mergeAdditions(d *svcDoc, cur Doc, basedOn int, facts []string) ([]string, bool) {
	base, ok := d.store.At(basedOn)
	if !ok || basedOn > cur.Version || len(missingFrom(base.Facts, facts)) > 0 {
		return nil, false
	}
	merged := slices.Clone(cur.Facts)
	for _, f := range facts {
		if !slices.Contains(base.Facts, f) && !slices.Contains(merged, f) {
			merged = append(merged, f)
		}
	}
	return merged, true
}

func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	type entry struct {
		Name    string `json:"name"`
		Version int    `json:"version"`
		Lines   int    `json:"lines"`
	}
	out := []entry{}
	for name, d := range s.docs {
		cur := d.store.Read()
		out = append(out, entry{name, cur.Version, len(cur.Facts)})
	}
	slices.SortFunc(out, func(a, b entry) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, out)
}

// history lists the last versions of a document (?last=N, default 20): who
// wrote each one and which lines it added and removed.
func (s *Service) history(w http.ResponseWriter, r *http.Request) {
	last, err := strconv.Atoi(r.URL.Query().Get("last"))
	if err != nil || last < 1 {
		last = 20
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.doc(r.PathValue("name"))
	type change struct {
		Version int      `json:"version"`
		By      string   `json:"by"`
		Added   []string `json:"added"`
		Removed []string `json:"removed"`
	}
	out := []change{}
	cur := d.store.Read().Version
	for v := max(1, cur-last+1); v <= cur; v++ {
		before, _ := d.store.At(v - 1)
		after, _ := d.store.At(v)
		by := "unknown"
		if v-1 < len(d.authors) {
			by = d.authors[v-1]
		}
		added := missingFrom(after.Facts, before.Facts)
		removed := missingFrom(before.Facts, after.Facts)
		if added == nil {
			added = []string{}
		}
		if removed == nil {
			removed = []string{}
		}
		out = append(out, change{v, by, added, removed})
	}
	writeJSON(w, http.StatusOK, out)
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

type policyOut struct {
	ApproveRemovals bool   `json:"approve_removals"`
	MergeAdditions  bool   `json:"merge_additions"`
	Reviewer        string `json:"reviewer"`
	ReviewAdditions bool   `json:"review_additions"`
}

// policy changes only the settings the body names.
func (s *Service) policy(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ApproveRemovals *bool   `json:"approve_removals"`
		MergeAdditions  *bool   `json:"merge_additions"`
		Reviewer        *string `json:"reviewer"`
		ReviewAdditions *bool   `json:"review_additions"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || (body.ApproveRemovals == nil && body.MergeAdditions == nil && body.Reviewer == nil && body.ReviewAdditions == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `body must set "approve_removals", "merge_additions", "review_additions" (true or false) and/or "reviewer" ("rules", "model" or "")`})
		return
	}
	if body.Reviewer != nil && !validReviewer(*body.Reviewer) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `reviewer must be "rules", "model" or ""`})
		return
	}
	if body.Reviewer != nil && *body.Reviewer == "model" && s.model == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the model reviewer needs the server started with -model"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := r.PathValue("name")
	d := s.doc(name)
	if body.ApproveRemovals != nil {
		d.gate = *body.ApproveRemovals
	}
	if body.MergeAdditions != nil {
		d.merge = *body.MergeAdditions
	}
	if body.Reviewer != nil {
		d.reviewer = *body.Reviewer
	}
	if body.ReviewAdditions != nil {
		d.reviewAdds = *body.ReviewAdditions
	}
	s.saveMeta(name, d)
	writeJSON(w, http.StatusOK, policyOut{d.gate, d.merge, d.reviewer, d.reviewAdds})
}

func (s *Service) getPolicy(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.doc(r.PathValue("name"))
	writeJSON(w, http.StatusOK, policyOut{d.gate, d.merge, d.reviewer, d.reviewAdds})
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
	if s.settle(a, approve, "human", "") == "stale" {
		writeJSON(w, http.StatusConflict, a)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// settle applies or discards a pending write and returns its new status. The
// caller holds s.mu.
func (s *Service) settle(a *Approval, approve bool, by, reason string) string {
	d := s.doc(a.Doc)
	a.By, a.Reason = by, reason
	switch {
	case !approve:
		a.Status = "rejected"
	case d.store.Write(a.Facts, a.BasedOn) != nil:
		a.Status = "stale"
	default:
		s.addAuthor(a.Doc, d, a.Agent)
		a.Status = "approved"
	}
	for i := range d.actions {
		if d.actions[i].ApprovalID == a.ID {
			d.actions[i].Decision, d.actions[i].DecidedBy, d.actions[i].Reason = a.Status, by, reason
		}
	}
	s.log(a.Agent, a.Doc, a.Status, a.BasedOn, d.store.Read().Version)
	return a.Status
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
