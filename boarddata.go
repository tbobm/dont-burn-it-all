package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Span is a [start, end] pair in unix seconds.
type Span [2]int64

// Question is something a session asked and nobody has answered yet.
type Question struct {
	ID      string   `json:"id"`
	Coord   string   `json:"coord"`
	Session string   `json:"session"`
	Title   string   `json:"title"`
	Link    string   `json:"link"`
	Ask     string   `json:"ask"`
	Context string   `json:"context,omitempty"`
	Choices []string `json:"choices,omitempty"`
	Since   int64    `json:"since"`

	Answerable bool   `json:"answerable"`    // from the board
	Why        string `json:"why,omitempty"` // when it is not
}

// Coord is one coordination: a session whose title matches, plus every session
// started from it, directly or not.
type Coord struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Link     string `json:"link"`
	State    string `json:"state"` // busy, idle or closed
	Last     int64  `json:"last,omitempty"`
	Recap    string `json:"recap,omitempty"`
	RecapAt  int64  `json:"recap_at,omitempty"`
	Children int    `json:"children"`
	Busy     []Span `json:"busy"`
	Kids     []Span `json:"kids"`
	Answered []Span `json:"answered"`
	Plan     *Plan  `json:"plan,omitempty"`

	Listening bool `json:"listening"` // takes messages from the board
}

// Board is everything the page shows.
type Board struct {
	Now       int64      `json:"now"`
	Window    int64      `json:"window"` // timeline length in seconds
	Prefix    string     `json:"title_prefix"`
	Coords    []Coord    `json:"coords"`
	Questions []Question `json:"questions"`
	Discarded []Question `json:"discarded,omitempty"` // still open, hidden by the reader
	Usage     *Usage     `json:"usage,omitempty"`
	Sessions  int        `json:"sessions"` // session files read
	Shown     int        `json:"shown"`    // of those, on the board
	Problems  []string   `json:"problems,omitempty"`
	Demo      bool       `json:"demo,omitempty"`
}

// Plan is what a coordinator reports about its own work with `burn emit`. The
// board shows it as is; everything else comes from the session files.
type Plan struct {
	Done        int          `json:"done"`
	Total       int          `json:"total"`
	Unit        string       `json:"unit,omitempty"`
	Blocker     string       `json:"blocker,omitempty"`
	Tracker     string       `json:"tracker,omitempty"`
	Todos       []string     `json:"todos,omitempty"`
	Workstreams []Workstream `json:"workstreams,omitempty"`
	At          int64        `json:"at,omitempty"` // set by burn emit
}

type Workstream struct {
	Title  string `json:"title"`
	Status string `json:"status"` // todo, running, blocked or done
	Done   int    `json:"done"`
	Total  int    `json:"total"`
	Next   string `json:"next,omitempty"`
}

func (p Plan) validate() error {
	if p.Total < 0 || p.Done < 0 || p.Done > p.Total {
		return fmt.Errorf("done must be between 0 and total (got %d of %d)", p.Done, p.Total)
	}
	if p.Tracker != "" && !strings.HasPrefix(p.Tracker, "https://") {
		return errors.New("tracker must be an https:// link")
	}
	for i, w := range p.Workstreams {
		if w.Title == "" {
			return fmt.Errorf("workstream %d has no title", i+1)
		}
		switch w.Status {
		case "todo", "running", "blocked", "done":
		default:
			return fmt.Errorf("workstream %q: status must be todo, running, blocked or done (got %q)", w.Title, w.Status)
		}
		if w.Total < 0 || w.Done < 0 || w.Done > w.Total {
			return fmt.Errorf("workstream %q: done must be between 0 and total", w.Title)
		}
	}
	return nil
}

// appSession is the part of a Claude desktop session file the board needs.
type appSession struct {
	ID              string `json:"sessionId"`
	CLI             string `json:"cliSessionId"`
	Title           string `json:"title"`
	Archived        bool   `json:"isArchived"`
	LineageDetached bool   `json:"lineageDetached"`
	SpawnedFrom     *struct {
		SessionID string `json:"sessionId"`
	} `json:"spawnedFrom"`
}

func (s appSession) parent() string {
	if s.SpawnedFrom == nil || s.LineageDetached {
		return ""
	}
	return s.SpawnedFrom.SessionID
}

