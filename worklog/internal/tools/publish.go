package tools

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// runs is what settling a record's run takes, its writes dated date; a probe needs none.
func (d Deps) runs(date string) run.Deps {
	// A run's reviewer and responder write no record: the run records their panes.
	agents := d.dispatcher()
	jj, git, gh := runners(d.Host)
	return run.Deps{
		Tracker: d.router(), Rex: d.Host.Rex, Machines: machine.Rexes(d.Machines),
		JJ: jj, Git: git, GH: gh,
		Projects: d.Config.Projects, Environment: d.Environment,
		Settings: run.Settings{Programs: func(repo string) (jj, git, gh run.Runner) { return runners(d.Host.For(repo)) }, Published: d.published, Away: d.away, PaneAway: d.paneAway, Publish: d.Config.PublishFor, Stages: d.Config.StagesFor,
			OptOutLabel: d.Config.Stages.OptOutLabel, Format: d.Format, Store: d.records(), Date: date,
			PublisherDir: d.PublisherDir, Review: agents.Review, Respond: agents.Stage, Rework: agents.Rework, SendBack: agents.SendBackConflict,
			Decisions: run.Decisions{Module: d.Decisions, WorthReworking: d.Config.Decisions.WorthReworking, NothingNew: d.Config.Decisions.NothingNew}},
	}
}

// published, away and paneAway are dispatch's, by the configuration.
func (d Deps) published(r *record.Record) bool       { return dispatch.Published(d.Config, r) }
func (d Deps) away(r *record.Record, ws string) bool { return dispatch.Away(d.Config, r, ws) }
func (d Deps) paneAway(r *record.Record) bool        { return dispatch.PaneAway(d.Config, r) }

// runners runs h's programs, their errors naming the identity they run under. gh publishes, and
// reads refresh's rate-limit budget; it is nil when it was not found, so a refresh without gh warns of
// nothing here.
func runners(h hosttools.Tools) (jj, git, gh run.Runner) {
	if h.GH != nil {
		gh = run.Command(h.Identity.Called("gh"), h.GH)
	}
	return run.Command(h.Identity.Called("jj"), h.JJ), run.Command(h.Identity.Called("git"), h.Git), gh
}

// Publish is `worklog publish <id>` (spec §9.2): the publisher on one record whose sandboxed run
// awaits publication or a review, or was refused, past the deny, size and review gates when
// force is set. It returns what was written, or why nothing was published, and either way what the
// run warned of. Once written, the tab of a reviewer it read is closed, as refresh closes it. Not
// a tool: forcing is the developer's call, never an agent's.
func (d Deps) Publish(ctx context.Context, date, id string, force bool) (run.Applied, []string, error) {
	return d.publish(ctx, date, id, run.Ask{Publish: true, Force: force})
}

// RefusedDiff is what the refused run of r changed in the files it was refused for, as lines for a
// terminal (run.Deps.RefusedDiff). It writes nothing of the vault or the project.
func (d Deps) RefusedDiff(ctx context.Context, r *record.Record) ([]string, error) {
	return d.runs("").RefusedDiff(ctx, r)
}

func (d Deps) publish(ctx context.Context, date, id string, ask run.Ask) (run.Applied, []string, error) {
	var none run.Applied
	if _, err := d.vault(); err != nil {
		return none, nil, err
	}
	date, err := d.dayOf(date)
	if err != nil {
		return none, nil, err
	}
	s := d.records()
	rec, err := s.Get(id)
	if err != nil {
		return none, nil, err
	}
	var members []*record.Record
	if rec.Kind == record.KindBatch {
		if members, err = s.List(record.InBatch(rec.ID)); err != nil {
			return none, nil, err
		}
	}
	res, err := d.runs(date).Settle(ctx, rec, members, ask)
	switch {
	case err != nil:
		return none, res.Warnings, err
	case res.Why != "":
		return none, res.Warnings, errors.New(res.Why)
	case res.Applied == nil:
		return none, res.Warnings, errors.New("nothing was published")
	}
	// The publish is done whatever becomes of the tab: a refresh closes one left open.
	_, _, _ = d.reconciler(date).CloseRead(ctx, s, date, "publish", func(r *record.Record) bool { return r.ID == id })
	return *res.Applied, res.Warnings, nil
}

