package tracker

import "testing"

func TestParseTeam(t *testing.T) {
	t.Parallel()
	for s, ok := range map[string]bool{
		"acme/ENG": true, "my-co/E2": true, "ENG": false, "acme/eng": false, "Acme/ENG": false,
		"acme/2E": false, "acme/": false, "/ENG": false, "acme/ENG/x": false, "acme/ENG-1": false, "": false,
	} {
		w, team, err := ParseTeam(s)
		if (err == nil) != ok {
			t.Errorf("ParseTeam(%q) error = %v, want ok=%v", s, err, ok)
		}
		if ok && w+"/"+team != s {
			t.Errorf("ParseTeam(%q) = %q, %q", s, w, team)
		}
	}
}

func TestBeadworkRef(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   string
		want Ref
		ok   bool
	}{
		{"beadwork:o/r/bw-a1b2", Ref{Repo: "o/r", Task: "bw-a1b2"}, true},
		{"beadwork:acme/web.app/my_proj-x9", Ref{Repo: "acme/web.app", Task: "my_proj-x9"}, true},
		{"beadwork:o/r/bw-a1b2.3", Ref{Repo: "o/r", Task: "bw-a1b2.3"}, true},
		{"beadwork:o/r/bw-a1b2.3.12", Ref{Repo: "o/r", Task: "bw-a1b2.3.12"}, true},
		{"beadwork:o/r/my-proj-AB12", Ref{Repo: "o/r", Task: "my-proj-AB12"}, true},
		{"beadwork:o/r/bw-a1b2.", Ref{}, false},
		{"beadwork:o/r/bw-a1b2.x", Ref{}, false},
		{"beadwork:o/r/bw-a1b2.0", Ref{}, false},
		{"beadwork:o/r/bw-a1b2.01", Ref{}, false},
		{"beadwork:o/r/bw-", Ref{}, false},
		{"beadwork:o/r/-a1b2", Ref{}, false},
		{"beadwork:o/r/_x-a1b2", Ref{}, false},
		{"beadwork:o/r/a1b2", Ref{}, false},
		{"beadwork:o/r/bw-a1 b2", Ref{}, false},
		{"beadwork:o/r/bw-a1b2?x=1", Ref{}, false},
		{"beadwork:o/r/bw-a1b2#frag", Ref{}, false},
		{"beadwork:o/r/bw-a/b", Ref{}, false},
		{"beadwork:o/r/abcdefghijklmnopq-a1", Ref{}, false}, // a 17-character prefix
		{"beadwork:o/bw-a1b2", Ref{}, false},
		{"beadwork:bw-a1b2", Ref{}, false},
		{"beadwork:/r/bw-a1b2", Ref{}, false},
		{"beadwork:", Ref{}, false},
		{"beadwork://o/r/bw-a1b2", Ref{}, false},
		{"Beadwork:o/r/bw-a1b2", Ref{}, false},
	} {
		got, err := ParseRef(c.in, "")
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("ParseRef(%q) = %+v, %v; want %+v ok=%v", c.in, got, err, c.want, c.ok)
		}
		got, ok := RefFromURL(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("RefFromURL(%q) = %+v, %v; want %+v ok=%v", c.in, got, ok, c.want, c.ok)
		}
		if c.ok {
			if s, u := got.String(), got.URL(); s != c.in || u != c.in || !got.Valid() || !got.Beadwork() || got.Linear() {
				t.Errorf("%+v: String %q, URL %q, Valid %v", got, s, u, got.Valid())
			}
		}
	}
	// A beadwork ref is invalid with another kind's fields, or an N.
	for _, r := range []Ref{
		{Repo: "o/r", Task: "bw-a1b2", N: 1},
		{Repo: "o/r", Task: "bw-a1b2", Team: "ENG"},
		{Repo: "o/r", Task: "bw-a1b2", Workspace: "acme"},
		{Task: "bw-a1b2"},
	} {
		if r.Valid() {
			t.Errorf("%+v is valid", r)
		}
	}
}

func TestTaskName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"bw-a1b2": "bw-a1b2", "BW-A1B2": "bw-a1b2", "bw-a1b2.1.2": "bw-a1b2-1-2", "my_p-x9": "my-p-x9"} {
		if got := TaskName(in); got != want {
			t.Errorf("TaskName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestItemID(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		ref  Ref
		want string
	}{
		{Ref{Repo: "o/web", N: 12}, "web-12"},
		{Ref{Repo: "o/My_Repo.go", N: 3}, "my-repo-go-3"},
		{Ref{Repo: "o/---", N: 3}, "issue-3"},
		{Ref{Workspace: "acme", Team: "ENG", N: 412}, "eng-412"},
		{Ref{Repo: "o/r", Task: "bw-A1b2.3"}, "bw-a1b2-3"},
	} {
		if got := ItemID(c.ref); got != c.want {
			t.Errorf("ItemID(%s) = %q, want %q", c.ref, got, c.want)
		}
	}
}
