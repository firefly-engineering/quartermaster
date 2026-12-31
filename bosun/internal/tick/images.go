package tick

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// tendImages has the worklog prepare what runs start from, and remove what none can use (ADR 0035,
// docs/bosun.md, "Images"). What the passes met that waits, their template events, is what it is to prepare first. It
// waits for no preparation: those that run are said, one line each, and the events of the work that waits for them say so.
// A config with no dispatch table starts no run, and has nothing prepared.
func (r *run) tendImages(ctx context.Context) error {
	dispatches := func(p config.Project) bool { return p.Dispatch != nil }
	over := func() {
		r.ev.Clear(events.Disk, "")
		r.ev.SettleAll(events.PrepareBase)
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(r.cfg.Projects)), dispatches) {
		if hasPass(r.cfg) { // else the tick has nothing to do, and calls nothing
			over()
		}
		return nil
	}
	wl, err := r.worklog()
	if err != nil {
		return nil // the passes said it
	}
	in := vocab.Tend{Projects: projectsWith(r.cfg.Projects, dispatches), Off: slices.Sorted(maps.Keys(r.off))}
	in.RetryBase, in.RetryMax = r.cfg.Backoff.Durations()
	waits := map[vocab.Unprepared]bool{}
	for _, e := range r.ev.Raised(events.Template) {
		if u, ok := vocab.UnpreparedIn(e.Title); ok {
			waits[u] = true
			in.Demand = append(in.Demand, u)
		}
	}
	done, err := wl.Tend(ctx, in)
	if err != nil {
		r.ev.Keep(events.Template, func(open []worklog.Item, repo string) bool {
			_, failed := events.FailedToPrepare(open, repo)
			return failed
		})
		return err
	}
	if done.Off {
		over()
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
		switch {
		case i.Failed != "" && waits[i.Unprepared]:
			r.ev.Replace(events.PreparationFailed(i))
		case i.Failed != "":
			r.ev.Raise(events.PreparationFailed(i))
		case waits[i.Unprepared]:
			r.ev.Replace(events.BeingPrepared(i.Unprepared, standing(i, done.Images)))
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
	switch {
	case done.Disk != "":
		r.ev.Raise(events.DiskLow(done.Disk))
	case len(unknown) == 0:
		r.ev.Clear(events.Disk, "")
	}
	r.ev.SettleAll(events.PrepareBase, unknown...)
	r.ev.Settle(events.Template, func(open []worklog.Item, repo string) bool {
		u, ok := events.FailedToPrepare(open, repo)
		return ok && slices.Contains(done.Ready, u)
	})
	r.ev.Keep(events.Template, func(open []worklog.Item, repo string) bool {
		u, ok := events.FailedToPrepare(open, repo)
		return ok && done.IsUnknown(u)
	})
	return nil
}

// standing is how the preparation of i, which work waits for and which did not fail, stands among all.
func standing(i vocab.Image, all []vocab.Image) string {
	if i.State == vocab.ImageStarted || i.State == vocab.ImageRunning {
		return "it is being prepared since " + clock(i.Since)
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
