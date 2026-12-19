package note

import (
	"strings"
	"testing"
)

func TestFindPromptAndRenderPromptRoundTrip(t *testing.T) {
	t.Parallel()
	cb, err := RenderPrompt("quartermaster-7", PromptUnit{To: "o/r", Body: "do it\n\nthen stop"})
	if err != nil {
		t.Fatal(err)
	}
	body := "Some notes.\n\n" + cb + "\nMore notes.\n"
	p, err := FindPrompt([]byte(body), "quartermaster-7")
	if err != nil || p == nil {
		t.Fatalf("%v %v", p, err)
	}
	if p.To != "o/r" || p.Body != "do it\n\nthen stop\n" {
		t.Errorf("%+v", p)
	}
	if got := body[p.Start:p.End]; strings.TrimSpace(got) != strings.TrimSpace(cb) {
		t.Errorf("span %q", got)
	}
	if p, err := FindPrompt([]byte("just notes\n"), "x"); p != nil || err != nil {
		t.Errorf("no callout: %v %v", p, err)
	}
	if _, err := FindPrompt([]byte(body), "other"); err == nil {
		t.Error("an id mismatch was accepted")
	}
}
