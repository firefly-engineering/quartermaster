package dash

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// When config reloads while a refused run's detail is open, the dashboard switches to the rebuilt
// Read/Sources/Diff/Vault/Flags and re-reads the open diff with the new Diff function.
func TestReloadUpdatesDiffAndOptions(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	if err := os.WriteFile(filepath.Join(vault, "items", "web-1.md"), []byte(strings.Replace(refusedFile, "%HEAD%", "34", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	o.Width, o.Height = 200, 60
	o.Diff = func(context.Context, *record.Record) ([]string, error) {
		return nil, errors.New(`the run's checkout: machine "ash": no such environment is built`)
	}
	var ready atomic.Bool
	reloaded := Reloaded{
		Read:    o.Read,
		Sources: o.Sources,
		Diff: func(context.Context, *record.Record) ([]string, error) {
			return []string{"+reloaded diff line"}, nil
		},
		Vault: "/new/vault",
		Flags: config.Flags{Config: "/new/config.toml", Vault: "/new/repo"},
	}
	o.Reload = func() (Reloaded, bool, error) {
		if ready.Swap(false) {
			return reloaded, true, nil
		}
		return Reloaded{}, false, nil
	}

	m := started(t, o)
	on(t, m, "web-1")
	cmd := typed(m, "enter")
	if cmd == nil {
		t.Fatal("initial diff not started")
	}
	m.Update(cmd())
	shows(t, m, `machine "ash": no such environment is built`)

	// Trigger a config reload on the next look.
	ready.Store(true)
	lookCmd := m.look()
	_, nextCmd := m.Update(lookCmd())
	if m.o.Vault != "/new/vault" || m.o.Flags != reloaded.Flags {
		t.Fatalf("options not updated: vault=%q flags=%+v", m.o.Vault, m.o.Flags)
	}
	if nextCmd == nil {
		t.Fatal("expected reloaded diff command")
	}
	// Run the batched commands from Update (next tick + readDiff); find the diffMsg.
	runDiffBatch(t, m, nextCmd)
	shows(t, m, "+reloaded diff line")
	lacks(t, m, "no such environment is built")
}

// A config that stops loading leaves the dashboard working on the last good one, with the error
// shown in the status line; fixing it clears the error and applies the new config.
func TestReloadErrorKeepsLastConfigAndClearsWhenFixed(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	o.Width, o.Height = 200, 30

	var mu sync.Mutex
	var state int // 0: ok, 1: broken, 2: fixed
	var fixedVault string
	o.Reload = func() (Reloaded, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		switch state {
		case 1:
			return Reloaded{}, false, errors.New("toml: unexpected EOF\x1b[2J")
		case 2:
			state = 0
			return Reloaded{
				Read:    o.Read,
				Sources: o.Sources,
				Diff:    o.Diff,
				Vault:   fixedVault,
				Flags:   o.Flags,
			}, true, nil
		default:
			return Reloaded{}, false, nil
		}
	}

	m := started(t, o)
	shows(t, m, "read at 09:00:00")

	// Break config: dashboard keeps showing its rows and reports the error.
	mu.Lock()
	state = 1
	mu.Unlock()
	m.Update(m.look()())
	shows(t, m, "Refused by the reviewer", "! config not reloaded: toml: unexpected EOF\uFFFD[2J")

	// Staying broken still keeps the error shown and returns sameMsg when nothing else changed.
	if msg := m.look()(); msg != (sameMsg{}) {
		t.Fatalf("unchanged broken config returned %T, want sameMsg", msg)
	}
	shows(t, m, "! config not reloaded: toml: unexpected EOF\uFFFD[2J")

	// Fix config: error clears and new config applies.
	mu.Lock()
	state = 2
	fixedVault = "/fixed/vault"
	mu.Unlock()
	m.Update(m.look()())
	if m.o.Vault != "/fixed/vault" {
		t.Fatalf("vault=%q, want /fixed/vault", m.o.Vault)
	}
	shows(t, m, "read at 09:00:00")
	lacks(t, m, "config not reloaded")
}

// When the program path has changed, the status line says to restart, without restarting itself.
func TestStaleProgramShowsRestartLine(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	o.Width, o.Height = 200, 30
	var stale atomic.Bool
	o.StaleProgram = stale.Load

	m := started(t, o)
	lacks(t, m, "restart to run the new version")

	stale.Store(true)
	m.Update(m.look()())
	shows(t, m, "! restart to run the new version")

	// While stale with no further change, look is quiet.
	if msg := m.look()(); msg != (sameMsg{}) {
		t.Fatalf("unchanged stale program returned %T, want sameMsg", msg)
	}
	shows(t, m, "! restart to run the new version")
}

// Live Run loop: config error, fix, and stale binary appear on screen at the dashboard's own
// refresh cadence even when the vault and clock do not change.
func TestRunShowsConfigErrorAndRestart(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	in, keys := io.Pipe()
	defer func() { _ = keys.Close() }()
	var out screen
	o.In, o.Out, o.Env = in, &out, []string{"TERM=xterm-256color"}
	o.Width, o.Height = 160, 24

	var broken atomic.Bool
	var stale atomic.Bool
	var reloaded atomic.Bool
	o.Reload = func() (Reloaded, bool, error) {
		if broken.Load() {
			return Reloaded{}, false, errors.New("bad config")
		}
		if reloaded.Swap(false) {
			return Reloaded{Read: o.Read, Sources: o.Sources, Diff: o.Diff, Vault: o.Vault, Flags: o.Flags}, true, nil
		}
		return Reloaded{}, false, nil
	}
	o.StaleProgram = stale.Load

	done := make(chan error, 1)
	go func() { done <- Run(o) }()
	out.wait(t, "Its agent waits at a prompt")

	broken.Store(true)
	out.wait(t, "config not reloaded: bad config")

	reloaded.Store(true)
	broken.Store(false)
	stale.Store(true)
	out.wait(t, "restart to run the new version")

	if _, err := keys.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("q does not quit")
	}
}

// runDiffBatch executes a tea.Cmd (which may be a tea.BatchMsg containing both a tick and a diff
// read) and feeds any diffMsg back into m.
func runDiffBatch(t *testing.T, m *program, cmd tea.Cmd) {
	t.Helper()
	var walk func(tea.Cmd)
	walk = func(c tea.Cmd) {
		if c == nil {
			return
		}
		switch msg := c().(type) {
		case tea.BatchMsg:
			for _, sub := range msg {
				walk(sub)
			}
		case diffMsg:
			m.Update(msg)
		}
	}
	walk(cmd)
}
