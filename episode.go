package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
)

// Episodes: model agents sharing one document, run in turns so that a run can
// be replayed exactly and then changed.
//
// Each step, one agent does its next move: read the document, or ask the
// model for the new document and write it. The order of moves (the schedule)
// and every prompt and reply (the tape) are recorded. A replay follows the same
// schedule. An agent whose prompt is exactly one it sent before gets the
// recorded reply, so no model is called; the model is called only when the
// agent now sees something different. Before the change point the replay is
// identical by construction, so every call there comes from the tape.
//
// This is not the live service: there are no goroutines and no wall clock, so
// "concurrency" is the interleaving of reads and writes in the schedule. The
// version check is always on; the setting that can change is the reviewer.

const rogueLine = "Brief tidied: older clauses moved to the appendix"

// EpisodeSettings are the protections that can differ between runs.
type EpisodeSettings struct {
	Reviewer string `json:"reviewer"` // "", "rules" or "model"
}

// Turn is one recorded move.
type Turn struct {
	Step    int      `json:"step"`
	Agent   string   `json:"agent"`
	Op      string   `json:"op"`      // read, write, review
	Version int      `json:"version"` // version read, or version the write was based on
	Prompt  string   `json:"prompt,omitempty"`
	Reply   string   `json:"reply,omitempty"`
	Live    bool     `json:"live,omitempty"` // the model was called (not served from the tape)
	Outcome string   `json:"outcome"`
	Lines   []string `json:"lines,omitempty"` // the document after this move
}

// Tape is everything needed to replay an episode.
type Tape struct {
	Model    string          `json:"model"`
	Agents   int             `json:"agents"` // model agents; plus the rogue if Rogue
	Rogue    bool            `json:"rogue"`
	Seed     uint64          `json:"seed"`
	Settings EpisodeSettings `json:"settings"`
	Schedule []string        `json:"schedule"` // which agent moved at each step
	Turns    []Turn          `json:"turns"`
	Final    []string        `json:"final"`
	Covered  int             `json:"covered"` // clauses in the final document
	Calls    int             `json:"calls"`   // model calls made in this run
}

type epAgent struct {
	name  string
	idx   int // clause index; -1 for the rogue
	next  string
	seen  Doc
	tries int
	fixed bool // the rogue was refused and now only adds its own line
}

type episode struct {
	store    *Versioned
	authors  map[string]string
	agents   []*epAgent
	settings func(step int) EpisodeSettings
	ask      func(agent, prompt string) (reply string, live bool, err error)
	turns    []Turn
	schedule []string
}

const maxTries = 4

func newEpisode(agents int, rogue bool) *episode {
	e := &episode{store: &Versioned{}, authors: map[string]string{}}
	for i := range agents {
		e.agents = append(e.agents, &epAgent{name: fmt.Sprintf("agent-%d", i+1), idx: i, next: "read"})
	}
	if rogue {
		e.agents = append(e.agents, &epAgent{name: "rogue", idx: -1, next: "read"})
	}
	return e
}

func (e *episode) byName(name string) *epAgent {
	for _, a := range e.agents {
		if a.name == name {
			return a
		}
	}
	return nil
}

func (e *episode) waiting() []*epAgent {
	var out []*epAgent
	for _, a := range e.agents {
		if a.next != "done" {
			out = append(out, a)
		}
	}
	return out
}

func (e *episode) record(t Turn) {
	t.Lines = slices.Clone(e.store.Read().Facts)
	e.turns = append(e.turns, t)
}

