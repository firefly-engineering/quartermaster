package viewmodel_test

import (
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	vm "github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

func TestCommand(t *testing.T) {
	t.Parallel()
	both := config.Flags{Config: "/cfg/other.toml", Vault: "/repo"}
	for _, tc := range []struct {
		verb  vm.Verb
		flags config.Flags
		text  string
		want  []string // nil for a refusal
	}{
		{vm.VerbSend, config.Flags{}, "", []string{"send", "/vault", "2026-12-20", "web-7"}},
		{vm.VerbReview, config.Flags{Vault: "/repo"}, "", []string{"send", "--vault", "/repo", "/vault", "2026-12-20", "web-7"}},
		{vm.VerbJump, config.Flags{Config: "/cfg/other.toml"}, "", []string{"send", "--config", "/cfg/other.toml", "/vault", "2026-12-20", "web-7"}},
		{vm.VerbSendBack, both, "", []string{"send", "--config", "/cfg/other.toml", "--vault", "/repo", "/vault", "2026-12-20", "web-7--send-back"}},
		{vm.VerbPublishAnyway, both, "", []string{"send", "--config", "/cfg/other.toml", "--vault", "/repo", "/vault", "2026-12-20", "web-7--publish-anyway"}},
		{vm.VerbAnswer, config.Flags{}, " use \"b\" ", []string{"note", "transition", `{"date":"2026-12-20","item":"web-7","summary":"answer: use \"b\"","to":"WAITING"}`}},
		{vm.VerbAnswer, config.Flags{Vault: "/repo"}, "use b", []string{"note", "--vault", "/repo", "transition", `{"date":"2026-12-20","item":"web-7","summary":"answer: use b","to":"WAITING"}`}},
		{vm.VerbAnswer, both, "use b", []string{"note", "--config", "/cfg/other.toml", "--vault", "/repo", "transition", `{"date":"2026-12-20","item":"web-7","summary":"answer: use b","to":"WAITING"}`}},
		{vm.VerbAnswer, both, " ", nil},
		{vm.VerbAnswer, both, "one\ntwo", nil},
		{vm.VerbSend, both, "hello", nil},
	} {
		a := vm.Action{Verb: tc.verb, ID: "web-7"}
		got, err := a.Command("/vault", tc.flags, "2026-12-20", tc.text)
		if !slices.Equal(got, tc.want) || (err != nil) != (tc.want == nil) {
			t.Errorf("%s %+v %q: %q, %v, want %q", tc.verb, tc.flags, tc.text, got, err, tc.want)
		}
		if a.NeedsText() != (tc.verb == vm.VerbAnswer) || a.Confirms() != (tc.verb == vm.VerbPublishAnyway) {
			t.Errorf("%s: needs a text %v, confirms %v", tc.verb, a.NeedsText(), a.Confirms())
		}
		if (a.Consequence() != "") != a.Confirms() {
			t.Errorf("%s: confirms %v, with the consequence %q", tc.verb, a.Confirms(), a.Consequence())
		}
	}
}

// What a choice's action hands to `worklog send` names that choice.
func TestItemNamesTheChoice(t *testing.T) {
	t.Parallel()
	for v, want := range map[vm.Verb]record.Choice{vm.VerbSendBack: record.ChoiceSendBack, vm.VerbPublishAnyway: record.ChoicePublish, vm.VerbDiscuss: ""} {
		if id, c := record.CutChoice(v.Item("web-7")); id != "web-7" || c != want {
			t.Errorf("%s: record %q, choice %q", v, id, c)
		}
	}
}

func TestLabels(t *testing.T) {
	t.Parallel()
	r := record.Record{ID: "a", Route: "/implement"}
	if err := r.SetPrompt("o/r", "Do it."); err != nil {
		t.Fatal(err)
	}
	if got := vm.Of(vm.In{Records: []*record.Record{&r}}).Section(vm.SectionBacklog).Rows[0].Actions; len(got) != 1 || got[0].Label != "/implement" {
		t.Errorf("a routed send: %+v", got)
	}
	if got := vm.VerbPublishAnyway.Label(); got != "publish anyway" {
		t.Errorf("label %q", got)
	}
}
