package environment

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

const (
	// versionWait bounds one harness version query so a hung program never stalls preflight or dispatch.
	versionWait = 10 * time.Second
	// versionMaxOutput caps the bytes read from a harness version command.
	versionMaxOutput = 4096
)

// Version is a parsed semantic version (SemVer 2.0.0: major.minor.patch[-prerelease][+build]).
type Version struct {
	Major, Minor, Patch int
	Pre                 []string // dot-separated prerelease identifiers; nil when none
	Build               string   // build metadata after '+'; ignored by Compare
	Raw                 string   // canonical string without any leading "v"
}

// String returns the canonical version string.
func (v Version) String() string { return v.Raw }

// Compare orders v against other per SemVer 2.0.0 precedence rules:
// negative when v is older than other, 0 when equal, positive when newer.
// Build metadata does not affect precedence.
func (v Version) Compare(other Version) int {
	if c := cmp.Or(
		cmp.Compare(v.Major, other.Major),
		cmp.Compare(v.Minor, other.Minor),
		cmp.Compare(v.Patch, other.Patch),
	); c != 0 {
		return c
	}
	switch {
	case len(v.Pre) == 0 && len(other.Pre) == 0:
		return 0
	case len(v.Pre) == 0:
		return 1
	case len(other.Pre) == 0:
		return -1
	}
	for i := range min(len(v.Pre), len(other.Pre)) {
		a, b := v.Pre[i], other.Pre[i]
		aNum, bNum := isDigits(a), isDigits(b)
		var c int
		switch {
		case aNum && bNum:
			c = cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
		case aNum:
			c = -1
		case bNum:
			c = 1
		default:
			c = cmp.Compare(a, b)
		}
		if c != 0 {
			return c
		}
	}
	return cmp.Compare(len(v.Pre), len(other.Pre))
}

// ParseSemver parses a SemVer 2.0.0 version string (major.minor.patch[-prerelease][+build]).
func ParseSemver(s string) (Version, error) {
	if s == "" {
		return Version{}, errors.New("empty version")
	}
	core, build, hasBuild := strings.Cut(s, "+")
	if hasBuild {
		if err := checkIdentifiers(build, false); err != nil {
			return Version{}, fmt.Errorf("invalid build metadata in %q: %w", s, err)
		}
	}
	nums, preStr, hasPre := strings.Cut(core, "-")
	var pre []string
	if hasPre {
		if err := checkIdentifiers(preStr, true); err != nil {
			return Version{}, fmt.Errorf("invalid prerelease in %q: %w", s, err)
		}
		pre = strings.Split(preStr, ".")
	}
	parts := strings.Split(nums, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("%q is not a major.minor.patch version", s)
	}
	var ns [3]int
	for i, p := range parts {
		if !isDigits(p) || (len(p) > 1 && p[0] == '0') {
			return Version{}, fmt.Errorf("invalid numeric component %q in %q", p, s)
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return Version{}, fmt.Errorf("invalid numeric component %q in %q: %w", p, s, err)
		}
		ns[i] = n
	}
	return Version{Major: ns[0], Minor: ns[1], Patch: ns[2], Pre: pre, Build: build, Raw: s}, nil
}

// VersionArgs returns the arguments to pass to a harness program of kind to print its version.
// ok is false when kind has no known version command.
func VersionArgs(kind string) (args []string, ok bool) {
	switch kind {
	case quota.KindClaude, quota.KindAntigravity, quota.KindOmp:
		return []string{"--version"}, true
	default:
		return nil, false
	}
}

// ParseVersion parses the standard output of a harness kind's version command according to its
// output format and version scheme.
func ParseVersion(kind, output string) (Version, error) {
	line := firstNonEmptyLine(output)
	if line == "" {
		return Version{}, errors.New("version command printed nothing")
	}
	switch kind {
	case quota.KindClaude:
		// e.g. "2.1.358 (Claude Code)" or "2.1.358"
		return ParseSemver(strings.Fields(line)[0])
	case quota.KindAntigravity:
		// e.g. "agy version 1.5.29 (...)", "agy 1.5.29", "antigravity 1.5.29", or "1.5.29"
		return parsePrefixedSemver(line, "agy", "antigravity")
	case quota.KindOmp:
		// e.g. "0.5.1", "omp 0.5.1", "omp version 0.5.1", or "v0.5.1"
		return parsePrefixedSemver(line, "omp")
	default:
		return Version{}, fmt.Errorf("unknown harness kind %q", kind)
	}
}

