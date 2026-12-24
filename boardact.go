package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// action is a click on the board.
type action struct {
	Kind     string `json:"kind"` // answer, discard, restore, resync, tracker or open
	Question string `json:"question,omitempty"`
	Coord    string `json:"coord,omitempty"`
	Session  string `json:"session,omitempty"`
	Text     string `json:"text,omitempty"`
}

// find checks an action against the board the page shows.
func (a action) find(b Board) (q Question, c Coord, err error) {
	switch a.Kind {
	case "answer", "discard", "restore":
		list := b.Questions
		if a.Kind == "restore" {
			list = b.Discarded
		}
		for _, q := range list {
			if q.ID != a.Question {
				continue
			}
			if a.Kind == "answer" {
				if !q.Answerable {
					return q, c, errors.New("this question can only be answered in its session")
				}
				if n := utf8.RuneCountInString(strings.TrimSpace(a.Text)); n == 0 || n > maxAnswer {
					return q, c, fmt.Errorf("an answer needs 1 to %d characters", maxAnswer)
				}
			}
			return q, c, nil
		}
		return q, c, errors.New("this question is no longer open")
	case "resync", "tracker":
		for _, c := range b.Coords {
			if c.ID == a.Coord {
				if a.Kind == "tracker" && !c.Listening {
					return q, c, errors.New("this session is not listening for the board")
				}
				return q, c, nil
			}
		}
		return q, c, errors.New("this coordination is no longer on the board")
	case "open":
		for _, c := range b.Coords {
			if c.ID == a.Session {
				return q, c, nil
			}
		}
		for _, q := range b.Questions {
			if q.Session == a.Session {
				return q, c, nil
			}
		}
		return q, c, errors.New("this session is no longer on the board")
	}
	return q, c, fmt.Errorf("unknown action %q", a.Kind)
}

// act carries out a click and returns what to tell the user.
func (r *boardReader) act(b Board, a action) (string, error) {
	q, c, err := a.find(b)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	switch a.Kind {
	case "open":
		// The board opens it, because some browsers drop claude:// links
		// without a word.
		if err := openCmd(sessionLink(a.Session)).Run(); err != nil {
			return "", fmt.Errorf("could not open the session: %w", err)
		}
		return "Opened in the Claude app.", nil
	case "answer":
		m := message{Kind: "answer", Ask: q.Ask, Text: strings.TrimSpace(a.Text), At: now}
		return "Sent. The session has your answer.", deliver(r.inboxDir, q.Session, m, inboxTimeout)
	case "discard", "restore":
		r.mu.Lock()
		defer r.mu.Unlock()
		gone, err := r.discarded()
		if err != nil {
			return "", err
		}
		if a.Kind == "discard" {
			gone[q.ID] = now
		} else {
			delete(gone, q.ID)
		}
		note := map[string]string{"discard": "Discarded here. The session was not told.", "restore": "Back on the board."}[a.Kind]
		return note, writeJSON(r.discardFile(), gone, os.Rename)
	case "resync":
		r.mu.Lock()
		for _, cli := range r.members[c.ID] {
			delete(r.transcripts, cli)
		}
		r.mu.Unlock()
		if !c.Listening {
			return "Read again from disk. The session is not listening, so it was not asked to report.", nil
		}
		return "Read again from disk, and the session is reporting its state.", deliver(r.inboxDir, c.ID, message{Kind: a.Kind, At: now}, inboxTimeout)
	}
	return "The session is refreshing its tracker.", deliver(r.inboxDir, c.ID, message{Kind: a.Kind, At: now}, inboxTimeout)
}

func (r *boardReader) discardFile() string { return inboxPath(r.inboxDir, "board", "discarded") }

func (r *boardReader) discarded() (map[string]int64, error) {
	gone := map[string]int64{}
	if err := readJSON(r.discardFile(), &gone); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("discarded questions not readable: %w", err)
	}
	return gone, nil
}

// mark says whether the board may answer q, and if not, why.
func (r *boardReader) mark(q *Question, state string) {
	w := listener(r.inboxDir, q.Session)
	switch {
	case approval.MatchString(q.Ask + "\n" + strings.Join(q.Choices, "\n")):
		q.Why = "This reads like an approval, so answer it in the session."
	case state == "" || w == nil || !sameText(w.Ask, q.Ask):
		q.Why = "This session is not listening for the board, so answer it there."
	default:
		q.Answerable = true
	}
}

// settle closes the open question if the session took an answer to it from the
// board. The same question asked again after that answer is a new one.
func (r *boardReader) settle(session string, t *transcript) {
	var m message
	if t.open == nil || readJSON(inboxPath(r.inboxDir, session, "done"), &m) != nil || m.Kind != "answer" || m.At < t.open.since || !sameText(m.Ask, t.open.ask) {
		return
	}
	if m.At >= t.open.asked {
		t.close(m.At)
		return
	}
	t.answered = append(t.answered, Span{t.open.since, m.At})
	t.open.since = t.open.asked
}

// demoActions lets the demo page react to clicks, in memory only.
type demoActions struct {
	mu             sync.Mutex // held by read and by act
	gone, answered map[string]bool
}

func (d *demoActions) read(now time.Time) Board {
	d.mu.Lock()
	defer d.mu.Unlock()
	b := demoBoard(now)
	open := b.Questions
	b.Questions = []Question{}
	for _, q := range open {
		switch {
		case d.gone[q.ID]:
			b.Discarded = append(b.Discarded, q)
		case !d.answered[q.ID]:
			b.Questions = append(b.Questions, q)
		}
	}
	return b
}

func (d *demoActions) act(b Board, a action) (string, error) {
	q, _, err := a.find(b)
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch a.Kind {
	case "answer":
		d.answered[q.ID] = true
	case "discard":
		d.gone[q.ID] = true
	case "restore":
		delete(d.gone, q.ID)
	}
	return "Demo: nothing was sent.", nil
}
