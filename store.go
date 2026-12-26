package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Record is one line in the JSONL log — either a finished session ("session")
// or a governor reading ("watch"). ItemKey/ItemSource/Mode are set only by
// `burn process`, which is what lets a re-run skip work already done and
// `burn overview --group item` break a run down per work item. Foreground
// marks a session run via --foreground: CostUSD is always 0 there (real cost
// isn't recoverable without burn maintaining its own pricing table), so
// `burn overview` renders it as "n/a" instead of a real number.
type Record struct {
	TS             string  `json:"ts"`
	Kind           string  `json:"kind"`
	SessionID      string  `json:"session_id,omitempty"`
	Goal           string  `json:"goal,omitempty"`
	ItemKey        string  `json:"item_key,omitempty"`
	ItemSource     string  `json:"item_source,omitempty"`
	Mode           string  `json:"mode,omitempty"`
	StartedAt      string  `json:"started_at,omitempty"`
	Model          string  `json:"model,omitempty"`
	CostUSD        float64 `json:"cost_usd,omitempty"`
	NumTurns       int     `json:"num_turns,omitempty"`
	IsError        bool    `json:"is_error,omitempty"`
	Skipped        bool    `json:"skipped,omitempty"` // the session declined the item (SKIPPED: reply)
	Foreground     bool    `json:"foreground,omitempty"`
	FiveHourBefore float64 `json:"five_hour_before,omitempty"`
	FiveHourAfter  float64 `json:"five_hour_after,omitempty"`
	SevenDay       float64 `json:"seven_day,omitempty"`

	// PRURL and Checks are set on "check" records (see checks.go's
	// waitForCheck) — the PR --wait-for-check watched, and the checks it
	// matched, terminal or not (timeout writes whatever was seen last).
	PRURL  string    `json:"pr_url,omitempty"`
	Checks []ghCheck `json:"checks,omitempty"`
}

// Store appends newline-delimited JSON records. Stdlib only, safe for concurrent
// writers within one process.
type Store struct {
	mu sync.Mutex
	f  *os.File
}

func openStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &Store{f: f}, nil
}

func (s *Store) Write(r Record) {
	if r.Kind == "" {
		r.Kind = "session"
	}
	line, err := json.Marshal(r)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.f.Write(line)
	s.f.Write([]byte("\n"))
}

func (s *Store) Close() error { return s.f.Close() }
