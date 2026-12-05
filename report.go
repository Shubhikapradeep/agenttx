package main

import (
	"fmt"
	"slices"
)

// Incident explains one lost fact using only what the trace recorded.
type Incident struct {
	Fact        string `json:"fact"`
	Author      int    `json:"author"`      // agent whose fact was lost
	SavedAt     int    `json:"savedAt"`     // version that first held the fact
	Overwriter  int    `json:"overwriter"`  // agent whose write removed it
	ReadVersion int    `json:"readVersion"` // version the overwriter had read
	LostAt      int    `json:"lostAt"`      // version without the fact
	Summary     string `json:"summary"`
}

// Explain finds every saved fact that is missing at the end, and the write that
// last removed it. A fact can disappear and come back when a writer holding an
// older copy that still contains it saves, so only the final state counts.
func Explain(events []Event) []Incident {
	type save struct{ author, version int }
	saved := map[string]save{}
	lost := map[string]Incident{}
	order := []string{}
	for _, e := range events {
		if e.Kind != "saved" {
			continue
		}
		if _, ok := saved[e.Fact]; !ok {
			saved[e.Fact] = save{e.Agent, e.Version}
			order = append(order, e.Fact)
		}
		for _, fact := range order {
			if slices.Contains(e.Facts, fact) {
				delete(lost, fact)
				continue
			}
			if _, already := lost[fact]; already {
				continue
			}
			s := saved[fact]
			lost[fact] = Incident{fact, s.author, s.version, e.Agent, e.BasedOn, e.Version,
				fmt.Sprintf("A%d saved %q in v%d. A%d wrote from its copy of v%d, which lacked it, so v%d removed it.",
					s.author+1, fact, s.version, e.Agent+1, e.BasedOn, e.Version)}
		}
	}
	incidents := []Incident{}
	for _, fact := range order {
		if i, ok := lost[fact]; ok {
			incidents = append(incidents, i)
		}
	}
	return incidents
}
