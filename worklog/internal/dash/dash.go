// Package dash is `worklog dash`, the dashboard in a terminal (ADR 0031): a surface that shows the
// view model (package viewmodel) and a record's detail, and reads them again when a record changes.
// It holds no rule of what is shown where, and writes nothing. It is the one package that imports
// the terminal library.
package dash

import (
	"cmp"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"

	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// How often the files are looked at for a change, and read whatever they look like: the net under
// the first, which the day and the ages need too.
const (
	WatchEvery = time.Second
	PollEvery  = 30 * time.Second
)

// Options are what the dashboard needs from outside, all resolved by main.
type Options struct {
	// Read reads what the view is made from; warnings are what could not be read of it, a
	// record's being a *record.ReadError.
	Read func() (in viewmodel.In, warnings []error, err error)
	// Sources are the files, and the directories of files, that Read reads.
	Sources []string
	Now     func() time.Time // its zone is the one ages are counted in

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

// Run shows the dashboard until the developer quits. A first read that fails is its error, before
// the terminal is touched; a later one leaves the last view up.
func Run(o Options) error {
	m := newModel(o)
	first, ok := m.read(stamp(o.Sources)).(readMsg)
	if ok && first.err != nil {
		return first.err
	}
	m.took(first)
	_, err := tea.NewProgram(m, tea.WithInput(o.In), tea.WithOutput(o.Out), tea.WithEnvironment(o.Env),
		tea.WithWindowSize(o.Width, o.Height)).Run()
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
