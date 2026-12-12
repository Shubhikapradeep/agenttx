package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"
)

// Event is one thing that happened, replayed by the dashboard.
type Event struct {
	Ms      int64    `json:"ms"`
	Agent   int      `json:"agent"`
	Kind    string   `json:"kind"` // read, saved, rejected, error
	Version int      `json:"version"`
	BasedOn int      `json:"basedOn"` // version the agent had read
	Facts   []string `json:"facts"`
	Fact    string   `json:"fact"` // what this agent is trying to add
}

type Result struct {
	Agents    int        `json:"agents"`
	Kept      int        `json:"kept"`
	Lost      int        `json:"lost"`
	Rejected  int        `json:"rejected"`
	Errors    int        `json:"errors"`
	Events    []Event    `json:"events"`
	Incidents []Incident `json:"incidents"`
	Mode      string     `json:"mode,omitempty"`    // "model" when real model agents ran
	Model     string     `json:"model,omitempty"`   // model name
	Covered   int        `json:"covered,omitempty"` // clauses covered in the final brief (model runs only; keyword check)
}

var facts = []string{
	"payment due in 30 days", "late fee is 2%", "renews every year", "60 day exit notice",
	"liability capped", "data stays in India", "support within 4 hours", "price locked 12 months",
	"audit once a year", "NDA lasts 5 years", "uptime is 99.9%", "refund in 14 days",
}

// Simulate runs scripted agents (no model needed) that each add one fact.
func Simulate(store Store, agents int, think time.Duration) Result {
	return run(store, agents, think, func(i int, _ Doc) (string, error) {
		time.Sleep(think/2 + rand.N(think)) // the "model" thinking
		return factName(i), nil
	})
}

func factName(i int) string {
	if i < len(facts) {
		return facts[i]
	}
	return fmt.Sprintf("clause %d", i+1)
}

// Thinker is what an agent does between reading and writing: it returns the
// line this agent wants to add to the document it read.
type Thinker func(agent int, doc Doc) (string, error)

// Editor is like a Thinker, but returns the whole new document. The model, not
// our code, decides what stays in it.
type Editor func(agent int, doc Doc) ([]string, error)

// appendOnly makes our code do the merge: the agent only supplies its own line.
func appendOnly(think Thinker) Editor {
	return func(i int, doc Doc) ([]string, error) {
		line, err := think(i, doc)
		if err != nil {
			return nil, err
		}
		return append(slices.Clone(doc.Facts), line), nil
	}
}

// run races the agents against a store. Agents start within arrive of each other.
func run(store Store, agents int, arrive time.Duration, think Thinker) Result {
	return runEdit(store, agents, arrive, appendOnly(think))
}

// runEdit is run for agents that write back the whole document.
func runEdit(store Store, agents int, arrive time.Duration, edit Editor) Result {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		out   = Result{Agents: agents}
		start = time.Now()
	)
	lines := make([]string, agents) // what each agent last tried to add
	// The caller holds mu, so the order of events matches the order of store operations.
	record := func(agent int, kind string, basedOn int, d Doc) {
		switch kind {
		case "rejected":
			out.Rejected++
		case "error":
			out.Errors++
		}
		out.Events = append(out.Events, Event{time.Since(start).Milliseconds(), agent, kind, d.Version, basedOn, d.Facts, lines[agent]})
	}
	for i := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(rand.N(arrive)) // agents do not all arrive at once
			for range 200 {            // retry limit
				mu.Lock()
				doc := store.Read()
				record(i, "read", doc.Version, doc)
				mu.Unlock()

				facts, err := edit(i, doc)

				mu.Lock()
				if err != nil {
					record(i, "error", doc.Version, store.Read())
					mu.Unlock()
					return
				}
				lines[i] = added(doc.Facts, facts)
				err = store.Write(facts, doc.Version)
				kind := "saved"
				if errors.Is(err, ErrStale) {
					kind = "rejected"
				} else if err != nil {
					kind = "error"
				}
				record(i, kind, doc.Version, store.Read())
				mu.Unlock()
				if kind != "rejected" {
					return
				}
			}
		}()
	}
	wg.Wait()
	final := store.Read()
	for i := range agents {
		if lines[i] != "" && slices.Contains(final.Facts, lines[i]) {
			out.Kept++
		}
	}
	out.Lost = agents - out.Kept
	out.Incidents = Explain(out.Events)
	return out
}

// added is the line this agent contributed: the last line of its output that was
// not already in the document it read, or its last line if there is none.
func added(before, after []string) string {
	for i := len(after) - 1; i >= 0; i-- {
		if !slices.Contains(before, after[i]) {
			return after[i]
		}
	}
	return after[len(after)-1]
}