type cachedSession struct {
	mod time.Time
	s   appSession
}

// boardReader turns local Claude files into a Board. It keeps what it already
// read, so each refresh costs only the lines added since the last one.
type boardReader struct {
	appDir    string // <app dir>/*/*/local_*.json
	claudeDir string // ~/.claude
	planDir   string
	inboxDir  string
	prefix    string
	window    time.Duration

	mu          sync.Mutex // held by read and by act
	sessions    map[string]cachedSession
	transcripts map[string]*transcript
	members     map[string][]string // coordinator id to transcript ids
	files       map[string][]string // transcript id to its copies
}

func newBoardReader(home, prefix string, window time.Duration) *boardReader {
	claude := filepath.Join(home, ".claude")
	return &boardReader{
		appDir:      filepath.Join(home, "Library", "Application Support", "Claude", "claude-code-sessions"),
		claudeDir:   claude,
		planDir:     filepath.Join(claude, "burn", "board"),
		inboxDir:    filepath.Join(claude, "burn", "inbox"),
		prefix:      prefix,
		window:      window,
		sessions:    map[string]cachedSession{},
		transcripts: map[string]*transcript{},
	}
}

func (r *boardReader) read(now time.Time) Board {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := Board{Now: now.Unix(), Window: int64(r.window.Seconds()), Prefix: r.prefix, Coords: []Coord{}, Questions: []Question{}}
	all := r.loadSessions(&b)
	b.Sessions = len(all)
	status := r.loadStatus()
	from := now.Add(-r.window).Unix()

	gone, err := r.discarded()
	if err != nil {
		b.Problems = append(b.Problems, err.Error())
	}
	r.members = map[string][]string{}
	r.files = map[string][]string{}
	paths, _ := filepath.Glob(filepath.Join(r.claudeDir, "projects", "*", "*.jsonl"))
	for _, p := range paths {
		cli := strings.TrimSuffix(filepath.Base(p), ".jsonl")
		r.files[cli] = append(r.files[cli], p)
	}
	roots, kids := r.families(all)
	r.warm(roots, kids)
	for _, root := range roots {
		c := Coord{ID: root.ID, Title: cleanTitle(root.Title, r.prefix), Link: sessionLink(root.ID), State: "closed", Busy: []Span{}, Kids: []Span{}, Answered: []Span{}}
		if s, ok := status[root.ID]; ok {
			c.State = s
			c.Listening = listener(r.inboxDir, root.ID) != nil
		}
		var kidSpans, answered []Span
		members := family(root, kids)
		b.Shown += len(members)
		for _, s := range members {
			r.members[root.ID] = append(r.members[root.ID], s.CLI)
			t, err := r.transcript(s.CLI)
			if errors.Is(err, errNoTranscript) && s.ID != root.ID {
				continue // a child that has not started has nothing to show
			}
			if err != nil {
				b.Problems = append(b.Problems, fmt.Sprintf("%s: %v", s.Title, err))
				continue
			}
			if s.ID == root.ID {
				c.Busy = clip(t.active, from)
				c.Last, c.Recap, c.RecapAt = t.last, t.recap, t.recapAt
			} else {
				kidSpans = append(kidSpans, clip(t.active, from)...)
			}
			r.settle(s.ID, t)
			answered = append(answered, clip(t.answered, from)...)
			if q := t.open; q != nil {
				open := Question{
					ID: fmt.Sprintf("%s:%d", s.ID, q.since), Coord: root.ID, Session: s.ID, Title: s.Title, Link: sessionLink(s.ID),
					Ask: q.ask, Context: q.context, Choices: q.choices, Since: q.since,
				}
				if _, ok := gone[open.ID]; ok {
					b.Discarded = append(b.Discarded, open)
					continue
				}
				r.mark(&open, status[s.ID])
				b.Questions = append(b.Questions, open)
			}
		}
		c.Children = len(members) - 1
		c.Kids, c.Answered = merge(kidSpans), merge(answered)
		plan, err := readPlan(filepath.Join(r.planDir, root.ID+".json"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			b.Problems = append(b.Problems, fmt.Sprintf("%s: plan not readable: %v", c.Title, err))
		}
		c.Plan = plan
		b.Coords = append(b.Coords, c)
	}
	sort.Slice(b.Questions, func(i, j int) bool {
		if b.Questions[i].Since != b.Questions[j].Since {
			return b.Questions[i].Since < b.Questions[j].Since
		}
		return b.Questions[i].ID < b.Questions[j].ID
	})
	// Longest wait first, then by title: lanes move only when a question is
	// asked or answered, never because a session did some work.
	oldest := map[string]int64{}
	for _, q := range b.Questions {
		if _, ok := oldest[q.Coord]; !ok {
			oldest[q.Coord] = q.Since
		}
	}
	sort.Slice(b.Coords, func(i, j int) bool {
		x, y := b.Coords[i], b.Coords[j]
		xs, xok := oldest[x.ID]
		ys, yok := oldest[y.ID]
		switch {
		case xok != yok:
			return xok
		case xs != ys:
			return xs < ys
		case x.Title != y.Title:
			return strings.ToLower(x.Title) < strings.ToLower(y.Title)
		}
		return x.ID < y.ID
	})
	return b
}

// families splits sessions into coordinators and children by parent id.
func (r *boardReader) families(all []appSession) (roots []appSession, kids map[string][]appSession) {
	kids = map[string][]appSession{}
	for _, s := range all {
		if s.Archived {
			continue
		}
		if strings.HasPrefix(strings.ToLower(s.Title), strings.ToLower(r.prefix)) {
			roots = append(roots, s)
		} else if p := s.parent(); p != "" {
			kids[p] = append(kids[p], s)
		}
	}
	return roots, kids
}

// family returns root and every session started from it, directly or not.
func family(root appSession, kids map[string][]appSession) []appSession {
	seen := map[string]bool{root.ID: true}
	out := []appSession{root}
	for i := 0; i < len(out); i++ {
		for _, k := range kids[out[i].ID] {
			if !seen[k.ID] {
				seen[k.ID] = true
				out = append(out, k)
			}
		}
	}
	return out
}

// explain says, for every session, whether the board shows it and why.
func (r *boardReader) explain() (rows [][2]string, problems []string) {
	var b Board
	all := r.loadSessions(&b)
	roots, kids := r.families(all)
	why := map[string]string{}
	for _, root := range roots {
		for _, s := range family(root, kids) {
			why[s.ID] = "shown, started from " + root.Title
		}
		why[root.ID] = "shown, coordinator"
	}
	for _, s := range all {
		reason := why[s.ID]
		switch {
		case reason != "":
		case s.Archived:
			reason = "hidden, archived"
		case s.parent() != "":
			reason = "hidden, started from a session that is not on the board"
		default:
			reason = fmt.Sprintf("hidden, title does not start with %q", r.prefix)
		}
		rows = append(rows, [2]string{s.Title, reason})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i][1] > rows[j][1] }) // shown first
	return rows, b.Problems
}

