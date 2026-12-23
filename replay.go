package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Rewind and replay. Every write attempt on a document is recorded as an
// Action: who, which lines it added and removed, and what happened. A replay
// copies the document as it was just before one action into a new document,
// then re-applies that action and the ones after it under other settings (the
// approval gate, a reviewer, merging), and reports, step by step, what changed.
//
// What a replay assumes, so it is read correctly:
//   - Agents make the same edits as before. Their recorded edits are re-applied
//     as "add these lines, remove those"; no model is called again.
//   - A refused agent re-reads and adds its own lines (as the arena's agents do),
//     unless "retry_refused" is false.
//   - Only edits that landed or were held are replayed; refused stale attempts
//     were redone by their agent, and that redo is itself an action.
//   - The original document is never changed. Actions are kept in memory only.

// Action is one write attempt.
type Action struct {
	Seq        int      `json:"seq"`
	Agent      string   `json:"agent"`
	BasedOn    int      `json:"basedOn"` // version the agent said it read
	Onto       int      `json:"onto"`    // version that was current when it arrived
	Added      []string `json:"added"`
	Removed    []string `json:"removed"`
	Outcome    string   `json:"outcome"` // write, merged, held, stale, stopped
	ApprovalID int      `json:"approvalId,omitempty"`
	Decision   string   `json:"decision,omitempty"` // for held writes: pending, approved, rejected, stale
	DecidedBy  string   `json:"decidedBy,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

// record adds a write attempt to the document's actions. Edits that were not
// applied on top of the current version (stale, stopped) are measured against
// the version the agent read. The caller holds s.mu.
func (s *Service) record(d *svcDoc, agent string, basedOn int, cur Doc, facts []string, outcome string, approval int) {
	base := cur
	if outcome == "stale" || outcome == "stopped" {
		if b, ok := d.store.At(basedOn); ok {
			base = b
		}
	}
	d.actions = append(d.actions, Action{
		Seq: len(d.actions) + 1, Agent: agent, BasedOn: basedOn, Onto: cur.Version,
		Added: nonNil(missingFrom(facts, base.Facts)), Removed: nonNil(missingFrom(base.Facts, facts)),
		Outcome: outcome, ApprovalID: approval,
	})
}

func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

func (s *Service) listActions(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, nonNilActions(s.doc(r.PathValue("name")).actions))
}

func nonNilActions(a []Action) []Action {
	if a == nil {
		return []Action{}
	}
	return a
}

// ReplayOptions is the body of POST /v1/docs/{name}/replay. Unset settings
// keep the original document's current ones.
type ReplayOptions struct {
	From            int     `json:"from"`             // the action to rewind to (replayed from here on)
	As              string  `json:"as"`               // name of the new document; default <name>~replay-<n>
	ApproveRemovals *bool   `json:"approve_removals"` // hold writes that delete lines
	MergeAdditions  *bool   `json:"merge_additions"`
	Reviewer        *string `json:"reviewer"` // "rules" or "" (the model reviewer is live only)
	// Decide says what happens to a held write when no reviewer decides it:
	// "recorded" (default) reuses the human's decision if the original was
	// held too, otherwise leaves it pending (not applied); "approve" or "reject".
	Decide       string `json:"decide"`
	RetryRefused *bool  `json:"retry_refused"`
}

// ReplayStep compares one action in the original run with the replay.
type ReplayStep struct {
	Seq     int      `json:"seq"`
	Agent   string   `json:"agent"`
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
	Before  string   `json:"before"` // what happened originally
	After   string   `json:"after"`  // what happens in the replay
	Changed bool     `json:"changed"`
	Note    string   `json:"note,omitempty"`
	Lines   []string `json:"lines"` // the replayed document after this step
}

// ReplayReport is the comparison.
type ReplayReport struct {
	Doc        string       `json:"doc"`     // the new document
	From       int          `json:"from"`    // first replayed action
	Version    int          `json:"version"` // the copy starts from this version of the original
	Settings   policyOut    `json:"settings"`
	Start      []string     `json:"start"` // the document the replay starts from
	Steps      []ReplayStep `json:"steps"`
	Original   []string     `json:"original"` // final lines, original run
	Replayed   []string     `json:"replayed"` // final lines, replay
	LostBefore []string     `json:"lostBefore"`
	LostAfter  []string     `json:"lostAfter"`
	Assumes    string       `json:"assumes"`
}

func (s *Service) replay(w http.ResponseWriter, r *http.Request) {
	var o ReplayOptions
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&o); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `body must be JSON, e.g. {"from": 3, "reviewer": "rules"}`})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rep, err := s.Replay(r.PathValue("name"), o)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// replayed says whether an action is re-applied: edits that landed or were held.
func replayed(a Action) bool {
	return a.Outcome == "write" || a.Outcome == "merged" || a.Outcome == "held"
}

func describe(a Action) string {
	if a.Outcome != "held" {
		return a.Outcome
	}
	d := a.Decision
	if d == "" {
		d = "pending"
	}
	if a.DecidedBy != "" {
		return fmt.Sprintf("held, %s by %s", d, a.DecidedBy)
	}
	return "held, " + d
}

// Replay runs the comparison. The caller holds s.mu.
func (s *Service) Replay(name string, o ReplayOptions) (ReplayReport, error) {
	orig, ok := s.docs[name]
	if !ok || len(orig.actions) == 0 {
		return ReplayReport{}, fmt.Errorf("%s has no recorded actions to replay", name)
	}
	start := slices.IndexFunc(orig.actions, func(a Action) bool { return a.Seq >= max(o.From, 1) && replayed(a) })
	if start < 0 {
		return ReplayReport{}, fmt.Errorf("no write to replay at or after action %d", o.From)
	}
	if o.Reviewer != nil && *o.Reviewer != "" && *o.Reviewer != "rules" {
		return ReplayReport{}, fmt.Errorf(`replay supports the "rules" reviewer only; the model reviewer is live only`)
	}
	switch o.Decide {
	case "", "recorded", "approve", "reject":
	default:
		return ReplayReport{}, fmt.Errorf(`decide must be "recorded", "approve" or "reject"`)
	}
	version := orig.actions[start].Onto
	if o.As == "" {
		for n := 1; ; n++ {
			if _, taken := s.docs[fmt.Sprintf("%s~replay-%d", name, n)]; !taken {
				o.As = fmt.Sprintf("%s~replay-%d", name, n)
				break
			}
		}
	}
	if _, taken := s.docs[o.As]; taken {
		return ReplayReport{}, fmt.Errorf("a document called %s already exists", o.As)
	}

	// The copy: versions 1..version of the original, same authors. In memory.
	copyDoc := &svcDoc{store: &Versioned{}, claims: map[string]Claim{}, gate: orig.gate, merge: orig.merge, reviewer: orig.reviewer, reviewAdds: orig.reviewAdds}
	if copyDoc.reviewer == "model" {
		copyDoc.reviewer = "" // replays are deterministic; the model reviewer is live only
	}
	for v := 1; v <= version; v++ {
		d, _ := orig.store.At(v)
		copyDoc.store.Write(d.Facts, v-1)
		by := "unknown"
		if v-1 < len(orig.authors) {
			by = orig.authors[v-1]
		}
		copyDoc.authors = append(copyDoc.authors, by)
	}
	if o.ApproveRemovals != nil {
		copyDoc.gate = *o.ApproveRemovals
	}
	if o.MergeAdditions != nil {
		copyDoc.merge = *o.MergeAdditions
	}
	if o.Reviewer != nil {
		copyDoc.reviewer = *o.Reviewer
	}
	retry := o.RetryRefused == nil || *o.RetryRefused
	s.docs[o.As] = copyDoc

	rep := ReplayReport{Doc: o.As, From: orig.actions[start].Seq, Version: version,
		Settings: policyOut{copyDoc.gate, copyDoc.merge, copyDoc.reviewer, copyDoc.reviewAdds},
		Assumes:  "agents make the same edits as before; a refused agent re-reads and adds its own lines"}
	if !retry {
		rep.Assumes = "agents make the same edits as before; a refused agent gives up"
	}
	for _, a := range orig.actions[start:] {
		if !replayed(a) {
			continue
		}
		cur := copyDoc.store.Read()
		facts := applyEdit(cur.Facts, a.Added, a.Removed)
		step := ReplayStep{Seq: a.Seq, Agent: a.Agent, Added: a.Added, Removed: a.Removed, Before: describe(a)}
		removes := missingFrom(cur.Facts, facts)
		held := (copyDoc.gate || copyDoc.reviewer != "") && len(removes) > 0
		switch {
		case !held:
			copyDoc.store.Write(facts, cur.Version)
			copyDoc.authors = append(copyDoc.authors, a.Agent)
			step.After = "write"
		default:
			approve, by, why := false, "", ""
			switch {
			case copyDoc.reviewer == "rules":
				approve, why = reviewByRules(a.Agent, removes, lineAuthors(copyDoc))
				by = "reviewer (rules)"
			case o.Decide == "approve":
				approve, by = true, "replay setting"
			case o.Decide == "reject":
				by = "replay setting"
			case a.Outcome == "held" && a.Decision == "approved":
				approve, by = true, "recorded "+a.DecidedBy
			case a.Outcome == "held" && a.Decision != "":
				by = "recorded " + a.DecidedBy
			default:
				by, why = "nobody", "no recorded decision for this write, so it stays pending"
			}
			if approve {
				copyDoc.store.Write(facts, cur.Version)
				copyDoc.authors = append(copyDoc.authors, a.Agent)
				step.After = "held, approved by " + by
			} else {
				step.After = "held, rejected by " + by
				if by == "nobody" {
					step.After = "held, pending"
				}
				if retry && len(a.Added) > 0 {
					now := copyDoc.store.Read()
					if add := applyEdit(now.Facts, a.Added, nil); len(add) > len(now.Facts) {
						copyDoc.store.Write(add, now.Version)
						copyDoc.authors = append(copyDoc.authors, a.Agent)
						step.After += "; re-added its own lines"
					}
				}
			}
			step.Note = why
		}
		step.Changed = !sameOutcome(step.Before, step.After)
		step.Lines = nonNil(slices.Clone(copyDoc.store.Read().Facts))
		rep.Steps = append(rep.Steps, step)
	}

	// Lines lost: added by some replayed edit (or present at the start) but not in the end.
	startDoc, _ := orig.store.At(version)
	everyLine := slices.Clone(startDoc.Facts)
	for _, a := range orig.actions[start:] {
		if replayed(a) {
			everyLine = appendNew(everyLine, a.Added...)
		}
	}
	rep.Start = nonNil(slices.Clone(startDoc.Facts))
	rep.Original = orig.store.Read().Facts
	rep.Replayed = copyDoc.store.Read().Facts
	rep.LostBefore = nonNil(missingFrom(everyLine, rep.Original))
	rep.LostAfter = nonNil(missingFrom(everyLine, rep.Replayed))
	return rep, nil
}

// applyEdit removes lines and appends new ones, keeping the order of the rest.
func applyEdit(facts, added, removed []string) []string {
	var out []string
	for _, f := range facts {
		if !slices.Contains(removed, f) {
			out = append(out, f)
		}
	}
	return appendNew(out, added...)
}

func appendNew(list []string, lines ...string) []string {
	for _, l := range lines {
		if !slices.Contains(list, l) {
			list = append(list, l)
		}
	}
	return nonNil(list)
}

// sameOutcome compares what happened to the edit, not who decided: a write, a
// merge and an approval all mean the edit landed.
func sameOutcome(before, after string) bool {
	norm := func(s string) string {
		switch {
		case s == "merged" || s == "write":
			return "landed"
		case strings.HasPrefix(s, "held, approved"):
			return "landed"
		case strings.HasPrefix(s, "held, pending"):
			return "pending"
		case strings.HasPrefix(s, "held"):
			return "not applied"
		}
		return s
	}
	return norm(before) == norm(after)
}
