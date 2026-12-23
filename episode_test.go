package main

import (
	"slices"
	"strings"
	"testing"
)

func TestEpisodeReplayWithNoChangeMakesNoModelCalls(t *testing.T) {
	m := rewriteModel(t, false)
	tape := RunEpisode(m, 4, true, 7, EpisodeSettings{})
	if tape.Calls == 0 {
		t.Fatal("the original run should call the model")
	}
	rep := ReplayEpisode(tape, 0, EpisodeSettings{}, nil) // no model: every reply must come from the tape
	if rep.LiveCalls != 0 || rep.Diverged != -1 {
		t.Fatalf("replay with no change: %d live calls, diverged at %d, changes %v", rep.LiveCalls, rep.Diverged, rep.Changes)
	}
	if !slices.Equal(rep.Replayed, tape.Final) || rep.FromTape != tape.Calls {
		t.Fatalf("replay %v (from tape %d) vs original %v (%d calls)", rep.Replayed, rep.FromTape, tape.Final, tape.Calls)
	}
}

func TestEpisodeReplayCallsTheModelOnlyAfterTheChange(t *testing.T) {
	m := rewriteModel(t, false)
	var tape Tape
	// Find a seed where the rogue's deletion lands and some agent writes after it.
	for seed := uint64(1); seed < 50; seed++ {
		tape = RunEpisode(m, 4, true, seed, EpisodeSettings{})
		if tape.Covered < 4 {
			break
		}
	}
	if tape.Covered == 4 {
		t.Fatal("no seed where the rogue costs clauses")
	}
	before := m.Calls.Load()
	from := tape.FirstStep("rogue")
	rep := ReplayEpisode(tape, from, EpisodeSettings{Reviewer: "rules"}, m)
	if rep.CoveredAfter != 4 {
		t.Fatalf("with the reviewer from step %d, want all 4 clauses, got %d: %v\n%v", from, rep.CoveredAfter, rep.Replayed, rep.Changes)
	}
	if rep.Diverged < from {
		t.Fatalf("diverged at %d, before the change at %d", rep.Diverged, from)
	}
	if int(m.Calls.Load()-before) != rep.LiveCalls {
		t.Fatalf("report says %d live calls, model saw %d", rep.LiveCalls, m.Calls.Load()-before)
	}
	// Every call before the change came from the tape.
	for _, turn := range rep.Tape.Turns {
		if turn.Step < from && turn.Live {
			t.Fatalf("step %d called the model before the change", turn.Step)
		}
	}
	if !slices.ContainsFunc(rep.Changes, func(c string) bool { return strings.Contains(c, "rogue write: rejected by the reviewer") }) {
		t.Fatalf("changes should show the rogue refused: %v", rep.Changes)
	}
	if !slices.Contains(rep.Replayed, rogueLine) {
		t.Fatal("the refused rogue should come back and add its own line only")
	}
}

func TestEpisodeReplayWithoutAModelSaysWhichAgentsNeededOne(t *testing.T) {
	m := rewriteModel(t, false)
	for seed := uint64(1); seed < 100; seed++ {
		tape := RunEpisode(m, 4, true, seed, EpisodeSettings{})
		rep := ReplayEpisode(tape, tape.FirstStep("rogue"), EpisodeSettings{Reviewer: "rules"}, nil)
		if rep.LiveCalls != 0 {
			t.Fatal("no model given, so no live calls")
		}
		if slices.ContainsFunc(rep.Changes, func(c string) bool { return strings.Contains(c, "needs a new model call") }) {
			return // an agent saw a different document, needed the model, and the report says so
		}
	}
	t.Fatal("no seed where an agent sees a different document after the change")
}

func TestEpisodeModelReviewerCallsAreTaped(t *testing.T) {
	m := rewriteModel(t, false)
	tape := RunEpisode(m, 3, true, 3, EpisodeSettings{})
	// A reviewer reply that is not APPROVE or REJECT leaves the write unapplied.
	rep := ReplayEpisode(tape, tape.FirstStep("rogue"), EpisodeSettings{Reviewer: "model"}, m)
	for _, turn := range rep.Tape.Turns {
		if turn.Op == "review" && !strings.HasPrefix(turn.Outcome, "undecided") {
			t.Fatalf("the fake model is not a reviewer, so it cannot decide: %q", turn.Outcome)
		}
	}
	if slices.Equal(rep.Replayed, []string{rogueLine}) {
		t.Fatal("an undecided review must not let the deletion through")
	}
}
