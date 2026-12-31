package tick

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// tendImages has the worklog prepare what this tick's work waits for, and remove what no run can start from (ADR 0036,
// docs/bosun.md, "Images"). What waits is the template events: those the passes raised, and the open ones of which they learned
// nothing. It waits for no preparation: those that run are said, one line each, and the event of each project that waits says
// so, on every tick while they do. A config with an auto_merge table alone has its work prepared too, as the refresh starts
// reworks, responses and rebases; one with no pass has nothing to do.
func (r *run) tendImages(ctx context.Context) error {
	if !hasPass(r.cfg) {
		return nil
	}
	wl, err := r.worklog()
	if err != nil {
		return nil // the passes said it
	}
	in := vocab.Tend{Projects: slices.Concat(projectsWith(r.cfg.Projects, worksOn), projectsWith(r.off, worksOn))}
	in.RetryBase, in.RetryMax = r.cfg.Backoff.Durations()
	raised := r.ev.Waits()
	var held []events.Wait                   // of the events that no pass raised
	if day, err := wl.Day(ctx); err == nil { // else the events' own read says it
		held = r.ev.Standing(day)
	}
	for _, w := range slices.Concat(raised, held) {
		in.Demand = append(in.Demand, w.For)
	}
	done, err := wl.Tend(ctx, in)
	if err != nil {
		return err
	}
	if done.Off {
		r.tellByHand(raised)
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
		if i.Failed != "" && i.Repo == "" {
			r.ev.Replace(events.PreparationFailed(i, events.Wait{}))
		}
	}
	r.tellWaits(slices.Concat(raised, held), done)
	for _, w := range held {
		// One whose image is there and will not do (Wait.First) waits still: a pass that asks again closes it.
		if w.First == "" && slices.Contains(done.Ready, w.For) {
			r.ev.Clear(events.Template, w.For.Repo)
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

// tellByHand has the event of each project that waits ask for the first thing it waits for and name no more, as nothing is
// prepared but by hand.
func (r *run) tellByHand(waits []events.Wait) {
	told := map[string]bool{}
	for _, w := range waits {
		if !told[w.For.Repo] {
			told[w.For.Repo] = true
			r.ev.Replace(events.TemplateMissing(w.For))
		}
	}
}

// tellWaits has the event of each project that waits say how what it waits for stands in done. Of several things, it is the
// first that asks something of the developer, else the first that is not there.
func (r *run) tellWaits(waits []events.Wait, done vocab.Tended) {
	asks := map[string]bool{} // the projects whose event is settled on, and whether it asks something
	for _, w := range waits {
		var e events.Event
		var ask bool
		n := slices.IndexFunc(done.Images, func(i vocab.Image) bool { return i.Unprepared == w.For })
		switch {
		case n >= 0:
			i := done.Images[n]
			first := slices.IndexFunc(done.Images, func(o vocab.Image) bool { return o.What() == i.Behind })
			switch ask = true; {
			case failed(i):
				e = events.PreparationFailed(i, w)
			case first >= 0 && failed(done.Images[first]):
				e = events.BaseFailed(done.Images[first], w)
			default:
				e, ask = events.BeingPrepared(w, standing(i, done.Images)), false
			}
		case w.First != "" && slices.Contains(done.Ready, w.For):
			e, ask = events.Unequipped(w), true
		default:
			continue
		}
		if was, told := asks[w.For.Repo]; !told || ask && !was {
			asks[w.For.Repo] = ask
			r.ev.Replace(e)
		}
	}
}

// failed reports whether i could not be prepared and is not being tried again now.
func failed(i vocab.Image) bool {
	return i.Failed != "" && i.State != vocab.ImageStarted && i.State != vocab.ImageRunning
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
	if o := all[first]; o.State == vocab.ImageStarted || o.State == vocab.ImageRunning {
		return fmt.Sprintf("%s goes first, being prepared since %s", i.Behind, clock(o.Since))
	}
	return i.Behind + " goes first"
}

func clock(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
