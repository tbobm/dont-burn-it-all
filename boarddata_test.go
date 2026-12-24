package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)

func stamp(min int) string { return t0.Add(time.Duration(min) * time.Minute).Format(time.RFC3339) }

func wrapUp(min int, ask string) string {
	q := ""
	if ask != "" {
		q = fmt.Sprintf(`"ask":%q,"actions":[{"label":"Yes"},{"label":"Not now"}],`, ask)
	}
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"content":[{"type":"tool_use","id":"w%d","name":"mcp__x__wrap_up","input":{%s"recap":"Recap %d."}}]}}`, stamp(min), min, q, min)
}

func userSays(min int, kind, text string) string {
	origin := ""
	if kind != "" {
		origin = fmt.Sprintf(`"origin":{"kind":%q},`, kind)
	}
	return fmt.Sprintf(`{"type":"user","timestamp":%q,%s"message":{"content":%q}}`, stamp(min), origin, text)
}

func applied(lines ...string) *transcript {
	t := &transcript{}
	for _, l := range lines {
		t.apply([]byte(l))
	}
	return t
}

func TestOpenQuestion(t *testing.T) {
	askTool := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"content":[{"type":"tool_use","id":"a1","name":"AskUserQuestion","input":{"questions":[{"question":"Which one?","options":[{"label":"A"}]}]}}]}}`, stamp(1))
	askDone := fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"content":[{"type":"tool_result","tool_use_id":"a1"}]}}`, stamp(2))
	cases := []struct {
		name  string
		lines []string
		want  string
	}{
		{"asked", []string{wrapUp(1, "Ship it?")}, "Ship it?"},
		{"answered by a person", []string{wrapUp(1, "Ship it?"), userSays(2, "human", "yes")}, ""},
		{"answered in a terminal session", []string{wrapUp(1, "Ship it?"), userSays(2, "", "yes")}, ""},
		{"answered with only a picture", []string{wrapUp(1, "Ship it?"), fmt.Sprintf(`{"type":"user","timestamp":%q,"origin":{"kind":"human"},"message":{"content":[{"type":"image"}]}}`, stamp(2))}, ""},
		{"a notification is not an answer", []string{wrapUp(1, "Ship it?"), userSays(2, "task-notification", "done")}, "Ship it?"},
		{"an injected message is not an answer", []string{wrapUp(1, "Ship it?"), userSays(2, "", "<note>x</note>")}, "Ship it?"},
		{"a later recap without a question closes it", []string{wrapUp(1, "Ship it?"), wrapUp(2, "")}, ""},
		{"a later question replaces it", []string{wrapUp(1, "Ship it?"), wrapUp(2, "Tag it?")}, "Tag it?"},
		{"question tool pending", []string{askTool}, "Which one?"},
		{"question tool answered", []string{askTool, askDone}, ""},
	}
	for _, c := range cases {
		got := ""
		if q := applied(c.lines...).open; q != nil {
			got = q.ask
		}
		if got != c.want {
			t.Errorf("%s: open question = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestSameQuestionKeepsFirstTime(t *testing.T) {
	tr := applied(wrapUp(1, "Ship it?"), userSays(5, "task-notification", "x"), wrapUp(30, "Ship it?"))
	if want := t0.Add(time.Minute).Unix(); tr.open.since != want {
		t.Errorf("since = %d, want %d", tr.open.since, want)
	}
}

func TestActivityMergesCloseEvents(t *testing.T) {
	tr := applied(userSays(0, "human", "a"), wrapUp(3, ""), userSays(60, "human", "b"))
	if len(tr.active) != 2 {
		t.Errorf("active = %v, want 2 stretches", tr.active)
	}
}

// boardHome builds a home folder with one coordination, a child, a grandchild,
// an unrelated session and an archived child.
func boardHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	write := func(path, body string) {
		p := filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	session := func(id, title, parent, extra string, lines ...string) {
		from := ""
		if parent != "" {
			from = fmt.Sprintf(`,"spawnedFrom":{"sessionId":"local_%s"}`, parent)
		}
		write("Library/Application Support/Claude/claude-code-sessions/a/b/local_"+id+".json",
			fmt.Sprintf(`{"sessionId":"local_%s","cliSessionId":"cli-%s","title":%q%s%s}`, id, id, title, from, extra))
		write(".claude/projects/demo/cli-"+id+".jsonl", strings.Join(lines, "\n")+"\n")
	}
	session("root", "Coord: Library upgrade", "", "", userSays(0, "human", "go"), wrapUp(2, ""))
	session("kid", "Update the parser", "root", "", wrapUp(4, "Drop the old format?"))
	session("grandkid", "Check the docs", "kid", "", wrapUp(3, "Rename the page?"))
	session("gone", "Old attempt", "root", `,"isArchived":true`, wrapUp(1, "Still here?"))
	session("other", "Unrelated", "", "", wrapUp(1, "Not mine?"))
	return home
}

func TestBoardReadsFamily(t *testing.T) {
	home := boardHome(t)
	r := newBoardReader(home, "coord:", 24*time.Hour)
	b := r.read(t0.Add(10 * time.Minute))
	if len(b.Coords) != 1 || b.Coords[0].Title != "Library upgrade" || b.Coords[0].Children != 2 {
		t.Fatalf("coords = %+v", b.Coords)
	}
	var asks []string
	for _, q := range b.Questions {
		asks = append(asks, q.Ask)
	}
	if got := strings.Join(asks, "|"); got != "Rename the page?|Drop the old format?" {
		t.Errorf("questions, oldest first = %q", got)
	}
	if b.Coords[0].Recap != "Recap 2." || b.Sessions != 5 || b.Shown != 3 || len(b.Problems) != 0 {
		t.Errorf("recap %q, sessions %d, problems %v", b.Coords[0].Recap, b.Sessions, b.Problems)
	}

	// An answer appended in two writes counts once its line is complete.
	p := filepath.Join(home, ".claude/projects/demo/cli-kid.jsonl")
	line := userSays(6, "human", "yes") + "\n"
	for i, part := range []string{line[:20], line[20:]} {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(part)
		f.Close()
		if got, want := len(r.read(t0.Add(11*time.Minute)).Questions), 2-i; got != want {
			t.Errorf("after part %d: %d questions, want %d", i+1, got, want)
		}
	}
}

func TestBoardFollowsMovedTranscript(t *testing.T) {
	home := boardHome(t)
	r := newBoardReader(home, "Coord:", 24*time.Hour)
	if n := len(r.read(t0.Add(10 * time.Minute)).Questions); n != 2 {
		t.Fatalf("%d questions, want 2", n)
	}
	// The session goes on in another folder, listed after the first one.
	old := filepath.Join(home, ".claude/projects/demo/cli-kid.jsonl")
	moved := filepath.Join(home, ".claude/projects/later/cli-kid.jsonl")
	if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(moved, []byte(wrapUp(4, "Drop the old format?")+"\n"+userSays(6, "human", "yes")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]*boardReader{"running": r, "started later": newBoardReader(home, "Coord:", 24*time.Hour)} {
		if n := len(r.read(t0.Add(11 * time.Minute)).Questions); n != 1 {
			t.Errorf("%s: %d questions, want 1", name, n)
		}
	}
}

func TestPlanValidate(t *testing.T) {
	bad := []Plan{
		{Done: 3, Total: 2},
		{Tracker: "javascript:alert(1)"},
		{Workstreams: []Workstream{{Title: "x", Status: "started"}}},
		{Workstreams: []Workstream{{Status: "done"}}},
	}
	for _, p := range bad {
		if p.validate() == nil {
			t.Errorf("%+v passed", p)
		}
	}
	if err := (Plan{Done: 1, Total: 2, Workstreams: []Workstream{{Title: "x", Status: "done", Done: 1, Total: 1}}}).validate(); err != nil {
		t.Error(err)
	}
}

func TestBoardReportsUnreadableTranscript(t *testing.T) {
	home := boardHome(t)
	p := filepath.Join(home, ".claude/projects/demo/cli-kid.jsonl")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o755); err != nil { // reading a folder fails
		t.Fatal(err)
	}
	b := newBoardReader(home, "Coord:", 24*time.Hour).read(t0.Add(10 * time.Minute))
	if len(b.Problems) != 1 || !strings.Contains(b.Problems[0], "Update the parser") {
		t.Errorf("problems = %v", b.Problems)
	}
}

func TestExplain(t *testing.T) {
	rows, _ := newBoardReader(boardHome(t), "Coord:", 24*time.Hour).explain()
	got := map[string]string{}
	for _, r := range rows {
		got[r[0]] = r[1]
	}
	for title, want := range map[string]string{
		"Coord: Library upgrade": "shown, coordinator",
		"Check the docs":         "shown, started from Coord: Library upgrade",
		"Old attempt":            "hidden, archived",
		"Unrelated":              `hidden, title does not start with "Coord:"`,
	} {
		if got[title] != want {
			t.Errorf("%s: %q, want %q", title, got[title], want)
		}
	}
}