func cleanTitle(title, prefix string) string {
	if t := strings.TrimLeft(title[min(len(prefix), len(title)):], " :-"); t != "" {
		return t
	}
	return title
}

func sessionLink(id string) string { return "claude://claude.ai/epitaxy/" + id }

func (r *boardReader) loadSessions(b *Board) []appSession {
	paths, _ := filepath.Glob(filepath.Join(r.appDir, "*", "*", "local_*.json"))
	if len(paths) == 0 {
		b.Problems = append(b.Problems, "no Claude desktop sessions in "+r.appDir)
	}
	out := make([]appSession, 0, len(paths))
	bad := 0
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue // removed between the listing and now
		}
		c, ok := r.sessions[p]
		if !ok || !c.mod.Equal(fi.ModTime()) {
			var s appSession
			data, err := os.ReadFile(p)
			if err == nil {
				err = json.Unmarshal(data, &s)
			}
			// The file name is the id the links and plan files are built from.
			if err != nil || s.ID+".json" != filepath.Base(p) {
				bad++
				if ok { // half-written: keep the last good copy
					out = append(out, c.s)
				}
				continue
			}
			c = cachedSession{fi.ModTime(), s}
			r.sessions[p] = c
		}
		out = append(out, c.s)
	}
	if bad > 0 {
		b.Problems = append(b.Problems, fmt.Sprintf("%d session file(s) could not be read", bad))
	}
	return out
}

