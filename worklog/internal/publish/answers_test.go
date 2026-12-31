package publish

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// Answers go to the comments they number. One with none, or only a link, stays open, and an answer to no
// comment is left out: none refuses the report.
func TestAnswers(t *testing.T) {
	t.Parallel()
	parse := func(answers string) (Report, error) {
		return ParseReport([]byte(`{"state":"WAITING","summary":"question: x","answers":`+answers+`}`), nil)
	}
	rep, err := parse(`[{"comment":2,"answer":"It *is* [needed](https://x.test)."},{"comment":1,"answer":"https://x.test"},{"comment":9,"answer":"x"},{"comment":0,"answer":"x"},{"comment":-1,"answer":"x"}]`)
	if err != nil {
		t.Fatal(err)
	}
	was := &runlog.DevReview{Head: "1", Comments: []runlog.DevComment{{Text: "a"}, {Text: "b"}}}
	got := ApplyAnswers(was, rep.Answers)
	if got == nil || got.Comments[0].Answer != "" || got.Comments[1].Answer != "It is needed." || was.Comments[1].Answer != "" {
		t.Errorf("got %+v, from %+v", got, was)
	}
	if ApplyAnswers(nil, rep.Answers) != nil || ApplyAnswers(was, nil) != nil {
		t.Error("nothing to answer, or no answer, changed the review")
	}
	if f := AnswersFormat(); !strings.Contains(f, `"answers": [{"comment": `) || !strings.Contains(f, `"answer": `) {
		t.Errorf("the format %q", f)
	}
}
