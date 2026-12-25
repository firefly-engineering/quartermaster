package publish

import (
	"slices"
	"strings"
	"testing"
)

const (
	verdictC1 = "0123456789abcdef0123456789abcdef01234567"
	verdictC2 = "89abcdef0123456789abcdef0123456789abcdef"
)

// TestParseVerdict is the verdict's acceptance list: what it refuses, and what it keeps.
func TestParseVerdict(t *testing.T) {
	t.Parallel()
	refuse := []struct{ name, in, why string }{
		{"unknown field", `{"verdict":"approve","reason":"r","commits":["` + verdictC1 + `"],"push":true}`, "unknown field"},
		{"oversized", `{"verdict":"approve","reason":"` + strings.Repeat("a", MaxVerdictSize) + `","commits":["` + verdictC1 + `"]}`, "bytes"},
		{"bad verdict", `{"verdict":"yes","reason":"r","commits":["` + verdictC1 + `"]}`, "want approve or refuse"},
		{"no verdict", `{"reason":"r","commits":["` + verdictC1 + `"]}`, "want approve or refuse"},
		{"not json", `approve`, "JSON"},
		{"cut short", `{"verdict":`, "cut short"},
		{"trailing", `{"verdict":"approve","reason":"r","commits":["` + verdictC1 + `"]} {}`, "more after"},
		{"wrong type", `{"verdict":"approve","reason":"r","commits":"` + verdictC1 + `"}`, "wrong type"},
		{"no commits", `{"verdict":"approve","reason":"r","commits":[]}`, "commits"},
		{"short commit", `{"verdict":"approve","reason":"r","commits":["0123abc"]}`, "not a full commit id"},
		{"revset for a commit", `{"verdict":"approve","reason":"r","commits":["main..@"]}`, "not a full commit id"},
		{"refuse with no reason", `{"verdict":"refuse","reason":" ","commits":["` + verdictC1 + `"]}`, "reason"},
	}
	for _, c := range refuse {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseVerdict([]byte(c.in))
			if err == nil || !strings.Contains(err.Error(), c.why) {
				t.Errorf("err %v, want one with %q", err, c.why)
			}
			if err != nil && strings.Contains(err.Error(), strings.Repeat("a", 50)) {
				t.Error("the error echoes the content")
			}
		})
	}
	v, err := ParseVerdict([]byte(`{"verdict":"refuse","reason":"reads **~/.ssh**, see [here](https://evil.example) <b>x</b>","commits":["` + verdictC2 + `","` + verdictC1 + `"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if v.Verdict != Refuse || v.Reason != "reads ~/.ssh, see here x" || !slices.Equal(v.Commits, []string{verdictC2, verdictC1}) {
		t.Errorf("verdict %+v", v)
	}
}

// TestVerdictFormat checks that the example verdict shown by VerdictFormat parses with
// ParseVerdict for both verdict choices.
func TestVerdictFormat(t *testing.T) {
	t.Parallel()
	got := VerdictFormat()

	want := "When you have judged, write your verdict to `verdict.json` in your working directory, " +
		"as one JSON object written to a temporary file there and renamed into place: " +
		`{"verdict": "approve" or "refuse", "reason": "<plain text, no links>", "commits": ["<each commit id above, in full>"]}.`
	if got != want {
		t.Errorf("VerdictFormat() =\n%s\nwant:\n%s", got, want)
	}

	_, afterObj, ok := strings.Cut(got, "renamed into place: ")
	if !ok {
		t.Fatalf("missing object lead in %q", got)
	}
	obj := strings.TrimSuffix(afterObj, ".")
	approve, refuse := splitOr(t, obj)
	choices := approve + " or " + refuse

	for _, choice := range []struct {
		quoted string
		want   string
	}{
		{approve, Approve},
		{refuse, Refuse},
	} {
		raw := strings.Replace(obj, choices, choice.quoted, 1)
		raw = strings.Replace(raw, "<each commit id above, in full>", verdictC1, 1)
		v, err := ParseVerdict([]byte(raw))
		if err != nil {
			t.Fatalf("ParseVerdict(%s) = %v", raw, err)
		}
		if v.Verdict != choice.want || !slices.Equal(v.Commits, []string{verdictC1}) {
			t.Errorf("parsed %+v from %s", v, raw)
		}
	}
}
