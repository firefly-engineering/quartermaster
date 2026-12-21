package glob

import "testing"

func TestMatch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pattern, name string
		want          bool
	}{
		{".github/workflows/**", ".github/workflows/ci.yml", true},
		{".github/workflows/**", ".github/workflows/a/b/ci.yml", true},
		{".github/workflows/**", ".github/other/ci.yml", false},
		{".github/workflows/**", "x/.github/workflows/ci.yml", false},
		{"**/*.pem", "a/b/key.pem", true},
		{"**/*.pem", "key.pem", true},
		{"**/*.pem", "key.pem.txt", false},
		{"*.lock", "go.lock", true},
		{"*.lock", "a/go.lock", false},
		{"a/**/z", "a/z", true},
		{"a/**/z", "a/b/c/z", true},
		{"a/**/z", "a/b/c/y", false},
		{"docs/*.md", "docs/a.md", true},
		{"docs/*.md", "docs/x/a.md", false},
		{"nix/[ab]*", "nix/a1", true},
		{"nix/[ab]*", "nix/c1", false},
		{"**", "any/thing", true},
		{"[", "x", false},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+" "+tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Match(tt.pattern, tt.name); got != tt.want {
				t.Errorf("Match(%q, %q) = %v, want %v", tt.pattern, tt.name, got, tt.want)
			}
		})
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	for pattern, ok := range map[string]bool{"a/**": true, "**/*.go": true, "[": false, "a/[/b": false, "": false} {
		if err := Check(pattern); (err == nil) != ok {
			t.Errorf("Check(%q) = %v, want ok=%v", pattern, err, ok)
		}
	}
}

func TestMatchAny(t *testing.T) {
	t.Parallel()
	if !MatchAny([]string{"x", "a/**"}, "a/b") || MatchAny(nil, "a/b") {
		t.Error("MatchAny wrong")
	}
}
