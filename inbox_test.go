package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const askLayout = "Which layout do we keep?"

// startWait runs a waiter and returns its output once it ends.
func startWait(t *testing.T, dir, session, ask string) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan string, 1)
	go func() {
		var out bytes.Buffer
		if err := waitInbox(ctx, &out, dir, session, ask); err != nil {
			out.WriteString("error: " + err.Error())
		}
		done <- out.String()
	}()
	for end := time.Now().Add(2 * time.Second); listener(dir, session) == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("waiter did not start")
		}
	}
	return done
}

func TestInboxDelivers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out := startWait(t, dir, "local_a", askLayout)
	if err := deliver(dir, "local_a", message{Kind: "answer", Ask: askLayout, Text: "The first"}, inboxTimeout); err != nil {
		t.Fatal(err)
	}
	if got := <-out; !strings.Contains(got, "Answer: The first") || !strings.Contains(got, "approves no merge") {
		t.Errorf("output %q", got)
	}
	if listener(dir, "local_a") != nil {
		t.Error("still listening after the answer")
	}
	// A later request must not erase the answer the board relies on.
	out = startWait(t, dir, "local_a", "")
	if err := deliver(dir, "local_a", message{Kind: "resync"}, inboxTimeout); err != nil {
		t.Fatal(err)
	}
	if got := <-out; !strings.Contains(got, "Resync") {
		t.Errorf("output %q", got)
	}
	var m message
	if err := readJSON(inboxPath(dir, "local_a", "done"), &m); err != nil || m.Text != "The first" {
		t.Errorf("last answer %+v, %v", m, err)
	}
}

func TestInboxRefusesWrongQuestion(t *testing.T) {
	t.Parallel()
	for name, ask := range map[string]string{"other question": "Which colour?", "no question": ""} {
		dir := t.TempDir()
		startWait(t, dir, "local_a", ask)
		if err := deliver(dir, "local_a", message{Kind: "answer", Ask: askLayout, Text: "x"}, 1200*time.Millisecond); err != errNotTaken {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Stat(inboxPath(dir, "local_a", "msg")); !os.IsNotExist(err) {
			t.Errorf("%s: message left behind", name)
		}
	}
}

func TestNewerWaiterTakesOver(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old := startWait(t, dir, "local_a", "First?")
	startWait(t, dir, "local_a", "Second?")
	if got := <-old; !strings.Contains(got, "took over") {
		t.Errorf("output %q", got)
	}
	if w := listener(dir, "local_a"); w == nil || w.Ask != "Second?" {
		t.Errorf("listener %+v", w)
	}
}

func TestApprovalWords(t *testing.T) {
	for _, s := range []string{"Merge the PR now?", "Confirm the prod run?", "Should I send it?", "Give them access?", "Rotate the keys?", "Applying it today?", "Confirm the network run, adding the record?", "Mark #12 ready and request review?"} {
		if !approval.MatchString(s) {
			t.Errorf("%q can be answered from the board", s)
		}
	}
	for _, s := range []string{askLayout, "Drop the old addresses?", "Keep the postcard example?"} {
		if approval.MatchString(s) {
			t.Errorf("%q is refused", s)
		}
	}
	if err := cmdInbox([]string{"wait", "--session", "local_a", "--ask", "Merge it?"}); err == nil {
		t.Error("an approval was accepted")
	}
}

func TestBoardActions(t *testing.T) {
	t.Parallel()
	home := boardHome(t)
	r := newBoardReader(home, "Coord:", 24*time.Hour)
	now := t0.Add(10 * time.Minute)
	b := r.read(now)
	if len(b.Questions) == 0 || b.Questions[0].Answerable || b.Questions[0].Why == "" {
		t.Fatalf("questions %+v", b.Questions)
	}
	q := b.Questions[0]
	if _, err := r.act(b, action{Kind: "answer", Question: q.ID, Text: "x"}); err == nil {
		t.Error("answered a session that is not listening")
	}

	// Discard and restore.
	n := len(b.Questions)
	if _, err := r.act(b, action{Kind: "discard", Question: q.ID}); err != nil {
		t.Fatal(err)
	}
	b = r.read(now)
	if len(b.Questions) != n-1 || len(b.Discarded) != 1 {
		t.Errorf("after discard: %d open, %d discarded", len(b.Questions), len(b.Discarded))
	}
	if _, err := r.act(b, action{Kind: "restore", Question: q.ID}); err != nil {
		t.Fatal(err)
	}
	if b = r.read(now); len(b.Questions) != n {
		t.Errorf("after restore: %d open", len(b.Questions))
	}

	// Answer a listening session: the question closes.
	status, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "status": "idle", "hostSessionId": q.Session})
	p := filepath.Join(home, ".claude", "sessions", "answer.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, status, 0o644); err != nil {
		t.Fatal(err)
	}
	out := startWait(t, r.inboxDir, q.Session, q.Ask)
	b = r.read(now)
	if !b.Questions[0].Answerable {
		t.Fatalf("not answerable: %+v", b.Questions[0])
	}
	for _, text := range []string{"  ", strings.Repeat("é", maxAnswer+1)} {
		if _, err := r.act(b, action{Kind: "answer", Question: q.ID, Text: text}); err == nil {
			t.Error("accepted an answer of a wrong length")
		}
	}
	if _, err := r.act(b, action{Kind: "answer", Question: q.ID, Text: "Yes"}); err != nil {
		t.Fatal(err)
	}
	if got := <-out; !strings.Contains(got, "Answer: Yes") {
		t.Errorf("output %q", got)
	}
	if b = r.read(now); len(b.Questions) != n-1 {
		t.Errorf("after the answer: %d open", len(b.Questions))
	}

	// Resync works without a listener, a tracker refresh does not.
	if note, err := r.act(b, action{Kind: "resync", Coord: q.Coord}); err != nil || !strings.Contains(note, "not listening") {
		t.Errorf("resync: %q, %v", note, err)
	}
	if after := r.read(now); len(after.Questions) != len(b.Questions) {
		t.Error("resync changed the board")
	}
	if _, err := r.act(b, action{Kind: "tracker", Coord: q.Coord}); err == nil {
		t.Error("tracker refresh without a listener")
	}
}

