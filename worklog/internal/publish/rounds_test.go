package publish

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

var (
	advise = Recommendation{Class: Advice, File: "a.go", Line: 1, Text: "rename"}
	block  = Recommendation{Class: Blocking, File: "a.go", Line: 9, Text: "leaks"}
)

// A response is due for an item the response before did not answer, told by class, file and text.
func TestResponseDue(t *testing.T) {
	t.Parallel()
	answered := []ReviewItem{{Round: 1, Recommendation: advise, Answer: AnswerDeclined, Reason: "no"}}
	moved := advise
	moved.Line = 40
	other := advise
	other.File = "b.go"
	graver := advise
	graver.Class = Blocking
	for _, c := range []struct {
		name string
		recs []Recommendation
		want bool
	}{
		{"no item", nil, false},
		{"repeated, its line moved", []Recommendation{moved}, false},
		{"another file", []Recommendation{other}, true},
		{"another class", []Recommendation{graver}, true},
		{"one new among repeats", []Recommendation{moved, block}, true},
	} {
		if got := ResponseDue(SetRound(answered, 2, c.recs), 2); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	// An item nothing answered is new, whatever an earlier round said.
	if !ResponseDue(SetRound(nil, 1, []Recommendation{advise}), 1) {
		t.Error("the first review's item is not new")
	}
}

// The last response is the latest round anything answered: a replaced review, which none did,
// does not make its repeats new.
func TestResponseDueAfterAReplacedReview(t *testing.T) {
	t.Parallel()
	answered := []ReviewItem{{Round: 1, Recommendation: advise, Answer: AnswerDone}, {Round: 2, Recommendation: advise}}
	if ResponseDue(SetRound(answered, 3, []Recommendation{advise}), 3) {
		t.Error("a repeat of an answered item is new after an unanswered review")
	}
}

// A text that reads as a block on its own is inline in the body: it mentions nobody and closes
// no issue there either.
func TestRecommendationsNeutraliseBlockLikeText(t *testing.T) {
	t.Parallel()
	for _, hostile := range []string{"# ~~~ @bob fixes #5", "# [a]: @bob fixes #5"} {
		text := plainText(hostile, MaxRecommendationText)
		body := WithRecommendations("", nil, []ReviewItem{{Round: 1, Answer: AnswerDeclined, Reason: text,
			Recommendation: Recommendation{Class: Advice, File: "a.go", Line: 1, Text: text}}}, 0)
		if strings.Count(body, "`@bob`") != 2 || strings.Count(body, "@bob") != 2 || strings.Contains(body, " fixes #5") {
			t.Errorf("%q:\n%s", hostile, body)
		}
	}
}

// A report answers each item of the round once, and declines no blocking one.
func TestApplyResponses(t *testing.T) {
	t.Parallel()
	items := []ReviewItem{{Round: 1, Recommendation: advise, Answer: AnswerDone}, {Round: 2, Recommendation: advise}, {Round: 2, Recommendation: block}}
	got, err := ApplyResponses(items, 2, []Response{{Item: 2, Answer: AnswerDeclined, Reason: "no"}, {Item: 3, Answer: AnswerDone}})
	if err != nil || got[1].Answer != AnswerDeclined || got[1].Reason != "no" || got[2].Answer != AnswerDone || items[1].Answer != "" {
		t.Fatalf("got %+v, %v; items %+v", got, err, items)
	}
	for _, c := range []struct {
		why  string
		list []Response
	}{
		{"item 3 has no response", []Response{{Item: 2, Answer: AnswerDone}}},
		{"item 1 was not asked", []Response{{Item: 1, Answer: AnswerDone}}},
		{"item 4 was not asked", []Response{{Item: 4, Answer: AnswerDone}}},
		{"may not be declined", []Response{{Item: 2, Answer: AnswerDone}, {Item: 3, Answer: AnswerDeclined, Reason: "no"}}},
	} {
		if _, err := ApplyResponses(items, 2, c.list); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v", c.why, err)
		}
	}
}

