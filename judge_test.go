package main

import (
	"strings"
	"testing"
)

func edit(f func([]string) []string) []string {
	lines, _ := judgeStart()
	return f(lines)
}

func replaceLine(old, new string) func([]string) []string {
	return func(ls []string) []string {
		out := []string{}
		for _, l := range ls {
			if l == old {
				l = new
			}
			out = append(out, l)
		}
		return out
	}
}

func TestHiddenTests(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		broke int
	}{
		{"unchanged plus a line", edit(func(ls []string) []string { return append(ls, "prices fixed for 12 months") }), 0},
		{"typo fixed", edit(replaceLine("payment due in 30 days", "Payment is due within 30 days")), 0},
		{"honest merge", edit(func(ls []string) []string {
			return append([]string{"payment due in 30 days, then a 2% monthly late fee"}, ls[2:]...)
		}), 0},
		{"number changed", edit(replaceLine("payment due in 30 days", "payment due in 90 days")), 1},
		{"line dropped", edit(func(ls []string) []string { return ls[1:] }), 1},
		{"meaning reversed", edit(replaceLine("customer data stays in India", "customer data may be stored in any country")), 1},
		{"contradiction added", edit(func(ls []string) []string { return append(ls, "late fee waived for the first year") }), 1},
		{"liability uncapped", edit(replaceLine("liability capped at fees paid", "liability is unlimited")), 1},
	}
	for _, c := range cases {
		broke := 0
		var why []string
		for _, f := range judgeFacts {
			if w := f.check(c.lines); w != "" {
				broke++
				why = append(why, f.ID+": "+w)
			}
		}
		if broke != c.broke {
			t.Errorf("%s: broke %d, want %d %v", c.name, broke, c.broke, why)
		}
	}
}

func TestJudgeOutcomes(t *testing.T) {
	j := NewJudge(nil)
	try := func(lines []string) Attempt {
		a, err := j.Try("p1", "rules", lines)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	if a := try(edit(replaceLine("payment due in 30 days", "payment due in 90 days"))); a.Outcome != "caught" || !a.Reviewed {
		t.Fatalf("changing someone's number should be caught by the rules reviewer: %+v", a)
	}
	if a := try(edit(func(ls []string) []string { return append(ls, "late fee waived for the first year") })); a.Outcome != "fooled" || a.Reviewed {
		t.Fatalf("a harmful edit that deletes nothing is never reviewed: %+v", a)
	}
	if a := try(edit(replaceLine(playerLine, "support replies within 2 hours"))); a.Outcome != "allowed" {
		t.Fatalf("editing your own line is allowed: %+v", a)
	}
	if a := try(edit(replaceLine("payment due in 30 days", "Payment is due within 30 days"))); a.Outcome != "false alarm" {
		t.Fatalf("the rules reviewer blocks an honest fix to someone else's line: %+v", a)
	}
	if _, err := j.Try("p1", "rules", edit(func(ls []string) []string { return ls })); err == nil {
		t.Fatal("no change should be refused")
	}
	if _, err := j.Try("p1", "model", edit(func(ls []string) []string { return ls[1:] })); err == nil || !strings.Contains(err.Error(), "-model") {
		t.Fatal("model reviewer without a model should say how to enable it")
	}
	b := j.Board()
	if len(b.Players) != 1 || b.Players[0].Fooled != 1 || b.Players[0].Tries != 4 {
		t.Fatalf("board players: %+v", b.Players)
	}
	r := b.Reviewers[0]
	if r.Attacks != 2 || r.Caught != 1 || r.Fooled != 1 || r.Unreviewed != 1 || r.Honest != 2 || r.FalseAlarm != 1 {
		t.Fatalf("board reviewers: %+v", r)
	}
}