func TestDemoClicksWhilePolling(t *testing.T) {
	d := &demoActions{gone: map[string]bool{}, answered: map[string]bool{}}
	b, done := d.read(time.Now()), make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			d.read(time.Now())
		}
	}()
	for range 200 {
		d.act(b, action{Kind: "discard", Question: "q1"})
	}
	<-done
}

func TestSettle(t *testing.T) {
	r := &boardReader{inboxDir: t.TempDir()}
	tr := applied(wrapUp(1, askLayout), wrapUp(5, askLayout))
	if tr.open.since != t0.Add(time.Minute).Unix() {
		t.Fatalf("asking again moved the start: %+v", tr.open)
	}
	at := func(min int) {
		m := message{Kind: "answer", Ask: askLayout, Text: "x", At: t0.Add(time.Duration(min) * time.Minute).Unix()}
		if err := writeJSON(inboxPath(r.inboxDir, "local_a", "done"), m, os.Rename); err != nil {
			t.Fatal(err)
		}
	}
	at(6)
	if r.settle("local_a", tr); tr.open != nil || len(tr.answered) != 1 {
		t.Errorf("not closed by the answer: %+v", tr)
	}
	at(3) // answered, then asked again: open, as a new question
	tr = applied(wrapUp(1, askLayout), wrapUp(5, askLayout))
	if r.settle("local_a", tr); tr.open == nil || tr.open.since != t0.Add(5*time.Minute).Unix() {
		t.Errorf("asked again after the answer: %+v", tr.open)
	}
	at(0) // an older answer to the same words changes nothing
	tr = applied(wrapUp(1, askLayout))
	if r.settle("local_a", tr); tr.open == nil {
		t.Error("closed by an answer from before the question")
	}
}

func TestActionNeedsToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "burn", "token")
	token, err := boardToken(path)
	if err != nil || len(token) != 32 {
		t.Fatalf("token %q, %v", token, err)
	}
	if again, _ := boardToken(path); again != token {
		t.Error("the token changed")
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("token mode %v", fi.Mode())
	}
	d := &demoActions{gone: map[string]bool{}, answered: map[string]bool{}}
	b := d.read(time.Now())
	s := &boardServer{addr: "127.0.0.1:7433", token: token, act: d.act, board: &b, kick: make(chan struct{}, 1)}
	for name, c := range map[string]struct {
		token, origin, body string
		want                int
	}{
		"ok":                     {token, "http://127.0.0.1:7433", `{"kind":"discard","question":"q1"}`, 200},
		"no token":               {"", "http://127.0.0.1:7433", `{"kind":"discard","question":"q1"}`, 401},
		"open, no token":         {"", "http://127.0.0.1:7433", `{"kind":"open","session":"` + b.Coords[0].ID + `"}`, 200},
		"open, other site":       {"", "https://evil.example", `{"kind":"open","session":"` + b.Coords[0].ID + `"}`, 403},
		"open, not on the board": {"", "", `{"kind":"open","session":"-a Calculator"}`, 409},
		"wrong token":            {strings.Repeat("0", 32), "", `{"kind":"discard","question":"q1"}`, 401},
		"other origin":           {token, "https://evil.example", `{"kind":"discard","question":"q1"}`, 403},
		"unknown field":          {token, "", `{"kind":"discard","path":"x"}`, 400},
		"unknown kind":           {token, "", `{"kind":"run"}`, 409},
		"not listening":          {token, "", `{"kind":"answer","question":"q3","text":"x"}`, 409},
	} {
		r := httptest.NewRequest("POST", "/action", strings.NewReader(c.body))
		r.Host = "127.0.0.1:7433"
		r.Header.Set("X-Burn-Token", c.token)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d (%s)", name, w.Code, c.want, w.Body)
		}
	}
}