// parsePrefixedSemver skips an optional program name (one of names), an optional "version" token,
// and an optional leading "v", then parses the next field of line as SemVer.
func parsePrefixedSemver(line string, names ...string) (Version, error) {
	fields := strings.Fields(line)
	i := 0
	if i < len(fields) {
		for _, name := range names {
			if strings.EqualFold(fields[i], name) {
				i++
				break
			}
		}
	}
	if i < len(fields) && strings.EqualFold(fields[i], "version") {
		i++
	}
	if i >= len(fields) {
		return Version{}, fmt.Errorf("no version in %q", line)
	}
	return ParseSemver(strings.TrimPrefix(fields[i], "v"))
}

// ReadVersionOutput runs program with args on m, bounded by versionWait and versionMaxOutput.
func ReadVersionOutput(ctx context.Context, m machine.Machine, program string, args []string) ([]byte, error) {
	bounded, cancel := context.WithTimeout(ctx, versionWait)
	defer cancel()
	out, err := m.Run(bounded, machine.Command{Program: program, Args: args, MaxOutput: versionMaxOutput})
	return out, command.Failure(program, args, err)
}

// ReadLocalVersion runs the first of programs that resolves on host's PATH with args.
// found is false when none of programs is installed on this machine.
func ReadLocalVersion(ctx context.Context, host hosttools.Tools, programs, args []string) (out []byte, found bool, err error) {
	seen := map[string]bool{}
	for _, p := range programs {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		path, err := command.LookPath(p, host.Env)
		if err != nil {
			continue
		}
		out, err = ReadVersionOutput(ctx, machine.Local(host), path, args)
		return out, true, err
	}
	return nil, false, nil
}

// HarnessVersion runs kind's version command for program on m and parses the version.
// Returns "" when kind has no known version command, the command fails, or its output does not parse.
func HarnessVersion(ctx context.Context, m machine.Machine, kind, program string) string {
	args, ok := VersionArgs(kind)
	if !ok || m == nil || program == "" {
		return ""
	}
	out, err := ReadVersionOutput(ctx, m, program, args)
	if err != nil {
		return ""
	}
	v, err := ParseVersion(kind, string(out))
	if err != nil {
		return ""
	}
	return v.String()
}

// CompareVersionWarning compares a harness version read from where ("" for another machine itself,
// or e.g. "image <tag>" / "base <name>" / "program <path>") against this machine's version read through
// readHere. readHere returns (output, found, err): found is false when this machine does not have the
// harness installed to compare against. Returns "" when there is nothing to warn about (equal, newer,
// or absent locally with a readable remote version), or one warning line when older or unreadable.
func CompareVersionWarning(harness, where, kind string, thereOut []byte, thereErr error, readHere func() (out []byte, found bool, err error)) string {
	place := ""
	if where != "" {
		place = " in " + where
	}
	if thereErr != nil {
		return fmt.Sprintf("harness %s: its version%s could not be read: %v", harness, place, thereErr)
	}
	thereV, err := ParseVersion(kind, string(thereOut))
	if err != nil {
		return fmt.Sprintf("harness %s: its version%s could not be read: %v", harness, place, err)
	}
	if readHere == nil {
		return ""
	}
	hereOut, found, err := readHere()
	if !found {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("harness %s: this machine's version could not be read: %v", harness, err)
	}
	hereV, err := ParseVersion(kind, string(hereOut))
	if err != nil {
		return fmt.Sprintf("harness %s: this machine's version could not be read: %v", harness, err)
	}
	if thereV.Compare(hereV) < 0 {
		if where != "" {
			return fmt.Sprintf("harness %s: %s has version %s, older than this machine's %s", harness, where, thereV, hereV)
		}
		return fmt.Sprintf("harness %s: version %s is older than this machine's %s", harness, thereV, hereV)
	}
	return ""
}

func firstNonEmptyLine(s string) string {
	for line := range strings.Lines(s) {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func checkIdentifiers(s string, prerelease bool) error {
	if s == "" {
		return errors.New("empty identifier")
	}
	for id := range strings.SplitSeq(s, ".") {
		if id == "" {
			return errors.New("empty identifier")
		}
		for i := range len(id) {
			c := id[i]
			ok := c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '-'
			if !ok {
				return fmt.Errorf("invalid character %q", c)
			}
		}
		if prerelease && isDigits(id) && len(id) > 1 && id[0] == '0' {
			return fmt.Errorf("leading zero in numeric identifier %q", id)
		}
	}
	return nil
}
