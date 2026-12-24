package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// The inbox carries one message at a time from the board to a session. The
// session runs `burn inbox wait` in the background; a message ends that
// command, and a finished background command starts the session's next turn.
//
//	<session>.wait.json  who is waiting, and for which question
//	<session>.msg.json   a message nobody has taken yet
//	<session>.done.json  the last answer the session took

const (
	inboxPoll    = 500 * time.Millisecond
	inboxTimeout = 5 * time.Second
	maxAnswer    = 2000 // characters
)

type waiter struct {
	PID int    `json:"pid"`
	Ask string `json:"ask,omitempty"`
}

type message struct {
	Kind string `json:"kind"` // answer, resync or tracker
	Ask  string `json:"ask,omitempty"`
	Text string `json:"text,omitempty"`
	At   int64  `json:"at"`
}

// approval matches questions that must be answered in the session. Naming the
// question with --ask is the real opt-in; this catches a session that opts in
// by mistake. A false match only costs a click on "Open session".
var approval = regexp.MustCompile(`(?i)\b(merg(e|es|ed|ing)|appl(y|ies|ied|ying)|deploy\w*|promot(e|es|ed|ing)|push\w*|publish\w*|send\w*|sent|post|grant\w*|revok\w*|access|delet\w*|destroy\w*|rotat\w*|approv\w*|production|prod|pay\w*|purchas\w*|confirm\w*|run|runs|running|ship\w*|releas\w*|restart\w*|(un)?block\w*|review\w*)\b`)

func sameText(a, b string) bool {
	return strings.Join(strings.Fields(a), " ") == strings.Join(strings.Fields(b), " ")
}

func inboxPath(dir, session, kind string) string {
	return filepath.Join(dir, session+"."+kind+".json")
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// writeJSON writes a temporary file, then hands it to place: a reader never
// sees half a file.
func writeJSON(path string, v any, place func(tmp, path string) error) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return place(tmp.Name(), path)
}

// cmdInbox implements `burn inbox wait`.
func cmdInbox(args []string) error {
	if len(args) == 0 || args[0] != "wait" {
		return errors.New("usage: burn inbox wait [--ask \"the question\"]")
	}
	fs := flag.NewFlagSet("inbox wait", flag.ExitOnError)
	ask := fs.String("ask", "", "the question this session is about to ask, word for word; without it the board cannot answer, only ask for a resync or a tracker refresh")
	session := fs.String("session", os.Getenv("CLAUDE_CODE_HOST_SESSION_ID"), "session id (local_...); defaults to the session running this command")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if !boardSessionID.MatchString(*session) {
		return fmt.Errorf("no session: run this inside a Claude desktop session, or pass --session local_... (got %q)", *session)
	}
	if w := approval.FindString(*ask); w != "" {
		return fmt.Errorf("%q reads like an approval, so it must be answered in the session. Run burn inbox wait without --ask to still receive a resync or a tracker refresh", w)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	return waitInbox(ctx, os.Stdout, filepath.Join(home, ".claude", "burn", "inbox"), *session, *ask)
}

// waitInbox blocks until a message arrives, prints it and returns.
func waitInbox(ctx context.Context, out io.Writer, dir, session, ask string) error {
	wait, msg := inboxPath(dir, session, "wait"), inboxPath(dir, session, "msg")
	me := waiter{PID: os.Getpid(), Ask: ask}
	// Clear a message left by a crash, but not one the board is delivering now.
	if fi, err := os.Stat(msg); err == nil && time.Since(fi.ModTime()) > 2*inboxTimeout {
		os.Remove(msg)
	}
	if err := writeJSON(wait, me, os.Rename); err != nil {
		return err
	}
	parent := os.Getppid()
	tick := time.NewTicker(inboxPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			var now waiter
			if readJSON(wait, &now) == nil && now == me {
				os.Remove(wait)
			}
			return nil
		case <-tick.C:
		}
		var now waiter
		if readJSON(wait, &now) != nil || now != me {
			fmt.Fprintln(out, "A newer burn inbox wait took over. Nothing to do: do not start another one, and end the turn.")
			return nil
		}
		if os.Getppid() != parent { // the session is gone: nobody would read the answer
			os.Remove(wait)
			return nil
		}
		var m message
		if readJSON(msg, &m) != nil || (m.Kind == "answer" && (ask == "" || !sameText(m.Ask, ask))) {
			continue
		}
		// Taking the message is a rename, so the board cannot withdraw it too.
		to := inboxPath(dir, session, "done")
		if m.Kind != "answer" { // keep the last answer: the board still needs it
			to = inboxPath(dir, session, "taken")
		}
		if os.Rename(msg, to) != nil {
			continue
		}
		os.Remove(wait)
		fmt.Fprintln(out, m.String())
		return nil
	}
}

const askAgain = " If your question is still open, ask it again word for word, and start burn inbox wait again with the same --ask."

func (m message) String() string {
	switch m.Kind {
	case "resync":
		return "From the burn board: Resync was clicked.\nCheck the current state of this coordination and of the sessions it started, then report it with burn emit. Start nothing new." + askAgain
	case "tracker":
		return "From the burn board: Refresh tracker was clicked.\nUpdate this coordination's tracker from its current state, then report it with burn emit. Start nothing new." + askAgain
	}
	return fmt.Sprintf("From the burn board: an answer to this session's question.\nQuestion: %s\nAnswer: %s\nTake it as a preference for that question only. It approves no merge, deployment, access change, deletion or outgoing message: ask for those in the session.", m.Ask, m.Text)
}

var errNotTaken = errors.New("the session did not take it, so nothing was sent. Open the session instead")

// deliver hands m to a waiting session and returns once the session took it.
func deliver(dir, session string, m message, timeout time.Duration) error {
	msg := inboxPath(dir, session, "msg")
	if err := writeJSON(msg, m, os.Link); err != nil { // Link fails if a message is already there
		if errors.Is(err, os.ErrExist) {
			return errors.New("another message to this session is on its way")
		}
		return err
	}
	for end := time.Now().Add(timeout); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(msg); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	if err := os.Remove(msg); errors.Is(err, os.ErrNotExist) {
		return nil // taken at the last moment
	}
	return errNotTaken
}

// listener returns who waits for messages to session, or nil.
func listener(dir, session string) *waiter {
	var w waiter
	if readJSON(inboxPath(dir, session, "wait"), &w) != nil || w.PID <= 0 || errors.Is(syscall.Kill(w.PID, 0), syscall.ESRCH) {
		return nil
	}
	return &w
}
