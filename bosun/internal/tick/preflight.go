package tick

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
)

// warnedFile is the file of bosun's state directory that keeps, by harness, the day its
// preflight warning was last printed.
const warnedFile = "preflight-warned.json"

// preflight asks the worklog, which runs with this tick's environment, what each sandboxed
// harness lacks, raising one event per failing harness and clearing the others'. It returns the
// failing ones with their lines, but for a review-only entry's: its event is raised and cleared like
// the others', and it holds no work. A warning raises and holds nothing: it is printed on out, once
// a day per harness, which the state directory remembers. A config with no dispatch table
// dispatches nothing and checks nothing. A check that cannot run changes no event and holds
// nothing: a fresh dispatch runs it again itself.
func (r *run) preflight(ctx context.Context) (map[string][]string, error) {
	cfg, out, ev := r.cfg, r.out, r.ev
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil }) {
		return nil, nil
	}
	wl, err := r.worklog()
	var all map[string]worklog.Preflight
	var machines []worklog.MachinePreflight
	if err == nil {
		all, machines, err = wl.Preflight(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("preflight: %w", err)
	}
	r.preflightMachines(machines)
	failing := map[string][]string{}
	warnings := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		if w := all[name].Warnings; len(w) > 0 {
			warnings[name] = w
		}
		// Cleared whatever the entry, as the review-only one goes with the last vm, or once the harness
		// sets sandbox: a raise in the same tick wins.
		ev.Clear(events.ReviewPreflightKind(all[name].Harness), "")
		if all[name].ReviewOnly {
			if len(all[name].Failures) > 0 {
				ev.Raise(events.ReviewPreflightFailed(all[name].Harness, all[name].Failures))
			}
			continue
		}
		if len(all[name].Failures) == 0 {
			ev.Clear(events.PreflightKind(all[name].Environment, all[name].Harness), "")
			continue
		}
		failing[name] = all[name].Failures
		ev.Raise(events.PreflightFailed(all[name].Environment, all[name].Harness, all[name].Failures))
	}
	if err := warn(out, filepath.Join(r.state.dir, warnedFile), r.clients.Now().Format(time.DateOnly), warnings); err != nil {
		return failing, fmt.Errorf("preflight: %w", err)
	}
	return failing, nil
}

// preflightMachines raises one event per machine that lacks what the config declares of it, and closes the
// others'. One that does not answer keeps its own as it is: the refresh raises the event of its silence. No
// work is held for a machine here: the worklog's dispatch passes it over.
func (r *run) preflightMachines(machines []worklog.MachinePreflight) {
	var silent []string
	for _, m := range machines {
		switch {
		case m.Unanswered:
			silent = append(silent, m.Machine)
		case len(m.Failures) > 0:
			r.ev.Raise(events.MachinePreflightFailed(m.Machine, m.Failures))
		}
	}
	r.ev.SettleAll(events.MachinePreflight, silent...)
}

// warn prints the warnings of each harness not yet warned about on day, and keeps at path that
// it has. A file that is missing or does not parse remembers nothing.
func warn(out io.Writer, path, day string, warnings map[string][]string) error {
	if len(warnings) == 0 {
		return nil
	}
	said := map[string]string{}
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &said) != nil {
		said = map[string]string{}
	}
	changed := false
	for _, name := range slices.Sorted(maps.Keys(warnings)) {
		if said[name] == day {
			continue
		}
		for _, line := range warnings[name] {
			if _, err := fmt.Fprintf(out, "bosun: preflight warning: %s\n", line); err != nil {
				return err
			}
		}
		said[name], changed = day, true
	}
	if !changed {
		return nil
	}
	b, err := json.Marshal(said)
	if err != nil {
		return err
	}
	// Not atomic: the pass lock keeps one writer, and a torn file only repeats a warning.
	return os.WriteFile(path, b, 0o644)
}
