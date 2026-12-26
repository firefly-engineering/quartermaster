package publish

import (
	"strings"
	"testing"
)

func TestParseReportRework(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", MaxLessons+10)
	rep, err := ParseReport([]byte(`{"state":"IN_REVIEW","summary":"s","lessons":"`+long+`","changes":[{"bookmark":"b","title":"t"}]}`), nil)
	if err != nil || len([]rune(rep.Lessons)) != MaxLessons {
		t.Fatalf("%d runes, %v", len([]rune(rep.Lessons)), err)
	}
	rep, err = ParseReport([]byte(`{"state":"IN_REVIEW","summary":"s","keep_first":"[x](https://x.example)\n<b>fine</b>"}`), nil)
	if err != nil || rep.KeepFirst != "x fine" {
		t.Fatalf("%q, %v", rep.KeepFirst, err)
	}
	for _, bad := range []string{
		`{"state":"IN_REVIEW","summary":"s","keep_first":" "}`,
		`{"state":"IN_REVIEW","summary":"s","keep_first":"w","changes":[{"bookmark":"b","title":"t"}]}`,
		`{"state":"IN_REVIEW","summary":"s","keep_first":"w","responses":[{"item":1,"did":"done"}]}`,
		`{"state":"WAITING","summary":"question: q","keep_first":"w"}`,
	} {
		if _, err := ParseReport([]byte(bad), nil); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestWithRework(t *testing.T) {
	t.Parallel()
	if got := WithRework("body", &Rework{}, false); got != "body" {
		t.Errorf("a rework at work: %q", got)
	}
	kept := &Rework{Outcome: ReworkKept, Reason: "```@who fixes #4"}
	got := WithRework("body", kept, false)
	if strings.Contains(got, " @who") || strings.Contains(got, "fixes #4") {
		t.Errorf("not neutralised: %q", got)
	}
	if got := WithRework("body", kept, true); strings.Contains(got, "who") {
		t.Errorf("a private task's reason: %q", got)
	}
}

func TestReworkFormats(t *testing.T) {
	t.Parallel()
	for format, key := range map[string]string{LessonsFormat(): `"lessons"`, ReworkFormat(): `"keep_first"`} {
		if !strings.Contains(format, key) {
			t.Errorf("%q lacks %s", format, key)
		}
	}
}
