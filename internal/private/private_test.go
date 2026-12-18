package private

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	for _, tc := range []struct{ remote, err string }{
		{"private", ""},
		{"", "not set"},
		{"origin", "public remote"},
		{"-x", "not a remote name"},
		{"a b", "not a remote name"},
	} {
		err := Config{Remote: tc.remote}.Validate()
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("Validate(%q) = %v, want %q", tc.remote, err, tc.err)
		}
	}
}

func TestVerify(t *testing.T) {
	urls := func(m map[string]string) Git {
		return func(_ context.Context, args ...string) ([]byte, error) {
			if got := strings.Join(args[:3], " "); got != "-C /co remote" {
				t.Errorf("args = %v", args)
			}
			if len(args) == 3 { // the remote list
				var names []string
				for n := range m {
					names = append(names, n)
				}
				return []byte(strings.Join(names, "\n") + "\n"), nil
			}
			u, ok := m[args[4]]
			if !ok {
				return nil, errors.New("no such remote")
			}
			return []byte(u + "\n"), nil
		}
	}
	for _, tc := range []struct {
		name string
		urls map[string]string
		err  string
		off  bool
	}{
		{"distinct", map[string]string{"origin": "git@h:o/r.git", "priv": "git@h:o/r-private.git"}, "", false},
		{"same url", map[string]string{"origin": "git@h:o/r.git", "priv": "git@h:o/r.git"}, "origin's URL", false},
		{"same url, spelled apart", map[string]string{"origin": "https://h/o/r.git", "priv": "https://h/o/r/"}, "origin's URL", false},
		{"no such remote", map[string]string{"origin": "x"}, `private remote "priv" does not exist in /co, so its private tracker is off`, true},
		{"no origin", map[string]string{"priv": "y"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Verify(t.Context(), urls(tc.urls), "/co", "priv")
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("Verify = %v, want %q", err, tc.err)
			}
			if Off(err) != tc.off {
				t.Errorf("Off(%v) = %v, want %v", err, Off(err), tc.off)
			}
		})
	}
	t.Run("unreadable remote list fails closed", func(t *testing.T) {
		err := Verify(t.Context(), func(context.Context, ...string) ([]byte, error) { return nil, errors.New("not a git repository") }, "/co", "priv")
		if err == nil || Off(err) || !strings.Contains(err.Error(), "not a git repository") {
			t.Errorf("Verify = %v, want a hard error", err)
		}
	})
}

func TestCheckouts(t *testing.T) {
	co := Checkouts(map[string]string{"o/r": "/co/o/r", "o/empty": ""})
	if dir, err := co("o/r"); err != nil || dir != "/co/o/r" {
		t.Errorf("o/r: %q, %v", dir, err)
	}
	for _, p := range []string{"o/empty", "o/other"} {
		if _, err := co(p); err == nil {
			t.Errorf("%s: no error", p)
		}
	}
}

func TestRunnersReportMissingTools(t *testing.T) {
	if _, err := GitRunner("", nil)(t.Context(), "status"); err == nil || !strings.Contains(err.Error(), "git not found") {
		t.Errorf("git: %v", err)
	}
	if _, err := BeadworkRunner("", nil)(t.Context(), "/co", "sync"); err == nil || !strings.Contains(err.Error(), "bw not found") {
		t.Errorf("bw: %v", err)
	}
}
