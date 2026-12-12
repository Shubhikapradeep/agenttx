package main

// Drop is an accepted write that removed clauses the previous version covered.
type Drop struct {
	Agent   int
	Version int   // the version this write created
	Clauses []int // clause numbers covered before and not after
}

// Dropped finds clauses that disappeared in an accepted write. A version check
// stops stale writes; it cannot stop a writer from leaving a line out of a
// fresh copy. Coverage is the same keyword check as Covered, so a line that is
// reworded but still mentions the clause's key is not counted as dropped.
func Dropped(events []Event, agents int) []Drop {
	covered := func(facts []string) []bool {
		out := make([]bool, agents)
		for c := range agents {
			for _, f := range facts {
				if covers(f, c) {
					out[c] = true
					break
				}
			}
		}
		return out
	}
	prev := make([]bool, agents)
	var drops []Drop
	for _, e := range events {
		if e.Kind != "saved" {
			continue
		}
		now := covered(e.Facts)
		var gone []int
		for c := range agents {
			if prev[c] && !now[c] {
				gone = append(gone, c+1)
			}
		}
		if len(gone) > 0 {
			drops = append(drops, Drop{e.Agent + 1, e.Version, gone})
		}
		prev = now
	}
	return drops
}
