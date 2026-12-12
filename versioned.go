package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
)

// Versioned refuses writes that are based on an old copy. If opened with a log
// file, every accepted version is appended to it before it becomes visible.
type Versioned struct {
	mu      sync.Mutex
	doc     Doc
	history []Doc
	log     *os.File
}

// Open restores a Versioned store from path, creating the file if needed.
// A half-written last line, left by a crash, is discarded.
func Open(path string) (*Versioned, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	s := &Versioned{log: f}
	if err := s.restore(); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}

func (s *Versioned) restore() error {
	r := bufio.NewReader(s.log)
	var good int64
	for {
		line, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		var d Doc
		if err := json.Unmarshal(line, &d); err != nil {
			return err
		}
		s.doc = d
		s.history = append(s.history, d)
		good += int64(len(line))
	}
	if err := s.log.Truncate(good); err != nil {
		return err
	}
	_, err := s.log.Seek(good, io.SeekStart)
	return err
}

// Close closes the log file, if there is one.
func (s *Versioned) Close() error {
	if s.log == nil {
		return nil
	}
	return s.log.Close()
}

func (s *Versioned) Read() Doc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Doc{s.doc.Version, append([]string{}, s.doc.Facts...)} // an empty document is [], not null
}

// At returns the document as it was at an earlier version.
func (s *Versioned) At(version int) (Doc, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version == 0 {
		return Doc{}, true
	}
	if version < 1 || version > len(s.history) {
		return Doc{}, false
	}
	d := s.history[version-1]
	return Doc{d.Version, slices.Clone(d.Facts)}, true
}

// Write saves facts only if the writer read the current version.
func (s *Versioned) Write(facts []string, basedOn int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if basedOn != s.doc.Version {
		return ErrStale
	}
	next := Doc{s.doc.Version + 1, slices.Clone(facts)}
	if s.log != nil {
		line, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if _, err := s.log.Write(append(line, '\n')); err != nil {
			return err
		}
		if err := s.log.Sync(); err != nil {
			return err
		}
	}
	s.doc = next
	s.history = append(s.history, next)
	return nil
}
