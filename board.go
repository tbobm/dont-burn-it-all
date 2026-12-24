package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

//go:embed board.html
var boardPage string

const (
	boardPoll      = 2 * time.Second
	boardHeartbeat = 15 * time.Second // the page calls itself stale after missing a few
	boardUsagePoll = 5 * time.Minute  // well above minPollInterval: other burns may be polling
)

// cmdBoard implements `burn board`: a live page over local session files. It
// reaches a session only through the inbox, when that session is waiting.
func cmdBoard(args []string) error {
	fs := flag.NewFlagSet("board", flag.ExitOnError)
	port := fs.Int("port", 7433, "port to listen on (127.0.0.1 only); 0 picks a free one")
	prefix := fs.String("title-prefix", "Coord:", "show sessions whose title starts with this, and the sessions they started")
	window := fs.Duration("window", 24*time.Hour, "length of the timeline, 1h to 168h; open questions always show, however old")
	open := fs.Bool("open", false, "open the page in your browser")
	asJSON := fs.Bool("json", false, "print the board once as JSON and exit")
	list := fs.Bool("list", false, "list every session and why the board shows or hides it, then exit")
	demo := fs.Bool("demo", false, "show invented data instead of your sessions")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *window < time.Hour || *window > 168*time.Hour {
		return fmt.Errorf("--window must be between 1h and 168h")
	}
	if *prefix == "" {
		return fmt.Errorf("--title-prefix must not be empty: it would show every session")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	reader := newBoardReader(home, *prefix, *window)
	if *list {
		return listSessions(os.Stdout, reader)
	}
	read, act := reader.read, reader.act
	if *demo {
		d := &demoActions{gone: map[string]bool{}, answered: map[string]bool{}}
		read, act = d.read, d.act
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(read(time.Now()))
	}

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		return fmt.Errorf("cannot listen on port %d: %w\nIf a board is already running, open http://127.0.0.1:%d. Otherwise pass --port 0", *port, err, *port)
	}
	addr := ln.Addr().String()
	token, err := boardToken(filepath.Join(home, ".claude", "burn", "board-token"))
	if err != nil {
		return err
	}
	url := "http://" + addr + "/#" + token // a fragment never reaches a server or a log
	fmt.Println(url)
	fmt.Fprintln(os.Stderr, "burn: reading sessions, the page fills in when done. Ctrl-C stops the board.")

	s := &boardServer{addr: addr, token: token, act: act, kick: make(chan struct{}, 1), subs: map[chan []byte]bool{}}
	if !*demo {
		go s.pollUsage()
	}
	go s.poll(read)
	if *open {
		if err := openCmd(url).Start(); err != nil {
			fmt.Fprintln(os.Stderr, "burn: could not open a browser: "+err.Error())
		}
	}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second}
	return srv.Serve(ln)
}

// openCmd hands a link to the desktop, which picks the app for it.
func openCmd(link string) *exec.Cmd {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", link)
	}
	return exec.Command("xdg-open", link)
}

// boardServer keeps the latest board and pushes it to open pages.
type boardServer struct {
	addr, token string
	act         func(Board, action) (string, error)
	kick        chan struct{} // read again now

	mu     sync.Mutex
	board  *Board
	latest []byte
	usage  *Usage
	subs   map[chan []byte]bool
}

func (s *boardServer) poll(read func(time.Time) Board) {
	var last []byte
	var sent time.Time
	for ; ; s.pause() {
		b := read(time.Now())
		if last == nil {
			fmt.Fprintf(os.Stderr, "burn: %d coordination(s), %d open question(s), from %d of %d sessions ('burn board --list' says why)\n", len(b.Coords), len(b.Questions), b.Shown, b.Sessions)
			for _, p := range b.Problems {
				fmt.Fprintln(os.Stderr, "burn: "+p)
			}
		}
		now := b.Now
		b.Now = 0 // compare content, not the clock
		key, _ := json.Marshal(b)
		if bytes.Equal(key, last) && time.Since(sent) < boardHeartbeat {
			continue
		}
		b.Now = now
		last, sent = key, time.Now()
		s.publish(b)
	}
}

func (s *boardServer) pause() {
	select {
	case <-s.kick:
	case <-time.After(boardPoll):
	}
}

func (s *boardServer) publish(b Board) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usage != nil {
		b.Usage = s.usage
	}
	data, err := json.Marshal(b)
	if err != nil {
		return
	}
	s.board, s.latest = &b, data
	for c := range s.subs {
		select {
		case <-c: // drop an update the page has not taken yet
		default:
		}
		c <- data
	}
}