// loadStatus maps desktop session ids to busy/idle for processes still alive.
func (r *boardReader) loadStatus() map[string]string {
	out := map[string]string{}
	paths, _ := filepath.Glob(filepath.Join(r.claudeDir, "sessions", "*.json"))
	for _, p := range paths {
		var s struct {
			PID    int    `json:"pid"`
			Host   string `json:"hostSessionId"`
			Status string `json:"status"`
		}
		data, err := os.ReadFile(p)
		if err != nil || json.Unmarshal(data, &s) != nil || s.Host == "" || s.PID <= 0 {
			continue
		}
		if err := syscall.Kill(s.PID, 0); errors.Is(err, syscall.ESRCH) {
			continue
		}
		if s.Status == "busy" {
			out[s.Host] = "busy"
		} else if out[s.Host] == "" {
			out[s.Host] = "idle"
		}
	}
	return out
}

func readPlan(path string) (*Plan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	return &p, p.validate()
}

// --- transcripts ---

// activityGap joins events closer than this into one stretch of work.
const activityGap = 5 * 60

type openAsk struct {
	id, tool, ask, context string
	choices                []string
	since                  int64 // first asked
	asked                  int64 // last asked
}

// transcript is the running state of one session's JSONL file.
type transcript struct {
	path     string
	offset   int64
	active   []Span
	answered []Span
	open     *openAsk
	recap    string
	recapAt  int64
	last     int64
}

// warm opens transcripts not read yet, several at a time: a long history is
// hundreds of megabytes, and the wait is mostly disk.
func (r *boardReader) warm(roots []appSession, kids map[string][]appSession) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	started := map[string]bool{}
	for _, root := range roots {
		for _, s := range family(root, kids) {
			mu.Lock()
			known := r.transcripts[s.CLI] != nil
			mu.Unlock()
			if known || started[s.CLI] {
				continue
			}
			started[s.CLI] = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				slots <- struct{}{}
				defer func() { <-slots }()
				t, err := r.openTranscript(s.CLI)
				if err == nil {
					err = t.update()
				}
				if err == nil { // otherwise read() meets the same error and reports it
					mu.Lock()
					r.transcripts[s.CLI] = t
					mu.Unlock()
				}
			}()
		}
	}
	wg.Wait()
}

var errNoTranscript = errors.New("no transcript yet")

func (r *boardReader) transcript(cli string) (*transcript, error) {
	t := r.transcripts[cli]
	if t == nil || (len(r.files[cli]) > 1 && newest(r.files[cli]) != t.path) {
		var err error
		if t, err = r.openTranscript(cli); err != nil {
			return nil, err
		}
		r.transcripts[cli] = t
	}
	if err := t.update(); err != nil {
		delete(r.transcripts, cli)
		return nil, err
	}
	return t, nil
}

func (r *boardReader) openTranscript(cli string) (*transcript, error) {
	path := newest(r.files[cli])
	if path == "" {
		return nil, errNoTranscript
	}
	return &transcript{path: path}, nil
}

// newest picks the copy in use: a session that changes folder goes on in a new
// file and leaves the old one behind.
func newest(paths []string) (best string) {
	var top os.FileInfo
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if top == nil || fi.ModTime().After(top.ModTime()) || (fi.ModTime().Equal(top.ModTime()) && fi.Size() > top.Size()) {
			best, top = p, fi
		}
	}
	return best
}

// update reads the complete lines added since the last call.
func (t *transcript) update() error {
	f, err := os.Open(t.path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() < t.offset { // rewritten: start over
		*t = transcript{path: t.path}
	}
	if fi.Size() == t.offset {
		return nil
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return err
	}
	br := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if err == io.EOF {
			return nil // a line still being written is read next time
		}
		if err != nil {
			return err
		}
		t.offset += int64(len(line))
		t.apply(line)
	}
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
}