// PublishAnyway is `worklog publish --force --confirm <id>`, the program of the tab a refused
// run's *publish anyway* opens: it shows on out what the run asks and the diff of the files it was
// refused for, and publishes past it only on `y`, read from in. ok is false for any other answer, which changes nothing. warnings are Publish's. A record that changed
// while the question stood is not published: the answer was to another refusal. Nor are changes
// other than those refused, which the gates judge anew.
func (d Deps) PublishAnyway(ctx context.Context, date, id string, in io.Reader, out io.Writer) (a run.Applied, warnings []string, ok bool, err error) {
	asked, err := d.publishable(id)
	if err != nil {
		return a, nil, false, err
	}
	asks := cmp.Or(viewmodel.Question(asked), asked.Summary)
	var shown strings.Builder
	if f := asked.Refusal; f != nil && (asked.Gate == publish.GateReview || f.Blocking) { // the question names none of them
		for _, i := range asked.Recommendations {
			if i.OpenBlocking(asked.ReviewRound) {
				fmt.Fprintf(&shown, "- %s\n", publish.Printable(i.String()))
			}
		}
	}
	switch lines, err := d.RefusedDiff(ctx, asked); {
	case err != nil:
		fmt.Fprintf(&shown, "\nthe diff cannot be shown: %s\n\n", publish.Printable(err.Error()))
	case len(lines) > 0:
		fmt.Fprintf(&shown, "\n%s\n\n", strings.Join(lines, "\n"))
	}
	unread := ""
	if !asked.Reviewed() {
		unread = "no review of these changes is on record\n"
	}
	if _, err := fmt.Fprintf(out, "%s\n%s\n%s%spublish %s anyway, past every gate --force passes (%s)? [y/N] ",
		publish.Printable(asked.Title), publish.Printable(asks), shown.String(), unread, id, strings.Join(publish.ForceGates, ", ")); err != nil {
		return a, nil, false, err
	}
	var line string
	if in != nil {
		if line, err = bufio.NewReader(in).ReadString('\n'); err != nil && !errors.Is(err, io.EOF) {
			return a, nil, false, err
		}
	}
	if strings.ToLower(strings.TrimSpace(line)) != "y" {
		return a, nil, false, nil
	}
	now, err := d.publishable(id)
	if err != nil {
		return a, nil, false, err
	}
	if now.Report != asked.Report || now.Summary != asked.Summary || !now.Refusal.Equal(asked.Refusal) {
		return a, nil, false, fmt.Errorf("%s was refused again meanwhile, for another reason: nothing is published", id)
	}
	ask := run.Ask{Publish: true, Force: true}
	if asked.Refusal != nil {
		ask.Head = asked.Refusal.Head
	}
	a, warnings, err = d.publish(ctx, date, id, ask)
	return a, warnings, err == nil, err
}

// publishable is record id, when publishing it anyway is a choice the developer has.
func (d Deps) publishable(id string) (*record.Record, error) {
	if err := record.CheckID(id); err != nil {
		return nil, fmt.Errorf("not a record id: %q", id)
	}
	if _, err := d.vault(); err != nil {
		return nil, err
	}
	r, err := d.records().Get(id)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(r.Choices(), record.ChoicePublish) {
		return nil, fmt.Errorf("%s is no run refused at a gate --force passes (it is %s, phase %q, gate %q)", id, r.State, r.Phase, r.Gate)
	}
	return r, nil
}

// Choose makes choice c of the refused run of record id, which its link on the dashboard names
// (spec §9.1), and says what it did. Like a send, it checks vault, date and id, since any web page
// can open the link's URI: a run is sent back only while it is refused, and publishing anyway only
// opens a tab, which asks (PublishAnyway).
func (d Deps) Choose(ctx context.Context, vault, date, id string, c record.Choice) (string, error) {
	own, err := d.vault()
	switch {
	case err != nil:
		return "", err
	case !send.SameDir(vault, own):
		return "", fmt.Errorf("vault %s is not the configured one, vault.repo and vault.dir", vault)
	}
	if date, err = d.dayOf(date); err != nil {
		return "", err
	}
	if err := record.CheckID(id); err != nil {
		return "", fmt.Errorf("not a record id: %q", id)
	}
	switch c {
	case record.ChoiceSendBack:
		res, err := d.dispatcher().SendBack(ctx, date, id)
		if err != nil {
			return "", err
		}
		out := fmt.Sprintf("sent %s back to a new agent in %s (%s)", id, res.To, res.Pane)
		for _, w := range res.Warnings {
			out += "\nwarning: " + w
		}
		return out, nil
	case record.ChoicePublish:
		r, err := d.publishable(id)
		if err != nil {
			return "", err
		}
		if d.Exe == "" {
			return "", errors.New("cannot find this worklog executable to run in the tab")
		}
		repo := send.DiscussionRepo(r)
		ws, _, err := send.ProjectWorkspace(ctx, d.Host.Rex, d.Config.Projects, repo)
		if err != nil {
			return "", err
		}
		argv := append([]string{d.Exe}, d.Config.Flags.Command("publish", "--force", "--confirm", "--date", date, id)...)
		pane, err := d.Host.Rex.TabRunIn(ctx, ws.ID, d.Config.Projects.Project(repo).Path, "publish "+id, argv)
		if err != nil {
			return "", fmt.Errorf("publish %s: %w", id, err)
		}
		return fmt.Sprintf("opened the publish of %s in %s (%s)", id, ws.Label, pane), nil
	}
	return "", fmt.Errorf("%q is no choice of a refused run", c)
}