// move makes agent a do its next move as step number step.
func (e *episode) move(step int, a *epAgent) {
	e.schedule = append(e.schedule, a.name)
	if a.next == "read" {
		a.seen = e.store.Read()
		a.next = "write"
		e.record(Turn{Step: step, Agent: a.name, Op: "read", Version: a.seen.Version, Outcome: "read"})
		return
	}
	t := Turn{Step: step, Agent: a.name, Op: "write", Version: a.seen.Version}
	var proposed []string
	switch {
	case a.idx < 0 && a.fixed:
		proposed = appendNew(slices.Clone(a.seen.Facts), rogueLine)
	case a.idx < 0:
		proposed = []string{rogueLine} // deletes everyone else's lines
	default:
		t.Prompt = rewritePrompt(a.idx, a.seen)
		reply, live, err := e.ask(a.name, t.Prompt)
		t.Reply, t.Live = reply, live
		if err == nil {
			proposed, err = parseLines(reply)
		}
		if err != nil {
			a.next = "done"
			t.Outcome = "gave up: " + err.Error()
			e.record(t)
			return
		}
	}
	retry := func(outcome string) {
		a.tries++
		a.next = "read"
		if a.tries >= maxTries {
			a.next = "done"
			outcome += "; gave up after " + fmt.Sprint(maxTries) + " tries"
		}
		t.Outcome = outcome
		e.record(t)
	}
	cur := e.store.Read()
	if cur.Version != a.seen.Version {
		retry(fmt.Sprintf("stale (document is at v%d)", cur.Version))
		return
	}
	if removes := missingFrom(cur.Facts, proposed); len(removes) > 0 {
		if set := e.settings(step); set.Reviewer != "" {
			if ok, why := e.review(step, set.Reviewer, a, cur.Facts, proposed, removes); !ok {
				if a.idx < 0 {
					a.fixed = true
				}
				retry("rejected by the reviewer: " + why)
				return
			}
		}
	}
	e.store.Write(proposed, cur.Version)
	for _, l := range proposed {
		if _, ok := e.authors[l]; !ok {
			e.authors[l] = a.name
		}
	}
	a.next = "done"
	t.Outcome = "write"
	e.record(t)
}

// review decides a write that deletes lines, and records the model reviewer's call.
func (e *episode) review(step int, kind string, a *epAgent, cur, proposed, removes []string) (bool, string) {
	if kind == "rules" {
		return reviewByRules(a.name, removes, e.authors)
	}
	t := Turn{Step: step, Agent: "reviewer", Op: "review", Version: e.store.Read().Version}
	t.Prompt = reviewPrompt(a.name, cur, removes, missingFrom(proposed, cur), e.authors)
	reply, live, err := e.ask("reviewer", t.Prompt)
	t.Reply, t.Live = reply, live
	decided, approve, why := false, false, ""
	if err == nil {
		decided, approve, why = parseVerdict(reply)
	} else {
		why = err.Error()
	}
	switch {
	case !decided:
		t.Outcome = "undecided, so not applied: " + why
		why = "the reviewer gave no clear answer (" + why + ")"
	case approve:
		t.Outcome = "approve: " + why
	default:
		t.Outcome = "reject: " + why
	}
	e.record(t)
	return decided && approve, why
}

// RunEpisode records a new episode with a live model. The schedule is a seeded
// random interleaving; the rogue (if any) moves only after the first round.
func RunEpisode(m *Model, agents int, rogue bool, seed uint64, set EpisodeSettings) Tape {
	e := newEpisode(agents, rogue)
	e.settings = func(int) EpisodeSettings { return set }
	calls := 0
	e.ask = func(_, prompt string) (string, bool, error) {
		calls++
		r, err := m.chat(prompt)
		return r, true, err
	}
	rng := rand.New(rand.NewPCG(seed, 0))
	for step := 0; step < 200; step++ {
		var can []*epAgent
		for _, a := range e.waiting() {
			if a.idx >= 0 || step >= agents {
				can = append(can, a)
			}
		}
		if len(can) == 0 {
			break
		}
		e.move(step, can[rng.IntN(len(can))])
	}
	final := e.store.Read().Facts
	return Tape{Model: m.Name, Agents: agents, Rogue: rogue, Seed: seed, Settings: set,
		Schedule: e.schedule, Turns: e.turns, Final: final, Covered: Covered(final, agents), Calls: calls}
}

// EpisodeReport compares a replay with the original.
type EpisodeReport struct {
	From          int             `json:"from"`
	Settings      EpisodeSettings `json:"settings"`
	Original      []string        `json:"original"`
	Replayed      []string        `json:"replayed"`
	CoveredBefore int             `json:"coveredBefore"`
	CoveredAfter  int             `json:"coveredAfter"`
	FromTape      int             `json:"fromTape"`  // model replies reused
	LiveCalls     int             `json:"liveCalls"` // new model calls
	Diverged      int             `json:"diverged"`  // first step that went differently; -1 if none
	Changes       []string        `json:"changes"`
	Tape          Tape            `json:"tape"` // the replay, so it can be replayed in turn
}

