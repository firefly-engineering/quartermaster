// Package dash is `worklog dash`, the view model in a terminal, live, with its actions invoked
// (ADR 0031, spec §4.6): a surface that shows the view model (package viewmodel) and a record's
// detail, reads them again when a record changes, and runs the `worklog` command of an action the
// developer invokes. It holds no rule of what is shown where or offered, and writes no record. It
// is the one package that imports the terminal library; what it shows is read by tools'
// DashboardView (dashview.go).
//
// File roles: page.go (the sections as lines) and detail.go (a record), pure; program.go, the
// Bubble Tea program; act.go, what is asked before an action (menu, confirmation, text, editor)
// and the `worklog` command it runs through Options.Command; diff.go, a refused run's diff, read
// while its detail is open; dash.go, [Print] for no terminal, [Run], and the stamp of the files
// that tells when to read again.
package dash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// How often the files are looked at for a change, and read whatever they look like: the net under
// the first, which the day and the ages need too.
const (
	WatchEvery = time.Second
	PollEvery  = 30 * time.Second
)

// Reloaded is the subset of Options built from the configuration, replaced as a unit when the
// configuration file changes.
type Reloaded struct {
	Read     func() (in viewmodel.In, warnings []error, err error)
	Sources  []string
	Diff     func(ctx context.Context, r *record.Record) ([]string, error)
	Vault    string
	Flags    config.Flags
	Warnings []string // non-fatal findings of the loaded config (e.g. disabled private trackers)
}

// Options are what the dashboard needs from outside, all resolved by main.
type Options struct {
	// Read reads what the view is made from; warnings are what could not be read of it, a
	// record's being a *record.ReadError.
	Read func() (in viewmodel.In, warnings []error, err error)
	// Sources are the files, and the directories of files, that Read reads.
	Sources []string
	// Diff is what the refused run of r changed in the files it was refused for, as lines that hold no
	// control character, none when its refusal names no file; nil shows none. It may take a while.
	Diff func(ctx context.Context, r *record.Record) ([]string, error)
	Now  func() time.Time // its zone is the one ages are counted in

	// Reload checks whether the configuration file has changed since the last check, returning the
	// rebuilt configuration-dependent fields with changed true when it has, or keeping the last good
	// ones with an error when the changed file does not load. Nil never reloads.
	Reload func() (next Reloaded, changed bool, err error)
	// StaleProgram reports whether the executable this dashboard started from is no longer the one
	// on its path, so the status line tells the developer to restart. Nil never reports stale.
	StaleProgram func() bool
	// ConfigWarnings are non-fatal findings of the initial configuration (e.g. disabled private
	// trackers), shown as alert lines until a reload replaces them.
	ConfigWarnings []string

	// What the actions of Run need; Print offers none.

	// Vault is the vault Read reads, as viewmodel.Action.Command takes it.
	Vault string
	// Flags are the --config and --vault flags handed to every command an action runs.
	Flags config.Flags
	// Command runs `worklog` with args, away from this terminal, and returns what it printed; the
	// last line of its error says why it failed. It is called from several goroutines at once.
	Command func(args []string) (out string, err error)
	// Editor is the developer's editor on the file at path, nil when none is set.
	Editor  func(path string) *exec.Cmd
	TempDir string // where that file is made

	// The terminal, for Run alone.
	In            io.Reader
	Out           io.Writer
	Env           []string // what the terminal library reads of the terminal: TERM and the like
	Width, Height int
	Color         bool

	Watch time.Duration // WatchEvery when 0
}

// Terminal is the size of the terminal that in and out are, ok false when either is none.
func Terminal(in, out *os.File) (width, height int, ok bool) {
	if !term.IsTerminal(in.Fd()) || !term.IsTerminal(out.Fd()) {
		return 0, 0, false
	}
	width, height, err := term.GetSize(out.Fd())
	return width, height, err == nil
}

// Print writes the view once, as plain text of any width.
func Print(w io.Writer, o Options) error {
	in, warnings, err := o.Read()
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, l := range pageOf(viewmodel.Of(in), o.Now(), 0).lines {
		b.WriteString(strings.TrimRight(l.text, " ") + "\n")
	}
	for i, s := range warnings {
		if i == 0 {
			b.WriteString("\n")
		}
		b.WriteString("! " + clean(s.Error()) + "\n")
	}
	_, err = io.WriteString(w, b.String())
	return err
}

// Run shows the dashboard until the developer quits and what they invoked, and still wait for, has ended. A first read
// that fails is its error, before the terminal is touched; a later one leaves the last view up.
func Run(o Options) error {
	m := newModel(o)
	first := m.read(stamp(o.Sources))
	if first.err != nil {
		return first.err
	}
	m.took(first)
	_, err := tea.NewProgram(m, tea.WithInput(o.In), tea.WithOutput(o.Out), tea.WithEnvironment(o.Env),
		tea.WithWindowSize(o.Width, o.Height)).Run()
	m.stopDiffs()
	m.leave(o.Out)
	if errors.Is(err, tea.ErrInterrupted) {
		return nil // a signal is one way to quit
	}
	return err
}

// stamp is a digest that differs once a file of sources, or one in a directory of them, was
// written, made, renamed or removed. It reads no content: a look costs one stat a file, so it needs
// no watch of the system's, which on macOS holds each file open.
func stamp(sources []string) string {
	h := fnv.New128a()
	see := func(path string, fi os.FileInfo, err error) {
		if err != nil {
			_, _ = fmt.Fprintf(h, "%q %v\n", path, err)
			return
		}
		_, _ = fmt.Fprintf(h, "%q %d %d\n", path, fi.Size(), fi.ModTime().UnixNano())
	}
	for _, src := range sources {
		fi, err := os.Stat(src)
		if err != nil || !fi.IsDir() {
			see(src, fi, err)
			continue
		}
		ents, err := os.ReadDir(src)
		if err != nil {
			see(src, nil, err)
		}
		for _, ent := range ents {
			// A record is written beside its place and renamed into it: that other file is none.
			if filepath.Ext(ent.Name()) != ".md" {
				continue
			}
			fi, err := os.Stat(filepath.Join(src, ent.Name()))
			see(filepath.Join(src, ent.Name()), fi, err)
		}
	}
	return string(h.Sum(nil))
}

func (o Options) watch() time.Duration { return cmp.Or(o.Watch, WatchEvery) }

func (o *Options) apply(r Reloaded) {
	o.Read, o.Sources, o.Diff, o.Vault, o.Flags = r.Read, r.Sources, r.Diff, r.Vault, r.Flags
}
