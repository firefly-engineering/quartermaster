// Package glob matches slash-separated paths against patterns, for bosun's auto-merge
// policy (docs/bosun.md) and the worklog publisher's deny list (spec §9.2).
//
// A pattern is split on "/" into segments. A segment that is exactly "**" matches zero or
// more whole path segments, as in `.github/workflows/**`; any other segment is matched with
// path.Match's rules, against one path segment. There is no regular expression, and no
// gitignore semantics: a pattern with no "/" matches a top-level name only, so write
// `**/*.pem` for a file anywhere.
package glob

import (
	"fmt"
	"path"
	"strings"
)

const anyDirs = "**"

// Check reports why pattern is not a valid pattern, nil when it is.
func Check(pattern string) error {
	if pattern == "" {
		return fmt.Errorf("empty pattern")
	}
	for seg := range strings.SplitSeq(pattern, "/") {
		if seg == anyDirs {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("pattern %q: %w", pattern, err)
		}
	}
	return nil
}

// Match reports whether name, a slash-separated path with no leading slash, matches pattern.
// An invalid pattern matches nothing; Check finds it at load.
func Match(pattern, name string) bool {
	return match(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func match(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == anyDirs {
			rest := pat[1:]
			if len(rest) == 0 {
				return true
			}
			for i := 0; i <= len(name); i++ {
				if match(rest, name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], name[0])
		if err != nil || !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}

// MatchAny reports whether name matches any of patterns.
func MatchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if Match(p, name) {
			return true
		}
	}
	return false
}
