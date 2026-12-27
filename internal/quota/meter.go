package quota

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
)

// UsageCommandTimeout bounds reading an account's usage_command or token_command when Meter.CommandTimeout is unset.
const UsageCommandTimeout = 30 * time.Second

// UsageMinAge is how old a claude account's kept reading must be before its usage_command or
// token_command runs again.
const UsageMinAge = time.Minute

// Account is a login a harness draws on: its name, the kind of its harnesses, and for
// antigravity the optional pool.
type Account struct {
	Name string
	Kind string
	Pool string
}

// Runner reads a claude account's usage as status-line JSON and names its [Source]
// ([SourceUsageCommand] or [SourceTokenCommand]). [CommandRunner] and [TokenRunner] build one.
type Runner struct {
	Source Source
	Run    func(ctx context.Context) ([]byte, error)
}

// Meter reads an account's usage and judges its pace.
type Meter struct {
	Dir            string                                    // the worklog's cache directory, where claude's readings are; "" has none
	Agy            func(ctx context.Context) ([]byte, error) // runs `agy usage --json`; nil when agy is not available
	Claude         map[string]Runner                         // per claude account, reads its status-line JSON (CommandRunner, TokenRunner); nil or absent when none
	CommandTimeout time.Duration                             // bounds a Claude runner; <= 0 uses UsageCommandTimeout
	Margin         float64                                   // [quota] pace_margin
	Grace          float64                                   // [quota] grace
	Now            func() time.Time                          // the clock; nil is time.Now
}

type safeError interface {
	safeError() string
}

type exitDetailError struct {
	prog string
	msg  string
}

func (e *exitDetailError) Error() string     { return fmt.Sprintf("%s exited non-zero: %s", e.prog, e.msg) }
func (e *exitDetailError) safeError() string { return fmt.Sprintf("%s exited non-zero", e.prog) }

func safeErr(err error) string {
	if s, ok := err.(safeError); ok {
		return s.safeError()
	}
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		return "exited non-zero"
	}
	return err.Error()
}

// CommandRunner builds a usage_command runner for [Meter.Claude]: it looks up argv[0] through
// lookPath (or uses argv[0] directly when it is already absolute and lookPath is nil), runs it
// directly with no shell through internal/command, and returns its standard output.
func CommandRunner(argv []string, lookPath func(string) (string, error), env []string) Runner {
	argv = slices.Clone(argv)
	return Runner{
		Source: SourceUsageCommand,
		Run: func(ctx context.Context) ([]byte, error) {
			if len(argv) == 0 || argv[0] == "" {
				return nil, errors.New("usage_command is empty")
			}
			out, err := runArgv(ctx, argv, lookPath, env)
			if err != nil {
				if ctx.Err() != nil {
					return nil, fmt.Errorf("%s: %w", argv[0], ctx.Err())
				}
				if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
					if msg := exit.Message(); msg != "" {
						return nil, &exitDetailError{prog: argv[0], msg: msg}
					}
					return nil, fmt.Errorf("%s exited non-zero", argv[0])
				}
				return nil, fmt.Errorf("%s: %w", argv[0], err)
			}
			return out, nil
		},
	}
}

// runArgv looks argv[0] up through lookPath, or takes it as is when it is absolute and lookPath
// is nil, and runs it directly.
func runArgv(ctx context.Context, argv []string, lookPath func(string) (string, error), env []string) ([]byte, error) {
	path := argv[0]
	if lookPath != nil {
		var err error
		if path, err = lookPath(argv[0]); err != nil {
			return nil, err
		}
	} else if !filepath.IsAbs(path) {
		return nil, errors.New("cannot look up on PATH")
	}
	return command.Run(ctx, path, "", env, argv[1:])
}

// Pace is the pace of a. Usage that cannot be read is Unknown, with the reason.
func (m Meter) Pace(ctx context.Context, a Account) Verdict { return m.Budget(ctx, a).Verdict }

