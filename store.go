package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// The install records, keyed by org: what the hub made in each org, from
// which stack version, on which plan, and how far each step got. They hold no
// credential and no secret, and name the person who installed by their
// Infrared user id alone. They are a record, not the truth: what runs is read
// from Infrared each time a page asks.

type step struct {
	Name   string    `json:"name"`
	State  string    `json:"state"` // pending, running, done, failed, skipped
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at,omitzero"`
}

type installedPiece struct {
	Piece   string    `json:"piece"` // the stack's piece id: server, site
	World   string    `json:"world"` // the install's short name
	Title   string    `json:"title"` // the world's name
	Repo    string    `json:"repo"`  // owner/name
	Product string    `json:"product"`
	Zones   []string  `json:"zones"`
	State   string    `json:"state"` // installing, installed, failed
	Steps   []step    `json:"steps"`
	By      string    `json:"by"` // Infrared user id
	At      time.Time `json:"at"`
	Ref     string    `json:"ref"` // the template's ref
	Stack   string    `json:"stack"`
	Version int       `json:"version"`
	DryRun  bool      `json:"dryRun,omitempty"`
	// Settings the hub keeps applying while the person's pages poll.
	GameAddressVar string `json:"gameAddressVar,omitempty"`
	GameAddress    string `json:"gameAddress,omitempty"`
	Admin          string `json:"admin,omitempty"`
}

type orgRecord struct {
	Org     string            `json:"org"`
	Plan    string            `json:"plan"`
	Since   time.Time         `json:"since"`
	Pieces  []*installedPiece `json:"pieces"`
	Updated time.Time         `json:"updated"`
}

func (r *orgRecord) count(pieceID string) int {
	n := 0
	for _, p := range r.Pieces {
		if p.Piece == pieceID && p.State != "failed" && !p.DryRun {
			n++
		}
	}
	return n
}

func (r *orgRecord) find(world, pieceID string) *installedPiece {
	for _, p := range r.Pieces {
		if p.World == world && p.Piece == pieceID && !p.DryRun {
			return p
		}
	}
	return nil
}

func (r *orgRecord) worlds() []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range r.Pieces {
		if p.Piece == "server" && !p.DryRun && !seen[p.World] {
			seen[p.World] = true
			out = append(out, p.World)
		}
	}
	sort.Strings(out)
	return out
}

type store struct {
	mu   sync.Mutex
	path string
	Orgs map[string]*orgRecord `json:"orgs"`
}

func openStore(dir string) (*store, error) {
	s := &store{path: filepath.Join(dir, "installs.json"), Orgs: map[string]*orgRecord{}}
	b, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return s, os.MkdirAll(dir, 0o755)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, err
	}
	if s.Orgs == nil {
		s.Orgs = map[string]*orgRecord{}
	}
	return s, nil
}

// with runs f on an org's record, made on first use on the plan billing
// gives, and saves it.
func (s *store) with(org string, pl plan, f func(r *orgRecord) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.Orgs[org]
	if r == nil {
		r = &orgRecord{Org: org, Plan: pl.ID, Since: time.Now().UTC()}
		s.Orgs[org] = r
	}
	if err := f(r); err != nil {
		return err
	}
	r.Updated = time.Now().UTC()
	return s.saveLocked()
}

// view is a copy of an org's record, nil when the hub never installed there.
func (s *store) view(org string) *orgRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.Orgs[org]
	if r == nil {
		return nil
	}
	b, _ := json.Marshal(r)
	var c orgRecord
	json.Unmarshal(b, &c)
	return &c
}

func (s *store) saveLocked() error {
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
