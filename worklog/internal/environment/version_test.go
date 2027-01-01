package environment

import (
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/quota"
)

func TestParseSemver(t *testing.T) {
	t.Parallel()
	valid := []struct {
		in    string
		major int
		minor int
		patch int
		pre   string
		build string
	}{
		{"0.0.0", 0, 0, 0, "", ""},
		{"2.1.358", 2, 1, 358, "", ""},
		{"1.0.0-alpha.1", 1, 0, 0, "alpha.1", ""},
		{"1.0.0-0.3.7", 1, 0, 0, "0.3.7", ""},
		{"1.0.0+20130313144700", 1, 0, 0, "", "20130313144700"},
		{"1.0.0-beta.2+exp.sha.5114f85", 1, 0, 0, "beta.2", "exp.sha.5114f85"},
	}
	for _, c := range valid {
		v, err := ParseSemver(c.in)
		if err != nil {
			t.Errorf("ParseSemver(%q): %v", c.in, err)
			continue
		}
		if v.Major != c.major || v.Minor != c.minor || v.Patch != c.patch || strings.Join(v.Pre, ".") != c.pre || v.Build != c.build || v.String() != c.in {
			t.Errorf("ParseSemver(%q) = %+v", c.in, v)
		}
	}

	invalid := []string{
		"", "1", "1.2", "1.2.3.4", "v1.2.3", "01.2.3", "1.02.3", "1.2.03",
		"1.2.3-", "1.2.3+", "1.2.3-01", "1.2.3-alpha..1", "1.2.3-alpha_1", "1.2.3+build..1", "not-a-version",
	}
	for _, s := range invalid {
		if v, err := ParseSemver(s); err == nil {
			t.Errorf("ParseSemver(%q) = %+v, want error", s, v)
		}
	}
}

func TestVersionCompare(t *testing.T) {
	t.Parallel()
	// Ascending precedence order per SemVer 2.0.0 §11.
	ordered := []string{
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-alpha.beta",
		"1.0.0-beta",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-rc.1",
		"1.0.0",
		"2.1.9",
		"2.1.10",
		"2.1.318",
		"2.1.358",
		"2.2.0",
		"3.0.0",
	}
	vs := make([]Version, len(ordered))
	for i, s := range ordered {
		v, err := ParseSemver(s)
		if err != nil {
			t.Fatalf("ParseSemver(%q): %v", s, err)
		}
		vs[i] = v
	}
	for i := range vs {
		if c := vs[i].Compare(vs[i]); c != 0 {
			t.Errorf("%s == %s: got %d", vs[i], vs[i], c)
		}
		for j := i + 1; j < len(vs); j++ {
			if c := vs[i].Compare(vs[j]); c >= 0 {
				t.Errorf("%s < %s: got %d", vs[i], vs[j], c)
			}
			if c := vs[j].Compare(vs[i]); c <= 0 {
				t.Errorf("%s > %s: got %d", vs[j], vs[i], c)
			}
		}
	}
	// Build metadata is ignored in precedence.
	a, _ := ParseSemver("2.1.358+build.1")
	b, _ := ParseSemver("2.1.358+build.2")
	if a.Compare(b) != 0 {
		t.Errorf("build metadata affected comparison: %s vs %s", a, b)
	}
}

func TestParseVersion(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kind, out, want string
	}{
		{quota.KindClaude, "2.1.358 (Claude Code)\n", "2.1.358"},
		{quota.KindClaude, "\n  2.1.318\n", "2.1.318"},
		{quota.KindAntigravity, "agy version 1.5.29 (built for darwin/arm64)\n", "1.5.29"},
		{quota.KindAntigravity, "agy 1.5.29\n", "1.5.29"},
		{quota.KindAntigravity, "antigravity v1.5.29\n", "1.5.29"},
		{quota.KindAntigravity, "1.5.29\n", "1.5.29"},
		{quota.KindOmp, "0.5.1\n", "0.5.1"},
		{quota.KindOmp, "omp v0.5.1\n", "0.5.1"},
	} {
		v, err := ParseVersion(c.kind, c.out)
		if err != nil || v.String() != c.want {
			t.Errorf("ParseVersion(%q, %q) = %q, %v; want %q", c.kind, c.out, v, err, c.want)
		}
	}

	for _, c := range []struct{ kind, out string }{
		{quota.KindClaude, ""},
		{quota.KindClaude, "   \n"},
		{quota.KindClaude, "Claude Code (dev)"},
		{quota.KindAntigravity, "agy version"},
		{"custom", "1.0.0"},
	} {
		if v, err := ParseVersion(c.kind, c.out); err == nil {
			t.Errorf("ParseVersion(%q, %q) = %q, want error", c.kind, c.out, v)
		}
	}

	for _, kind := range []string{quota.KindClaude, quota.KindAntigravity, quota.KindOmp} {
		if args, ok := VersionArgs(kind); !ok || len(args) == 0 {
			t.Errorf("VersionArgs(%q) = %q, %v", kind, args, ok)
		}
	}
	if args, ok := VersionArgs("unknown"); ok || len(args) != 0 {
		t.Errorf("VersionArgs(unknown) = %q, %v", args, ok)
	}
}

func TestCompareVersionWarning(t *testing.T) {
	t.Parallel()
	here := func(out string, found bool, err error) func() ([]byte, bool, error) {
		return func() ([]byte, bool, error) { return []byte(out), found, err }
	}
	if w := CompareVersionWarning("cl", "", quota.KindClaude, []byte("2.1.318 (Claude Code)\n"), nil, here("2.1.358 (Claude Code)\n", true, nil)); w != "harness cl: version 2.1.318 is older than this machine's 2.1.358" {
		t.Errorf("older: %q", w)
	}
	if w := CompareVersionWarning("cl", "image qm-base:abc", quota.KindClaude, []byte("2.1.318\n"), nil, here("2.1.358\n", true, nil)); w != "harness cl: image qm-base:abc has version 2.1.318, older than this machine's 2.1.358" {
		t.Errorf("older in image: %q", w)
	}
	if w := CompareVersionWarning("cl", "", quota.KindClaude, []byte("2.1.358 (Claude Code)\n"), nil, here("2.1.358 (Claude Code)\n", true, nil)); w != "" {
		t.Errorf("equal: %q", w)
	}
	if w := CompareVersionWarning("cl", "", quota.KindClaude, []byte("2.1.400 (Claude Code)\n"), nil, here("2.1.358 (Claude Code)\n", true, nil)); w != "" {
		t.Errorf("newer: %q", w)
	}
	if w := CompareVersionWarning("cl", "", quota.KindClaude, nil, errors.New("exit status 1"), here("2.1.358\n", true, nil)); !strings.Contains(w, "harness cl: its version could not be read: exit status 1") {
		t.Errorf("command failed: %q", w)
	}
	if w := CompareVersionWarning("cl", "", quota.KindClaude, []byte("garbage\n"), nil, here("2.1.358\n", true, nil)); !strings.Contains(w, "harness cl: its version could not be read:") {
		t.Errorf("unparseable: %q", w)
	}
	if w := CompareVersionWarning("cl", "", quota.KindClaude, []byte("2.1.318\n"), nil, here("", false, nil)); w != "" {
		t.Errorf("absent locally: %q", w)
	}
	if w := CompareVersionWarning("cl", "", quota.KindClaude, []byte("2.1.318\n"), nil, here("nope\n", true, nil)); !strings.Contains(w, "this machine's version could not be read") {
		t.Errorf("unreadable locally: %q", w)
	}
}