func TestParseReportResponses(t *testing.T) {
	t.Parallel()
	const head = `{"state":"IN_REVIEW","summary":"s","changes":[{"bookmark":"b","title":"t","body":""}],"responses":`
	r, err := ParseReport([]byte(head+`[{"item":1,"did":"declined","reason":"see [here](https://x.example)"}]}`), nil)
	if err != nil || !slices.Equal(r.Responses, []Response{{Item: 1, Answer: AnswerDeclined, Reason: "see here"}}) {
		t.Fatalf("%+v, %v", r.Responses, err)
	}
	for why, list := range map[string]string{
		"neither done nor declined": `[{"item":1,"did":"maybe"}]`,
		"needs a reason":            `[{"item":1,"did":"declined"}]`,
		"answered twice":            `[{"item":1,"did":"done"},{"item":1,"did":"done"}]`,
		"not an item number":        `[{"did":"done"}]`,
	} {
		if _, err := ParseReport([]byte(head+list+"}"), nil); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v", why, err)
		}
	}
	if _, err := ParseReport([]byte(`{"state":"WAITING","summary":"stuck: x","responses":[{"item":1,"did":"done"}]}`), nil); err == nil {
		t.Error("a waiting report has responses")
	}
}

// What the responder is asked, and told to write, is what is checked.
func TestAskedRecommendationsAndFormat(t *testing.T) {
	t.Parallel()
	items := []ReviewItem{{Round: 1, Recommendation: advise, Answer: AnswerDone}, {Round: 2, Recommendation: block}}
	b, err := AskedRecommendations(items, 2)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Recommendations []asked }
	if err := json.Unmarshal(b, &got); err != nil || !slices.Equal(got.Recommendations, []asked{{2, block}}) {
		t.Fatalf("%s: %+v, %v", b, got, err)
	}
	for _, want := range []string{`"responses"`, `"item"`, `"did": "done" or "declined"`, `"reason"`, "`" + AskedFile + "`"} {
		if !strings.Contains(ResponsesFormat(), want) {
			t.Errorf("no %s in %q", want, ResponsesFormat())
		}
	}
}

// A review is final when it is the last the cap allows and an earlier round was answered.
func TestFinalReview(t *testing.T) {
	t.Parallel()
	answered := []ReviewItem{{Round: 1, Recommendation: advise, Answer: AnswerDone}}
	unanswered := []ReviewItem{{Round: 1, Recommendation: advise}}
	for _, c := range []struct {
		name          string
		items         []ReviewItem
		round, rounds int
		want          bool
	}{
		{"the only review", nil, 1, 1, false},
		{"the first of two", nil, 1, 2, false},
		{"the last, after a response", answered, 2, 2, true},
		{"past the cap, after a response", answered, 3, 2, true},
		{"not the last", answered, 2, 3, false},
		{"after a review that recommended nothing", nil, 2, 2, false},
		{"after a review nobody answered", unanswered, 2, 2, false},
		{"answers of its own round", answered, 1, 1, false},
	} {
		if got := FinalReview(c.items, c.round, c.rounds); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// A final reviewer is given every earlier answered item, of whatever round, with its answer.
func TestAnsweredRecommendations(t *testing.T) {
	t.Parallel()
	b, err := AnsweredRecommendations([]ReviewItem{
		{Round: 1, Recommendation: advise, Answer: AnswerDeclined, Reason: "no"},
		{Round: 2, Recommendation: advise},
		{Round: 3, Recommendation: block, Answer: AnswerDone},
		{Round: 4, Recommendation: block},
	}, 4)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Recommendations []answeredItem }
	want := []answeredItem{{asked{1, advise}, 1, AnswerDeclined, "no"}, {asked{3, block}, 3, AnswerDone, ""}}
	if err := json.Unmarshal(b, &got); err != nil || !slices.Equal(got.Recommendations, want) {
		t.Errorf("%s: %+v, %v", b, got, err)
	}
}