// Budget is the usage of a with its pace: Pace and the windows it was judged from. Usage that
// cannot be read is Unknown, with the reason, and has no windows.
func (m Meter) Budget(ctx context.Context, a Account) Budget {
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	unknown := func(why, safe string) Budget {
		return Budget{Verdict: Verdict{Unknown, why}, safeReason: safe}
	}
	judge := func(ws []Window, taken, at time.Time, src Source) Budget {
		slack, _ := Slack(ws, taken, at, m.Margin, m.Grace)
		b := Budget{
			Verdict: Evaluate(ws, taken, at, m.Margin, m.Grace),
			Windows: Uses(ws, taken, at),
			Source:  src,
			Age:     max(at.Sub(taken), 0),
			Slack:   slack,
		}
		if src == SourceKept {
			b.Taken = taken
		}
		return b
	}
	switch a.Kind {
	case KindAntigravity:
		if m.Agy == nil {
			return unknown("agy is not on PATH", "")
		}
		out, err := m.Agy(ctx)
		if err != nil {
			return unknown(fmt.Sprintf("agy usage failed: %v", err), "agy usage failed: "+safeErr(err))
		}
		ws, err := ParseAgy(out, a.Pool)
		if err != nil {
			return unknown(err.Error(), safeErr(err))
		}
		t := now()
		return judge(ws, t, t, SourceAgy)
	case KindClaude:
		return m.claudeBudget(ctx, a.Name, now, judge, unknown)
	}
	return unknown(fmt.Sprintf("no usage reading for kind %q", a.Kind), "")
}

func (m Meter) claudeBudget(ctx context.Context, name string, now func() time.Time, judge func([]Window, time.Time, time.Time, Source) Budget, unknown func(string, string) Budget) Budget {
	r, loadErr := Load(m.Dir, name)
	cmd := m.Claude[name]
	if cmd.Run == nil {
		if errors.Is(loadErr, ErrNoReading) {
			return unknown("no reading kept: pipe the status line into `worklog quota record --account "+name+"`", "")
		}
		if loadErr != nil {
			return unknown(loadErr.Error(), "kept reading could not be read")
		}
		return judge(r.Windows, r.Taken, now(), SourceKept)
	}
	at := now()
	if loadErr == nil && at.Sub(r.Taken) < UsageMinAge {
		return judge(r.Windows, r.Taken, at, SourceKept)
	}
	timeout := m.CommandTimeout
	if timeout <= 0 {
		timeout = UsageCommandTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	out, cmdErr := cmd.Run(cctx)
	cancel()

	src := cmd.Source
	if src == "" {
		src = SourceUsageCommand
	}
	var failReason, safeFailReason string
	if cmdErr != nil {
		failReason = fmt.Sprintf("reading usage failed: %v", cmdErr)
		safeFailReason = fmt.Sprintf("reading usage failed: %s", safeErr(cmdErr))
	} else if ws, ok := ParseStatusline(out); !ok {
		failReason = "reading usage failed: usage_command output has no rate_limits windows"
		safeFailReason = failReason
	} else {
		taken := now()
		if m.Dir != "" {
			if err := Record(m.Dir, name, out, taken); err == nil {
				if r, err := Load(m.Dir, name); err == nil {
					return judge(r.Windows, r.Taken, taken, src)
				}
			}
		}
		return judge(ws, taken, taken, src)
	}

	if loadErr == nil {
		b := judge(r.Windows, r.Taken, now(), SourceKept)
		if b.State == Unknown {
			b.safeReason = b.Why + "; " + safeFailReason
			b.Why = b.Why + "; " + failReason
		} else {
			b.Failed = failReason
			b.safeReason = safeFailReason
		}
		return b
	}
	if errors.Is(loadErr, ErrNoReading) {
		return unknown(failReason+"; no reading kept", safeFailReason+"; no reading kept")
	}
	return unknown(fmt.Sprintf("%v; %s", loadErr, failReason), fmt.Sprintf("kept reading could not be read; %s", safeFailReason))
}

// CacheDir is the worklog's cache directory: $XDG_CACHE_HOME, else ~/.cache, joined with
// quartermaster/worklog, where `worklog quota record` keeps readings and bosun reads them. A
// relative XDG_CACHE_HOME is ignored, as the XDG spec requires. It returns "" when neither base
// is known.
func CacheDir(xdgCacheHome, home string) string {
	base := xdgCacheHome
	if !filepath.IsAbs(base) {
		if home == "" {
			return ""
		}
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, "quartermaster", "worklog")
}