func (t *transcript) apply(line []byte) {
	// Cheap filter: most bytes are attachments and snapshots the board ignores.
	if !bytes.Contains(line, []byte(`"type":"user"`)) && !bytes.Contains(line, []byte(`"type":"assistant"`)) {
		return
	}
	var e struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Sidechain bool      `json:"isSidechain"`
		Meta      bool      `json:"isMeta"`
		Summary   bool      `json:"isCompactSummary"`
		Origin    *struct {
			Kind string `json:"kind"`
		} `json:"origin"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil || e.Sidechain || e.Timestamp.IsZero() || (e.Type != "user" && e.Type != "assistant") {
		return
	}
	at := e.Timestamp.Unix()
	var text string
	var blocks []block
	if json.Unmarshal(e.Message.Content, &text) != nil {
		_ = json.Unmarshal(e.Message.Content, &blocks)
	}
	if !e.Summary {
		t.last = max(t.last, at)
		if n := len(t.active); n > 0 && at-t.active[n-1][1] <= activityGap {
			t.active[n-1][1] = max(t.active[n-1][1], at)
		} else {
			t.active = append(t.active, Span{at, at})
		}
	}

	if e.Type == "assistant" {
		for _, b := range blocks {
			if b.Type == "tool_use" {
				t.tool(b, at)
			}
		}
		return
	}
	image := false
	for _, b := range blocks {
		if b.Type == "text" {
			text += b.Text
		}
		image = image || b.Type == "image"
		if b.Type == "tool_result" && t.open != nil && t.open.tool == "AskUserQuestion" && b.ToolUseID == t.open.id {
			t.close(at)
		}
	}
	if e.Meta || e.Summary || (strings.TrimSpace(text) == "" && !image) {
		return
	}
	// Terminal sessions do not tag who wrote a message; injected ones start
	// with a tag, or say that the turn was interrupted.
	human := !strings.HasPrefix(strings.TrimSpace(text), "<") && !strings.HasPrefix(text, "[Request interrupted")
	if e.Origin != nil {
		human = e.Origin.Kind == "human"
	}
	if human {
		t.close(at)
	}
}

func (t *transcript) tool(b block, at int64) {
	switch {
	case strings.HasSuffix(b.Name, "wrap_up"):
		var in struct {
			Ask     string `json:"ask"`
			Recap   string `json:"recap"`
			Actions []struct {
				Label string `json:"label"`
			} `json:"actions"`
		}
		if json.Unmarshal(b.Input, &in) != nil {
			return
		}
		if in.Recap != "" {
			t.recap, t.recapAt = in.Recap, at
		}
		if in.Ask == "" {
			t.close(at)
			return
		}
		q := &openAsk{id: b.ID, tool: "wrap_up", ask: in.Ask, context: in.Recap, since: at}
		for _, a := range in.Actions {
			if a.Label != "" {
				q.choices = append(q.choices, a.Label)
			}
		}
		t.ask(q, at)
	case b.Name == "AskUserQuestion":
		var in struct {
			Questions []struct {
				Question string `json:"question"`
				Options  []struct {
					Label string `json:"label"`
				} `json:"options"`
			} `json:"questions"`
		}
		if json.Unmarshal(b.Input, &in) != nil || len(in.Questions) == 0 {
			return
		}
		q := &openAsk{id: b.ID, tool: b.Name, ask: in.Questions[0].Question, since: at}
		for _, o := range in.Questions[0].Options {
			q.choices = append(q.choices, o.Label)
		}
		if n := len(in.Questions) - 1; n > 0 {
			q.context = fmt.Sprintf("And %d more in the session.", n)
		}
		t.ask(q, at)
	}
}

// ask replaces the open question. Asking the same thing again keeps the time
// it was first asked.
func (t *transcript) ask(q *openAsk, at int64) {
	if t.open != nil && t.open.ask == q.ask {
		q.since = t.open.since
	} else {
		t.close(at)
	}
	q.asked = at
	t.open = q
}

func (t *transcript) close(at int64) {
	if t.open != nil {
		t.answered = append(t.answered, Span{t.open.since, max(at, t.open.since)})
		t.open = nil
	}
}

// clip keeps the parts of spans after from.
func clip(spans []Span, from int64) []Span {
	out := []Span{}
	for _, s := range spans {
		if s[1] >= from {
			out = append(out, Span{max(s[0], from), s[1]})
		}
	}
	return out
}

// merge sorts spans and joins the ones that touch.
func merge(spans []Span) []Span {
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	out := []Span{}
	for _, s := range spans {
		if n := len(out); n > 0 && s[0] <= out[n-1][1]+activityGap {
			out[n-1][1] = max(out[n-1][1], s[1])
		} else {
			out = append(out, s)
		}
	}
	return out
}
