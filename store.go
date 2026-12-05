package main

import "errors"

// Doc is the shared brief every agent edits: a list of facts.
type Doc struct {
	Version int      `json:"version"`
	Facts   []string `json:"facts"`
}

// Store is shared memory. An agent reads the whole document, thinks for a
// while, then writes the whole document back with its own fact added.
type Store interface {
	Read() Doc
	// Write saves facts. basedOn is the version the agent read.
	// It returns ErrStale if the write must be retried.
	Write(facts []string, basedOn int) error
}

var ErrStale = errors.New("stale write: the document changed since you read it")
