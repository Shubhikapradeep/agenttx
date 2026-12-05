package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNaiveStoreLosesFacts(t *testing.T) {
	r := Simulate(&Naive{}, 10, 20*time.Millisecond)
	if r.Lost == 0 {
		t.Fatal("expected last-write-wins to lose facts")
	}
}

func TestVersionedStoreKeepsEveryFact(t *testing.T) {
	r := Simulate(&Versioned{}, 10, 20*time.Millisecond)
	if r.Errors != 0 || r.Lost != 0 || r.Rejected == 0 || len(r.Incidents) != 0 {
		t.Fatalf("lost %d facts, rejected %d stale writes", r.Lost, r.Rejected)
	}
}

func TestStaleWriteIsRefused(t *testing.T) {
	s := &Versioned{}
	if err := s.Write([]string{"a"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Write([]string{"b"}, 0); !errors.Is(err, ErrStale) {
		t.Fatalf("got %v, want ErrStale", err)
	}
}

func TestEveryLostFactIsExplained(t *testing.T) {
	r := Simulate(&Naive{}, 10, 20*time.Millisecond)
	if len(r.Incidents) != r.Lost {
		t.Fatalf("%d facts lost but %d incidents", r.Lost, len(r.Incidents))
	}
	for _, i := range r.Incidents {
		if i.ReadVersion >= i.LostAt || i.LostAt <= i.SavedAt {
			t.Fatalf("impossible order of versions: %+v", i)
		}
	}
}

func TestStoreSurvivesRestartAndTornWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.log")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for v, facts := range [][]string{{"a"}, {"a", "b"}} {
		if err := s.Write(facts, v); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"version":3,"fac`) // crash in the middle of a write
	f.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if d := s.Read(); d.Version != 2 || len(d.Facts) != 2 {
		t.Fatalf("restored %+v", d)
	}
	if d, ok := s.At(1); !ok || len(d.Facts) != 1 {
		t.Fatalf("version 1 was %+v", d)
	}
	if err := s.Write([]string{"a", "b", "c"}, 2); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if d := s.Read(); d.Version != 3 {
		t.Fatalf("after second restart: %+v", d)
	}
}
