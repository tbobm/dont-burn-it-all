package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBoardRejectsForeignRequests(t *testing.T) {
	s := &boardServer{addr: "127.0.0.1:7433", latest: []byte(`{}`), subs: map[chan []byte]bool{}}
	cases := []struct {
		name, method, path, host, origin, site string
		want                                   int
	}{
		{"page", "GET", "/", "127.0.0.1:7433", "", "none", 200},
		{"localhost name", "GET", "/board.json", "localhost:7433", "", "same-origin", 200},
		{"command line", "GET", "/board.json", "127.0.0.1:7433", "", "", 200},
		{"rebound name", "GET", "/board.json", "evil.example:7433", "", "same-origin", 403},
		{"other origin", "GET", "/board.json", "127.0.0.1:7433", "https://evil.example", "", 403},
		{"other site, no origin", "GET", "/events", "127.0.0.1:7433", "", "cross-site", 403},
		{"write", "POST", "/board.json", "127.0.0.1:7433", "", "", 405},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, c.path, nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.site != "" {
			r.Header.Set("Sec-Fetch-Site", c.site)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, w.Code, c.want)
		}
		if c.path == "/" && (strings.Contains(w.Body.String(), "{{nonce}}") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'none'")) {
			t.Errorf("%s: nonce or policy missing", c.name)
		}
	}
}

func TestEmitPlan(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "board")
	ok := `{"done":1,"total":3,"workstreams":[{"title":"Parser","status":"running","done":1,"total":3}]}`
	if err := emitPlan(strings.NewReader(ok), "local_root", dir, t0); err != nil {
		t.Fatal(err)
	}
	p, err := readPlan(filepath.Join(dir, "local_root.json"))
	if err != nil || p.Done != 1 || p.At != t0.Unix() {
		t.Fatalf("plan %+v, %v", p, err)
	}
	for name, c := range map[string][2]string{
		"no session":      {ok, ""},
		"path in session": {ok, "local_../../x"},
		"unknown field":   {`{"progress":3}`, "local_root"},
		"impossible":      {`{"done":4,"total":3}`, "local_root"},
	} {
		if emitPlan(strings.NewReader(c[0]), c[1], dir, t0) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("%d files left, want 1", len(left))
	}
}

func TestDemoBoardIsConsistent(t *testing.T) {
	b := demoBoard(time.Now())
	ids := map[string]bool{}
	for _, c := range b.Coords {
		ids[c.ID] = true
		if c.Plan != nil && c.Plan.validate() != nil {
			t.Errorf("%s: %v", c.Title, c.Plan.validate())
		}
	}
	for _, q := range b.Questions {
		if !ids[q.Coord] {
			t.Errorf("question %s has no coordination", q.ID)
		}
	}
	if _, err := json.Marshal(b); err != nil {
		t.Error(err)
	}
}
