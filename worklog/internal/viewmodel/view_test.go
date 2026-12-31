package viewmodel_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	vm "github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel/viewtest"
)

var viewConfig = config.Config{Profile: map[string]config.Profile{
	"work": {Projects: []string{"acme/*", "me/Tool"}}, "home": {Projects: []string{"me/garden"}},
}}

func TestViewOf(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		cfg                         config.Config
		chosen, inForce, unknown    string
		choices                     []string
		hasTool, hasGarden, hasNone bool
		moot                        bool
	}{
		{viewConfig, "", "none", "", []string{"home", "work", "none"}, true, true, true, false},
		{viewConfig, "work", "work", "", []string{"home", "work", "none"}, true, false, true, false},
		{viewConfig, "home", "home", "", []string{"home", "work", "none"}, false, true, true, false},
		{viewConfig, "off", "none", "off", []string{"home", "work", "none"}, true, true, true, false}, // bosun's alone
		{config.Config{}, "", "none", "", []string{"none"}, true, true, true, true},
		{config.Config{}, "old", "none", "old", []string{"none"}, true, true, true, false},
	} {
		v := vm.Of(vm.In{Config: tt.cfg, View: tt.chosen}).View
		if v.InForce != tt.inForce || v.Unknown != tt.unknown || !slices.Equal(v.Choices, tt.choices) || v.Moot() != tt.moot {
			t.Errorf("%q: %+v", tt.chosen, v)
		}
		if v.Has("me/tool") != tt.hasTool || v.Has("me/garden") != tt.hasGarden || v.Has("") != tt.hasNone {
			t.Errorf("%q has other projects", tt.chosen)
		}
		if strings.Contains(v.String(), "no profile") != (tt.unknown != "") {
			t.Errorf("%q says %q", tt.chosen, v)
		}
		for i, a := range v.Row().Actions {
			args, err := a.Command("/vault", config.Flags{Vault: "/repo"}, viewtest.Day, "")
			if err != nil || !slices.Equal(args, []string{"note", "--vault", "/repo", "view", `{"set":"` + tt.choices[i] + `"}`}) {
				t.Errorf("%s runs %q, %v", a.Label, args, err)
			}
		}
	}
	if v := vm.Of(vm.In{Config: viewConfig, ViewUnread: true}).View; !v.Unread || !v.Has("o/r") || v.Moot() || !strings.Contains(v.String(), "not readable") {
		t.Errorf("unread: %+v", v)
	}
}

// The page's sections have the filter's projects and the records with none. What it hides of what waits
// is counted, a decision as a question is, and Waits, the pulse's counts, bosun's profile and a day's
// sections are as without it.
func TestViewFilters(t *testing.T) {
	t.Parallel()
	asks := "state: WAITING\nkind: issue\nphase: question\ncreated: " + viewtest.Day + "\n"
	order := []string{"in", "out", "bare", "off", "decide"}
	rs := records(t, map[string]string{
		"in": asks + "repo: Acme/web\n", "out": asks + "repo: me/garden\n", "bare": asks, "off": asks + "repo: " + viewtest.Inactive + "\n",
		"decide": "state: TODO\nkind: decision\nrepo: o/r\ncreated: " + viewtest.Day + "\n",
	}, order...)
	of := func(view string) vm.Model {
		return vm.Of(vm.In{Records: rs, Inactive: []string{viewtest.Inactive}, Day: viewtest.Day, Config: viewConfig, Profile: "home", View: view})
	}
	all, work := of("none"), of("work")
	for _, s := range vm.PageSections {
		for _, id := range ids(work.Section(s).Rows) {
			if id != "in" && id != "bare" {
				t.Errorf("%s shows %s", s, id)
			}
		}
	}
	for _, s := range []string{vm.SectionWaiting, vm.SectionNext, vm.SectionQuick} {
		if got := ids(work.Section(s).Rows); !slices.Equal(got, []string{"in", "bare"}) {
			t.Errorf("%s has %q", s, got)
		}
	}
	if got := ids(all.Section(vm.SectionWaiting).Rows); !slices.Equal(got, []string{"in", "out", "bare"}) || all.View.Hidden != 0 {
		t.Errorf("no filter: %q, %d hidden", got, all.View.Hidden)
	}
	if work.View.Hidden != 2 || !strings.Contains(work.View.Pulse(), "2 waiting rows hidden") {
		t.Errorf("hidden %d: %s", work.View.Hidden, work.View.Pulse())
	}
	if !slices.Equal(ids(work.Waits), ids(all.Waits)) || len(work.Waits) != 4 {
		t.Errorf("what waits: %q, unfiltered %q", ids(work.Waits), ids(all.Waits))
	}
	if work.Pulse.Counts != all.Pulse.Counts || work.Profile.InForce != "home" {
		t.Errorf("pulse %+v and %+v, profile %+v", work.Pulse.Counts, all.Pulse.Counts, work.Profile)
	}
	if got, want := ids(work.Section(vm.SectionOpened).Rows), ids(all.Section(vm.SectionOpened).Rows); !slices.Equal(got, want) || len(got) != 4 {
		t.Errorf("opened %q, want %q", got, want)
	}
}