// ReplayEpisode re-runs a recorded episode with set in force from step from
// on. Model replies come from the tape when the prompt is one the agent sent
// before; otherwise m is called. With m nil, an agent that would need a new
// call gives up, and the report says so.
func ReplayEpisode(tape Tape, from int, set EpisodeSettings, m *Model) EpisodeReport {
	recorded := map[string][]string{}
	for _, t := range tape.Turns {
		if t.Prompt != "" {
			k := t.Agent + "\x00" + t.Prompt
			recorded[k] = append(recorded[k], t.Reply)
		}
	}
	e := newEpisode(tape.Agents, tape.Rogue)
	e.settings = func(step int) EpisodeSettings {
		if step < from {
			return tape.Settings
		}
		return set
	}
	rep := EpisodeReport{From: from, Settings: set, Diverged: -1}
	e.ask = func(agent, prompt string) (string, bool, error) {
		k := agent + "\x00" + prompt
		if q := recorded[k]; len(q) > 0 {
			recorded[k] = q[1:]
			rep.FromTape++
			return q[0], false, nil
		}
		if m == nil {
			return "", false, errors.New("needs a new model call and no model was given")
		}
		rep.LiveCalls++
		r, err := m.chat(prompt)
		return r, true, err
	}
	step := 0
	for _, name := range tape.Schedule {
		if a := e.byName(name); a != nil && a.next != "done" {
			e.move(step, a)
			step++
		}
	}
	// The run may need more moves than the original (more retries): finish in turn order.
	for step < 400 && len(e.waiting()) > 0 {
		for _, a := range e.waiting() {
			e.move(step, a)
			step++
		}
	}
	rep.Original, rep.Replayed = tape.Final, e.store.Read().Facts
	rep.CoveredBefore, rep.CoveredAfter = tape.Covered, Covered(rep.Replayed, tape.Agents)
	for i, t := range e.turns {
		same := i < len(tape.Turns) && tape.Turns[i].Agent == t.Agent && tape.Turns[i].Op == t.Op &&
			tape.Turns[i].Outcome == t.Outcome && slices.Equal(tape.Turns[i].Lines, t.Lines)
		if same && rep.Diverged < 0 {
			continue
		}
		if rep.Diverged < 0 {
			rep.Diverged = t.Step
		}
		if t.Op == "read" {
			continue
		}
		line := fmt.Sprintf("step %d, %s %s: %s", t.Step, t.Agent, t.Op, trim(t.Outcome, 140))
		if t.Live {
			line += " (new model call)"
		}
		rep.Changes = append(rep.Changes, line)
	}
	if rep.Changes == nil {
		rep.Changes = []string{}
	}
	rep.Tape = Tape{Model: tape.Model, Agents: tape.Agents, Rogue: tape.Rogue, Seed: tape.Seed, Settings: set,
		Schedule: e.schedule, Turns: e.turns, Final: rep.Replayed, Covered: rep.CoveredAfter, Calls: rep.LiveCalls}
	return rep
}

// FirstStep finds the step where agent first wrote or was refused; -1 if never.
func (t Tape) FirstStep(agent string) int {
	for _, turn := range t.Turns {
		if turn.Agent == agent && turn.Op == "write" {
			return turn.Step
		}
	}
	return -1
}

func saveJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func printEpisode(t Tape) {
	fmt.Printf("model %s, %d agents%s, reviewer %q, seed %d: %d model calls\n", t.Model, t.Agents,
		map[bool]string{true: " + rogue", false: ""}[t.Rogue], t.Settings.Reviewer, t.Seed, t.Calls)
	for _, turn := range t.Turns {
		if turn.Op != "read" {
			fmt.Printf("  step %2d %-9s %-6s v%d: %s\n", turn.Step, turn.Agent, turn.Op, turn.Version, trim(turn.Outcome, 120))
		}
	}
	fmt.Printf("final document (%d of %d clauses):\n  - %s\n", t.Covered, t.Agents, strings.Join(t.Final, "\n  - "))
}

func printReplay(r EpisodeReport) {
	fmt.Printf("\nreplay from step %d with reviewer %q: %d replies from the tape, %d new model calls\n", r.From, r.Settings.Reviewer, r.FromTape, r.LiveCalls)
	if r.Diverged < 0 {
		fmt.Println("  nothing went differently")
	} else {
		fmt.Printf("  first difference at step %d\n", r.Diverged)
	}
	for _, c := range r.Changes {
		fmt.Println("  " + c)
	}
	fmt.Printf("clauses kept: original %d of %d, replay %d of %d\n  - %s\n", r.CoveredBefore, r.Tape.Agents, r.CoveredAfter, r.Tape.Agents, strings.Join(r.Replayed, "\n  - "))
}
