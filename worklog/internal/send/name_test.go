package send

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func TestAgentName(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("abcdefghij", 4) // 40 characters
	for _, c := range []struct {
		name, repo, suffix string
		taken              []string
		want               string
	}{
		{"plain", "quartermaster", "97", nil, "quartermaster-97"},
		{"uppercase, dot and underscore", "My.Repo_X", "5", nil, "my-repo_x-5"},
		{"a leading digit", "1password", "5", nil, "a1password-5"},
		{"a leading dash", "-x", "5", nil, "a-x-5"},
		{"a harness suffix", "worklog", "claude", nil, "worklog-claude"},
		{"long, cut to fit", long, "123", nil, "abcdefghijabcdefghijabcdefgh-123"},
		{"long, its base taken", long, "123", []string{"abcdefghijabcdefghijabcdefgh-123"}, "abcdefghijabcdefghijabcdef-123-2"},
		{"base taken", "b", "5", []string{"b-5"}, "b-5-2"},
		{"base and base-2 taken", "b", "5", []string{"b-5", "b-5-2"}, "b-5-3"},
		{"another repo's name does not count", "b", "5", []string{"bb-5", "a-b-5", "c-5", "b-6"}, "b-5"},
	} {
		got := AgentName(c.repo, c.suffix, c.taken)
		if got != c.want {
			t.Errorf("%s: AgentName(%q, %q, %q) = %q, want %q", c.name, c.repo, c.suffix, c.taken, got, c.want)
		}
		if !validName(got) {
			t.Errorf("%s: %q is not a valid agent name", c.name, got)
		}
		if !IsAgentName(got, c.repo, c.suffix) {
			t.Errorf("%s: IsAgentName(%q, %q, %q) is false", c.name, got, c.repo, c.suffix)
		}
	}
}

// validName reports whether s matches an agent name's [a-z][a-z0-9_-]{0,31}.
func validName(s string) bool {
	if len(s) == 0 || len(s) > 32 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

func TestTabLabel(t *testing.T) {
	t.Parallel()
	longTitle := "A re-publish starts two CI runs for one head, and the cancelled one makes the PR read as stuck"
	for _, c := range []struct {
		name string
		rec  record.Record
		want string
	}{
		{
			name: "id and title",
			rec:  record.Record{ID: "quartermaster-518", Title: "a re-publish starts two CI runs"},
			want: "quartermaster-518 a re-publish starts two CI runs",
		},
		{
			name: "implement route omitted",
			rec:  record.Record{ID: "quartermaster-518", Route: "/implement", Title: "a re-publish starts two CI runs"},
			want: "quartermaster-518 a re-publish starts two CI runs",
		},
		{
			name: "mass-implement route omitted",
			rec:  record.Record{ID: "batch-c", Route: "/mass-implement", Title: "Run batch"},
			want: "batch-c Run batch",
		},
		{
			name: "triage route leads",
			rec:  record.Record{ID: "quartermaster-518", Route: "/triage", Title: "a re-publish starts two CI runs"},
			want: "triage quartermaster-518 a re-publish starts two CI runs",
		},
		{
			name: "other non-implementation route leads",
			rec:  record.Record{ID: "session-store", Route: "/grill-with-docs", Title: "which session store?"},
			want: "grill-with-docs session-store which session store?",
		},
		{
			name: "empty title",
			rec:  record.Record{ID: "quartermaster-518", Route: "/triage"},
			want: "triage quartermaster-518",
		},
		{
			name: "whitespace and control characters collapsed",
			rec:  record.Record{ID: "quartermaster-518", Title: "  two\n\tlines\x07 here  "},
			want: "quartermaster-518 two lines here",
		},
		{
			name: "long title cut to MaxTabLabel",
			rec:  record.Record{ID: "quartermaster-518", Title: longTitle},
			want: "quartermaster-518 A re-publish starts two CI runs for one head,…",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := TabLabel(&c.rec)
			if got != c.want {
				t.Errorf("TabLabel = %q (%d runes), want %q (%d runes)", got, utf8.RuneCountInString(got), c.want, utf8.RuneCountInString(c.want))
			}
			if utf8.RuneCountInString(got) > MaxTabLabel {
				t.Errorf("TabLabel exceeds MaxTabLabel (%d): %q", MaxTabLabel, got)
			}
		})
	}
}

func TestUnattendedTabLabel(t *testing.T) {
	t.Parallel()
	defaults := config.Defaults().Dispatch
	long := TabLabel(&record.Record{
		ID:    "quartermaster-518",
		Title: "A re-publish starts two CI runs for one head, and the cancelled one makes the PR read as stuck",
	})
	for _, c := range []struct {
		name  string
		cfg   config.Dispatch
		role  config.Role
		label string
		want  string
	}{
		{"implement default", defaults, config.RoleImplement, "r-11", "🤖 r-11"},
		{"rework default", defaults, config.RoleRework, "r-11", "♻️ r-11"},
		{"review default", defaults, config.RoleReview, "r-11", "🔍 r-11"},
		{"respond default", defaults, config.RoleRespond, "r-11", "💬 r-11"},
		{"triage default", defaults, config.RoleTriage, "triage quartermaster-518 fix CI", "🏷️ triage quartermaster-518 fix CI"},
		{"empty prefix", config.Dispatch{}, config.RoleImplement, "r-11", "r-11"},
		{"empty label", defaults, config.RoleImplement, "", ""},
		{"long label cut to MaxTabLabel", defaults, config.RoleImplement, long, "🤖 quartermaster-518 A re-publish starts two CI runs for one hea…"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := UnattendedTabLabel(c.cfg, c.role, c.label)
			if got != c.want {
				t.Errorf("UnattendedTabLabel(%q, %q) = %q (%d runes), want %q (%d runes)",
					c.role, c.label, got, utf8.RuneCountInString(got), c.want, utf8.RuneCountInString(c.want))
			}
			if utf8.RuneCountInString(got) > MaxTabLabel {
				t.Errorf("UnattendedTabLabel exceeds MaxTabLabel (%d): %q", MaxTabLabel, got)
			}
		})
	}
	off := config.Defaults().Dispatch
	off.UnattendedLabelPrefixes[config.RoleReview] = ""
	if got := UnattendedTabLabel(off, config.RoleReview, "r-11"); got != "r-11" {
		t.Errorf("review off = %q, want r-11", got)
	}
	if got := UnattendedTabLabel(off, config.RoleImplement, "r-11"); got != "🤖 r-11" {
		t.Errorf("implement unaffected = %q, want 🤖 r-11", got)
	}
}
