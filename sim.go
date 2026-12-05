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
}

var facts = []string{
	"payment due in 30 days", "late fee is 2%", "renews every year", "60 day exit notice",
	"liability capped", "data stays in India", "support within 4 hours", "price locked 12 months",
	"audit once a year", "NDA lasts 5 years", "uptime is 99.9%", "refund in 14 days",
}

// Simulate runs scripted agents (no model needed) that each add one fact.
func Simulate(store Store, agents int, think time.Duration) Result {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		out   = Result{Agents: agents}
		start = time.Now()
	)
	name := func(i int) string {
		if i < len(facts) {
			return facts[i]
		}
		return fmt.Sprintf("clause %d", i+1)
	}
	// The caller holds mu, so the order of events matches the order of store operations.
	record := func(agent int, kind string, basedOn int, d Doc) {
		switch kind {
		case "rejected":
			out.Rejected++
		case "error":
			out.Errors++
		}
		out.Events = append(out.Events, Event{time.Since(start).Milliseconds(), agent, kind, d.Version, basedOn, d.Facts, name(agent)})
	}
	for i := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(rand.N(think)) // agents do not all arrive at once
			for range 200 {           // retry limit
				mu.Lock()
				doc := store.Read()
				record(i, "read", doc.Version, doc)
				mu.Unlock()

				time.Sleep(think/2 + rand.N(think)) // the "model" thinking

				mu.Lock()
				err := store.Write(append(doc.Facts, name(i)), doc.Version)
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
		if slices.Contains(final.Facts, name(i)) {
			out.Kept++
		}
	}
	out.Lost = agents - out.Kept
	out.Incidents = Explain(out.Events)
	return out
}
