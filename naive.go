package main

import "sync"

// Naive is "last write wins". Each call is thread safe, yet facts still vanish.
type Naive struct {
	mu  sync.Mutex
	doc Doc
}

func (s *Naive) Read() Doc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Doc{s.doc.Version, append([]string(nil), s.doc.Facts...)}
}

func (s *Naive) Write(facts []string, basedOn int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doc = Doc{s.doc.Version + 1, append([]string(nil), facts...)}
	return nil
}