func (s *boardServer) pollUsage() {
	for {
		var u *Usage
		if uc, err := newUsageClient(); err == nil {
			if got, err := uc.Get(); err == nil {
				u = &got
			}
		}
		s.mu.Lock()
		s.usage = u // nil when unavailable: better no figure than an old one
		s.mu.Unlock()
		time.Sleep(boardUsagePoll)
	}
}

// allowed rejects requests that did not come from the board's own page: another
// site's script, or a DNS name rebound to this machine.
func (s *boardServer) allowed(r *http.Request) bool {
	_, port, _ := net.SplitHostPort(s.addr)
	if r.Host != s.addr && r.Host != "localhost:"+port {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
		return false
	}
	site := r.Header.Get("Sec-Fetch-Site")
	return site == "" || site == "none" || site == "same-origin" || r.URL.Path == "/"
}

func (s *boardServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	if !s.allowed(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.URL.Path == "/action" && r.Method == http.MethodPost {
		s.action(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/":
		raw := make([]byte, 16)
		rand.Read(raw)
		nonce := hex.EncodeToString(raw)
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'nonce-"+nonce+"'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		io.WriteString(w, strings.ReplaceAll(boardPage, "{{nonce}}", nonce))
	case "/board.json":
		h.Set("Content-Type", "application/json")
		s.mu.Lock()
		data := s.latest
		s.mu.Unlock()
		if data == nil {
			http.Error(w, "still reading sessions", http.StatusServiceUnavailable)
			return
		}
		w.Write(data)
	case "/events":
		s.stream(w, r)
	default:
		http.NotFound(w, r)
	}
}

// action runs one click. The token proves the page was opened from the link
// this user's burn printed: other accounts and containers can reach the port.
// Opening a session needs none: it changes nothing and says nothing back.
func (s *boardServer) action(w http.ResponseWriter, r *http.Request) {
	var a action
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		http.Error(w, "unreadable request", http.StatusBadRequest)
		return
	}
	if a.Kind != "open" && (s.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Burn-Token")), []byte(s.token)) != 1) {
		http.Error(w, "open the link that burn board printed to act from here", http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	b := s.board
	s.mu.Unlock()
	if b == nil {
		http.Error(w, "still reading sessions", http.StatusServiceUnavailable)
		return
	}
	note, err := s.act(*b, a)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	select {
	case s.kick <- struct{}{}:
	default:
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, note)
}

// boardToken returns the token kept in path, creating it on first use. It
// stays the same across restarts, so an open page and a bookmark keep working.
func boardToken(path string) (string, error) {
	if data, err := os.ReadFile(path); err == nil && len(data) == 32 {
		return string(data), nil
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	raw := make([]byte, 16)
	rand.Read(raw)
	token := hex.EncodeToString(raw)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	return token, os.WriteFile(path, []byte(token), 0o600)
}

func (s *boardServer) stream(w http.ResponseWriter, r *http.Request) {
	f, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	c := make(chan []byte, 1)
	s.mu.Lock()
	s.subs[c] = true
	if s.latest != nil {
		c <- s.latest
	}
	s.mu.Unlock()
	f.Flush() // headers now, so the page knows it is connected
	defer func() {
		s.mu.Lock()
		delete(s.subs, c)
		s.mu.Unlock()
	}()
	for {
		select {
		case <-r.Context().Done():
			return
		case data := <-c:
			if _, err := fmt.Fprintf(w, "retry: 2000\ndata: %s\n\n", data); err != nil {
				return
			}
			f.Flush()
		}
	}
}

// listSessions answers "why is my session not on the board?".
func listSessions(w io.Writer, r *boardReader) error {
	rows, problems := r.explain()
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tBOARD")
	for _, row := range rows {
		title := []rune(strings.Join(strings.Fields(row[0]), " "))
		if len(title) > 60 {
			title = append(title[:59], '…')
		}
		fmt.Fprintf(tw, "%s\t%s\n", string(title), row[1])
	}
	for _, p := range problems {
		fmt.Fprintln(os.Stderr, "burn: "+p)
	}
	return tw.Flush()
}

// --- burn emit ---

var boardSessionID = regexp.MustCompile(`^local_[A-Za-z0-9-]+$`)

// cmdEmit implements `burn emit`: a coordinator reports its plan on stdin.
func cmdEmit(args []string) error {
	fs := flag.NewFlagSet("emit", flag.ExitOnError)
	session := fs.String("session", os.Getenv("CLAUDE_CODE_HOST_SESSION_ID"), "coordinating session id (local_...); defaults to the session running this command")
	if err := fs.Parse(args); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	return emitPlan(os.Stdin, *session, filepath.Join(home, ".claude", "burn", "board"), time.Now())
}

func emitPlan(in io.Reader, session, dir string, now time.Time) error {
	if !boardSessionID.MatchString(session) {
		return fmt.Errorf("no session: run this inside a Claude desktop session, or pass --session local_... (got %q)", session)
	}
	var p Plan
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("reading the plan from stdin: %w", err)
	}
	if err := p.validate(); err != nil {
		return err
	}
	p.At = now.Unix()
	return writeJSON(filepath.Join(dir, session+".json"), p, os.Rename)
}

// --- demo ---

// demoBoard returns invented coordinations, for screenshots and for trying the
// page without any session.
func demoBoard(now time.Time) Board {
	n := now.Unix()
	ago := func(min int64) int64 { return n - min*60 }
	span := func(from, to int64) Span { return Span{ago(from), ago(to)} }
	coord := func(id, title, state, recap string, recapMin int64, kids int) Coord {
		return Coord{ID: id, Title: title, State: state, Recap: recap, RecapAt: ago(recapMin), Last: ago(recapMin), Children: kids}
	}
	docs := coord("docs", "Docs site move", "idle", "All pages build on the new site. Two old addresses still have no redirect.", 1510, 2)
	docs.Busy, docs.Kids, docs.Answered = []Span{span(1440, 1400), span(1300, 1210)}, []Span{span(1390, 1310)}, []Span{}
	docs.Plan = &Plan{Done: 9, Total: 12, Unit: "steps", At: ago(1510), Todos: []string{"Ask the web team who owns the old domain"}, Workstreams: []Workstream{
		{Title: "Redirects", Status: "blocked", Done: 1, Total: 3, Next: "Your answer on the old addresses"}, {Title: "Page content", Status: "done", Done: 5, Total: 5}, {Title: "Search index", Status: "running", Done: 3, Total: 4, Next: "Rebuild after the redirects"}}}
	lib := coord("library", "Library upgrade", "busy", "The parser and the client are upgraded. The export job still fails one test.", 25, 4)
	lib.Busy, lib.Kids, lib.Answered = []Span{span(700, 610), span(420, 380), span(60, 0)}, []Span{span(600, 430), span(50, 2)}, []Span{span(610, 420)}
	lib.Plan = &Plan{Done: 7, Total: 16, Unit: "steps", At: ago(25), Blocker: "The export test fails on the new version", Workstreams: []Workstream{
		{Title: "Export job", Status: "blocked", Done: 1, Total: 4, Next: "Find the changed default"}, {Title: "Client", Status: "running", Done: 3, Total: 4, Next: "Your answer on the old format"}, {Title: "Parser", Status: "done", Done: 3, Total: 3}, {Title: "Release notes", Status: "todo", Done: 0, Total: 5}}}
	search := coord("search", "Search page redesign", "idle", "Three layouts are ready to compare.", 340, 1)
	search.Busy, search.Kids, search.Answered = []Span{span(520, 470), span(360, 340)}, []Span{span(460, 370)}, []Span{}
	tests := coord("tests", "Test suite speed-up", "closed", "The suite runs in 4 minutes instead of 11.", 900, 0)
	tests.Busy, tests.Kids, tests.Answered = []Span{span(1000, 900)}, []Span{}, []Span{}
	docs.Listening, search.Listening = true, true
	return Board{Now: n, Window: 24 * 3600, Prefix: "Coord:", Sessions: 23, Shown: 11, Demo: true,
		Coords: []Coord{docs, search, lib, tests},
		Questions: []Question{
			{ID: "q1", Coord: "docs", Session: "docs", Title: "Docs site move", Ask: "Drop the two old addresses instead of redirecting them?", Context: "They had 3 visits last month.", Choices: []string{"Drop them", "Redirect them"}, Answerable: true, Since: ago(1510)},
			{ID: "q2", Coord: "search", Session: "search", Title: "Search page redesign", Ask: "Which layout goes to the usability test?", Context: "Three layouts are ready to compare.", Choices: []string{"Filters on the left", "Filters on top"}, Answerable: true, Since: ago(340)},
			{ID: "q3", Coord: "library", Session: "client", Title: "Upgrade the client", Ask: "Keep reading the old file format for one more release?", Context: "Both formats pass the tests.", Choices: []string{"Keep it", "Remove it now"}, Why: "This session is not listening for the board, so answer it there.", Since: ago(12)},
		},
		Usage: &Usage{FiveHour: Window{Utilization: 42}, SevenDay: Window{Utilization: 31}},
	}
}
