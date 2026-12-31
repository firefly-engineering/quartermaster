package tick

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// tendImages has the worklog prepare what this tick's work waits for, and remove what no run can start from (ADR 0035,
// docs/bosun.md, "Images"). What waits is the template events: those the passes raised, and the open ones of which they learned
// nothing. It waits for no preparation: those that run are said, one line each, and the event of each project that waits says
// so, on every tick while they do. A config with no dispatch table starts no run, and has nothing prepared.
func (r *run) tendImages(ctx context.Context) error {
	dispatches := func(p config.Project) bool { return p.Dispatch != nil }
	if !slices.ContainsFunc(slices.Collect(maps.Values(r.cfg.Projects)), dispatches) {
		if hasPass(r.cfg) { // else the tick has nothing to do, and calls nothing
			r.ev.SettleAll(events.PrepareBase)
		}
		return nil
	}
	wl, err := r.worklog()
	if err != nil {
		return nil // the passes said it
	}
	in := vocab.Tend{Projects: slices.Concat(projectsWith(r.cfg.Projects, dispatches), projectsWith(r.off, dispatches))}
	in.RetryBase, in.RetryMax = r.cfg.Backoff.Durations()
	waits := map[vocab.Unprepared]events.Wait{}
	for _, e := range r.ev.Raised(events.Template) {
		waits[e.Wait.For] = e.Wait
		in.Demand = append(in.Demand, e.Wait.For)
	}
	var held []vocab.Unprepared              // of the events that no pass raised
	if day, err := wl.Day(ctx); err == nil { // else the events' own read says it
		for _, w := range r.ev.Standing(day) {
			waits[w.For] = w
			held = append(held, w.For)
		}
	}
	in.Demand = append(in.Demand, held...)
	done, err := wl.Tend(ctx, in)
	if err != nil {
		return err
	}
	if done.Off {
		r.ev.SettleAll(events.PrepareBase)
		return nil
	}
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(r.out, "bosun: images: "+format+"\n", args...) }
	for _, i := range done.Images {
		switch i.State {
		case vocab.ImageStarted:
			r.changed()
			say("started to prepare %s", i.What())
		case vocab.ImageRunning:
			say("%s is being prepared since %s", i.What(), clock(i.Since))
		}
		w, waited := waits[i.Unprepared]
		runs := i.State == vocab.ImageStarted || i.State == vocab.ImageRunning
		switch {
		case i.Failed != "" && (i.Repo == "" || waited && !runs):
			r.ev.Replace(events.PreparationFailed(i, w))
		case waited:
			r.ev.Replace(events.BeingPrepared(w, standing(i, done.Images)))
		}
	}
	for _, u := range held {
		if slices.Contains(done.Ready, u) {
			r.ev.Clear(events.Template, u.Repo)
		}
	}
	for _, line := range slices.Concat(done.Removed, done.Warnings) {
		say("%s", line)
	}
	var unknown []string // the environments of which nothing was learned
	for _, u := range done.Unknown {
		if u.Repo == "" && u.Environment != "" {
			unknown = append(unknown, u.Environment)
		}
	}
	r.ev.SettleAll(events.PrepareBase, unknown...)
	return nil
}

// standing is how the preparation of i, which work waits for, stands among all.
func standing(i vocab.Image, all []vocab.Image) string {
	if i.State == vocab.ImageStarted || i.State == vocab.ImageRunning {
		again := ""
		if i.Failed != "" {
			reason, _, _ := strings.Cut(i.Failed, "\n")
			again = ", again, as it failed before: " + reason
		}
		return "it is being prepared since " + clock(i.Since) + again
	}
	first := slices.IndexFunc(all, func(o vocab.Image) bool { return o.What() == i.Behind })
	if first < 0 {
		return "it is next after " + i.Behind
	}
	switch o := all[first]; {
	case o.State == vocab.ImageStarted || o.State == vocab.ImageRunning:
		return fmt.Sprintf("%s goes first, being prepared since %s", i.Behind, clock(o.Since))
	case o.Failed != "":
		return i.Behind + " goes first, and could not be prepared"
	}
	return i.Behind + " goes first"
}

func clock(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
